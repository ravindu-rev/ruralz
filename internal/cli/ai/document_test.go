// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/cli/command"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Documents that describe the commands, whose examples these tests run.
const (
	referenceDoc = "../../../docs/reference/01-cli-and-api-surface.md"
	gatewayAIDoc = "../../../docs/architecture/06-ai-llm-gateway.md"
)

// section returns the text of the document at path from the heading title up
// to the next heading.
func section(t *testing.T, path, title string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a document of the repository.
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(b), "\n### "+title+"\n")
	if !ok {
		t.Fatalf("%s has no section %q", path, title)
	}
	text, _, _ = strings.Cut(text, "\n### ")
	return text
}

// fence returns the first code block of lang in text.
func fence(t *testing.T, text, lang string) string {
	t.Helper()
	_, block, _ := strings.Cut(text, "\n```"+lang+"\n")
	block, _, ok := strings.Cut(block, "\n```\n")
	if !ok {
		t.Fatalf("no %s block", lang)
	}
	return block + "\n"
}

// arguments returns those of the first command in text that starts with
// name.
func arguments(t *testing.T, text, name string) []string {
	t.Helper()
	_, rest, _ := strings.Cut(text, "`ruralz "+name+" ")
	line, _, ok := strings.Cut(rest, "`")
	if !ok {
		t.Fatalf("no command ruralz %s", name)
	}
	return append(strings.Fields(name), strings.Fields(line)...)
}

// cells returns the rows of the first table in text whose header starts with
// column, the cells of each trimmed.
func cells(t *testing.T, text, column string) [][]string {
	t.Helper()
	_, table, ok := strings.Cut(text, "\n| "+column+" |")
	if !ok {
		t.Fatalf("no table of %q", column)
	}
	var rows [][]string
	for _, line := range strings.Split(table, "\n")[2:] {
		line, ok := strings.CutPrefix(line, "| ")
		if !ok {
			break
		}
		row := strings.Split(strings.TrimSuffix(line, " |"), " | ")
		for i := range row {
			row[i] = strings.TrimSpace(row[i])
		}
		rows = append(rows, row)
	}
	return rows
}

// names returns the texts between backquotes in cell.
func names(cell string) []string {
	var out []string
	for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(cell, -1) {
		out = append(out, m[1])
	}
	return out
}

// TestCostDocument runs the example of ruralz ai cost in the CLI reference
// and holds its table of columns to the output: every column of the tables,
// every column of the CSV and nothing else.
func TestCostDocument(t *testing.T) {
	text := section(t, referenceDoc, "AI verbs in detail")
	t.Chdir(t.TempDir())
	if err := os.WriteFile("access.log", []byte(fence(t, text, "json")), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, nil, arguments(t, text, "ai cost --group-by")...).want(t, "the example", command.ExitOK, fence(t, text, "text"), "")

	var columns, members []string
	for _, row := range cells(t, text, "Column") {
		columns, members = append(columns, names(row[0])...), append(members, names(row[1])...)
	}
	wantColumns, wantMembers := map[string]bool{}, map[string]bool{}
	for _, g := range groupings() {
		table, _, _ := strings.Cut(run(t, nil, "ai", "cost", "--group-by", g.value, "access.log").stdout, "\n")
		for _, name := range regexp.MustCompile(` {2,}`).Split(table, -1) {
			wantColumns[name] = true
		}
		header, _, _ := strings.Cut(run(t, nil, "ai", "cost", "--group-by", g.value, "--output", "csv", "access.log").stdout, "\n")
		for _, name := range strings.Split(header, ",") {
			wantMembers[name] = true
		}
	}
	for _, tc := range []struct {
		what string
		got  []string
		want map[string]bool
	}{{"columns of the tables", columns, wantColumns}, {"members and columns of the CSV", members, wantMembers}} {
		slices.Sort(tc.got)
		for _, name := range tc.got {
			if !tc.want[name] {
				t.Errorf("the document names %s among the %s", name, tc.what)
			}
			delete(tc.want, name)
		}
		if len(tc.want) > 0 {
			t.Errorf("the document lacks %v among the %s", tc.want, tc.what)
		}
	}
}

// TestCalibrateDocument runs the example of ruralz ai calibrate in the CLI
// reference, and once more with a provider that refuses to count.
func TestCalibrateDocument(t *testing.T) {
	text := section(t, referenceDoc, "AI verbs in detail")
	l := newLab(t)
	e, err := estimate.New(l.clk)
	if err != nil {
		t.Fatal(err)
	}
	own := e.Count([]byte(sample))
	anthropic := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectAnthropic, Count: func(string) int64 { return own * 115 / 100 }})
	// The frame of the one message takes some tokens too.
	openai := l.mock(mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, Count: func(string) int64 { return own + 7 }})
	l.provider("anthropic-prod", v1alpha1.AIDialectAnthropic, anthropic.URL(), keyFrom("env", "RURALZ_SECRET_ANTHROPIC", ""), "claude-sonnet-4-5")
	l.provider("openai-prod", v1alpha1.AIDialectOpenAI, openai.URL(), keyFrom("env", "RURALZ_SECRET_OPENAI", ""), "gpt-4.1-mini")
	l.environ = []string{"RURALZ_SECRET_ANTHROPIC=" + testKey, "RURALZ_SECRET_OPENAI=" + testKey}
	bundle, err := os.ReadFile(filepath.Join(l.bundle(), "ruralz.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(writeBundle(t, map[string]string{"bundle/ruralz.yaml": string(bundle), "control/environments.yaml": environments}))

	args := arguments(t, text, "ai calibrate")[2:]
	_, after, _ := strings.Cut(text, "`ruralz ai calibrate ")
	want := fence(t, after, "yaml")
	l.run(args...).want(t, "the example", command.ExitOK, want, "")

	if err := openai.SetAnswer(mockai.CountTokens, mockai.Answer{Failure: mockai.RateLimited}); err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(want, "---\n")
	r := l.run(args...)
	r.want(t, "a provider that refuses", command.ExitNoResult, first, r.stderr)
	if line := strings.TrimSuffix(r.stderr, "\n"); line == "" || !strings.Contains(text, "`"+line+"`") {
		t.Errorf("the document does not show the failure %q", line)
	}
}

// TestCountDocument holds the calls to the table of count endpoints in the
// AI gateway's document, a row for every dialect.
func TestCountDocument(t *testing.T) {
	rows := map[string][]string{}
	for _, row := range cells(t, section(t, gatewayAIDoc, "Authoritative usage and estimates"), "`dialect`") {
		rows[row[0]] = row
	}
	for _, dialect := range []v1alpha1.AIDialect{
		v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini,
		v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama,
	} {
		op, err := operationOf(dialect, "", "MODEL", testPrompt)
		row := rows["`"+string(dialect)+"`"]
		if err != nil || len(row) != 4 {
			t.Errorf("%s: %v, and the row %q", dialect, err, row)
			continue
		}
		endpoint := "POST " + strings.Replace(op.path, "MODEL", "{model}", 1)
		if !slices.Contains(names(row[1]), endpoint) || !slices.Equal(names(row[2]), []string{op.member}) {
			t.Errorf("%s calls %s and reads %s, which the document gives as %s and %s", dialect, endpoint, op.member, row[1], row[2])
		}
	}
}
