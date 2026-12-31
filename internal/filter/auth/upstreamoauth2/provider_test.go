// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamoauth2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The credentials.oauth2 of an AIProvider: the config of
// auth.upstream-oauth2 at another place
// (docs/architecture/02-configuration-model.md "AIProvider").

// testProviderName is the AIProvider of these tests.
const testProviderName = "vertex"

// providerResource returns an AIProvider with credentials.oauth2 cfg.
func providerResource(cfg *v1alpha1.AuthUpstreamOAuth2Config) *hub.Resource {
	return &hub.Resource{
		ID: tree.ID{Kind: v1alpha1.KindAIProvider, Name: testProviderName},
		Object: &v1alpha1.AIProvider{Spec: v1alpha1.AIProviderSpec{
			Dialect: v1alpha1.AIDialectGemini, Credentials: &v1alpha1.AICredentials{OAuth2: cfg},
		}},
	}
}

// siteConfigs are configs that break each rule of configErrors, with what
// Check says of each at a site whose fields are named <name>.<field>.
func siteConfigs() []struct {
	name string
	cfg  *v1alpha1.AuthUpstreamOAuth2Config
	want []string
} {
	const token = "https://oauth2.googleapis.com/token" //nolint:gosec // G101: a token endpoint address, not a credential
	mod := func(c *v1alpha1.AuthUpstreamOAuth2Config, f func(*v1alpha1.AuthUpstreamOAuth2Config)) *v1alpha1.AuthUpstreamOAuth2Config {
		f(c)
		return c
	}
	return []struct {
		name string
		cfg  *v1alpha1.AuthUpstreamOAuth2Config
		want []string
	}{
		{"accepted", validConfig(token), nil},
		{"tokenUrl not https", validConfig("http://oauth2.googleapis.com/token"), []string{
			"RZ-CFG-037 @.tokenUrl: @.tokenUrl is not an absolute https URL",
		}},
		{"zero timeout", mod(validConfig(token), func(c *v1alpha1.AuthUpstreamOAuth2Config) { c.Timeout = duration(0) }), []string{
			"RZ-CFG-005 @.timeout: @.timeout must be positive",
		}},
		{"unknown grantType", mod(validConfig(token), func(c *v1alpha1.AuthUpstreamOAuth2Config) { c.GrantType = grantOfType("password") }), []string{
			"RZ-CFG-005 @.grantType: @.grantType is not a grant type this release serves",
		}},
		{"a field missing and one not taken", mod(jwtConfig(token), func(c *v1alpha1.AuthUpstreamOAuth2Config) {
			c.ServiceAccountKey, c.ClientID = nil, strPtr(testClientID)
		}), []string{
			"RZ-CFG-005 @.clientId: @.clientId is not taken by grantType jwt-bearer",
			"RZ-CFG-005 @.serviceAccountKey: @.serviceAccountKey is required by grantType jwt-bearer",
		}},
		{"scopes beside audience", mod(jwtConfig(token), func(c *v1alpha1.AuthUpstreamOAuth2Config) { c.Audience = "https://llm.example" }), []string{
			"RZ-CFG-005 @.scopes: @.scopes is not used beside @.audience, which requests an ID token",
		}},
		{"token-exchange ID token without an account", mod(exchangeConfig(token), func(c *v1alpha1.AuthUpstreamOAuth2Config) { c.Audience = "https://llm.example" }), []string{
			"RZ-CFG-005 @.audience: @.audience requests an ID token, which grantType token-exchange obtains only by impersonating @.serviceAccount",
		}},
	}
}

