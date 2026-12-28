// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package awssig verifies AWS Signature Version 4 as an AWS service other
// than Amazon S3 does
// (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html):
// it rebuilds the canonical request from a request as it was received and
// compares the signature, in code of its own that shares nothing with the
// signer of auth.upstream-sigv4 and of an AIProvider's credentials.sigv4,
// whose tests use it (docs/engineering/03-testing-and-quality-strategy.md
// "AI provider mock").
package awssig

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// algorithm is the one algorithm Verify knows.
const algorithm = "AWS4-HMAC-SHA256"

// terminator ends every credential scope.
const terminator = "aws4_request"

// Keys are the credentials a service knows.
type Keys struct {
	// AccessKeyID and SecretAccessKey sign.
	AccessKeyID, SecretAccessKey string
	// SessionToken is the token of temporary credentials, which a request
	// must carry and sign; "" for long-term keys, with which it must carry
	// none.
	SessionToken string
}

// Signature is what a verified request was signed with.
type Signature struct {
	// Time is X-Amz-Date, the time of signing, such as 20261001T120000Z.
	// Verify holds no clock, so the caller compares it.
	Time string
	// Region and Service are those of the credential scope.
	Region, Service string
	// Headers are the names of the signed header fields, in lower case and
	// in the order of the canonical request.
	Headers []string
}

// ErrUnsigned is a request without an AWS Signature Version 4 in its
// Authorization field.
var ErrUnsigned = errors.New("the request carries no " + algorithm + " authorization")

// Verify checks the signature of r, whose body was body, against k, and
// returns what it was signed with. It holds r to what an AWS service holds
// a request to: the credential names k's access key ID and the day of
// X-Amz-Date; the host and every x-amz-* field that arrived are signed, and
// every signed field arrived; X-Amz-Content-Sha256, where present, is the
// SHA-256 of the body; and the session token is k's. The path is taken as
// it was sent and URI-encoded once more, as every service but Amazon S3
// does.
func Verify(r *http.Request, body []byte, k Keys) (Signature, error) {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), algorithm+" ")
	if !ok {
		return Signature{}, ErrUnsigned
	}
	part, err := parts(value)
	if err != nil {
		return Signature{}, err
	}
	scope := strings.Split(part["Credential"], "/")
	if len(scope) != 5 || scope[4] != terminator {
		return Signature{}, fmt.Errorf("credential scope %q is not <key>/<day>/<region>/<service>/%s", part["Credential"], terminator)
	}
	if scope[0] != k.AccessKeyID {
		return Signature{}, fmt.Errorf("access key ID %q is not known", scope[0])
	}
	s := Signature{Time: r.Header.Get("X-Amz-Date"), Region: scope[2], Service: scope[3], Headers: strings.Split(part["SignedHeaders"], ";")}
	if !strings.HasPrefix(s.Time, scope[1]+"T") {
		return Signature{}, fmt.Errorf("X-Amz-Date %q is not of the credential's day %s", s.Time, scope[1])
	}
	if got := r.Header.Get("X-Amz-Security-Token"); got != k.SessionToken {
		return Signature{}, errors.New("X-Amz-Security-Token is not the session token of the credentials")
	}
	headers, err := canonicalHeaders(r, s.Headers)
	if err != nil {
		return Signature{}, err
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	if sent := r.Header.Values("X-Amz-Content-Sha256"); len(sent) > 0 && (len(sent) != 1 || sent[0] != hash) {
		return Signature{}, fmt.Errorf("X-Amz-Content-Sha256 %q is not the SHA-256 of the body", sent)
	}
	target := r.RequestURI
	if target == "" {
		target = r.URL.RequestURI()
	}
	path, rawQuery, _ := strings.Cut(target, "?")
	query, err := canonicalQuery(rawQuery)
	if err != nil {
		return Signature{}, err
	}
	canonical := strings.Join([]string{r.Method, encode(path, false), query, headers, part["SignedHeaders"], hash}, "\n")
	digest := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{algorithm, s.Time, strings.Join(scope[1:], "/"), hex.EncodeToString(digest[:])}, "\n")
	key := []byte("AWS4" + k.SecretAccessKey)
	for _, step := range scope[1:] {
		key = mac(key, step)
	}
	want := hex.EncodeToString(mac(key, toSign))
	if !hmac.Equal([]byte(want), []byte(part["Signature"])) {
		return Signature{}, fmt.Errorf("signature %q does not match the canonical request %q", part["Signature"], canonical)
	}
	return s, nil
}

// parts splits the comma-separated name=value parts of an Authorization
// value, after its algorithm.
func parts(value string) (map[string]string, error) {
	out := map[string]string{}
	for p := range strings.SplitSeq(value, ",") {
		name, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			return nil, fmt.Errorf("authorization part %q has no value", p)
		}
		out[name] = v
	}
	for _, name := range []string{"Credential", "SignedHeaders", "Signature"} {
		if out[name] == "" {
			return nil, fmt.Errorf("the authorization has no %s", name)
		}
	}
	return out, nil
}

// canonicalHeaders returns the canonical header lines of the fields signed
// names, each with its values trimmed, their runs of spaces collapsed and
// joined by commas.
func canonicalHeaders(r *http.Request, signed []string) (string, error) {
	if !slices.IsSorted(signed) || !slices.Contains(signed, "host") {
		return "", fmt.Errorf("the signed header fields %q are not sorted names with host among them", signed)
	}
	for name := range r.Header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") && !slices.Contains(signed, lower) {
			return "", fmt.Errorf("the header field %s arrived unsigned", lower)
		}
	}
	var b strings.Builder
	for _, name := range signed {
		var values []string
		switch name {
		case "host":
			host := r.Host
			if host == "" {
				host = r.URL.Host
			}
			values = []string{host}
		case "content-length":
			values = []string{strconv.FormatInt(r.ContentLength, 10)}
		default:
			values = slices.Clone(r.Header.Values(name))
		}
		if len(values) == 0 {
			return "", fmt.Errorf("the signed header field %s did not arrive", name)
		}
		for i, v := range values {
			values[i] = strings.Join(strings.Fields(v), " ")
		}
		b.WriteString(name + ":" + strings.Join(values, ",") + "\n")
	}
	return b.String(), nil
}

// canonicalQuery returns the canonical query string of raw: every name and
// value decoded and URI-encoded, sorted by name and then by value.
func canonicalQuery(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	type pair struct{ name, value string }
	var pairs []pair
	for p := range strings.SplitSeq(raw, "&") {
		name, value, _ := strings.Cut(p, "=")
		n, err := url.QueryUnescape(name)
		if err != nil {
			return "", fmt.Errorf("query name %q: %w", name, err)
		}
		v, err := url.QueryUnescape(value)
		if err != nil {
			return "", fmt.Errorf("query value %q: %w", value, err)
		}
		pairs = append(pairs, pair{encode(n, true), encode(v, true)})
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return strings.Compare(a.value, b.value)
	})
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.name + "=" + p.value
	}
	return strings.Join(out, "&"), nil
}

// encode is the UriEncode of the specification: every byte but the
// unreserved characters percent-encoded in upper-case hex, the slash only
// with slash.
func encode(s string, slash bool) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '-', c == '_', c == '.', c == '~', c == '/' && !slash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// mac returns the HMAC-SHA-256 of data under key.
func mac(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}
