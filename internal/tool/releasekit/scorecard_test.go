// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// changedScorecard is the fixture's result after change.
func changedScorecard(t *testing.T, change func(doc map[string]any)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), scorecardName)
	writeFile(t, path, fixtureScorecard(t))
	rewriteJSON(t, path, change)
	return string(readBack(t, path))
}

// checkNamed returns the check of a result document.
func checkNamed(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	for _, c := range doc["checks"].([]any) {
		if c := c.(map[string]any); c["name"] == name {
			return c
		}
	}
	t.Fatalf("no check %s", name)
	return nil
}

// TestParseScorecard: a result of every check is fit for a release, however
// low its scores are and although checks have no result; each way in which
// it is not a result of this repository is a finding of its own.
func TestParseScorecard(t *testing.T) {
	r, findings := parseScorecard([]byte(fixtureScorecard(t)))
	if len(findings) != 0 || len(r.Checks) != 18 || *r.Score != 8.3 {
		t.Fatalf("the fixture: %d checks, findings %q", len(r.Checks), findings)
	}
	low := changedScorecard(t, func(doc map[string]any) {
		doc["score"] = 0
		for _, c := range doc["checks"].([]any) {
			c.(map[string]any)["score"] = 0
		}
	})
	if _, findings := parseScorecard([]byte(low)); len(findings) != 0 {
		t.Errorf("a score of 0: findings %q, want none", findings)
	}
	for _, tt := range []struct {
		name   string
		change func(doc map[string]any)
		want   string
	}{
		{"another repository", func(doc map[string]any) {
			doc["repo"].(map[string]any)["name"] = "github.com/ravindu-rev/other"
		}, `measures the repository "github.com/ravindu-rev/other", want "github.com/ravindu-rev/ruralz"`},
		{"no commit", func(doc map[string]any) {
			doc["repo"].(map[string]any)["commit"] = "HEAD"
		}, `commit "HEAD" is not a full lower-case Git commit`},
		{"no time", func(doc map[string]any) { doc["date"] = "2026-10-01" }, `date "2026-10-01" is not RFC 3339`},
		{"a build of Scorecard that is no release", func(doc map[string]any) {
			doc["scorecard"].(map[string]any)["version"] = "unknown"
		}, `comes from Scorecard "unknown", which is no release of it`},
		{"no score", func(doc map[string]any) { delete(doc, "score") }, "has no score from 0 to 10"},
		{"no result at all", func(doc map[string]any) { doc["score"] = -1 }, "has no score from 0 to 10"},
		{"a score above 10", func(doc map[string]any) { doc["score"] = 10.1 }, "has no score from 0 to 10"},
		{"a check without its score", func(doc map[string]any) {
			delete(checkNamed(t, doc, "SAST"), "score")
		}, "has no score from 0 to 10, nor -1 for no result, of the check SAST"},
		{"a check with another score", func(doc map[string]any) {
			checkNamed(t, doc, "SAST")["score"] = 11
		}, "has no score from 0 to 10, nor -1 for no result, of the check SAST"},
		{"a check listed twice", func(doc map[string]any) {
			checkNamed(t, doc, "SAST")["name"] = "License"
		}, `lists the check "License" without a name or twice`},
		{"a check without a name", func(doc map[string]any) {
			delete(checkNamed(t, doc, "SAST"), "name")
		}, `lists the check "" without a name or twice`},
		{"a run of some checks", func(doc map[string]any) {
			doc["checks"] = doc["checks"].([]any)[:5]
		}, "lacks the check Signed-Releases: a release publishes a run of every check"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, findings := parseScorecard([]byte(changedScorecard(t, tt.change)))
			if len(findings) != 1 || findings[0] != tt.want {
				t.Errorf("findings %q, want %q alone", findings, tt.want)
			}
		})
	}
	for _, text := range []string{"", "Error: processing", `[]`, `{"score": "8.3"}`} {
		if _, findings := parseScorecard([]byte(text)); len(findings) != 1 || !strings.HasPrefix(findings[0], "is no Scorecard result: ") {
			t.Errorf("%q: findings %q", text, findings)
		}
	}
}

