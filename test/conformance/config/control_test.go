// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	controlconfig "github.com/ravindu-rev/ruralz/internal/control/config"
	"github.com/ravindu-rev/ruralz/internal/control/definition"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/gitops"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/pluginhost/pluginhosttest"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/testkit/gitserver"
)

// The paths of ruralz-control in process (docs/engineering/03-testing-and-
// quality-strategy.md "Conformance suites"): the Revision builder of
// internal/control/builder, which wires the configuration pipeline as the
// shipped binary does, building what a commit, a push and the objects of a
// Kubernetes namespace give it (controlPath). A path builds for one
// Environment at a time and reports what Ruralz Control records or answers
// for it, which is what ruralz bundle validate --env reports.

const (
	// controlEnvironment is the Environment Ruralz Control builds for in a
	// run without an environments file. It sets no variable, and no Bundle
	// of the suite has an overlay of its name, so it renders what ruralz
	// renders without --env.
	controlEnvironment = "conformance"
	// controlDefinitions is the file of control/ that defines the
	// Environments of a run.
	controlDefinitions = controlDir + "/" + environmentsName
	// controlLimit bounds in real time how long a run waits for what Ruralz
	// Control records: only one that hangs gets there.
	controlLimit = 2 * time.Minute
)

// errOneEnvironment refuses a run of every Environment on a path of
// ruralz-control: runsOf makes a run of each.
var errOneEnvironment = errors.New("ruralz-control builds a Bundle for one Environment at a time")

// environmentText returns the document that defines an Environment without
// an overlay and variables, in the newest apiVersion that p serves, so that it
// adds no finding to a run.
func environmentText(p *pipeline.Pipeline, name string) string {
	return "apiVersion: " + p.Converters().Newest() + "\nkind: Environment\nmetadata:\n  name: " + name + "\nspec: {}\n"
}

// controlCase is what a run gives Ruralz Control: the files of the Bundle,
// and control/, which defines the Environments to build it for.
type controlCase struct {
	bundle       map[string][]byte
	definitions  []byte
	environments []string
	standIns     bool
	// file is what ruralz calls the environments file in its findings
	// (run.environmentsFile).
	file string
}

// caseOf reads what a run gives Ruralz Control. A one-file Bundle is the
// ruralz.yaml of its directory, beside the files that it pins and a
// .ruralzignore that names them, as ruralz bundle push sends it.
func (s *suite) caseOf(ctx context.Context, t testing.TB, r run) (controlCase, error) {
	t.Helper()
	p := s.reads(r).p
	c := controlCase{
		definitions: []byte(environmentText(p, controlEnvironment)), environments: []string{controlEnvironment},
		standIns: r.standIns, file: environmentsName,
	}
	info, err := os.Stat(r.bundle)
	if err != nil {
		return c, err
	}
	if info.IsDir() {
		c.bundle = readTree(t, r.bundle)
	} else {
		data, err := os.ReadFile(r.bundle)
		if err != nil {
			return c, err
		}
		c.bundle = map[string][]byte{bundleRoot: data}
		pins, err := s.pinnedBy(ctx, r.bundle)
		if err != nil {
			return c, err
		}
		for _, name := range pins {
			if c.bundle[name], err = os.ReadFile(filepath.Join(filepath.Dir(r.bundle), filepath.FromSlash(name))); err != nil {
				return c, err
			}
			c.bundle[loader.IgnoreFile] = append(c.bundle[loader.IgnoreFile], "/"+name+"\n"...)
		}
	}
	if r.environments == "" {
		return c, nil
	}
	if c.file, err = r.environmentsFile(); err != nil {
		return c, err
	}
	if c.definitions, err = os.ReadFile(r.environments); err != nil {
		return c, err
	}
	envs, err := p.ReadEnvironments(ctx, environmentsSource(r.environments))
	if err != nil {
		return c, err
	}
	c.environments = envs.FileOrder()
	return c, nil
}

