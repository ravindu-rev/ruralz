// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package builder turns the source files of a Bundle into recorded
// Revisions (docs/architecture/04-control-plane-and-gitops.md "Building and
// recording a Revision"): per Environment it renders them with the
// Environment's overlay and variables, runs every offline check and the
// online check of Plugin and policy artifacts and pinned images, and records
// the canonical content, the source files, the files the Revision pins and
// the diff from the Environment's Revision before it, with the signed
// Revision record, the build and its audit entry in one entry of the Control
// Store. A build that finds errors is recorded with its diagnostics.
//
// The input is a file system and the fleet.Source it came from, so a commit
// of a Git source, a push and any other source build alike. The builder
// writes only on the leader. It also signs recorded Revisions again when the
// online key changes and deletes the builds and Revisions nothing needs.
package builder

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diff"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/pluginhost"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Codes the builder raises beside the pipeline's.
const (
	// codeLimit is RZ-CFG-001: a Revision too large to record, or more
	// content than the source limit takes.
	codeLimit = "RZ-CFG-001"
	// CodeMismatch is RZ-CFG-027: a pushed Bundle that renders to another
	// digest than the push named.
	CodeMismatch = "RZ-CFG-027"
	// codeSignature is RZ-CFG-033: an artifact whose signature failed.
	codeSignature = "RZ-CFG-033"
	// CodeKey is RZ-CP-014: no usable online key, or one that did not sign.
	CodeKey = "RZ-CP-014"
	// CodeGate is RZ-CP-005: a push to an Environment that requires
	// approval.
	CodeGate = "RZ-CP-005"
)

// Renders is how many Bundles requests render at a time, beside the builds
// of the Git sources (target): a render of a Bundle at its size limits
// holds hundreds of megabytes.
const Renders = 2

// Store is what the builder needs of the Control Store.
type Store interface {
	Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	View(fn func(controlstore.View)) error
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
	PruneRevisions(ctx context.Context, keep func(environment string, d controlstore.Digest) bool) (int, error)
}

// Options configure a Builder.
type Options struct {
	// Store is the Control Store.
	Store Store
	// Signer returns the active online key's signer, RZ-CP-014 when there
	// is none: nothing is recorded then.
	Signer func() (signed.Signer, error)
	// PolicyArtifacts, PluginArtifacts and PinnedImages fetch what the
	// online check reads.
	PolicyArtifacts hub.PolicyArtifacts
	PluginArtifacts hub.PluginArtifacts
	PinnedImages    hub.PinnedImages
	// Signatures returns what the last fetch of an artifact, named as
	// fleet.RevisionMeta.Artifacts does, found of its signatures; nil knows
	// of none.
	Signatures func(artifact string) (fleet.ArtifactSignature, bool)
	// Live reports the Revisions Nodes run, which are never deleted; nil
	// reports none.
	Live fleet.Live
	// Failed is called for every failed build it records of a source whose
	// last build did not fail with that code; nil calls nothing.
	Failed func(environment, code string)
	// Clock times builds; nil is clock.Real().
	Clock clock.Clock
	// Logger receives what the builder did; nil discards.
	Logger *slog.Logger
	// Workers bounds the goroutines of one render; less than 1 is
	// GOMAXPROCS.
	Workers int
	// Schemas, Views and Converters are pipeline.Options' of the same names:
	// nil, as in ruralz-control, is what this release serves. The
	// configuration conformance suite sets others to reach the codes that no
	// release raises yet.
	Schemas    *schemaidx.Set
	Views      *schemaview.Set
	Converters *convert.Registry
	// Serving is pipeline.Options' too: what the build serves; nil is
	// milestone.Current().
	Serving *milestone.Serving
	// Releases are the releases that decide the levels under a Control Store
	// version, oldest first; nil is those up to this one. A test of an upgrade
	// to a release that is not made yet adds its row.
	Releases []Release
}

// Builder builds and records Revisions. It is safe for concurrent use.
type Builder struct {
	o    Options
	log  *slog.Logger
	p    *pipeline.Pipeline
	enc  *canonical.Encoder
	diff *diff.Engine
	// releases are Options.Releases.
	releases []Release
	// renders holds the renders of requests; records the one change of
	// builds, Revisions and signatures under way, so what it read of the
	// Control Store still holds when it commits.
	renders, records chan struct{}
}

// New returns a Builder, compiling the configuration pipeline.
func New(o Options) (*Builder, error) {
	if o.Store == nil || o.Signer == nil {
		return nil, errors.New("builder: a Store and a Signer are required")
	}
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Workers < 1 {
		o.Workers = runtime.GOMAXPROCS(0)
	}
	if o.Failed == nil {
		o.Failed = func(string, string) {}
	}
	if o.Releases == nil {
		o.Releases = releases()
	}
	c, err := cel.New()
	if err != nil {
		return nil, fmt.Errorf("builder: %w", err)
	}
	p, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(),
		PolicyArtifacts: o.PolicyArtifacts, PluginArtifacts: o.PluginArtifacts, Plugins: pluginhost.Checker{Clock: o.Clock},
		Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), PinnedImages: o.PinnedImages,
		CEL: c, Workers: o.Workers, Now: o.Clock.Now, Schemas: o.Schemas, Views: o.Views, Converters: o.Converters, Serving: o.Serving,
	})
	if err != nil {
		return nil, fmt.Errorf("builder: %w", err)
	}
	d, err := diff.New(p.HubIndex(), diff.Options{Workers: o.Workers, Registry: p.Registry()})
	if err != nil {
		return nil, fmt.Errorf("builder: %w", err)
	}
	return &Builder{
		o: o, log: o.Logger.With(slog.String(catalog.KeyComponent, "builder")), p: p, enc: canonical.NewEncoder(p.HubIndex()), diff: d, releases: o.Releases,
		renders: make(chan struct{}, Renders), records: make(chan struct{}, 1),
	}, nil
}

// Definitions reads the Environment and Cluster definitions of a control/
// directory with the pipeline's rules, in the apiVersions a render reads now
// (Levels). The error is the store's, loader.ErrSource for a directory that
// cannot be read, or ctx's.
func (b *Builder) Definitions(ctx context.Context, src loader.Source) (*loader.Definitions, error) {
	levels, err := b.levels()
	if err != nil {
		return nil, err
	}
	return b.p.ReadDefinitions(ctx, src, levels)
}

// KeyID returns the ID of the online key that signs Revisions now, RZ-CP-014
// when there is none.
func (b *Builder) KeyID() (string, error) {
	_, id, err := b.signer()
	return id, err
}

// signer returns the active online key's signer with its key ID.
func (b *Builder) signer() (signed.Signer, string, error) {
	s, err := b.o.Signer()
	if err != nil {
		return nil, "", err
	}
	id, err := signed.KeyID(s.Public())
	if err != nil {
		return nil, "", errcode.Wrap(CodeKey, err)
	}
	return s, id, nil
}

// hold takes a place in s, waiting until one is free or ctx ends, and
// returns what frees it.
func hold(ctx context.Context, s chan struct{}) (func(), error) {
	select {
	case s <- struct{}{}:
		return func() { <-s }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}
