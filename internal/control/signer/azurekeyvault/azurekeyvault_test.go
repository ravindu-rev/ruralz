// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package azurekeyvault

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// token is the fake credential's token, far from expiring.
type token struct{}

func (token) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: "t", ExpiresOn: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
}

// fakeVault answers Key Vault's challenge, GetKey and Sign for key online
// at version v1.
type fakeVault struct {
	key *ecdsa.PrivateKey
	crv string
	url string
}

func (f *fakeVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer t" {
		w.Header().Set("WWW-Authenticate", `Bearer authorization="https://login.microsoftonline.com/tenant", resource="https://vault.azure.net"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	b64 := base64.RawURLEncoding.EncodeToString
	switch {
	case r.Method == http.MethodGet && (r.URL.Path == "/keys/online/" || r.URL.Path == "/keys/online/v1"):
		raw, _ := f.key.PublicKey.Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"key": map[string]any{
			"kid": f.url + "/keys/online/v1", "kty": "EC", "crv": f.crv, "x": b64(raw[1:33]), "y": b64(raw[33:]), "key_ops": []string{"sign", "verify"},
		}})
	case r.Method == http.MethodPost && r.URL.Path == "/keys/online/v1/sign":
		var in struct {
			Alg   string `json:"alg"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Alg != "ES256" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		digest, _ := base64.RawURLEncoding.DecodeString(in.Value)
		rr, ss, err := ecdsa.Sign(rand.Reader, f.key, digest)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		sig := make([]byte, 64)
		rr.FillBytes(sig[:32])
		ss.FillBytes(sig[32:])
		_ = json.NewEncoder(w).Encode(map[string]any{"kid": f.url + "/keys/online/v1", "value": b64(sig)})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestSigner reads an EC P-256 key through the bearer challenge, pins its
// newest version, turns ES256 answers into DER signatures that verify,
// and refuses another curve and a cleartext vault.
func TestSigner(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeVault{key: key, crv: "P-256"}
	srv := httptest.NewTLSServer(f)
	defer srv.Close()
	f.url = srv.URL
	d := Deps{Credential: token{}, Transport: srv.Client(), DisableChallengeResourceVerification: true}
	s, err := Open(t.Context(), Config{VaultURL: srv.URL, KeyName: "online"}, d)
	if err != nil {
		t.Fatal(err)
	}
	if s.Version() != "v1" || !s.Public().Equal(&key.PublicKey) {
		t.Fatalf("pinned version %q", s.Version())
	}
	env, err := signed.Sign(t.Context(), s, map[string]any{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(env, &key.PublicKey); err != nil {
		t.Errorf("the signature does not verify: %v", err)
	}
	digest := sha256.Sum256([]byte("x"))
	der, err := s.SignDigest(t.Context(), digest[:])
	if err != nil || !ecdsa.VerifyASN1(&key.PublicKey, digest[:], der) {
		t.Errorf("SignDigest = %v", err)
	}
	f.crv = "P-384"
	if _, err := Open(t.Context(), Config{VaultURL: srv.URL, KeyName: "online"}, d); err == nil || !strings.Contains(err.Error(), "not an EC P-256 key") {
		t.Errorf("Open of a P-384 key = %v", err)
	}
	if _, err := Open(t.Context(), Config{VaultURL: "http://vault.example", KeyName: "online"}, d); err == nil {
		t.Error("Open of a cleartext vault passed")
	}
}
