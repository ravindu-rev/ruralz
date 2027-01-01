// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/ravindu-rev/ruralz/api/schema"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/schemaview"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The example Bundle tests (docs/engineering/02-repository-layout-and-
// conventions.md "Generator rules"): examples/ holds what the documents
// show, byte for byte, and every Bundle there renders through the
// configuration pipeline facade, with checks.Table() and the CEL
// compiler, without --env and for each Environment of the control/
// directory beside it (exampleControl) with no diagnostic, warnings
// included. One whose variables have no default renders for an Environment
// alone (environmentOnly).

// The Bundles of examples/, each a directory beside a control/, by its path
// below examples/.
const (
	// shopBundle is the example Bundle: "The shop-bundle from Bundle
	// layout and merge" (configuration model "Complete annotated example
	// Bundle").
	shopBundle = "shop-bundle"
	// shopRestBundle is the part of it a Node serves without Kubernetes or
	// a Plugin (configuration model "REST example Bundle").
	shopRestBundle = "shop-rest-bundle"
	// mcpGatewayBundle, mcpServerBundle and a2aBundle are the Bundles of agent
	// traffic (AI gateway "MCP and A2A example Bundles").
	mcpGatewayBundle = "mcp-gateway-bundle"
	mcpServerBundle  = "mcp-server-bundle"
	a2aBundle        = "a2a-bundle"
	// modelComparisonBundle asks two models one question (AI gateway "Model
	// comparison example Bundle").
	modelComparisonBundle = "model-comparison-bundle"
	// transcodingBundle has a Route for each direction of HTTP/JSON transcoding
	// (multi-protocol "HTTP/JSON transcoding and reflection").
	transcodingBundle = "transcoding-bundle"
	// graphQLBundle is the Bundle of a federated graph (multi-protocol
	// "GraphQL example Bundle").
	graphQLBundle = "graphql-bundle"
	// eventsBundle has a Route that publishes to a message broker (multi-protocol
	// "Events example Bundle").
	eventsBundle = "events-bundle"
	// dividedQuotaBundle divides a Quota between two Regions, each with an
	// Environment of its own (scalability "Divided Quota example Bundle").
	dividedQuotaBundle = "multi-region/divided-quota-bundle"
)

const (
	// aiGatewayDoc shows the Bundles of agent and of model traffic.
	aiGatewayDoc = "docs/architecture/06-ai-llm-gateway.md"
	// multiProtocolDoc shows the transcoding Bundle with the cases that call it, and
	// that of a federated graph.
	multiProtocolDoc = "docs/architecture/07-multi-protocol.md"
	// scalabilityDoc shows the Bundle of a divided Quota.
	scalabilityDoc = "docs/architecture/11-scalability-and-distributed-state.md"
)

// exampleControl returns the control/ directory of the Bundle x of examples/,
// the one beside it, by its path below examples/.
func exampleControl(x string) string { return path.Join(path.Dir(x), controlDir) }

// exampleEnvironments returns the environments file of the Bundle x of examples/.
func (s *suite) exampleEnvironments(x string) string {
	return s.path(examplesDir + "/" + exampleControl(x) + "/" + environmentsName)
}

// exampleControls returns the control/ directories of examples/, sorted.
func exampleControls(t testing.TB, s *suite) []string {
	t.Helper()
	var out []string
	for _, x := range exampleBundles(t, s) {
		out = append(out, exampleControl(x))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// environmentOnly reports whether the Bundle x of examples/ has a variable
// without a default, so that it renders for an Environment alone: without
// --env there is no value that is right.
func environmentOnly(x string) bool { return x == dividedQuotaBundle }

// exampleSource is one document section that shows files of examples/: a
// name its captions give relative to a Bundle root is a file of dir.
type exampleSource struct {
	doc, heading, dir string
}

// exampleSources returns every section that shows files of examples/.
func exampleSources() []exampleSource {
	return []exampleSource{
		{configModelDoc, "## Complete annotated example Bundle", shopBundle},
		{configModelDoc, "## REST example Bundle", shopRestBundle},
		// The captions of these name each file from the repository root.
		{aiGatewayDoc, "## MCP and A2A stance", mcpGatewayBundle},
		{aiGatewayDoc, "## Model comparison example Bundle", modelComparisonBundle},
		{multiProtocolDoc, "### HTTP/JSON transcoding and reflection", transcodingBundle},
		{multiProtocolDoc, "### GraphQL example Bundle", graphQLBundle},
		{multiProtocolDoc, "### Events example Bundle", eventsBundle},
		{scalabilityDoc, "### Divided Quota example Bundle", dividedQuotaBundle},
	}
}

// exampleRel returns the examples/ path of a file a caption names: a
// control/ file sits beside the Bundle dir, a name under examples/ is given
// from the repository root, and any other name is relative to dir.
func exampleRel(dir, name string) string {
	switch {
	case strings.HasPrefix(name, controlDir+"/"):
		return path.Join(path.Dir(dir), name)
	case strings.HasPrefix(name, examplesDir+"/"):
		return strings.TrimPrefix(name, examplesDir+"/")
	default:
		return dir + "/" + name
	}
}

// TestExamplesMatchDocument checks that examples/ holds what the documents
// show, byte for byte (exampleSources): each block of a section whose
// caption names files is those files joined by "---" lines, every section
// shows at least one file, no file is shown twice, and every configuration
// file and .ruralzignore under examples/ is shown.
func TestExamplesMatchDocument(t *testing.T) {
	s := mustSuite(t)
	shown := map[string]string{}
	for _, src := range exampleSources() {
		blocks := 0
		for _, b := range fencedBlocks(docSection(t, s, src.doc, src.heading)) {
			names := captionFiles(b.caption)
			if len(names) == 0 {
				continue
			}
			blocks++
			parts := make([]string, 0, len(names))
			for _, name := range names {
				rel := exampleRel(src.dir, name)
				if prev, dup := shown[rel]; dup {
					t.Errorf("examples/%s is shown in %q and %q", rel, prev, src.heading)
				}
				shown[rel] = src.heading
				data, err := os.ReadFile(s.path(examplesDir + "/" + rel))
				if err != nil {
					t.Errorf("%q shows examples/%s: %v", src.heading, rel, err)
				}
				parts = append(parts, string(data))
			}
			if got := strings.Join(parts, "---\n"); got != b.body {
				t.Errorf("examples/ %s differ from the block after %q: %s", strings.Join(names, ", "), b.caption, firstDiff(got, b.body))
			}
		}
		if blocks == 0 {
			t.Errorf("%q in %s shows no file", src.heading, src.doc)
		}
	}
	files, err := shownFiles(os.DirFS(s.path(examplesDir)))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range files {
		if shown[p] == "" {
			t.Errorf("examples/%s is in no document section", p)
		}
	}
}

// shownFiles returns the files below examples/ that a document shows
// (isExampleFile), without what cargo builds into target/, which Git
// ignores.
func shownFiles(fsys fs.FS) ([]string, error) {
	var out []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == "target":
			return fs.SkipDir
		case !d.IsDir() && isExampleFile(p):
			out = append(out, p)
		}
		return nil
	})
	return out, err
}

