// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package credential

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestAttach checks, field by field, what arrives at a provider of every
// dialect under every kind of credential it takes: the headers the attempt
// had, the one credential of the provider in the field the dialect takes it
// in, and nothing a client authenticated by, in whatever letter case or
// place it was. A retry of the same request carries one credential too.
func TestAttach(t *testing.T) {
	const (
		openAI, anthropic, gemini = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
		bedrock, mistral, ollama  = v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama
	)
	type kind int
	const (
		none kind = iota
		key
		token
		static
		session
	)
	for _, tt := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		kind    kind
		field   string // the field of the credential
		value   string // its value; "" for a signature
	}{
		{"openai key", openAI, key, "Authorization", "Bearer " + apiKey},
		{"anthropic key", anthropic, key, "X-Api-Key", apiKey},
		{"gemini key", gemini, key, "X-Goog-Api-Key", apiKey},
		{"bedrock key", bedrock, key, "Authorization", "Bearer " + apiKey},
		{"mistral key", mistral, key, "Authorization", "Bearer " + apiKey},
		{"ollama key", ollama, key, "Authorization", "Bearer " + apiKey},
		{"ollama without credentials", ollama, none, "", ""},
		{"openai token", openAI, token, "Authorization", "Bearer "},
		{"anthropic token", anthropic, token, "Authorization", "Bearer "},
		{"gemini token", gemini, token, "Authorization", "Bearer "},
		{"mistral token", mistral, token, "Authorization", "Bearer "},
		{"ollama token", ollama, token, "Authorization", "Bearer "},
		{"bedrock signature", bedrock, static, "Authorization", ""},
		{"bedrock signature of a session", bedrock, session, "Authorization", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := newRig(t)
			var account mockai.Credentials
			var creds *v1alpha1.AICredentials
			how := mockai.AuthNone
			switch tt.kind {
			case key:
				account, creds, how = mockai.Credentials{APIKey: apiKey}, keyed(), mockai.AuthKey
			case token:
				account = mockai.Credentials{Token: func(s string) bool { return s == g.token(1) }}
				creds, how = g.oauth(), mockai.AuthToken
			case static:
				account, creds, how = mockai.Credentials{AWS: awsKeys(""), Region: "eu-west-1"}, signed(false), mockai.AuthSignature
			case session:
				account, creds, how = mockai.Credentials{AWS: awsKeys(awsSession), Region: "eu-west-1"}, signed(true), mockai.AuthSignature
			default:
			}
			s := g.start(tt.dialect, account)
			c := g.build("account", tt.dialect, s.URL(), creds)
			call := callOf(tt.dialect)
			r := request(t.Context(), t, s.URL(), call)
			for _, attempt := range []string{"the attempt", "its retry"} {
				if err := c.Attach(t.Context(), emit.NoopExcluder(), r); err != nil {
					t.Fatalf("Attach of %s: %v", attempt, err)
				}
				if status := g.roundTrip(r); status != http.StatusOK {
					t.Fatalf("%s got %d: %s", attempt, status, s.Calls()[len(s.Calls())-1].Problem)
				}
				got, sent := arrived(t, s)
				want := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}, "Anthropic-Version": {"2023-06-01"}}
				switch tt.kind {
				case none:
				case token:
					want.Set(tt.field, tt.value+g.token(1))
				case static, session:
					sum := sha256.Sum256([]byte(call.body))
					want.Set("X-Amz-Date", g.clk.Now().Format("20060102T150405Z"))
					want.Set("X-Amz-Content-Sha256", hex.EncodeToString(sum[:]))
					if tt.kind == session {
						want.Set("X-Amz-Security-Token", awsSession)
					}
					// The mock checked the signature; its scope is the Region of the
					// provider and the service bedrock.
					want.Set(tt.field, got.Get(tt.field))
					scope := "Credential=AKIDEXAMPLE/" + g.clk.Now().Format("20060102") + "/eu-west-1/bedrock/aws4_request,"
					if !strings.Contains(got.Get(tt.field), scope) {
						t.Errorf("%s = %q, want the scope %s", tt.field, got.Get(tt.field), scope)
					}
				default:
					want.Set(tt.field, tt.value)
				}
				if !equal(got, want) {
					t.Errorf("%s arrived with\n%v\nwant\n%v", attempt, got, want)
				}
				if sent.Auth != how || string(sent.Body) != call.body {
					t.Errorf("%s authenticated by %q with the body %s", attempt, sent.Auth, sent.Body)
				}
				// A retry is signed anew, at its own time.
				g.clk.Advance(time.Minute)
				if r.GetBody != nil {
					body, err := r.GetBody()
					if err != nil {
						t.Fatal(err)
					}
					r.Body = body
				}
			}
		})
	}
}

