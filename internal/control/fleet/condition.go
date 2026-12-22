// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Condition is one status condition of a definition or a Bundle resource,
// in the Gateway API's style
// (docs/architecture/02-configuration-model.md "Status conditions in the
// CRD path"): the REST API shows them for every source, and a CRD source
// writes them to its objects.
type Condition struct {
	Type string `json:"type"`
	// Status is ConditionTrue or ConditionFalse.
	Status string `json:"status"`
	// Reason is one word: the type itself for a condition that holds.
	Reason string `json:"reason"`
	// Message says what does not hold.
	Message string `json:"message,omitempty"`
}

// Condition types.
const (
	// ConditionAccepted: the schema and semantic checks pass.
	ConditionAccepted = "Accepted"
	// ConditionResolvedRefs: every reference resolves.
	ConditionResolvedRefs = "ResolvedRefs"
	// ConditionProgrammed: the Revision's Rollout is complete in every
	// Cluster of its Environment.
	ConditionProgrammed = "Programmed"
)

// Condition statuses.
const (
	ConditionTrue  = "True"
	ConditionFalse = "False"
)

// Reasons of a condition that does not hold.
const (
	ReasonInvalidSpec         = "InvalidSpec"
	ReasonGuardrailViolation  = "GuardrailViolation"
	ReasonRefNotFound         = "RefNotFound"
	ReasonPluginDigestMissing = "PluginDigestMissing"
	ReasonRolloutPending      = "RolloutPending"
	ReasonRolloutPaused       = "RolloutPaused"
	ReasonRolledBack          = "RolledBack"
	ReasonRolloutFailed       = "RolloutFailed"
	// ReasonNodeNack is a Rollout that is paused, reverting or ended because
	// a Node refused the Revision, which reproduces from it.
	ReasonNodeNack = "NodeNack"
)

// The RZ-CFG codes whose findings are not simply an invalid spec.
const (
	codeReference = "RZ-CFG-009"
	codeGuardrail = "RZ-CFG-019"
	codePlugin    = "RZ-CFG-021"
)

