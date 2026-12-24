// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamoauth2

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/phase"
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
	s, err := settingsOf(cfg)
	if err != nil {
		return nil, fmt.Errorf("auth.upstream-oauth2: %w", err)
	}
	if field := credentialField(s.grant); field != "" {
		if env.Secrets == nil {
			return nil, errcode.Errorf(CodeUnresolved, "auth.upstream-oauth2: config.%s %s: no secret table", field, s.ref)
		}
		if _, ok := env.Secrets.Get(s.ref); !ok {
			return nil, errcode.Errorf(CodeUnresolved, "auth.upstream-oauth2: config.%s %s is not resolved", field, s.ref)
		}
	}
	var name string
	if env.Policy != nil {
		name = env.Policy.Metadata.Name
	}
	h := upstreamcred.Holder{Secrets: env.Secrets, Log: env.Logger}
	if m := env.Metrics; m != nil {
		h.Age, h.Failures = m.UpstreamTokenAge, m.UpstreamRefreshes
	}
	key := upstreamcred.Key{Policy: name, Params: s, Timeout: s.timeout}
	lease := fa.Registry.Acquire(key, func() upstreamcred.Source { return fa.newSource(s) }, h)
	return &Filter{lease: lease}, nil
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

// Filter is a compiled auth.upstream-oauth2 Policy: it puts the Policy's
// token on every attempt of the legs of its Upstreams. It is safe for
// concurrent Handle calls.
type Filter struct {
	// lease holds the Policy's entry in the upstream credential registry,
	// whose credentials are *token.
	lease *upstreamcred.Lease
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
	cred, _, err := f.lease.Get(ctx)
	if err != nil {
		return filter.Undecided(CodeUpstreamAuth, fmt.Errorf("auth.upstream-oauth2: %w", err))
	}
	tok, ok := cred.Value.(*token)
	if !ok || tok == nil {
		return filter.Undecided(CodeUpstreamAuth, fmt.Errorf("auth.upstream-oauth2: %w", errNoToken))
	}
	h[headerAuthorization] = []string{tok.header}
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

// Close releases the Filter's entry; the last Filter of an entry closes
// it. It is idempotent and always returns nil.
func (f *Filter) Close() error {
	f.lease.Close()
	return nil
}
