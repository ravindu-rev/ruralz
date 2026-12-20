// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package vaulttransit is the vault-transit online-key signer of Ruralz
// Control (docs/architecture/04-control-plane-and-gitops.md "Revision
// signing and verification"): Ruralz code on net/http against Vault's
// Transit API, with no SDK, since the Vault API module is MPL-2.0
// (docs/engineering/01-tech-stack-and-libraries.md "Revision signer
// clients"). Open reads the named key, which must be ecdsa-p256, and pins
// its latest version; each signature asks Vault for that version over a
// prehashed SHA-256 digest, ASN.1 encoded. The token file is read again
// for every call, so a token Vault Agent renews takes effect at once.
package vaulttransit

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Config holds the signer.vaultTransit settings.
type Config struct {
	// Address is Vault's https address, such as https://vault:8200: the
	// token never crosses cleartext (TB-3).
	Address string
	// KeyName names the Transit key, an ecdsa-p256 key.
	KeyName string
	// TokenFile holds the Vault token.
	TokenFile string
	// Mount is the Transit engine's mount path; empty is transit.
	Mount string
	// Namespace is the Vault Enterprise namespace, if any.
	Namespace string
	// CAFile holds the CA certificates Vault's TLS certificate chains
	// to; empty uses the system roots.
	CAFile string
}

// callTimeout bounds each Vault call; maxBody bounds each answer.
const (
	callTimeout = 10 * time.Second
	maxBody     = 1 << 20
)

// Signer signs with one version of a Transit key.
type Signer struct {
	c       Config
	client  *http.Client
	base    string
	version int
	pub     *ecdsa.PublicKey
}

// Open reads the key and pins its latest version. client, when non-nil,
// replaces the HTTP client CAFile configures.
func Open(ctx context.Context, c Config, client *http.Client) (*Signer, error) {
	if c.Address == "" || c.KeyName == "" || c.TokenFile == "" {
		return nil, errors.New("signer.vaultTransit: address, keyName and tokenFile are required")
	}
	if c.Mount == "" {
		c.Mount = "transit"
	}
	u, err := url.Parse(c.Address)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("signer.vaultTransit: address %q is not an https URL", c.Address)
	}
	if client == nil {
		client, err = httpClient(c.CAFile)
		if err != nil {
			return nil, err
		}
	}
	s := &Signer{c: c, client: client, base: strings.TrimSuffix(c.Address, "/") + "/v1/" + strings.Trim(c.Mount, "/")}
	var key struct {
		Data struct {
			Type          string `json:"type"`
			LatestVersion int    `json:"latest_version"`
			Keys          map[string]struct {
				PublicKey string `json:"public_key"`
			} `json:"keys"`
		} `json:"data"`
	}
	if err := s.call(ctx, http.MethodGet, "/keys/"+url.PathEscape(c.KeyName), nil, &key); err != nil {
		return nil, err
	}
	if key.Data.Type != "ecdsa-p256" {
		return nil, fmt.Errorf("signer.vaultTransit: key %s is %q, not ecdsa-p256", c.KeyName, key.Data.Type)
	}
	v := key.Data.Keys[strconv.Itoa(key.Data.LatestVersion)]
	pub, err := signed.ParsePublicKeyPEM([]byte(v.PublicKey))
	if err != nil {
		return nil, fmt.Errorf("signer.vaultTransit: key %s version %d: %w", c.KeyName, key.Data.LatestVersion, err)
	}
	s.version, s.pub = key.Data.LatestVersion, pub
	return s, nil
}

// httpClient returns a client trusting caFile, or the system roots.
func httpClient(caFile string) (*http.Client, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) //nolint:gosec // G304: the path process configuration names.
		if err != nil {
			return nil, fmt.Errorf("signer.vaultTransit.caFile: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("signer.vaultTransit.caFile %s holds no PEM certificate", caFile)
		}
		cfg.RootCAs = pool
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, Proxy: http.ProxyFromEnvironment}, Timeout: callTimeout}, nil
}

// Public returns the pinned version's public key.
func (s *Signer) Public() *ecdsa.PublicKey { return s.pub }

// Version returns the pinned key version.
func (s *Signer) Version() int { return s.version }

// SignDigest asks Vault to sign digest with the pinned version.
func (s *Signer) SignDigest(ctx context.Context, digest []byte) ([]byte, error) {
	body, err := json.Marshal(map[string]any{
		"input": base64.StdEncoding.EncodeToString(digest), "prehashed": true, "hash_algorithm": "sha2-256",
		"marshaling_algorithm": "asn1", "key_version": s.version,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			Signature string `json:"signature"`
		} `json:"data"`
	}
	if err := s.call(ctx, http.MethodPost, "/sign/"+url.PathEscape(s.c.KeyName), body, &out); err != nil {
		return nil, err
	}
	prefix := "vault:v" + strconv.Itoa(s.version) + ":"
	enc, ok := strings.CutPrefix(out.Data.Signature, prefix)
	if !ok {
		return nil, fmt.Errorf("signer.vaultTransit: the signature is not of key version %d", s.version)
	}
	sig, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return nil, fmt.Errorf("signer.vaultTransit: the signature: %w", err)
	}
	return sig, nil
}

// call makes one Vault request with the current token and decodes the
// JSON answer into out.
func (s *Signer) call(ctx context.Context, method, path string, body []byte, out any) error {
	token, err := os.ReadFile(s.c.TokenFile)
	if err != nil {
		return fmt.Errorf("signer.vaultTransit.tokenFile: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, rd)
	if err != nil {
		return fmt.Errorf("signer.vaultTransit: %w", err)
	}
	req.Header.Set("X-Vault-Token", strings.TrimSpace(string(token)))
	if s.c.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", s.c.Namespace)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("signer.vaultTransit: %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return fmt.Errorf("signer.vaultTransit: %s %s: %w", method, path, err)
	}
	if len(b) > maxBody {
		return fmt.Errorf("signer.vaultTransit: %s %s: an answer over %d bytes", method, path, maxBody)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Errors []string `json:"errors"`
		}
		_ = json.Unmarshal(b, &e)
		return fmt.Errorf("signer.vaultTransit: %s %s: HTTP %d: %s", method, path, resp.StatusCode, strings.Join(e.Errors, "; "))
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("signer.vaultTransit: %s %s: %w", method, path, err)
	}
	return nil
}