// TestFetched covers which credentials the Node fetches, whose age and failures it
// measures: an access token and the keyless AWS credentials, and no secret of the
// Revision.
func TestFetched(t *testing.T) {
	for name, tt := range map[string]struct {
		creds *v1alpha1.AICredentials
		want  bool
	}{
		"none":              {nil, false},
		"an API key":        {keyed(), false},
		"static AWS keys":   {signed(false), false},
		"a token":           {&v1alpha1.AICredentials{OAuth2: &v1alpha1.AuthUpstreamOAuth2Config{}}, true},
		"web identity":      {&v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{Source: v1alpha1.SigV4CredentialsWebIdentity}}, true},
		"instance metadata": {&v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{Source: v1alpha1.SigV4CredentialsInstanceMetadata}}, true},
	} {
		if got := Fetched(&v1alpha1.AIProviderSpec{Credentials: tt.creds}); got != tt.want {
			t.Errorf("%s: Fetched = %t, want %t", name, got, tt.want)
		}
	}
}

// TestAttachReadsRotatedSecrets: a secret that rotates in the Revision's
// table goes out from the next attempt on, without another Build: an API
// key, and a secret access key under the same access key ID.
func TestAttachReadsRotatedSecrets(t *testing.T) {
	g := newRig(t)
	keys := g.start(v1alpha1.AIDialectAnthropic, mockai.Credentials{APIKey: apiKey})
	key := g.build("keyed", v1alpha1.AIDialectAnthropic, keys.URL(), keyed())
	account := mockai.Credentials{AWS: awsKeys(awsSession), Region: "eu-west-1"}
	signatures := g.start(v1alpha1.AIDialectBedrock, account)
	signature := g.build("signed", v1alpha1.AIDialectBedrock, signatures.URL(), signed(true))
	send := func(c *Credential, s *mockai.Server, d v1alpha1.AIDialect) int {
		r := request(t.Context(), t, s.URL(), callOf(d))
		if err := c.Attach(t.Context(), emit.NoopExcluder(), r); err != nil {
			t.Fatal(err)
		}
		return g.roundTrip(r)
	}
	if got := send(key, keys, v1alpha1.AIDialectAnthropic); got != http.StatusOK {
		t.Errorf("the first key gets %d", got)
	}
	if got := send(signature, signatures, v1alpha1.AIDialectBedrock); got != http.StatusOK {
		t.Errorf("the first signature gets %d", got)
	}
	account.AWS.SecretAccessKey, account.AWS.SessionToken = "rotated", "session-token-2"
	if err := errors.Join(keys.SetCredentials(mockai.Credentials{APIKey: "provider-key-2"}), signatures.SetCredentials(account)); err != nil {
		t.Fatal(err)
	}
	g.secrets.set("KEY", "provider-key-2")
	g.secrets.set("AWS_SECRET", "rotated")
	g.secrets.set("AWS_SESSION", "session-token-2")
	if got := send(key, keys, v1alpha1.AIDialectAnthropic); got != http.StatusOK {
		t.Errorf("the rotated key gets %d", got)
	}
	if got := send(signature, signatures, v1alpha1.AIDialectBedrock); got != http.StatusOK {
		t.Errorf("the rotated signature gets %d", got)
	}
}

