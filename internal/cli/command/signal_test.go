// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// Tests for SignalContext, with injected os/signal hooks.

// fakeSignals records the hook calls and delivers signals by hand.
type fakeSignals struct {
	mu      sync.Mutex
	ch      chan<- os.Signal
	watched []os.Signal
	stopped bool
	resets  [][]os.Signal
}

func (f *fakeSignals) hooks() signalHooks {
	return signalHooks{
		notify: func(c chan<- os.Signal, sig ...os.Signal) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.ch, f.watched = c, sig
		},
		stop: func(c chan<- os.Signal) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if c == f.ch {
				f.stopped = true
			}
		},
		reset: func(sig ...os.Signal) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.resets = append(f.resets, sig)
		},
	}
}

func (f *fakeSignals) send(s os.Signal) {
	f.mu.Lock()
	ch := f.ch
	f.mu.Unlock()
	ch <- s
}

func (f *fakeSignals) resetCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.resets)
}

func waitDone(ctx context.Context, t *testing.T) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("context not canceled")
	}
}

func TestSignalContextSIGINT(t *testing.T) {
	var fs fakeSignals
	ctx, stop := signalContext(context.Background(), fs.hooks())
	defer stop()
	if !slices.Equal(fs.watched, []os.Signal{os.Interrupt, syscall.SIGTERM}) {
		t.Fatalf("watched %v, want SIGINT and SIGTERM", fs.watched)
	}
	if cap(fs.ch) != 1 {
		t.Errorf("channel capacity %d, want 1", cap(fs.ch))
	}
	fs.send(os.Interrupt)
	waitDone(ctx, t)
	in, ok := errors.AsType[Interrupted](context.Cause(ctx))
	if !ok || in.Signal != os.Interrupt {
		t.Fatalf("cause = %v, want Interrupted{SIGINT}", context.Cause(ctx))
	}
	if Code(ctx, ctx.Err()) != ExitInterrupted {
		t.Errorf("Code = %d, want 130", Code(ctx, ctx.Err()))
	}
	// The second SIGINT restores the default handling.
	fs.send(os.Interrupt)
	deadline := time.Now().Add(5 * time.Second)
	for fs.resetCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	fs.mu.Lock()
	resets := slices.Clone(fs.resets)
	fs.mu.Unlock()
	if len(resets) != 1 || !slices.Equal(resets[0], []os.Signal{os.Interrupt}) {
		t.Fatalf("resets = %v, want one reset of SIGINT", resets)
	}
}

func TestSignalContextSIGTERM(t *testing.T) {
	var fs fakeSignals
	ctx, stop := signalContext(context.Background(), fs.hooks())
	fs.send(syscall.SIGTERM)
	waitDone(ctx, t)
	fs.send(os.Interrupt) // a later signal keeps the first cause
	stop()
	in, ok := errors.AsType[Interrupted](context.Cause(ctx))
	if !ok || in.Signal != syscall.SIGTERM {
		t.Fatalf("cause = %v, want Interrupted{SIGTERM}", context.Cause(ctx))
	}
	if Code(ctx, ctx.Err()) != ExitTerminated {
		t.Errorf("Code = %d, want 143", Code(ctx, ctx.Err()))
	}
	if fs.resetCount() != 0 {
		t.Errorf("SIGTERM then one SIGINT reset the handling")
	}
}

func TestSignalContextStop(t *testing.T) {
	before := runtime.NumGoroutine()
	var fs fakeSignals
	ctx, stop := signalContext(context.Background(), fs.hooks())
	stop()
	stop() // idempotent
	if !fs.stopped {
		t.Error("stop did not unregister the channel")
	}
	waitDone(ctx, t)
	if _, ok := errors.AsType[Interrupted](context.Cause(ctx)); ok {
		t.Errorf("stop set cause %v", context.Cause(ctx))
	}
	if Code(ctx, nil) != ExitOK {
		t.Errorf("Code after stop = %d, want 0", Code(ctx, nil))
	}
	// The goroutine has exited once stop returns.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("goroutines %d after stop, %d before", n, before)
	}
}

func TestSignalContextParent(t *testing.T) {
	var fs fakeSignals
	parent, cancel := context.WithCancel(context.Background())
	ctx, stop := signalContext(parent, fs.hooks())
	defer stop()
	cancel()
	waitDone(ctx, t)
	if Code(ctx, ctx.Err()) != ExitNoResult {
		t.Errorf("parent cancel is not an interruption")
	}
}

// TestSignalContextFault: a panic of the goroutine that takes the signals goes on in
// stop, once, and the context has ended.
func TestSignalContextFault(t *testing.T) {
	var fs fakeSignals
	h := fs.hooks()
	resetting := make(chan struct{})
	h.reset = func(...os.Signal) {
		close(resetting)
		goroutinetest.Panic()
	}
	ctx, stop := signalContext(t.Context(), h)
	fs.send(os.Interrupt)
	waitDone(ctx, t)
	// The second SIGINT restores the default handling, with this reset.
	fs.send(os.Interrupt)
	<-resetting
	stopping := goroutinetest.Run(t, "stop", stop)
	goroutinetest.Check(t, stopping())
	if !fs.stopped {
		t.Error("stop did not unregister the channel")
	}
	if Code(ctx, ctx.Err()) != ExitInterrupted {
		t.Errorf("Code = %d, want that of the first signal", Code(ctx, ctx.Err()))
	}
	goroutinetest.Within(t, "a second stop", stop)
}

// TestInterruptedCode: an invocation a signal ended exits 128 plus the
// signal's number, 130 for SIGINT and 143 for SIGTERM.
func TestInterruptedCode(t *testing.T) {
	cases := []struct {
		signal os.Signal
		want   int
	}{
		{os.Interrupt, ExitInterrupted},
		{syscall.SIGINT, 130},
		{syscall.SIGTERM, ExitTerminated},
		{syscall.SIGHUP, 129},
		{nil, ExitInterrupted},
	}
	for _, c := range cases {
		if got := (Interrupted{Signal: c.signal}).Code(); got != c.want {
			t.Errorf("Interrupted{%v}.Code() = %d, want %d", c.signal, got, c.want)
		}
	}
	for code, want := range map[int]bool{0: false, 1: false, 2: false, 3: false, 128: false, 129: true, 130: true, 143: true, 192: true, 193: false} {
		if got := isSignalCode(code); got != want {
			t.Errorf("isSignalCode(%d) = %v, want %v", code, got, want)
		}
	}
}

func TestInterruptedError(t *testing.T) {
	cases := map[string]os.Signal{
		"interrupted by SIGINT":                     os.Interrupt,
		"interrupted by SIGTERM":                    syscall.SIGTERM,
		"interrupted by signal":                     nil,
		"interrupted by " + syscall.SIGHUP.String(): syscall.SIGHUP,
	}
	for want, s := range cases {
		if got := (Interrupted{Signal: s}).Error(); got != want {
			t.Errorf("Interrupted{%v}.Error() = %q, want %q", s, got, want)
		}
	}
}
