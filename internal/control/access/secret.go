// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package access

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/sha1" //nolint:gosec // G505: RFC 6238 TOTP with HMAC-SHA-1, what authenticator apps compute.
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"
)

// Password hashing (targets): PBKDF2-HMAC-SHA-256 with a 16-byte salt.
const (
	// DefaultIterations is the PBKDF2 iteration count of a new password.
	DefaultIterations = 600_000
	saltBytes         = 16
	hashBytes         = 32
	// MinPassword and MaxPassword bound a password, in characters.
	MinPassword = 12
	MaxPassword = 128
)

// passwordHash is a stored password.
type passwordHash struct {
	Salt       []byte `json:"salt"`
	Iterations int    `json:"iterations"`
	Hash       []byte `json:"hash"`
}

// hashPassword derives a password's hash with a new salt.
func hashPassword(rnd io.Reader, password string, iterations int) (passwordHash, error) {
	salt := make([]byte, saltBytes)
	if _, err := io.ReadFull(rnd, salt); err != nil {
		return passwordHash{}, err
	}
	h, err := pbkdf2.Key(sha256.New, password, salt, iterations, hashBytes)
	if err != nil {
		return passwordHash{}, err
	}
	return passwordHash{Salt: salt, Iterations: iterations, Hash: h}, nil
}

// verify reports whether password matches, in constant time over the
// derived hashes.
func (p passwordHash) verify(password string) bool {
	h, err := pbkdf2.Key(sha256.New, password, p.Salt, p.Iterations, hashBytes)
	return err == nil && subtle.ConstantTimeCompare(h, p.Hash) == 1
}

// TOTP (RFC 6238): HMAC-SHA-1, 6 digits, a 30-second step, one step of
// drift either way, each code accepted once.
const (
	// TOTPDigits is how many digits a code has.
	TOTPDigits     = 6
	totpStep       = 30 * time.Second
	totpSkew       = 1
	totpSecretSize = 20
	// TOTPIssuer names Ruralz Control in authenticator apps.
	TOTPIssuer = "Ruralz Control"
)

// totpCode returns the code of a step.
func totpCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step)) //nolint:gosec // G115: steps since 1970 are positive.
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", TOTPDigits, v%1_000_000)
}

// totpMatch returns the step within the skew whose code is code, and
// false when none is.
func totpMatch(secret []byte, code string, now time.Time) (int64, bool) {
	if len(code) != TOTPDigits {
		return 0, false
	}
	step := now.Unix() / int64(totpStep/time.Second)
	for d := int64(-totpSkew); d <= totpSkew; d++ {
		if subtle.ConstantTimeCompare([]byte(totpCode(secret, step+d)), []byte(code)) == 1 {
			return step + d, true
		}
	}
	return 0, false
}

// totpURI returns the otpauth URI of a user's secret, which an
// authenticator app enrolls. A space is %20 in the query too, because
// authenticator apps show a plus sign as it stands.
func totpURI(user string, secret []byte) string {
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(secret)
	q := url.Values{}
	q.Set("secret", enc)
	q.Set("issuer", TOTPIssuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", "6")
	q.Set("period", "30")
	return "otpauth://totp/" + url.PathEscape(TOTPIssuer+":"+user) + "?" + strings.ReplaceAll(q.Encode(), "+", "%20")
}

// Credential formats.
const (
	// TokenPrefix starts an API token: rzapi1.<id>.<secret>.
	TokenPrefix = "rzapi1."
	// BootstrapPrefix starts the bootstrap credential: rzboot1.<secret>.
	BootstrapPrefix = "rzboot1."
	// EnrollPrefix starts an enrollment token: rzenroll1.<secret>.
	EnrollPrefix = "rzenroll1."
	secretBytes  = 32
)

// newSecret returns 32 random bytes in base64url.
func newSecret(rnd io.Reader) (string, error) {
	b := make([]byte, secretBytes)
	if _, err := io.ReadFull(rnd, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// isSecret reports whether s is the base64url of 32 bytes.
func isSecret(s string) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && len(b) == secretBytes
}

// digest returns the hex SHA-256 of a secret, as records store them.
func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// parseToken splits an API token into its ID and secret.
func parseToken(s string) (id, secret string, ok bool) {
	rest, found := strings.CutPrefix(s, TokenPrefix)
	if !found {
		return "", "", false
	}
	id, secret, found = strings.Cut(rest, ".")
	if !found || id == "" || !isSecret(secret) {
		return "", "", false
	}
	return id, secret, true
}

// NewBootstrapCredential returns a new bootstrap credential.
func NewBootstrapCredential(rnd io.Reader) (string, error) {
	s, err := newSecret(rnd)
	if err != nil {
		return "", err
	}
	return BootstrapPrefix + s, nil
}

// IsBootstrapCredential reports whether s has the bootstrap credential's
// form.
func IsBootstrapCredential(s string) bool {
	rest, ok := strings.CutPrefix(s, BootstrapPrefix)
	return ok && isSecret(rest)
}
