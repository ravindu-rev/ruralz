// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// semanticCacheDoc is the document of the rules of ai.semantic-cache.
const semanticCacheDoc = "docs/architecture/06-ai-llm-gateway.md#semantic-cache"

// replayedAPI is an API of models in which the clients of the cases ask.
type replayedAPI struct {
	// name is that of the case, of the AIModel and of the Route, which takes the requests
	// with the name in the header field X-Api.
	name    string
	surface v1alpha1.AISurface
	// dialect is that of the provider that answers.
	dialect v1alpha1.AIDialect
	// whole and stream are the paths for an answer in one document and for a stream.
	whole, stream string
	// body is a request with the question TEXT, which asks for a stream where STREAM is
	// true.
	body string
	// media is the media type of a stream, and end is what only the end of one has.
	media, end string
}

// replayedAPIs returns both APIs of the façade in front of another dialect, every native API,
// and the two framings of a stream that Gemini has.
func replayedAPIs() []replayedAPI {
	const (
		native   = v1alpha1.AISurfaceNative
		chat     = "/v1/chat/completions"
		sse      = "text/event-stream"
		messages = `"stream":STREAM,"messages":[{"role":"user","content":TEXT}]}`
		contents = `{"contents":[{"role":"user","parts":[{"text":TEXT}]}]}`
		blocks   = `{"messages":[{"role":"user","content":[{"text":TEXT}]}]}`
		invoking = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":50,"messages":[{"role":"user","content":TEXT}]}`
		done     = "data: [DONE]"
		finished = `"finishReason"`
	)
	return []replayedAPI{
		{"facade", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectAnthropic, chat, chat, `{"model":"facade",` + messages, sse, done},
		{"facade-responses", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectAnthropic, "/v1/responses", "/v1/responses", `{"model":"facade-responses","stream":STREAM,"input":TEXT}`, sse, "response.completed"},
		{"chat", native, v1alpha1.AIDialectOpenAI, chat, chat, `{"model":"chat",` + messages, sse, done},
		{"responses", native, v1alpha1.AIDialectOpenAI, "/v1/responses", "/v1/responses", `{"model":"responses","stream":STREAM,"input":TEXT}`, sse, "response.completed"},
		{"messages", native, v1alpha1.AIDialectAnthropic, "/v1/messages", "/v1/messages", `{"model":"messages","max_tokens":50,` + messages, sse, "message_stop"},
		{"gemini", native, v1alpha1.AIDialectGemini, "/v1beta/models/gemini:generateContent", "/v1beta/models/gemini:streamGenerateContent?alt=sse", contents, sse, finished},
		{"gemini-array", native, v1alpha1.AIDialectGemini, "/v1beta/models/gemini-array:generateContent", "/v1beta/models/gemini-array:streamGenerateContent", contents, "application/json", finished},
		{"converse", native, v1alpha1.AIDialectBedrock, "/model/converse/converse", "/model/converse/converse-stream", blocks, "application/vnd.amazon.eventstream", `"stopReason"`},
		{"invoke", native, v1alpha1.AIDialectBedrock, "/model/invoke/invoke", "/model/invoke/invoke-with-response-stream", invoking, "application/vnd.amazon.eventstream", "message_stop"},
		{"mistral", native, v1alpha1.AIDialectMistral, chat, chat, `{"model":"mistral",` + messages, sse, done},
		{"ollama", native, v1alpha1.AIDialectOllama, "/api/chat", "/api/chat", `{"model":"ollama",` + messages, "application/x-ndjson", `"done":true`},
	}
}

// model returns what the provider calls the AIModel of a. InvokeModel takes the models of
// Anthropic alone.
func (a replayedAPI) model() string {
	if a.dialect == v1alpha1.AIDialectBedrock {
		return "anthropic.claude-" + a.name
	}
	return a.name + "-model"
}

// replayNode is a Node with a Route for each replayedAPI that answers from the Semantic
// Cache.
type replayNode struct {
	*gateway
	// apiKey is that of the Consumer, and sink gets the spans of the Node.
	apiKey string
	sink   *otlpsink.Sink
	// writers are the providers that answer, by their dialects.
	writers map[v1alpha1.AIDialect]*mockai.Server
}

