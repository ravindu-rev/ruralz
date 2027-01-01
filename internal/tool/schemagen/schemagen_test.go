// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	pkgDir    = "../../../pkg/config/v1alpha1"
	schemaDir = "../../../api/schema/ruralz/v1alpha1"
)

// sourceDir is the directory of the Go sources of v, and viewDir the one of
// its generated schema files.
func sourceDir(v version) string { return "../../../pkg/config/" + v.name }

func viewDir(v version) string { return "../../../api/schema/" + v.apiVersion }

// versionInput reads the source package of v.
func versionInput(t *testing.T, v version) input {
	t.Helper()
	in, err := readInput(sourceDir(v))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// realInput reads the source package of ruralz/v1alpha1. What a test finds
// in it holds for ruralz/v1beta1 too, whose types are the same
// (TestVersionsAgree).
func realInput(t *testing.T) input {
	t.Helper()
	return versionInput(t, v1alpha1Version())
}

// fixtureInput is the input of fixture kinds, whose fields use the scalar
// types of ruralz/v1alpha1.
func fixtureInput(info sourceInfo, resources ...reflect.Type) input {
	v := v1alpha1Version()
	v.resources, v.configs = resources, nil
	return input{version: v, source: info}
}

// TestCommittedSchemaIsCurrent fails when the committed schema files of a
// version differ from what its Go types generate; run `make generate`.
func TestCommittedSchemaIsCurrent(t *testing.T) {
	for _, ver := range versions() {
		in := versionInput(t, ver)
		for v, name := range outputs() {
			got, err := generate(in, v)
			if err != nil {
				t.Fatalf("%s: %s: %v", ver.apiVersion, v, err)
			}
			want, err := os.ReadFile(filepath.Join(viewDir(ver), name)) //nolint:gosec // Test reads the committed schema files.
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s of %s is stale; run `make generate`", name, ver.apiVersion)
			}
		}
	}
}

