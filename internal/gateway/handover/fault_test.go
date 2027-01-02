// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package handover

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// records returns the records of the log that hold msg.
func (b *logBuffer) records(msg string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.DeleteFunc(strings.Split(b.buf.String(), "\n"), func(l string) bool { return !strings.Contains(l, msg) })
}

// checkRecord checks that the panic of goroutinetest is in the log once, as msg
// and with its type and its own stack, and that the log does not have its value.
func checkRecord(t *testing.T, b *logBuffer, msg string) {
	t.Helper()
	waitFor(t, "the log record", func() bool { return b.has(msg) })
	if rs := b.records(msg); len(rs) != 1 || !strings.Contains(rs[0], "panic_type=string") || !strings.Contains(rs[0], goroutinetest.Place) {
		t.Errorf("want one record %q with the stack of the place, got %q", msg, rs)
	}
	goroutinetest.NoValue(t, "the log", strings.Join(b.records(""), "\n"))
}

// TestHolderPanicGoesToTheNode: a panic in the goroutine that takes the
// connections of the handover socket, or in one of them before its session
// starts, goes on in Run, once and with its own stack; the Holder then closes as
// ever.
func TestHolderPanicGoesToTheNode(t *testing.T) {
	var clk *goroutinetest.Clock
	r := newHolderRig(t, func(r *holderRig, cfg *HolderConfig) {
		clk = goroutinetest.NewClock(r.clk)
		cfg.Clock = clk
	})
	over := make(chan *goroutine.Fault, 1)
	go func() { over <- goroutinetest.Caught(func() { _ = r.h.Run(t.Context()) }) }()
	clk.Break()
	_ = r.dial()
	goroutinetest.Check(t, recv(t, "the fault of the Holder", over))
	if f := goroutinetest.Caught(func() { _ = r.h.Close() }); f != nil {
		t.Errorf("Close raises the fault once more: %v", f)
	}
}

// TestSessionPanicEndsThatSession: a panic in the session of a new process that
// was accepted ends that session alone. The holder has its Drain and its
// activations back, serves the next new process, and the Node does not hear of
// it.
func TestSessionPanicEndsThatSession(t *testing.T) {
	reports := 0
	r := newHolderRig(t, func(_ *holderRig, cfg *HolderConfig) {
		cfg.Meter.PluginMemory = func() int64 {
			if reports++; reports == 2 {
				goroutinetest.Panic()
			}
			return 0
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan *goroutine.Fault, 1)
	go func() { over <- goroutinetest.Caught(func() { _ = r.h.Run(ctx) }) }()
	w := r.accept(digestA)
	waitArmed(t, r.clk, 2)
	r.clk.Advance(UsageInterval)
	if !w.closed() {
		t.Error("the connection of the session stayed open")
	}
	checkRecord(t, r.logs, "handover session panicked")
	if want := []string{"activations:hold", "drain:hold", "drain:resume", "activations:release"}; !slices.Equal(r.ev.all(), want) {
		t.Errorf("events %v, want %v", r.ev.all(), want)
	}
	waitFor(t, "the handover slot", func() bool {
		r.h.mu.Lock()
		defer r.h.mu.Unlock()
		return r.h.session == nil
	})
	r.accept(digestA)
	cancel()
	if f := recv(t, "Run", over); f != nil {
		t.Errorf("the Node hears of %v", f)
	}
}

// brokenConn is a connection whose first read panics.
type brokenConn struct{ net.Conn }

func (brokenConn) Read([]byte) (int, error) {
	goroutinetest.Panic()
	return 0, nil
}

// TestPeerReaderPanic: a panic in the reader of a connection ends its lines with
// an error, so nobody waits for the next one, and goes on in close, once.
func TestPeerReaderPanic(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	p := newPeer(brokenConn{a})
	if l := recv(t, "the last line", p.in); l.err == nil {
		t.Errorf("the reader handed over %q", l.b)
	}
	goroutinetest.Check(t, goroutinetest.Caught(p.close))
	if f := goroutinetest.Caught(p.close); f != nil {
		t.Errorf("close raises the fault once more: %v", f)
	}
}

// TestFollowerPanicRestoresTheCeilings: a panic in the goroutine that applies
// the reports of the previous holder ends that connection. The ceilings are the
// process's own again and Close returns.
func TestFollowerPanicRestoresTheCeilings(t *testing.T) {
	r := newSuccessorRig(t)
	w, done := r.gateToListening(Usage{Connections: 3, RSSBytes: 1 << 30})
	r.releaseHolderLock()
	w.send(bareWire{Type: TypeReleased})
	if res := recv(t, "Run", done); res.out != OutcomeHolder {
		t.Fatalf("Run = %v, %v, want holder", res.out, res.err)
	}
	r.conns.breakNext()
	w.send(usageWire{Type: TypeUsage, Usage: Usage{Connections: 2}})
	if !w.closed() {
		t.Error("the connection stayed open")
	}
	checkRecord(t, r.logs, "handover connection panicked")
	waitFor(t, "the ceilings", func() bool { return r.conns.last() == 0 && r.mem.current() == ownLimit })
	if f := goroutinetest.Caught(func() { _ = r.s.Close() }); f != nil {
		t.Errorf("Close raises %v", f)
	}
}
