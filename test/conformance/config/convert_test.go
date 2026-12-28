// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/diff"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// TestGoldenConversion migrates every golden Bundle and every example to
// ruralz/v1beta1 and the result to ruralz/v1alpha1 (migrate), and holds both
// trees to the Bundle and the Bundle to the corpus, at every schema level its
// entry has
// (docs/engineering/03-testing-and-quality-strategy.md "Golden tests"):
//
//   - The Bundle gives the outputs the level pins, byte for byte, unless this
//     release refuses it at its own level, which that level then pins.
//   - Each tree gives what the Bundle gives: the canonical bytes, the
//     digests, the effective Filter Chains and the diffs between its renders.
//     A rendered Bundle names the apiVersion of the tree, and a finding the
//     line where the tree has the field.
//   - The diff between the Bundle and each tree is empty for every render.
//   - The second tree is what the Bundle itself converts to in
//     ruralz/v1alpha1.
//
// It writes nothing under the corpus: the committed files are those of the
// apiVersion that the entry is written in. Under -update it has nothing to
// hold a Bundle to until TestGolden wrote the outputs of a new entry.
func TestGoldenConversion(t *testing.T) {
	if *update {
		t.Skip("-update writes the corpus this reads")
	}
	s := mustSuite(t)
	entries := s.golden()
	for _, e := range entries {
		dir, envFile := entryDir(s, e)
		bundles := map[string]string{}
		for _, b := range e.Bundles {
			bundles[b.Name] = filepath.Join(dir, b.Name)
		}
		t.Run(goldenName(e), func(t *testing.T) { checkMigration(t, s, e, bundles, envFile) })
	}
	for _, x := range exampleBundles(t, s) {
		t.Run(examplesDir+"/"+x, func(t *testing.T) {
			e := newest(entries, x)
			if e == nil {
				t.Fatalf("examples/%s has no golden entry", x)
			}
			checkMigration(t, s, e, map[string]string{corpus.BundleDir: s.path(examplesDir + "/" + x)}, s.path(examplesDir+"/"+controlDir+"/"+environmentsName))
		})
	}
}

// checkMigration migrates the Bundles of entry e at bundles, by their names
// there, and checks what TestGoldenConversion states.
func checkMigration(t *testing.T, s *suite, e *corpus.Entry, bundles map[string]string, envFile string) {
	t.Helper()
	newer := migrate(t, s, bundles, envFile, v1beta1.APIVersion)
	back := migrate(t, s, newer, envFile, v1alpha1.APIVersion)
	same := migrate(t, s, bundles, envFile, v1alpha1.APIVersion)
	for _, name := range sortedKeys(bundles) {
		if d := sameFiles(readTree(t, back[name]), readTree(t, same[name])); d != "" {
			t.Errorf("%s/ converted to %s and then to %s is not %s/ converted to that: %s", name, v1beta1.APIVersion, v1alpha1.APIVersion, name, d)
		}
	}
	trees := map[string]map[string]string{v1beta1.APIVersion: newer, v1alpha1.APIVersion: back}
	own := s.levels()[0]
	served := servedAt(t, s, e, envFile, own)
	for _, l := range e.Levels {
		levels := s.preview.Levels()
		levels[v1alpha1.APIVersion] = l.N
		rd := reading{p: s.preview, levels: levels}
		want := outputsAt(t, s, rd, e, bundles, envFile, l.N)
		if served || l.N == own {
			pinned := readTree(t, s.corpusPath(e.Name+"/"+corpus.LevelDir(l.N)))
			for _, name := range sortedKeys(want) {
				if d := sameBy(sameOutput, pinnedFor(name, want[name].files), pinnedFor(name, pinned)); d != "" {
					t.Errorf("%s gives other outputs at level %d than the corpus pins: %s", name, l.N, d)
				}
			}
		}
		for _, version := range sortedKeys(trees) {
			got := outputsAt(t, s, rd, e, trees[version], envFile, l.N)
			for _, name := range sortedKeys(want) {
				if d := sameFiles(withoutLines(t, got[name].files), inVersion(withoutLines(t, want[name].files), version)); d != "" {
					t.Errorf("%s converted to %s gives other outputs at level %d: %s", name, version, l.N, d)
				}
				checkNoDiff(t, s, want[name], got[name], version, l.N)
			}
		}
	}
}

