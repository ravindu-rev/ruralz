// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transform

import (
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
)

// Tests for the response body rules other Policies share with the
// transforms (rewrite.go), as auth.jwt-sign uses them.

// TestResponseContent: a response cannot have content to a HEAD request or with
// status 1xx, 204 or 304; one with status 206 holds part of a body, and no other,
// whatever its Content-Range says.
func TestResponseContent(t *testing.T) {
	for _, c := range []struct {
		name             string
		status           int
		method           string
		header           http.Header
		content, partial bool
	}{
		{"200", http.StatusOK, http.MethodGet, nil, true, false},
		{"500", http.StatusInternalServerError, http.MethodPost, nil, true, false},
		{"204", http.StatusNoContent, http.MethodGet, nil, false, false},
		{"304", http.StatusNotModified, http.MethodGet, nil, false, false},
		{"100", http.StatusContinue, http.MethodGet, nil, false, false},
		{"206", http.StatusPartialContent, http.MethodGet, nil, true, true},
		{"Content-Range", http.StatusOK, http.MethodGet, http.Header{"Content-Range": {"items 0-1/2"}}, true, false},
		{"HEAD", http.StatusOK, http.MethodHead, nil, false, false},
	} {
		m := &filtertest.Message{Hdr: c.header, Code: c.status}
		x := &filtertest.Exchange{MethodV: c.method, Msg: m}
		if content, partial := HasContent(x, m), Partial(m); content != c.content || partial != c.partial {
			t.Errorf("%s: HasContent = %v, Partial = %v; want %v and %v", c.name, content, partial, c.content, c.partial)
		}
	}
}

// TestJSONContent: a Content-Type that is one media type naming JSON, and no
// content coding.
func TestJSONContent(t *testing.T) {
	for _, c := range []struct {
		lines  []string
		coding string
		want   bool
	}{
		{[]string{"application/json"}, "", true},
		{[]string{"application/problem+json; charset=utf-8"}, "identity", true},
		{[]string{"application/json"}, "gzip", false},
		{[]string{"text/plain"}, "", false},
		{[]string{"application/json", "application/json"}, "", false},
		{[]string{"application/json; x=1, text/plain"}, "", false},
		{nil, "", false},
	} {
		h := http.Header{"Content-Encoding": {c.coding}}
		if c.lines != nil {
			h["Content-Type"] = c.lines
		}
		if got := JSONContent(h); got != c.want {
			t.Errorf("JSONContent(%q in %q) = %v, want %v", c.lines, c.coding, got, c.want)
		}
	}
}

// TestMarkRewritten: strong ETags turn weak, weak ones stay, Accept-Ranges
// goes, lines under differently cased keys fold into the canonical key
// first, and a created body takes Content-Type application/json in place
// of any other line.
func TestMarkRewritten(t *testing.T) {
	h := http.Header{
		"Etag": {`"a"`}, "etag": {`W/"b"`, `"c"`}, "Accept-Ranges": {"bytes"}, "accept-ranges": {"none"},
		"content-type": {"text/plain"}, "X-Other": {"kept"},
	}
	MarkRewritten(h, false)
	if got := h["Etag"]; !slices.Equal(got, []string{`W/"a"`, `W/"b"`, `W/"c"`}) {
		t.Errorf("ETag = %q", got)
	}
	for _, k := range []string{"etag", "Accept-Ranges", "accept-ranges", "content-type"} {
		if _, ok := h[k]; ok {
			t.Errorf("key %q kept", k)
		}
	}
	if got := h["Content-Type"]; !slices.Equal(got, []string{"text/plain"}) || h.Get("X-Other") != "kept" {
		t.Errorf("Content-Type = %q, X-Other = %q; want them kept", got, h.Get("X-Other"))
	}
	created := http.Header{"content-type": {"text/plain"}}
	MarkRewritten(created, true)
	if got := created["Content-Type"]; !slices.Equal(got, []string{DefaultContentType}) || len(created) != 1 {
		t.Errorf("created body header = %v, want Content-Type application/json alone", created)
	}
}
