// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package satoken

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/config"
)

// start is when every test begins.
func start() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// signingKeys are the private keys of a test's issuers, by kid; each signs
// with the algorithm it is named after.
var signingKeys = sync.OnceValue(func() map[string]crypto.Signer {
	keys := map[string]crypto.Signer{}
	for _, kid := range []string{"rs256", "rs256-next"} {
		k, err := rsa.GenerateKey(rand.Reader, MinRSABits)
		if err != nil {
			panic(err)
		}
		keys[kid] = k
	}
	for kid, curve := range map[string]elliptic.Curve{"es256": elliptic.P256(), "es384": elliptic.P384(), "es512": elliptic.P521()} {
		k, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			panic(err)
		}
		keys[kid] = k
	}
	return keys
})

// algOf returns the algorithm k signs with.
func algOf(k crypto.Signer) string {
	pub, ok := k.Public().(*ecdsa.PublicKey)
	if !ok {
		return algRS256
	}
	return map[int]string{256: algES256, 384: algES384, 521: algES512}[pub.Curve.Params().BitSize]
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// jwk returns k's public key as an API server publishes it.
func jwk(t *testing.T, kid string, k crypto.Signer) map[string]any {
	t.Helper()
	out := map[string]any{"use": "sig", "kid": kid, "alg": algOf(k)}
	switch pub := k.Public().(type) {
	case *rsa.PublicKey:
		out["kty"], out["n"], out["e"] = "RSA", b64(pub.N.Bytes()), b64(big.NewInt(int64(pub.E)).Bytes())
	case *ecdsa.PublicKey:
		point, err := pub.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		n := coordinateBytes(pub.Curve)
		out["kty"], out["crv"], out["x"], out["y"] = "EC", pub.Curve.Params().Name, b64(point[1:1+n]), b64(point[1+n:])
	}
	return out
}

// signJWS returns the compact token of a header and payload signed by k.
func signJWS(t *testing.T, k crypto.Signer, header, payload string) string {
	t.Helper()
	input := b64([]byte(header)) + "." + b64([]byte(payload))
	var sig []byte
	switch k := k.(type) {
	case *rsa.PrivateKey:
		sum := sha256.Sum256([]byte(input))
		s, err := rsa.SignPKCS1v15(nil, k, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		sig = s
	case *ecdsa.PrivateKey:
		var sum []byte
		switch algOf(k) {
		case algES256:
			s := sha256.Sum256([]byte(input))
			sum = s[:]
		case algES384:
			s := sha512.Sum384([]byte(input))
			sum = s[:]
		default:
			s := sha512.Sum512([]byte(input))
			sum = s[:]
		}
		r, s, err := ecdsa.Sign(rand.Reader, k, sum)
		if err != nil {
			t.Fatal(err)
		}
		n := coordinateBytes(k.Curve)
		sig = append(r.FillBytes(make([]byte, n)), s.FillBytes(make([]byte, n))...)
	}
	return input + "." + b64(sig)
}

// claims are those of the token of Pod ruralzd-0 as an API server issues
// it, valid for an hour from the start, with edits; a nil value removes a
// claim.
func claims(issuer string, edits map[string]any) map[string]any {
	at := start().Unix()
	c := map[string]any{
		"aud": []string{"ruralz"}, "exp": at + 3600, "iat": at, "nbf": at, "iss": issuer,
		"jti": "b2f3c0de-0000-4000-8000-000000000000",
		"kubernetes.io": map[string]any{
			"namespace":      "edge",
			"node":           map[string]any{"name": "worker-1", "uid": "1"},
			"pod":            map[string]any{"name": "ruralzd-0", "uid": "2"},
			"serviceaccount": map[string]any{"name": "ruralzd", "uid": "3"},
		},
		"sub": "system:serviceaccount:edge:ruralzd",
	}
	for k, v := range edits {
		if v == nil {
			delete(c, k)
			continue
		}
		c[k] = v
	}
	return c
}

// mint signs claims with the key kid.
func mint(t *testing.T, kid string, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	k := signingKeys()[kid]
	return signJWS(t, k, `{"alg":"`+algOf(k)+`","kid":"`+kid+`"}`, string(payload))
}

// oidc is an issuer over TLS on loopback.
type oidc struct {
	srv    *httptest.Server
	caFile string

	mu sync.Mutex
	// published are the kids of the key set; header is added to its
	// response.
	published []string
	header    http.Header
	// answers replace a path's response.
	answers map[string]http.HandlerFunc
	reqs    []*http.Request
}

const (
	discovery = "/.well-known/openid-configuration"
	keysPath  = "/keys"
)

// newOIDC returns an issuer that publishes the keys kids.
func newOIDC(t *testing.T, kids ...string) *oidc {
	t.Helper()
	o := &oidc{published: kids, header: http.Header{}, answers: map[string]http.HandlerFunc{}, caFile: filepath.Join(t.TempDir(), "ca.pem")}
	keys := map[string]map[string]any{}
	for kid, k := range signingKeys() {
		keys[kid] = jwk(t, kid, k)
	}
	o.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o.mu.Lock()
		o.reqs = append(o.reqs, r)
		answer := o.answers[r.URL.Path]
		set := map[string]any{"keys": []any{}}
		for _, kid := range o.published {
			set["keys"] = append(set["keys"].([]any), keys[kid])
		}
		header := o.header.Clone()
		o.mu.Unlock()
		switch {
		case answer != nil:
			answer(w, r)
		case r.URL.Path == discovery:
			writeJSON(w, map[string]any{"issuer": o.srv.URL, "jwks_uri": o.srv.URL + keysPath, "id_token_signing_alg_values_supported": []string{"RS256"}})
		case r.URL.Path == keysPath:
			for k, v := range header {
				w.Header()[k] = v
			}
			writeJSON(w, set)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(o.srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: o.srv.Certificate().Raw})
	if err := os.WriteFile(o.caFile, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	return o
}

func writeJSON(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	_, _ = w.Write(b)
}

// answer replaces the response of path; nil restores it.
func (o *oidc) answer(path string, h http.HandlerFunc) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.answers[path] = h
}

// publish replaces the published keys.
func (o *oidc) publish(kids ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.published = kids
}

// asked returns how many requests for path the issuer received.
func (o *oidc) asked(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, r := range o.reqs {
		if r.URL.Path == path {
			n++
		}
	}
	return n
}

// entry admits the service account edge/ruralzd of o into prod-eu.
func (o *oidc) entry() config.ServiceAccount {
	return config.ServiceAccount{Cluster: "prod-eu", Issuer: o.srv.URL, Audience: "ruralz", Subjects: []string{"edge/ruralzd"}, CAFile: o.caFile}
}

// verifier returns a Verifier of entries on a fake clock.
func verifier(entries ...config.ServiceAccount) (*Verifier, *clocktest.Fake) {
	clk := clocktest.New(start())
	return New(Options{Entries: func() []config.ServiceAccount { return entries }, Clock: clk}), clk
}
