// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"fmt"
	"maps"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// The result values of ruralz_control_enrollments_total.
const (
	resultIssued   = "issued"
	resultRejected = "rejected"
	resultRevoked  = "revoked"
)

// The kind values of ruralz_control_nacks_total.
const (
	nackDeterministic = "deterministic"
	nackTransient     = "transient"
)

// meters are the Control Stream's series
// (docs/architecture/10-observability.md "Control plane observability").
type meters struct {
	accepted, reconnected, aggregates emit.Counter
	enrollments                       map[string]emit.Counter
	// ofRelays counts what the leader dropped of regional relays, by kind.
	ofRelays map[string]emit.Counter
	nacks    *aggregate.Named
}

// newMeters resolves the handles. The registry reads s's gauges at each
// collection.
func newMeters(reg *aggregate.Registry, s *Service) (*meters, error) {
	m := &meters{enrollments: map[string]emit.Counter{}, ofRelays: map[string]emit.Counter{}}
	var err error
	if m.accepted, err = reg.Counter(catalog.ControlStreamReconnectsTotal, "accepted"); err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	if m.reconnected, err = reg.Counter(catalog.ControlStreamReconnectsTotal, "shed"); err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	if m.aggregates, err = reg.Counter(catalog.ControlHeartbeatAggregatesDroppedTotal); err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	for _, result := range []string{resultIssued, resultRejected, resultRevoked} {
		if m.enrollments[result], err = reg.Counter(catalog.ControlEnrollmentsTotal, result); err != nil {
			return nil, fmt.Errorf("stream: %w", err)
		}
	}
	for _, kind := range catalog.FeedDropKinds() {
		if m.ofRelays[kind], err = reg.Counter(catalog.ControlFeedDroppedTotal, kind); err != nil {
			return nil, fmt.Errorf("stream: %w", err)
		}
	}
	if m.nacks, err = reg.Named(catalog.ControlNacksTotal, catalog.Counter); err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	connected, err := reg.Named(catalog.ControlConnectedNodes, catalog.Gauge)
	if err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	if err := connected.Read(func(set func(v int64, values ...string)) {
		for cluster, n := range s.connected() {
			set(int64(n), cluster)
		}
	}); err != nil {
		return nil, fmt.Errorf("stream: %w", err)
	}
	return m, nil
}

// connected returns how many streams this replica holds of each Cluster,
// zero for a defined Cluster without one.
func (s *Service) connected() map[string]int {
	out := s.local.clusterCounts()
	if defined := s.defined.Load(); defined != nil {
		for c := range *defined {
			out[c] += 0
		}
	}
	return out
}

// admitted counts a stream that opened, and shed one that was told to come
// back later.
func (m *meters) admitted() { m.accepted.Add(0, 1) }
func (m *meters) shed()     { m.reconnected.Add(0, 1) }

// dropped counts a heartbeat aggregate that reached no leader.
func (m *meters) dropped() { m.aggregates.Add(0, 1) }

// dropOfRelay counts a thing of a kind that the leader did not take from a
// regional relay.
func (m *meters) dropOfRelay(kind string) { m.ofRelays[kind].Add(0, 1) }

// enrolled counts n enrollments that ended with a result.
func (m *meters) enrolled(result string, n uint64) { m.enrollments[result].Add(0, n) }

// nack counts a NACK of a Cluster's Node.
func (m *meters) nack(cluster, code string, deterministic bool) {
	kind := nackTransient
	if deterministic {
		kind = nackDeterministic
	}
	m.nacks.Add(1, cluster, kind, code)
}

// prepare makes the label sets the alert on tampering reads exist at 0 for
// every defined Cluster, before a first NACK, and drops those of a Cluster
// that is gone.
func (m *meters) prepare(defined map[string]struct{}) {
	m.nacks.Keep(func(values []string) bool {
		_, ok := defined[values[0]]
		return ok
	})
	for _, cluster := range slices.Sorted(maps.Keys(defined)) {
		for _, kind := range catalog.NackKinds() {
			m.nacks.Ensure(cluster, kind, codeDigest)
		}
	}
}

// definedIn returns the names of the Clusters defined in a view.
func definedIn(v controlstore.View) map[string]struct{} {
	out := map[string]struct{}{}
	v.Records(fleet.BucketClusters, "", func(r controlstore.Record) bool {
		out[r.Key] = struct{}{}
		return true
	})
	return out
}
