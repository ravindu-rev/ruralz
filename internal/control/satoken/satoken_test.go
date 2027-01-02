// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package satoken

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/config"
)

// TestVerify admits a token of each algorithm Kubernetes signs with into
// the Cluster of its entry.
func TestVerify(t *testing.T) {
	o := newOIDC(t, "rs256", "es256", "es384", "es512")
	other := o.entry()
	other.Cluster, other.Subjects = "staging-eu", []string{"edge/other", "staging/ruralzd"}
	v, _ := verifier(other, o.entry())
	for _, kid := range []string{"rs256", "es256", "es384", "es512"} {
		got, err := v.Verify(t.Context(), mint(t, kid, claims(o.srv.URL, nil)))
		want := Admission{Cluster: "prod-eu", Issuer: o.srv.URL, ServiceAccount: "edge/ruralzd", Pod: "ruralzd-0", Expires: start().Add(time.Hour)}
		if err != nil || got != want {
			t.Errorf("Verify of a token signed with %s = %+v, %v; want %+v", kid, got, err, want)
		}
	}
	got, err := v.Verify(t.Context(), mint(t, "es256", claims(o.srv.URL, map[string]any{
		"sub": "system:serviceaccount:staging:ruralzd", "aud": "ruralz", "kubernetes.io": nil, "nbf": nil,
	})))
	if err != nil || got.Cluster != "staging-eu" || got.ServiceAccount != "staging/ruralzd" || got.Pod != "" {
		t.Errorf("Verify of a token bound to no Pod = %+v, %v; want staging-eu", got, err)
	}
	if n := o.asked(keysPath); n != 1 {
		t.Errorf("the key set was asked for %d times, want once", n)
	}
	for _, r := range o.reqs {
		if r.Header.Get("Authorization") != "" || r.Header.Get("User-Agent") != "ruralz-control" {
			t.Errorf("the issuer got the header %v, want no credential", r.Header)
		}
	}
}