// sum tells the cases of a path apart.
func (c controlCase) sum() [sha256.Size]byte {
	h := sha256.New()
	put := func(name string, data []byte) {
		_, _ = fmt.Fprintf(h, "%d %s %d ", len(name), name, len(data))
		_, _ = h.Write(data)
	}
	put(fmt.Sprint(c.standIns, c.environments, c.file), c.definitions)
	for _, name := range sortedKeys(c.bundle) {
		put(name, c.bundle[name])
	}
	return [sha256.Size]byte(h.Sum(nil))
}

// control is what the paths of ruralz-control share: the Revision builder,
// whose pipeline takes a while to compile, one that links the stand-ins, and
// the Control Store of the run under way.
type control struct {
	s     *suite
	store runStore
	// release is the builder of this release, preview that of a build which
	// serves the milestone in progress and with it two apiVersions, and
	// standIn that of the stand-ins.
	release, preview, standIn *builder.Builder
	// views check the Environments a namespace holds, compiled once.
	views *schemaview.Set

	// joined are the paths of the test under way, t.
	t      testing.TB
	joined []runner
}

// newControl returns the builders of the suite.
func newControl(s *suite, si *standIns) (*control, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	c := &control{s: s, views: si.served}
	o := builder.Options{
		Store: &c.store, Clock: clocktest.New(cliEpoch()), PluginArtifacts: allowAll(),
		Signer: func() (signed.Signer, error) { return signed.KeySigner{Key: key}, nil },
	}
	if c.release, err = builder.New(o); err != nil {
		return nil, err
	}
	serving := milestone.Preview()
	o.Serving = &serving
	if c.preview, err = builder.New(o); err != nil {
		return nil, err
	}
	o.Serving, o.Schemas, o.Views, o.Converters = nil, si.schemas, si.views, si.conv
	c.standIn, err = builder.New(o)
	return c, err
}

// open starts a run with an empty Control Store and returns it with the
// builder of the case, so that nothing an earlier run recorded decides what
// this one records. No release's version serves the apiVersion of the
// stand-ins, so their store has none, as one that a development build began:
// it serves what the builder does.
func (c *control) open(in controlCase, clk *clocktest.Fake) (*controlstoretest.Store, *builder.Builder) {
	store, b := controlstoretest.New(clk), c.release
	if in.standIns {
		store, b = controlstoretest.NewAt(clk, controlstore.Version{}), c.standIn
	}
	c.store.Store(store)
	return store, b
}

// openPreview starts a run as open does, with the builder that serves the
// milestone in progress. No release's version serves all that it does either.
func (c *control) openPreview(clk *clocktest.Fake) (*controlstoretest.Store, *builder.Builder) {
	store := controlstoretest.NewAt(clk, controlstore.Version{})
	c.store.Store(store)
	return store, c.preview
}

// runStore is the Control Store of the run under way.
type runStore struct {
	atomic.Pointer[controlstoretest.Store]
}

func (s *runStore) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	return s.Load().Propose(ctx, p)
}

func (s *runStore) View(fn func(controlstore.View)) error { return s.Load().View(fn) }

func (s *runStore) Content(ctx context.Context, d controlstore.Digest) (controlstore.Object, error) {
	return s.Load().Content(ctx, d)
}

func (s *runStore) PruneRevisions(ctx context.Context, keep func(string, controlstore.Digest) bool) (int, error) {
	return s.Load().PruneRevisions(ctx, keep)
}

// images are the modules that the Plugin images hold, for which the online
// check passes, which ruralz bundle validate leaves out without --online: a
// filter of the proxy-wasm ABI in a repository whose name starts with
// proxy-wasm-, and a guest of Plugin ABI v1 in every other one.
type images struct{ guest, filter []byte }

// Fetch implements hub.PluginArtifacts.
func (i images) Fetch(_ context.Context, image string) ([]byte, error) {
	if strings.Contains(image, "/proxy-wasm-") {
		return i.filter, nil
	}
	return i.guest, nil
}

