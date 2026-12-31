// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/diff"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Compiler compiles recorded Revisions as a Node does before it activates
// one.
type Compiler interface {
	// Codes returns the RZ codes the canonical content of a Revision fails
	// with, none for one that compiles. An error says that it could not be
	// told.
	Codes(ctx context.Context, d controlstore.Digest, content []byte) ([]string, error)
	// Compare returns what replacing the Revision from by to changes; a
	// from of the zero digest is no Revision, so everything is added.
	Compare(ctx context.Context, from, to Content) (Impact, error)
}

// Content is a Revision's digest and canonical content.
type Content struct {
	Digest controlstore.Digest
	Data   []byte
}

// Impact is what replacing one Revision by another changes, which an
// approver is shown and which decides whether a revert waits for one.
type Impact struct {
	// Classes are the impact classes of the diff
	// (docs/architecture/02-configuration-model.md "Diff semantics").
	Classes schemaidx.Impact
	// CapabilityGrant reports that the diff grants a Plugin a Capability.
	CapabilityGrant bool
	// Unknown reports a diff that cannot be told, as one of the Revisions
	// fails the validation of this binary.
	Unknown bool
}

// Security reports a diff of security impact.
func (i Impact) Security() bool { return i.Classes.Has(schemaidx.ImpactSecurity) }

// pipelineCompiler is a Compiler over the configuration pipeline.
type pipelineCompiler struct {
	p      *pipeline.Pipeline
	files  recordedFiles
	differ *diff.Engine
	online bool
}

// Contents is the content store, which holds the files a recorded Revision
// pins.
type Contents interface {
	Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error)
}

// NewCompiler returns a Compiler over the configuration pipeline o
// configures, the one every binary builds, which reads the files a Revision
// pins from files. With the fetches of Plugin and policy artifacts and of
// pinned images it also runs the online stage, so it reproduces a NACK about
// those too; without them such a NACK counts as one that does not reproduce.
func NewCompiler(o pipeline.Options, files Contents) (Compiler, error) {
	online := o.PluginArtifacts != nil && o.PolicyArtifacts != nil && o.PinnedImages != nil
	if online {
		o.PluginArtifacts, o.PolicyArtifacts, o.PinnedImages = pluginFetch{o.PluginArtifacts}, policyFetch{o.PolicyArtifacts}, imageFetch{o.PinnedImages}
	}
	p, err := pipeline.New(o)
	if err != nil {
		return nil, fmt.Errorf("rollout: %w", err)
	}
	differ, err := diff.New(p.HubIndex(), diff.Options{Registry: p.Registry()})
	if err != nil {
		return nil, fmt.Errorf("rollout: %w", err)
	}
	return &pipelineCompiler{p: p, files: recordedFiles{files}, differ: differ, online: online}, nil
}

// outage is the first fetch of a compilation that failed because its place,
// a registry or the content store, did not answer. The pipeline reports it
// with the code of content that is not what the Revision names, though it
// says nothing about the Revision.
type outage struct {
	mu  sync.Mutex
	err error
}

// outageKey is the context key of a compilation's outage.
type outageKey struct{}

