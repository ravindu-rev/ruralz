// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestFilterFunctionsLookAtTheDeadline: a host function of a filter looks at the
// deadline once per 1 MiB of the memory that it works through and ends the call past it,
// as one of Plugin ABI v1 does. What it did until then is undone.
func TestFilterFunctionsLookAtTheDeadline(t *testing.T) {
	const (
		// big is where the memory begins that the functions work through, and
		// enough how much of it is too much for the deadline.
		big    = 1 << 20
		enough = 5 << 20
		// within is what every function gets through before the deadline.
		within = 7 << 19
		// The functions that work through little at a time are called often: header
		// stands for the header map of the request, entry for one field of a map that the
		// filter writes, and part for a key or a value of the shared data. What they
		// stand for is some bytes shorter, so that 1 MiB has room for a whole number.
		header = 64 << 10
		entry  = 8 << 10
		part   = 256 << 10
	)
	// fields writes a header map of n bytes, whose fields have the letters a for a name.
	fields := func(n int) []byte {
		const name = 8
		code := ht.Code(ht.Addr(big), ht.I32Const('a'), ht.I32Const(ht.Size(n)), ht.MemoryFill(),
			ht.Addr(big), ht.I32Const(ht.Size(n/entry)), ht.I32Store(0))
		for i := range n / entry {
			at := uint32(big + 4 + 8*i)
			code = ht.Code(code, ht.Addr(at), ht.I32Const(name), ht.I32Store(0),
				ht.Addr(at), ht.I32Const(entry-10-name-4), ht.I32Store(4))
		}
		return code
	}
	const (
		headers  = v1alpha1.PhaseOnRequestHeaders
		body     = v1alpha1.PhaseOnRequestBody
		response = v1alpha1.PhaseOnUpstreamResponseBody
	)
	all := func(n int) []any { return []any{big, n} }
	tests := []struct {
		name, fn string
		in       v1alpha1.Phase
		// call has fn work through n bytes of memory.
		call func(g *ht.Filter, n int) []byte
	}{
		{"random_get", "wasi.random_get", headers, func(g *ht.Filter, n int) []byte {
			return g.Drop("wasi.random_get", all(n)...)
		}},
		{"the vectors of fd_write", "wasi.fd_write", headers, func(g *ht.Filter, n int) []byte {
			return g.Drop("wasi.fd_write", 1, big, n/8, g.Cell())
		}},
		{"the empty lines of fd_write", "wasi.fd_write", headers, func(g *ht.Filter, n int) []byte {
			lines := writes(g, 1, strings.Repeat("\n", stepBytes/logLineBytes)) // They take the time of 1 MiB.
			return ht.Repeat(n/stepBytes, lines)
		}},
		{fnGetBuffer + " of a request", fnGetBuffer, body, func(g *ht.Filter, n int) []byte {
			return g.Drop(fnGetBuffer, proxywasm.BufferRequestBody, 0, n, g.Out())
		}},
		{fnGetBuffer + " of a response", fnGetBuffer, response, func(g *ht.Filter, n int) []byte {
			return g.Drop(fnGetBuffer, proxywasm.BufferResponseBody, 0, n, g.Out())
		}},
		{fnSetBuffer + " of a request", fnSetBuffer, body, func(g *ht.Filter, n int) []byte {
			return g.Drop(fnSetBuffer, proxywasm.BufferRequestBody, 0, -1, big, n)
		}},
		{fnSetBuffer + " of a response", fnSetBuffer, response, func(g *ht.Filter, n int) []byte {
			return g.Drop(fnSetBuffer, proxywasm.BufferResponseBody, 0, -1, big, n)
		}},
		{fnSetBuffer + " behind a long body", fnSetBuffer, body, func(g *ht.Filter, _ int) []byte {
			return g.Drop(fnSetBuffer, proxywasm.BufferRequestBody, -1, 0, "more")
		}},
		{"the body of " + fnRespond, fnRespond, headers, func(g *ht.Filter, n int) []byte {
			return g.Drop(fnRespond, 200, 0, 0, big, n, 0, 0, -1)
		}},
		{"the header of " + fnRespond, fnRespond, headers, func(g *ht.Filter, n int) []byte {
			return ht.Code(fields(n), g.Drop(fnRespond, 200, 0, 0, 0, 0, big, n, -1))
		}},
		{fnSetPairs, fnSetPairs, headers, func(g *ht.Filter, n int) []byte {
			return ht.Code(fields(n), g.Drop(fnSetPairs, mapRequest, big, n))
		}},
		{fnMapPairs + " of 64 KiB after the other", fnMapPairs, headers, func(g *ht.Filter, n int) []byte {
			return ht.Repeat(n/header, g.Drop(fnMapPairs, mapRequest, g.Out()))
		}},
		{fnSetShared + " of 256 KiB after the other", fnSetShared, headers, func(g *ht.Filter, n int) []byte {
			return ht.Repeat(n/part, g.Drop(fnSetShared, "key", big, part-16, 0))
		}},
		{fnGetShared + " of 256 KiB after the other", fnGetShared, headers, func(g *ht.Filter, n int) []byte {
			return ht.Repeat(n/part, g.Drop(fnGetShared, "big", g.Out(), g.Cell()))
		}},
		{"a key of 256 KiB of " + fnGetShared + " after the other", fnGetShared, headers, func(g *ht.Filter, n int) []byte {
			return ht.Repeat(n/part, g.Drop(fnGetShared, big, part-16, g.Out(), g.Cell()))
		}},
		{"a key of 256 KiB of " + fnSetShared + " after the other", fnSetShared, headers, func(g *ht.Filter, n int) []byte {
			return ht.Repeat(n/part, g.Drop(fnSetShared, big, part-16, "1", 0))
		}},
	}
	callbacks := map[v1alpha1.Phase]string{headers: onHeaders, body: onBody, response: onAnswerBody}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, c := range []struct {
				n    int
				code string
			}{{within, ""}, {enough, CodeDeadline}} {
				h, looked := lookedAtHarness(t, DefaultTimeout)
				g := ht.NewFilter(newest, tt.fn)
				g.Alloc(ht.Addr(big))
				g.On(callbacks[tt.in], nil,
					ht.I32Const((big+enough)/pageBytes), ht.MemoryGrow(), ht.Op(ht.OpDrop), tt.call(g, c.n), ht.I32Const(0))
				g.All()
				o := buildOpts{}
				if tt.in == response {
					o.scope = phase.ScopeUpstream
				}
				f := h.filter(filterPlugin(g, tt.in), o)
				if got := f.pool.pw.shared.data.Set([]byte("big"), make([]byte, part-16), 0); got != proxywasm.StatusOK {
					t.Fatalf("Set = %d, want OK", got)
				}
				x := posted(http.Header{"X-Big": {strings.Repeat("v", 63<<10)}}, strings.Repeat("b", c.n))
				if tt.in == response {
					arrived(attempt(x, 1, http.Header{}, 0), 200, nil, strings.Repeat("b", c.n))
				}
				x.Msg.(*filtertest.Message).Budget = &x.Budget
				ph, _ := phase.Parse(tt.in)
				r := run(f, ph, x)
				if c.code == "" {
					if r.Outcome == filter.CannotDecide {
						t.Fatalf("with %d bytes Handle = %+v (%v) after %d looks at the deadline, want that the filter decides", c.n, r, r.Err, looked.looks.Load())
					}
					continue
				}
				if r.Code != c.code {
					t.Fatalf("with %d bytes Handle = %+v (%v) after %d looks at the deadline, want %s", c.n, r, r.Err, looked.looks.Load(), c.code)
				}
				if got := looked.looks.Load(); got != 4 {
					t.Errorf("the call looked at its deadline %d times, want 4, the last one past it", got)
				}
				if x.Budget.Reserved != 0 {
					t.Errorf("%d bytes stay reserved for a copy that the deadline ended", x.Budget.Reserved)
				}
				if got := x.Hdr.Values("Aaaaaaaa"); len(got) > 0 {
					t.Errorf("%d fields are written by a call that the deadline ended", len(got))
				}
				if got := h.rec("pol").failureCount(CodeDeadline); got != 1 {
					t.Errorf("%d failures with %s, want 1", got, CodeDeadline)
				}
			}
		})
	}
}

