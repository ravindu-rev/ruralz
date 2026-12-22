// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Environment is an Environment as Ruralz Control applies it: its spec and
// the source its definition came from.
type Environment struct {
	Name   string                   `json:"name"`
	Spec   v1alpha1.EnvironmentSpec `json:"spec"`
	Source Source                   `json:"source"`
	At     time.Time                `json:"at"`
	// Authors are everyone who changed the Inputs since a Revision was last
	// recorded for the Environment. They count among the authors of the
	// first Revision that is built with them.
	Authors []Author `json:"authors,omitempty"`
}

// Inputs returns the part of the spec a render reads beside the Bundle: the
// overlay, by default the one of the Environment's name, and the variables.
func (e Environment) Inputs() v1alpha1.EnvironmentSpec {
	return v1alpha1.EnvironmentSpec{Overlay: cmp.Or(e.Spec.Overlay, e.Name), Variables: e.Spec.Variables}
}

// From returns the Environment a commit completes first, empty for none.
func (e Environment) From() string {
	if e.Spec.Promotion == nil {
		return ""
	}
	return e.Spec.Promotion.From
}

// RequiresApproval reports whether promotions wait for an approver.
func (e Environment) RequiresApproval() bool {
	return e.Spec.Promotion != nil && e.Spec.Promotion.RequireApproval != nil && *e.Spec.Promotion.RequireApproval
}

// Cluster is a Cluster as Ruralz Control applies it.
type Cluster struct {
	Name   string               `json:"name"`
	Spec   v1alpha1.ClusterSpec `json:"spec"`
	Source Source               `json:"source"`
	At     time.Time            `json:"at"`
}

// Defaults of Cluster.spec.rollout
// (docs/architecture/02-configuration-model.md "Cluster").
const (
	DefaultCanaryPercent = 10
	DefaultCanaryBake    = 15 * time.Minute
)

// Strategy returns the Rollout strategy, all-at-once by default.
func (c Cluster) Strategy() v1alpha1.RolloutStrategy {
	if c.Spec.Rollout == nil || c.Spec.Rollout.Strategy == nil {
		return v1alpha1.RolloutStrategyAllAtOnce
	}
	return *c.Spec.Rollout.Strategy
}

// CanaryPercent returns the share of Nodes in the canary step.
func (c Cluster) CanaryPercent() int {
	if c.Spec.Rollout == nil || c.Spec.Rollout.Canary == nil || c.Spec.Rollout.Canary.Percent == nil {
		return DefaultCanaryPercent
	}
	return int(*c.Spec.Rollout.Canary.Percent)
}

// CanaryBake returns how long the canary runs before the Rollout
// progresses.
func (c Cluster) CanaryBake() time.Duration {
	if c.Spec.Rollout == nil || c.Spec.Rollout.Canary == nil || c.Spec.Rollout.Canary.Bake == nil {
		return DefaultCanaryBake
	}
	return time.Duration(*c.Spec.Rollout.Canary.Bake)
}

// AutoRollback reports whether a failing Rollout re-delivers the previous
// Revision, the default, rather than pause.
func (c Cluster) AutoRollback() bool {
	return c.Spec.Rollout == nil || c.Spec.Rollout.AutoRollback == nil || *c.Spec.Rollout.AutoRollback
}

// ClustersOf returns the Clusters of an Environment in lexical order, the
// order a promotion takes them in.
func ClustersOf(v controlstore.View, environment string) ([]Cluster, error) {
	all, err := List[Cluster](v, BucketClusters, "")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(c Cluster) bool { return c.Spec.Environment != environment }), nil
}

