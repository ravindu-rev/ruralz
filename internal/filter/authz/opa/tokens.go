// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/bits"
	"strings"

	"github.com/open-policy-agent/opa/v1/ast"
)

// tokens returns the costs of the built-ins that read tokens and certificates.
func tokens() map[string]cost {
	out := map[string]cost{
		"io.jwt.decode":                         func(b *budget, ops []*ast.Term) { b.spend(claimsSteps(len(text(ops[0])))) },
		"crypto.x509.parse_certificates":        readCertificates,
		"crypto.x509.parse_certificate_request": readCertificates,
	}
	for _, alg := range []string{"hs256", "hs384", "hs512"} {
		out["io.jwt.verify_"+alg] = func(b *budget, ops []*ast.Term) { b.spend(1 + (len(text(ops[0]))+len(text(ops[1])))/4) }
	}
	for _, alg := range []string{
		"eddsa", "es256", "es384", "es512", "ps256", "ps384", "ps512", "rs256", "rs384", "rs512",
	} {
		out["io.jwt.verify_"+alg] = verify
	}
	return out
}

// claimsSteps returns the steps to read n characters of a token, which are JSON in base64,
// and to make objects of it, whose names OPA compares with each other.
func claimsSteps(n int) int { return 1 + 5*n + times(n, n)/1500 }

// readCertificates counts certificates, of which OPA makes JSON first and then an object.
func readCertificates(b *budget, ops []*ast.Term) { b.spend(15_000 + 30*len(text(ops[0]))) }

// verify counts the verification of a token. It reads the header of the token and the
// keys, and tries the key that the token names, or else each one for its algorithm.
func verify(b *budget, ops []*ast.Term) {
	token, keys := text(ops[0]), text(ops[1])
	header, _, _ := strings.Cut(token, ".")
	if !b.spend(claimsSteps(len(header)) + len(token)/4 + len(keys)/2) {
		return
	}
	if block, _ := pem.Decode([]byte(keys)); block != nil {
		b.spend(verifySteps(publicKey(block)) + len(token)/8)
		return
	}
	if !b.spend(jsonSteps(keys)) {
		return
	}
	// Where one of these is no JSON, OPA says so.
	names, set := jsonKey{}, jsonKey{}
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimRight(header, "="))
	_ = json.Unmarshal(raw, &names)
	_ = json.Unmarshal([]byte(keys), &set)
	all, ok := set["keys"].([]any)
	if !ok {
		all = []any{map[string]any(set)}
	}
	most, named := 0, 0
	for _, key := range all {
		key, _ := key.(map[string]any)
		k := jsonKey(key)
		if !b.spend(readKeySteps) {
			return
		}
		steps := k.steps() + len(token)/8
		if kid := names.text("kid"); kid != "" && kid == k.text("kid") {
			named = max(named, steps)
		}
		if alg := k.text("alg"); alg == "" || alg == names.text("alg") {
			most += steps
		}
	}
	if named > 0 {
		most = named
	}
	b.spend(most)
}

// publicKey returns the key of a certificate or of a public key in PEM, or nil.
func publicKey(block *pem.Block) any {
	if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
		return cert.PublicKey
	}
	key, _ := x509.ParsePKIXPublicKey(block.Bytes)
	return key
}

// readKeySteps is what a key of a JSON Web Key Set takes that OPA does not try.
const readKeySteps = 2000

// jsonKey is a key of a JSON Web Key Set, or the header of a token.
type jsonKey map[string]any

// text returns the text of the member name, if it has one.
func (k jsonKey) text(name string) string {
	s, _ := k[name].(string)
	return s
}

// steps returns the steps to verify a token with k.
func (k jsonKey) steps() int {
	switch k.text("kty") {
	case "RSA":
		e := 0
		b, _ := base64.RawURLEncoding.DecodeString(k.text("e"))
		for _, c := range b[:min(len(b), 4)] {
			e = e<<8 | int(c)
		}
		return rsaSteps(base64.RawURLEncoding.DecodedLen(len(k.text("n"))), e)
	case "EC":
		return curveSteps(k.text("crv"))
	default:
		return otherSteps
	}
}

// otherSteps is what a verification with Ed25519 or with ECDSA on P-256 takes.
const otherSteps = 8000

// verifySteps returns the steps to verify a token with key.
func verifySteps(key any) int {
	switch key := key.(type) {
	case *rsa.PublicKey:
		return rsaSteps(key.Size(), key.E)
	case *ecdsa.PublicKey:
		return curveSteps(key.Params().Name)
	default:
		return otherSteps
	}
}

// rsaSteps returns the steps to verify with an RSA key of so many bytes and its exponent.
func rsaSteps(size, exponent int) int {
	e := uint(exponent)
	return times(size, size, bits.Len(e)+bits.OnesCount(e)) / 250
}

// curveSteps returns the steps to verify with ECDSA on the curve of that name.
func curveSteps(name string) int {
	switch name {
	case "P-256":
		return otherSteps
	case "P-521":
		return 150_000
	default:
		return 40_000
	}
}
