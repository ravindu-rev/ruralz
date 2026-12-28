// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"sync"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// shared is an Upstream that several runtimes serve, one for each candidate
// of an ai Upstream (Config.Runtime). Its gauges have one series each, so
// every one of them holds the sum of what the runtimes set: the candidates
// whose breaker is open, or the connections to all of them
// (docs/architecture/10-observability.md "Ruralz Gateway metrics").
type shared struct {
	// refs counts the runtimes; guarded by Manager.mu.
	refs int
	// sums are in the order of gaugesOf.
	sums []*sum
}

// newShared returns the shared gauges of one Upstream, which no runtime has
// yet.
func newShared() *shared {
	s := &shared{}
	for range gaugesOf(&emit.UpstreamMetrics{}) {
		s.sums = append(s.sums, &sum{})
	}
	return s
}

// use makes m, the handles of a newly activated snapshot, those the sums go
// to, and sets them.
func (s *shared) use(m *emit.UpstreamMetrics) {
	for i, g := range gaugesOf(m) {
		s.sums[i].use(*g)
	}
}

// parts returns what one more runtime adds to s, nothing before it joins.
func (s *shared) parts() []*part {
	out := make([]*part, len(s.sums))
	for i := range s.sums {
		out[i] = &part{s: s.sums[i], left: true}
	}
	return out
}

// partsOf returns a copy of m whose gauges are parts.
func partsOf(m *emit.UpstreamMetrics, parts []*part) *emit.UpstreamMetrics {
	out := *m
	for i, g := range gaugesOf(&out) {
		*g = parts[i]
	}
	return &out
}

// gaugesOf returns the gauges of m, always in the same order.
func gaugesOf(m *emit.UpstreamMetrics) []*emit.Gauge {
	out := []*emit.Gauge{&m.HealthyEndpoints}
	for i := range m.BreakerState {
		out = append(out, &m.BreakerState[i])
	}
	for i := range m.Degraded {
		out = append(out, &m.Degraded[i])
	}
	for i := range m.PoolConnections {
		out = append(out, &m.PoolConnections[i])
	}
	return out
}

// sum is one gauge of a shared Upstream.
type sum struct {
	mu    sync.Mutex
	g     emit.Gauge
	total int64
}

// use makes g the series that shows the sum, and sets it.
func (s *sum) use(g emit.Gauge) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.g = g
	g.Set(s.total)
}

// part is what one runtime adds to a sum. It is the emit.Gauge the runtime
// writes for as long as it lives.
type part struct {
	s *sum
	// v and left are guarded by the mutex of s. A runtime that left writes
	// nothing until it joins again.
	v    int64
	left bool
}

var _ emit.Gauge = (*part)(nil)

// Set implements emit.Gauge.
func (p *part) Set(v int64) {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	p.move(v)
}

// Add implements emit.Gauge.
func (p *part) Add(_ emit.Stripe, d int64) {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	p.move(p.v + d)
}

// move makes v the part, with the mutex of the sum held.
func (p *part) move(v int64) {
	if p.left {
		return
	}
	p.s.total += v - p.v
	p.v = v
	if p.s.g != nil {
		p.s.g.Set(p.s.total)
	}
}

// join lets the runtime write its part.
func (p *part) join() {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	p.left = false
}

// leave takes the part out of the sum.
func (p *part) leave() {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	p.move(0)
	p.left = true
}
