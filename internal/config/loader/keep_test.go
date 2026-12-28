// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
)

// finding returns a test diagnostic in file f at line n.
func findingAt(f string, n int, sev diag.Severity) diag.Diagnostic {
	return diag.Diagnostic{Code: CodeUnserved, Severity: sev, Location: diag.Location{File: f, Line: n, Column: 1}, Message: "m" + strconv.Itoa(n)}
}

// TestKeeperOrderIndependent covers the keeper's contract: whatever the
// order and batches the diagnostics come in, it keeps the first of them
// in sort order, and past the cap it ends like a diag.Collector of the
// cap: the first cap and one RZ-CFG-001.
func TestKeeperOrderIndependent(t *testing.T) {
	var all diag.List
	for i := range 50 {
		all = append(all, findingAt("f"+strconv.Itoa(i%7)+".yaml", i, diag.SeverityError))
	}
	want := func(maxDiagnostics int) diag.List {
		c := diag.NewCollector(maxDiagnostics)
		sorted := slices.Clone(all)
		sorted.Sort()
		c.AddAll(sorted)
		return c.List()
	}
	rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a seeded order makes the property reproducible.
	for _, maxDiagnostics := range []int{3, 10, 49, 50, 80} {
		w := texts(want(maxDiagnostics))
		for round := range 20 {
			shuffled := slices.Clone(all)
			rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
			k := newKeeper(maxDiagnostics)
			for i := 0; i < len(shuffled); {
				n := min(1+rng.IntN(7), len(shuffled)-i)
				k.add(stepParse, i, shuffled[i:i+n])
				i += n
			}
			if len(k.list) > 2*k.max+7 {
				t.Errorf("cap %d: the keeper held %d", maxDiagnostics, len(k.list))
			}
			if got := texts(k.result()); !slices.Equal(got, w) {
				t.Fatalf("cap %d round %d:\n%q\nwant\n%q", maxDiagnostics, round, got, w)
			}
			if k.full() != (len(all) > maxDiagnostics) {
				t.Errorf("cap %d: full = %v", maxDiagnostics, k.full())
			}
		}
	}
}

// TestKeeperWarnings: no number of warnings stops a load or fails it: those
// past the cap are left out, which one RZ-CFG-001 warning says, and an error
// that comes after them is kept.
func TestKeeperWarnings(t *testing.T) {
	k := newKeeper(2)
	for i := range 40 {
		k.add(stepParse, i, diag.List{findingAt("a", 40-i, diag.SeverityWarning)})
	}
	if got := k.result(); k.full() || got.HasErrors() || len(got) != 3 || got[0].Code != CodeLimit || got[1].Line != 1 || got[2].Line != 2 {
		t.Errorf("40 warnings: full %v, %q; want the first two and RZ-CFG-001", k.full(), texts(got))
	}
	k.add(stepParse, 40, diag.List{findingAt("z", 1, diag.SeverityError)})
	if got := k.result(); k.full() || len(got) != 3 || got[1].Line != 1 || got[2].File != "z" {
		t.Errorf("an error after them: full %v, %q; want it kept", k.full(), texts(got))
	}
	k.add(stepParse, 41, diag.List{findingAt("z", 2, diag.SeverityError), findingAt("z", 3, diag.SeverityError)})
	if got := k.result(); !k.full() || got.FirstErrorCode() != CodeLimit {
		t.Errorf("more errors than the cap: full %v, %q", k.full(), texts(got))
	}
}

// TestKeeperMergeAndClone covers merge and clone: a merged keeper keeps
// the sort keys and the errors of both, and a clone is independent.
func TestKeeperMergeAndClone(t *testing.T) {
	a, b := newKeeper(3), newKeeper(3)
	a.add(stepParse, 0, diag.List{findingAt("b", 1, diag.SeverityWarning)})
	b.add(stepParse, 0, diag.List{findingAt("a", 1, diag.SeverityError), findingAt("c", 1, diag.SeverityError)})
	c := a.clone()
	c.merge(b)
	if got := texts(c.result()); len(got) != 3 || c.errs != 2 {
		t.Errorf("merged: %q, errs %d", got, c.errs)
	}
	if len(a.list) != 1 || a.errs != 0 {
		t.Error("merging into a clone changed the original")
	}
	c.merge(b)
	if !c.full() || len(c.result()) != 4 {
		t.Errorf("past the cap: %q", texts(c.result()))
	}
}
