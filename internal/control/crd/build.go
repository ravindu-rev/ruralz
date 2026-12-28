// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"context"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Revisions is the Builder of a replica: a namespace's Bundle takes the
// build a commit gets (docs/architecture/04-control-plane-and-gitops.md
// "Building and recording a Revision"). Namespaces take turns, so as many
// of them as are bound render at most one Bundle at a time.
type Revisions struct {
	store Store
	b     *builder.Builder
	turn  chan struct{}
}

var _ Builder = (*Revisions)(nil)

// NewRevisions returns a Builder that builds with b, for the Environments
// store defines.
func NewRevisions(store Store, b *builder.Builder) *Revisions {
	return &Revisions{store: store, b: b, turn: make(chan struct{}, 1)}
}

// Stands implements Builder.
func (r *Revisions) Stands(env fleet.Environment, last fleet.Build, source fleet.Source) (bool, error) {
	return r.b.Stands(env, last, source)
}

// Converters implements Builder.
func (r *Revisions) Converters() (*convert.Registry, error) { return r.b.Converters() }

// Build implements Builder.
func (r *Revisions) Build(ctx context.Context, c Change) error {
	select {
	case r.turn <- struct{}{}:
		defer func() { <-r.turn }()
	case <-ctx.Done():
		return ctx.Err()
	}
	var errs []error
	for _, name := range c.Environments {
		err := r.build(ctx, name, c)
		if err == nil {
			continue
		}
		errs = append(errs, fmt.Errorf("environment %s: %w", name, err))
		// What one Environment lacks leaves the others to build; a fault of
		// the Control Store or the online key does not.
		if code, _ := errcode.CodeOf(err); code == builder.CodeKey || controlstore.CodeOf(err) != "" || ctx.Err() != nil {
			break
		}
	}
	return errors.Join(errs...)
}

// build builds c for one Environment, unless nobody defines it any longer.
func (r *Revisions) build(ctx context.Context, name string, c Change) error {
	var env fleet.Environment
	var ok bool
	if err := viewErr(r.store, func(v controlstore.View) (err error) {
		env, _, ok, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
		return err
	}); err != nil || !ok {
		return err
	}
	b, err := r.b.Build(ctx, env, builder.Change{Files: c.Files, Source: c.Source})
	if err == nil && b.Retry {
		err = errcode.Errorf(b.Code, "the online check failed")
	}
	return err
}