// startReplay starts a replayNode whose State Store has the driver.
func startReplay(t *testing.T, driver v1alpha1.StateStoreDriver) *replayNode {
	t.Helper()
	node.NeedServed(t, agentTraffic())
	needsTestClock(t)
	top := newTopology(t)
	const storeURL = "/etc/ruralz/state-store-url"
	stateStore, urls := "driver: memory", map[string]string(nil)
	if driver == v1alpha1.StateStoreDriverRedis {
		stateStore = "driver: redis, topology: standalone, url: {secretRef: {provider: file, name: " + storeURL + "}}"
		urls = map[string]string{"file:" + storeURL: "main"}
		store := top.StartStateStore("main", topology.StateStoreOptions{Kind: redisserver.Redis8})
		// A server without a maxmemory is given nothing to keep.
		for _, srv := range store.Deployment().Nodes() {
			if _, err := srv.Do(t.Context(), "CONFIG", "SET", "maxmemory", "16gb"); err != nil {
				t.Fatal(err)
			}
		}
	}
	sink, err := top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	n := &replayNode{gateway: &gateway{top: top}, apiKey: top.Canary(), sink: sink, writers: map[v1alpha1.AIDialect]*mockai.Server{}}

	secrets := listenerSecrets(t, top)
	var b strings.Builder
	doc := func(kind, name, spec string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: %s\nmetadata:\n  name: %s\nspec:%s\n", kind, name, spec)
	}
	doc("Gateway", "replay", `
  admin:
    port: 9901
  listeners:
    - name: `+plainListener+`
      protocol: http
      port: 8080
    - name: `+secureListener+`
      protocol: https
      port: 8443`+http3Lines()+`
      tls:
        certificates:
          - name: main
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/main.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/main.key}}
  stateStore: {`+stateStore+`}
  telemetry:
    otlp: {endpoint: "`+sink.URL()+`"}`)
	// One account embeds the questions, and one of each dialect answers them.
	account := func(name string, d v1alpha1.AIDialect) *mockai.Server {
		key, file := top.Canary(), "/etc/ruralz/ai/"+name+".key"
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: d, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		secrets["file:"+file] = []byte(key)
		doc("AIProvider", name, `
  dialect: `+string(d)+`
  baseUrl: `+mock.URL()+`
  credentials:
    apiKey: {secretRef: {provider: file, name: `+file+`}}`)
		return mock
	}
	account("embedder", v1alpha1.AIDialectOpenAI)
	doc("Consumer", "acme", `
  credentials:
    apiKeys: [{name: primary, hash: "`+apiKeyHash(n.apiKey)+`"}]`)
	doc("Policy", "keys", `
  type: auth.api-key
  config: {header: x-api-key}`)
	doc("Policy", "answers", `
  type: ai.semantic-cache
  config:
    embedding: {provider: embedder, model: embed, dimensions: 64}`)
	for _, a := range replayedAPIs() {
		if n.writers[a.dialect] == nil {
			n.writers[a.dialect] = account(string(a.dialect), a.dialect)
		}
		doc("AIModel", a.name, `
  strategy: fallback
  candidates:
    - {name: only, provider: `+string(a.dialect)+`, model: `+a.model()+`}
  limits: {maxOutputTokens: 100}
  cache:
    semantic: {similarityThreshold: 0.95, ttl: 1h}`)
		doc("Upstream", a.name, `
  protocol: ai
  ai:
    surface: `+string(a.surface)+`
    models: [{name: `+a.name+`}]`)
		doc("Route", a.name, `
  match:
    path: {prefix: /}
    headers: [{name: x-api, exact: `+a.name+`}]
  upstreams:
    - name: `+a.name+`
  policies:
    - name: keys
    - name: answers`)
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{
		Bundle: []byte(b.String()), Secrets: secrets, StateStoreURLs: urls,
	})
	if err != nil {
		t.Fatal(err)
	}
	n.node, n.tls = nodes[0], top.ClientTLS()
	return n
}

// says has the provider behind a answer with text from now on.
func (n *replayNode) says(t testing.TB, a replayedAPI, text string) {
	t.Helper()
	if err := n.writers[a.dialect].SetModel(a.model(), mockai.Answer{Text: []string{text}}); err != nil {
		t.Fatal(err)
	}
}

