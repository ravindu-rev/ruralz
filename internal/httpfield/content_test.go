// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"net/http"
	"reflect"
	"testing"
)

// TestDropContent: replaced content leaves no field behind that describes the bytes
// of the old one, and every other field as it was, that of the media type included.
func TestDropContent(t *testing.T) {
	h := http.Header{
		"Content-Length":   {"12"},
		"Content-Encoding": {"gzip"},
		"Content-Digest":   {"sha-256=:AA==:"},
		"Repr-Digest":      {"sha-256=:AA==:"},
		"Digest":           {"sha-256=AA=="},
		"Content-Md5":      {"AA=="},
		"Content-Type":     {"application/json"},
		"Content-Language": {"en"},
		"X-Digest":         {"AA=="},
	}
	want := http.Header{"Content-Type": {"application/json"}, "Content-Language": {"en"}, "X-Digest": {"AA=="}}
	if DropContent(h); !reflect.DeepEqual(h, want) {
		t.Errorf("DropContent left %q, want %q", h, want)
	}
	DropContent(nil)
}
