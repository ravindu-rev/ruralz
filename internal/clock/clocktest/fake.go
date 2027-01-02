// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package clocktest provides a manually advanced clock.Clock for tests.
package clocktest

import (
	"context"
	"slices"
	"sync"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Fake is a clock.Clock whose time moves only through Advance, Set and
// Jump. Timers with a positive duration fire synchronously inside them, in
// deadline order, and their AfterFunc callbacks run on the goroutine that
// calls them. Like clock.Real, a zero or negative duration, or a deadline
// not after the time, fires at once: NewTimer's and NewTimerAt's channel
// is already filled, AfterFunc and AfterFuncAt run their callback in a new
// goroutine, and Sleep returns without waiting.
type Fake struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	// changed is closed, then cleared, whenever the armed timers change,
	// waking BlockUntil; nil while nobody waits.
	changed chan struct{}
}

// New returns a Fake set to start.
func New(start time.Time) *Fake { return &Fake{now: start} }

// Now returns the fake time.
func (f *Fake) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Since returns the fake time elapsed since t.
func (f *Fake) Since(t time.Time) time.Duration { return f.Now().Sub(t) }

// NewTimer returns a timer whose channel receives on Advance, or at once
// when d <= 0.
func (f *Fake) NewTimer(d time.Duration) clock.Timer {
	return f.add(&fakeTimer{f: f, ch: make(chan time.Time, 1)}, d)
}

// AfterFunc returns a timer that calls fn on Advance, or at once in a new
// goroutine when d <= 0.
func (f *Fake) AfterFunc(d time.Duration, fn func()) clock.Timer {
	return f.add(&fakeTimer{f: f, fn: fn}, d)
}

// NewTimerAt returns a timer whose channel receives once the time reaches
// t, at once when it already has: the deadline holds whatever Advance ran
// since the caller computed it.
func (f *Fake) NewTimerAt(t time.Time) clock.Timer {
	return f.arm(&fakeTimer{f: f, ch: make(chan time.Time, 1)}, func(time.Time) time.Time { return t })
}

// AfterFuncAt returns a timer that calls fn once the time reaches t, or at
// once in a new goroutine when it already has.
func (f *Fake) AfterFuncAt(t time.Time, fn func()) clock.Timer {
	return f.arm(&fakeTimer{f: f, fn: fn}, func(time.Time) time.Time { return t })
}

// Sleep blocks until Advance passes d or ctx is done; d <= 0 returns at
// once (ctx.Err() when ctx is already done).
func (f *Fake) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := f.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C():
		return nil
	}
}

// Advance moves time forward by d and fires every timer due by then.
func (f *Fake) Advance(d time.Duration) { f.Set(f.Now().Add(d)) }

// Set moves time to t (never backwards) and fires every timer due by then.
func (f *Fake) Set(t time.Time) {
	for {
		f.mu.Lock()
		if t.Before(f.now) {
			t = f.now
		}
		slices.SortStableFunc(f.timers, func(a, b *fakeTimer) int { return a.at.Compare(b.at) })
		if len(f.timers) == 0 || f.timers[0].at.After(t) {
			f.now = t
			f.mu.Unlock()
			return
		}
		ft := f.timers[0]
		f.timers = f.timers[1:]
		f.changedLocked()
		f.now = ft.at
		at := ft.at
		f.mu.Unlock()
		ft.fire(false, at)
	}
}

// Pass is Advance as time passes in a bubble of testing/synctest, in which the
// caller is: each deadline comes only once every goroutine of the bubble is at
// rest, and so are they all when Pass returns. A goroutine that a timer woke
// sees the time that it was woken at, and no time is up for work that takes none.
func (f *Fake) Pass(d time.Duration) {
	end := f.Now().Add(max(d, 0))
	for synctest.Wait(); ; synctest.Wait() {
		at, armed := f.Next()
		if !armed || at.After(end) {
			break
		}
		f.Set(at)
	}
	f.Set(end)
}

// Jump moves time forward by d at once, as after a stall: the clock reads
// the new time before the timers due by then fire, in deadline order, so a
// goroutine a timer wakes, or a callback, sees only the end of the jump,
// where Advance shows each timer's deadline while it fires. A timer armed
// while they fire is due after the new time and waits.
func (f *Fake) Jump(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(max(d, 0))
	t := f.now
	f.mu.Unlock()
	for {
		f.mu.Lock()
		slices.SortStableFunc(f.timers, func(a, b *fakeTimer) int { return a.at.Compare(b.at) })
		if len(f.timers) == 0 || f.timers[0].at.After(t) {
			f.mu.Unlock()
			return
		}
		ft := f.timers[0]
		f.timers = f.timers[1:]
		f.changedLocked()
		at := ft.at
		f.mu.Unlock()
		ft.fire(false, at)
	}
}

// Pending returns the number of armed timers.
func (f *Fake) Pending() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.timers)
}

// Next returns when the first armed timer is due; false while none is armed. A
// test that advances from one deadline to the next, and lets the goroutines a
// timer woke come to rest in between, has each of them see the time it was
// woken at.
func (f *Fake) Next() (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.timers) == 0 {
		return time.Time{}, false
	}
	return slices.MinFunc(f.timers, func(a, b *fakeTimer) int { return a.at.Compare(b.at) }).at, true
}

