// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package satoken

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// The algorithms Kubernetes signs service account tokens with
// (docs/architecture/04-control-plane-and-gitops.md "Enrollment and mTLS"):
// RS256 for an RSA key, and the one of its curve for an ECDSA key.
const (
	algRS256 = "RS256"
	algES256 = "ES256"
	algES384 = "ES384"
	algES512 = "ES512"
)

// subjectPrefix starts the sub claim of a service account:
// system:serviceaccount:NAMESPACE:NAME.
const subjectPrefix = "system:serviceaccount:"

// maxSeconds is the last second of the year 9999, past which no claim is
// read as a time.
const maxSeconds = 253402300799

// decodedLimit bounds the decoded header and claims of a token: four times
// its bytes.
const decodedLimit = 4 * MaxTokenBytes

// token is a service account token whose signature is not verified.
type token struct {
	// input is what the signature signs: the token up to its second dot.
	input     []byte
	signature []byte
	alg, kid  string

	issuer    string
	audiences []string
	// subject is NAMESPACE/NAME.
	subject string
	// expires is exp; notBefore is nbf, or the zero time without one.
	expires, notBefore time.Time
	// pod is the kubernetes.io claim's Pod name, or "".
	pod string
}

// parse reads a JWS compact token: three base64url parts without padding
// (RFC 7515 section 7.1), a header that names an accepted alg and a kid, and
// the claims of a service account.
func parse(raw string) (*token, error) {
	if len(raw) > MaxTokenBytes {
		return nil, fmt.Errorf("it is over %d bytes", MaxTokenBytes)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 || strings.ContainsAny(raw, "\r\n") {
		return nil, errors.New("it is not a JWS compact token")
	}
	var dec [3][]byte
	for i, p := range parts {
		b, err := base64.RawURLEncoding.Strict().DecodeString(p)
		if err != nil || len(b) == 0 {
			return nil, errors.New("it is not a JWS compact token")
		}
		dec[i] = b
	}
	t := &token{input: []byte(raw[:len(parts[0])+1+len(parts[1])]), signature: dec[2]}
	if err := t.header(dec[0]); err != nil {
		return nil, err
	}
	if err := t.claims(dec[1]); err != nil {
		return nil, err
	}
	return t, nil
}

// header reads the JOSE header: alg and kid. crit makes the token invalid,
// since no extension is understood, as does a b64 other than true.
func (t *token) header(b []byte) error {
	h, err := object(b, decodedLimit)
	if err != nil {
		return fmt.Errorf("its header: %w", err)
	}
	t.alg, _ = h["alg"].(string)
	switch t.alg {
	case algRS256, algES256, algES384, algES512:
	default:
		return fmt.Errorf("its algorithm %s is not %s, %s, %s or %s", clip(t.alg), algRS256, algES256, algES384, algES512)
	}
	if _, ok := h["crit"]; ok {
		return errors.New("its header has critical extensions")
	}
	if b64, ok := h["b64"]; ok && b64 != true {
		return errors.New("its payload is not base64url")
	}
	if t.kid, _ = h["kid"].(string); t.kid == "" {
		return errors.New("its header names no key")
	}
	return nil
}

// claims reads the claims a service account token carries.
func (t *token) claims(b []byte) error {
	c, err := object(b, decodedLimit)
	if err != nil {
		return fmt.Errorf("its claims: %w", err)
	}
	if t.issuer, _ = c["iss"].(string); t.issuer == "" {
		return errors.New("it names no issuer")
	}
	switch aud := c["aud"].(type) {
	case string:
		t.audiences = []string{aud}
	case []any:
		for _, a := range aud {
			if s, ok := a.(string); ok {
				t.audiences = append(t.audiences, s)
			}
		}
	}
	if len(t.audiences) == 0 {
		return errors.New("it names no audience")
	}
	sub, _ := c["sub"].(string)
	account, ok := strings.CutPrefix(sub, subjectPrefix)
	namespace, name, both := strings.Cut(account, ":")
	if !ok || !both || namespace == "" || name == "" {
		return fmt.Errorf("its subject %s is not a service account", clip(sub))
	}
	t.subject = namespace + "/" + name
	if t.expires, ok = seconds(c["exp"]); !ok {
		return errors.New("it does not say when it expires")
	}
	if nbf, present := c["nbf"]; present {
		if t.notBefore, ok = seconds(nbf); !ok {
			return errors.New("its nbf claim is not a time")
		}
	}
	k, _ := c["kubernetes.io"].(map[string]any)
	pod, _ := k["pod"].(map[string]any)
	t.pod, _ = pod["name"].(string)
	return nil
}

// timely checks exp and nbf at now and that exp is at most MaxExpiry ahead,
// all three with ClockSkew.
func (t *token) timely(now time.Time) error {
	switch {
	case !now.Before(t.expires.Add(ClockSkew)):
		return fmt.Errorf("it expired at %s", t.expires.Format(time.RFC3339))
	case t.expires.After(now.Add(MaxExpiry + ClockSkew)):
		return fmt.Errorf("it expires at %s, more than %d hours ahead", t.expires.Format(time.RFC3339), int(MaxExpiry.Hours()))
	case t.notBefore.After(now.Add(ClockSkew)):
		return fmt.Errorf("it is not valid before %s", t.notBefore.Format(time.RFC3339))
	}
	return nil
}

// object decodes one strict JSON object, valid UTF-8 without a duplicate
// member name, whose decoded size stays within limit.
func object(b []byte, limit int64) (map[string]any, error) {
	v, _, err := jsonval.NewDecoder(jsonval.Options{MaxCost: limit, MapObjects: true}).Decode(b)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("not a JSON object")
	}
	return m, nil
}

// seconds reads a NumericDate (RFC 7519 section 2): seconds since the
// epoch, fractions allowed.
func seconds(v any) (time.Time, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return time.Time{}, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	if err != nil || f < 0 || f > maxSeconds {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
}
