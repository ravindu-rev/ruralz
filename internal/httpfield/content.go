// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package httpfield

import "net/http"

// DropContent removes from h what it says of the bytes of a message's content, for a
// message whose content the Node replaces: their number, their coding and their
// digests (Content-Digest and Repr-Digest of RFC 9530, the legacy Digest and
// Content-MD5). The Content-Type stays, as the type of the content is not a property
// of its bytes: who replaces them says what it is now. The keys of h are canonical, as
// net/http produces them.
func DropContent(h http.Header) {
	for _, name := range [...]string{"Content-Length", "Content-Encoding", "Content-Digest", "Repr-Digest", "Digest", "Content-Md5"} {
		delete(h, name)
	}
}
