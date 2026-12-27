// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import "strings"

// NamesCoding reports whether lines, the Content-Encoding field lines of a
// message, name a content coding, so that the content is not the bytes the
// message carries (RFC 9110 section 8.4). "identity" is none: it changes
// nothing, though some senders name it.
func NamesCoding(lines []string) bool {
	for _, line := range lines {
		for name := range strings.SplitSeq(line, ",") {
			if name = TrimOWS(name); name != "" && !strings.EqualFold(name, "identity") {
				return true
			}
		}
	}
	return false
}
