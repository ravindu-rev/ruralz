// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
)

const crdDir = "../../../deploy/crds"

// realCRDs generates the CustomResourceDefinitions from the Go types.
func realCRDs(t *testing.T) (manifests, list []byte) {
	t.Helper()
	view, err := generate(realInput(t), rendered)
	if err != nil {
		t.Fatal(err)
	}
	manifests, list, err = crds(view)
	if err != nil {
		t.Fatal(err)
	}
	return manifests, list
}

// TestCommittedCRDsAreCurrent fails when the committed definitions differ
// from what the Go types generate, the drift check of
// docs/adr/0016-kubernetes-helm-and-crds.md; run `make generate`.
func TestCommittedCRDsAreCurrent(t *testing.T) {
	manifests, list := realCRDs(t)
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
		again, listAgain := realCRDs(t)
		if !bytes.Equal(again, manifests) || !bytes.Equal(listAgain, list) {
			t.Fatal("two runs wrote different files")
		}
	}
}

// manifestDocs parses the committed file as an applying client does and
// returns each document as a JSON value.
func manifestDocs(t *testing.T) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(crdDir, crdFile))
	if err != nil {
		t.Fatal(err)
	}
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

// openAPISchema returns the schema of the one version of a definition.
func openAPISchema(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	versions, _ := dig(t, doc, "spec", "versions").([]any)
	if len(versions) != 1 {
		t.Fatalf("%d versions, want 1", len(versions))
	}
	return dig(t, versions[0], "schema", "openAPIV3Schema").(map[string]any)
}

// TestCRDNames checks the group, version, names, scope and conversion of
// every kind (docs/adr/0016-kubernetes-helm-and-crds.md).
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
	docs := manifestDocs(t)
	if len(docs) != len(want) {
		t.Fatalf("%d definitions, want %d", len(docs), len(want))
	}
	for i, w := range want {
		doc := docs[i]
		names := dig(t, doc, "spec", "names").(map[string]any)
		version := dig(t, doc, "spec", "versions").([]any)[0].(map[string]any)
		got := map[string]any{
			"apiVersion": doc["apiVersion"], "kind": doc["kind"], "name": dig(t, doc, "metadata", "name"),
			"group": dig(t, doc, "spec", "group"), "scope": dig(t, doc, "spec", "scope"),
			"conversion": dig(t, doc, "spec", "conversion", "strategy"),
			"resource":   names["kind"], "list": names["listKind"], "plural": names["plural"], "singular": names["singular"],
			"short": fmt.Sprint(names["shortNames"]), "categories": fmt.Sprint(names["categories"]),
			"version": version["name"], "served": version["served"], "storage": version["storage"],
			"status": fmt.Sprint(dig(t, version, "subresources", "status")),
		}
		for field, value := range map[string]any{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition", "name": w.plural + ".ruralz.io",
			"group": "ruralz.io", "scope": w.scope, "conversion": "None",
			"resource": w.kind, "list": w.kind + "List", "plural": w.plural, "singular": strings.ToLower(w.kind),
			"short": "[" + w.short + "]", "categories": "[ruralz]",
			"version": "v1alpha1", "served": true, "storage": true, "status": "map[]",
		} {
			if got[field] != value {
				t.Errorf("%s: %s = %v, want %v", w.kind, field, got[field], value)
			}
		}
	}
}

// TestCRDColumns checks the printer columns: each path names a field of the
// schema with the column's type, and the conditions and age close the row.
func TestCRDColumns(t *testing.T) {
	want := map[string][]string{
		"Upstream": {"Protocol"}, "Plugin": {"Image"}, "Policy": {"Type"}, "Consumer": {"Tier"}, "AIProvider": {"Dialect"},
		"AIModel": {"Strategy"}, "Environment": {"From", "Approval"}, "Cluster": {"Environment", "Strategy"},
	}
	for _, doc := range manifestDocs(t) {
		kind := dig(t, doc, "spec", "names", "kind").(string)
		schema := openAPISchema(t, doc)
		columns, _ := dig(t, doc, "spec", "versions").([]any)[0].(map[string]any)["additionalPrinterColumns"].([]any)
		var names []string
		for _, c := range columns {
			column := c.(map[string]any)
			names = append(names, column["name"].(string))
			path := column["jsonPath"].(string)
			if condition, ok := strings.CutPrefix(path, ".status.conditions[?(@.type==\""); ok {
				if condition != column["name"].(string)+"\")].status" {
					t.Errorf("%s: the column %s reads %s", kind, column["name"], path)
				}
				continue
			}
			if path == ".metadata.creationTimestamp" {
				continue
			}
			node := schema
			for _, field := range strings.Split(path, ".")[1:] {
				node = dig(t, node, "properties", field).(map[string]any)
			}
			if node["type"] != column["type"] {
				t.Errorf("%s: the column %s is a %s of the %v %s", kind, column["name"], column["type"], node["type"], path)
			}
		}
		if w := append(slices.Clone(want[kind]), "Accepted", "Programmed", "Age"); !slices.Equal(names, w) {
			t.Errorf("%s: columns %v, want %v", kind, names, w)
		}
	}
}