// TestShownFiles leaves out what a build of the example Plugins leaves in
// the checkout, as make lint does before make test.
func TestShownFiles(t *testing.T) {
	got, err := shownFiles(fstest.MapFS{
		"shop/ruralz.yaml": {}, "shop/.ruralzignore": {}, "shop/README.md": {}, "plugins/hmac-auth/plugin.yaml": {},
		"plugins/target/.rustc_info.json": {}, "plugins/target/release/build/a.json": {},
	})
	if want := []string{"plugins/hmac-auth/plugin.yaml", "shop/.ruralzignore", "shop/ruralz.yaml"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("shownFiles = %q, %v, want %q", got, err, want)
	}
}

// authoringView compiles the authoring view of the newest apiVersion that the
// release serves once, with the index loaded from the same bytes, as
// schemaview.Compile requires.
var authoringView = sync.OnceValues(func() (*schemaview.View, error) {
	newest := convert.Default().Newest()
	data, err := fs.ReadFile(schema.FS(), newest+"/authoring.schema.json")
	if err != nil {
		return nil, err
	}
	idx, err := schemaidx.Load(newest, data)
	if err != nil {
		return nil, err
	}
	return schemaview.Compile(data, idx)
})

// resourceOf wraps a parsed document as a resource, as stage C does.
func resourceOf(doc profile.Document) *tree.Resource {
	root := doc.Root
	r := &tree.Resource{Root: root, Start: doc.Start}
	if k, ok := root.Get("kind"); ok && k.Kind == tree.KindString {
		r.ID.Kind = v1alpha1.Kind(k.Text)
	}
	if a, ok := root.Get("apiVersion"); ok && a.Kind == tree.KindString {
		r.APIVersion = a.Text
	}
	if meta, ok := root.Get("metadata"); ok {
		if n, ok := meta.Get("name"); ok && n.Kind == tree.KindString {
			r.ID.Name = n.Text
		}
	}
	return r
}

