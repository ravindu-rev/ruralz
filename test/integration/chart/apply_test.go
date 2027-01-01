// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package chart

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kubeschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/dynamic"

	"github.com/ravindu-rev/ruralz/internal/testkit/apiserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/binaries"
)

// field is a field of the objects of a kind.
type field struct {
	kindObjects
	// at is the path of the field in an object, with "[]" for the entries of a
	// list.
	at     []string
	schema map[string]any
}

// String returns the name of the field, such as Gateway.spec.listeners[].tls.
func (f field) String() string {
	return strings.ReplaceAll(strings.Join(append([]string{f.kind}, f.at...), "."), ".[]", "[]")
}

// in returns what an object says in the field, in the first entry of each
// list.
func (f field) in(object map[string]any) (any, bool) { return follow(object, f.at) }

// with returns a copy of an object that says value in the field.
func (f field) with(object map[string]any, value any) map[string]any {
	out := runtime.DeepCopyJSON(object)
	parent, _ := follow(out, f.at[:len(f.at)-1])
	parent.(map[string]any)[f.at[len(f.at)-1]] = value
	return out
}

// without returns a copy of an object that does not have the field.
func (f field) without(object map[string]any) map[string]any {
	out := runtime.DeepCopyJSON(object)
	parent, _ := follow(out, f.at[:len(f.at)-1])
	delete(parent.(map[string]any), f.at[len(f.at)-1])
	return out
}

func follow(value any, at []string) (any, bool) {
	for _, name := range at {
		if name == "[]" {
			entries, _ := value.([]any)
			if len(entries) == 0 {
				return nil, false
			}
			value = entries[0]
			continue
		}
		fields, _ := value.(map[string]any)
		next, ok := fields[name]
		if !ok {
			return nil, false
		}
		value = next
	}
	return value, true
}

// kindObjects are the objects of a kind.
type kindObjects struct {
	dynamic.ResourceInterface
	// version is that in which the objects are read and written, and schema that
	// of an object in it.
	version, kind string
	schema        map[string]any
}

// kinds returns the kinds of the definitions in a version, those of a namespace
// with its objects.
func (o *official) kinds(t *testing.T, namespace, version string) map[string]kindObjects {
	t.Helper()
	out := map[string]kindObjects{}
	for _, name := range definitionNames(t) {
		d, ok := o.Definition(name)
		if !ok {
			t.Fatalf("the API server has no definition %s", name)
		}
		text := func(at ...string) string {
			v, _, _ := unstructured.NestedString(d, append([]string{"spec"}, at...)...)
			return v
		}
		k := kindObjects{version: version, kind: text("names", "kind")}
		for _, v := range versionsOf(t, d) {
			if v["name"] == version {
				k.schema, _, _ = unstructured.NestedMap(v, "schema", "openAPIV3Schema")
			}
		}
		if k.schema == nil {
			t.Fatalf("the definition %s has no schema of %s", name, version)
		}
		objects := o.dynamic.Resource(kubeschema.GroupVersionResource{Group: "ruralz.io", Version: version, Resource: text("names", "plural")})
		if k.ResourceInterface = objects; text("scope") != "Cluster" {
			k.ResourceInterface = objects.Namespace(namespace)
		}
		out[k.kind] = k
	}
	return out
}

// versionsOf returns the versions of a definition.
func versionsOf(t testing.TB, definition map[string]any) []map[string]any {
	t.Helper()
	list, _, err := unstructured.NestedSlice(definition, "spec", "versions")
	if err != nil || len(list) == 0 {
		t.Fatalf("a definition without versions: %v", err)
	}
	var out []map[string]any
	for _, v := range list {
		out = append(out, v.(map[string]any))
	}
	return out
}

