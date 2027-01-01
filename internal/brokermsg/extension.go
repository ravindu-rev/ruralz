// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package brokermsg

import "errors"

// Bounds of messaging.credentials.oauth2.extensions.
const (
	// MaxExtensions is how many SASL extensions a sign-in has (target).
	MaxExtensions = 16
	// MaxExtensionValue bounds the value of one in bytes (target).
	MaxExtensionValue = 1024
)

// Errors of a SASL extension.
var (
	errExtensionName  = errors.New("the name of a SASL extension is letters of the alphabet alone")
	errExtensionAuth  = errors.New("auth is the name of the access token itself")
	errExtensionEmpty = errors.New("the value is empty, which a Kafka broker refuses")
	errExtensionLong  = errors.New("the value of a SASL extension has at most 1024 bytes")
	errExtensionChar  = errors.New("the value of a SASL extension holds only printable ASCII, tab, CR and LF")
)

// CheckExtension returns the rule that an extension breaks which goes to a Kafka broker
// with a sign-in by SASL OAUTHBEARER, or nil (docs/architecture/07-multi-protocol.md
// "Signing in to brokers"). The characters are those of RFC 7628 section 3.1, in whose
// message the byte 0x01 ends a value, so that none can add another pair to it.
func CheckExtension(name, value string) error {
	if name == "" {
		return errExtensionName
	}
	for i := range len(name) {
		if c := name[i] | 0x20; c < 'a' || c > 'z' {
			return errExtensionName
		}
	}
	switch {
	case name == "auth":
		return errExtensionAuth
	case value == "":
		return errExtensionEmpty
	case len(value) > MaxExtensionValue:
		return errExtensionLong
	}
	for i := range len(value) {
		switch c := value[i]; {
		case ' ' <= c && c <= '~', c == '\t', c == '\r', c == '\n':
		default:
			return errExtensionChar
		}
	}
	return nil
}
