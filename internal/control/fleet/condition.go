// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Condition is one status condition of a definition or a Bundle resource,
// in the Gateway API's style
// (docs/architecture/02-configuration-model.md "Status conditions in the
// CRD path"): the REST API shows them for every source, and a CRD source
// writes them to its objects.
type Condition struct {
	Type string `json:"type"`
	// Status is ConditionTrue, ConditionFalse or ConditionUnknown.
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
	// ConditionUnknown is the status of what nothing can tell.
	ConditionUnknown = "Unknown"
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
	// ReasonNodeNack is a Rollout that a Node's refusal stopped, or whose
	// Revision a connected Node refuses while it runs.
	ReasonNodeNack = "NodeNack"
	// ReasonNotChecked is the reason of an unknown condition.
	ReasonNotChecked = "NotChecked"
)

// ProgrammedReasons returns the reasons Programmed does not hold for, the
// worst first.
func ProgrammedReasons() []string {
	return []string{ReasonRolloutFailed, ReasonRolledBack, ReasonNodeNack, ReasonRolloutPaused, ReasonRolloutPending}
}

// Worse returns the condition that stands where something stands
// differently in several Environments or Clusters: False before Unknown
// before True, and between two reasons of Programmed the one
// ProgrammedReasons names first. The first stands between equals, and any
// condition before the zero one.
func Worse(a, b Condition) Condition {
	rank := func(c Condition) int {
		switch c.Status {
		case ConditionFalse:
			return slices.Index(ProgrammedReasons(), c.Reason)
		case ConditionTrue:
			return len(ProgrammedReasons()) + 1
		default:
			return len(ProgrammedReasons())
		}
	}
	if a.Type == "" || rank(b) < rank(a) {
		return b
	}
	return a
}

// The RZ-CFG codes whose findings are not simply an invalid spec.
const (
	codeReference = "RZ-CFG-009"
	codeGuardrail = "RZ-CFG-019"
	codePlugin    = "RZ-CFG-021"
)

// IsReference reports a finding about what something names and is not there:
// a resource, content pinned by digest that is unavailable, cannot be
// verified or does not hash to its pin, or an artifact that is unavailable,
// not the one named or not signed by a trusted key.
func IsReference(d diag.Diagnostic) bool {
	if d.Code == hub.CodePinnedDigest {
		// At the field of a pin. Elsewhere the code is about a whole Bundle.
		return d.Resource != nil && len(d.Path) > 0
	}
	return slices.Contains([]string{codeReference, hub.CodePinnedContent, "RZ-CFG-028", "RZ-CFG-033", "RZ-CFG-054"}, d.Code)
}

// Fault returns the condition an error of the checks keeps from holding,
// and the reason.
func Fault(d diag.Diagnostic) (condition, reason string) {
	switch {
	case IsReference(d):
		return ConditionResolvedRefs, ReasonRefNotFound
	case d.Code == codePlugin && d.Resource != nil && d.Resource.Kind == string(v1alpha1.KindPlugin) && d.Path.String() == "spec.image":
		return ConditionResolvedRefs, ReasonPluginDigestMissing
	case d.Code == codeGuardrail:
		return ConditionAccepted, ReasonGuardrailViolation
	default:
		return ConditionAccepted, ReasonInvalidSpec
	}
}

// specReasons returns the reasons Accepted and ResolvedRefs do not hold
// for, the one that stands between several first.
func specReasons() []string {
	return []string{ReasonInvalidSpec, ReasonGuardrailViolation, ReasonPluginDigestMissing, ReasonRefNotFound}
}

// SpecReason returns the reason that stands for the condition, Accepted or
// ResolvedRefs, among errors of the checks, and the errors that keep the
// condition from holding, those of that reason first; no error keeps one
// that holds.
func SpecReason(condition string, errs diag.List) (string, diag.List) {
	reason := ""
	var out diag.List
	for _, r := range specReasons() {
		for _, d := range errs {
			if c, of := Fault(d); c == condition && of == r {
				reason, out = cmp.Or(reason, r), append(out, d)
			}
		}
	}
	return reason, out
}

