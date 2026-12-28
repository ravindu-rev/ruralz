// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// TestObjectChecker checks that only the strict JSON of an object passes.
func TestObjectChecker(t *testing.T) {
	var c ObjectChecker
	for _, tt := range []struct {
		name, text string
		want       error
	}{
		{"an empty object", ` { } `, nil},
		{"nested objects with the same names", `{"a":{"a":[{"a":1},{"a":2}]},"b":{"a":3}}`, nil},
		{"an array", `[{"a":1}]`, ErrSyntax},
		{"a string", `"a"`, ErrSyntax},
		{"nothing", ``, ErrSyntax},
		{"two objects", `{}{}`, ErrSyntax},
		{"a duplicate name", `{"a":1,"b":{},"a":2}`, ErrDuplicateName},
		{"a duplicate name in another spelling", `{"a":1,"~u0061":2}`, ErrDuplicateName},
		{"a duplicate name with a quote and a backslash", `{"a\"\\":1,"a~u0022~u005c":2}`, ErrDuplicateName},
		{"a duplicate name deep inside", `{"a":[[{"b":1,"c":{"x":1},"b":2}]]}`, ErrDuplicateName},
		{"a duplicate name among many", members(300, `,"k250":0`), ErrDuplicateName},
		{"64 levels", strings.Repeat(`{"a":`, 63) + `{}` + strings.Repeat(`}`, 63), nil},
		{"65 levels", strings.Repeat(`{"a":`, 64) + `{}` + strings.Repeat(`}`, 64), ErrDepth},
		{"an unpaired surrogate", `{"a":"~ud800"}`, ErrSurrogate},
		{"no UTF-8", "{\"a\":\"\xff\"}", ErrInvalidUTF8},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text := []byte(jsonEsc(tt.text))
			if err := c.Check(text); !errors.Is(err, tt.want) || tt.want == nil && err != nil {
				t.Errorf("Check = %v, want %v", err, tt.want)
			}
		})
	}
	var e *Error
	text := jsonEsc(`{"b":0,"a":1,"b":2,"~u0061":3}`)
	if err := c.Check([]byte(text)); !errors.As(err, &e) || e.Offset != strings.Index(text, `"b":2`) || e.Other != strings.Index(text, `"b":0`) {
		t.Errorf("Check = %v, want the first duplicate", err)
	}
}

// TestMemberNames checks the bound on the member names of a text that a string
// holds: none is missed however the text is written, and what is no name counts
// only where it looks like one.
func TestMemberNames(t *testing.T) {
	for _, tt := range []struct {
		raw  string
		want int
	}{
		{``, 1},
		{`{\"a\":1}`, 2},
		{`{\"a\" \n\t:1,\"b\"\r:{\"c\":[]}}`, 4},
		{`{~u0022a~u0022~u003a1,\"b\"~u0020:2}`, 3},
		{`{\"a`, 1},
		{`{\"a\"`, 1},
		{`{\"at\":\"12:30:00\"}`, 2},
		{`::::`, 1},
		{`{\"a\\\":\":1}`, 3},
	} {
		if got := MemberNames([]byte(jsonEsc(tt.raw))); got != tt.want {
			t.Errorf("MemberNames(%s) = %d, want %d", tt.raw, got, tt.want)
		}
	}
}

// TestObjectCheckerTakesWhatItSays checks that a checker that was told what
// MemberNames says takes nothing more for a text of any size.
func TestObjectCheckerTakesWhatItSays(t *testing.T) {
	text := []byte(`{"a":` + members(100000, "") + `,"b":[` + members(50, "") + `],"c":"::"}`)
	quoted, err := AppendStringBytes(nil, text)
	if err != nil {
		t.Fatal(err)
	}
	names := MemberNames(quoted[1 : len(quoted)-1])
	var c ObjectChecker
	if took := allocated(func() { c.Grow(names) }); took > int64(names)*NameBytes+16<<10 {
		t.Errorf("Grow(%d) takes %d bytes", names, took)
	}
	if err := c.Check([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if got := testing.AllocsPerRun(3, func() {
		if err := c.Check(text); err != nil {
			t.Error(err)
		}
	}); got != 0 {
		t.Errorf("Check takes %v allocations", got)
	}
	if took := allocated(func() { _ = c.Check(text[:bytes.LastIndexByte(text, ':')]) }); took > 1<<10 {
		t.Errorf("Check of a text that breaks off takes %d bytes", took)
	}
}
