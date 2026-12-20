// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package gcpkms

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// version is the key version of the tests.
const version = "projects/p/locations/global/keyRings/r/cryptoKeys/online/cryptoKeyVersions/3"

// fakeKMS answers Cloud KMS's REST GetPublicKey and AsymmetricSign for one
// key version; badCRC breaks the checksums it returns.
type fakeKMS struct {
	key       *ecdsa.PrivateKey
	algorithm string
	badCRC    bool
}

func (f *fakeKMS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/"+version+"/publicKey":
		der, _ := x509.MarshalPKIXPublicKey(&f.key.PublicKey)
		p := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
		c := crc([]byte(p))
		if f.badCRC {
			c++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": version, "pem": p, "algorithm": f.algorithm, "pemCrc32c": strconv.FormatInt(c, 10)})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/"+version+":asymmetricSign":
		var in struct {
			Digest struct {
				Sha256 []byte `json:"sha256"`
			} `json:"digest"`
			DigestCrc32c string `json:"digestCrc32c"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.DigestCrc32c != strconv.FormatInt(crc(in.Digest.Sha256), 10) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sig, _ := ecdsa.SignASN1(rand.Reader, f.key, in.Digest.Sha256)
		c := crc(sig)
		if f.badCRC {
			c++
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": version, "signature": sig, "signatureCrc32c": strconv.FormatInt(c, 10), "verifiedDigestCrc32c": true})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// TestSigner reads an EC_SIGN_P256_SHA256 key version, signs digests
// Cloud KMS returns, and refuses another algorithm or checksums that do
// not hold.
func TestSigner(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeKMS{key: key, algorithm: "EC_SIGN_P256_SHA256"}
	srv := httptest.NewServer(f)
	defer srv.Close()
	d := Deps{Endpoint: srv.URL, HTTPClient: srv.Client()}
	s, err := Open(t.Context(), Config{KeyVersion: version}, d)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	env, err := signed.Sign(t.Context(), s, map[string]any{"a": 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(env, &key.PublicKey); err != nil {
		t.Errorf("the signature does not verify: %v", err)
	}
	f.badCRC = true
	if _, err := signed.Sign(t.Context(), s, map[string]any{"a": 2}); err == nil || !strings.Contains(err.Error(), "checksums") {
		t.Errorf("a signature with a broken checksum = %v", err)
	}
	if _, err := Open(t.Context(), Config{KeyVersion: version}, d); err == nil || !strings.Contains(err.Error(), "CRC32C") {
		t.Errorf("a public key with a broken checksum = %v", err)
	}
	f.badCRC, f.algorithm = false, "EC_SIGN_P384_SHA384"
	if _, err := Open(t.Context(), Config{KeyVersion: version}, d); err == nil || !strings.Contains(err.Error(), "not EC_SIGN_P256_SHA256") {
		t.Errorf("Open of a P-384 key = %v", err)
	}
}
