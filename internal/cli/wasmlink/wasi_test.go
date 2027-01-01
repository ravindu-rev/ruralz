// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wasmlink

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/harness"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The Capabilities of the host's WASI shim.
const (
	clockRead  = v1alpha1.CapabilityClockRead
	randomRead = v1alpha1.CapabilityRandomRead
	logWrite   = v1alpha1.CapabilityLogWrite
)

// wasiGuest is a guest under construction, such as a toolchain for WASI 0.2
// builds: it exports what LinkWASI needs, and its memory has a maximum.
type wasiGuest struct {
	*ht.Guest
	functions map[string]uint32
	// stack is its stack pointer, whose value never changes.
	stack uint32
}

// stackTop is the value of the stack pointer, and heapStart where cabi_realloc
// begins to allocate.
const (
	stackTop  = 60 << 10
	heapStart = pageSize + pageSize/2
)

// newWASIGuest returns a guest that imports the functions of WASI named, each
// "<module> <name>" without the version, and the Host Functions host.
func newWASIGuest(wasi []string, host ...string) *wasiGuest {
	g := &wasiGuest{Guest: ht.NewGuest(host...), functions: map[string]uint32{}}
	for _, name := range wasi {
		module, function, _ := strings.Cut(name, " ")
		g.functions[name] = g.M.ImportFunc(module+"@0.2.0", function, typeIn(module+"@0.2.0", function))
	}
	g.M.Memory(2, 1<<15, true)
	g.stack = g.M.Global(ht.I32, true, stackTop)
	g.M.Export(StackPointerExport, ht.KindGlobal, g.stack)
	next := g.M.Global(ht.I32, true, heapStart)
	g.M.ExportFunc(ReallocExport, g.Func(ht.Sig(ht.Params(ht.I32, ht.I32, ht.I32, ht.I32), ht.I32), nil,
		ht.GlobalGet(next), ht.GlobalGet(next), ht.LocalGet(3), ht.Op(ht.OpI32Add), ht.GlobalSet(next)))
	return g
}

// typeIn returns the type that the table of this package gives a function of
// WASI.
func typeIn(module, name string) ht.FuncType {
	for _, f := range wasiFunctions() {
		if f.module == module && f.name == name {
			var t ht.FuncType
			for _, p := range []byte(f.params) {
				t.Params = append(t.Params, ht.ValType(p))
			}
			for _, r := range []byte(f.results) {
				t.Results = append(t.Results, ht.ValType(r))
			}
			return t
		}
	}
	panic("no function " + module + " " + name)
}

// wasi returns the instructions that push args and call a function of WASI.
func (g *wasiGuest) wasi(name string, args ...[]byte) []byte {
	return ht.Code(ht.Code(args...), ht.Call(g.functions[name]))
}

// dirty returns the instructions that fill the scratch buffer with ones, so
// that a zero in it is one that a function wrote.
func dirty() []byte {
	return ht.Code(ht.Addr(ht.Scratch), ht.I32Const(0xff), ht.I32Const(64), ht.MemoryFill())
}

// check64 makes the Phase fail unless code leaves the i64 want.
func check64(code []byte, want int64) []byte {
	return ht.Check(ht.Code(code, ht.I64Const(want), ht.Op(ht.OpI64Eq)), 1)
}

// le returns v as the little-endian bytes of an i64.
func le(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }

// options of LinkWASI for a Plugin that holds caps.
func wasiOptions(caps []v1alpha1.Capability) WASIOptions {
	return WASIOptions{
		Clock: slices.Contains(caps, clockRead), Random: slices.Contains(caps, randomRead), Log: slices.Contains(caps, logWrite),
	}
}

// startAt is the time of the host clock in these tests.
func startAt() time.Time { return time.Date(2026, 1, 1, 0, 0, 7, 123, time.UTC) }

