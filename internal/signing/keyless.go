// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package signing

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/sigstore/sigstore-go/pkg/root"
)

// Keyless signing (docs/reference/01-cli-and-api-surface.md "Bundle verbs
// in detail"; docs/engineering/01-tech-stack-and-libraries.md "Library
// catalog"): an OIDC identity token, from SIGSTORE_ID_TOKEN or GitHub
// Actions, buys a short-lived certificate from Fulcio for an ephemeral
// ECDSA P-256 key, which signs the statement's DSSE envelope; each Rekor v1
// log the signing configuration selects records the envelope as a dsse
// 0.0.1 entry, whose signed entry timestamp and inclusion proof the bundle
// carries; and each timestamp authority it selects timestamps the
// signature. Ruralz's own clients on net/http make every call, each within
// SignatureTimeout and reading at most MaxSignatureBytes, so no binary
// links sigstore-go's pkg/sign or rekor's client. Rekor v1, which the
// public-good instance's signing configuration names, and not Rekor v2,
// because sigstore-go v1.3, the verifier, accepts only hashedrekord entries
// from Rekor v2 and a signature is a DSSE envelope.

// Errors of keyless signing.
var (
	// ErrNoToken reports that no OIDC token source is available.
	ErrNoToken = errors.New("no OIDC token for keyless signing: set " + EnvSigstoreIDToken + ", or sign in GitHub Actions with the id-token: write permission")
	// ErrSigningConfig reports a signing configuration that cannot be used.
	ErrSigningConfig = errors.New("signing configuration")
	// ErrSigstoreService reports a Sigstore service call that failed.
	ErrSigstoreService = errors.New("sigstore service")
)

// Environment of the OIDC token sources.
const (
	// EnvSigstoreIDToken holds an OIDC identity token for keyless signing;
	// GitLab CI's id_tokens keyword provides one under this name.
	EnvSigstoreIDToken = "SIGSTORE_ID_TOKEN" //nolint:gosec // G101: an environment variable's name, not a credential
	envActionsTokenURL = "ACTIONS_ID_TOKEN_REQUEST_URL"
	envActionsToken    = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"
	// tokenAudience is the audience Fulcio accepts.
	tokenAudience = "sigstore"
)

// TokenSource returns an OIDC identity token.
type TokenSource func(ctx context.Context) (string, error)

// AmbientToken returns the token source of the environment lookup reads:
// the token in SIGSTORE_ID_TOKEN, else one GitHub Actions issues for
// audience sigstore through its token request URL, else ErrNoToken.
func AmbientToken(lookup func(string) (string, bool), client *http.Client) TokenSource {
	return func(ctx context.Context) (string, error) {
		if tok, ok := lookup(EnvSigstoreIDToken); ok && tok != "" {
			return tok, nil
		}
		reqURL, okURL := lookup(envActionsTokenURL)
		reqToken, okToken := lookup(envActionsToken)
		if !okURL || !okToken || reqURL == "" || reqToken == "" {
			return "", ErrNoToken
		}
		u, err := url.Parse(reqURL)
		if err != nil || u.Scheme != "https" && u.Scheme != "http" {
			return "", fmt.Errorf("%w: %s is no URL", ErrSigstoreService, envActionsTokenURL)
		}
		q := u.Query()
		q.Set("audience", tokenAudience)
		u.RawQuery = q.Encode()
		var out struct {
			Value string `json:"value"`
		}
		if err := call(ctx, client, http.MethodGet, u.String(), "", nil, map[string]string{"Authorization": "bearer " + reqToken, "Accept": "application/json"}, http.StatusOK, &out); err != nil {
			return "", fmt.Errorf("the GitHub Actions token service: %w", err)
		}
		if out.Value == "" {
			return "", fmt.Errorf("%w: GitHub Actions answered no token", ErrSigstoreService)
		}
		return out.Value, nil
	}
}

// tokenSubject returns the identity a token's proof of possession signs:
// its email claim, else its subject, as Fulcio checks it. The token is not
// verified here; Fulcio verifies it.
func tokenSubject(token string) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("%w: the OIDC token is no JWT", ErrSign)
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return "", fmt.Errorf("%w: the OIDC token's claims do not decode", ErrSign)
	}
	var claims struct {
		Email string `json:"email"`
		Sub   string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("%w: the OIDC token's claims are no JSON object", ErrSign)
	}
	switch {
	case claims.Email != "":
		return claims.Email, nil
	case claims.Sub != "":
		return claims.Sub, nil
	default:
		return "", fmt.Errorf("%w: the OIDC token names no subject", ErrSign)
	}
}

