// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cli/bundle"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/subst"
	"github.com/ravindu-rev/ruralz/internal/control/builder"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
)

// The binaries a negative fixture's fixture.yaml names in binaries
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites"), and the in-process paths alone, which a fixture reached
// through the stand-ins names instead.
const (
	binaryCLI     = "ruralz"
	binaryControl = "ruralz-control"
	binaryNode    = "ruralzd"
	// inProcessSuffix names a binary's in-process path alone, such as
	// ruralz-in-process: the stand-ins link into the suite, never into a
	// built binary.
	inProcessSuffix = "-in-process"
)

// knownBinaries returns every value binaries may hold.
func knownBinaries() []string {
	return []string{
		binaryCLI, binaryControl, binaryNode,
		binaryCLI + inProcessSuffix, binaryControl + inProcessSuffix, binaryNode + inProcessSuffix,
	}
}

// run is one run of a Bundle: what a binary is asked to do with it.
type run struct {
	// bundle is the Bundle: a directory rooted at ruralz.yaml or a
	// one-file Bundle, an OS path.
	bundle string
	// environments is the environments file, "" for none. With one, env
	// names the Environment to render, or "" renders every Environment in
	// file order, as ruralz bundle validate --environments does without
	// --env. Without one, the Bundle renders without --env over an empty
	// variable set: no overlay, and ${VAR} only with a default.
	environments, env string
	// standIns runs on the stand-in pipelines (standInCodes).
	standIns bool
	// digest is what ruralz renders the Bundle to, "" when it has errors: a
	// client that pushes the Bundle names it (agree).
	digest string
}

// environmentsFile returns the name of r's environments file in the findings
// of ruralz, which runs in the directory that holds the Bundle.
func (r run) environmentsFile() (string, error) {
	name, err := filepath.Rel(filepath.Dir(r.bundle), r.environments)
	return filepath.ToSlash(name), err
}

// outcome is what a runner reports for a run: its diagnostics in the text
// and JSON forms of docs/architecture/02-configuration-model.md
// "Diagnostics and source map", the findings of the steps that follow the
// digest, which only a Node runs, and the Revision digest when the run
// reached one. No diagnostic leaves the text empty.
type outcome struct {
	text, json []byte
	// after are the findings of the steps after the digest, those of a Node
	// or of the online check, one text line each; of the CLI's only the
	// warnings of what the release does not serve compare with them
	// (outcome.unserved). refused reports that Ruralz Control records no
	// Revision because of them, so that its answer names no digest.
	after   []string
	refused bool
	// digest is the full sha256 digest, "" without a Revision.
	digest string
	// list holds the diagnostics of a run through the configuration
	// pipeline facade; nil for a command, whose outcome is only its output.
	list diag.List
	// recorded are diagnostics as Ruralz Control records them, which ends a
	// list past builder.MaxDiagnosticsBytes with what it leaves out, and
	// unplaced ones without positions, in the order of unplaced: those of
	// Kubernetes objects, which have no files.
	recorded, unplaced bool
	// undefined reports that Ruralz Control refused the definitions of the
	// run. It has no Environment to build the Bundle for then, so the findings
	// are those of the environments file alone.
	undefined bool
}

// renders reports whether the run came to digest. One that Ruralz Control
// refused for what follows the digest names none; its edit path does.
func (o outcome) renders(digest string) bool {
	return o.digest == digest || o.refused && o.digest == ""
}

// like returns o, what ruralz reports for r, in the form of other.
func (o outcome) like(r run, other outcome) (outcome, error) {
	if !other.recorded && !other.unplaced && !other.undefined {
		return o, nil
	}
	var ds diag.List
	if err := json.Unmarshal(o.json, &ds); err != nil {
		return o, err
	}
	if other.undefined {
		file, err := r.environmentsFile()
		if err != nil {
			return o, err
		}
		ds = slices.DeleteFunc(ds, func(d diag.Diagnostic) bool { return d.File != file })
	}
	if other.unplaced {
		ds = unchosen(ds)
	}
	if other.recorded {
		record, err := ds.Compact(builder.MaxDiagnosticsBytes)
		if err != nil {
			return o, err
		}
		if ds = nil; record != nil {
			if err := json.Unmarshal(record, &ds); err != nil {
				return o, err
			}
		}
	}
	if other.unplaced {
		ds = unplaced(ds)
	}
	return outcomeOf(ds, o.digest)
}

