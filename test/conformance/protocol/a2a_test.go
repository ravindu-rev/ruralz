// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockidp"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// agentHost is the host of the agent of the example Bundle.
const agentHost = "returns.agents.shop.example"

// agentCard is the card of the agent behind the example Bundle.
const agentCard = `{"name":"Returns","url":"https://returns.agents.shop.example/a2a","preferredTransport":"JSONRPC","capabilities":{"streaming":true}}`

// a2aGateway is a Node on the example Bundle of an A2A agent with the agent
// behind it.
type a2aGateway struct {
	*gateway
	agent *agentPeer
	idp   *mockidp.Server
	// next lets the agent send the next event of the one stream under way.
	next chan struct{}
}

// startAgent starts an agent that speaks the JSON-RPC and the HTTP+JSON binding
// of A2A 0.3 and 1.0. A stream has two events, the second once next says so.
func startAgent(t testing.TB, next <-chan struct{}) *agentPeer {
	t.Helper()
	return startPeer(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == "/.well-known/agent-card.json" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "public, max-age=3600")
			_, _ = io.WriteString(w, agentCard)
			return
		}
		streams := strings.HasSuffix(r.URL.Path, ":stream") || strings.HasSuffix(r.URL.Path, ":subscribe")
		for _, m := range []string{"message/stream", "SendStreamingMessage", "tasks/resubscribe", "SubscribeToTask"} {
			streams = streams || strings.Contains(string(body), `"method":"`+m+`"`)
		}
		if !streams {
			w.Header().Set("Content-Type", r.Header.Get("Accept"))
			w.Header().Set("A2A-Extensions", "https://example.com/ext/v1")
			_, _ = io.WriteString(w, `{"path":"`+path.Base(r.URL.Path)+`","bytes":`+strings.Repeat("1", len(body)%7+1)+`}`) //nolint:gosec // G705: an origin that no browser asks.
			return
		}
		w.Header().Set("Content-Type", eventStreamType)
		writeEvent(w, "1", `{"result":{"statusUpdate":{"state":"working"}}}`)
		select {
		case <-next:
			writeEvent(w, "2", `{"result":{"statusUpdate":{"state":"completed"}}}`)
		case <-r.Context().Done():
		}
	})
}

// TestA2A runs the example Bundle of an A2A agent (examples/a2a-bundle) with an
// agent behind it: to the Node its traffic is HTTP and event streams.
func TestA2A(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	t.Logf("rule: %s", stanceDoc)
	top := newTopology(t)
	idp, err := top.StartIDP(mockidp.Config{})
	if err != nil {
		t.Fatal(err)
	}
	g := &a2aGateway{idp: idp, next: make(chan struct{})}
	g.agent = startAgent(t, g.next)
	g.gateway = startExample(t, top, exampleBundle(t, "a2a-bundle",
		"returns-agent.shop.svc:8080", g.agent.addr,
		"jwksUrl: https://auth.shop.example/.well-known/jwks.json", "jwksUrl: "+idp.JWKSURL(),
		"issuer: https://auth.shop.example", "issuer: "+idp.Issuer(),
	))
	t.Run("the card is public", func(t *testing.T) { caseAgentCard(t, g) })
	t.Run("a call needs a token with the scope", func(t *testing.T) { caseAgentToken(t, g, top) })
	t.Run("a call crosses as it is", func(t *testing.T) { caseAgentCalls(t, g, top) })
	t.Run("a stream crosses event by event", func(t *testing.T) { caseAgentStreams(t, g, top) })
	t.Run("a caller has 60 calls a minute", func(t *testing.T) { caseAgentRate(t, g, top) })
}

// caller returns the token of sub with the audience of the agent and scope.
func (g *a2aGateway) caller(t testing.TB, top *topology.Topology, sub, scope string) [2]string {
	t.Helper()
	return [2]string{"Authorization", "Bearer " + token(t, top, g.idp, map[string]any{"sub": sub, "aud": "https://returns.agents.shop.example/a2a", "scope": scope})}
}

func caseAgentCard(t *testing.T, g *a2aGateway) {
	eachProto(t, tlsProtos(), func(t *testing.T, p proto) {
		r := g.do(t, p, request{Target: "/.well-known/agent-card.json", Host: agentHost})
		if r.Status != http.StatusOK || string(r.Body) != agentCard || r.Header.Get("Cache-Control") != "public, max-age=3600" {
			t.Errorf("the card = %v with Cache-Control %q, want the agent's", r, r.Header.Get("Cache-Control"))
		}
		wantProblem(t, g.do(t, p, request{Target: "/.well-known/agent-card.json", Host: "other.agents.shop.example"}), http.StatusNotFound, "RZ-RT-001")
	})
	g.agent.take()
}

