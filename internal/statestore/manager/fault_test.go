// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package manager

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// Tests of a panic on a goroutine of the Manager, and of one in a driver while
// the Manager holds its lock.

// panicDriver is a driver whose Status, or Close, panics once it is told to.
type panicDriver struct {
	*driver
	deps          statestore.Deps
	status, close atomic.Bool
}

func (d *panicDriver) Status() statestore.Status {
	if d.status.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return d.driver.Status()
}

func (d *panicDriver) Close(ctx context.Context) error {
	if d.close.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	return d.driver.Close(ctx)
}

// panicOpener opens a panicDriver, and panics itself once it is told to.
type panicOpener struct {
	opener
	broken atomic.Bool
	last   *panicDriver
}

func (o *panicOpener) open(ctx context.Context, cfg statestore.Config, deps statestore.Deps) (statestore.Driver, error) {
	if o.broken.CompareAndSwap(true, false) {
		goroutinetest.Panic()
	}
	d, err := o.opener.open(ctx, cfg, deps)
	if err != nil {
		return nil, err
	}
	o.last = &panicDriver{driver: d.(*driver), deps: deps}
	return o.last, nil
}

func (o *panicOpener) openers() Openers { return Openers{Memory: o.open, Redis: o.open} }

// TestPanicsGoOnInRun: a panic of a goroutine that works for no single call goes
// on in Run, once, and the Manager still closes.
func TestPanicsGoOnInRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause func(f *fixture, d *panicDriver)
	}{
		{name: "the poll of the drivers", cause: func(f *fixture, d *panicDriver) {
			d.status.Store(true)
			f.clk.Advance(DefaultStatusInterval)
		}},
		{name: "a goroutine of a driver", cause: func(_ *fixture, d *panicDriver) {
			goroutine.Go(goroutinetest.Panic, d.deps.Faulted)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := &panicOpener{}
			f := newFixture(t, ops.openers())
			hs := f.acquire(t, redisSpec("redis://one:6379"))
			fault := make(chan *goroutine.Fault, 1)
			go func() { fault <- goroutinetest.Caught(func() { _ = f.m.Run(t.Context()) }) }()
			if err := f.clk.BlockUntil(t.Context(), 1); err != nil {
				t.Fatal(err)
			}
			tc.cause(f, ops.last)
			select {
			case got := <-fault:
				goroutinetest.Check(t, got)
			case <-time.After(10 * time.Second):
				t.Fatal("the panic did not go on in Run")
			}
			hs.Release()
			if err := f.m.Close(t.Context()); err != nil {
				t.Errorf("Close() = %v", err)
			}
		})
	}
}

// TestPanicOfADriverClose: a driver whose Close panics failed to close, which
// the log tells with the stack, and holds up nothing.
func TestPanicOfADriverClose(t *testing.T) {
	ops := &panicOpener{}
	f := newFixture(t, ops.openers())
	hs := f.acquire(t, redisSpec("redis://one:6379"))
	ops.last.close.Store(true)
	hs.Release()
	waitFor(t, "the failed close", func() bool { return f.logs.count("state store driver close failed") == 1 })
	if stack := f.logs.stack("state store driver close failed"); !strings.Contains(stack, goroutinetest.Place) {
		t.Errorf("the record has the stack %q, want the one of the panic", stack)
	}
	if err := f.m.Close(t.Context()); err != nil {
		t.Errorf("Close() = %v", err)
	}
}

// TestPanicOfAnOpener: a panic of an opener goes on in the one that opens, the
// activation or the rotation of a URL, and leaves the Manager usable: the
// connection in use serves on, other snapshots get and release theirs, and the
// Manager closes.
func TestPanicOfAnOpener(t *testing.T) {
	ops := &panicOpener{}
	f := newFixture(t, ops.openers())
	table := newWatchedSecrets(map[secret.Ref]string{urlRef: "redis://one:6379"})
	first := f.acquire(t, fileSpec("redis://one:6379", table))

	ops.broken.Store(true)
	goroutinetest.Check(t, goroutinetest.Caught(func() { _, _ = f.m.Acquire(t.Context(), redisSpec("redis://two:6379")) }))
	ops.broken.Store(true)
	goroutinetest.Check(t, goroutinetest.Caught(func() { _ = table.rotate(urlRef, "redis://three:6379") }))

	second := f.acquire(t, redisSpec("redis://two:6379"))
	if n := len(ops.drivers()); n != 2 {
		t.Errorf("%d drivers opened, want the 2 whose opener did not panic", n)
	}
	first.Release()
	second.Release()
	if err := f.m.Close(t.Context()); err != nil {
		t.Errorf("Close() = %v", err)
	}
}
