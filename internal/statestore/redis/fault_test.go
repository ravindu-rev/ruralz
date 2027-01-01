// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package redis

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/rueidis"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Tests of a panic on a goroutine of the driver: the one of a call ends that
// call, a dial fails, and any other goes to the owner of the driver.

// panicClient is the State client until broken is set, when its next command
// panics, once hold is closed if there is one.
type panicClient struct {
	rueidis.Client
	broken atomic.Bool
	hold   chan struct{}
}

func (c *panicClient) Do(ctx context.Context, cmd rueidis.Completed) rueidis.RedisResult {
	if c.broken.CompareAndSwap(true, false) {
		if c.hold != nil {
			<-c.hold
		}
		goroutinetest.Panic()
	}
	return c.Client.Do(ctx, cmd)
}

// breakClient has the next command of the State client panic.
func (f *fixture) breakClient(hold chan struct{}) {
	f.t.Helper()
	f.ready()
	f.awaitIdle()
	c := &panicClient{Client: f.d.loadClient(), hold: hold}
	c.broken.Store(true)
	f.d.client.Store(&clientRef{c: c})
}

// TestPanicOfACall: a panic while a call is sent goes on in the caller that
// waits for the reply, with the stack it had; its slot comes back, the shard
// counts a failure, and the next call goes through.
func TestPanicOfACall(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	f.breakClient(nil)
	c := gcraCall(statestore.DigestOf("k"), oneLimit())
	goroutinetest.Check(t, goroutinetest.Caught(func() { f.consume(c) }))
	if n := f.gate.Len(); n != 0 {
		t.Errorf("%d calls in flight after the panic, want none", n)
	}
	waitFor(t, "the goroutine to end", func() bool { return f.d.goroutines.Load() == 0 })
	next := gcraCall(statestore.DigestOf("k"), oneLimit())
	if f.consume(next); next.Err != nil || !next.Done {
		t.Errorf("the next call: Done %v Err %v", next.Done, next.Err)
	}
}

// TestPanicOfACallThatWasLeft: when the caller left at its timeout, the panic
// ends nothing but the trip: the slot comes back and the log has the fault.
func TestPanicOfACallThatWasLeft(t *testing.T) {
	f := newFixture(t, fixtureOptions{})
	hold := make(chan struct{})
	f.breakClient(hold)
	c := gcraCall(statestore.DigestOf("k"), oneLimit())
	f.advanceUntil(background(func() { f.consume(c) }), 10*time.Millisecond)
	if c.Err != statestore.ErrTimeout {
		t.Fatalf("Err %v, want RZ-STS-001", c.Err)
	}
	close(hold)
	waitFor(t, "the slot to come back", func() bool { return f.gate.Len() == 0 })
	waitFor(t, "the goroutine to end", func() bool { return f.d.goroutines.Load() == 0 })
	waitFor(t, "the record", func() bool { return f.logs.count("state store call panicked") == 1 })
	if text := f.logs.text(); !strings.Contains(text, goroutinetest.Place) || strings.Contains(text, goroutinetest.Value) {
		t.Errorf("the log does not have the stack of the panic alone, without its value:\n%s", text)
	}
}

// TestPanicOfADial: a dial runs on a goroutine of rueidis, which recovers
// nothing. A panic of it is a failed dial, and the next one opens a connection.
func TestPanicOfADial(t *testing.T) {
	const refused = "state store refuses scripts; script calls fail with RZ-STS-005"
	clk := clocktest.New(start())
	srv := newFakeServer(t, clk, fakeOptions{scriptsOff: "ERR unknown command 'SCRIPT'"})
	logs := &logRecorder{}
	d, err := New(t.Context(), statestore.Config{Driver: statestore.DriverRedis, URL: srv.url()}, statestore.Deps{
		Clock: clk, Logger: goroutinetest.Logger(logs, refused), Fault: func(f goroutine.Fault) { t.Errorf("the owner hears of %v", f) },
	}, Options{Rand: lowRand})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close(context.Background()) })
	waitFor(t, "the failed dial", func() bool { return logs.count("state store dial failed") == 1 })
	if text := logs.text(); !strings.Contains(text, goroutinetest.Place) {
		t.Errorf("the log does not have the stack of the panic:\n%s", text)
	}
	waitFor(t, "the State client", func() bool {
		clk.Advance(time.Second)
		return d.loadClient() != nil
	})
}

// TestPanicOfTheMaintenance: it goes to the owner of the driver, and Close does
// not wait for the goroutine that is gone.
func TestPanicOfTheMaintenance(t *testing.T) {
	clk := goroutinetest.NewClock(clocktest.New(start()))
	srv := newFakeServer(t, clk, fakeOptions{})
	heard := make(chan goroutine.Fault, 1)
	clk.BreakWait()
	d, err := New(t.Context(), statestore.Config{Driver: statestore.DriverRedis, URL: srv.url()}, statestore.Deps{
		Clock: clk, Fault: func(f goroutine.Fault) { heard <- f },
	}, Options{Rand: lowRand})
	if err != nil {
		t.Fatal(err)
	}
	fault := <-heard
	goroutinetest.Check(t, &fault)
	if err := d.Close(t.Context()); err != nil {
		t.Errorf("Close() = %v", err)
	}
}
