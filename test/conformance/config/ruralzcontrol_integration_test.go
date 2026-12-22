// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package config

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/control/sourcetree"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The paths of the built ruralz-control (docs/engineering/03-testing-and-
// quality-strategy.md "Conformance suites"): one deployment serves every run
// (deployment), which takes the Environments of a run from its Git
// repository, the one place outside Kubernetes that defines any, and the
// Bundle from a client, over the REST API. A client sends one as an edit,
// which is answered with every finding and the digest of every Bundle and
// leaves nothing behind, or as a push, which goes on to the online check, the
// signature and the record.
//
// The Environments of an environments file get names of their own (mark), so
// no run meets what another one left. What ruralz-control says of them reads
// as if they had the names of the file.

// codeArtifact is RZ-CFG-028, the finding of the online check about a Plugin
// whose artifact it cannot have.
const codeArtifact = "RZ-CFG-028"

// unrendered is the digest a client names that sends a Bundle ruralz finds
// errors in: a push names one, whatever the Bundle renders to.
const unrendered = "sha256:ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"

// builtControlPath is a path of the built ruralz-control.
type builtControlPath struct {
	s *suite
	t testing.TB
	// from names what the path builds from.
	from string
	// send has the deployment check a Bundle for an Environment and returns
	// its answer.
	send func(ctx context.Context, d *deployment, b sentBundle) (answer, error)
}

func (*builtControlPath) binary() string   { return binaryControl }
func (*builtControlPath) inProcess() bool  { return false }
func (p *builtControlPath) String() string { return "the built " + binaryControl + " from " + p.from }

// builtControlPaths returns the paths of the built ruralz-control.
func builtControlPaths(t testing.TB, s *suite) []runner {
	t.Helper()
	return []runner{
		&builtControlPath{s: s, t: t, from: "an edit", send: sendEdit},
		&builtControlPath{s: s, t: t, from: "a push", send: sendPush},
	}
}

// sentBundle is a Bundle as a client sends it.
type sentBundle struct {
	environment string
	// digest is what ruralz renders it to, "" when it finds an error.
	digest string
	files  []sourcetree.File
}

// answer is what ruralz-control answers about a Bundle.
type answer struct {
	Digest      string          `json:"digest"`
	Diagnostics json.RawMessage `json:"diagnostics"`
}

// sendEdit sends the Bundle as an edit that replaces the one at the tip of
// the tracked branch, POST /api/v1/changes/validate.
func sendEdit(ctx context.Context, d *deployment, b sentBundle) (answer, error) {
	files := make([]any, len(b.files))
	for i, f := range b.files {
		files[i] = f
	}
	if !slices.ContainsFunc(b.files, func(f sourcetree.File) bool { return f.Path == bundleRoot }) {
		// It is all the Bundle at the tip holds.
		files = append(files, map[string]any{"path": bundleRoot, "delete": true})
	}
	var a answer
	err := d.request(ctx, http.MethodPost, "/api/v1/changes/validate", map[string]any{"environment": b.environment, "files": files}, &a)
	return a, err
}

// sendPush sends the Bundle as ruralz bundle push does, POST
// /api/v1/revisions. A refusal answers with the findings.
func sendPush(ctx context.Context, d *deployment, b sentBundle) (answer, error) {
	var a answer
	err := d.request(ctx, http.MethodPost, "/api/v1/revisions", map[string]any{
		"environment": b.environment, "digest": cmp.Or(b.digest, unrendered), "files": b.files,
	}, &a)
	var refused *problem
	if errors.As(err, &refused) && refused.Diagnostics != nil {
		return answer{Diagnostics: refused.Diagnostics}, nil
	}
	return a, err
}

