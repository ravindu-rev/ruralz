// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package genai

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeSpan is an emit.Span that keeps what is set on it.
type fakeSpan struct {
	id    [8]byte
	attrs map[string]any
}

// newSpan returns the span of a sampled request.
func newSpan() *fakeSpan { return &fakeSpan{id: [8]byte{1}, attrs: map[string]any{}} }

func (s *fakeSpan) SetAttr(key string, v slog.Value) { s.attrs[key] = v.Any() }
func (*fakeSpan) Event(string, string)               {}
func (s *fakeSpan) SpanID() [8]byte                  { return s.id }
func (*fakeSpan) End(int, string, string)            {}

// conventions reads a file of the pinned commit of the gen_ai conventions.
func conventions(tb testing.TB, name string) []byte {
	tb.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "semconv-genai", name)) //nolint:gosec // a file of this package's testdata
	if err != nil {
		tb.Fatalf("read the conventions: %v (run scripts/update-test-suites.sh gen-ai)", err)
	}
	return b
}

// attribute is one of the conventions: its type and, for an enum, its values.
type attribute struct {
	typ    string
	values []string
}

// attributes returns the attributes of the pinned commit by their names.
func attributes(tb testing.TB) map[string]attribute {
	tb.Helper()
	out := map[string]attribute{}
	for line := range strings.Lines(string(conventions(tb, "attributes.txt"))) {
		f := strings.Fields(line)
		if len(f) < 2 {
			tb.Fatalf("attributes.txt: line %q has no type", line)
		}
		out[f[0]] = attribute{typ: f[1], values: f[2:]}
	}
	return out
}