// TestVerifyRefuses names the reason of every token that enrolls no Node.
func TestVerifyRefuses(t *testing.T) {
	o := newOIDC(t, "rs256", "es256", "es384")
	entry := o.entry()
	second := o.entry()
	second.Cluster, second.Audience = "prod-us", "ruralz-us"
	v, _ := verifier(entry, second)
	at := start().Unix()
	valid := mint(t, "es256", claims(o.srv.URL, nil))
	parts := strings.Split(valid, ".")
	good, _ := json.Marshal(claims(o.srv.URL, nil))
	header := func(h string) string { return signJWS(t, signingKeys()["es256"], h, string(good)) }
	payload := func(p string) string {
		return signJWS(t, signingKeys()["es256"], `{"alg":"ES256","kid":"es256"}`, p)
	}
	edited := func(edits map[string]any) string { return mint(t, "es256", claims(o.srv.URL, edits)) }
	for name, tc := range map[string]struct{ token, want string }{
		"empty":                      {"", "not a JWS compact token"},
		"a minted token":             {"rz1.c2VjcmV0", "not a JWS compact token"},
		"four parts":                 {valid + ".x", "not a JWS compact token"},
		"an empty signature":         {parts[0] + "." + parts[1] + ".", "not a JWS compact token"},
		"padding":                    {valid + "=", "not a JWS compact token"},
		"a line break":               {parts[0] + "\n." + parts[1] + "." + parts[2], "not a JWS compact token"},
		"over the size limit":        {strings.Repeat("a", MaxTokenBytes) + ".b.c", "over 16384 bytes"},
		"a header that is not JSON":  {header(`alg`), "its header"},
		"a header member twice":      {header(`{"alg":"ES256","alg":"ES256","kid":"es256"}`), "its header"},
		"no algorithm":               {header(`{"alg":"none","kid":"es256"}`), `algorithm "none"`},
		"a symmetric algorithm":      {header(`{"alg":"HS256","kid":"es256"}`), `algorithm "HS256"`},
		"another algorithm":          {header(`{"alg":"PS256","kid":"es256"}`), `algorithm "PS256"`},
		"a critical extension":       {header(`{"alg":"ES256","kid":"es256","crit":["x"],"x":1}`), "critical extensions"},
		"an unencoded payload":       {header(`{"alg":"ES256","kid":"es256","b64":false}`), "not base64url"},
		"no key":                     {header(`{"alg":"ES256"}`), "names no key"},
		"an unknown key":             {header(`{"alg":"ES256","kid":"gone"}`), `no key "gone"`},
		"the algorithm of no key":    {header(`{"alg":"RS256","kid":"es256"}`), "its key \"es256\" signs with ES256"},
		"the signature of another":   {header(`{"alg":"ES384","kid":"es384"}`), "signature"},
		"claims changed":             {parts[0] + "." + b64([]byte(strings.Replace(string(good), "ruralzd-0", "ruralzd-1", 1))) + "." + parts[2], "signature"},
		"claims that are not JSON":   {payload(`[]`), "its claims"},
		"a claim twice":              {payload(`{"iss":"a","iss":"b"}`), "its claims"},
		"no issuer":                  {edited(map[string]any{"iss": nil}), "names no issuer"},
		"another issuer":             {edited(map[string]any{"iss": "https://other.example"}), `has its issuer "https://other.example"`},
		"no audience":                {edited(map[string]any{"aud": nil}), "names no audience"},
		"another audience":           {edited(map[string]any{"aud": []string{"vault", "sts"}}), `has its audience "vault, sts"`},
		"another service account":    {edited(map[string]any{"sub": "system:serviceaccount:edge:default"}), `has its subject "edge/default"`},
		"another namespace":          {edited(map[string]any{"sub": "system:serviceaccount:stage:ruralzd"}), `has its subject "stage/ruralzd"`},
		"a user":                     {edited(map[string]any{"sub": "alice"}), `"alice" is not a service account`},
		"a node":                     {edited(map[string]any{"sub": "system:node:edge:ruralzd"}), "is not a service account"},
		"a subject without a name":   {edited(map[string]any{"sub": "system:serviceaccount:edge:"}), "is not a service account"},
		"entries of two Clusters":    {edited(map[string]any{"aud": []string{"ruralz", "ruralz-us"}}), "entries of the Clusters prod-eu and prod-us both admit it"},
		"no expiry":                  {edited(map[string]any{"exp": nil}), "does not say when it expires"},
		"an expiry that is no time":  {edited(map[string]any{"exp": "soon"}), "does not say when it expires"},
		"an expiry past every clock": {edited(map[string]any{"exp": 1e300}), "does not say when it expires"},
		"an nbf that is no time":     {edited(map[string]any{"nbf": "now"}), "nbf claim is not a time"},
		"expired":                    {edited(map[string]any{"exp": at - 60}), "expired at 2026-12-01T11:59:00Z"},
		"not valid yet":              {edited(map[string]any{"nbf": at + 61}), "not valid before 2026-12-01T12:01:01Z"},
		"living too long":            {edited(map[string]any{"exp": at + 24*3600 + 61}), "more than 24 hours ahead"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := v.Verify(t.Context(), tc.token)
			if !errors.Is(err, ErrRefused) || errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), tc.want) || got != (Admission{}) {
				t.Errorf("Verify = %+v, %v; want ErrRefused naming %q", got, err, tc.want)
			}
		})
	}
}

// TestVerifySkew accepts exp and nbf within ClockSkew, and fractions.
func TestVerifySkew(t *testing.T) {
	o := newOIDC(t, "es256")
	v, _ := verifier(o.entry())
	at := start().Unix()
	for name, edits := range map[string]map[string]any{
		"expired less than the skew ago":  {"exp": at - 59},
		"expired within a fraction of it": {"exp": json.Number("1796126340.5")},
		"valid within the skew":           {"nbf": at + 60},
		"issued a day ago for a day":      {"exp": at + 24*3600 + 60},
	} {
		if _, err := v.Verify(t.Context(), mint(t, "es256", claims(o.srv.URL, edits))); err != nil {
			t.Errorf("%s: Verify = %v, want an Admission", name, err)
		}
	}
}