func TestDeterministic(t *testing.T) {
	in := realInput(t)
	a, err := generate(in, rendered)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		b, err := generate(realInput(t), rendered)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a, b) {
			t.Fatal("output differs between runs")
		}
	}
	if !bytes.HasSuffix(a, []byte("}\n")) || bytes.Contains(a, []byte("\r")) {
		t.Fatal("output must end with a newline and use LF line endings")
	}
	escape := `\` + "u00" // encoding/json writes <, > and & as this prefix plus hex when HTML-escaping
	if bytes.Contains(a, []byte(escape+"3c")) || bytes.Contains(a, []byte(escape+"26")) {
		t.Fatal("output must not HTML-escape")
	}
}

func decode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func dig(t *testing.T, m any, path ...string) any {
	t.Helper()
	for _, p := range path {
		obj, ok := m.(map[string]any)
		if !ok {
			t.Fatalf("path %v: %q is not an object", path, p)
		}
		m, ok = obj[p]
		if !ok {
			t.Fatalf("path %v: no %q", path, p)
		}
	}
	return m
}

func TestViewsDiffer(t *testing.T) {
	in := realInput(t)
	auth, err := generate(in, authoring)
	if err != nil {
		t.Fatal(err)
	}
	rend, err := generate(in, rendered)
	if err != nil {
		t.Fatal(err)
	}
	a, r := decode(t, auth), decode(t, rend)

	port := dig(t, r, "$defs", "Listener", "properties", "port").(map[string]any)
	if port["type"] != "integer" || port["anyOf"] != nil {
		t.Errorf("rendered port = %v", port)
	}
	aport := dig(t, a, "$defs", "Listener", "properties", "port").(map[string]any)
	anyOf, _ := aport["anyOf"].([]any)
	if len(anyOf) != 2 || !strings.Contains(anyOf[1].(map[string]any)["$ref"].(string), "Substitution") {
		t.Errorf("authoring port = %v", aport)
	}
	// Substitution is never offered in ref, secret or CEL fields, or the envelope.
	for _, path := range [][]string{
		{"$defs", "PolicyRef", "properties", "name"},
		{"$defs", "Certificate", "properties", "certificate"},
		{"$defs", "RouteMatch", "properties", "when"},
		{"$defs", "ObjectMeta", "properties", "name"},
	} {
		if dig(t, a, path...).(map[string]any)["anyOf"] != nil {
			t.Errorf("%v accepts substitution", path)
		}
	}
	if _, ok := dig(t, a, "$defs").(map[string]any)["Substitution"]; !ok {
		t.Error("authoring view lacks the Substitution definition")
	}
	if _, ok := dig(t, r, "$defs").(map[string]any)["Substitution"]; ok {
		t.Error("rendered view has the Substitution definition")
	}
}

func TestKeywords(t *testing.T) {
	out, err := generate(realInput(t), rendered)
	if err != nil {
		t.Fatal(err)
	}
	s := decode(t, out)
	cases := []struct {
		path []string
		want string
	}{
		{[]string{"$defs", "RouteSpec", "properties", "policies", "x-ruralz-list"}, `{"key":"name","type":"orderedMap"}`},
		{[]string{"$defs", "RouteMatch", "properties", "when", "x-ruralz-cel"}, `{"result":"bool","variables":["request","source","now","region"]}`},
		{[]string{"$defs", "RateLimitConfig", "properties", "cost", "x-ruralz-cel"}, `{"result":"int","variables":["request","source","route","consumer","auth","now","region"]}`},
		{[]string{"$defs", "PolicyRef", "properties", "name", "x-ruralz-ref"}, `"Policy"`},
		{[]string{"$defs", "Certificate", "properties", "privateKey", "x-ruralz-secret"}, `true`},
		{[]string{"$defs", "PluginSpec", "properties", "capabilities", "x-ruralz-impact"}, `["plugin","security"]`},
		{[]string{"$defs", "ListenerTLS", "properties", "minVersion", "default"}, `"1.3"`},
		{[]string{"$defs", "Limits", "properties", "maxBufferedBytes", "default"}, `536870912`},
		{[]string{"$defs", "AuthUpstreamOAuth2Config", "properties", "timeout", "default"}, `"2s"`},
		{[]string{"$defs", "RateLimitConfig", "properties", "limits", "minItems"}, `1`},
		{[]string{"$defs", "PathMatch", "allOf"}, `[{"oneOf":[{"required":["exact"]},{"required":["prefix"]},{"required":["template"]},{"required":["regex"]}]}]`},
		{[]string{"$defs", "UpstreamSpec", "allOf"}, `[{"not":{"required":["endpoints","discovery"]}}]`},
		{[]string{"$defs", "JWTBinding", "properties", "subject", "minLength"}, `1`},
		{[]string{"$defs", "JWTBinding", "properties", "claims", "minProperties"}, `1`},
		// requiredIf rules: hashKey with ring-hash, plugin with type plugin.
		{[]string{"$defs", "LoadBalancing", "allOf"}, `[{"if":{"properties":{"algorithm":{"const":"ring-hash"}},"required":["algorithm"]},"then":{"required":["hashKey"]}}]`},
		// A step's maxBodyBytes is at least 1 byte, as an integer or a quantity.
		{[]string{"$defs", "CompositionStep", "properties", "maxBodyBytes", "minimum"}, `1`},
		// A variable of a later schema level than its field says which, in a map beside
		// the expressions.
		{[]string{"$defs", "RouteMatch", "properties", "when", "x-ruralz-since-variables"}, `{"region":4}`},
		{[]string{"$defs", "GraphQLOperation", "properties", "variables", "additionalProperties", "x-ruralz-since-variables"}, `{"region":4}`},
		// An enum value of a later schema level says which.
		{[]string{"$defs", "PolicyType", "x-ruralz-since-values"}, `{"ai.mcp":2,"auth.jwt-sign":1,"validation.graphql":2}`},
	}
	for _, c := range cases {
		got, err := json.Marshal(dig(t, s, c.path...))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != c.want {
			t.Errorf("%v = %s, want %s", c.path, got, c.want)
		}
	}
	// A variable that came with its field has no level of its own.
	for _, f := range [][2]string{{"AIModelCandidate", "when"}, {"Messaging", "topicExpression"}} {
		if v, ok := dig(t, s, "$defs", f[0], "properties", f[1]).(map[string]any)["x-ruralz-since-variables"]; ok {
			t.Errorf("%s.%s: x-ruralz-since-variables = %v, want none", f[0], f[1], v)
		}
	}
	// Closed and open configs.
	if dig(t, s, "$defs", "AuthMTLSConfig", "additionalProperties") != false {
		t.Error("auth.mtls config must be closed")
	}
	if dig(t, s, "$defs", "RateLimitConfig", "additionalProperties") != false {
		t.Error("ratelimit config must be closed: every field is registered")
	}
	if _, ok := dig(t, s, "$defs", "AuthJWTConfig").(map[string]any)["additionalProperties"]; ok {
		t.Error("auth.jwt config must be open until its feature fields are registered")
	}
	// Every Policy type selects a config, and type plugin requires
	// plugin: one requiredIf rule beside the 26 config dispatches.
	n, requiredIf := 0, 0
	for _, rule := range dig(t, s, "$defs", "PolicySpec", "allOf").([]any) {
		if _, ok := dig(t, rule, "then").(map[string]any)["properties"]; ok {
			n++
			continue
		}
		got, err := json.Marshal(rule)
		if err != nil {
			t.Fatal(err)
		}
		if want := `{"if":{"properties":{"type":{"const":"plugin"}},"required":["type"]},"then":{"required":["plugin"]}}`; string(got) != want {
			t.Errorf("PolicySpec rule %s, want %s", got, want)
		}
		requiredIf++
	}
	if n != 26 || requiredIf != 1 {
		t.Errorf("PolicySpec dispatches %d types and has %d requiredIf rules, want 26 and 1", n, requiredIf)
	}
}

// TestSinceOfEnumValues checks +ruralz:since on the constants of an enum: the
// values of a later level stand in x-ruralz-since-values, an enum without one
// has no such keyword, and a level below 1 is refused.
func TestSinceOfEnumValues(t *testing.T) {
	def := func(markers string) (schema, error) {
		src := "// PlannedProto is an enum.\ntype PlannedProto string\n\nconst (\n\t// PA is a value.\n\tPA PlannedProto = \"a\"\n\t// PB is a value.\n" + markers + "\tPB PlannedProto = \"b\"\n)\n"
		g := &generator{in: fixtureInput(parseTemp(t, src)), defs: map[string]schema{}, building: map[string]bool{}}
		_, err := g.stringDef(reflect.TypeFor[PlannedProto]())
		return g.defs["PlannedProto"], err
	}
	s, err := def("")
	if _, ok := s["x-ruralz-since-values"]; err != nil || ok {
		t.Errorf("no level: definition %v, %v", s, err)
	}
	s, err = def("\t// +ruralz:since=3\n\t// +ruralz:planned=M4\n")
	got, _ := json.Marshal(s)
	if want := `{"description":"PlannedProto is an enum.","enum":["a","b"],"type":"string","x-ruralz-since-values":{"b":3}}`; err != nil || string(got) != want {
		t.Errorf("a level: definition %s, %v, want %s", got, err, want)
	}
	for _, bad := range []string{"0", "-1", "x", "1.5"} {
		if _, err := def("\t// +ruralz:since=" + bad + "\n"); err == nil || !strings.Contains(err.Error(), `type PlannedProto: the constant "b": +ruralz:since=`+bad+": want a level of 1 or more") {
			t.Errorf("level %s: err = %v", bad, err)
		}
	}
}

func TestFieldMinProperties(t *testing.T) {
	// +ruralz:minProperties on a map field emits minProperties on the
	// field's object schema, in both views.
	info, err := parseSources([]string{"fixture_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []view{authoring, rendered} {
		out, err := generate(fixtureInput(info, reflect.TypeFor[MapMinProperties]()), v)
		if err != nil {
			t.Fatal(err)
		}
		s := decode(t, out)
		for field, want := range map[string]string{
			"claims":  `{"additionalProperties":{"type":"string"},"description":"Claims needs an entry.","minProperties":1,"type":"object"}`,
			"weights": `2`,
		} {
			p := dig(t, s, "$defs", "MapMinPropertiesSpec", "properties", field)
			if field == "weights" {
				p = p.(map[string]any)["minProperties"]
			}
			got, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("view %v: %s = %s, want %s", v, field, got, want)
			}
		}
	}
}

func TestParseDoc(t *testing.T) {
	src := `package p

