// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"net/http"
	"testing"
)

// TestIs: the media type decides, in any case and with parameters, and one that
// stands beside another is enough, on one line or on two.
func TestIs(t *testing.T) {
	for _, tt := range []struct {
		lines []string
		want  bool
	}{
		{[]string{"text/event-stream"}, true},
		{[]string{"Text/Event-Stream ; charset=utf-8"}, true},
		{[]string{" text/event-stream"}, true},
		{[]string{"text/event-stream; charset"}, true},
		{[]string{"text/event-stream, text/event-stream"}, true},
		{[]string{"text/event-stream", "text/event-stream"}, true},
		{[]string{"text/plain, text/event-stream"}, true},
		{[]string{"text/plain", "text/event-stream"}, true},
		{[]string{"text/event-streams"}, false},
		{[]string{"text/plain; x=text/event-stream"}, false},
		{[]string{`text/plain; x="a, text/event-stream"`}, false},
		{[]string{"text/plain, text/html"}, false},
		{[]string{""}, false},
		{nil, false},
	} {
		if got := Is(http.Header{"Content-Type": tt.lines}); got != tt.want {
			t.Errorf("Is(%q) = %t, want %t", tt.lines, got, tt.want)
		}
	}
	if Is(http.Header{}) || Is(nil) {
		t.Error("a response without a Content-Type is an event stream")
	}
}

// TestCoded: identity is no coding, and one coding in a list of several field
// lines is enough.
func TestCoded(t *testing.T) {
	for _, tt := range []struct {
		lines []string
		want  bool
	}{
		{nil, false},
		{[]string{""}, false},
		{[]string{"identity"}, false},
		{[]string{" Identity , "}, false},
		{[]string{"gzip"}, true},
		{[]string{"identity, br"}, true},
		{[]string{"identity", "zstd"}, true},
	} {
		if got := Coded(http.Header{"Content-Encoding": tt.lines}); got != tt.want {
			t.Errorf("Coded(%q) = %t, want %t", tt.lines, got, tt.want)
		}
	}
}
