// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package main

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestScorecardOutput: releasekit reads what the Scorecard of PATH, which
// make integration makes the pinned one, writes: its version, the time, and
// the name, score, reason and address of each check. The run measures a
// folder instead of the repository on GitHub, with checks that read files
// alone, so it needs no network and only the findings about that are left.
func TestScorecardOutput(t *testing.T) {
	bin, err := exec.LookPath("scorecard")
	if err != nil {
		t.Skip("scorecard is not installed (make integration installs the pinned release into bin/)")
	}
	dir, out := t.TempDir(), filepath.Join(t.TempDir(), scorecardName)
	writeFile(t, filepath.Join(dir, "LICENSE"), readRepo(t, "LICENSE"))
	// The flags of the Makefile, with a folder for the repository.
	m := regexp.MustCompile(`\$\(SCORECARD\) --repo=\$\(SCORECARD_REPO\) (.*) --output `).FindStringSubmatch(readRepo(t, "Makefile"))
	if m == nil {
		t.Fatal("the Makefile runs no $(SCORECARD)")
	}
	args := append([]string{"--local=" + dir, "--checks=Binary-Artifacts,License,Security-Policy", "--output", out}, strings.Fields(m[1])...)
	if text, err := exec.CommandContext(t.Context(), bin, args...).CombinedOutput(); err != nil { //nolint:gosec // The Scorecard of PATH with the test's own arguments.
		t.Fatalf("scorecard %q: %v\n%s", args, err, text)
	}

	r, findings := parseScorecard(readBack(t, out))
	want := []string{
		`measures the repository "file://` + dir + `", want "` + scorecardRepo + `"`,
		`commit "unknown" is not a full lower-case Git commit`,
		"lacks the check " + scorecardSigned + ": a release publishes a run of every check",
	}
	if !slices.Equal(findings, want) {
		t.Errorf("findings %q, want %q", findings, want)
	}
	pin := regexp.MustCompile(`(?m)^SCORECARD_VERSION=(.+)$`).FindStringSubmatch(readRepo(t, "scripts/install-tools.sh"))
	if pin == nil || r.Scorecard.Version != "v"+pin[1] {
		t.Errorf("the result comes from Scorecard %q, but install-tools.sh pins %q", r.Scorecard.Version, pin)
	}
	// GitHub alone tells Scorecard which license the file holds.
	scores := map[string]int{"Binary-Artifacts": 10, "License": 9, "Security-Policy": 0}
	for _, c := range r.Checks {
		if c.Score == nil || *c.Score != scores[c.Name] || c.Reason == "" || !strings.HasPrefix(c.Documentation.URL, "https://github.com/ossf/scorecard/") {
			t.Errorf("check %s, want one with the score %d, a reason and an address", jsonText(c), scores[c.Name])
		}
		delete(scores, c.Name)
	}
	if len(scores) > 0 {
		t.Errorf("the result lacks the checks %v", scores)
	}
	var notes strings.Builder
	writeScorecard(&notes, &r)
	if got := notes.String(); !strings.Contains(got, "docs/checks.md#binary-artifacts) | 10 | no binaries found in the repo |\n") {
		t.Errorf("the notes lack a check of the result:\n%s", got)
	}
}
