// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package enrollcred reads what a Node enrolls with
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and
// mTLS"): the token in the file RURALZ_ENROLLMENT_TOKEN_FILE names. A token
// that ruralz node token minted carries the fingerprints that pin the first
// dial itself. A Kubernetes service account token cannot, so the projected
// volume that holds it also projects the ConfigMap
// <release>-enrollment-pins, whose keys are files beside the token:
// serverCaSha256, the fingerprint of the 8091 server CA, and
// trustRootSha256, that of the trust root. Without both, such a token is
// never sent.
package enrollcred

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// The files beside a service account token, keys of the ConfigMap that pins
// Ruralz Control.
const (
	ServerCAFile  = "serverCaSha256"
	TrustRootFile = "trustRootSha256"
)

// Limits of the files, each a target.
const (
	// MaxTokenBytes bounds the token file: the cap of the request that
	// carries the token.
	MaxTokenBytes = 16 << 10
	// maxPinBytes bounds a fingerprint's file.
	maxPinBytes = 1 << 10
)

// maxReads bounds how often Read starts over because the kubelet replaced
// the projected files meanwhile.
const maxReads = 3

// projectionLink is the symbolic link through which the kubelet replaces
// every file of a projected volume at once.
const projectionLink = "..data"

// ErrCredential reports a token file, or a fingerprint beside it, that
// cannot be used. It never holds the token.
var ErrCredential = errors.New("enrollment credential")

// Credential is what a Node enrolls with. No text form of it holds the
// token.
type Credential struct {
	token string
	pins  *Pins
}

// Pins are the fingerprints that pin the first dial of a service account
// token, each sha256: and 64 lower-case hex digits.
type Pins struct {
	// ServerCA is of the 8091 server CA's certificate, DER, which the
	// server's chain must hold.
	ServerCA string
	// TrustRoot is of the trust root's SubjectPublicKeyInfo, DER, which the
	// answer to Enroll must hold.
	TrustRoot string
}

// Token returns the token, which goes into EnrollRequest.token and nowhere
// else.
func (c Credential) Token() string { return c.token }

// Pins returns the fingerprints projected beside a service account token;
// ok is false for a minted token, which carries its own.
func (c Credential) Pins() (p Pins, ok bool) {
	if c.pins == nil {
		return Pins{}, false
	}
	return *c.pins, true
}

// String names the kind of token, never the token.
func (c Credential) String() string {
	switch {
	case c.pins != nil:
		return "service account token"
	case c.token != "":
		return "minted token"
	}
	return "no token"
}

// GoString is String.
func (c Credential) GoString() string { return c.String() }

// Format writes String for every verb.
func (c Credential) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, c.String()) }

// LogValue is String (slog.LogValuer).
func (c Credential) LogValue() slog.Value { return slog.StringValue(c.String()) }

// IsServiceAccountToken reports whether an Enrollment token is a Kubernetes
// service account token, a JWS compact token with three parts between dots,
// and not one Ruralz Control minted, which has two.
func IsServiceAccountToken(token string) bool { return strings.Count(token, ".") == 2 }

// Read returns the credential of tokenFile. It reads the files again for
// every attempt to enroll, since the kubelet renews the token and a rebuilt
// deployment changes the fingerprints; the files of one Read are of one
// projection.
func Read(tokenFile string) (Credential, error) { return readStable(tokenFile, content) }

// reader returns the content of a file, at most limit bytes of it, without
// surrounding white space.
type reader func(path string, limit int64) (string, error)

// readStable is Read with the reader of its files.
func readStable(tokenFile string, content reader) (Credential, error) {
	link := filepath.Join(filepath.Dir(tokenFile), projectionLink)
	for n := 1; ; n++ {
		// The link is missing outside a projected volume, before and after.
		before, _ := os.Readlink(link)
		c, err := read(tokenFile, content)
		after, _ := os.Readlink(link)
		if before == after || n == maxReads {
			return c, err
		}
	}
}

// read reads the token and, beside a service account token, its pins.
func read(tokenFile string, content reader) (Credential, error) {
	token, err := content(tokenFile, MaxTokenBytes)
	if err != nil {
		return Credential{}, err
	}
	if token == "" || strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return Credential{}, fmt.Errorf("%w: %s does not hold one token", ErrCredential, tokenFile)
	}
	c := Credential{token: token}
	if !IsServiceAccountToken(token) {
		return c, nil
	}
	c.pins = &Pins{}
	for _, f := range []struct {
		name string
		pin  *string
	}{{ServerCAFile, &c.pins.ServerCA}, {TrustRootFile, &c.pins.TrustRoot}} {
		path := filepath.Join(filepath.Dir(tokenFile), f.name)
		if *f.pin, err = content(path, maxPinBytes); err != nil {
			return Credential{}, fmt.Errorf("%w; a service account token needs the fingerprint beside it", err)
		}
		if !signed.IsDigest(*f.pin) {
			return Credential{}, fmt.Errorf("%w: %s does not hold sha256: and 64 lower-case hex digits", ErrCredential, path)
		}
	}
	return c, nil
}

// content is the reader of a regular file.
func content(path string, limit int64) (string, error) {
	// A named pipe would block the open.
	if fi, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("%w: %w", ErrCredential, err)
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s is not a regular file", ErrCredential, path)
	}
	f, err := os.Open(path) //nolint:gosec // G304: the token file the process settings name, or a file beside it
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrCredential, err)
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrCredential, err)
	}
	if int64(len(b)) > limit {
		return "", fmt.Errorf("%w: %s is over %d bytes", ErrCredential, path, limit)
	}
	return strings.TrimSpace(string(b)), nil
}