// runWASI activates bin, a Plugin in onRequestHeaders that holds caps, and
// returns the result of calls calls and the lines of its guest log, each after
// its level.
func runWASI(t *testing.T, bin []byte, calls int, caps ...v1alpha1.Capability) (harness.Result, []string) {
	t.Helper()
	p, err := harness.Load(t.Context(), harness.Options{
		Binary: bin, Spec: v1alpha1.PluginSpec{ABI: v1alpha1.PluginABIV1, Phases: onRequestHeaders(), Capabilities: caps},
		Clock: harness.NewClock(startAt(), clocktest.New(startAt())), Random: harness.NewRandom(10),
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	defer p.Close()
	var r harness.Result
	for range calls {
		x := p.NewRequest(harness.Request{})
		if r, err = x.Call(t.Context(), phase.OnRequestHeaders); err != nil {
			t.Fatal(err)
		}
		x.Finish(t.Context())
	}
	var lines []string
	for _, l := range p.Logs() {
		if _, guest := l.Attrs[catalog.KeyGuestText]; guest {
			lines = append(lines, map[slog.Level]string{slog.LevelInfo: "info: ", slog.LevelError: "error: "}[l.Level]+l.Text)
		}
	}
	return r, lines
}

// TestLinkWASI: each function of WASI does what the shim table of the design
// says, with the Capability it takes and without; what the module asks of the
// host is the Capabilities it uses and no other.
func TestLinkWASI(t *testing.T) {
	const at = ht.Scratch
	out := ht.Addr(at)
	all := []v1alpha1.Capability{logWrite, clockRead, randomRead}
	cases := []struct {
		name string
		wasi []string
		// caps are what the Plugin holds, and asks those of them that its
		// module's imports request.
		caps, asks []v1alpha1.Capability
		// body checks what the functions do.
		body func(*wasiGuest) []byte
		// calls is how often the Phase runs; 0 is once.
		calls int
		// code is the failure of the call; "" is none.
		code string
		log  []string
	}{
		{
			name: "no environment, arguments, directories or terminal",
			wasi: []string{
				"wasi:cli/environment get-environment", "wasi:cli/environment get-arguments", "wasi:cli/environment initial-cwd",
				"wasi:filesystem/preopens get-directories", "wasi:cli/terminal-stdin get-terminal-stdin",
				"wasi:cli/terminal-stdout get-terminal-stdout", "wasi:cli/terminal-stderr get-terminal-stderr",
			},
			caps: all,
			body: func(g *wasiGuest) []byte {
				var code []byte
				for _, name := range []string{"wasi:cli/environment get-environment", "wasi:cli/environment get-arguments", "wasi:filesystem/preopens get-directories"} {
					code = append(code, ht.Code(dirty(), g.wasi(name, out), ht.CheckMem(at, le(0)), ht.CheckMem(at+8, []byte{0xff}))...)
				}
				for _, name := range []string{
					"wasi:cli/environment initial-cwd", "wasi:cli/terminal-stdin get-terminal-stdin",
					"wasi:cli/terminal-stdout get-terminal-stdout", "wasi:cli/terminal-stderr get-terminal-stderr",
				} {
					code = append(code, ht.Code(dirty(), g.wasi(name, out), ht.CheckMem(at, []byte{0, 0xff}))...)
				}
				return code
			},
		},
		{
			name: "standard input is at its end",
			wasi: []string{
				"wasi:cli/stdin get-stdin", "wasi:io/streams [method]input-stream.read", "wasi:io/streams [method]input-stream.blocking-read",
				"wasi:io/streams [method]input-stream.skip", "wasi:io/streams [method]input-stream.blocking-skip",
				"wasi:io/streams [method]output-stream.splice", "wasi:io/streams [method]output-stream.blocking-splice",
				"wasi:io/streams [resource-drop]input-stream",
			},
			body: func(g *wasiGuest) []byte {
				in := g.wasi("wasi:cli/stdin get-stdin")
				// A C library takes the handle 0 for a stream that it does not have.
				code := ht.Check(in, 3)
				// The tag of the result, and that of the error behind it.
				for _, c := range []struct {
					name  string
					error uint32
				}{{"read", 4}, {"blocking-read", 4}, {"skip", 8}, {"blocking-skip", 8}} {
					code = append(code, ht.Code(dirty(), g.wasi("wasi:io/streams [method]input-stream."+c.name, in, ht.I64Const(9), out),
						ht.CheckMem(at, []byte{1}), ht.CheckMem(at+c.error, []byte{1}))...)
				}
				for _, name := range []string{"splice", "blocking-splice"} {
					code = append(code, ht.Code(dirty(), g.wasi("wasi:io/streams [method]output-stream."+name, ht.I32Const(1), in, ht.I64Const(9), out),
						ht.CheckMem(at, []byte{1}), ht.CheckMem(at+8, []byte{1}))...)
				}
				return append(code, g.wasi("wasi:io/streams [resource-drop]input-stream", in)...)
			},
		},
		{
			name: "a write is one line of the guest log",
			wasi: []string{
				"wasi:cli/stdout get-stdout", "wasi:cli/stderr get-stderr", "wasi:io/streams [method]output-stream.check-write",
				"wasi:io/streams [method]output-stream.write", "wasi:io/streams [method]output-stream.blocking-write-and-flush",
				"wasi:io/streams [method]output-stream.flush", "wasi:io/streams [method]output-stream.blocking-flush",
				"wasi:io/streams [method]output-stream.write-zeroes", "wasi:io/streams [method]output-stream.blocking-write-zeroes-and-flush",
				"wasi:io/streams [resource-drop]output-stream",
			},
			caps: all,
			asks: []v1alpha1.Capability{logWrite},
			body: writes,
			log:  []string{"info: one", "error: two\ntwo", "info: ", "info: "},
		},
		{
			name: "a write without log.write goes nowhere",
			wasi: []string{
				"wasi:cli/stdout get-stdout", "wasi:cli/stderr get-stderr", "wasi:io/streams [method]output-stream.check-write",
				"wasi:io/streams [method]output-stream.write", "wasi:io/streams [method]output-stream.blocking-write-and-flush",
				"wasi:io/streams [method]output-stream.flush", "wasi:io/streams [method]output-stream.blocking-flush",
				"wasi:io/streams [method]output-stream.write-zeroes", "wasi:io/streams [method]output-stream.blocking-write-zeroes-and-flush",
				"wasi:io/streams [resource-drop]output-stream",
			},
			caps: []v1alpha1.Capability{clockRead, randomRead},
			body: writes,
		},
		{
			name: "nothing waits",
			wasi: []string{
				"wasi:io/streams [method]input-stream.subscribe", "wasi:io/streams [method]output-stream.subscribe",
				"wasi:clocks/monotonic-clock subscribe-instant", "wasi:clocks/monotonic-clock subscribe-duration",
				"wasi:io/poll [method]pollable.ready", "wasi:io/poll [method]pollable.block", "wasi:io/poll [resource-drop]pollable", "wasi:io/poll poll",
			},
			caps: all,
			body: func(g *wasiGuest) []byte {
				var code []byte
				for _, p := range [][]byte{
					g.wasi("wasi:io/streams [method]input-stream.subscribe", ht.I32Const(0)),
					g.wasi("wasi:io/streams [method]output-stream.subscribe", ht.I32Const(1)),
					g.wasi("wasi:clocks/monotonic-clock subscribe-instant", ht.I64Const(1<<62)),
					g.wasi("wasi:clocks/monotonic-clock subscribe-duration", ht.I64Const(1<<62)),
				} {
					code = append(code, ht.Code(
						ht.Check(p, 4), ht.Check(g.wasi("wasi:io/poll [method]pollable.ready", p), 1),
						g.wasi("wasi:io/poll [method]pollable.block", p), g.wasi("wasi:io/poll [resource-drop]pollable", p))...)
				}
				// The list of the ready ones holds the first.
				list := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, heapStart), 1)
				return append(code, ht.Code(dirty(), g.wasi("wasi:io/poll poll", ht.Addr(at+32), ht.I32Const(2), out),
					ht.CheckMem(at, list), ht.CheckMem(heapStart, []byte{0, 0, 0, 0}))...)
			},
		},
		{
			name: "the clocks of the host",
			wasi: []string{
				"wasi:clocks/monotonic-clock now", "wasi:clocks/monotonic-clock resolution", "wasi:clocks/wall-clock now", "wasi:clocks/wall-clock resolution",
			},
			caps: all,
			asks: []v1alpha1.Capability{clockRead},
			body: func(g *wasiGuest) []byte {
				seconds := uint64(startAt().Unix()) //nolint:gosec // G115: a time after 1970.
				// The engine started at the time the clock still shows, and its
				// monotonic clock counts from 1.
				return ht.Code(
					check64(g.wasi("wasi:clocks/monotonic-clock now"), 1), check64(g.wasi("wasi:clocks/monotonic-clock now"), 1),
					check64(g.wasi("wasi:clocks/monotonic-clock resolution"), 1),
					dirty(), g.wasi("wasi:clocks/wall-clock now", out), ht.CheckMem(at, le(seconds)), ht.CheckMem(at+8, []byte{123, 0, 0, 0, 0xff}),
					dirty(), g.wasi("wasi:clocks/wall-clock resolution", out), ht.CheckMem(at, le(0)), ht.CheckMem(at+8, []byte{1, 0, 0, 0, 0xff}))
			},
		},
		{
			name: "the monotonic clock without clock.read counts its readings",
			wasi: []string{"wasi:clocks/monotonic-clock now", "wasi:clocks/monotonic-clock resolution"},
			caps: []v1alpha1.Capability{logWrite, randomRead},
			body: func(g *wasiGuest) []byte {
				now := g.wasi("wasi:clocks/monotonic-clock now")
				return ht.Code(check64(g.wasi("wasi:clocks/monotonic-clock resolution"), 1_000_000), check64(now, 1_000_000), check64(now, 2_000_000))
			},
		},
		{
			// A call may make 1,000 calls of Host Functions.
			name: "the monotonic clock goes on where the call has used up its calls of the host",
			wasi: []string{"wasi:clocks/monotonic-clock now", "wasi:clocks/monotonic-clock resolution"},
			caps: all,
			asks: []v1alpha1.Capability{clockRead},
			body: func(g *wasiGuest) []byte {
				now, resolution := g.wasi("wasi:clocks/monotonic-clock now"), g.wasi("wasi:clocks/monotonic-clock resolution")
				// The host fails the call whatever it returns, so a wrong answer traps.
				must := func(code []byte, want int64) []byte {
					return ht.Code(code, ht.I64Const(want), ht.Op(ht.OpI64Ne), ht.If(ht.BlockEmpty), ht.Op(ht.OpUnreachable), ht.End())
				}
				const calls = at + 64
				last := ht.Code(ht.Addr(calls), ht.I32Load(0), ht.Op(ht.OpI64ExtendU), ht.I64Const(2_000_000), ht.Op(ht.OpI64Mul), ht.I64Const(1), ht.Op(ht.OpI64Add))
				return ht.Code(
					// The host's clock stands at 1. The first reading of the second call
					// is no less than the last one of the first.
					now, last, ht.Op(ht.OpI64Ne), ht.If(ht.BlockEmpty), ht.Op(ht.OpUnreachable), ht.End(),
					ht.Repeat(999, now, ht.Op(ht.OpDrop)),
					must(ht.Code(now, last, ht.Op(ht.OpI64Sub)), 1_000_000), must(resolution, 1_000_000), must(ht.Code(now, last, ht.Op(ht.OpI64Sub)), 2_000_000),
					ht.Addr(calls), ht.Addr(calls), ht.I32Load(0), ht.I32Const(1), ht.Op(ht.OpI32Add), ht.I32Store(0))
			},
			calls: 2,
			code:  pluginhost.CodeMisuse,
		},
		{
			name: "the wall clock without clock.read traps",
			wasi: []string{"wasi:clocks/wall-clock now"},
			caps: []v1alpha1.Capability{logWrite},
			asks: []v1alpha1.Capability{logWrite},
			body: func(g *wasiGuest) []byte { return g.wasi("wasi:clocks/wall-clock now", out) },
			code: pluginhost.CodeTrap,
			log:  []string{"error: the wall clock needs the Capability clock.read"},
		},
		{
			name: "the wall clock without clock.read and log.write traps",
			wasi: []string{"wasi:clocks/wall-clock resolution"},
			body: func(g *wasiGuest) []byte { return g.wasi("wasi:clocks/wall-clock resolution", out) },
			code: pluginhost.CodeTrap,
		},
		{
			name: "the random bytes of the host",
			wasi: []string{
				"wasi:random/random get-random-bytes", "wasi:random/random get-random-u64", "wasi:random/insecure get-insecure-random-bytes",
				"wasi:random/insecure get-insecure-random-u64", "wasi:random/insecure-seed insecure-seed",
			},
			caps: all,
			asks: []v1alpha1.Capability{randomRead},
			body: func(g *wasiGuest) []byte {
				// The source counts up from 10.
				from := func(n byte, size int) []byte {
					b := make([]byte, size)
					for i := range b {
						b[i] = n + byte(i)
					}
					return b
				}
				list := func(at, size uint32) []byte {
					return binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, at), size)
				}
				number := func(b []byte) int64 { return int64(binary.LittleEndian.Uint64(b)) } //nolint:gosec // G115: its bits.
				return ht.Code(
					g.wasi("wasi:random/random get-random-bytes", ht.I64Const(12), out), ht.CheckMem(at, list(heapStart, 12)), ht.CheckMem(heapStart, from(10, 12)),
					check64(g.wasi("wasi:random/random get-random-u64"), number(from(22, 8))),
					g.wasi("wasi:random/insecure get-insecure-random-bytes", ht.I64Const(3), out), ht.CheckMem(at, list(heapStart+12, 3)), ht.CheckMem(heapStart+12, from(30, 3)),
					check64(g.wasi("wasi:random/insecure get-insecure-random-u64"), number(from(33, 8))),
					dirty(), g.wasi("wasi:random/insecure-seed insecure-seed", out), ht.CheckMem(at, from(41, 16)), ht.CheckMem(at+16, []byte{0xff}))
			},
		},
		{
			name: "a seed without random.read is always alike",
			wasi: []string{"wasi:random/insecure-seed insecure-seed"},
			caps: []v1alpha1.Capability{logWrite, clockRead},
			body: func(g *wasiGuest) []byte {
				seed := []byte{0x15, 0x7c, 0x4a, 0x7f, 0xb9, 0x79, 0x37, 0x9e, 0xb9, 0xe5, 0xe4, 0x1c, 0x6d, 0x47, 0x58, 0xbf}
				get := ht.Code(dirty(), g.wasi("wasi:random/insecure-seed insecure-seed", out), ht.CheckMem(at, seed), ht.CheckMem(at+16, []byte{0xff}))
				return ht.Code(get, get)
			},
			calls: 2,
		},
		{
			name: "random bytes without random.read trap",
			wasi: []string{"wasi:random/random get-random-bytes"},
			caps: []v1alpha1.Capability{logWrite},
			asks: []v1alpha1.Capability{logWrite},
			body: func(g *wasiGuest) []byte {
				return g.wasi("wasi:random/random get-random-bytes", ht.I64Const(1), out)
			},
			code: pluginhost.CodeTrap,
			log:  []string{"error: random bytes need the Capability random.read"},
		},
		{
			name: "a random integer without random.read traps",
			wasi: []string{"wasi:random/random get-random-u64"},
			caps: []v1alpha1.Capability{logWrite},
			asks: []v1alpha1.Capability{logWrite},
			body: func(g *wasiGuest) []byte {
				return ht.Code(g.wasi("wasi:random/random get-random-u64"), ht.Op(ht.OpDrop))
			},
			code: pluginhost.CodeTrap,
			log:  []string{"error: random bytes need the Capability random.read"},
		},
		{
			name: "pseudo-random bytes without random.read trap",
			wasi: []string{"wasi:random/insecure get-insecure-random-bytes"},
			body: func(g *wasiGuest) []byte {
				return g.wasi("wasi:random/insecure get-insecure-random-bytes", ht.I64Const(1), out)
			},
			code: pluginhost.CodeTrap,
		},
		{
			name: "a pseudo-random integer without random.read traps",
			wasi: []string{"wasi:random/insecure get-insecure-random-u64"},
			body: func(g *wasiGuest) []byte {
				return ht.Code(g.wasi("wasi:random/insecure get-insecure-random-u64"), ht.Op(ht.OpDrop))
			},
			code: pluginhost.CodeTrap,
		},
		{
			name: "an exit traps",
			wasi: []string{"wasi:cli/exit exit"},
			caps: all,
			body: func(g *wasiGuest) []byte { return g.wasi("wasi:cli/exit exit", ht.I32Const(0)) },
			code: pluginhost.CodeTrap,
		},
		{
			name: "a function of a directory, which a Plugin has none of, traps",
			wasi: []string{"wasi:filesystem/types [method]descriptor.stat"},
			caps: all,
			body: func(g *wasiGuest) []byte {
				return g.wasi("wasi:filesystem/types [method]descriptor.stat", ht.I32Const(3), out)
			},
			code: pluginhost.CodeTrap,
		},
		{
			name:  "the counter that stands for the clock goes on between calls",
			wasi:  []string{"wasi:clocks/monotonic-clock now"},
			calls: 3,
			body: func(g *wasiGuest) []byte {
				// The last of the three calls sees the third reading.
				return ht.Code(
					ht.Addr(at+64), ht.Addr(at+64), ht.I32Load(0), ht.I32Const(1), ht.Op(ht.OpI32Add), ht.I32Store(0),
					ht.Check(ht.Code(g.wasi("wasi:clocks/monotonic-clock now"), ht.Addr(at+64), ht.I32Load(0), ht.Op(ht.OpI64ExtendU),
						ht.I64Const(1_000_000), ht.Op(ht.OpI64Mul), ht.Op(ht.OpI64Eq)), 1))
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newWASIGuest(c.wasi)
			g.Phase("rz_on_request_headers", nil, c.body(g), ht.I32Const(0))
			bin, err := LinkWASI(g.Encode(), wasiOptions(c.caps))
			if err != nil {
				t.Fatal(err)
			}
			info, err := pluginhost.Inspect(bin)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(info.Capabilities, c.asks) {
				t.Errorf("the imports request %v, want %v", info.Capabilities, c.asks)
			}
			r, lines := runWASI(t, bin, max(c.calls, 1), c.asks...)
			if want := map[bool]filter.Outcome{true: filter.Continue, false: filter.CannotDecide}[c.code == ""]; r.Outcome != want || r.Code != c.code {
				t.Errorf("outcome %v (%s), want %v (%s)", r.Outcome, r.Code, want, c.code)
			}
			if !slices.Equal(lines, c.log) {
				t.Errorf("log %q, want %q", lines, c.log)
			}
		})
	}
}

