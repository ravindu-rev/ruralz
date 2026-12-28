// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// uid names an entity in the config's form.
func uid(t, id string) v1alpha1.CedarEntityUID { return v1alpha1.CedarEntityUID{Type: t, ID: id} }

// entity declares an entity with parents.
func entity(t, id string, parents ...v1alpha1.CedarEntityUID) v1alpha1.CedarEntity {
	return v1alpha1.CedarEntity{UID: uid(t, id), Parents: parents}
}

// TestInlineCloses covers the inline compile: policies parse into one set
// named policies:<n>, and each entity's parents become all its ancestors.
func TestInlineCloses(t *testing.T) {
	cfg := &v1alpha1.AuthzCedarConfig{
		Policies: "permit(principal in Group::\"gold\", action, resource);\nforbid(principal, action, resource) when { context.request.method == \"DELETE\" };",
		Entities: []v1alpha1.CedarEntity{
			entity("Group", "gold", uid("Group", "customers")),
			entity("Group", "customers", uid("Group", "everyone")),
			entity("Ruralz::Consumer", "acme", uid("Group", "gold")),
		},
	}
	ce, fs, err := New().Inline(t.Context(), cfg)
	if err != nil || len(fs) > 0 || ce == nil {
		t.Fatalf("Inline = %v, %+v, %v", ce, fs, err)
	}
	p := ce.Value.(*Program)
	if p.ReadsBody || ce.Usage.Entities != 3 || p.Key != ce.Usage.Key {
		t.Errorf("program %+v, usage %+v", p, ce.Usage)
	}
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range p.Policies.All() {
			if !yield(string(id)) {
				return
			}
		}
	})
	if !slices.Equal(ids, []string{"policies:0", "policies:1"}) {
		t.Errorf("policy IDs %v", ids)
	}
	acme, ok := p.Entities[types.NewEntityUID("Ruralz::Consumer", "acme")]
	if !ok {
		t.Fatal("acme is missing")
	}
	for _, a := range []types.EntityUID{
		types.NewEntityUID("Group", "gold"), types.NewEntityUID("Group", "customers"), types.NewEntityUID("Group", "everyone"),
	} {
		if !acme.Parents.Contains(a) {
			t.Errorf("acme's parents %v lack ancestor %s", acme.Parents, a)
		}
	}
}

// TestInlineRefusals covers each refusal: RZ-CFG-053 for text that does
// not parse, entities that do not decode or repeat a uid, and a cycle;
// RZ-CFG-046 past the caps.
func TestInlineRefusals(t *testing.T) {
	deep := []v1alpha1.CedarEntity{entity("G", "0")}
	for i := 1; i <= MaxAncestorDepth+1; i++ {
		deep = append(deep, entity("G", fmt.Sprint(i), uid("G", fmt.Sprint(i-1))))
	}
	atDepth := deep[:MaxAncestorDepth+1]
	many := make([]v1alpha1.CedarEntity, MaxEntities+1)
	for i := range many {
		many[i] = entity("E", fmt.Sprint(i))
	}
	permit := "permit(principal, action, resource);"
	for _, tt := range []struct {
		name     string
		cfg      *v1alpha1.AuthzCedarConfig
		code     string
		path     string
		contains string
	}{
		{"syntax", &v1alpha1.AuthzCedarConfig{Policies: "permit(principal, action"}, hub.CodeEngineCompile, "policies", "parse"},
		{"repeated uid", &v1alpha1.AuthzCedarConfig{Policies: permit, Entities: []v1alpha1.CedarEntity{entity("G", "a"), entity("G", "a")}}, hub.CodeEngineCompile, "entities", "duplicate"},
		{"cycle", &v1alpha1.AuthzCedarConfig{Policies: permit, Entities: []v1alpha1.CedarEntity{entity("G", "a", uid("G", "b")), entity("G", "b", uid("G", "a"))}}, hub.CodeEngineCompile, "entities", "cycle"},
		{"bad attribute", &v1alpha1.AuthzCedarConfig{Policies: permit, Entities: []v1alpha1.CedarEntity{{UID: uid("G", "a"), Attrs: map[string]any{"x": map[string]any{"__extn": map[string]any{"fn": "nope", "arg": "1"}}}}}}, hub.CodeEngineCompile, "entities", ""},
		{"too deep", &v1alpha1.AuthzCedarConfig{Policies: permit, Entities: deep}, hub.CodeEngineLimit, "entities", "levels deep"},
		{"too many policies", &v1alpha1.AuthzCedarConfig{Policies: strings.Repeat(permit+"\n", MaxPolicies+1)}, hub.CodeEngineLimit, "policies", "1001 Cedar policies"},
		{"too many entities", &v1alpha1.AuthzCedarConfig{Policies: permit, Entities: many}, hub.CodeEngineLimit, "entities", "10001 Cedar entities"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ce, fs, err := New().Inline(t.Context(), tt.cfg)
			if err != nil || ce != nil || len(fs) != 1 {
				t.Fatalf("Inline = %v, %+v, %v, want one finding", ce, fs, err)
			}
			if fs[0].Code != tt.code || fs[0].Path.String() != tt.path || !strings.Contains(fs[0].Message, tt.contains) {
				t.Errorf("finding %+v, want %s at %s naming %q", fs[0], tt.code, tt.path, tt.contains)
			}
		})
	}
	if ce, fs, err := New().Inline(t.Context(), &v1alpha1.AuthzCedarConfig{Policies: permit, Entities: atDepth}); err != nil || len(fs) > 0 || ce == nil {
		t.Errorf("entities %d levels deep: %+v, %v", MaxAncestorDepth, fs, err)
	}
}

