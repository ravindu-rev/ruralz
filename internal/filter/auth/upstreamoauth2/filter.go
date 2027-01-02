// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamoauth2

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Errors of the Factory and the Filter.
var (
	errNoRegistry = errors.New("auth.upstream-oauth2: factory has no registry")
	errNoRequest  = errors.New("no outgoing request in onUpstreamRequest")
	// errNoToken is an entry whose credential is not a token: entries are
	// keyed by each type's own parameter type, so only a fault of the
	// Node's wiring could cause it.
	errNoToken = errors.New("the credential registry entry holds no token")
)

// Factory builds auth.upstream-oauth2 Filters on the upstream credential
// registry (filter.Factory); internal/filter/builtin constructs the
// Registry once per process and lists it among the Components.
type Factory struct {
	// Registry holds the tokens; it must be set.
	Registry *upstreamcred.Registry
	// Guard is the egress guard of the token endpoint connections
	// (egress.FromEnv); nil applies the default deny table alone.
	Guard *egress.Guard
	// TLS is the token endpoint client configuration; nil uses
	// tlsconf.IdentityProvider(). The guarded client never disables
	// verification.
	TLS *tls.Config
	// metadataURL and iamURL, set by in-package tests, replace
	// MetadataServerURL and IAMCredentialsURL with mock servers, and
	// wrapClient, when set, replaces each client a source builds.
	metadataURL, iamURL string
	wrapClient          func(*http.Client) *http.Client
}

var _ filter.Factory = Factory{}

// Build validates env.Config and returns a Filter on the entry of the
// Policy's name and fetch parameters, sharing it with the Filters of other
// live snapshots that have them. A config of the wrong type, or one that
// breaks a rule of Check but the tokenUrl's, is RZ-CFG-005, a tokenUrl
// that is not an https URL RZ-CFG-037, and a credential secret
// (clientSecret, serviceAccountKey or subjectToken) missing from
// env.Secrets RZ-CFG-026. A ctx that has ended is its error, unchanged
// and without a code, as is a Factory without a Registry: these are
// failures of the snapshot compile, not findings about the Revision.
// Build fetches nothing: the first request of the Policy does. Close
// every Filter Build returns, including those of a snapshot that is never
// published, or its entry keeps refreshing.
func (fa Factory) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fa.Registry == nil {
		return nil, errNoRegistry
	}
	cfg, ok := env.Config.(*v1alpha1.AuthUpstreamOAuth2Config)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "auth.upstream-oauth2: config is %T, want *v1alpha1.AuthUpstreamOAuth2Config", env.Config)
	}
	var name string
	if env.Policy != nil {
		name = env.Policy.Metadata.Name
	}
	h := upstreamcred.Holder{Secrets: env.Secrets, Log: env.Logger}
	if m := env.Metrics; m != nil {
		h.Age, h.Failures = m.UpstreamTokenAge, m.UpstreamRefreshes
	}
	t, err := fa.tokens(cfg, policySite(), upstreamcred.Key{Policy: name}, h)
	if err != nil {
		return nil, fmt.Errorf("auth.upstream-oauth2: %w", err)
	}
	return &Filter{Tokens: t}, nil
}

// Tokens returns a hold on the tokens of cfg, the credentials.oauth2 of the
// AIProvider named name: obtained, shared by the live snapshots, refreshed
// and refused exactly as those of an auth.upstream-oauth2 Policy, in an
// entry of the provider's own, so the Node keeps one token per provider
// (docs/architecture/08-security-and-identity.md "Upstream
// authentication"). A cfg that Check refuses is that refusal, with its
// code; a credential secret missing from h.Secrets is RZ-CFG-026; a Factory
// without a Registry is an error without a code. Tokens fetches nothing:
// the first Authorization does. Close it once its snapshot retires, or its
// entry keeps refreshing.
func (fa Factory) Tokens(name string, cfg *v1alpha1.AuthUpstreamOAuth2Config, h upstreamcred.Holder) (*Tokens, error) {
	if fa.Registry == nil {
		return nil, errNoRegistry
	}
	return fa.tokens(cfg, providerSite(), upstreamcred.Key{Provider: name}, h)
}

// BrokerTokens is Tokens for cfg, of the messaging.credentials.oauth2 of the
// Upstream named upstream, whose token the Node signs in to a message broker
// with (docs/architecture/07-multi-protocol.md "Signing in to brokers"): in an
// entry of the Upstream's own, so the Node keeps one token per Upstream.
// Tokens.AccessToken returns it.
func (fa Factory) BrokerTokens(upstream string, cfg *v1alpha1.AuthUpstreamOAuth2Config, h upstreamcred.Holder) (*Tokens, error) {
	if fa.Registry == nil {
		return nil, errNoRegistry
	}
	return fa.tokens(cfg, brokerSite(), upstreamcred.Key{Upstream: upstream}, h)
}