// TestClusterBeforeVerification keys the limits of Enroll by the Cluster a
// token claims, whether or not its signature holds, and asks no issuer.
func TestClusterBeforeVerification(t *testing.T) {
	o := newOIDC(t, "es256")
	v, _ := verifier(o.entry())
	token := mint(t, "es256", claims(o.srv.URL, nil))
	for name, tc := range map[string]struct{ token, want string }{
		"a valid token":       {token, "prod-eu"},
		"a forged signature":  {token[:strings.LastIndex(token, ".")+1] + b64([]byte("forged")), "prod-eu"},
		"an expired token":    {mint(t, "es256", claims(o.srv.URL, map[string]any{"exp": 1})), "prod-eu"},
		"no entry's subject":  {mint(t, "es256", claims(o.srv.URL, map[string]any{"sub": "system:serviceaccount:a:b"})), ""},
		"not a token at all":  {"a.b", ""},
		"a token too large":   {strings.Repeat("a", MaxTokenBytes+1), ""},
		"claims of no object": {signJWS(t, signingKeys()["es256"], `{"alg":"ES256","kid":"k"}`, `7`), ""},
	} {
		if got := v.Cluster(tc.token); got != tc.want {
			t.Errorf("%s: Cluster = %q, want %q", name, got, tc.want)
		}
	}
	if n := o.asked(discovery); n != 0 {
		t.Errorf("Cluster asked the issuer %d times", n)
	}
}

// TestReload applies an edited configuration to the next token and forgets
// the keys of an issuer no entry names any more.
func TestReload(t *testing.T) {
	a, b := newOIDC(t, "es256"), newOIDC(t, "es256")
	entries := []config.ServiceAccount{a.entry()}
	v := New(Options{Entries: func() []config.ServiceAccount { return entries }, Clock: clocktest.New(start())})
	ofA, ofB := mint(t, "es256", claims(a.srv.URL, nil)), mint(t, "es256", claims(b.srv.URL, nil))
	if _, err := v.Verify(t.Context(), ofA); err != nil {
		t.Fatalf("Verify = %v", err)
	}
	if _, err := v.Verify(t.Context(), ofB); !errors.Is(err, ErrRefused) {
		t.Errorf("Verify of an issuer without an entry = %v, want ErrRefused", err)
	}
	entries = []config.ServiceAccount{b.entry()}
	if _, err := v.Verify(t.Context(), ofA); !errors.Is(err, ErrRefused) {
		t.Errorf("Verify of an entry a reload removed = %v, want ErrRefused", err)
	}
	if got, err := v.Verify(t.Context(), ofB); err != nil || got.Cluster != "prod-eu" {
		t.Errorf("Verify of an entry a reload added = %+v, %v", got, err)
	}
	if len(v.issuers) != 1 || v.issuers[sourceOf(b.entry())] == nil {
		t.Errorf("the Verifier keeps %d issuers, want the one in force", len(v.issuers))
	}
}

// TestAdmits: one entry in force has to have the Cluster, the issuer and the service
// account that a regional relay says a token proved to it.
func TestAdmits(t *testing.T) {
	const issuer, second = "https://oidc.example", "https://oidc.other.example"
	entries := []config.ServiceAccount{
		{Cluster: "prod-eu", Issuer: issuer, Audience: "ruralz", Subjects: []string{"edge/ruralzd", "edge/second"}},
		{Cluster: "prod-us", Issuer: second, Audience: "ruralz", Subjects: []string{"edge/other"}},
	}
	v := New(Options{Entries: func() []config.ServiceAccount { return entries }})
	for name, tt := range map[string]struct {
		cluster, issuer, account string
		want                     bool
	}{
		"an entry's account":                {"prod-eu", issuer, "edge/ruralzd", true},
		"another of its accounts":           {"prod-eu", issuer, "edge/second", true},
		"the account of another entry":      {"prod-eu", issuer, "edge/other", false},
		"the Cluster of another entry":      {"prod-us", issuer, "edge/ruralzd", false},
		"the issuer of another entry":       {"prod-eu", second, "edge/ruralzd", false},
		"a Cluster without an entry":        {"staging", issuer, "edge/ruralzd", false},
		"a service account that none names": {"prod-eu", issuer, "edge/default", false},
	} {
		if got := v.Admits(Admission{Cluster: tt.cluster, Issuer: tt.issuer, ServiceAccount: tt.account, Pod: "ruralzd-0"}); got != tt.want {
			t.Errorf("%s: Admits = %t, want %t", name, got, tt.want)
		}
	}
	entries = entries[1:]
	if v.Admits(Admission{Cluster: "prod-eu", Issuer: issuer, ServiceAccount: "edge/ruralzd"}) {
		t.Error("an entry that a reload removed still admits")
	}
}
