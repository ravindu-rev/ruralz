// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/diff"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/signing"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// MaxDiagnosticsBytes bounds the diagnostics a build keeps (target), so its
// record stays well within one entry of the Control Store.
const MaxDiagnosticsBytes = 256 << 10

// environmentFile is the environments file a render reads: the one
// Environment it renders for, as the Control Store holds it.
const environmentFile = "environment.json"

// Inputs returns the digest of what a render for env reads beside the
// Bundle: the overlay it applies and the variables it substitutes.
func Inputs(env fleet.Environment) (controlstore.Digest, error) {
	b, err := signed.Canonical(env.Inputs())
	if err != nil {
		return controlstore.Digest{}, fmt.Errorf("builder: the inputs of Environment %s: %w", env.Name, err)
	}
	return controlstore.Sum(b), nil
}

// environmentSource returns the environments file that declares env. It
// leaves the promotion path out: that names other Environments, and a
// render reads none of it.
func environmentSource(env fleet.Environment) (loader.Source, error) {
	doc, err := json.Marshal(v1alpha1.Environment{
		TypeMeta: v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: v1alpha1.KindEnvironment},
		Metadata: v1alpha1.ObjectMeta{Name: env.Name}, Spec: v1alpha1.EnvironmentSpec{Overlay: env.Spec.Overlay, Variables: env.Spec.Variables},
	})
	if err != nil {
		return loader.Source{}, fmt.Errorf("builder: Environment %s: %w", env.Name, err)
	}
	t, err := sourcetree.New([]sourcetree.File{{Path: environmentFile, Data: doc}})
	if err != nil {
		return loader.Source{}, fmt.Errorf("builder: Environment %s: %w", env.Name, err)
	}
	return loader.Source{FS: t, Path: environmentFile}, nil
}

// Rendered is one Bundle rendered for one Environment.
type Rendered struct {
	// Environment is the Environment's name.
	Environment string
	// Inputs and Levels are what the render read beside the Bundle.
	Inputs controlstore.Digest
	Levels map[string]uint32
	// Findings are every finding, errors and warnings.
	Findings diag.List
	// authors are who changed the inputs since a Revision was recorded.
	authors []fleet.Author
	// state is the pipeline's output, nil when an offline check failed; an
	// online check that failed leaves it set.
	state *hub.Validated
	// unanswered reports an error of the online check, which, unlike an
	// offline one, another render may not repeat: a registry may answer.
	unanswered bool
	// source holds the files the render read.
	source *sourcetree.Tree
}

// Succeeded reports a render without an error.
func (r *Rendered) Succeeded() bool { return r.state != nil && !r.Findings.HasErrors() }

// Digest returns the digest of the Revision the Bundle renders to, zero when
// an offline check failed.
func (r *Rendered) Digest() controlstore.Digest {
	if r.state == nil {
		return controlstore.Digest{}
	}
	return r.state.Revision.Digest.Bytes()
}

// Code returns the RZ code of the first error, empty without one.
func (r *Rendered) Code() string { return r.Findings.FirstErrorCode() }

// Diagnostics returns the findings as ruralz bundle validate --output json
// prints them, less its whitespace.
func (r *Rendered) Diagnostics() (json.RawMessage, error) {
	return r.Findings.Compact(MaxDiagnosticsBytes)
}

