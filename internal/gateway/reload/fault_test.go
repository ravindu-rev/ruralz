// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/lkg"
	"github.com/ravindu-rev/ruralz/internal/gateway/source"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/proc"
)

// Tests of a panic on a goroutine of the loader and of the admin sockets.

// brokenSource is a source whose Run panics once broken is closed.
type brokenSource struct {
	*fakeSource
	broken chan struct{}
}

func (s brokenSource) Run(ctx context.Context) error {
	select {
	case <-s.broken:
		goroutinetest.Panic()
	case <-ctx.Done():
	}
	return nil
}

// TestPanicOfTheWatcherGoesOnInRun: a panic of the goroutine that watches the
// source ends the loop, goes on in Run with the stack it had, and ends the
// deliveries that wait, which nothing answers any more.
func TestPanicOfTheWatcherGoesOnInRun(t *testing.T) {
	c := &control{refused: map[string]bool{}}
	boot, booted := delivery(t, "A", rolloutOne, "k1")
	boot.Trigger = source.TriggerBoot
	r := newRig(t, withControl(c), withSource(boot))
	src := brokenSource{fakeSource: r.src, broken: make(chan struct{})}
	r.cfg.Source = src
	l, err := New(r.cfg)
	if err != nil {
		t.Fatal(err)
	}
	r.l = l

	ctx, cancel := context.WithCancel(context.Background())
	retired, fault := make(chan error, 1), make(chan *goroutine.Fault, 1)
	go func() { retired <- r.holder.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-retired; err != nil {
			t.Errorf("the retirer ended with %v", err)
		}
	})
	go func() { fault <- goroutinetest.Caught(func() { _ = l.Run(ctx) }) }()
	if o := booted.next(); !o.Active {
		t.Fatalf("the boot delivery ended %+v, want the Revision active", o)
	}
	r.booted()
	if _, err := l.Hold(t.Context()); err != nil {
		t.Fatal(err)
	}
	pending, out := delivery(t, "B", rolloutTwo, "k1")
	l.Offer(pending)

	close(src.broken)
	select {
	case f := <-fault:
		goroutinetest.Check(t, f)
	case <-time.After(bound):
		t.Fatal("Run did not end with the panic of the watcher")
	}
	if o := out.next(); o != (source.Outcome{}) {
		t.Errorf("the pending delivery ended %+v, want no answer", o)
	}
	late, out := delivery(t, "C", rolloutTwo, "k1")
	l.Offer(late)
	if o := out.next(); o != (source.Outcome{}) {
		t.Errorf("the late delivery ended %+v, want no answer", o)
	}
}

// TestPanicOfAWriteOfLastKnownGood: a panic while what a restart needs is kept
// is a failed write, logged with its stack, without its value, and tried again.
func TestPanicOfAWriteOfLastKnownGood(t *testing.T) {
	cache := &fakeCache{keepFn: func(context.Context) error { goroutinetest.Panic(); return nil }}
	r := newRig(t, withCache(cache))
	r.src.loadFn = func(context.Context) source.Load { return load(r.needing("A")) }
	r.start()
	r.booted()
	waitFor(t, "the failed write", func() bool { return len(r.logs.find("Last-Known-Good write failed")) == 1 })
	rec := r.logs.find("Last-Known-Good write failed")[0]
	if stack, _ := rec.attrs[catalog.KeyStack].(string); !strings.Contains(stack, goroutinetest.Place) {
		t.Errorf("the record has the stack %q, want the one of the panic", stack)
	}
	goroutinetest.NoValue(t, "the record", fmt.Sprint(rec.attrs))
	if !r.store.Failing() {
		t.Error("the Node is not degraded with lkg_write_failed")
	}
	cache.answer(nil)
	r.armed(lkg.RetryDelay(1))
	r.clk.Advance(lkg.RetryDelay(1))
	waitFor(t, "the next write", func() bool { return r.names("A") })
}

// brokenMeter binds the label sets of no snapshot: it panics.
type brokenMeter struct{}

func (brokenMeter) Bind(emit.Plan) emit.Binding { goroutinetest.Panic(); return nil }

// metered is the plan of a snapshot that has metrics.
type metered struct{ emit.Plan }

// TestPanicAtTheSwap: a panic while a snapshot is published, which happens
// under the loader's lock, rejects the Revision like any other fault, and the
// loader goes on. The log does not have the value of the panic, which may hold a
// part of a secret.
func TestPanicAtTheSwap(t *testing.T) {
	r := newRig(t, func(r *rig) { r.cfg.Meter = brokenMeter{} })
	r.comp.script(rev("B").Digest, func(_ context.Context, in compile.Input) (Compiled, diag.List, error) {
		c := r.comp.make(in)
		c.snap.Metrics = metered{}
		return c, nil, nil
	})
	r.start()
	r.booted()
	r.l.Offer(load(result("B")))
	waitFor(t, "the fault", func() bool { return r.metrics.rejections("RZ-CFG-045") == 1 })
	r.idle()
	if r.active() != rev("A").Digest {
		t.Errorf("%s is active, want A", r.active().Short())
	}
	recs := r.logs.find("fault while activating")
	if len(recs) != 1 {
		t.Fatalf("records %+v, want one", recs)
	}
	if stack, _ := recs[0].attrs[catalog.KeyStack].(string); !strings.Contains(stack, goroutinetest.Place) {
		t.Errorf("the record has the stack %q, want the one of the panic", stack)
	}
	goroutinetest.NoValue(t, "the log", fmt.Sprint(r.logs.find("")))
	r.l.Offer(load(result("C")))
	r.waitActive("C")
}

// panicServer is an admin server whose Serve panics.
type panicServer struct{}

func (panicServer) Serve(net.Listener) error { goroutinetest.Panic(); return nil }

// TestPanicOfTheAdminServerIsFatal: a panic of a Serve goes to Fail as an error
// does, with the stack it had, and Close still returns.
func TestPanicOfTheAdminServerIsFatal(t *testing.T) {
	failed := make(chan error, 1)
	a, err := NewAdminSocket(AdminSocketConfig{
		Server: panicServer{}, Hosts: []string{"127.0.0.1"}, Steer: true, Fail: func(err error) { failed <- err },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Bind(t.Context(), proc.FreePort(t)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-failed:
		if got, want := err.Error(), "panicked with a value of type string"; got != want {
			t.Errorf("Fail(%q), want %q", got, want)
		}
		goroutinetest.CheckError(t, err)
	case <-time.After(bound):
		t.Fatal("a panicking Serve did not reach Fail")
	}
	if err := a.Close(); err != nil {
		t.Errorf("Close() = %v", err)
	}
}
