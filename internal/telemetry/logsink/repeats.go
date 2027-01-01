// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package logsink

import (
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// RepeatsEvery is how often a Repeats logs one kind of thing at most (target).
const RepeatsEvery = time.Minute

// Repeats logs what happens again and again in a bounded number of lines: the first
// thing of a kind at once, and those that follow within RepeatsEvery in one line at its
// end. The kinds are bounded by who uses it. Its methods are safe for concurrent use.
type Repeats[K comparable, V any] struct {
	clk   clock.Clock
	say   func(k K, last V, n int)
	fault func(goroutine.Fault)

	mu sync.Mutex
	// by has the kinds of which something was logged less than RepeatsEvery ago.
	by map[K]*repeated[V]
}

// repeated is one such kind.
type repeated[V any] struct {
	timer clock.Timer
	// more counts what came since the last line, and last is the newest of it.
	more int
	last V
}

// NewRepeats returns a Repeats that logs with say: n things of kind k, the last of which
// was last. Calls of say come one at a time and must not use the Repeats. fault hears of a
// panic of say at the end of a RepeatsEvery, which nobody waits for, and belongs to the part
// that uses the Repeats (docs/architecture/03-data-plane.md "Faults").
func NewRepeats[K comparable, V any](clk clock.Clock, say func(k K, last V, n int), fault func(goroutine.Fault)) *Repeats[K, V] {
	return &Repeats[K, V]{clk: clk, say: say, fault: fault, by: map[K]*repeated[V]{}}
}

// Add takes one thing of kind k.
func (r *Repeats[K, V]) Add(k K, v V) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f := r.by[k]; f != nil {
		f.more++
		f.last = v
		return
	}
	r.say(k, v, 1)
	r.waitLocked(k)
}

// waitLocked starts the time in which things of kind k are counted only. r.mu is held.
func (r *Repeats[K, V]) waitLocked(k K) {
	f := &repeated[V]{}
	r.by[k] = f
	f.timer = r.clk.AfterFunc(RepeatsEvery, func() { r.due(k, f) })
}

// due ends the time of f.
func (r *Repeats[K, V]) due(k K, f *repeated[V]) {
	defer goroutine.Catch(r.fault)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by[k] != f {
		return
	}
	delete(r.by, k)
	if f.more > 0 {
		r.say(k, f.last, f.more)
		r.waitLocked(k)
	}
}

// Flush logs what was only counted and ends the timers, for a user that adds nothing any
// more.
func (r *Repeats[K, V]) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, f := range r.by {
		f.timer.Stop()
		if f.more > 0 {
			r.say(k, f.last, f.more)
		}
		delete(r.by, k)
	}
}
