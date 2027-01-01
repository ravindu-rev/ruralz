// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamsigv4

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	sigv4check "github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamsigv4/check"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// CodeUnresolved is a static key secret missing from the Revision's
// resolved secret table.
const CodeUnresolved = "RZ-CFG-026"

// FetchTimeout bounds one fetch of a keyless credential: 2 s (target), the
// auth.upstream-oauth2 fetch timeout, whose refresh and fetch rules the
// keyless sources follow.
const FetchTimeout = 2 * time.Second

// DefaultWebIdentityTokenFile is the default config.webIdentityTokenFile:
// the token EKS projects for IAM roles for service accounts.
const DefaultWebIdentityTokenFile = "/var/run/secrets/eks.amazonaws.com/serviceaccount/token" //nolint:gosec // G101: a file path, not a credential

// sessionPrefix starts the session name of web-identity credentials,
// followed by the Node's node.id.
const sessionPrefix = "ruralz-"

// Failures of the credentials; their messages carry no secret.
var (
	errKeyGone   = errors.New("secretAccessKey has no resolved value")
	errTokenGone = errors.New("sessionToken has no resolved value")
	errNotAWS    = errors.New("the credential registry entry holds no AWS credentials")
)

// Names messages give the places a credential source is configured: the
// config of an auth.upstream-sigv4 Policy, the credentials.sigv4 of an
// AIProvider and the messaging.credentials.sigv4 of an Upstream, whose fields
// have the same names.
const (
	policyConfig   = "config"
	providerConfig = "credentials.sigv4"
	brokerConfig   = "messaging.credentials.sigv4"
)

// Sources builds the credential source of each auth.upstream-sigv4 Policy
// (Factory.Credentials is Sources.For), the Signer of each bedrock
// AIProvider (Sources.Signer) and the Keys of each Upstream of a message broker
// that takes AWS credentials (Sources.BrokerKeys): static keys read from the
// Revision's secret table, and the keyless web-identity and instance-metadata
// credentials, which the upstream credential registry fetches and refreshes.
type Sources struct {
	// Registry holds the keyless credentials; the keyless sources need
	// it.
	Registry *upstreamcred.Registry
	// Guard is the egress guard of the STS and IMDSv2 connections
	// (egress.FromEnv); nil applies the default deny table alone, which
	// refuses IMDSv2's link-local address.
	Guard *egress.Guard
	// TLS is the STS client configuration; nil uses
	// tlsconf.IdentityProvider(). The guarded client never disables
	// verification.
	TLS *tls.Config
	// NodeID is the Node's node.id, which names its web-identity
	// sessions.
	NodeID string
	// stsURL and imdsURL, set by in-package tests, replace the regional
	// STS endpoint and IMDSAddress with mock servers.
	stsURL, imdsURL string
}

// keyless are the fetch parameters of a keyless source: with the name of
// the Policy, the AIProvider or the Upstream they key its registry entry, so a
// changed parameter fetches anew.
type keyless struct {
	source v1alpha1.SigV4Credentials
	// endpoint is the regional STS endpoint (web-identity) or the IMDSv2
	// address (instance-metadata).
	endpoint string
	// roleARN, tokenFile and session are config.roleArn,
	// config.webIdentityTokenFile or its default, and the session name
	// (web-identity).
	roleARN, tokenFile, session string
}

// For returns the credential source of the Policy env compiles: static
// keys whose secrets env.Secrets must hold (RZ-CFG-026 otherwise), or a
// Lease on the keyless credential's registry entry, which the Filter's
// Close releases. A config of the wrong type, or one the offline check
// refuses, is RZ-CFG-005; Sources without a Registry refuse the keyless
// sources with ErrNoCredentialSource.
func (s Sources) For(env filter.BuildEnv) (CredentialSource, error) {
	cfg, ok := env.Config.(*v1alpha1.AuthUpstreamSigV4Config)
	if !ok || cfg == nil {
		return nil, errcode.Errorf(CodeConfig, "config is %T, want *v1alpha1.AuthUpstreamSigV4Config", env.Config)
	}
	if err := sigv4check.Problem(cfg); err != nil {
		return nil, err
	}
	var name string
	if env.Policy != nil {
		name = env.Policy.Metadata.Name
	}
	h := upstreamcred.Holder{Secrets: env.Secrets, Log: env.Logger}
	if m := env.Metrics; m != nil {
		h.Age, h.Failures = m.UpstreamTokenAge, m.UpstreamRefreshes
	}
	return s.source(cfg, policyConfig, upstreamcred.Key{Policy: name}, h)
}

// source returns the credential source of cfg, which the offline check
// accepted and messages call at: static keys, or a Lease on the entry of
// key, whose Params and Timeout it sets.
func (s Sources) source(cfg *v1alpha1.AuthUpstreamSigV4Config, at string, key upstreamcred.Key, h upstreamcred.Holder) (CredentialSource, error) {
	if cfg.Credentials == v1alpha1.SigV4CredentialsStatic {
		return staticOf(cfg, at, h.Secrets)
	}
	if s.Registry == nil {
		return nil, ErrNoCredentialSource
	}
	p := s.keylessOf(cfg)
	key.Params, key.Timeout = p, FetchTimeout
	return &leased{lease: s.Registry.Acquire(key, func() upstreamcred.Source { return s.newSource(p) }, h)}, nil
}