// T is a type.
// +ruralz:exactlyOneOf=a,b
type T struct {
	// A is a field
	// spanning two lines.
	// +ruralz:required
	// +ruralz:pattern=^x$
	A string ` + "`json:\"a\"`" + `
}
`
	path := filepath.Join(t.TempDir(), "p.go")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := parseSources([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	f := info["T"].fields["A"]
	if f.description != "A is a field spanning two lines." {
		t.Errorf("description = %q", f.description)
	}
	if m, ok := f.get("pattern"); !ok || m.value != "^x$" {
		t.Errorf("pattern marker = %+v", m)
	}
	if _, ok := f.get("required"); !ok {
		t.Error("required marker lost")
	}
	if m, _ := info["T"].doc.get("exactlyOneOf"); m.value != "a,b" {
		t.Errorf("type marker = %+v", m)
	}

	for _, bad := range []string{"// +ruralz:bogus", "// +ruralz:required=yes", "// +ruralz:ref", "// +ruralz:ref="} {
		src := "package p\n\n" + bad + "\ntype U string\n"
		path := filepath.Join(t.TempDir(), "bad.go")
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := parseSources([]string{path}); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestListKeyword(t *testing.T) {
	for _, bad := range []string{"map", "orderedMap,key=", "set,key=name", "list", "map,name"} {
		if _, err := listKeyword(bad); err == nil {
			t.Errorf("listKeyword(%q): want an error", bad)
		}
	}
}

func TestRuleViolations(t *testing.T) {
	info, err := parseSources([]string{"fixture_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		typ  reflect.Type
		want string
	}{
		{reflect.TypeFor[OptionalBool](), "optional bool or number must be a pointer"},
		{reflect.TypeFor[UnmarkedList](), "needs +ruralz:list"},
		{reflect.TypeFor[BadRef](), "is not a kind"},
		{reflect.TypeFor[UnmarkedSecret](), "+ruralz:secret must mark"},
		{reflect.TypeFor[BadOneOf](), "names unknown field"},
		{reflect.TypeFor[NoOmitempty](), "optional field needs omitempty"},
		{reflect.TypeFor[ValueDefault](), "a field with a default must be a pointer"},
		{reflect.TypeFor[BadEnumDefault](), "is not a Mode value"},
		// Rules added for M1 (SEC "Secrets" rule 7; defaults valid by
		// construction).
		{reflect.TypeFor[SecretNoImpact](), "needs +ruralz:impact with security"},
		{reflect.TypeFor[RequiredDefault](), "a required field takes no default"},
		{reflect.TypeFor[RangeDefault](), "above the maximum"},
		{reflect.TypeFor[PatternDefault](), "does not match the pattern"},
		{reflect.TypeFor[LengthDefault](), "longer than maxLength"},
		{reflect.TypeFor[ImpactOrder](), "ascending order"},
		{reflect.TypeFor[ImpactUnknown](), "unknown impact class"},
		{reflect.TypeFor[ImpactTwice](), "given twice"},
		// minProperties on a field is for maps only.
		{reflect.TypeFor[StringMinProperties](), "minProperties on a field is only for maps"},
		{reflect.TypeFor[NegMinProperties](), "want a non-negative integer"},
	}
	for _, c := range cases {
		_, err := generate(fixtureInput(info, c.typ), rendered)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.typ.Name(), err, c.want)
		}
	}
	if _, err := generate(fixtureInput(info, reflect.TypeFor[Good]()), authoring); err != nil {
		t.Errorf("Good: %v", err)
	}
}
