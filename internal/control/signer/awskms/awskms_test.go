// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package awskms

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// fakeKMS answers the AWS JSON 1.1 protocol's GetPublicKey and Sign for
// one key.
type fakeKMS struct {
	key  *ecdsa.PrivateKey
	spec string
}

func (f *fakeKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch r.Header.Get("X-Amz-Target") {
	case "TrentService.GetPublicKey":
		der, _ := x509.MarshalPKIXPublicKey(&f.key.PublicKey)
		_ = json.NewEncoder(w).Encode(map[string]any{"KeyId": "arn:aws:kms:eu-west-1:1:key/k", "KeySpec": f.spec, "KeyUsage": "SIGN_VERIFY", "PublicKey": der})
	case "TrentService.Sign":
		var in struct {
			KeyID            string `json:"KeyId"`
			Message          []byte `json:"Message"`
			MessageType      string `json:"MessageType"`
			SigningAlgorithm string `json:"SigningAlgorithm"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.MessageType != "DIGEST" || in.SigningAlgorithm != "ECDSA_SHA_256" || len(in.Message) != 32 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"ValidationException","message":"bad sign request"}`))
			return
		}
		sig, _ := ecdsa.SignASN1(rand.Reader, f.key, in.Message)
		_ = json.NewEncoder(w).Encode(map[string]any{"KeyId": in.KeyID, "Signature": sig, "SigningAlgorithm": in.SigningAlgorithm})
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// TestSigner reads a P-256 key, signs digests KMS returns, and refuses a
// key of another spec.
func TestSigner(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeKMS{key: key, spec: "ECC_NIST_P256"}
	srv := httptest.NewServer(f)
	defer srv.Close()
	d := Deps{Endpoint: srv.URL, HTTPClient: srv.Client(), Credentials: credentials.NewStaticCredentialsProvider("AKID", "SECRET", "")}
	s, err := Open(t.Context(), Config{KeyID: "alias/ruralz-online", Region: "eu-west-1"}, d)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Public().Equal(&key.PublicKey) {
		t.Fatal("Public is not the key's public half")
	}
	env, err := signed.Sign(t.Context(), s, map[string]any{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(env, &key.PublicKey); err != nil {
		t.Errorf("the signature does not verify: %v", err)
	}
	f.spec = "ECC_SECG_P256K1"
	if _, err := Open(t.Context(), Config{KeyID: "k", Region: "eu-west-1"}, d); err == nil || !strings.Contains(err.Error(), "not an ECC_NIST_P256") {
		t.Errorf("Open of a secp256k1 key = %v", err)
	}
	if _, err := Open(t.Context(), Config{KeyID: "k"}, d); err == nil {
		t.Error("Open without a Region passed")
	}
}
