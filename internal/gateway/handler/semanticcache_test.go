// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for ai.semantic-cache on a Node: the Filter that the snapshot compiler builds, the
// handler that sends hits and copies answers, the post-commit queue, and a State Store with
// vector search.

// vectorStore is the State Store of a semanticNode: the memory driver, with the Semantic
// Cache of a deployment that has vector search.
type vectorStore struct {
	statestore.Driver
	vectors *statestoretest.Fake
	// written gets each store of the Semantic Cache once a lookup can find it, and settled
	// each settlement of a Token Budget once it counts.
	written chan *statestore.SemanticStore
	settled chan *statestore.Write
	// broken, when set, fails every lookup.
	broken atomic.Pointer[statestore.Error]
}

var _ statestore.SemanticChecker = (*vectorStore)(nil)

func (s *vectorStore) Supports(c statestore.Capability) bool { return s.vectors.Supports(c) }

func (s *vectorStore) CheckSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) *statestore.Error {
	return s.vectors.CheckSemantic(ctx, rb, c)
}

func (s *vectorStore) Read(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) {
	if calls[0].Kind != statestore.OpSemanticGet {
		s.Driver.Read(ctx, rb, calls)
		return
	}
	s.vectors.Read(ctx, rb, calls)
	if err := s.broken.Load(); err != nil {
		for _, c := range calls {
			c.Semantic.Reset()
			c.Done, c.Err = false, err
		}
	}
}

func (s *vectorStore) Write(ctx context.Context, batch []*statestore.Write) {
	if batch[0].Kind != statestore.OpSemanticSet {
		s.Driver.Write(ctx, batch)
		for _, w := range batch {
			s.settled <- w
		}
		return
	}
	s.vectors.Write(ctx, batch)
	for _, w := range batch {
		s.written <- w.Semantic
	}
}

// semanticNode is a modelNode with the Policy answers of the type ai.semantic-cache, whose
// questions the account embedder embeds, and with two Consumers.
type semanticNode struct {
	*modelNode
	store    *vectorStore
	embedder *mockai.Server
}

// newVectorStore returns the State Store of a Node, and what gives it to the Node.
func newVectorStore(t *testing.T) (*vectorStore, func(*compile.Deps)) {
	store := &vectorStore{vectors: &statestoretest.Fake{Semantic: statestoretest.NewSemanticModel(statestore.Limits{})}, written: make(chan *statestore.SemanticStore, 64), settled: make(chan *statestore.Write, 64)}
	return store, func(d *compile.Deps) {
		store.vectors.Clock = d.Clock
		open := func(ctx context.Context, cfg statestore.Config, deps statestore.Deps) (statestore.Driver, error) {
			var err error
			store.Driver, err = memory.Open(ctx, cfg, deps)
			return store, err
		}
		stores := manager.New(t.Context(), manager.Config{Deps: statestore.Deps{Clock: d.Clock}, Openers: manager.Openers{Memory: open}})
		t.Cleanup(func() { _ = stores.Close(context.Background()) })
		d.StateStores = stores
	}
}

func newSemanticNode(t *testing.T) *semanticNode {
	t.Helper()
	store, connect := newVectorStore(t)
	n := newModelNode(t, "", connect)
	m := &n.plan.Route("chat").AI
	for i := range m.SemanticCache {
		m.SemanticCache[i] = &handlertest.Counter{}
	}
	for i := range m.StoreSkipped {
		m.StoreSkipped[i] = &handlertest.Counter{}
	}
	return &semanticNode{modelNode: n, store: store, embedder: n.provider("embedder", v1alpha1.AIDialectOpenAI, "")}
}

// clientKey is the header field with the API key of a Consumer, which has the name of the
// Consumer in it.
const clientKey = "X-Client-Key"

// consumer returns the Consumer with the name.
func consumer(name string) string {
	hash := sha256.Sum256([]byte("key-of-" + name))
	return document("Consumer", name, "{credentials: {apiKeys: [{name: first, hash: \"sha256:"+hex.EncodeToString(hash[:])+"\"}]}}")
}

// cached are the documents of a Route with the Policies keys and answers, and the further
// policies between the two, whose Upstream serves the AIModel chat on surface, with the
// candidates at providers.
func (n *semanticNode) cached(surface v1alpha1.AISurface, policy string, policies []string, providers ...string) []string {
	return []string{
		aiModel("chat", "cache: {semantic: {similarityThreshold: 0.9, ttl: 1h}}, contentPolicyFallback: true, limits: {maxOutputTokens: 100}", providers...),
		aiUpstream(surface, "", "chat"), aiRoute("", slices.Concat([]string{"keys"}, policies, []string{"answers"})...),
		consumer("acme"), consumer("globex"),
		document("Policy", "keys", "{type: auth.api-key, config: {header: "+clientKey+"}}"),
		document("Policy", "answers", "{type: ai.semantic-cache"+member(policy)+", config: {embedding: {provider: embedder, model: embed, dimensions: 16}}}"),
	}
}

// stored returns the next entry that the post-commit queue has written.
func (n *semanticNode) stored() *statestore.SemanticStore {
	n.t.Helper()
	select {
	case s := <-n.store.written:
		if s.Outcome != statestore.SemanticStored {
			n.t.Errorf("the store of the answer ended as %v", s.Outcome)
		}
		return s
	case <-n.t.Context().Done():
		n.t.Fatal("no answer has been stored")
		return nil
	}
}

// skipped returns what the Route has counted of answers that are not stored, by the
// reason.
func (n *semanticNode) skipped() map[string]int64 {
	out := map[string]int64{}
	for i, reason := range catalog.AISemanticCacheSkipReasons() {
		if v := n.plan.Route("chat").AI.StoreSkipped[i].(*handlertest.Counter).Value(); v > 0 {
			out[reason] = v
		}
	}
	return out
}

// clientAPI is an API of models as clients speak it, on the surface and to an account of
// the dialect provider.
type clientAPI struct {
	name     string
	surface  v1alpha1.AISurface
	provider v1alpha1.AIDialect
	// path is that of a request for an answer in one piece, and stream that of one for a
	// stream.
	path, stream string
	// body writes a request that asks the question.
	body func(question string, stream bool) string
	// framing is that of the streams.
	framing string
}