// DefinitionChange is one change to an Environment or a Cluster: its new
// spec, or its deletion when neither spec is set. Relaxes names the gates
// the change relaxes, such as dropping requireApproval or promotion.from or
// moving a Cluster; one that relaxes any is flagged security and applies
// only after approval.
type DefinitionChange struct {
	Kind        v1alpha1.Kind             `json:"kind"`
	Name        string                    `json:"name"`
	Environment *v1alpha1.EnvironmentSpec `json:"environment,omitempty"`
	Cluster     *v1alpha1.ClusterSpec     `json:"cluster,omitempty"`
	Relaxes     []string                  `json:"relaxes,omitempty"`
	// Rebuilds reports a change of an Environment's Inputs, and Authors are
	// those who changed them before without a Revision since: with the
	// authors of the change, they are the Authors of the Environment.
	Rebuilds bool     `json:"rebuilds,omitempty"`
	Authors  []Author `json:"authors,omitempty"`
	// Before is the spec an applied change to an Environment replaced,
	// nil before it applied: the commit that made the change promotes
	// under it, never under the gates it relaxed.
	Before *v1alpha1.EnvironmentSpec `json:"before,omitempty"`
}

// Definitions is how the Environments and Clusters of one kind of source
// stand: the newest change that was read, and how much of it applies.
type Definitions struct {
	// Source is the newest change, and At when it was read.
	Source Source    `json:"source"`
	At     time.Time `json:"at"`
	// InForce is the Ref of the newest change that is in force whole, from
	// which the authors of a later one count; empty before the first.
	InForce string `json:"inForce,omitempty"`
	// Held is the digest of the changes that wait for approval, and
	// Promotion the ID of the promotion that holds them: the same change is
	// never queued twice, not even when it was rejected.
	Held      controlstore.Digest `json:"held,omitzero"`
	Promotion string              `json:"promotion,omitempty"`
	// Code is the first error's RZ code of a change that applies nothing,
	// and Diagnostics its findings, as ruralz bundle validate --output json
	// prints them.
	Code        string          `json:"code,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics,omitempty"`
}

// DefinitionsOf returns the Definitions of a kind of source, with its
// modify index for a precondition; the zero record when there is none.
func DefinitionsOf(v controlstore.View, kind SourceKind) (Definitions, uint64, error) {
	d, index, _, err := Get[Definitions](v, BucketDefinitions, string(kind))
	return d, index, err
}

// maxDefinitionAuthors is MaxAuthors for the authors an Environment's record
// names: a definitions promotion of many Environments applies in one entry of
// the Control Store.
const maxDefinitionAuthors = 8

// DefinitionOps returns the ops that apply changes, which source defined,
// at a time, one per change. The Source of a record names no authors: those
// decide who may approve the change, which the promotion's record says, and
// who may approve what an Environment's next build makes of it, which its
// Authors say.
func DefinitionOps(changes []DefinitionChange, source Source, at time.Time) ([]controlstore.Op, error) {
	authors := source.Authors
	source.Authors = nil
	ops := make([]controlstore.Op, 0, len(changes))
	for _, c := range changes {
		var op controlstore.Op
		var err error
		switch {
		case c.Kind == v1alpha1.KindEnvironment && c.Cluster == nil && c.Environment == nil:
			op = controlstore.Delete{Bucket: BucketEnvironments, Key: c.Name}
		case c.Kind == v1alpha1.KindCluster && c.Cluster == nil && c.Environment == nil:
			op = controlstore.Delete{Bucket: BucketClusters, Key: c.Name}
		case c.Kind == v1alpha1.KindEnvironment && c.Environment != nil && c.Cluster == nil:
			e := Environment{Name: c.Name, Spec: *c.Environment, Source: source, At: at.UTC(), Authors: c.Authors}
			if c.Rebuilds {
				e.Authors = slices.Concat(authors, c.Authors)
			}
			e.Authors = bounded(e.Authors, maxDefinitionAuthors)
			op, err = Put(BucketEnvironments, c.Name, e, controlstore.Cond{})
		case c.Kind == v1alpha1.KindCluster && c.Cluster != nil && c.Environment == nil:
			op, err = Put(BucketClusters, c.Name, Cluster{Name: c.Name, Spec: *c.Cluster, Source: source, At: at.UTC()}, controlstore.Cond{})
		default:
			err = fmt.Errorf("fleet: a definition change of kind %q names no spec of its kind", c.Kind)
		}
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, nil
}
