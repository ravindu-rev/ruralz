// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package credential puts the credentials of an AIProvider on the attempts
// a Node sends it (docs/architecture/06-ai-llm-gateway.md "Credentials and
// trust boundaries").
//
// Factory.Build makes one Credential per AIProvider of a Revision, which
// the snapshot holds and closes. Credential.Attach runs for every attempt,
// retries included, at the place of the transport-time signing hook
// (docs/architecture/08-security-and-identity.md "Upstream
// authentication"): after the last onUpstreamRequest Filter or Plugin and
// after the body has its provider's form, as the last step before the round
// trip. What it attaches is what the provider's credentials hold:
//
//   - apiKey: the key, in the header field its dialect takes it in
//     (provider.KeyHeader). It is read from the Revision's secret table at
//     every attempt and trimmed of surrounding white space, as a key file
//     ends with a newline, so a rotated key goes out from the next attempt
//     on, without a Rollout;
//   - sigv4: an AWS Signature Version 4 signature for the service bedrock
//     over the request as it is sent, its body included, through the signer
//     and the credential sources of auth.upstream-sigv4;
//   - oauth2: an access token as Authorization: Bearer, from the token
//     source of auth.upstream-oauth2 with its refresh, retries and limits;
//   - none, which only an ollama server does without: nothing.
//
// # What reaches a provider
//
// Attach first takes every credential off the request that something else
// put there: a client's, whichever provider it is meant for, a cookie, user
// information in the URL, and the trailer fields, which would follow the
// body past this check. A provider therefore sees one credential, the
// Node's. Query parameters are not its concern: the edits of native
// passthrough keep only those the API's row allows
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough").
//
// The credential goes to the origin of the provider's base URL and to no
// other host: Attach refuses a request with another scheme, host or port,
// and one whose Host field names another host. It cannot see where a client
// goes next, so the caller sends the request through an http.RoundTripper,
// or through a client that follows no redirect.
//
// Once Attach has returned, the request holds the credential in clear and
// may be signed, so the caller neither changes nor logs it, and copies it to
// no tap and no mirror. The package itself logs nothing; the registry of the
// token sources logs a failed fetch with a fixed text.
//
// # Failures
//
// Attach fails with RZ-AUTH-020 for a credential the Node cannot obtain or
// a request it may not go on, and the request is not to be sent. It is the
// failure of the attempt, not of the request: a provider credential failure,
// after which Provider Fallback tries the next candidate
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback"). An attempt
// that ends while it waits for a token fails the same way, with the cause of
// its context in the error's chain. No error holds a secret.
package credential

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/ai/provider"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamoauth2"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The codes of this package.
const (
	// CodeNotObtained is a credential that Attach cannot obtain, or a
	// request it must not go on.
	CodeNotObtained = "RZ-AUTH-020"
	// CodeConfig is an AIProvider that validation refuses, CodeURL one whose
	// baseUrl is not https, CodeUnresolved a secret the Revision's secret
	// table does not hold.
	CodeConfig     = "RZ-CFG-005"
	CodeURL        = "RZ-CFG-058"
	CodeUnresolved = "RZ-CFG-026"
)

// Failures of Attach; none holds a secret.
var (
	// ErrOrigin is a request for another host than that of the provider's
	// base URL.
	ErrOrigin = errors.New("the request does not go to the origin of the provider's base URL")
	errGone   = errors.New("credentials.apiKey has no resolved value")
)

// Factory builds the Credentials of a Node's AIProviders. Its fields are
// those the Factories of the auth.upstream-* Policies have, and the
// Registry is the same one, so all tokens of a Node are refreshed in one
// place.
type Factory struct {
	// Registry holds the access tokens and the keyless AWS credentials.
	Registry *upstreamcred.Registry
	// Guard is the egress guard of the token, STS and IMDSv2 endpoints
	// (egress.FromEnv); nil applies the default deny table alone.
	Guard *egress.Guard
	// TLS is the client configuration of these endpoints; nil uses
	// tlsconf.IdentityProvider().
	TLS *tls.Config
	// NodeID returns the node.id that names the AWS STS sessions of
	// web-identity credentials; nil is "". Build reads it, since a Node that
	// enrolls again gets another one.
	NodeID func() string
	// Clock dates the signatures; nil is clock.Real().
	Clock clock.Clock
}