// clientAPIs returns those of every native surface, and the façade in front of an account
// of every dialect.
func clientAPIs() []clientAPI {
	const (
		sse      = "text/event-stream"
		chatPath = "/v1/chat/completions"

		responsesPath = "/v1/responses"
	)
	flagged := func(format string) func(string, bool) string {
		return func(question string, stream bool) string { return fmt.Sprintf(format, stream, question) }
	}
	pathed := func(format string) func(string, bool) string {
		return func(question string, _ bool) string { return fmt.Sprintf(format, question) }
	}
	chat := flagged(`{"model":"chat","stream":%t,"messages":[{"role":"user","content":%q}]}`)
	// A client of Chat Completions gets the usage of a stream only if it asks for it.
	completions := func(question string, stream bool) string {
		if !stream {
			return chat(question, false)
		}
		return strings.Replace(chat(question, true), `"stream":true`, `"stream":true,"stream_options":{"include_usage":true}`, 1)
	}
	contents := pathed(`{"contents":[{"role":"user","parts":[{"text":%q}]}]}`)
	responses := flagged(`{"model":"chat","stream":%t,"input":%q}`)
	native := v1alpha1.AISurfaceNative
	apis := []clientAPI{
		{"openai", native, v1alpha1.AIDialectOpenAI, chatPath, chatPath, completions, sse},
		{"openai, Responses", native, v1alpha1.AIDialectOpenAI, responsesPath, responsesPath, responses, sse},
		{"anthropic", native, v1alpha1.AIDialectAnthropic, "/v1/messages", "/v1/messages", flagged(`{"model":"chat","max_tokens":50,"stream":%t,"messages":[{"role":"user","content":%q}]}`), sse},
		{"gemini", native, v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", "/v1beta/models/chat:streamGenerateContent?alt=sse", contents, sse},
		{"gemini as an array", native, v1alpha1.AIDialectGemini, "/v1beta/models/chat:generateContent", "/v1beta/models/chat:streamGenerateContent", contents, "application/json"},
		{"bedrock", native, v1alpha1.AIDialectBedrock, "/model/chat/converse", "/model/chat/converse-stream", pathed(`{"messages":[{"role":"user","content":[{"text":%q}]}]}`), "application/vnd.amazon.eventstream"},
		{"bedrock, InvokeModel", native, v1alpha1.AIDialectBedrock, "/model/chat/invoke", "/model/chat/invoke-with-response-stream", pathed(`{"anthropic_version":"bedrock-2023-05-31","max_tokens":50,"messages":[{"role":"user","content":%q}]}`), "application/vnd.amazon.eventstream"},
		{"ollama", native, v1alpha1.AIDialectOllama, "/api/chat", "/api/chat", chat, "application/x-ndjson"},
		{"mistral", native, v1alpha1.AIDialectMistral, chatPath, chatPath, chat, sse},
	}
	for _, d := range []v1alpha1.AIDialect{
		v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini, v1alpha1.AIDialectBedrock, v1alpha1.AIDialectOllama, v1alpha1.AIDialectMistral,
	} {
		apis = append(apis,
			clientAPI{"the façade before " + string(d), v1alpha1.AISurfaceOpenAI, d, chatPath, chatPath, completions, sse},
			clientAPI{"the façade, Responses, before " + string(d), v1alpha1.AISurfaceOpenAI, d, responsesPath, responsesPath, responses, sse})
	}
	return apis
}

// ask returns the request of the Consumer with the question.
func (a clientAPI) ask(ctx context.Context, name, question string, stream bool) *http.Request {
	path := a.path
	if stream {
		path = a.stream
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(a.body(question, stream)))
	r.Header.Set("Content-Type", "application/json")
	if a.provider == v1alpha1.AIDialectAnthropic && a.surface == v1alpha1.AISurfaceNative {
		r.Header.Set("Anthropic-Version", "2023-06-01")
	}
	if name != "" {
		r.Header.Set(clientKey, "key-of-"+name)
	}
	return r
}

// format returns the format of the answers that the client reads.
func (a clientAPI) format(stream bool) dialect.Format {
	f := dialect.Format{Dialect: a.provider, API: dialect.APIChat, Stream: stream}
	if a.surface == v1alpha1.AISurfaceOpenAI {
		f.Dialect = v1alpha1.AIDialectOpenAI
	}
	switch f.Dialect {
	case v1alpha1.AIDialectAnthropic:
		f.API = dialect.APIMessages
	case v1alpha1.AIDialectGemini:
		f.API, f.Array = dialect.APIGemini, stream && !strings.HasSuffix(a.stream, "alt=sse")
	case v1alpha1.AIDialectBedrock:
		if f.API = dialect.APIConverse; strings.HasSuffix(a.path, "/invoke") {
			f.API = dialect.APIInvoke
		}
	case v1alpha1.AIDialectOllama:
		f.API = dialect.APIOllama
	default:
		if strings.HasSuffix(a.path, "/responses") {
			f.API = dialect.APIResponses
		}
	}
	return f
}

// serves returns the documents with a model at the account that answers in the API, as
// only a Claude model does in InvokeModel.
func (a clientAPI) serves(docs []string) []string {
	if a.format(false).API == dialect.APIInvoke {
		for i := range docs {
			docs[i] = strings.ReplaceAll(docs[i], "model: account-model", "model: anthropic.claude-account")
		}
	}
	return docs
}

// read returns the events that a client reads in a stream. The chunks of InvokeModel hold
// them in base64.
func (a clientAPI) read(t *testing.T, stream []byte) string {
	t.Helper()
	f := a.format(true)
	if f.API != dialect.APIInvoke {
		return string(stream)
	}
	var out []byte
	for frame, err := range dialect.NewFramer(f.Framing(""), 1<<20).Feed(stream) {
		if err != nil {
			t.Fatal(err)
		}
		m, err := eventstream.Parse(frame)
		if err != nil {
			t.Fatal(err)
		}
		var chunk struct{ Bytes []byte }
		if err := json.Unmarshal(m.Payload, &chunk); err != nil {
			t.Fatalf("%v in %s", err, m.Payload)
		}
		out = append(out, chunk.Bytes...)
	}
	return string(out)
}

// said returns the document that a response gives its client, whether as one or as a
// stream.
func (a clientAPI) said(t *testing.T, res result, stream bool) any {
	t.Helper()
	f := a.format(stream)
	as := dialect.NewAssembly(f, f.Framing(res.Header().Get("Content-Type")), dialect.AssemblyOptions{MaxDocument: 1 << 20, MaxFrame: 1 << 20, MaxCost: 64 << 20})
	if err := as.Write(res.Body.Bytes(), nil); err != nil {
		t.Fatalf("read %q: %v", res.Body, err)
	}
	doc, err := as.Document(ai.Usage{}, dialect.UsageNone, nil)
	if err != nil {
		t.Fatalf("read %q: %v", res.Body, err)
	}
	var out any
	if err := json.Unmarshal(doc, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSemanticCacheServes: the answer that a client got once goes to the same question
// from then on, without a call to the provider: on every surface, streamed or not, and
// whichever of the two it was the first time. The access record says so.
func TestSemanticCacheServes(t *testing.T) {
	for _, a := range clientAPIs() {
		for _, streamed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, streamed %t", a.name, streamed), func(t *testing.T) {
				n := newSemanticNode(t)
				account := n.provider("account", a.provider, "")
				if a.provider == v1alpha1.AIDialectGemini {
					// The mock gives each piece a part of its own in a document.
					if err := account.SetAnswer(mockai.Generate, mockai.Answer{Text: []string{"Hello from the mock"}}); err != nil {
						t.Fatal(err)
					}
				}
				n.serve(a.serves(n.cached(a.surface, "", nil, "account"))...)
				first := n.do(a.ask(t.Context(), "acme", "Say hello.", streamed))
				if first.Code != http.StatusOK {
					t.Fatalf("the first answer is %d %s, want that of the provider", first.Code, first.Body)
				}
				entry := n.stored()
				if len(entry.Entry.Completion) == 0 || entry.Entry.Usage.Tokens() == 0 {
					t.Errorf("the entry is %+v, want the answer with its usage", entry.Entry)
				}
				want := a.said(t, first, streamed)
				if text := fmt.Sprint(want); !strings.Contains(text, "Hello") {
					t.Fatalf("the first answer says %s, want that of the provider", text)
				}
				for _, stream := range []bool{false, true} {
					res := n.do(a.ask(t.Context(), "acme", "Say hello.", stream))
					contentType := "application/json"
					if stream {
						contentType = a.framing
					}
					if res.Code != http.StatusOK || res.Header().Get("Content-Type") != contentType || res.aborted {
						t.Fatalf("stream %t: the hit is %d with %v, want 200 of the type %q", stream, res.Code, res.Header(), contentType)
					}
					// A stream of InvokeModel says what its chunks hold, as that of the provider.
					var holds string
					if stream && a.format(true).API == dialect.APIInvoke {
						holds = "application/json"
					}
					if got := res.Header().Get("X-Amzn-Bedrock-Content-Type"); got != holds {
						t.Errorf("stream %t: the chunks hold %q, want %q", stream, got, holds)
					}
					if got := a.said(t, res, stream); !reflect.DeepEqual(got, want) {
						t.Errorf("stream %t: the hit says\n%v\nwant\n%v", stream, got, want)
					}
				}
				if calls := len(account.Calls()); calls != 1 {
					t.Errorf("the provider has got %d calls, want the first one alone", calls)
				}
				var results []string
				for _, r := range n.alog.Records() {
					results = append(results, r.Cache)
				}
				if want := []string{"miss", "hit", "hit"}; !slices.Equal(results, want) {
					t.Errorf("the access records have %v, want %v", results, want)
				}
				if got := n.skipped(); len(got) > 0 {
					t.Errorf("the Route counts %v answers that are not stored", got)
				}
			})
		}
	}
}