// allowAll returns Plugins that let every request pass and ask for no
// Capability, so any Bundle may name them.
func allowAll() images {
	g := pluginhosttest.NewGuest()
	g.Phase("rz_on_request_headers", nil, pluginhosttest.I32Const(0))
	f := pluginhosttest.NewFilter("0.2.1")
	f.All()
	return images{guest: g.Encode(), filter: f.Encode()}
}

// controlPath is a path of ruralz-control in process.
type controlPath struct {
	s *suite
	t testing.TB
	// from names what the path builds from.
	from string
	// build builds the case of a run and returns what Ruralz Control says
	// for each Environment it built for: every one of the case, or that of
	// the run alone when single is set.
	build  func(ctx context.Context, in controlCase, r run) (map[string]outcome, error)
	single bool
	// holds returns why the path has no form for a run, an unreachable; nil
	// for a path that takes every Bundle.
	holds func(ctx context.Context, in controlCase, r run) error

	// built are the outcomes of the case last built, by its sum, for the
	// runs of its other Environments.
	sum   [sha256.Size]byte
	built map[string]outcome
}

func (*controlPath) binary() string   { return binaryControl }
func (*controlPath) inProcess() bool  { return true }
func (p *controlPath) String() string { return binaryControl + " from " + p.from }

func (p *controlPath) validate(ctx context.Context, r run) (outcome, error) {
	if r.environments != "" && r.env == "" {
		return outcome{}, errOneEnvironment
	}
	in, err := p.s.caseOf(ctx, p.t, r)
	if err != nil {
		return outcome{}, err
	}
	if r.environments == "" {
		r.env = controlEnvironment
	}
	if p.holds != nil {
		if err := p.holds(ctx, in, r); err != nil {
			return outcome{}, err
		}
	}
	if sum := in.sum(); p.single || p.built == nil || sum != p.sum {
		ctx, cancel := context.WithTimeout(ctx, controlLimit)
		defer cancel()
		if p.built, err = p.build(ctx, in, r); err != nil {
			p.built = nil
			return outcome{}, err
		}
		p.sum = sum
	}
	o, ok := p.built[r.env]
	if !ok {
		return outcome{}, fmt.Errorf("ruralz-control says nothing of Environment %s", r.env)
	}
	return o, nil
}

// paths returns the in-process paths of ruralz-control for the runs of t,
// the same ones however often it asks: the suite's tests never run in
// parallel.
func (c *control) paths(t testing.TB) []runner {
	if c.t != t {
		c.t, c.joined = t, []runner{
			&controlPath{s: c.s, t: t, from: "a commit", build: c.fromCommit(t, nil)},
			&controlPath{s: c.s, t: t, from: "a push", build: c.fromPush, single: true},
			&controlPath{s: c.s, t: t, from: "the objects of a namespace", build: c.fromNamespace(t, storedVersion), holds: c.s.inNamespace},
			&controlPath{s: c.s, t: t, from: "the objects of a namespace in " + earlierVersion, build: c.fromNamespace(t, earlierVersion), holds: c.s.inNamespace},
		}
	}
	return c.joined
}

