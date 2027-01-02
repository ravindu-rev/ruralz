// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

// strs returns the entries of raw as strings.
func strs(raw []RawField) []Field {
	out := make([]Field, 0, len(raw))
	for _, f := range raw {
		out = append(out, Field{Name: string(f.Name), Value: string(f.Value)})
	}
	return out
}

// TestAppendFields pins the encoding by its bytes: the number of entries, the
// lengths of each, then each name and value with a NUL byte behind it.
func TestAppendFields(t *testing.T) {
	fields := []Field{{Name: "a", Value: "xyz"}, {Name: "bc", Value: ""}}
	want := []byte{
		2, 0, 0, 0,
		1, 0, 0, 0, 3, 0, 0, 0,
		2, 0, 0, 0, 0, 0, 0, 0,
		'a', 0, 'x', 'y', 'z', 0,
		'b', 'c', 0, 0,
	}
	got := AppendFields([]byte("before"), fields)
	if !bytes.Equal(got, append([]byte("before"), want...)) {
		t.Errorf("AppendFields() = %v, want %v behind what was there", got, want)
	}
	if n := SizeOf(fields); n != len(want) {
		t.Errorf("SizeOf() = %d, want %d", n, len(want))
	}
}

// TestAppendFieldsEmpty pins that a map without entries is the number 0: the
// SDKs for Rust and Go read the number before anything else.
func TestAppendFieldsEmpty(t *testing.T) {
	if got := AppendFields(nil, nil); !bytes.Equal(got, []byte{0, 0, 0, 0}) {
		t.Errorf("AppendFields(nil, nil) = %v, want the number 0", got)
	}
	if n := SizeOf(nil); n != 4 {
		t.Errorf("SizeOf(nil) = %d, want 4", n)
	}
}

// TestReadFields reads back what a filter encodes, with names and values that hold
// any byte.
func TestReadFields(t *testing.T) {
	for _, fields := range [][]Field{
		{},
		{{Name: "x-one", Value: "1"}},
		{{Name: "x-nul", Value: "a\x00b"}, {Name: "", Value: ""}, {Name: "x-two", Value: "2"}},
	} {
		got, err := ReadFields(AppendFields(nil, fields), len(fields))
		if err != nil || !slices.Equal(strs(got), fields) {
			t.Errorf("ReadFields() of %q = %q, %v", fields, strs(got), err)
		}
	}
}

// TestReadFieldsOfNothing takes the two ways in which SDKs write a map without
// entries beside the number 0.
func TestReadFieldsOfNothing(t *testing.T) {
	for _, b := range [][]byte{nil, {}, {0}} {
		if got, err := ReadFields(b, 10); err != nil || len(got) != 0 {
			t.Errorf("ReadFields(%v) = %v, %v, want no entries", b, got, err)
		}
	}
}

// TestReadFieldsMalformed refuses bytes that end before what their numbers say,
// and more entries than the limit, without reading past the end.
func TestReadFieldsMalformed(t *testing.T) {
	whole := AppendFields(nil, []Field{{Name: "name", Value: "value"}, {Name: "n", Value: "v"}})
	for n := 1; n < len(whole); n++ {
		if _, err := ReadFields(whole[:n], 10); !errors.Is(err, ErrFields) {
			t.Errorf("ReadFields() of the first %d of %d bytes = %v, want ErrFields", n, len(whole), err)
		}
	}
	if _, err := ReadFields(whole, 1); !errors.Is(err, ErrFields) {
		t.Errorf("ReadFields() of two entries with a limit of one = %v, want ErrFields", err)
	}
	for name, b := range map[string][]byte{
		"a number of entries far past the bytes": {0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0},
		"a name of 4 GiB":                        {1, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0, 'a', 0},
		"a value of 4 GiB":                       {1, 0, 0, 0, 1, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 'a', 0},
	} {
		if _, err := ReadFields(b, 1<<30); !errors.Is(err, ErrFields) {
			t.Errorf("ReadFields() of %s = %v, want ErrFields", name, err)
		}
	}
}

// FuzzReadFields reads whatever a filter may hand over: it never panics, and what
// it takes is within the limit and within the bytes.
func FuzzReadFields(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0})
	f.Add(AppendFields(nil, []Field{{Name: "a", Value: "b"}, {Name: "c", Value: ""}}))
	f.Add([]byte{2, 0, 0, 0, 255, 255, 255, 255, 1, 0, 0, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		const most = 8
		fields, err := ReadFields(b, most)
		if err != nil {
			if len(fields) != 0 {
				t.Errorf("ReadFields(%v) returns %d entries beside an error", b, len(fields))
			}
			return
		}
		if len(fields) > most {
			t.Errorf("ReadFields(%v) returns %d entries, over the limit of %d", b, len(fields), most)
		}
		if n := SizeOf(strs(fields)); len(fields) > 0 && n > len(b) {
			t.Errorf("ReadFields(%v) returns entries of %d bytes", b, n)
		}
	})
}
