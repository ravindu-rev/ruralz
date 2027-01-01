// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package builder

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/canonical"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/diff"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pinned"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/ulid"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// maxSignatureEntries bounds the signature.failed audit entries of one
// build, one for each resource that names an unsigned artifact.
const maxSignatureEntries = 16

// Change is the source files of a Bundle and the change they came from.
type Change struct {
	// Files is the Bundle's directory, rooted at ruralz.yaml.
	Files  fs.FS
	Source fleet.Source
	// Findings are what the source found in the change before any render,
	// such as a link in place of the directory: with an error among them
	// nothing is rendered, and the build fails with them.
	Findings diag.List
	// By is who had the build made, for its audit entries; the zero By is
	// the source itself.
	By By
	// Ungated admits a push to an Environment that requires approval, as
	// sources.allowUngated[] does for the Environments it names.
	Ungated bool
}

// By is an actor of the audit log.
type By struct {
	Actor audit.Actor
	// Role is the role the actor acted with and Address the source address
	// of their request; both are empty for a source that builds by itself.
	Role    string
	Address string
}

// by returns who had c built.
func (c Change) by() By {
	switch {
	case c.By != By{}:
		return c.By
	case c.Source.Kind == fleet.SourceGit:
		return By{Actor: audit.Actor{Kind: audit.ActorGit, Name: c.Source.Origin()}}
	case c.Source.Kind == fleet.SourceCRD:
		return By{Actor: audit.Actor{Kind: audit.ActorKubernetes, Name: c.Source.Origin()}}
	default:
		return By{Actor: audit.Actor{Kind: audit.ActorSystem, Name: c.Source.Origin()}}
	}
}

// Stands reports whether last, the newest build a source made for env, is
// what building source for it now would record again: last is of the same
// change from the same place, read the overlay and the variables env has
// now, and, when it failed, rendered at the schema levels of now, since a
// recorded Revision is never rendered again. Whether the artifacts that a
// failed build lacked are there by now is another question, which last.Retry
// asks.
func (b *Builder) Stands(env fleet.Environment, last fleet.Build, source fleet.Source) (bool, error) {
	inputs, err := env.Inputs().Digest()
	if err != nil {
		return false, err
	}
	if last.ID == "" || !sameSource(last, fleet.Build{Source: source, Inputs: inputs}) {
		return false, nil
	}
	if last.Succeeded() {
		return true, nil
	}
	levels, err := b.Levels()
	return err == nil && maps.Equal(last.Levels, levels), err
}

// Build renders a change for env and records the outcome: the Revision,
// signed, with its content, source files and diff, or the findings that
// stopped it. When the build before it (history.last) is of the same change
// with the same outcome, Build returns that one and records nothing.
//
// Nothing is recorded without a signing key, RZ-CP-014, or when the
// Control Store takes no write; the caller tries again. So it does after a panic,
// which is logged and ends this build alone: no Bundle that the code cannot take
// keeps the other Environments from their builds. Any other error is Render's.
func (b *Builder) Build(ctx context.Context, env fleet.Environment, c Change) (built fleet.Build, err error) {
	err = goroutine.Try(func() (err error) {
		built, err = b.build(ctx, env, c)
		return err
	})
	if fault := faultlog.Of(err); fault != nil {
		b.log.ErrorContext(ctx, "Revision build panic recovered", append([]any{catalog.KeyEnvironment, env.Name}, fault...)...)
		return fleet.Build{}, fmt.Errorf("builder: build for Environment %s: %w", env.Name, err)
	}
	return built, err
}

// build builds and records as Build does.
func (b *Builder) build(ctx context.Context, env fleet.Environment, c Change) (fleet.Build, error) {
	if _, err := b.o.Signer(); err != nil {
		return fleet.Build{}, err
	}
	r, err := b.render(ctx, env, c)
	if err != nil {
		return fleet.Build{}, err
	}
	if r.Succeeded() {
		build, err := b.record(ctx, r, c, audit.ActionRevisionRecorded)
		if !errors.Is(err, controlstore.ErrEntryTooLarge) {
			return build, err
		}
		r.tooLarge()
	}
	return b.reject(ctx, r, c)
}

