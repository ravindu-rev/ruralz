// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// responseCacheDoc is the document of the rules of the Response Cache.
const responseCacheDoc = "docs/architecture/09-traffic-management-and-resilience.md#response-caching"

// blindNode is a Node whose caches cannot look for an answer: the State Store fails, or the
// provider that embeds the questions. For each failureMode it has a Route pages-<mode> with a
// cache Policy to the origin, and a Route model-<mode> with ai.semantic-cache to a model,
// which takes the requests with the mode in the header field X-Mode.
type blindNode struct {
	*gateway
	// apiKey is that of the Consumer.
	apiKey string
	// embedder embeds the questions, and writer answers them.
	embedder, writer *mockai.Server
}

// startBlind starts a blindNode. store is the address of its State Store, "" for one in the
// memory of the Node, whose provider fails then in place of the State Store.
func startBlind(t *testing.T, top *topology.Topology, o *origin, store string) *blindNode {
	t.Helper()
	n := &blindNode{gateway: &gateway{top: top, origin: o, tls: top.ClientTLS()}, apiKey: top.Canary()}
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	secrets := listenerSecrets(t, top)
	b := string(smallBundle(&smallListener{http3: servesHTTP3()}, smallUpstream{name: "plain", address: o.addr(upH1)}))
	if store != "" {
		const file = "/etc/ruralz/state-store-url"
		secrets["file:"+file] = []byte("redis://node:" + top.Canary() + "@" + store)
		b = strings.Replace(b, "\nspec:\n", "\nspec:\n  stateStore: {driver: redis, topology: standalone, url: {secretRef: {provider: file, name: "+file+"}}}\n", 1)
	}
	account := func(name string) *mockai.Server {
		key, file := top.Canary(), "/etc/ruralz/ai/"+name+".key"
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		secrets["file:"+file] = []byte(key)
		b += document("AIProvider", name, `
  dialect: openai
  baseUrl: `+mock.URL()+`
  credentials:
    apiKey: {secretRef: {provider: file, name: `+file+`}}`)
		return mock
	}
	n.embedder, n.writer = account("embedder"), account("writer")
	if store == "" {
		if err := n.embedder.SetAnswer(mockai.Embed, mockai.Answer{Failure: mockai.Broken}); err != nil {
			t.Fatal(err)
		}
	}
	b += document("Consumer", "acme", `
  credentials:
    apiKeys: [{name: primary, hash: "`+apiKeyHash(n.apiKey)+`"}]`) +
		document("Policy", "keys", `
  type: auth.api-key
  config: {header: x-api-key}`) +
		document("AIModel", "chat", `
  strategy: fallback
  candidates:
    - {name: only, provider: writer, model: chat-model}
  limits: {maxOutputTokens: 100}
  cache:
    semantic: {similarityThreshold: 0.95, ttl: 1h}`) +
		document("Upstream", "chat", `
  protocol: ai
  ai:
    surface: openai
    models: [{name: chat}]`)
	for _, mode := range []string{"open", "closed"} {
		b += document("Policy", "pages-"+mode, `
  type: cache
  failureMode: `+mode+`
  config: {}`) +
			document("Policy", "answers-"+mode, `
  type: ai.semantic-cache
  failureMode: `+mode+`
  config:
    embedding: {provider: embedder, model: embed, dimensions: 64}`) +
			document("Route", "pages-"+mode, `
  match:
    path: {prefix: /pages/`+mode+`/}
  upstreams:
    - name: plain
  policies: [{name: pages-`+mode+`}]`) +
			document("Route", "model-"+mode, `
  match:
    path: {prefix: /v1/}
    headers: [{name: x-mode, exact: `+mode+`}]
  upstreams:
    - name: chat
  policies: [{name: keys}, {name: answers-`+mode+`}]`)
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: []byte(b), Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	n.node = nodes[0]
	return n
}

// TestOnlyIfCachedUnderFailure checks a client that takes nothing but a stored answer, where
// the cache cannot look for one. It gets 504 RZ-RT-018 under either failureMode and on every
// client protocol, and neither the origin nor the model hears of it. A client that says
// nothing of the cache gets what failureMode decides.
func TestOnlyIfCachedUnderFailure(t *testing.T) {
	t.Parallel()
	node.NeedServed(t, agentTraffic())
	needsTestClock(t)
	for _, c := range []struct {
		name string
		// store returns the address of the State Store, "" for the memory of the Node.
		store func(t *testing.T, o *origin) string
		// pages says that the Response Cache fails too, and code how the code starts with
		// which failureMode closed refuses.
		pages bool
		code  string
	}{
		{"a State Store that is down", func(t *testing.T, _ *origin) string { return deadStore(t) }, true, "RZ-STS-"},
		{"a State Store that never answers", func(_ *testing.T, o *origin) string { return o.addr(upBlackhole) }, true, "RZ-STS-"},
		{"an embedding provider that fails", func(*testing.T, *origin) string { return "" }, false, "RZ-AI-014"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			t.Logf("rule: %s, %s", responseCacheDoc, semanticCacheDoc)
			top := newTopology(t)
			o := startOrigin(t, top)
			n := startBlind(t, top, o, c.store(t, o))
			for _, mode := range []string{"open", "closed"} {
				if c.pages {
					t.Run("the Response Cache, "+mode, func(t *testing.T) { caseBlindPages(t, n, mode, c.code) })
				}
				t.Run("the Semantic Cache, "+mode, func(t *testing.T) { caseBlindModel(t, n, mode, c.code) })
			}
		})
	}
}

