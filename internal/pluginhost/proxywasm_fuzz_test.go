// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"encoding/binary"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/proxywasm"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The fuzz targets of the host functions of a filter, one per group
// (docs/engineering/03-testing-and-quality-strategy.md "Fuzzing"). A filter calls one
// of them with the fuzzed arguments, which may point to the fuzzed bytes, in every
// callback of a request. Whatever they are, the function answers with a status of the
// ABI or an error number of WASI, or the filter's own allocator ends the call, and no
// header that the filter wrote breaks out of its field.

// fuzzFilters is the target of one group of host functions. An input names a function
// by its place in the group, so a new one goes to the end.
func fuzzFilters(f *testing.F, fns ...string) {
	const room = 256
	g := ht.NewFilter(newest)
	text := g.Text(strings.Repeat("\x00", room))
	out := uint32(g.Cell())
	words := func(w ...uint32) (b []byte) {
		for _, v := range w {
			b = binary.LittleEndian.AppendUint32(b, v)
		}
		return b
	}
	pairs := ht.Pairs("x-a", "1", ":path", "/p?q=1", "content-length", "9")
	size := uint32(len(pairs)) //nolint:gosec // G115: a short text.
	f.Add(uint8(0), words(), []byte{}, true)
	f.Add(uint8(1), words(0, text, 3, text+3, 2, out, out), []byte("x-a\r\n"), true)
	f.Add(uint8(2), words(0, text, size, out, out, out, out), []byte(pairs), true)
	f.Add(uint8(3), words(2, text, 5, text, 5, out, out), []byte(":path/x?y"), false)
	f.Add(uint8(4), words(200, text, 0, text, 5, text+8, size, 0), append([]byte("hello\x00\x00\x00"), pairs...), true)
	f.Add(uint8(5), words(text, 12, out, out, out), []byte("request\x00path"), true)
	f.Add(uint8(6), words(0xffffffff, 0xffffffff, 0x7fffffff, 0x80000000, 0, 0x40000, 0x3ffff, 1), []byte{0xff}, false)
	for pick := uint8(0); int(pick) < len(fns); pick++ { // pointers outside the memory
		f.Add(pick, words(1, 1<<30, 1<<30, 1<<30, 1<<30, 1<<30, 1<<30, 1<<30), []byte{}, true)
	}
	f.Fuzz(func(t *testing.T, pick uint8, args, data []byte, allocates bool) {
		fn := fns[int(pick)%len(fns)]
		g := ht.NewFilter(newest, fn)
		if got := g.Text(strings.Repeat("\x00", room)); got != text {
			t.Fatalf("the text is at %d, want %d", got, text)
		}
		status := g.Cell()
		var at, pass []uint32
		var call []any
		for _, typ := range ht.FilterType(fn).Params {
			p := uint32(g.Cell())
			at = append(at, p)
			load := ht.I32Load(0)
			if typ == ht.I64 {
				load = ht.I64Load(0)
			}
			call = append(call, ht.Code(ht.Addr(p), load))
		}
		do := g.Do(status, fn, call...)
		for _, name := range []string{onHeaders, onBody, onAnswer} {
			g.On(name, nil, do, ht.I32Const(0))
		}
		if !allocates {
			g.Alloc(ht.I32Const(0))
		}
		h := newHarness(t)
		ff := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnResponse), buildOpts{})
		pi := sole(t, ff)
		mem := pi.inst.mod.Memory()
		mem.Write(text, data[:min(len(data), room)])
		for i, p := range at {
			var v uint32
			if from := 4 * i; from+4 <= len(args) {
				v = binary.LittleEndian.Uint32(args[from:])
			}
			pass = append(pass, v)
			mem.WriteUint32Le(p, v)
			mem.WriteUint32Le(p+4, v) // the other half of an i64
		}

		x := posted(http.Header{"A": {"b"}, "Cookie": {"c"}}, "a body")
		for _, ph := range []phase.Phase{phase.OnRequestHeaders, phase.OnRequestBody, phase.OnResponse} {
			if ph == phase.OnResponse {
				answered(x, 200, http.Header{"C": {"d"}}, "")
			}
			r := run(ff, ph, x)
			switch {
			case r.Outcome == filter.Continue, r.Outcome == filter.Respond:
			case r.Code == CodeTrap && strings.Contains(r.Err.Error(), errAllocator.Error()):
				return
			default:
				t.Fatalf("%s(%v) in %s = %+v (%v), want an answer", fn, pass, ph, r, r.Err)
			}
			known := []int32{
				proxywasm.StatusOK, proxywasm.StatusNotFound, proxywasm.StatusBadArgument, proxywasm.StatusInvalidMemoryAccess,
				proxywasm.StatusEmpty, proxywasm.StatusCASMismatch, proxywasm.StatusInternalFailure,
			}
			if strings.HasPrefix(fn, "wasi.") {
				known = []int32{wasiSuccess, wasiBadf, wasiFault, wasiInval}
			}
			if got := status.Int(pi.mem()); !slices.Contains(known, got) {
				t.Fatalf("%s(%v) in %s answers %d, which is no status", fn, pass, ph, got)
			}
			headers := []http.Header{x.Hdr, x.Msg.(*filtertest.Message).Hdr}
			if r.Response != nil {
				headers = append(headers, r.Response.Header)
			}
			for _, hdr := range headers {
				for name, values := range hdr {
					if strings.ContainsAny(name+strings.Join(values, ""), "\r\n\x00") || strings.HasPrefix(name, ":") || name == "" {
						t.Fatalf("%s(%v) in %s wrote the header %q: %q", fn, pass, ph, name, values)
					}
				}
			}
		}
	})
}

func FuzzFilterHeaders(f *testing.F) {
	fuzzFilters(f, mapFunctions()...)
}

func FuzzFilterMessages(f *testing.F) {
	fuzzFilters(f, fnGetBuffer, fnSetBuffer, fnBufferStatus, fnContinue, fnClose, fnRespond, "proxy_get_status")
}

func FuzzFilterTelemetry(f *testing.F) {
	fuzzFilters(f, fnLog, "proxy_get_log_level", fnDefine, fnIncrement, fnRecord, fnGetMetric, "wasi.fd_write")
}

func FuzzFilterState(f *testing.F) {
	fuzzFilters(f, fnSetShared, fnGetShared, fnSetProperty, fnProperty, fnEffective, "proxy_done", "proxy_call_foreign_function",
		"proxy_register_shared_queue", "proxy_dequeue_shared_queue")
}

func FuzzFilterEnvironment(f *testing.F) {
	fuzzFilters(f, fnTick, "proxy_get_current_time_nanoseconds", "proxy_get_configuration", "wasi.clock_time_get", "wasi.random_get",
		"wasi.environ_sizes_get", "wasi.environ_get", "wasi.args_sizes_get", "wasi.args_get", "wasi.fd_fdstat_get", "wasi.fd_seek", "wasi.fd_close",
		"wasi.clock_res_get", "wasi.poll_oneoff", "wasi.sched_yield")
}
