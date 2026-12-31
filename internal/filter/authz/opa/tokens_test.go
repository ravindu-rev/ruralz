// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"testing/cryptotest"
	"time"

	"github.com/open-policy-agent/opa/v1/ast"
)

// tokenSamples returns the samples for the built-ins that read tokens and certificates.
// Its keys are the same ones in each run.
func tokenSamples(t *testing.T) map[string]samples {
	t.Helper()
	cryptotest.SetGlobalRandom(t, 1)
	out := map[string]samples{}
	var tokens, certificates, requests []string
	// add adds the samples for tokens that are signed with alg, whose keys a call may name.
	add := func(alg string, keys []string, sign func(message string) []byte) {
		var signed []string
		for _, header := range []string{`{"alg":"` + alg + `","typ":"JWT"}`, `{"kid":"2","alg":"` + alg + `"}`} {
			message := encoded([]byte(header)) + "." + encoded([]byte(`{"sub":"u1","aud":["a","b"],"exp":1800000000,"n":1.50,"nested":{"a":null}}`))
			signed = append(signed, message+"."+encoded(sign(message)))
		}
		tokens = append(tokens, signed...)
		out["io.jwt.verify_"+strings.ToLower(alg)] = func(s sampler) []*ast.Term {
			return strs(s.mutated(of(s, signed...)), s.mutated(of(s, keys...)))
		}
	}
	// public returns the ways to name the public key of key, and notes its certificates.
	public := func(key crypto.Signer, jwk map[string]string) []string {
		template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "a", Organization: []string{"b"}}, DNSNames: []string{"a.example.org"}, NotAfter: time.Unix(1_900_000_000, 0)}
		certificate := must(t)(x509.CreateCertificate(rand.Reader, template, template, key.Public(), key))
		request := must(t)(x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: template.Subject, DNSNames: template.DNSNames}, key))
		certificates = append(certificates, block("CERTIFICATE", certificate), block("CERTIFICATE", certificate)+block("CERTIFICATE", certificate), base64.StdEncoding.EncodeToString(certificate))
		requests = append(requests, block("CERTIFICATE REQUEST", request), base64.StdEncoding.EncodeToString(request))
		one := must(t)(json.Marshal(jwk))
		jwk["kid"] = "2"
		named := must(t)(json.Marshal(jwk))
		return []string{
			block("PUBLIC KEY", must(t)(x509.MarshalPKIXPublicKey(key.Public()))), block("CERTIFICATE", certificate),
			string(one), `{"keys":[` + string(one) + `,` + string(named) + `]}`, `{"keys":[{"kty":"oct","k":"AAAA","kid":"1"},` + string(named) + `]}`,
		}
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rsaKeys := public(key, map[string]string{"kty": "RSA", "n": encoded(key.N.Bytes()), "e": "AQAB"})
	for _, a := range []struct {
		bits  string
		hash  crypto.Hash
		curve elliptic.Curve
	}{{"256", crypto.SHA256, elliptic.P256()}, {"384", crypto.SHA384, elliptic.P384()}, {"512", crypto.SHA512, elliptic.P521()}} {
		digest := func(message string) []byte {
			h := a.hash.New()
			h.Write([]byte(message))
			return h.Sum(nil)
		}
		add("HS"+a.bits, []string{"secret"}, func(message string) []byte {
			mac := hmac.New(a.hash.New, []byte("secret"))
			mac.Write([]byte(message))
			return mac.Sum(nil)
		})
		add("RS"+a.bits, rsaKeys, func(message string) []byte { return must(t)(rsa.SignPKCS1v15(nil, key, a.hash, digest(message))) })
		add("PS"+a.bits, rsaKeys, func(message string) []byte {
			return must(t)(rsa.SignPSS(rand.Reader, key, a.hash, digest(message), nil))
		})
		ec, err := ecdsa.GenerateKey(a.curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		size := (a.curve.Params().BitSize + 7) / 8
		point := must(t)(ec.PublicKey.Bytes())[1:]
		add("ES"+a.bits, public(ec, map[string]string{"kty": "EC", "crv": a.curve.Params().Name, "x": encoded(point[:size]), "y": encoded(point[size:])}), func(message string) []byte {
			r, s, err := ecdsa.Sign(rand.Reader, ec, digest(message))
			if err != nil {
				t.Fatal(err)
			}
			return append(r.FillBytes(make([]byte, size)), s.FillBytes(make([]byte, size))...)
		})
	}
	ed := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	add("EdDSA", public(ed, map[string]string{"kty": "OKP", "crv": "Ed25519", "x": encoded(ed.Public().(ed25519.PublicKey))}), func(message string) []byte { return ed25519.Sign(ed, []byte(message)) })

	out["io.jwt.decode"] = one(func(s sampler) string { return of(s, tokens...) })
	out["crypto.x509.parse_certificates"] = one(func(s sampler) string { return of(s, certificates...) })
	out["crypto.x509.parse_certificate_request"] = one(func(s sampler) string { return of(s, requests...) })
	return out
}

// must returns a function that returns out, or ends the test where there is an error.
func must(t *testing.T) func(out []byte, err error) []byte {
	return func(out []byte, err error) []byte {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
}

// encoded returns b as a part of a token.
func encoded(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// block returns b in PEM.
func block(kind string, b []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}))
}
