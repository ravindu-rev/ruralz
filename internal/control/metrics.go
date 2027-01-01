// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"fmt"
	"strconv"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/control/conversion"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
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
	commit  emit.Histogram
	// connectionsRefused count the connections closed at the ceiling of each
	// port that has one.
	connectionsRefused map[int]emit.Counter
	// conversions are those of the conversion webhook.
	conversions *conversion.Metrics
}

// newMetrics resolves the handles.
func newMetrics(reg *aggregate.Registry) (metrics, error) {
	m := metrics{reg: reg, connectionsRefused: map[int]emit.Counter{}}
	var err error
	if m.applied, err = reg.Counter(catalog.ControlConfigReloadsTotal, "applied"); err != nil {
		return metrics{}, fmt.Errorf("control: %w", err)
	}
	if m.refused, err = reg.Counter(catalog.ControlConfigReloadsTotal, "refused"); err != nil {
		return metrics{}, fmt.Errorf("control: %w", err)
	}
	if m.commit, err = reg.Histogram(catalog.ControlRaftCommitDurationSeconds); err != nil {
		return metrics{}, fmt.Errorf("control: %w", err)
	}
	if m.conversions, err = conversion.NewMetrics(reg); err != nil {
		return metrics{}, fmt.Errorf("control: %w", err)
	}
	for _, port := range []int{PortAPI, PortStream, PortPeer, PortAdmin} {
		if m.connectionsRefused[port], err = reg.Counter(catalog.ControlConnectionsRefusedTotal, strconv.Itoa(port)); err != nil {
			return metrics{}, fmt.Errorf("control: %w", err)
		}
	}
	return m, nil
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
	if err := m.reg.GaugeFunc(catalog.ControlLeaderContactAgeSeconds, nil, s.LeaderContactAgeSeconds); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return nil
}

// watchRetirement sets ruralz_control_retired_info to 1 once the replica
// stopped serving because its deployment is retired.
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