// TestScorecardCommand: releasekit scorecard prints the score, the commit
// and the checks without a result, and exits with 1 for a file that a
// release cannot publish and for the one that Scorecard never wrote.
func TestScorecardCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), scorecardName)
	command := func() (code int, stdout, stderr string) {
		var out, errs bytes.Buffer
		code = run(t.Context(), []string{"scorecard", "-result", path}, &out, &errs, testEnv(nil, nil))
		return code, out.String(), errs.String()
	}
	if code, _, stderr := command(); code != 1 || !strings.Contains(stderr, path+": Scorecard wrote no result\n") {
		t.Errorf("without a file: exit %d, stderr %q", code, stderr)
	}
	writeFile(t, path, "")
	if code, _, stderr := command(); code != 1 || !strings.Contains(stderr, path+" is no Scorecard result: ") {
		t.Errorf("an empty file: exit %d, stderr %q", code, stderr)
	}
	writeFile(t, path, fixtureScorecard(t))
	want := "releasekit: OpenSSF Scorecard 8.3 of 10, measured by Scorecard v5.7.0 at commit " + fixtureCommit + "; no result for Branch-Protection and Packaging\n"
	if code, stdout, stderr := command(); code != 0 || stdout != want || stderr != "" {
		t.Errorf("exit %d, stdout %q, stderr %q; want 0 and %q", code, stdout, stderr, want)
	}
	rewriteJSON(t, path, func(doc map[string]any) {
		doc["score"] = 7
		checkNamed(t, doc, "Branch-Protection")["score"], checkNamed(t, doc, "Packaging")["score"] = 8, 10
	})
	if code, stdout, _ := command(); code != 0 || !strings.Contains(stdout, "OpenSSF Scorecard 7.0 of 10") || strings.Contains(stdout, "no result") {
		t.Errorf("every check with a result: exit %d, stdout %q", code, stdout)
	}
}

// TestPackageScorecard: the release directory carries the result as
// Scorecard wrote it, and the manifest what it says. A release is refused
// without one or with one that is older than its commit, before anything is
// written; a development build may lack it.
func TestPackageScorecard(t *testing.T) {
	fx := newFixture(t, "0.2.0")
	m, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
	if err != nil {
		t.Fatal(err)
	}
	data := readBack(t, filepath.Join(fx.out, scorecardName))
	if string(data) != fixtureScorecard(t) {
		t.Error("the packaged result is not the one that Scorecard wrote")
	}
	want := scorecardInfo{
		Name: "scorecard.json", Size: int64(len(data)), SHA256: sha256Hex(data), Score: 8.3, Tool: "v5.7.0", Date: "2026-10-01T13:05:10Z", Commit: fixtureCommit,
	}
	if m.Scorecard == nil || *m.Scorecard != want {
		t.Errorf("manifest entry %s, want %s", jsonText(m.Scorecard), jsonText(want))
	}

	for _, tt := range []struct {
		name   string
		change func(*testing.T, *fixture)
		want   string
	}{
		{"no result", func(_ *testing.T, fx *fixture) { fx.scorecard = "" }, "the release 0.2.0 has no OpenSSF Scorecard result: measure the repository"},
		{"an earlier build's result", func(t *testing.T, fx *fixture) {
			rewriteJSON(t, fx.scorecard, func(doc map[string]any) { doc["date"] = "2026-10-01T12:30:44Z" })
		}, " was measured at 2026-10-01T12:30:44Z, before the release's commit of 2026-10-01T12:30:45Z"},
		{"another repository's result", func(t *testing.T, fx *fixture) {
			rewriteJSON(t, fx.scorecard, func(doc map[string]any) { doc["repo"].(map[string]any)["name"] = "github.com/ossf/scorecard" })
		}, ` measures the repository "github.com/ossf/scorecard"`},
	} {
		fx := newFixture(t, "0.2.0")
		tt.change(t, fx)
		_, err := runPackage(t.Context(), fx.options(), fx.pkgDeps())
		var fe *findingsError
		if !errors.As(err, &fe) || len(fe.findings) != 1 || !strings.Contains(fe.findings[0], tt.want) {
			t.Errorf("%s: %v, want the finding %q", tt.name, err, tt.want)
		}
		if _, err := os.Stat(fx.out); !os.IsNotExist(err) {
			t.Errorf("%s: a release directory was written", tt.name)
		}
	}

	gone := newFixture(t, "0.2.0")
	gone.scorecard += ".absent"
	var fe *findingsError
	if _, err := runPackage(t.Context(), gone.options(), gone.pkgDeps()); err == nil || errors.As(err, &fe) {
		t.Errorf("a named result that is not there: %v, want an error and no finding", err)
	}
	for _, version := range []string{"0.0.0-dev", "0.2.0-rc.1"} {
		dev := newFixture(t, version)
		dev.scorecard = ""
		dm, err := runPackage(t.Context(), dev.options(), dev.pkgDeps())
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]json.RawMessage
		if err := json.Unmarshal(readBack(t, filepath.Join(dev.out, manifestName)), &doc); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dev.out, scorecardName)); !os.IsNotExist(err) || dm.Scorecard != nil || string(doc["scorecard"]) != "null" {
			t.Errorf("the development build %s without a result: manifest entry %s, %v", version, doc["scorecard"], err)
		}
	}
}

