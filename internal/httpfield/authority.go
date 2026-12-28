// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import "strings"

// SameAuthority reports whether a and b, the host and optional port of a URL with
// scheme, http or https, name the same one: in any case, and with the default port of
// the scheme as without it.
func SameAuthority(a, b, scheme string) bool {
	port := ":80"
	if scheme == "https" {
		port = ":443"
	}
	return strings.EqualFold(strings.TrimSuffix(a, port), strings.TrimSuffix(b, port))
}
