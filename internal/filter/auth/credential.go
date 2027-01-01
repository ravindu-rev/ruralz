// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"encoding/base64"

	"github.com/ravindu-rev/ruralz/internal/filter"
)

// Credential is what a request has for an auth Policy that looks in one header field
// (Read).
type Credential struct {
	// Value is what the field holds or, with Page, the credential alone, without the name
	// of a scheme.
	Value string
	// Page marks one that the script of a page sent as a subprotocol of its WebSocket.
	Page bool
	// Code refuses a request without a Value to judge, by RZ-AUTH-001 when it has no
	// credential and by RZ-AUTH-002 when it has more than one or one that nobody can
	// read.
	Code string
}

// Read returns the credential of x for a Policy that looks in the field canonical, a name
// in http.CanonicalHeaderKey form. On the handshake of a WebSocket that has nothing there,
// it is the one that the script of a page sent as a subprotocol
// (docs/architecture/08-security-and-identity.md "Credentials of a page that opens a
// WebSocket"). Read allocates for that one only.
func Read(x filter.Exchange, canonical string) Credential {
	value, lines := Single(x.Header(), canonical)
	switch {
	case lines > 1:
		return Credential{Code: CodeInvalid}
	case value != "":
		return Credential{Value: value}
	}
	switch page := x.Received().PageCredentials; len(page) {
	case 0:
		return Credential{Code: CodeMissing}
	case 1:
		if b, err := base64.RawURLEncoding.Strict().DecodeString(page[0]); err == nil && len(b) > 0 {
			return Credential{Value: string(b), Page: true}
		}
	}
	return Credential{Code: CodeInvalid}
}
