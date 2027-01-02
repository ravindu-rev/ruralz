// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// breakingPlugins is a registry whose client panics at the first fetch.
type breakingPlugins struct {
	hub.PluginArtifacts
	broken bool
}

func (p *breakingPlugins) Fetch(ctx context.Context, image string) ([]byte, error) {
	if !p.broken {
		p.broken = true
		goroutinetest.Panic()
	}
	return p.PluginArtifacts.Fetch(ctx, image)
}

// TestBuildFault has the build of a Revision panic while it renders and while it
// records: the log says so once, the caller gets an error and nothing is recorded, and
// the next build finds everything free.
func TestBuildFault(t *testing.T) {
	for name, breaks := range map[string]func(*rig, *Options){
		"the online check": func(_ *rig, o *Options) { o.PluginArtifacts = &breakingPlugins{PluginArtifacts: o.PluginArtifacts} },
		"the signature": func(_ *rig, o *Options) {
			// Build asks whether there is a key first, and record signs with it.
			next, asked := o.Signer, 0
			o.Signer = func() (signed.Signer, error) {
				if asked++; asked == 2 {
					goroutinetest.Panic()
				}
				return next()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			logger, log := goroutinetest.NewLog()
			r := newRig(t, breaks, func(_ *rig, o *Options) { o.Logger = logger })
			files := shop(map[string]string{"plugins.yaml": pluginDocs})
			built, err := r.Build(t.Context(), prod(), Change{Files: tree(t, files), Source: commit("c1")})
			fault, ok := errors.AsType[goroutine.Fault](err)
			if !ok || built.ID != "" || !strings.Contains(err.Error(), "Environment prod") || strings.Contains(err.Error(), goroutinetest.Place) {
				t.Fatalf("Build = %+v, %v, want an error of one line that holds the fault", built, err)
			}
			goroutinetest.Check(t, &fault)
			log.Fault(t, "Revision build panic recovered", "environment=prod")
			if r.store.Proposals != 0 || len(r.failed) != 0 {
				t.Errorf("%d entries and the failed builds %q, want none", r.store.Proposals, r.failed)
			}
			r.mustBuild(t, prod(), "c1", files)
		})
	}
}
