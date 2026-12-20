// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
)

// Signing (docs/reference/01-cli-and-api-surface.md "Bundle verbs in
// detail"; docs/architecture/05-wasm-plugin-system.md "Signing and
// verification"): ruralz plugin push and ruralz bundle push --oci sign a
// signature statement (SignatureStatement) into a Sigstore bundle, with a
// key as cosign does with --key or keyless through Fulcio, Rekor v1 and a
// timestamp authority (KeylessSigner), and verify the bundle before they
// upload it as a referrer (PushSignature).

// Signer signs a signature statement into a Sigstore bundle, in the JSON
// form a referrer carries.
type Signer interface {
	Sign(ctx context.Context, statement []byte) ([]byte, error)
}

// Errors of signing.
var (
	// ErrSigningKey reports a key file that cannot sign.
	ErrSigningKey = errors.New("signing key")
	// ErrSign reports a signature that could not be made.
	ErrSign = errors.New("signing failed")
)

// pae is DSSE's pre-authentication encoding of a payload, which a DSSE
// signature signs.
func pae(payloadType string, payload []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "DSSEv1 %d %s %d ", len(payloadType), payloadType, len(payload))
	b.Write(payload)
	return b.Bytes()
}

// The JSON form of a v0.3 Sigstore bundle, the protobuf JSON mapping of
// its Bundle message: bytes are base64 and 64-bit integers strings.
// sigstore-go parses it back as the verifier reads it (VerifyBundle).
type (
	bundleJSON struct {
		MediaType            string       `json:"mediaType"`
		VerificationMaterial materialJSON `json:"verificationMaterial"`
		DSSEEnvelope         envelopeJSON `json:"dsseEnvelope"`
	}
	materialJSON struct {
		Certificate               *certificateJSON   `json:"certificate,omitempty"`
		PublicKey                 *publicKeyJSON     `json:"publicKey,omitempty"`
		TlogEntries               []tlogEntryJSON    `json:"tlogEntries"`
		TimestampVerificationData *timestampDataJSON `json:"timestampVerificationData,omitempty"`
	}
	certificateJSON struct {
		RawBytes []byte `json:"rawBytes"`
	}
	publicKeyJSON struct {
		Hint string `json:"hint"`
	}
	tlogEntryJSON struct {
		LogIndex          string              `json:"logIndex"`
		LogID             logIDJSON           `json:"logId"`
		KindVersion       kindVersionJSON     `json:"kindVersion"`
		IntegratedTime    string              `json:"integratedTime"`
		InclusionPromise  *promiseJSON        `json:"inclusionPromise,omitempty"`
		InclusionProof    *inclusionProofJSON `json:"inclusionProof,omitempty"`
		CanonicalizedBody []byte              `json:"canonicalizedBody"`
	}
	logIDJSON struct {
		KeyID []byte `json:"keyId"`
	}
	kindVersionJSON struct {
		Kind    string `json:"kind"`
		Version string `json:"version"`
	}
	promiseJSON struct {
		SignedEntryTimestamp []byte `json:"signedEntryTimestamp"`
	}
	inclusionProofJSON struct {
		LogIndex   string         `json:"logIndex"`
		RootHash   []byte         `json:"rootHash"`
		TreeSize   string         `json:"treeSize"`
		Hashes     [][]byte       `json:"hashes"`
		Checkpoint checkpointJSON `json:"checkpoint"`
	}
	checkpointJSON struct {
		Envelope string `json:"envelope"`
	}
	timestampDataJSON struct {
		RFC3161Timestamps []timestampJSON `json:"rfc3161Timestamps"`
	}
	timestampJSON struct {
		SignedTimestamp []byte `json:"signedTimestamp"`
	}
	envelopeJSON struct {
		Payload     string          `json:"payload"`
		PayloadType string          `json:"payloadType"`
		Signatures  []signatureJSON `json:"signatures"`
	}
	signatureJSON struct {
		Sig string `json:"sig"`
	}
)