// TestCRDsAreStructural walks every schema with the rules of a Kubernetes
// structural schema, which the API server checks when a definition is
// created: a type at every node, closed vocabulary, value constraints only
// inside allOf, list map keys that are required scalars.
func TestCRDsAreStructural(t *testing.T) {
	keywords := []string{
		"type", "description", "properties", "items", "additionalProperties", "required", "enum", "pattern", "format",
		"minLength", "maxLength", "minimum", "maximum", "minItems", "maxItems", "minProperties", "maxProperties", "anyOf", "allOf",
		"x-kubernetes-int-or-string", "x-kubernetes-preserve-unknown-fields", "x-kubernetes-list-type",
		"x-kubernetes-list-map-keys", "x-kubernetes-validations",
	}
	var walk func(at string, n map[string]any)
	walk = func(at string, n map[string]any) {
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
			walk(at+"."+name, props[name].(map[string]any))
		}
		if extra, ok := n["additionalProperties"]; ok {
			values, isSchema := extra.(map[string]any)
			if !isSchema || props != nil {
				t.Errorf("%s: additionalProperties %v beside the properties %v", at, extra, sortedKeys(props))
			}
			walk(at+"{}", values)
		}
		if (n["type"] == "array") != (n["items"] != nil) || (n["type"] == "array") != (n["x-kubernetes-list-type"] != nil) {
			t.Errorf("%s: a %v with items %v and list type %v", at, n["type"], n["items"], n["x-kubernetes-list-type"])
		}
		if item, ok := n["items"].(map[string]any); ok {
			walk(at+"[]", item)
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
	for _, doc := range manifestDocs(t) {
		kind := dig(t, doc, "spec", "names", "kind").(string)
		schema := openAPISchema(t, doc)
		if schema["type"] != "object" || fmt.Sprint(schema["required"]) != "[spec]" {
			t.Errorf("%s: the root is a %v that requires %v", kind, schema["type"], schema["required"])
		}
		// Of metadata a definition may constrain only the name, and the
		// API server owns the shape of apiVersion and kind.
		meta := dig(t, schema, "properties", "metadata").(map[string]any)
		if len(meta) != 2 || meta["type"] != "object" || !slices.Equal(sortedKeys(meta["properties"].(map[string]any)), []string{"name"}) {
			t.Errorf("%s: metadata %v", kind, meta)
		}
		for _, name := range []string{"apiVersion", "kind"} {
			if field := dig(t, schema, "properties", name).(map[string]any); len(field) != 2 || field["type"] != "string" {
				t.Errorf("%s: %s %v", kind, name, field)
			}
		}
		walk(kind, schema)
		// kubectl apply keeps the applied object in an annotation, whose
		// limit is 262144 bytes.
		size, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if len(size) >= 262144 {
			t.Errorf("%s: %d bytes are more than kubectl apply stores", kind, len(size))
		}
	}
}

// TestCRDsRefuseSubstitution checks that every string an enum or a pattern
// constrains, and every value of another type, refuses a ${VAR} expression,
// as docs/architecture/02-configuration-model.md, "Kubernetes mapping",
// says.
func TestCRDsRefuseSubstitution(t *testing.T) {
	constrained := 0
	var walk func(at string, n map[string]any)
	walk = func(at string, n map[string]any) {
		pattern, _ := n["pattern"].(string)
		if pattern != "" {
			constrained++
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
			constrained++
			if slices.ContainsFunc(values, func(v string) bool { return strings.Contains(v, "$") }) {
				t.Errorf("%s: the enum %v", at, values)
			}
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if child, ok := n[key].(map[string]any); ok {
				walk(at+"/"+key, child)
			}
		}
		props, _ := n["properties"].(map[string]any)
		for name, child := range props {
			walk(at+"."+name, child.(map[string]any))
		}
	}
	for _, doc := range manifestDocs(t) {
		walk(dig(t, doc, "spec", "names", "kind").(string)+".spec", dig(t, openAPISchema(t, doc), "properties", "spec").(map[string]any))
	}
	if constrained < 40 {
		t.Errorf("only %d constrained strings found", constrained)
	}
}

// TestCRDStatus checks that the conditions Ruralz Control writes have the
// shape of the Kubernetes Condition type.
func TestCRDStatus(t *testing.T) {
	for _, doc := range manifestDocs(t) {
		conditions := dig(t, openAPISchema(t, doc), "properties", "status", "properties", "conditions").(map[string]any)
		if conditions["x-kubernetes-list-type"] != "map" || fmt.Sprint(conditions["x-kubernetes-list-map-keys"]) != "[type]" {
			t.Errorf("conditions are the list %v of %v", conditions["x-kubernetes-list-type"], conditions["x-kubernetes-list-map-keys"])
		}
		item := conditions["items"].(map[string]any)
		if got := fmt.Sprint(item["required"]); got != "[lastTransitionTime message reason status type]" {
			t.Errorf("a condition requires %s", got)
		}
		if got := fmt.Sprint(dig(t, item, "properties", "status", "enum")); got != "[True False Unknown]" {
			t.Errorf("a condition's status is one of %s", got)
		}
		if got := sortedKeys(item["properties"].(map[string]any)); !slices.Equal(got, []string{"lastTransitionTime", "message", "observedGeneration", "reason", "status", "type"}) {
			t.Errorf("a condition has %v", got)
		}
	}
}

// TestCRDsKeepEverySpecField checks that no field of the rendered view is
// missing in the definitions: the API server drops what they do not name.
func TestCRDsKeepEverySpecField(t *testing.T) {
	view := committed(t, rendered)
	defs := definitions(t, view)
	var compare func(at string, n, crd map[string]any)
	compare = func(at string, n, crd map[string]any) {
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
			compare(at+"."+name, child.(map[string]any), lowered[name].(map[string]any))
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if child, ok := n[key].(map[string]any); ok {
				compare(at+"/"+key, child, crd[key].(map[string]any))
			}
		}
	}
	for _, doc := range manifestDocs(t) {
		kind := dig(t, doc, "spec", "names", "kind").(string)
		compare(kind+".spec", dig(t, defs[kind], "properties", "spec").(map[string]any), dig(t, openAPISchema(t, doc), "properties", "spec").(map[string]any))
	}
}

