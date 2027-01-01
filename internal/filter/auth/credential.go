// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"encoding/base64"

	"github.com/ravindu-rev/ruralz/internal/filter"
)

// Credential is what a request has for an auth Policy that looks in one header field, or a device
// that signs in (Read).
type Credential struct {
	// Value is what the field holds or, with Bare, the credential alone, without the name
	// of a scheme.
	Value string
	// Bare marks one that is in no field: the script of a page sent it as a subprotocol of its
	// WebSocket, or a device as the password of its CONNECT.
	Bare bool
	// Connect is the CONNECT that Value is the password of, nil for a request.
	Connect *filter.Connect
	// Code refuses a request without a Value to judge, by RZ-AUTH-001 when it has no
	// credential and by RZ-AUTH-002 when it has more than one or one that nobody can
	// read.
	Code string
}

// Read returns the credential of x for a Policy that looks in the field canonical, a name
// in http.CanonicalHeaderKey form. On the handshake of a WebSocket that has nothing there,
// it is the one that the script of a page sent as a subprotocol
// (docs/architecture/08-security-and-identity.md "Credentials of a page that opens a
// WebSocket"). On the CONNECT of a device, which has no fields, it is the password, and an
// empty one is none ("Credentials of a device"). Read allocates for that of a page only.
func Read(x filter.Exchange, canonical string) Credential {
	value, lines := Single(x.Header(), canonical)
	switch {
	case lines > 1:
		return Credential{Code: CodeInvalid}
	case value != "":
		return Credential{Value: value}
	}
	in := x.Received()
	switch {
	case in.Connect == nil:
	case in.Connect.Password == "":
		return Credential{Code: CodeMissing}
	default:
		return Credential{Value: in.Connect.Password, Bare: true, Connect: in.Connect}
	}
	switch page := in.PageCredentials; len(page) {
	case 0:
		return Credential{Code: CodeMissing}
	case 1:
		if b, err := base64.RawURLEncoding.Strict().DecodeString(page[0]); err == nil && len(b) > 0 {
			return Credential{Value: string(b), Bare: true}
		}
	}
	return Credential{Code: CodeInvalid}
}