// Push renders a pushed Bundle for env and records it as Build does, when
// it renders to want. One that has errors or renders to another digest,
// RZ-CFG-027, is refused with an error that carries the findings and
// recorded as no build, only in the audit log. So is, with RZ-CP-005 and
// before any render, a push to an Environment that requires approval unless
// c is Ungated, which its audit entry then says. Error and build carry the
// findings the build's record leaves out too.
func (b *Builder) Push(ctx context.Context, env fleet.Environment, c Change, want controlstore.Digest) (fleet.Build, error) {
	if c.Ungated = c.Ungated && env.RequiresApproval(); !c.Ungated && env.RequiresApproval() {
		entries, err := b.rejection(&Rendered{Environment: env.Name}, c, CodeGate)
		if err == nil {
			err = b.refused(ctx, env.Name, entries)
		}
		if err != nil {
			return fleet.Build{}, err
		}
		return fleet.Build{}, errcode.Errorf(CodeGate, "Environment %s requires approval, and sources.allowUngated[] does not admit a push to it: merge the change to its Git source", env.Name)
	}
	free, err := hold(ctx, b.renders)
	if err != nil {
		return fleet.Build{}, err
	}
	defer free()
	if _, err := b.o.Signer(); err != nil {
		return fleet.Build{}, err
	}
	r, err := b.render(ctx, env, c)
	if err != nil {
		return fleet.Build{}, err
	}
	if r.Succeeded() && r.Digest() != want {
		r.Findings = append(r.Findings, diag.Diagnostic{
			Code: CodeMismatch, Severity: diag.SeverityError,
			Message: fmt.Sprintf("the Bundle renders to %s for Environment %s, not to the %s the push names", r.Digest(), env.Name, want),
		})
	}
	if r.Succeeded() {
		build, err := b.record(ctx, r, c, audit.ActionRevisionPushed)
		if err == nil {
			build.Diagnostics, err = r.Diagnostics()
		}
		if !errors.Is(err, controlstore.ErrEntryTooLarge) {
			return build, err
		}
		r.tooLarge()
	}
	encoded, err := r.Diagnostics()
	if err != nil {
		return fleet.Build{}, err
	}
	entries, err := b.rejection(r, c, r.Code())
	if err != nil {
		return fleet.Build{}, err
	}
	if err := b.refused(ctx, env.Name, entries); err != nil {
		return fleet.Build{}, err
	}
	return fleet.Build{}, errcode.Wrap(r.Code(), &refusal{environment: env.Name, findings: r.Findings, encoded: encoded})
}

// refused writes the audit entries of a push that records nothing.
func (b *Builder) refused(ctx context.Context, environment string, entries [][]byte) error {
	if _, err := b.o.Store.Propose(ctx, controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: entries}}}); err != nil {
		return fmt.Errorf("builder: audit the refused push for Environment %s: %w", environment, err)
	}
	return nil
}

// render renders a change with the online check, unless its source found an
// error in it.
func (b *Builder) render(ctx context.Context, env fleet.Environment, c Change) (*Rendered, error) {
	if !c.Findings.HasErrors() {
		src := loader.Source{FS: c.Files, Path: "."}
		if c.Source.Kind == fleet.SourceCRD {
			src.Pinned = pinned.None("cannot be read: a Bundle of Kubernetes custom resources has no files of its own")
		}
		r, err := b.renderSource(ctx, env, src, true)
		if err != nil {
			return nil, err
		}
		r.Findings = slices.Concat(c.Findings, r.Findings)
		return r, nil
	}
	inputs, err := env.Inputs().Digest()
	if err != nil {
		return nil, err
	}
	levels, err := b.Levels()
	if err != nil {
		return nil, err
	}
	return &Rendered{Environment: env.Name, Inputs: inputs, Levels: levels, Findings: c.Findings, authors: env.Authors}, nil
}