// fields returns the fields whose schema has a keyword with a value.
func (k kindObjects) fields(keyword string, value any) []field {
	var out []field
	var walk func(schema map[string]any, at []string)
	walk = func(schema map[string]any, at []string) {
		if schema[keyword] == value {
			out = append(out, field{kindObjects: k, at: slices.Clone(at), schema: schema})
		}
		properties, _ := schema["properties"].(map[string]any)
		for _, name := range slices.Sorted(maps.Keys(properties)) {
			walk(properties[name].(map[string]any), append(at, name))
		}
		if items, ok := schema["items"].(map[string]any); ok {
			walk(items, append(at, "[]"))
		}
	}
	walk(k.schema, nil)
	return out
}

// author applies an object, of which object holds the spec, as one manager does
// with each new state of its file, and returns the spec that the API server
// stores.
func (k kindObjects) author(ctx context.Context, name string, object map[string]any) (map[string]any, error) {
	o := &unstructured.Unstructured{Object: runtime.DeepCopyJSON(object)}
	o.SetAPIVersion("ruralz.io/" + k.version)
	o.SetKind(k.kind)
	o.SetName(name)
	got, err := k.Apply(ctx, name, o, metav1.ApplyOptions{FieldManager: "author"})
	if err != nil {
		return nil, err
	}
	return map[string]any{"spec": got.Object["spec"]}, nil
}

