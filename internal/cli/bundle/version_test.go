// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// Tests of the bundle commands on the configuration apiVersions a build
// serves (docs/engineering/04-release-versioning-and-compatibility.md
// "apiVersion lifecycle and deprecation windows", "Migration tooling";
// docs/reference/01-cli-and-api-surface.md "Bundle verbs in detail").

// pipelineOf returns the pipeline of a build that serves s, compiled once.
func pipelineOf(s milestone.Serving) func() (*pipeline.Pipeline, error) {
	return sync.OnceValues(func() (*pipeline.Pipeline, error) {
		return NewPipeline(Options{Clock: clocktest.New(epoch()), Serving: &s})
	})
}

// The pipelines of the two builds of this source: a release before milestone
// M3 exits, which serves ruralz/v1alpha1 alone, and one that serves the whole
// milestone, ruralz/v1beta1 with it.
var (
	releasePipeline = pipelineOf(milestone.Serving{Release: 2})
	previewPipeline = pipelineOf(milestone.Preview())
)

// optionsWith returns testOptions running the pipeline that p returns.
func optionsWith(p func() (*pipeline.Pipeline, error)) Options {
	o := testOptions()
	o.pipelineFunc = func(Options) (*pipeline.Pipeline, error) { return p() }
	return o
}

// beta returns the YAML or JSON documents in ruralz/v1beta1.
func beta(docs string) string {
	return strings.ReplaceAll(docs, v1alpha1.APIVersion, v1beta1.APIVersion)
}

// migratedBundle is convertBundle with a Route whose prod overlay removes an
// upstream entry with $patch, and with an Upstream and a Policy that pin a
// file each, the Upstream another file in prod.
func migratedBundle() map[string]string {
	files := convertBundle()
	files["pins.yaml"] = docs(grpcDoc("cart", pinOf("pb/cart.pb", cartPB)), trustedDoc("trusted", pinOf("graphql/docs.json", trustedJSON)))
	files["split.yaml"] = docs(routeDoc("split", "orders", "    - name: spare\n      weight: 0\n"), strings.Replace(upstreamDoc(""), "name: orders", "name: spare", 1))
	files["overlays/prod/split.yaml"] = "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: split}\nspec:\n  upstreams:\n    - {name: spare, $patch: delete}\n"
	files["overlays/prod/cart.yaml"] = repin(pinOf("pb/cart.v2.pb", descriptortest.Named("cart v2")))
	for path, content := range pinnedBeside() {
		files[path] = content
	}
	return files
}

// pinnedBeside are the files that migratedBundle pins, and the ignore file
// that keeps the JSON one out of discovery.
func pinnedBeside() map[string]string {
	return map[string]string{
		loader.IgnoreFile: "graphql/\n", "graphql/docs.json": trustedJSON, "pb/cart.pb": cartPB, "pb/cart.v2.pb": descriptortest.Named("cart v2"),
	}
}

