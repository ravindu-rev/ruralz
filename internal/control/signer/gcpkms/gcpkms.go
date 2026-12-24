// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package gcpkms is the gcp-kms online-key signer of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification"), on Cloud KMS's REST client. Open reads the key
// version's public half, which must be EC_SIGN_P256_SHA256, checking its
// CRC32C; each signature sends the digest with its CRC32C, and Open and
// SignDigest refuse an answer whose checksums do not hold, as Cloud KMS
// asks clients to verify. Credentials come from a service account key
// file, or else from Application Default Credentials.
package gcpkms

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"hash/crc32"
	"net/http"
	"time"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Config holds the signer.gcpKms settings.
type Config struct {
	// KeyVersion is the key version's resource name,
	// projects/P/locations/L/keyRings/R/cryptoKeys/K/cryptoKeyVersions/V.
	KeyVersion string
	// CredentialsFile holds a service account key; empty uses
	// Application Default Credentials.
	CredentialsFile string
}

// Deps replace the client's defaults, for tests.
type Deps struct {
	// Endpoint replaces the Cloud KMS endpoint.
	Endpoint string
	// HTTPClient replaces the authenticated HTTP client, and turns
	// authentication off.
	HTTPClient *http.Client
}

// callTimeout bounds each Cloud KMS call.
const callTimeout = 10 * time.Second

// Signer signs with one key version.
type Signer struct {
	client  *kms.KeyManagementClient
	version string
	pub     *ecdsa.PublicKey
}

// crc returns the Castagnoli CRC32C of b.
func crc(b []byte) int64 { return int64(crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli))) }

// Open reads the key version.
func Open(ctx context.Context, c Config, d Deps) (*Signer, error) {
	if c.KeyVersion == "" {
		return nil, errors.New("signer.gcpKms: keyVersion is required")
	}
	var opts []option.ClientOption
	if c.CredentialsFile != "" {
		opts = append(opts, option.WithAuthCredentialsFile(option.ServiceAccount, c.CredentialsFile))
	}
	if d.Endpoint != "" {
		opts = append(opts, option.WithEndpoint(d.Endpoint))
	}
	if d.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(d.HTTPClient), option.WithoutAuthentication())
	}
	client, err := kms.NewKeyManagementRESTClient(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("signer.gcpKms: %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	pk, err := client.GetPublicKey(cctx, &kmspb.GetPublicKeyRequest{Name: c.KeyVersion})
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("signer.gcpKms: key version %s: %w", c.KeyVersion, err)
	}
	if pk.GetAlgorithm() != kmspb.CryptoKeyVersion_EC_SIGN_P256_SHA256 {
		_ = client.Close()
		return nil, fmt.Errorf("signer.gcpKms: key version %s is %s, not EC_SIGN_P256_SHA256", c.KeyVersion, pk.GetAlgorithm())
	}
	if pk.GetPemCrc32C() == nil || pk.GetPemCrc32C().GetValue() != crc([]byte(pk.GetPem())) {
		_ = client.Close()
		return nil, fmt.Errorf("signer.gcpKms: key version %s: the public key's CRC32C does not hold", c.KeyVersion)
	}
	pub, err := signed.ParsePublicKeyPEM([]byte(pk.GetPem()))
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("signer.gcpKms: key version %s: %w", c.KeyVersion, err)
	}
	return &Signer{client: client, version: c.KeyVersion, pub: pub}, nil
}

// Public returns the key version's public half.
func (s *Signer) Public() *ecdsa.PublicKey { return s.pub }

// SignDigest asks Cloud KMS to sign digest.
func (s *Signer) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := s.client.AsymmetricSign(ctx, &kmspb.AsymmetricSignRequest{
		Name:         s.version,
		Digest:       &kmspb.Digest{Digest: &kmspb.Digest_Sha256{Sha256: digest}},
		DigestCrc32C: wrapperspb.Int64(crc(digest)),
	})
	if err != nil {
		return nil, fmt.Errorf("signer.gcpKms: sign: %w", err)
	}
	if !out.GetVerifiedDigestCrc32C() || out.GetName() != s.version ||
		out.GetSignatureCrc32C() == nil || out.GetSignatureCrc32C().GetValue() != crc(out.GetSignature()) {
		return nil, errors.New("signer.gcpKms: sign: the answer's checksums do not hold")
	}
	return out.GetSignature(), nil
}

// Close releases the client.
func (s *Signer) Close() error { return s.client.Close() }
