// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstreamsigv4

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The credentials.sigv4 of a bedrock AIProvider: the credential sources and
// the signer of auth.upstream-sigv4 at another place
// (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries").

// testProvider is the AIProvider of these tests.
const testProvider = "bedrock-eu"

// converse returns the attempt that asks the Bedrock model of a full
// identifier, whose colon AWS signs escaped.
func converse(body string) *http.Request {
	r := outgoingRequest(http.MethodPost, "bedrock-runtime.eu-central-1.amazonaws.com", "/model/anthropic.claude-3-haiku-20240307-v1:0/converse", "", []byte(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

// staticProvider returns credentials.sigv4 with static keys and a session
// token.
func staticProvider() *v1alpha1.AISigV4 {
	return &v1alpha1.AISigV4{
		Region: "eu-central-1", Source: v1alpha1.SigV4CredentialsStatic, AccessKeyID: exampleKeyID,
		SecretAccessKey: &v1alpha1.SecretValue{SecretRef: keyRef()}, SessionToken: &v1alpha1.SecretValue{SecretRef: tokenRef()},
	}
}

// signer returns the Signer of c for testProvider; the test's cleanup
// closes it.
func signer(t *testing.T, src Sources, c *v1alpha1.AISigV4, h upstreamcred.Holder) *Signer {
	t.Helper()
	g, err := src.Signer(testProvider, c, h)
	if err != nil {
		t.Fatalf("Signer: %v", err)
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

// TestSignerStatic: an attempt is signed for the service bedrock and the
// Region of credentials.sigv4 over its body, its path and its session token,
// at the time given, so AWS's own check of the request passes; a rotated
// key signs from the next attempt on, and one that is gone fails the
// attempt with RZ-AUTH-020, naming the field and nothing secret.
func TestSignerStatic(t *testing.T) {
	secrets := newMemSecrets()
	secrets.set(keyRef(), exampleSecret+"\n")
	secrets.set(tokenRef(), exampleToken)
	g := signer(t, Sources{}, staticProvider(), upstreamcred.Holder{Secrets: secrets})
	at := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	sign := func(key string) {
		t.Helper()
		const body = `{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`
		r := converse(body)
		r.Header.Set("Authorization", "Bearer from-a-client")
		if err := g.Sign(t.Context(), emit.NoopExcluder(), r, at); err != nil {
			t.Fatalf("Sign: %v", err)
		}
		if path := r.URL.EscapedPath(); path != "/model/anthropic.claude-3-haiku-20240307-v1%3A0/converse" {
			t.Errorf("path = %s, want the colon of the model identifier escaped", path)
		}
		s, err := awssig.Verify(r, []byte(body), awssig.Keys{AccessKeyID: exampleKeyID, SecretAccessKey: key, SessionToken: exampleToken})
		if err != nil {
			t.Fatalf("the signature does not verify: %v", err)
		}
		if s.Region != "eu-central-1" || s.Service != "bedrock" || s.Time != "20260607T080910Z" {
			t.Errorf("signed for %s, %s at %s, want eu-central-1, bedrock at 20260607T080910Z", s.Region, s.Service, s.Time)
		}
		for _, name := range []string{"content-type", "host", "x-amz-content-sha256", "x-amz-date", "x-amz-security-token"} {
			if !slices.Contains(s.Headers, name) {
				t.Errorf("signed %v, want %s among them", s.Headers, name)
			}
		}
	}
	sign(exampleSecret)
	secrets.set(keyRef(), "rotated-key")
	sign("rotated-key")

	secrets.drop(tokenRef())
	wantAuthError(t, g.Sign(t.Context(), emit.NoopExcluder(), converse("{}"), at), errTokenGone, "credentials.sigv4.sessionToken")
	secrets.drop(keyRef())
	wantAuthError(t, g.Sign(t.Context(), emit.NoopExcluder(), converse("{}"), at), errKeyGone, "credentials.sigv4.secretAccessKey")
}

// wantAuthError fails unless err is target with RZ-AUTH-020 and names what.
func wantAuthError(t *testing.T, err, target error, what string) {
	t.Helper()
	if code, _ := errcode.CodeOf(err); code != CodeUpstreamAuth || !errors.Is(err, target) || !strings.Contains(err.Error(), what) {
		t.Errorf("error = %v, want %v with %s naming %s", err, target, CodeUpstreamAuth, what)
	}
}

// TestSignerKeyless: the web-identity and instance-metadata sources serve
// an AIProvider from a registry entry of its own, which a Policy of the
// same name and parameters does not share; the held credentials sign later
// attempts, and closing the last Signer ends the entry.
func TestSignerKeyless(t *testing.T) {
	h := newKeyless(t)
	verify := func(g *Signer, k awssig.Keys) {
		t.Helper()
		r := converse("{}")
		if err := g.Sign(t.Context(), emit.NoopExcluder(), r, h.clk.Now()); err != nil {
			t.Fatalf("Sign: %v", err)
		}
		if _, err := awssig.Verify(r, []byte("{}"), k); err != nil {
			t.Errorf("the signature does not verify: %v", err)
		}
	}
	web := &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: testRoleARN, WebIdentityTokenFile: h.tokens}
	g := signer(t, h.src, web, upstreamcred.Holder{Log: nil})
	keys := awssig.Keys{AccessKeyID: stsKeyID + "1", SecretAccessKey: "sts-secret-1", SessionToken: "sts-token-1"} //nolint:gosec // G101: what the test's STS hands out.
	verify(g, keys)
	verify(g, keys)
	if n := len(h.sts.requests()); n != 1 {
		t.Errorf("%d fetches for two attempts, want the held credentials used again", n)
	}
	same := signer(t, h.src, web, upstreamcred.Holder{})
	verify(same, keys)
	if n := h.reg.Len(); n != 1 {
		t.Errorf("two snapshots of one AIProvider hold %d entries, want 1", n)
	}

	cfg := h.webConfig()
	cfg.Service = "bedrock"
	policy := h.build(testProvider, cfg)
	if n := h.reg.Len(); n != 2 {
		t.Errorf("an AIProvider and a Policy of one name hold %d entries, want one each", n)
	}
	_ = policy.Close()
	_, _ = g.Close(), g.Close()
	if n := h.reg.Len(); n != 1 {
		t.Errorf("%d entries after one of two Signers closed twice, want 1", n)
	}
	_ = same.Close()
	if n := h.reg.Len(); n != 0 {
		t.Errorf("%d entries after the last Signer closed, want 0", n)
	}

	imds := signer(t, h.src, &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsInstanceMetadata}, upstreamcred.Holder{})
	verify(imds, awssig.Keys{AccessKeyID: imdsKeyID, SecretAccessKey: "imds-secret", SessionToken: "imds-token"})
}

// TestKeylessWaitIsNoGatewayTime: the time which a request waits for STS or for
// the instance metadata service is none that the gateway adds
// (docs/architecture/10-observability.md "Gateway-added time"), for the Filter and
// for the Signer of an AIProvider.
func TestKeylessWaitIsNoGatewayTime(t *testing.T) {
	const own = 3 * time.Millisecond
	for _, source := range []v1alpha1.SigV4Credentials{v1alpha1.SigV4CredentialsWebIdentity, v1alpha1.SigV4CredentialsInstanceMetadata} {
		for name, sign := range map[string]func(*testing.T, *keylessHarness, *v1alpha1.AuthUpstreamSigV4Config, *filtertest.Exchange){
			"Filter": func(t *testing.T, h *keylessHarness, cfg *v1alpha1.AuthUpstreamSigV4Config, x *filtertest.Exchange) {
				t.Helper()
				signOn(t, h.build(testPolicy, cfg).Filter, x)
			},
			"Signer": func(t *testing.T, h *keylessHarness, cfg *v1alpha1.AuthUpstreamSigV4Config, x *filtertest.Exchange) {
				t.Helper()
				g := signer(t, h.src, &v1alpha1.AISigV4{
					Region: cfg.Region, Source: cfg.Credentials, RoleARN: cfg.RoleARN, WebIdentityTokenFile: cfg.WebIdentityTokenFile,
				}, upstreamcred.Holder{})
				if err := g.Sign(t.Context(), x.Excluder(), converse("{}"), h.clk.Now()); err != nil {
					t.Fatal(err)
				}
			},
		} {
			t.Run(string(source)+"/"+name, func(t *testing.T) {
				h := newKeyless(t)
				for _, s := range []*awsServer{h.sts, h.imds} {
					answer := *s.respond.Load()
					s.setResponder(func(n int, r awsRequest, w http.ResponseWriter) {
						h.clk.Advance(200 * time.Millisecond)
						answer(n, r, w)
					})
				}
				cfg := h.webConfig()
				if source == v1alpha1.SigV4CredentialsInstanceMetadata {
					cfg = imdsConfig()
				}
				x := leg(converse("{}"))
				x.Timer.Reset(h.clk.Now())
				h.clk.Advance(own)
				sign(t, h, cfg, x)
				if d, ok := x.Timer.Result(h.clk.Now()); !ok || d != own {
					t.Errorf("the gateway added %v (%t), want %v: the rest was the credential endpoint's", d, ok, own)
				}
			})
		}
	}
}

// TestSignerKeylessFailure: credentials that STS refuses fail the attempt
// with RZ-AUTH-020 and are counted in the handles of the AIProvider, and
// neither the error nor the log holds what STS or the Node sent.
func TestSignerKeylessFailure(t *testing.T) {
	h := newKeyless(t)
	h.sts.setResponder(stsError(http.StatusForbidden, "AccessDenied"))
	failures := &recCounter{}
	g := signer(t, h.src, &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: testRoleARN, WebIdentityTokenFile: h.tokens}, upstreamcred.Holder{Failures: failures})
	err := g.Sign(t.Context(), emit.NoopExcluder(), converse("{}"), h.clk.Now())
	if code, _ := errcode.CodeOf(err); code != CodeUpstreamAuth || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("Sign = %v, want %s with the STS error code", err, CodeUpstreamAuth)
	}
	h.waitFetches(1)
	if n := failures.n.Load(); n != 1 {
		t.Errorf("failures counter = %d, want 1", n)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, `"resource_kind":"AIProvider"`) || !strings.Contains(logs, `"resource_name":"`+testProvider+`"`) {
		t.Errorf("log = %s, want the warning to name the AIProvider", logs)
	}
	for _, leak := range []string{"sts-secret-leak", "projected-token-1"} {
		if strings.Contains(logs+err.Error(), leak) {
			t.Errorf("%q reached the log or the error: %s %v", leak, logs, err)
		}
	}
}

// TestSignerRecordsFailures: a failed fetch for an AIProvider counts by what kept
// the Node from credentials: a token file it cannot use, no connection, an endpoint
// that refuses it or cannot serve it now, or an answer without usable credentials.
func TestSignerRecordsFailures(t *testing.T) {
	const web, instance = v1alpha1.SigV4CredentialsWebIdentity, v1alpha1.SigV4CredentialsInstanceMetadata
	in := func(d time.Duration) string { return keylessStart().Add(d).Format(time.RFC3339) }
	answer := func(status int, body string) func(int, awsRequest, http.ResponseWriter) {
		return func(_ int, _ awsRequest, w http.ResponseWriter) { writeBody(w, status, "text/plain", body) }
	}
	// steps answers IMDSv2: the session token, the listing and the credentials.
	steps := func(bodies ...string) func(int, awsRequest, http.ResponseWriter) {
		return func(n int, _ awsRequest, w http.ResponseWriter) {
			writeBody(w, http.StatusOK, "text/plain", bodies[n-1])
		}
	}
	for _, tt := range []struct {
		name   string
		source v1alpha1.SigV4Credentials
		// respond answers in place of the endpoint of the source; nil leaves it.
		respond func(int, awsRequest, http.ResponseWriter)
		set     func(*keylessHarness)
		want    int
	}{
		{"no token file", web, nil, func(h *keylessHarness) { h.tokens += "-absent" }, emit.AIRefreshSecret},
		{"an empty token file", web, nil, func(h *keylessHarness) { h.writeToken(" \n") }, emit.AIRefreshSecret},
		{"a token file that is too long", web, nil, func(h *keylessHarness) { h.writeToken(strings.Repeat("t", MaxResponseBytes+1)) }, emit.AIRefreshSecret},
		{"a certificate that does not verify", web, nil, func(h *keylessHarness) { h.src.TLS = nil }, emit.AIRefreshConnect},
		{"an address that the guard refuses", instance, nil, func(h *keylessHarness) { h.src.Guard = nil }, emit.AIRefreshConnect},
		{"a connection that breaks", web, func(int, awsRequest, http.ResponseWriter) { panic(http.ErrAbortHandler) }, nil, emit.AIRefreshConnect},
		{"refused by STS", web, stsError(http.StatusForbidden, "AccessDenied"), nil, emit.AIRefreshDenied},
		{"an expired token", web, stsError(http.StatusBadRequest, "ExpiredTokenException"), nil, emit.AIRefreshDenied},
		{"refused by IMDSv2", instance, answer(http.StatusForbidden, ""), nil, emit.AIRefreshDenied},
		{"STS is down", web, answer(http.StatusBadGateway, ""), nil, emit.AIRefreshUnavailable},
		{"STS throttles", web, stsError(http.StatusBadRequest, "Throttling"), nil, emit.AIRefreshUnavailable},
		{"STS does not reach the identity provider", web, stsError(http.StatusBadRequest, "IDPCommunicationError"), nil, emit.AIRefreshUnavailable},
		{"STS fails", web, stsError(http.StatusBadRequest, "InternalFailure"), nil, emit.AIRefreshUnavailable},
		{"STS is unavailable by its code", web, stsError(http.StatusBadRequest, "ServiceUnavailable"), nil, emit.AIRefreshUnavailable},
		{"no XML", web, answer(http.StatusOK, "{}"), nil, emit.AIRefreshInvalid},
		{"no session token", web, answer(http.StatusOK, stsBody(stsKeyID, "k", "", in(time.Hour))), nil, emit.AIRefreshInvalid},
		{"a key ID of other characters", web, answer(http.StatusOK, stsBody("ASIA X", "k", "t", in(time.Hour))), nil, emit.AIRefreshInvalid},
		{"no time of expiry", web, answer(http.StatusOK, stsBody(stsKeyID, "k", "t", "tomorrow")), nil, emit.AIRefreshInvalid},
		{"expired", web, answer(http.StatusOK, stsBody(stsKeyID, "k", "t", in(0))), nil, emit.AIRefreshInvalid},
		{"too long", web, answer(http.StatusOK, strings.Repeat(" ", MaxResponseBytes+1)), nil, emit.AIRefreshInvalid},
		{"a redirect", web, func(_ int, _ awsRequest, w http.ResponseWriter) {
			w.Header().Set("Location", "https://127.0.0.1:1/")
			w.WriteHeader(http.StatusFound)
		}, nil, emit.AIRefreshInvalid},
		{"a session token of other characters", instance, steps("a b"), nil, emit.AIRefreshInvalid},
		{"no role", instance, steps("session", "\n"), nil, emit.AIRefreshInvalid},
		{"no JSON", instance, steps("session", "role", "<xml/>"), nil, emit.AIRefreshInvalid},
		{"credentials that failed", instance, steps("session", "role", imdsCreds("Failure", "k", "t", in(time.Hour))), nil, emit.AIRefreshInvalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newKeyless(t)
			endpoint := h.sts
			if tt.source == instance {
				endpoint = h.imds
			}
			if tt.respond != nil {
				endpoint.setResponder(tt.respond)
			}
			if tt.set != nil {
				tt.set(h)
			}
			cfg := &v1alpha1.AISigV4{Region: "eu-west-1", Source: tt.source}
			if tt.source == web {
				cfg.RoleARN, cfg.WebIdentityTokenFile = testRoleARN, h.tokens
			}
			reasons := &recReasons{}
			g := signer(t, h.src, cfg, upstreamcred.Holder{Reasons: reasons.handles()})
			if err := g.Sign(t.Context(), emit.NoopExcluder(), converse("{}"), h.clk.Now()); err == nil {
				t.Fatal("Sign got credentials, want a failed fetch")
			}
			h.waitFetches(1)
			reasons.only(t, tt.want)
		})
	}
}

