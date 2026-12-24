// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/kube"
)

// pollPause is the pause between two looks of a poll.
const pollPause = 5 * time.Millisecond

// replicaClock is the clock the replicas of a test share. It knows how many
// calls it bounds are under way: a replica limits a call with AfterFunc, and
// waits with NewTimer or Sleep.
type replicaClock struct {
	*clocktest.Fake
	calls atomic.Int64
}

// callLimit is the timer that limits a call.
type callLimit struct {
	clock.Timer
	over func()
}

// AfterFunc limits a call, which is under way until the timer stops or fires.
func (c *replicaClock) AfterFunc(d time.Duration, fn func()) clock.Timer {
	c.calls.Add(1)
	over := sync.OnceFunc(func() { c.calls.Add(-1) })
	return &callLimit{over: over, Timer: c.Fake.AfterFunc(d, func() {
		over()
		fn()
	})}
}

// Stop ends the limit of a call that is over.
func (l *callLimit) Stop() bool {
	l.over()
	return l.Timer.Stop()
}

// walk moves the replicas' clock at a look of a poll: by d, or, while a call
// the clock bounds is under way, by no more than the pause between two looks,
// so that a fetch or a request has its limit in real time
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule scope").
func (h *harness) walk(d time.Duration) {
	if h.clk.calls.Load() > 0 {
		d = min(d, pollPause)
	}
	h.clk.Advance(d)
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
