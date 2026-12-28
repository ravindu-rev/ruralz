// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Reservation is what a stream reserves of the buffer budget's stream share
// before commit and keeps until it ends (docs/architecture/03-data-plane.md
// "Streaming"): the buffers of its chunks in both directions fit in it until
// a chunk is larger. The budget reserves whole increments of the same size.
const Reservation = 32 << 10

// Budget is the Node's buffer budget as a stream uses it; body.Budget
// implements it.
type Budget interface {
	// ReserveStream reserves n bytes or fails at once.
	ReserveStream(n int64, s emit.Stripe) error
	// AwaitStream reserves least to most bytes, waiting for least until ctx
	// ends, and returns what it reserved.
	AwaitStream(ctx context.Context, least, most int64, s emit.Stripe) (int64, error)
	// ReleaseStream returns n reserved bytes.
	ReleaseStream(n int64, s emit.Stripe)
	// BesideStream runs move, which copies a buffer of n bytes into the one that
	// takes its place, with those bytes reserved too until it is done. Where there
	// is no room for them, move waits for its turn: one buffer at a time on the
	// Node is copied without.
	BesideStream(n int64, s emit.Stripe, move func())
}

// errCovered is the cause an account ends the wait of a direction with that
// got its bytes from the stream's own reservation, the other direction having
// let go of them.
var errCovered = errors.New("stream: covered by the bytes the stream holds")

// account charges the chunks of both directions of one stream, and the messages
// that wait beside them, to the buffer budget: Reservation bytes from open to
// close, and the further increments larger ones take, for as long as they take
// them.
type account struct {
	budget Budget
	stripe emit.Stripe

	mu sync.Mutex
	// held is what the buffers of each direction take with a chunk in them,
	// and parked what the messages take that wait beside them.
	held   [numDirections]int64
	parked int64
	// lent is how many of all these bytes somebody reads who may still do so
	// once the stream is closed.
	lent int64
	// units are the increments reserved: floor or more while the stream is
	// open, and no more than held and parked need, so a stream that waits for
	// bytes keeps none that another stream waits for. A closed one has those
	// that lent needs. floor is one, or none for a stream of Config.Scratch.
	units, floor int64
	waits        [numDirections]waiting
	// closed is set once, with mu held, and from then on the account
	// reserves nothing: what a call in progress still gets it returns.
	closed atomic.Bool
}

// waiting is a direction that waits for the budget; cancel is nil in one that
// does not.
type waiting struct {
	least  int64
	cancel context.CancelCauseFunc
	// covered is set once the other direction gave it its bytes.
	covered bool
}

// open reserves the stream's first increment, which one of Config.Scratch goes
// without.
func (a *account) open(b Budget, s emit.Stripe, scratch bool) error {
	switch {
	case b == nil:
		return filter.ErrBudget
	case scratch:
		a.budget, a.stripe = b, s
		return nil
	}
	if err := b.ReserveStream(Reservation, s); err != nil {
		return err
	}
	a.budget, a.stripe, a.units, a.floor = b, s, 1, 1
	return nil
}

// lack returns the increments the stream must still reserve for the buffers
// of d to take n bytes, 0 or less when its own cover them.
func (a *account) lack(d Direction, n int64) int64 {
	return increments(a.held[d.other()]+a.parked+n) - a.units
}

// hold makes the buffers of d take most bytes, or as many of them as the
// budget has, down to least, and returns how many. When not even least bytes
// are free it waits for them until ctx ends, and then leaves what d holds as
// it is and returns ctx's cause.
func (a *account) hold(ctx context.Context, d Direction, least, most int64) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for !a.closed.Load() {
		need, want := a.lack(d, least), a.lack(d, most)
		if want <= 0 {
			return a.take(d, most), nil
		}
		got, covered, err := a.await(ctx, d, least, need, want)
		if a.closed.Load() {
			a.budget.ReleaseStream(got, a.stripe)
			break
		}
		a.units += got / Reservation
		if covered || a.lack(d, least) <= 0 {
			return a.take(d, min(most, a.units*Reservation-a.held[d.other()]-a.parked)), nil
		}
		// What the stream took meanwhile for something else makes this one ask
		// again, for all of it: it must not wait and keep a part.
		a.take(d, a.held[d])
		if err != nil {
			return a.held[d], err
		}
	}
	return a.held[d], ErrClosed
}