// tooLarge adds the finding of a Revision whose record passes the bound of
// an entry. Only the references of its artifacts and the digests of its
// pinned files grow without a bound of their own.
func (r *Rendered) tooLarge() {
	r.Findings = append(r.Findings, diag.Diagnostic{
		Code: codeLimit, Severity: diag.SeverityError,
		Message: "the Revision's record, which names every artifact and pinned file, passes the 1 MiB one entry of the Control Store holds",
	})
}

// refusal is a Bundle that records no Revision, with its findings for the
// answer.
type refusal struct {
	environment string
	findings    diag.List
	encoded     json.RawMessage
}

// Error names the first error.
func (e *refusal) Error() string {
	i := slices.IndexFunc(e.findings, func(d diag.Diagnostic) bool { return d.Severity != diag.SeverityWarning })
	if i < 0 {
		return "the Bundle is refused for Environment " + e.environment
	}
	return "the Bundle is refused for Environment " + e.environment + ": " + e.findings[i].Message
}

// Diagnostics returns the findings as Rendered.Diagnostics does.
func (e *refusal) Diagnostics() json.RawMessage { return e.encoded }

// recorded returns the findings as the record of a build keeps them: at
// most MaxDiagnosticsBytes of them.
func (r *Rendered) recorded() (json.RawMessage, error) {
	return r.Findings.Compact(MaxDiagnosticsBytes)
}

// record records a successful render as the Revision, its signature, the
// build and the audit entry, in one entry.
func (b *Builder) record(ctx context.Context, r *Rendered, c Change, action string) (fleet.Build, error) {
	free, err := hold(ctx, b.records)
	if err != nil {
		return fleet.Build{}, err
	}
	defer free()
	signer, keyID, err := b.signer()
	if err != nil {
		return fleet.Build{}, err
	}
	d := r.Digest()
	var (
		before   history
		from     controlstore.Digest
		recorded bool
		envelope signed.Envelope
		sigIndex uint64
	)
	if err := b.view(func(v controlstore.View) (err error) {
		if before, err = historyOf(v, r.Environment, c.Source.Kind); err != nil {
			return err
		}
		if from, err = newest(v, r.Environment); err != nil {
			return err
		}
		_, recorded = v.Revision(r.Environment, d)
		envelope, sigIndex, _, err = fleet.Get[signed.Envelope](v, fleet.BucketRevisionSignatures, fleet.Key(r.Environment, d.String()))
		return err
	}); err != nil {
		return fleet.Build{}, err
	}
	now, by, source := b.o.Clock.Now().UTC(), c.by(), r.sourceOf(c, before)
	build := fleet.Build{Environment: r.Environment, Source: source, At: now, Inputs: r.Inputs, Levels: r.Levels, Digest: d}
	if build.Diagnostics, err = r.recorded(); err != nil {
		return fleet.Build{}, err
	}
	var p controlstore.Proposal
	if !recorded {
		if p, err = b.revision(ctx, r, source, from, now); err != nil {
			return fleet.Build{}, err
		}
	}
	if sigIndex == 0 || envelope.KeyID != keyID {
		op, err := sign(ctx, signer, keyID, r.Environment, d, now, sigIndex)
		if err != nil {
			return fleet.Build{}, err
		}
		p.Ops = append(p.Ops, op)
	}
	if len(p.Ops) == 0 && repeats(before.last, build) {
		return before.last, nil
	}
	target := "Environment " + r.Environment + " at " + source.Describe()
	if c.Ungated {
		target += ", which sources.allowUngated[] admits"
	}
	entry, err := audit.Entry{
		Time: now, Actor: by.Actor, Role: by.Role, Source: by.Address, Action: action, Target: target, Digests: []string{d.String()}, Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		return fleet.Build{}, err
	}
	if err := b.commit(ctx, &build, before.builds, p, [][]byte{entry}); err != nil {
		return fleet.Build{}, err
	}
	b.log.InfoContext(ctx, "Revision recorded", logEnvironment(r.Environment), logDigest(d), slog.String(catalog.KeyReference, source.Describe()))
	return build, nil
}

// history is what was built for an Environment before another build.
type history struct {
	// builds are its builds, newest first.
	builds []fleet.Build
	// last is the newest build the next one follows, and good the newest of
	// those with a Revision; each is the zero Build without one.
	last, good fleet.Build
	// carried are the authors of the Revisions the next one follows that
	// never reached complete in every Cluster.
	carried []fleet.Author
}

