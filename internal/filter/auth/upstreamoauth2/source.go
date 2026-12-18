// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamoauth2

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

// source obtains the tokens of one Policy's fetch parameters: the
// upstreamcred.Source of its entry in the upstream credential registry.
type source struct {
	key settings
	// form is the client credentials request body; client the
	// destination-bound client of the grant's endpoint, the tokenUrl
	// origin or the metadata server; iam the one of the IAM Service
	// Account Credentials API, set when token-exchange impersonates.
	form   string
	client *http.Client
	iam    *http.Client
	// metadataURL and iamURL are the addresses of the metadata server and
	// of the IAM Service Account Credentials API.
	metadataURL, iamURL string
}

var _ upstreamcred.Source = (*source)(nil)

// newSource returns the source of s with its request body and its
// clients: each bound to one origin, following no redirect and capped at
// MaxResponseBytes. The tokenUrl client is bound to the tokenUrl origin,
// the only destination of clientSecret and subjectToken; the
// metadata-server client to the metadata server's address, the one origin
// it fetches over cleartext HTTP; the impersonation client to the IAM
// Service Account Credentials API. The clients have no deadline of their
// own: the fetch context bounds each fetch by the timeout, and as the only
// end of an exchange it is the one a failure is checked against. A
// connect, which the transport runs apart from the request context, is
// bounded by the timeout as well, and at most by egress.DefaultDialTimeout.
func (fa Factory) newSource(s settings) *source {
	src := &source{key: s, metadataURL: fa.metadataURL, iamURL: fa.iamURL}
	if src.metadataURL == "" {
		src.metadataURL = MetadataServerURL
	}
	if src.iamURL == "" {
		src.iamURL = IAMCredentialsURL
	}
	switch s.grant {
	case grantClientCredentials:
		form := url.Values{"grant_type": {grantTypeClientCredentials}}
		if s.scope != "" {
			form.Set("scope", s.scope)
		}
		src.form = form.Encode()
		src.client = fa.client(s, s.origin, false)
	case grantMetadataServer:
		src.client = fa.client(s, originOf(src.metadataURL), true)
	case grantTokenExchange:
		src.client = fa.client(s, s.origin, false)
		if s.serviceAccount != "" {
			src.iam = fa.client(s, originOf(src.iamURL), false)
		}
	default:
		src.client = fa.client(s, s.origin, false)
	}
	return src
}

// client returns a guarded client for the fetches of s, bound to the
// origin destination (egress.ClientOptions.Destination); cleartext lets
// it fetch that origin over http, for the metadata server.
func (fa Factory) client(s settings, destination string, cleartext bool) *http.Client {
	cfg := fa.TLS
	if cfg == nil {
		cfg = tlsconf.IdentityProvider()
	}
	c := fa.Guard.Client(egress.ClientOptions{
		TLS:          cfg,
		Destination:  destination,
		Cleartext:    cleartext,
		DialTimeout:  min(s.timeout, egress.DefaultDialTimeout),
		MaxBodyBytes: MaxResponseBytes,
	})
	if fa.wrapClient != nil {
		c = fa.wrapClient(c)
	}
	return c
}

// originOf returns the origin of a fixed endpoint URL (egress.Origin); an
// unparsable one is its own text, which matches no request.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return egress.Origin(u)
}

// Fetch implements upstreamcred.Source: it runs the grant with the
// secret table secrets; the token's lifetime starts at start. The
// credential's Value is the *token.
func (src *source) Fetch(ctx context.Context, secrets secret.Store, start time.Time) (upstreamcred.Credential, error) {
	tok, err := src.grant(ctx, secrets, start)
	if err != nil {
		return upstreamcred.Credential{}, err
	}
	return upstreamcred.Credential{Value: tok, Obtained: tok.obtained, Expires: tok.expires}, nil
}

// CloseIdleConnections implements upstreamcred.Source.
func (src *source) CloseIdleConnections() {
	src.client.CloseIdleConnections()
	if src.iam != nil {
		src.iam.CloseIdleConnections()
	}
}
