// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package milestone decides which items of the roadmap a build serves
// (docs/engineering/02-repository-layout-and-conventions.md "Release
// milestone and tracks"). The served-feature table, the Policy type
// registry, the table of apiVersions and the CLI command table all ask it, so
// one rule decides for a kind, a field, an enum value, a Policy type, an
// apiVersion and a command alike.
//
// An Item says what delivers one of them: a milestone, and a track for an
// item that one track of the milestone serves at its own exit. It has two
// text forms: the value of a +ruralz:planned marker, "M3:ai" (Parse and
// String), and the tag of documents and messages, "Planned (M3: AI
// gateway)" (ParseTag and Tag).
//
// A Serving is what a build serves. Released is the release's, Current
// this build's, and Preview that of the test-only ruralz_preview build,
// which serves the whole milestone in progress so that its tracks are
// tested on built binaries before they exit
// (docs/engineering/03-testing-and-quality-strategy.md "Preview builds").
package milestone

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Release is the newest milestone this release serves.
const Release = 3

// Last is the last milestone of the roadmap.
const Last = 5

// exited returns the tracks of the milestone in progress that have exited.
// The change that adds one removes its markers and document tags; when the
// milestone exits, Release names it and the list is empty again.
func exited() []Track { return []Track{EventPublishing, TrafficPlugins} }

// Track is the slug of a track of a milestone that exits per track; ""
// names none.
type Track string

// The tracks of M3.
const (
	AI           Track = "ai"
	GRPCGraphQL  Track = "grpc-graphql"
	WebSocketSSE Track = "websocket-sse"
	HTTP3        Track = "http3"
)

// The tracks of M4.
const (
	EventPublishing Track = "event-publishing"
	TrafficPlugins  Track = "traffic-plugins"
	EventIngress    Track = "event-ingress"
	MultiRegion     Track = "multi-region"
)

// track is one row of the track table.
type track struct {
	slug      Track
	milestone int
	name      string
}

// tracks returns the track table, in the order the tracks exit.
func tracks() []track {
	return []track{
		{AI, 3, "AI gateway"},
		{GRPCGraphQL, 3, "gRPC and GraphQL"},
		{WebSocketSSE, 3, "WebSocket and SSE"},
		{HTTP3, 3, "HTTP/3"},
		{EventPublishing, 4, "Event publishing"},
		{TrafficPlugins, 4, "Traffic and Plugins"},
		{EventIngress, 4, "Event ingress"},
		{MultiRegion, 4, "Multi-region"},
	}
}

// lookup returns the row of t and its position in the table.
func lookup(t Track) (track, int, bool) {
	all := tracks()
	i := slices.IndexFunc(all, func(r track) bool { return r.slug == t })
	if i < 0 {
		return track{}, len(all), false
	}
	return all[i], i, true
}

// Item is what delivers an item of the roadmap: its milestone and, when one
// track serves it at its own exit, the track. The zero Item is planned for
// nothing: every build serves it.
type Item struct {
	// Milestone is n of the milestone Mn.
	Milestone int
	// Track is the track that serves the item; "" when the item is served
	// as its milestone exits.
	Track Track
}

// IsZero reports whether i is planned for nothing.
func (i Item) IsZero() bool { return i == Item{} }

// String returns the value of i's +ruralz:planned marker: "M3" or "M3:ai".
func (i Item) String() string {
	s := "M" + strconv.Itoa(i.Milestone)
	if i.Track != "" {
		s += ":" + string(i.Track)
	}
	return s
}

// Label returns the milestone of i with the name of its track: "M3" or
// "M3: AI gateway".
func (i Item) Label() string {
	s := "M" + strconv.Itoa(i.Milestone)
	if i.Track == "" {
		return s
	}
	if r, _, ok := lookup(i.Track); ok {
		return s + ": " + r.name
	}
	return s + ": " + string(i.Track)
}

// Tag returns the tag documents and messages give i: "Planned (M3)" or
// "Planned (M3: AI gateway)".
func (i Item) Tag() string { return "Planned (" + i.Label() + ")" }

