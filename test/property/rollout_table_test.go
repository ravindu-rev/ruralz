// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/testkit/corpus"
)

// Documents that define the states of a Rollout, relative to the repository
// root.
const (
	// controlDoc holds the state diagram, with every transition.
	controlDoc = "docs/architecture/04-control-plane-and-gitops.md"
	// packDoc holds the table of the states, which lacks some transitions.
	packDoc = "docs/_meta/foundation-pack.md"
)

// noRollout stands for no Rollout in an arrow: before it is recorded, and
// after a rejected revert was discarded.
const noRollout fleet.RolloutState = ""

// arrow is one transition of the state table.
type arrow struct{ from, to fleet.RolloutState }

// String writes the arrow as the state diagram does.
func (a arrow) String() string {
	name := func(s fleet.RolloutState) string {
		if s == noRollout {
			return "[*]"
		}
		return string(s)
	}
	return name(a.from) + " --> " + name(a.to)
}

// rolloutTable returns the state table of doc, the control plane document:
// the arrows of its Figure 3. The arrows from a state to the end stand for a
// record that is gone, or, where a state has no other, for a terminal state.
// A line it cannot read is an error, so no arrow is ever missed.
func rolloutTable(doc string) (map[arrow]bool, error) {
	_, figure, ok := strings.Cut(doc, "*Figure 3: Rollout states")
	if ok {
		_, figure, ok = strings.Cut(figure, "```mermaid\nstateDiagram-v2\n")
	}
	if !ok {
		return nil, errors.New("no state diagram of the Rollout states")
	}
	figure, _, _ = strings.Cut(figure, "```")
	alias := regexp.MustCompile(`^state "([^"]+)" as (\w+)$`)
	line := regexp.MustCompile(`^(\S+) --> ([^\s:]+)(: .+)?$`)
	names := map[string]string{"[*]": ""}
	table := map[arrow]bool{}
	for text := range strings.Lines(figure) {
		text = strings.TrimSpace(text)
		if m := alias.FindStringSubmatch(text); m != nil {
			names[m[2]] = m[1]
			continue
		}
		m := line.FindStringSubmatch(text)
		if m == nil {
			return nil, fmt.Errorf("the state diagram has the line %q, neither a state nor an arrow", text)
		}
		var a arrow
		for i, state := range []*fleet.RolloutState{&a.from, &a.to} {
			name, known := names[m[1+i]]
			if !known {
				name = m[1+i]
			}
			*state = fleet.RolloutState(name)
		}
		table[a] = true
	}
	if len(table) == 0 {
		return nil, errors.New("the state diagram has no arrow")
	}
	return table, nil
}

// readRolloutTable reads the state table of the repository's document.
func readRolloutTable(tb testing.TB) map[arrow]bool {
	tb.Helper()
	table, err := rolloutTable(readDoc(tb, controlDoc))
	if err != nil {
		tb.Fatalf("%s: %v", controlDoc, err)
	}
	return table
}

