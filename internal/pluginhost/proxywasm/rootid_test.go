// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package proxywasm

import (
	"strings"
	"testing"
)

// TestCheckRootID: a root ID is 1 to 256 bytes of UTF-8 without control characters, and
// any other character is one of its own, a space included.
func TestCheckRootID(t *testing.T) {
	for _, tc := range []struct {
		name, id, want string
	}{
		{name: "a word", id: "add_header"},
		{name: "one character", id: "a"},
		{name: "spaces, slashes, dots and quotes", id: ` my filters/add.header "v2" `},
		{name: "letters beyond ASCII", id: "größe-日本"},
		{name: "256 bytes", id: strings.Repeat("a", 256)},
		{name: "256 bytes of 128 characters", id: strings.Repeat("ö", 128)},
		{name: "none", want: "a root ID is not empty"},
		{name: "257 bytes", id: strings.Repeat("a", 257), want: "a root ID has at most 256 bytes, and this one has 257"},
		{name: "258 bytes of 129 characters", id: strings.Repeat("ö", 129), want: "a root ID has at most 256 bytes, and this one has 258"},
		{name: "no UTF-8", id: "add\xffheader", want: "a root ID is UTF-8"},
		{name: "a NUL byte", id: "add\x00header", want: "a root ID has no control characters"},
		{name: "a line feed", id: "add_header\n", want: "a root ID has no control characters"},
		{name: "DEL", id: "add\x7fheader", want: "a root ID has no control characters"},
		{name: "a control character beyond ASCII", id: "add\u0085header", want: "a root ID has no control characters"},
	} {
		got := ""
		if err := CheckRootID(tc.id); err != nil {
			got = err.Error()
		}
		if got != tc.want {
			t.Errorf("%s: CheckRootID = %q, want %q", tc.name, got, tc.want)
		}
	}
}
