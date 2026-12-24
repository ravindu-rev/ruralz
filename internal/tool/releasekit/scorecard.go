// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// scorecardName is the OpenSSF Scorecard result in the release directory,
// byte for byte as the pinned Scorecard wrote it.
const scorecardName = "scorecard.json"

// scorecardRepo is the repository that a release measures, as Scorecard
// names it.
const scorecardRepo = "github.com/ravindu-rev/ruralz"

// scorecardSigned is the check of the published releases' signatures, which
// SM-12 names (docs/engineering/04-release-versioning-and-compatibility.md,
// "Release artifacts"): a result without it did not run every check.
const scorecardSigned = "Signed-Releases"

// noScore is the score of a check without a result, such as one whose
// settings the token may not read. The repository's score leaves it out.
const noScore = -1

// scorecardResult is what `scorecard --format=json` writes about one
// repository, as far as a release reads it.
type scorecardResult struct {
	// Date is when Scorecard measured, in RFC 3339.
	Date string `json:"date"`
	Repo struct {
		Name string `json:"name"`
		// Commit is the newest commit of the default branch at that time.
		Commit string `json:"commit"`
	} `json:"repo"`
	Scorecard struct {
		Version string `json:"version"`
	} `json:"scorecard"`
	// Score is the weighted mean of the checks that have a result.
	Score  *float64         `json:"score"`
	Checks []scorecardCheck `json:"checks"`
}

// scorecardCheck is one check of a result.
type scorecardCheck struct {
	Name string `json:"name"`
	// Score is 0 to 10, or noScore.
	Score         *int   `json:"score"`
	Reason        string `json:"reason"`
	Documentation struct {
		URL string `json:"url"`
	} `json:"documentation"`
}

// parseScorecard reads a result. The findings say what keeps a release from
// publishing it: another repository, a result of no commit or time, one of a
// Scorecard that is no release, one without a score, and a check that is
// missing, listed twice or without its score. A low score is no finding.
func parseScorecard(data []byte) (scorecardResult, []string) {
	var r scorecardResult
	if err := json.Unmarshal(data, &r); err != nil {
		return r, []string{fmt.Sprintf("is no Scorecard result: %v", err)}
	}
	var a audit
	if r.Repo.Name != scorecardRepo {
		a.add("measures the repository %q, want %q", r.Repo.Name, scorecardRepo)
	}
	if err := checkCommit(r.Repo.Commit); err != nil {
		a.add("%v", err)
	}
	if _, err := time.Parse(time.RFC3339, r.Date); err != nil {
		a.add("date %q is not RFC 3339", r.Date)
	}
	if !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(r.Scorecard.Version) {
		a.add("comes from Scorecard %q, which is no release of it", r.Scorecard.Version)
	}
	if r.Score == nil || *r.Score < 0 || *r.Score > 10 {
		a.add("has no score from 0 to 10")
	}
	seen := map[string]bool{}
	for _, c := range r.Checks {
		switch {
		case c.Name == "" || seen[c.Name]:
			a.add("lists the check %q without a name or twice", c.Name)
		case c.Score == nil || *c.Score < noScore || *c.Score > 10:
			a.add("has no score from 0 to 10, nor %d for no result, of the check %s", noScore, c.Name)
		}
		seen[c.Name] = true
	}
	if !seen[scorecardSigned] {
		a.add("lacks the check %s: a release publishes a run of every check", scorecardSigned)
	}
	return r, a.findings
}

// parseReleaseScorecard is parseScorecard for the release of a commit made
// at commitTime: a result measured before it was left by an earlier build.
func parseReleaseScorecard(data []byte, commitTime time.Time) (scorecardResult, []string) {
	r, findings := parseScorecard(data)
	if at, err := time.Parse(time.RFC3339, r.Date); err == nil && at.Before(commitTime) {
		findings = append(findings, fmt.Sprintf("was measured at %s, before the release's commit of %s: measure the repository again",
			at.UTC().Format(time.RFC3339), commitTime.UTC().Format(time.RFC3339)))
	}
	return r, findings
}

// info describes a result without findings for the manifest.
func (r scorecardResult) info(data []byte) *scorecardInfo {
	return &scorecardInfo{
		Name: scorecardName, Size: int64(len(data)), SHA256: sha256Hex(data),
		Score: *r.Score, Tool: r.Scorecard.Version, Date: r.Date, Commit: r.Repo.Commit,
	}
}

// summary says in one line what a result without findings holds.
func (r scorecardResult) summary() string {
	var none []string
	for _, c := range r.Checks {
		if *c.Score == noScore {
			none = append(none, c.Name)
		}
	}
	s := fmt.Sprintf("OpenSSF Scorecard %.1f of 10, measured by Scorecard %s at commit %s", *r.Score, r.Scorecard.Version, r.Repo.Commit)
	if len(none) > 0 {
		s += "; no result for " + joinAnd(none)
	}
	return s
}

