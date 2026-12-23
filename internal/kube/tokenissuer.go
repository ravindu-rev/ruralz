// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package kube

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"k8s.io/client-go/rest"
)

// tokenKeysPath is where an API server serves the key set of its service
// account tokens, whatever jwks_uri its discovery document names.
const tokenKeysPath = "/openid/v1/jwks" //nolint:gosec // G101: a path of the API server.

// TokenIssuer is the client's cluster as the issuer of service account
// tokens (package documentation "Token issuer").
type TokenIssuer struct {
	tokenFile string
	keysURL   string
	client    *http.Client
}

// TokenIssuer returns the issuer of the service account tokens of the
// client's cluster.
func (c *Client) TokenIssuer() (*TokenIssuer, error) {
	hc, err := rest.HTTPClientFor(c.cfg)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	return &TokenIssuer{
		tokenFile: c.cfg.BearerTokenFile,
		keysURL:   c.cfg.Host + tokenKeysPath,
		client: &http.Client{
			Transport:     hc.Transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Issuer returns the issuer the client's own service account token names,
// which signs every token of its cluster. The token is not verified: the
// kubelet projected it.
func (i *TokenIssuer) Issuer() (string, error) {
	raw, err := os.ReadFile(i.tokenFile)
	if err != nil {
		return "", fmt.Errorf("kube: service account token: %w", err)
	}
	parts := strings.Split(strings.TrimSpace(string(raw)), ".")
	if len(parts) != 3 {
		return "", errors.New("kube: the service account token is not a JSON Web Token")
	}
	// The token's own text stays out of every error.
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("kube: the service account token's claims are not base64url")
	}
	var claims struct {
		Issuer string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Issuer == "" {
		return "", errors.New("kube: the service account token names no issuer")
	}
	return claims.Issuer, nil
}

// Keys asks the API server for the key set that verifies its service
// account tokens, as the client's service account, which the ClusterRole
// system:service-account-issuer-discovery lets read it by default. A
// redirect is returned as it is; the body reads at most MaxBodyBytes, and
// the caller closes it.
func (i *TokenIssuer) Keys(ctx context.Context) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, i.keysURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("kube: %w", err)
	}
	return i.client.Do(req)
}
