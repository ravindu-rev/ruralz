// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// notModified is a 304 that selects the entry of header and refreshes it for a minute.
func notModified(now time.Time) leg {
	return leg{status: http.StatusNotModified, header: http.Header{
		"Etag": {`"v1"`}, "Cache-Control": {"max-age=60"}, "Date": {date(now)},
	}}
}

// staleHarness returns a harness that holds a stale entry of body, which a request
// validates on its own path, and the size of the encoded entry.
func staleHarness(t *testing.T, body string) (h *harness, size int64) {
	t.Helper()
	h = newHarness(t)
	h.prime(nil, header("max-age=60, stale-if-error=300", t0), body)
	h.clk.Advance(2 * time.Minute)
	return h, int64(len(h.queue.recorded()[0].w.Cache.Entry))
}

// TestValidationHoldsTheEntry checks that a stored response stays reserved while the
// Upstream validates it, whatever the Upstream answers, a refresh with its second copy
// beside it, and that Finish gives everything back.
func TestValidationHoldsTheEntry(t *testing.T) {
	const body = 10_000
	for _, tt := range []struct {
		name string
		l    func(now time.Time) leg
		// copies is how often the body is there after the answer.
		copies int64
		result string
	}{
		{"refreshed", notModified, 2, "miss"},
		{"in place of an error", func(time.Time) leg { return leg{status: http.StatusServiceUnavailable} }, 1, "stale_error"},
		{"in place of a failed leg", func(time.Time) leg { return leg{failed: http.StatusBadGateway} }, 1, "stale_error"},
		{"another response", func(time.Time) leg { return leg{status: http.StatusOK, noTee: true} }, 1, "miss"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, size := staleHarness(t, strings.Repeat("x", body))
			x := h.get(nil)
			if r := h.f.Handle(t.Context(), phase.OnRequestHeaders, x); r.Outcome != filter.Continue || x.Hdr.Get("If-None-Match") == "" {
				t.Fatalf("result %+v with header %v, want a validation", r, x.Hdr)
			}
			if got := x.Budget.Reserved; got < size || got > size+size/4 {
				t.Errorf("%d bytes reserved for an entry of %d while the Upstream validates it", got, size)
			}
			var o outcome
			h.respond(t.Context(), x, tt.l(h.clk.Now()), &o)
			if got := x.Budget.Reserved; got < tt.copies*body || got > tt.copies*(size+size/4) {
				t.Errorf("%d bytes reserved after the answer, want %d times those of an entry of %d", got, tt.copies, size)
			}
			h.f.Finish(t.Context(), x)
			if x.Budget.Reserved != 0 || x.CacheResult != tt.result {
				t.Errorf("%d bytes still reserved after Finish; result %q, want %q", x.Budget.Reserved, x.CacheResult, tt.result)
			}
		})
	}
}

// TestValidationWithoutRoom checks that a request bypasses the cache when the buffer
// budget has no room for the stored response that it would validate: it goes to the
// Upstream as the client sent it, and nothing is stored.
func TestValidationWithoutRoom(t *testing.T) {
	h, size := staleHarness(t, strings.Repeat("x", 10_000))
	x := h.get(http.Header{"If-None-Match": {`"client"`}})
	x.Budget.Limit = size - 1
	o := h.do(x, leg{status: http.StatusOK, header: header("max-age=60", h.clk.Now()), body: "new"})
	if !o.forwarded || o.cached || string(o.body) != "new" || x.CacheResult != "bypass" {
		t.Errorf("forwarded %v, cached %v, body %q, result %q; want a bypass", o.forwarded, o.cached, o.body, x.CacheResult)
	}
	if got := x.Hdr.Get("If-None-Match"); got != `"client"` {
		t.Errorf("the forward carries If-None-Match %s, want the client's own", got)
	}
	if n := len(h.queue.recorded()); n != 1 || x.Budget.Reserved != 0 || x.Budget.Peak != 0 {
		t.Errorf("%d writes, %d bytes reserved, %d at the most; want the first store alone, nothing", n, x.Budget.Reserved, x.Budget.Peak)
	}
}

// TestRefreshWithoutRoom checks that a 304 serves the stored response it freshened when
// the buffer budget has no room for the second copy that the refresh of the entry takes:
// the refresh is a skipped store.
func TestRefreshWithoutRoom(t *testing.T) {
	h, size := staleHarness(t, strings.Repeat("x", 10_000))
	x := h.get(nil)
	x.Budget.Limit = size + size/2
	o := h.do(x, notModified(h.clk.Now()))
	if !o.cached || o.status != http.StatusOK || len(o.body) != 10_000 || o.header.Get("Age") != "0" {
		t.Errorf("answer %d with %d bytes, Age %q, cached %v; want the freshened response", o.status, len(o.body), o.header.Get("Age"), o.cached)
	}
	if n, skipped := len(h.queue.recorded()), h.skips[emit.SkipBufferBudget].n.Load(); n != 1 || skipped != 1 {
		t.Errorf("%d writes, %d counted buffer_budget; want the first store alone and 1", n, skipped)
	}
	if x.Budget.Reserved != 0 || x.Budget.Peak > x.Budget.Limit {
		t.Errorf("%d bytes still reserved, %d at the most of %d", x.Budget.Reserved, x.Budget.Peak, x.Budget.Limit)
	}
}