// fromCommit builds cases as the Git source does
// (docs/architecture/04-control-plane-and-gitops.md "GitOps model"): each is
// the first commit of a repository of its own, whose control/ the source
// applies and whose bundle/ it builds for every Environment. Requests to the
// Git server go to intercept first, unless it is nil
// (gitserver.Server.Intercept).
func (c *control) fromCommit(t testing.TB, intercept func(http.ResponseWriter, *http.Request) bool) func(context.Context, controlCase, run) (map[string]outcome, error) {
	var server *gitserver.Server
	n := 0
	return func(ctx context.Context, in controlCase, _ run) (map[string]outcome, error) {
		if server == nil {
			server = gitserver.Start(t, gitserver.Options{}) //nolint:contextcheck // the server serves the later cases too.
			server.Intercept(intercept)
		}
		n++
		repo := "case-" + strconv.Itoa(n)
		files := map[string][]byte{controlDefinitions: in.definitions}
		for name, data := range in.bundle {
			files["bundle/"+name] = data
		}
		commit := server.Create(repo).Commit(t, "main", gitserver.Commit{Files: files, Message: "Add the case"})
		clk := clocktest.New(cliEpoch())
		store, b := c.open(in, clk)
		cfg := &controlconfig.Config{Git: controlconfig.Git{Repository: controlconfig.Repository{URL: server.URL(repo), Branch: "main", CAFile: server.CAFile(t)}}}
		source, err := gitops.New(gitops.Options{
			Dir: t.TempDir(), Store: store, Builder: b, Clock: clk, Actor: audit.Actor{Kind: audit.ActorReplica, Name: "conformance"},
			Definitions: definition.New(definition.Options{Store: store, Clock: clk, Active: func(k fleet.SourceKind) bool { return k == fleet.SourceGit }}),
			Config:      func() *controlconfig.Config { return cfg },
			SigningKeys: func() ([]access.SigningKey, error) { return nil, nil },
		})
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			source.Run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		var out map[string]outcome
		err = awaitRecords(ctx, store, clk, func(v controlstore.View) (ok bool, err error) {
			out, ok, err = recorded(v, fleet.SourceGit, commit, in)
			return ok, err
		})
		return out, err
	}
}

// awaitRecords waits until done holds of the committed state, while a
// second of clk passes with every millisecond, so what a source waits for,
// such as the next try after a fetch that failed, takes no real time. No
// source limits a call of its own on clk.
func awaitRecords(ctx context.Context, store *controlstoretest.Store, clk *clocktest.Fake, done func(controlstore.View) (bool, error)) error {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		changed := store.Changed()
		var ok bool
		var err error
		if viewErr := store.View(func(v controlstore.View) { ok, err = done(v) }); viewErr != nil || err != nil || ok {
			return errors.Join(viewErr, err)
		}
		select {
		case <-changed:
		case <-ticker.C:
			clk.Advance(time.Second)
		case <-ctx.Done():
			return fmt.Errorf("ruralz-control records no outcome: %w", context.Cause(ctx))
		}
	}
}

