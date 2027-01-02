// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package handshake

import (
	"net/http"
	"strings"
)

// CredentialPrefix begins what stands in the list of subprotocols and is none: the
// credential of a page, whose script can set no header field on a WebSocket
// (docs/architecture/08-security-and-identity.md "Credentials of a page that opens a
// WebSocket").
const CredentialPrefix = "ruralz.credential." //nolint:gosec // G101: how a subprotocol begins, no credential.

// TakeCredentials takes the credentials of a page out of the subprotocols that h offers,
// and returns the value of each in order, "" for one without a value. The others stay as
// the client offers them: a line without a credential is not touched, one that has
// nothing else goes, and so does the field without a line.
func TakeCredentials(h http.Header) (values []string) {
	var lines []string
	for _, line := range h[FieldProtocol] {
		var others []string
		taken := len(values)
		for p := range members(line) {
			if isCredential(p) {
				values = append(values, p[len(CredentialPrefix):])
			} else {
				others = append(others, p)
			}
		}
		if len(values) > taken {
			line = strings.Join(others, ", ")
		}
		if len(values) == taken || line != "" {
			lines = append(lines, line)
		}
	}
	switch {
	case len(values) == 0:
	case len(lines) == 0:
		delete(h, FieldProtocol)
	default:
		h[FieldProtocol] = lines
	}
	return values
}

// isCredential reports that p is the credential of a page and no subprotocol. Its prefix
// counts in any case, so that no Upstream gets a credential for a capital letter in it.
func isCredential(p string) bool {
	return len(p) >= len(CredentialPrefix) && strings.EqualFold(p[:len(CredentialPrefix)], CredentialPrefix)
}
