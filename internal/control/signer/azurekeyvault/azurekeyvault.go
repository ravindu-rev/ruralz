// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package azurekeyvault is the azure-key-vault online-key signer of
// Ruralz Control (docs/architecture/04-control-plane-and-gitops.md
// "Revision signing and verification"), on the Azure SDK's azkeys client
// with azidentity's default credential: environment, workload identity,
// managed identity and the Azure CLI. Open reads the key, which must be an
// EC P-256 key, and pins its version, the newest unless keyVersion names
// one; each signature asks Key Vault for ES256 over the digest and turns
// its raw r and s into the ASN.1 DER form every Ruralz signature takes.
package azurekeyvault

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/asn1"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys"
)

// Config holds the signer.azureKeyVault settings.
type Config struct {
	// VaultURL is the vault's https URL, such as
	// https://name.vault.azure.net.
	VaultURL string
	// KeyName names the key.
	KeyName string
	// KeyVersion pins a version; empty pins the newest at Open.
	KeyVersion string
}

// Deps replace the SDK's defaults, for tests.
type Deps struct {
	// Credential replaces the default Azure credential.
	Credential azcore.TokenCredential
	// Transport replaces the HTTP transport.
	Transport policy.Transporter
	// DisableChallengeResourceVerification lets a vault outside Azure's
	// domains answer the authentication challenge.
	DisableChallengeResourceVerification bool
}

// callTimeout bounds each Key Vault call; coordinate is the length of a
// P-256 coordinate.
const (
	callTimeout = 10 * time.Second
	coordinate  = 32
)

// Signer signs with one version of a Key Vault key.
type Signer struct {
	client  *azkeys.Client
	name    string
	version string
	pub     *ecdsa.PublicKey
}

// Open reads the key and pins its version.
func Open(ctx context.Context, c Config, d Deps) (*Signer, error) {
	u, err := url.Parse(c.VaultURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || c.KeyName == "" {
		return nil, errors.New("signer.azureKeyVault: vaultUrl, an https URL, and keyName are required")
	}
	cred := d.Credential
	if cred == nil {
		if cred, err = azidentity.NewDefaultAzureCredential(nil); err != nil {
			return nil, fmt.Errorf("signer.azureKeyVault: %w", err)
		}
	}
	opts := &azkeys.ClientOptions{DisableChallengeResourceVerification: d.DisableChallengeResourceVerification}
	if d.Transport != nil {
		opts.Transport = d.Transport
	}
	client, err := azkeys.NewClient(c.VaultURL, cred, opts)
	if err != nil {
		return nil, fmt.Errorf("signer.azureKeyVault: %w", err)
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := client.GetKey(cctx, c.KeyName, c.KeyVersion, nil)
	if err != nil {
		return nil, fmt.Errorf("signer.azureKeyVault: key %s: %w", c.KeyName, err)
	}
	k := resp.Key
	if k == nil || k.Kty == nil || (*k.Kty != azkeys.KeyTypeEC && *k.Kty != azkeys.KeyTypeECHSM) || k.Crv == nil || *k.Crv != azkeys.CurveNameP256 || k.KID == nil {
		return nil, fmt.Errorf("signer.azureKeyVault: key %s is not an EC P-256 key", c.KeyName)
	}
	if len(k.X) != coordinate || len(k.Y) != coordinate {
		return nil, fmt.Errorf("signer.azureKeyVault: key %s: P-256 coordinates are %d bytes", c.KeyName, coordinate)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, k.X...), k.Y...))
	if err != nil {
		return nil, fmt.Errorf("signer.azureKeyVault: key %s: %w", c.KeyName, err)
	}
	return &Signer{client: client, name: c.KeyName, version: k.KID.Version(), pub: pub}, nil
}

// Public returns the pinned version's public key.
func (s *Signer) Public() *ecdsa.PublicKey { return s.pub }

// Version returns the pinned key version.
func (s *Signer) Version() string { return s.version }

// SignDigest asks Key Vault to sign digest with ES256.
func (s *Signer) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	alg := azkeys.SignatureAlgorithmES256
	resp, err := s.client.Sign(ctx, s.name, s.version, azkeys.SignParameters{Algorithm: &alg, Value: digest}, nil)
	if err != nil {
		return nil, fmt.Errorf("signer.azureKeyVault: sign: %w", err)
	}
	if resp.KID == nil || resp.KID.Version() != s.version {
		return nil, fmt.Errorf("signer.azureKeyVault: sign: the answer is not of key version %s", s.version)
	}
	if len(resp.Result) != 2*coordinate {
		return nil, fmt.Errorf("signer.azureKeyVault: sign: an ES256 signature of %d bytes", len(resp.Result))
	}
	der, err := asn1.Marshal(struct{ R, S *big.Int }{
		R: new(big.Int).SetBytes(resp.Result[:coordinate]), S: new(big.Int).SetBytes(resp.Result[coordinate:]),
	})
	if err != nil {
		return nil, fmt.Errorf("signer.azureKeyVault: sign: %w", err)
	}
	return der, nil
}