// call makes one Sigstore service request within SignatureTimeout and
// decodes its answer, at most MaxSignatureBytes, into out: JSON, or the
// raw bytes when out is a *[]byte. A status other than want fails with the
// start of the answer's text.
func call(ctx context.Context, client *http.Client, method, target, contentType string, body []byte, header map[string]string, want int, out any) error {
	ctx, cancel := context.WithTimeout(ctx, SignatureTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSigstoreService, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSigstoreService, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxSignatureBytes+1))
	if err != nil {
		return fmt.Errorf("%w: %s %s: %w", ErrSigstoreService, method, redactURL(target), err)
	}
	if int64(len(data)) > MaxSignatureBytes {
		return fmt.Errorf("%w: %s %s answered more than %d bytes", ErrSigstoreService, method, redactURL(target), MaxSignatureBytes)
	}
	if resp.StatusCode != want {
		return fmt.Errorf("%w: %s %s answered %d: %s", ErrSigstoreService, method, redactURL(target), resp.StatusCode, clipText(data))
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = data
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: %s %s answered no JSON of the expected form", ErrSigstoreService, method, redactURL(target))
	}
	return nil
}

// redactURL drops a URL's query, which may carry a token, from a message.
func redactURL(s string) string {
	if u, err := url.Parse(s); err == nil {
		u.RawQuery, u.User = "", nil
		return u.String()
	}
	return "the service"
}

// clipText returns at most 200 bytes of a service's answer, valid UTF-8.
func clipText(b []byte) string {
	const limit = 200
	if len(b) > limit {
		b = b[:limit]
	}
	return strings.ToValidUTF8(string(b), "?")
}

// FulcioClient requests short-lived code-signing certificates from a
// Fulcio certificate authority's v2 API.
type FulcioClient struct {
	URL  string
	HTTP *http.Client
}

// SigningCert returns the certificate chain, leaf first, that Fulcio
// issues for key's public half to the identity of token, proving
// possession of key by signing the token's subject.
func (c *FulcioClient) SigningCert(ctx context.Context, token string, key *ecdsa.PrivateKey) ([]*x509.Certificate, error) {
	subject, err := tokenSubject(token)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(subject))
	pop, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	var req struct {
		Credentials struct {
			OIDCIdentityToken string `json:"oidcIdentityToken"`
		} `json:"credentials"`
		PublicKeyRequest struct {
			PublicKey struct {
				Algorithm string `json:"algorithm"`
				Content   string `json:"content"`
			} `json:"publicKey"`
			ProofOfPossession []byte `json:"proofOfPossession"`
		} `json:"publicKeyRequest"`
	}
	req.Credentials.OIDCIdentityToken = token
	req.PublicKeyRequest.PublicKey.Algorithm = "ECDSA"
	req.PublicKeyRequest.PublicKey.Content = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	req.PublicKeyRequest.ProofOfPossession = pop
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	type chainJSON struct {
		Certificates []string `json:"certificates"`
	}
	var resp struct {
		Embedded *struct {
			Chain chainJSON `json:"chain"`
		} `json:"signedCertificateEmbeddedSct"`
		Detached *struct {
			Chain chainJSON `json:"chain"`
		} `json:"signedCertificateDetachedSct"`
	}
	if err := call(ctx, c.HTTP, http.MethodPost, strings.TrimRight(c.URL, "/")+"/api/v2/signingCert", "application/json", body, map[string]string{"Accept": "application/json"}, http.StatusCreated, &resp); err != nil {
		return nil, fmt.Errorf("the Fulcio certificate authority: %w", err)
	}
	var pems []string
	switch {
	case resp.Embedded != nil:
		pems = resp.Embedded.Chain.Certificates
	case resp.Detached != nil:
		pems = resp.Detached.Chain.Certificates
	}
	if len(pems) == 0 {
		return nil, fmt.Errorf("%w: Fulcio answered no certificate chain", ErrSigstoreService)
	}
	chain := make([]*x509.Certificate, 0, len(pems))
	for _, p := range pems {
		block, _ := pem.Decode([]byte(p))
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%w: Fulcio answered a chain entry that is no PEM certificate", ErrSigstoreService)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: Fulcio answered a certificate that does not parse", ErrSigstoreService)
		}
		chain = append(chain, cert)
	}
	if leaf, ok := chain[0].PublicKey.(*ecdsa.PublicKey); !ok || !leaf.Equal(&key.PublicKey) {
		return nil, fmt.Errorf("%w: Fulcio's certificate is not for the signing key", ErrSigstoreService)
	}
	return chain, nil
}

