// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// pollPause is the pause between two looks of a poll.
const pollPause = 5 * time.Millisecond

// replicaClock is the clock the replicas of a test share. It knows which calls
// it bounds are under way, and leaves each its limit in real time
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule scope"):
// a replica limits a call with AfterFunc, and waits with NewTimer or Sleep.
// Only the embedded Fake moves whatever is under way, for a test of what a
// limit does.
type replicaClock struct {
	*clocktest.Fake

	// moving is held by a move that no call may begin in.
	moving sync.Mutex
	mu     sync.Mutex
	calls  map[*callLimit]bool
}

// callLimit is the timer that limits a call.
type callLimit struct {
	clock.Timer
	c *replicaClock
}

// AfterFunc limits a call, which is under way until the timer stops or fires.
func (c *replicaClock) AfterFunc(d time.Duration, fn func()) clock.Timer {
	c.moving.Lock()
	defer c.moving.Unlock()
	l := &callLimit{c: c}
	l.begin()
	l.Timer = c.Fake.AfterFunc(d, func() {
		l.over()
		fn()
	})
	return l
}

func (l *callLimit) begin() {
	l.c.mu.Lock()
	defer l.c.mu.Unlock()
	if l.c.calls == nil {
		l.c.calls = map[*callLimit]bool{}
	}
	l.c.calls[l] = true
}

func (l *callLimit) over() {
	l.c.mu.Lock()
	defer l.c.mu.Unlock()
	delete(l.c.calls, l)
}

// Stop ends the limit of a call that is over.
func (l *callLimit) Stop() bool {
	l.over()
	return l.Timer.Stop()
}

// Reset gives the call another d.
func (l *callLimit) Reset(d time.Duration) bool {
	l.begin()
	return l.Timer.Reset(d)
}

// ResetAt gives the call until t.
func (l *callLimit) ResetAt(t time.Time) bool {
	l.begin()
	return l.Timer.ResetAt(t)
}

// leap moves the clock by d, unless a call is under way. A call that would
// begin meanwhile begins after the move.
func (c *replicaClock) leap(d time.Duration) bool {
	c.moving.Lock()
	defer c.moving.Unlock()
	c.mu.Lock()
	calls := len(c.calls)
	c.mu.Unlock()
	if calls > 0 {
		return false
	}
	c.Fake.Advance(d)
	return true
}

// Advance moves the clock by d at a step of a test. While a call is under way
// it goes no faster than real time.
func (c *replicaClock) Advance(d time.Duration) {
	for d > 0 && !c.leap(d) {
		creep := min(d, pollPause)
		c.Fake.Advance(creep)
		d -= creep
		pause()
	}
}

// walk moves the replicas' clock at a look of a poll: by d, or, while a call is
// under way, by no more than the pause between two looks.
func (h *harness) walk(d time.Duration) {
	if !h.clk.leap(d) {
		h.clk.Fake.Advance(min(d, pollPause))
	}
}

// TestWalkLeavesCallsTheirTime: a poll moves the clock no faster than real
// time while a call it bounds is under way, and by whole steps once each call
// is over or its limit has passed.
func TestWalkLeavesCallsTheirTime(t *testing.T) {
	h := newHarness(t)
	moved := func(looks int) time.Duration {
		start := h.clk.Now()
		for range looks {
			h.walk(time.Second)
		}
		return h.clk.Since(start)
	}
	if got := moved(3); got != 3*time.Second {
		t.Errorf("3 looks with no call under way moved the clock by %v, want 3s", got)
	}
	timedOut := func() { t.Error("a call under way lost its time to the looks of a poll") }
	list, read := h.clk.AfterFunc(kube.RequestTimeout, timedOut), h.clk.AfterFunc(kube.RequestTimeout, timedOut)
	if got := moved(100); got != 100*pollPause {
		t.Errorf("100 looks with two calls under way moved the clock by %v, want %v", got, 100*pollPause)
	}
	if !list.Stop() || list.Stop() {
		t.Error("Stop does not report whether the limit was still to come")
	}
	if got := moved(1); got != pollPause {
		t.Errorf("a look with one call under way moved the clock by %v, want %v", got, pollPause)
	}
	read.Stop()
	if got := moved(1); got != time.Second {
		t.Errorf("a look after the calls moved the clock by %v, want 1s", got)
	}
	passed := false
	h.clk.AfterFunc(pollPause, func() { passed = true })
	if got := moved(2); !passed || got != pollPause+time.Second {
		t.Errorf("two looks past a call's limit moved the clock by %v, want %v, its end %t", got, pollPause+time.Second, passed)
	}
}

// TestStepLeavesCallsTheirTime: the step to the next one-time code is longer
// than a request to the API server may take, and takes none of its time from one
// that is under way or that begins meanwhile. A limit that nothing ends passes.
func TestStepLeavesCallsTheirTime(t *testing.T) {
	h := newHarness(t)
	timedOut := func() { t.Error("a call lost its time to a step of the test") }
	step := func(what string) {
		t.Helper()
		from := h.clk.Now()
		h.nextStep()
		if got := h.clk.Since(from); got != 30*time.Second {
			t.Errorf("%s: the step moved the clock by %v, want 30s", what, got)
		}
	}

	list := h.clk.AfterFunc(kube.RequestTimeout, timedOut)
	h.clk.AfterFuncAt(h.clk.Now().Add(3*pollPause), func() { list.Stop() })
	step("with a call under way")

	var read clock.Timer
	begun := make(chan struct{})
	h.clk.AfterFuncAt(h.clk.Now().Add(10*time.Second), func() {
		go func() {
			defer close(begun)
			read = h.clk.AfterFunc(kube.RequestTimeout, timedOut)
		}()
		// The call begins now, or waits for the end of the step.
		select {
		case <-begun:
		case <-time.After(20 * pollPause):
		}
	})
	step("with a call that begins meanwhile")
	<-begun
	h.clk.Fake.Advance(kube.RequestTimeout - 1)
	if !read.Stop() {
		t.Error("a call that began at a step of the test had less than its time")
	}

	passed := false
	silent := h.clk.AfterFunc(pollPause, func() { passed = true })
	step("with a call that does not end")
	if !passed {
		t.Error("the limit of a call that does not end did not pass")
	}

	silent.Reset(kube.RequestTimeout)
	from := h.clk.Now()
	h.walk(time.Second)
	if got := h.clk.Since(from); got != pollPause {
		t.Errorf("a look while a call has more time moved the clock by %v, want %v", got, pollPause)
	}
}