// runScorecard reads the result file and returns its summary; what keeps a
// release from publishing it are findings, a file that Scorecard did not
// write included. Scorecard's own exit status cannot tell the two apart: it
// is a failure also when a single check has no result.
func runScorecard(file string) (string, error) {
	data, err := os.ReadFile(file) //nolint:gosec // The result file given on the command line.
	if errors.Is(err, fs.ErrNotExist) {
		return "", &findingsError{[]string{fmt.Sprintf("%s: Scorecard wrote no result", file)}}
	}
	if err != nil {
		return "", err
	}
	r, findings := parseScorecard(data)
	if len(findings) > 0 {
		return "", scorecardFindings(file, findings)
	}
	return r.summary(), nil
}

// scorecardFindings are the findings of parseScorecard about a file.
func scorecardFindings(file string, findings []string) error {
	out := make([]string, len(findings))
	for i, f := range findings {
		out[i] = file + " " + f
	}
	return &findingsError{out}
}

// packageScorecard reads the result that the release directory will carry. A
// release is refused without one, which a development build may lack.
func packageScorecard(o packageOptions, commitTime time.Time) (*scorecardInfo, []byte, error) {
	if o.scorecard == "" {
		if versionKind(o.version) == kindRelease {
			return nil, nil, &findingsError{[]string{fmt.Sprintf(
				"the release %s has no OpenSSF Scorecard result: measure the repository (make release-dry-run does with a token in GH_TOKEN)", o.version)}}
		}
		return nil, nil, nil
	}
	data, err := os.ReadFile(o.scorecard)
	if err != nil {
		return nil, nil, err
	}
	r, findings := parseReleaseScorecard(data, commitTime)
	if len(findings) > 0 {
		return nil, nil, scorecardFindings(o.scorecard, findings)
	}
	return r.info(data), data, nil
}

// verifyScorecard audits the result of a release directory: a release has
// one, the file is what the manifest says of it, and it is a result of the
// repository measured after the release's commit was made.
func verifyScorecard(a *audit, dir string, m *manifest, commitTime time.Time) error {
	got := m.Scorecard
	if got == nil {
		if versionKind(m.Version) == kindRelease {
			a.add("the release %s has no OpenSSF Scorecard result: a release measures its repository", m.Version)
		}
		return nil
	}
	if got.Name != scorecardName {
		a.add("manifest names the OpenSSF Scorecard result %q, want %q", got.Name, scorecardName)
		return nil
	}
	data, err := os.ReadFile(filepath.Join(dir, scorecardName)) //nolint:gosec // A file of the release directory.
	if errors.Is(err, fs.ErrNotExist) {
		a.add("%s is missing", scorecardName)
		return nil
	}
	if err != nil {
		return err
	}
	r, findings := parseReleaseScorecard(data, commitTime)
	for _, f := range findings {
		a.add("%s %s", scorecardName, f)
	}
	if len(findings) == 0 && *got != *r.info(data) {
		a.add("manifest OpenSSF Scorecard result %s, want %s", jsonText(got), jsonText(r.info(data)))
	}
	return nil
}

// readScorecard reads the result of the release directory of the manifest
// file for the notes.
func readScorecard(manifestFile string) (*scorecardResult, error) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(manifestFile), scorecardName))
	if err != nil {
		return nil, err
	}
	r, findings := parseScorecard(data)
	if len(findings) > 0 {
		return nil, scorecardFindings(scorecardName, findings)
	}
	return &r, nil
}

// writeScorecard renders the OpenSSF Scorecard section of the notes: the
// repository's score, then each check with its score and reason. The reasons
// are Scorecard's, which can quote the repository, so they are escaped; a
// name links to Scorecard's description of the check.
func writeScorecard(b *strings.Builder, r *scorecardResult) {
	if r == nil {
		b.WriteString("This build measured no OpenSSF Scorecard.\n")
		return
	}
	day := r.Date
	if at, err := time.Parse(time.RFC3339, r.Date); err == nil {
		day = at.UTC().Format(time.DateOnly)
	}
	fmt.Fprintf(b, "The [OpenSSF Scorecard](https://github.com/ossf/scorecard) rates how the repository is developed, protected and released: **%.1f of 10**, "+
		"measured by Scorecard %s on %s at commit [`%s`](%s/commit/%s), before this release was published, so it judges the earlier releases. "+
		"%s holds the details of every check.\n\n",
		*r.Score, r.Scorecard.Version, day, short(r.Repo.Commit), repoURL, r.Repo.Commit, codeSpan(scorecardName))
	b.WriteString("| Check | Score | Reason |\n|---|---|---|\n")
	documented := regexp.MustCompile(`^https://github\.com/ossf/scorecard/[A-Za-z0-9._/#-]+$`)
	for _, c := range r.Checks {
		name, score := escapeMarkdown(c.Name), "No result"
		if documented.MatchString(c.Documentation.URL) {
			name = "[" + name + "](" + c.Documentation.URL + ")"
		}
		if *c.Score != noScore {
			score = strconv.Itoa(*c.Score)
		}
		fmt.Fprintf(b, "| %s | %s | %s |\n", name, score, escapeMarkdown(strings.Join(strings.Fields(c.Reason), " ")))
	}
}