// rawAnswer is an answer of the mock that is sent as it is, written in pieces.
func rawAnswer(contentType, body string) mockai.Answer {
	var writes [][]byte
	for piece := range slices.Chunk([]byte(body), 50) {
		writes = append(writes, piece)
	}
	return mockai.Answer{Raw: &mockai.Raw{Writes: writes}, Header: http.Header{"Content-Type": {contentType}}}
}

// TestSemanticCacheLeavesTheStreamAlone: a stream whose tool gets an input that ends too
// early, as at the cap on the output, goes to the client byte for byte as on a Route
// without a cache. It makes no document, so it is not stored.
func TestSemanticCacheLeavesTheStreamAlone(t *testing.T) {
	inputs := map[string]string{
		"a brace": `{`, "a bracket": `[`, "a brace and a space": `{ `, "a cut string": `{\"city\":\"Por`, "half a character": `{\"city\":\"\ud83d`,
	}
	cut := map[string]string{
		"a string without an end": `{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$.city","stringValue":"Por","willContinue":true}],"willContinue":true}}`,
		"a call without an end":   `{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$.city","stringValue":"Porto"}],"willContinue":true}}`,
		"a list with a gap":       `{"functionCall":{"name":"f","partialArgs":[{"jsonPath":"$.city[1]","stringValue":"Porto"}]}}`,
	}
	for _, a := range clientAPIs() {
		broken, stream := inputs, func(input string) string { return toolStream(t, a.format(true).API, input) }
		switch a.name {
		case "anthropic", "bedrock", "bedrock, InvokeModel":
		case "gemini":
			broken, stream = cut, func(input string) string { return callStream("MAX_TOKENS", input) }
		default:
			continue
		}
		for name, input := range broken {
			t.Run(a.name+", "+name, func(t *testing.T) {
				answer := rawAnswer(a.framing, stream(input))
				var bodies []string
				for _, policy := range []bool{true, false} {
					n := newSemanticNode(t)
					account := n.provider("account", a.provider, "")
					if err := account.SetAnswer(mockai.Generate, answer); err != nil {
						t.Fatal(err)
					}
					docs := n.cached(a.surface, "", nil, "account")
					if !policy {
						docs = []string{aiModel("chat", "", "account"), aiUpstream(a.surface, "", "chat"), aiRoute("")}
					}
					n.serve(a.serves(docs)...)
					res := n.do(a.ask(t.Context(), "acme", "Say hello.", true))
					if res.Code != http.StatusOK || res.aborted || !strings.Contains(a.read(t, res.Body.Bytes()), input) {
						t.Fatalf("with a cache %t: the client gets %d %q, want the stream of the provider", policy, res.Code, res.Body)
					}
					bodies = append(bodies, res.Body.String())
					if !policy {
						continue
					}
					if got, want := n.skipped(), map[string]int64{"error": 1}; !maps.Equal(got, want) {
						t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
					}
					n.do(a.ask(t.Context(), "acme", "Say hello.", true))
					if calls := len(account.Calls()); calls != 2 {
						t.Errorf("the provider has got %d calls, want one for each request", calls)
					}
				}
				if bodies[0] != bodies[1] {
					t.Errorf("the client gets\n%q\nand without a cache\n%q", bodies[0], bodies[1])
				}
			})
		}
	}
}

// callStream is a stream of Gemini with an event for each of the parts, which ends for the
// reason.
func callStream(reason string, parts ...string) string {
	var b strings.Builder
	event := func(part, more string) {
		fmt.Fprintf(&b, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[%s]}%s,\"modelVersion\":\"account-model\"}\n\n", part, more)
	}
	for _, part := range parts {
		event(part, "}]")
	}
	event(`{"text":""}`, `,"finishReason":"`+reason+`"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}`)
	return b.String()
}

