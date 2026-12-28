// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"errors"
	"strings"
	"testing"
)

// TestDuplicateInALargeObject checks that a name which repeats another one is
// found wherever the two stand in an object of so many members that the room
// for their names grows, and that the first of several is reported.
func TestDuplicateInALargeObject(t *testing.T) {
	const count = 3 * maxScratchNames
	large := string(manyMembers(count))
	open := strings.TrimSuffix(large, "}")
	at := func(text, name string, nth int) int {
		offset := -1
		for range nth {
			offset += 1 + strings.Index(text[offset+1:], name)
		}
		return offset
	}
	for _, c := range []struct {
		name, text string
		// duplicate, first and then are the names that the error reports: their
		// text, and which of its places in the document they stand at.
		duplicate   string
		first, then int
	}{
		{"none", large, "", 0, 0},
		{"the first name again at the end", open + `,"k0":0}`, `"k0"`, 1, 2},
		{"the last name again at the end", open + `,"k24575":0}`, `"k24575"`, 1, 2},
		{"the last name in another spelling", open + `,"k2457\u0035":0}`, `"k2457`, 7, 8},
		{"one of several", open + `,"k9":0,"k5":0,"k9":1,"k0":0}`, `"k9"`, 1, 2},
		{"in the second of two objects", "[" + large + "," + open + `,"k8":0}]`, `"k8"`, 2, 3},
		{"around an object with the same names", open + `,"x":` + large + `,"k8":0}`, `"k8"`, 1, 3},
		{"the same names in objects inside of one another", open + `,"x":` + open + `,"x":` + large + "}}", "", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := Validate([]byte(c.text), ScanOptions{})
			if c.duplicate == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			first, second := at(c.text, c.duplicate, c.first), at(c.text, c.duplicate, c.then)
			var e *Error
			if !errors.As(err, &e) || !errors.Is(err, ErrDuplicateName) || e.Other != first || e.Offset != second {
				t.Fatalf("Validate = %v, want that the name at %d repeats the one at %d", err, second, first)
			}
		})
	}
}

// TestFailureInALargeObject checks that the search for the names to come does
// not hide where a text breaks: its failure is the one a Scanner finds that
// takes duplicate names.
func TestFailureInALargeObject(t *testing.T) {
	open := strings.TrimSuffix(string(manyMembers(3*maxScratchNames)), "}")
	for name, text := range map[string]string{
		"it ends inside of the object": open,
		"it ends behind a comma":       open + ",",
		"it ends inside of a name":     open + `,"k`,
		"a value is missing":           open + `,"x":}`,
		"a bracket does not match":     open + "]",
		"a name breaks off early":      open[:len(open)/2] + `,"\x":0` + open[len(open)/2:],
		"it is nested too deep":        open + `,"x":` + strings.Repeat("[", DefaultMaxDepth) + strings.Repeat("]", DefaultMaxDepth) + "}",
		"a duplicate stands before it": open + `,"k0":0,`,
		"more follows":                 open + "}}",
	} {
		t.Run(name, func(t *testing.T) {
			want := Validate([]byte(text), ScanOptions{AllowDuplicateNames: true})
			if want == nil {
				t.Fatal("the text is no broken one")
			}
			if err := Validate([]byte(text), ScanOptions{}); err == nil || err.Error() != want.Error() {
				t.Errorf("Validate = %v, want %v", err, want)
			}
		})
	}
}

// TestFirstNamesFailAtOnce checks that a duplicate among the first names of an
// object is reported at that name, before a failure behind it.
func TestFirstNamesFailAtOnce(t *testing.T) {
	open := strings.TrimSuffix(string(manyMembers(linearNames-1)), "}")
	if err := Validate([]byte(open+`,"k3":0,"k4":!}`), ScanOptions{}); !errors.Is(err, ErrDuplicateName) {
		t.Errorf("Validate = %v, want a duplicate name", err)
	}
}

// TestRepeated checks that names of one hash are told apart by what they read,
// however many there are, and that the first repetition in the order of the
// text is the one found.
func TestRepeated(t *testing.T) {
	for _, c := range []struct {
		name string
		// text holds one name per byte, and hashes the hash of each.
		text, hashes  string
		first, second int
		found         bool
	}{
		{"no name", "", "", 0, 0, false},
		{"one name", "a", "1", 0, 0, false},
		{"two names of one hash", "ab", "11", 0, 0, false},
		{"many names of one hash", "abcdefgh", "11111111", 0, 0, false},
		{"a repetition", "abcb", "1232", 1, 3, true},
		{"a repetition among names of one hash", "abcdb", "11111", 1, 4, true},
		{"the first of two repetitions", "abcba", "13231", 1, 3, true},
		{"the first of two of one hash", "abcba", "11111", 1, 3, true},
		{"a name three times", "abaa", "1211", 0, 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			split := splitFor(len(c.text))
			keys := make([]nameKey, len(c.text))
			for i := range keys {
				keys[i] = split.key(uint64(c.hashes[i]), i)
				if split.at(keys[i]) != i {
					t.Fatalf("the place of name %d reads as %d", i, split.at(keys[i]))
				}
			}
			first, second, found := repeated(keys, split, func(a, b int) bool { return c.text[a] == c.text[b] })
			if first != c.first || second != c.second || found != c.found {
				t.Errorf("repeated = %d, %d, %v, want %d, %d, %v", first, second, found, c.first, c.second, c.found)
			}
		})
	}
}