// Fetched reports whether what authenticates the Node to p has an age: an OAuth2
// token or keyless AWS credentials, which the Node fetches and refreshes. An API key
// and static AWS keys are secrets of the Revision.
func Fetched(p *v1alpha1.AIProviderSpec) bool {
	c := p.Credentials
	return c != nil && (c.OAuth2 != nil || c.SigV4 != nil && c.SigV4.Source != v1alpha1.SigV4CredentialsStatic)
}

// Build returns the Credential of p, the AIProvider named name, whose
// secrets h.Secrets holds and whose token fetches record into the rest of
// h. It fetches nothing: the first Attach does. Two snapshots of one
// AIProvider with the same credentials share their tokens.
//
// Build refuses what validation refuses, with the same code, and a secret
// that is not resolved with RZ-CFG-026. Close every Credential it returns,
// also of a snapshot that is never published, or its token keeps
// refreshing.
func (f Factory) Build(name string, p *v1alpha1.AIProviderSpec, h upstreamcred.Holder) (*Credential, error) {
	base := provider.BaseURL(p)
	if base == "" {
		return nil, errcode.Errorf(CodeConfig, "a provider of dialect %s needs a baseUrl", p.Dialect)
	}
	u, err := provider.ParseBaseURL(base)
	if err != nil {
		return nil, errcode.Wrap(CodeURL, fmt.Errorf("baseUrl %w", err))
	}
	c := &Credential{origin: egress.Origin(u)}
	bedrock := p.Dialect == v1alpha1.AIDialectBedrock
	switch k := p.Credentials; {
	case k == nil && p.Dialect == v1alpha1.AIDialectOllama:
	case k == nil:
		return nil, errcode.Errorf(CodeConfig, "a provider of dialect %s needs credentials", p.Dialect)
	case k.APIKey != nil:
		err = f.key(c, p.Dialect, secret.RefOf(k.APIKey.SecretRef), h.Secrets)
	case k.SigV4 != nil && bedrock:
		err = f.signature(c, name, k.SigV4, h)
	case k.OAuth2 != nil && !bedrock:
		err = f.token(c, name, k.OAuth2, h)
	default:
		return nil, errcode.Errorf(CodeConfig, "the credentials are none that dialect %s takes", p.Dialect)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// key makes c send the API key of ref, as the dialect d takes it.
func (Factory) key(c *Credential, d v1alpha1.AIDialect, ref secret.Ref, secrets secret.Store) error {
	if secrets == nil {
		return errcode.Errorf(CodeUnresolved, "credentials.apiKey %s: no secret table", ref)
	}
	if _, ok := secrets.Get(ref); !ok {
		return errcode.Errorf(CodeUnresolved, "credentials.apiKey %s is not resolved", ref)
	}
	c.attach = func(_ context.Context, _ emit.Excluder, r *http.Request) error {
		v, ok := secrets.Get(ref)
		if !ok {
			return errcode.Wrap(CodeNotObtained, errGone)
		}
		key, err := provider.Key(v.Reveal())
		if err != nil {
			return errcode.Wrap(CodeNotObtained, err)
		}
		name, value := provider.KeyHeader(d, key)
		r.Header[name] = []string{value}
		return nil
	}
	return nil
}

// signature makes c sign for s, the credentials.sigv4 of the provider name.
func (f Factory) signature(c *Credential, name string, s *v1alpha1.AISigV4, h upstreamcred.Holder) error {
	from := upstreamsigv4.Sources{Registry: f.Registry, Guard: f.Guard, TLS: f.TLS}
	if f.NodeID != nil {
		from.NodeID = f.NodeID()
	}
	signer, err := from.Signer(name, s, h)
	if err != nil {
		return err
	}
	clk := f.Clock
	if clk == nil {
		clk = clock.Real()
	}
	c.attach = func(ctx context.Context, wait emit.Excluder, r *http.Request) error {
		return signer.Sign(ctx, wait, r, clk.Now())
	}
	c.release = signer.Close
	return nil
}

// token makes c send the access tokens of o, the credentials.oauth2 of the
// provider name.
func (f Factory) token(c *Credential, name string, o *v1alpha1.AuthUpstreamOAuth2Config, h upstreamcred.Holder) error {
	tokens, err := upstreamoauth2.Factory{Registry: f.Registry, Guard: f.Guard, TLS: f.TLS}.Tokens(name, o, h)
	if err != nil {
		return err
	}
	c.attach = func(ctx context.Context, wait emit.Excluder, r *http.Request) error {
		v, err := tokens.Authorization(ctx, wait)
		if err != nil {
			return err
		}
		r.Header["Authorization"] = []string{v}
		return nil
	}
	c.release = tokens.Close
	return nil
}

// Credential is what one AIProvider authenticates a Node by. It is safe for
// concurrent use.
type Credential struct {
	// origin is that of the provider's base URL (egress.Origin).
	origin string
	// attach puts the credential on a request without one; nil for a
	// provider without credentials.
	attach func(ctx context.Context, wait emit.Excluder, r *http.Request) error
	// release gives back the hold on a token source; nil without one.
	release func() error
}

// Attach takes every other credential off r, the request of one attempt as
// it is about to be sent, and puts that of the provider on it, waiting
// within ctx for a token that has to be fetched first, which it marks on
// wait (upstreamcred.Lease.Get). A signature covers
// the body, which Attach reads through r.GetBody. An error carries
// RZ-AUTH-020 and no secret, and r, which then holds no credential at all,
// is not to be sent.
func (c *Credential) Attach(ctx context.Context, wait emit.Excluder, r *http.Request) error {
	strip(r)
	if !c.reaches(r) {
		return errcode.Wrap(CodeNotObtained, ErrOrigin)
	}
	if c.attach == nil {
		return nil
	}
	if r.Header == nil {
		r.Header = http.Header{}
	}
	if err := c.attach(ctx, wait, r); err != nil {
		strip(r)
		return err
	}
	return nil
}

// strip takes every credential off r, wherever it stands: in a header
// field, in the URL, or in a trailer field, none of which a provider's API
// takes.
func strip(r *http.Request) {
	for name := range r.Header {
		if authenticates(name) {
			delete(r.Header, name)
		}
	}
	r.Trailer = nil
	if r.URL != nil {
		r.URL.User = nil
	}
}

// reaches reports whether r goes to the origin of the provider's base URL,
// by its URL and by the Host field it is sent with.
func (c *Credential) reaches(r *http.Request) bool {
	if r.URL == nil || egress.Origin(r.URL) != c.origin {
		return false
	}
	if r.Host == "" {
		return true
	}
	named := *r.URL
	named.Host = r.Host
	return egress.Origin(&named) == c.origin
}

// authenticates reports whether the header field name holds a credential in
// any letter case: one of a provider (provider.CredentialHeader), api-key,
// in which clients of OpenAI's API on Azure send theirs, or one by which a
// client is known to the Node or to a proxy.
func authenticates(name string) bool {
	return provider.CredentialHeader(name) || slices.ContainsFunc([]string{"api-key", "cookie", "proxy-authorization"}, func(h string) bool {
		return strings.EqualFold(name, h)
	})
}

// Close gives back the hold on the provider's token source, whose last
// holder ends its refreshes. It is idempotent. An Attach after Close fails
// where a token would have to be fetched.
func (c *Credential) Close() error {
	if c.release == nil {
		return nil
	}
	return c.release()
}
