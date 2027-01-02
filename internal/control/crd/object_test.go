// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package crd

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/render"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/kube"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/testkit/versions"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// testTime is when every test starts.
func testTime() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

func TestEntryIsTheBundleFormOfItsObject(t *testing.T) {
	// The group changes, and of the metadata the name, labels and
	// annotations stay; every number keeps the text the API server sent. The
	// version is the hub's, whichever one the object was read in.
	e := newEntry(v1alpha1.KindRoute, kube.Object{
		Name: "orders", Version: "12", Generation: 3, Labels: map[string]string{"team": "a&b"}, Annotations: map[string]string{"note": "${HOST}"},
		Spec: []byte(`{"timeouts":{"request":"5s"},"weight":9007199254740993}`), Created: testTime(),
		Changes: []kube.Change{{Manager: "kubectl", Time: testTime()}}, Conditions: []kube.Condition{{Type: typeAccepted}},
	})
	want := `{"apiVersion":"` + v1alpha1.APIVersion + `","kind":"Route","metadata":{"annotations":{"note":"${HOST}"},"labels":{"team":"a\u0026b"},"name":"orders"},` +
		`"spec":{"timeouts":{"request":"5s"},"weight":9007199254740993}}`
	if string(e.text) != want {
		t.Errorf("text\n%s\nwant\n%s", e.text, want)
	}
	if e.id.Kind != "Route" || e.id.Name != "orders" || e.path() != "routes/orders.json" {
		t.Errorf("entry is %v at %s", e.id, e.path())
	}
	if o := e.obj; o.Labels != nil || o.Annotations != nil || o.Spec != nil || o.Version != "12" || o.Generation != 3 || len(o.Changes) != 1 || len(o.Conditions) != 1 {
		t.Errorf("the entry keeps %+v, want what identifies the state and no content twice", o)
	}

	bare := newEntry(v1alpha1.KindConsumer, kube.Object{Name: "ana"})
	if want := `{"apiVersion":"` + v1alpha1.APIVersion + `","kind":"Consumer","metadata":{"name":"ana"}}`; string(bare.text) != want {
		t.Errorf("an object without a spec is %s, want %s", bare.text, want)
	}
}

func TestEntrySumIsTheResources(t *testing.T) {
	// The sum says whether two objects are one resource: neither what the
	// API server sets nor the order of members moves it, all else does.
	base := kube.Object{Name: "orders", Labels: map[string]string{"a": "1"}, Spec: []byte(`{"x":1.0,"y":[1,2]}`)}
	sum := newEntry(v1alpha1.KindRoute, base).sum
	for _, tc := range []struct {
		name string
		kind v1alpha1.Kind
		edit func(*kube.Object)
		same bool
	}{
		{"versions, changes and conditions", v1alpha1.KindRoute, func(o *kube.Object) {
			o.Version, o.Generation, o.Created = "9", 4, testTime()
			o.Changes, o.Conditions = []kube.Change{{Manager: "x"}}, []kube.Condition{{Type: typeAccepted}}
		}, true},
		{"member order and number form", v1alpha1.KindRoute, func(o *kube.Object) { o.Spec = []byte(`{"y":[1,2],"x":1}`) }, true},
		{"spec", v1alpha1.KindRoute, func(o *kube.Object) { o.Spec = []byte(`{"x":1,"y":[2,1]}`) }, false},
		{"label", v1alpha1.KindRoute, func(o *kube.Object) { o.Labels = map[string]string{"a": "2"} }, false},
		{"annotation", v1alpha1.KindRoute, func(o *kube.Object) { o.Annotations = map[string]string{"a": "1"} }, false},
		{"name", v1alpha1.KindRoute, func(o *kube.Object) { o.Name = "order" }, false},
		{"kind", v1alpha1.KindUpstream, func(*kube.Object) {}, false},
	} {
		o := base
		tc.edit(&o)
		if got := newEntry(tc.kind, o).sum == sum; got != tc.same {
			t.Errorf("%s: same resource %v, want %v", tc.name, got, tc.same)
		}
	}

	// What no Revision can hold still has a sum of its own.
	deep := func(n int) kube.Object {
		return kube.Object{Name: "deep", Spec: []byte(strings.Repeat(`{"a":`, n) + "1" + strings.Repeat("}", n))}
	}
	if a, b := newEntry(v1alpha1.KindPolicy, deep(100)), newEntry(v1alpha1.KindPolicy, deep(101)); a.sum == b.sum || a.sum != newEntry(v1alpha1.KindPolicy, deep(100)).sum {
		t.Error("objects nested too deep are not told apart by their text")
	}
}

