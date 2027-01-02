// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package config is the configuration conformance suite
// (docs/engineering/03-testing-and-quality-strategy.md "Conformance
// suites" and "Golden tests"): the golden corpus of what the configuration
// pipeline produces, the negative fixtures of every offline RZ-CFG code,
// the JSON subset, loader conformance, hostile-input, CEL cost and overlay
// cases, and the example Bundle tests.
//
// # Paths
//
// Each case runs a Bundle through the runners of the binaries that MUST
// report it (runner), and what ruralz reports is what every other one has to
// (suite.agree). The untagged cases run in process:
//
//   - ruralz: the bundle validate and build commands of internal/cli/bundle
//     (cliPath).
//   - ruralzd: the configuration pipeline facade with checks.Table(), the CEL
//     compiler and the Node's worker default, in file mode (no overlay,
//     ${VAR} from its process environment), and the snapshot compiler's serve
//     check after the digest (nodePath).
//   - ruralz-control: its Revision builder over a Control Store, with the
//     definitions of the case, for a commit of a Git source, a push, and the
//     objects of a namespace, applied in the version that is stored and in
//     the one served beside it (controlPath). Each reports what the build
//     records or the push answers.
//
// They report the same diagnostics for the stages all of them run. ruralz alone
// adds a warning for each use of what the release does not serve, and a Node
// refuses the Revision with the same finding after the digest, which
// suite.agree holds it to. The corpus's outputs come from the facade with the
// CLI's options, so every comparison with them also holds the commands to the
// facade.
//
// The integration-tagged cases add the built ruralz, ruralz-control and the
// controllable-clock ruralzd build from internal/testkit/binaries as more
// runners: each implements runner for its binary, and the same corpus runs
// through it (binaryRunners). The built ruralzd's outcome comes from the
// records of its first boot attempt in file mode (ruralzdBinary,
// nodeOutcome). One built ruralz-control serves every case (deployment): it
// reads their Environments from a Git repository, and answers a client that
// sends their Bundles as an edit and as a push (builtControlPath).
//
// # Releases
//
// An entry of the corpus keeps the apiVersion it was added in, with its
// outputs. What a release says of that apiVersion once it deprecates it is none
// of them, and neither is what it says of a feature until it serves it: the
// suite holds each run to the release's own tables for both (suite.pins), and
// what is left to the corpus.
//
// TestGoldenConversion migrates the golden Bundles and the examples to
// ruralz/v1beta1 and to ruralz/v1alpha1, on a pipeline that serves both, and
// holds what the trees give to the same files. TestGoldenObjects has the
// conversion webhook of ruralz-control do the same with their resources as
// Kubernetes objects.
//
// # Regeneration
//
// Only go test ./test/conformance/config -run Golden -update regenerates
// the corpus: it adds entries for changed examples and the outputs of the
// schema levels the release renders, and refuses to rewrite or delete a
// file the newest release tag holds (corpus.Held).
package config

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/cli/bundle"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/diff"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
	"github.com/ravindu-rev/ruralz/internal/testkit/unserved"
)

// update regenerates the corpus (see the package documentation).
var update = flag.Bool("update", false, "regenerate the golden corpus: go test ./test/conformance/config -run Golden -update")

// Documents and directories of the repository the suite reads.
const (
	// configModelDoc is the configuration model: the example Bundle, the
	// REST example Bundle, the worked example, the diagnostics and the
	// diff example.
	configModelDoc = "docs/architecture/02-configuration-model.md"
	// examplesDir holds the example Bundles, each beside a controlDir.
	examplesDir = "examples"
	// controlDir is the directory beside a Bundle under examples/ that holds
	// its Environment and Cluster files (configuration model "Bundle layout and
	// merge": control/ sits outside the Bundle), the same one for the Bundles
	// of one directory.
	controlDir = "control"
	// environmentsName is the environments file of a controlDir.
	environmentsName = "environments.yaml"
	// bundleRoot is the file that marks a Bundle root.
	bundleRoot = "ruralz.yaml"
	// noEnv names the render without --env, over an empty variable set.
	noEnv = "-"
)