// note keeps the error of a fetch, unless its code says that it is
// deterministic.
func note(ctx context.Context, err error, deterministic ...string) {
	o, ok := ctx.Value(outageKey{}).(*outage)
	if code, _ := errcode.CodeOf(err); err == nil || !ok || slices.Contains(deterministic, code) {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err == nil {
		o.err = err
	}
}

// pluginFetch notes the outages of its registries.
type pluginFetch struct{ of hub.PluginArtifacts }

// Fetch implements hub.PluginArtifacts.
func (f pluginFetch) Fetch(ctx context.Context, image string) ([]byte, error) {
	b, err := f.of.Fetch(ctx, image)
	note(ctx, err, hub.CodePluginArtifact, hub.CodePluginSignature, hub.CodePluginStructure)
	return b, err
}

// policyFetch notes the outages of its registries.
type policyFetch struct{ of hub.PolicyArtifacts }

// Fetch implements hub.PolicyArtifacts.
func (f policyFetch) Fetch(ctx context.Context, ref string) ([]hub.PolicyLayer, error) {
	layers, err := f.of.Fetch(ctx, ref)
	note(ctx, err, hub.CodeEngineArtifact)
	return layers, err
}

// imageFetch notes the outages of its registries.
type imageFetch struct{ of hub.PinnedImages }

// Fetch implements hub.PinnedImages.
func (f imageFetch) Fetch(ctx context.Context, image string, limit int64) ([]byte, error) {
	b, err := f.of.Fetch(ctx, image, limit)
	note(ctx, err, hub.CodePinnedLimit, hub.CodePinnedDigest, hub.CodePinnedContent)
	return b, err
}

// recordedFiles is the pinned.Source of recorded Revisions. The content
// store holds every file they pin, so one it does not return is an outage.
type recordedFiles struct{ of Contents }

// Key names the content by its digest.
func (recordedFiles) Key(_ string, d revision.Digest) string { return d.String() }

// Read returns the content recorded under d.
func (f recordedFiles) Read(ctx context.Context, _ string, d revision.Digest, limit int64) ([]byte, error) {
	o, err := f.of.Content(ctx, d.Bytes())
	switch {
	case err != nil:
		note(ctx, err)
		return nil, err
	case int64(len(o.Data)) > limit:
		return nil, pinned.ErrLimit
	default:
		return o.Data, nil
	}
}

// Codes implements Compiler. While a registry or the content store does not
// answer it cannot be told what a Node finds in the content a Revision
// names.
func (c *pipelineCompiler) Codes(ctx context.Context, d controlstore.Digest, content []byte) ([]string, error) {
	var out outage
	res, err := c.compile(context.WithValue(ctx, outageKey{}, &out), Content{Digest: d, Data: content}, c.files, c.online)
	if err != nil {
		return nil, err
	}
	if out.err != nil {
		return nil, fmt.Errorf("compile Revision %s: fetch what it names: %w", d, out.err)
	}
	var codes []string
	for _, f := range res.Diagnostics {
		if f.Severity == diag.SeverityError && !slices.Contains(codes, f.Code) {
			codes = append(codes, f.Code)
		}
	}
	slices.Sort(codes)
	return codes, nil
}

// compile runs the pipeline on a Revision's canonical content, whose pinned
// files it finds in files.
func (c *pipelineCompiler) compile(ctx context.Context, r Content, files pinned.Source, online bool) (*pipeline.Result, error) {
	d, err := revision.Parse(r.Digest.String())
	if err != nil {
		return nil, fmt.Errorf("rollout: %w", err)
	}
	res, err := c.p.FromCanonical(ctx, pipeline.CanonicalRequest{Content: r.Data, Digest: d, Name: r.Digest.String(), Online: online, Pinned: files})
	if err != nil {
		return nil, fmt.Errorf("compile Revision %s: %w", r.Digest, err)
	}
	return res, nil
}

// Compare implements Compiler. It compares what the Revisions pin by the
// digests alone.
func (c *pipelineCompiler) Compare(ctx context.Context, from, to Content) (Impact, error) {
	sides := [2]*hub.Validated{}
	for i, r := range []Content{from, to} {
		if r.Digest.IsZero() {
			sides[i] = &hub.Validated{Bundle: hub.NewBundle(nil), Revision: revision.Revision{Digest: revision.Sum(nil)}}
			continue
		}
		res, err := c.compile(ctx, r, pinned.Unread(), false)
		if err != nil {
			return Impact{}, err
		}
		if res.Validated == nil {
			return Impact{Unknown: true}, nil
		}
		sides[i] = res.Validated
	}
	d, err := c.differ.Compare(ctx, diff.Side{State: sides[0]}, diff.Side{State: sides[1]})
	if err != nil {
		return Impact{}, fmt.Errorf("compare Revision %s with %s: %w", from.Digest, to.Digest, err)
	}
	return Impact{
		Classes: d.Summary.Impact,
		CapabilityGrant: slices.ContainsFunc(d.Resources, func(r diff.Resource) bool {
			return r.Flags&diff.FlagCapabilityGrant != 0
		}),
	}, nil
}

// content returns the canonical content of a recorded Revision, none for
// the zero digest.
func (e *Engine) content(ctx context.Context, d controlstore.Digest) (Content, error) {
	if d.IsZero() {
		return Content{}, nil
	}
	o, err := e.o.Store.Content(ctx, d)
	if err != nil {
		return Content{}, fmt.Errorf("read Revision %s: %w", d, err)
	}
	if !o.Is(controlstore.KindRevision) {
		return Content{}, fmt.Errorf("content %s is no Revision", d)
	}
	return Content{Digest: d, Data: o.Data}, nil
}

// reproduce returns the codes compiling a Revision fails with.
func (e *Engine) reproduce(ctx context.Context, d controlstore.Digest) ([]string, error) {
	r, err := e.content(ctx, d)
	if err != nil {
		return nil, err
	}
	return e.o.Compiler.Codes(ctx, r.Digest, r.Data)
}

// maxImpacts bounds the comparisons the engine remembers.
const maxImpacts = 256

// replacement is the replacement of one Revision by another.
type replacement struct{ from, to controlstore.Digest }

// comparisons are the impacts the engine compared last. The two digests
// name content that never changes, so what a page shows again and again is
// compiled once.
type comparisons struct {
	// turn is held by whoever compares: one comparison, which compiles two
	// Revisions, runs at a time.
	turn  chan struct{}
	known map[replacement]Impact
}

// compare returns what replacing one Revision, the zero digest for none, by
// another changes.
func (e *Engine) compare(ctx context.Context, from, to controlstore.Digest) (Impact, error) {
	c := &e.compared
	select {
	case c.turn <- struct{}{}:
	case <-ctx.Done():
		return Impact{}, ctx.Err()
	}
	defer func() { <-c.turn }()
	key := replacement{from: from, to: to}
	if i, ok := c.known[key]; ok {
		return i, nil
	}
	a, err := e.content(ctx, from)
	if err != nil {
		return Impact{}, err
	}
	b, err := e.content(ctx, to)
	if err != nil {
		return Impact{}, err
	}
	i, err := e.o.Compiler.Compare(ctx, a, b)
	if err != nil {
		return Impact{}, err
	}
	if len(c.known) >= maxImpacts {
		clear(c.known)
	}
	c.known[key] = i
	return i, nil
}