// Compare orders items by when they are served: by milestone, then the
// items of its tracks in the order the tracks exit, then those served as
// the milestone itself exits.
func Compare(a, b Item) int {
	at := func(i Item) int {
		_, n, _ := lookup(i.Track)
		return n
	}
	return cmp.Or(cmp.Compare(a.Milestone, b.Milestone), cmp.Compare(at(a), at(b)))
}

// Parse returns the item of a +ruralz:planned marker's value: "M<n>", n
// from 0 to Last without leading zeros, alone or before ":" and the slug
// of a track of that milestone.
func Parse(s string) (Item, error) {
	name, slug, tracked := strings.Cut(s, ":")
	n, err := number(name)
	if err != nil {
		return Item{}, err
	}
	if !tracked {
		return Item{Milestone: n}, nil
	}
	r, _, ok := lookup(Track(slug))
	switch {
	case !ok:
		return Item{}, fmt.Errorf("%q names no track", slug)
	case r.milestone != n:
		return Item{}, fmt.Errorf("%q is a track of M%d, not of M%d", slug, r.milestone, n)
	}
	return Item{Milestone: n, Track: r.slug}, nil
}

// ParseLabel returns the item Label names: "M3" or "M3: AI gateway".
func ParseLabel(s string) (Item, error) {
	name, title, tracked := strings.Cut(s, ": ")
	n, err := number(name)
	if err != nil {
		return Item{}, err
	}
	if !tracked {
		return Item{Milestone: n}, nil
	}
	for _, r := range tracks() {
		if r.name == title && r.milestone == n {
			return Item{Milestone: n, Track: r.slug}, nil
		}
	}
	return Item{}, fmt.Errorf("%q names no track of M%d", title, n)
}

// ParseTag returns the item of a tag: "Planned (M3)" or "Planned (M3: AI
// gateway)".
func ParseTag(s string) (Item, error) {
	label, ok := strings.CutPrefix(s, "Planned (")
	if ok {
		label, ok = strings.CutSuffix(label, ")")
	}
	if !ok {
		return Item{}, fmt.Errorf("%q is no Planned tag", s)
	}
	i, err := ParseLabel(label)
	if err != nil {
		return Item{}, fmt.Errorf("the tag %q: %w", s, err)
	}
	return i, nil
}

// number returns n of a milestone "M<n>".
func number(s string) (int, error) {
	if rest, ok := strings.CutPrefix(s, "M"); ok && len(rest) == 1 && rest[0] >= '0' && int(rest[0]-'0') <= Last {
		return int(rest[0] - '0'), nil
	}
	return 0, fmt.Errorf("%q is no milestone from M0 to M%d", s, Last)
}

// Serving says which items a build serves.
type Serving struct {
	// Release is the newest milestone whose items the build serves, all of
	// them; the milestone in progress is the one after it.
	Release int
	// Exited holds the tracks of the milestone in progress that have
	// exited.
	Exited []Track
	// InProgress adds every other item of the milestone in progress.
	InProgress bool
}

// Serves reports whether s serves i: once the release milestone reaches
// i's milestone, or i's track has exited.
func (s Serving) Serves(i Item) bool {
	switch {
	case i.Milestone <= s.Release:
		return true
	case i.Milestone > s.Release+1:
		return false
	case s.InProgress:
		return true
	default:
		return i.Track != "" && slices.Contains(s.Exited, i.Track)
	}
}

// Released returns what this release serves, whatever the build's tags.
func Released() Serving { return Serving{Release: Release, Exited: exited()} }

// Preview returns what a ruralz_preview build serves: what the release
// serves and every item of the milestone in progress.
func Preview() Serving {
	s := Released()
	s.InProgress = true
	return s
}

// Current returns what this build serves: Released in every build but the
// ruralz_preview one, which serves Preview.
func Current() Serving {
	if PreviewBuild {
		return Preview()
	}
	return Released()
}
