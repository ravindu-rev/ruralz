// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Environment is an Environment as Ruralz Control applies it: its spec and
// the source its definition came from.
type Environment struct {
	Name   string                   `json:"name"`
	Spec   v1alpha1.EnvironmentSpec `json:"spec"`
	Source Source                   `json:"source"`
	At     time.Time                `json:"at"`
	// OverlayAt is where the newest change of the source that applied
	// writes spec.overlay, for the finding about an overlay the Bundle does
	// not have; nil when the definition names none or no file holds it.
	OverlayAt *Position `json:"overlayAt,omitempty"`
	// Authors are everyone who changed the Inputs since a Revision was last
	// recorded for the Environment. They count among the authors of the
	// first Revision that is built with them.
	Authors []Author `json:"authors,omitempty"`
}

// Position is a place in a file of a source, as findings name it: lines and
// columns count from 1.
type Position struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
}

// Inputs are what a render reads of an Environment beside the Bundle.
type Inputs struct {
	// Overlay is the overlay the definition names, nil when it names none:
	// the one of the Environment's name then applies if the Bundle has it,
	// while the Bundle must have one that is named.
	Overlay   *string           `json:"overlay,omitempty"`
	Variables map[string]string `json:"variables,omitempty"`
}

// Inputs returns what a render reads of e.
func (e Environment) Inputs() Inputs {
	in := Inputs{Variables: e.Spec.Variables}
	if e.Spec.Overlay != "" || e.OverlayAt != nil {
		in.Overlay = &e.Spec.Overlay
	}
	return in
}

// Digest returns the digest of in, which a Build keeps.
func (in Inputs) Digest() (controlstore.Digest, error) {
	b, err := signed.Canonical(in)
	if err != nil {
		return controlstore.Digest{}, fmt.Errorf("fleet: the overlay and variables of an Environment: %w", err)
	}
	return controlstore.Sum(b), nil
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

// MinGateInterval is the shortest interval of an external gate (target): a
// shorter one runs as this.
const MinGateInterval = 5 * time.Second

// GateInterval returns how often an external gate's query runs: its
// interval, at least MinGateInterval.
func GateInterval(g v1alpha1.RolloutGate) time.Duration {
	return max(MinGateInterval, time.Duration(g.Interval))
}

// ExternalGates returns the external gates that hold the Cluster's Rollouts:
// those of spec.rollout.gates[], and none under all-at-once, which has no
// gate window to run them in.
func (c Cluster) ExternalGates() []v1alpha1.RolloutGate {
	if c.Strategy() != v1alpha1.RolloutStrategyCanary {
		return nil
	}
	return c.Spec.Rollout.Gates
}

// Loosened returns the names of the external gates that hold a Cluster's
// Rollouts as was and not as is, the zero spec for a deleted Cluster: no
// gate of is asks the same query as often and holds for no more values.
// Another name for a gate changes nothing about it.
func Loosened(was, is v1alpha1.ClusterSpec) []string {
	left := Cluster{Spec: is}.ExternalGates()
	var out []string
	for _, g := range (Cluster{Spec: was}).ExternalGates() {
		if !slices.ContainsFunc(left, func(h v1alpha1.RolloutGate) bool { return asStrict(h, g) }) {
			out = append(out, g.Name)
		}
	}
	return out
}

// asStrict reports whether the external gate h stops every Rollout that g
// stops.
func asStrict(h, g v1alpha1.RolloutGate) bool {
	most, least := g.Threshold.Max, g.Threshold.Min
	return h.Prometheus.Query == g.Prometheus.Query && GateInterval(h) <= GateInterval(g) &&
		(most == nil || h.Threshold.Max != nil && *h.Threshold.Max <= *most) &&
		(least == nil || h.Threshold.Min != nil && *h.Threshold.Min >= *least)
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
// the change relaxes, such as dropping requireApproval, promotion.from or an
// external gate or moving a Cluster; one that relaxes any is flagged
// security and applies only after approval.
type DefinitionChange struct {
	Kind        v1alpha1.Kind             `json:"kind"`
	Name        string                    `json:"name"`
	Environment *v1alpha1.EnvironmentSpec `json:"environment,omitempty"`
	Cluster     *v1alpha1.ClusterSpec     `json:"cluster,omitempty"`
	// OverlayAt is the Environment's.
	OverlayAt *Position `json:"overlayAt,omitempty"`
	Relaxes   []string  `json:"relaxes,omitempty"`
	// Rebuilds reports a change of an Environment's Inputs, and Authors are
	// those who changed them before without a Revision since: with the
	// authors of the change, they are the Authors of the Environment.
	Rebuilds bool     `json:"rebuilds,omitempty"`
	Authors  []Author `json:"authors,omitempty"`
	// Before is the spec an applied change to an Environment replaced, and
	// BeforeCluster that of a Cluster whose external gates it loosened, nil
	// before it applied: the commit that made the change promotes and rolls
	// out under them, never under the gates it relaxed.
	Before        *v1alpha1.EnvironmentSpec `json:"before,omitempty"`
	BeforeCluster *v1alpha1.ClusterSpec     `json:"beforeCluster,omitempty"`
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
			e := Environment{Name: c.Name, Spec: *c.Environment, Source: source, At: at.UTC(), OverlayAt: c.OverlayAt, Authors: c.Authors}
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