// TestCheckNamesItsSite: Check reports each rule of a Policy's config at
// spec.config and in terms of config, and the same rule of an AIProvider's
// credentials.oauth2 at spec.credentials.oauth2 and in terms of it, on the
// resource it checks; Factory.Tokens refuses the first of them with the
// same code and text, so a Node refuses exactly what validation does.
func TestCheckNamesItsSite(t *testing.T) {
	sites := []struct {
		name, field string
		kind        v1alpha1.Kind
		resource    func(*v1alpha1.AuthUpstreamOAuth2Config) *hub.Resource
	}{
		{"Policy", "config", v1alpha1.KindPolicy, func(c *v1alpha1.AuthUpstreamOAuth2Config) *hub.Resource { return policyResource(c) }},
		{"AIProvider", "credentials.oauth2", v1alpha1.KindAIProvider, providerResource},
	}
	reg := upstreamcred.NewRegistry(upstreamcred.Options{})
	for _, site := range sites {
		for _, tc := range siteConfigs() {
			t.Run(site.name+"/"+tc.name, func(t *testing.T) {
				var got []string
				r := site.resource(tc.cfg)
				Check(r, fakeLocation, func(d diag.Diagnostic) {
					if d.Severity != diag.SeverityError || d.Location != fakeLocation(d.Path) || d.Resource == nil || d.Resource.Kind != string(site.kind) || d.Resource.Name != r.Name {
						t.Errorf("finding %+v, want an error of %s located by its path", d, r.ID)
					}
					path, ok := strings.CutPrefix(d.Path.String(), "spec."+site.field)
					if !ok {
						t.Errorf("finding at %s, want it under spec.%s", d.Path, site.field)
					}
					got = append(got, d.Code+" @"+path+": "+strings.ReplaceAll(d.Message, site.field+".", "@."))
				})
				if !slices.Equal(got, tc.want) {
					t.Errorf("Check =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
				}
				if site.kind != v1alpha1.KindAIProvider {
					return
				}
				secrets := &fakeSecrets{vals: map[secret.Ref]secret.Value{
					secret.RefOf(testRef()): secret.NewValue([]byte("s")), secret.RefOf(keyRef()): secret.NewValue([]byte("k")),
					secret.RefOf(subjectRef()): secret.NewValue([]byte("j")),
				}}
				held, err := Factory{Registry: reg}.Tokens(testProviderName, tc.cfg, upstreamcred.Holder{Secrets: secrets})
				if len(tc.want) == 0 {
					if err != nil {
						t.Fatalf("Tokens = %v, want a hold", err)
					}
					_ = held.Close()
					return
				}
				code, _ := errcode.CodeOf(err)
				_, text, _ := strings.Cut(tc.want[0], ": ")
				if want := code + ": " + strings.ReplaceAll(text, "@.", site.field+"."); err == nil || err.Error() != want || !strings.HasPrefix(tc.want[0], code+" ") {
					t.Errorf("Tokens = %v, want %s", err, want)
				}
			})
		}
	}
	if n := reg.Len(); n != 0 {
		t.Errorf("the refused and closed holds left %d entries", n)
	}
}

// TestCheckIgnoresOtherProviders: an AIProvider without oauth2 holds
// nothing to check.
func TestCheckIgnoresOtherProviders(t *testing.T) {
	for name, creds := range map[string]*v1alpha1.AICredentials{
		"no credentials": nil,
		"an API key":     {APIKey: &v1alpha1.SecretValue{SecretRef: testRef()}},
		"sigv4":          {SigV4: &v1alpha1.AISigV4{Region: "eu-central-1", Source: v1alpha1.SigV4CredentialsInstanceMetadata}},
	} {
		r := &hub.Resource{ID: tree.ID{Kind: v1alpha1.KindAIProvider, Name: "p"}, Object: &v1alpha1.AIProvider{Spec: v1alpha1.AIProviderSpec{Credentials: creds}}}
		Check(r, fakeLocation, func(d diag.Diagnostic) { t.Errorf("%s: finding %+v", name, d) })
	}
}

// TestTokensRefuseUnresolvedSecret: the credential secret an AIProvider's
// grant needs is RZ-CFG-026 when the Revision's secret table lacks it, at
// the AIProvider's field, and a Factory without a Registry is no finding
// about the Revision.
func TestTokensRefuseUnresolvedSecret(t *testing.T) {
	reg := upstreamcred.NewRegistry(upstreamcred.Options{})
	empty := &fakeSecrets{vals: map[secret.Ref]secret.Value{}}
	for field, cfg := range map[string]*v1alpha1.AuthUpstreamOAuth2Config{
		"clientSecret":      validConfig("https://auth.example/token"),
		"serviceAccountKey": jwtConfig("https://auth.example/token"),
		"subjectToken":      exchangeConfig("https://auth.example/token"),
	} {
		for name, h := range map[string]upstreamcred.Holder{"no table": {}, "not in the table": {Secrets: empty}} {
			_, err := Factory{Registry: reg}.Tokens(testProviderName, cfg, h)
			if code, _ := errcode.CodeOf(err); code != CodeUnresolved || !strings.Contains(err.Error(), "credentials.oauth2."+field+" ") {
				t.Errorf("%s, %s: Tokens = %v, want %s naming credentials.oauth2.%s", field, name, err, CodeUnresolved, field)
			}
		}
	}
	_, err := Factory{}.Tokens(testProviderName, metadataConfig(), upstreamcred.Holder{})
	if _, coded := errcode.CodeOf(err); !errors.Is(err, errNoRegistry) || coded {
		t.Errorf("Tokens without a Registry = %v, want errNoRegistry without a code", err)
	}
	if n := reg.Len(); n != 0 {
		t.Errorf("the refused holds left %d entries", n)
	}
}

// TestTokensServeAnAIProvider: an AIProvider obtains its token as a Policy
// does, in an entry of its own, so a Policy of the same name and config
// keeps another token, and two snapshots of the AIProvider share one; a
// failed fetch is RZ-AUTH-020, logged once with the AIProvider's name and
// without the secret.
func TestTokensServeAnAIProvider(t *testing.T) {
	h := running(t, issue(600))
	cfg := validConfig(h.ts.url())
	holder := upstreamcred.Holder{Secrets: h.secrets}
	first, err := h.fa.Tokens(testPolicy, cfg, holder)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = first.Close() }()
	if v, err := first.Authorization(t.Context(), emit.NoopExcluder()); err != nil || v != "Bearer tok-1" {
		t.Fatalf("Authorization = %q, %v; want Bearer tok-1", v, err)
	}
	second, err := h.fa.Tokens(testPolicy, cfg, holder)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = second.Close() }()
	if v, err := second.Authorization(t.Context(), emit.NoopExcluder()); err != nil || v != "Bearer tok-1" {
		t.Errorf("a second snapshot's Authorization = %q, %v; want the token held", v, err)
	}
	policy := h.build(testPolicy, cfg)
	if v, err := policy.Authorization(t.Context(), emit.NoopExcluder()); err != nil || v != "Bearer tok-2" {
		t.Errorf("the Policy of that name = %q, %v; want a token of its own", v, err)
	}
	if n := h.reg.Len(); n != 2 {
		t.Errorf("the registry holds %d entries, want one of the AIProvider and one of the Policy", n)
	}
	h.ts.setResponder(fail(http.StatusUnauthorized, "invalid_client"))
	refused, err := h.fa.Tokens("other", cfg, holder)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = refused.Close() }()
	_, err = refused.Authorization(t.Context(), emit.NoopExcluder())
	if code, _ := errcode.CodeOf(err); code != CodeUpstreamAuth || strings.Contains(err.Error(), testSecret) {
		t.Errorf("Authorization of a refused fetch = %v, want %s without the secret", err, CodeUpstreamAuth)
	}
	h.waitFetches(3)
	log := string(h.logs.Bytes())
	if n := strings.Count(log, `"resource_kind":"AIProvider","resource_name":"other"`); n != 1 || strings.Contains(log, testSecret) || strings.Contains(log, `"policy"`) {
		t.Errorf("log = %s, want one warning that names the AIProvider and no secret", log)
	}
}