// finding is what a condition needs of one diagnostic.
type finding struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Resource struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"resource"`
	Path    []json.RawMessage `json:"path"`
	Message string            `json:"message"`
}

// SpecConditions returns Accepted and ResolvedRefs as diagnostics, those of
// a Build or of Definitions, leave them: the first error of the resources
// keep names says why one does not hold. A nil keep names every resource,
// and the findings about none of them.
func SpecConditions(diagnostics json.RawMessage, keep func(kind, name string) bool) ([]Condition, error) {
	accepted, resolved := holds(ConditionAccepted), holds(ConditionResolvedRefs)
	var all []finding
	if len(diagnostics) > 0 {
		if err := json.Unmarshal(diagnostics, &all); err != nil {
			return nil, fmt.Errorf("fleet: diagnostics: %w", err)
		}
	}
	for _, f := range all {
		if f.Severity != "error" || keep != nil && !keep(f.Resource.Kind, f.Resource.Name) {
			continue
		}
		c, reason := &accepted, ReasonInvalidSpec
		switch {
		case f.Code == codeReference:
			c, reason = &resolved, ReasonRefNotFound
		case f.Code == codePlugin && len(f.Path) > 0 && string(f.Path[len(f.Path)-1]) == `"image"`:
			c, reason = &resolved, ReasonPluginDigestMissing
		case f.Code == codeGuardrail:
			reason = ReasonGuardrailViolation
		}
		if c.Status == ConditionTrue {
			c.fail(reason, f.Code+": "+f.Message)
		}
	}
	return []Condition{accepted, resolved}, nil
}

// holds returns a condition of the type that holds.
func holds(kind string) Condition {
	return Condition{Type: kind, Status: ConditionTrue, Reason: kind}
}

// fail makes the condition one that does not hold.
func (c *Condition) fail(reason, message string) {
	c.Status, c.Reason, c.Message = ConditionFalse, reason, message
}

// Programmed returns the Programmed condition of a Revision recorded for an
// Environment: the first Cluster, in the order a promotion takes them,
// whose newest Rollout of the Revision is not complete says why it does not
// hold.
func Programmed(v controlstore.View, environment string, d controlstore.Digest) (Condition, error) {
	p, err := NewProgramming(v)
	if err != nil {
		return holds(ConditionProgrammed), err
	}
	return p.Of(environment, d)
}

// Programming answers the Programmed conditions of many Revisions from one
// read of the Clusters, and of each Cluster's Rollouts. It is valid as long
// as the view it was made of, and for one goroutine.
type Programming struct {
	v        controlstore.View
	clusters map[string][]string
	rollouts map[string][]Rollout
}

// NewProgramming reads the Clusters.
func NewProgramming(v controlstore.View) (*Programming, error) {
	all, err := List[Cluster](v, BucketClusters, "")
	if err != nil {
		return nil, err
	}
	p := &Programming{v: v, clusters: map[string][]string{}, rollouts: map[string][]Rollout{}}
	for _, c := range all {
		p.clusters[c.Spec.Environment] = append(p.clusters[c.Spec.Environment], c.Name)
	}
	return p, nil
}

// Of returns the Programmed condition of a Revision of an Environment, as
// Programmed says.
func (p *Programming) Of(environment string, d controlstore.Digest) (Condition, error) {
	clusters := p.clusters[environment]
	if len(clusters) == 0 {
		c := holds(ConditionProgrammed)
		c.fail(ReasonRolloutPending, "Environment "+environment+" has no Cluster")
		return c, nil
	}
	for _, cluster := range clusters {
		if c, err := p.In(cluster, d); err != nil || c.Status != ConditionTrue {
			return c, err
		}
	}
	return holds(ConditionProgrammed), nil
}

// In returns the Programmed condition of a Revision in one Cluster: whether
// its newest Rollout there is complete.
func (p *Programming) In(cluster string, d controlstore.Digest) (Condition, error) {
	c := holds(ConditionProgrammed)
	all, read := p.rollouts[cluster]
	if !read {
		var err error
		if all, err = Rollouts(p.v, cluster); err != nil {
			return c, err
		}
		p.rollouts[cluster] = all
	}
	newest := Rollout{State: RolloutPending}
	if i := slices.IndexFunc(all, func(r Rollout) bool { return r.Digest == d }); i >= 0 {
		newest = all[i]
	}
	reason, stopped := ReasonRolloutPending, newest.Revert != nil
	switch newest.State {
	case RolloutComplete:
		return c, nil
	case RolloutPaused:
		reason, stopped = ReasonRolloutPaused, true
	case RolloutRolledBack:
		reason, stopped = ReasonRolledBack, true
	case RolloutFailed:
		reason, stopped = ReasonRolloutFailed, true
	case RolloutPending, RolloutCanary, RolloutProgressing:
	}
	message := "the Rollout to Cluster " + cluster + " is " + string(newest.State)
	// A record names a NACK by its code, and any other cause by none or by
	// one of Ruralz Control's own.
	if stopped && newest.Code != "" && !strings.HasPrefix(newest.Code, "RZ-CP-") {
		reason, message = ReasonNodeNack, message+": "+newest.Reason
	}
	c.fail(reason, message)
	return c, nil
}

// Rollouts returns a Cluster's Rollouts, newest first, read once.
func (p *Programming) Rollouts(cluster string) ([]Rollout, error) {
	if _, err := p.In(cluster, controlstore.Digest{}); err != nil {
		return nil, err
	}
	return p.rollouts[cluster], nil
}

// Conditions returns the conditions of the change a build is of: Accepted
// and ResolvedRefs from its findings, and Programmed, which a failed build
// has no Revision for.
func Conditions(v controlstore.View, b Build) ([]Condition, error) {
	p, err := NewProgramming(v)
	if err != nil {
		return nil, err
	}
	return p.Conditions(b)
}

// Conditions returns the conditions of the change a build is of, as
// Conditions says.
func (p *Programming) Conditions(b Build) ([]Condition, error) {
	out, err := SpecConditions(b.Diagnostics, nil)
	if err != nil {
		return nil, err
	}
	if b.Succeeded() {
		c, err := p.Of(b.Environment, b.Digest)
		return append(out, c), err
	}
	c := holds(ConditionProgrammed)
	c.fail(ReasonRolloutPending, b.Source.Describe()+" has no Revision")
	return append(out, c), nil
}
