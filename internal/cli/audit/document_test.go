// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// referenceTable returns the rows of the table of
// docs/reference/01-cli-and-api-surface.md "Bundle audit" whose header is
// header, each cell trimmed and with its escaped pipes read.
func referenceTable(t *testing.T, header string) [][]string {
	t.Helper()
	const path = "../../../docs/reference/01-cli-and-api-surface.md"
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, text, _ := strings.Cut(string(b), "\n### Bundle audit\n")
	text, _, _ = strings.Cut(text, "\n### ")
	_, table, ok := strings.Cut(text, "\n"+header+"\n")
	if !ok {
		t.Fatalf("%s \"Bundle audit\" has no table %q", path, header)
	}
	const pipe = "\x00"
	var rows [][]string
	for line := range strings.SplitSeq(table, "\n") {
		if !strings.HasPrefix(line, "|") {
			break
		}
		line = strings.ReplaceAll(line, `\|`, pipe)
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i, c := range cells {
			cells[i] = strings.TrimSpace(strings.ReplaceAll(c, pipe, "|"))
		}
		rows = append(rows, cells)
	}
	if len(rows) < 2 || strings.Trim(rows[0][0], "-") != "" {
		t.Fatalf("the table %q has no rows", header)
	}
	return rows[1:]
}

// TestReferenceListsTheRules: the reference has a row for each rule, in the
// order of Rules and with its severity.
func TestReferenceListsTheRules(t *testing.T) {
	var got, want []string
	for _, row := range referenceTable(t, "| Rule | Severity | Finding |") {
		got = append(got, strings.Trim(row[0], "`")+" "+row[1])
	}
	for _, r := range Rules() {
		want = append(want, r.Name+" "+r.Severity.String())
	}
	if !slices.Equal(got, want) {
		t.Errorf("the reference lists\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestReferenceReadsTheConditions: the audit finds what the reference says of
// each condition it shows, on a model with candidates in two Regions: whether
// it holds a residency term, which a Semantic Cache on the Route shows, and
// what ai-residency-mixed-term names.
func TestReferenceReadsTheConditions(t *testing.T) {
	names := regexp.MustCompile("`([^`]+)`")
	for _, row := range referenceTable(t, "| `when` of a candidate | Read as | `ai-residency-mixed-term` names |") {
		when := strings.Trim(row[0], "`")
		t.Run(when, func(t *testing.T) {
			fs := audited(t, gateway(""), aiProvider("eu", "eu"), aiProvider("us", "us"),
				aiModel("chat", "", candidate{"eu", "eu", when}, candidate{"us", "us", ""}),
				aiUpstream("llm", "chat"), semanticCachePolicy(), aiRoute("llm", "llm", "cache"))
			if term := len(ofRule(fs, RuleAIResidencySemanticCache)) > 0; term != (row[1] != "No residency term") {
				t.Errorf("a residency term: %v, but the reference says %q", term, row[1])
			}
			var want []string
			if row[2] != "Nothing" {
				var others []string
				for _, m := range names.FindAllStringSubmatch(row[2], -1) {
					others = append(others, m[1])
				}
				want = []string{`AIModel/chat spec.candidates[name=eu].when: a residency term of candidate "eu" also reads ` +
					strings.Join(others, ", ") + `, which may only narrow it with &&`}
			}
			if got := unplaced(fs, RuleAIResidencyMixedTerm); !slices.Equal(got, want) {
				t.Errorf("ai-residency-mixed-term findings = %q, want %q", got, want)
			}
		})
	}
}