// runner runs Bundles as one binary does, on one of its paths. The
// in-process runners are cliPath, nodePath and the four of controlPath; the
// integration-tagged cases add the built binaries (binaryRunners).
type runner interface {
	// binary is the binary the runner stands for: ruralz, ruralz-control
	// or ruralzd.
	binary() string
	// inProcess reports a runner of the test process, the only kind the
	// stand-ins reach.
	inProcess() bool
	// validate runs r and reports the outcome; the error is a run that
	// produced no result, such as a source that cannot be read.
	validate(ctx context.Context, r run) (outcome, error)
}

// runs reports whether p runs a fixture naming binaries: it names p's
// binary, or, for an in-process runner, the binary's in-process path.
func runs(p runner, binaries []string) bool {
	return slices.Contains(binaries, p.binary()) || (p.inProcess() && slices.Contains(binaries, p.binary()+inProcessSuffix))
}

// runners returns every runner of this run of the suite: the in-process
// ones, then the built binaries of the integration-tagged cases, unless the
// suite is of another build than theirs.
func (s *suite) runners(t testing.TB) []runner {
	t.Helper()
	out := slices.Concat([]runner{cliPath{s}, nodePath{s}}, s.control.paths(t))
	if s.inProcess {
		return out
	}
	return append(out, binaryRunners(t, s)...)
}

// nameOf names p in a message: its binary, and which of its paths when it
// has several.
func nameOf(p runner) string {
	if n, ok := p.(fmt.Stringer); ok {
		return n.String()
	}
	return p.binary()
}

// runsOf returns the runs of p that together show what r does: r itself, or,
// for a run of every Environment on a path of ruralz-control, one for each
// Environment in file order.
func (s *suite) runsOf(t testing.TB, p runner, r run) []run {
	t.Helper()
	if p.binary() != binaryControl || r.environments == "" || r.env != "" {
		return []run{r}
	}
	in, err := s.caseOf(t.Context(), t, r)
	if err != nil {
		t.Fatal(err)
	}
	var out []run
	for _, name := range in.environments {
		one := r
		one.env = name
		out = append(out, one)
	}
	if len(out) == 0 {
		t.Fatalf("%s defines no Environment", r.environments)
	}
	return out
}

// agree checks that p reports for r what ruralz does, want: the same
// diagnostics in both forms, and the same digest. The warnings of what the
// release does not serve are ruralz's alone, and a Node that comes to the
// digest refuses it for the same uses in the same words. What ruralz reports for
// one Environment alone is asked of it when want holds that of every one. A
// path that has no form for the Bundle says so (unreachable).
func (s *suite) agree(t testing.TB, p runner, r run, want outcome) {
	t.Helper()
	for _, one := range s.runsOf(t, p, r) {
		ref := want
		if one.env != r.env {
			var err error
			if ref, err = (cliPath{s}).validate(t.Context(), one); err != nil {
				t.Fatalf("ruralz: %v", err)
			}
		}
		one.digest = ref.digest
		what := ""
		if one.env != "" {
			what = " for Environment " + one.env
		}
		o, err := p.validate(t.Context(), one)
		if errors.As(err, new(unreachable)) {
			// TestNamespaceReach holds which Bundles these are.
			t.Logf("%s%s: %v", nameOf(p), what, err)
			continue
		}
		var unserved []string
		if err == nil && p.binary() != binaryCLI {
			ref, unserved, err = ref.unserved()
		}
		if err == nil {
			ref, err = ref.like(one, o)
		}
		if err != nil {
			t.Fatalf("%s%s: %v", nameOf(p), what, err)
		}
		if got := refusals(o.after); p.binary() == binaryNode && o.digest != "" && !slices.Equal(got, unserved) {
			t.Errorf("%s refuses the Revision with\n%s\nand ruralz warns of\n%s", nameOf(p), strings.Join(got, "\n"), strings.Join(unserved, "\n"))
		}
		if !bytes.Equal(o.text, ref.text) || !bytes.Equal(o.json, ref.json) {
			t.Errorf("%s reports%s\n%s\nruralz reports\n%s(%s)", nameOf(p), what, o.text, ref.text, firstDiff(string(o.json), string(ref.json)))
		}
		if !o.renders(ref.digest) {
			t.Errorf("%s renders%s to digest %q, ruralz to %q", nameOf(p), what, o.digest, ref.digest)
		} else if o.refused {
			t.Logf("%s%s refuses the Bundle after its digest: %s", nameOf(p), what, strings.Join(o.after, ", "))
		}
	}
}

// agreeAll checks that every runner reports for r what ruralz does, and
// returns that.
func (s *suite) agreeAll(t testing.TB, r run) outcome {
	t.Helper()
	want, err := cliPath{s}.validate(t.Context(), r)
	if err != nil {
		t.Fatalf("ruralz: %v", err)
	}
	s.agreeWith(t, r, want)
	return want
}