func TestNullIsReadAsAuthored(t *testing.T) {
	// A server-side apply can leave null in a map, in a list with a key and
	// in the whole spec, which no Bundle holds and which means none. What the
	// definitions store without a schema keeps its nulls, for the pipeline to
	// refuse or for a Plugin whose content they are.
	for _, tc := range []struct {
		name       string
		kind       v1alpha1.Kind
		spec, want string
	}{
		{"a list with a key", v1alpha1.KindRoute, `{"redirect":{"path":"/n"},"upstreams":null}`, `{"redirect":{"path":"/n"}}`},
		{"such lists in an object", v1alpha1.KindAIProvider, `{"pricing":{"currency":"USD","models":null,"serverTools":null}}`, `{"pricing":{"currency":"USD"}}`},
		{"a map", v1alpha1.KindEnvironment, `{"promotion":{"from":"staging"},"variables":null}`, `{"promotion":{"from":"staging"}}`},
		{
			"a map in the entries of a list", v1alpha1.KindRoute,
			`{"composition":{"steps":[{"name":"a","rename":null},{"name":"b","rename":{"x":"y"}}]}}`, `{"composition":{"steps":[{"name":"a"},{"name":"b","rename":{"x":"y"}}]}}`,
		},
		{"the whole spec", v1alpha1.KindEnvironment, `null`, `{}`},
		{"the config of a Policy", v1alpha1.KindPolicy, `{"config":{"request":{"set":null}},"type":"headers"}`, ""},
		{"the config of a Plugin's Policy", v1alpha1.KindPolicy, `{"config":{"tenant":null},"plugin":"tenancy","type":"plugin"}`, ""},
		{"a field beside the config", v1alpha1.KindPolicy, `{"config":{"tenant":null},"type":"plugin","when":null}`, `{"config":{"tenant":null},"type":"plugin"}`},
		{"the schema of a Plugin", v1alpha1.KindPlugin, `{"configSchema":{"properties":{"tenant":{"const":null}}},"image":"r.example/a:1"}`, ""},
		{"a field with such a name in another kind", v1alpha1.KindRoute, `{"config":null,"configSchema":{"a":null}}`, `{"configSchema":{}}`},
		{"an entry of a list", v1alpha1.KindGateway, `{"listeners":[null]}`, ""},
		{"the word in a text", v1alpha1.KindUpstream, `{"retries":{"retryOn":"error != null"}}`, ""},
		{"numbers as they are", v1alpha1.KindUpstream, `{"policies":null,"weight":9007199254740993,"x":1.0,"y":1e2}`, `{"weight":9007199254740993,"x":1.0,"y":1e2}`},
		{"no JSON", v1alpha1.KindRoute, `{"upstreams":null`, ""},
		{"JSON and something after it", v1alpha1.KindRoute, `{"upstreams":null} {}`, ""},
		{"no object", v1alpha1.KindRoute, `[{"upstreams":null}]`, ""},
		{"no spec", v1alpha1.KindRoute, ``, ""},
	} {
		want := tc.want
		if want == "" {
			want = tc.spec
		}
		if got := string(authored(tc.kind, []byte(tc.spec))); got != want {
			t.Errorf("%s: %s is read as %s, want %s", tc.name, tc.spec, got, want)
		}
	}
}

func TestEntryChangedIsTheNewestChange(t *testing.T) {
	at := func(s int) time.Time { return testTime().Add(time.Duration(s) * time.Second) }
	o := kube.Object{Name: "a", Created: at(1), Changes: []kube.Change{{Manager: "x", Time: at(5)}, {Manager: "y", Time: at(3)}}}
	if got := newEntry(v1alpha1.KindRoute, o).changed(); !got.Equal(at(5)) {
		t.Errorf("changed %v, want the newest change %v", got, at(5))
	}
	o.Changes = nil
	if got := newEntry(v1alpha1.KindRoute, o).changed(); !got.Equal(at(1)) {
		t.Errorf("changed %v without field managers, want its creation %v", got, at(1))
	}
}