// asks does r while the clock of the Node goes on, which ends what waits for the State Store.
func (n *blindNode) asks(t *testing.T, p proto, r request) (got *response) {
	t.Helper()
	if err := advancing(guard(t, exchangeGuard), n.top, func() error { got = n.do(t, p, r); return nil }); err != nil {
		t.Fatal(err)
	}
	return got
}

// wantDecided checks what failureMode decides for a client that says nothing of the cache:
// the answer itself, or 503 with a code that starts with code.
func wantDecided(t *testing.T, r *response, mode, code string) {
	t.Helper()
	switch {
	case mode == "open" && r.Status != http.StatusOK,
		mode == "closed" && (r.Status != http.StatusServiceUnavailable || !strings.Contains(string(r.Body), `"code":"`+code)):
		t.Errorf("without only-if-cached the client gets %v with %q, want what failureMode %s decides", r, r.Body, mode)
	}
}

// caseBlindPages runs TestOnlyIfCachedUnderFailure on the Response Cache under mode.
func caseBlindPages(t *testing.T, n *blindNode, mode, code string) {
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		id := n.origin.newCase()
		target := "/pages/" + mode + "/" + bOK
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := n.asks(t, p, request{Method: method, Target: target, Header: withCase(id, [2]string{"Cache-Control", "only-if-cached"})})
			wantProblem(t, r, http.StatusGatewayTimeout, "RZ-RT-018")
			if got := r.Header.Get("Cache-Status"); got != "ruralz" {
				t.Errorf("%s: Cache-Status %q, want one that names neither a hit nor a forward", method, got)
			}
		}
		if got := len(n.origin.requests(id)); got != 0 {
			t.Errorf("the origin gets %d requests, want none", got)
		}
		wantDecided(t, n.asks(t, p, request{Target: target, Header: withCase(id)}), mode, code)
	})
}

// caseBlindModel runs TestOnlyIfCachedUnderFailure on the Semantic Cache under mode.
func caseBlindModel(t *testing.T, n *blindNode, mode, code string) {
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		ask := func(stream string, more ...[2]string) *response {
			return n.asks(t, p, request{
				Method: http.MethodPost, Target: "/v1/chat/completions",
				Header: append([][2]string{{"Content-Type", "application/json"}, {"X-Api-Key", n.apiKey}, {"X-Mode", mode}}, more...),
				Body:   []byte(`{"model":"chat","stream":` + stream + `,"messages":[{"role":"user","content":"Where is my order?"}]}`),
			})
		}
		before := n.writer.Stats().Received
		for _, stream := range []string{"false", "true"} {
			r := ask(stream, [2]string{"Cache-Control", "only-if-cached"})
			wantProblem(t, r, http.StatusGatewayTimeout, "RZ-RT-018")
			wantAPIError(t, string(v1alpha1.AIDialectOpenAI), r.Body, http.StatusGatewayTimeout, "RZ-RT-018", "")
		}
		if got := n.writer.Stats().Received - before; got != 0 {
			t.Errorf("the model gets %d requests, want none", got)
		}
		wantDecided(t, ask("false"), mode, code)
	})
}