// specOf returns an object with a spec in flow style and nothing else.
func specOf(t *testing.T, spec string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := yaml.Unmarshal([]byte("spec: "+spec), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// testServerSideApply holds Kubernetes to what the definitions and Ruralz
// Control count on (docs/architecture/02-configuration-model.md "Kubernetes
// mapping"): where an author empties a field or leaves it out in a server-side
// apply, the API server stores what the author wrote or null, which Ruralz
// Control reads as no such field.
func testServerSideApply(t *testing.T, r apiserver.Release, namespace, version string) {
	image := `{image: "r.example/shop@sha256:` + strings.Repeat("0", 64) + `"}`
	// These say something in every field below.
	filled := map[string][]string{
		"Gateway": {`{
			listeners: [{name: a, protocol: https, port: 443, tls: {minVersion: "1.3"}}], admin: {port: 9901}, limits: {maxCompositionSteps: 4},
			stateStore: {driver: redis, url: {secretRef: {provider: env, name: REDIS}}}, telemetry: {accessLog: {when: "true"}},
		}`},
		"Upstream": {`{
			protocol: http, ai: {surface: openai}, circuitBreaker: {maxConnections: 10}, graphql: {subscriptions: sse}, grpc: {descriptors: ` + image + `},
			healthCheck: {pingTimeout: 5s, active: {path: /healthz}}, loadBalancing: {algorithm: random}, messaging: {topic: orders}, retries: {attempts: 2},
			tls: {sni: orders.example}, websocket: {mode: direct},
		}`},
		"Plugin":     {`{image: "r.example/a:1", abi: ruralz.plugin.v1, phases: [onRequestHeaders], configSchema: {type: object}, limits: {timeout: 5ms}}`},
		"Policy":     {`{type: headers, config: {response: {set: [{name: x-a, value: b}]}}}`},
		"Consumer":   {`{credentials: {apiKeys: [{name: a, secretRef: {provider: env, name: KEY}}]}}`},
		"AIProvider": {`{dialect: ollama, baseUrl: "https://ollama.example", credentials: {oauth2: {tokenUrl: "https://idp.example/token"}}, tokenEstimate: {ratio: "1.1"}}`},
		"AIModel":    {`{strategy: fallback, candidates: [{name: a, provider: p, model: m}], cache: {prompt: {mode: disabled}}, limits: {maxAttempts: 2}}`},
		"Route": {
			`{match: {path: {prefix: /}, headers: [{name: a, exact: b}]}, redirect: {path: /new}}`,
			`{match: {path: {prefix: /}}, composition: {mode: aggregate, steps: [{name: a, upstream: orders, path: /a, rename: {a: b}}]}}`,
			`{match: {path: {prefix: /}}, graphql: {supergraph: ` + image + `, subgraphs: [{name: a, upstream: orders}]}}`,
		},
		"Environment": {`{variables: {HOST: eu}}`},
		"Cluster":     {`{environment: prod, region: eu, rollout: {strategy: canary, canary: {percent: 5}}}`},
	}
	// An object field is emptied to {}, and these, which may not be {} or hold
	// objects of their own, to this.
	emptied := map[string]string{ //nolint:gosec // G101: these are names of fields.
		"AIProvider.spec.credentials": `{oauth2: {}}`,
		"Consumer.spec.credentials":   `{apiKeys: []}`,
		"Gateway.spec.telemetry":      `{accessLog: {}}`,
		"Policy.spec.config":          `{response: {}}`,
		"Route.spec.graphql":          `{supergraph: ` + image + `, subgraphs: []}`,
		"Route.spec.match":            `{headers: []}`,
	}
	// Into the entry of these lists another client writes the change.
	changed := map[string]struct{ spec, change string }{
		"Gateway.spec.eventSources": {
			`{listeners: [{name: a, protocol: http, port: 80}], eventSources: [{name: a, upstream: orders, topics: [orders], group: shop, attempts: 1}]}`, `{attempts: 2}`,
		},
		"Gateway.spec.listeners": {
			`{listeners: [{name: a, protocol: http, port: 80}], eventSources: [{name: a, upstream: orders, topics: [orders], group: shop}]}`, `{port: 81}`,
		},
		"Upstream.spec.endpoints": {`{protocol: http, endpoints: [{address: "orders:80", weight: 1}]}`, `{weight: 2}`},
		"Consumer.spec.quotas":    {`{credentials: {oauthClients: [{clientId: shop}]}, quotas: [{name: a, unit: requests, limit: 1, window: 1m}]}`, `{limit: 2}`},
		"AIProvider.spec.pricing.models": {
			`{dialect: ollama, baseUrl: "https://ollama.example", pricing: {currency: USD, version: "1", models: [{model: a, inputPerMillionTokens: "1", outputPerMillionTokens: "2"}]}}`,
			`{outputPerMillionTokens: "3"}`,
		},
		"AIProvider.spec.pricing.serverTools": {
			`{dialect: ollama, baseUrl: "https://ollama.example", pricing: {currency: USD, version: "1", serverTools: [{tool: web_search, perThousandCalls: "1"}]}}`, `{perThousandCalls: "2"}`,
		},
		"Route.spec.mirrors":   {`{match: {path: {prefix: /}}, upstreams: [{name: orders}], mirrors: [{upstream: stock, percent: 1}]}`, `{percent: 2}`},
		"Route.spec.upstreams": {`{match: {path: {prefix: /}}, upstreams: [{name: orders, weight: 1}]}`, `{weight: 2}`},
	}
	// saying returns an object of filled that says something in f.
	saying := func(t *testing.T, f field) map[string]any {
		t.Helper()
		for _, spec := range filled[f.kind] {
			object := specOf(t, spec)
			if v, _ := f.in(object); v != nil {
				return object
			}
		}
		t.Errorf("no spec of the test says something in %s", f)
		return nil
	}
	// each calls check for every field with a keyword.
	each := func(t *testing.T, keyword string, value any, check func(o *official, id string, f field)) {
		o := shared(t, r)
		kinds := o.kinds(t, namespace, version)
		for _, kind := range slices.Sorted(maps.Keys(kinds)) {
			for i, f := range kinds[kind].fields(keyword, value) {
				check(o, fmt.Sprintf("%s-%d", strings.ToLower(strings.ReplaceAll(keyword, "x-kubernetes-", "")), i), f)
			}
		}
	}

	t.Run("keeps an object as its author empties it", func(t *testing.T) {
		met := 0
		each(t, "x-kubernetes-map-type", "atomic", func(o *official, id string, f field) {
			object := saying(t, f)
			if object == nil {
				return
			}
			var empty any = map[string]any{}
			if text, ok := emptied[f.String()]; ok {
				empty = specOf(t, text)["spec"]
				met++
			}
			for _, applied := range []map[string]any{object, f.with(object, empty), object} {
				got, err := f.author(o.ctx, id, applied)
				if err != nil {
					t.Errorf("%s: an apply of %v: %v", f, applied, err)
					return
				}
				equal(t, f.String(), got, applied)
			}
		})
		equal(t, "objects of the test that are not emptied to {}", met, len(emptied))
	})
	t.Run("stores null for a map that its author empties", func(t *testing.T) {
		each(t, "nullable", true, func(o *official, id string, f field) {
			if f.schema["type"] != "object" {
				return
			}
			object := saying(t, f)
			if object == nil {
				return
			}
			for _, step := range []struct{ applied, stored map[string]any }{
				{object, object}, {f.with(object, map[string]any{}), f.with(object, nil)}, {object, object},
			} {
				got, err := f.author(o.ctx, id, step.applied)
				if err != nil {
					t.Errorf("%s: an apply of %v: %v", f, step.applied, err)
					return
				}
				equal(t, f.String(), got, step.stored)
			}
		})
	})
	t.Run("refuses an author who empties a spec that requires one of several fields", func(t *testing.T) {
		o := shared(t, r)
		k := o.kinds(t, namespace, version)["Gateway"]
		object := specOf(t, `{eventSources: [{name: a, upstream: orders, topics: [orders], group: shop}]}`)
		if _, err := k.author(o.ctx, "emptied", object); err != nil {
			t.Fatal(err)
		}
		if got, err := k.author(o.ctx, "emptied", specOf(t, `{}`)); err == nil {
			t.Errorf("an apply of an empty spec is stored as %v", got)
		}
		// Who shares the object with another author may take back what is theirs.
		both := specOf(t, `{listeners: [{name: a, protocol: http, port: 80}]}`)
		both["apiVersion"], both["kind"], both["metadata"] = "ruralz.io/"+version, "Gateway", map[string]any{"name": "emptied"}
		if _, err := k.Apply(o.ctx, "emptied", &unstructured.Unstructured{Object: both}, metav1.ApplyOptions{FieldManager: "another"}); err != nil {
			t.Fatal(err)
		}
		got, err := k.author(o.ctx, "emptied", specOf(t, `{}`))
		if err != nil {
			t.Fatal(err)
		}
		equal(t, "what is left", got, specOf(t, `{listeners: [{name: a, protocol: http, port: 80}]}`))
	})
	t.Run("stores null for a list that its author leaves out after another client changed it", func(t *testing.T) {
		met := 0
		each(t, "nullable", true, func(o *official, id string, f field) {
			c, ok := changed[f.String()]
			if !ok {
				// An entry that is its key alone holds nothing to change.
				if fields, _, _ := unstructured.NestedMap(f.schema, "items", "properties"); len(fields) > 1 {
					t.Errorf("no spec of the test has an entry in %s", f)
				}
				return
			}
			met++
			object := specOf(t, c.spec)
			if _, err := f.author(o.ctx, id, object); err != nil {
				t.Errorf("%s: %v", f, err)
				return
			}
			held, err := f.Get(o.ctx, id, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			entries, _ := f.in(held.Object)
			maps.Copy(entries.([]any)[0].(map[string]any), specOf(t, c.change)["spec"].(map[string]any))
			if _, err := f.Update(o.ctx, held, metav1.UpdateOptions{FieldManager: "editor"}); err != nil {
				t.Errorf("%s: a change by another client: %v", f, err)
				return
			}
			got, err := f.author(o.ctx, id, f.without(object))
			if err != nil {
				t.Errorf("%s: an apply without the list: %v", f, err)
				return
			}
			equal(t, f.String(), got, f.with(object, nil))
		})
		equal(t, "lists of the test", met, len(changed))
	})
	t.Run("replaces a set and an object whole", func(t *testing.T) {
		// So what an author empties is there: a model with an empty
		// allowedRegions goes to no Region, and one without it to any.
		for _, c := range []struct{ kind, field, spec, first, second string }{
			{"AIModel", "allowedRegions", `{strategy: fallback, candidates: [{name: a, provider: p, model: m}]%s}`, `[eu-west-1, eu-west-2]`, `[us-east-1]`},
			{"Upstream", "tls", `{protocol: http%s}`, `{sni: a.example, handshakeTimeout: 1s}`, `{sni: b.example}`},
		} {
			o := shared(t, r)
			k := o.kinds(t, namespace, version)[c.kind]
			empty := map[bool]string{true: `[]`, false: `{}`}[strings.HasPrefix(c.first, "[")]
			conflict := `conflict with "team-a": .spec.` + c.field
			held := ""
			for _, step := range []struct {
				manager, value string
				force          bool
				conflict       string
			}{
				{"team-a", c.first, false, ""},
				{"team-a", empty, false, ""},
				{"team-a", c.first, false, ""},
				{"team-b", c.second, false, conflict},
				{"team-b", c.second, true, ""},
				{"team-b", "", false, ""},
			} {
				spec := fmt.Sprintf(c.spec, "")
				if step.value != "" {
					spec = fmt.Sprintf(c.spec, ", "+c.field+": "+step.value)
				}
				_, err := o.kubectl(custom(version, c.kind, "whole", spec), "apply", "--server-side", "--namespace="+namespace, "--filename=-",
					"--field-manager="+step.manager, fmt.Sprintf("--force-conflicts=%v", step.force))
				if (err == nil) != (step.conflict == "") || err != nil && !strings.Contains(err.Error(), step.conflict) {
					t.Errorf("an apply of %s by %s says %v, want %q", spec, step.manager, err, step.conflict)
				}
				if err == nil {
					held = spec
				}
				got, err := k.Get(o.ctx, "whole", metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				equal(t, "the spec after an apply of "+spec+" by "+step.manager, map[string]any{"spec": got.Object["spec"]}, specOf(t, held))
			}
		}
	})
	t.Run("has no field that its author wrote as null", func(t *testing.T) {
		// An empty "tls:" of a template says nothing of TLS, so no object field
		// may hold a null that would stand for {}.
		o := shared(t, r)
		const spec = `{protocol: http, endpoints: null, tls: null}`
		if _, err := o.kubectl(custom(version, "Upstream", "unsaid", spec), "create", "--namespace="+namespace, "--filename=-"); err != nil {
			t.Fatal(err)
		}
		k := o.kinds(t, namespace, version)["Upstream"]
		got, err := k.Get(o.ctx, "unsaid", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		equal(t, "the spec", got.Object["spec"], specOf(t, `{protocol: http, endpoints: null}`)["spec"])
		if _, err := k.author(o.ctx, "unsaid", specOf(t, spec)); err == nil || !strings.Contains(err.Error(), "spec.tls in body must be of type object") {
			t.Errorf("a server-side apply of %s says %v, want that tls is no object", spec, err)
		}
	})
}

// TestDefinitionsFromRelease lays the definitions over those of the release
// before, as an operator does before the chart
// (docs/engineering/04-release-versioning-and-compatibility.md): the author of
// an object applies it again without a conflict, unchanged, changed and in the
// newest version, and the API server stores what they wrote.
func TestDefinitionsFromRelease(t *testing.T) {
	const ns = "shop-before"
	before := os.Getenv(binaries.EnvReleasedDir)
	if before == "" {
		t.Skipf("%s names no definitions of the previous release, which make released leaves there", binaries.EnvReleasedDir)
	}
	objects := map[string]struct{ spec, next string }{
		"Gateway": {
			`{listeners: [{name: a, protocol: https, port: 443, tls: {minVersion: "1.3"}}], limits: {maxCompositionSteps: 4}, trustedProxies: [10.0.0.0/8]}`,
			`{listeners: [{name: a, protocol: https, port: 443, tls: {}}], limits: {}, trustedProxies: []}`,
		},
		"Upstream": {
			`{protocol: http, endpoints: [{address: "orders:80", weight: 1}], tls: {sni: orders.example}, retries: {attempts: 2}}`,
			`{protocol: http, endpoints: [{address: "orders:81", weight: 1}], tls: {}, retries: {attempts: 3}}`,
		},
		"Plugin":      {`{image: "r.example/a:1", abi: ruralz.plugin.v1, phases: [onRequestHeaders], configSchema: {type: object}}`, `{image: "r.example/a:1", abi: ruralz.plugin.v1, phases: [onRequestHeaders], configSchema: {}}`},
		"Policy":      {`{type: headers, config: {response: {set: [{name: x-a, value: b}]}}}`, `{type: headers, config: {response: {}}}`},
		"Consumer":    {`{credentials: {apiKeys: [{name: a, secretRef: {provider: env, name: KEY}}]}}`, `{credentials: {apiKeys: []}}`},
		"AIProvider":  {`{dialect: openai, credentials: {apiKey: {secretRef: {provider: env, name: KEY}}}}`, `{dialect: openai, credentials: {oauth2: {}}}`},
		"AIModel":     {`{strategy: fallback, candidates: [{name: a, provider: p, model: m}], limits: {maxOutputTokens: 9}}`, `{strategy: fallback, candidates: [{name: a, provider: p, model: m}], limits: {}}`},
		"Route":       {`{match: {path: {prefix: /}, methods: [GET]}, upstreams: [{name: orders, weight: 1}]}`, `{match: {path: {prefix: /}, methods: []}, redirect: {path: /new}}`},
		"Environment": {`{variables: {HOST: eu}}`, `{variables: {HOST: us}}`},
		"Cluster":     {`{environment: prod, region: eu, rollout: {strategy: canary, canary: {percent: 5}}}`, `{environment: prod, region: eu, rollout: {}}`},
	}
	eachOfficial(t, func(t *testing.T, r apiserver.Release) {
		o := shared(t, r)
		o.namespace(ns, nil)
		file := func(name string, args ...string) {
			t.Helper()
			if _, err := o.kubectl("", append(args, "--filename", name)...); err != nil {
				t.Fatal(err)
			}
		}
		old := filepath.Join(before, "crds.yaml")
		t.Cleanup(func() { file(old, "delete", "--wait", "--timeout="+limit.String()) })
		file(old, "apply")
		file(old, "wait", "--for=condition=Established", "--timeout="+limit.String())
		// The author writes in the newest version of the time.
		version := ""
		d, _ := o.Definition(definitionNames(t)[0])
		for _, v := range versionsOf(t, d) {
			if v["deprecated"] != true {
				version = v["name"].(string)
			}
		}
		equal(t, "kinds with an object", slices.Sorted(maps.Keys(objects)), slices.Sorted(maps.Keys(o.kinds(t, ns, version))))
		apply := func(when string, spec func(kind string) string) {
			t.Helper()
			for kind, k := range o.kinds(t, ns, version) {
				object := specOf(t, spec(kind))
				got, err := k.author(o.ctx, "applied", object)
				if err != nil {
					t.Errorf("%s: an apply of the %s %s: %v", when, kind, spec(kind), err)
					continue
				}
				equal(t, when+": "+kind, got, object)
			}
		}
		apply("under the old definitions", func(kind string) string { return objects[kind].spec })
		file(crdsFile, "apply")
		file(crdsFile, "wait", "--for=condition=Established", "--timeout="+limit.String())
		apply("again under the new ones", func(kind string) string { return objects[kind].spec })
		apply("changed under the new ones", func(kind string) string { return objects[kind].next })
		version = newestVersion()
		apply("in the newest version", func(kind string) string { return objects[kind].next })
		apply("changed in the newest version", func(kind string) string { return objects[kind].spec })
	})
}
