// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package usage

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// document returns the section of the observability document that defines the
// record.
func document(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../../docs/architecture/10-observability.md")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(b), "\n### Usage in the access log\n")
	if !ok {
		t.Fatal("the document has no section on the record")
	}
	text, _, _ = strings.Cut(text, "\n## ")
	return text
}

// TestDocumentMembers: the tables of the document name every member that
// Append writes and no other, and their rows for the guardrails and for what
// is cut every member of a decision and every value there is.
func TestDocumentMembers(t *testing.T) {
	long := full(t)
	for range 20 {
		long.Attempts = append(long.Attempts, Attempt{Provider: "p", Model: "m", Settlement: SettlementInterrupted, Usage: ai.Usage{Input: 1}})
	}
	var records []map[string]any
	if err := json.Unmarshal(Append(nil, []Record{full(t), long}), &records); err != nil {
		t.Fatal(err)
	}
	object, attempt := map[string]bool{}, map[string]bool{}
	decision := map[string]bool{string(GuardrailBlock): true, string(GuardrailRedact): true, string(GuardrailFlag): true, string(GuardrailSkip): true}
	for _, r := range records {
		for name := range r {
			object[name] = true
		}
		for _, a := range r[memberAttempts].([]any) {
			for name := range a.(map[string]any) {
				attempt[name] = true
			}
		}
		decisions, _ := r[memberGuardrails].([]any)
		for _, g := range decisions {
			for name := range g.(map[string]any) {
				decision[name] = true
			}
		}
	}
	cut := map[string]bool{TruncatedStep: true, TruncatedAIModel: true, TruncatedAttempts: true, TruncatedGuardrails: true, TruncatedDetectors: true}

	text := document(t)
	for column, want := range map[string]map[string]bool{"Member": object, "Member of an attempt": attempt} {
		_, table, ok := strings.Cut(text, "\n| "+column+" | Content |\n|---|---|\n")
		if !ok {
			t.Errorf("the document has no table %q", column)
			continue
		}
		table, _, _ = strings.Cut(table, "\n\n")
		var got []string
		for _, row := range strings.Split(table, "\n") {
			for _, m := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(strings.Split(row, " | ")[0], -1) {
				got = append(got, m[1])
			}
		}
		slices.Sort(got)
		if names := slices.Sorted(maps.Keys(want)); !slices.Equal(got, names) {
			t.Errorf("the table %q names\n%v\nbut Append writes\n%v", column, got, names)
		}
	}
	for member, want := range map[string]map[string]bool{memberGuardrails: decision, memberTruncated: cut} {
		_, row, _ := strings.Cut(text, "\n| `"+member+"` | ")
		row, _, _ = strings.Cut(row, "\n")
		for _, name := range slices.Sorted(maps.Keys(want)) {
			if !strings.Contains(row, "`"+name+"`") {
				t.Errorf("the row of %q does not name `%s`: %s", member, name, row)
			}
		}
	}
}

// TestDocumentExample: the example of the document is what Append writes for
// it, and its cost is that of the prices of the AIProvider example.
func TestDocumentExample(t *testing.T) {
	_, example, _ := strings.Cut(document(t), "\n```json\n")
	example, _, ok := strings.Cut(example, "\n```\n")
	if !ok {
		t.Fatal("the document has no example")
	}
	records, err := Decode([]byte(example))
	if err != nil {
		t.Fatal(err)
	}
	var want bytes.Buffer
	if err := json.Compact(&want, []byte(example)); err != nil {
		t.Fatal(err)
	}
	if got := string(Append(nil, records)); got != want.String() {
		t.Errorf("Append writes the example as\n%s\nwant\n%s", got, want.String())
	}

	cached := v1alpha1.Decimal("0.30")
	table, err := price.NewTable(&v1alpha1.Pricing{Currency: "USD", Version: "2026-09-01", Models: []v1alpha1.ModelPrice{{
		Model: "claude-sonnet-4-5", InputPerMillionTokens: "3.00", OutputPerMillionTokens: "15.00", CachedInputPerMillionTokens: &cached,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	answered := records[0].Attempts[1]
	m, ok := table.Model(answered.Model)
	if !ok {
		t.Fatalf("the example's model %s has no price", answered.Model)
	}
	if c, approximate := m.Cost(answered.Usage, false); c.String() != answered.Cost.String() || approximate != answered.Approximate {
		t.Errorf("the example costs %s, want %s, approximate %t", answered.Cost, c, approximate)
	}
}