// historyOf returns the history that the next build of a source of kind
// follows. A push stands beside what its Environment's source gives: a build
// of a Git or CRD source follows those of either, whichever the
// Environment had at the time, and a push follows every build
// (docs/architecture/04-control-plane-and-gitops.md "Commit authorship").
func historyOf(v controlstore.View, environment string, kind fleet.SourceKind) (history, error) {
	builds, err := fleet.Builds(v, environment)
	if err != nil {
		return history{}, err
	}
	h := history{builds: builds}
	var primary fleet.Build
	for _, b := range builds {
		pushed := b.Source.Kind == fleet.SourcePush
		if pushed && kind != fleet.SourcePush {
			continue
		}
		if h.last.ID == "" {
			h.last = b
		}
		if !b.Succeeded() {
			continue
		}
		if h.good.ID == "" {
			h.good = b
		}
		if !pushed {
			primary = b
			break
		}
	}
	follows := []fleet.Build{h.good}
	if primary.ID != h.good.ID {
		follows = append(follows, primary)
	}
	for _, b := range follows {
		if b.ID == "" {
			continue
		}
		done, err := completeEverywhere(v, environment, b.Digest)
		if err != nil {
			return history{}, err
		}
		if !done {
			h.carried = append(h.carried, b.Source.Authors...)
		}
	}
	return h, nil
}

// completeEverywhere reports whether a Revision reached complete in every
// Cluster of an Environment, which has at least one.
func completeEverywhere(v controlstore.View, environment string, d controlstore.Digest) (bool, error) {
	clusters, err := fleet.ClustersOf(v, environment)
	if err != nil || len(clusters) == 0 {
		return false, err
	}
	for _, c := range clusters {
		rollouts, err := fleet.Rollouts(v, c.Name)
		if err != nil {
			return false, err
		}
		if !slices.ContainsFunc(rollouts, func(r fleet.Rollout) bool { return r.Digest == d && r.State == fleet.RolloutComplete }) {
			return false, nil
		}
	}
	return true, nil
}

// sourceOf returns the source of c as the build records it after before.
// Who made a change that never ran everywhere is an author of the Revision
// that runs it first, and so is whoever changed the overlay or the variables
// since the Revision before, as they would be had they changed the Bundle.
func (r *Rendered) sourceOf(c Change, before history) fleet.Source {
	s := c.Source
	s.Authors = slices.Concat(s.Authors, before.carried)
	if before.good.ID == "" || before.good.Inputs != r.Inputs {
		s.Authors = append(s.Authors, r.authors...)
	}
	return s.Bounded()
}

