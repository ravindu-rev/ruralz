// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the memory that Host Functions take for what a guest hands them: what
// the Node keeps is reserved from the buffer budget before it is copied out of guest
// memory, and nothing else is copied at a size that the guest chooses
// (docs/architecture/02-configuration-model.md "Body buffering and limits").

// guestMemory is the linear memory of a test guest, the longest argument there is.
const guestMemory = 2 * pageBytes

// keepingGuest returns a Plugin that runs calls in onRequestBody with every Host
// Function whose argument the Node keeps. Its pool has one instance, so that none is
// made while a test measures a call.
func keepingGuest(calls func(g *ht.Guest) [][]byte) pluginOpts {
	g := ht.NewGuest("request_body_replace", "response_send", "request_header_set")
	g.Phase("rz_on_request_body", nil, calls(g)...)
	return pluginOpts{
		bin: g.Encode(), phases: []v1alpha1.Phase{v1alpha1.PhaseOnRequestBody},
		caps:     []v1alpha1.Capability{v1alpha1.CapabilityRequestBodyWrite, v1alpha1.CapabilityResponseSend, v1alpha1.CapabilityRequestHeadersWrite},
		memBytes: guestMemory, capBytes: guestMemory * 100 / poolShare,
	}
}

// send returns the instructions that check the result of a response_send with the
// first n bytes of guest memory.
func send(g *ht.Guest, n int, want int32) []byte {
	return ht.Check(g.Call("response_send", ht.I32Const(200), ht.I32Const(0), ht.I32Const(ht.Size(n))), want)
}

// TestHostReservesFirst: a body that a guest writes and a response that it sends are
// reserved before the Node copies them, and stay so as long as they are in use: the
// body with the message, the response with the request, and neither when nobody
// gets it.
func TestHostReservesFirst(t *testing.T) {
	const (
		half = guestMemory / 2
		// beside is what a call allocates beside what it keeps.
		beside = 8 << 10
	)
	replace := func(g *ht.Guest, want int32) []byte {
		return ht.Check(g.Call("request_body_replace", ht.I32Const(0), ht.I32Const(guestMemory)), want)
	}
	long := strings.Repeat("a", 40<<10)
	tests := []struct {
		name string
		// after refuses every reservation but the first ones, 0 for none.
		after int
		calls func(g *ht.Guest) [][]byte
		// kept is what stays reserved after the call, and peak the most that was.
		kept, peak int64
		outcome    filter.Outcome
		// sent and body are the lengths of the response and of the request body.
		sent, body int
	}{
		{name: "a body", calls: func(g *ht.Guest) [][]byte {
			return [][]byte{replace(g, 0), ht.I32Const(resultContinue)}
		}, kept: guestMemory, peak: guestMemory, body: guestMemory},
		{name: "a response", calls: func(g *ht.Guest) [][]byte {
			return [][]byte{send(g, guestMemory, 0), ht.I32Const(resultRespond)}
		}, kept: guestMemory, peak: guestMemory, outcome: filter.Respond, sent: guestMemory},
		{name: "a second response in place of the first", calls: func(g *ht.Guest) [][]byte {
			return [][]byte{send(g, guestMemory, 0), send(g, half, 0), ht.I32Const(resultRespond)}
		}, kept: half, peak: guestMemory + half, outcome: filter.Respond, sent: half},
		{name: "a response that the guest does not end with", calls: func(g *ht.Guest) [][]byte {
			return [][]byte{send(g, guestMemory, 0), ht.I32Const(resultContinue)}
		}, peak: guestMemory},
		{name: "a response of a guest that cannot decide", calls: func(g *ht.Guest) [][]byte {
			return [][]byte{send(g, guestMemory, 0), ht.I32Const(-1)}
		}, peak: guestMemory, outcome: filter.CannotDecide},
		{name: "a response of a guest that traps", calls: func(g *ht.Guest) [][]byte {
			return [][]byte{send(g, guestMemory, 0), ht.Op(ht.OpUnreachable)}
		}, peak: guestMemory, outcome: filter.CannotDecide},
		{name: "a header value as long as a body", calls: func(g *ht.Guest) [][]byte {
			return [][]byte{ht.Check(g.Call("request_header_set", g.Str("x-long"), g.Str(long)), 0), ht.I32Const(resultContinue)}
		}, kept: 40 << 10, peak: 40 << 10},
		{name: "no room for the body", after: 1, calls: func(g *ht.Guest) [][]byte {
			return [][]byte{send(g, half, 0), replace(g, errLimit), ht.I32Const(resultContinue)}
		}, peak: half},
		{name: "no room for the second response", after: 1, calls: func(g *ht.Guest) [][]byte {
			return [][]byte{send(g, half, 0), send(g, guestMemory, errLimit), ht.I32Const(resultRespond)}
		}, kept: half, peak: half, outcome: filter.Respond, sent: half},
		{name: "no room for the header value", after: 1, calls: func(g *ht.Guest) [][]byte {
			return [][]byte{
				send(g, half, 0), ht.Check(g.Call("request_header_set", g.Str("x-long"), g.Str(long)), errLimit),
				ht.I32Const(resultContinue),
			}
		}, peak: half},
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.one(keepingGuest(tt.calls), buildOpts{limits: filter.Limits{MaxRequestBodyBytes: 1 << 20}})
			x := exchange(nil)
			msg := &filtertest.Message{Hdr: x.Hdr, Budget: &x.Budget}
			x.Msg = msg
			// The first call of a pool allocates what the later ones use again.
			handle(f, phase.OnRequestBody, x)
			waitIdle(t, f.pool)
			x = exchange(nil)
			msg = &filtertest.Message{Hdr: x.Hdr, Budget: &x.Budget}
			x.Msg = msg
			x.Budget.After = tt.after
			watched := allocs.Watch()
			x.Budget.Heap = watched

			r := handle(f, phase.OnRequestBody, x)
			watched.Compare(x.Budget.Reserved)
			x.Budget.Heap = nil
			if r.Outcome != tt.outcome {
				t.Fatalf("Handle = %+v, want outcome %v", r, tt.outcome)
			}
			if r.Response != nil && len(r.Response.Body) != tt.sent || r.Response == nil && tt.sent != 0 {
				t.Errorf("Handle answered with %+v, want %d bytes", r.Response, tt.sent)
			}
			if len(msg.Raw) != tt.body {
				t.Errorf("the body has %d bytes, want %d", len(msg.Raw), tt.body)
			}
			if got := len(x.Hdr.Get("X-Long")); (got != 0) != (tt.kept == 40<<10) {
				t.Errorf("X-Long has %d bytes", got)
			}
			if x.Budget.Reserved != tt.kept || x.Budget.Peak != tt.peak {
				t.Errorf("%d bytes stay reserved, at most %d were; want %d and %d", x.Budget.Reserved, x.Budget.Peak, tt.kept, tt.peak)
			}
			if watched.Over > beside {
				t.Errorf("the heap was %d bytes above what was reserved", watched.Over)
			}
		})
	}
}