// asks sends body to the Route of a over p, for a stream or not, with more header fields.
// In body TEXT is the question and STREAM whether a stream is asked for.
func (n *replayNode) asks(t testing.TB, p proto, a replayedAPI, body, question string, stream bool, more ...[2]string) *response {
	t.Helper()
	target := a.whole
	if stream {
		target = a.stream
	}
	return n.do(t, p, request{
		Method: http.MethodPost, Target: target,
		Header: append([][2]string{
			{"Content-Type", "application/json"}, {"Anthropic-Version", "2023-06-01"}, {"X-Api-Key", n.apiKey}, {"X-Api", a.name},
		}, more...),
		Body: []byte(strings.NewReplacer("TEXT", strconv.Quote(question), "STREAM", strconv.FormatBool(stream)).Replace(body)),
	})
}

// asked returns how many requests the provider behind a has got.
func (n *replayNode) asked(a replayedAPI) int { return n.writers[a.dialect].Stats().Received }

// remembers asks the question, for a stream or not, until the cache answers it.
func (n *replayNode) remembers(t testing.TB, a replayedAPI, question string, stream bool) {
	t.Helper()
	n.until(t, fmt.Sprintf("%s: an answer of the cache to %q", a.name, question), func() bool {
		before := n.asked(a)
		if r := n.asks(t, h1, a, a.body, question, stream); r.Status != http.StatusOK {
			t.Fatalf("%s: %q gets %v, want 200", a.name, question, r)
		}
		return n.asked(a) == before
	})
}

// until tries until it has got what it waits for: a second of the Node clock further each
// time, since on that clock the Node learns what a server offers and how much memory is
// left there.
func (n *replayNode) until(t testing.TB, what string, try func() bool) {
	t.Helper()
	ctx := guard(t, holdWait)
	for {
		got := false
		if err := advancing(ctx, n.top, func() error {
			got = try()
			return ctx.Err()
		}); err != nil {
			t.Fatalf("no %s: %v", what, err)
		}
		if got {
			return
		}
		if err := n.top.Advance(ctx, time.Second); err != nil {
			t.Fatal(err)
		}
	}
}

// secondsLeft returns the ttl that the Cache-Status of a hit gives, and false where r has
// no such field or another one.
func secondsLeft(r *response) (int, bool) {
	left, hit := strings.CutPrefix(strings.Join(r.Header.Values("Cache-Status"), ", "), "ruralz;hit;ttl=")
	n, err := strconv.Atoi(left)
	return n, hit && err == nil
}

// wantWritten checks that r is an answer with the word in it that the provider has written
// for this client, so it says nothing of the cache.
func wantWritten(t testing.TB, r *response, word string) {
	t.Helper()
	if r.Status != http.StatusOK || !strings.Contains(string(r.Body), word) || r.Header.Values("Cache-Status") != nil {
		t.Errorf("%v with the Cache-Status %q, want the answer %q of the provider", r, r.Header.Values("Cache-Status"), word)
	}
}

// wantReplay checks that r is an answer with the word in it, whole and framed as the API
// has it, a stream or a document, with the length that the Node knows of either, that its
// Cache-Status says for how long the cache has it still, and that nothing in its header
// section is of the provider.
func (a replayedAPI) wantReplay(t testing.TB, p proto, r *response, stream bool, word string) {
	t.Helper()
	what, media, end := "a document", "application/json", ""
	if stream {
		what, media, end = "a stream", a.media, a.end
	}
	what += " over " + p.String()
	text := string(readable(t, r.Body))
	switch {
	case r.Status != http.StatusOK || r.Broken != nil || r.WasReset:
		t.Fatalf("%s: %v, want a whole answer", what, r)
	case r.Header.Get("Content-Type") != media, r.Header.Get("Content-Length") != strconv.Itoa(len(r.Body)):
		t.Errorf("%s: the header fields are %v, want the media type %s and the length %d", what, r.Header, media, len(r.Body))
	case !strings.Contains(text, word) || !strings.Contains(text, end):
		t.Errorf("%s: the client gets %q, want %q and, at the end, %q", what, text, word, end)
	case stream && a.name == "invoke" && r.Header.Get("X-Amzn-Bedrock-Content-Type") != "application/json":
		t.Errorf("%s: the header fields are %v, want the type of the events as the provider has it", what, r.Header)
	case media == "application/json" && !json.Valid(r.Body):
		t.Errorf("%s: the client gets %q, want JSON", what, r.Body)
	}
	if n, hit := secondsLeft(r); !hit || n < 1 || n > 3600 {
		t.Errorf("%s: Cache-Status %q, want a hit with what is left of an hour", what, r.Header.Values("Cache-Status"))
	}
	for _, name := range []string{"Request-Id", "X-Request-Id", "X-Amzn-Requestid"} {
		if v := r.Header.Get(name); v != "" {
			t.Errorf("%s: the client gets %s %q of a request that somebody made before", what, name, v)
		}
	}
}