func (p *builtControlPath) validate(ctx context.Context, r run) (outcome, error) {
	switch {
	case r.standIns:
		return outcome{}, errBuiltStandIns
	case r.environments != "" && r.env == "":
		return outcome{}, errOneEnvironment
	}
	in, err := p.s.caseOf(ctx, p.t, r)
	if err != nil {
		return outcome{}, err
	}
	d, err := builtControl.get(p.t, p.s) //nolint:contextcheck // the deployment outlives the case that starts it.
	if err != nil {
		return outcome{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, controlLimit)
	defer cancel()
	def, err := d.define(ctx, p.t, in.definitions)
	if err != nil {
		return outcome{}, d.explain(err)
	}
	if def.findings != nil {
		// No Environment is there to send the Bundle for.
		return controlOutcome(def.unmarked(def.findings), "")
	}
	a, err := p.send(ctx, d, sentBundle{environment: cmp.Or(r.env, controlEnvironment) + def.mark, digest: r.digest, files: def.files(in.bundle)})
	if err != nil {
		return outcome{}, d.explain(err)
	}
	return a.outcome(def, r.digest != "")
}

// outcome returns the answer as an outcome. rendered says that ruralz renders
// the Bundle to a digest: a push then runs the online check too, which finds
// no artifact for the Plugin of a Bundle of the suite, since its digest pins
// one that no registry has. That finding stands apart (outcome.after), and
// the Bundle is refused for it.
func (a answer) outcome(def *definitionFile, rendered bool) (outcome, error) {
	findings := json.RawMessage(def.unmarked(a.Diagnostics))
	var after []string
	if rendered && a.Digest == "" {
		var all []json.RawMessage
		if err := json.Unmarshal(findings, &all); err != nil {
			return outcome{}, fmt.Errorf("ruralz-control refuses the Bundle with the diagnostics %q: %w", findings, err)
		}
		var kept [][]byte
		for _, raw := range all {
			var d diag.Diagnostic
			if err := json.Unmarshal(raw, &d); err != nil {
				return outcome{}, fmt.Errorf("ruralz-control answers with the diagnostic %s: %w", raw, err)
			}
			if d.Code == codeArtifact && d.Resource != nil && d.Resource.Kind == string(v1alpha1.KindPlugin) {
				after = append(after, string(d.AppendText(nil)))
			} else {
				kept = append(kept, raw)
			}
		}
		// The bytes of each stay those of the answer.
		findings = slices.Concat([]byte("["), bytes.Join(kept, []byte(",")), []byte("]"))
	}
	o, err := controlOutcome(findings, a.Digest)
	o.after, o.refused = after, after != nil
	return o, err
}

// definitionFile is an environments file as the repository of the deployment
// holds it.
type definitionFile struct {
	// mark ends the names of its Environments. It is made of the file's
	// content, so that no two files define the same one.
	mark string
	// overlays are the overlay directories its Environments select by their
	// own names, which the mark ends too.
	overlays []string
	// gated are the names of its Environments that require approval.
	gated []string
	// text is the file with the marks.
	text []byte
	// findings are those of a file with errors, which defines nothing.
	findings json.RawMessage
}

// path is where the repository holds the file.
func (f *definitionFile) path() string {
	return controlDir + "/" + strings.TrimSuffix(environmentsName, path.Ext(environmentsName)) + f.mark + path.Ext(environmentsName)
}

// unmarked returns what ruralz-control says as it reads without the marks.
func (f *definitionFile) unmarked(b []byte) []byte { return bytes.ReplaceAll(b, []byte(f.mark), nil) }

// files returns the files of a Bundle as a client sends them for an
// Environment of the file.
func (f *definitionFile) files(bundle map[string][]byte) []sourcetree.File {
	var out []sourcetree.File
	for _, name := range sortedKeys(bundle) {
		file := sourcetree.File{Path: name, Data: bundle[name]}
		if dir, rest, ok := strings.Cut(name, "/"); ok && dir == "overlays" {
			if overlay, below, ok := strings.Cut(rest, "/"); ok && slices.Contains(f.overlays, overlay) {
				file.Path = path.Join(dir, overlay+f.mark, below)
			}
		}
		out = append(out, file)
	}
	return out
}

// newDefinitionFile gives the Environments of an environments file their
// marks: the end of each metadata.name and spec.promotion.from.
func newDefinitionFile(ctx context.Context, data []byte) (*definitionFile, error) {
	docs, err := documentsOf(ctx, environmentsName, data)
	if err != nil {
		return nil, err
	}
	out := &definitionFile{mark: markOf(data)}
	var ends []tree.Pos
	named := map[string]bool{}
	for _, d := range docs {
		get := func(names ...string) *tree.Node {
			n := d.Root
			for _, name := range names {
				if n, _ = n.Get(name); n == nil {
					return nil
				}
			}
			return n
		}
		name := get("metadata", "name")
		if name == nil {
			return nil, errors.New("an Environment of the suite has no name")
		}
		if overlay := get("spec", "overlay"); overlay != nil {
			named[overlay.Text] = true
		} else {
			out.overlays = append(out.overlays, name.Text)
		}
		if gate := get("spec", "promotion", "requireApproval"); gate != nil && gate.Bool {
			out.gated = append(out.gated, name.Text+out.mark)
		}
		for _, n := range []*tree.Node{name, get("spec", "promotion", "from")} {
			if n == nil {
				continue
			}
			if n.Style != tree.StylePlain {
				return nil, fmt.Errorf("the suite marks plain names only, not %q in line %d of an environments file", n.Text, n.Pos.Line)
			}
			end := n.Pos
			end.Column += int32(len(n.Text)) //nolint:gosec // G115: a name has at most 253 characters.
			ends = append(ends, end)
		}
	}
	for _, o := range out.overlays {
		if named[o] {
			return nil, fmt.Errorf("the suite cannot mark overlay %s, which one Environment names and another has by its own name", o)
		}
	}
	// Nothing but ASCII comes before a name in its line, so its column counts
	// bytes.
	lines := bytes.SplitAfter(data, []byte("\n"))
	for _, end := range ends {
		line := lines[end.Line-1]
		lines[end.Line-1] = slices.Concat(line[:end.Column-1], []byte(out.mark), line[end.Column-1:])
	}
	out.text = bytes.Join(lines, nil)
	return out, nil
}

// gatedEnvironments returns the Environments of the suite's environments
// files that require approval, by the names the deployment knows them by.
func (s *suite) gatedEnvironments(t testing.TB) ([]string, error) {
	t.Helper()
	files := map[string][]byte{}
	for _, e := range s.corpus.Entries {
		if e.Environments != nil {
			files[e.Name] = e.Environments
		}
	}
	files[examplesDir] = readTree(t, s.path(examplesDir+"/"+controlDir))[environmentsName]
	var out []string
	for _, name := range sortedKeys(files) {
		f, err := newDefinitionFile(t.Context(), files[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out = append(out, f.gated...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// TestBuiltRuralzControlRunner checks that both paths of the built
// ruralz-control run the corpus, and that an outcome comes losslessly from
// its answers: a fixture whose findings are about the environments file,
// which the state of the definitions holds; one whose only finding is a
// warning, which the answer to an accepted push carries; an Environment that
// requires approval, for which ruralz-control admits the suite's pushes; and
// the example Bundle, which an edit renders, while a push of it is refused
// after the digest, for the artifact of its Plugin.
func TestBuiltRuralzControlRunner(t *testing.T) {
	s := mustSuite(t)
	var paths []runner
	for _, p := range binaryRunners(t, s) {
		if p.binary() == binaryControl {
			paths = append(paths, p)
		}
	}
	if len(paths) != 2 {
		skipUnstartable(t)
		t.Fatalf("%d paths of the built ruralz-control are among the runners, want an edit and a push", len(paths))
	}
	for _, name := range []string{"RZ-CFG-022-promotion-cycle", "RZ-CFG-043-hot-key"} {
		e := entryNamed(s, corpus.NegativeDir+"/"+name)
		if e == nil {
			t.Fatalf("the corpus holds no %s", name)
		}
		for _, p := range paths {
			r := fixtureRun(s, e)
			ref, err := cliPath{s}.validate(t.Context(), s.runsOf(t, p, r)[0])
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(ref.text, e.ExpectedText) {
				t.Errorf("%s: ruralz reports for one Environment\n%s\nexpected.txt holds\n%s", name, ref.text, e.ExpectedText)
			}
			s.agree(t, p, r, ref)
		}
	}
	g := newest(s.golden(), shopBundle)
	rest := newest(s.golden(), shopRestBundle)
	if g == nil || rest == nil {
		t.Fatalf("the corpus holds no %s or %s entry", shopBundle, shopRestBundle)
	}
	for _, tc := range []struct {
		entry *corpus.Entry
		// refused is what a push is refused for after the digest.
		refused string
	}{
		{rest, ""},
		{g, "Plugin/geo-block"},
	} {
		dir := s.corpusPath(tc.entry.Name)
		r := run{bundle: filepath.Join(dir, corpus.BundleDir), environments: filepath.Join(dir, corpus.EnvironmentsFile), env: "prod"}
		want, err := cliPath{s}.validate(t.Context(), r)
		if err != nil || want.digest == "" {
			t.Fatalf("%s: ruralz renders %q, %v", tc.entry.Name, want.digest, err)
		}
		r.digest = want.digest
		for i, p := range paths {
			got, err := p.validate(t.Context(), r)
			if err != nil {
				t.Fatalf("%s: %s: %v", tc.entry.Name, nameOf(p), err)
			}
			refused := i == 1 && tc.refused != ""
			if !bytes.Equal(got.text, want.text) || refused != got.refused || !refused && got.digest != want.digest || refused && got.digest != "" {
				t.Errorf("%s: %s reports %q after %q\n%s\nruralz %q\n%s", tc.entry.Name, nameOf(p), got.digest, got.after, got.text, want.digest, want.text)
			}
			if refused && (len(got.after) != 1 || !strings.Contains(got.after[0], codeArtifact) || !strings.Contains(got.after[0], tc.refused)) {
				t.Errorf("%s: a push is refused for %q, want %s about %s", tc.entry.Name, got.after, codeArtifact, tc.refused)
			}
		}
	}
}

// TestBuiltRuralzControlBuildsCommits commits the REST example Bundle to the
// repository of the deployment: the built ruralz-control fetches the commit
// when the webhook tells it of one, and records what ruralz reports and the
// digest it renders, at the schema levels ruralz serves.
func TestBuiltRuralzControlBuildsCommits(t *testing.T) {
	s := mustSuite(t)
	d, err := builtControl.get(t, s)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), controlLimit)
	defer cancel()
	def, err := d.define(ctx, t, []byte(environmentText(committedEnvironment)))
	if err != nil {
		t.Fatal(d.explain(err))
	}
	r := run{bundle: s.path(examplesDir + "/" + shopRestBundle)}
	want, err := cliPath{s}.validate(t.Context(), r)
	if err != nil || want.digest == "" {
		t.Fatalf("ruralz renders %q, %v", want.digest, err)
	}
	files := map[string][]byte{}
	for name, data := range readTree(t, r.bundle) {
		files[committedDirectory+"/"+name] = data
	}
	built, err := d.committed(ctx, t, committedEnvironment+def.mark, files)
	if err != nil {
		t.Fatal(d.explain(err))
	}
	got, err := controlOutcome(def.unmarked(built.Diagnostics), built.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.text, want.text) || !bytes.Equal(got.json, want.json) || got.digest != want.digest {
		t.Errorf("ruralz-control records %q with\n%s\nruralz reports %q with\n%s", got.digest, got.text, want.digest, want.text)
	}
	if levels := map[string]int{v1alpha1.APIVersion: s.cli.HubIndex().Level()}; !maps.Equal(built.SchemaLevels, levels) {
		t.Errorf("ruralz-control builds at the schema levels %v, want %v", built.SchemaLevels, levels)
	}
}

// TestBuiltHostileLoads pushes the whole loads of the hostile-input set to
// the built ruralz-control, which reports for each what the built ruralz
// does and records those that render: a push takes a Bundle of any size that
// ruralz loads, an edit only a smaller one. The memory a load takes is
// measured in process (TestHostileLoads), so the case also runs with the race
// detector, which no built binary has.
func TestBuiltHostileLoads(t *testing.T) {
	if testing.Short() {
		t.Skip("sends loads of up to 64 MiB and 4,000,000 nodes")
	}
	s := mustSuite(t)
	paths := builtControlPaths(t, s)
	push := paths[len(paths)-1]
	for _, tc := range hostileCases(t, s) {
		t.Run(tc.name, func(t *testing.T) {
			r := run{bundle: writeLoad(t, hostileLoad(t, tc.resources, tc.nodes, tc.size))}
			want, err := ruralzBinary{path: builtBinaries.Ruralz}.validate(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			lines := bytes.Split(bytes.TrimSpace(want.text), []byte("\n"))
			if last := string(lines[len(lines)-1]); tc.past != "" && (want.digest != "" || !strings.Contains(last, loader.CodeLimit) || !strings.Contains(last, tc.past)) {
				t.Errorf("one %s past the limit: the built ruralz renders %q and ends with %q, want a stop at RZ-CFG-001", tc.past, want.digest, last)
			}
			s.agree(t, push, r, want)
		})
	}
}
