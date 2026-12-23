// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tokenIssuer returns the token issuer of a client of c, whose service
// account token is token.
func (c *cluster) tokenIssuer(t *testing.T, token string) *TokenIssuer {
	t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, "token"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	o := c.options()
	o.UserAgent = "ruralz-control"
	client, err := NewInCluster(o)
	if err != nil {
		t.Fatal(err)
	}
	i, err := client.TokenIssuer()
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// unsigned returns a token with the claims payload and no real signature.
func unsigned(payload string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256"}`)) + "." + enc([]byte(payload)) + "." + enc([]byte("signature"))
}

// TestTokenIssuerName reads the cluster's issuer from the client's own
// token, and never repeats a token it cannot read.
func TestTokenIssuerName(t *testing.T) {
	const issuer = "https://kubernetes.default.svc.cluster.local"
	for name, tc := range map[string]struct{ token, want string }{
		"the projected token":  {token: unsigned(`{"iss":"`+issuer+`","sub":"system:serviceaccount:edge:ruralz-control"}`) + "\n"},
		"not a JWT":            {token: "s3cret", want: "not a JSON Web Token"},
		"claims in other text": {token: "a.s3cret!.c", want: "not base64url"},
		"claims not JSON":      {token: unsigned("s3cret"), want: "names no issuer"},
		"no issuer":            {token: unsigned(`{"sub":"s3cret"}`), want: "names no issuer"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := newCluster(t).tokenIssuer(t, tc.token).Issuer()
			if tc.want == "" {
				if err != nil || got != issuer {
					t.Errorf("Issuer = %q, %v; want %q", got, err, issuer)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("Issuer = %q, %v; want an error naming %q and not the token", got, err, tc.want)
			}
		})
	}
	c := newCluster(t)
	i := c.tokenIssuer(t, "gone")
	if err := os.Remove(filepath.Join(c.dir, "token")); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Issuer(); err == nil {
		t.Error("Issuer without a token file returned no error")
	}
}

// TestTokenIssuerKeys asks the API server for its key set as the client's
// service account, and hands a redirect to the caller unfollowed.
func TestTokenIssuerKeys(t *testing.T) {
	c := newCluster(t)
	c.api.collections[tokenKeysPath] = true
	i := c.tokenIssuer(t, "sa-token\n")
	c.api.lists <- listScript{body: `{"keys":[]}`}
	resp, err := i.Keys(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || string(body) != `{"keys":[]}` {
		t.Errorf("Keys = %d %q, %v", resp.StatusCode, body, err)
	}
	c.api.lists <- listScript{status: http.StatusFound, location: "/api/v1/namespaces/edge/secrets/stolen"}
	resp, err = i.Keys(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("a redirect = %d, want the 302 itself", resp.StatusCode)
	}
	reqs := c.api.requests()
	if len(reqs) != 2 {
		t.Fatalf("requests = %+v, want one per Keys", reqs)
	}
	for _, r := range reqs {
		if r.method != http.MethodGet || r.path != "/openid/v1/jwks" || r.auth != "Bearer sa-token" || r.agent != "ruralz-control" {
			t.Errorf("request = %+v, want the key set as the service account", r)
		}
	}
}
