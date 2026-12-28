// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package credential

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The secrets of these tests, which must appear in no log and no error.
const (
	apiKey       = "provider-key-1"
	clientSecret = "client-secret-1"
	awsSecret    = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY" //nolint:gosec // G101: the keys of AWS's documentation.
	awsSession   = "session-token-1"
	// clientKey is what a client sent, which must reach no provider.
	clientKey = "key-of-the-client"
)

// tokenTTL is the lifetime of the access tokens; the registry fetches the
// next one at two thirds of it.
const tokenTTL = 10 * time.Minute

// table is a secret.Store over a map, whose values a test rotates.
type table struct {
	mu   sync.Mutex
	vals map[secret.Ref]secret.Value
}

func (s *table) set(name, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vals[secret.RefOf(ref(name).SecretRef)] = secret.NewValue([]byte(value))
}

func (s *table) drop(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.vals, secret.RefOf(ref(name).SecretRef))
}

// Get implements secret.Store.
func (s *table) Get(r secret.Ref) (secret.Value, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vals[r]
	return v, ok
}

// Watch implements secret.Store; nothing watches in these tests.
func (*table) Watch(secret.Ref, func(secret.Value) error) func() { return func() {} }

// ref is the reference of the secret name.
func ref(name string) *v1alpha1.SecretValue {
	return &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderEnv, Name: name}}
}

// logs is a log destination safe for concurrent writes.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// rig is a Factory on a fake clock, a running credential registry and an
// identity provider on loopback, with the secrets of its AIProviders.
type rig struct {
	t       *testing.T
	ca      *pki.CA
	clk     *clocktest.Fake
	reg     *upstreamcred.Registry
	idp     *mockidp.Server
	factory Factory
	secrets *table
	logs    *logs
	// fetched gets a value after every token fetch.
	fetched chan struct{}
	send    *http.Transport
}

func newRig(t *testing.T) *rig {
	t.Helper()
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	g := &rig{
		t: t, ca: ca, clk: clocktest.New(time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)), logs: &logs{},
		secrets: &table{vals: map[secret.Ref]secret.Value{}}, fetched: make(chan struct{}, 64),
	}
	// A key file ends with a newline, which is no part of the key.
	g.secrets.set("KEY", apiKey+"\n")
	g.secrets.set("CLIENT_SECRET", clientSecret)
	g.secrets.set("AWS_SECRET", awsSecret+"\n")
	g.secrets.set("AWS_SESSION", awsSession+"\n")
	g.reg = upstreamcred.NewRegistry(upstreamcred.Options{
		Clock: g.clk, Logger: slog.New(slog.NewJSONHandler(g.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		AfterFetch: func() {
			select {
			case g.fetched <- struct{}{}:
			default:
			}
		},
	})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- g.reg.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("the registry ended with %v", err)
		}
	})
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	config, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	g.idp, err = mockidp.Start(t.Context(), mockidp.Config{
		TLS: config, Clients: map[string]string{"gateway": clientSecret}, TokenTTL: tokenTTL, Now: g.clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.idp.Close() })
	guard, err := egress.ParseAllow("127.0.0.1/32")
	if err != nil {
		t.Fatal(err)
	}
	g.factory = Factory{
		Registry: g.reg, Guard: guard, TLS: tlsconf.Client(ca.Pool()), Clock: g.clk,
		NodeID: func() string { return "node-1" },
	}
	client, err := pki.ClientTLS(ca, nil)
	if err != nil {
		t.Fatal(err)
	}
	g.send = &http.Transport{TLSClientConfig: client, ForceAttemptHTTP2: true}
	t.Cleanup(g.send.CloseIdleConnections)
	return g
}

// start runs the mock of a provider whose account takes c.
func (g *rig) start(d v1alpha1.AIDialect, c mockai.Credentials) *mockai.Server {
	g.t.Helper()
	leaf, err := g.ca.Server("127.0.0.1")
	if err != nil {
		g.t.Fatal(err)
	}
	config, err := leaf.ServerTLS(nil)
	if err != nil {
		g.t.Fatal(err)
	}
	s, err := mockai.Start(g.t.Context(), mockai.Config{Dialect: d, TLS: config, Credentials: c})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = s.Close() })
	return s
}

// build returns the Credential of an AIProvider at base.
func (g *rig) build(name string, d v1alpha1.AIDialect, base string, c *v1alpha1.AICredentials) *Credential {
	g.t.Helper()
	out, err := g.factory.Build(name, &v1alpha1.AIProviderSpec{Dialect: d, BaseURL: base, Credentials: c}, upstreamcred.Holder{Secrets: g.secrets})
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { _ = out.Close() })
	return out
}