// revision returns what records a Revision for the first time: its content,
// source files, pinned files and diff from the Revision before it, and the
// record. A pinned file is an object of its own, which the Revisions that pin
// it share, so the source files leave it out.
func (b *Builder) revision(ctx context.Context, r *Rendered, source fleet.Source, from controlstore.Digest, now time.Time) (controlstore.Proposal, error) {
	delta, err := b.compare(ctx, Recorded{r.Environment, from}, r.state, r.Environment)
	if err != nil {
		return controlstore.Proposal{}, err
	}
	var paths []string
	for _, f := range r.state.PinnedPaths() {
		paths = append(paths, f.Path)
	}
	files, err := r.read.Tree(paths...)
	if err != nil {
		return controlstore.Proposal{}, fmt.Errorf("builder: the source files of Environment %s: %w", r.Environment, err)
	}
	encoded, err := files.Encode()
	if err != nil {
		return controlstore.Proposal{}, fmt.Errorf("builder: %w", err)
	}
	refs, err := artifacts(r.state.Bundle)
	if err != nil {
		return controlstore.Proposal{}, err
	}
	sizes := map[string]int64{}
	maps.Copy(sizes, r.state.ImageBytes)
	for _, f := range r.state.PinnedFiles {
		sizes[f.Digest.String()] = int64(len(f.Data))
	}
	content := r.state.Revision.Content
	meta, err := json.Marshal(fleet.RevisionMeta{
		Source: source, Levels: unsigned(map[string]int{v1alpha1.APIVersion: r.state.Level}), Impacts: delta.Summary.Impact.Strings(),
		GrantsCapability: slices.ContainsFunc(delta.Resources, func(c diff.Resource) bool { return c.Flags&diff.FlagCapabilityGrant != 0 }),
		Bytes:            int64(len(content)), Artifacts: refs, Signatures: b.signatures(refs), PinnedBytes: sizes,
	})
	if err != nil {
		return controlstore.Proposal{}, fmt.Errorf("builder: %w", err)
	}
	objects := []controlstore.Object{
		{Kind: controlstore.KindRevision, Format: canonical.Format, Data: content},
		{Kind: controlstore.KindSource, Format: sourcetree.Format, Data: encoded},
		{Kind: controlstore.KindDiff, Format: diff.Format, Data: delta.AppendJSON(nil)},
	}
	record := controlstore.RevisionRecord{
		Environment: r.Environment, Digest: r.Digest(), Source: objects[1].Digest(), Diff: objects[2].Digest(), Meta: meta, RecordedAt: now,
	}
	for _, f := range r.state.PinnedFiles {
		objects = append(objects, controlstore.Object{Kind: controlstore.KindPinned, Format: pinned.Format, Data: f.Data})
		record.Pinned = append(record.Pinned, f.Digest.Bytes())
	}
	return controlstore.Proposal{Content: objects, Ops: []controlstore.Op{controlstore.RecordRevision{Revision: record}}}, nil
}

// Bounds of the signatures a Revision's record names (target).
const (
	maxSigners    = 4
	maxSignerText = 512
)

// signatures returns what is known of the signatures of artifacts.
func (b *Builder) signatures(artifacts []string) []fleet.ArtifactSignature {
	if b.o.Signatures == nil {
		return nil
	}
	var out []fleet.ArtifactSignature
	for _, a := range artifacts {
		s, ok := b.o.Signatures(a)
		if !ok {
			continue
		}
		s.Artifact, s.Unverified = a, cut(s.Unverified)
		s.Signers = slices.Clone(s.Signers[:min(len(s.Signers), maxSigners)])
		for i := range s.Signers {
			s.Signers[i] = cut(s.Signers[i])
		}
		out = append(out, s)
	}
	return out
}

// cut cuts a text to maxSignerText bytes, whole characters.
func cut(s string) string {
	if len(s) <= maxSignerText {
		return s
	}
	return strings.ToValidUTF8(s[:maxSignerText], "")
}

// sign returns the op that stores the signed record of a Revision in place
// of the one at index, zero for none.
func sign(ctx context.Context, signer signed.Signer, keyID, environment string, d controlstore.Digest, now time.Time, index uint64) (controlstore.Op, error) {
	env, err := signed.Sign(ctx, signer, signed.Revision{Digest: d.String(), Environment: environment, KeyID: keyID, Time: signed.Time{Time: now}})
	if err != nil {
		return nil, errcode.Wrap(CodeKey, fmt.Errorf("sign Revision %s of Environment %s: %w", d, environment, err))
	}
	return fleet.Put(fleet.BucketRevisionSignatures, fleet.Key(environment, d.String()), env, fleet.Unchanged(index))
}

// reject records a failed render as a failed build.
func (b *Builder) reject(ctx context.Context, r *Rendered, c Change) (fleet.Build, error) {
	free, err := hold(ctx, b.records)
	if err != nil {
		return fleet.Build{}, err
	}
	defer free()
	var before history
	if err := b.view(func(v controlstore.View) (err error) {
		before, err = historyOf(v, r.Environment, c.Source.Kind)
		return err
	}); err != nil {
		return fleet.Build{}, err
	}
	last := before.last
	build := fleet.Build{
		Environment: r.Environment, Source: r.sourceOf(c, before), At: b.o.Clock.Now().UTC(), Inputs: r.Inputs, Levels: r.Levels, Code: r.Code(), Retry: r.unanswered,
	}
	if build.Diagnostics, err = r.recorded(); err != nil {
		return fleet.Build{}, err
	}
	if repeats(last, build) {
		return last, nil
	}
	entries, err := b.rejection(r, c, build.Code)
	if err != nil {
		return fleet.Build{}, err
	}
	if err := b.commit(ctx, &build, before.builds, controlstore.Proposal{}, entries); err != nil {
		return fleet.Build{}, err
	}
	if !sameSource(last, build) || last.Code != build.Code {
		b.o.Failed(r.Environment, build.Code)
	}
	b.log.WarnContext(ctx, "Revision build failed", logEnvironment(r.Environment), logCode(build.Code), slog.String(catalog.KeyReference, build.Source.Describe()))
	return build, nil
}