// TestAttachRefreshesTokens: the token of a provider is refreshed at two
// thirds of its lifetime, once for all snapshots that hold the provider, and
// the next attempt sends the new one.
func TestAttachRefreshesTokens(t *testing.T) {
	g := newRig(t)
	s := g.start(v1alpha1.AIDialectGemini, mockai.Credentials{Token: func(v string) bool { return v == g.token(1) }})
	first := g.build("vertex", v1alpha1.AIDialectGemini, s.URL(), g.oauth())
	second := g.build("vertex", v1alpha1.AIDialectGemini, s.URL(), g.oauth())
	send := func(c *Credential) int {
		r := request(t.Context(), t, s.URL(), callOf(v1alpha1.AIDialectGemini))
		if err := c.Attach(t.Context(), emit.NoopExcluder(), r); err != nil {
			t.Fatal(err)
		}
		return g.roundTrip(r)
	}
	for name, c := range map[string]*Credential{"the first snapshot": first, "the second snapshot": second} {
		if got := send(c); got != http.StatusOK {
			t.Errorf("%s gets %d", name, got)
		}
	}
	g.waitFetch()
	refresh := g.clk.Now().Add(tokenTTL * 2 / 3)
	if err := g.clk.BlockUntilDue(t.Context(), refresh); err != nil {
		t.Fatal(err)
	}
	g.clk.Set(refresh)
	g.waitFetch()
	if n := len(g.idp.TokenRequests()); n != 2 {
		t.Fatalf("%d tokens fetched, want the first and its refresh", n)
	}
	if g.token(1) == g.token(2) {
		t.Fatal("the refresh returned the same token")
	}
	if err := s.SetCredentials(mockai.Credentials{Token: func(v string) bool { return v == g.token(2) }}); err != nil {
		t.Fatal(err)
	}
	if got := send(second); got != http.StatusOK {
		t.Errorf("the refreshed token gets %d", got)
	}
}

// waits is an Excluder that counts what is marked on it.
type waits struct{ entered, left int }

func (w *waits) Enter(time.Time) { w.entered++ }
func (w *waits) Leave(time.Time) { w.left++ }

// TestAttachMarksItsWait: an attempt marks that it waits for a credential the Node
// has to get first, also when it gets none, and nothing with one that the Node has.
func TestAttachMarksItsWait(t *testing.T) {
	g := newRig(t)
	keyless := &v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{
		Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity,
		RoleARN: "arn:aws:iam::123456789012:role/gateway", WebIdentityTokenFile: filepath.Join(t.TempDir(), "missing"),
	}}
	for _, tt := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		creds   *v1alpha1.AICredentials
		// first is how often the first attempt waits, and fails that it gets
		// no credential.
		first int
		fails bool
	}{
		{"token", v1alpha1.AIDialectGemini, g.oauth(), 1, false},
		{"web identity without its token file", v1alpha1.AIDialectBedrock, keyless, 1, true},
		{"key", v1alpha1.AIDialectOpenAI, keyed(), 0, false},
		{"static signature", v1alpha1.AIDialectBedrock, signed(false), 0, false},
		{"no credentials", v1alpha1.AIDialectOllama, nil, 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := g.build(tt.name, tt.dialect, "https://llm.example", tt.creds)
			for i, want := range []int{tt.first, 0} {
				w := &waits{}
				err := c.Attach(t.Context(), w, request(t.Context(), t, "https://llm.example", callOf(tt.dialect)))
				if (err != nil) != tt.fails {
					t.Fatalf("attempt %d: Attach = %v", i+1, err)
				}
				if w.entered != want || w.left != want {
					t.Errorf("attempt %d marks %d waits and %d ends, want %d", i+1, w.entered, w.left, want)
				}
			}
		})
	}
}

