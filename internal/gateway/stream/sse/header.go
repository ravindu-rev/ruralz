// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"net/http"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// MediaType is the media type of an event stream.
const MediaType = "text/event-stream"

// Is reports whether h is the header section of a response that its client may
// read as an event stream: its Content-Type names the media type
// (httpfield.NamesMediaType). One that names another beside it counts, so no
// field of an Upstream, or of a proxy in front of it, takes the events past the
// Policies that read them while the client still gets them.
func Is(h http.Header) bool {
	return httpfield.NamesMediaType(h["Content-Type"], isMediaType)
}

// isMediaType reports whether essence, a type/subtype, is MediaType.
func isMediaType(essence string) bool { return strings.EqualFold(essence, MediaType) }

// Coded reports whether h names a content coding. A Node decodes none, so
// nothing can tell the events of a coded stream apart, and nothing can be
// added to them.
func Coded(h http.Header) bool {
	for _, v := range h["Content-Encoding"] {
		for name := range strings.SplitSeq(v, ",") {
			if name = strings.TrimSpace(name); name != "" && !strings.EqualFold(name, "identity") {
				return true
			}
		}
	}
	return false
}