// suite holds what every case shares: the corpus and the pipelines of the
// in-process paths, built once per test binary.
type suite struct {
	// root is the repository root.
	root string
	// corpus is the corpus as the test binary started.
	corpus *corpus.Corpus
	cel    *cel.Compiler
	// cli is the CLI's pipeline: checks.Table(), the CEL compiler, a warning
	// for each use of what the release does not serve and GOMAXPROCS workers, as
	// ruralz bundle runs it.
	cli *pipeline.Pipeline
	// commands is the pipeline the ruralz bundle commands compile for
	// themselves, compiled once for all of the suite's.
	commands *pipeline.Pipeline
	// preview is the pipeline of the ruralz bundle commands in a build that
	// serves the milestone in progress, and with it every apiVersion that has
	// a converter.
	preview *pipeline.Pipeline
	// node is the Node's: the same checks and compiler, no such warning, and
	// the worker default of a Node's activation.
	node *pipeline.Pipeline
	// standIn and standInNode are the two with the test-only stand-ins
	// (standIns): the converter registry that deprecates an apiVersion and
	// a field, and the second served apiVersion.
	standIn, standInNode *pipeline.Pipeline
	stands               *standIns
	// control is what the paths of ruralz-control share.
	control *control
	// diff compares rendered states as ruralz bundle diff does.
	diff *diff.Engine
	// inProcess leaves the built programs out of the runners: the suite is of
	// another build than theirs (unservingSuite).
	inProcess bool
}

// sharedSuite builds the suite once: compiling the schema views takes a
// while.
var sharedSuite = sync.OnceValues(newSuite)

func newSuite() (*suite, error) {
	root, err := corpus.RepoRoot(".")
	if err != nil {
		return nil, err
	}
	c, err := corpus.Load(filepath.Join(root, filepath.FromSlash(corpus.Dir)))
	if err != nil {
		return nil, err
	}
	compiler, err := cel.New()
	if err != nil {
		return nil, err
	}
	s := &suite{root: root, corpus: c, cel: compiler}
	if s.cli, err = pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: compiler, WarnUnserved: true, Workers: runtime.GOMAXPROCS(0)}); err != nil {
		return nil, err
	}
	if s.commands, err = bundle.NewPipeline(bundle.Options{Clock: clocktest.New(cliEpoch())}); err != nil {
		return nil, err
	}
	serving := milestone.Preview()
	if s.preview, err = bundle.NewPipeline(bundle.Options{Clock: clocktest.New(cliEpoch()), Serving: &serving}); err != nil {
		return nil, err
	}
	if s.node, err = pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: compiler}); err != nil {
		return nil, err
	}
	si, err := newStandIns()
	if err != nil {
		return nil, fmt.Errorf("stand-ins: %w", err)
	}
	s.stands = si
	cli := si.options(compiler, runtime.GOMAXPROCS(0))
	cli.WarnUnserved = true
	if s.standIn, err = pipeline.New(cli); err != nil {
		return nil, err
	}
	if s.standInNode, err = pipeline.New(si.options(compiler, 0)); err != nil {
		return nil, err
	}
	if s.control, err = newControl(s, si); err != nil {
		return nil, fmt.Errorf("ruralz-control: %w", err)
	}
	if s.diff, err = diff.New(s.cli.HubIndex(), diff.Options{Workers: runtime.GOMAXPROCS(0), Registry: s.cli.Registry()}); err != nil {
		return nil, err
	}
	return s, nil
}

// mustSuite returns the shared suite, failing t when it does not build.
func mustSuite(t testing.TB) *suite {
	t.Helper()
	s, err := sharedSuite()
	if err != nil {
		t.Fatalf("build the conformance suite: %v", err)
	}
	return s
}

// unservingSuite is the suite of a build of milestone M3: the pipelines of
// ruralz and of ruralzd do not serve the features of unserved.Registry, whatever
// this release serves. ruralz-control says nothing of them.
var unservingSuite = sync.OnceValues(func() (*suite, error) {
	release, err := sharedSuite()
	if err != nil {
		return nil, err
	}
	s := *release
	s.inProcess = true
	o := pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: s.cel,
		Schemas: s.cli.Schemas(), Registry: unserved.Registry(milestone.Serving{Release: 3}),
	}
	if s.node, err = pipeline.New(o); err != nil {
		return nil, err
	}
	o.WarnUnserved, o.Workers = true, runtime.GOMAXPROCS(0)
	if s.cli, err = pipeline.New(o); err != nil {
		return nil, err
	}
	s.commands = s.cli
	return &s, nil
})

// mustUnservingSuite returns unservingSuite, failing t when it does not build.
func mustUnservingSuite(t testing.TB) *suite {
	t.Helper()
	s, err := unservingSuite()
	if err != nil {
		t.Fatalf("build the conformance suite of a build that serves less: %v", err)
	}
	return s
}

