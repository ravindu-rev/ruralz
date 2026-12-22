// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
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
}

// DefinitionOps returns the ops that apply changes, which source defined,
// at a time.
func DefinitionOps(changes []DefinitionChange, source Source, at time.Time) ([]controlstore.Op, error) {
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
			op, err = Put(BucketEnvironments, c.Name, Environment{Name: c.Name, Spec: *c.Environment, Source: source, At: at.UTC()}, controlstore.Cond{})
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
