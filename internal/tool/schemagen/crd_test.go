// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/convert"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/milestone"
)

const crdDir = "../../../deploy/crds"

// crdsAt generates the CustomResourceDefinitions from the Go types, as a
// release that serves what release says commits them.
func crdsAt(t *testing.T, release milestone.Serving) (manifests, list []byte) {
	t.Helper()
	served, err := definedVersions(pkgDir, release)
	if err != nil {
		t.Fatal(err)
	}
	manifests, list, err = crds(served)
	if err != nil {
		t.Fatal(err)
	}
	return manifests, list
}

// form is the definitions as a release ships them.
type form struct {
	// versions are the versions they serve, oldest first.
	versions []string
	docs     []map[string]any
}

// crdForms returns the committed definitions, which serve what the release
// serves, and the ones that a release with the whole milestone in progress
// ships, generated here since they are not committed before it exits. Every
// rule of the definitions holds for both.
func crdForms(t *testing.T) map[string]form {
	t.Helper()
	committed, err := os.ReadFile(filepath.Join(crdDir, crdFile))
	if err != nil {
		t.Fatal(err)
	}
	preview, _ := crdsAt(t, milestone.Preview())
	return map[string]form{
		"the release":               {versions: servedNames(milestone.Released()), docs: parseCRDs(t, committed)},
		"the milestone in progress": {versions: servedNames(milestone.Preview()), docs: parseCRDs(t, preview)},
	}
}

// servedNames returns the version part of the apiVersions that release
// serves, v1alpha1 first.
func servedNames(release milestone.Serving) []string {
	var out []string
	for _, v := range convert.DefaultFor(release).Served() {
		out = append(out, strings.TrimPrefix(v, bundleGroup+"/"))
	}
	return out
}

// servedCount is how many versions the two forms of crdForms serve together.
func servedCount() int {
	return len(servedNames(milestone.Released())) + len(servedNames(milestone.Preview()))
}

// eachCRD calls check for every definition of both forms, in subtests named
// after the form, with the versions the form serves.
func eachCRD(t *testing.T, check func(t *testing.T, kind string, versions []string, doc map[string]any)) {
	t.Helper()
	for name, f := range crdForms(t) {
		t.Run(name, func(t *testing.T) {
			if len(f.docs) != len(crdKinds()) {
				t.Fatalf("%d definitions, want one per kind, %d", len(f.docs), len(crdKinds()))
			}
			for _, doc := range f.docs {
				check(t, dig(t, doc, "spec", "names", "kind").(string), f.versions, doc)
			}
		})
	}
}

// TestCommittedCRDsAreCurrent fails when the committed definitions differ
// from what the Go types generate, the drift check of
// docs/adr/0016-kubernetes-helm-and-crds.md; run `make generate`.
func TestCommittedCRDsAreCurrent(t *testing.T) {
	manifests, list := crdsAt(t, milestone.Released())
	for name, got := range map[string][]byte{crdFile: manifests, checksFile: list} {
		want, err := os.ReadFile(filepath.Join(crdDir, name)) //nolint:gosec // Test reads the committed files.
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is stale; run `make generate`", name)
		}
	}
	// A second run writes the same bytes: nothing follows map order.
	for range 3 {
		again, listAgain := crdsAt(t, milestone.Released())
		if !bytes.Equal(again, manifests) || !bytes.Equal(listAgain, list) {
			t.Fatal("two runs wrote different files")
		}
	}
}

// parseCRDs parses a definitions file as an applying client does and returns
// each document as a JSON value.
func parseCRDs(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	files := &tree.FileTable{}
	id := files.Add(tree.File{Path: crdFile, Role: tree.RoleBase})
	docs, diags, err := profile.Parse(t.Context(), data, id, crdFile, profile.FormatYAML, profile.Options{})
	if err != nil || len(diags) > 0 {
		t.Fatalf("%s: %v, %v", crdFile, diags, err)
	}
	var out []map[string]any
	for _, d := range docs {
		out = append(out, d.Root.JSONValue().(map[string]any))
	}
	return out
}

// crdVersions returns the entries of a definition's versions by name, after
// checking that they are the ones of versions in that order.
func crdVersions(t *testing.T, doc map[string]any, versions []string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	var names []string
	for _, v := range asList(dig(t, doc, "spec", "versions")) {
		entry := v.(map[string]any)
		name := entry["name"].(string)
		out[name], names = entry, append(names, name)
	}
	if !slices.Equal(names, versions) {
		t.Fatalf("%v serves the versions %v, want %v", dig(t, doc, "metadata", "name"), names, versions)
	}
	return out
}