// path returns the absolute path of a slash path relative to the
// repository root.
func (s *suite) path(rel string) string { return filepath.Join(s.root, filepath.FromSlash(rel)) }

// corpusPath returns the absolute path of a slash path relative to the
// corpus directory.
func (s *suite) corpusPath(rel string) string { return s.path(corpus.Dir + "/" + rel) }

// levels returns the schema levels this release renders, the levels inside
// the skew window whose outputs every entry pins: the hub schema's own
// level, the one level the canonical encoder renders at
// (canonical.Options.Level).
func (s *suite) levels() []int { return []int{s.cli.HubIndex().Level()} }

// readEnvironments returns the Environments of an environments file in file
// order, failing t on any finding but the warning of a deprecated apiVersion,
// which each run that reads the file is held to (pins): the corpus and
// examples/ hold only files that pass.
func (s *suite) readEnvironments(t testing.TB, p *pipeline.Pipeline, file string) []string {
	t.Helper()
	envs, err := p.ReadEnvironments(context.Background(), environmentsSource(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	if ds := slices.DeleteFunc(envs.Diagnostics(), isVersionWarning); len(ds) > 0 {
		t.Fatalf("%s:\n%s", file, texts(ds))
	}
	for _, name := range envs.FileOrder() {
		if strings.ContainsAny(name, "./\\") || name == noEnv {
			t.Fatalf("%s: Environment %q cannot name output files", file, name)
		}
	}
	return envs.FileOrder()
}

// overlays returns the overlay that each Environment of an environments file
// selects, by the name of the Environment.
func (s *suite) overlays(t testing.TB, file string) map[string]string {
	t.Helper()
	envs, err := s.cli.ReadEnvironments(context.Background(), environmentsSource(file))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	out := map[string]string{}
	for _, name := range envs.FileOrder() {
		if e, _ := envs.Select(name); e != nil {
			out[name] = e.Overlay
		}
	}
	return out
}

// renders returns the renders of an entry with the environments file
// envFile ("" for none): without --env first, then each Environment in
// file order (docs/engineering/03-testing-and-quality-strategy.md "Golden
// tests").
func (s *suite) renders(t testing.TB, envFile string) []string {
	t.Helper()
	out := []string{noEnv}
	if envFile != "" {
		out = append(out, s.readEnvironments(t, s.cli, envFile)...)
	}
	return out
}

// diffSuffix ends the base name of a diff entry, <example>-diff, whose to/
// holds that example's Bundle.
const diffSuffix = "-diff"

// toLocation returns the location a corpus diff names its TO side by, as
// ruralz bundle diff names a source Bundle: "./<example>", the base name of
// the entry, less the diff suffix for a diff entry, so the configuration
// model's diff example reads "./shop-bundle".
func toLocation(entry string) string {
	base, _ := corpus.EntryBase(entry)
	return "./" + strings.TrimSuffix(base, diffSuffix)
}

// goldenName returns the name of a golden entry without golden/.
func goldenName(e *corpus.Entry) string { return strings.TrimPrefix(e.Name, corpus.GoldenDir+"/") }

// golden returns the golden entries, sorted by name.
func (s *suite) golden() []*corpus.Entry {
	var out []*corpus.Entry
	for i := range s.corpus.Entries {
		if e := &s.corpus.Entries[i]; e.Kind == corpus.Golden {
			out = append(out, e)
		}
	}
	return out
}

// newest returns the highest-numbered golden entry of base among es, nil
// when there is none.
func newest(es []*corpus.Entry, base string) *corpus.Entry {
	var best *corpus.Entry
	bestK := -1
	for _, e := range es {
		if b, k := corpus.EntryBase(goldenName(e)); b == base && k > bestK {
			best, bestK = e, k
		}
	}
	return best
}

// nextName returns the name of the entry that follows the newest entry of
// base among es: base itself when there is none, else <base>-<k+1>.
func nextName(es []*corpus.Entry, base string) string {
	e := newest(es, base)
	if e == nil {
		return base
	}
	_, k := corpus.EntryBase(goldenName(e))
	return base + "-" + strconv.Itoa(k+1)
}

// readTree returns every regular file under dir by its slash path relative
// to dir, hidden files and directories included: a frozen copy holds
// everything its source directory holds.
func readTree(t testing.TB, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p) //nolint:gosec // G304: a file of the repository under test.
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = data
		return err
	})
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	return out
}

// sortedKeys returns the keys of m, sorted.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