// TestAttachWithoutToken: a token endpoint that refuses the Node fails the
// attempt with RZ-AUTH-020 before anything reaches the provider, names the
// AIProvider in one log entry and holds no secret there or in the error; it
// is asked again no sooner than after the shortest interval between two
// fetches.
func TestAttachWithoutToken(t *testing.T) {
	g := newRig(t)
	s := g.start(v1alpha1.AIDialectGemini, mockai.Credentials{Token: func(v string) bool { return v == g.token(3) }})
	g.idp.SetTokenOverride(mockidp.Override{Status: http.StatusUnauthorized, Body: []byte(`{"error":"invalid_client"}`)})
	c := g.build("vertex", v1alpha1.AIDialectGemini, s.URL(), g.oauth())
	attach := func() (*http.Request, error) {
		r := request(t.Context(), t, s.URL(), callOf(v1alpha1.AIDialectGemini))
		return r, c.Attach(t.Context(), emit.NoopExcluder(), r)
	}
	for _, want := range []error{nil, upstreamcred.ErrHoldoff} {
		r, err := attach()
		if code, _ := errcode.CodeOf(err); code != CodeNotObtained || want != nil && !errors.Is(err, want) {
			t.Errorf("Attach = %v, want %s (%v)", err, CodeNotObtained, want)
		}
		clean(t, r, err)
		if want == nil {
			g.waitFetch()
		}
	}
	if n := len(g.idp.TokenRequests()); n != 1 {
		t.Errorf("%d token requests, want 1: the second attempt came too soon for another", n)
	}
	g.clk.Advance(upstreamcred.MinFetchInterval)
	if _, err := attach(); err == nil {
		t.Error("a second refusal attached a token")
	}
	g.waitFetch()
	if got := g.logs.String(); strings.Count(got, "\n") != 2 || strings.Count(got, `"resource_kind":"AIProvider","resource_name":"vertex"`) != 2 {
		t.Errorf("logged\n%s\nwant one entry per refusal, with the name of the AIProvider", got)
	}
	if n := s.Stats().Received; n != 0 {
		t.Errorf("%d calls reached the provider without a credential", n)
	}
	g.idp.SetTokenOverride(mockidp.Override{})
	g.clk.Advance(upstreamcred.MinFetchInterval)
	r, err := attach()
	if err != nil {
		t.Fatal(err)
	}
	if got := g.roundTrip(r); got != http.StatusOK {
		t.Errorf("the first token gets %d", got)
	}
	hidden(t, g.logs.String())
}

// TestAttachEndsWithItsAttempt: an attempt whose context ends while it waits
// for a token fails with the cause in the chain, so its caller tells it from
// a provider it cannot authenticate to.
func TestAttachEndsWithItsAttempt(t *testing.T) {
	g := newRig(t)
	c := g.build("vertex", v1alpha1.AIDialectGemini, "https://llm.example", g.oauth())
	ctx, cancel := context.WithCancelCause(t.Context())
	cause := errors.New("the client left")
	cancel(cause)
	r := request(t.Context(), t, "https://llm.example", callOf(v1alpha1.AIDialectGemini))
	err := c.Attach(ctx, emit.NoopExcluder(), r)
	if code, _ := errcode.CodeOf(err); code != CodeNotObtained || !errors.Is(err, cause) {
		t.Errorf("Attach = %v, want %s caused by %v", err, CodeNotObtained, cause)
	}
	clean(t, r, err)
}