// rejection returns the audit entries of a change that records no Revision:
// that it was rejected with a code and, for each resource that names an
// artifact whose signature did not pass, that it failed.
func (b *Builder) rejection(r *Rendered, c Change, code string) ([][]byte, error) {
	by, source := c.by(), c.Source.Describe()
	e := audit.Entry{
		Time: b.o.Clock.Now(), Actor: by.Actor, Role: by.Role, Source: by.Address, Action: audit.ActionRevisionRejected,
		Target: "Environment " + r.Environment + " at " + source + ": " + code, Result: audit.ResultFailure,
	}
	if d := r.Digest(); !d.IsZero() {
		e.Digests = []string{d.String()}
	}
	first, err := e.Encode()
	if err != nil {
		return nil, err
	}
	out := [][]byte{first}
	for _, d := range r.Findings {
		if !d.SignatureFailed || len(out) > maxSignatureEntries {
			continue
		}
		of := "an artifact"
		if d.Resource != nil {
			of = d.Resource.Kind + " " + d.Resource.Name
		}
		e.Action, e.Target = audit.ActionSignatureFailed, of+" of Environment "+r.Environment+" at "+source
		b, err := e.Encode()
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

// commit proposes p with build, whose ID sorts after those of builds, the
// Environment's, newest first, and the audit entries.
func (b *Builder) commit(ctx context.Context, build *fleet.Build, builds []fleet.Build, p controlstore.Proposal, entries [][]byte) error {
	var prev ulid.ULID
	if len(builds) > 0 {
		var err error
		if prev, err = ulid.Parse(builds[0].ID); err != nil {
			return fmt.Errorf("builder: the ID of build %s: %w", builds[0].ID, err)
		}
	}
	id, err := ulid.After(prev, build.At, nil)
	if err != nil {
		return fmt.Errorf("builder: %w", err)
	}
	build.ID = id.String()
	put, err := fleet.Put(fleet.BucketBuilds, fleet.Key(build.Environment, build.ID), build, controlstore.Cond{Absent: true})
	if err != nil {
		return err
	}
	p.Ops = append(p.Ops, put, controlstore.AppendAudit{Entries: entries})
	if _, err := b.o.Store.Propose(ctx, p); err != nil {
		return fmt.Errorf("builder: record the build of Environment %s: %w", build.Environment, err)
	}
	return nil
}

// sameSource reports whether two builds are of the same source files, read
// at the same place, and inputs.
func sameSource(a, b fleet.Build) bool {
	return a.Source.Change() == b.Source.Change() && a.Source.Name == b.Source.Name && a.Source.Path == b.Source.Path && a.Inputs == b.Inputs
}

// repeats reports whether build is of the same source as last, with the same
// outcome: recording it says nothing new.
func repeats(last, build fleet.Build) bool {
	return last.ID != "" && sameSource(last, build) && maps.Equal(last.Levels, build.Levels) && last.Digest == build.Digest &&
		last.Code == build.Code && last.Retry == build.Retry && bytes.Equal(last.Diagnostics, build.Diagnostics)
}

func logEnvironment(name string) slog.Attr { return slog.String(catalog.KeyEnvironment, name) }

func logDigest(d controlstore.Digest) slog.Attr { return slog.String(catalog.KeyDigest, d.String()) }

func logCode(code string) slog.Attr { return slog.String(catalog.KeyCode, code) }
