// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

// ClusterSpec is the spec of a Cluster. Planned (M2).
type ClusterSpec struct {
	// Environment is the metadata.name of the Cluster's Environment.
	// +ruralz:required
	// +ruralz:ref=Environment
	Environment string `json:"environment"`
	// Region is the Cluster's Region.
	Region string `json:"region,omitempty"`
	// Rollout configures how Revisions reach the Cluster.
	Rollout *ClusterRollout `json:"rollout,omitempty"`
}

// RolloutStrategy is how a Rollout reaches a Cluster's Nodes.
type RolloutStrategy string

// Rollout strategies.
const (
	// RolloutStrategyAllAtOnce delivers to every Node at once.
	RolloutStrategyAllAtOnce RolloutStrategy = "all-at-once"
	// RolloutStrategyCanary delivers to a percentage of Nodes first.
	RolloutStrategyCanary RolloutStrategy = "canary"
)

// ClusterRollout configures Rollouts to a Cluster.
type ClusterRollout struct {
	// Strategy is all-at-once or canary.
	Strategy *RolloutStrategy `json:"strategy,omitempty"`
	// Canary configures the canary step.
	Canary *Canary `json:"canary,omitempty"`
	// AutoRollback ends a failing Rollout in rolled-back; when false it enters paused.
	AutoRollback *bool `json:"autoRollback,omitempty"`
	// Gates are external gates, evaluated with the canary and batch gates against the Prometheus store the process configuration of Ruralz Control names.
	// +ruralz:list=map,key=name
	// +ruralz:since=1
	Gates []RolloutGate `json:"gates,omitempty"`
}

// Canary configures the canary step of a Rollout.
type Canary struct {
	// Percent is the share of Nodes in the canary step.
	// +ruralz:minimum=0
	// +ruralz:maximum=100
	Percent *int32 `json:"percent,omitempty"`
	// Bake is how long the canary runs before the Rollout progresses.
	Bake *Duration `json:"bake,omitempty"`
}

// RolloutGate is an external gate of a Rollout: it holds while the value of
// a Prometheus query stays within a threshold.
type RolloutGate struct {
	// Name identifies the gate; it is not empty.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=1
	Name string `json:"name"`
	// Prometheus is the query the gate evaluates.
	// +ruralz:required
	// +ruralz:since=1
	Prometheus PrometheusQuery `json:"prometheus"`
	// Threshold bounds the query's value: exactly one of max and min.
	// +ruralz:required
	// +ruralz:since=1
	Threshold GateThreshold `json:"threshold"`
	// Interval is how often the query runs while a gate window is open; less than 5s runs it every 5s.
	// +ruralz:required
	// +ruralz:since=1
	Interval Duration `json:"interval"`
}

// PrometheusQuery is an instant query of a Prometheus HTTP API.
type PrometheusQuery struct {
	// Query is a PromQL expression that returns one value; it is not empty.
	// +ruralz:required
	// +ruralz:minLength=1
	// +ruralz:since=1
	Query string `json:"query"`
}

// GateThreshold bounds the value of an external gate: exactly one of max
// and min.
// +ruralz:exactlyOneOf=max,min
type GateThreshold struct {
	// Max is the highest value at which the gate holds.
	// +ruralz:since=1
	Max *float64 `json:"max,omitempty"`
	// Min is the lowest value at which the gate holds.
	// +ruralz:since=1
	Min *float64 `json:"min,omitempty"`
}
