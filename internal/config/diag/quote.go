// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package diag

import (
	"strconv"
	"strings"
)

// MaxQuoted is how many code points of an authored value a message quotes
// (docs/architecture/02-configuration-model.md "Semantic validation"), so a
// hostile value never makes a diagnostic large.
const MaxQuoted = 64

// Quote returns s in double quotes for a message: cut to MaxQuoted code
// points plus "..." when longer, with invalid UTF-8 replaced.
func Quote(s string) string {
	n := 0
	for i := range s {
		if n == MaxQuoted {
			s = s[:i] + "..."
			break
		}
		n++
	}
	return strconv.Quote(strings.ToValidUTF8(s, "�"))
}
