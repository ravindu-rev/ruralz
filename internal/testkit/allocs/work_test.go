// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package allocs

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestChecksOfWork checks that each promise of a Work which reserves what it takes is
// one that breaks its test when it is not kept: in a process of its own for each, as no
// test can take back a failure.
func TestChecksOfWork(t *testing.T) {
	const size = 1 << 20
	takes := func(b *Ledger, before func() error) (any, int64, error) {
		if err := before(); err != nil {
			return nil, 0, err
		}
		if err := b.Reserve(size); err != nil {
			return nil, 0, err
		}
		if err := b.Reserve(1); err != nil {
			b.Release(size)
			return nil, 0, err
		}
		b.Release(1)
		return make([]byte, size), size, nil
	}
	// shortens makes a copy of half of what takes builds, or without room for one says that
	// it has whole bytes.
	shortens := func(b *Ledger, whole int64) (any, int64, error) {
		result, all, err := takes(b, func() error { return nil })
		if err != nil {
			return nil, 0, err
		}
		if err := b.Reserve(size / 2); err != nil {
			return result, whole, nil //nolint:nilerr // without room for the copy the result stays as it is.
		}
		result = make([]byte, size/2)
		b.Release(all)
		return result, size / 2, nil
	}
	var early []byte // What a Work has that did not reserve it.
	for _, tt := range []struct {
		name string
		do   func(b *Ledger) (any, int64, error)
		// first and refusals are what the two checks say, "" where all is well.
		first, refusals string
	}{
		{name: "reserves", do: func(b *Ledger) (any, int64, error) { return takes(b, func() error { return nil }) }},
		{name: "takes", first: "bytes above what was reserved", do: func(b *Ledger) (any, int64, error) {
			defer func() { early = nil }()
			return takes(b, func() error { early = make([]byte, size); return nil })
		}},
		{name: "keeps", first: "bytes stay reserved, want", refusals: "bytes stay reserved, want", do: func(b *Ledger) (any, int64, error) {
			return takes(b, func() error { return b.Reserve(10) })
		}},
		{name: "fails", first: "with all the room there is", do: func(*Ledger) (any, int64, error) {
			return nil, 0, errors.New("no")
		}},
		{name: "does without a copy", do: func(b *Ledger) (any, int64, error) {
			return shortens(b, size)
		}},
		{name: "does without a copy that it says it has", refusals: "want that of the budget", do: func(b *Ledger) (any, int64, error) {
			return shortens(b, size/2)
		}},
		{name: "hides", refusals: "want that of the budget", do: func(b *Ledger) (any, int64, error) {
			result, held, err := takes(b, func() error { return nil })
			if err != nil {
				err = errors.New("something else")
			}
			return result, held, err
		}},
	} {
		w := Work{Name: tt.name, Do: tt.do}
		for check, want := range map[string]string{"first": tt.first, "refusals": tt.refusals} {
			switch os.Getenv("ALLOCS_WORK") {
			case tt.name + " " + check:
				if check == "first" {
					CheckFirst(t, w)
				} else {
					CheckRefusals(t, w)
				}
				_ = early
				return
			case "":
			default:
				continue
			}
			if raceEnabled && check == "first" {
				continue
			}
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), self, "-test.run=^"+t.Name()+"$") //nolint:gosec // G204: the test's own binary.
			cmd.Env = append(os.Environ(), "ALLOCS_WORK="+tt.name+" "+check)
			out, err := cmd.CombinedOutput()
			if (err != nil) != (want != "") || !strings.Contains(string(out), want) {
				t.Errorf("the check %q of a Work that %s: %v, want a failure with %q\n%s", check, tt.name, err, want, out)
			}
		}
	}
}
