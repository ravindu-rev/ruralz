// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package command

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Printable returns s with invalid UTF-8, control characters and
// bidirectional formatting characters replaced by U+FFFD: text that a
// registry, server, artifact, certificate or Node chose then prints on one
// line, cannot drive a terminal and cannot reorder what is shown around it
// (docs/reference/01-cli-and-api-surface.md "Output formats"). Text output
// and error lines pass such text through it; JSON output carries it as
// received.
func Printable(s string) string {
	if utf8.ValidString(s) && strings.IndexFunc(s, unprintable) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unprintable(r) {
			return utf8.RuneError
		}
		return r
	}, strings.ToValidUTF8(s, string(utf8.RuneError)))
}

// unprintable reports a control character (C0, DEL or C1) or a
// bidirectional formatting character (the Bidi_Control property).
func unprintable(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
}