// await asks the budget for need to want increments with the lock released.
// covered says the other direction gave d least bytes meanwhile.
func (a *account) await(ctx context.Context, d Direction, least, need, want int64) (got int64, covered bool, err error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	a.waits[d] = waiting{least: least, cancel: cancel}
	a.mu.Unlock()
	got, err = a.budget.AwaitStream(ctx, max(need, 0)*Reservation, want*Reservation, a.stripe)
	a.mu.Lock()
	covered = a.waits[d].covered
	a.waits[d] = waiting{}
	return got, covered, err
}

// grab makes the buffers of d take n bytes when that needs no waiting, and
// reports whether they do.
func (a *account) grab(d Direction, n int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed.Load() {
		return false
	}
	if k := a.lack(d, n); k > 0 {
		if a.budget.ReserveStream(k*Reservation, a.stripe) != nil {
			return false
		}
		a.units += k
	}
	a.take(d, n)
	return true
}

// beside runs move, which copies a buffer of n bytes into the one that takes its
// place, for which the stream has its bytes already. The two are there at once, so
// the n bytes count too until it is done: among what the stream has reserved where
// they fit in that, and else as Budget.BesideStream says.
func (a *account) beside(n int64, move func()) {
	if a.spare(n) {
		move()
		a.unpark(n)
		return
	}
	a.budget.BesideStream(n, a.stripe, move)
}

// spare is park for bytes that the stream has reserved already, and false where it
// has not.
func (a *account) spare(n int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed.Load() || increments(a.held[ToClient]+a.held[ToUpstream]+a.parked+n) > a.units {
		return false
	}
	a.parked += n
	return true
}

// shrink makes the buffers of d take n bytes, no more than they do.
func (a *account) shrink(d Direction, n int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.closed.Load() {
		a.take(d, n)
	}
}

// take records n bytes for d, which the reserved increments cover, and lets go
// of what that takes none of: when the other direction waits and what is left
// covers it, it gets its bytes here. take returns n.
func (a *account) take(d Direction, n int64) int64 {
	a.held[d] = n
	a.trim()
	a.cover(d.other())
	return n
}

// trim returns the increments that nothing of the stream takes any more to the
// budget, whose waiting streams get them in turn.
func (a *account) trim() {
	need := increments(a.lent)
	if !a.closed.Load() {
		need = max(need, increments(a.held[ToClient]+a.held[ToUpstream]+a.parked), a.floor)
	}
	if k := a.units - need; k > 0 {
		a.units = need
		a.budget.ReleaseStream(k*Reservation, a.stripe)
	}
}

// cover gives d the bytes it waits for, if it does, once the increments that
// the stream has cover them.
func (a *account) cover(d Direction) {
	if w := &a.waits[d]; w.cancel != nil && !w.covered && a.lack(d, w.least) <= 0 {
		w.covered, a.held[d] = true, w.least
		w.cancel(errCovered)
	}
}

// park takes n bytes for a message that waits beside the chunks, when that
// needs no waiting, and reports whether it did.
func (a *account) park(n int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed.Load() {
		return false
	}
	if k := increments(a.held[ToClient]+a.held[ToUpstream]+a.parked+n) - a.units; k > 0 {
		if a.budget.ReserveStream(k*Reservation, a.stripe) != nil {
			return false
		}
		a.units += k
	}
	a.parked += n
	return true
}

// unpark gives back n bytes that park took. A direction that waits gets its
// bytes when what the stream keeps covers them.
func (a *account) unpark(n int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed.Load() {
		return
	}
	a.parked -= n
	a.trim()
	for d := range numDirections {
		a.cover(d)
	}
}

// lend changes by n how many of the stream's bytes stay reserved after its end.
func (a *account) lend(n int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lent += n; n < 0 {
		a.trim()
	}
}

// close returns everything the stream reserved but for what is lent; a
// direction that still waits stops waiting.
func (a *account) close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed.Swap(true) || a.budget == nil {
		return
	}
	for _, w := range a.waits {
		if w.cancel != nil {
			w.cancel(ErrClosed)
		}
	}
	a.trim()
}

// increments returns the increments covering n bytes.
func increments(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return (n-1)/Reservation + 1
}