// TestSemanticCache checks what a client reads of an answer that the Semantic Cache gives,
// in every API and on every client protocol: a document and a stream, whichever of the two
// the answer was when the provider wrote it. It checks also what the spans and the access
// records say of a hit, a miss and a request that goes by the cache. All of it is the same
// whether the Node keeps the answers itself or in a State Store.
func TestSemanticCache(t *testing.T) {
	t.Parallel()
	for _, driver := range []v1alpha1.StateStoreDriver{v1alpha1.StateStoreDriverMemory, v1alpha1.StateStoreDriverRedis} {
		t.Run(string(driver), func(t *testing.T) {
			t.Parallel()
			checkReplay(t, startReplay(t, driver))
		})
	}
}

// checkReplay runs the cases of TestSemanticCache on n.
func checkReplay(t *testing.T, n *replayNode) {
	t.Helper()
	const question = "Where is my order?"
	for _, a := range replayedAPIs() {
		for _, streamed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, streamed %t", a.name, streamed), func(t *testing.T) {
				t.Logf("rule: %s, a hit", semanticCacheDoc)
				asked := fmt.Sprintf("%s I have asked for a stream: %t.", question, streamed)
				n.says(t, a, "apricot")
				n.remembers(t, a, asked, streamed)
				n.says(t, a, "blackcurrant")
				before := n.asked(a)
				for _, p := range servedProtos() {
					for _, stream := range []bool{false, true} {
						a.wantReplay(t, p, n.asks(t, p, a, a.body, asked, stream), stream, "apricot")
					}
				}
				if got := n.asked(a) - before; got != 0 {
					t.Errorf("the hits have cost %d calls of the provider, want none", got)
				}
			})
		}
	}
	checkRequestDirectives(t, n)
	facade := replayedAPIs()[0]
	n.says(t, facade, "apricot")
	n.remembers(t, facade, question, false)
	for _, c := range []struct{ name, body, question, control, result, reason string }{
		{"a hit", facade.body, question, "max-age=3600", "hit", ""},
		{"a miss", facade.body, "What does it cost?", "", "miss", ""},
		{
			"a tool result", `{"model":"facade","messages":[{"role":"user","content":TEXT},` +
				`{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"find","arguments":"{}"}}]},` +
				`{"role":"tool","tool_call_id":"call_1","content":"It has arrived."}]}`,
			question, "", "bypass", "tool_result",
		},
		{"a new answer", facade.body, question, "no-cache", "miss", "no_cache"},
		{"nothing stored", facade.body, question, "no-store", "bypass", "no_store"},
	} {
		t.Run("telemetry of "+c.name, func(t *testing.T) {
			t.Logf("rule: %s, what the signals say", semanticCacheDoc)
			trace := newTraceID(t)
			more := [][2]string{{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"}}
			if c.control != "" {
				more = append(more, [2]string{"Cache-Control", c.control})
			}
			r := n.asks(t, h1, facade, c.body, c.question, false, more...)
			if r.Status != http.StatusOK {
				t.Fatalf("%v, want 200", r)
			}
			if said := r.Header.Values("Cache-Status"); (len(said) > 0) != (c.result == "hit") {
				t.Errorf("%s has the Cache-Status %q, want one on a hit alone", c.name, said)
			}
			rec := n.record(t, trace)
			if rec["cache"] != c.result {
				t.Errorf("the access record has the cache result %v, want %s", rec["cache"], c.result)
			}
			calls, _ := rec["ai"].([]any)
			said := false
			for _, call := range calls {
				members, _ := call.(map[string]any)
				said = said || members["aimodel"] == facade.name && members["cache"] == c.result
			}
			if !said {
				t.Errorf("the usage records are %v, want the one of %s with the cache result %s", calls, facade.name, c.result)
			}
			ctx := guard(t, spanWait)
			var spans []otlpsink.Span
			if err := advancing(ctx, n.top, func() (err error) {
				spans, err = n.sink.WaitSpans(ctx, 1, func(s otlpsink.Span) bool {
					return s.TraceID() == trace && s.Name() == catalog.SpanFilterPrefix+"answers" && s.AttrString(catalog.AttrPhase) == "onRequestBody"
				})
				return err
			}); err != nil {
				t.Fatalf("no span of the Policy: %v\n%s", err, n.sink.FormatTree(trace))
			}
			result, reason := spans[0].AttrString(catalog.AttrSemanticCacheResult), spans[0].AttrString(catalog.AttrSemanticCacheReason)
			if result != c.result || reason != c.reason {
				t.Errorf("the span says %q for %q, want %q for %q", result, reason, c.result, c.reason)
			}
		})
	}
}

// checkRequestDirectives runs the cases of TestSemanticCache in which the Cache-Control of
// a request says what the client takes from the cache.
func checkRequestDirectives(t *testing.T, n *replayNode) {
	t.Helper()
	control := func(line string) [2]string { return [2]string{"Cache-Control", line} }
	facade := replayedAPIs()[0]
	t.Run("a new answer", func(t *testing.T) {
		t.Logf("rule: %s, no-cache", semanticCacheDoc)
		const question = "What is new?"
		n.says(t, facade, "apricot")
		n.remembers(t, facade, question, false)
		for i, p := range servedProtos() {
			for j, line := range []string{"no-cache", "max-age=0"} {
				word := fmt.Sprintf("blackcurrant-%d-%d", i, j)
				n.says(t, facade, word)
				n.until(t, "hit with the new answer", func() bool {
					before := n.asked(facade)
					wantWritten(t, n.asks(t, p, facade, facade.body, question, j == 1, control(line)), word)
					if got := n.asked(facade) - before; got != 1 {
						t.Errorf("%s: the provider gets %d requests, want 1", line, got)
					}
					// The entry of the question takes the new answer, and has the old one until then.
					r := n.asks(t, p, facade, facade.body, question, false)
					if _, hit := secondsLeft(r); !hit {
						t.Errorf("the next client gets %v, want a hit", r)
					}
					return strings.Contains(string(r.Body), word)
				})
			}
		}
	})
	t.Run("nothing stored", func(t *testing.T) {
		t.Logf("rule: %s, no-store", semanticCacheDoc)
		const known, unknown = "What is public?", "What is secret?"
		n.says(t, facade, "apricot")
		n.remembers(t, facade, known, false)
		n.says(t, facade, "blackcurrant")
		for _, p := range servedProtos() {
			for _, question := range []string{known, unknown} {
				before := n.asked(facade)
				wantWritten(t, n.asks(t, p, facade, facade.body, question, false, control("no-store")), "blackcurrant")
				if got := n.asked(facade) - before; got != 1 {
					t.Errorf("%s: the provider gets %d requests, want 1", question, got)
				}
			}
		}
		// Whatever the cache was to store before it has this answer it has stored by then.
		n.remembers(t, facade, "What comes last?", false)
		facade.wantReplay(t, h1, n.asks(t, h1, facade, facade.body, known, false), false, "apricot")
		before := n.asked(facade)
		wantWritten(t, n.asks(t, h1, facade, facade.body, unknown, false), "blackcurrant")
		if got := n.asked(facade) - before; got != 1 {
			t.Errorf("the next client: the provider gets %d requests, want 1", got)
		}
	})
	for _, a := range replayedAPIs() {
		t.Run("only the cache, "+a.name, func(t *testing.T) {
			t.Logf("rule: %s, only-if-cached", semanticCacheDoc)
			const known = "What is in store?"
			n.says(t, a, "apricot")
			n.remembers(t, a, known, false)
			api := string(a.dialect)
			switch {
			case a.surface == v1alpha1.AISurfaceOpenAI:
				api = string(v1alpha1.AIDialectOpenAI)
			case a.name == responsesAPI:
				api = responsesAPI
			}
			before := n.asked(a)
			for _, p := range servedProtos() {
				for _, stream := range []bool{false, true} {
					a.wantReplay(t, p, n.asks(t, p, a, a.body, known, stream, control("only-if-cached")), stream, "apricot")
					for _, line := range []string{"only-if-cached", "only-if-cached, no-store"} {
						r := n.asks(t, p, a, a.body, "What is it that nobody has asked?", stream, control(line))
						wantProblem(t, r, http.StatusGatewayTimeout, "RZ-RT-018")
						wantAPIError(t, api, r.Body, http.StatusGatewayTimeout, "RZ-RT-018", "")
					}
				}
			}
			if got := n.asked(a) - before; got != 0 {
				t.Errorf("the provider gets %d requests, want none", got)
			}
		})
	}
}