// openAPISchemas returns the schema of every version of a definition by name.
func openAPISchemas(t *testing.T, doc map[string]any, versions []string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for name, entry := range crdVersions(t, doc, versions) {
		out[name] = dig(t, entry, "schema", "openAPIV3Schema").(map[string]any)
	}
	return out
}

// TestCRDNames checks the group, versions, names and scope of every kind
// (docs/adr/0016-kubernetes-helm-and-crds.md): every version the form serves
// is served, and only v1beta1 is stored.
func TestCRDNames(t *testing.T) {
	want := []struct{ kind, plural, short, scope string }{
		{"Gateway", "gateways", "rzgw", "Namespaced"},
		{"Upstream", "upstreams", "rzupstream", "Namespaced"},
		{"Plugin", "plugins", "rzplugin", "Namespaced"},
		{"Policy", "policies", "rzpolicy", "Namespaced"},
		{"Consumer", "consumers", "rzconsumer", "Namespaced"},
		{"AIProvider", "aiproviders", "rzaiprovider", "Namespaced"},
		{"AIModel", "aimodels", "rzaimodel", "Namespaced"},
		{"Route", "routes", "rzroute", "Namespaced"},
		{"Environment", "environments", "rzenv", "Cluster"},
		{"Cluster", "clusters", "rzcluster", "Cluster"},
	}
	i := map[string]int{}
	eachCRD(t, func(t *testing.T, _ string, versions []string, doc map[string]any) {
		w := want[i[t.Name()]]
		i[t.Name()]++
		names := dig(t, doc, "spec", "names").(map[string]any)
		got := map[string]any{
			"apiVersion": doc["apiVersion"], "kind": doc["kind"], "name": dig(t, doc, "metadata", "name"),
			"group": dig(t, doc, "spec", "group"), "scope": dig(t, doc, "spec", "scope"),
			"resource": names["kind"], "list": names["listKind"], "plural": names["plural"], "singular": names["singular"],
			"short": fmt.Sprint(names["shortNames"]), "categories": fmt.Sprint(names["categories"]),
		}
		for field, value := range map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "name": w.plural + ".ruralz.io",
			"group": "ruralz.io", "scope": w.scope,
			"resource": w.kind, "list": w.kind + "List", "plural": w.plural, "singular": strings.ToLower(w.kind),
			"short": "[" + w.short + "]", "categories": "[ruralz]",
		} {
			if got[field] != value {
				t.Errorf("%s: %s = %v, want %v", w.kind, field, got[field], value)
			}
		}
		for name, v := range crdVersions(t, doc, versions) {
			if v["served"] != true || v["storage"] != (name == "v1beta1") || fmt.Sprint(dig(t, v, "subresources", "status")) != "map[]" {
				t.Errorf("%s: %s is served %v, stored %v, with the status subresource %v", w.kind, name, v["served"], v["storage"], dig(t, v, "subresources", "status"))
			}
		}
	})
}

// TestCRDConversion checks who says how a definition converts: with one
// version the file does, None, and with several it leaves spec.conversion
// out, so that an apply keeps the webhook that the leader of Ruralz Control
// writes there, and says so.
func TestCRDConversion(t *testing.T) {
	for _, c := range []struct {
		name    string
		release milestone.Serving
		want    any
		note    bool
	}{
		{"one version", milestone.Serving{Release: 2}, map[string]any{"strategy": "None"}, false},
		{"several versions", milestone.Serving{Release: 3}, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			manifests, _ := crdsAt(t, c.release)
			for _, doc := range parseCRDs(t, manifests) {
				spec := dig(t, doc, "spec").(map[string]any)
				if got := spec["conversion"]; !reflect.DeepEqual(got, c.want) {
					t.Errorf("%v: spec.conversion is %v, want %v", dig(t, doc, "metadata", "name"), got, c.want)
				}
			}
			if got := strings.Contains(string(manifests), "# spec.conversion is left out"); got != c.note {
				t.Errorf("the file says that spec.conversion is left out: %v, want %v", got, c.note)
			}
			if _, after, ok := strings.Cut(string(manifests), "\n---\n"); !ok || strings.HasPrefix(after, "#") {
				t.Error("the header does not end at the first document")
			}
		})
	}
}

