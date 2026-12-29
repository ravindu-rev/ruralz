// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"bytes"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestItemCost: a text of a stream that the Node holds takes no more than what is
// counted for it, in a list that has just doubled and in a map that has.
func TestItemCost(t *testing.T) {
	list := 2 * reflect.TypeFor[item]().Size()
	// A map keeps eight entries and as many bytes together, and is at least seven
	// sixteenths full.
	entry := (reflect.TypeFor[dialect.Run]().Size() + reflect.TypeFor[int]().Size() + 1) * 16 / 7
	if list+entry > itemCost {
		t.Errorf("a text takes %d bytes in the list and %d in the map, and %d are counted", list, entry, itemCost)
	}
}

// inPieces returns a request of the Gemini API whose history has a string of the
// arguments of a call in n pieces, each with the text.
func inPieces(tb testing.TB, n int, text string) *dialect.Request {
	tb.Helper()
	body := `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","partialArgs":[` +
		strings.Repeat(`{"jsonPath":"$.a","stringValue":"`+text+`"},`, n-1) + `{"jsonPath":"$.a","stringValue":"` + text + `"}]}}]}]}`
	r, err := dialect.Decode(v1alpha1.AIDialectGemini, dialect.Input{
		Method: http.MethodPost, Path: "/v1beta/models/m:generateContent", Body: []byte(body),
	}, dialect.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	return r
}

// textOf returns what the string of inPieces reads as in body.
func textOf(tb testing.TB, body []byte) string {
	tb.Helper()
	r, err := dialect.Decode(v1alpha1.AIDialectGemini, dialect.Input{
		Method: http.MethodPost, Path: "/v1beta/models/m:generateContent", Body: body,
	}, dialect.Options{})
	if err != nil {
		tb.Fatal(err)
	}
	for i := range r.Texts {
		if next, first := r.Next(i); next >= 0 && first {
			return string(joined(nil, &r.Content, i))
		}
	}
	tb.Fatalf("no string in pieces in %s", body)
	return ""
}

// TestChangeOfAStringInPieces: a change of a string that a body has in many pieces
// goes into those of them that have what changes, and takes no more memory than it
// may (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func TestChangeOfAStringInPieces(t *testing.T) {
	for _, c := range []struct {
		name, text string
		n          int
		change     func(text []byte) []byte
	}{
		{"a word over the end of a piece", `ab \u00e9 `, 2000, func(b []byte) []byte {
			const word = "é ab"
			at := len(b)/2 + bytes.Index(b[len(b)/2:], []byte(word))
			return slices.Concat(b[:at], []byte("[X]"), b[at+len(word):])
		}},
		{"all of it", `ab \u00e9 `, 2000, func([]byte) []byte { return nil }},
		{"all of it for something longer", `ab \u00e9 `, 2000, func(b []byte) []byte { return bytes.Repeat([]byte("█"), len(b)/2) }},
		{"every word", strings.Repeat("a b ", 1000), 20, func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("b"), []byte("c")) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := inPieces(t, c.n, c.text)
			first := 0
			for i := range r.Texts {
				if next, _ := r.Next(i); next >= 0 {
					first = i
					break
				}
			}
			raw := length(&r.Content, first)
			before := joined(nil, &r.Content, first)
			if want := strings.Repeat(strings.ReplaceAll(c.text, `\u00e9`, "é"), c.n); string(before) != want {
				t.Fatalf("the string reads as %d bytes, want %d", len(before), len(want))
			}
			after := c.change(bytes.Clone(before))
			within := func(most int64) ([]byte, error) {
				rs, left, err := placed(&r.Content, []change{{at: first, with: after}}, c.n, raw, most, func(int64) error { return nil })
				if err != nil {
					return nil, err
				}
				return r.Rewrite(rs, left)
			}
			// The least that is enough beside the list of the changes and the buffer.
			low, high := int64(0), changeBound(len(r.Body))
			for low+1 < high {
				if mid := (low + high) / 2; mid > 0 {
					if _, err := within(mid); err == nil {
						high = mid
					} else if low = mid; !errors.Is(err, jsonval.ErrTooLarge) {
						t.Fatal(err)
					}
				}
			}
			var out []byte
			var err error
			took := int64(allocs.Bytes(func() { out, err = within(high) })) //nolint:gosec // a test allocates less than MaxInt64 bytes
			if err != nil {
				t.Fatalf("within the bound of a body of %d bytes: %v", len(r.Body), err)
			}
			if beside := rewriting(c.n) + bufferSize(raw); took > beside+high+high/5+16<<10 {
				t.Errorf("the change takes %d bytes where %d are enough beside %d", took, high, beside)
			}
			if got := textOf(t, out); got != string(after) {
				t.Errorf("the string reads as %d bytes after the change, want %d", len(got), len(after))
			}
		})
	}
}
