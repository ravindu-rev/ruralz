// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/open-policy-agent/opa/v1/ast"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestAllowlistPinsOPA pins the allowlist to the linked OPA
// (docs/adr/0019-expressions-authorization-comprehension-stop.md,
// "Amendment trigger"): every built-in OPA declares is in exactly one of
// Allowed and Excluded, each listed name exists, every nondeterministic
// built-in is excluded, and the capabilities hold the allowed ones alone.
func TestAllowlistPinsOPA(t *testing.T) {
	declared := map[string]*ast.Builtin{}
	for _, b := range ast.CapabilitiesForThisVersion().Builtins {
		declared[b.Name] = b
	}
	allowed := Allowed()
	excluded := Excluded()
	for _, n := range allowed {
		if _, ok := declared[n]; !ok {
			t.Errorf("allowed %s is no built-in of the linked OPA", n)
		}
		if _, ok := excluded[n]; ok {
			t.Errorf("%s is both allowed and excluded", n)
		}
	}
	for n := range excluded {
		if _, ok := declared[n]; !ok {
			t.Errorf("excluded %s is no built-in of the linked OPA", n)
		}
	}
	for n, b := range declared {
		_, ex := excluded[n]
		if !slices.Contains(allowed, n) && !ex {
			t.Errorf("built-in %s of the linked OPA is neither allowed nor excluded: classify it and amend ADR-0019", n)
		}
		if b.Nondeterministic && !ex {
			t.Errorf("nondeterministic built-in %s is not excluded", n)
		}
	}
	var got []string
	for _, b := range Capabilities().Builtins {
		got = append(got, b.Name)
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(allowed))
	if !slices.Equal(got, want) {
		t.Errorf("Capabilities() holds %d built-ins, want the %d allowed", len(got), len(want))
	}
	if caps := Capabilities(); caps.AllowNet == nil || len(caps.AllowNet) != 0 {
		t.Errorf("AllowNet = %v, want an empty list: no network", caps.AllowNet)
	}
}

// opaConfig is an inline authz.opa config.
func opaConfig(module string, data map[string]any) *v1alpha1.AuthzOPAConfig {
	return &v1alpha1.AuthzOPAConfig{Module: module, Query: "data.ruralz.allow", Data: data}
}

// TestInlineCompiles covers the inline compile: a module that compiles is
// an engine keyed by its content; every refusal is RZ-CFG-053 at its
// field.
func TestInlineCompiles(t *testing.T) {
	e := New()
	ce, fs, err := e.Inline(t.Context(), opaConfig("package ruralz\nallow if input.request.method == \"GET\"", nil))
	if err != nil || len(fs) > 0 || ce == nil {
		t.Fatalf("Inline = %v, %v, %v", ce, fs, err)
	}
	p := ce.Value.(*Program)
	if p.ReadsBody("data.ruralz.allow") || p.Key != ce.Usage.Key || !strings.HasPrefix(p.Key, "sha256:") || ce.Usage.Entities != 0 {
		t.Errorf("program %+v, usage %+v", p, ce.Usage)
	}
	if p.Data.Len() != 0 {
		t.Errorf("data = %v, want the empty object", p.Data)
	}
	for _, tt := range []struct {
		name, module string
		data         map[string]any
		path         string
		want         string
	}{
		{"syntax", "package ruralz\nallow if {", nil, "module", "rego_parse_error"},
		{"http.send", "package ruralz\nallow if http.send({\"method\": \"GET\", \"url\": \"https://x.example\"}).status_code == 200", nil, "module", "undefined function http.send"},
		{"net.lookup_ip_addr", "package ruralz\nallow if count(net.lookup_ip_addr(\"x.example\")) > 0", nil, "module", "undefined function net.lookup_ip_addr"},
		{"time.now_ns", "package ruralz\nallow if time.now_ns() > 0", nil, "module", "undefined function time.now_ns"},
		{"rand.intn", "package ruralz\nallow if rand.intn(\"s\", 2) == 0", nil, "module", "undefined function rand.intn"},
		{"uuid.rfc4122", "package ruralz\nallow if uuid.rfc4122(\"s\") != \"\"", nil, "module", "undefined function uuid.rfc4122"},
		{"key material", "package ruralz\nallow if count(crypto.x509.parse_rsa_private_key(\"k\")) > 0", nil, "module", "undefined function crypto.x509.parse_rsa_private_key"},
		{"print", "package ruralz\nallow if print(input)", nil, "module", "print is not allowed"},
		{"trace", "package ruralz\nallow if trace(\"x\")", nil, "module", "trace is not allowed"},
		{"rule under data", "package ruralz\nallow := true", map[string]any{"ruralz": map[string]any{"allow": false}}, "module", "conflict"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ce, fs, err := e.Inline(t.Context(), opaConfig(tt.module, tt.data))
			if err != nil || ce != nil || len(fs) == 0 {
				t.Fatalf("Inline = %v, %v, %v, want findings", ce, fs, err)
			}
			for _, f := range fs {
				if f.Code != hub.CodeEngineCompile || f.Path.String() != tt.path {
					t.Errorf("finding %+v, want RZ-CFG-053 at %s", f, tt.path)
				}
			}
			if !slices.ContainsFunc(fs, func(f hub.EngineFinding) bool { return strings.Contains(f.Message, tt.want) }) {
				t.Errorf("findings %+v lack %q", fs, tt.want)
			}
		})
	}
}

