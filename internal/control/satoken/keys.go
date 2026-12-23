// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package satoken

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"
)

// Limits of a key set, those of auth.jwt
// (docs/architecture/08-security-and-identity.md "JWT and OIDC").
const (
	// MaxDocumentBytes bounds a discovery document and a key set.
	MaxDocumentBytes = 1 << 20
	// MaxKeys bounds the keys of a key set.
	MaxKeys = 256
	// MinRSABits and MaxRSABits bound an RSA modulus.
	MinRSABits = 2048
	MaxRSABits = 8192
)

// key is a usable public key of an issuer.
type key struct {
	// alg is the one algorithm the key verifies, which follows from the
	// key itself, so a token never chooses how a key is used.
	alg string
	pub crypto.PublicKey
}

// keySet holds an issuer's usable keys by kid. It is immutable.
type keySet struct {
	keys map[string]key
	// refresh is when the set is due to be fetched again, and expires when
	// it stops serving.
	refresh, expires time.Time
}

// lookup returns the key kid of a set, which may be nil.
func (s *keySet) lookup(kid string) (key, bool) {
	if s == nil {
		return key{}, false
	}
	k, ok := s.keys[kid]
	return k, ok
}

// parseKeys reads a JWK Set and keeps its usable keys, the first of those
// that share a kid. A set without one is an error: nothing could be
// verified with it.
func parseKeys(doc []byte) (map[string]key, error) {
	set, err := object(doc, 4*MaxDocumentBytes)
	if err != nil {
		return nil, fmt.Errorf("the key set: %w", err)
	}
	list, ok := set["keys"].([]any)
	if !ok {
		return nil, errors.New("the key set has no keys array")
	}
	if len(list) > MaxKeys {
		return nil, fmt.Errorf("the key set has over %d keys", MaxKeys)
	}
	keys := make(map[string]key, len(list))
	for _, v := range list {
		jwk, _ := v.(map[string]any)
		kid, _ := jwk["kid"].(string)
		k, ok := parseKey(jwk)
		if _, dup := keys[kid]; !ok || kid == "" || dup {
			continue
		}
		keys[kid] = k
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("none of the key set's %d keys can verify a token", len(list))
	}
	return keys, nil
}

// parseKey reads one JWK (RFC 7517, RFC 7518 section 6): an RSA public key
// of MinRSABits to MaxRSABits or an ECDSA one on P-256, P-384 or P-521,
// meant for signatures, whose alg, when present, is the one Kubernetes
// signs with for such a key. A key published with its private half is not
// used.
func parseKey(jwk map[string]any) (key, bool) {
	if use, ok := jwk["use"]; ok && use != "sig" {
		return key{}, false
	}
	if ops, ok := jwk["key_ops"]; ok {
		if list, _ := ops.([]any); !slices.Contains(list, any("verify")) {
			return key{}, false
		}
	}
	if _, private := jwk["d"]; private {
		return key{}, false
	}
	var k key
	var ok bool
	switch jwk["kty"] {
	case "RSA":
		k, ok = parseRSA(jwk)
	case "EC":
		k, ok = parseEC(jwk)
	}
	if alg, named := jwk["alg"]; !ok || named && alg != k.alg {
		return key{}, false
	}
	return k, true
}

// parseRSA reads the members n and e.
func parseRSA(jwk map[string]any) (key, bool) {
	n, okN := member(jwk, "n")
	e, okE := member(jwk, "e")
	if !okN || !okE {
		return key{}, false
	}
	pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n)}
	if bits := pub.N.BitLen(); bits < MinRSABits || bits > MaxRSABits {
		return key{}, false
	}
	exp := new(big.Int).SetBytes(e)
	if exp.BitLen() > 31 || exp.Bit(0) == 0 || exp.Cmp(big.NewInt(3)) < 0 {
		return key{}, false
	}
	pub.E = int(exp.Int64())
	return key{alg: algRS256, pub: pub}, true
}

// parseEC reads the members crv, x and y: a point on the curve, each
// coordinate as long as the curve's field.
func parseEC(jwk map[string]any) (key, bool) {
	var curve elliptic.Curve
	var alg string
	switch jwk["crv"] {
	case "P-256":
		curve, alg = elliptic.P256(), algES256
	case "P-384":
		curve, alg = elliptic.P384(), algES384
	case "P-521":
		curve, alg = elliptic.P521(), algES512
	default:
		return key{}, false
	}
	x, okX := member(jwk, "x")
	y, okY := member(jwk, "y")
	if !okX || !okY || len(x) != coordinateBytes(curve) || len(y) != len(x) {
		return key{}, false
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(curve, slices.Concat([]byte{4}, x, y))
	if err != nil {
		return key{}, false
	}
	return key{alg: alg, pub: pub}, true
}

// member decodes a base64url member of a JWK.
func member(jwk map[string]any, name string) ([]byte, bool) {
	s, _ := jwk[name].(string)
	b, err := base64.RawURLEncoding.DecodeString(s)
	return b, err == nil && len(b) > 0
}

// coordinateBytes returns the length of a coordinate of c, and of each half
// of a signature (RFC 7518 section 3.4).
func coordinateBytes(c elliptic.Curve) int { return (c.Params().BitSize + 7) / 8 }

// verify reports whether signature is k's over input.
func (k key) verify(input, signature []byte) bool {
	switch pub := k.pub.(type) {
	case *rsa.PublicKey:
		sum := sha256.Sum256(input)
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], signature) == nil
	case *ecdsa.PublicKey:
		n := coordinateBytes(pub.Curve)
		if len(signature) != 2*n {
			return false
		}
		var sum []byte
		switch k.alg {
		case algES256:
			s := sha256.Sum256(input)
			sum = s[:]
		case algES384:
			s := sha512.Sum384(input)
			sum = s[:]
		default:
			s := sha512.Sum512(input)
			sum = s[:]
		}
		return ecdsa.Verify(pub, sum, new(big.Int).SetBytes(signature[:n]), new(big.Int).SetBytes(signature[n:]))
	}
	return false
}