// RekorClient adds entries to a Rekor v1 transparency log.
type RekorClient struct {
	URL  string
	HTTP *http.Client
}

// rekorKind and rekorVersion are the entry type a signature's log entry
// has: a DSSE envelope.
const (
	rekorKind    = "dsse"
	rekorVersion = "0.0.1"
)

// AddDSSE logs env, a DSSE envelope's JSON, whose signature cert's key
// made, as a dsse 0.0.1 entry and returns the entry as the bundle carries
// it: the canonicalized body, the log ID, index and integrated time, the
// signed entry timestamp and the inclusion proof with its checkpoint.
func (c *RekorClient) AddDSSE(ctx context.Context, env []byte, cert *x509.Certificate) (tlogEntryJSON, error) {
	var req struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Spec       struct {
			ProposedContent struct {
				Envelope  string   `json:"envelope"`
				Verifiers [][]byte `json:"verifiers"`
			} `json:"proposedContent"`
		} `json:"spec"`
	}
	req.APIVersion, req.Kind = rekorVersion, rekorKind
	req.Spec.ProposedContent.Envelope = string(env)
	req.Spec.ProposedContent.Verifiers = [][]byte{pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})}
	body, err := json.Marshal(req)
	if err != nil {
		return tlogEntryJSON{}, fmt.Errorf("%w: %w", ErrSign, err)
	}
	var resp map[string]struct {
		Body           string `json:"body"`
		IntegratedTime *int64 `json:"integratedTime"`
		LogID          string `json:"logID"`
		LogIndex       *int64 `json:"logIndex"`
		Verification   *struct {
			InclusionProof *struct {
				Checkpoint string   `json:"checkpoint"`
				Hashes     []string `json:"hashes"`
				LogIndex   *int64   `json:"logIndex"`
				RootHash   string   `json:"rootHash"`
				TreeSize   *int64   `json:"treeSize"`
			} `json:"inclusionProof"`
			SignedEntryTimestamp []byte `json:"signedEntryTimestamp"`
		} `json:"verification"`
	}
	if err := call(ctx, c.HTTP, http.MethodPost, strings.TrimRight(c.URL, "/")+"/api/v1/log/entries", "application/json", body, map[string]string{"Accept": "application/json"}, http.StatusCreated, &resp); err != nil {
		return tlogEntryJSON{}, fmt.Errorf("the Rekor log: %w", err)
	}
	if len(resp) != 1 {
		return tlogEntryJSON{}, fmt.Errorf("%w: Rekor answered %d entries, want 1", ErrSigstoreService, len(resp))
	}
	bad := func(what string) error { return fmt.Errorf("%w: Rekor's entry %s", ErrSigstoreService, what) }
	for _, e := range resp {
		v := e.Verification
		if e.IntegratedTime == nil || e.LogIndex == nil || v == nil || len(v.SignedEntryTimestamp) == 0 || v.InclusionProof == nil ||
			v.InclusionProof.LogIndex == nil || v.InclusionProof.TreeSize == nil || v.InclusionProof.Checkpoint == "" {
			return tlogEntryJSON{}, bad("lacks its time, index, signed entry timestamp or inclusion proof")
		}
		canonical, err := base64.StdEncoding.DecodeString(e.Body)
		if err != nil {
			return tlogEntryJSON{}, bad("body is no base64")
		}
		var kind struct {
			APIVersion string `json:"apiVersion"`
			Kind       string `json:"kind"`
		}
		if json.Unmarshal(canonical, &kind) != nil || kind.Kind != rekorKind || kind.APIVersion != rekorVersion {
			return tlogEntryJSON{}, bad("body is no dsse 0.0.1 entry")
		}
		logID, err := hex.DecodeString(e.LogID)
		if err != nil || len(logID) != sha256.Size {
			return tlogEntryJSON{}, bad("log ID is no SHA-256 in hexadecimal")
		}
		rootHash, err := hex.DecodeString(v.InclusionProof.RootHash)
		if err != nil || len(rootHash) != sha256.Size {
			return tlogEntryJSON{}, bad("root hash is no SHA-256 in hexadecimal")
		}
		hashes := make([][]byte, 0, len(v.InclusionProof.Hashes))
		for _, h := range v.InclusionProof.Hashes {
			b, err := hex.DecodeString(h)
			if err != nil || len(b) != sha256.Size {
				return tlogEntryJSON{}, bad("inclusion proof holds a hash that is no SHA-256 in hexadecimal")
			}
			hashes = append(hashes, b)
		}
		return tlogEntryJSON{
			LogIndex:         itoa(*e.LogIndex),
			LogID:            logIDJSON{KeyID: logID},
			KindVersion:      kindVersionJSON{Kind: rekorKind, Version: rekorVersion},
			IntegratedTime:   itoa(*e.IntegratedTime),
			InclusionPromise: &promiseJSON{SignedEntryTimestamp: v.SignedEntryTimestamp},
			InclusionProof: &inclusionProofJSON{
				LogIndex: itoa(*v.InclusionProof.LogIndex), RootHash: rootHash, TreeSize: itoa(*v.InclusionProof.TreeSize),
				Hashes: hashes, Checkpoint: checkpointJSON{Envelope: v.InclusionProof.Checkpoint},
			},
			CanonicalizedBody: canonical,
		}, nil
	}
	return tlogEntryJSON{}, bad("is missing")
}

