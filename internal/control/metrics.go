// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"fmt"
	"strconv"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
	"github.com/ravindu-rev/ruralz/internal/portlimit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// metrics are a replica's own series (docs/architecture/10-observability.md
// "Control plane observability").
type metrics struct {
	reg     *aggregate.Registry
	applied emit.Counter
	refused emit.Counter
	// commit times the commits of a Control Store, which a relay has none of.
	commit emit.Histogram
	// connectionsRefused count the connections closed at the ceiling of each
	// port that has one.
	connectionsRefused map[int]emit.Counter
	// conversions are those of the conversion webhook, nil on a relay.
	conversions *conversion.Metrics
}

// newMetrics resolves the handles of a process that opens ports.
func newMetrics(reg *aggregate.Registry, ports []int) (metrics, error) {
	m := metrics{reg: reg, connectionsRefused: map[int]emit.Counter{}}
	var err error
	if m.applied, err = reg.Counter(catalog.ControlConfigReloadsTotal, "applied"); err != nil {
		return metrics{}, fmt.Errorf("control: %w", err)
	}
	if m.refused, err = reg.Counter(catalog.ControlConfigReloadsTotal, "refused"); err != nil {
		return metrics{}, fmt.Errorf("control: %w", err)
	}
	for _, port := range ports {
		if m.connectionsRefused[port], err = reg.Counter(catalog.ControlConnectionsRefusedTotal, strconv.Itoa(port)); err != nil {
			return metrics{}, fmt.Errorf("control: %w", err)
		}
	}
	return m, nil
}

// ofReplica resolves the handles that only a replica has.
func (m *metrics) ofReplica() error {
	var err error
	if m.commit, err = m.reg.Histogram(catalog.ControlRaftCommitDurationSeconds); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	if m.conversions, err = conversion.NewMetrics(m.reg); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return nil
}

// setDigest sets ruralz_control_config_info to the applied file's digest.
func (m metrics) setDigest(digest string) error {
	if err := m.reg.SetInfo(catalog.ControlConfigInfo, digest); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return nil
}

// watchConnections reads the open connections of the ports at collection.
func (m metrics) watchConnections(ports map[int]*portlimit.Listener) error {
	for port, ln := range ports {
		if err := m.reg.GaugeFunc(catalog.ControlConnections, []string{strconv.Itoa(port)}, ln.Open); err != nil {
			return fmt.Errorf("control: %w", err)
		}
	}
	return nil
}

// watchStore reads the leader and staleness gauges from the Control Store
// at collection: ruralz_control_leader_info is 1 while this replica
// leads, and ruralz_control_leader_contact_age_seconds its leader contact
// age in whole seconds, 0 while it leads.
func (m metrics) watchStore(s controlstore.Replica) error {
	if err := m.reg.GaugeFunc(catalog.ControlLeaderInfo, nil, s.LeaderInfo); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return m.watchAge(s)
}

// watchAge reads the staleness gauge alone, as on a relay, where the age is that
// of its state.
func (m metrics) watchAge(s controlstore.Replica) error {
	if err := m.reg.GaugeFunc(catalog.ControlLeaderContactAgeSeconds, nil, s.LeaderContactAgeSeconds); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return nil
}

// watchRelays reads at collection how many regional relays the replica feeds, and
// on the leader how many of those on record do not report.
func (m metrics) watchRelays(fed, silent func() int64) error {
	if err := m.reg.GaugeFunc(catalog.ControlFeedRelays, nil, fed); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	if err := m.reg.GaugeFunc(catalog.ControlFeedSilentRelays, nil, silent); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return nil
}

// watchFeed counts at collection how often a relay took the whole state, by the
// reason.
func (m metrics) watchFeed(wholes func(feed.WholeReason) int64) error {
	counters, counted := map[feed.WholeReason]emit.Counter{}, map[feed.WholeReason]int64{}
	for _, reason := range feed.WholeReasons() {
		c, err := m.reg.Counter(catalog.ControlFeedStatesTotal, string(reason))
		if err != nil {
			return fmt.Errorf("control: %w", err)
		}
		counters[reason] = c
	}
	m.reg.OnCollect(func() {
		for reason, c := range counters {
			n := wholes(reason)
			c.Add(0, uint64(n-counted[reason])) //nolint:gosec // G115: the count of the whole states only grows.
			counted[reason] = n
		}
	})
	return nil
}

// watchRetirement sets ruralz_control_retired_info to 1 once the replica, or the
// relay, stopped serving because its deployment is retired.
func (m metrics) watchRetirement(over *atomic.Bool) error {
	if err := m.reg.GaugeFunc(catalog.ControlRetiredInfo, nil, func() int64 {
		if over.Load() {
			return 1
		}
		return 0
	}); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return nil
}