// writes returns the instructions of a guest that writes to both streams.
func writes(g *wasiGuest) []byte {
	const at = ht.Scratch
	out, zero := ht.Addr(at), ht.CheckMem(at, []byte{0, 0xff})
	stdout, stderr := g.wasi("wasi:cli/stdout get-stdout"), g.wasi("wasi:cli/stderr get-stderr")
	stream := func(name string, args ...[]byte) []byte {
		return ht.Code(dirty(), g.wasi("wasi:io/streams [method]output-stream."+name, append(args, out)...))
	}
	return ht.Code(
		ht.Check(stdout, 1), ht.Check(stderr, 2),
		stream("check-write", stdout), ht.CheckMem(at, []byte{0, 0xff}), ht.CheckMem(at+8, le(1<<31-1)),
		stream("write", stdout, g.Str("one\n")), zero,
		stream("blocking-write-and-flush", stderr, g.Str("two\ntwo")), zero,
		stream("write", stdout, g.Str("\n")), zero,
		stream("write", stdout, ht.I32Const(0), ht.I32Const(0)), zero,
		stream("flush", stdout), zero, stream("blocking-flush", stderr), zero,
		stream("write-zeroes", stdout, ht.I64Const(4)), zero, stream("blocking-write-zeroes-and-flush", stdout, ht.I64Const(4)), zero,
		g.wasi("wasi:io/streams [resource-drop]output-stream", stdout))
}

