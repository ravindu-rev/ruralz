// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/revision"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
	"github.com/ravindu-rev/ruralz/pkg/config/v1beta1"
)

// mirrored is the tail of a Route that sets a field of schema level 1.
const mirrored = "  mirrors:\n    - {upstream: orders, percent: 100}\n"

// TestLevels renders a Bundle at a pinned schema level of ruralz/v1alpha1: one
// without newer fields has the same digest at every level, and a newer field is
// RZ-CFG-024 below its level and raises the level the Revision needs.
func TestLevels(t *testing.T) {
	p := bothVersions(t)
	own := p.Levels()
	if own[v1alpha1.APIVersion] != p.HubIndex().Level() || own[v1alpha1.APIVersion] < 1 || len(own) != len(p.Converters().Served()) {
		t.Fatalf("Levels = %v", own)
	}
	at := func(l int) map[string]int { return map[string]int{v1alpha1.APIVersion: l} }
	plain := bundle(map[string]string{"ruralz.yaml": alpha(docs(gatewayDoc, upstreamDoc("orders"), routeDoc("a", "orders", "")))})
	want := run(t, p, plain, Request{})
	wantClean(t, "no level", want.Diagnostics)
	for _, l := range []int{0, 1, 99} {
		got := run(t, p, plain, Request{Levels: at(l)})
		wantClean(t, fmt.Sprintf("level %d", l), got.Diagnostics)
		if got.Validated == nil || got.Validated.Revision.Digest != want.Validated.Revision.Digest || got.Validated.Level != 0 {
			t.Errorf("level %d renders another Revision, or one that needs level %d", l, got.Validated.Level)
		}
	}
	newer := bundle(map[string]string{"ruralz.yaml": alpha(docs(gatewayDoc, upstreamDoc("orders"), routeDoc("a", "orders", mirrored), routeDoc("b", "orders", "  mirrors: []\n")))})
	got := run(t, p, newer, Request{Levels: at(0)})
	wantTexts(t, "level 0", got.Diagnostics,
		"ruralz.yaml:29:3 error RZ-CFG-024 Route/a spec.mirrors: field is at schema level 1, and this Bundle is rendered at level 0",
		"ruralz.yaml:41:3 error RZ-CFG-024 Route/b spec.mirrors: field is at schema level 1, and this Bundle is rendered at level 0",
	)
	if got.Validated != nil {
		t.Error("a Bundle above the level has a Revision")
	}
	got = run(t, p, newer, Request{Levels: at(1)})
	wantClean(t, "level 1", got.Diagnostics)
	if got.Validated.Level != 1 {
		t.Errorf("a Revision with mirrors needs level %d, want 1", got.Validated.Level)
	}
	again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: got.Validated.Revision.Content, Digest: got.Validated.Revision.Digest})
	if err != nil || again.Validated == nil || again.Validated.Level != 1 {
		t.Errorf("FromCanonical = %+v, %v, want the same level", again, err)
	}
}

