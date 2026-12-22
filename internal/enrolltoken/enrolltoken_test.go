// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package enrolltoken

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// secretText is the base64 text of sample's secret.
const secretText = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc=" //nolint:gosec // G101: a made-up secret.

// sample is a well-formed token.
func sample() Token {
	return Token{
		ID: "01J9ZK3M7Q8R2T4V6X8Y0A1B2C", Secret: bytes.Repeat([]byte{7}, SecretBytes), Cluster: "prod-eu-west",
		ServerCA: "sha256:" + strings.Repeat("a", 64), TrustRoot: "sha256:" + strings.Repeat("b", 64),
		Expires: time.Date(2027, 1, 4, 11, 0, 0, 0, time.UTC),
	}
}

// TestTokenText pins the text form: the prefix and the base64url of the
// canonical JSON, which both sides read.
func TestTokenText(t *testing.T) {
	text, err := sample().Encode()
	if err != nil {
		t.Fatal(err)
	}
	enc, ok := strings.CutPrefix(text, "rznode1.")
	if !ok || strings.ContainsAny(enc, "+/=") {
		t.Fatalf("token %q is not the prefix and unpadded base64url", text)
	}
	got, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"cluster":"prod-eu-west","expires":"2027-01-04T11:00:00Z","id":"01J9ZK3M7Q8R2T4V6X8Y0A1B2C","secret":"` + secretText + `",` +
		`"serverCaSha256":"sha256:` + strings.Repeat("a", 64) + `","trustRootSha256":"sha256:` + strings.Repeat("b", 64) + `"}`
	if string(got) != want {
		t.Errorf("content = %s\nwant      %s", got, want)
	}
	for name, in := range map[string]string{"the text": text, "a file with a final newline": text + "\n", "white space around": " \t" + text + "\r\n"} {
		back, err := Parse(in)
		if err != nil || !reflect.DeepEqual(back, sample()) {
			t.Errorf("%s: Parse = %+v, %v, want the token back", name, back, err)
		}
		if !Is(in) {
			t.Errorf("%s: Is = false", name)
		}
	}
	if Is("eyJhbGciOiJSUzI1NiJ9.e30.c2ln") {
		t.Error("Is does not tell an Enrollment token from a service account token")
	}
}

// TestEncodeRefuses every token without a member a Node needs.
func TestEncodeRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(*Token)
		want string
	}{
		"no ID":                     {func(o *Token) { o.ID = "" }, "its ID is not a ULID"},
		"an ID that is no ULID":     {func(o *Token) { o.ID = "token-1" }, "its ID is not a ULID"},
		"no secret":                 {func(o *Token) { o.Secret = nil }, "a secret of 0 bytes"},
		"a short secret":            {func(o *Token) { o.Secret = o.Secret[:16] }, "a secret of 16 bytes"},
		"a long secret":             {func(o *Token) { o.Secret = append(o.Secret, 7) }, "a secret of 33 bytes"},
		"no Cluster":                {func(o *Token) { o.Cluster = "" }, "its Cluster is not a resource name"},
		"a Cluster with a colon":    {func(o *Token) { o.Cluster = "prod:eu" }, "its Cluster is not a resource name"},
		"an upper-case Cluster":     {func(o *Token) { o.Cluster = "Prod" }, "its Cluster is not a resource name"},
		"no server CA fingerprint":  {func(o *Token) { o.ServerCA = "" }, "server CA fingerprint"},
		"no trust root fingerprint": {func(o *Token) { o.TrustRoot = strings.Repeat("b", 64) }, "trust root fingerprint"},
		"an upper-case fingerprint": {func(o *Token) { o.TrustRoot = "sha256:" + strings.Repeat("B", 64) }, "trust root fingerprint"},
		"no expiry":                 {func(o *Token) { o.Expires = time.Time{} }, "it does not expire"},
	} {
		t.Run(name, func(t *testing.T) {
			tok := sample()
			tc.edit(&tok)
			if s, err := tok.Encode(); !errors.Is(err, ErrMalformed) || s != "" || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Encode = %q, %v, want ErrMalformed with %q", s, err, tc.want)
			}
		})
	}
}

// TestParseRefuses every text but the one Encode returns, with a message
// that never quotes the text.
func TestParseRefuses(t *testing.T) {
	good, err := sample().Encode()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(good, Prefix))
	if err != nil {
		t.Fatal(err)
	}
	text := func(content string) string { return Prefix + base64.RawURLEncoding.EncodeToString([]byte(content)) }
	for name, tc := range map[string]struct{ in, want string }{
		"empty":                       {"", "does not start with " + Prefix},
		"another token":               {"rzjoin1." + strings.TrimPrefix(good, Prefix), "does not start with " + Prefix},
		"a service account token":     {"eyJhbGciOiJSUzI1NiJ9.e30.c2ln", "does not start with " + Prefix},
		"no base64url":                {Prefix + "{}", "not base64url"},
		"padded base64":               {good + "=", "not base64url"},
		"white space inside the text": {good[:20] + "\n" + good[20:], "not in canonical form"},
		"no JSON":                     {text("token"), "not a token's JSON"},
		"an unknown member":           {text(strings.Replace(string(raw), `{"cluster"`, `{"`+secretText+`":true,"cluster"`, 1)), "not a token's JSON"},
		"a secret that is no base64":  {text(strings.Replace(string(raw), secretText, "****", 1)), "not a token's JSON"},
		"a truncated text":            {good[:len(good)-4], "not base64url"},
		"white space in the JSON":     {text(string(raw) + " "), "not in canonical form"},
		"two values":                  {text(string(raw) + "{}"), "data after its content"},
		"members in another order":    {text(`{"id":"01J9ZK3M7Q8R2T4V6X8Y0A1B2C",` + strings.Replace(string(raw[1:]), `"id":"01J9ZK3M7Q8R2T4V6X8Y0A1B2C",`, "", 1)), "not in canonical form"},
		"a time in another zone":      {text(strings.Replace(string(raw), "11:00:00Z", "12:00:00+01:00", 1)), "not in canonical form"},
		"a member missing":            {text(strings.Replace(string(raw), `"cluster":"prod-eu-west",`, "", 1)), "its Cluster"},
		"over the size cap":           {Prefix + strings.Repeat("A", MaxBytes), "over 4096 bytes"},
	} {
		t.Run(name, func(t *testing.T) {
			tok, err := Parse(tc.in)
			if !errors.Is(err, ErrMalformed) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse = %+v, %v, want ErrMalformed with %q", tok, err, tc.want)
			}
			if strings.Contains(err.Error(), secretText) {
				t.Errorf("Parse's error %q holds the secret", err)
			}
		})
	}
}

// TestStringHidesTheSecret in every form a log line may take.
func TestStringHidesTheSecret(t *testing.T) {
	tok := sample()
	for _, s := range []string{tok.String(), fmt.Sprint(tok), fmt.Sprintf("%v %+v", tok, &tok)} {
		if strings.Contains(s, secretText) || strings.Contains(s, "7 7 7") || !strings.Contains(s, tok.ID) || !strings.Contains(s, tok.Cluster) {
			t.Errorf("a token prints as %q, want its ID and Cluster without the secret", s)
		}
	}
}

// FuzzParse: no text panics the parser, and a text it accepts is the one
// text of its content.
func FuzzParse(f *testing.F) {
	good, err := sample().Encode()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(good)
	f.Add(good + "\n")
	f.Add(Prefix)
	f.Add("rzjoin1.e30")
	f.Add(Prefix + base64.RawURLEncoding.EncodeToString([]byte(`{"id":"01J9ZK3M7Q8R2T4V6X8Y0A1B2C"}`)))
	f.Fuzz(func(t *testing.T, s string) {
		tok, err := Parse(s)
		if err != nil {
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("Parse(%q) = %v, want ErrMalformed", s, err)
			}
			return
		}
		again, err := tok.Encode()
		if err != nil || again != strings.TrimSpace(s) {
			t.Fatalf("Parse accepted %q, whose content encodes as %q, %v", s, again, err)
		}
	})
}