// TestDefinedVersions checks that the milestone alone decides which versions
// the definitions serve, that they store objects in one that they serve, that a
// version beside the first changes nothing of it but where objects are stored,
// and that the schema of a version is the one of its own view.
func TestDefinedVersions(t *testing.T) {
	one, listOne := crdsAt(t, milestone.Serving{Release: 2})
	for _, c := range []struct {
		name    string
		release milestone.Serving
		want    []string
		stored  string
	}{
		{"M2", milestone.Serving{Release: 2}, []string{"v1alpha1"}, "v1alpha1"},
		{"M2 with every track of M3", milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI, milestone.GRPCGraphQL, milestone.WebSocketSSE, milestone.HTTP3}}, []string{"v1alpha1"}, "v1alpha1"},
		{"the milestone in progress", milestone.Serving{Release: 2, InProgress: true}, []string{"v1alpha1", "v1beta1"}, "v1beta1"},
		{"M3", milestone.Serving{Release: 3}, []string{"v1alpha1", "v1beta1"}, "v1beta1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			manifests, list := crdsAt(t, c.release)
			first := parseCRDs(t, one)
			for i, doc := range parseCRDs(t, manifests) {
				versions := crdVersions(t, doc, c.want)
				for name, v := range versions {
					if v["storage"] != (name == c.stored) {
						t.Errorf("%v: %s is stored %v, want objects stored in %s", dig(t, doc, "metadata", "name"), name, v["storage"], c.stored)
					}
				}
				alone := dig(t, first[i], "spec", "versions").([]any)[0].(map[string]any)
				alone["storage"] = c.stored == "v1alpha1"
				if !reflect.DeepEqual(versions["v1alpha1"], alone) {
					t.Errorf("%v: v1alpha1 is another one beside %v", dig(t, doc, "metadata", "name"), c.want[1:])
				}
				for name, v := range versions {
					text := fmt.Sprint(dig(t, v, "schema", "openAPIV3Schema", "properties", "apiVersion", "description"))
					if text != "The API version, ruralz.io/"+name+"." {
						t.Errorf("%v: the schema of %s describes its apiVersion as %q", dig(t, doc, "metadata", "name"), name, text)
					}
				}
			}
			// The two versions have the same fields, so the same checks are
			// left to Ruralz Control.
			if !bytes.Equal(list, listOne) {
				t.Errorf("%s differs from the one of v1alpha1 alone", checksFile)
			}
		})
	}
}

// TestStorageVersion checks which version objects are stored in: the newest one
// that a minor release before this one serves, whichever the hub is, so never
// one that the release adds, and none that the release does not serve.
func TestStorageVersion(t *testing.T) {
	alpha, beta := version{apiVersion: "ruralz/v1alpha1", hub: true, storable: true}, version{apiVersion: "ruralz/v1beta1", storable: true}
	added := version{apiVersion: "ruralz/v1"}
	hub := added
	hub.hub = true
	for _, c := range []struct {
		name   string
		served []version
		want   string
	}{
		{"one version", []version{alpha}, "ruralz/v1alpha1"},
		{"the newest one", []version{alpha, beta}, "ruralz/v1beta1"},
		{"not the one that the release adds", []version{alpha, beta, added}, "ruralz/v1beta1"},
		{"not the hub's that the release adds", []version{beta, hub}, "ruralz/v1beta1"},
		{"the one that is left", []version{beta}, "ruralz/v1beta1"},
		{"none", []version{added}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := storageVersion(c.served); got != c.want {
				t.Errorf("objects are stored in %q, want %q", got, c.want)
			}
		})
	}
}

