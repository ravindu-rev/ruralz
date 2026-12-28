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
	// swapped the newest one it swapped in.
	active, swapped *launch.Render
	// last is the sources as the last render (render) read them.
	last snapshot
}

// run renders until a render is valid, launches ruralzd on it, awaits its
// readiness, then serves until a stop request or the child's exit. The
// private directory is removed once the child has exited.
func (r *runner) run(ctx context.Context) error {
	err := r.runChild(ctx)
	r.sup.Close()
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
	if err := r.renderer.Swap(rend); err != nil {
		return err
	}
	if r.sup.Admin, err = launch.NewAdmin(r.sio, rend.AdminURL(), r.ws, r.lo); err != nil {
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
	if err := r.sup.AwaitReady(ctx, r.readyTimeout); err != nil {
		return err
	}
	r.active, r.swapped = rend, rend
	if err := r.printReady(rend); err != nil {
		return err
	}
	return r.serve(ctx)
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

// activation is a swap whose test render /readyz has not named yet.
type activation struct {
	rend     *launch.Render
	deadline time.Time
	timer    clock.Timer
	// seen is the time of the newest rejected load that tells nothing new:
	// the last one before the swap, or one that was printed; "" for none.
	// marked says that seen is known, as it is once ruralzd has answered.
	seen   string
	marked bool
	// refused is set once a rejection was printed.
	refused bool
}

// mark takes rej, nil for none, as a rejection that tells nothing new.
func (a *activation) mark(rej *adminapi.Rejection) {
	a.seen, a.marked = "", true
	if rej != nil {
		a.seen = rej.At
	}
}

// serve watches the sources and swaps each new valid test render in,
// reporting its activation or rejection, until a stop request or the
// child's exit. A swap that a newer one replaces before /readyz names it
// reports neither, as ruralzd keeps only the newest pending Revision.
func (r *runner) serve(ctx context.Context) error {
	poll := r.clock.NewTimer(launch.PollInterval)
	var settle clock.Timer
	var settling snapshot
	var act *activation
	for {
		var settleC, actC <-chan time.Time
		if settle != nil {
			settleC = settle.C()
		}
		if act != nil {
			actC = act.timer.C()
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
			next, err := r.rerender(ctx)
			if err != nil {
				return err
			}
			if next != nil {
				if act != nil {
					act.timer.Stop()
				}
				act = next
			}
		case <-actC:
			done, err := r.checkActivation(ctx, act)
			if err != nil {
				return err
			}
			if done {
				act = nil
			} else {
				act.timer = r.clock.NewTimer(launch.ReadyInterval)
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

// rerender renders the changed sources and swaps a new test render in,
// returning its activation; a failed render prints its diagnostics and
// keeps the active Revision. While ruralzd serves the newest swapped test
// render, one with the same digest only copies its secret files again, so
// ruralzd's file watch rotates them. Otherwise even the same one is swapped
// again: ruralzd then tries it at once, as with a secret file that was
// missing or refused before.
func (r *runner) rerender(ctx context.Context) (*activation, error) {
	rend, err := r.render(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, r.sup.Stop(ctx)
		}
		r.printFailure(err)
		return nil, nil
	}
	r.printWarnings(rend)
	if r.swapped == r.active && rend.TestDigest == r.active.TestDigest {
		if err := r.renderer.RefreshSecrets(rend); err != nil {
			r.printFailure(err)
		}
		return nil, nil
	}
	act := &activation{rend: rend}
	// Read before the swap, so that no rejection of the swap is taken for an
	// older one.
	if rej, err := r.sup.Admin.LastRejected(ctx); err == nil {
		act.mark(rej)
	}
	if ctx.Err() != nil {
		return nil, r.sup.Stop(ctx)
	}
	if err := r.renderer.Swap(rend); err != nil {
		r.printFailure(err)
		return nil, nil
	}
	r.swapped = rend
	act.deadline, act.timer = r.clock.Now().Add(r.readyTimeout), r.clock.NewTimer(launch.ReadyInterval)
	return act, nil
}

// checkActivation asks ruralzd once what became of act: when /readyz names
// the new test render, the swap is active. A load that ruralzd rejected and
// does not try again is printed at once, and one that it tries again only when
// the ready timeout passes first, as the swap without any answer is. It reports
// whether the watch of act ends: once it is active or the timeout passes. A
// printed rejection does not end it, since a load that failed before it had a
// digest may be that of an older swap.
func (r *runner) checkActivation(ctx context.Context, act *activation) (bool, error) {
	ans, err := r.sup.Admin.Readyz(ctx)
	if ctx.Err() != nil {
		return false, r.sup.Stop(ctx)
	}
	if err == nil && ans.Revision == act.rend.TestDigest.Short() {
		prev := r.active
		r.active = act.rend
		return true, r.printActive(act.rend, prev)
	}
	rej := r.rejection(ctx, act)
	if ctx.Err() != nil {
		return false, r.sup.Stop(ctx)
	}
	expired := !r.clock.Now().Before(act.deadline)
	switch {
	case rej != nil && (expired || rej.RetryAt == nil):
		act.mark(rej)
		act.refused = true
		return expired, r.printRejected(rej)
	case expired && !act.refused:
		return true, r.printRejected(nil)
	default:
		return expired, nil
	}
}

// rejection returns the last load that ruralzd rejected when it tells
// something new about act, else nil: a load of its test render, or one that
// failed before it had a digest.
func (r *runner) rejection(ctx context.Context, act *activation) *adminapi.Rejection {
	rej, err := r.sup.Admin.LastRejected(ctx)
	switch {
	case err != nil:
		return nil
	case !act.marked:
		// It may be older than the swap.
		act.mark(rej)
		return nil
	case rej == nil || rej.At == act.seen || rej.Digest != nil && *rej.Digest != act.rend.TestDigest.String():
		return nil
	default:
		return rej
	}
}
