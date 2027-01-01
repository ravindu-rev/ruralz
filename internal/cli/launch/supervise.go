// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package launch

import (
	"context"
	"errors"
	"os"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Event is what ended a Supervisor's wait.
type Event uint8

const (
	// EventTimer is the timer's fire.
	EventTimer Event = iota
	// EventChild is the child's exit.
	EventChild
	// EventStop is a stop request: a signal, or the end of ctx.
	EventStop
)

// ErrExited is the end of a ruralzd that exited on its own.
var ErrExited = errors.New("ruralzd exited")

// Supervisor watches one launched child under the CLI's stop requests,
// the signals it receives and the end of its context
// (docs/reference/01-cli-and-api-surface.md "Local ruralzd launched by
// the CLI", rows Readiness and Stopping): it awaits the child's
// readiness and stops it, SIGTERM first, a second SIGTERM on a second
// signal, or without one when no client uses the child, SIGKILL after the
// exit bound.
type Supervisor struct {
	// Child is the launched child, nil before Start.
	Child *Child
	// Admin is the client of the child's admin API, which knows the test renders
	// that Swap and Refresh gave the child.
	Admin *Admin

	clock clock.Clock
	ws    *Workspace
	bin   string
	lo    Options
	sigs  <-chan os.Signal
	warn  func(error)
	// nsig counts the signals received; first is the first of them.
	nsig  int
	first os.Signal
}

// NewSupervisor returns the Supervisor of a child of the binary bin in
// ws, receiving the CLI's signals on sigs; warn reports a SIGTERM that
// could not be sent.
func NewSupervisor(ws *Workspace, bin string, lo Options, sigs <-chan os.Signal, warn func(error)) *Supervisor {
	return &Supervisor{Admin: &Admin{ws: ws, o: lo}, clock: lo.timer(), ws: ws, bin: bin, lo: lo, sigs: sigs, warn: warn}
}

// Swap makes rend, which r staged, the test render that the child loads: the
// first one before the launch, a later one with a Hot Reload. rend then lets go
// of its content: its Bundle, its diagnostics and what the child reads from
// files.
func (s *Supervisor) Swap(r *Renderer, rend *Render) error {
	if err := r.swap(rend); err != nil {
		return err
	}
	s.Admin.follow(rend)
	return nil
}

// Refresh is Swap for a rend with the test digest of the newest test render.
// The child has that file already, so only the secret files are copied again,
// which the child rotates without a new Revision.
func (s *Supervisor) Refresh(r *Renderer, rend *Render) error {
	if err := r.refreshSecrets(rend); err != nil {
		return err
	}
	s.Admin.follow(rend)
	return nil
}

// Wait waits for t, the child's exit or a stop request.
func (s *Supervisor) Wait(ctx context.Context, t clock.Timer) Event { return s.wait(ctx, t, s.Child) }

// wait is Wait for the child c, nil for none.
func (s *Supervisor) wait(ctx context.Context, t clock.Timer, c *Child) Event {
	var exited <-chan struct{}
	if c != nil {
		exited = c.Done()
	}
	select {
	case <-t.C():
		return EventTimer
	case <-exited:
		t.Stop()
		return EventChild
	case sig := <-s.sigs:
		t.Stop()
		s.Signal(sig)
		return EventStop
	case <-ctx.Done():
		t.Stop()
		return EventStop
	}
}

// Signal counts a signal received.
func (s *Supervisor) Signal(sig os.Signal) {
	s.nsig++
	if s.first == nil {
		s.first = sig
	}
}

// AwaitReady polls the child's /readyz every ReadyInterval until it
// answers 200, and checks its holder.json version once it appears. A child
// that refused the Bundle and does not try it again is exit 2 at once, with a
// RefusedError. When timeout, counted from the call, passes first, AwaitReady
// returns the last answer's reasons, exit 2, with the cause of a load that the
// child still tries again; a child that exits first is exit 2 at once, and a
// stop request stops the child (Stop).
func (s *Supervisor) AwaitReady(ctx context.Context, timeout time.Duration) error {
	deadline := s.clock.Now().Add(timeout)
	held := false
	var last string
	for {
		switch s.Wait(ctx, s.clock.NewTimer(ReadyInterval)) {
		case EventStop:
			return s.Stop(ctx)
		case EventChild:
			return ExitedError(s.Child, false)
		case EventTimer:
		}
		if !held {
			var err error
			if held, err = CheckHolder(s.ws, s.bin, s.lo); err != nil {
				return err
			}
		}
		ans, err := s.Admin.Readyz(ctx)
		switch {
		case ctx.Err() != nil:
			return s.Stop(ctx)
		case err == nil && ans.Ready:
			if !held {
				if held, err = CheckHolder(s.ws, s.bin, s.lo); err != nil {
					return err
				}
				if !held {
					return command.NoResultf("%s answers /readyz but wrote no holder.json in its data directory", s.bin)
				}
			}
			return nil
		case err == nil:
			last = Reasons(ans)
			rej := s.rejected(ctx, held)
			if rej == nil {
				break
			}
			if rej.RetryAt == nil {
				return command.NoResult(&RefusedError{Rejection: *rej})
			}
			if !slices.ContainsFunc(ans.Reasons, func(r adminapi.ReadyReason) bool { return r.Code == rej.Code }) {
				last += "; " + Cause(*rej)
			}
		default:
			last = err.Error()
		}
		if !s.clock.Now().Before(deadline) {
			return command.NoResultf("ruralzd is not ready after %s: %s", command.FormatDuration(timeout), last)
		}
	}
}

// rejected returns the load of the Bundle that the child, which is not ready,
// rejected last; nil for none, and while the child does not tell. It asks no
// child whose version is not checked yet (held): of one of another release the
// user must learn that first.
func (s *Supervisor) rejected(ctx context.Context, held bool) *adminapi.Rejection {
	if !held {
		return nil
	}
	rej, err := s.Admin.LastRejected(ctx)
	if err != nil || rej == nil || !s.Admin.newest().RejectedBy(*rej) {
		return nil
	}
	return rej
}

// Stop ends the run on a stop request: it sends the child SIGTERM, a
// second signal a second SIGTERM, and awaits its exit, which the exit
// bound ends with SIGKILL; then it returns the interruption, so the
// command exits 130 after SIGINT and 143 after SIGTERM.
func (s *Supervisor) Stop(ctx context.Context) error {
	if s.Child != nil {
		s.Terminate()
		for !s.Child.Exited() {
			select {
			case <-s.Child.Done():
			case sig := <-s.sigs:
				s.Signal(sig)
				if s.nsig >= 2 {
					s.Terminate()
				}
			}
		}
	}
	return s.Interruption(ctx)
}

// Shutdown stops the child after an error, or once its work is done:
// SIGTERM, a second one on a signal, SIGKILL after the exit bound.
func (s *Supervisor) Shutdown() {
	if s.Child == nil {
		return
	}
	s.Terminate()
	for !s.Child.Exited() {
		select {
		case <-s.Child.Done():
		case sig := <-s.sigs:
			s.Signal(sig)
			s.Terminate()
		}
	}
}

// ShutdownAtOnce stops a child that no client uses any more: it sends
// SIGTERM, then the second one that jumps the Drain to its deadline, since
// nothing is left to drain, and awaits the exit; SIGKILL after the exit bound.
// A signal that the CLI receives meanwhile changes nothing.
func (s *Supervisor) ShutdownAtOnce(ctx context.Context) {
	if s.Child == nil || s.Child.Exited() {
		return
	}
	s.Terminate()
	// What ended ctx, such as Ctrl-C, does not end the child's stop.
	s.awaitDrain(context.WithoutCancel(ctx))
	s.Terminate()
	<-s.Child.Done()
	s.Child.Exited()
}

// awaitDrain waits until /readyz shows that the child has taken its first
// SIGTERM: while that one is pending, a second is lost, as the system keeps
// one pending signal of a kind. It ends early when the child exits, and after
// DrainBound, within which a call that hangs ends too.
func (s *Supervisor) awaitDrain(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	bound := s.clock.AfterFunc(DrainBound, cancel)
	defer bound.Stop()
	for {
		if s.Admin.Draining(ctx) {
			return
		}
		t := s.clock.NewTimer(DrainInterval)
		select {
		case <-t.C():
		case <-s.Child.Done():
			t.Stop()
			return
		case <-ctx.Done():
			t.Stop()
			return
		}
	}
}

// Terminate sends the child its next SIGTERM, reporting a failure.
func (s *Supervisor) Terminate() {
	if _, err := s.Child.Terminate(); err != nil && s.warn != nil {
		s.warn(err)
	}
}

// Interruption returns the error a run a stop request ended returns: the
// first signal received, else the cause of ctx, so command.Code exits 130
// after SIGINT and 143 after SIGTERM.
func (s *Supervisor) Interruption(ctx context.Context) error {
	if s.first != nil {
		return command.Interrupted{Signal: s.first}
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return context.Canceled
}

// ExitedError is the exit 2 of a child that exited on its own, naming
// its exit status.
func ExitedError(c *Child, ready bool) error {
	if !ready {
		return command.NoResultf("%w before it was ready: %s", ErrExited, c.Status())
	}
	return command.NoResultf("%w: %s", ErrExited, c.Status())
}