// TestDeprecatedVersion checks what the API server tells whoever names a
// deprecated version: which release removes it and what to use, for the
// deprecated version alone and within the API server's limit.
func TestDeprecatedVersion(t *testing.T) {
	served, err := definedVersions(pkgDir, milestone.Preview())
	if err != nil {
		t.Fatal(err)
	}
	// The table is the one that warns the author of a Bundle.
	for i, v := range versions() {
		notice, deprecated := convert.Deprecated(v.apiVersion)
		if got := served[i].notice; (got != nil) != deprecated || deprecated && *got != notice {
			t.Errorf("%s: the definitions have the notice %v, a Bundle %v (deprecated %v)", v.apiVersion, got, notice, deprecated)
		}
	}
	for _, c := range []struct {
		name   string
		notice *convert.Notice
		want   string // empty: not deprecated
	}{
		{"not deprecated", nil, ""},
		{"a replacement", &convert.Notice{Removal: "0.9.0", Replacement: "ruralz/v1beta1"}, "ruralz.io/v1alpha1 Route is deprecated and is removed in 0.9.0; use ruralz.io/v1beta1"},
		{"no replacement", &convert.Notice{Removal: "0.9.0"}, "ruralz.io/v1alpha1 Route is deprecated and is removed in 0.9.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			withNotice := slices.Clone(served)
			withNotice[0].notice = c.notice
			manifests, _, err := crds(withNotice)
			if err != nil {
				t.Fatal(err)
			}
			for _, doc := range parseCRDs(t, manifests) {
				if dig(t, doc, "spec", "names", "kind") != "Route" {
					continue
				}
				versions := crdVersions(t, doc, []string{"v1alpha1", "v1beta1"})
				if got, _ := versions["v1alpha1"]["deprecationWarning"].(string); got != c.want || (versions["v1alpha1"]["deprecated"] == true) != (c.want != "") {
					t.Errorf("v1alpha1 is deprecated %v with %q, want %q", versions["v1alpha1"]["deprecated"], got, c.want)
				}
				if versions["v1beta1"]["deprecated"] != nil || versions["v1beta1"]["deprecationWarning"] != nil {
					t.Errorf("v1beta1 is deprecated %v with %v", versions["v1beta1"]["deprecated"], versions["v1beta1"]["deprecationWarning"])
				}
			}
		})
	}
	served[0].notice = &convert.Notice{Removal: strings.Repeat("0", maxWarning)}
	if _, _, err := crds(served); err == nil || !strings.Contains(err.Error(), "over the API server's limit of 256") {
		t.Errorf("a warning over the limit: err = %v, want it refused", err)
	}
}

// TestCRDSizes checks that the API server takes every definition however it
// is applied. A client-side kubectl apply keeps the applied object in an
// annotation, and the annotations of an object hold 262144 bytes together.
// The object with that annotation and with the fields its writers manage,
// which name each field once, fits in one request to etcd, 1.5 MiB by
// default.
func TestCRDSizes(t *testing.T) {
	const (
		annotation     = "kubectl.kubernetes.io/last-applied-configuration"
		maxAnnotations = 262144
		maxEtcdRequest = 1.5 * (1 << 20)
	)
	eachCRD(t, func(t *testing.T, kind string, _ []string, doc map[string]any) {
		applied := map[string]any{}
		for k, v := range doc {
			applied[k] = v
		}
		meta := map[string]any{"name": dig(t, doc, "metadata", "name"), "annotations": map[string]any{}}
		applied["metadata"] = meta
		text, err := json.Marshal(applied)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(annotation) + len(text) + 1; n > maxAnnotations {
			t.Errorf("%s: the annotation of a client-side apply takes %d bytes, over the limit of %d", kind, n, maxAnnotations)
		}
		meta["annotations"] = map[string]any{annotation: string(text) + "\n"}
		stored, err := json.Marshal(applied)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(stored) + len(text); n > maxEtcdRequest {
			t.Errorf("%s: %d bytes stored with their managed fields, over the %d of a request to etcd", kind, n, int(maxEtcdRequest))
		}
	})
}

// TestCRDColumns checks the printer columns: each path names a field of the
// schema with the column's type, and the conditions and age close the row.
func TestCRDColumns(t *testing.T) {
	want := map[string][]string{
		"Upstream": {"Protocol"}, "Plugin": {"Image"}, "Policy": {"Type"}, "Consumer": {"Tier"}, "AIProvider": {"Dialect"},
		"AIModel": {"Strategy"}, "Environment": {"From", "Approval"}, "Cluster": {"Environment", "Strategy"},
	}
	eachCRD(t, func(t *testing.T, kind string, versions []string, doc map[string]any) {
		for version, entry := range crdVersions(t, doc, versions) {
			var names []string
			for _, c := range asList(entry["additionalPrinterColumns"]) {
				column := c.(map[string]any)
				names = append(names, column["name"].(string))
				path := column["jsonPath"].(string)
				if condition, ok := strings.CutPrefix(path, ".status.conditions[?(@.type==\""); ok {
					if condition != column["name"].(string)+"\")].status" {
						t.Errorf("%s %s: the column %s reads %s", kind, version, column["name"], path)
					}
					continue
				}
				if path == ".metadata.creationTimestamp" {
					continue
				}
				node := dig(t, entry, "schema", "openAPIV3Schema").(map[string]any)
				for _, field := range strings.Split(path, ".")[1:] {
					node = dig(t, node, "properties", field).(map[string]any)
				}
				if node["type"] != column["type"] {
					t.Errorf("%s %s: the column %s is a %s of the %v %s", kind, version, column["name"], column["type"], node["type"], path)
				}
			}
			if w := append(slices.Clone(want[kind]), "Accepted", "Programmed", "Age"); !slices.Equal(names, w) {
				t.Errorf("%s %s: columns %v, want %v", kind, version, names, w)
			}
		}
	})
}