// keylessOf returns the fetch parameters of a keyless cfg.
func (s Sources) keylessOf(cfg *v1alpha1.AuthUpstreamSigV4Config) keyless {
	p := keyless{source: cfg.Credentials}
	if cfg.Credentials == v1alpha1.SigV4CredentialsInstanceMetadata {
		p.endpoint = s.imdsURL
		if p.endpoint == "" {
			p.endpoint = IMDSAddress
		}
		return p
	}
	p.endpoint = s.stsURL
	if p.endpoint == "" {
		p.endpoint = STSEndpoint(cfg.Region)
	}
	p.roleARN, p.tokenFile, p.session = cfg.RoleARN, cfg.WebIdentityTokenFile, sessionPrefix+s.NodeID
	if p.tokenFile == "" {
		p.tokenFile = DefaultWebIdentityTokenFile
	}
	return p
}

// newSource returns the registry Source of p: one client bound to the
// origin of its endpoint, following no redirect and capped at
// MaxResponseBytes, over https to STS and over cleartext http to IMDSv2,
// the one origin it may reach so. The fetch context bounds each fetch by
// FetchTimeout; a connect is bounded by it as well.
func (s Sources) newSource(p keyless) *awsSource {
	cfg := s.TLS
	if cfg == nil {
		cfg = tlsconf.IdentityProvider()
	}
	return &awsSource{p: p, client: s.Guard.Client(egress.ClientOptions{
		TLS:          cfg,
		Destination:  originOf(p.endpoint),
		Cleartext:    p.source == v1alpha1.SigV4CredentialsInstanceMetadata,
		DialTimeout:  min(FetchTimeout, egress.DefaultDialTimeout),
		MaxBodyBytes: MaxResponseBytes,
	})}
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

// staticOf returns the static keys of cfg, which the offline check
// accepted and messages call at, whose secrets the table must hold: a
// missing one is RZ-CFG-026.
func staticOf(cfg *v1alpha1.AuthUpstreamSigV4Config, at string, secrets secret.Store) (CredentialSource, error) {
	k := &staticKeys{at: at, secrets: secrets, accessKeyID: cfg.AccessKeyID, key: secret.RefOf(cfg.SecretAccessKey.SecretRef)}
	if cfg.SessionToken != nil {
		k.token, k.hasToken = secret.RefOf(cfg.SessionToken.SecretRef), true
	}
	if secrets == nil {
		return nil, errcode.Errorf(CodeUnresolved, "%s.secretAccessKey %s: no secret table", at, k.key)
	}
	if _, ok := secrets.Get(k.key); !ok {
		return nil, errcode.Errorf(CodeUnresolved, "%s.secretAccessKey %s is not resolved", at, k.key)
	}
	if k.hasToken {
		if _, ok := secrets.Get(k.token); !ok {
			return nil, errcode.Errorf(CodeUnresolved, "%s.sessionToken %s is not resolved", at, k.token)
		}
	}
	return k, nil
}

// staticKeys are an accessKeyId with its secretAccessKey and the optional
// sessionToken, read from the secret table on every request, so a rotated
// value signs from the next request on.
type staticKeys struct {
	// at is what messages call the config of the keys.
	at          string
	secrets     secret.Store
	accessKeyID string
	key, token  secret.Ref
	hasToken    bool
}

// Credentials implements CredentialSource. The values are trimmed of
// surrounding white space, as a key file ends with a newline; AWS keys and
// session tokens hold none.
func (k *staticKeys) Credentials(context.Context, emit.Excluder) (Credentials, error) {
	return k.read()
}

// read returns the keys as the secrets hold them now.
func (k *staticKeys) read() (Credentials, error) {
	v, ok := k.secrets.Get(k.key)
	if !ok {
		return Credentials{}, fmt.Errorf("%s.%w", k.at, errKeyGone)
	}
	c := Credentials{AccessKeyID: k.accessKeyID, SecretAccessKey: trimmed(v)}
	if k.hasToken {
		tok, ok := k.secrets.Get(k.token)
		if !ok {
			return Credentials{}, fmt.Errorf("%s.%w", k.at, errTokenGone)
		}
		c.SessionToken = trimmed(tok)
	}
	return c, nil
}

// trimmed returns v without leading and trailing SP, HTAB, CR and LF.
func trimmed(v secret.Value) secret.Value {
	b := v.Reveal()
	t := bytes.Trim(b, " \t\r\n")
	if len(t) == len(b) {
		return secret.NewValue(b)
	}
	out := secret.NewValue(bytes.Clone(t))
	clear(b)
	return out
}

// leased is a keyless credential source: a Lease on its registry entry.
type leased struct{ lease *upstreamcred.Lease }

// Credentials implements CredentialSource: the entry's credentials valid
// now, fetched first on a miss, waited for within ctx and marked on wait.
func (l *leased) Credentials(ctx context.Context, wait emit.Excluder) (Credentials, error) {
	c, _, err := l.lease.Get(ctx, wait)
	if err != nil {
		return Credentials{}, err
	}
	v, ok := c.Value.(*Credentials)
	if !ok || v == nil {
		return Credentials{}, errNotAWS
	}
	return *v, nil
}

// Close releases the Lease; the last one closes the entry. It always
// returns nil.
func (l *leased) Close() error {
	l.lease.Close()
	return nil
}