// TestSignerRefusals: Signer refuses the credentials.sigv4 that validation
// refuses, a static secret the Revision does not hold and a keyless source
// without a registry, each naming the field of the AIProvider.
func TestSignerRefusals(t *testing.T) {
	bad := staticProvider()
	bad.RoleARN = testRoleARN
	half := newMemSecrets()
	half.set(keyRef(), exampleSecret)
	tests := []struct {
		name    string
		c       *v1alpha1.AISigV4
		secrets secret.Store
		code    string
		want    string
	}{
		{"a field the source does not take", bad, newMemSecrets(), CodeConfig, "credentials.sigv4.roleArn is not taken by source static"},
		{"no secret table", staticProvider(), nil, CodeUnresolved, "credentials.sigv4.secretAccessKey file:/etc/ruralz/aws/keys.json#secretAccessKey: no secret table"},
		{"an unresolved key", staticProvider(), newMemSecrets(), CodeUnresolved, "credentials.sigv4.secretAccessKey file:/etc/ruralz/aws/keys.json#secretAccessKey is not resolved"},
		{"an unresolved token", staticProvider(), half, CodeUnresolved, "credentials.sigv4.sessionToken file:/etc/ruralz/aws/keys.json#sessionToken is not resolved"},
		{"no registry", &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsInstanceMetadata}, nil, "", ErrNoCredentialSource.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, err := Sources{}.Signer(testProvider, tt.c, upstreamcred.Holder{Secrets: tt.secrets})
			if code, _ := errcode.CodeOf(err); g != nil || err == nil || code != tt.code || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Signer = %v, %v; want code %q and %q", g, err, tt.code, tt.want)
			}
		})
	}
}