// TestCRDsAreStructural walks every schema with the rules of a Kubernetes
// structural schema, which the API server checks when a definition is
// created: a type at every node, closed vocabulary, value constraints only
// inside allOf, list map keys that are required scalars.
func TestCRDsAreStructural(t *testing.T) {
	keywords := []string{
		"type", "description", "properties", "items", "additionalProperties", "required", "enum", "pattern", "format",
		"minLength", "maxLength", "minimum", "maximum", "minItems", "maxItems", "minProperties", "maxProperties", "anyOf", "allOf", "nullable",
		"x-kubernetes-int-or-string", "x-kubernetes-preserve-unknown-fields", "x-kubernetes-list-type",
		"x-kubernetes-list-map-keys", "x-kubernetes-map-type", "x-kubernetes-validations",
	}
	var walk func(t *testing.T, at string, n map[string]any)
	walk = func(t *testing.T, at string, n map[string]any) {
		t.Helper()
		for k := range n {
			if !slices.Contains(keywords, k) {
				t.Errorf("%s: keyword %s", at, k)
			}
		}
		if text, ok := n["description"].(string); ok && strings.TrimSpace(text) == "" {
			t.Errorf("%s: an empty description", at)
		}
		alternatives := n["anyOf"] != nil
		if intOrString := n["x-kubernetes-int-or-string"] == true; intOrString != alternatives || intOrString == (n["type"] != nil) {
			t.Errorf("%s: type %v beside int-or-string %v and anyOf %v", at, n["type"], intOrString, n["anyOf"])
		} else if intOrString && fmt.Sprint(n["anyOf"]) != "[map[type:integer] map[type:string]]" {
			t.Errorf("%s: anyOf %v", at, n["anyOf"])
		}
		for _, e := range asList(n["allOf"]) {
			if entry := e.(map[string]any); len(entry) != 1 || entry["pattern"] == nil {
				t.Errorf("%s: allOf entry %v", at, entry)
			}
		}
		if n["x-kubernetes-preserve-unknown-fields"] == true && n["type"] != "object" {
			t.Errorf("%s: unknown fields kept in a %v", at, n["type"])
		}
		for _, r := range asList(n["x-kubernetes-validations"]) {
			rule := r.(map[string]any)
			message, _ := rule["message"].(string)
			if rule["rule"] == "" || message == "" || strings.ContainsAny(message, "\r\n") {
				t.Errorf("%s: rule %v", at, rule)
			}
		}
		props, _ := n["properties"].(map[string]any)
		for _, name := range stringList(n["required"]) {
			if props[name] == nil {
				t.Errorf("%s: required %s is no property", at, name)
			}
		}
		for _, name := range sortedKeys(props) {
			walk(t, at+"."+name, props[name].(map[string]any))
		}
		if extra, ok := n["additionalProperties"]; ok {
			values, isSchema := extra.(map[string]any)
			if !isSchema || props != nil {
				t.Errorf("%s: additionalProperties %v beside the properties %v", at, extra, sortedKeys(props))
			}
			walk(t, at+"{}", values)
		}
		if (n["type"] == "array") != (n["items"] != nil) || (n["type"] == "array") != (n["x-kubernetes-list-type"] != nil) {
			t.Errorf("%s: a %v with items %v and list type %v", at, n["type"], n["items"], n["x-kubernetes-list-type"])
		}
		if item, ok := n["items"].(map[string]any); ok {
			walk(t, at+"[]", item)
			fields, _ := item["properties"].(map[string]any)
			for _, key := range stringList(n["x-kubernetes-list-map-keys"]) {
				field, _ := fields[key].(map[string]any)
				if !scalar(field) || !slices.Contains(stringList(item["required"]), key) {
					t.Errorf("%s: the list key %s is %v", at, key, field)
				}
			}
			if keyed := n["x-kubernetes-list-map-keys"] != nil; keyed != (n["x-kubernetes-list-type"] == "map") {
				t.Errorf("%s: list type %v with keys %v", at, n["x-kubernetes-list-type"], n["x-kubernetes-list-map-keys"])
			}
		}
	}
	eachCRD(t, func(t *testing.T, kind string, versions []string, doc map[string]any) {
		for version, schema := range openAPISchemas(t, doc, versions) {
			at := kind + " " + version
			if schema["type"] != "object" || fmt.Sprint(schema["required"]) != "[spec]" {
				t.Errorf("%s: the root is a %v that requires %v", at, schema["type"], schema["required"])
			}
			// Of metadata a definition may constrain only the name, and the
			// API server owns the shape of apiVersion and kind.
			meta := dig(t, schema, "properties", "metadata").(map[string]any)
			if len(meta) != 2 || meta["type"] != "object" || !slices.Equal(sortedKeys(meta["properties"].(map[string]any)), []string{"name"}) {
				t.Errorf("%s: metadata %v", at, meta)
			}
			for _, name := range []string{"apiVersion", "kind"} {
				if field := dig(t, schema, "properties", name).(map[string]any); len(field) != 2 || field["type"] != "string" {
					t.Errorf("%s: %s %v", at, name, field)
				}
			}
			walk(t, at, schema)
		}
	})
}

