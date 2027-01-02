// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration && linux

package control_test

import (
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
)

// epoch is the start of every deployment's clock.
func epoch() time.Time { return time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC) }

const (
	// realBound bounds every wait in real time: hashicorp/raft, the sockets
	// and the disks run on it.
	realBound = 90 * time.Second
	// calm is how many looks in a row must find the process idle before the
	// clock moves, and look the pause between two.
	calm = 4
	look = 100 * time.Microsecond
	// settleBound ends the wait for an idle process, so one that never is
	// slows the clock and does not stop it, and electionBound the one for a
	// leader.
	settleBound   = 2 * time.Second
	electionBound = 10 * electionTimeout
	// The clock moves by an eighth of the time a wait took so far, from
	// minStep to maxStep: what follows from the last event is seen in fine
	// steps, and a wait of minutes takes no longer than it must.
	minStep = 250 * time.Millisecond
	maxStep = 3 * time.Second
	// patience is how long a call may take before the clock moves for it.
	patience = 50 * time.Millisecond
)

// driver moves the one fake clock that every instance of a deployment
// shares. It moves the clock only once the process is idle: whatever the
// time so far made due has run then, so a timer that bounds work, such as
// the 60 s of an ACK, never outruns the work on a busy machine.
type driver struct {
	*clocktest.Fake
	samples []metrics.Sample
	// parked is how many goroutines sit in a system call while the process
	// is idle.
	parked uint64
	// each runs as the clock moves, on the goroutine that moves it: what a
	// case does all the while, such as sending requests.
	each []func()
	// led reports whether every deployment that can have a leader has one.
	led func() bool
	// waits reports whether this process waits for another one, which the
	// runtime does not tell from a process that is idle.
	waits func() bool
}

// newDriver returns a driver at epoch.
func newDriver(t *testing.T) *driver {
	t.Helper()
	d := &driver{Fake: clocktest.New(epoch()), led: func() bool { return true }, waits: func() bool { return false }, samples: []metrics.Sample{
		{Name: "/sched/goroutines/running:goroutines"}, {Name: "/sched/goroutines/runnable:goroutines"}, {Name: "/sched/goroutines/not-in-go:goroutines"},
	}}
	metrics.Read(d.samples)
	for _, s := range d.samples {
		if s.Value.Kind() != metrics.KindUint64 {
			t.Fatalf("the runtime has no metric %s, which tells when the process is idle", s.Name)
		}
	}
	return d
}

// pause is the pause between two looks at a condition in real time.
func pause(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	<-t.C
}

// settle waits until the process is idle and no deployment is without the
// leader it can have. So an election takes no time of the clock, neither one
// that a case brings about nor one that a busy machine does.
func (d *driver) settle() {
	d.idle()
	for deadline := time.Now().Add(electionBound); !d.led() && time.Now().Before(deadline); d.idle() {
		pause(time.Millisecond)
	}
}

// idle waits until the process is idle: this goroutine is the only one that
// runs, none is ready to, none is in a system call, such as the fsync of a
// raft entry, and nothing waits for a database, on several looks in a row.
func (d *driver) idle() {
	deadline := time.Now().Add(settleBound)
	least := ^uint64(0)
	for n := 0; n < calm; {
		pause(look)
		metrics.Read(d.samples)
		running, runnable, away := d.samples[0].Value.Uint64(), d.samples[1].Value.Uint64(), d.samples[2].Value.Uint64()
		if least = min(least, away); running <= 1 && runnable == 0 && away <= d.parked && !d.waits() {
			n++
			continue
		}
		n = 0
		if time.Now().After(deadline) {
			// A goroutine that stays in a system call, such as one that waits
			// for a file lock, is part of the idle process from now on.
			d.parked = least
			return
		}
	}
}

// meanwhile runs what a case does all the while.
func (d *driver) meanwhile() {
	for _, fn := range d.each {
		fn()
	}
}

// step runs what a case does all the while and moves the clock once the
// process is idle.
func (d *driver) step(by time.Duration) {
	d.meanwhile()
	d.settle()
	d.Advance(by)
}

// skip moves the clock by total at once, for what lasts days: a process
// that was suspended for as long sees no more of the time between.
func (d *driver) skip(total time.Duration) {
	d.settle()
	d.Jump(total)
}

// run runs fn, which ends by itself, and moves the clock when it takes
// long: a request may wait for what only the clock decides.
func (d *driver) run(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	for deadline := time.Now().Add(realBound); ; d.step(minStep) {
		timer := time.NewTimer(patience)
		select {
		case <-done:
			timer.Stop()
			return
		case <-timer.C:
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s of real time", what, realBound)
		}
	}
}

// during runs fn at every step of the clock until the function it returns
// is called.
func (d *driver) during(fn func()) (stop func()) {
	d.each = append(d.each, fn)
	n := len(d.each) - 1
	return func() { d.each[n] = func() {} }
}

// until moves the clock until cond holds, and returns once the process is
// idle: what follows without the clock has then happened too, such as the
// answer of a Node that enforces what it was sent before it acknowledges it.
// It fails the test when cond does not hold within realBound, or within
// limit of the clock's time when limit is not zero.
func (d *driver) until(t *testing.T, what string, limit time.Duration, cond func() bool) {
	t.Helper()
	began, deadline := d.Now(), time.Now().Add(realBound)
	for !cond() {
		d.settle()
		if cond() {
			return
		}
		took := d.Now().Sub(began)
		if limit > 0 && took >= limit {
			t.Fatalf("%s: not within %s", what, limit)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %s of real time, %s of the clock's", what, realBound, took)
		}
		d.step(max(minStep, min(maxStep, took/8)))
	}
	d.settle()
}

// walk moves the clock by total in steps no wait is outrun by.
func (d *driver) walk(total time.Duration) {
	for end := d.Now().Add(total); ; {
		left := end.Sub(d.Now())
		if left <= 0 {
			return
		}
		d.step(min(maxStep, left))
	}
}

// fresh moves the clock until an instance's /metrics is collected anew: a
// page is reused for a moment.
func (d *driver) fresh() { d.walk(aggregate.ReuseWindow) }

// pace moves the clock no faster than real time until cond holds, for what
// raft, the sockets and the disks decide: nothing that runs on the clock
// outruns an election.
func (d *driver) pace(t *testing.T, what string, cond func() bool) {
	t.Helper()
	last := time.Now()
	ran := last
	for deadline := last.Add(realBound); !cond(); {
		pause(time.Millisecond)
		now := time.Now()
		if now.After(deadline) {
			t.Fatalf("%s: not within %s of real time", what, realBound)
		}
		if now.Sub(ran) >= minStep {
			d.meanwhile()
			ran = now
		}
		d.Advance(now.Sub(last))
		last = now
	}
}

// holds checks that cond holds at every step of total.
func (d *driver) holds(t *testing.T, what string, total time.Duration, cond func() bool) {
	t.Helper()
	for end := d.Now().Add(total); ; d.step(min(maxStep, end.Sub(d.Now()))) {
		d.settle()
		if !cond() {
			t.Fatalf("%s: no longer after %s", what, total-end.Sub(d.Now()))
		}
		if !d.Now().Before(end) {
			return
		}
	}
}

// tail returns the last n lines of a log.
func tail(log string, n int) string {
	lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
