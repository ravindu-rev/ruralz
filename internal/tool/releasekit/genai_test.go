// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestGenAINote: the notes of a release that serves AI Routes name the commit
// of the gen_ai conventions its spans follow, and those of one that serves none
// do not.
func TestGenAINote(t *testing.T) {
	line := "\nThe `gen_ai` attributes of this release's spans follow the OpenTelemetry semantic conventions for generative AI at commit [`" + catalog.GenAICommit[:12] +
		"`](https://github.com/open-telemetry/semantic-conventions-genai/tree/" + catalog.GenAICommit + ").\n"
	for _, tc := range []struct {
		name    string
		serving milestone.Serving
		want    int
	}{
		{name: "the release before M3", serving: milestone.Serving{Release: 2}},
		{name: "another track of M3", serving: milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.HTTP3}}},
		{name: "the AI gateway track", serving: milestone.Serving{Release: 2, Exited: []milestone.Track{milestone.AI}}, want: 1},
		{name: "a later milestone", serving: milestone.Serving{Release: 3}, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := sampleNotes("0.3.0")
			in.GenAI = genAINote(tc.serving)
			got := renderNotes(in)
			if n := strings.Count(got, line); n != tc.want || strings.Count(got, "gen_ai") != n {
				t.Errorf("the notes have the line %d times, want %d:\n%s", n, tc.want, got)
			}
		})
	}
}