func TestKindsAreTheGeneratedDefinitions(t *testing.T) {
	// Every kind of deploy/crds/ruralz-crds.yaml is read under the plural,
	// group and scope it is generated with, and in every version that the
	// definition serves or stores.
	data, err := os.ReadFile("../../../deploy/crds/ruralz-crds.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs, diags, err := profile.Parse(t.Context(), data, 0, "ruralz-crds.yaml", profile.FormatYAML, profile.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("parse the definitions: %v %v", err, diags)
	}
	generated := map[string]kube.Resource{}
	scopes := map[string]string{}
	converted := convert.Default().Served()
	for _, d := range docs {
		spec, _ := d.Root.Get("spec")
		get := func(path ...string) string {
			n := spec
			for _, p := range path {
				n, _ = n.Get(p)
			}
			return n.Text
		}
		k := get("names", "kind")
		of, _ := spec.Get("versions")
		for _, v := range of.Items {
			if name, _ := v.Get("name"); !slices.Contains(converted, "ruralz/"+name.Text) {
				t.Errorf("%s has the version %s, which is not read: %v are", k, name.Text, converted)
			}
		}
		generated[k] = kube.Resource{Group: get("group"), Kind: k, Plural: get("names", "plural")}
		scopes[k] = get("scope")
	}
	if n := len(bundleKinds()) + len(controlKinds()); len(generated) != n {
		t.Errorf("%d definitions, want %d", len(generated), n)
	}
	for scope, kinds := range map[string][]kind{"Namespaced": bundleKinds(), "Cluster": controlKinds()} {
		for _, k := range kinds {
			if name := string(k.name); generated[name] != k.resource() || scopes[name] != scope {
				t.Errorf("%s is read as %+v (%s), generated as %+v (%s)", name, k.resource(), scope, generated[name], scopes[name])
			}
		}
	}
}

func TestEveryVersionSaysTheSame(t *testing.T) {
	// An entry names the hub's version for an object read in any other one,
	// which holds only while the versions differ in nothing but their names. A
	// version with fields of its own is to be converted here first.
	all := versions.All()
	for _, v := range all.Served() {
		if !all.Alike(convert.HubAPIVersion, v) {
			t.Errorf("an object read in %s is taken for one of %s, which has other fields", v, convert.HubAPIVersion)
		}
	}
}

func TestAssemble(t *testing.T) {
	older, newer := convert.DefaultFor(milestone.Serving{Release: 2}), convert.DefaultFor(milestone.Serving{Release: 3})
	gateway := func(name string) *entry {
		return newEntry(v1alpha1.KindGateway, kube.Object{Name: name, Spec: []byte(`{"telemetry":{"otlp":{"endpoint":"${OTLP}"}}}`)})
	}
	route := newEntry(v1alpha1.KindRoute, kube.Object{Name: "orders", Spec: []byte(`{}`)})
	for _, tc := range []struct {
		name    string
		entries []*entry
		root    string
	}{
		{"one Gateway", []*entry{gateway("shop"), route}, "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: shop\nspec:\n  telemetry:\n    otlp:\n      endpoint: \"${OTLP}\"\n"},
		{"no Gateway", []*entry{route}, ""},
		{"two Gateways", []*entry{gateway("a"), gateway("b"), route}, "---\n"},
	} {
		// Whatever version is stored, the files are in the newest one that a
		// build reads.
		for version, conv := range map[string]*convert.Registry{v1alpha1.APIVersion: older, v1beta1.APIVersion: newer} {
			t.Run(tc.name+"/"+version, func(t *testing.T) {
				f, err := assemble(t.Context(), tc.entries, conv)
				if err != nil {
					t.Fatal(err)
				}
				if err := fstest.TestFS(f, loader.RootFile, "routes/orders.json"); err != nil {
					t.Error(err)
				}
				if got, want := string(f["routes/orders.json"]), versions.In(version, string(route.text)); got != want {
					t.Errorf("the Route's file is %s, want %s", got, want)
				}
				root := string(f[loader.RootFile])
				if tc.name == "two Gateways" {
					if strings.Count(root, "apiVersion: "+version+"\nkind: Gateway") != 2 || strings.Count(root, tc.root) != 1 {
						t.Errorf("root file\n%s\nwant two documents of %s", root, version)
					}
				} else if want := versions.In(version, tc.root); root != want {
					t.Errorf("root file\n%s\nwant\n%s", root, want)
				}
			})
		}
	}

	// An object that does not convert stays as it is, for the pipeline to
	// refuse.
	broken := newEntry(v1alpha1.KindRoute, kube.Object{Name: "broken", Spec: []byte(`{`)})
	f, err := assemble(t.Context(), []*entry{route, broken}, newer)
	if err != nil || string(f["routes/broken.json"]) != string(broken.text) || string(f["routes/orders.json"]) != versions.In(v1beta1.APIVersion, string(route.text)) {
		t.Errorf("beside one that does not convert the files are %s and %s, %v", f["routes/broken.json"], f["routes/orders.json"], err)
	}

	// A Gateway the YAML form cannot hold stays as its JSON text, for the
	// pipeline to refuse with a location in the root file.
	deep := newEntry(v1alpha1.KindGateway, kube.Object{Name: "deep", Spec: []byte(strings.Repeat(`{"a":`, 70) + "1" + strings.Repeat("}", 70))})
	f, err = assemble(t.Context(), []*entry{deep}, older)
	if err != nil || string(f[loader.RootFile]) != string(deep.text)+"\n" {
		t.Errorf("a Gateway nested too deep is %q, %v, want its JSON", f[loader.RootFile], err)
	}
}