// TestConvertEitherWay migrates a Bundle to ruralz/v1beta1 and back: every
// base and overlay file is rewritten at its path with its $patch entries,
// ${VAR} expressions and pins, no pinned file is copied, every Environment
// keeps its Revision, and ruralz bundle diff finds nothing between the trees
// once the operator copied the pinned files beside the converted one.
func TestConvertEitherWay(t *testing.T) {
	o := optionsWith(previewPipeline)
	files := migratedBundle()
	dir, envs := writeBundle(t, files), envFile(t)
	want := ""
	for _, env := range []string{"staging", "prod"} {
		rev := build(t, dir, envs, env).Digest.Short()
		want += env + ": " + rev + " -> " + rev + " equal\n"
	}
	source := dir
	trees := map[string]string{}
	for _, target := range []string{v1alpha1.APIVersion, v1beta1.APIVersion, v1alpha1.APIVersion} {
		out := filepath.Join(t.TempDir(), "converted")
		execute(t, o, nil, "bundle", "render", "--api-version", target, "--output-dir", out, "--environments", envs, dir).
			want(t, "convert to "+target, command.ExitOK, want, "")
		tree := ""
		for _, path := range slices.Sorted(maps.Keys(files)) {
			content := files[path]
			written, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(path))) //nolint:gosec // G304: a file the test wrote.
			if _, pinned := pinnedBeside()[path]; pinned {
				if !os.IsNotExist(err) {
					t.Errorf("%s is in the converted tree: %v", path, err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			got := string(written)
			if n := strings.Count(content, "metadata"); strings.Count(got, target) != n || strings.Count(got, "ruralz/v1") != n {
				t.Errorf("%s names another apiVersion than %s:\n%s", path, target, got)
			}
			for _, kept := range []string{"${UP_TIMEOUT:-2s}", "${TIMEOUT:-5s}", "$${id}", "$patch", "pb/cart.v2.pb"} {
				if strings.Count(got, kept) != strings.Count(content, kept) {
					t.Errorf("%s lost %s:\n%s", path, kept, got)
				}
			}
			if path == "routes/orders.json" && !json.Valid(written) {
				t.Errorf("%s is no JSON:\n%s", path, got)
			}
			tree += path + "\n" + got
		}
		writeFiles(t, out, pinnedBeside())
		r := execute(t, o, nil, "bundle", "diff", "--env", "prod", "--environments", envs, source, out)
		if r.code != command.ExitOK || r.stderr != "" {
			t.Errorf("diff with the tree in %s = exit %d\n%s\nstderr %q", target, r.code, r.stdout, r.stderr)
		}
		if first, ok := trees[target]; ok && first != tree {
			t.Errorf("the way back to %s ends at another tree:\n%s\nwant\n%s", target, tree, first)
		}
		trees[target], dir = tree, out
	}
}

// TestRenderMixedVersions renders a Bundle that mixes the apiVersions: the
// stream holds each resource in the apiVersion it is written in, the one an
// overlay patches too, is a Bundle that renders to the same bytes, and has the
// Revision of the stream in ruralz/v1alpha1.
func TestRenderMixedVersions(t *testing.T) {
	o, files := optionsWith(previewPipeline), renderBundle()
	for _, path := range []string{"b-upstreams.yaml", "overlays/prod/upstream.yaml"} {
		files[path] = beta(files[path])
	}
	older := renderedYAML("4s", "9s")
	want := strings.Replace(older, v1alpha1.APIVersion+"\nkind: Upstream\n", v1beta1.APIVersion+"\nkind: Upstream\n", 1)
	execute(t, o, nil, "bundle", "render", "--env", "prod", "--environments", envFile(t), writeBundle(t, files)).
		want(t, "render", command.ExitOK, want, "")
	mixed := writeFile(t, "mixed.yaml", want)
	execute(t, o, nil, "bundle", "render", mixed).want(t, "render of the stream", command.ExitOK, want, "")
	execute(t, o, nil, "bundle", "diff", writeFile(t, "older.yaml", older), mixed).
		wantCode(t, "diff with the stream in ruralz/v1alpha1", command.ExitOK)
}

// TestValidateVersions validates a Bundle written in ruralz/v1beta1, overlay
// and environments file included: a build that serves it finds nothing, and
// a release before milestone M3 exits answers each document with RZ-CFG-007,
// whose hint names only what it serves, and nothing that follows from it.
func TestValidateVersions(t *testing.T) {
	files := convertBundle()
	for path, content := range files {
		files[path] = beta(content)
	}
	dir := writeBundle(t, files)
	envs := writeFile(t, "environments.yaml", beta(environmentDoc("prod", " {}")))
	execute(t, optionsWith(previewPipeline), nil, "bundle", "validate", "--env", "prod", "--environments", envs, dir).
		want(t, "validate in a build that serves ruralz/v1beta1", command.ExitOK, "", "")
	const refused = ` apiVersion: apiVersion "ruralz/v1beta1" is not served by this release (served apiVersions: ruralz/v1alpha1)` + "\n"
	const base = "routes/orders.json:1:16 error RZ-CFG-007 Route/orders" + refused +
		"ruralz.yaml:1:13 error RZ-CFG-007 Gateway/edge" + refused +
		"upstreams.yaml:1:13 error RZ-CFG-007 Upstream/orders" + refused
	o := optionsWith(releasePipeline)
	execute(t, o, nil, "bundle", "validate", "--env", "prod", "--environments", envs, dir).
		want(t, "validate for an Environment written in ruralz/v1beta1", command.ExitNegative,
			filepath.ToSlash(envs)+":1:13 error RZ-CFG-007 Environment/prod"+refused+base, "")
	envs = writeFile(t, "environments.yaml", environmentDoc("prod", " {}"))
	execute(t, o, nil, "bundle", "validate", "--env", "prod", "--environments", envs, dir).
		want(t, "validate in a release", command.ExitNegative,
			"overlays/prod/upstream.yaml:2:13 error RZ-CFG-007 Upstream/orders"+refused+base, "")
}

// TestValidateDeprecatedVersion warns once per resource written in a
// deprecated apiVersion, whichever of its base and overlay documents name it,
// and exits 0: RZ-CFG-025 names the release that removes the apiVersion and
// the one to use.
func TestValidateDeprecatedVersion(t *testing.T) {
	conv, err := convert.NewRegistry(
		convert.Lifecycle{APIVersions: map[string]convert.Notice{v1alpha1.APIVersion: {Removal: "9.9.0", Replacement: v1beta1.APIVersion}}},
		convert.V1alpha1(), convert.V1beta1())
	if err != nil {
		t.Fatal(err)
	}
	o := optionsWith(sync.OnceValues(func() (*pipeline.Pipeline, error) { return newTestPipeline(pipeline.Options{Converters: conv}) }))
	files := convertBundle()
	files["ruralz.yaml"] = beta(files["ruralz.yaml"])
	dir := writeBundle(t, files)
	envs := writeFile(t, "environments.yaml", beta(environmentDoc("prod", " {}")))
	const warning = " apiVersion: apiVersion ruralz/v1alpha1 is deprecated and is removed in 9.9.0 (use ruralz/v1beta1)\n"
	execute(t, o, nil, "bundle", "validate", "--env", "prod", "--environments", envs, dir).
		want(t, "validate", command.ExitOK,
			"routes/orders.json:1:16 warning RZ-CFG-025 Route/orders"+warning+
				"upstreams.yaml:1:13 warning RZ-CFG-025 Upstream/orders"+warning, "")
	r := execute(t, o, nil, "bundle", "validate", "--output", "json", "--env", "prod", "--environments", envs, dir)
	r.wantCode(t, "validate --output json", command.ExitOK)
	var got []struct{ Severity, Code, Message, Hint string }
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil || len(got) != 2 {
		t.Fatalf("stdout = %q (%v), want two warnings", r.stdout, err)
	}
	if got[0].Severity != "warning" || got[0].Code != "RZ-CFG-025" || !strings.HasSuffix(got[0].Message, "is removed in 9.9.0") || got[0].Hint != "use ruralz/v1beta1" {
		t.Errorf("the warning is %+v", got[0])
	}
	for path, content := range files {
		files[path] = beta(content)
	}
	execute(t, o, nil, "bundle", "validate", "--env", "prod", "--environments", envs, writeBundle(t, files)).
		want(t, "validate after the migration", command.ExitOK, "", "")
}