// leveled is a schema whose newer fields and enum values lie below a keyed
// list and a map of typed values.
const leveled = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "properties": {"apiVersion": {"const": "test/v1"}, "kind": {"enum": ["Route"]}},
  "allOf": [{"if": {"properties": {"kind": {"const": "Route"}}, "required": ["kind"]}, "then": {"$ref": "#/$defs/Route"}}],
  "$defs": {
    "Leg": {"type": "object", "additionalProperties": false, "properties": {
      "name": {"type": "string"}, "extra": {"type": "integer", "default": 1, "x-ruralz-since": 1}, "newest": {"type": "string", "x-ruralz-since": 2},
      "wire": {"$ref": "#/$defs/Wire"}, "wires": {"type": "array", "items": {"$ref": "#/$defs/Wire"}, "x-ruralz-list": {"type": "set"}}}},
    "Wire": {"type": "string", "enum": ["a", "b", "c"], "x-ruralz-since-values": {"b": 1, "c": 2}},
    "Route": {"type": "object", "additionalProperties": false, "properties": {
      "apiVersion": {"const": "test/v1"}, "kind": {"const": "Route"}, "metadata": {"type": "object"},
      "spec": {"type": "object", "additionalProperties": false, "properties": {
        "legs": {"type": "array", "items": {"$ref": "#/$defs/Leg"}, "x-ruralz-list": {"type": "map", "key": "name"}},
        "byName": {"type": "object", "additionalProperties": {"$ref": "#/$defs/Leg"}},
        "open": {"type": "object"}}}}}
  }
}`

// TestLevelsNested finds newer fields below lists and maps, at their
// key-aware paths, a value at its default included, and none in open
// content or below a field it already reports.
func TestLevelsNested(t *testing.T) {
	r, files, route := leveledRoute(t, "kind: Route\nspec:\n  legs:\n    - {name: a, extra: 1}\n    - {name: b, newest: x}\n  byName:\n    c: {extra: 2}\n  open: {extra: 1, newest: x}\n")
	for _, tt := range []struct {
		level, max int
		want       []string
	}{
		{0, 10, []string{
			"r.yaml:4:17 error RZ-CFG-024 Route/r spec.legs[name=a].extra: field is at schema level 1, and this Bundle is rendered at level 0",
			"r.yaml:5:17 error RZ-CFG-024 Route/r spec.legs[name=b].newest: field is at schema level 2, and this Bundle is rendered at level 0",
			"r.yaml:7:9 error RZ-CFG-024 Route/r spec.byName.c.extra: field is at schema level 1, and this Bundle is rendered at level 0",
		}},
		{1, 10, []string{"r.yaml:5:17 error RZ-CFG-024 Route/r spec.legs[name=b].newest: field is at schema level 2, and this Bundle is rendered at level 1"}},
		{2, 10, nil},
		{0, 1, []string{"r.yaml:4:17 error RZ-CFG-024 Route/r spec.legs[name=a].extra: field is at schema level 1, and this Bundle is rendered at level 0"}},
	} {
		w := newerWalk{r: r, files: files, level: tt.level, max: tt.max}
		w.value(r.Root, route)
		wantTexts(t, fmt.Sprintf("level %d, at most %d", tt.level, tt.max), w.ds, tt.want...)
	}
}

// TestLevelsOfValues finds enum values above the level at their own position,
// in a member and in a list, and none of a level the run renders at.
func TestLevelsOfValues(t *testing.T) {
	r, files, route := leveledRoute(t, "kind: Route\nspec:\n  legs:\n    - {name: a, wire: c}\n  byName:\n    c: {wire: b, wires: [a, b, c]}\n  open: {wire: c}\n")
	for _, tt := range []struct {
		level int
		want  []string
	}{
		{0, []string{
			"r.yaml:4:23 error RZ-CFG-024 Route/r spec.legs[name=a].wire: value is at schema level 2, and this Bundle is rendered at level 0",
			"r.yaml:6:15 error RZ-CFG-024 Route/r spec.byName.c.wire: value is at schema level 1, and this Bundle is rendered at level 0",
			"r.yaml:6:29 error RZ-CFG-024 Route/r spec.byName.c.wires[item=b]: value is at schema level 1, and this Bundle is rendered at level 0",
			"r.yaml:6:32 error RZ-CFG-024 Route/r spec.byName.c.wires[item=c]: value is at schema level 2, and this Bundle is rendered at level 0",
		}},
		{1, []string{
			"r.yaml:4:23 error RZ-CFG-024 Route/r spec.legs[name=a].wire: value is at schema level 2, and this Bundle is rendered at level 1",
			"r.yaml:6:32 error RZ-CFG-024 Route/r spec.byName.c.wires[item=c]: value is at schema level 2, and this Bundle is rendered at level 1",
		}},
		{2, nil},
	} {
		w := newerWalk{r: r, files: files, level: tt.level, max: 10}
		w.value(r.Root, route)
		wantTexts(t, fmt.Sprintf("level %d", tt.level), w.ds, tt.want...)
	}
}

// inRegion is the match of a Route of one Region, and regionRule the config of
// an authz.cel Policy that keeps a tenant in its own.
const (
	inRegion   = "    when: region == \"eu-west-1\"\n"
	regionRule = "  config:\n    rule: consumer != null && consumer.labels.region == region\n"
)

// TestLevelsOfVariables renders expressions that read region, which every
// expression over a request has from a later level of its field on. Below that
// level each is RZ-CFG-024 at the expression, whether it stands in a Route, in a
// Policy that a Route runs or in one that none does, which a Node compiles too;
// at the level the Revision needs it.
func TestLevelsOfVariables(t *testing.T) {
	p := bothVersions(t)
	files := bundle(map[string]string{
		"ruralz.yaml": alpha(docs(gatewayDoc, upstreamDoc("orders"))),
		"p.yaml":      alpha(docs(policyDoc("at-home", "authz.cel", regionRule), policyDoc("idle", "authz.cel", regionRule))),
		"r.yaml":      alpha(routeWhen("a", "orders", inRegion, "  policies:\n    - name: at-home\n")),
	})
	got := run(t, p, files, Request{Levels: map[string]int{v1alpha1.APIVersion: 3}})
	const why = ": variable region is at schema level 4, and this Bundle is rendered at level 3"
	wantTexts(t, "level 3", got.Diagnostics,
		"p.yaml:8:11 error RZ-CFG-024 Policy/at-home spec.config.rule"+why,
		"p.yaml:17:11 error RZ-CFG-024 Policy/idle spec.config.rule"+why,
		"r.yaml:8:11 error RZ-CFG-024 Route/a spec.match.when"+why,
	)
	if got.Validated != nil {
		t.Error("a Bundle above the level has a Revision")
	}
	for _, levels := range []map[string]int{nil, {v1alpha1.APIVersion: 4}} {
		got = run(t, p, files, Request{Levels: levels})
		wantClean(t, fmt.Sprintf("levels %v", levels), got.Diagnostics)
		if got.Validated == nil || got.Validated.Level != 4 {
			t.Fatalf("levels %v: %+v, want a Revision that needs level 4", levels, got.Validated)
		}
	}
	again, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: got.Validated.Revision.Content, Digest: got.Validated.Revision.Digest})
	if err != nil || again.Validated == nil || again.Validated.Level != 4 {
		t.Errorf("FromCanonical = %+v, %v, want the same level", again, err)
	}
	// The Policy that no Route runs needs the level alone too.
	idle := bundle(map[string]string{
		"ruralz.yaml": alpha(docs(gatewayDoc, upstreamDoc("orders"), routeDoc("a", "orders", ""), policyDoc("idle", "authz.cel", regionRule))),
	})
	if got := run(t, p, idle, Request{}); got.Validated == nil || got.Validated.Level != 4 {
		t.Errorf("a Revision with a Policy that no Route runs: %+v, want one that needs level 4", got.Validated)
	}
}

// TestLevelsOfVariablesCountWhatIsRead checks that a variable raises the level
// where an expression reads it alone: not as a member, a text or the local of a
// macro with its name, not in an expression that does not read it, and not in
// the when of a candidate, which has had region since the field is there.
func TestLevelsOfVariablesCountWhatIsRead(t *testing.T) {
	p := bothVersions(t)
	at := func(when string) fstest.MapFS {
		return bundle(map[string]string{"ruralz.yaml": alpha(docs(gatewayDoc, upstreamDoc("orders"), routeWhen("a", "orders", "    when: '"+when+"'\n", "")))})
	}
	for when, want := range map[string]int{
		`request.headers["region"] == "x"`:                 0,
		`request.headers.region == "x"`:                    0,
		`["eu"].exists(region, region == request.host)`:    0,
		`request.method == "GET"`:                          0,
		`["eu"].exists(r, r == region)`:                    4,
		`region != "" && ["eu"].exists(region, true)`:      4,
		`request.host == "x" && region.startsWith("eu-")`:  4,
		`(request.headers["region"] + region).size() > 10`: 4,
	} {
		got := run(t, p, at(when), Request{Levels: map[string]int{v1alpha1.APIVersion: 4}})
		if got.Validated == nil || got.Validated.Level != want {
			t.Errorf("%s: %+v, %q, want a Revision that needs level %d", when, got.Validated, texts(got.Diagnostics), want)
		}
	}
	candidate := func(when string) *Result {
		model := strings.Replace(aiFiles("  limits:\n    maxOutputTokens: 100\n"), "      model: gpt\n", "      model: gpt\n"+when, 1)
		return run(t, p, bundle(map[string]string{"ruralz.yaml": alpha(gatewayDoc), "ai.yaml": alpha(model)}), Request{Levels: map[string]int{v1alpha1.APIVersion: 3}})
	}
	without, with := candidate("      when: ai.stream\n"), candidate("      when: region == \"eu-west-1\"\n")
	wantClean(t, "a candidate of one Region at level 3", with.Diagnostics)
	if with.Validated.Level != without.Validated.Level {
		t.Errorf("a candidate of one Region needs level %d, want %d as any with a when", with.Validated.Level, without.Validated.Level)
	}
}

// TestLevelsOfVariablesOfAnotherVersion holds an expression of a resource in
// another apiVersion against the level it has there, and then against the hub's.
func TestLevelsOfVariablesOfAnotherVersion(t *testing.T) {
	p := bothVersions(t)
	files := bundle(map[string]string{
		"ruralz.yaml": alpha(docs(gatewayDoc, upstreamDoc("orders"))),
		"r.yaml":      beta(routeWhen("a", "orders", inRegion, "")),
	})
	for _, tt := range []struct {
		alpha, beta int
		want        []string
	}{
		{4, 0, []string{"r.yaml:8:11 error RZ-CFG-024 Route/a spec.match.when: variable region is at schema level 1, and this Bundle is rendered at level 0"}},
		{3, 0, []string{"r.yaml:8:11 error RZ-CFG-024 Route/a spec.match.when: variable region is at schema level 1, and this Bundle is rendered at level 0"}},
		{3, 1, []string{"r.yaml:8:11 error RZ-CFG-024 Route/a spec.match.when: variable region is at schema level 4 of ruralz/v1alpha1, the form of every Revision, and this Bundle is rendered at level 3 of it"}},
		{4, 1, nil},
	} {
		got := run(t, p, files, Request{Levels: map[string]int{v1alpha1.APIVersion: tt.alpha, v1beta1.APIVersion: tt.beta}})
		name := fmt.Sprintf("levels %d and %d", tt.alpha, tt.beta)
		wantTexts(t, name, got.Diagnostics, tt.want...)
		if tt.want == nil && got.Validated.Level != 4 {
			t.Errorf("%s: the Revision needs level %d, want 4, the one of the hub", name, got.Validated.Level)
		}
	}
}

// TestNodeRefusesAnUnknownName hands a Node a Revision of a later release whose
// expressions read a variable, or call a function, that this one does not have:
// the Node refuses it with RZ-CFG-024, its NACK, as it does for a field. The
// same names in a Bundle are RZ-CFG-014, the mistake of its author.
func TestNodeRefusesAnUnknownName(t *testing.T) {
	p := bothVersions(t)
	at := func(when string) fstest.MapFS {
		return bundle(map[string]string{"ruralz.yaml": alpha(docs(gatewayDoc, upstreamDoc("orders"), routeWhen("a", "orders", "    when: "+when+"\n", "")))})
	}
	for _, tt := range []struct{ name, known, later, symbol string }{
		{"a variable", `region == "zone-1"`, `zonexx == "zone-1"`, "zonexx"},
		{"a function", `size(region) == 3`, `side(region) == 3`, "side"},
	} {
		res := run(t, p, at(tt.known), Request{})
		wantClean(t, tt.name, res.Diagnostics)
		known, _ := json.Marshal(tt.known)
		later, _ := json.Marshal(tt.later)
		content := bytes.Replace(res.Validated.Revision.Content, known, later, 1)
		if bytes.Equal(content, res.Validated.Revision.Content) {
			t.Fatalf("%s: the content %s lacks %s", tt.name, content, known)
		}
		got, err := p.FromCanonical(t.Context(), CanonicalRequest{Content: content, Digest: revision.Sum(content)})
		if err != nil {
			t.Fatal(err)
		}
		if got.Validated != nil || len(got.Diagnostics) != 1 {
			t.Fatalf("%s: %q, want one finding and no Revision", tt.name, texts(got.Diagnostics))
		}
		d := got.Diagnostics[0]
		want := "CEL Route.spec.match.when: undeclared reference to '" + tt.symbol + "', unknown to ruralz/v1alpha1 at schema level 4; the content comes from a newer release"
		if d.Code != CodeNewer || d.Message != want || d.Hint != "" || d.Path.String() != "spec.match.when" {
			t.Errorf("%s: %q, want %s with %q", tt.name, texts(got.Diagnostics), CodeNewer, want)
		}
		if of := run(t, p, at(tt.later), Request{}); !slices.Equal(codes(of.Diagnostics), []string{CodeCEL}) {
			t.Errorf("%s in a Bundle: %q, want %s alone", tt.name, texts(of.Diagnostics), CodeCEL)
		}
	}
}

// leveledRoute returns the resource src holds, a Route in the leveled schema,
// with its file and its schema.
func leveledRoute(t *testing.T, src string) (*tree.Resource, *tree.FileTable, *schemaidx.Node) {
	t.Helper()
	idx, err := schemaidx.Load("test/v1", []byte(leveled))
	if err != nil {
		t.Fatal(err)
	}
	route, ok := idx.Resource("Route")
	if !ok {
		t.Fatal("no schema of Route")
	}
	files := &tree.FileTable{}
	docs, ds, err := profile.Parse(t.Context(), []byte(src), files.Add(tree.File{Path: "r.yaml"}), "r.yaml", profile.FormatYAML, profile.Options{})
	if err != nil || len(docs) != 1 || len(ds) > 0 {
		t.Fatalf("Parse: %d documents, %v, %v", len(docs), ds, err)
	}
	return &tree.Resource{ID: tree.ID{Kind: v1alpha1.KindRoute, Name: "r"}, Root: docs[0].Root}, files, route
}

// TestEncodingLimit refuses a Bundle whose canonical encoding passes the
// source limit although its source text does not: no Node would accept its
// Snapshot.
func TestEncodingLimit(t *testing.T) {
	src := gatewayDoc
	for i := range 20 {
		src += fmt.Sprintf("---\n{apiVersion: ruralz/v1beta1, kind: Upstream, metadata: {name: u%d}, spec: {protocol: http, endpoints: [{address: \"a:80\"}]}}\n", i)
	}
	b := bundle(map[string]string{"ruralz.yaml": src})
	full := run(t, newPipeline(t, Options{}), b, Request{}).Validated.Revision.Content
	if len(full) <= len(src) {
		t.Fatalf("the encoding has %d bytes, the source %d: the test needs a larger encoding", len(full), len(src))
	}
	p := newPipeline(t, Options{Limits: loader.Limits{MaxSourceBytes: int64(len(full)) - 1}})
	res := run(t, p, b, Request{})
	wantTexts(t, "one byte over", res.Diagnostics,
		fmt.Sprintf("- error RZ-CFG-001: the canonical encoding of the Bundle has %d bytes, which passes the limit of %d bytes", len(full), len(full)-1))
	if res.Validated != nil {
		t.Error("a Bundle over the limit has a Revision")
	}
	p = newPipeline(t, Options{Limits: loader.Limits{MaxSourceBytes: int64(len(full))}})
	if res := run(t, p, b, Request{}); res.Validated == nil || !bytes.Equal(res.Validated.Revision.Content, full) {
		t.Errorf("at the limit: %q", texts(res.Diagnostics))
	}
}
