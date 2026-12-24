// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package vaulttransit

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// fakeVault is a Transit engine at mount ruralz with one key, demanding
// the token in the file the test rewrites.
type fakeVault struct {
	keys      []*ecdsa.PrivateKey
	keyType   string
	token     atomic.Value
	namespace string
	signs     atomic.Int64
}

func (f *fakeVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Vault-Token") != f.token.Load() || r.Header.Get("X-Vault-Namespace") != f.namespace {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/ruralz/keys/online":
		keys := map[string]any{}
		for i, k := range f.keys {
			der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
			keys[strconv.Itoa(i+1)] = map[string]any{"public_key": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"type": f.keyType, "latest_version": len(f.keys), "keys": keys}})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/ruralz/sign/online":
		var in struct {
			Input      string `json:"input"`
			Prehashed  bool   `json:"prehashed"`
			Hash       string `json:"hash_algorithm"`
			Marshaling string `json:"marshaling_algorithm"`
			KeyVersion int    `json:"key_version"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || !in.Prehashed || in.Hash != "sha2-256" || in.Marshaling != "asn1" || in.KeyVersion < 1 || in.KeyVersion > len(f.keys) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		digest, _ := base64.StdEncoding.DecodeString(in.Input)
		sig, err := ecdsa.SignASN1(rand.Reader, f.keys[in.KeyVersion-1], digest)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.signs.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"signature": "vault:v" + strconv.Itoa(in.KeyVersion) + ":" + base64.StdEncoding.EncodeToString(sig)}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// TestSigner pins the latest version, signs digests Vault returns for it,
// rereads the token file per call, and refuses a key that is not
// ecdsa-p256 or a token Vault refuses.
func TestSigner(t *testing.T) {
	v1, v2 := newKey(t), newKey(t)
	f := &fakeVault{keys: []*ecdsa.PrivateKey{v1, v2}, keyType: "ecdsa-p256", namespace: "team"}
	f.token.Store("t1")
	srv := httptest.NewTLSServer(f)
	defer srv.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("t1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := Config{Address: srv.URL, KeyName: "online", TokenFile: tokenFile, Mount: "ruralz", Namespace: "team"}
	s, err := Open(t.Context(), c, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if s.Version() != 2 || !s.Public().Equal(&v2.PublicKey) {
		t.Fatalf("pinned version %d", s.Version())
	}
	env, err := signed.Sign(t.Context(), s, map[string]any{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(env, &v2.PublicKey); err != nil {
		t.Errorf("the signature does not verify with version 2: %v", err)
	}
	f.token.Store("t2")
	if err := os.WriteFile(tokenFile, []byte("t2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := signed.Sign(t.Context(), s, map[string]any{"a": 2}); err != nil {
		t.Errorf("signing after the token changed = %v", err)
	}
	f.token.Store("t3")
	if _, err := signed.Sign(t.Context(), s, map[string]any{"a": 3}); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Errorf("signing with a refused token = %v", err)
	}
	f.token.Store("t2")
	f.keyType = "rsa-2048"
	if _, err := Open(t.Context(), c, srv.Client()); err == nil || !strings.Contains(err.Error(), "not ecdsa-p256") {
		t.Errorf("Open of an RSA key = %v", err)
	}
	for name, bad := range map[string]Config{
		"no key name":         {Address: srv.URL, TokenFile: tokenFile},
		"an address not HTTP": {Address: "vault:8200", KeyName: "online", TokenFile: tokenFile},
		"a cleartext address": {Address: "http://vault:8200", KeyName: "online", TokenFile: tokenFile},
	} {
		if _, err := Open(t.Context(), bad, srv.Client()); err == nil {
			t.Errorf("%s: Open passed", name)
		}
	}
}