// envelope returns the DSSE envelope of statement with sig.
func envelope(statement, sig []byte) envelopeJSON {
	return envelopeJSON{
		Payload:     base64.StdEncoding.EncodeToString(statement),
		PayloadType: PayloadTypeInToto,
		Signatures:  []signatureJSON{{Sig: base64.StdEncoding.EncodeToString(sig)}},
	}
}

// itoa formats a protobuf int64 as its JSON mapping does.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Key file PEM types LoadKeySigner reads: cosign's encrypted key file,
// under its current and its earlier name, and an unencrypted PKCS #8 key.
const (
	pemEncryptedSigstore = "ENCRYPTED SIGSTORE PRIVATE KEY"
	pemEncryptedCosign   = "ENCRYPTED COSIGN PRIVATE KEY"
	pemPKCS8             = "PRIVATE KEY"
)

// KeySigner signs with a long-lived ECDSA P-256 key, as cosign does with
// --key: the bundle names the key by a hint, the base64 SHA-256 of its DER
// public key, and carries no log entry or timestamp, as a key-based
// signature needs none.
type KeySigner struct {
	signer signature.Signer
	hint   string
}

// LoadKeySigner reads the key file at path: cosign's encrypted key file,
// decrypted with password, which must then be set (an empty password is
// cosign's too), or an unencrypted PKCS #8 ECDSA P-256 key. Every error
// matches ErrSigningKey and never quotes the file or the password.
func LoadKeySigner(path string, password []byte, passwordSet bool) (*KeySigner, error) {
	key, err := LoadPrivateKey(path, password, passwordSet)
	if err != nil {
		return nil, err
	}
	return newKeySigner(key)
}

// LoadPrivateKey reads an ECDSA P-256 private key file as LoadKeySigner
// does: cosign's encrypted key with its password, or an unencrypted
// PKCS #8 key. ruralz trust sign reads the offline root's key this way.
func LoadPrivateKey(path string, password []byte, passwordSet bool) (*ecdsa.PrivateKey, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: the key file the user names.
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSigningKey, err)
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%w: %s holds no PEM block", ErrSigningKey, path)
	}
	switch block.Type {
	case pemEncryptedSigstore, pemEncryptedCosign:
		if !passwordSet {
			return nil, fmt.Errorf("%w: %s is an encrypted cosign key: set its password in COSIGN_PASSWORD", ErrSigningKey, path)
		}
	case pemPKCS8:
	default:
		return nil, fmt.Errorf("%w: %s holds a %q block, want cosign's encrypted key or an unencrypted PKCS #8 key", ErrSigningKey, path, block.Type)
	}
	priv, err := cryptoutils.UnmarshalPEMToPrivateKey(data, func(bool) ([]byte, error) { return password, nil })
	if err != nil {
		return nil, fmt.Errorf("%w: %s does not decrypt or parse as a private key", ErrSigningKey, path)
	}
	key, ok := priv.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: %s is no ECDSA P-256 key", ErrSigningKey, path)
	}
	return key, nil
}

// newKeySigner signs with key.
func newKeySigner(key *ecdsa.PrivateKey) (*KeySigner, error) {
	s, err := signature.LoadECDSASignerVerifier(key, crypto.SHA256)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSigningKey, err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSigningKey, err)
	}
	sum := sha256.Sum256(der)
	return &KeySigner{signer: s, hint: base64.StdEncoding.EncodeToString(sum[:])}, nil
}

// PublicKeyPEM returns the key's public half as a PEM PUBLIC KEY block,
// the form a trust policy's keys[] names.
func (k *KeySigner) PublicKeyPEM() ([]byte, error) {
	pub, err := k.signer.PublicKey()
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// Sign implements Signer.
func (k *KeySigner) Sign(_ context.Context, statement []byte) ([]byte, error) {
	sig, err := k.signer.SignMessage(bytes.NewReader(pae(PayloadTypeInToto, statement)))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	b, err := json.Marshal(bundleJSON{
		MediaType:            MediaTypeSigstoreBundle,
		VerificationMaterial: materialJSON{PublicKey: &publicKeyJSON{Hint: k.hint}, TlogEntries: []tlogEntryJSON{}},
		DSSEEnvelope:         envelope(statement, sig),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: encode the bundle: %w", ErrSign, err)
	}
	return b, nil
}
