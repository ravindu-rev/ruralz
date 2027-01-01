// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	ht "github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestWASIShim covers the shim table: args and environ with zero entries,
// fd_write to stdout as one log line and to another fd as EBADF, the host
// clock and random source, and ENOSYS for path calls.
func TestWASIShim(t *testing.T) {
	h := newHarness(t)
	g := ht.NewGuest("wasi.args_sizes_get", "wasi.environ_sizes_get", "wasi.fd_write", "wasi.clock_time_get", "wasi.random_get", "wasi.path_open", "wasi.fd_close")
	msg := g.Bytes([]byte("hello from wasi"))
	// One iovec: the message's address and its 15 bytes.
	iov := g.Bytes(binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, msg), 15))
	g.Phase("rz_on_request_headers", nil,
		ht.Check(g.Call("wasi.args_sizes_get", ht.I32Const(int32(ht.Scratch)), ht.I32Const(int32(ht.Scratch)+4)), wasiSuccess),
		ht.CheckMem(ht.Scratch, []byte{0, 0, 0, 0, 0, 0, 0, 0}),
		ht.Check(g.Call("wasi.environ_sizes_get", ht.I32Const(int32(ht.Scratch)), ht.I32Const(int32(ht.Scratch)+4)), wasiSuccess),
		ht.Check(g.Call("wasi.fd_write", ht.I32Const(1), ht.Addr(iov), ht.I32Const(1), ht.I32Const(int32(ht.Scratch))), wasiSuccess),
		ht.CheckMem(ht.Scratch, []byte{15, 0, 0, 0}),
		ht.Check(g.Call("wasi.fd_write", ht.I32Const(3), ht.Addr(iov), ht.I32Const(1), ht.I32Const(int32(ht.Scratch))), wasiBadf),
		ht.Check(g.Call("wasi.clock_time_get", ht.I32Const(0), ht.I64Const(1), ht.I32Const(int32(ht.Scratch))), wasiSuccess),
		ht.Check(g.Call("wasi.clock_time_get", ht.I32Const(7), ht.I64Const(1), ht.I32Const(int32(ht.Scratch))), wasiInval),
		ht.Check(g.Call("wasi.random_get", ht.I32Const(int32(ht.Scratch)), ht.I32Const(2)), wasiSuccess),
		ht.CheckMem(ht.Scratch, []byte{0, 1}),
		ht.Check(g.Call("wasi.path_open", ht.I32Const(3), ht.I32Const(0), ht.I32Const(0), ht.I32Const(0), ht.I32Const(0),
			ht.I64Const(0), ht.I64Const(0), ht.I32Const(0), ht.I32Const(int32(ht.Scratch))), wasiNosys),
		ht.Check(g.Call("wasi.fd_close", ht.I32Const(3)), wasiBadf),
		ht.I32Const(0))
	f := h.one(headersPlugin(g.Encode(), v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead), buildOpts{})
	if r := handle(f, phase.OnRequestHeaders, exchange(nil)); r.Outcome != filter.Continue {
		t.Fatalf("Handle = %+v, want Continue", r)
	}
	if !strings.Contains(h.logs.String(), "hello from wasi") {
		t.Error("fd_write to stdout wrote no guest log line")
	}
}

// TestWASIPointers: a pointer outside its memory traps a guest of Plugin ABI v1, in every
// function of the shim that takes one.
func TestWASIPointers(t *testing.T) {
	const out = 1 << 30
	room, i32 := ht.I32Const(int32(ht.Scratch)), ht.I32Const
	for _, tc := range []struct {
		name, fn string
		args     [][]byte
	}{
		{"the count of the arguments", "wasi.args_sizes_get", [][]byte{i32(out), room}},
		{"the size of the arguments", "wasi.args_sizes_get", [][]byte{room, i32(out)}},
		{"the count of the environment", "wasi.environ_sizes_get", [][]byte{i32(out), room}},
		{"the resolution of a clock", "wasi.clock_res_get", [][]byte{i32(0), i32(out)}},
		{"the time", "wasi.clock_time_get", [][]byte{i32(0), ht.I64Const(1), i32(out)}},
		{"random bytes", "wasi.random_get", [][]byte{i32(out), i32(1)}},
		{"more random bytes than the memory has", "wasi.random_get", [][]byte{room, i32(-1)}},
		{"the parts of a line", "wasi.fd_write", [][]byte{i32(1), i32(out), i32(1), room}},
		{"more parts than the memory has", "wasi.fd_write", [][]byte{i32(1), room, i32(-1), room}},
		{"the text of a line", "wasi.fd_write", [][]byte{i32(1), i32(0), i32(1), room}},
		{"the length of a line", "wasi.fd_write", [][]byte{i32(1), room, i32(0), i32(out)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			g := ht.NewGuest(tc.fn)
			// The part of a line at 0 is a text outside the memory.
			g.Phase("rz_on_request_headers", nil, i32(0), i32(out), ht.I32Store(0), i32(4), i32(1), ht.I32Store(0),
				g.Call(tc.fn, tc.args...), ht.Op(ht.OpDrop), i32(0))
			f := h.one(headersPlugin(g.Encode(), v1alpha1.CapabilityLogWrite, v1alpha1.CapabilityClockRead, v1alpha1.CapabilityRandomRead), buildOpts{})
			r := handle(f, phase.OnRequestHeaders, exchange(nil))
			if codeOf(r) != CodeTrap || !errors.Is(r.Err, errOutOfBounds) {
				t.Errorf("Handle = %+v (%v), want %s for a pointer outside the memory", r, r.Err, CodeTrap)
			}
		})
	}
}

// TestWASIMonotonicClock: the monotonic clock of a guest moves with the host's and is
// never 0, not even at the moment the host starts, at which the runtime of Go would end
// the guest.
func TestWASIMonotonicClock(t *testing.T) {
	h := newHarness(t)
	g := ht.NewFilter(newest, "wasi.clock_time_get")
	now := g.Cell()
	g.On(onHeaders, nil, g.Drop("wasi.clock_time_get", wasiClockMonotonic, int64(1), now), ht.I32Const(0))
	g.All()
	f := h.filter(filterPlugin(g, v1alpha1.PhaseOnRequestHeaders), buildOpts{})
	for _, passed := range []time.Duration{0, time.Second} {
		h.clk.Advance(passed)
		pass(t, f, phase.OnRequestHeaders, posted(nil, ""))
		if got, want := now.Long(sole(t, f).mem()), uint64(passed)+1; got != want { //nolint:gosec // G115: neither duration is negative.
			t.Errorf("the monotonic clock is at %d %v after the start of the host, want %d", got, passed, want)
		}
	}
}

// TestWASICapabilities: fd_write needs log.write, clock_time_get
// clock.read and random_get random.read; args, environ and proc_exit need
// none.
func TestWASICapabilities(t *testing.T) {
	for _, fn := range []string{"wasi.fd_write", "wasi.clock_time_get", "wasi.random_get"} {
		_, err := checkArtifact(continueGuest(fn), headersSpec(), 256)
		wantCode(t, err, CodeCapability)
	}
	if _, err := checkArtifact(continueGuest("wasi.args_get", "wasi.environ_get", "wasi.proc_exit"), headersSpec(), 256); err != nil {
		t.Errorf("args, environ and proc_exit need no Capability: %v", err)
	}
}