// newPipeline returns the configuration pipeline as ruralz-control wires
// it.
func newPipeline(t *testing.T) *pipeline.Pipeline {
	t.Helper()
	compiler, err := cel.New()
	if err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.New(pipeline.Options{Checks: checks.Table(), Engines: checks.Engines(), ConfigSchemas: checks.ConfigSchemas(), CEL: compiler})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// objectsOf returns the resources of a rendered Bundle as the API server
// holds them once they are applied: the group changed, numbers and members
// as encoding/json has them, and what the server and Ruralz Control set.
func objectsOf(t *testing.T, rendered []byte) map[v1alpha1.Kind][]kube.Object {
	t.Helper()
	docs, diags, err := profile.Parse(t.Context(), rendered, 0, "rendered.yaml", profile.FormatYAML, profile.Options{})
	if err != nil || diags.HasErrors() {
		t.Fatalf("parse the rendered Bundle: %v %v", err, diags)
	}
	out := map[v1alpha1.Kind][]kube.Object{}
	for i, d := range docs {
		var text bytes.Buffer
		if err := profile.EncodeJSON(&text, d.Root, profile.EncodeOptions{Verbatim: true}); err != nil {
			t.Fatal(err)
		}
		var res struct {
			Kind     v1alpha1.Kind `json:"kind"`
			Metadata struct {
				Name        string            `json:"name"`
				Labels      map[string]string `json:"labels"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec any `json:"spec"`
		}
		if err := json.Unmarshal(text.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		spec, err := json.Marshal(res.Spec)
		if err != nil {
			t.Fatal(err)
		}
		out[res.Kind] = append(out[res.Kind], kube.Object{
			Name: res.Metadata.Name, Version: "100", Generation: int64(i + 1), Labels: res.Metadata.Labels, Annotations: res.Metadata.Annotations,
			Spec: spec, Created: testTime(), Changes: []kube.Change{{Manager: "kubectl", Time: testTime()}},
			Conditions: []kube.Condition{{Type: typeAccepted, Status: kube.ConditionTrue, Reason: typeAccepted, Since: testTime()}},
		})
	}
	return out
}

// assembled returns the files of a namespace that holds objects.
func assembled(t *testing.T, objects map[v1alpha1.Kind][]kube.Object) Files {
	t.Helper()
	var entries []*entry
	for _, k := range bundleKinds() {
		for _, o := range objects[k.name] {
			entries = append(entries, newEntry(k.name, o))
		}
	}
	slices.SortFunc(entries, func(a, b *entry) int { return compareIDs(a.id, b.id) })
	files, err := assemble(t.Context(), entries, convert.Default())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 5 {
		t.Fatalf("%d files, want a Bundle of several", len(files))
	}
	return files
}

// examplesDir is the repository's examples/ directory, read in place.
const examplesDir = "../../../examples"

// buildFor runs the pipeline of a Bundle for an Environment of the example
// control/ directory.
func buildFor(t *testing.T, p *pipeline.Pipeline, src loader.Source, environment string, rendered bool) *pipeline.Result {
	t.Helper()
	res, err := p.Run(t.Context(), pipeline.Request{
		Source: src, Environment: environment, Environments: loader.Source{Path: filepath.Join(examplesDir, "control", "environments.yaml")}, Render: rendered,
	})
	if err != nil || res.Diagnostics.HasErrors() || res.Validated == nil {
		t.Fatalf("run: %v %v", err, res.Diagnostics)
	}
	return res
}

// TestNamespaceBuildsTheRevisionOfItsGitRender is the equivalence of
// docs/adr/0016-kubernetes-helm-and-crds.md "Confirmation": the rendered
// Bundle of a Git source, applied to a namespace and assembled again,
// builds the same Revision.
func TestNamespaceBuildsTheRevisionOfItsGitRender(t *testing.T) {
	p := newPipeline(t)
	for _, bundle := range []string{"shop-bundle", "shop-rest-bundle", "mcp-server-bundle", "model-comparison-bundle"} {
		for _, environment := range []string{"staging", "prod"} {
			t.Run(bundle+"/"+environment, func(t *testing.T) {
				git := buildFor(t, p, loader.Source{Path: filepath.Join(examplesDir, bundle)}, environment, true)
				var rendered bytes.Buffer
				if diags, err := p.WriteRendered(t.Context(), &rendered, git, render.FormatYAML); err != nil || diags.HasErrors() {
					t.Fatalf("render: %v %v", err, diags)
				}
				files := assembled(t, objectsOf(t, rendered.Bytes()))
				crd := buildFor(t, p, loader.Source{FS: files, Path: "."}, environment, false)
				if got, want := crd.Validated.Revision.Digest, git.Validated.Revision.Digest; got != want {
					t.Errorf("the namespace builds %s, its Git render %s", got, want)
				}
			})
		}
	}
}

// TestNamespaceKeepsVariables: objects may hold ${VAR} and take the values
// of each Environment, as the files of a Bundle without overlays do.
func TestNamespaceKeepsVariables(t *testing.T) {
	p := newPipeline(t)
	base := Files{}
	var all bytes.Buffer
	dir := os.DirFS(filepath.Join(examplesDir, "shop-bundle"))
	if err := fs.WalkDir(dir, ".", func(name string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (name == "overlays" || name == "samples"):
			return fs.SkipDir
		case d.IsDir() || filepath.Ext(name) != ".yaml" || strings.HasSuffix(name, ".draft.yaml"): // .ruralzignore names the drafts
			return nil
		}
		data, err := fs.ReadFile(dir, name)
		base[name] = data
		all.WriteString("---\n" + string(data) + "\n")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(base[loader.RootFile]), "${") {
		t.Fatal("the example's root file names no variable")
	}
	files := assembled(t, objectsOf(t, all.Bytes()))
	if !strings.Contains(string(files[loader.RootFile]), "${") {
		t.Errorf("the assembled root file lost its variables:\n%s", files[loader.RootFile])
	}
	git := buildFor(t, p, loader.Source{FS: base, Path: "."}, "staging", false)
	crd := buildFor(t, p, loader.Source{FS: files, Path: "."}, "staging", false)
	if got, want := crd.Validated.Revision.Digest, git.Validated.Revision.Digest; got != want {
		t.Errorf("the namespace builds %s, the files %s", got, want)
	}
}

// TestNamespaceHasNoOverlays: an Environment that names no overlay renders
// a namespace, though none of its own name is there, and one that names an
// overlay cannot (RZ-CFG-009).
func TestNamespaceHasNoOverlays(t *testing.T) {
	p := newPipeline(t)
	req := requestOf(assembledGateway(t))
	const environment = "apiVersion: ruralz/v1beta1\nkind: Environment\nmetadata:\n  name: staging\nspec:\n  variables: {REGION: eu}\n"
	for spec, want := range map[string]string{"": "", "  overlay: staging\n": "RZ-CFG-009"} {
		req.Environment = "staging"
		req.Environments = loader.Source{FS: Files{"environments.yaml": []byte(environment + spec)}, Path: "environments.yaml"}
		res, err := p.Run(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Diagnostics.FirstErrorCode(); got != want {
			t.Errorf("an Environment with %q builds with %q, want %q: %v", spec, got, want, res.Diagnostics)
		}
	}
}

// assembledGateway returns the files of a namespace that holds a Gateway.
func assembledGateway(t *testing.T) Files {
	t.Helper()
	files, err := assemble(t.Context(), []*entry{newEntry(v1alpha1.KindGateway, kube.Object{Name: "shop", Spec: []byte(`{"listeners":[{"name":"http","port":8080,"protocol":"http"}]}`)})}, convert.Default())
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// requestOf returns the run of assembled files without an Environment.
func requestOf(f Files) pipeline.Request {
	return pipeline.Request{Source: loader.Source{FS: f, Path: "."}}
}