// TestCommitIsFetchedAgain: a run whose first fetches fail, as on a machine
// that has no socket left for a moment, ends as every other one, since the
// time that the Git source waits before the next one passes.
func TestCommitIsFetchedAgain(t *testing.T) {
	s := mustSuite(t)
	var asked atomic.Int32
	p := &controlPath{s: s, t: t, from: "a commit", build: s.control.fromCommit(t, func(w http.ResponseWriter, _ *http.Request) bool {
		if asked.Add(1) > 3 {
			return false
		}
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return true
	})}
	r := run{bundle: filepath.Join(examplesWith(t, s), shopRestBundle)}
	got, err := p.validate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	want, err := cliPath{s}.validate(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if got.digest != want.digest || got.digest == "" || asked.Load() < 4 {
		t.Errorf("digest %q after %d requests, want %q after 4 or more", got.digest, asked.Load(), want.digest)
	}
}

// recorded returns the outcome per Environment of the change ref of a kind
// of source, any change for an empty one, as the Control Store records it for
// the case in: the findings of the definitions with those of the build for the
// Environment, or those of the definitions alone where they are refused. It is
// false while something is missing.
func recorded(v controlstore.View, kind fleet.SourceKind, ref string, in controlCase) (map[string]outcome, bool, error) {
	of := func(src fleet.Source) bool { return src.Kind == kind && (ref == "" || src.Ref == ref) }
	defs, _, err := fleet.DefinitionsOf(v, kind)
	if err != nil || !of(defs.Source) {
		return nil, false, err
	}
	out := map[string]outcome{}
	for _, name := range in.environments {
		var o outcome
		if defs.Code != "" {
			o, err = undefined(in.file, defs.Diagnostics)
		} else {
			builds, buildErr := fleet.Builds(v, name)
			if buildErr != nil || len(builds) == 0 || !of(builds[0].Source) {
				return nil, false, buildErr
			}
			digest := ""
			if builds[0].Succeeded() {
				digest = builds[0].Digest.String()
			}
			o, err = controlOutcome(in.file, defs.Diagnostics, builds[0].Diagnostics, digest)
		}
		if err != nil {
			return nil, false, err
		}
		o.recorded = true
		out[name] = o
	}
	return out, true, nil
}

// finding is a diagnostic as Ruralz Control writes it.
type finding struct {
	d   diag.Diagnostic
	raw json.RawMessage
}

// findingsOf returns the diagnostics of a JSON array, none for an empty text.
func findingsOf(array json.RawMessage) ([]finding, error) {
	var raws []json.RawMessage
	if len(array) > 0 {
		if err := json.Unmarshal(array, &raws); err != nil {
			return nil, fmt.Errorf("ruralz-control writes the diagnostics %s: %w", array, err)
		}
	}
	out := make([]finding, len(raws))
	for i, raw := range raws {
		if err := json.Unmarshal(raw, &out[i].d); err != nil {
			return nil, fmt.Errorf("ruralz-control writes the diagnostic %s: %w", raw, err)
		}
		out[i].raw = raw
	}
	return out, nil
}

// arrayOf returns the JSON array of findings, whose bytes stay as they are.
func arrayOf(findings []finding) json.RawMessage {
	parts := make([][]byte, len(findings))
	for i, f := range findings {
		parts[i] = f.raw
	}
	return slices.Concat([]byte("["), bytes.Join(parts, []byte(",")), []byte("]"))
}

// withDefinitions returns the findings of a build with those of the
// definitions of its Environment. Ruralz Control says the second once, of the
// definitions, and ruralz with those of each run that reads the environments
// file, in one order (diag.Compare).
func withDefinitions(definitions, build []finding) []finding {
	out := make([]finding, 0, len(definitions)+len(build))
	for _, b := range build {
		// What a record leaves out is its last finding, and in no file.
		for len(definitions) > 0 && (b.d.File == "" || diag.Compare(definitions[0].d, b.d) < 0) {
			out, definitions = append(out, definitions[0]), definitions[1:]
		}
		out = append(out, b)
	}
	return append(out, definitions...)
}

// controlOutcome returns what Ruralz Control records or answers for an
// Environment as an outcome: the findings of its definitions and those of the
// Bundle, each a JSON array on one line, whose indent makes it what ruralz
// prints. A finding about an Environment names the file under control/ that
// defines it, and file is what ruralz calls it.
func controlOutcome(file string, definitions, build json.RawMessage, digest string) (outcome, error) {
	member := func(name string) []byte { return []byte(`"file":"` + name + `"`) }
	var lists [2][]finding
	for i, array := range []json.RawMessage{definitions, build} {
		var err error
		if lists[i], err = findingsOf(bytes.ReplaceAll(array, member(controlDefinitions), member(file))); err != nil {
			return outcome{}, err
		}
	}
	all := withDefinitions(lists[0], lists[1])
	var js bytes.Buffer
	if err := json.Indent(&js, arrayOf(all), "", "  "); err != nil {
		return outcome{}, err
	}
	js.WriteByte('\n')
	var ds diag.List
	for _, f := range all {
		ds = append(ds, f.d)
	}
	return outcome{text: []byte(texts(ds)), json: js.Bytes(), digest: digest, list: ds}, nil
}

// undefined returns the outcome for the Environments of definitions that
// Ruralz Control refuses.
func undefined(file string, definitions json.RawMessage) (outcome, error) {
	o, err := controlOutcome(file, definitions, nil, "")
	o.undefined = true
	return o, err
}

// fromPush builds a case as POST /api/v1/revisions does for a client that
// sends the Bundle for the Environment of the run with the digest it has
// rendered it to: beside a Git source whose control/ defines the
// Environment.
func (c *control) fromPush(ctx context.Context, in controlCase, r run) (map[string]outcome, error) {
	clk := clocktest.New(cliEpoch())
	store, b := c.open(in, clk)
	stand, err := defineFrom(ctx, b, store, clk, map[string][]byte{controlDefinitions: in.definitions})
	if err != nil {
		return nil, err
	}
	var o outcome
	if stand.Code != "" {
		o, err = undefined(in.file, stand.Diagnostics)
		return map[string]outcome{r.env: o}, err
	}
	var env fleet.Environment
	var ok bool
	if viewErr := store.View(func(v controlstore.View) {
		env, _, ok, err = fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, r.env)
	}); viewErr != nil || err != nil || !ok {
		return nil, fmt.Errorf("Environment %s is defined: %t, %w", r.env, ok, errors.Join(viewErr, err))
	}
	files, err := received(in.bundle)
	if err != nil {
		return nil, err
	}
	encoded, err := files.Encode()
	if err != nil {
		return nil, err
	}
	var want controlstore.Digest
	if r.digest != "" {
		if err := want.UnmarshalText([]byte(r.digest)); err != nil {
			return nil, err
		}
	}
	by := builder.By{Actor: access.Principal{Kind: access.KindSession, User: "ana"}.Actor(), Role: access.RoleEditor}
	built, err := b.Push(ctx, env, builder.Change{
		Files: files, Ungated: true, By: by,
		Source: fleet.Source{
			Kind: fleet.SourcePush, Name: by.Actor.Kind + " " + by.Actor.Name, Ref: controlstore.Sum(encoded).String(), Time: clk.Now(),
			Authors: []fleet.Author{{User: "ana", Verified: true}},
		},
	}, want)
	var findings json.RawMessage
	var refused interface{ Diagnostics() json.RawMessage }
	digest := ""
	switch {
	case err == nil:
		findings, digest = built.Diagnostics, built.Digest.String()
	case errors.As(err, &refused):
		findings = refused.Diagnostics()
	default:
		return nil, err
	}
	o, err = controlOutcome(in.file, stand.Diagnostics, findings, digest)
	return map[string]outcome{r.env: o}, err
}

