// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package discovery

import (
	"fmt"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// reporter is the part every Provider shares: its discovery_stale state,
// reported on the Node gauge under a holder of its own, and on the
// Upstream gauge once the snapshot it serves is active.
type reporter struct {
	holder string // the discovery_stale source on the Node gauge
	status emit.NodeStatus

	// mu guards the fields below; it is never held across a lookup, so
	// activation (SetMetrics) and teardown (Close) do not wait for DNS or
	// the Kubernetes API.
	mu      sync.Mutex
	metrics *emit.UpstreamMetrics // nil: the Provider writes no Upstream gauge
	prev    *reporter             // of the Provider that published Options.Previous, until activation
	stale   bool
	closed  bool
}

// attach sets r up for the Upstream of o. The address of r tells
// coexisting Providers of one Upstream apart for as long as both live,
// without package state.
func (r *reporter) attach(o *Options) {
	r.holder = fmt.Sprintf("%s#%p", o.Upstream, r)
	r.status = o.Status
	r.metrics = o.Metrics
	if o.Previous != nil && o.Previous.owner != r {
		r.prev = o.Previous.owner
	}
}

// SetMetrics switches the Upstream handles to those of a newly activated
// snapshot and sets its discovery_stale gauge to the current state
// (enumerated label values exist at 0 from the start). The first call
// also stops the Provider this one replaces (Options.Previous) from
// writing the gauge: the Upstream has one series, which the activated
// Provider owns. A closed Provider ignores the call.
func (r *reporter) SetMetrics(m *emit.UpstreamMetrics) {
	r.mu.Lock()
	prev := r.prev
	r.prev = nil
	r.mu.Unlock()
	// The replaced Provider stops first, so none of its reports can land
	// after the state this one sets below.
	if prev != nil {
		prev.supersede()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.metrics = m
	r.reportGauge(r.stale)
}

// supersede stops r from writing the Upstream gauge: the Provider that
// replaced it was activated and owns the series now. r keeps holding its
// own Node reason until it recovers or closes.
func (r *reporter) supersede() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metrics = nil
}

// close clears the discovery_stale Node reason r holds and stops it from
// raising it again; it reports whether r was open. It leaves the Upstream
// gauge alone: the series belongs to the Provider that replaced this one
// (its SetMetrics sets it), or ends with the snapshot's label sets
// (Binding.Release).
func (r *reporter) close() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.closed = true
	if r.stale && r.status != nil {
		r.status.SetDegraded(catalog.ReasonDiscoveryStale, r.holder, false)
	}
	r.stale = false
	r.metrics = nil
	r.prev = nil
	return true
}

// isClosed reports whether close ran.
func (r *reporter) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// setStaleLocked raises or clears discovery_stale on the Node gauge,
// under r's own holder, and on the Upstream gauge when r has handles,
// whenever its state changes; r.mu is held, so reports never reorder.
func (r *reporter) setStaleLocked(on bool) {
	if on == r.stale {
		return
	}
	r.stale = on
	if r.status != nil {
		r.status.SetDegraded(catalog.ReasonDiscoveryStale, r.holder, on)
	}
	r.reportGauge(on)
}

// reportGauge sets ruralz_upstream_degraded_info{reason="discovery_stale"}
// when r has handles; r.mu is held.
func (r *reporter) reportGauge(on bool) {
	m := r.metrics
	if m == nil || m.Degraded[emit.UpDegradedDiscoveryStale] == nil {
		return
	}
	var v int64
	if on {
		v = 1
	}
	m.Degraded[emit.UpDegradedDiscoveryStale].Set(v)
}