// SpecConditions returns Accepted and ResolvedRefs as the diagnostics of a
// build leave them: the first error of the reason that stands says why one
// does not hold. That no error is about a reference tells nothing when
// another one kept the checks from looking at any.
func SpecConditions(diagnostics json.RawMessage) ([]Condition, error) {
	var errs diag.List
	if len(diagnostics) > 0 {
		if err := json.Unmarshal(diagnostics, &errs); err != nil {
			return nil, fmt.Errorf("fleet: diagnostics: %w", err)
		}
	}
	errs = slices.DeleteFunc(errs, func(d diag.Diagnostic) bool { return d.Severity == diag.SeverityWarning })
	out := []Condition{holds(ConditionAccepted), holds(ConditionResolvedRefs)}
	for i := range out {
		if reason, about := SpecReason(out[i].Type, errs); reason != "" {
			out[i].fail(reason, about[0].Code+": "+about[0].Message)
		}
	}
	if accepted, resolved := out[0], &out[1]; accepted.Status == ConditionFalse && resolved.Status == ConditionTrue {
		resolved.Status, resolved.Reason, resolved.Message = ConditionUnknown, ReasonNotChecked, "not known while the change is not accepted"
	}
	return out, nil
}

// holds returns a condition of the type that holds.
func holds(kind string) Condition {
	return Condition{Type: kind, Status: ConditionTrue, Reason: kind}
}

// fail makes the condition one that does not hold.
func (c *Condition) fail(reason, message string) {
	c.Status, c.Reason, c.Message = ConditionFalse, reason, message
}

// Refusal returns the code with which a connected Node of a Cluster refuses
// a Revision, the first in order when several do; empty for none, or
// without a live.
func Refusal(live Live, cluster string, d controlstore.Digest) string {
	code := ""
	if live == nil {
		return code
	}
	for _, n := range live.Nodes(cluster) {
		if n.Nack != nil && n.Nack.Assignment.Digest == d && (code == "" || n.Nack.Code < code) {
			code = n.Nack.Code
		}
	}
	return code
}

// ProgrammedReason returns why Programmed does not hold for what the
// Rollout, which is not complete, delivers. refusal is what Refusal returns
// for it: the refusal that stopped a Rollout, which its record names, or
// one that stands while it runs goes before its state.
func (r *Rollout) ProgrammedReason(refusal string) string {
	reason, stopped := ReasonRolloutPending, r.Revert != nil
	switch r.State {
	case RolloutPaused:
		reason, stopped = ReasonRolloutPaused, true
	case RolloutRolledBack:
		reason, stopped = ReasonRolledBack, true
	case RolloutFailed:
		reason, stopped = ReasonRolloutFailed, true
	case RolloutPending, RolloutCanary, RolloutProgressing, RolloutComplete:
	}
	if !r.State.Terminal() && refusal != "" || stopped && r.Refused() != "" {
		return ReasonNodeNack
	}
	return reason
}

// Refused returns the code of the NACK the Rollout's record names; empty
// for any other cause, which it names by none or by one of Ruralz Control's
// own.
func (r *Rollout) Refused() string {
	if strings.HasPrefix(r.Code, "RZ-CP-") {
		return ""
	}
	return r.Code
}

// Programming answers the Programmed conditions of many Revisions from one
// read of the Clusters, and of each Cluster's Rollouts. It is valid as long
// as the view it was made of, and for one goroutine.
type Programming struct {
	v        controlstore.View
	live     Live
	clusters map[string][]string
	rollouts map[string][]Rollout
}

// NewProgramming reads the Clusters. live is what their Nodes report, nil
// for nothing.
func NewProgramming(v controlstore.View, live Live) (*Programming, error) {
	all, err := List[Cluster](v, BucketClusters, "")
	if err != nil {
		return nil, err
	}
	p := &Programming{v: v, live: live, clusters: map[string][]string{}, rollouts: map[string][]Rollout{}}
	for _, c := range all {
		p.clusters[c.Spec.Environment] = append(p.clusters[c.Spec.Environment], c.Name)
	}
	return p, nil
}

