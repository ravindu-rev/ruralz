// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/profile"
	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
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