// TSAClient requests RFC 3161 timestamps from a timestamp authority.
type TSAClient struct {
	URL  string
	HTTP *http.Client
}

// oidSHA256 is the SHA-256 algorithm identifier.
var oidSHA256 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}

// Timestamp returns the authority's TimeStampResp, DER, over the SHA-256
// of sig, with a random nonce and the authority's certificates requested.
// An answer that is not DER (checkDER), or whose status grants no
// timestamp, fails.
func (c *TSAClient) Timestamp(ctx context.Context, sig []byte) ([]byte, error) {
	digest := sha256.Sum256(sig)
	nonce, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 63))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	req, err := asn1.Marshal(struct {
		Version        int
		MessageImprint struct {
			HashAlgorithm pkix.AlgorithmIdentifier
			HashedMessage []byte
		}
		Nonce   *big.Int
		CertReq bool `asn1:"optional"`
	}{
		Version: 1,
		MessageImprint: struct {
			HashAlgorithm pkix.AlgorithmIdentifier
			HashedMessage []byte
		}{HashAlgorithm: pkix.AlgorithmIdentifier{Algorithm: oidSHA256, Parameters: asn1.NullRawValue}, HashedMessage: digest[:]},
		Nonce:   nonce,
		CertReq: true,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	var resp []byte
	if err := call(ctx, c.HTTP, http.MethodPost, c.URL, "application/timestamp-query", req, map[string]string{"Accept": "application/timestamp-reply"}, http.StatusOK, &resp); err != nil {
		return nil, fmt.Errorf("the timestamp authority: %w", err)
	}
	if err := checkDER(resp); err != nil {
		return nil, fmt.Errorf("%w: the timestamp authority's answer is not DER: %w", ErrSigstoreService, err)
	}
	var outer struct {
		Status asn1.RawValue
		Token  asn1.RawValue `asn1:"optional"`
	}
	if rest, err := asn1.Unmarshal(resp, &outer); err != nil || len(rest) > 0 {
		return nil, fmt.Errorf("%w: the timestamp authority answered no TimeStampResp", ErrSigstoreService)
	}
	var status struct {
		Status int
		Rest   asn1.RawValue `asn1:"optional"`
	}
	if _, err := asn1.Unmarshal(outer.Status.FullBytes, &status); err != nil {
		return nil, fmt.Errorf("%w: the timestamp authority's status does not parse", ErrSigstoreService)
	}
	// PKIStatus: granted (0) or grantedWithMods (1).
	if status.Status != 0 && status.Status != 1 || len(outer.Token.FullBytes) == 0 {
		return nil, fmt.Errorf("%w: the timestamp authority granted no timestamp (status %d)", ErrSigstoreService, status.Status)
	}
	return resp, nil
}

// publicGoodSigningConfig is the signing configuration of Sigstore's
// public-good instance, as its TUF repository published it
// (github.com/sigstore/root-signing, targets/signing_config.v0.2.json):
// the services keyless signing uses without --signing-config.
//
//go:embed publicgood_signing_config.json
var publicGoodSigningConfig []byte

// PublicGoodSigningConfig returns the public-good instance's signing
// configuration.
func PublicGoodSigningConfig() []byte { return bytes.Clone(publicGoodSigningConfig) }

// Services are the Sigstore services keyless signing calls.
type Services struct {
	// Fulcio is the certificate authority's URL.
	Fulcio string
	// Rekor are the Rekor v1 logs' URLs, each recording the signature.
	Rekor []string
	// TSA are the timestamp authorities' URLs, each timestamping it.
	TSA []string
}

// ParseSigningConfig reads data, a Sigstore signing configuration in its
// v0.2 JSON form, and selects the services valid at now: a Fulcio
// certificate authority of API version 1, the Rekor logs of API version 1
// its rekorTlogConfig selects, since Ruralz logs to Rekor v1, and the
// timestamp authorities its tsaConfig selects, if any. Every error matches
// ErrSigningConfig.
func ParseSigningConfig(data []byte, now time.Time) (Services, error) {
	sc, err := root.NewSigningConfigFromJSON(data)
	if err != nil {
		return Services{}, fmt.Errorf("%w: %w", ErrSigningConfig, err)
	}
	ca, err := root.SelectService(sc.FulcioCertificateAuthorityURLs(), []uint32{1}, now)
	if err != nil {
		return Services{}, fmt.Errorf("%w: no Fulcio certificate authority of API version 1 is valid now: %w", ErrSigningConfig, err)
	}
	logs, err := root.SelectServices(sc.RekorLogURLs(), sc.RekorLogURLsConfig(), []uint32{1}, now)
	if err != nil || len(logs) == 0 {
		return Services{}, fmt.Errorf("%w: no Rekor log of API version 1 is valid now; Ruralz logs keyless signatures to Rekor v1", ErrSigningConfig)
	}
	svc := Services{Fulcio: ca.URL}
	for _, l := range logs {
		svc.Rekor = append(svc.Rekor, l.URL)
	}
	if tsas := sc.TimestampAuthorityURLs(); len(tsas) > 0 {
		selected, err := root.SelectServices(tsas, sc.TimestampAuthorityURLsConfig(), []uint32{1}, now)
		if err != nil {
			return Services{}, fmt.Errorf("%w: timestamp authorities: %w", ErrSigningConfig, err)
		}
		for _, t := range selected {
			svc.TSA = append(svc.TSA, t.URL)
		}
	}
	return svc, nil
}

// KeylessSigner signs keyless: a fresh ECDSA P-256 key for each signature,
// certified by Fulcio for the token's identity, the envelope recorded in
// every Rekor log and the signature timestamped by every authority of the
// services.
type KeylessSigner struct {
	svc   Services
	token TokenSource
	http  *http.Client
}

// NewKeylessSigner returns a signer on svc, with token's identity, calling
// the services through client.
func NewKeylessSigner(svc Services, token TokenSource, client *http.Client) *KeylessSigner {
	return &KeylessSigner{svc: svc, token: token, http: client}
}

// Sign implements Signer: the bundle carries the leaf certificate, the log
// entries and the timestamps beside the envelope.
func (s *KeylessSigner) Sign(ctx context.Context, statement []byte) ([]byte, error) {
	token, err := s.token(ctx)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	chain, err := (&FulcioClient{URL: s.svc.Fulcio, HTTP: s.http}).SigningCert(ctx, token, key)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(pae(PayloadTypeInToto, statement))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	env := envelope(statement, sig)
	envJSON, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSign, err)
	}
	material := materialJSON{Certificate: &certificateJSON{RawBytes: chain[0].Raw}}
	for _, u := range s.svc.Rekor {
		e, err := (&RekorClient{URL: u, HTTP: s.http}).AddDSSE(ctx, envJSON, chain[0])
		if err != nil {
			return nil, err
		}
		material.TlogEntries = append(material.TlogEntries, e)
	}
	if len(s.svc.TSA) > 0 {
		material.TimestampVerificationData = &timestampDataJSON{}
		for _, u := range s.svc.TSA {
			ts, err := (&TSAClient{URL: u, HTTP: s.http}).Timestamp(ctx, sig)
			if err != nil {
				return nil, err
			}
			material.TimestampVerificationData.RFC3161Timestamps = append(material.TimestampVerificationData.RFC3161Timestamps, timestampJSON{SignedTimestamp: ts})
		}
	}
	b, err := json.Marshal(bundleJSON{MediaType: MediaTypeSigstoreBundle, VerificationMaterial: material, DSSEEnvelope: env})
	if err != nil {
		return nil, fmt.Errorf("%w: encode the bundle: %w", ErrSign, err)
	}
	return b, nil
}