// defineFrom applies the files of a control/ directory as the Git source
// does from a commit, and returns how they stand.
func defineFrom(ctx context.Context, b *builder.Builder, store *controlstoretest.Store, clk clock.Clock, files map[string][]byte) (fleet.Definitions, error) {
	root, err := received(files)
	if err != nil {
		return fleet.Definitions{}, err
	}
	defs, err := b.Definitions(ctx, loader.Source{FS: root, Path: controlDir})
	if err != nil {
		return fleet.Definitions{}, err
	}
	change := definition.Change{
		Findings: defs.Diagnostics(), Actor: audit.Actor{Kind: audit.ActorGit, Name: "conformance"},
		Source: fleet.Source{Kind: fleet.SourceGit, Ref: strings.Repeat("0", 40), Time: clk.Now()},
	}
	if !change.Findings.HasErrors() {
		if change.Set, err = definition.SetOf(defs.All()); err != nil {
			return fleet.Definitions{}, err
		}
	}
	return definition.New(definition.Options{Store: store, Clock: clk}).Apply(ctx, change)
}

// received returns files as Ruralz Control reads them from a request, whose
// JSON carries each as text, or in base64.
func received(files map[string][]byte) (*sourcetree.Tree, error) {
	var sent []sourcetree.File
	for _, name := range sortedKeys(files) {
		sent = append(sent, sourcetree.File{Path: name, Data: files[name]})
	}
	body, err := json.Marshal(sent)
	if err != nil {
		return nil, err
	}
	var got []sourcetree.File
	if err := json.Unmarshal(body, &got); err != nil {
		return nil, err
	}
	return sourcetree.New(got)
}
