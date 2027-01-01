// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package eventsource

import (
	"maps"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// shown is what a look at a source has left for those that ask from outside. Nobody
// changes it.
type shown struct {
	// cur is the consumer that counts, nil while there is none, and lag the handle for
	// what waits at its broker.
	cur *consumer
	lag emit.OptionalGauge
}

// show has the others see the source as it is.
func (s *source) show() { s.shown.Store(&shown{cur: s.cur, lag: s.metrics.Load().Lag}) }

// waiting are the handles of ruralz_ingress_lag_messages that have a value.
type waiting struct {
	mu  sync.Mutex
	set []emit.OptionalGauge
}

// Measure brings ruralz_ingress_lag_messages in line with what the brokers have said, for
// a collection of the metrics that is about to read it. A source has a value while the
// consumer that counts knows how many messages wait, and no series else, so none outlives
// its source, its consumer or its Revision. It asks no broker.
func (e *Engine) Measure() {
	e.waiting.mu.Lock()
	defer e.waiting.mu.Unlock()
	for _, g := range e.waiting.set {
		g.Clear()
	}
	clear(e.waiting.set)
	e.waiting.set = e.waiting.set[:0]
	for _, s := range e.all() {
		v := s.shown.Load()
		if n, known := s.lagOf(v.cur); known {
			v.lag.Set(n)
			e.waiting.set = append(e.waiting.set, v.lag)
		}
	}
}

// all returns the sources that there are.
func (e *Engine) all() []*source {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Collect(maps.Values(e.sources))
}

// lagOf returns how many messages wait at the broker of c, a consumer of s or nil, and
// whether anybody knows that. What goes wrong with one source is no matter of the others.
func (s *source) lagOf(c *consumer) (messages int64, known bool) {
	if c == nil {
		return 0, false
	}
	defer goroutine.Catch(func(f goroutine.Fault) {
		messages, known = 0, false
		s.log.fault(f)
	})
	return c.client.Lag()
}