// TestStoreWithoutRoom checks a complete response whose store finds no room in the
// buffer budget: nothing is stored, a follower of the flight fetches alone, and the
// store counts once, as buffer_budget where the memory rules admitted it.
func TestStoreWithoutRoom(t *testing.T) {
	for _, tt := range []struct {
		name string
		// refuse makes the memory rules refuse the store.
		refuse         bool
		memory, budget uint64
	}{
		{"admitted by the memory rules", false, 0, 1},
		{"refused by the memory rules", true, 1, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.store.refuse = tt.refuse
			lead := h.get(nil)
			if r := h.f.Handle(t.Context(), phase.OnRequestHeaders, lead); r.Outcome != filter.Continue {
				t.Fatalf("leader %+v", r)
			}
			fx := h.get(nil)
			out := h.follow(fx)
			lead.Budget.Limit = 10_000
			var lo outcome
			h.respond(t.Context(), lead, leg{status: http.StatusOK, header: header("max-age=60", t0), body: strings.Repeat("x", 10_000)}, &lo)
			h.f.Finish(t.Context(), lead)
			if r := h.result(out); r.Outcome != filter.Continue {
				t.Errorf("follower %+v, want a fetch of its own", r)
			}
			h.f.Finish(t.Context(), fx)
			memory, budget := h.skips[emit.SkipMemory].n.Load(), h.skips[emit.SkipBufferBudget].n.Load()
			if n := len(h.queue.recorded()); n != 0 || memory != tt.memory || budget != tt.budget {
				t.Errorf("%d writes, memory %d, buffer_budget %d; want none, %d and %d", n, memory, budget, tt.memory, tt.budget)
			}
			if lead.Budget.Reserved != 0 || lead.Budget.Peak != 0 || fx.Budget.Reserved != 0 {
				t.Errorf("leader %d bytes reserved, %d at the most; follower %d", lead.Budget.Reserved, lead.Budget.Peak, fx.Budget.Reserved)
			}
		})
	}
}

// TestFollowersOfARefusedStore checks that the followers of a flight reuse a response
// that the memory rules keep out of the State Store, and that each reserves the whole
// entry, of which the body is a part.
func TestFollowersOfARefusedStore(t *testing.T) {
	h := newHarness(t)
	h.store.refuse = true
	lead := h.get(nil)
	h.f.Handle(t.Context(), phase.OnRequestHeaders, lead)
	fx := h.get(nil)
	out := h.follow(fx)
	var lo outcome
	hdr := header("max-age=60", t0)
	hdr["X-Long"] = []string{strings.Repeat("y", 5000)}
	h.respond(t.Context(), lead, leg{status: http.StatusOK, header: hdr, body: "0123456789"}, &lo)
	h.f.Finish(t.Context(), lead)
	r := h.result(out)
	if held := fx.Budget.Reserved; held < 5010 || held > 7000 {
		t.Errorf("the follower has %d bytes reserved, want those of the entry", held)
	}
	o := h.finish(fx, r)
	if !o.cached || string(o.body) != "0123456789" || fx.CacheResult != "coalesced" || fx.Budget.Reserved != 0 {
		t.Errorf("follower %q, cached %v, result %q, %d bytes still reserved; want the leader's response and nothing",
			o.body, o.cached, fx.CacheResult, fx.Budget.Reserved)
	}
	if n := len(h.queue.recorded()); n != 0 || h.skips[emit.SkipMemory].n.Load() != 1 {
		t.Errorf("%d writes, memory %d; want none and 1", n, h.skips[emit.SkipMemory].n.Load())
	}
}

// TestStoreHoldsWhatItReserves checks that the copies which the end of a request makes
// of a response, for the State Store and for the followers of its flight, take what is
// reserved for them, but for some small values.
func TestStoreHoldsWhatItReserves(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	const noise = 8 << 10
	body := strings.Repeat("x", 100<<10)
	for _, stale := range []bool{false, true} {
		h, l := newHarness(t), leg{status: http.StatusOK, header: header("max-age=60", t0), body: body}
		if stale {
			h, _ = staleHarness(t, body)
			l = notModified(h.clk.Now())
		}
		x := h.get(nil)
		if r := h.f.Handle(t.Context(), phase.OnRequestHeaders, x); r.Outcome != filter.Continue {
			t.Fatalf("stale %v: result %+v", stale, r)
		}
		var (
			o            outcome
			base, copies int64
			held         = x.Budget.Reserved
		)
		h.queue.drop, h.queue.offered = true, func() { copies = allocs.InUse() - base - (x.Budget.Reserved - held) }
		if stale {
			// The answer makes the copy of a refresh.
			base = allocs.InUse()
			h.respond(t.Context(), x, l, &o)
		} else {
			h.respond(t.Context(), x, l, &o)
			base = allocs.InUse()
		}
		h.f.Finish(t.Context(), x)
		if copies > noise || copies < -noise {
			t.Errorf("stale %v: the copies take %d bytes more than what is reserved for them", stale, copies)
		}
	}
}