// TestCRDsRefuseSubstitution checks that every string an enum or a pattern
// constrains, and every value of another type, refuses a ${VAR} expression,
// as docs/architecture/02-configuration-model.md, "Kubernetes mapping",
// says.
func TestCRDsRefuseSubstitution(t *testing.T) {
	constrained := map[string]int{}
	var walk func(t *testing.T, version, at string, n map[string]any)
	walk = func(t *testing.T, version, at string, n map[string]any) {
		t.Helper()
		pattern, _ := n["pattern"].(string)
		if pattern != "" {
			constrained[version]++
			re, err := regexp.Compile(pattern)
			if err != nil {
				t.Errorf("%s: %v", at, err)
				return
			}
			for _, expression := range []string{"${VAR}", "${VAR:-1}", "a${VAR}"} {
				if re.MatchString(expression) {
					t.Errorf("%s: the pattern %s takes %s", at, pattern, expression)
				}
			}
		}
		if values := stringList(n["enum"]); len(values) > 0 {
			constrained[version]++
			if slices.ContainsFunc(values, func(v string) bool { return strings.Contains(v, "$") }) {
				t.Errorf("%s: the enum %v", at, values)
			}
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if child, ok := n[key].(map[string]any); ok {
				walk(t, version, at+"/"+key, child)
			}
		}
		props, _ := n["properties"].(map[string]any)
		for name, child := range props {
			walk(t, version, at+"."+name, child.(map[string]any))
		}
	}
	eachCRD(t, func(t *testing.T, kind string, versions []string, doc map[string]any) {
		for version, schema := range openAPISchemas(t, doc, versions) {
			walk(t, t.Name()+" "+version, kind+" "+version+".spec", dig(t, schema, "properties", "spec").(map[string]any))
		}
	})
	if want := servedCount(); len(constrained) != want {
		t.Errorf("constrained strings found in %v, want them in the %d versions of the two forms", constrained, want)
	}
	for version, n := range constrained {
		if n < 40 {
			t.Errorf("%s: only %d constrained strings found", version, n)
		}
	}
}

