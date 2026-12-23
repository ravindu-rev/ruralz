// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// meter records the leader's Rollout and Drift series
// (docs/architecture/10-observability.md "Control plane observability"):
// each names a Cluster, exists from the first sweep of a term on and goes
// once the Cluster's definition does. The replica starts them anew for each
// term before the engine leads. One without a registry records nothing.
type meter struct {
	on                                            bool
	rollouts, states, durations                   *aggregate.Named
	drift, quarantined, nodes, divergence, skewed *aggregate.Named
}

// newMeter returns the recorder of a registry's families, one that records
// nothing for a nil registry.
func newMeter(reg *aggregate.Registry) (*meter, error) {
	m := &meter{on: reg != nil}
	if reg == nil {
		return m, nil
	}
	for _, f := range []struct {
		to   **aggregate.Named
		name string
		kind catalog.Kind
	}{
		{&m.rollouts, catalog.ControlRolloutsTotal, catalog.Counter},
		{&m.states, catalog.ControlRolloutStateInfo, catalog.Gauge},
		{&m.durations, catalog.ControlRolloutDurationSeconds, catalog.Histogram},
		{&m.drift, catalog.ControlDriftNodes, catalog.Gauge},
		{&m.quarantined, catalog.ControlQuarantinedNodes, catalog.Gauge},
		{&m.nodes, catalog.ControlClusterNodes, catalog.Gauge},
		{&m.divergence, catalog.ControlGitDivergenceSeconds, catalog.Gauge},
		{&m.skewed, catalog.ControlSchemaSkewNodes, catalog.Gauge},
	} {
		n, err := reg.Named(f.name, f.kind)
		if err != nil {
			return nil, fmt.Errorf("rollout: %w", err)
		}
		*f.to = n
	}
	return m, nil
}

// families returns every family.
func (m *meter) families() []*aggregate.Named {
	return []*aggregate.Named{m.rollouts, m.states, m.durations, m.drift, m.quarantined, m.nodes, m.divergence, m.skewed}
}

// moved shows the state a Rollout reached, counts one that ended and times
// one that completed, from its first batch on.
func (m *meter) moved(before, r fleet.Rollout) {
	if !m.on || before.State == r.State {
		return
	}
	m.state(r.Cluster, r.State)
	if !r.State.Terminal() {
		return
	}
	m.rollouts.Add(1, r.Cluster, string(r.State))
	if r.State == fleet.RolloutComplete && !r.StartedAt.IsZero() {
		took := max(0, r.UpdatedAt.Sub(r.StartedAt))
		m.durations.Record(uint64(took), r.Cluster, string(r.Strategy), sizeClass(r.Members))
	}
}

// sizeClass returns the size class of a Rollout to n Nodes.
func sizeClass(n int) string {
	classes := catalog.RolloutSizeClasses()
	switch {
	case n <= 100:
		return classes[0]
	case n <= 1000:
		return classes[1]
	default:
		return classes[2]
	}
}

// state shows the state of a Cluster's current Rollout, none for an empty
// one.
func (m *meter) state(cluster string, s fleet.RolloutState) {
	m.states.Keep(func(v []string) bool { return v[0] != cluster || v[1] == string(s) })
	if s != None {
		m.states.Set(1, cluster, string(s))
	}
}

// measure brings the leader's gauges up to what the sweep found, creates
// the counters the alert rules read at 0, and drops the series of every
// Cluster that is not defined.
func (t *Term) measure(ctx context.Context) error {
	m := t.e.met
	if !m.on {
		return nil
	}
	for _, f := range m.families() {
		f.Keep(func(v []string) bool { return t.st.clusters.get(v[0]) != nil })
	}
	for _, c := range t.st.clusters.all() {
		if err := t.measureCluster(ctx, m, c.key); err != nil {
			return err
		}
	}
	return nil
}

// measureCluster sets the series of one Cluster.
func (t *Term) measureCluster(ctx context.Context, m *meter, cluster string) error {
	for _, s := range catalog.RolloutStates() {
		if fleet.RolloutState(s).Terminal() {
			m.rollouts.Ensure(cluster, s)
		}
	}
	// The objective on how long a Rollout takes counts these alone.
	m.durations.Ensure(cluster, string(v1alpha1.RolloutStrategyAllAtOnce), sizeClass(0))
	state := None
	if all := t.st.rolloutsOf(cluster); len(all) > 0 {
		state = all[0].rec.State
	}
	if a := t.st.active(cluster); a != nil {
		state = a.rec.State
	}
	m.state(cluster, state)
	if n := t.st.counts.get(cluster); n != nil {
		m.nodes.Set(int64(n.rec.Count), cluster)
	} else {
		// A count that is withheld is none, never zero.
		m.nodes.Keep(func(v []string) bool { return v[0] != cluster })
	}
	age := time.Duration(0)
	if d := t.diverged(cluster); d != nil {
		age = max(0, t.now.Sub(d.since))
	}
	m.divergence.Set(int64(age/time.Second), cluster)
	return t.measureNodes(ctx, m, cluster)
}

// measureNodes counts the Nodes of a Cluster that show Drift, are held in
// quarantine or serve too low a schema level.
func (t *Term) measureNodes(ctx context.Context, m *meter, cluster string) error {
	owes, err := t.owes(ctx, cluster)
	if err != nil {
		return err
	}
	skewed, err := t.skewed(cluster)
	if err != nil {
		return err
	}
	m.skewed.Set(int64(len(skewed)), cluster)
	kinds := map[DriftKind]int64{}
	for _, d := range t.nodeDrift(cluster, owes) {
		kinds[d.Kind]++
	}
	for _, k := range []DriftKind{DriftLaggard, DriftLKG, DriftTampering} {
		m.drift.Set(kinds[k], cluster, string(k))
	}
	held := int64(0)
	for _, q := range t.st.quarantines.under(cluster) {
		if q.rec.Holds(t.st.epoch, owes(q.rec.NodeID).seq) {
			held++
		}
	}
	m.quarantined.Set(held, cluster)
	return nil
}