// TestLinkWASIKeepsCalls: every call, direct, through a table or at the start,
// reaches the function it named, whether the functions of WASI become some of
// the module's own only or ask for a function of the host's shim too, which
// moves every function behind the imports.
func TestLinkWASIKeepsCalls(t *testing.T) {
	for _, caps := range [][]v1alpha1.Capability{{clockRead}, {clockRead, randomRead}} {
		t.Run(fmt.Sprintf("with %v", caps), func(t *testing.T) {
			const seed = "wasi:random/insecure-seed insecure-seed"
			g := newWASIGuest([]string{seed, "wasi:cli/stdout get-stdout"}, "clock_now")
			out := ht.Addr(ht.Scratch)
			started := g.M.Global(ht.I32, true, 0)
			five := g.Func(ht.Sig(nil, ht.I32), nil, ht.I32Const(5))
			g.M.Start(g.Func(ht.Sig(nil), nil, ht.I32Const(7), ht.GlobalSet(started)))
			g.M.Table(4)
			g.M.Elements(five, g.functions["wasi:cli/stdout get-stdout"], g.Fn("clock_now"), g.functions[seed])
			indirect := func(i int32, sig ht.FuncType, args ...[]byte) []byte {
				return ht.Code(ht.Code(args...), ht.I32Const(i), ht.CallIndirect(g.M.Type(sig)))
			}
			// The first byte of each seed.
			first, second := byte(0x15), byte(0x15)
			if slices.Contains(caps, randomRead) {
				first, second = 10, 26
			}
			now := le(uint64(startAt().UnixNano()))
			g.Phase("rz_on_request_headers", nil,
				ht.Check(ht.GlobalGet(started), 7),
				ht.Check(ht.Call(five), 5), ht.Check(indirect(0, ht.Sig(nil, ht.I32)), 5),
				ht.Check(g.wasi("wasi:cli/stdout get-stdout"), 1), ht.Check(indirect(1, ht.Sig(nil, ht.I32)), 1),
				dirty(), ht.Check(g.Call("clock_now", out), 0), ht.CheckMem(ht.Scratch, now),
				dirty(), ht.Check(indirect(2, ht.Sig(ht.Params(ht.I32), ht.I32), out), 0), ht.CheckMem(ht.Scratch, now),
				g.wasi(seed, out), ht.CheckMem(ht.Scratch, []byte{first}),
				indirect(3, ht.Sig(ht.Params(ht.I32)), out), ht.CheckMem(ht.Scratch, []byte{second}),
				ht.I32Const(0))
			bin, err := LinkWASI(g.Encode(), wasiOptions(caps))
			if err != nil {
				t.Fatal(err)
			}
			if info, err := pluginhost.Inspect(bin); err != nil || !slices.Equal(info.Capabilities, caps) {
				t.Errorf("the imports request %v (%v), want %v", info.Capabilities, err, caps)
			}
			if r, _ := runWASI(t, bin, 1, caps...); r.Outcome != filter.Continue {
				t.Errorf("outcome %v (%s), want Continue", r.Outcome, r.Code)
			}
		})
	}
}