// TestCRDStatus checks that the conditions Ruralz Control writes have the
// shape of the Kubernetes Condition type.
func TestCRDStatus(t *testing.T) {
	eachCRD(t, func(t *testing.T, kind string, versions []string, doc map[string]any) {
		for version, schema := range openAPISchemas(t, doc, versions) {
			at := kind + " " + version
			conditions := dig(t, schema, "properties", "status", "properties", "conditions").(map[string]any)
			if conditions["x-kubernetes-list-type"] != "map" || fmt.Sprint(conditions["x-kubernetes-list-map-keys"]) != "[type]" {
				t.Errorf("%s: conditions are the list %v of %v", at, conditions["x-kubernetes-list-type"], conditions["x-kubernetes-list-map-keys"])
			}
			item := conditions["items"].(map[string]any)
			if got := fmt.Sprint(item["required"]); got != "[lastTransitionTime message reason status type]" {
				t.Errorf("%s: a condition requires %s", at, got)
			}
			if got := fmt.Sprint(dig(t, item, "properties", "status", "enum")); got != "[True False Unknown]" {
				t.Errorf("%s: a condition's status is one of %s", at, got)
			}
			if got := sortedKeys(item["properties"].(map[string]any)); !slices.Equal(got, []string{"lastTransitionTime", "message", "observedGeneration", "reason", "status", "type"}) {
				t.Errorf("%s: a condition has %v", at, got)
			}
		}
	})
}

// TestCRDsKeepEverySpecField checks that no field of a version's rendered
// view is missing in that version of the definitions: the API server drops
// what it does not name.
func TestCRDsKeepEverySpecField(t *testing.T) {
	views := map[string]map[string]any{}
	for _, v := range versions() {
		data, err := os.ReadFile(filepath.Join(viewDir(v), outputs()[rendered]))
		if err != nil {
			t.Fatal(err)
		}
		views[v.name] = definitions(t, decode(t, data))
	}
	var compare func(t *testing.T, defs map[string]any, at string, n, crd map[string]any)
	compare = func(t *testing.T, defs map[string]any, at string, n, crd map[string]any) {
		t.Helper()
		if ref, ok := n["$ref"].(string); ok {
			n = defs[strings.TrimPrefix(ref, defsPrefix)].(map[string]any)
		}
		props, _ := n["properties"].(map[string]any)
		lowered, _ := crd["properties"].(map[string]any)
		if got, want := sortedKeys(lowered), sortedKeys(props); !slices.Equal(got, want) {
			t.Errorf("%s has the fields %v, want %v", at, got, want)
			return
		}
		for name, child := range props {
			compare(t, defs, at+"."+name, child.(map[string]any), lowered[name].(map[string]any))
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if child, ok := n[key].(map[string]any); ok {
				compare(t, defs, at+"/"+key, child, crd[key].(map[string]any))
			}
		}
	}
	eachCRD(t, func(t *testing.T, kind string, versions []string, doc map[string]any) {
		for version, schema := range openAPISchemas(t, doc, versions) {
			defs := views[version]
			compare(t, defs, kind+" "+version+".spec", dig(t, defs[kind], "properties", "spec").(map[string]any), dig(t, schema, "properties", "spec").(map[string]any))
		}
	})
}

// TestPreservedFields checks that only the content the configuration model
// leaves to Ruralz Control is stored without a schema.
func TestPreservedFields(t *testing.T) {
	got := map[string][]string{}
	var walk func(version, at string, n map[string]any)
	walk = func(version, at string, n map[string]any) {
		if n["x-kubernetes-preserve-unknown-fields"] == true {
			got[version] = append(got[version], at)
		}
		props, _ := n["properties"].(map[string]any)
		for _, name := range sortedKeys(props) {
			walk(version, at+"."+name, props[name].(map[string]any))
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if child, ok := n[key].(map[string]any); ok {
				walk(version, at+"[]", child)
			}
		}
	}
	eachCRD(t, func(t *testing.T, kind string, versions []string, doc map[string]any) {
		for version, schema := range openAPISchemas(t, doc, versions) {
			walk(t.Name()+" "+version, kind, schema)
		}
	})
	if want := servedCount(); len(got) != want {
		t.Errorf("fields stored without a schema in %v, want them in the %d versions of the two forms", got, want)
	}
	for version, fields := range got {
		if want := []string{"Plugin.spec.configSchema", "Policy.spec.config"}; !slices.Equal(fields, want) {
			t.Errorf("%s: fields stored without a schema: %v, want %v", version, fields, want)
		}
	}
}