// Of returns the Programmed condition of a Revision recorded for an
// Environment: the Cluster where it stands worst says why it does not hold,
// the first in the order a promotion takes them between equals.
func (p *Programming) Of(environment string, d controlstore.Digest) (Condition, error) {
	clusters := p.clusters[environment]
	if len(clusters) == 0 {
		c := holds(ConditionProgrammed)
		c.fail(ReasonRolloutPending, "Environment "+environment+" has no Cluster")
		return c, nil
	}
	var worst Condition
	for _, cluster := range clusters {
		c, err := p.In(environment, cluster, d)
		if err != nil {
			return c, err
		}
		worst = Worse(worst, c)
	}
	return worst, nil
}

// In returns the Programmed condition of an Environment's Revision in one
// of its Clusters: whether its newest Rollout there is complete, and the
// Cluster did not go back to an earlier Revision since.
func (p *Programming) In(environment, cluster string, d controlstore.Digest) (Condition, error) {
	c := holds(ConditionProgrammed)
	all, err := p.Rollouts(cluster)
	if err != nil {
		return c, err
	}
	newest := Rollout{State: RolloutPending}
	if i := slices.IndexFunc(all, func(r Rollout) bool { return r.Digest == d }); i >= 0 {
		newest = all[i]
	}
	if newest.State == RolloutComplete {
		last := all[slices.IndexFunc(all, func(r Rollout) bool { return r.State == RolloutComplete })]
		if p.before(environment, last.Digest, d) {
			c.fail(ReasonRolledBack, "Cluster "+cluster+" went back to "+DisplayID(last.Digest))
		}
		return c, nil
	}
	refusal := Refusal(p.live, cluster, d)
	reason, message := newest.ProgrammedReason(refusal), "the Rollout to Cluster "+cluster+" is "+string(newest.State)
	switch {
	case reason != ReasonNodeNack:
	case newest.Refused() != "":
		message += ": " + newest.Reason
	default:
		message += ": a Node refuses the Revision with " + refusal
	}
	c.fail(reason, message)
	return c, nil
}

// Rollouts returns a Cluster's Rollouts, newest first, as the conditions
// are told from: the Cluster's records are read once.
func (p *Programming) Rollouts(cluster string) ([]Rollout, error) {
	if all, read := p.rollouts[cluster]; read {
		return all, nil
	}
	all, err := Rollouts(p.v, cluster)
	if err != nil {
		return nil, err
	}
	p.rollouts[cluster] = all
	return all, nil
}

// before reports whether an Environment recorded one Revision before
// another.
func (p *Programming) before(environment string, a, b controlstore.Digest) bool {
	first, ok := p.v.Revision(environment, a)
	second, both := p.v.Revision(environment, b)
	return ok && both && first.Index < second.Index
}

// DisplayID returns the display form of a Revision's digest, rev-<12 hex>.
func DisplayID(d controlstore.Digest) string { return fmt.Sprintf("rev-%x", d[:6]) }

// Conditions returns the conditions of the change a build is of: Accepted
// and ResolvedRefs from its findings, and Programmed, which a failed build
// has no Revision for.
func (p *Programming) Conditions(b Build) ([]Condition, error) {
	return conditions(b, func() (Condition, error) { return p.Of(b.Environment, b.Digest) })
}

// ConditionsIn returns the conditions of the change a build is of as they
// are in one Cluster of its Environment: Programmed tells of the Cluster's
// own Rollout alone.
func (p *Programming) ConditionsIn(cluster string, b Build) ([]Condition, error) {
	return conditions(b, func() (Condition, error) { return p.In(b.Environment, cluster, b.Digest) })
}

// conditions returns the conditions of the change a build is of, whose
// Programmed condition programmed answers once there is a Revision.
func conditions(b Build, programmed func() (Condition, error)) ([]Condition, error) {
	out, err := SpecConditions(b.Diagnostics)
	if err != nil {
		return nil, err
	}
	if b.Succeeded() {
		c, err := programmed()
		return append(out, c), err
	}
	c := holds(ConditionProgrammed)
	c.fail(ReasonRolloutPending, b.Source.Describe()+" has no Revision")
	return append(out, c), nil
}