// toolStream is the stream of Messages, of InvokeModel or of Converse in which a tool gets
// the input, which stands there between the quotes of a string, and the model is then cut
// off.
func toolStream(t *testing.T, api dialect.API, input string) string {
	t.Helper()
	events := [][2]string{
		{"messageStart", `{"role":"assistant"}`},
		{"contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`},
		{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":"` + input + `"}}}`},
		{"contentBlockStop", `{"contentBlockIndex":0}`},
		{"messageStop", `{"stopReason":"max_tokens"}`},
		{"metadata", `{"usage":{"inputTokens":3,"outputTokens":2,"totalTokens":5},"metrics":{"latencyMs":1}}`},
	}
	if api != dialect.APIConverse {
		events = [][2]string{
			{"message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"account-model","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":1}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"` + input + `"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":2}}`},
			{"message_stop", `{"type":"message_stop"}`},
		}
	}
	var b strings.Builder
	for _, e := range events {
		switch api {
		case dialect.APIMessages:
			fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", e[0], e[1])
		case dialect.APIInvoke:
			b.Write(bedrockEvent(t, "chunk", `{"bytes":"`+base64.StdEncoding.EncodeToString([]byte(e[1]))+`"}`))
		default:
			b.Write(bedrockEvent(t, e[0], e[1]))
		}
	}
	return b.String()
}

// bedrockEvent returns a message of an event stream of Bedrock.
func bedrockEvent(t *testing.T, name, payload string) []byte {
	t.Helper()
	var head []byte
	var err error
	for _, h := range [][2]string{{":event-type", name}, {":content-type", "application/json"}, {":message-type", "event"}} {
		if head, err = eventstream.AppendHeader(head, h[0], h[1]); err != nil {
			t.Fatal(err)
		}
	}
	frame, err := eventstream.Append(nil, eventstream.Message{HeaderBlock: head, Payload: []byte(payload)})
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

// facadeAPI is the façade in front of an account of openai.
func facadeAPI() clientAPI { return facadeAPIs()[0] }

// facadeAPIs are the two APIs of the façade in which a client asks for an answer: one whose
// answers are those of the provider, and one whose answers the Node writes.
func facadeAPIs() []clientAPI {
	var out []clientAPI
	for _, a := range clientAPIs() {
		if a.name == "the façade before openai" || a.name == "the façade, Responses, before anthropic" {
			out = append(out, a)
		}
	}
	return out
}

// eachFacade runs f for each of the facadeAPIs.
func eachFacade(t *testing.T, f func(t *testing.T, a clientAPI)) {
	t.Helper()
	for _, a := range facadeAPIs() {
		t.Run(a.name, func(t *testing.T) { f(t, a) })
	}
}

// outputGuard is a guardrail of the test: it reads what a model has written once the Node
// has all of it, as a document or as a held stream, and refuses an answer with the word
// refuse in it, or puts another one in the place of the word redact.
type outputGuard struct {
	refuse, redact string
	// answers is how many answers it has read.
	answers int
}

// Handle implements filter.Filter.
func (g *outputGuard) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p != phase.OnResponse || x.Message().Generated() {
		return filter.Next()
	}
	call := modelcall.Of(x).One()
	a, err := call.Answer(ctx, x)
	if a == nil || err != nil {
		return filter.Undecided("RZ-AI-014", fmt.Errorf("no answer to read: %w", err))
	}
	g.answers++
	did, texts := usage.GuardrailAction(""), a.Texts()
	for text := range texts.All() {
		switch s := string(text.Bytes()); {
		case g.refuse != "" && strings.Contains(s, g.refuse):
			did = usage.GuardrailBlock
		case g.redact != "" && strings.Contains(s, g.redact):
			did = usage.GuardrailRedact
			text.Set([]byte(strings.ReplaceAll(s, g.redact, "[REDACTED]")))
		}
	}
	if did == "" {
		return filter.Next()
	}
	call.Decide(usage.Guardrail{Policy: "guard", Phase: p, Action: did})
	if did == usage.GuardrailBlock {
		x.ReplaceResponse(&filter.Response{Status: http.StatusBadRequest, Code: "RZ-AI-010"})
		return filter.Next()
	}
	if err := texts.Apply(ctx, x); err != nil {
		return filter.Undecided("RZ-AI-014", err)
	}
	return filter.Next()
}

// guarded are the documents of a Route like that of cached, whose Policy guard inspects
// the answers and holds the streams for that.
func (n *semanticNode) guarded(g *outputGuard) []string {
	n.scripts["guard"] = g
	return append(n.cached(v1alpha1.AISurfaceOpenAI, "", []string{"guard"}, "account"),
		document("Policy", "guard", "{type: ai.guardrail, config: {streaming: buffer, detectors: [{name: words, denyList: [sesame]}]}}"))
}

// TestSemanticCacheGuardrails: an output guardrail reads what the cache answers with as it
// reads what a model does: whole, in onResponse and before the client has any of it.
func TestSemanticCacheGuardrails(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("a hit, stream %t", stream), func(t *testing.T) {
				n := newSemanticNode(t)
				account := n.provider("account", a.provider, "")
				guard := &outputGuard{}
				n.serve(n.guarded(guard)...)
				if res := n.do(a.ask(t.Context(), "acme", "Say hello.", stream)); res.Code != http.StatusOK {
					t.Fatalf("the first answer is %d %s", res.Code, res.Body)
				}
				n.stored()
				if res := n.do(a.ask(t.Context(), "acme", "Say hello.", stream)); res.Code != http.StatusOK || guard.answers != 2 {
					t.Errorf("the hit is %d and the guardrail has read %d answers, want both", res.Code, guard.answers)
				}
				// What the guardrail makes of the same answer is another thing by now.
				guard.refuse = "Hello"
				res := n.do(a.ask(t.Context(), "acme", "Say hello.", stream))
				if wantAnswer(t, res, http.StatusBadRequest, "RZ-AI-010"); strings.Contains(res.Body.String(), "Hello") || guard.answers != 3 {
					t.Errorf("the client gets %q, want nothing of what the guardrail refuses", res.Body)
				}
				records := n.alog.Records()
				if last := records[len(records)-1]; last.Cache != "hit" || last.Code != "RZ-AI-010" || last.Status != http.StatusBadRequest {
					t.Errorf("the access record is %d %q with the cache %q, want the refused hit", last.Status, last.Code, last.Cache)
				}
				if calls := len(account.Calls()); calls != 1 {
					t.Errorf("the provider has got %d calls, want the first one alone", calls)
				}
			})
			t.Run(fmt.Sprintf("an answer that is refused, stream %t", stream), func(t *testing.T) {
				n := newSemanticNode(t)
				account := n.provider("account", a.provider, "")
				n.serve(n.guarded(&outputGuard{refuse: "Hello"})...)
				for i := range 2 {
					wantAnswer(t, n.do(a.ask(t.Context(), "acme", "Say hello.", stream)), http.StatusBadRequest, "RZ-AI-010")
					if got, want := n.skipped(), map[string]int64{"blocked": int64(i) + 1}; !maps.Equal(got, want) {
						t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
					}
				}
				if calls := len(account.Calls()); calls != 2 {
					t.Errorf("the provider has got %d calls, want one for each request", calls)
				}
			})
			t.Run(fmt.Sprintf("an answer that is redacted, stream %t", stream), func(t *testing.T) {
				n := newSemanticNode(t)
				n.provider("account", a.provider, "")
				n.serve(n.guarded(&outputGuard{redact: "Hello"})...)
				first := n.do(a.ask(t.Context(), "acme", "Say hello.", stream))
				if !strings.Contains(first.Body.String(), "[REDACTED]") || strings.Contains(first.Body.String(), "Hello") {
					t.Fatalf("the client gets %q, want the redacted answer", first.Body)
				}
				if entry := string(n.stored().Entry.Completion); !strings.Contains(entry, "[REDACTED]") || strings.Contains(entry, "Hello") {
					t.Errorf("the entry is %s, want the answer as the client got it", entry)
				}
				hit := n.do(a.ask(t.Context(), "acme", "Say hello.", !stream))
				if got, want := a.said(t, hit, !stream), a.said(t, first, stream); !reflect.DeepEqual(got, want) {
					t.Errorf("the hit says\n%v\nwant\n%v", got, want)
				}
			})
		}
	})
}

// rewriting is the document of the Policy shape, which writes the word Hello twice in an
// answer.
func rewriting() string {
	return document("Policy", "shape", `{type: transform.response, config: {replace: [{pattern: "Hello", replacement: "Hello Hello"}]}}`)
}

// TestSemanticCacheBehindATransform: on a Route whose Policies rewrite answers, the entry
// is what the provider has sent, so a hit is rewritten once, as the first answer was.
func TestSemanticCacheBehindATransform(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		n := newSemanticNode(t)
		n.provider("account", a.provider, "")
		n.serve(append(n.cached(a.surface, "", []string{"shape"}, "account"), rewriting())...)
		first := n.do(a.ask(t.Context(), "acme", "Say hello.", false))
		if got := strings.Count(first.Body.String(), "Hello"); got != 2 {
			t.Fatalf("the client gets %q, want the rewritten answer", first.Body)
		}
		if entry := string(n.stored().Entry.Completion); strings.Count(entry, "Hello") != 1 {
			t.Errorf("the entry is %s, want the answer of the provider", entry)
		}
		hit := n.do(a.ask(t.Context(), "acme", "Say hello.", false))
		if got, want := a.said(t, hit, false), a.said(t, first, false); !reflect.DeepEqual(got, want) {
			t.Errorf("the hit says\n%v\nwant\n%v", got, want)
		}
		if records := n.alog.Records(); records[1].Cache != "hit" {
			t.Errorf("the second request is a %s, want a hit", records[1].Cache)
		}
	})
}

// used returns what the counter of the ai.token-budget Policy budget holds in the unit.
func (n *semanticNode) used(unit string) int64 {
	n.t.Helper()
	call := &statestore.Call{Kind: statestore.OpBudget, Timeout: budgetTimeout, Budget: statestore.Budget{
		ID: statestore.ReservationID{1}, Digest: statestore.DigestOf(""),
		Limits: []statestore.BudgetLimit{{BudgetCounter: statestore.BudgetCounter{Policy: "budget", Unit: unit, Window: time.Hour}}},
	}}
	n.store.Consume(n.t.Context(), nil, []*statestore.Call{call})
	if call.Err != nil || !call.Budget.Reserved {
		n.t.Fatalf("read the counter in %s: %v", unit, call.Err)
	}
	n.store.Driver.Write(n.t.Context(), []*statestore.Write{{Kind: statestore.OpSettle, Timeout: budgetTimeout, Settle: call.Budget.Release()}})
	return call.Budget.Limits[0].Used
}

// settled waits for the settlement of a request.
func (n *semanticNode) settled() {
	n.t.Helper()
	select {
	case w := <-n.store.settled:
		if w.Kind != statestore.OpSettle || w.Err != nil || !w.Applied {
			n.t.Errorf("a write of kind %v: applied %t, %v, want a settlement that applies", w.Kind, w.Applied, w.Err)
		}
	case <-n.t.Context().Done():
		n.t.Fatal("no reservation has been settled")
	}
}

// priced are the documents of a Route like that of cached with an ai.token-budget Policy
// in front of the cache, with budgets of tokens and of the currency, whose account has the
// prices in it.
func (n *semanticNode) priced(charge bool, currency string) []string {
	docs := n.cached(v1alpha1.AISurfaceOpenAI, "", []string{"budget"}, "account")
	last := len(docs) - 1
	docs[last] = strings.Replace(docs[last], "config: {", fmt.Sprintf("config: {chargeHits: %t, ", charge), 1)
	return append(docs, document("Policy", "budget",
		"{type: ai.token-budget, config: {limits: [{tokens: 100000, window: 1h}, {amount: \"100\", currency: "+currency+", window: 1h}]}}"))
}

// TestSemanticCacheTokenBudget: a hit gives a Token Budget all of R back, so it is free,
// and under chargeHits it is charged what the completion used when it was made, in tokens
// and in the currency of the budget. An entry without a cost in that currency, as after a
// change of the prices, is a miss.
func TestSemanticCacheTokenBudget(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		const prices = `pricing: {currency: %s, version: "1", models: [{model: account-model, inputPerMillionTokens: "2", outputPerMillionTokens: "10"}]}`
		for _, charge := range []bool{false, true} {
			t.Run(fmt.Sprintf("chargeHits %t", charge), func(t *testing.T) {
				n := newSemanticNode(t)
				account := n.provider("account", a.provider, fmt.Sprintf(prices, "USD"))
				n.serve(n.priced(charge, "USD")...)
				// wants checks the budgets after an answer of the provider and so many hits. It has
				// got a prompt of 2 tokens and has written 4, for 44 millionths.
				wants := func(when string, hits int64) {
					t.Helper()
					n.settled()
					answers := int64(1)
					if charge {
						answers += hits
					}
					if tokens, micros := n.used("tokens"), n.used("USD"); tokens != 6*answers || micros != 44*answers {
						t.Errorf("%s the budgets hold %d tokens and %d millionths, want %d and %d", when, tokens, micros, 6*answers, 44*answers)
					}
				}
				if res := n.do(a.ask(t.Context(), "acme", "Say hello.", true)); res.Code != http.StatusOK {
					t.Fatalf("the first answer is %d %s", res.Code, res.Body)
				}
				if entry := n.stored().Entry; entry.Usage != (ai.Usage{Input: 2, Output: 4}) || entry.Cost != 44 || entry.Currency != "USD" {
					t.Errorf("the entry has %+v, %d %s, want what the attempt used and cost", entry.Usage, entry.Cost, entry.Currency)
				}
				wants("after the first answer", 0)
				for hits, stream := range []bool{false, true} {
					if res := n.do(a.ask(t.Context(), "acme", "Say hello.", stream)); res.Code != http.StatusOK {
						t.Fatalf("a hit is %d %s", res.Code, res.Body)
					}
					wants(fmt.Sprintf("after %d hits", hits+1), int64(hits)+1)
				}
				if calls := len(account.Calls()); calls != 1 {
					t.Fatalf("the provider has got %d calls, want the first one alone", calls)
				}

				// The prices of the account are in another currency from now on, and so is the
				// budget.
				for i := range n.providers {
					n.providers[i] = strings.Replace(n.providers[i], "currency: USD", "currency: EUR", 1)
				}
				n.serve(n.priced(charge, "EUR")...)
				if res := n.do(a.ask(t.Context(), "acme", "Say hello.", false)); res.Code != http.StatusOK {
					t.Fatalf("the answer after the change is %d %s", res.Code, res.Body)
				}
				n.settled()
				calls, want := len(account.Calls()), 1
				if charge {
					want = 2
					if entry := n.stored().Entry; entry.Currency != "EUR" {
						t.Errorf("the new entry has a cost in %s, want EUR", entry.Currency)
					}
				}
				if calls != want {
					t.Errorf("the provider has got %d calls after the change of the currency, want %d", calls, want)
				}
			})
		}
	})
}

// TestSemanticCachePrincipals: nobody gets the answer that another principal got, though
// both ask the same, and a Route that does not know who asks caches nothing.
func TestSemanticCachePrincipals(t *testing.T) {
	a := facadeAPI()
	n := newSemanticNode(t)
	account := n.provider("account", a.provider, "")
	docs := n.cached(a.surface, "", nil, "account")
	n.serve(docs...)
	for i, who := range []string{"acme", "globex", "acme", "globex"} {
		if res := n.do(a.ask(t.Context(), who, "Say hello.", false)); res.Code != http.StatusOK {
			t.Fatalf("the answer to %s is %d %s", who, res.Code, res.Body)
		}
		if i < 2 {
			n.stored()
		}
	}
	if calls := len(account.Calls()); calls != 2 {
		t.Errorf("the provider has got %d calls, want one for each principal", calls)
	}
	// The same Route without its auth-class Policy.
	for i := range docs {
		docs[i] = strings.Replace(docs[i], "{name: keys}, ", "", 1)
	}
	n.serve(docs...)
	embedded := len(n.embedder.Calls())
	for range 2 {
		if res := n.do(a.ask(t.Context(), "", "Say hello.", false)); res.Code != http.StatusOK {
			t.Fatalf("the answer to nobody in particular is %d %s", res.Code, res.Body)
		}
	}
	if calls := len(account.Calls()); calls != 4 {
		t.Errorf("the provider has got %d calls, want one for each request without a principal", calls)
	}
	if got := len(n.embedder.Calls()); got != embedded || len(n.skipped()) != 0 {
		t.Errorf("%d questions are embedded and %v answers skipped for nobody, want none", got-embedded, n.skipped())
	}
	var results []string
	for _, r := range n.alog.Records() {
		results = append(results, r.Cache)
	}
	if want := []string{"miss", "miss", "hit", "hit", "bypass", "bypass"}; !slices.Equal(results, want) {
		t.Errorf("the access records have %v, want %v", results, want)
	}
}

// TestSemanticCacheFailures: where the account that embeds or the State Store does not
// answer, the request goes to the model under failureMode open, the default, and is
// refused with the code of the failure under closed.
func TestSemanticCacheFailures(t *testing.T) {
	a := facadeAPI()
	for _, c := range []struct {
		name string
		fail func(t *testing.T, n *semanticNode)
		code string
	}{
		{"the account that embeds is broken", func(t *testing.T, n *semanticNode) {
			if err := n.embedder.SetAnswer(mockai.Embed, mockai.Answer{Failure: mockai.Broken}); err != nil {
				t.Fatal(err)
			}
		}, "RZ-AI-014"},
		{"a lookup takes too long", func(_ *testing.T, n *semanticNode) { n.store.broken.Store(statestore.ErrTimeout) }, "RZ-STS-001"},
		{"the State Store has no vector search", func(_ *testing.T, n *semanticNode) { n.store.vectors.Semantic = nil }, "RZ-STS-005"},
	} {
		for _, mode := range []string{"", "failureMode: closed"} {
			t.Run(c.name+" "+mode, func(t *testing.T) {
				n := newSemanticNode(t)
				account := n.provider("account", a.provider, "")
				n.serve(n.cached(a.surface, mode, nil, "account")...)
				c.fail(t, n)
				res := n.do(a.ask(t.Context(), "acme", "Say hello.", true))
				record := n.record()
				if record.Cache != "bypass" || len(n.skipped()) != 0 {
					t.Errorf("the access record has the cache %q and %v answers are skipped, want a bypass", record.Cache, n.skipped())
				}
				if mode != "" {
					wantAnswer(t, res, http.StatusServiceUnavailable, c.code)
					if calls := len(account.Calls()); calls != 0 || record.Code != c.code {
						t.Errorf("the provider has got %d calls and the record has the code %q, want none and %s", calls, record.Code, c.code)
					}
					return
				}
				if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Hello") || record.Code != "" {
					t.Errorf("the client gets %d %q and the record has the code %q, want the answer of the provider", res.Code, res.Body, record.Code)
				}
			})
		}
	}
}

// TestSemanticCacheClientLeaves: an answer whose client leaves in the middle is no whole
// one, so nobody else gets it either.
func TestSemanticCacheClientLeaves(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		n := newSemanticNode(t)
		account := n.provider("account", a.provider, "")
		gate := mockai.NewGate()
		if err := account.Enqueue(mockai.Generate, mockai.Answer{Text: []string{"Hello", " again"}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}}); err != nil {
			t.Fatal(err)
		}
		n.serve(n.cached(a.surface, "", nil, "account")...)
		ctx, leave := context.WithCancel(t.Context())
		defer leave()
		c := n.liveDo(a.ask(ctx, "acme", "Say hello.", true))
		c.began()
		for said := ""; !strings.Contains(said, "Hello"); {
			said = c.next()
		}
		leave()
		if got, _ := c.ends(); strings.Contains(got, "again") {
			t.Errorf("the client that has left gets %q", got)
		}
		gate.Open()
		if got, want := n.skipped(), map[string]int64{"truncated": 1}; !maps.Equal(got, want) {
			t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
		}
		if res := n.do(a.ask(t.Context(), "acme", "Say hello.", true)); !strings.Contains(res.Body.String(), "mock") {
			t.Errorf("the next client gets %q, want an answer of the provider", res.Body)
		}
		n.stored()
	})
}

// TestSemanticCacheClientLeavesARewrittenAnswer: nobody else gets one either whose client
// leaves while the Node sends what the Policies have made of it, though the Node has all
// that the provider wrote.
func TestSemanticCacheClientLeavesARewrittenAnswer(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		n := newSemanticNode(t)
		account := n.provider("account", a.provider, "")
		n.serve(append(n.cached(a.surface, "", []string{"shape"}, "account"), rewriting())...)
		func() {
			defer func() {
				if v := recover(); v != nil && v != any(http.ErrAbortHandler) {
					panic(v)
				}
			}()
			n.h.ServeHTTP(&shortWriter{ResponseRecorder: httptest.NewRecorder(), room: 10}, a.ask(t.Context(), "acme", "Say hello.", false))
		}()
		if got, want := n.skipped(), map[string]int64{"truncated": 1}; !maps.Equal(got, want) {
			t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
		}
		n.do(a.ask(t.Context(), "acme", "Say hello.", false))
		n.stored()
		if calls := len(account.Calls()); calls != 2 {
			t.Errorf("the provider has got %d calls, want one for each request", calls)
		}
	})
}

// TestSemanticCacheEndedStreams: a stream that a Policy has ended in onChunk, as a Plugin
// may, is no whole answer, whether the entry would be what the client got or what the
// provider has sent.
func TestSemanticCacheEndedStreams(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		guard := document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: words, denyList: [sesame]}]}}")
		for name, docs := range map[string][]string{"of the client": {guard}, "of the provider": {guard, rewriting()}} {
			t.Run(name, func(t *testing.T) {
				n := newSemanticNode(t)
				account := n.provider("account", a.provider, "")
				n.scripts["guard"] = filterFunc(func(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
					if p == phase.OnChunk && strings.Contains(string(x.Chunk().Data()), "Hello") {
						x.Chunk().End("")
					}
					return filter.Next()
				})
				n.serve(append(n.cached(a.surface, "", []string{"guard", "shape"}[:len(docs)], "account"), docs...)...)
				for i := range 2 {
					res := n.do(a.ask(t.Context(), "acme", "Say hello.", true))
					if got := res.Body.String(); res.Code != http.StatusOK || !strings.Contains(got, "Hello") || strings.Contains(got, "[DONE]") || strings.Contains(got, "response.completed") {
						t.Errorf("the client gets %d %q, want a stream that ends early", res.Code, got)
					}
					if got, want := n.skipped(), map[string]int64{"truncated": int64(i) + 1}; !maps.Equal(got, want) {
						t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
					}
				}
				if calls := len(account.Calls()); calls != 2 {
					t.Errorf("the provider has got %d calls, want one for each request", calls)
				}
			})
		}
	})
}

// TestSemanticCacheOwnAnswers: where a Policy answers in the place of the model, as a
// Plugin may before the provider hears of the request, the cache keeps neither its answer
// nor the one of the model, whatever status it answers with.
func TestSemanticCacheOwnAnswers(t *testing.T) {
	const own = `{"said":"No comment."}`
	eachFacade(t, func(t *testing.T, a clientAPI) {
		guard := func(spec string) string { return document("Policy", "guard", spec) }
		detects := guard("{type: ai.guardrail, config: {streaming: buffer, detectors: [{name: words, denyList: [sesame]}]}}")
		replaces := guard(`{type: transform.request, config: {replace: [{pattern: "sesame", replacement: "seed"}]}}`)
		for _, c := range []struct {
			name  string
			phase phase.Phase
			// policies are those of the Route, and upstream those of the Upstream.
			policies []string
			upstream string
			docs     []string
			// calls is how many of them the provider gets for two requests.
			calls int
		}{
			{name: "a later Policy of the Route", phase: phase.OnRequestBody, policies: []string{"guard"}, docs: []string{replaces}},
			{name: "a Policy of the Upstream", phase: phase.OnUpstreamRequest, upstream: "policies: [{name: guard}]", docs: []string{replaces}},
			{name: "one that reads the answer behind the cache", phase: phase.OnResponse, policies: []string{"guard"}, docs: []string{detects}, calls: 2},
			{name: "one that reads the answer before the cache", phase: phase.OnResponse, policies: []string{"guard"}, docs: []string{guard("{type: headers, config: {response: {remove: [x-provider]}}}")}, calls: 2},
			{name: "one on a Route that rewrites answers", phase: phase.OnResponse, policies: []string{"guard", "shape"}, docs: []string{detects, rewriting()}, calls: 2},
		} {
			for _, status := range []int{http.StatusOK, http.StatusForbidden} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, %d, stream %t", c.name, status, stream), func(t *testing.T) {
						n := newSemanticNode(t)
						account := n.provider("account", a.provider, "")
						n.scripts["guard"] = filterFunc(func(_ context.Context, p phase.Phase, x filter.Exchange) filter.Result {
							if p != c.phase {
								return filter.Next()
							}
							res := &filter.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: []byte(own)}
							if p != phase.OnResponse {
								return filter.Reply(res)
							}
							x.ReplaceResponse(res)
							return filter.Next()
						})
						docs := append(n.cached(a.surface, "", c.policies, "account"), c.docs...)
						docs[1] = aiUpstream(a.surface, c.upstream, "chat")
						n.serve(docs...)
						for i := range 2 {
							if res := n.do(a.ask(t.Context(), "acme", "Say hello.", stream)); res.Code != status || res.Body.String() != own {
								t.Errorf("the client gets %d %q, want the answer of the Policy", res.Code, res.Body)
							}
							if got, want := n.skipped(), map[string]int64{"blocked": int64(i) + 1}; !maps.Equal(got, want) {
								t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
							}
						}
						if calls := len(account.Calls()); calls != c.calls {
							t.Errorf("the provider has got %d calls, want %d", calls, c.calls)
						}
					})
				}
			}
		}
	})
}

// TestSemanticCacheAfterARefusal: what the next candidate answers after a refusal for the
// content policy of the first is an answer like any other, and a refusal that the client
// gets is none.
func TestSemanticCacheAfterARefusal(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		n := newSemanticNode(t)
		first, second := n.provider("strict", a.provider, ""), n.provider("other", a.provider, "")
		refusal := mockai.Answer{Failure: mockai.PolicyRefused}
		refused := func(res result) { wantAnswer(t, res, http.StatusBadRequest, "RZ-AI-012") }
		if a.provider == v1alpha1.AIDialectAnthropic {
			// Its refusal is an answer without a word of the model.
			refusal = mockai.Answer{Stop: mockai.StopRefused}
			refused = func(res result) {
				if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"incomplete_details":{"reason":"content_filter"}`) {
					t.Errorf("the client gets %d %q, want the refusal of the last candidate", res.Code, res.Body)
				}
			}
		}
		if err := first.SetAnswer(mockai.Generate, refusal); err != nil {
			t.Fatal(err)
		}
		if err := second.Enqueue(mockai.Generate, refusal); err != nil {
			t.Fatal(err)
		}
		n.serve(n.cached(a.surface, "", nil, "strict", "other")...)
		refused(n.do(a.ask(t.Context(), "acme", "Say hello.", false)))
		if got, want := n.skipped(), map[string]int64{"blocked": 1}; !maps.Equal(got, want) {
			t.Errorf("the Route counts the skipped stores %v, want %v", got, want)
		}
		for i := range 2 {
			if res := n.do(a.ask(t.Context(), "acme", "Say hello.", false)); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Hello") {
				t.Fatalf("the client gets %d %q, want the answer of the other candidate", res.Code, res.Body)
			}
			if i == 0 {
				n.stored()
			}
		}
		if a, b := len(first.Calls()), len(second.Calls()); a != 2 || b != 2 {
			t.Errorf("the candidates have got %d and %d calls, want the second request answered by the other and the third by the cache", a, b)
		}
	})
}