// TestControlOnlyList checks the generated list: one row per check with the
// fields it covers, a reason, and the semantic checks no schema states.
func TestControlOnlyList(t *testing.T) {
	_, list := crdsAt(t, milestone.Released())
	text := string(list)
	if !strings.HasPrefix(text, "<!-- Code generated by schemagen") {
		t.Errorf("the list starts with %.60q", text)
	}
	rows := map[string]string{}
	for line := range strings.Lines(text) {
		if cells := strings.Split(strings.Trim(line, "|\n "), " | "); strings.HasPrefix(line, "| ") && len(cells) == 3 {
			rows[cells[0]] = cells[1] + " / " + cells[2]
		}
	}
	for what, want := range map[string]string{
		"The `Policy` the field names exists":            "`Route.spec.policies[].name`",
		"The `Upstream` the field names exists":          "`Route.spec.composition.steps[].upstream`",
		"The `Environment` the field names exists":       "`Cluster.spec.environment`",
		"The CEL expression compiles to its result type": "`Policy.spec.when`",
		"The content of the field is valid":              "`Plugin.spec.configSchema`, `Policy.spec.config` / The CRD stores the field without a schema",
		"No value stands in the list twice":              "`Route.spec.match.hosts`",
		"Every semantic check of the [configuration model](../../docs/architecture/02-configuration-model.md#semantic-validation)": "Every kind",
	} {
		if !strings.Contains(rows[what], want) {
			t.Errorf("row %q = %q, want %q", what, rows[what], want)
		}
	}
	for _, r := range [][]string{{"a|b", `a\|b`}, {"plain", "plain"}} {
		if got := cell(r[0]); got != r[1] {
			t.Errorf("cell(%q) = %q, want %q", r[0], got, r[1])
		}
	}
}

// TestCRDErrors checks the views the definitions refuse.
func TestCRDErrors(t *testing.T) {
	kind := func(names string, defs string) string {
		return `{"properties": {"apiVersion": {"const": "ruralz/v1alpha1"}, "kind": {"enum": [` + names + `]}}, "$defs": {` + defs + `}}`
	}
	cases := []struct{ name, view, want string }{
		{"no JSON", `{`, "unexpected EOF"},
		{"another group", `{"properties": {"apiVersion": {"const": "other/v1"}}}`, `the view's apiVersion "other/v1" is not ruralz/<version>`},
		{"no version", `{"properties": {"apiVersion": {"const": "ruralz"}}}`, `the view's apiVersion "ruralz" is not`},
		{"a kind without names", kind(`"Widget"`, ``), "the kind Widget has no CustomResourceDefinition names"},
		{"a kind without a definition", kind(`"Route"`, ``), "no definition Route with metadata and a spec"},
		{"a kind without a name", kind(`"Route"`, `"Route": {"properties": {"spec": {"type": "object", "additionalProperties": false}, "metadata": {"type": "object"}}}`), "Route.metadata has no name"},
		{"a spec without a form", kind(`"Route"`, `"Route": {"properties": {"spec": {"type": "object", "if": {}}, "metadata": {}}}`), "Route.spec: the keyword if has no form"},
		{"a missing kind", kind(``, ``), "the rendered view has no kind AIModel, AIProvider, Cluster"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := crds([]definedVersion{{view: []byte(c.view), storage: true}}); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
	served, err := definedVersions(pkgDir, milestone.Preview())
	if err != nil {
		t.Fatal(err)
	}
	alpha, beta := served[0], served[1]
	fewer := bytes.Replace(beta.view, []byte("\"Gateway\","), nil, 1)
	both, second := alpha, beta
	both.storage, second.view = true, fewer
	for _, c := range []struct {
		name   string
		served []definedVersion
		want   string
	}{
		{"no version", nil, "0 of 0 versions are the storage version, want 1"},
		{"no storage version", []definedVersion{alpha}, "0 of 1 versions are the storage version, want 1"},
		{"two storage versions", []definedVersion{both, beta}, "2 of 2 versions are the storage version, want 1"},
		{"one version twice", []definedVersion{alpha, alpha}, "two views of ruralz/v1alpha1"},
		{"versions of other kinds", []definedVersion{alpha, second}, "ruralz/v1alpha1 has the kinds [Gateway Upstream"},
	} {
		if _, _, err := crds(c.served); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	if _, err := definedVersions(filepath.Join(t.TempDir(), "v1alpha1"), milestone.Preview()); err == nil {
		t.Error("a directory without the source packages was accepted")
	}
	for _, v := range []any{nil, 1.5, []any{nil}, map[string]any{"a": struct{}{}}} {
		if _, err := yamlNode(v); err == nil {
			t.Errorf("yamlNode(%v) was accepted", v)
		}
	}
}
