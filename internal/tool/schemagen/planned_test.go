// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"go/format"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// registryDir is the package whose served-feature table schemagen writes.
const registryDir = "../../../internal/config/registry"

// Fixture kinds of the planned marker.
const (
	KindPlanned       Kind = "Planned"
	KindPlannedKind   Kind = "PlannedKind"
	KindPlannedPolicy Kind = "PlannedPolicy"
)

// PlannedProto is a fixture enum with unserved values.
type PlannedProto string

// Fixture protocols.
const (
	// PlannedProtoHTTP is served.
	PlannedProtoHTTP PlannedProto = "http"
	// PlannedProtoGRPC is not served yet.
	// +ruralz:planned=M3:grpc-graphql
	PlannedProtoGRPC PlannedProto = "grpc"
	// PlannedProtoKafka is not served yet either.
	// +ruralz:planned=M4
	PlannedProtoKafka PlannedProto = "kafka"
)

// Planned holds planned fields and enum values at several depths.
type Planned struct {
	Metadata Meta        `json:"metadata"`
	Spec     PlannedSpec `json:"spec"`
}

// PlannedSpec reaches its planned members through a field, a list and a
// typed map.
type PlannedSpec struct {
	// Proto is an enum with planned values.
	Proto PlannedProto `json:"proto,omitempty"`
	// Protos is a set of them.
	// +ruralz:list=set
	Protos []PlannedProto `json:"protos,omitempty"`
	// Items hold a planned field.
	// +ruralz:list=map,key=name
	Items []PlannedItem `json:"items,omitempty"`
	// ByName maps names to items.
	ByName map[string]PlannedItem `json:"byName,omitempty"`
	// Flag is planned.
	// +ruralz:planned=M2
	Flag *bool `json:"flag,omitempty"`
}

// PlannedItem holds a planned field.
type PlannedItem struct {
	// Name names the item.
	// +ruralz:required
	Name string `json:"name"`
	// Extra is planned.
	// +ruralz:planned=M5
	Extra string `json:"extra,omitempty"`
}

// PlannedKind is a kind whose spec type is planned.
type PlannedKind struct {
	Metadata Meta            `json:"metadata"`
	Spec     PlannedKindSpec `json:"spec"`
}

// PlannedKindSpec is unserved as a whole.
// +ruralz:planned=M2
type PlannedKindSpec struct {
	// Note is a field.
	Note string `json:"note,omitempty"`
}

// PlannedPolicy has a config dispatched by its type.
type PlannedPolicy struct {
	Metadata Meta       `json:"metadata"`
	Spec     PolicySpec `json:"spec"`
}

// PolicySpec is a fixture Policy spec: its config is dispatched by type.
type PolicySpec struct {
	// Type selects the config.
	// +ruralz:required
	Type string `json:"type"`
	// Config is the typed config.
	// +ruralz:required
	Config json.RawMessage `json:"config"`
}

// PlannedConfig is a fixture Policy config.
// +ruralz:policyType=limit
type PlannedConfig struct {
	// Burst is planned.
	// +ruralz:planned=M3
	Burst *int32 `json:"burst,omitempty"`
}