// TestSemanticCacheLongAnswers: a completion of 32 KiB is stored, and one that is a byte
// longer is not. The client gets either to its end.
func TestSemanticCacheLongAnswers(t *testing.T) {
	eachFacade(t, func(t *testing.T, a clientAPI) {
		// size returns the length of the entry of an answer with so many bytes of text.
		size := func(t *testing.T, length int) (int, map[string]int64) {
			t.Helper()
			n := newSemanticNode(t)
			account := n.provider("account", a.provider, "")
			var pieces []string
			for piece := range slices.Chunk([]byte(strings.Repeat("a", length)), 1000) {
				pieces = append(pieces, string(piece))
			}
			if err := account.SetAnswer(mockai.Generate, mockai.Answer{Text: pieces, Usage: &ai.Usage{Input: 1, Output: 1}}); err != nil {
				t.Fatal(err)
			}
			docs := n.cached(a.surface, "", nil, "account")
			docs[0] = strings.Replace(docs[0], "maxOutputTokens: 100", "maxOutputTokens: 100000", 1)
			n.serve(docs...)
			res := n.do(a.ask(t.Context(), "acme", "Say hello.", true))
			var doc struct {
				Choices []struct{ Message struct{ Content string } }
				Output  []struct{ Content []struct{ Text string } }
			}
			if said, err := json.Marshal(a.said(t, res, true)); err != nil || json.Unmarshal(said, &doc) != nil {
				t.Fatalf("the client gets %s, %v, want an answer", said, err)
			}
			got := 0
			for _, c := range doc.Choices {
				got += len(c.Message.Content)
			}
			for _, item := range doc.Output {
				for _, c := range item.Content {
					got += len(c.Text)
				}
			}
			if res.Code != http.StatusOK || got != length {
				t.Fatalf("the client gets %d with %d bytes of text, want all %d", res.Code, got, length)
			}
			if skipped := n.skipped(); len(skipped) > 0 {
				return 0, skipped
			}
			return len(n.stored().Entry.Completion), nil
		}
		short, _ := size(t, 1000)
		most := 1000 + statestore.MaxSemanticCompletion - short
		if got, skipped := size(t, most); got != statestore.MaxSemanticCompletion {
			t.Errorf("an answer of 32 KiB has an entry of %d bytes, skipped %v", got, skipped)
		}
		if got, skipped := size(t, most+1); !maps.Equal(skipped, map[string]int64{"size_limit": 1}) {
			t.Errorf("an answer of 32 KiB and a byte has an entry of %d bytes, skipped %v, want none", got, skipped)
		}
	})
}