// Render renders files, a Bundle's directory rooted at ruralz.yaml, for env
// with every offline check, and the online check of its Plugin and policy
// artifacts when online is set. The error is the store's, loader.ErrSource
// for files that cannot be read, or ctx's; findings are in the result.
func (b *Builder) Render(ctx context.Context, env fleet.Environment, files fs.FS, online bool) (*Rendered, error) {
	inputs, err := Inputs(env)
	if err != nil {
		return nil, err
	}
	envs, err := environmentSource(env)
	if err != nil {
		return nil, err
	}
	levels, err := b.levels()
	if err != nil {
		return nil, err
	}
	read := sourcetree.Record(files)
	res, err := b.p.Run(ctx, pipeline.Request{
		Source: loader.Source{FS: read, Path: "."}, Environments: envs, Environment: env.Name, Online: online, Levels: levels,
	})
	if err != nil {
		return nil, fmt.Errorf("builder: render for Environment %s: %w", env.Name, err)
	}
	source, err := read.Tree()
	if err != nil {
		return nil, fmt.Errorf("builder: the source files of Environment %s: %w", env.Name, err)
	}
	return &Rendered{
		Environment: env.Name, Inputs: inputs, Levels: unsigned(levels), Findings: located(res.Diagnostics), authors: env.Authors,
		state: res.Validated, unanswered: res.Validated != nil && res.HasErrors(), source: source,
	}, nil
}

// Levels returns the schema level per apiVersion a render uses now.
func (b *Builder) Levels() (map[string]uint32, error) {
	l, err := b.levels()
	return unsigned(l), err
}

// levels returns the schema levels of the Control Store's version.
func (b *Builder) levels() (map[string]int, error) {
	var v controlstore.Version
	if err := b.view(func(view controlstore.View) error {
		v, _ = view.Version()
		return nil
	}); err != nil {
		return nil, err
	}
	return levelsOf(v, b.p.Levels()), nil
}

// view runs fn on the committed state.
func (b *Builder) view(fn func(controlstore.View) error) error {
	var failed error
	if err := b.o.Store.View(func(v controlstore.View) { failed = fn(v) }); err != nil {
		return fmt.Errorf("builder: read the Control Store: %w", err)
	}
	return failed
}

// unsigned returns levels as records and the Control Stream carry them.
func unsigned(levels map[string]int) map[string]uint32 {
	out := make(map[string]uint32, len(levels))
	for v, l := range levels {
		out[v] = uint32(max(l, 0)) //nolint:gosec // G115: a schema level is a small count.
	}
	return out
}

// located returns findings without the positions that lie in the
// environments file of the render, which no user wrote: a finding about the
// Environment's definition names the Environment alone.
func located(l diag.List) diag.List {
	for i := range l {
		if l[i].File == environmentFile {
			l[i].Location = diag.Location{}
		}
		l[i].Related = slices.DeleteFunc(slices.Clone(l[i].Related), func(r diag.Related) bool { return r.File == environmentFile })
	}
	return l
}