// plannedSources parses the fixtures of the planned marker.
func plannedSources(t *testing.T) sourceInfo {
	t.Helper()
	info, err := parseSources([]string{"fixture_test.go", "planned_test.go"})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// TestPlannedTable checks the rows of +ruralz:planned: a kind's spec type
// is one row for the kind, a field one row at each schema path its kinds
// reach it by (fields joined by ".", "[]" for list elements, "{}" for
// typed-map values), an enum constant one row with its value at each path
// of a field of its type, and a Policy config field one row under
// spec.config with its Policy type; rows are sorted.
func TestPlannedTable(t *testing.T) {
	in := fixtureInput(plannedSources(t), reflect.TypeFor[Planned](), reflect.TypeFor[PlannedKind](), reflect.TypeFor[PlannedPolicy]())
	in.configs = []reflect.Type{reflect.TypeFor[PlannedConfig]()}
	got, err := plannedTable(in, milestone.Serving{Release: 1})
	if err != nil {
		t.Fatal(err)
	}
	m2, m4, m5 := milestone.Item{Milestone: 2}, milestone.Item{Milestone: 4}, milestone.Item{Milestone: 5}
	grpc := milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL}
	want := []feature{
		{kind: "Planned", path: "spec.byName{}.extra", planned: m5},
		{kind: "Planned", path: "spec.flag", planned: m2},
		{kind: "Planned", path: "spec.items[].extra", planned: m5},
		{kind: "Planned", path: "spec.proto", value: "grpc", planned: grpc},
		{kind: "Planned", path: "spec.proto", value: "kafka", planned: m4},
		{kind: "Planned", path: "spec.protos[]", value: "grpc", planned: grpc},
		{kind: "Planned", path: "spec.protos[]", value: "kafka", planned: m4},
		{kind: "PlannedKind", planned: m2},
		{kind: "PlannedPolicy", policyType: "limit", path: "spec.config.burst", planned: milestone.Item{Milestone: 3}},
	}
	if !slices.Equal(got, want) {
		t.Errorf("plannedTable =\n%+v\nwant\n%+v", got, want)
	}
	src := string(plannedSource(got))
	for _, line := range []string{
		`		{Kind: "Planned", Path: "spec.proto", Value: "grpc", Planned: milestone.Item{Milestone: 3, Track: "grpc-graphql"}},`,
		`		{Kind: "PlannedKind", Planned: milestone.Item{Milestone: 2}},`,
		`		{Kind: "PlannedPolicy", PolicyType: "limit", Path: "spec.config.burst", Planned: milestone.Item{Milestone: 3}},`,
	} {
		if !strings.Contains(src, line+"\n") {
			t.Errorf("plannedSource lacks the line %q:\n%s", line, src)
		}
	}
	if !strings.HasPrefix(src, "// Code generated by schemagen. DO NOT EDIT.\n\npackage registry\n\nimport \"github.com/ravindu-rev/ruralz/internal/milestone\"\n\n") {
		t.Errorf("plannedSource header:\n%s", src)
	}
	if empty := string(plannedSource(nil)); !strings.Contains(empty, "\treturn nil\n") || strings.Contains(empty, "import") {
		t.Errorf("plannedSource of no row:\n%s", empty)
	}
	for name, data := range map[string][]byte{"rows": plannedSource(got), "no rows": plannedSource(nil)} {
		if formatted, err := format.Source(data); err != nil || !bytes.Equal(formatted, data) {
			t.Errorf("plannedSource of %s is not in gofmt layout (%v):\n%s", name, err, data)
		}
	}
}

