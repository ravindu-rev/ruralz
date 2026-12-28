// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package statestoretest

import (
	"context"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Trips is the clock of a request that keeps the State Store round trips a
// driver marks on it (statestore.RequestBudget.Measure).
type Trips struct {
	// Took holds how long each round trip that ended took.
	Took []time.Duration
	// Open counts the round trips on their way.
	Open int

	began time.Time
}

var _ emit.Excluder = (*Trips)(nil)

// Enter implements emit.Excluder.
func (c *Trips) Enter(now time.Time) {
	c.Open++
	c.began = now
}

// Leave implements emit.Excluder.
func (c *Trips) Leave(now time.Time) {
	c.Open--
	c.Took = append(c.Took, now.Sub(c.began))
}

// clockCases cover what a driver marks on the clock of a request
// (docs/architecture/10-observability.md "Gateway-added time"): each round
// trip the request waits for, with the time the call reports, and nothing for
// a call that is not attempted, nor anything of a driver without round trips.
func clockCases() []conformanceCase {
	return []conformanceCase{{name: "clock/round-trips", run: func(s *suite) {
		clock := &Trips{}
		rb := statestore.NewRequestBudget(2*callTimeout, 0)
		rb.Measure(clock)
		consume := func(c *statestore.Call) { s.d.Consume(context.Background(), &rb, []*statestore.Call{c}) }
		read := func(c *statestore.Call) { s.d.Read(context.Background(), &rb, []*statestore.Call{c}) }
		type trip struct {
			name string
			call *statestore.Call
			run  func(c *statestore.Call)
		}
		cached := s.fix("")
		trips := []trip{
			{"limit", gcraCall(s.name("rl"), s.digest("k"), statestore.GCRALimit{Requests: 10, Window: time.Hour * s.unit, Burst: 10}), consume},
			{"Quota", quotaCall(s.name("q"), time.Hour, 5, s.digest("k")), consume},
			{"Response Cache", lookupCall(cached.k, cached.v), read},
			{"Plugin", &statestore.Call{
				Kind: statestore.OpPluginGet, Timeout: callTimeout, Plugin: statestore.PluginState{Key: s.pluginKey("k")},
			}, read},
		}
		if needVectors(s.h) == "" {
			trips = append(trips, trip{"Semantic Cache", semanticCall(s.oneIndex(3), axis(3, 0), 0, semanticTTL), read})
		}
		for _, x := range trips {
			x.run(x.call)
			s.answered(x.name, x.call)
			switch took := clock.Took; {
			case clock.Open != 0:
				s.t.Errorf("%s: %d round trips left open", x.name, clock.Open)
			case !s.d.RoundTrips():
				if len(took) != 0 {
					s.t.Errorf("%s: a driver without round trips marked %v", x.name, took)
				}
			case len(took) != 1 || took[0] != x.call.Elapsed:
				s.t.Errorf("%s: marked %v, want one round trip of the %v the call took", x.name, took, x.call.Elapsed)
			}
			clock.Took = nil
			x.call.Timeout = 0
			x.run(x.call)
			if x.call.Err != statestore.ErrNotAttempted || clock.Open != 0 || len(clock.Took) != 0 {
				s.t.Errorf("%s without time: Err %v, marked %v with %d open, want RZ-STS-004 and no round trip", x.name, x.call.Err, clock.Took, clock.Open)
			}
			clock.Took = nil
		}
	}}}
}