// TestAttachOnlyToTheBaseURL: a credential goes to the origin of the
// provider's base URL alone. A request for another scheme, host or port, or
// with the Host field of another host, gets none, and loses the client's.
func TestAttachOnlyToTheBaseURL(t *testing.T) {
	g := newRig(t)
	const base = "https://llm.example/v1/projects/p"
	c := g.build("account", v1alpha1.AIDialectAnthropic, base, keyed())
	for _, tt := range []struct {
		name    string
		change  func(*http.Request)
		reaches bool
	}{
		{"the base URL", func(*http.Request) {}, true},
		{"its host in capitals", func(r *http.Request) { r.URL.Host = "LLM.Example" }, true},
		{"its port written out", func(r *http.Request) { r.URL.Host = "llm.example:443" }, true},
		{"its host in the Host field", func(r *http.Request) { r.Host = "llm.example:443" }, true},
		{"another path of the host", func(r *http.Request) { r.URL.Path = "/v2" }, true},
		{"another host", func(r *http.Request) { r.URL.Host = "llm.example.evil.example" }, false},
		{"a host below it", func(r *http.Request) { r.URL.Host = "a.llm.example" }, false},
		{"another port", func(r *http.Request) { r.URL.Host = "llm.example:8443" }, false},
		{"cleartext", func(r *http.Request) { r.URL.Scheme = "http" }, false},
		{"cleartext on its port", func(r *http.Request) { r.URL.Scheme, r.URL.Host = "http", "llm.example:443" }, false},
		{"another host in the Host field", func(r *http.Request) { r.Host = "evil.example" }, false},
		{"another port in the Host field", func(r *http.Request) { r.Host = "llm.example:8443" }, false},
		{"no URL", func(r *http.Request) { r.URL = nil }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := request(t.Context(), t, base, callOf(v1alpha1.AIDialectAnthropic))
			r.Host, r.URL.User = "", url.UserPassword("client", clientKey)
			tt.change(r)
			err := c.Attach(t.Context(), emit.NoopExcluder(), r)
			if tt.reaches {
				if err != nil || r.Header.Get("X-Api-Key") != apiKey || r.URL.User != nil {
					t.Errorf("Attach = %v, with the header %v", err, r.Header)
				}
				return
			}
			if code, _ := errcode.CodeOf(err); code != CodeNotObtained || !errors.Is(err, ErrOrigin) {
				t.Errorf("Attach = %v, want %s", err, ErrOrigin)
			}
			clean(t, r, err)
		})
	}
}

// TestAttachUnusableKey: a key that cannot stand in a header field, or that
// has left the table, fails the attempt, not its value named.
func TestAttachUnusableKey(t *testing.T) {
	g := newRig(t)
	c := g.build("account", v1alpha1.AIDialectOpenAI, "https://llm.example", keyed())
	for name, value := range map[string]string{
		"empty": "", "white space": " \n\t", "two lines": "hidden-1\nhidden-2", "a space": "hidden 1", "not ASCII": "hidden-\u00fc", "a control byte": "hidden\x00",
	} {
		t.Run(name, func(t *testing.T) {
			g.secrets.set("KEY", value)
			r := request(t.Context(), t, "https://llm.example", callOf(v1alpha1.AIDialectOpenAI))
			err := c.Attach(t.Context(), emit.NoopExcluder(), r)
			if code, _ := errcode.CodeOf(err); code != CodeNotObtained || strings.Contains(err.Error(), "hidden") {
				t.Errorf("Attach = %v, want %s without the key", err, CodeNotObtained)
			}
			clean(t, r, err)
		})
	}
	g.secrets.drop("KEY")
	r := request(t.Context(), t, "https://llm.example", callOf(v1alpha1.AIDialectOpenAI))
	if err := c.Attach(t.Context(), emit.NoopExcluder(), r); !errors.Is(err, errGone) {
		t.Errorf("Attach = %v, want %v", err, errGone)
	}
}

// TestAttachSignsWhatIsSent: a signature covers the body, so a body that can
// be read once only, by the transport, fails the attempt.
func TestAttachSignsWhatIsSent(t *testing.T) {
	g := newRig(t)
	c := g.build("account", v1alpha1.AIDialectBedrock, "https://llm.example", signed(true))
	r := request(t.Context(), t, "https://llm.example", callOf(v1alpha1.AIDialectBedrock))
	r.Body, r.GetBody = io.NopCloser(bytes.NewReader([]byte("{}"))), nil
	err := c.Attach(t.Context(), emit.NoopExcluder(), r)
	if code, _ := errcode.CodeOf(err); code != CodeNotObtained {
		t.Errorf("Attach = %v, want %s", err, CodeNotObtained)
	}
	clean(t, r, err)
}