// TestLinkWASIModule: the module has the memory and the functions that the
// toolchain exported, without what only a component's host needs, without a
// maximum of its memory, which its Plugin's limit gives it, and without custom
// sections, which would name functions by an index they no longer have.
func TestLinkWASIModule(t *testing.T) {
	g := newWASIGuest([]string{"wasi:cli/environment get-environment"})
	g.M.Table(1)
	g.M.Export("__indirect_function_table", ht.KindTable, 0)
	g.M.Export("__heap_base", ht.KindGlobal, g.M.Global(ht.I32, false, heapStart))
	g.M.ExportFunc("helper", g.Func(ht.Sig(nil), nil))
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	g.M.Custom("name", []byte("stale-names"))
	bin, err := LinkWASI(g.Encode(), WASIOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sections, err := split(bin)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{
		"memory": true, "helper": true, "rz_alloc": true, "rz_on_request_headers": true,
		ReallocExport: false, StackPointerExport: false, "__indirect_function_table": false, "__heap_base": false,
	} {
		if got := bytes.Contains(sections[sectionExport], ht.Name(name)); got != want {
			t.Errorf("the module exports %s: %t, want %t", name, got, want)
		}
	}
	if got, want := sections[sectionMemory], []byte{1, 0, 2}; !bytes.Equal(got, want) {
		t.Errorf("memory section % x, want % x", got, want)
	}
	if bytes.Contains(bin, []byte("stale-names")) {
		t.Error("the module has a custom section")
	}
}

// TestLinkWASIRefuses: a module that imports what no function takes the place
// of, or that is not built for a Plugin, fails with a message that tells why.
func TestLinkWASIRefuses(t *testing.T) {
	importing := func(module, name string, sig ht.FuncType) []byte {
		g := ht.NewGuest()
		g.M.ImportFunc(module, name, sig)
		return g.Encode()
	}
	// without returns a module whose exports change chooses.
	without := func(change func(*ht.Guest)) []byte {
		g := ht.NewGuest()
		change(g)
		return g.Encode()
	}
	realloc := func(g *ht.Guest, params int) {
		g.M.ExportFunc(ReallocExport, g.Func(ht.Sig(slices.Repeat(ht.Params(ht.I32), params), ht.I32), nil, ht.I32Const(0)))
	}
	stack := func(g *ht.Guest, t ht.ValType, mutable bool) {
		g.M.Export(StackPointerExport, ht.KindGlobal, g.M.Global(t, mutable, stackTop))
	}
	memory := ht.NewGuest()
	memory.M.ImportMemory("env", "memory", 1)
	const notBuilt = "the module is not built for a Plugin: it does not export the function cabi_realloc and the stack pointer as __stack_pointer"
	cases := []struct {
		name   string
		module []byte
		want   string
	}{
		{"nothing", nil, "the module: not a WebAssembly 2.0 module: no header"},
		{"a component", []byte("\x00asm\x0d\x00\x01\x00"), "no header"},
		{"a request", importing("wasi:http/outgoing-handler@0.2.0", "handle", ht.Sig(ht.Params(ht.I32, ht.I32, ht.I32, ht.I32))), "the module imports wasi:http/outgoing-handler@0.2.0 handle, which a Plugin cannot have: no Host Function serves it"},
		{"a connection", importing("wasi:sockets/tcp@0.2.0", "[method]tcp-socket.start-connect", ht.Sig(nil)), "the module imports wasi:sockets/tcp@0.2.0 [method]tcp-socket.start-connect, which a Plugin cannot have"},
		{"a function of the author's own", importing("env", "my_native_library", ht.Sig(nil)), "the module imports env my_native_library, which a Plugin cannot have"},
		{"another version of WASI", importing("wasi:clocks/monotonic-clock@0.2.6", "now", ht.Sig(nil, ht.I64)), "the module imports wasi:clocks/monotonic-clock@0.2.6 now, which a Plugin cannot have"},
		{"a function WASI does not have", importing("wasi:clocks/monotonic-clock@0.2.0", "later", ht.Sig(nil, ht.I64)), "the module imports wasi:clocks/monotonic-clock@0.2.0 later, which a Plugin cannot have"},
		{"a function of another type", importing("wasi:clocks/monotonic-clock@0.2.0", "now", ht.Sig(nil, ht.I32)), "the module imports wasi:clocks/monotonic-clock@0.2.0 now with a type that WASI does not give it"},
		{"an imported memory", memory.Encode(), "the module imports its memory, env.memory"},
		{"no exports of a component", without(func(*ht.Guest) {}), notBuilt},
		{"no stack pointer", without(func(g *ht.Guest) { realloc(g, 4) }), notBuilt},
		{"no cabi_realloc", without(func(g *ht.Guest) { stack(g, ht.I32, true) }), notBuilt},
		{"a cabi_realloc of another type", without(func(g *ht.Guest) { realloc(g, 3); stack(g, ht.I32, true) }), notBuilt},
		{"a stack pointer that does not change", without(func(g *ht.Guest) { realloc(g, 4); stack(g, ht.I32, false) }), notBuilt},
		{"a stack pointer of 64 bits", without(func(g *ht.Guest) { realloc(g, 4); stack(g, ht.I64, true) }), notBuilt},
		{"a stack pointer that is not there", without(func(g *ht.Guest) { realloc(g, 4); g.M.Export(StackPointerExport, ht.KindGlobal, 9) }), notBuilt},
		{"no memory", without(func(g *ht.Guest) { g.M.RawSection(ht.SectionMemory, []byte{0}) }), "the module has 0 memories, want 1"},
		{"trailing bytes", without(func(g *ht.Guest) { g.M.RawSection(ht.SectionMemory, []byte{1, 0, 2, 9}) }), "the module: section 5: not a WebAssembly 2.0 module: trailing bytes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bin, err := LinkWASI(c.module, WASIOptions{Clock: true, Random: true, Log: true})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("LinkWASI: %v, want an error with %q", err, c.want)
			}
			if bin != nil {
				t.Error("LinkWASI returned a module with its error")
			}
		})
	}
}