// TestReadsBody covers the body analysis: context.request.body read,
// tested with has, or context or context.request used whole.
func TestReadsBody(t *testing.T) {
	for _, tt := range []struct {
		name, policies string
		want           bool
	}{
		{"body attribute", `permit(principal, action, resource) when { context.request.body.amount < 100 };`, true},
		{"has body", `permit(principal, action, resource) when { context.request has body };`, true},
		{"request whole", `permit(principal, action, resource) when { context.request == {"method": "GET"} };`, true},
		{"context whole", `permit(principal, action, resource) when { context == {} };`, true},
		{"unless body", `permit(principal, action, resource) unless { context.request.body.blocked };`, true},
		{"headers", `permit(principal, action, resource) when { context.request.headers has "x-tenant" };`, false},
		{"has request", `permit(principal, action, resource) when { context has request };`, false},
		{"method", `permit(principal, action, resource) when { context.request.method == "GET" };`, false},
		{"no context", `permit(principal, action, resource);`, false},
		{"does not parse", `permit(principal, action, resource) when { context.request.body`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New().ReadsRequestBody(&v1alpha1.AuthzCedarConfig{Policies: tt.policies})
			if err != nil || got != tt.want {
				t.Errorf("ReadsRequestBody = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}

// programOf compiles inline policies, or stops the test.
func programOf(t *testing.T, policies string) *Program {
	t.Helper()
	ce, fs, err := New().Inline(t.Context(), &v1alpha1.AuthzCedarConfig{Policies: policies})
	if err != nil || len(fs) > 0 {
		t.Fatalf("Inline: %+v, %v", fs, err)
	}
	return ce.Value.(*Program)
}

// TestPart checks which part of the context the policies read: the members that they
// name, each with all that is in it, or only its type where they do no more than ask
// whether it is there.
func TestPart(t *testing.T) {
	const (
		source  = `{"ip":"192.0.2.1","port":7}`
		deep    = `{"a":{"b":1,"c":2},"d":[1]}`
		body    = `{"amount":1,"deep":` + deep + `,"lines":[{"sku":"a"}],"none":null}`
		request = `{"body":` + body + `,"headers":{"x-a":"1","x-b":"2"},"method":"GET"}`
		all     = `{"auth":null,"request":` + request + `,"source":` + source + `}`
	)
	inBody := func(members string) string { return `{"request":{"body":{` + members + `}}}` }
	for when, want := range map[string]string{
		`true`: `{}`,
		`principal.tier == "gold" && resource in Ruralz::Route::"orders"`:       `{}`,
		`context.request.body.amount == 1`:                                      inBody(`"amount":1`),
		`context.request.body has amount`:                                       inBody(`"amount":1`),
		`context.request.body has lines`:                                        inBody(`"lines":[]`),
		`context.request.body has deep`:                                         inBody(`"deep":{}`),
		`context.request has body.deep.d`:                                       inBody(`"deep":{"d":[]}`),
		`context.request.body has deep && context.request.body.deep.a.b == 1`:   inBody(`"deep":{"a":{"b":1}}`),
		`context.request.body.deep.a.b == 1 && context.request.body.deep == {}`: inBody(`"deep":` + deep),
		`context.request.body.deep == {} && context.request.body.deep has a`:    inBody(`"deep":` + deep),
		`context.request.body.lines.contains({"sku": "a"})`:                     inBody(`"lines":[{"sku":"a"}]`),
		`context.request.body.lines.x == 1`:                                     inBody(`"lines":[]`),
		`context.request.body.amount.x == 1`:                                    inBody(`"amount":1`),
		`context.request.body.none == 1`:                                        inBody(`"none":null`),
		`context.request.body.other == 1`:                                       inBody(``),
		`context.request.body == {}`:                                            `{"request":{"body":` + body + `}}`,
		`context.request == {}`:                                                 `{"request":` + request + `}`,
		`context == {}`:                                                         all,
		`context has request`:                                                   `{"request":{}}`,
		`context.auth.claims.sub == "a"`:                                        `{"auth":null}`,
		`context.request.headers["x-a"] like "1*"`:                              `{"request":{"headers":{"x-a":"1"}}}`,
		`ip(context.source.ip).isLoopback()`:                                    `{"source":{"ip":"192.0.2.1"}}`,
		`{"a": context.source}.a.port == 7`:                                     `{"source":` + source + `}`,
		`[context.source.port].contains(7)`:                                     `{"source":{"port":7}}`,
		`(if context.source.port == 7 then context.request.body.deep else context.request.headers).d == ["1"]`: `{"request":{"body":{"deep":` + deep + `},"headers":{"x-a":"1","x-b":"2"}},"source":{"port":7}}`,
	} {
		for _, policies := range []string{
			`permit(principal, action, resource) when { ` + when + ` };`,
			`forbid(principal, action, resource); permit(principal, action, resource) unless { ` + when + ` };`,
		} {
			var v any
			if err := json.Unmarshal([]byte(all), &v); err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(programOf(t, policies).Context.Of(v))
			if err != nil || string(got) != want {
				t.Errorf("%s reads %s, %v, want %s", policies, got, err, want)
			}
		}
	}
}

// TestAsked checks which operators the analysis lists that look for values in a set of
// the request, each after those in its operands.
func TestAsked(t *testing.T) {
	for when, want := range map[string][]string{
		`context.request.body.a.contains(1)`:                                                                                                  {"body.a one"},
		`context.request.body.a.containsAll(context.request.body.b)`:                                                                          {"body.a all"},
		`context.request.body.a.containsAny([1, 2])`:                                                                                          {"body.a any"},
		`["a"].contains(context.request.body.a) || principal.tags.containsAll(["x"])`:                                                         nil,
		`context.request.body.a == context.request.body.b`:                                                                                    nil,
		`!context.auth.claims.groups.contains("a") && context.request.query.a.contains(1)`:                                                    {"query.a one", "claims.groups one"},
		`(if context.request.body.a.contains(1) then context.request.body.b else [1]).containsAny([context.request.body.c.containsAll([2])])`: {"body.c all", "body.a one", "if any"},
	} {
		var got []string
		for _, q := range programOf(t, `permit(principal, action, resource) when { `+when+` };`).Asked {
			set, looks := "if", "one"
			if _, path, ok := chain(q.Set); ok {
				set = strings.Join(path[len(path)-2:], ".")
			}
			switch {
			case q.Each && q.All:
				looks = "all"
			case q.Each:
				looks = "any"
			}
			got = append(got, set+" "+looks)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s asks %q, want %q", when, got, want)
		}
	}
}

// TestParsed checks where in the request body the analysis finds the texts that a
// policy has Cedar parse as an address or a decimal, whose error would quote them.
func TestParsed(t *testing.T) {
	for name, tt := range map[string]struct {
		when string
		want [][]string
	}{
		"none":               {`context.request.body.a == "x"`, nil},
		"literals":           {`context.source.ip.isInRange(ip("192.0.2.0/24")) && context.request.body.n.lessThan(decimal("1.5"))`, nil},
		"a header":           {`ip(context.request.headers["x-from"]).isIpv4()`, nil},
		"a member":           {`decimal(context.request.body.amount).lessThan(decimal("1.5"))`, [][]string{{"amount"}}},
		"members":            {`ip(context.request.body.from["the address"]).isIpv4() || decimal(context.request.body.a).lessThan(decimal(context.request.body.b))`, [][]string{{"a"}, {"b"}, {"from", "the address"}}},
		"one twice":          {`ip(context.request.body.a).isIpv4() || ip(context.request.body.a).isIpv6()`, [][]string{{"a"}}},
		"the body itself":    {`ip(context.request.body).isIpv4()`, [][]string{{}}},
		"one of two":         {`ip(if context.request.body has b then context.request.body.b else context.request.body.c).isIpv4()`, [][]string{{"b"}, {"c"}}},
		"of a part":          {`ip((if context.request.body.x then context.request.body.b else {"c": "1"}).c).isIpv4()`, [][]string{{"b"}, {"x"}}},
		"of a record":        {`ip({"c": context.request.body.a}.c).isIpv4()`, [][]string{{"a"}}},
		"of the request":     {`ip((if true then context.request else context.request).body.a).isIpv4()`, [][]string{{}}},
		"of the context":     {`ip((if true then context else context).request.body.a).isIpv4()`, [][]string{{}}},
		"a time, not quoted": {`datetime(context.request.body.at) < datetime("2026-01-01")`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			prog := programOf(t, "permit(principal, action, resource) when { "+tt.when+" };")
			if !slices.EqualFunc(prog.Parsed, tt.want, slices.Equal) {
				t.Errorf("Parsed = %q, want %q", prog.Parsed, tt.want)
			}
			// The policy runs with the others, or alone.
			run := 0
			if len(tt.want) > 0 {
				run = 1
			}
			if len(prog.Runs) != 1+run || prog.Runs[run].Get("policies:0") == nil {
				t.Errorf("%d runs, want the policy in the one at %d", len(prog.Runs), run)
			}
		})
	}
}

// layer is a policy artifact layer.
func layer(mediaType, title, data string) hub.PolicyLayer {
	return hub.PolicyLayer{MediaType: mediaType, Title: title, Data: []byte(data)}
}

// bundleConfig is a bundle authz.cedar config.
func bundleConfig(readsBody bool) *v1alpha1.AuthzCedarConfig {
	c := &v1alpha1.AuthzCedarConfig{Bundle: "registry.example/policies/orders@sha256:" + strings.Repeat("c", 64)}
	if readsBody {
		c.ReadsBody = &readsBody
	}
	return c
}

// TestArtifact covers a policy artifact: Cedar layers form one set named
// <title>:<index>, entity layers merge, a uid two layers declare is
// RZ-CFG-053 and layout refusals are RZ-CFG-054.
func TestArtifact(t *testing.T) {
	ce, fs, err := New().Artifact(t.Context(), bundleConfig(false), []hub.PolicyLayer{
		layer(hub.MediaTypeCedar, "a.cedar", `permit(principal in Group::"gold", action, resource);`),
		layer(hub.MediaTypeCedar, "b.cedar", `forbid(principal, action, resource) when { context.request.method == "DELETE" };`),
		layer(hub.MediaTypePolicyData, "groups.json", `[{"uid": {"type": "Group", "id": "gold"}, "attrs": {}, "parents": []}]`),
		layer(hub.MediaTypePolicyData, "consumers.json", `[{"uid": {"type": "Ruralz::Consumer", "id": "acme"}, "attrs": {}, "parents": [{"type": "Group", "id": "gold"}]}]`),
	})
	if err != nil || len(fs) > 0 || ce == nil {
		t.Fatalf("Artifact = %v, %+v, %v", ce, fs, err)
	}
	p := ce.Value.(*Program)
	if p.Policies.Get("a.cedar:0") == nil || p.Policies.Get("b.cedar:0") == nil || len(p.Entities) != 2 {
		t.Errorf("program %+v", p)
	}
	for _, tt := range []struct {
		name   string
		cfg    *v1alpha1.AuthzCedarConfig
		layers []hub.PolicyLayer
		code   string
		want   string
	}{
		{"no layer", bundleConfig(false), nil, hub.CodeEngineArtifact, "no layer"},
		{"rego layer", bundleConfig(false), []hub.PolicyLayer{layer(hub.MediaTypeRego, "m.rego", "package a")}, hub.CodeEngineArtifact, "Rego module"},
		{"unknown media type", bundleConfig(false), []hub.PolicyLayer{layer("text/plain", "x", "")}, hub.CodeEngineArtifact, "no policy layer"},
		{"repeated title", bundleConfig(false), []hub.PolicyLayer{layer(hub.MediaTypeCedar, "a.cedar", ""), layer(hub.MediaTypeCedar, "a.cedar", "")}, hub.CodeEngineArtifact, "two layers"},
		{"unclean title", bundleConfig(false), []hub.PolicyLayer{layer(hub.MediaTypeCedar, "./a.cedar", "")}, hub.CodeEngineArtifact, "no clean relative path"},
		{"entities twice", bundleConfig(false), []hub.PolicyLayer{
			layer(hub.MediaTypePolicyData, "a.json", `[{"uid": {"type": "G", "id": "a"}, "attrs": {}, "parents": []}]`),
			layer(hub.MediaTypePolicyData, "b.json", `[{"uid": {"type": "G", "id": "a"}, "attrs": {}, "parents": []}]`),
		}, hub.CodeEngineCompile, "which another layer declares"},
		{"entities not JSON", bundleConfig(false), []hub.PolicyLayer{layer(hub.MediaTypePolicyData, "a.json", `{`)}, hub.CodeEngineCompile, "entities layer a.json"},
		{"policy syntax", bundleConfig(false), []hub.PolicyLayer{layer(hub.MediaTypeCedar, "a.cedar", "permit(")}, hub.CodeEngineCompile, "a.cedar"},
		{"undeclared body read", bundleConfig(false), []hub.PolicyLayer{layer(hub.MediaTypeCedar, "a.cedar", `permit(principal, action, resource) when { context.request.body.ok };`)}, hub.CodeEngineCompile, "readsBody does not declare"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ce, fs, err := New().Artifact(t.Context(), tt.cfg, tt.layers)
			if err != nil || ce != nil || len(fs) == 0 {
				t.Fatalf("Artifact = %v, %+v, %v, want findings", ce, fs, err)
			}
			if fs[0].Code != tt.code || fs[0].Path.String() != "bundle" || !strings.Contains(fs[0].Message, tt.want) {
				t.Errorf("finding %+v, want %s at bundle naming %q", fs[0], tt.code, tt.want)
			}
		})
	}
	body := []hub.PolicyLayer{layer(hub.MediaTypeCedar, "a.cedar", `permit(principal, action, resource) when { context.request.body.ok };`)}
	if ce, fs, err := New().Artifact(t.Context(), bundleConfig(true), body); err != nil || len(fs) > 0 || ce == nil {
		t.Errorf("Artifact with readsBody = %v, %+v, %v", ce, fs, err)
	}
}

// TestEngineKey checks that identical content keys alike and changed
// policies or entities key apart.
func TestEngineKey(t *testing.T) {
	key := func(policies string, es ...v1alpha1.CedarEntity) hub.EngineUsage {
		t.Helper()
		ce, fs, err := New().Inline(t.Context(), &v1alpha1.AuthzCedarConfig{Policies: policies, Entities: es})
		if err != nil || len(fs) > 0 {
			t.Fatalf("Inline = %+v, %v", fs, err)
		}
		return ce.Usage
	}
	p := "permit(principal, action, resource);"
	a := key(p, entity("G", "a"))
	if b := key(p, entity("G", "a")); b != a {
		t.Errorf("identical engines key %s and %s", a.Key, b.Key)
	}
	if b := key(p+"\n", entity("G", "a")); b.Key == a.Key {
		t.Error("changed policies keep the key")
	}
	if b := key(p, entity("G", "b")); b.Key == a.Key {
		t.Error("changed entities keep the key")
	}
}

// TestCheck covers the stage H check: the presence rules, RZ-CFG-005 at
// the field that breaks one.
func TestCheck(t *testing.T) {
	yes := true
	digest := "registry.example/p@sha256:" + strings.Repeat("a", 64)
	for _, tt := range []struct {
		cfg  *v1alpha1.AuthzCedarConfig
		path string
	}{
		{&v1alpha1.AuthzCedarConfig{Policies: "permit(principal, action, resource);"}, ""},
		{&v1alpha1.AuthzCedarConfig{Bundle: digest, ReadsBody: &yes}, ""},
		{&v1alpha1.AuthzCedarConfig{}, "spec.config.policies"},
		{&v1alpha1.AuthzCedarConfig{Policies: "p", Bundle: digest}, "spec.config.bundle"},
		{&v1alpha1.AuthzCedarConfig{Bundle: digest, Entities: []v1alpha1.CedarEntity{entity("G", "a")}}, "spec.config.entities"},
		{&v1alpha1.AuthzCedarConfig{Policies: "p", ReadsBody: &yes}, "spec.config.readsBody"},
	} {
		r := &hub.Resource{ID: hub.ID{Kind: v1alpha1.KindPolicy, Name: "p"}, Config: tt.cfg}
		var got diag.List
		Check(r, nil, func(d diag.Diagnostic) { got = append(got, d) })
		switch {
		case tt.path == "" && len(got) > 0:
			t.Errorf("%+v: findings %v, want none", tt.cfg, got)
		case tt.path != "" && (len(got) != 1 || got[0].Code != CodeConfig || got[0].Path.String() != tt.path):
			t.Errorf("%+v: findings %v, want one RZ-CFG-005 at %s", tt.cfg, got, tt.path)
		}
	}
}
