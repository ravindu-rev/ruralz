// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package milestone

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// layoutDoc holds the track table this package implements.
const layoutDoc = "../../docs/engineering/02-repository-layout-and-conventions.md"

// TestTracksMatchTheLayoutDocument holds the track table to the one of
// "Release milestone and tracks": the same tracks in the same order, each
// with its name, slug, marker and document tag.
func TestTracksMatchTheLayoutDocument(t *testing.T) {
	data, err := os.ReadFile(layoutDoc)
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(data), "\n### Release milestone and tracks\n")
	if !ok {
		t.Fatalf("%s has no section on the tracks", layoutDoc)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	row := regexp.MustCompile("(?m)^\\| ([^|`]+) \\| `([^`]+)` \\| `\\+ruralz:planned=([^`]+)` \\| `([^`]+)` \\|$")
	var got []track
	for _, m := range row.FindAllStringSubmatch(section, -1) {
		i, err := Parse(m[3])
		if err != nil {
			t.Errorf("marker %q: %v", m[3], err)
			continue
		}
		if string(i.Track) != m[2] || i.Tag() != m[4] {
			t.Errorf("row %q: slug %q and tag %q, want %q and %q", m[0], m[2], m[4], i.Track, i.Tag())
		}
		got = append(got, track{Track(m[2]), i.Milestone, m[1]})
	}
	if want := tracks(); !slices.Equal(got, want) {
		t.Errorf("track rows of %s = %v, want %v", layoutDoc, got, want)
	}
}

// TestForms: an item keeps its milestone and track through both text
// forms.
func TestForms(t *testing.T) {
	tests := []struct {
		item               Item
		marker, label, tag string
	}{
		{Item{}, "M0", "M0", "Planned (M0)"},
		{Item{Milestone: 3}, "M3", "M3", "Planned (M3)"},
		{Item{Milestone: 5}, "M5", "M5", "Planned (M5)"},
		{Item{3, AI}, "M3:ai", "M3: AI gateway", "Planned (M3: AI gateway)"},
		{Item{3, GRPCGraphQL}, "M3:grpc-graphql", "M3: gRPC and GraphQL", "Planned (M3: gRPC and GraphQL)"},
		{Item{3, WebSocketSSE}, "M3:websocket-sse", "M3: WebSocket and SSE", "Planned (M3: WebSocket and SSE)"},
		{Item{3, HTTP3}, "M3:http3", "M3: HTTP/3", "Planned (M3: HTTP/3)"},
		{Item{4, EventPublishing}, "M4:event-publishing", "M4: Event publishing", "Planned (M4: Event publishing)"},
		{Item{4, TrafficPlugins}, "M4:traffic-plugins", "M4: Traffic and Plugins", "Planned (M4: Traffic and Plugins)"},
		{Item{4, EventIngress}, "M4:event-ingress", "M4: Event ingress", "Planned (M4: Event ingress)"},
		{Item{4, MultiRegion}, "M4:multi-region", "M4: Multi-region", "Planned (M4: Multi-region)"},
	}
	for _, tc := range tests {
		if tc.item.String() != tc.marker || tc.item.Label() != tc.label || tc.item.Tag() != tc.tag {
			t.Errorf("%#v = %q, %q, %q; want %q, %q, %q", tc.item, tc.item.String(), tc.item.Label(), tc.item.Tag(), tc.marker, tc.label, tc.tag)
		}
		if got, err := Parse(tc.marker); err != nil || got != tc.item {
			t.Errorf("Parse(%q) = %#v, %v; want %#v", tc.marker, got, err, tc.item)
		}
		if got, err := ParseLabel(tc.label); err != nil || got != tc.item {
			t.Errorf("ParseLabel(%q) = %#v, %v; want %#v", tc.label, got, err, tc.item)
		}
		if got, err := ParseTag(tc.tag); err != nil || got != tc.item {
			t.Errorf("ParseTag(%q) = %#v, %v; want %#v", tc.tag, got, err, tc.item)
		}
	}
	if got := (Item{Milestone: 3, Track: "x"}).Tag(); got != "Planned (M3: x)" {
		t.Errorf("Tag of a track the table lacks = %q", got)
	}
}

// TestFormsRefused: a text form that names no milestone, no track or a
// track of another milestone is an error.
func TestFormsRefused(t *testing.T) {
	for in, want := range map[string]string{
		"":                 `"" is no milestone from M0 to M5`,
		"M":                `"M" is no milestone`,
		"3":                `"3" is no milestone`,
		"m3":               `"m3" is no milestone`,
		"M6":               `"M6" is no milestone`,
		"M-1":              `"M-1" is no milestone`,
		"M03":              `"M03" is no milestone`,
		"M33":              `"M33" is no milestone`,
		"M3x":              `"M3x" is no milestone`,
		"M3:":              `"" names no track`,
		"M3:sse":           `"sse" names no track`,
		"M3: ai":           `" ai" names no track`,
		"M3:AI":            `"AI" names no track`,
		"M4:ai":            `"ai" is a track of M3, not of M4`,
		"M2:ai":            `"ai" is a track of M3, not of M2`,
		"M3:ai:x":          `"ai:x" names no track`,
		"M3:event-ingress": `"event-ingress" is a track of M4, not of M3`,
	} {
		if got, err := Parse(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %#v, %v; want an error with %q", in, got, err, want)
		}
	}
	for in, want := range map[string]string{
		"M3":                             "is no Planned tag",
		"Planned":                        "is no Planned tag",
		"Planned (M3":                    "is no Planned tag",
		"planned (M3)":                   "is no Planned tag",
		"Planned (M3) HTTP":              "is no Planned tag",
		"Planned (M7)":                   `"M7" is no milestone`,
		"Planned (M3:ai)":                `"M3:ai" is no milestone`,
		"Planned (M3: ai)":               `"ai" names no track of M3`,
		"Planned (M4: AI gateway)":       `"AI gateway" names no track of M4`,
		"Planned (M3: AI gateway, SSE)":  `"AI gateway, SSE" names no track of M3`,
		"Planned (M2); C# Planned (M3)":  `is no milestone`,
		"Planned (M3: AI gateway); more": "is no Planned tag",
		"Planned (M3: Multi-region)":     `"Multi-region" names no track of M3`,
	} {
		if got, err := ParseTag(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseTag(%q) = %#v, %v; want an error with %q", in, got, err, want)
		}
	}
}

