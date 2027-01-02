// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
)

// Bounds of the retry hint a stream that goes away ends with (target): a
// client waits a random time between them before it connects again.
const (
	MinRetry = time.Second
	MaxRetry = 10 * time.Second
)

// drainSteps bounds how often a Drain looks for the streams to tell next, so
// telling thousands of them costs a fixed number of passes over the list.
const drainSteps = 128

// Reason is why a stream has to go away.
type Reason uint8

// Reasons.
const (
	// Retired: the snapshot the stream runs on is closing.
	Retired Reason = iota + 1
	// Draining: the Node drains.
	Draining
)

// Member is a long-lived stream or session, which its Node may ask to end.
type Member interface {
	// GoAway asks the stream to end in the words of its protocol. The
	// Registry calls it once at most, on any goroutine and under its lock, so
	// it neither blocks nor calls the Registry, and never after Leave
	// returned.
	GoAway(r Reason)
}

// Registry is the long-lived streams and sessions open on a Node. It tells
// them to go away early enough to end in their protocol's words: those of a
// snapshot that becomes closing at once, and with a Drain those of the whole
// Node, spread evenly over its jitter window, but for the ones that end by
// themselves (docs/architecture/03-data-plane.md "Why no in-flight request
// is dropped"; docs/operations/02-zero-downtime-upgrades-and-hot-reload.md
// "Drain timeline defaults"). The hard end of either, the ending protocol,
// follows for whatever is still open. A Registry is safe for concurrent use.
type Registry struct {
	clk clock.Clock
	log *slog.Logger

	mu  sync.Mutex
	rnd *rand.Rand
	// list is the sentinel of the ring of entries that were not told yet.
	list Entry
	// drained is set by Drain and until is its window's end; step is the
	// least time between two passes over the list and timer the next one,
	// armed for next while that is not zero.
	drained bool
	until   time.Time
	step    time.Duration
	timer   clock.Timer
	next    time.Time
}

// NewRegistry returns an empty Registry on clk. rnd draws its jitter; nil
// selects the math/rand/v2 global generator.
func NewRegistry(clk clock.Clock, rnd rand.Source) *Registry {
	if rnd == nil {
		rnd = globalSource{}
	}
	r := &Registry{clk: clk, log: slog.New(slog.DiscardHandler), rnd: rand.New(rnd)} //nolint:gosec // G404: jitter needs no secrecy.
	r.list.next, r.list.prev = &r.list, &r.list
	return r
}

// SetLogger has r log to log. It comes before any other call.
func (r *Registry) SetLogger(log *slog.Logger) { r.log = log }

// globalSource draws from the math/rand/v2 global generator.
type globalSource struct{}

// Uint64 implements rand.Source.
func (globalSource) Uint64() uint64 {
	return rand.Uint64() //nolint:gosec // G404: jitter needs no secrecy.
}

// Group is the streams of one snapshot. Its zero value is ready; the
// Registry's lock guards it.
type Group struct{ retired bool }

// Entry is a stream's place in the Registry, which the stream's owner embeds
// so that entering allocates nothing. The zero value is outside of any.
type Entry struct {
	next, prev *Entry
	member     Member
	group      *Group
	// due is when a Drain tells the stream, zero for one it leaves alone.
	due  time.Time
	stay bool
}

// Enter adds m, a stream of the snapshot whose streams are g, under e, until
// Leave. stays marks one that a Drain leaves alone until its deadline because
// it ends by itself, as a model's completion and a gRPC call do. A stream
// that enters a closing snapshot, or a Node past its jitter window, is told
// to go away before Enter returns.
func (r *Registry) Enter(e *Entry, g *Group, m Member, stays bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e.member, e.group, e.stay, e.due = m, g, stays, time.Time{}
	e.prev, e.next = r.list.prev, &r.list
	e.prev.next, e.next.prev = e, e
	switch {
	case g != nil && g.retired:
		r.tell(e, Retired)
	case r.drained && !stays:
		now := r.clk.Now()
		if e.due = r.pick(now); !e.due.After(now) {
			r.tell(e, Draining)
			return
		}
		r.arm(e.due)
	}
}

// Leave takes e's stream out. It does nothing for an entry that is not in.
func (r *Registry) Leave(e *Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unlink(e)
}

// Retire tells the streams of g, whose snapshot becomes closing, and every
// one that joins it later.
func (r *Registry) Retire(g *Group) {
	r.mu.Lock()
	defer r.mu.Unlock()
	g.retired = true
	for e := r.list.next; e != &r.list; {
		next := e.next
		if e.group == g {
			r.tell(e, Retired)
		}
		e = next
	}
}

// Drain tells every stream open now or later that does not stay, each at a
// random time within window from now, and those that enter after it at once.
// Only the first Drain counts.
func (r *Registry) Drain(window time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drained {
		return
	}
	now := r.clk.Now()
	r.drained, r.until, r.step = true, now.Add(window), window/drainSteps
	for e := r.list.next; e != &r.list; e = e.next {
		if !e.stay {
			e.due = r.pick(now)
		}
	}
	r.pass(now)
}

// Retry returns how long a client that is told to go away waits before it
// connects again, in whole milliseconds.
func (r *Registry) Retry() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return MinRetry + time.Duration(r.rnd.Int64N(int64((MaxRetry-MinRetry)/time.Millisecond)+1))*time.Millisecond
}

// pick returns a random time from now to the end of the jitter window.
func (r *Registry) pick(now time.Time) time.Time {
	left := r.until.Sub(now)
	if left <= 0 {
		return now
	}
	return now.Add(time.Duration(r.rnd.Int64N(int64(left))))
}

// pass tells the streams whose time has come and arms the timer for the
// next.
func (r *Registry) pass(now time.Time) {
	r.next = time.Time{}
	var first time.Time
	for e := r.list.next; e != &r.list; {
		next := e.next
		switch {
		case e.due.IsZero():
		case !e.due.After(now):
			r.tell(e, Draining)
		case first.IsZero() || e.due.Before(first):
			first = e.due
		}
		e = next
	}
	if !first.IsZero() {
		if at := now.Add(r.step); first.Before(at) {
			first = at
		}
		r.arm(first)
	}
}

// arm has the next pass run at t, unless one is due before.
func (r *Registry) arm(t time.Time) {
	if !r.next.IsZero() && !t.Before(r.next) {
		return
	}
	r.next = t
	if r.timer != nil {
		r.timer.Stop()
	}
	r.timer = r.clk.AfterFuncAt(t, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if now := r.clk.Now(); !r.next.IsZero() && !now.Before(r.next) {
			r.pass(now)
		}
	})
}

// tell asks e's stream to go away and takes it out. One that panics over it is
// left to the ending protocol, and the streams behind it hear all the same.
func (r *Registry) tell(e *Entry, why Reason) {
	m := e.member
	r.unlink(e)
	defer goroutine.Catch(func(f goroutine.Fault) {
		r.log.Error("stream goodbye panic recovered", faultlog.Attrs(f)...)
	})
	m.GoAway(why)
}

// unlink takes e out of the list.
func (r *Registry) unlink(e *Entry) {
	if e.next == nil {
		return
	}
	e.prev.next, e.next.prev = e.next, e.prev
	*e = Entry{}
}
