// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// run runs f, the part name of the replica, on a goroutine that the replica
// waits for. A panic of f, which also is one of a goroutine that f waits for,
// stops the replica as a failure does: in the order of any stop, and with
// ExitFailure (docs/architecture/04-control-plane-and-gitops.md "Faults").
func (r *replica) run(name string, f func()) {
	r.wg.Go(func() { r.guarded(name, f) })
}

// guarded runs f, which belongs to the part name, on the goroutine that calls
// it. A panic of f fails the replica and goes no further, so that a step of a
// stop that faults keeps none of those after it from running.
func (r *replica) guarded(name string, f func()) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		r.panicOnce.Do(func() { close(r.panicked) })
		// The replica stops also when the record below cannot be written.
		defer r.failWith(fmt.Errorf("%s: %w", name, f.Err()))
		r.log.Error("a part of the replica panicked", append([]any{"part", name}, faultlog.Attrs(f)...)...)
	})
	f()
}

// failWith has a replica that serves stop because of err; of several errors it
// tells the first.
func (r *replica) failWith(err error) {
	select {
	case r.failed <- err:
	default:
	}
}

// faulted reports whether a part or a step of a stop panicked.
func (r *replica) faulted() bool {
	select {
	case <-r.panicked:
		return true
	default:
		return false
	}
}

// awaitParts waits until every part has ended. What a panic left behind may keep
// another part waiting for good, so from the first one on it waits for stopBound
// at most.
func (r *replica) awaitParts(ctx context.Context) {
	select {
	case <-r.wg.Done():
	case <-r.panicked:
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopBound)
	defer cancel()
	if err := r.wg.WaitContext(ctx); err != nil {
		r.log.WarnContext(ctx, "parts of the replica did not end in time", slog.String(catalog.KeyError, err.Error()))
	}
}