// servedAt reports whether level n of entry e pins a digest of every render,
// so that a release of that level serves its Bundles.
func servedAt(t *testing.T, s *suite, e *corpus.Entry, envFile string, n int) bool {
	t.Helper()
	l, ok := e.Level(n)
	if !ok {
		t.Fatalf("%s has no level %d", e.Name, n)
	}
	data, ok := l.File(corpus.ExpectedFile)
	if !ok {
		t.Fatalf("level %d of %s has no %s", n, e.Name, corpus.ExpectedFile)
	}
	var exp expectedDoc
	if err := json.Unmarshal(data, &exp); err != nil {
		t.Fatal(err)
	}
	want := len(s.renders(t, envFile))
	if e.IsDiff() {
		want *= 2
	}
	return len(exp.Digests) == want
}

// outputsAt returns the outputs of the Bundles at bundles at level n: those of
// the pair for a diff entry, else those of each Bundle, by its name.
func outputsAt(t *testing.T, s *suite, rd reading, e *corpus.Entry, bundles map[string]string, envFile string, n int) map[string]outputs {
	t.Helper()
	if e.IsDiff() {
		return map[string]outputs{corpus.FromDir + "/ and " + corpus.ToDir + "/": pairOutputs(t, s, rd, e, bundles, envFile, n)}
	}
	out := map[string]outputs{}
	for name, bundle := range bundles {
		out[name] = bundleOutputs(t, s, rd, e, bundle, envFile, n)
	}
	return out
}

// pinnedFor returns the files that the corpus pins for the Bundle name of an
// entry: a JSON twin shares only the digests and the canonical bytes.
func pinnedFor(name string, files map[string][]byte) map[string][]byte {
	if name != corpus.BundleJSONDir {
		return files
	}
	out := map[string][]byte{}
	for f, data := range files {
		if f == corpus.ExpectedFile || strings.HasPrefix(f, outCanonical+"/") {
			out[f] = data
		}
	}
	return out
}

// inVersion returns the outputs of a Bundle with version in its rendered
// Bundles, which name the apiVersion of each resource.
func inVersion(files map[string][]byte, version string) map[string][]byte {
	out := maps.Clone(files)
	for name, data := range out {
		if strings.HasPrefix(name, outRendered+"/") {
			out[name] = []byte(versions.In(version, string(data)))
		}
	}
	return out
}

// withoutLines returns the outputs of a Bundle with findings that name no line
// and no column, which a conversion moves. The text form of the diagnostics is
// left out: it says nothing that the JSON form does not.
func withoutLines(t *testing.T, files map[string][]byte) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for name, data := range files {
		if strings.HasPrefix(name, outDiagnostics+"/") {
			if strings.HasSuffix(name, ".txt") {
				continue
			}
			var ds diag.List
			if err := json.Unmarshal(data, &ds); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			data = []byte(texts(unlined(ds)))
		}
		out[name] = data
	}
	return out
}

// unlined returns ds without lines and columns, in the order of what they say.
func unlined(ds diag.List) diag.List {
	out := slices.Clone(ds)
	for i := range out {
		out[i].Line, out[i].Column = 0, 0
		out[i].Related = slices.Clone(out[i].Related)
		for j := range out[i].Related {
			out[i].Related[j].Line, out[i].Related[j].Column = 0, 0
		}
	}
	slices.SortStableFunc(out, func(a, b diag.Diagnostic) int { return bytes.Compare(a.AppendText(nil), b.AppendText(nil)) })
	return out
}