// readDoc returns the text of a document of the repository.
func readDoc(tb testing.TB, rel string) string {
	tb.Helper()
	root, err := corpus.RepoRoot(".")
	if err != nil {
		tb.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // G304: a fixed document of the repository.
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

// lasting returns the arrows a Rollout makes, those from a terminal state to
// the end excepted, as such a record is only deleted once it is old.
func lasting(table map[arrow]bool) map[arrow]bool {
	out := maps.Clone(table)
	for a := range table {
		if a.to == noRollout && ends(table, a.from) {
			delete(out, a)
		}
	}
	return out
}

// ends reports whether a state is terminal: its one arrow leads to the end.
func ends(table map[arrow]bool, s fleet.RolloutState) bool {
	for a := range table {
		if a.from == s && a.to != noRollout {
			return false
		}
	}
	return table[arrow{s, noRollout}]
}

// packStates returns the states of the pack's table of Rollout states with
// the states their Next cell names, and which of them it calls terminal.
func packStates(doc string) (next map[fleet.RolloutState][]fleet.RolloutState, terminal map[fleet.RolloutState]bool, err error) {
	_, section, ok := strings.Cut(doc, "### 8.3 Rollout states\n")
	if !ok {
		return nil, nil, errors.New("no section on Rollout states")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	code := regexp.MustCompile("`([^`]+)`")
	cells := map[fleet.RolloutState]string{}
	for text := range strings.Lines(section) {
		if row := tableCells(text); strings.HasPrefix(text, "| `") && len(row) == 3 {
			cells[fleet.RolloutState(strings.Trim(row[0], "`"))] = row[2]
		}
	}
	if len(cells) == 0 {
		return nil, nil, errors.New("the section on Rollout states has no table")
	}
	next, terminal = map[fleet.RolloutState][]fleet.RolloutState{}, map[fleet.RolloutState]bool{}
	for state, cell := range cells {
		terminal[state] = cell == "Terminal"
		next[state] = nil
		for _, m := range code.FindAllStringSubmatch(cell, -1) {
			if to := fleet.RolloutState(m[1]); cells[to] != "" {
				next[state] = append(next[state], to)
			}
		}
	}
	return next, terminal, nil
}

// TestRolloutTable ties the two documents of the Rollout states together:
// the state diagram has the states and every transition of the pack's
// table, and beside them only what the pack says in words, that resume
// continues where the Rollout was paused, and what it lacks, the
// transitions to failed (OQ-control-plane-and-gitops-15) and those of a
// record that is made or discarded.
func TestRolloutTable(t *testing.T) {
	table := readRolloutTable(t)
	next, terminal, err := packStates(readDoc(t, packDoc))
	if err != nil {
		t.Fatalf("%s: %v", packDoc, err)
	}
	states := map[fleet.RolloutState]bool{}
	for a := range table {
		states[a.from], states[a.to] = true, true
	}
	delete(states, noRollout)
	for s := range states {
		if _, ok := next[s]; !ok {
			t.Errorf("the pack's table lacks the state %s of the state diagram", s)
		}
	}
	rest := lasting(table)
	for s, to := range next {
		if !states[s] {
			t.Errorf("the state diagram lacks the state %s of the pack's table", s)
		}
		if terminal[s] != ends(table, s) || terminal[s] != s.Terminal() {
			t.Errorf("%s is terminal: %v in the pack's table, %v in the state diagram, %v in the records", s, terminal[s], ends(table, s), s.Terminal())
		}
		for _, n := range to {
			if a := (arrow{s, n}); !table[a] {
				t.Errorf("the state diagram lacks %s of the pack's table", a)
			} else {
				delete(rest, a)
			}
		}
	}
	want := map[arrow]bool{
		{noRollout, fleet.RolloutPending}: true, {fleet.RolloutPending, noRollout}: true,
		{fleet.RolloutPaused, fleet.RolloutCanary}: true, {fleet.RolloutPaused, fleet.RolloutProgressing}: true,
		{fleet.RolloutCanary, fleet.RolloutFailed}: true, {fleet.RolloutProgressing, fleet.RolloutFailed}: true,
		{fleet.RolloutPaused, fleet.RolloutFailed}: true,
	}
	if !maps.Equal(rest, want) {
		t.Errorf("beside the pack's table the state diagram has %v, want %v", sortedArrows(rest), sortedArrows(want))
	}
}

// TestRolloutTableReader: the reader of the state diagram refuses what it
// would misread.
func TestRolloutTableReader(t *testing.T) {
	const head = "*Figure 3: Rollout states; x.*\n\n```mermaid\nstateDiagram-v2\n"
	for _, tc := range []struct {
		name, doc string
		want      []arrow
	}{
		{"an alias stands for its state", head + "    state \"rolled-back\" as Back\n    [*] --> a: why, or that\n    a --> Back\n```\nx --> y\n", []arrow{{"", "a"}, {"a", "rolled-back"}}},
		{"another diagram is not the figure", "```mermaid\nstateDiagram-v2\n    a --> b\n```\n", nil},
		{"a line that is no arrow", head + "    a --> b\n    note right of a\n```\n", nil},
		{"no arrow", head + "    state \"a b\" as c\n```\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := rolloutTable(tc.doc)
			if (err != nil) != (tc.want == nil) || len(got) != len(tc.want) {
				t.Fatalf("rolloutTable() = %v, %v, want %v", got, err, tc.want)
			}
			for _, a := range tc.want {
				if !got[a] {
					t.Errorf("rolloutTable() lacks %s", a)
				}
			}
		})
	}
}

// sortedArrows returns arrows in the order of their text.
func sortedArrows(m map[arrow]bool) []arrow {
	return slices.SortedFunc(maps.Keys(m), func(a, b arrow) int { return strings.Compare(a.String(), b.String()) })
}