// TestNoFilterFunctionPastTheDeadline: a filter without a loop, which the runtime does
// not interrupt, gets no further host function once its deadline is past.
func TestNoFilterFunctionPastTheDeadline(t *testing.T) {
	src := &lateSource{}
	h := newHarnessWith(t, func(o *Options) { o.Rand = src })
	src.clk = h.clk
	g := ht.NewFilter(newest, "wasi.random_get", fnAddValue)
	g.On(onHeaders, nil,
		g.Drop(fnAddValue, mapRequest, "x-in-time", "1"),
		g.Drop("wasi.random_get", ht.Code(ht.Addr(uint32(g.Cell()))), 8),
		g.Drop(fnAddValue, mapRequest, "x-too-late", "1"),
		ht.I32Const(0))
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	x := posted(nil, "")
	refusedWith(t, f, phase.OnRequestHeaders, x, CodeDeadline)
	if x.Hdr.Get("X-In-Time") != "1" || x.Hdr.Get("X-Too-Late") != "" {
		t.Errorf("the filter wrote %v, want only the field in time", x.Hdr)
	}
}

// TestFilterSharedDataIsACopy: the shared data has the value as the filter wrote it,
// whatever the filter does with its memory behind that.
func TestFilterSharedDataIsACopy(t *testing.T) {
	h := newHarness(t)
	p := newProbe(newest, fnSetShared, fnGetShared)
	at := p.g.Text("value")
	p.ok(fnSetShared, "key", at, 5, 0)
	p.code = ht.Code(p.code, ht.Addr(at), ht.I32Const('x'), ht.I32Const(5), ht.MemoryFill())
	value := p.g.Out()
	p.ok(fnGetShared, "key", value, p.g.Cell())
	p.reads(value, "value", fnGetShared, []any{"key"})
	f := h.filter(filterPlugin(p.in(onHeaders), v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
	p.check(t, sole(t, f))
	if got, _, _ := f.pool.pw.shared.data.Get([]byte("key")); !bytes.Equal(got, []byte("value")) {
		t.Errorf("the shared data has %q, want the value as it was written", got)
	}
}