// everyWASIFunction returns a module that imports every function of WASI that
// has a stand-in, and the Host Function log between them.
func everyWASIFunction() []byte {
	var names []string
	for _, f := range wasiFunctions() {
		names = append(names, strings.TrimSuffix(f.module, "@0.2.0")+" "+f.name)
	}
	g := newWASIGuest(names, "log")
	g.Phase("rz_on_request_headers", nil, ht.I32Const(0))
	return g.Encode()
}

// TestLinkWASIEveryFunction: what takes the place of each function is valid
// code, whatever the Plugin holds, and the module asks for no more than it
// holds.
func TestLinkWASIEveryFunction(t *testing.T) {
	all := []v1alpha1.Capability{logWrite, clockRead, randomRead}
	for mask := range 1 << len(all) {
		var caps []v1alpha1.Capability
		for i, c := range all {
			if mask&(1<<i) != 0 {
				caps = append(caps, c)
			}
		}
		// The guest itself imports the Host Function log.
		asks := caps
		if !slices.Contains(caps, logWrite) {
			asks = append([]v1alpha1.Capability{logWrite}, caps...)
		}
		t.Run(fmt.Sprintf("with %v", caps), func(t *testing.T) {
			bin, err := LinkWASI(everyWASIFunction(), wasiOptions(caps))
			if err != nil {
				t.Fatal(err)
			}
			info, err := pluginhost.Inspect(bin)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(info.Capabilities, asks) {
				t.Errorf("the imports request %v, want %v", info.Capabilities, asks)
			}
			if r, _ := runWASI(t, bin, 1, asks...); r.Outcome != filter.Continue {
				t.Errorf("outcome %v (%s), want Continue", r.Outcome, r.Code)
			}
		})
	}
}

