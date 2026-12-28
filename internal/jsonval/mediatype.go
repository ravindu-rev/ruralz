// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// IsJSONMediaType reports whether a Content-Type value is one well-formed media
// type (httpfield.MediaType) that names JSON: application/json, or any
// type/subtype whose subtype ends in "+json" after at least one character (such
// as application/problem+json), compared case-insensitively, whatever its
// parameters. A list of media types is none. For the Content-Type of a message,
// ask IsJSONContent.
func IsJSONMediaType(contentType string) bool {
	essence, ok := httpfield.MediaType(contentType)
	return ok && namesJSON(essence)
}

// IsJSONContent reports whether lines, the Content-Type field lines of a
// message, say that its body is JSON: a single line, which IsJSONMediaType
// accepts. With ClaimsJSON it is the one JSON gate that every reader of a body
// shares (docs/architecture/03-data-plane.md "Transform Policies"), so no two of
// them take a body for different things, and another decoder can plug in by
// media type later.
func IsJSONContent(lines []string) bool {
	return len(lines) == 1 && IsJSONMediaType(lines[0])
}

// ClaimsJSON reports whether lines, the Content-Type field lines of a message,
// name JSON to any reader (httpfield.NamesMediaType). A body for which it is
// true and IsJSONContent is not claims to be JSON under a field that is not one
// media type: several lines, a list on one line or a malformed value. The Node
// reads no such body as JSON, but the next reader may, so where the Node reads
// one at all it refuses it.
func ClaimsJSON(lines []string) bool { return httpfield.NamesMediaType(lines, namesJSON) }

// namesJSON reports whether essence, a type/subtype, is JSON.
func namesJSON(essence string) bool {
	typ, sub, _ := strings.Cut(essence, "/")
	if strings.EqualFold(typ, "application") && strings.EqualFold(sub, "json") {
		return true
	}
	const suffix = "+json"
	return len(sub) > len(suffix) && strings.EqualFold(sub[len(sub)-len(suffix):], suffix)
}