// TestBuildRefuses: Build refuses what validation refuses, with its code,
// and holds no token source afterwards.
func TestBuildRefuses(t *testing.T) {
	g := newRig(t)
	const base = "https://llm.example"
	keyless := &v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity}}
	insecure := g.oauth()
	address := "http://auth.example/token"
	insecure.OAuth2.TokenURL = &address
	unresolved := signed(false)
	unresolved.SigV4.SecretAccessKey = ref("NOWHERE")
	for _, tt := range []struct {
		name string
		spec v1alpha1.AIProviderSpec
		code string
		text string
	}{
		{"cleartext", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOllama, BaseURL: "http://127.0.0.1:11434"}, CodeURL, "baseUrl is not an https URL"},
		{"ollama without a place", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOllama}, CodeConfig, "needs a baseUrl"},
		{"bedrock without a place", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock, Credentials: keyed()}, CodeConfig, "needs a baseUrl"},
		{"no credentials", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: base}, CodeConfig, "needs credentials"},
		{"empty credentials", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOllama, BaseURL: base, Credentials: &v1alpha1.AICredentials{}}, CodeConfig, "none that dialect ollama takes"},
		{"a signature for openai", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: base, Credentials: signed(false)}, CodeConfig, "none that dialect openai takes"},
		{"a token for bedrock", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock, BaseURL: base, Credentials: g.oauth()}, CodeConfig, "none that dialect bedrock takes"},
		{"web identity without a role", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock, Credentials: keyless}, CodeConfig, "credentials.sigv4.roleArn"},
		{"a cleartext token endpoint", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, Credentials: insecure}, "RZ-CFG-037", "credentials.oauth2.tokenUrl"},
		{"a key that is not resolved", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, Credentials: &v1alpha1.AICredentials{APIKey: ref("NOWHERE")}}, CodeUnresolved, "credentials.apiKey env:NOWHERE"},
		{"an AWS key that is not resolved", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock, Credentials: unresolved}, CodeUnresolved, "secretAccessKey env:NOWHERE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, err := g.factory.Build("account", &tt.spec, upstreamcred.Holder{Secrets: g.secrets})
			if c != nil || err == nil {
				t.Fatalf("Build = %v, %v; want a refusal", c, err)
			}
			if code, _ := errcode.CodeOf(err); code != tt.code || !strings.Contains(err.Error(), tt.text) {
				t.Errorf("Build = %v, want %s with %q", err, tt.code, tt.text)
			}
		})
	}
	if _, err := g.factory.Build("account", &v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, Credentials: keyed()}, upstreamcred.Holder{}); err == nil {
		t.Error("Build without a secret table succeeded")
	}
	if n := g.reg.Len(); n != 0 {
		t.Errorf("the refusals left %d token sources", n)
	}
}

// TestBuildDefaults: without a baseUrl the credential goes to the public API
// of the dialect, for bedrock to the endpoint of the Region it signs for.
func TestBuildDefaults(t *testing.T) {
	g := newRig(t)
	for d, tt := range map[v1alpha1.AIDialect]struct {
		creds *v1alpha1.AICredentials
		base  string
	}{
		v1alpha1.AIDialectOpenAI:    {keyed(), "https://api.openai.com"},
		v1alpha1.AIDialectAnthropic: {keyed(), "https://api.anthropic.com"},
		v1alpha1.AIDialectGemini:    {keyed(), "https://generativelanguage.googleapis.com"},
		v1alpha1.AIDialectMistral:   {keyed(), "https://api.mistral.ai"},
		v1alpha1.AIDialectBedrock:   {signed(false), "https://bedrock-runtime.eu-west-1.amazonaws.com"},
	} {
		c := g.build("account", d, "", tt.creds)
		if err := c.Attach(t.Context(), emit.NoopExcluder(), request(t.Context(), t, tt.base, callOf(d))); err != nil {
			t.Errorf("%s: Attach to %s = %v", d, tt.base, err)
		}
		if err := c.Attach(t.Context(), emit.NoopExcluder(), request(t.Context(), t, "https://llm.example", callOf(d))); !errors.Is(err, ErrOrigin) {
			t.Errorf("%s: Attach to another host = %v", d, err)
		}
	}
}

