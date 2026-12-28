// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Apart implements snapshot.Call. The exchange is as synthetic as that of a
// Response Cache replay, a request without a client that no forwarding field
// speaks of (docs/architecture/03-data-plane.md "Upstream layer"), so what the
// legs of it open belongs to nobody. It has the request's deadline, since the
// request waits for it, and marks its Upstream I/O and what its Policies wait for
// on the request's timer.
func (c *call) Apart(ctx context.Context) (*snapshot.Apart, error) {
	st := c.st
	h, snap := st.h, st.snap
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "/", http.NoBody)
	if err != nil {
		return nil, err
	}
	trace := new(emit.Decision)
	h.tracer.Decide(nil, 0, trace)
	trace.Sampled, trace.Remote = false, false

	x := h.pool.Get()
	x.Begin(r, &exchange.Start{
		TraceID: trace.TraceID, Time: h.clk.Now(), Scheme: "http", Path: r.URL.Path,
		Stripe: st.stripe, Limits: snap.Gateway.Limits, StateClock: &st.state, CallClock: st.x.Timer(),
	})
	x.SetRoute(st.route, nil)
	if err := x.PrepareBody(ctx); err != nil {
		h.pool.Put(x)
		return nil, err
	}
	held, err := x.OpenStream(nil, nil)
	if err != nil {
		h.pool.Put(x)
		return nil, err
	}
	run := h.exec.BeginLegs(x, snap.LegChains)
	o := x.Outbound()
	o.Trace, o.Deadline, o.Hooks, o.Replay = trace, st.deadline, run, true
	o.Excluder, o.Reached = &st.up, &st.reached
	return &snapshot.Apart{Out: o, Held: held, Done: sync.OnceFunc(func() {
		run.Release()
		h.pool.Put(x)
	})}, nil
}
