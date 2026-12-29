// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dev

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/cli/launch"
	"github.com/ravindu-rev/ruralz/internal/clock"
)

// runner is one ruralz dev run: its sources, workspace and child, and the
// loop that renders, launches, watches and stops.
type runner struct {
	sio          command.IO
	clock        clock.Clock
	lo           launch.Options
	ws           *launch.Workspace
	bin          string
	src          string
	environments string
	overrides    string
	renderer     *launch.Renderer
	json         bool
	compact      bool
	colorErr     bool
	readyTimeout time.Duration
	out, errw    *command.LineWriter
	sigs         chan os.Signal
	// sup supervises the child: its readiness and stop under signals.
	sup *launch.Supervisor

	// active is the test render ruralzd serves, as the command last saw, and
	// swapped the newest one that it gave ruralzd.
	active, swapped *launch.Render
	// watch is the watch of the newest swap, nil once ruralzd serves it.
	watch *activation
	// admin is the admin URL that the command printed last.
	admin string
	// last is the sources as the last render (render) read them.
	last snapshot
}

// run renders until a render is valid, launches ruralzd on it, awaits its
// readiness, then serves until a stop request or the child's exit. The
// private directory is removed once the child has exited.
func (r *runner) run(ctx context.Context) error {
	err := r.runChild(ctx)
	if r.sup.Child != nil && !r.sup.Child.Exited() {
		// An error after the launch: stop the child before leaving.
		r.sup.Shutdown()
	}
	if rmErr := r.ws.Remove(); rmErr != nil {
		_ = r.errw.Line("warning: " + rmErr.Error())
	}
	return err
}

// runChild is run until the child has exited or must be stopped.
func (r *runner) runChild(ctx context.Context) error {
	rend, err := r.firstRender(ctx)
	if err != nil {
		return err
	}
	if !rend.Rewritten {
		if err := launch.CheckPortsFree(ctx, rend); err != nil {
			return err
		}
	}
	if err := r.sup.Swap(r.renderer, rend); err != nil {
		return err
	}
	if r.sup.Child, err = launch.Start(ctx, launch.StartOptions{
		Binary:  r.bin,
		Environ: launch.Environ(r.sio.Environ, r.ws, r.overrides != "", r.ws.TrustPolicyFile()),
		Logs:    r.sio.Stderr,
		Compact: r.compact,
	}, r.lo); err != nil {
		return err
	}
	if err := r.awaitReady(ctx); err != nil {
		return err
	}
	r.active, r.swapped = rend, rend
	if err := r.printReady(rend); err != nil {
		return err
	}
	return r.serve(ctx)
}

// awaitReady waits until ruralzd serves the first Bundle. One that ruralzd
// refuses and does not try again ends the run, whose error names the cause;
// --output json has a rejected event for it too.
func (r *runner) awaitReady(ctx context.Context) error {
	err := r.sup.AwaitReady(ctx, r.readyTimeout)
	var refused *launch.RefusedError
	if r.json && errors.As(err, &refused) {
		// Standard error gets the cause even if the event cannot be written.
		_ = r.printRejected(&refused.Rejection)
	}
	return err
}

// firstRender renders until a render is valid, printing each failure and
// waiting for the sources to change in between. An input that cannot be
// read at the first render exits 2.
func (r *runner) firstRender(ctx context.Context) (*launch.Render, error) {
	r.last = r.snapshot(ctx)
	for attempt := 0; ; attempt++ {
		rend, err := r.render(ctx)
		if err == nil {
			r.printWarnings(rend)
			return rend, nil
		}
		if ctx.Err() != nil {
			return nil, r.sup.Stop(ctx)
		}
		var f *launch.Failure
		if !errors.As(err, &f) && attempt == 0 {
			return nil, err
		}
		r.printFailure(err)
		if err := r.awaitChange(ctx); err != nil {
			return nil, err
		}
	}
}

// awaitChange polls the sources until a change settles; a stop request
// ends the wait.
func (r *runner) awaitChange(ctx context.Context) error {
	for {
		poll := r.clock.NewTimer(launch.PollInterval)
		if r.sup.Wait(ctx, poll) == launch.EventStop {
			return r.sup.Stop(ctx)
		}
		snap := r.snapshot(ctx)
		for !snap.equal(r.last) {
			settle := r.clock.NewTimer(launch.SettleTime)
			if r.sup.Wait(ctx, settle) == launch.EventStop {
				return r.sup.Stop(ctx)
			}
			again := r.snapshot(ctx)
			if again.equal(snap) {
				r.last = again
				return nil
			}
			snap = again
		}
	}
}

// activation is the watch of the newest swap: it lasts until ruralzd serves
// that test render, or a newer swap replaces it.
type activation struct {
	rend     *launch.Render
	deadline time.Time
	timer    clock.Timer
	// seen is the time of the newest rejected load that tells nothing new:
	// the last one before the swap, or one that was printed; "" for none.
	// marked says that seen is known, as it is once ruralzd has answered.
	seen   string
	marked bool
	// cause is the newest rejected load that was not printed yet, nil for
	// none.
	cause *adminapi.Rejection
	// refused is set once a rejection was printed, and explained once that of
	// a load that ruralzd tries again was.
	refused, explained bool
}

// mark takes rej, nil for none, as a rejection that tells nothing new.
func (a *activation) mark(rej *adminapi.Rejection) {
	a.seen, a.marked, a.cause = "", true, nil
	if rej != nil {
		a.seen = rej.At
	}
}

