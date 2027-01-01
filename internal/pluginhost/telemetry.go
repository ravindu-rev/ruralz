// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// policyMetrics are one plugin Policy's handles of the ruralz_plugin_* families
// (docs/architecture/05-wasm-plugin-system.md "Observability"), resolved
// when its snapshot compiled; the zero value records nothing. The instance
// counts and the reserved memory are not recorded here: PublishMetrics
// sets them from the pools.
type policyMetrics struct{ m *emit.PluginMetrics }

// metricsOf returns the Plugin handles of a Policy's, none without them.
func metricsOf(m *emit.PolicyMetrics) policyMetrics {
	if m == nil {
		return policyMetrics{}
	}
	return policyMetrics{&m.Plugin}
}

// nanos returns d as a histogram value; a clock that went back is 0.
func nanos(d time.Duration) uint64 { return uint64(max(d, 0)) }

// call records a Phase call that reached the guest: its whole time and the
// host time around the guest call.
func (t policyMetrics) call(s emit.Stripe, ph phase.Phase, total, overhead time.Duration) {
	if t.m == nil {
		return
	}
	t.m.CallDuration[ph].Record(s, nanos(total))
	t.m.CallOverhead[ph].Record(s, nanos(overhead))
}

// wait records an instance wait, an unsuccessful one too.
func (t policyMetrics) wait(s emit.Stripe, d time.Duration) {
	if t.m != nil {
		t.m.PoolWait.Record(s, nanos(d))
	}
}

// failure counts a failure by its RZ code.
func (t policyMetrics) failure(s emit.Stripe, code string) {
	if t.m != nil {
		t.m.Failures.Inc(s, code)
	}
}

// guestEvent adds n to a guest event name; false when the Policy already
// counts its most names, some of them bound by its other Filters.
func (t policyMetrics) guestEvent(s emit.Stripe, name string, n uint64) bool {
	return t.m == nil || t.m.GuestEvents.Add(s, name, n)
}

// guestLog counts one guest log line by its emit.GuestLog* result.
func (t policyMetrics) guestLog(s emit.Stripe, result int) {
	if t.m != nil {
		t.m.GuestLogs[result].Add(s, 1)
	}
}

// gaugeValue is what one pool adds to a gauge.
type gaugeValue struct {
	g emit.Gauge
	n int64
}

// PublishMetrics sets the gauges that show what the pools hold now: the
// idle and busy instances of each Policy, over every pool a live snapshot
// of it holds, so a swap shows the replaced pool beside its successor, and
// the linear memory each Plugin's instances reserve. The metric registry
// calls it before each collection, so no guest call pays for them.
func (e *Engine) PublishMetrics() {
	e.publishMu.Lock()
	defer e.publishMu.Unlock()
	e.mu.Lock()
	pools := make([]*pool, 0, len(e.pools))
	for _, p := range e.pools {
		pools = append(pools, p)
	}
	e.mu.Unlock()
	var values []gaugeValue
	for _, p := range pools {
		values = p.appendGauges(values)
	}
	// Policies and Plugins that folded share one label set, so every gauge
	// restarts from 0, those set last time included, and the pools add up.
	for _, g := range e.published {
		g.Set(0)
	}
	e.published = e.published[:0]
	for _, v := range values {
		v.g.Set(0)
		e.published = append(e.published, v.g)
	}
	for _, v := range values {
		v.g.Add(0, v.n)
	}
}

// appendGauges appends what p adds to the gauges of the Policies that hold
// it. Several Filters of one Policy hold a pool once. A pool that Policies
// of several Plugins share reserves its memory once, under the first of
// their names, so the Plugins add up to the Node's reserved memory.
func (p *pool) appendGauges(out []gaugeValue) []gaugeValue {
	p.mu.Lock()
	defer p.mu.Unlock()
	idle, busy := int64(len(p.idle)), int64(p.busy)
	if p.pw != nil {
		// An instance is busy as long as a request has a context there.
		idle = int64(len(p.pw.all)) - busy
	}
	var owner *binding
	for i, b := range p.holders {
		if b.tel.m == nil {
			continue
		}
		if owner == nil || b.plugin <= owner.plugin {
			owner = b
		}
		if slices.ContainsFunc(p.holders[i+1:], func(o *binding) bool { return o.policy == b.policy && o.tel.m != nil }) {
			continue
		}
		out = append(out, gaugeValue{b.tel.m.Instances[emit.PluginIdle], idle}, gaugeValue{b.tel.m.Instances[emit.PluginBusy], busy})
	}
	if owner != nil {
		out = append(out, gaugeValue{owner.tel.m.MemoryReserved, int64(p.total) * p.memBytes})
	}
	return out
}