// TestSemanticCacheNewRevision: a Revision that embeds with another model starts the cache
// afresh, and one that changes nothing of what is compared goes on with it.
func TestSemanticCacheNewRevision(t *testing.T) {
	a := facadeAPI()
	n := newSemanticNode(t)
	account := n.provider("account", a.provider, "")
	docs := n.cached(a.surface, "", nil, "account")
	ask := func(want string) {
		t.Helper()
		if res := n.do(a.ask(t.Context(), "acme", "Say hello.", false)); res.Code != http.StatusOK {
			t.Fatalf("the client gets %d %q", res.Code, res.Body)
		}
		records := n.alog.Records()
		if got := records[len(records)-1].Cache; got != want {
			t.Errorf("the request is a %s, want a %s", got, want)
		}
		if want == "miss" {
			n.stored()
		}
	}
	change := func(old, by string) {
		t.Helper()
		changed := false
		for i := range docs {
			next := strings.Replace(docs[i], old, by, 1)
			changed, docs[i] = changed || next != docs[i], next
		}
		if !changed {
			t.Fatalf("no document has %q", old)
		}
		n.serve(docs...)
	}
	n.serve(docs...)
	ask("miss")
	ask("hit")
	change("{type: ai.semantic-cache, ", "{type: ai.semantic-cache, failureMode: closed, ")
	ask("hit")
	change("model: embed,", "model: embed-large,")
	ask("miss")
	ask("hit")
	change("dimensions: 16", "dimensions: 32")
	ask("miss")
	change("model: embed-large, dimensions: 32", "model: embed, dimensions: 16")
	ask("hit")
	if calls := len(account.Calls()); calls != 3 {
		t.Errorf("the provider has got %d calls, want one for each embedding", calls)
	}
}