// TestPlannedMilestones checks that a +ruralz:planned value must be a
// milestone after the release's own, up to M5, alone or with one of its
// tracks that has not exited, wherever the marker is.
func TestPlannedMilestones(t *testing.T) {
	in := fixtureInput(plannedSources(t), reflect.TypeFor[Planned](), reflect.TypeFor[PlannedKind]())
	if _, err := plannedTable(in, milestone.Serving{Release: 1}); err != nil {
		t.Fatalf("release M1: %v", err)
	}
	// At release M2 the M2 markers of the fixtures are served and refused.
	if _, err := plannedTable(in, milestone.Serving{Release: 2}); err == nil || !strings.Contains(err.Error(), "after the release's own (M2)") {
		t.Errorf("release M2: err = %v, want the M2 markers refused", err)
	}
	m2 := milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI}}
	for _, c := range []struct {
		value   string
		release milestone.Serving
		want    string // empty when the marker is accepted
	}{
		{"M2", milestone.Serving{Release: 1}, ""},
		{"M5", milestone.Serving{Release: 1}, ""},
		{"M3:ai", milestone.Serving{Release: 1}, ""},
		{"M3:ai", milestone.Serving{Release: 2}, ""},
		{"M3", m2, ""},
		{"M3:http3", m2, ""},
		{"M4", m2, ""},
		{"M3:ai", m2, "the track ai has exited"},
		{"M2", m2, "want a milestone after the release's own (M2), up to M5"},
		{"M3:ai", milestone.Serving{Release: 3}, "want a milestone after the release's own (M3), up to M5"},
		{"M1", milestone.Serving{Release: 1}, "want a milestone after the release's own (M1), up to M5"},
		{"M4:ai", milestone.Serving{Release: 1}, `"ai" is a track of M3, not of M4`},
		{"M3:sse", milestone.Serving{Release: 1}, `"sse" names no track`},
		{"M3:", milestone.Serving{Release: 1}, `"" names no track`},
		{"M6", milestone.Serving{Release: 1}, `"M6" is no milestone`},
		{"M02", milestone.Serving{Release: 1}, `"M02" is no milestone`},
		{"m3", milestone.Serving{Release: 1}, `"m3" is no milestone`},
		{"M", milestone.Serving{Release: 1}, `"M" is no milestone`},
		{"3", milestone.Serving{Release: 1}, `"3" is no milestone`},
		{"M+3", milestone.Serving{Release: 1}, `"M+3" is no milestone`},
		{"M3x", milestone.Serving{Release: 1}, `"M3x" is no milestone`},
	} {
		cases := map[string]string{
			"field":    "type T struct {\n\t// F is a field.\n\t// +ruralz:planned=" + c.value + "\n\tF string `json:\"f,omitempty\"`\n}\n",
			"constant": "type E string\n\nconst (\n\t// EA is a value.\n\t// +ruralz:planned=" + c.value + "\n\tEA E = \"a\"\n)\n",
			"spec":     "// PlannedKindSpec is a spec type.\n// +ruralz:planned=" + c.value + "\ntype PlannedKindSpec struct{}\n",
		}
		for where, src := range cases {
			info := parseTemp(t, src)
			_, err := plannedTable(fixtureInput(info, reflect.TypeFor[PlannedKind]()), c.release)
			switch {
			case c.want == "" && err != nil:
				t.Errorf("%s %q for %+v: err = %v, want the marker accepted", where, c.value, c.release, err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), "+ruralz:planned="+c.value) || !strings.Contains(err.Error(), c.want)):
				t.Errorf("%s %q for %+v: err = %v, want %q", where, c.value, c.release, err, c.want)
			}
		}
	}
}