// agreeWith checks that every runner reports want for r. A file-mode Node
// reads no environments file, so it joins only a run without one.
func (s *suite) agreeWith(t testing.TB, r run, want outcome) {
	t.Helper()
	for _, p := range s.runners(t) {
		if p.binary() != binaryNode || r.environments == "" {
			s.agree(t, p, r, want)
		}
	}
}

// agreePinned is agreeAll, and returns what the corpus pins of what ruralz
// reports.
func (s *suite) agreePinned(t testing.TB, r run) outcome {
	t.Helper()
	return s.pinned(t, s.reads(r), r, s.agreeAll(t, r))
}

// loaderSource returns the loader source of an OS path.
func loaderSource(p string) loader.Source { return loader.Source{Path: p} }

// environmentsSource returns the loader source of an environments file,
// opened by its base name in its directory, so its findings name the file
// as a CLI run from that directory does (--environments
// environments.yaml), on every machine.
func environmentsSource(p string) loader.Source {
	return loader.Source{FS: os.DirFS(filepath.Dir(p)), Path: filepath.Base(p)}
}

// outcomeOf writes ds in both forms.
func outcomeOf(ds diag.List, digest string) (outcome, error) {
	var text, js bytes.Buffer
	if err := diag.WriteText(&text, ds); err != nil {
		return outcome{}, err
	}
	if err := diag.WriteJSON(&js, ds); err != nil {
		return outcome{}, err
	}
	return outcome{text: text.Bytes(), json: js.Bytes(), digest: digest, list: ds}, nil
}

// texts returns the text form of ds.
func texts(ds diag.List) string {
	var b strings.Builder
	_ = diag.WriteText(&b, ds)
	return b.String()
}

// facadeOutcome runs r through the configuration pipeline facade p as the
// CLI's commands do: with an environments file and no Environment every
// Environment once, the findings every Environment shares first and naming
// none, then each Environment's in file order, naming it; else one render.
func facadeOutcome(ctx context.Context, p *pipeline.Pipeline, r run) (outcome, error) {
	if r.environments != "" && r.env == "" {
		res, err := p.RunEach(ctx, pipeline.EachRequest{Source: loaderSource(r.bundle), Environments: environmentsSource(r.environments)})
		if err != nil {
			return outcome{}, err
		}
		ds := slices.Clone(res.Shared)
		for _, run := range res.Runs {
			ds = append(ds, run.Diagnostics...)
		}
		return outcomeOf(ds, "")
	}
	res, err := p.Run(ctx, requestOf(r))
	if err != nil {
		return outcome{}, err
	}
	digest := ""
	if res.Validated != nil {
		digest = res.Validated.Revision.Digest.String()
	}
	return outcomeOf(res.Diagnostics, digest)
}

// requestOf returns the pipeline request of a run of one render.
func requestOf(r run) pipeline.Request {
	req := pipeline.Request{Source: loaderSource(r.bundle)}
	if r.environments != "" {
		req.Environments, req.Environment = environmentsSource(r.environments), r.env
	} else {
		req.Variables = subst.Map{}
	}
	return req
}

// cliEpoch is the fixed time of the CLI's clock in process.
func cliEpoch() time.Time { return time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC) }

// cliPath is the CLI's path in process (docs/engineering/03-testing-and-
// quality-strategy.md "Conformance suites"): ruralz bundle validate of
// internal/cli/bundle, in text and with --output json, and for a single
// render without an error ruralz bundle build --offline --output json for
// the digest, dispatched by internal/cli/command as the ruralz root
// dispatches them, over an empty process environment, so a render without
// --env substitutes only defaults. A run with an environments file runs in
// the directory that holds the Bundle and names both relative to it, as
// the documents' examples run the CLI (--environments
// control/environments.yaml ./shop-bundle); the corpus's environments
// files sit beside their Bundles, so their findings name
// environments.yaml. The commands share one compiled pipeline
// (suite.commands), which ruralz compiles for its one command. A run on the
// stand-ins goes through the facade with the CLI's options (facadeOutcome),
// the one path that links them.
type cliPath struct{ s *suite }

func (cliPath) binary() string  { return binaryCLI }
func (cliPath) inProcess() bool { return true }

func (c cliPath) validate(ctx context.Context, r run) (outcome, error) {
	if r.standIns {
		return facadeOutcome(ctx, c.s.standIn, r)
	}
	if r.environments == "" {
		return c.commands(ctx, r.bundle, nil, true)
	}
	envs, err := r.environmentsFile()
	if err != nil {
		return outcome{}, err
	}
	flags := []string{"--environments", envs}
	if r.env != "" {
		flags = append(flags, "--env", r.env)
	}
	var o outcome
	err = inDir(filepath.Dir(r.bundle), func() error {
		var err error
		o, err = c.commands(ctx, "."+string(filepath.Separator)+filepath.Base(r.bundle), flags, r.env != "")
		return err
	})
	return o, err
}