// TestPreservedFields checks that only the content the configuration model
// leaves to Ruralz Control is stored without a schema.
func TestPreservedFields(t *testing.T) {
	var got []string
	var walk func(at string, n map[string]any)
	walk = func(at string, n map[string]any) {
		if n["x-kubernetes-preserve-unknown-fields"] == true {
			got = append(got, at)
		}
		props, _ := n["properties"].(map[string]any)
		for _, name := range sortedKeys(props) {
			walk(at+"."+name, props[name].(map[string]any))
		}
		for _, key := range []string{"items", "additionalProperties"} {
			if child, ok := n[key].(map[string]any); ok {
				walk(at+"[]", child)
			}
		}
	}
	for _, doc := range manifestDocs(t) {
		walk(dig(t, doc, "spec", "names", "kind").(string), openAPISchema(t, doc))
	}
	if want := []string{"Plugin.spec.configSchema", "Policy.spec.config"}; !slices.Equal(got, want) {
		t.Errorf("fields stored without a schema: %v, want %v", got, want)
	}
}

// TestControlOnlyList checks the generated list: one row per check with the
// fields it covers, a reason, and the semantic checks no schema states.
func TestControlOnlyList(t *testing.T) {
	_, list := realCRDs(t)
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
			if _, _, err := crds([]byte(c.view)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
	for _, v := range []any{nil, 1.5, []any{nil}, map[string]any{"a": struct{}{}}} {
		if _, err := yamlNode(v); err == nil {
			t.Errorf("yamlNode(%v) was accepted", v)
		}
	}
}