// TestPlannedMarkerPlaces checks where +ruralz:planned may stand: not on a
// struct type that is no kind's spec type, not on a Kind or PolicyType
// constant, not on a named string type, and a constant takes no other
// marker.
func TestPlannedMarkerPlaces(t *testing.T) {
	cases := []struct {
		name, src, want string
	}{
		{"struct", "// T is a struct.\n// +ruralz:planned=M2\ntype T struct{}\n", "is only for a kind's spec type"},
		{"kind constant", "type Kind string\n\nconst (\n\t// KindX is a kind.\n\t// +ruralz:planned=M2\n\tKindX Kind = \"X\"\n)\n", "goes on the kind's spec type"},
		{"policy type constant", "type PolicyType string\n\nconst (\n\t// PolicyTypeX is a type.\n\t// +ruralz:planned=M2\n\tPolicyTypeX PolicyType = \"x\"\n)\n", "Policy type registry"},
	}
	for _, c := range cases {
		_, err := plannedTable(fixtureInput(parseTemp(t, c.src), reflect.TypeFor[PlannedKind]()), milestone.Serving{Release: 1})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// A named string type takes no planned marker; its constants do.
	info := parseTemp(t, "// S is a string.\n// +ruralz:planned=M2\ntype S string\n")
	g := &generator{in: fixtureInput(sourceInfo{"PlannedProto": {doc: info["S"].doc}}), defs: map[string]schema{}, building: map[string]bool{}}
	if _, err := g.stringDef(reflect.TypeFor[PlannedProto]()); err == nil || !strings.Contains(err.Error(), "marker planned is not allowed on a string type") {
		t.Errorf("string type: err = %v, want the marker refused", err)
	}
	path := filepath.Join(t.TempDir(), "p.go")
	if err := os.WriteFile(path, []byte("package p\n\ntype E string\n\nconst (\n\t// EA is a value.\n\t// +ruralz:required\n\tEA E = \"a\"\n)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := parseSources([]string{path}); err == nil || !strings.Contains(err.Error(), "marker required is not allowed on a constant") {
		t.Errorf("constant marker: err = %v, want it refused", err)
	}
}

// TestPlannedNoSchemaKeyword checks that the marker emits no schema
// keyword: a planned field, spec type or enum value keeps the schema it
// had without the marker.
func TestPlannedNoSchemaKeyword(t *testing.T) {
	info := plannedSources(t)
	for _, typ := range []reflect.Type{reflect.TypeFor[Planned](), reflect.TypeFor[PlannedKind]()} {
		out, err := generate(fixtureInput(info, typ), rendered)
		if err != nil {
			t.Fatalf("%s: %v", typ.Name(), err)
		}
		if bytes.Contains(out, []byte("ruralz:planned")) || bytes.Contains(out, []byte("x-ruralz-planned")) {
			t.Errorf("%s: the schema carries the marker:\n%s", typ.Name(), out)
		}
	}
	out, err := generate(fixtureInput(info, reflect.TypeFor[Planned]()), rendered)
	if err != nil {
		t.Fatal(err)
	}
	enum, err := json.Marshal(dig(t, decode(t, out), "$defs", "PlannedProto", "enum"))
	if err != nil {
		t.Fatal(err)
	}
	if string(enum) != `["http","grpc","kafka"]` {
		t.Errorf("PlannedProto enum = %s, want every value", enum)
	}
}

// parseTemp parses src, a file of package p without its package clause.
func parseTemp(t *testing.T, src string) sourceInfo {
	t.Helper()
	path := filepath.Join(t.TempDir(), "p.go")
	if err := os.WriteFile(path, []byte("package p\n\n"+src), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := parseSources([]string{path})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// TestCommittedPlannedIsCurrent fails when the committed served-feature
// table differs from what the markers of a version generate; run `make
// generate`. The table holds the paths of the hub form alone, which the
// serve check walks for a resource of either version, so the markers of
// both versions must give the same rows: a planned field of ruralz/v1beta1
// has its row through the ruralz/v1alpha1 field it converts to.
func TestCommittedPlannedIsCurrent(t *testing.T) {
	want, err := os.ReadFile(filepath.Join(registryDir, plannedFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range versions() {
		rows, err := plannedTable(versionInput(t, v), milestone.Released())
		if err != nil {
			t.Fatalf("%s: %v", v.apiVersion, err)
		}
		if !bytes.Equal(plannedSource(rows), want) {
			t.Errorf("%s is stale for the markers of pkg/config/%s; run `make generate`", plannedFile, v.name)
		}
	}
}

// TestReleasePlanned pins the served-feature table of the release to the
// RZ-CFG-040 row of docs/architecture/02-configuration-model.md "Error
// codes": the kinds AIProvider and AIModel; a Consumer quota in currency;
// the streaming limits, http3 and http3AdvertisedPort of a Gateway; the
// graphql of a Route and its match.grpc, match.graphql and match.topic; and
// an Upstream protocol other than http with httpVersion, grpc, graphql,
// websocket, messaging and the gRPC health check service. Policy types take
// theirs from the Policy type registry, so none is a row.
func TestReleasePlanned(t *testing.T) {
	rows, err := plannedTable(realInput(t), milestone.Released())
	if err != nil {
		t.Fatal(err)
	}
	m4 := milestone.Item{Milestone: 4}
	ai := milestone.Item{Milestone: 3, Track: milestone.AI}
	grpcGraphQL := milestone.Item{Milestone: 3, Track: milestone.GRPCGraphQL}
	websocketSSE := milestone.Item{Milestone: 3, Track: milestone.WebSocketSSE}
	http3 := milestone.Item{Milestone: 3, Track: milestone.HTTP3}
	want := []feature{
		{kind: "AIModel", planned: ai},
		{kind: "AIProvider", planned: ai},
		{kind: "Consumer", path: "spec.quotas[].unit", value: "currency", planned: ai},
		{kind: "Gateway", path: "spec.limits.maxChunkBytes", planned: ai},
		{kind: "Gateway", path: "spec.limits.maxLongLivedPercent", planned: ai},
		{kind: "Gateway", path: "spec.listeners[].http3", planned: http3},
		{kind: "Gateway", path: "spec.listeners[].http3AdvertisedPort", planned: http3},
		{kind: "Route", path: "spec.graphql", planned: grpcGraphQL},
		{kind: "Route", path: "spec.match.graphql", planned: grpcGraphQL},
		{kind: "Route", path: "spec.match.grpc", planned: grpcGraphQL},
		{kind: "Route", path: "spec.match.topic", planned: m4},
		{kind: "Upstream", path: "spec.graphql", planned: grpcGraphQL},
		{kind: "Upstream", path: "spec.grpc", planned: grpcGraphQL},
		{kind: "Upstream", path: "spec.healthCheck.active.service", planned: grpcGraphQL},
		{kind: "Upstream", path: "spec.httpVersion", planned: http3},
		{kind: "Upstream", path: "spec.messaging", planned: m4},
		{kind: "Upstream", path: "spec.protocol", value: "ai", planned: ai},
		{kind: "Upstream", path: "spec.protocol", value: "graphql", planned: grpcGraphQL},
		{kind: "Upstream", path: "spec.protocol", value: "grpc", planned: grpcGraphQL},
		{kind: "Upstream", path: "spec.protocol", value: "kafka", planned: m4},
		{kind: "Upstream", path: "spec.protocol", value: "mqtt", planned: m4},
		{kind: "Upstream", path: "spec.protocol", value: "nats", planned: m4},
		{kind: "Upstream", path: "spec.protocol", value: "websocket", planned: websocketSSE},
		{kind: "Upstream", path: "spec.websocket", planned: websocketSSE},
	}
	if !slices.Equal(rows, want) {
		t.Errorf("served-feature table =\n%+v\nwant\n%+v", rows, want)
	}
	for _, r := range rows {
		if r.value == "http" || r.path == "spec.discovery.type" {
			t.Errorf("row %+v marks a served value", r)
		}
	}
}

// TestPlannedPathsResolve checks every row of the committed table against
// the generated schema: its path is a schema path of its kind
// (schemaidx.Index.Fields), and its value one of the enum there, so the
// serve check, which walks the schema, finds each row.
func TestPlannedPathsResolve(t *testing.T) {
	set, err := schemaidx.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := set.Index(v1alpha1.APIVersion)
	if !ok {
		t.Fatal("no index of the served apiVersion")
	}
	type key struct{ kind, path string }
	fields := map[key]*schemaidx.Node{}
	for f := range idx.FieldsSeq() {
		fields[key{f.Kind, f.Path}] = f.Node
	}
	rows, err := plannedTable(realInput(t), milestone.Released())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.path == "" {
			if _, ok := idx.Resource(r.kind); !ok {
				t.Errorf("row %+v: no kind %q in the schema", r, r.kind)
			}
			continue
		}
		n, ok := fields[key{r.kind, r.path}]
		if !ok {
			t.Errorf("row %+v: %s holds no schema path %q", r, r.kind, r.path)
			continue
		}
		if r.value != "" && !slices.Contains(n.Enum(), r.value) {
			t.Errorf("row %+v: %q is not in the enum %v", r, r.value, n.Enum())
		}
	}
}
