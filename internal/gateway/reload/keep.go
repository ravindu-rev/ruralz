// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package reload

import (
	"context"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
)

// Cache is the Node's artifact cache (internal/gateway/artifact.Store), in
// which a restart finds what a Revision needs beside its canonical form.
type Cache interface {
	// Keep makes the cache hold pins, whose files carry their content, and the
	// Plugin and policy artifacts of these references. It returns once all of it
	// is there, or the first error.
	Keep(ctx context.Context, pins pinned.Pins, plugins, policies []string) error
}

// needs is what a restart needs of the artifact cache for one Revision: what
// it pins, the files with their content, and the artifacts its snapshot runs.
type needs struct {
	pins      pinned.Pins
	artifacts compile.Artifacts
}

// empty reports a Revision that needs nothing of the cache.
func (n needs) empty() bool {
	return n.pins.Empty() && len(n.artifacts.Plugins) == 0 && len(n.artifacts.Policies) == 0
}

// needsOf returns what a restart needs for the Revision of c, compiled as cmp,
// its files with the content the pipeline verified; nothing without
// Config.Cache.
func (l *Loader) needsOf(c *candidate, cmp Compiled) needs {
	if l.cfg.Cache == nil {
		return needs{}
	}
	v := c.res.Validated
	return needs{pins: pinned.Pins{Files: v.PinnedFiles, Images: pinned.Of(v.Bundle).Images}, artifacts: cmp.Artifacts()}
}

// keep makes the artifact cache hold everything a restart needs for the active
// Revision, which a file of lkg/ may name only then
// (docs/architecture/03-data-plane.md "Activation"), and lets go of the
// content. It runs under a compile deadline of its own, since an artifact that
// the cache lost is fetched again. A failure counts as a failed write of
// lkg/, and errStopped is the end of the loop, which is none.
func (l *Loader) keep(ctx context.Context) error {
	l.mu.Lock()
	n := l.needs
	l.mu.Unlock()
	if n.empty() {
		return nil
	}
	l.mark()
	kctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := l.clk.AfterFuncAt(l.clk.Now().Add(l.deadline), func() { cancel(errDeadline) })
	defer timer.Stop()
	err := l.cfg.Cache.Keep(kctx, n.pins, n.artifacts.Plugins, n.artifacts.Policies)
	switch {
	case err == nil:
		l.mu.Lock()
		l.needs = needs{}
		l.mu.Unlock()
		return nil
	case ctx.Err() != nil:
		return errStopped
	case errors.Is(context.Cause(kctx), errDeadline):
		err = fmt.Errorf("not within %v: %w", l.deadline, err)
	}
	l.cfg.LKG.WriteFailed()
	return fmt.Errorf("reload: keep what a restart needs in the artifact cache: %w", err)
}