// TestWriteScorecard: the notes give the repository's score with its tool,
// day and commit, then every check with its score, or that it has no result,
// and its reason. A reason adds no markup and no row to the table, and only
// an address of Scorecard's own documents becomes a link.
func TestWriteScorecard(t *testing.T) {
	text := changedScorecard(t, func(doc map[string]any) {
		doc["date"] = "2026-10-02T01:05:10+02:00"
		sast := checkNamed(t, doc, "SAST")
		sast["reason"] = "no <b>tool</b> | 10 |\n| [x](y) | 10"
		checkNamed(t, doc, "Fuzzing")["documentation"].(map[string]any)["url"] = "https://github.com/ossf/scorecard/blob/main/docs/checks.md#fuzzing) [z](https://example.com"
	})
	r, findings := parseScorecard([]byte(text))
	if len(findings) != 0 {
		t.Fatal(findings)
	}
	var b strings.Builder
	writeScorecard(&b, &r)
	got := b.String()
	const docs = "https://github.com/ossf/scorecard/blob/d7552fb3cdc05e9f6426177d3328887304fce554/docs/checks.md#"
	for _, want := range []string{
		"The [OpenSSF Scorecard](https://github.com/ossf/scorecard) rates how the repository is developed, protected and released: **8.3 of 10**, " +
			"measured by Scorecard v5.7.0 on 2026-10-01 at commit [`0123456789ab`](https://github.com/ravindu-rev/ruralz/commit/" + fixtureCommit + "), " +
			"before this release was published, so it judges the earlier releases. `scorecard.json` holds the details of every check.\n\n" +
			"| Check | Score | Reason |\n|---|---|---|\n" +
			"| [Binary-Artifacts](" + docs + "binary-artifacts) | 10 | no binaries found in the repo |\n",
		"| [Branch-Protection](" + docs + "branch-protection) | No result | internal error: error during branchesHandler.setup: ",
		"| [Code-Review](" + docs + "code-review) | 3 | Found 9/30 approved changesets -- score normalized to 3 |\n",
		"| Fuzzing | 10 | project is fuzzed |\n",
		"| [Packaging](" + docs + "packaging) | No result | packaging workflow not detected |\n",
		"| [SAST](" + docs + `sast) | 0 | no \<b\>tool\</b\> \| 10 \| \| \[x\](y) \| 10 |` + "\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("notes lack %q:\n%s", want, got)
		}
	}
	if rows := strings.Count(got, "\n| "); rows != len(r.Checks)+1 {
		t.Errorf("the table has %d rows with its head, want %d:\n%s", rows, len(r.Checks)+1, got)
	}

	b.Reset()
	writeScorecard(&b, nil)
	if got := b.String(); got != "This build measured no OpenSSF Scorecard.\n" {
		t.Errorf("without a result: %q", got)
	}
}
