// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/pinned"
)

// Pinned is the Node's side of content pinned by digest
// (docs/architecture/02-configuration-model.md "Content pinned by digest"):
// the place that finds the pinned files of a Revision which comes without
// them, from Ruralz Control or lkg/, and the artifact cache that a restart
// finds them in (internal/gateway/artifact.Pinned).
type Pinned interface {
	pinned.Source
	// Keep makes the artifact cache hold pins, whose files carry their
	// content, and returns once all of it is there, or the first error.
	Keep(ctx context.Context, pins pinned.Pins) error
}

// pinsOf returns what the Revision of c pins, its files with the content the
// pipeline verified, for keepPinned; nothing without Config.Pinned.
func (l *Loader) pinsOf(c *candidate) pinned.Pins {
	if l.cfg.Pinned == nil {
		return pinned.Pins{}
	}
	v := c.res.Validated
	return pinned.Pins{Files: v.PinnedFiles, Images: pinned.Of(v.Bundle).Images}
}

// keepPinned makes the artifact cache hold everything the active Revision
// pins, which a file of lkg/ may name only then
// (docs/architecture/03-data-plane.md "Activation"), and lets go of the
// content. It runs under a compile deadline of its own, since an image that
// the cache lost is fetched again. A failure counts as a failed write of
// lkg/, and errStopped is the end of the loop, which is none.
func (l *Loader) keepPinned(ctx context.Context) error {
	l.mu.Lock()
	pins := l.pins
	l.mu.Unlock()
	if pins.Empty() {
		return nil
	}
	l.mark()
	kctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := l.clk.AfterFuncAt(l.clk.Now().Add(l.deadline), func() { cancel(errDeadline) })
	defer timer.Stop()
	err := l.cfg.Pinned.Keep(kctx, pins)
	switch {
	case err == nil:
		l.mu.Lock()
		l.pins = pinned.Pins{}
		l.mu.Unlock()
		return nil
	case ctx.Err() != nil:
		return errStopped
	case errors.Is(context.Cause(kctx), errDeadline):
		err = fmt.Errorf("not within %v: %w", l.deadline, err)
	}
	l.cfg.LKG.WriteFailed()
	return fmt.Errorf("reload: keep what the Revision pins in the artifact cache: %w", err)
}