func caseAgentToken(t *testing.T, g *a2aGateway, top *topology.Topology) {
	mint := func(claims map[string]any) [2]string {
		return [2]string{"Authorization", "Bearer " + token(t, top, g.idp, claims)}
	}
	const audience = "https://returns.agents.shop.example/a2a"
	for _, tc := range []struct {
		name   string
		header [][2]string
		status int
		code   string
	}{
		{"no token", nil, http.StatusUnauthorized, "RZ-AUTH-001"},
		{"the token of another agent", [][2]string{mint(map[string]any{"sub": "a", "aud": "https://billing.agents.shop.example/a2a", "scope": "returns:write"})}, http.StatusUnauthorized, "RZ-AUTH-003"},
		{"another scope", [][2]string{mint(map[string]any{"sub": "a", "aud": audience, "scope": "returns:read returns:writer"})}, http.StatusForbidden, "RZ-AUTH-010"},
		{"no scope", [][2]string{mint(map[string]any{"sub": "a", "aud": audience})}, http.StatusForbidden, "RZ-AUTH-015"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range tlsProtos() {
				for _, target := range []string{"/a2a", "/a2a/message:send"} {
					r := g.do(t, p, request{Method: http.MethodPost, Target: target, Host: agentHost, Header: append([][2]string{{"Content-Type", "application/json"}}, tc.header...), Body: []byte("{}")})
					wantProblem(t, r, tc.status, tc.code)
				}
			}
		})
	}
	if got := g.agent.take(); len(got) != 0 {
		t.Errorf("the agent got %d requests", len(got))
	}
}

func caseAgentCalls(t *testing.T, g *a2aGateway, top *topology.Topology) {
	auth := g.caller(t, top, "calls", "profile returns:write")
	const a2aJSON = "application/a2a+json"
	for _, tc := range []struct {
		name, method, target, media, version, body string
	}{
		{"message/send of 0.3", http.MethodPost, "/a2a", "application/json", "", `{"jsonrpc": "2.0", "id": "1", "method": "message/send", "params": {"message": {"parts": [{"kind": "text", "text": "Zür\u00fcck"}]}}}`},
		{"SendMessage of 1.0", http.MethodPost, "/a2a", "application/json", "1.0", `{"jsonrpc":"2.0","id":1,"method":"SendMessage","params":{"message":{}}}`},
		// The Node reads no message on these Routes, so none has a form to keep.
		{"a batch", http.MethodPost, "/a2a", "application/json", "", `[{"jsonrpc":"2.0","id":1,"id":2}]`},
		{"message:send", http.MethodPost, "/a2a/message:send", a2aJSON, "1.0", `{"message":{"role":"ROLE_USER"}}`},
		{"a task", http.MethodGet, "/a2a/tasks/t-1?historyLength=2", a2aJSON, "1.0", ""},
		{"the end of a task", http.MethodPost, "/a2a/tasks/t-1:cancel", a2aJSON, "1.0", `{}`},
		{"a push notification config", http.MethodDelete, "/a2a/tasks/t-1/pushNotificationConfigs/c-1", a2aJSON, "1.0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range tlsProtos() {
				req := request{Method: tc.method, Target: tc.target, Host: agentHost, Header: [][2]string{auth, {"Accept", tc.media}, {"A2A-Extensions", "https://example.com/ext/v1"}}}
				if tc.body != "" {
					req.Body = []byte(tc.body)
					req.Header = append(req.Header, [2]string{"Content-Type", tc.media})
				}
				if tc.version != "" {
					req.Header = append(req.Header, [2]string{"A2A-Version", tc.version})
				}
				r := g.do(t, p, req)
				got := g.agent.last(t)
				if r.Status != http.StatusOK || r.Header.Get("Content-Type") != tc.media || r.Header.Get("A2A-Extensions") != "https://example.com/ext/v1" {
					t.Errorf("over %v: %v with %q, want the agent's 200", p, r, r.Header)
				}
				if got.Method != tc.method || got.RequestURI != tc.target || string(got.Body) != tc.body {
					t.Errorf("over %v the agent got %s %s %q, want %s %s %q", p, got.Method, got.RequestURI, got.Body, tc.method, tc.target, tc.body)
				}
				for _, f := range [][2]string{auth, {"Accept", tc.media}, {"A2a-Version", tc.version}, {"A2a-Extensions", "https://example.com/ext/v1"}} {
					if v := strings.Join(got.Header[f[0]], "|"); v != f[1] {
						t.Errorf("over %v the agent got %s %q, want what the caller sent", p, f[0], v)
					}
				}
			}
		})
	}
}