// tokens validates cfg, the config at a site, checks that h's secret table
// holds its credential, and acquires the registry entry of key, whose
// Params and Timeout it sets from cfg.
func (fa Factory) tokens(cfg *v1alpha1.AuthUpstreamOAuth2Config, at site, key upstreamcred.Key, h upstreamcred.Holder) (*Tokens, error) {
	s, err := settingsAt(cfg, at)
	if err != nil {
		return nil, err
	}
	if field := credentialField(s.grant); field != "" {
		if h.Secrets == nil {
			return nil, errcode.Errorf(CodeUnresolved, "%s.%s %s: no secret table", at.name, field, s.ref)
		}
		if _, ok := h.Secrets.Get(s.ref); !ok {
			return nil, errcode.Errorf(CodeUnresolved, "%s.%s %s is not resolved", at.name, field, s.ref)
		}
	}
	key.Params, key.Timeout = s, s.timeout
	return &Tokens{lease: fa.Registry.Acquire(key, func() upstreamcred.Source { return fa.newSource(s) }, h)}, nil
}

// credentialField returns the config field holding the credential secret
// of grant g; "" for metadata-server, which takes none.
func credentialField(g grant) string {
	switch g {
	case grantClientCredentials:
		return "clientSecret"
	case grantJWTBearer:
		return "serviceAccountKey"
	case grantTokenExchange:
		return "subjectToken"
	default:
		return ""
	}
}

// Tokens is a hold on the tokens of one Policy, AIProvider or Upstream. It is
// safe for concurrent use.
type Tokens struct {
	// lease holds the entry in the upstream credential registry, whose
	// credentials are *token.
	lease *upstreamcred.Lease
}

// Authorization returns the value of the Authorization field that carries a
// token valid now, "Bearer <token>": the held token without a wait, else
// the one a fetch obtains, waited for within ctx and marked on wait (package
// documentation "Tokens in the upstream credential registry"). Its error
// carries RZ-AUTH-020 and never a secret or a token.
func (t *Tokens) Authorization(ctx context.Context, wait emit.Excluder) (string, error) {
	v, err := t.authorization(ctx, wait)
	if err != nil {
		return "", errcode.Wrap(CodeUpstreamAuth, err)
	}
	return v, nil
}

// AccessToken returns a token valid now, as Authorization does, without the
// scheme: what a broker takes at a sign-in. The client of the broker waits
// within ctx in the background, so no request has a wait to mark.
func (t *Tokens) AccessToken(ctx context.Context) (string, error) {
	v, err := t.Authorization(ctx, emit.NoopExcluder())
	if err != nil {
		return "", err
	}
	return strings.TrimPrefix(v, bearerPrefix), nil
}

// authorization is Authorization with an error that carries no code.
func (t *Tokens) authorization(ctx context.Context, wait emit.Excluder) (string, error) {
	cred, _, err := t.lease.Get(ctx, wait)
	if err != nil {
		return "", err
	}
	tok, ok := cred.Value.(*token)
	if !ok || tok == nil {
		return "", errNoToken
	}
	return tok.header, nil
}

// Close releases the entry; its last holder closes it. It is idempotent and
// always returns nil.
func (t *Tokens) Close() error {
	t.lease.Close()
	return nil
}

// Filter is a compiled auth.upstream-oauth2 Policy: it puts the Policy's
// token on every attempt of the legs of its Upstreams. It is safe for
// concurrent Handle calls.
type Filter struct {
	*Tokens
}

var (
	_ filter.Filter = (*Filter)(nil)
	_ filter.Closer = (*Filter)(nil)
)

// Handle sets "Authorization: Bearer <token>" on the outgoing request in
// onUpstreamRequest, replacing any Authorization the request carries, and
// continues; every other Phase continues untouched. A token that cannot be
// obtained within ctx (package documentation "Token registry") is
// CannotDecide with RZ-AUTH-020, as is a leg view without an outgoing
// request.
func (f *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p != phase.OnUpstreamRequest {
		return filter.Next()
	}
	h := outgoingHeader(x)
	if h == nil {
		return filter.Undecided(CodeUpstreamAuth, fmt.Errorf("auth.upstream-oauth2: %w", errNoRequest))
	}
	v, err := f.authorization(ctx, x.Excluder())
	if err != nil {
		return filter.Undecided(CodeUpstreamAuth, fmt.Errorf("auth.upstream-oauth2: %w", err))
	}
	h[headerAuthorization] = []string{v}
	return filter.Next()
}

// outgoingHeader returns the header of the leg's outgoing request: the
// Phase's message, else the Leg's request; nil when there is neither.
func outgoingHeader(x filter.Exchange) http.Header {
	if m := x.Message(); m != nil {
		if h := m.Header(); h != nil {
			return h
		}
	}
	if l := x.Leg(); l != nil && l.Request != nil {
		if l.Request.Header == nil {
			l.Request.Header = http.Header{}
		}
		return l.Request.Header
	}
	return nil
}