// BlockUntil blocks until exactly n timers are armed, the count Pending
// returns, or until ctx is done, returning ctx.Err() then. A test calls it
// before Advance to wait until the goroutines it drives have armed the
// timers they block on: the advance then fires exactly those timers, and
// never races a goroutine that is still running, as advancing after a
// real-time sleep does.
func (f *Fake) BlockUntil(ctx context.Context, n int) error {
	return f.blockUntil(ctx, func() bool { return len(f.timers) == n })
}

// BlockUntilDue blocks until a timer due at at is armed, or until ctx is
// done, returning ctx.Err() then. A goroutine that arms a timer for work
// due at a known time reads the clock, then arms the timer for what is
// left: an Advance between the two arms it that much late. A test calls
// BlockUntilDue before that Advance, which then fires the timer, however
// many other timers come and go meanwhile.
func (f *Fake) BlockUntilDue(ctx context.Context, at time.Time) error {
	return f.BlockUntilAllDue(ctx, at, 1)
}

// BlockUntilAllDue is BlockUntilDue for n timers due at at. Where several
// goroutines arm one each for the same time, the first timer says nothing
// about the others: an Advance would leave those behind.
func (f *Fake) BlockUntilAllDue(ctx context.Context, at time.Time, n int) error {
	return f.blockUntil(ctx, func() bool {
		due := 0
		for _, ft := range f.timers {
			if ft.at.Equal(at) {
				due++
			}
		}
		return due >= n
	})
}

// BlockUntilAwaited is BlockUntilDue for a timer with a channel, which a
// goroutine waits for. An AfterFunc timer due at the same time, such as
// one that bounds log lines, says nothing about that goroutine.
func (f *Fake) BlockUntilAwaited(ctx context.Context, at time.Time) error {
	return f.blockUntil(ctx, func() bool {
		return slices.ContainsFunc(f.timers, func(ft *fakeTimer) bool { return ft.ch != nil && ft.at.Equal(at) })
	})
}

// Awaited reports whether a goroutine waits for a time from first to last, both
// included. As with BlockUntilAwaited, an AfterFunc timer says nothing about that. A
// clock that moved while the goroutine read it leaves a test with such a span.
func (f *Fake) Awaited(first, last time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.timers, func(ft *fakeTimer) bool {
		return ft.ch != nil && !ft.at.Before(first) && !ft.at.After(last)
	})
}

// blockUntil blocks until ok holds, which it asks with f.mu held after
// every change of the armed timers, or until ctx is done.
func (f *Fake) blockUntil(ctx context.Context, ok func() bool) error {
	for {
		f.mu.Lock()
		if ok() {
			f.mu.Unlock()
			return nil
		}
		if f.changed == nil {
			f.changed = make(chan struct{})
		}
		changed := f.changed
		f.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// changedLocked wakes the callers of blockUntil after the armed timers
// changed; the caller holds f.mu.
func (f *Fake) changedLocked() {
	if f.changed != nil {
		close(f.changed)
		f.changed = nil
	}
}

// add arms ft to fire after d; d <= 0 fires it at once without arming.
func (f *Fake) add(ft *fakeTimer, d time.Duration) *fakeTimer {
	return f.arm(ft, func(now time.Time) time.Time { return now.Add(d) })
}

// arm arms ft to fire at the deadline deadline returns for the time, read
// under f.mu; a deadline not after the time fires ft at once without
// arming it. ft.at is written only under f.mu, and the fire time is read
// under it too, so a Reset on one goroutine never races an Advance on
// another.
func (f *Fake) arm(ft *fakeTimer, deadline func(now time.Time) time.Time) *fakeTimer {
	f.mu.Lock()
	at := deadline(f.now)
	due := at.After(f.now)
	if !due {
		at = f.now
	}
	ft.at = at
	if due {
		f.timers = append(f.timers, ft)
		f.changedLocked()
	}
	f.mu.Unlock()
	if !due {
		ft.fire(true, at)
	}
	return ft
}

func (f *Fake) remove(ft *fakeTimer) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := slices.Index(f.timers, ft)
	if i < 0 {
		return false
	}
	f.timers = slices.Delete(f.timers, i, i+1)
	f.changedLocked()
	return true
}

type fakeTimer struct {
	f  *Fake
	at time.Time // guarded by f.mu
	ch chan time.Time
	fn func()
}

// fire delivers the timer with its fire time at, which the caller read under
// f.mu: a channel send that never blocks, or the callback (in a new
// goroutine when async, as time.AfterFunc does).
func (t *fakeTimer) fire(async bool, at time.Time) {
	switch {
	case t.fn != nil && async:
		go t.fn()
	case t.fn != nil:
		t.fn()
	default:
		select {
		case t.ch <- at:
		default:
		}
	}
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }
func (t *fakeTimer) Stop() bool          { return t.f.remove(t) }

func (t *fakeTimer) Reset(d time.Duration) bool {
	active := t.f.remove(t)
	t.f.add(t, d)
	return active
}

func (t *fakeTimer) ResetAt(at time.Time) bool {
	active := t.f.remove(t)
	t.f.arm(t, func(time.Time) time.Time { return at })
	return active
}
