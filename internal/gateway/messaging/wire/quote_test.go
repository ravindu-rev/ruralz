// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"strings"
	"testing"
	"testing/synctest"
)

func TestQuote(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		long := strings.Repeat("x", mostSaid)
		for _, tc := range []struct{ text, want string }{
			{"", `""`},
			{"the topic is not allowed", `"the topic is not allowed"`},
			{"two\nlines \x1b[31m\xff", `"two\nlines \x1b[31m\xff"`},
			{long, `"` + long + `"`},
			{long + "y", `"` + long + `"...`},
			{long[1:] + "é", `"` + long[1:] + `\xc3"...`},
		} {
			if got := Quote(tc.text); got != tc.want {
				t.Errorf("Quote(%.40q) = %s, want %s", tc.text, got, tc.want)
			}
		}
	})
}