// TestLinkWASIIsReproducible: the same module gives the same bytes, and
// LinkWASI does not change it.
func TestLinkWASIIsReproducible(t *testing.T) {
	module := everyWASIFunction()
	before := bytes.Clone(module)
	o := WASIOptions{Clock: true, Random: true, Log: true}
	first, err := LinkWASI(module, o)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LinkWASI(module, o)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Error("two links of one module differ")
	}
	if !bytes.Equal(module, before) {
		t.Error("LinkWASI changed its input")
	}
}

// FuzzLinkWASI: LinkWASI never panics, whatever module it gets. A module it
// returns imports nothing of WASI 0.2, and the host's reader, which shares no
// code with this package's, accepts it whenever it accepts the input.
func FuzzLinkWASI(f *testing.F) {
	f.Add(everyWASIFunction(), uint8(0))
	f.Add(everyWASIFunction(), uint8(7))
	f.Add(everyWASIFunction()[:300], uint8(2))
	f.Add(everyInstruction(), uint8(1))
	g := newWASIGuest([]string{"wasi:clocks/monotonic-clock now"}, "log")
	g.Phase("rz_on_request_headers", nil, g.wasi("wasi:clocks/monotonic-clock now"), ht.Op(ht.OpDrop), ht.I32Const(0))
	f.Add(g.Encode(), uint8(3))
	f.Fuzz(func(t *testing.T, module []byte, mask uint8) {
		o := WASIOptions{Clock: mask&1 != 0, Random: mask&2 != 0, Log: mask&4 != 0}
		bin, err := LinkWASI(module, o)
		if err != nil {
			return
		}
		again, err := LinkWASI(module, o)
		if err != nil || !bytes.Equal(bin, again) {
			t.Fatalf("a second LinkWASI differs: %v", err)
		}
		sections, err := split(bin)
		if err != nil {
			t.Fatalf("the module is malformed: %v", err)
		}
		// Read again, the imports give the functions of WASI that are left.
		left := newWASILinker(o)
		if _, _, err := left.section(sections, sectionType, left.types); err != nil {
			t.Fatal(err)
		}
		if _, _, err := left.section(sections, sectionImport, left.imports); err != nil {
			t.Fatal(err)
		}
		if len(left.stubs) != 0 {
			t.Errorf("the module imports %d functions of WASI 0.2", len(left.stubs))
		}
		if hostReads(module) && !hostReads(bin) {
			t.Error("the host reads the input and not the module")
		}
	})
}