// checkDocuments parses the file rel of the examples tree dir with the
// production front ends (the restricted YAML profile, strict JSON) and
// validates each document whose apiVersion starts with ruralz/, which is the
// newest that the release serves, against the authoring view of that one, since
// raw documents precede substitution. It returns one
// problem per finding, the parse's included when required is set, and the
// documents it validated; a file that need not be a Ruralz file at all
// (outside every Bundle and control/, such as a Compose file with anchors)
// that does not parse is left out.
func checkDocuments(t testing.TB, dir, rel string, required bool) (problems []string, validated int) {
	t.Helper()
	view, err := authoringView()
	if err != nil {
		t.Fatalf("compile the authoring view: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel))) //nolint:gosec // G304: a file of the examples tree under test.
	if err != nil {
		t.Fatal(err)
	}
	format, _ := profile.FormatOf(rel)
	files := &tree.FileTable{}
	docs, ds, err := profile.Parse(context.Background(), data, files.Add(tree.File{Path: rel, Role: tree.RoleBase}), rel, format, profile.Options{})
	if err != nil {
		t.Fatalf("profile.Parse(%s) error = %v", rel, err)
	}
	if len(ds) > 0 && !required {
		return nil, 0
	}
	for _, d := range ds {
		problems = append(problems, strings.TrimSpace(texts(diag.List{d})))
	}
	for _, doc := range docs {
		if v, ok := doc.Root.Get("apiVersion"); !ok || v.Kind != tree.KindString || !strings.HasPrefix(v.Text, "ruralz/") {
			continue
		}
		validated++
		res := resourceOf(doc)
		if newest := convert.Default().Newest(); res.APIVersion != newest {
			problems = append(problems, fmt.Sprintf("%s: %s is written in %s, not in %s, the newest apiVersion that the release serves", rel, res.ID, res.APIVersion, newest))
			continue
		}
		for _, d := range view.Validate(res, files) {
			problems = append(problems, strings.TrimSpace(texts(diag.List{d})))
		}
	}
	return problems, validated
}

// bundleRoots returns the directories of the examples tree dir that hold a
// ruralz.yaml, hidden ones excepted, slash-separated and sorted.
func bundleRoots(t testing.TB, dir string) []string {
	t.Helper()
	var roots []string
	err := fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		if p != "." && strings.HasPrefix(d.Name(), ".") {
			return fs.SkipDir
		}
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p), bundleRoot)); err == nil {
			roots = append(roots, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return roots
}

// exampleDefinitions is the environments file of a control/ directory of an
// examples tree: its path, its Environments in file order and the overlays
// that they select.
type exampleDefinitions struct {
	file     string
	envs     []string
	selected map[string]bool
}

// readExampleDefinitions reads the environments file of the control/ directory
// at rel of the examples tree dir, and returns a problem per finding. One that
// does not exist has no Environment.
func readExampleDefinitions(t testing.TB, s *suite, dir, rel string) (d exampleDefinitions, problems []string) {
	t.Helper()
	d = exampleDefinitions{file: filepath.Join(dir, filepath.FromSlash(rel), environmentsName), selected: map[string]bool{}}
	if _, err := os.Stat(d.file); err != nil {
		return d, nil
	}
	read, err := s.cli.ReadEnvironments(context.Background(), environmentsSource(d.file))
	if err != nil {
		t.Fatal(err)
	}
	for _, found := range read.Diagnostics() {
		problems = append(problems, rel+": "+strings.TrimSpace(texts(diag.List{found})))
	}
	d.envs = read.FileOrder()
	for _, name := range d.envs {
		if e, _ := read.Select(name); e != nil {
			d.selected[e.Overlay] = true
		}
	}
	return d, problems
}

// checkExampleTree checks an examples tree dir as the example Bundle tests
// do and returns one problem per finding, warnings included, and the count
// of documents and renders it checked:
//   - every document of a Bundle's base files (those discovery reads,
//     overlay patches aside) and of a control/ beside a Bundle is written in
//     the newest apiVersion and validates against its authoring view, and so
//     does every ruralz/ document of another file that parses
//     (checkDocuments);
//   - control/environments.yaml has no finding;
//   - every Bundle renders without --env and for each Environment of the
//     control/ beside it with no diagnostic but the warnings of what the
//     release does not serve, each problem "<Bundle root>: <diagnostic>", and
//     every runner reports what ruralz does (agreeAll). Without --env, one
//     whose root is in environmentOnly lacks its variables (RZ-CFG-010), and
//     nothing else;
//   - every overlays/<name>/ directory is selected by an Environment, so
//     some render checks it.
func checkExampleTree(t testing.TB, s *suite, dir string, environmentOnly func(root string) bool) (problems []string, documents, renders int) {
	t.Helper()
	roots := bundleRoots(t, dir)
	inBundle := func(rel string) bool {
		return slices.ContainsFunc(roots, func(r string) bool { return r == "." || strings.HasPrefix(rel, r+"/") })
	}
	controls := map[string]exampleDefinitions{}
	for _, root := range roots {
		control := exampleControl(root)
		if _, ok := controls[control]; !ok {
			read, ps := readExampleDefinitions(t, s, dir, control)
			controls[control], problems = read, append(problems, ps...)
		}
	}
	// Every configuration file outside the Bundles: control/ and the rest.
	err := fs.WalkDir(os.DirFS(dir), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && strings.HasPrefix(d.Name(), ".") {
				return fs.SkipDir
			}
			return nil
		}
		if _, ok := profile.FormatOf(d.Name()); !ok || strings.HasPrefix(d.Name(), ".") || inBundle(p) {
			return nil
		}
		control := slices.ContainsFunc(sortedKeys(controls), func(c string) bool { return strings.HasPrefix(p, c+"/") })
		ps, n := checkDocuments(t, dir, p, control)
		problems = append(problems, ps...)
		documents += n
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range roots {
		bundle, control := filepath.Join(dir, filepath.FromSlash(root)), controls[exampleControl(root)]
		b, err := s.cli.Parse(context.Background(), loaderSource(bundle))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range b.Files() {
			if f.Overlay != "" {
				continue
			}
			ps, n := checkDocuments(t, bundle, f.Path, true)
			for _, p := range ps {
				problems = append(problems, root+": "+p)
			}
			documents += n
		}
		for _, name := range b.Overlays() {
			if !control.selected[name] {
				problems = append(problems, fmt.Sprintf("%s: overlays/%s/ is selected by no Environment of %s/, so no render checks it", root, name, controlDir))
			}
		}
		for _, r := range append([]string{noEnv}, control.envs...) {
			renders++
			o, _, err := s.agreeAll(t, renderRun(bundle, control.file, r)).unserved()
			if err != nil {
				t.Fatal(err)
			}
			alone := r == noEnv && environmentOnly(root)
			if alone && !strings.Contains(string(o.text), missingVariable) {
				problems = append(problems, root+": renders without --env, and is said not to")
			}
			for _, line := range strings.Split(strings.TrimSuffix(string(o.text), "\n"), "\n") {
				if line != "" && (!alone || !strings.Contains(line, missingVariable)) {
					suffix := ""
					if r != noEnv {
						suffix = " [environment=" + r + "]"
					}
					problems = append(problems, root+": "+line+suffix)
				}
			}
		}
	}
	return problems, documents, renders
}

// missingVariable is what the text form of a diagnostic says of a variable
// that has neither a value nor a default.
const missingVariable = " error RZ-CFG-010 "

// TestExampleTree checks the examples/ tree (checkExampleTree): no
// problem, and some documents and renders checked.
func TestExampleTree(t *testing.T) {
	s := mustSuite(t)
	problems, documents, renders := checkExampleTree(t, s, s.path(examplesDir), environmentOnly)
	if documents == 0 || renders == 0 {
		t.Errorf("examples/ holds %d documents and %d renders, want some of each", documents, renders)
	}
	for _, p := range problems {
		t.Errorf("examples/: %s", p)
	}
}

// TestExampleDefinitions has Ruralz Control apply each control/ directory of
// examples/ as a commit that holds it does: without a finding, and with the
// Environments and Clusters of the document in force.
func TestExampleDefinitions(t *testing.T) {
	s := mustSuite(t)
	want := map[string][]string{
		exampleControl(shopBundle): {
			"Environment/prod", "Environment/staging",
			"Cluster/prod-eu-west in prod, eu-west-1", "Cluster/staging-eu-west in staging, eu-west-1",
		},
		// An Environment and a Cluster per Region, by the names of Figure 4.
		exampleControl(dividedQuotaBundle): {
			"Environment/prod-eu", "Environment/prod-us",
			"Cluster/prod-eu-west in prod-eu, eu-west-1", "Cluster/prod-us-east in prod-us, us-east-1",
		},
	}
	if got := exampleControls(t, s); !slices.Equal(got, sortedKeys(want)) {
		t.Fatalf("examples/ has the directories %q, want %q", got, sortedKeys(want))
	}
	for _, control := range sortedKeys(want) {
		t.Run(control, func(t *testing.T) {
			clk := clocktest.New(cliEpoch())
			store, b := s.control.open(controlCase{}, clk)
			files := map[string][]byte{}
			for name, data := range readTree(t, s.path(examplesDir+"/"+control)) {
				files[controlDir+"/"+name] = data
			}
			stand, err := defineFrom(t.Context(), b, store, clk, files)
			if err != nil || stand.Code != "" || len(stand.Diagnostics) > 0 || stand.InForce != stand.Source.Ref || stand.Promotion != "" {
				t.Fatalf("examples/%s stands as %+v, %v", control, stand, err)
			}
			var got []string
			var failed error
			if err := store.View(func(v controlstore.View) {
				environments, err := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
				clusters, errClusters := fleet.List[fleet.Cluster](v, fleet.BucketClusters, "")
				failed = errors.Join(err, errClusters)
				for _, e := range environments {
					got = append(got, "Environment/"+e.Name)
				}
				for _, c := range clusters {
					got = append(got, "Cluster/"+c.Name+" in "+c.Spec.Environment+", "+c.Spec.Region)
				}
			}); err != nil || failed != nil {
				t.Fatal(err, failed)
			}
			if !slices.Equal(got, want[control]) {
				t.Errorf("examples/%s defines %q, want %q", control, got, want[control])
			}
		})
	}
}

// writeFiles writes files (slash paths relative to root).
func writeFiles[T string | []byte](t testing.TB, root string, files map[string]T) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCheckExampleTree checks what checkExampleTree reports on an examples
// tree: nothing for a valid tree whose drafts, hidden files and overlay
// patches it must not validate as whole documents; and for each broken
// rule one problem: a schema finding in a document, a parse finding in
// control/, a schema finding in control/, a finding in a render, named
// by its Environment, a warning, an overlay no Environment selects, and a
// variable without a default, but for a Bundle that is to have one. A Bundle
// below a directory has the Environments of the control/ beside it. A file
// outside every Bundle and control/ that does not parse is left out.
func TestCheckExampleTree(t *testing.T) {
	s := mustSuite(t)
	base := map[string]string{
		"b/ruralz.yaml": "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  listeners:\n" +
			"    - name: http\n      protocol: http\n      port: ${PORT:-8080}\n",
		"b/upstreams.yaml": "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  protocol: http\n" +
			"  endpoints:\n    - address: \"orders.shop.svc:8080\"\n",
		"b/routes.yaml": "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata:\n  name: orders\nspec:\n  match:\n    path: {prefix: /orders}\n" +
			"  upstreams:\n    - name: orders\n",
		"b/overlays/env1/patch.yaml": "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata:\n  name: orders\nspec:\n  timeout: 2s\n",
		"b/.ruralzignore":            "drafts/\n",
		"b/drafts/x.yaml":            "kind: [broken\n",
		"b/.hidden.yaml":             "kind: [broken\n",
		"control/environments.yaml":  "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata:\n  name: env1\nspec:\n  variables:\n    PORT: \"8081\"\n",
		"control/clusters.yaml":      "apiVersion: ruralz/v1beta1\nkind: Cluster\nmetadata:\n  name: c1\nspec:\n  environment: env1\n",
		"other/compose.yaml":         "x: &anchor 1\n",
	}
	for _, tc := range []struct {
		name    string
		changes map[string]string
		want    []string
	}{
		{"valid", nil, nil},
		{
			"document schema",
			map[string]string{"b/routes.yaml": base["b/routes.yaml"] + "  timout: 1s\n"},
			[]string{
				`b: routes.yaml:10:3 error RZ-CFG-006 Route/orders spec.timout: unknown field "timout" (did you mean "timeout"?)`,
				`b: routes.yaml:10:3 error RZ-CFG-006 Route/orders spec.timout: unknown field "timout" (did you mean "timeout"?)`,
				`b: routes.yaml:10:3 error RZ-CFG-006 Route/orders spec.timout: unknown field "timout" (did you mean "timeout"?) [environment=env1]`,
			},
		},
		{
			"control parse",
			map[string]string{"control/clusters.yaml": "a: &x 1\n"},
			[]string{"control/clusters.yaml:1:4 error RZ-CFG-003: anchors are not allowed (&x)"},
		},
		{
			"control in another apiVersion",
			map[string]string{"control/clusters.yaml": strings.Replace(base["control/clusters.yaml"], convert.Default().Newest(), standInAPIVersion, 1)},
			[]string{"control/clusters.yaml: Cluster/c1 is written in " + standInAPIVersion + ", not in " + convert.Default().Newest() + ", the newest apiVersion that the release serves"},
		},
		{
			"control schema",
			map[string]string{"control/clusters.yaml": base["control/clusters.yaml"] + "  regoin: eu\n"},
			[]string{`control/clusters.yaml:7:3 error RZ-CFG-006 Cluster/c1 spec.regoin: unknown field "regoin" (did you mean "region"?)`},
		},
		{
			"render",
			map[string]string{"b/routes.yaml": strings.Replace(base["b/routes.yaml"], "- name: orders", "- name: ordrs", 1)},
			[]string{
				`b: routes.yaml:9:13 error RZ-CFG-009 Route/orders spec.upstreams[name=ordrs].name: Upstream "ordrs" not found (did you mean "orders"?)`,
				`b: routes.yaml:9:13 error RZ-CFG-009 Route/orders spec.upstreams[name=ordrs].name: Upstream "ordrs" not found (did you mean "orders"?) [environment=env1]`,
			},
		},
		{
			"warning",
			map[string]string{"b/routes.yaml": strings.Replace(base["b/routes.yaml"], "prefix: /orders", `prefix: "/${API_TOKEN:-x}"`, 1)},
			[]string{
				`b: routes.yaml:7:20 warning RZ-CFG-013 Route/orders spec.match.path.prefix: variable "API_TOKEN" looks like a secret (use a secretRef with provider: env instead of substitution)`,
				`b: routes.yaml:7:20 warning RZ-CFG-013 Route/orders spec.match.path.prefix: variable "API_TOKEN" looks like a secret (use a secretRef with provider: env instead of substitution) [environment=env1]`,
			},
		},
		{
			"overlay no Environment selects",
			map[string]string{"b/overlays/qa/patch.yaml": base["b/overlays/env1/patch.yaml"]},
			[]string{"b: overlays/qa/ is selected by no Environment of control/, so no render checks it"},
		},
		{
			"variable without a default",
			map[string]string{"b/ruralz.yaml": strings.Replace(base["b/ruralz.yaml"], ":-8080", "", 1)},
			[]string{`b: ruralz.yaml:9:13 error RZ-CFG-010 Gateway/edge spec.listeners[name=http].port: variable "PORT" is not defined and has no default`},
		},
		{
			"below a directory, without a default",
			map[string]string{
				"x/alone/ruralz.yaml": strings.Replace(base["b/ruralz.yaml"], ":-8080", "", 1),
				// env1 is an Environment of the other Bundle alone.
				"x/alone/overlays/env1/patch.yaml": "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  admin:\n    port: 9901\n",
				"x/control/environments.yaml":      strings.Replace(base["control/environments.yaml"], "env1", "env2", 1),
				"x/control/more/clusters.yaml":     "a: &x 1\n",
			},
			[]string{
				"x/control/more/clusters.yaml:1:4 error RZ-CFG-003: anchors are not allowed (&x)",
				"x/alone: overlays/env1/ is selected by no Environment of control/, so no render checks it",
			},
		},
		{
			"below a directory, with a default",
			map[string]string{"x/alone/ruralz.yaml": base["b/ruralz.yaml"]},
			[]string{"x/alone: renders without --env, and is said not to"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := maps.Clone(base)
			maps.Copy(files, tc.changes)
			dir := t.TempDir()
			writeFiles(t, dir, files)
			problems, documents, renders := checkExampleTree(t, s, dir, func(root string) bool { return root == "x/alone" })
			// Each Bundle renders without --env and for the one Environment
			// beside it, where there is one.
			want := 2
			if _, ok := files["x/alone/ruralz.yaml"]; ok {
				want++
			}
			if _, ok := files["x/control/environments.yaml"]; ok {
				want++
			}
			if renders != want || documents == 0 {
				t.Errorf("checked %d documents and %d renders, want some and %d", documents, renders, want)
			}
			if !slices.Equal(problems, tc.want) {
				t.Errorf("problems =\n%s\nwant\n%s", strings.Join(problems, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// exampleRenders renders the Bundle x of examples/ without --env, unless it
// renders for an Environment alone (environmentOnly), and for each Environment
// of the control/ directory beside it through the CLI's pipeline, by render
// name, failing t on any diagnostic but a warning of what the release does not
// serve.
func exampleRenders(t testing.TB, s *suite, x string) map[string]*pipeline.Result {
	t.Helper()
	envFile := s.exampleEnvironments(x)
	out := map[string]*pipeline.Result{}
	for _, r := range s.renders(t, envFile) {
		if r == noEnv && environmentOnly(x) {
			continue
		}
		req := requestOf(renderRun(s.path(examplesDir+"/"+x), envFile, r))
		res, err := s.cli.Run(context.Background(), req)
		if err != nil {
			t.Fatalf("examples/%s, render %s: %v", x, r, err)
		}
		if ds := slices.DeleteFunc(slices.Clone(res.Diagnostics), isUnserved); len(ds) > 0 || res.Validated == nil {
			t.Fatalf("examples/%s, render %s:\n%s", x, r, texts(res.Diagnostics))
		}
		out[r] = res
	}
	return out
}

// nodeAt returns the text of the node at p in the resource kind/name of
// res, or "<absent>" when there is none.
func nodeAt(t testing.TB, res *pipeline.Result, kind v1alpha1.Kind, name string, p ...diag.PathElem) string {
	t.Helper()
	r, ok := res.Validated.Bundle.Get(hub.ID{Kind: kind, Name: name})
	if !ok {
		t.Fatalf("no %s/%s", kind, name)
	}
	n, ok := r.Tree.At(p)
	if !ok {
		return "<absent>"
	}
	return n.Text
}

// distinctRevisions fails t when two renders hold one Revision: each
// Environment renders its own (configuration model "Environment").
func distinctRevisions(t *testing.T, renders map[string]*pipeline.Result) {
	t.Helper()
	digests := map[string]string{}
	for _, r := range sortedKeys(renders) {
		d := renders[r].Validated.Revision.Digest.String()
		if other, dup := digests[d]; dup {
			t.Errorf("renders %q and %q hold one Revision %s", other, r, d)
		}
		digests[d] = r
	}
}

// attached reports whether some Route's effective chain runs Policy name.
func attached(res *pipeline.Result, name string) bool {
	for _, c := range res.Validated.Chains {
		for _, es := range c.Client {
			if slices.ContainsFunc(es, func(e hub.Entry) bool { return e.Policy == name }) {
				return true
			}
		}
		for _, l := range c.Legs {
			for _, es := range l.Phases {
				if slices.ContainsFunc(es, func(e hub.Entry) bool { return e.Policy == name }) {
					return true
				}
			}
		}
	}
	return false
}

// TestShopBundleRenders checks what each render of the example Bundle
// holds, as its comments state (configuration model "Complete annotated
// example Bundle"): the OTLP endpoint is the Environment's variable, and
// without --env the default that "keeps local runs working";
// overlays/prod/scale.yaml replaces the retry attempts and the breaker's
// consecutiveFailures and keeps the other retry and breaker fields, and
// merges the secondary candidate in place ("position kept");
// overlays/staging/models.yaml "removes the fallback candidate in
// staging"; semantic-cache-support stays attached nowhere; and each
// Environment renders its own Revision.
func TestShopBundleRenders(t *testing.T) {
	s := mustSuite(t)
	renders := exampleRenders(t, s, shopBundle)
	if got := sortedKeys(renders); !slices.Equal(got, []string{noEnv, "prod", "staging"}) {
		t.Fatalf("renders = %q, want without --env, prod and staging", got)
	}
	f, k := diag.Field, diag.Keyed
	for _, tc := range []struct {
		env, endpoint, attempts, failures, secondaryWhen string
		candidates                                       []string
	}{
		{noEnv, "https://otel-collector:4317", "2", "5", "ai.estimatedInputTokens < 100000", []string{"primary", "secondary"}},
		{"staging", "https://otel-collector.observability:4317", "2", "5", "<absent>", []string{"primary"}},
		{"prod", "https://otel-collector.observability:4317", "3", "10", "ai.estimatedInputTokens < 50000", []string{"primary", "secondary"}},
	} {
		res := renders[tc.env]
		checkOrdersRender(t, res, tc.env, tc.endpoint, tc.attempts, tc.failures)
		if got := nodeAt(t, res, v1alpha1.KindAIModel, "support-chat", f("spec"), f("candidates"), k("name", "secondary"), f("when")); got != tc.secondaryWhen {
			t.Errorf("render %s: secondary candidate when = %q, want %q", tc.env, got, tc.secondaryWhen)
		}
		model, _ := res.Validated.Bundle.Get(hub.ID{Kind: v1alpha1.KindAIModel, Name: "support-chat"})
		var names []string
		if list, ok := model.Tree.At(diag.Path{f("spec"), f("candidates")}); ok {
			for _, c := range list.Items {
				if n, ok := c.Get("name"); ok {
					names = append(names, n.Text)
				}
			}
		}
		if !slices.Equal(names, tc.candidates) {
			t.Errorf("render %s: AIModel support-chat candidates = %q, want %q", tc.env, names, tc.candidates)
		}
		if _, ok := res.Validated.Bundle.Policy("semantic-cache-support"); !ok {
			t.Errorf("render %s: no Policy semantic-cache-support", tc.env)
		}
		if attached(res, "semantic-cache-support") {
			t.Errorf("render %s: semantic-cache-support is attached, want nowhere", tc.env)
		}
	}
	distinctRevisions(t, renders)
}

// checkOrdersRender checks the Gateway edge OTLP endpoint and the Upstream
// orders retry and breaker fields of one render of the shop-bundle or the
// shop-rest-bundle, which share both: the endpoint and the fields the prod
// overlay replaces take the values given, and every other field shown
// keeps its base value.
func checkOrdersRender(t *testing.T, res *pipeline.Result, env, endpoint, attempts, failures string) {
	t.Helper()
	f := diag.Field
	for _, c := range []struct{ got, want, what string }{
		{nodeAt(t, res, v1alpha1.KindGateway, "edge", f("spec"), f("telemetry"), f("otlp"), f("endpoint")), endpoint, "Gateway edge OTLP endpoint"},
		{nodeAt(t, res, v1alpha1.KindUpstream, "orders", f("spec"), f("retries"), f("attempts")), attempts, "Upstream orders retries.attempts"},
		{nodeAt(t, res, v1alpha1.KindUpstream, "orders", f("spec"), f("retries"), f("perTryTimeout")), "1s", "Upstream orders retries.perTryTimeout"},
		{
			nodeAt(t, res, v1alpha1.KindUpstream, "orders", f("spec"), f("retries"), f("retryOn")),
			`error != null ? error.kind in ["connect", "reset"] : response.status == 503`, "Upstream orders retries.retryOn",
		},
		{nodeAt(t, res, v1alpha1.KindUpstream, "orders", f("spec"), f("circuitBreaker"), f("consecutiveFailures")), failures, "Upstream orders circuitBreaker.consecutiveFailures"},
		{nodeAt(t, res, v1alpha1.KindUpstream, "orders", f("spec"), f("circuitBreaker"), f("openDuration")), "30s", "Upstream orders circuitBreaker.openDuration"},
	} {
		if c.got != c.want {
			t.Errorf("render %s: %s = %q, want %q", env, c.what, c.got, c.want)
		}
	}
}

// TestShopRestBundleRenders checks each render of the REST example Bundle
// (configuration model "REST example Bundle"): the OTLP endpoint is the
// Environment's variable or the default without --env, prod applies the
// orders patch and keeps the other retry and breaker fields, staging has
// no overlay, and each Environment renders its own Revision.
func TestShopRestBundleRenders(t *testing.T) {
	s := mustSuite(t)
	renders := exampleRenders(t, s, shopRestBundle)
	if got := sortedKeys(renders); !slices.Equal(got, []string{noEnv, "prod", "staging"}) {
		t.Fatalf("renders = %q, want without --env, prod and staging", got)
	}
	for _, tc := range []struct{ env, endpoint, attempts, failures string }{
		{noEnv, "https://otel-collector:4317", "2", "5"},
		{"staging", "https://otel-collector.observability:4317", "2", "5"},
		{"prod", "https://otel-collector.observability:4317", "3", "10"},
	} {
		checkOrdersRender(t, renders[tc.env], tc.env, tc.endpoint, tc.attempts, tc.failures)
	}
	distinctRevisions(t, renders)
}

// chainRows returns the Phase, Leg, Policy and From of the rows render
// --effective prints for a Route (pipeline.Pipeline.Effective).
func chainRows(t testing.TB, s *suite, res *pipeline.Result, route string) [][4]string {
	t.Helper()
	rows, err := s.cli.Effective(res, route)
	if err != nil {
		t.Fatalf("effective chain of %s: %v", route, err)
	}
	var out [][4]string
	for _, r := range rows {
		out = append(out, [4]string{r.Phase, r.Leg, r.Policy, r.From})
	}
	return out
}

// TestShopBundleWorkedExample checks the configuration model's "Worked
// example" against examples/shop-bundle: the effective chain of
// orders-summary is the table's Phase, Leg, Policy and From columns, row
// for row, over the legs orders and inventory; on support-chat
// apikey-partner replaces jwt-default in slot auth; cart-grpc excludes
// cors-default.
func TestShopBundleWorkedExample(t *testing.T) {
	s := mustSuite(t)
	res := exampleRenders(t, s, shopBundle)[noEnv]
	if got, want := chainRows(t, s, res, "orders-summary"), chainTable(t, s, configModelDoc, "### Worked example"); !slices.Equal(got, want) {
		t.Errorf("orders-summary rows =\n%q\nwant the document's\n%q", got, want)
	}
	var legs []string
	for _, leg := range res.Validated.Chains["orders-summary"].Legs {
		legs = append(legs, leg.Upstream)
	}
	if !slices.Equal(legs, []string{"orders", "inventory"}) {
		t.Errorf("orders-summary legs = %q, want [orders inventory]", legs)
	}
	for _, tc := range []struct {
		route string
		want  []hub.Removed
	}{
		{"support-chat", []hub.Removed{{Policy: "jwt-default", Slot: "auth", By: "apikey-partner", Reason: hub.Replaced}}},
		{"cart-grpc", []hub.Removed{{Policy: "cors-default", Slot: "cors", Reason: hub.Excluded}}},
	} {
		c := res.Validated.Chains[tc.route]
		if c == nil {
			t.Errorf("no chain for %s", tc.route)
			continue
		}
		if !slices.Equal(c.Removed, tc.want) {
			t.Errorf("%s removed = %+v, want %+v", tc.route, c.Removed, tc.want)
		}
	}
}

// TestShopRestBundleChains checks the effective chains the REST example
// Bundle section states: orders-summary runs the Worked example chain
// without geo-block-default, and partner-orders runs the section's table,
// row for row.
func TestShopRestBundleChains(t *testing.T) {
	s := mustSuite(t)
	res := exampleRenders(t, s, shopRestBundle)[noEnv]
	var want [][4]string
	for _, r := range chainTable(t, s, configModelDoc, "### Worked example") {
		if r[2] != "geo-block-default" {
			want = append(want, r)
		}
	}
	if got := chainRows(t, s, res, "orders-summary"); !slices.Equal(got, want) {
		t.Errorf("orders-summary rows =\n%q\nwant the Worked example without geo-block-default\n%q", got, want)
	}
	if got, want := chainRows(t, s, res, "partner-orders"), chainTable(t, s, configModelDoc, "## REST example Bundle"); !slices.Equal(got, want) {
		t.Errorf("partner-orders rows =\n%q\nwant the document's\n%q", got, want)
	}
}

// examplesWith returns a copy of examples/ in a temporary directory with
// each change applied: in file, old replaced once by repl, or the file
// removed when old and repl are both empty.
func examplesWith(t *testing.T, s *suite, changes ...[3]string) string {
	t.Helper()
	files := readTree(t, s.path(examplesDir))
	for _, c := range changes {
		data, ok := files[c[0]]
		switch {
		case !ok:
			t.Fatalf("examples/%s does not exist", c[0])
		case c[1] == "" && c[2] == "":
			delete(files, c[0])
		case !bytes.Contains(data, []byte(c[1])):
			t.Fatalf("examples/%s does not hold %q", c[0], c[1])
		default:
			files[c[0]] = bytes.Replace(data, []byte(c[1]), []byte(c[2]), 1)
		}
	}
	dir := t.TempDir()
	for name, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestShopBundleIgnoreFile checks the shop-bundle's .ruralzignore
// (configuration model "Complete annotated example Bundle"): discovery
// leaves out the draft Route and the sample response, which both exist,
// and each pattern is what keeps its file out: without the pattern,
// discovery reads the file and the render fails there.
func TestShopBundleIgnoreFile(t *testing.T) {
	s := mustSuite(t)
	discovered := func(dir string) []string {
		t.Helper()
		b, err := s.cli.Parse(context.Background(), loaderSource(dir))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, f := range b.Files() {
			out = append(out, f.Path)
		}
		return out
	}
	base := discovered(s.path(examplesDir + "/" + shopBundle))
	for _, tc := range []struct{ pattern, file string }{
		{"*.draft.yaml\n", "routes/orders-history.draft.yaml"},
		{"samples/\n", "samples/orders-summary.json"},
	} {
		if _, err := os.Stat(s.path(examplesDir + "/" + shopBundle + "/" + tc.file)); err != nil {
			t.Errorf("examples/%s/%s: %v", shopBundle, tc.file, err)
		}
		if slices.Contains(base, tc.file) {
			t.Errorf("discovery reads %s", tc.file)
		}
		dir := filepath.Join(examplesWith(t, s, [3]string{shopBundle + "/.ruralzignore", tc.pattern, ""}), shopBundle)
		if !slices.Contains(discovered(dir), tc.file) {
			t.Errorf("without %q, discovery does not read %s", tc.pattern, tc.file)
		}
		res, err := s.cli.Run(context.Background(), requestOf(run{bundle: dir}))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(res.Diagnostics, func(d diag.Diagnostic) bool { return d.File == tc.file && d.Severity == diag.SeverityError }) {
			t.Errorf("without %q, no error at %s; diagnostics:\n%s", tc.pattern, tc.file, texts(res.Diagnostics))
		}
		if o := s.agreeAll(t, run{bundle: dir}); string(o.text) != texts(res.Diagnostics) {
			t.Errorf("without %q, ruralz reports\n%s\nits pipeline\n%s", tc.pattern, o.text, texts(res.Diagnostics))
		}
	}
}

// secretProblems lists the secretRef uses of a Revision outside the limits
// the REST example Bundle keeps (configuration model "REST example Bundle"
// and "secretRef"), each as "<Kind>/<name> <path>: <reason>": a provider
// other than env and file, an env name other than RURALZ_STATE_STORE_URL
// and RURALZ_SECRET_*, or a file name outside the default
// RURALZ_SECRET_ROOT, /etc/ruralz.
func secretProblems(res *pipeline.Result) []string {
	var out []string
	for _, u := range res.Validated.Secrets {
		at := fmt.Sprintf("%s/%s %s", u.Resource.Kind, u.Resource.Name, u.Path)
		switch ref := u.Ref; ref.Provider {
		case v1alpha1.SecretProviderEnv:
			if ref.Name != "RURALZ_STATE_STORE_URL" && !strings.HasPrefix(ref.Name, "RURALZ_SECRET_") {
				out = append(out, fmt.Sprintf("%s: env name %s is not RURALZ_STATE_STORE_URL or RURALZ_SECRET_*", at, ref.Name))
			}
		case v1alpha1.SecretProviderFile:
			if !strings.HasPrefix(ref.Name, "/etc/ruralz/") {
				out = append(out, fmt.Sprintf("%s: file %s is outside /etc/ruralz", at, ref.Name))
			}
		default:
			out = append(out, fmt.Sprintf("%s: provider %s is neither env nor file", at, ref.Provider))
		}
	}
	slices.Sort(out)
	return out
}

// TestExampleBundlesServed checks that a Node serves both example Bundles in
// every render: the Node's serve check (compile.Serve) refuses nothing, and
// every secretRef of the REST example keeps that Bundle's limits
// (secretProblems). Neither check is vacuous: a Node of M2 refuses the Policies
// of the shop-bundle that came later, and its kubernetes secretRefs are found.
func TestExampleBundlesServed(t *testing.T) {
	s := mustSuite(t)
	for _, bundle := range []string{shopRestBundle, shopBundle} {
		renders := exampleRenders(t, s, bundle)
		for _, r := range sortedKeys(renders) {
			res := renders[r]
			ds, err := compile.Serve(s.node, res.Validated, res.Files)
			if err != nil {
				t.Fatal(err)
			}
			if len(ds) > 0 {
				t.Errorf("%s, render %s: a Node refuses\n%s", bundle, r, texts(ds))
			}
			if ps := secretProblems(res); bundle == shopRestBundle && len(ps) > 0 {
				t.Errorf("%s, render %s: secretRefs outside the Bundle's limits\n%s", bundle, r, strings.Join(ps, "\n"))
			}
		}
	}
	older, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: s.cel,
		Registry: registry.NewFor(milestone.Serving{Release: 2}),
	})
	if err != nil {
		t.Fatal(err)
	}
	shop := exampleRenders(t, s, shopBundle)[noEnv]
	ds, err := compile.Serve(older, shop.Validated, shop.Files)
	if err != nil {
		t.Fatal(err)
	}
	wantServe := []string{
		`policies/common.yaml:65:9 error RZ-CFG-040 Policy/token-budget-partner spec.type: Policy type "ai.token-budget" is not served by this release (Planned (M3: AI gateway))`,
		`policies/common.yaml:75:9 error RZ-CFG-040 Policy/semantic-cache-support spec.type: Policy type "ai.semantic-cache" is not served by this release (Planned (M3: AI gateway))`,
	}
	if got := strings.Split(strings.TrimSuffix(texts(ds), "\n"), "\n"); !slices.Equal(got, wantServe) {
		t.Errorf("the serve check of the shop-bundle on a Node of M2 =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantServe, "\n"))
	}
	wantSecrets := []string{
		"AIProvider/anthropic-prod spec.credentials.apiKey: provider kubernetes is neither env nor file",
		"AIProvider/openai-prod spec.credentials.apiKey: provider kubernetes is neither env nor file",
		"Policy/upstream-oauth spec.config.clientSecret: provider kubernetes is neither env nor file",
	}
	if got := secretProblems(shop); !slices.Equal(got, wantSecrets) {
		t.Errorf("secretProblems(shop-bundle) =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(wantSecrets, "\n"))
	}
}

// TestProtocolBundlesServed checks that a Node of the release and one which serves
// the milestone in progress serve the Bundles of agent traffic, of model traffic, of
// transcoding, of a federated graph, of events and of a divided Quota in every render,
// with secretRefs that need no Kubernetes.
func TestProtocolBundlesServed(t *testing.T) {
	s := mustSuite(t)
	preview, err := pipeline.New(pipeline.Options{
		Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), Pinned: checks.Pinned(), GRPCMethods: checks.GRPCMethods(), CEL: s.cel,
		Registry: registry.NewFor(milestone.Preview()),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		bundle string
		nodes  []*pipeline.Pipeline
	}{
		{mcpGatewayBundle, []*pipeline.Pipeline{s.node, preview}},
		{a2aBundle, []*pipeline.Pipeline{s.node, preview}},
		{mcpServerBundle, []*pipeline.Pipeline{s.node, preview}},
		{modelComparisonBundle, []*pipeline.Pipeline{s.node, preview}},
		{transcodingBundle, []*pipeline.Pipeline{s.node, preview}},
		{graphQLBundle, []*pipeline.Pipeline{s.node, preview}},
		{eventsBundle, []*pipeline.Pipeline{s.node, preview}},
		{dividedQuotaBundle, []*pipeline.Pipeline{s.node, preview}},
	} {
		renders := exampleRenders(t, s, tc.bundle)
		for _, r := range sortedKeys(renders) {
			res := renders[r]
			for _, node := range tc.nodes {
				ds, err := compile.Serve(node, res.Validated, res.Files)
				if err != nil {
					t.Fatal(err)
				}
				if len(ds) > 0 {
					t.Errorf("%s, render %s: a Node refuses\n%s", tc.bundle, r, texts(ds))
				}
			}
			if ps := secretProblems(res); len(ps) > 0 {
				t.Errorf("%s, render %s: secretRefs outside the limits of an example\n%s", tc.bundle, r, strings.Join(ps, "\n"))
			}
		}
	}
}

// TestExampleProtos checks that the .proto texts of the transcoding Bundle are the
// sources of the descriptor sets that it pins: each set holds the file that its text
// compiles to.
func TestExampleProtos(t *testing.T) {
	s := mustSuite(t)
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(s.path(examplesDir + "/" + transcodingBundle + "/protos/" + name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	fileOf := func(set []byte, name string) *descriptorpb.FileDescriptorProto {
		t.Helper()
		var files descriptorpb.FileDescriptorSet
		if err := proto.Unmarshal(set, &files); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(files.GetFile(), func(f *descriptorpb.FileDescriptorProto) bool { return f.GetName() == name })
		if i < 0 {
			t.Fatalf("the set holds no %s", name)
		}
		return files.GetFile()[i]
	}
	for _, name := range []string{"cart", "inventory"} {
		source := "shop/" + name + "/v1/" + name + ".proto"
		got := fileOf(read(name+".binpb"), source)
		want := fileOf(descriptortest.Compile(t, descriptortest.Source{Name: source, Text: string(read(source))}), source)
		if !proto.Equal(got, want) {
			t.Errorf("%s.binpb holds\n%s\nand its text compiles to\n%s", name, prototext.Format(got), prototext.Format(want))
		}
	}
}

// TestShopBundleDiagnostics checks the configuration model's "Diagnostics
// and source map" against examples/shop-bundle: with the mistake each
// documented diagnostic describes (the stock step's upstream misspelled
// inventroy; cart-grpc excluding ratelimit-global, which "fails with
// RZ-CFG-019"), the render without --env reports exactly that diagnostic
// beside the warnings of what the release does not serve, in its text form,
// and the RZ-CFG-009 one also in its JSON form.
func TestShopBundleDiagnostics(t *testing.T) {
	s := mustSuite(t)
	var lines []string
	if blocks := blocksOf(t, s, "### Diagnostics and source map", "text"); len(blocks) == 1 {
		lines = strings.Split(strings.TrimSuffix(blocks[0], "\n"), "\n")
	}
	jsonForm := ""
	if blocks := blocksOf(t, s, "### Diagnostics and source map", "json"); len(blocks) == 1 {
		jsonForm = blocks[0]
	}
	mistakes := [][3]string{
		{shopBundle + "/routes/orders-summary.yaml", "upstream: inventory\n", "upstream: inventroy\n"},
		{shopBundle + "/routes/cart-grpc.yaml", "- name: cors-default", "- name: ratelimit-global"},
	}
	if len(lines) != len(mistakes) || jsonForm == "" {
		t.Fatalf("the section has %d text lines and JSON %q, want %d lines and one JSON object", len(lines), jsonForm, len(mistakes))
	}
	for i, m := range mistakes {
		o, _, err := s.agreeAll(t, run{bundle: filepath.Join(examplesWith(t, s, m), shopBundle)}).unserved()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(o.text)); got != lines[i] {
			t.Errorf("with %s in %s, diagnostics =\n%s\nwant the document's\n%s", m[2], m[0], got, lines[i])
		}
		if i != 0 {
			continue
		}
		var got []any
		var want any
		if err := json.Unmarshal(o.json, &got); err != nil || len(got) != 1 {
			t.Fatalf("JSON form %s: %v", o.json, err)
		}
		if err := json.Unmarshal([]byte(jsonForm), &want); err != nil {
			t.Fatalf("the document's JSON: %v", err)
		}
		if !reflect.DeepEqual(got[0], want) {
			t.Errorf("JSON form = %s\nwant the document's %s", o.json, jsonForm)
		}
	}
}
