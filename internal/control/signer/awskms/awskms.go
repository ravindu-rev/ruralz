// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package awskms is the aws-kms online-key signer of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Revision signing and
// verification"), on aws-sdk-go-v2's KMS client with the SDK's default
// credential chain: environment, shared configuration, web identity and
// the instance role. Open reads the key's public half, which must be an
// ECC_NIST_P256 SIGN_VERIFY key; each signature asks KMS for
// ECDSA_SHA_256 over the digest.
package awskms

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Config holds the signer.awsKms settings.
type Config struct {
	// KeyID is the key's ID, ARN or alias.
	KeyID string
	// Region is the key's AWS Region.
	Region string
}

// Deps replace the SDK's defaults, for tests.
type Deps struct {
	// Endpoint replaces the KMS endpoint.
	Endpoint string
	// HTTPClient replaces the SDK's HTTP client.
	HTTPClient *http.Client
	// Credentials replaces the default credential chain.
	Credentials aws.CredentialsProvider
}

// callTimeout bounds each KMS call.
const callTimeout = 10 * time.Second

// Signer signs with one KMS key.
type Signer struct {
	client *kms.Client
	keyID  string
	pub    *ecdsa.PublicKey
}

// Open reads the key.
func Open(ctx context.Context, c Config, d Deps) (*Signer, error) {
	if c.KeyID == "" || c.Region == "" {
		return nil, errors.New("signer.awsKms: keyId and region are required")
	}
	opts := []func(*config.LoadOptions) error{config.WithRegion(c.Region)}
	if d.HTTPClient != nil {
		opts = append(opts, config.WithHTTPClient(d.HTTPClient))
	}
	if d.Credentials != nil {
		opts = append(opts, config.WithCredentialsProvider(d.Credentials))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("signer.awsKms: %w", err)
	}
	client := kms.NewFromConfig(cfg, func(o *kms.Options) {
		if d.Endpoint != "" {
			o.BaseEndpoint = aws.String(d.Endpoint)
		}
	})
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := client.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: aws.String(c.KeyID)})
	if err != nil {
		return nil, fmt.Errorf("signer.awsKms: key %s: %w", c.KeyID, err)
	}
	if out.KeySpec != types.KeySpecEccNistP256 || out.KeyUsage != types.KeyUsageTypeSignVerify {
		return nil, fmt.Errorf("signer.awsKms: key %s is a %s %s key, not an ECC_NIST_P256 SIGN_VERIFY key", c.KeyID, out.KeySpec, out.KeyUsage)
	}
	pub, err := signed.ParsePublicKey(out.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("signer.awsKms: key %s: %w", c.KeyID, err)
	}
	return &Signer{client: client, keyID: c.KeyID, pub: pub}, nil
}

// Public returns the key's public half.
func (s *Signer) Public() *ecdsa.PublicKey { return s.pub }

// SignDigest asks KMS to sign digest.
func (s *Signer) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	out, err := s.client.Sign(ctx, &kms.SignInput{
		KeyId: aws.String(s.keyID), Message: digest,
		MessageType: types.MessageTypeDigest, SigningAlgorithm: types.SigningAlgorithmSpecEcdsaSha256,
	})
	if err != nil {
		return nil, fmt.Errorf("signer.awsKms: sign: %w", err)
	}
	return out.Signature, nil
}
