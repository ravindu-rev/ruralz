// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mirror

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// keep has the Runner keep the copies of req for ms.
func (f *fixture) keep(req *http.Request, ms ...*testMirror) *Kept {
	o := &Offer{Snapshot: f.snap, Request: req, Vars: &expr.Vars{}, Deadline: epoch().Add(15 * time.Second), Stripe: 3}
	for _, m := range ms {
		o.Mirrors = append(o.Mirrors, m.Mirror)
	}
	return f.r.Keep(o)
}

// TestKeptSent checks the copies of an attempt that turns out to count: none goes out
// before Send, and then each mirror gets what the attempt had as it was offered, although
// that has changed since, until the deadline that Send gives it.
func TestKeptSent(t *testing.T) {
	f := newFixture(t, nil, 1<<20)
	a, b := newMirror("audit", 100, 1000), newMirror("shadow", 100, 1000)
	req := attempt(http.MethodPost, "order=42", true)
	k := f.keep(req, a, b)
	req.Header.Set("X-Signed", "2")
	req.URL.Path = "/elsewhere"
	if n := f.pins.pinned.Load(); n != 0 || len(f.legs.list()) != 0 || a.InFlight.Load() != 1 || f.budget.Used() == 0 {
		t.Errorf("before Send %d legs have pinned and %d were sent, want none, with the slot and the memory taken", n, len(f.legs.list()))
	}
	until := epoch().Add(40 * time.Second)
	k.Send(until)
	k.Drop()
	f.stop()
	got := f.legs.list()
	if len(got) != 2 {
		t.Fatalf("%d copies were sent, want one for each mirror", len(got))
	}
	for _, s := range got {
		if s.method != http.MethodPost || s.path != "/v1/a/b" || s.body != "order=42" || s.header.Get("X-Signed") != "1" || !s.deadline.Equal(until) || s.stripe != 3 {
			t.Errorf("the mirror %s got %+v, want the attempt as it was offered", s.upstream, s)
		}
	}
	if a.counts() != sent || b.counts() != sent || a.InFlight.Load() != 0 || f.budget.Used() != 0 || f.pins.pinned.Load() != 0 {
		t.Errorf("counts %v and %v, in flight %d, budget %d; want each sent once and nothing held", a.counts(), b.counts(), a.InFlight.Load(), f.budget.Used())
	}
}

// TestKeptDropped checks the copies of an attempt that turns out to be none: no mirror
// gets one, no metric has it, and what the copies held is back, also where the slots or
// the memory did not do for all of them.
func TestKeptDropped(t *testing.T) {
	for _, tt := range []struct {
		name   string
		slots  int64
		memory int64
	}{
		{"copies for all", 1000, 1 << 20},
		{"no slot", 0, 1 << 20},
		{"no room for the body", 1000, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, nil, tt.memory)
			m := newMirror("shadow", 100, tt.slots)
			f.keep(attempt(http.MethodPost, "order=42", true), m).Drop()
			f.stop()
			if m.counts() != [emit.NumMirrorResults]uint64{} || len(f.legs.list()) != 0 || m.InFlight.Load() != 0 || f.budget.Used() != 0 {
				t.Errorf("counts %v, %d sent, in flight %d, budget %d; want no trace", m.counts(), len(f.legs.list()), m.InFlight.Load(), f.budget.Used())
			}
		})
	}
}

// TestKeptCountsWhatItCannotSend checks that Send counts a mirror as dropped that had no
// slot or no room for the body when the attempt was offered, and one whose copy finds no
// snapshot to pin any more.
func TestKeptCountsWhatItCannotSend(t *testing.T) {
	for _, tt := range []struct {
		name   string
		slots  int64
		memory int64
		refuse bool
	}{
		{"no slot", 0, 1 << 20, false},
		{"no room for the body", 1000, 4, false},
		{"no snapshot to pin", 1000, 1 << 20, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, nil, tt.memory)
			m := newMirror("shadow", 100, tt.slots)
			k := f.keep(attempt(http.MethodPost, "order=42", true), m)
			if m.counts() != [emit.NumMirrorResults]uint64{} {
				t.Errorf("counts %v before Send, want none", m.counts())
			}
			f.pins.refuse.Store(tt.refuse)
			k.Send(epoch().Add(time.Second))
			f.stop()
			if m.counts() != dropped || len(f.legs.list()) != 0 || m.InFlight.Load() != 0 || f.budget.Used() != 0 {
				t.Errorf("counts %v, %d sent, in flight %d, budget %d; want it dropped and nothing held", m.counts(), len(f.legs.list()), m.InFlight.Load(), f.budget.Used())
			}
		})
	}
}

// TestKeptOfNobody checks an attempt that no mirror gets: there is nothing to end.
func TestKeptOfNobody(t *testing.T) {
	f := newFixture(t, failSource{t}, 1<<20)
	m := newMirror("shadow", 0, 1000)
	k := f.keep(attempt(http.MethodPost, "order=42", true), m)
	if k != nil {
		t.Errorf("Keep = %+v for a mirror of no request, want nil", k)
	}
	k.Send(epoch())
	k.Drop()
}

// TestKeptDeadline checks that the deadline of Send bounds a copy on the Runner's clock,
// whatever is left of the one of the request.
func TestKeptDeadline(t *testing.T) {
	f := newFixture(t, nil, 1<<20)
	var cause atomic.Value
	f.legs.send = func(ctx context.Context, _ *snapshot.MirrorCopy) error {
		<-ctx.Done()
		cause.Store(context.Cause(ctx))
		return context.Cause(ctx)
	}
	m := newMirror("shadow", 100, 1000)
	k := f.keep(attempt(http.MethodPost, "order=42", true), m)
	f.clk.Advance(14 * time.Second)
	k.Send(f.clk.Now().Add(10 * time.Second))
	waitFor(t, "the copy", func() bool { return len(f.legs.list()) == 1 })
	if err := f.clk.BlockUntil(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(9 * time.Second)
	if m.InFlight.Load() != 1 || cause.Load() != nil {
		t.Error("the copy ended before its deadline")
	}
	f.clk.Advance(time.Second)
	waitFor(t, "the end of the copy", func() bool { return m.InFlight.Load() == 0 })
	if c, _ := cause.Load().(error); !errors.Is(c, context.DeadlineExceeded) || m.counts() != failed {
		t.Errorf("cause %v, counts %v; want the deadline and 1 failed", c, m.counts())
	}
}