// TestSignRefusals: a request that cannot be signed is RZ-AUTH-020: none at
// all, one whose body streams, and one whose source gives no key.
func TestSignRefusals(t *testing.T) {
	secrets := newMemSecrets()
	secrets.set(keyRef(), exampleSecret)
	secrets.set(tokenRef(), exampleToken)
	g := signer(t, Sources{}, staticProvider(), upstreamcred.Holder{Secrets: secrets})
	at := keylessStart()
	wantAuthError(t, g.Sign(t.Context(), emit.NoopExcluder(), nil, at), errNoRequest, "no outgoing request")
	streamed := converse("{}")
	streamed.GetBody = nil
	wantAuthError(t, g.Sign(t.Context(), emit.NoopExcluder(), streamed, at), errStreamedBody, "streams")
	secrets.set(keyRef(), " \n")
	wantAuthError(t, g.Sign(t.Context(), emit.NoopExcluder(), converse("{}"), at), errNoCredentials, "secret access key")
}

// TestSignerWaitEnds: an attempt whose context ends while its credentials
// are fetched fails with RZ-AUTH-020 instead of waiting on.
func TestSignerWaitEnds(t *testing.T) {
	reg := upstreamcred.NewRegistry(upstreamcred.Options{}) // no Run: a fetch stays pending
	g := signer(t, Sources{Registry: reg}, &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsInstanceMetadata}, upstreamcred.Holder{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	wantAuthError(t, g.Sign(ctx, emit.NoopExcluder(), converse("{}"), keylessStart()), upstreamcred.ErrWait, "credentials")
}
