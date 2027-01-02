// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package retire

import (
	"context"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// brokenCounter panics at every Add.
type brokenCounter struct{}

func (brokenCounter) Add(emit.Stripe, uint64) { goroutinetest.Panic() }

// fault is the fault that arrives on ch.
func fault(t *testing.T, ch <-chan *goroutine.Fault) *goroutine.Fault {
	t.Helper()
	select {
	case f := <-ch:
		return f
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the fault")
		return nil
	}
}

// TestPanicOfATaskGoesToTheNode: a panic in a goroutine that the Holder started,
// here in the walk that ends the requests of a snapshot or in the callback of
// one request, goes on in Run at once, with its own stack. No walk and no
// callback counts as running any more, so the requests unpin and the Drain's
// Close returns, and it does not raise the fault once more.
func TestPanicOfATaskGoesToTheNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ended  emit.Counter
		cancel func()
	}{
		{"in the walk", brokenCounter{}, func() {}},
		{"in the callback of a request", &fakeCounter{}, goroutinetest.Panic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHarness(t, Config{K: 1}, false)
			x.h.endedC = tc.ended
			over := make(chan *goroutine.Fault, 1)
			go func() { over <- goroutinetest.Caught(func() { _ = x.h.Run(t.Context()) }) }()
			a := newSnap("a", nil)
			x.publish(a)
			rec := &snapshot.PinnedRequest{Cancel: tc.cancel}
			s := x.h.Pin(0, rec)
			x.publish(newSnap("b", nil))
			x.publish(newSnap("c", nil))
			x.clock.Advance(DefaultGrace)
			goroutinetest.Check(t, fault(t, over))
			x.idle()
			if n := x.h.walking.Load(); n != 0 {
				t.Errorf("%d walks run", n)
			}
			if n := len(x.h.sem); n != 0 {
				t.Errorf("%d callbacks run", n)
			}
			x.h.Unpin(s, 0, rec)
			if f := goroutinetest.Caught(func() {
				if err := x.h.Close(t.Context()); err != nil {
					t.Error(err)
				}
			}); f != nil {
				t.Errorf("Close raises the fault once more: %v", f)
			}
		})
	}
}

// TestPanicInABinding: a panic in the release or the retirement of a snapshot's
// generations goes on in what frees or retires it, here the wait of an activation and
// Close, and leaves the Holder unlocked: the Close of the Drain returns.
func TestPanicInABinding(t *testing.T) {
	for _, tc := range []struct {
		name string
		// breaks is the call of the first snapshot's Binding that panics, in use.
		breaks func(*fakeBinding)
		use    func(context.Context, *harness) error
	}{
		{"in the wait of an activation", func(b *fakeBinding) { b.onRel = goroutinetest.Panic }, func(ctx context.Context, x *harness) error {
			x.publish(newSnap("b", nil))
			return x.h.WaitActivate(ctx)
		}},
		{"in Close", func(b *fakeBinding) { b.onRetire = goroutinetest.Panic }, func(ctx context.Context, x *harness) error {
			return x.h.Close(ctx)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newHarness(t, Config{K: 1}, false)
			a := newSnap("a", x.log)
			tc.breaks(bindingOf(a))
			x.publish(a)
			goroutinetest.Check(t, goroutinetest.Caught(func() { _ = tc.use(t.Context(), x) }))
			goroutinetest.Within(t, "Close", func() {
				if err := x.h.Close(t.Context()); err != nil {
					t.Error(err)
				}
			})
		})
	}
}

// TestPanicOfATaskOfTheDrain: once Run has ended, the fault of a task goes on in
// Close, the step of the Drain that waits for the tasks.
func TestPanicOfATaskOfTheDrain(t *testing.T) {
	x := newHarness(t, Config{K: 1}, false)
	x.publish(newSnap("a", nil))
	rec := &snapshot.PinnedRequest{Cancel: goroutinetest.Panic}
	s := x.h.Pin(0, rec)
	if _, err := x.h.EndAll(t.Context(), snapshot.EndDrain); err != nil {
		t.Fatal(err)
	}
	x.h.Unpin(s, 0, rec)
	goroutinetest.Check(t, goroutinetest.Caught(func() { _ = x.h.Close(t.Context()) }))
}