// artifacts returns the references of every Plugin and policy artifact the
// Bundle names, as fleet.RevisionMeta.Artifacts holds them.
func artifacts(b *hub.Bundle) ([]string, error) {
	seen := map[string]bool{}
	for _, r := range b.Resources() {
		var ref string
		if p, ok := hub.Object[v1alpha1.Plugin](r); ok {
			ref = p.Spec.Image
		} else if ref, ok = hub.EngineBundle(r.Config); !ok {
			continue
		}
		a, err := signing.ParseReference(ref)
		if err != nil || a.Digest.IsZero() {
			return nil, fmt.Errorf("builder: %s %s names no artifact by digest: %q", r.ID.Kind, r.ID.Name, ref)
		}
		seen[strings.ToLower(a.Registry)+"/"+a.Repository+"@"+a.Digest.String()] = true
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

// stateOf returns the pipeline's output for a recorded Revision, run again
// from its content. A Revision this release no longer reads, and none, is
// the empty Bundle, against which a diff shows all of the other side.
func (b *Builder) stateOf(ctx context.Context, d controlstore.Digest) (*hub.Validated, error) {
	if !d.IsZero() {
		o, err := b.o.Store.Content(ctx, d)
		if err != nil {
			return nil, fmt.Errorf("builder: the content of Revision %s: %w", d, err)
		}
		digest, err := revision.Parse(d.String())
		if err != nil {
			return nil, fmt.Errorf("builder: %w", err)
		}
		res, err := b.p.FromCanonical(ctx, pipeline.CanonicalRequest{Content: o.Data, Digest: digest, Name: digest.Short()})
		if err != nil {
			return nil, fmt.Errorf("builder: Revision %s: %w", d, err)
		}
		if res.Validated != nil {
			return res.Validated, nil
		}
		b.log.WarnContext(ctx, "a recorded Revision no longer validates; it is compared as an empty Bundle", logDigest(d), logCode(res.Diagnostics.FirstErrorCode()))
	}
	none := hub.NewBundle(nil)
	rev, err := b.enc.Encode(ctx, none, canonical.Options{Now: b.o.Clock.Now})
	if err != nil {
		return nil, fmt.Errorf("builder: the empty Bundle: %w", err)
	}
	return &hub.Validated{Bundle: none, Chains: map[string]*hub.Chain{}, Revision: rev}, nil
}

// Recorded names a Revision recorded for an Environment.
type Recorded struct {
	Environment string
	Digest      controlstore.Digest
}

// compare diffs the recorded Revision from, of a zero Digest for none, with
// to, which was rendered for environment.
func (b *Builder) compare(ctx context.Context, from Recorded, to *hub.Validated, environment string) (*diff.Diff, error) {
	prev, err := b.stateOf(ctx, from.Digest)
	if err != nil {
		return nil, err
	}
	d, err := b.diff.Compare(ctx, diff.Side{State: prev, Environment: from.Environment}, diff.Side{State: to, Environment: environment})
	if err != nil {
		return nil, fmt.Errorf("builder: diff for Environment %s: %w", environment, err)
	}
	return d, nil
}

// Diff returns the ruralz.diff.v1 diff between two recorded Revisions, of
// one Environment or of two. A from of a zero Digest is the empty Bundle.
func (b *Builder) Diff(ctx context.Context, from, to Recorded) ([]byte, error) {
	free, err := hold(ctx, b.renders)
	if err != nil {
		return nil, err
	}
	defer free()
	state, err := b.stateOf(ctx, to.Digest)
	if err != nil {
		return nil, err
	}
	d, err := b.compare(ctx, from, state, to.Environment)
	if err != nil {
		return nil, err
	}
	return d.AppendJSON(nil), nil
}

// Preview is an edited Bundle rendered for an Environment, recorded nowhere.
type Preview struct {
	*Rendered
	// Diff is the ruralz.diff.v1 diff from the Environment's newest
	// Revision, nil when an offline check failed.
	Diff []byte
}

// Preview renders files for env as Render does, and compares them with the
// Environment's newest Revision. At most Renders of Preview, Push and Diff
// run at a time; the others wait.
func (b *Builder) Preview(ctx context.Context, env fleet.Environment, files fs.FS, online bool) (*Preview, error) {
	free, err := hold(ctx, b.renders)
	if err != nil {
		return nil, err
	}
	defer free()
	r, err := b.Render(ctx, env, files, online)
	if err != nil {
		return nil, err
	}
	out := &Preview{Rendered: r}
	if r.state == nil {
		return out, nil
	}
	var from controlstore.Digest
	if err := b.view(func(v controlstore.View) (err error) {
		from, err = newest(v, env.Name)
		return err
	}); err != nil {
		return nil, err
	}
	d, err := b.compare(ctx, Recorded{env.Name, from}, r.state, env.Name)
	if err != nil {
		return nil, err
	}
	out.Diff = d.AppendJSON(nil)
	return out, nil
}

// newest returns the digest of an Environment's newest Revision: its newest
// successful build's, or else the last one recorded; zero without any.
func newest(v controlstore.View, environment string) (controlstore.Digest, error) {
	builds, err := fleet.Builds(v, environment)
	if err != nil {
		return controlstore.Digest{}, err
	}
	if i := slices.IndexFunc(builds, fleet.Build.Succeeded); i >= 0 {
		return builds[i].Digest, nil
	}
	if recs := v.Revisions(environment); len(recs) > 0 {
		return recs[0].Digest, nil
	}
	return controlstore.Digest{}, nil
}