// waitFetch waits until one more token fetch ended.
func (g *rig) waitFetch() {
	g.t.Helper()
	select {
	case <-g.fetched:
	case <-g.t.Context().Done():
		g.t.Fatal("no token fetch ended")
	}
}

// token returns the n-th token the identity provider issued, from 1.
func (g *rig) token(n int) string {
	g.t.Helper()
	issued := g.idp.TokenRequests()
	if len(issued) < n {
		g.t.Fatalf("%d token requests, want %d", len(issued), n)
	}
	return issued[n-1].AccessToken
}

// roundTrip sends r as the Node sends an attempt and returns the status.
func (g *rig) roundTrip(r *http.Request) int {
	g.t.Helper()
	res, err := g.send.RoundTrip(r)
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if _, err := io.Copy(io.Discard, res.Body); err != nil {
		g.t.Fatal(err)
	}
	return res.StatusCode
}

// call is a request that a dialect answers.
type call struct{ path, body string }

// callOf returns a call that generates, for the dialect d.
func callOf(d v1alpha1.AIDialect) call {
	const messages = `"messages":[{"role":"user","content":"hi"}]`
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return call{"/v1/messages", `{"model":"m","max_tokens":9,` + messages + `}`}
	case v1alpha1.AIDialectGemini:
		return call{"/v1beta/models/m:generateContent", `{"contents":[{"parts":[{"text":"hi"}]}]}`}
	case v1alpha1.AIDialectBedrock:
		return call{"/model/arn%3Aaws%3Abedrock%3Aeu-west-1%3A1%3Ainference-profile%2Fm/converse", `{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`}
	case v1alpha1.AIDialectOllama:
		return call{"/api/chat", `{"model":"m","stream":false,` + messages + `}`}
	default:
		return call{"/v1/chat/completions", `{"model":"m",` + messages + `}`}
	}
}

// request builds the request of an attempt to base that still carries
// everything a client could authenticate by, in every place and letter case.
func request(ctx context.Context, t *testing.T, base string, c call) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, base+c.path, strings.NewReader(c.body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header = http.Header{
		"Content-Type": {"application/json"}, "Accept": {"application/json"}, "Anthropic-Version": {"2023-06-01"},
		"Authorization": {"Bearer " + clientKey}, "authorization": {"Basic " + clientKey}, "X-Api-Key": {clientKey, clientKey},
		"x-goog-api-key": {clientKey}, "X-Amz-Security-Token": {clientKey}, "x-amz-date": {"20260101T000000Z"},
		"Api-Key": {clientKey}, "Cookie": {"session=" + clientKey}, "Proxy-Authorization": {"Basic " + clientKey},
	}
	r.Trailer, r.ContentLength = http.Header{"X-Api-Key": {clientKey}}, -1
	return r
}

// arrived returns the header of the newest call s received, without what
// net/http adds to every request, and how the call authenticated.
func arrived(t *testing.T, s *mockai.Server) (http.Header, mockai.Call) {
	t.Helper()
	calls := s.Calls()
	if len(calls) == 0 {
		t.Fatal("no call arrived")
	}
	c := calls[len(calls)-1]
	h := c.Header.Clone()
	for _, name := range []string{"Accept-Encoding", "Content-Length", "User-Agent"} {
		h.Del(name)
	}
	return h, c
}

// equal compares two headers field by field.
func equal(a, b http.Header) bool {
	return maps.EqualFunc(a, b, slices.Equal)
}

// awsKeys are the keys of the bedrock account.
func awsKeys(session string) awssig.Keys {
	return awssig.Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: awsSecret, SessionToken: session}
}

// keyed, oauth and signed are the credentials of an AIProvider.
func keyed() *v1alpha1.AICredentials { return &v1alpha1.AICredentials{APIKey: ref("KEY")} }

func (g *rig) oauth() *v1alpha1.AICredentials {
	url, client := g.idp.TokenURL(), "gateway"
	return &v1alpha1.AICredentials{OAuth2: &v1alpha1.AuthUpstreamOAuth2Config{
		TokenURL: &url, ClientID: &client, ClientSecret: ref("CLIENT_SECRET"), Scopes: []string{"llm"},
	}}
}

func signed(session bool) *v1alpha1.AICredentials {
	s := &v1alpha1.AISigV4{
		Region: "eu-west-1", Source: v1alpha1.SigV4CredentialsStatic, AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: ref("AWS_SECRET"),
	}
	if session {
		s.SessionToken = ref("AWS_SESSION")
	}
	return &v1alpha1.AICredentials{SigV4: s}
}
