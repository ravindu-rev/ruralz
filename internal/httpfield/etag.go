// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import (
	"net/http"
	"slices"
	"strings"
)

// WeakenETag puts W/ before every strong entity-tag of h's ETag, for a response whose
// content the Node rewrites: it no longer has the bytes that a strong one stands for
// (RFC 9110 section 8.8.1). Weak tags and lines that are no entity-tag stay. The lines of h
// are copied before one changes.
func WeakenETag(h http.Header) {
	lines := h["Etag"]
	var out []string
	for i, l := range lines {
		if !strings.HasPrefix(l, `"`) {
			continue
		}
		if out == nil {
			out = slices.Clone(lines)
		}
		out[i] = "W/" + l
	}
	if out != nil {
		h["Etag"] = out
	}
}