// TestServes: an item is served once the release milestone reaches its
// milestone, or its track has exited; nothing of a later milestone is.
func TestServes(t *testing.T) {
	m := func(n int, tr ...Track) Item {
		i := Item{Milestone: n}
		if len(tr) > 0 {
			i.Track = tr[0]
		}
		return i
	}
	tests := []struct {
		name string
		s    Serving
		yes  []Item
		no   []Item
	}{
		{
			"no track exited",
			Serving{Release: 2},
			[]Item{{}, m(1), m(2)},
			[]Item{m(3), m(3, AI), m(3, HTTP3), m(4), m(5)},
		},
		{
			"two tracks exited",
			Serving{Release: 2, Exited: []Track{AI, GRPCGraphQL}},
			[]Item{m(2), m(3, AI), m(3, GRPCGraphQL)},
			[]Item{m(3), m(3, WebSocketSSE), m(3, HTTP3), m(4)},
		},
		{
			"every track exited, the milestone not",
			Serving{Release: 2, Exited: []Track{AI, GRPCGraphQL, WebSocketSSE, HTTP3}},
			[]Item{m(3, HTTP3)},
			[]Item{m(3), m(4)},
		},
		{
			"the milestone exited",
			Serving{Release: 3},
			[]Item{m(3), m(3, AI), m(3, HTTP3)},
			[]Item{m(4), m(5)},
		},
		{
			"the milestone in progress in preview",
			Serving{Release: 2, InProgress: true},
			[]Item{m(2), m(3), m(3, AI), m(3, HTTP3)},
			[]Item{m(4), m(4, EventPublishing), m(5)},
		},
		{
			"two tracks of M4 exited",
			Serving{Release: 3, Exited: []Track{EventPublishing, TrafficPlugins}},
			[]Item{m(3, HTTP3), m(4, EventPublishing), m(4, TrafficPlugins)},
			[]Item{m(4), m(4, EventIngress), m(4, MultiRegion), m(5)},
		},
	}
	for _, tc := range tests {
		for _, i := range tc.yes {
			if !tc.s.Serves(i) {
				t.Errorf("%s: %s is not served", tc.name, i)
			}
		}
		for _, i := range tc.no {
			if tc.s.Serves(i) {
				t.Errorf("%s: %s is served", tc.name, i)
			}
		}
	}
}

// TestCompare orders items as they are served.
func TestCompare(t *testing.T) {
	want := []Item{{Milestone: 1}, {Milestone: 2}, {3, AI}, {3, GRPCGraphQL}, {3, WebSocketSSE}, {3, HTTP3}, {Milestone: 3}, {4, EventPublishing}, {4, TrafficPlugins}, {4, EventIngress}, {4, MultiRegion}, {Milestone: 4}}
	got := slices.Clone(want)
	slices.Reverse(got)
	slices.SortFunc(got, Compare)
	if !slices.Equal(got, want) {
		t.Errorf("sorted = %v, want %v", got, want)
	}
	if Compare(Item{3, AI}, Item{3, AI}) != 0 {
		t.Error("an item differs from itself")
	}
}

// TestBuildServes: a build without tags serves exactly what the release
// does, and the preview the whole milestone in progress besides. The
// exited tracks belong to the milestone in progress and none is listed
// twice.
func TestBuildServes(t *testing.T) {
	r, p := Released(), Preview()
	if r.InProgress || r.Release != Release {
		t.Errorf("Released() = %+v", r)
	}
	if !p.InProgress || p.Release != Release || !slices.Equal(p.Exited, r.Exited) {
		t.Errorf("Preview() = %+v, want Released() with the milestone in progress", p)
	}
	if got := Current(); got.InProgress != PreviewBuild || got.Release != Release {
		t.Errorf("Current() = %+v in a build with PreviewBuild %v", got, PreviewBuild)
	}
	seen := map[Track]bool{}
	for _, tr := range r.Exited {
		row, _, ok := lookup(tr)
		if !ok || row.milestone != Release+1 {
			t.Errorf("the exited track %q is no track of M%d, the milestone in progress", tr, Release+1)
		}
		if seen[tr] {
			t.Errorf("the exited track %q is listed twice", tr)
		}
		seen[tr] = true
	}
	if Release >= Last {
		t.Errorf("Release M%d leaves no milestone in progress", Release)
	}
}