// checkNoDiff checks that a Bundle, from, and its tree converted to version,
// to, have the same renders at level n and an empty diff for each.
func checkNoDiff(t *testing.T, s *suite, from, to outputs, version string, n int) {
	t.Helper()
	if got, want := sortedKeys(to.states), sortedKeys(from.states); !slices.Equal(got, want) {
		t.Errorf("converted to %s, level %d renders %q, the Bundle %q", version, n, got, want)
		return
	}
	for _, r := range sortedKeys(from.states) {
		d, err := s.diff.Compare(t.Context(), diff.Side{State: from.states[r]}, diff.Side{State: to.states[r]})
		if err != nil {
			t.Fatal(err)
		}
		if d.Changed() {
			t.Errorf("converted to %s, the diff of %s at level %d is not empty:\n%s", version, r, n, d.AppendText(nil))
		}
	}
}

// migrate moves the Bundles at bundles, by name, to version as an operator
// does, and returns where each is: ruralz bundle render --api-version of a
// build that serves the milestone in progress converts the configuration
// files, which then take the place of those they come from in a copy of the
// Bundle. Every other file stays, such as a pinned one. The command finds each
// Environment equal, or invalid on both sides when this release refuses the
// Bundle, and every document of the copy names version.
func migrate(t *testing.T, s *suite, bundles map[string]string, envFile, version string) map[string]string {
	t.Helper()
	if envFile == "" {
		envFile = filepath.Join(t.TempDir(), environmentsName)
		if err := os.WriteFile(envFile, []byte(environmentText(s.preview, controlEnvironment)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	envs := s.readEnvironments(t, s.preview, envFile)
	out := map[string]string{}
	for name, bundle := range bundles {
		tmp := t.TempDir()
		converted := filepath.Join(tmp, "converted")
		stdout, code, err := execute(t.Context(), s.preview, []string{"bundle", "render", "--api-version", version, "--environments", envFile, "--output-dir", converted, bundle})
		if err != nil {
			t.Fatal(err)
		}
		if !sameRevisions(string(stdout), envs, code) {
			t.Errorf("%s/ converted to %s: exit code %d, and\n%s", name, version, code, stdout)
		}
		files := readTree(t, bundle)
		for path, data := range readTree(t, converted) {
			if _, ok := files[path]; !ok {
				t.Errorf("%s/ converted to %s holds %s, which the Bundle does not", name, version, path)
			}
			files[path] = data
		}
		out[name] = filepath.Join(tmp, name)
		writeFiles(t, out[name], files)
		checkVersion(t, s, out[name], version)
	}
	return out
}

// sameRevisions reports whether the report of a conversion holds one line for
// each Environment, "<env>: <Revision> -> <Revision> equal" with one Revision
// on both sides, or "<env>: - -> - invalid" for a Bundle that does not build,
// and whether code says so.
func sameRevisions(report string, envs []string, code int) bool {
	lines := strings.Split(strings.TrimSuffix(report, "\n"), "\n")
	if len(lines) != len(envs) {
		return false
	}
	want := command.ExitOK
	for i, line := range lines {
		rest, ok := strings.CutPrefix(line, envs[i]+": ")
		f := strings.Fields(rest)
		if !ok || len(f) != 4 || f[0] != f[2] {
			return false
		}
		switch {
		case f[0] == "-" && f[3] == "invalid":
			want = command.ExitNegative
		case f[0] == "-" || f[3] != "equal":
			return false
		}
	}
	return code == want
}

// checkVersion checks that every document of the Bundle at dir, base and
// overlay, names version.
func checkVersion(t *testing.T, s *suite, dir, version string) {
	t.Helper()
	b, err := s.preview.Parse(t.Context(), loaderSource(dir))
	if err != nil {
		t.Fatal(err)
	}
	if ds := b.Diagnostics(); ds.HasErrors() {
		t.Fatalf("the converted Bundle does not parse:\n%s", texts(ds))
	}
	for _, f := range b.Files() {
		docs, ds, err := b.ParseFile(t.Context(), f.Path)
		if err != nil || ds.HasErrors() {
			t.Fatalf("parse %s: %v\n%s", f.Path, err, texts(ds))
		}
		for _, d := range docs {
			if d.APIVersion != version {
				t.Errorf("%s of the Bundle converted to %s holds %s in %s", f.Path, version, d.ID, d.APIVersion)
			}
		}
	}
}
