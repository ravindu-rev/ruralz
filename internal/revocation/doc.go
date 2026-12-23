// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package revocation holds what Ruralz Control and Ruralz Gateway share of
// the revocation list, and the list a Node enforces
// (docs/architecture/08-security-and-identity.md "Revocation").
//
// # Items
//
// An Item names one revoked credential, or the housekeeping of the signed
// feed. Its JSON is one form everywhere: the item of a REST API request
// and answer, of an entry of RURALZ_REVOCATION_FILE and of a signed
// revocation entry.
//
//	{"type":"jwt","issuer":ISS,"jti":ID,"exp":TIME}           one token; an optional subject
//	{"type":"subject","issuer":ISS,"subject":SUB,"cutOff":TIME}  a subject's older tokens
//	{"type":"key","issuer":ISS,"kid":KID}                     an IdP key
//	{"type":"api-key","hash":"sha256:<64 hex>"}               an API key
//	{"type":"basic","username":NAME}                          an auth.basic user
//	{"type":"certificate","issuer":DN,"serial":HEX,"notAfter":TIME}  a client certificate
//	{"type":"collected","through":N}                          signed feed only: nothing is left up to N
//	{"type":"removed","sequence":N}                           signed feed only: the entry at N no longer holds
//
// # The list a Node enforces
//
// A List is the exact set of the revoked credentials behind a Bloom
// filter. It is an identity.Revoker: every auth Filter asks it on the
// request path, without a lock, an allocation or a wait. Two sources fill
// one. A Feed holds the signed feed Ruralz Control sends in Control mode:
// it verifies every entry and high-water mark, follows the sequence,
// persists both under the data directory and reads them back at boot. A
// File watches RURALZ_REVOCATION_FILE in file mode.
package revocation