func caseAgentStreams(t *testing.T, g *a2aGateway, top *topology.Topology) {
	auth := g.caller(t, top, "streams", "returns:write")
	for _, tc := range []struct{ name, target, body string }{
		{"message/stream", "/a2a", `{"jsonrpc":"2.0","id":1,"method":"message/stream","params":{}}`},
		{"tasks/resubscribe behind the last event", "/a2a", `{"jsonrpc":"2.0","id":1,"method":"tasks/resubscribe","params":{"id":"t-1"}}`},
		{"SubscribeToTask", "/a2a", `{"jsonrpc":"2.0","id":1,"method":"SubscribeToTask","params":{"id":"t-1"}}`},
		{"message:stream", "/a2a/message:stream", `{"message":{}}`},
		{"tasks/{id}:subscribe", "/a2a/tasks/t-1:subscribe", `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range tlsProtos() {
				ctx := guard(t, exchangeGuard)
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.scheme()+"://"+g.addr(p)+tc.target, strings.NewReader(tc.body))
				if err != nil {
					t.Fatal(err)
				}
				req.Host = agentHost
				for _, f := range [][2]string{auth, {"Content-Type", "application/json"}, {"Accept", eventStreamType}, {"Last-Event-ID", "1"}} {
					req.Header.Set(f[0], f[1])
				}
				resp, err := g.httpClient(t, p).Do(req)
				if err != nil {
					t.Fatalf("over %v: %v", p, err)
				}
				body := bufio.NewReader(resp.Body)
				if e := readEvent(t, body); resp.Header.Get("Content-Type") != eventStreamType || e != "id: 1\ndata: {\"result\":{\"statusUpdate\":{\"state\":\"working\"}}}\n\n" {
					t.Errorf("over %v the stream begins with %q", p, e)
				}
				// The agent goes on only now, so the first event did not wait for
				// the second.
				select {
				case g.next <- struct{}{}:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if e := readEvent(t, body); e != "id: 2\ndata: {\"result\":{\"statusUpdate\":{\"state\":\"completed\"}}}\n\n" {
					t.Errorf("over %v the stream goes on with %q", p, e)
				}
				if rest, err := io.ReadAll(body); err != nil || len(rest) != 0 {
					t.Errorf("over %v the stream ends with %q, %v, want the end of a whole response", p, rest, err)
				}
				_ = resp.Body.Close()
				if got := g.agent.last(t); got.Header.Get("Last-Event-ID") != "1" || string(got.Body) != tc.body {
					t.Errorf("over %v the agent got Last-Event-ID %q and %q, want what the caller sent", p, got.Header.Get("Last-Event-ID"), got.Body)
				}
			}
		})
	}
}

// readEvent returns the text of the next event of a stream, its empty line
// included.
func readEvent(t testing.TB, r *bufio.Reader) string {
	t.Helper()
	var b strings.Builder
	for {
		line, err := r.ReadString('\n')
		b.WriteString(line)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("the stream ends behind %q: %v", b.String(), err)
		}
		if line == "\n" || err != nil {
			return b.String()
		}
	}
}

func caseAgentRate(t *testing.T, g *a2aGateway, top *topology.Topology) {
	busy, other := g.caller(t, top, "busy", "returns:write"), g.caller(t, top, "other", "returns:write")
	ctx := guard(t, exchangeGuard)
	hc := g.httpClient(t, h2TLS)
	call := func(auth [2]string) (int, http.Header, []byte) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+g.addr(h2TLS)+"/a2a/tasks", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = agentHost
		req.Header.Set(auth[0], auth[1])
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, body
	}
	for i := range 60 {
		if status, _, body := call(busy); status != http.StatusOK {
			t.Fatalf("call %d = %d %s, want the agent's 200", i+1, status, body)
		}
	}
	if status, h, body := call(busy); status != http.StatusTooManyRequests || h.Get("Retry-After") == "" || !strings.Contains(string(body), "RZ-RL-001") {
		t.Errorf("call 61 = %d %s with Retry-After %q, want 429 with RZ-RL-001", status, body, h.Get("Retry-After"))
	}
	if status, _, body := call(other); status != http.StatusOK {
		t.Errorf("the call of another caller = %d %s, want the agent's 200", status, body)
	}
}
