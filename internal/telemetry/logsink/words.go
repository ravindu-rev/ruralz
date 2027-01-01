// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package logsink

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxWords bounds in bytes what a line holds of the words of another party (target).
const MaxWords = 256

// Words returns what another party said, such as a message broker, as a line of the log
// may have it: cut to MaxWords bytes, and with one space for each run of white space and
// of characters that are not for reading, which could hide a part of the line.
func Words(text string) string {
	var b strings.Builder
	gap := false
	for _, r := range text {
		if r == ' ' || !unicode.IsPrint(r) {
			gap = b.Len() > 0
			continue
		}
		n := utf8.RuneLen(r)
		if gap {
			n++
		}
		if b.Len()+n > MaxWords {
			break
		}
		if gap {
			b.WriteByte(' ')
			gap = false
		}
		b.WriteRune(r)
	}
	return b.String()
}