// TestCloseReleasesTokenSources: a token source lives as long as one
// snapshot holds it, and another account of a provider has its own.
func TestCloseReleasesTokenSources(t *testing.T) {
	g := newRig(t)
	const base = "https://llm.example"
	keyless := func() *v1alpha1.AICredentials {
		return &v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{
			Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsWebIdentity, RoleARN: "arn:aws:iam::111122223333:role/llm",
		}}
	}
	held := []*Credential{
		g.build("a", v1alpha1.AIDialectGemini, base, g.oauth()), g.build("a", v1alpha1.AIDialectGemini, base, g.oauth()),
		g.build("b", v1alpha1.AIDialectGemini, base, g.oauth()), g.build("c", v1alpha1.AIDialectBedrock, base, keyless()),
		g.build("d", v1alpha1.AIDialectOpenAI, base, keyed()),
	}
	for i, want := range []int{3, 3, 2, 1, 0, 0} {
		if n := g.reg.Len(); n != want {
			t.Errorf("%d token sources after %d closed, want %d", n, i, want)
		}
		if i < len(held) {
			if err := errors.Join(held[i].Close(), held[i].Close()); err != nil {
				t.Error(err)
			}
		}
	}
	r := request(t.Context(), t, base, callOf(v1alpha1.AIDialectGemini))
	err := held[0].Attach(t.Context(), emit.NoopExcluder(), r)
	if code, _ := errcode.CodeOf(err); code != CodeNotObtained || !errors.Is(err, upstreamcred.ErrClosed) {
		t.Errorf("Attach after Close = %v, want %s", err, upstreamcred.ErrClosed)
	}
	clean(t, r, err)
}

// TestAttachConcurrently: attempts of many requests share one Credential.
func TestAttachConcurrently(t *testing.T) {
	g := newRig(t)
	token := g.build("token", v1alpha1.AIDialectGemini, "https://llm.example", g.oauth())
	signature := g.build("signature", v1alpha1.AIDialectBedrock, "https://llm.example", signed(false))
	var wg sync.WaitGroup
	for range 16 {
		for d, c := range map[v1alpha1.AIDialect]*Credential{v1alpha1.AIDialectGemini: token, v1alpha1.AIDialectBedrock: signature} {
			r := request(t.Context(), t, "https://llm.example", callOf(d))
			wg.Go(func() {
				if err := c.Attach(t.Context(), emit.NoopExcluder(), r); err != nil || len(r.Header["Authorization"]) != 1 {
					t.Errorf("%s: Attach = %v with %v", d, err, r.Header["Authorization"])
				}
			})
		}
	}
	wg.Wait()
	if n := len(g.idp.TokenRequests()); n != 1 {
		t.Errorf("%d token requests, want one for all", n)
	}
	hidden(t, g.logs.String())
}

// TestCredentialFormatsNoSecret: no way to print a Credential shows what it
// holds.
func TestCredentialFormatsNoSecret(t *testing.T) {
	g := newRig(t)
	for _, c := range []*Credential{
		g.build("a", v1alpha1.AIDialectOpenAI, "https://llm.example", keyed()),
		g.build("b", v1alpha1.AIDialectBedrock, "https://llm.example", signed(true)),
		g.build("c", v1alpha1.AIDialectOpenAI, "https://llm.example", g.oauth()),
	} {
		if err := c.Attach(t.Context(), emit.NoopExcluder(), request(t.Context(), t, "https://llm.example", callOf(v1alpha1.AIDialectOpenAI))); err != nil {
			t.Fatal(err)
		}
		hidden(t, fmt.Sprintf("%v %+v %#v", c, *c, *c))
	}
}

// clean fails if r still holds a credential after the failure err, or if err
// tells one.
func clean(t *testing.T, r *http.Request, err error) {
	t.Helper()
	for name := range r.Header {
		if authenticates(name) {
			t.Errorf("the refused request still carries %s", name)
		}
	}
	if r.Trailer != nil || r.URL != nil && r.URL.User != nil {
		t.Errorf("the refused request still has the trailer %v or user information", r.Trailer)
	}
	if err != nil {
		hidden(t, err.Error())
	}
}

// hidden fails if text shows a secret of these tests.
func hidden(t *testing.T, text string) {
	t.Helper()
	for _, s := range []string{apiKey, clientSecret, awsSecret, awsSession, clientKey, "eyJ"} {
		if strings.Contains(text, s) {
			t.Errorf("%q shows a secret", text)
		}
	}
}