// TestInlineDataCap checks the 16 MiB data cap: RZ-CFG-046 at data.
func TestInlineDataCap(t *testing.T) {
	big := map[string]any{"blob": strings.Repeat("a", MaxDataBytes)}
	_, fs, err := New().Inline(t.Context(), opaConfig("package ruralz\nallow := true", big))
	if err != nil || len(fs) != 1 || fs[0].Code != hub.CodeEngineLimit || fs[0].Path.String() != "data" {
		t.Fatalf("Inline = %+v, %v, want one RZ-CFG-046 at data", fs, err)
	}
}

// TestInlineSkipsBundles checks that a bundle config compiles nothing
// inline, and that an ended context is the error.
func TestInlineSkipsBundles(t *testing.T) {
	e := New()
	ce, fs, err := e.Inline(t.Context(), &v1alpha1.AuthzOPAConfig{Bundle: "registry.example/p@sha256:" + strings.Repeat("a", 64), Query: "data.x"})
	if ce != nil || fs != nil || err != nil {
		t.Errorf("Inline(bundle) = %v, %v, %v", ce, fs, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := e.Inline(ctx, opaConfig("package ruralz\nallow := true", nil)); err == nil {
		t.Error("Inline with an ended context succeeded")
	}
}

// TestEngineKey checks that identical content keys alike and any change of
// module, name or data keys apart, and the estimate counts canonical
// bytes times the memory factor.
func TestEngineKey(t *testing.T) {
	e := New()
	key := func(module string, data map[string]any) hub.EngineUsage {
		t.Helper()
		ce, fs, err := e.Inline(t.Context(), opaConfig(module, data))
		if err != nil || len(fs) > 0 {
			t.Fatalf("Inline = %v, %v", fs, err)
		}
		return ce.Usage
	}
	m := "package ruralz\nallow := true"
	a := key(m, map[string]any{"x": "1"})
	if b := key(m, map[string]any{"x": "1"}); b != a {
		t.Errorf("identical engines key %s and %s", a.Key, b.Key)
	}
	if b := key(m+"\n", map[string]any{"x": "1"}); b.Key == a.Key {
		t.Error("a changed module keeps the key")
	}
	if b := key(m, map[string]any{"x": "2"}); b.Key == a.Key {
		t.Error("changed data keeps the key")
	}
	if want := int64(len(m)+len(`{"x":"1"}`)) * hub.EngineMemoryFactor; a.MemoryBytes != want {
		t.Errorf("MemoryBytes = %d, want %d", a.MemoryBytes, want)
	}
}

// TestReadsBody covers the body analysis: a reference that reaches
// input.request.body, input or input.request whole, or a computed key on
// the way reads the body, in the module or in the query; others do not.
func TestReadsBody(t *testing.T) {
	e := New()
	for _, tt := range []struct {
		name, module, query string
		want                bool
	}{
		{"body field", "package ruralz\nallow if input.request.body.amount < 100", "", true},
		{"body whole", "package ruralz\nallow if input.request.body", "", true},
		{"request whole", "package ruralz\nr := input.request\nallow if r.method == \"GET\"", "", true},
		{"input whole", "package ruralz\nallow if count(input) > 0", "", true},
		{"computed request key", "package ruralz\nallow if input.request[k] == 1", "", true},
		{"computed root key", "package ruralz\nallow if input[k].body", "", true},
		{"import alias", "package ruralz\nimport input.request.body as b\nallow if b.amount < 100", "", true},
		{"walk", "package ruralz\nallow if { walk(input, [p, v]); v == 1 }", "", true},
		{"query", "package ruralz\nroles.admin := true", "data.ruralz.roles[input.request.body.role]", true},
		{"call in the query", "package ruralz\nroles.admin := true", "data.ruralz.roles[lower(input.request.body.role)]", true},
		{"headers", "package ruralz\nallow if input.request.headers[\"x-tenant\"] == \"a\"", "", false},
		{"method", "package ruralz\nallow if input.request.method == \"GET\"", "", false},
		{"consumer", "package ruralz\nallow if input.consumer.tier == \"gold\"", "", false},
		{"no input", "package ruralz\nallow := true", "", false},
		{"query of the consumer", "package ruralz\ntiers.gold := true", "data.ruralz.tiers[input.consumer.tier]", false},
		{"does not compile", "package ruralz\nallow if input.request.body.x == {", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := opaConfig(tt.module, nil)
			if tt.query != "" {
				cfg.Query = tt.query
			}
			got, err := e.ReadsRequestBody(cfg)
			if err != nil || got != tt.want {
				t.Errorf("ReadsRequestBody = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
	if got, _ := e.ReadsRequestBody(&v1alpha1.AuthzOPAConfig{Bundle: "r.example/p@sha256:" + strings.Repeat("a", 64), Query: "data.x"}); got {
		t.Error("a bundle reads the body here: readsBody declares it")
	}
}

// TestReads checks which part of the input the Rego can read: the members that it names
// one after the other, and all of a value that it uses as it is or takes a computed key
// of.
func TestReads(t *testing.T) {
	const (
		source  = `{"ip":"192.0.2.1","port":7}`
		deep    = `{"a":{"b":1,"c":2},"d":[1]}`
		body    = `{"amount":1,"deep":` + deep + `,"lines":[{"sku":"a"}],"none":null}`
		headers = `{"x-a":"1","x-b":"2"}`
		request = `{"body":` + body + `,"headers":` + headers + `,"method":"GET"}`
		all     = `{"auth":null,"request":` + request + `,"source":` + source + `}`
	)
	inBody := func(members string) string { return `{"request":{"body":{` + members + `}}}` }
	for rego, want := range map[string]string{
		`allow := true`:                                                                                    `{}`,
		`allow if data.other`:                                                                              `{}`,
		`allow if input.request.body.amount == 1`:                                                          inBody(`"amount":1`),
		`allow if input["request"]["body"]["amount"] == 1`:                                                 inBody(`"amount":1`),
		`allow if not input.request.body.amount`:                                                           inBody(`"amount":1`),
		`allow if input.request.body.deep.a.b == 1`:                                                        inBody(`"deep":{"a":{"b":1}}`),
		"allow if input.request.body.deep.a.b == 1\nd := input.request.body.deep":                          inBody(`"deep":` + deep),
		`allow if input.request.body.lines[0].sku == "a"`:                                                  inBody(`"lines":[{"sku":"a"}]`),
		`allow if input.request.body.lines[_].sku == "a"`:                                                  inBody(`"lines":[{"sku":"a"}]`),
		`allow if { some line in input.request.body.lines; line.sku == "a" }`:                              inBody(`"lines":[{"sku":"a"}]`),
		`allow if { every line in input.request.body.lines { line.sku } }`:                                 inBody(`"lines":[{"sku":"a"}]`),
		`allow if "a" in {line.sku | line := input.request.body.lines[_]}`:                                 inBody(`"lines":[{"sku":"a"}]`),
		`allow if input.request.body.lines.sku == "a"`:                                                     inBody(`"lines":[]`),
		`allow if input.request.body.amount.x == 1`:                                                        inBody(`"amount":1`),
		`allow if input.request.body.none == null`:                                                         inBody(`"none":null`),
		`allow if input.request.body.other == 1`:                                                           inBody(``),
		`allow if count(input.request.body) > 1`:                                                           `{"request":{"body":` + body + `}}`,
		`allow if object.get(input.request.headers, "x-a", "") == "1"`:                                     `{"request":{"headers":` + headers + `}}`,
		`allow if input.request.headers["x-a"] == "1"`:                                                     `{"request":{"headers":{"x-a":"1"}}}`,
		`allow if input.request.headers[sprintf("x-%s", ["a"])] == "1"`:                                    `{"request":{"headers":` + headers + `}}`,
		`allow if input.request.headers[input.request.method] == "1"`:                                      `{"request":{"headers":` + headers + `,"method":"GET"}}`,
		`allow if input.request.method in ["GET"]`:                                                         `{"request":{"method":"GET"}}`,
		`allow if { r := input.request; r.method == "GET" }`:                                               `{"request":` + request + `}`,
		`allow if input.request[_] == "GET"`:                                                               `{"request":` + request + `}`,
		`allow if input == {}`:                                                                             all,
		`allow if input[_].method == "GET"`:                                                                all,
		`allow if { some k; input[k].port == 7 }`:                                                          all,
		`allow if { x := "request"; input[x].method == "GET" }`:                                            all,
		`allow if input.auth.claims.sub == "a"`:                                                            `{"auth":null}`,
		`allow if input.auth == null`:                                                                      `{"auth":null}`,
		`allow if {"a": input.source}.a.port == 7`:                                                         `{"source":` + source + `}`,
		`allow if port(input.source) == 7` + "\nport(s) := s.port":                                         `{"source":` + source + `}`,
		`allow if d with input.request.body.amount as 2` + "\nd if input.source.port == 7":                 `{"request":{"body":{"amount":1}},"source":{"port":7}}`,
		"import input.source as s\nallow if s.port == 7":                                                   `{"source":{"port":7}}`,
		"import input.source as s\nallow := true":                                                          `{}`,
		"default allow := false\nallow if input.source.port == 8\nelse := input.request.method == \"GET\"": `{"request":{"method":"GET"},"source":{"port":7}}`,
		`allow := $"{input.request.method}" == "GET"`:                                                      `{"request":{"method":"GET"}}`,
	} {
		if got := readBy(t, "package ruralz\n"+rego, "data.ruralz.allow", all); got != want {
			t.Errorf("%s\nreads %s, want %s", rego, got, want)
		}
	}
	for query, want := range map[string]string{
		`data.ruralz.allow`:                          `{"source":{"port":7}}`,
		`data.ruralz[input.request.method]`:          `{"request":{"method":"GET"},"source":{"port":7}}`,
		`data.ruralz[input.source.ip]`:               `{"source":` + source + `}`,
		`data.ruralz[lower(input.request.method)].x`: `{"request":{"method":"GET"},"source":{"port":7}}`,
		`data.ruralz[input.request.headers[_]]`:      `{"request":{"headers":` + headers + `},"source":{"port":7}}`,
		`data.ruralz[count(input)]`:                  all,
	} {
		if got := readBy(t, "package ruralz\nallow if input.source.port == 7", query, all); got != want {
			t.Errorf("%s reads %s, want %s", query, got, want)
		}
	}
}

// readBy returns the part of the JSON text input that query can read by the module.
func readBy(t *testing.T, module, query, input string) string {
	t.Helper()
	ce, fs, err := New().Inline(t.Context(), opaConfig(module, nil))
	if err != nil || len(fs) > 0 {
		t.Fatalf("%s: %+v, %v", module, fs, err)
	}
	var v any
	if err := json.Unmarshal([]byte(input), &v); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(ce.Value.(*Program).Reads(query).Of(v))
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// bundleConfig is a bundle authz.opa config.
func bundleConfig(readsBody bool) *v1alpha1.AuthzOPAConfig {
	c := &v1alpha1.AuthzOPAConfig{Bundle: "registry.example/policies/orders@sha256:" + strings.Repeat("b", 64), Query: "data.ruralz.allow"}
	if readsBody {
		c.ReadsBody = &readsBody
	}
	return c
}

// rego and data are policy artifact layers.
func rego(title, src string) hub.PolicyLayer {
	return hub.PolicyLayer{MediaType: hub.MediaTypeRego, Title: title, Data: []byte(src)}
}

func data(title, doc string) hub.PolicyLayer {
	return hub.PolicyLayer{MediaType: hub.MediaTypePolicyData, Title: title, Data: []byte(doc)}
}

// TestArtifact covers a policy artifact: modules compile together, data
// layers sit at their title's path by OPA's bundle convention, and every
// layout refusal is RZ-CFG-054 while content refusals are RZ-CFG-053.
func TestArtifact(t *testing.T) {
	e := New()
	ce, fs, err := e.Artifact(t.Context(), bundleConfig(false), []hub.PolicyLayer{
		rego("policies/main.rego", "package ruralz\nimport data.acl\nallow if input.consumer.name in acl.gold"),
		data("acl/data.json", `{"gold": ["acme"]}`),
		data("data.json", `{"tenants": {"a": 1}}`),
	})
	if err != nil || len(fs) > 0 || ce == nil {
		t.Fatalf("Artifact = %v, %+v, %v", ce, fs, err)
	}
	p := ce.Value.(*Program)
	for _, path := range []string{"acl.gold", "tenants.a"} {
		ref := ast.MustParseRef("data." + path)
		var cur ast.Value = p.Data
		for _, k := range ref[1:] {
			cur = cur.(ast.Object).Get(k).Value
		}
		if cur == nil {
			t.Errorf("data.%s is missing", path)
		}
	}
	for _, tt := range []struct {
		name   string
		cfg    *v1alpha1.AuthzOPAConfig
		layers []hub.PolicyLayer
		code   string
		want   string
	}{
		{"no layer", bundleConfig(false), nil, hub.CodeEngineArtifact, "no layer"},
		{"cedar layer", bundleConfig(false), []hub.PolicyLayer{{MediaType: hub.MediaTypeCedar, Title: "p.cedar", Data: []byte("permit(principal, action, resource);")}}, hub.CodeEngineArtifact, "Cedar"},
		{"unknown media type", bundleConfig(false), []hub.PolicyLayer{{MediaType: "application/octet-stream", Title: "x"}}, hub.CodeEngineArtifact, "no policy layer"},
		{"no title", bundleConfig(false), []hub.PolicyLayer{rego("", "package ruralz")}, hub.CodeEngineArtifact, "no org.opencontainers.image.title"},
		{"unclean title", bundleConfig(false), []hub.PolicyLayer{rego("a/../b.rego", "package ruralz")}, hub.CodeEngineArtifact, "no clean relative path"},
		{"absolute title", bundleConfig(false), []hub.PolicyLayer{rego("/b.rego", "package ruralz")}, hub.CodeEngineArtifact, "no clean relative path"},
		{"repeated title", bundleConfig(false), []hub.PolicyLayer{rego("a.rego", "package a"), rego("a.rego", "package b")}, hub.CodeEngineArtifact, "two layers"},
		{"data not data.json", bundleConfig(false), []hub.PolicyLayer{data("acl.json", `{}`)}, hub.CodeEngineArtifact, "not titled data.json"},
		{"data not an object", bundleConfig(false), []hub.PolicyLayer{data("data.json", `[1]`)}, hub.CodeEngineCompile, "not a JSON object"},
		{"data not JSON", bundleConfig(false), []hub.PolicyLayer{data("data.json", `{`)}, hub.CodeEngineCompile, "not JSON"},
		{"overlapping data", bundleConfig(false), []hub.PolicyLayer{data("data.json", `{"acl": {"gold": []}}`), data("acl/data.json", `{"gold": []}`)}, hub.CodeEngineCompile, "which another layer defines"},
		{"module error", bundleConfig(false), []hub.PolicyLayer{rego("m.rego", "package ruralz\nallow if http.send({})")}, hub.CodeEngineCompile, "undefined function http.send"},
		{"undeclared body read", bundleConfig(false), []hub.PolicyLayer{rego("m.rego", "package ruralz\nallow if input.request.body.ok")}, hub.CodeEngineCompile, "readsBody does not declare"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ce, fs, err := e.Artifact(t.Context(), tt.cfg, tt.layers)
			if err != nil || ce != nil || len(fs) == 0 {
				t.Fatalf("Artifact = %v, %+v, %v, want findings", ce, fs, err)
			}
			if fs[0].Code != tt.code || fs[0].Path.String() != "bundle" || !strings.Contains(fs[0].Message, tt.want) {
				t.Errorf("finding %+v, want %s at bundle naming %q", fs[0], tt.code, tt.want)
			}
		})
	}
	// A query that reads the body needs the declaration as the modules do.
	byQuery := bundleConfig(false)
	byQuery.Query = "data.ruralz[input.request.body.role]"
	if ce, fs, err := e.Artifact(t.Context(), byQuery, []hub.PolicyLayer{rego("m.rego", "package ruralz\nallow := true")}); err != nil || ce != nil || len(fs) != 1 || fs[0].Code != hub.CodeEngineCompile {
		t.Errorf("Artifact of a query that reads the body = %v, %+v, %v, want RZ-CFG-053", ce, fs, err)
	}
	// A declared body read passes, and so does a declaration the Rego does
	// not need.
	for _, layers := range [][]hub.PolicyLayer{
		{rego("m.rego", "package ruralz\nallow if input.request.body.ok")},
		{rego("m.rego", "package ruralz\nallow := true")},
	} {
		if ce, fs, err := e.Artifact(t.Context(), bundleConfig(true), layers); err != nil || len(fs) > 0 || ce == nil {
			t.Errorf("Artifact with readsBody = %v, %+v, %v", ce, fs, err)
		}
	}
}

// TestConfigProblem covers the presence rules Check and Build repeat.
func TestConfigProblem(t *testing.T) {
	yes := true
	digest := "registry.example/p@sha256:" + strings.Repeat("a", 64)
	for _, tt := range []struct {
		cfg   v1alpha1.AuthzOPAConfig
		field string
	}{
		{v1alpha1.AuthzOPAConfig{Module: "package a", Query: "data.a"}, ""},
		{v1alpha1.AuthzOPAConfig{Bundle: digest, Query: "data.a", ReadsBody: &yes}, ""},
		{v1alpha1.AuthzOPAConfig{Query: "data.a"}, "module"},
		{v1alpha1.AuthzOPAConfig{Module: "package a", Bundle: digest, Query: "data.a"}, "bundle"},
		{v1alpha1.AuthzOPAConfig{Bundle: digest, Data: map[string]any{}, Query: "data.a"}, "data"},
		{v1alpha1.AuthzOPAConfig{Module: "package a", ReadsBody: &yes, Query: "data.a"}, "readsBody"},
	} {
		if f, _ := ConfigProblem(&tt.cfg); f != tt.field {
			t.Errorf("ConfigProblem(%+v) field %q, want %q", tt.cfg, f, tt.field)
		}
	}
}

// TestCheck covers the stage H check: RZ-CFG-005 at query or at the field
// breaking a presence rule, nothing for a sound config.
func TestCheck(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  *v1alpha1.AuthzOPAConfig
		path string
	}{
		{"sound", opaConfig("package ruralz\nallow := true", nil), ""},
		{"query into input", &v1alpha1.AuthzOPAConfig{Module: "package a", Query: "input.allow"}, "spec.config.query"},
		{"query not a reference", &v1alpha1.AuthzOPAConfig{Module: "package a", Query: "1 +"}, "spec.config.query"},
		{"neither module nor bundle", &v1alpha1.AuthzOPAConfig{Query: "data.a"}, "spec.config.module"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "p"}, Config: tt.cfg}
			var got diag.List
			Check(r, nil, func(d diag.Diagnostic) { got = append(got, d) })
			switch {
			case tt.path == "" && len(got) > 0:
				t.Errorf("findings %v, want none", got)
			case tt.path != "" && (len(got) != 1 || got[0].Code != CodeConfig || got[0].Path.String() != tt.path):
				t.Errorf("findings %v, want one RZ-CFG-005 at %s", got, tt.path)
			}
		})
	}
}