// note takes rej, the last load that ruralzd rejected, as the cause when it
// tells something new about the swap: a load of its test render, or one that
// failed before it had a digest.
func (a *activation) note(rej *adminapi.Rejection) {
	switch {
	case !a.marked:
		// It may be older than the swap.
		a.mark(rej)
	case rej != nil && rej.At != a.seen && a.rend.RejectedBy(*rej):
		a.cause = rej
	}
}

// serve watches the sources and swaps each new valid test render in, reporting
// what ruralzd serves and what it rejects, until a stop request or the child's
// exit. A swap that a newer one replaces before ruralzd serves it reports
// neither, as ruralzd keeps only the newest pending Revision.
func (r *runner) serve(ctx context.Context) error {
	poll := r.clock.NewTimer(launch.PollInterval)
	var settle clock.Timer
	var settling snapshot
	for {
		var settleC, watchC <-chan time.Time
		if settle != nil {
			settleC = settle.C()
		}
		if r.watch != nil {
			watchC = r.watch.timer.C()
		}
		select {
		case <-poll.C():
			if snap := r.snapshot(ctx); settle == nil && !snap.equal(r.last) {
				settling, settle = snap, r.clock.NewTimer(launch.SettleTime)
			}
			poll = r.clock.NewTimer(launch.PollInterval)
		case <-settleC:
			snap := r.snapshot(ctx)
			if !snap.equal(settling) {
				settling, settle = snap, r.clock.NewTimer(launch.SettleTime)
				continue
			}
			settle, r.last = nil, snap
			if err := r.rerender(ctx); err != nil {
				return err
			}
		case <-watchC:
			if err := r.checkActivation(ctx); err != nil {
				return err
			}
		case <-r.sup.Child.Done():
			return launch.ExitedError(r.sup.Child, true)
		case s := <-r.sigs:
			r.sup.Signal(s)
			return r.sup.Stop(ctx)
		case <-ctx.Done():
			return r.sup.Stop(ctx)
		}
	}
}

// rerender renders the changed sources, swaps the new test render in and
// watches it. A failed render prints its diagnostics and keeps the active
// Revision.
//
// While ruralzd serves the newest swap, a test render that is the same is not
// swapped in: only its secret files are copied again, which ruralzd's file watch
// rotates. It is active at once, and printed when its Revision is another, as
// after an edit of a port that is rewritten.
//
// While ruralzd does not, even the same test render is swapped in again:
// ruralzd then tries it at once, as with a secret file that was missing or
// refused before.
func (r *runner) rerender(ctx context.Context) error {
	rend, err := r.render(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return r.sup.Stop(ctx)
		}
		r.printFailure(err)
		return nil
	}
	r.printWarnings(rend)
	// Look before the swap, so that no rejection of the swap is taken for an
	// older one.
	rej, answered, err := r.look(ctx)
	if err != nil {
		return err
	}
	if prev := r.active; r.swapped == prev && rend.TestDigest == prev.TestDigest {
		if err := r.sup.Refresh(r.renderer, rend); err != nil {
			r.printFailure(err)
			return nil
		}
		r.active, r.swapped = rend, rend
		if rend.Revision == prev.Revision {
			return nil
		}
		return r.printActive(rend, prev)
	}
	if err := r.sup.Swap(r.renderer, rend); err != nil {
		r.printFailure(err)
		return nil
	}
	if r.watch != nil {
		r.watch.timer.Stop()
	}
	r.swapped = rend
	r.watch = &activation{rend: rend, deadline: r.clock.Now().Add(r.readyTimeout), timer: r.clock.NewTimer(launch.ReadyInterval)}
	if answered {
		r.watch.mark(rej)
	}
	return nil
}

// look asks ruralzd, wherever its admin port is now, which test render it
// serves, and prints one that it did not serve at the last look as active,
// even when a newer swap has replaced it meanwhile. It returns the last load
// that ruralzd rejected, nil for none, and whether ruralzd answered.
func (r *runner) look(ctx context.Context) (*adminapi.Rejection, bool, error) {
	var rej *adminapi.Rejection
	served, err := r.sup.Admin.Served(ctx)
	if served != nil {
		if prev := r.active; served != prev {
			r.active = served
			if err := r.printActive(served, prev); err != nil {
				return nil, false, err
			}
		}
		rej, err = r.sup.Admin.LastRejected(ctx)
	}
	if ctx.Err() != nil {
		return nil, false, r.sup.Stop(ctx)
	}
	return rej, served != nil && err == nil, nil
}

// checkActivation asks ruralzd once what became of the newest swap, and ends
// its watch once ruralzd serves it. A load that ruralzd rejected and does not
// try again is printed at once. One that it tries again is printed once, when
// the ready timeout has passed, and so is a swap without an answer by then.
// Neither ends the watch: ruralzd may serve the swap later, as once a busy port
// is free, and a load that failed before it had a digest may be that of an
// older swap.
func (r *runner) checkActivation(ctx context.Context) error {
	rej, answered, err := r.look(ctx)
	if err != nil {
		return err
	}
	if r.active == r.swapped {
		r.watch = nil
		return nil
	}
	act := r.watch
	act.timer = r.clock.NewTimer(launch.ReadyInterval)
	if answered {
		act.note(rej)
	}
	expired := !r.clock.Now().Before(act.deadline)
	switch cause := act.cause; {
	case cause != nil && (cause.RetryAt == nil || expired && !act.explained):
		act.mark(cause)
		act.refused, act.explained = true, act.explained || cause.RetryAt != nil
		return r.printRejected(cause)
	case expired && !act.refused:
		act.refused = true
		return r.printRejected(nil)
	default:
		return nil
	}
}