// TestTokensRecordFailures: a failed fetch for an AIProvider counts by what kept
// the Node from a token: a secret it cannot use, no connection or no answer in
// time, an endpoint that refuses it or cannot serve it now, or an answer without a
// usable token.
func TestTokensRecordFailures(t *testing.T) {
	const (
		audience = "https://llm.example"
		granted  = `{"access_token":"fed","token_type":"Bearer","expires_in":3600}`
	)
	jwt := func(g *googleHarness) *v1alpha1.AuthUpstreamOAuth2Config { return jwtConfig(g.ts.url()) }
	exchange := func(g *googleHarness) *v1alpha1.AuthUpstreamOAuth2Config { return exchangeConfig(g.ts.url()) }
	idToken := func(cfg *v1alpha1.AuthUpstreamOAuth2Config) *v1alpha1.AuthUpstreamOAuth2Config {
		cfg.Scopes, cfg.Audience = nil, audience
		return cfg
	}
	for _, tt := range []struct {
		name string
		// cfg returns the config, of client-credentials when nil.
		cfg func(*googleHarness) *v1alpha1.AuthUpstreamOAuth2Config
		// ts, iam and md are the answers of the endpoints. A nil one gets no request.
		ts, iam, md responder
		// set changes the harness before the AIProvider is built, and later after it.
		set, later func(*googleHarness)
		want       int
	}{
		{name: "no secret", later: func(g *googleHarness) {
			g.secrets.mu.Lock()
			defer g.secrets.mu.Unlock()
			clear(g.secrets.vals)
		}, want: emit.AIRefreshSecret},
		{name: "a key that is none", cfg: jwt, set: func(g *googleHarness) {
			g.secrets.set(secret.RefOf(keyRef()), `{"type":"service_account"}`)
		}, want: emit.AIRefreshSecret},
		{name: "an empty subject token", cfg: exchange, set: func(g *googleHarness) {
			g.secrets.set(secret.RefOf(subjectRef()), " \n")
		}, want: emit.AIRefreshSecret},
		{name: "a certificate that does not verify", set: func(g *googleHarness) { g.fa.TLS = nil }, want: emit.AIRefreshConnect},
		{name: "an address that the guard refuses", set: func(g *googleHarness) { g.fa.Guard = nil }, want: emit.AIRefreshConnect},
		{name: "a connection that breaks", ts: func(int, http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, want: emit.AIRefreshConnect},
		{name: "no answer in time", cfg: func(g *googleHarness) *v1alpha1.AuthUpstreamOAuth2Config {
			return g.config(func(c *v1alpha1.AuthUpstreamOAuth2Config) { c.Timeout = duration(50 * time.Millisecond) })
		}, ts: held(newGate(t), issue(600)), want: emit.AIRefreshTimeout},
		{name: "refused", ts: fail(http.StatusUnauthorized, "invalid_client"), want: emit.AIRefreshDenied},
		{name: "refused without a code", ts: answer(http.StatusForbidden, "no"), want: emit.AIRefreshDenied},
		{
			name: "no account of the workload", cfg: func(*googleHarness) *v1alpha1.AuthUpstreamOAuth2Config { return metadataConfig() },
			md: answer(http.StatusNotFound, ""), want: emit.AIRefreshDenied,
		},
		{name: "an account that may not be impersonated", cfg: func(g *googleHarness) *v1alpha1.AuthUpstreamOAuth2Config {
			cfg := exchange(g)
			cfg.ServiceAccount = testAccount
			return cfg
		}, ts: answer(http.StatusOK, granted), iam: answer(http.StatusForbidden, `{"error":{"code":403}}`), want: emit.AIRefreshDenied},
		{name: "down", ts: answer(http.StatusServiceUnavailable, "<html>down</html>"), want: emit.AIRefreshUnavailable},
		{name: "too many requests", ts: answer(http.StatusTooManyRequests, ""), want: emit.AIRefreshUnavailable},
		{name: "unavailable by its code", ts: fail(http.StatusBadRequest, "temporarily_unavailable"), want: emit.AIRefreshUnavailable},
		{name: "an error of the server by its code", ts: fail(http.StatusBadRequest, "server_error"), want: emit.AIRefreshUnavailable},
		{name: "no JSON", ts: answer(http.StatusOK, "access_token=a"), want: emit.AIRefreshInvalid},
		{name: "no token", ts: answer(http.StatusOK, `{"expires_in":60}`), want: emit.AIRefreshInvalid},
		{name: "a token of other characters", ts: answer(http.StatusOK, `{"access_token":"a b","expires_in":60}`), want: emit.AIRefreshInvalid},
		{name: "a token of another type", ts: answer(http.StatusOK, `{"access_token":"a","token_type":"mac","expires_in":60}`), want: emit.AIRefreshInvalid},
		{name: "a lifetime of nothing", ts: answer(http.StatusOK, `{"access_token":"a","expires_in":0}`), want: emit.AIRefreshInvalid},
		{
			name: "no ID token", cfg: func(g *googleHarness) *v1alpha1.AuthUpstreamOAuth2Config { return idToken(jwt(g)) },
			ts: answer(http.StatusOK, granted), want: emit.AIRefreshInvalid,
		},
		{
			name: "an ID token of other characters", cfg: func(*googleHarness) *v1alpha1.AuthUpstreamOAuth2Config { return idToken(metadataConfig()) },
			md: answer(http.StatusOK, "a b"), want: emit.AIRefreshInvalid,
		},
		{
			name: "another token than an access token", cfg: exchange,
			ts: answer(http.StatusOK, `{"access_token":"x","issued_token_type":"urn:ietf:params:oauth:token-type:id_token"}`), want: emit.AIRefreshInvalid,
		},
		{name: "created", ts: answer(http.StatusCreated, granted), want: emit.AIRefreshInvalid},
		{name: "too long", ts: answer(http.StatusOK, `{"access_token":"`+strings.Repeat("a", MaxResponseBytes)+`"}`), want: emit.AIRefreshInvalid},
		{name: "a redirect", ts: func(_ int, w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://127.0.0.1:1/", http.StatusFound)
		}, want: emit.AIRefreshInvalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, r := range []*responder{&tt.ts, &tt.iam, &tt.md} {
				if *r == nil {
					*r = none(t)
				}
			}
			g := newGoogleHarness(t, tt.ts, tt.iam, tt.md)
			cfg := g.config()
			if tt.cfg != nil {
				cfg = tt.cfg(g)
			}
			if tt.set != nil {
				tt.set(g)
			}
			reasons := &recReasons{}
			tokens, err := g.fa.Tokens(testProviderName, cfg, upstreamcred.Holder{Secrets: g.secrets, Reasons: reasons.handles()})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tokens.Close() }()
			if tt.later != nil {
				tt.later(g)
			}
			if v, err := tokens.Authorization(t.Context(), emit.NoopExcluder()); err == nil {
				t.Fatalf("Authorization = %q, want a failed fetch", v)
			}
			g.waitFetches(1)
			reasons.only(t, tt.want)
		})
	}
}

// TestTokensEndWithTheirRequest: a request that ends while it waits for a
// token fails with its own cause.
func TestTokensEndWithTheirRequest(t *testing.T) {
	g := newGate(t)
	h := running(t, held(g, issue(600)))
	tokens, err := h.fa.Tokens(testProviderName, validConfig(h.ts.url()), upstreamcred.Holder{Secrets: h.secrets})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tokens.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := tokens.Authorization(ctx, emit.NoopExcluder())
		done <- err
	}()
	h.ts.waitArrival(t, 1)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || !errors.Is(err, upstreamcred.ErrWait) {
		t.Errorf("Authorization of a canceled request = %v, want context.Canceled while waiting", err)
	}
}
