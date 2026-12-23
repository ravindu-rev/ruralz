// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package enrolltoken is the text form of the one-time Enrollment token
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS"), which Ruralz Control mints, ruralz node token prints, and a Node
// reads from RURALZ_ENROLLMENT_TOKEN_FILE and sends whole in Enroll:
// Prefix and the base64url, without padding, of the token's RFC 8785
// canonical JSON. A token has exactly one text, so Ruralz Control keeps
// the hash of the whole text and refuses a token of which any member was
// changed, the fingerprints that pin the Node's first dial included.
package enrolltoken

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/nodecert"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// Prefix starts every Enrollment token, so a token names its own form.
const Prefix = "rznode1."

// SecretBytes is the length of a token's secret.
const SecretBytes = 32

// MaxBytes bounds a token's text (target).
const MaxBytes = 4 << 10

// ErrMalformed reports a text that is no Enrollment token. Its messages
// never quote the text, which holds the secret.
var ErrMalformed = errors.New("enrolltoken: not an Enrollment token")

// Token is a token's content.
type Token struct {
	// ID names the token, a ULID, in the Control Store and the audit log.
	ID string `json:"id"`
	// Secret is what makes the token a bearer credential.
	Secret []byte `json:"secret"`
	// Cluster is the one Cluster the token admits a Node into.
	Cluster string `json:"cluster"`
	// ServerCA is the fingerprint, sha256:<64 hex>, of the 8091 server
	// CA's certificate, and TrustRoot of the newest trust root's DER
	// SubjectPublicKeyInfo when the token was minted: they pin the Node's
	// first dial and the root chain it is given.
	ServerCA  string `json:"serverCaSha256"`
	TrustRoot string `json:"trustRootSha256"`
	// Expires is when the token stops admitting, in whole seconds, UTC.
	Expires time.Time `json:"expires"`
}

// String names the token without its secret, so a token in a log or an
// error text discloses nothing.
func (t Token) String() string { return "Enrollment token " + t.ID + " of Cluster " + t.Cluster }

// validate checks every member.
func (t Token) validate() error {
	switch {
	case len(t.Secret) != SecretBytes:
		return fmt.Errorf("%w: a secret of %d bytes, not %d", ErrMalformed, len(t.Secret), SecretBytes)
	case !signed.IsDigest(t.ServerCA):
		return fmt.Errorf("%w: its server CA fingerprint is not sha256:<64 hex>", ErrMalformed)
	case !signed.IsDigest(t.TrustRoot):
		return fmt.Errorf("%w: its trust root fingerprint is not sha256:<64 hex>", ErrMalformed)
	case t.Expires.IsZero():
		return fmt.Errorf("%w: it does not expire", ErrMalformed)
	}
	if _, err := ulid.Parse(t.ID); err != nil {
		return fmt.Errorf("%w: its ID is not a ULID", ErrMalformed)
	}
	// The Cluster becomes part of the Node's certificate, so it has the
	// form a certificate can name.
	if err := (nodecert.Identity{Cluster: t.Cluster, NodeID: t.ID}).Validate(); err != nil {
		return fmt.Errorf("%w: its Cluster is not a resource name", ErrMalformed)
	}
	return nil
}

// Encode returns the token's text.
func (t Token) Encode() (string, error) {
	if err := t.validate(); err != nil {
		return "", err
	}
	t.Expires = t.Expires.UTC().Truncate(time.Second)
	b, err := signed.Canonical(t)
	if err != nil {
		return "", fmt.Errorf("enrolltoken: encode: %w", err)
	}
	return Prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// Is reports whether s has the form's prefix, which no other token a Node
// may present to Enroll starts with.
func Is(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), Prefix) }

// Parse decodes a token's text, as a token file holds it: white space
// around it is ignored. Anything but the one text Encode returns for the
// content is ErrMalformed.
func Parse(s string) (Token, error) {
	s = strings.TrimSpace(s)
	enc, ok := strings.CutPrefix(s, Prefix)
	if !ok {
		return Token{}, fmt.Errorf("%w: it does not start with %s", ErrMalformed, Prefix)
	}
	if len(s) > MaxBytes {
		return Token{}, fmt.Errorf("%w: it is over %d bytes", ErrMalformed, MaxBytes)
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(enc)
	if err != nil {
		return Token{}, fmt.Errorf("%w: its content is not base64url", ErrMalformed)
	}
	var t Token
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return Token{}, fmt.Errorf("%w: its content is not a token's JSON", ErrMalformed)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Token{}, fmt.Errorf("%w: data after its content", ErrMalformed)
	}
	again, err := t.Encode()
	if err != nil {
		return Token{}, err
	}
	if again != s {
		return Token{}, fmt.Errorf("%w: its content is not in canonical form", ErrMalformed)
	}
	return t, nil
}
