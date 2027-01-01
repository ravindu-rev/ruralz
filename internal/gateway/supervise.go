// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// errReturned is the cause of a background part whose Run returned nil
// before the Node stopped it.
var errReturned = errors.New("returned before the Node stopped it")

// supervisor runs background parts on goroutines it owns, all ended by its
// context (docs/architecture/03-data-plane.md "Process and concurrency
// model"): a part whose Run returns before the context ends stopped after
// boot, and a panic of a part, which also is one of a goroutine that the part
// waits for, is caught; both are logged at error and fail the Node, a Drain on
// the stop-signal timeline that ends with exit 1. A part ended by the context is
// no failure. Once someone waits for its goroutines it starts no other, so a
// Drain that ends while the boot still starts parts leaves none behind.
type supervisor struct {
	ctx  context.Context
	log  *slog.Logger
	fail func(error)

	// mu orders the start of a goroutine against awaited.
	mu      sync.Mutex
	awaited bool
	running goroutine.Group
}

// newSupervisor returns a supervisor of goroutines ended by ctx, failing
// the Node through fail.
func newSupervisor(ctx context.Context, log *slog.Logger, fail func(error)) *supervisor {
	return &supervisor{ctx: ctx, log: log, fail: fail}
}

// goRun runs the background part name until the supervisor's context
// ends: it must not return before.
func (s *supervisor) goRun(name string, run func(context.Context) error) {
	s.start(func() {
		panicked, err := s.call(name, run)
		if s.ctx.Err() != nil && !panicked {
			return
		}
		if err == nil {
			err = errReturned
		}
		if !panicked {
			s.log.ErrorContext(s.ctx, "a part of the Node stopped", "part", name, catalog.KeyError, err.Error())
		}
		s.fail(fmt.Errorf("%s: %w", name, err))
	})
}

// goFunc runs f, which may return at any time; only a panic fails the
// Node.
func (s *supervisor) goFunc(name string, f func(context.Context)) {
	s.start(func() { s.do(name, func() { f(s.ctx) }) })
}

// do runs f on the goroutine that calls it and reports whether f returned; a
// panic fails the Node.
func (s *supervisor) do(name string, f func()) (ok bool) {
	defer goroutine.Catch(s.faulted(name))
	f()
	return true
}

// faulted returns what hears of a panic in a goroutine of the part name that
// the supervisor did not start: it is logged with its stack and fails the Node.
func (s *supervisor) faulted(name string) func(goroutine.Fault) {
	return func(f goroutine.Fault) { s.fail(fmt.Errorf("%s: %w", name, s.report(name, f))) }
}

// start runs f on a goroutine of its own, unless someone already waits for
// the supervisor's goroutines.
func (s *supervisor) start(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.awaited {
		s.running.Go(f)
	}
}

// call runs run, recovering a panic: it is logged with its stack and
// returned as an error.
func (s *supervisor) call(name string, run func(context.Context) error) (panicked bool, err error) {
	defer goroutine.Catch(func(f goroutine.Fault) { panicked, err = true, s.report(name, f) })
	return false, run(s.ctx)
}

// report logs the panic f of the part name and returns it as an error.
func (s *supervisor) report(name string, f goroutine.Fault) error {
	logPanic(s.ctx, s.log, name, f)
	return f.Err()
}

// logPanic logs the panic f of the part name at error, with its stack.
func logPanic(ctx context.Context, log *slog.Logger, name string, f goroutine.Fault) {
	log.ErrorContext(ctx, "a part of the Node panicked", append([]any{"part", name}, faultlog.Attrs(f)...)...)
}

// wait waits until every goroutine of the supervisor has ended, or ctx
// ends first; the supervisor starts none from then on.
func (s *supervisor) wait(ctx context.Context) error {
	s.mu.Lock()
	s.awaited = true
	s.mu.Unlock()
	if err := s.running.WaitContext(ctx); err != nil {
		return fmt.Errorf("supervisor: %w", err)
	}
	return nil
}