// refusing is a message that takes no body.
type refusing struct{ filtertest.Message }

func (*refusing) SetReservedBody(context.Context, []byte, int64) error { return filter.ErrTooLarge }

// TestHostBodyRefused: a body that the message does not take is ERR_LIMIT to the
// guest, and leaves nothing reserved.
func TestHostBodyRefused(t *testing.T) {
	h := newHarness(t)
	f := h.one(keepingGuest(func(g *ht.Guest) [][]byte {
		return [][]byte{ht.Check(g.Call("request_body_replace", g.Str("mine")), errLimit), ht.I32Const(resultContinue)}
	}), buildOpts{})
	x := exchange(nil)
	x.Msg = &refusing{}
	if r := handle(f, phase.OnRequestBody, x); r.Outcome != filter.Continue {
		t.Errorf("Handle = %+v, want Continue", r)
	}
	if x.Budget.Reserved != 0 || x.Budget.Peak == 0 {
		t.Errorf("%d bytes stay reserved, at most %d were", x.Budget.Reserved, x.Budget.Peak)
	}
}

// TestHostCopiesNoArgument: a Host Function that does not keep an argument reads it in
// guest memory, and one whose argument is too long refuses it before it copies it, so
// that a guest cannot have the Node take memory that nobody reserved.
func TestHostCopiesNoArgument(t *testing.T) {
	const (
		size = 60_000
		// most is what a call may allocate, much less than an argument of size bytes.
		most = 16 << 10
	)
	mac := map[string]any{"properties": map[string]any{"mac": map[string]any{
		"x-ruralz-key": map[string]any{"algorithm": "HS256", "operations": []any{"hmac"}},
	}}}
	out := func(n int) []byte { return ht.Code(ht.Addr(ht.Scratch), ht.I32Const(ht.Size(n))) }
	tests := []struct {
		fn   string
		cap  v1alpha1.Capability
		args func(g *ht.Guest, long []byte) [][]byte
		want int32
	}{
		{"log", v1alpha1.CapabilityLogWrite, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{ht.I32Const(levelInfo), long}
		}, 0},
		{"metric_add", v1alpha1.CapabilityMetricsWrite, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long, ht.I64Const(1)}
		}, errInvalid},
		{"random_bytes", v1alpha1.CapabilityRandomRead, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long}
		}, size},
		{"request_header_get", v1alpha1.CapabilityRequestHeadersRead, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long, out(16)}
		}, errAbsent},
		{"request_headers_list", v1alpha1.CapabilityRequestHeadersRead, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long}
		}, 4 + 4 + 4 + 5},
		{"request_header_set", v1alpha1.CapabilityRequestHeadersWrite, func(g *ht.Guest, long []byte) [][]byte {
			return [][]byte{long, g.Str("v")}
		}, errInvalid},
		{"request_header_remove", v1alpha1.CapabilityRequestHeadersWrite, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long}
		}, errInvalid},
		{"context_get", v1alpha1.CapabilityContextUse, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long, out(16)}
		}, errAbsent},
		{"context_set", v1alpha1.CapabilityContextUse, func(g *ht.Guest, long []byte) [][]byte {
			return [][]byte{g.Str("k"), long}
		}, errLimit},
		{"state_get", v1alpha1.CapabilityStateRead, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long, out(16)}
		}, errLimit},
		{"state_incr", v1alpha1.CapabilityStateWrite, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long, ht.I64Const(1), ht.I64Const(1000), ht.Addr(ht.Scratch)}
		}, errLimit},
		{"crypto_digest", v1alpha1.CapabilityCryptoUse, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{ht.I32Const(algSHA256), long, out(32)}
		}, 32},
		{"crypto_hmac", v1alpha1.CapabilityCryptoUse, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{ht.I32Const(algSHA256), long, long, out(32)}
		}, 32},
		{"crypto_key_hmac", v1alpha1.CapabilityCryptoUse, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{ht.I32Const(1), long, out(32)}
		}, 32},
		{"wasi.random_get", v1alpha1.CapabilityRandomRead, func(_ *ht.Guest, long []byte) [][]byte {
			return [][]byte{long}
		}, wasiSuccess},
		{"wasi.fd_write", v1alpha1.CapabilityLogWrite, func(g *ht.Guest, _ []byte) [][]byte {
			// As many empty vectors as take size bytes.
			table := g.Bytes(make([]byte, size))
			return [][]byte{ht.I32Const(1), ht.Addr(table), ht.I32Const(size / 8), ht.Addr(ht.Scratch)}
		}, wasiSuccess},
	}
	for _, tt := range tests {
		t.Run(tt.fn, func(t *testing.T) {
			h := newHarness(t)
			p := headersPlugin(simple([]string{tt.fn}, nil, func(g *ht.Guest) [][]byte {
				var long []byte
				if tt.fn != "wasi.fd_write" {
					long = ht.Code(ht.Addr(g.Bytes([]byte(strings.Repeat("a", size)))), ht.I32Const(size))
				}
				return [][]byte{ht.Check(g.Call(tt.fn, tt.args(g, long)...), tt.want), ht.I32Const(resultContinue)}
			}), tt.cap)
			p.schema, p.config = mac, map[string]any{"mac": ref("/k")}
			f := h.one(p, buildOpts{
				store: stateStore(nil, nil), secrets: secretTable{{Provider: "file", Name: "/k"}: []byte("0123456789abcdef")},
			})
			hdr := func() http.Header { return http.Header{"X-In": {"value"}} }
			// The first call of a pool allocates what the later ones use again.
			if r := handle(f, phase.OnRequestHeaders, exchange(hdr())); r.Outcome != filter.Continue {
				t.Fatalf("Handle = %+v, want Continue", r)
			}
			waitIdle(t, f.pool)
			x := exchange(hdr())
			var r filter.Result
			if got := allocs.Least(3, func() { r = handle(f, phase.OnRequestHeaders, x) }); got > most {
				t.Errorf("a call with %d bytes allocated %d, want at most %d", size, got, most)
			}
			if r.Outcome != filter.Continue {
				t.Errorf("Handle = %+v, want Continue", r)
			}
		})
	}
}