// commands runs ruralz bundle validate on the Bundle at arg with flags, in
// text and in JSON, and, when digest is set and validate finds no error,
// ruralz bundle build --offline for the Revision digest.
func (c cliPath) commands(ctx context.Context, arg string, flags []string, digest bool) (outcome, error) {
	validate := append([]string{"bundle", "validate"}, flags...)
	text, code, err := c.execute(ctx, append(slices.Clone(validate), arg))
	if err != nil {
		return outcome{}, err
	}
	js, codeJSON, err := c.execute(ctx, append(append(slices.Clone(validate), "--output", "json"), arg))
	if err != nil {
		return outcome{}, err
	}
	if code != codeJSON {
		return outcome{}, fmt.Errorf("ruralz bundle validate exits %d, and %d with --output json", code, codeJSON)
	}
	o := outcome{text: text, json: js}
	if !digest || code != command.ExitOK {
		return o, nil
	}
	out, _, err := c.execute(ctx, append(append([]string{"bundle", "build", "--offline", "--output", "json"}, flags...), arg))
	if err != nil {
		return outcome{}, err
	}
	var built struct {
		Digest string `json:"digest"`
	}
	if err := json.Unmarshal(out, &built); err != nil {
		return outcome{}, fmt.Errorf("ruralz bundle build prints %q: %w", out, err)
	}
	if built.Digest == "" {
		return outcome{}, fmt.Errorf("ruralz bundle build prints %q: no digest", out)
	}
	o.digest = built.Digest
	return o, nil
}

// execute runs the ruralz command args over the suite's compiled pipeline
// (execute).
func (c cliPath) execute(ctx context.Context, args []string) ([]byte, int, error) {
	return execute(ctx, c.s.commands, args)
}

// execute runs the ruralz command args in process over the pipeline p and
// returns its standard output and exit code, 0 or 1, the codes of a result;
// any other code is an error that carries its standard error.
func execute(ctx context.Context, p *pipeline.Pipeline, args []string) ([]byte, int, error) {
	clk := clocktest.New(cliEpoch())
	var stdout, stderr bytes.Buffer
	sio := command.NewIO(&stdout, &stderr, nil, clk.Now, "")
	code := command.Execute(ctx, sio, binaryCLI, bundle.Specs(bundle.Options{Clock: clk, Pipeline: p}), args)
	if code != command.ExitOK && code != command.ExitNegative {
		return nil, code, fmt.Errorf("ruralz %s: exit %d: %s", strings.Join(args, " "), code, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), code, nil
}

// inDir runs f in the working directory dir and then restores the one
// before. The suite's tests never run in parallel, so no other test sees
// the change.
func inDir(dir string, f func() error) (err error) {
	old, err := os.Getwd()
	if err != nil {
		return err
	}
	if err := os.Chdir(dir); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Chdir(old)) }()
	return f()
}

// errNodeEnvironments refuses a run with an environments file on the
// Node's path: a file-mode Node reads none and selects no overlay.
var errNodeEnvironments = errors.New("a file-mode Node reads no environments file")

// nodePath is ruralzd's path in process: what a file-mode Node runs on a
// Bundle source (docs/architecture/02-configuration-model.md "Rendered
// Bundle"): stages A to M through the facade with the Node's worker
// default, no overlay and ${VAR} from its process environment, here empty,
// then the snapshot compiler's serve check (compile.Serve) on a Revision.
type nodePath struct{ s *suite }

func (nodePath) binary() string  { return binaryNode }
func (nodePath) inProcess() bool { return true }

func (n nodePath) validate(ctx context.Context, r run) (outcome, error) {
	if r.environments != "" {
		return outcome{}, errNodeEnvironments
	}
	p := n.s.node
	if r.standIns {
		p = n.s.standInNode
	}
	res, err := p.Run(ctx, requestOf(r))
	if err != nil {
		return outcome{}, err
	}
	digest := ""
	var after diag.List
	if res.Validated != nil {
		digest = res.Validated.Revision.Digest.String()
		if after, err = compile.Serve(p, res.Validated, res.Files); err != nil {
			return outcome{}, err
		}
	}
	out, err := outcomeOf(res.Diagnostics, digest)
	for _, d := range after {
		out.after = append(out.after, string(d.AppendText(nil)))
	}
	return out, err
}
