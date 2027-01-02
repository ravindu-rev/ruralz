// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// start is where the fake clock starts.
func start() time.Time { return time.Date(2026, 10, 17, 10, 20, 0, 0, time.UTC) }

// What the tests set, where they set nothing else.
const (
	stateTimeout = 50 * time.Millisecond
	dimensions   = 8
	threshold    = 0.9
	ttl          = time.Hour
)

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

// fixture is the Node around the Filters of a test: a fake clock, a State Store with
// vector search, a post-commit queue that writes when the test says so, a provider that
// embeds, and the debug log and the metrics of a Route.
type fixture struct {
	clk      *clocktest.Fake
	store    *store
	queue    *queue
	embedder *embedder
	cel      expr.Compiler
	factory  *Factory
	log      *journal
	route    *routeMetrics
}

func newFixture(tb testing.TB, o Options) *fixture {
	tb.Helper()
	fx := &fixture{clk: clocktest.New(start()), queue: &queue{}, embedder: &embedder{usage: ai.Usage{Input: 7}}, cel: celtest.Compiler(tb), log: &journal{}, route: newRouteMetrics()}
	fx.store = &store{Fake: &statestoretest.Fake{Semantic: statestoretest.NewSemanticModel(statestore.Limits{}), Clock: fx.clk}}
	if o.Clock == nil {
		o.Clock = fx.clk
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewJSONHandler(fx.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	fx.factory = NewFactory(o)
	return fx
}

// store is a State Store with vector search. fault, when set, decides about each lookup
// in place of it, hopeless is what it knows of one beforehand, and full what its memory
// rules say of a store.
type store struct {
	*statestoretest.Fake
	fault    func(c *statestore.Call, run func())
	hopeless *statestore.Error
	full     bool
	lookups  atomic.Int64
}

func (s *store) CheckSemantic(ctx context.Context, rb *statestore.RequestBudget, c *statestore.Call) *statestore.Error {
	if s.hopeless != nil {
		return s.hopeless
	}
	return s.Fake.CheckSemantic(ctx, rb, c)
}

func (s *store) Read(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) {
	s.lookups.Add(1)
	if s.fault == nil {
		s.Fake.Read(ctx, rb, calls)
		return
	}
	for _, c := range calls {
		s.fault(c, func() { s.Fake.Read(ctx, rb, []*statestore.Call{c}) })
	}
}

func (s *store) AdmitSemanticBytes(*statestore.SemanticKey, int) bool { return !s.full }

// queue is a post-commit queue. It keeps what it gets until the test writes it, and
// takes nothing when full.
type queue struct {
	mu     sync.Mutex
	writes []*statestore.Write
	full   bool
}

func (q *queue) Enqueue(class statestore.WriteClass, w *statestore.Write) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.full || class != statestore.ClassSemantic {
		return false
	}
	q.writes = append(q.writes, w)
	return true
}

// flush writes what the queue holds, as the queue of a Node does, and returns the
// stores.
func (fx *fixture) flush(tb testing.TB) []*statestore.SemanticStore {
	tb.Helper()
	fx.queue.mu.Lock()
	writes := fx.queue.writes
	fx.queue.writes = nil
	fx.queue.mu.Unlock()
	fx.store.Write(tb.Context(), writes)
	var out []*statestore.SemanticStore
	for _, w := range writes {
		if w.Kind != statestore.OpSemanticSet || w.Timeout != stateTimeout {
			tb.Fatalf("write = %+v, want a store of the Semantic Cache with the timeout of the Policy", w)
		}
		w.Semantic.Observer.SemanticStored(w.Semantic, w.Err)
		out = append(out, w.Semantic)
	}
	return out
}

// embedder is a provider that embeds a text as the vector that the test has given it,
// and any other as one that is near to nothing else.
type embedder struct {
	mu      sync.Mutex
	vectors map[string][]float32
	// err fails the call, and block runs before it.
	err   error
	block func(ctx context.Context) error
	usage ai.Usage
	calls []modelcall.Embedding
}

var _ modelcall.Accounts = (*embedder)(nil)

func (e *embedder) Moderate(context.Context, filter.Exchange, modelcall.Moderation) (bool, *usage.Attempt, error) {
	panic("the Semantic Cache moderates nothing")
}

func (e *embedder) Embed(ctx context.Context, _ filter.Exchange, m modelcall.Embedding) ([][]float32, *usage.Attempt, error) {
	e.mu.Lock()
	e.calls = append(e.calls, m)
	err, block := e.err, e.block
	e.mu.Unlock()
	a := &usage.Attempt{Provider: m.Provider, Model: m.Model, Settlement: usage.SettlementReported, Usage: e.usage}
	if block != nil && err == nil {
		err = block(ctx)
	}
	if err != nil {
		a.Settlement, a.Usage = usage.SettlementFailed, ai.Usage{}
		return nil, a, err
	}
	var out [][]float32
	for _, text := range m.Texts {
		v := e.vectors[text]
		if v == nil {
			v = statestoretest.Embedding(text, int(m.Dimensions))
		}
		out = append(out, slices.Clone(v))
	}
	return out, a, nil
}

// means has the provider embed text as v.
func (e *embedder) means(text string, v []float32) {
	if e.vectors == nil {
		e.vectors = map[string][]float32{}
	}
	e.vectors[text] = v
}

// journal keeps the lines of the debug log.
type journal struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (j *journal) Write(p []byte) (int, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.text.Write(p)
}

// lines returns the lines since the last call, each as its members.
func (j *journal) lines(tb testing.TB) []map[string]any {
	tb.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []map[string]any
	for line := range bytes.Lines(j.text.Bytes()) {
		var m map[string]any
		if err := json.Unmarshal(line, &m); err != nil {
			tb.Fatalf("log line %s: %v", line, err)
		}
		delete(m, "time")
		out = append(out, m)
	}
	j.text.Reset()
	return out
}

// counter counts.
type counter struct{ n atomic.Uint64 }

func (c *counter) Add(_ emit.Stripe, n uint64) { c.n.Add(n) }

// histogram keeps the values it gets.
type histogram struct {
	emit.Histogram
	mu     sync.Mutex
	values []uint64
}

func (h *histogram) Record(_ emit.Stripe, v uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.values = append(h.values, v)
}

// embeddingCall is the ID of the embedding call of the Policies of the tests.
const embeddingCall emit.AICallID = 3

// routeMetrics are the handles of the Route.
type routeMetrics struct {
	*emit.RouteMetrics
	settled, input counter
	duration       histogram
}

func newRouteMetrics() *routeMetrics {
	m := &routeMetrics{RouteMetrics: &emit.RouteMetrics{AI: emit.NoopRouteAI()}}
	for i := range m.AI.SemanticCache {
		m.AI.SemanticCache[i] = &counter{}
	}
	for i := range m.AI.StoreSkipped {
		m.AI.StoreSkipped[i] = &counter{}
	}
	call := emit.NoopAICall()
	call.Settled, call.Tokens[emit.AITokensInput], call.Duration = &m.settled, &m.input, &m.duration
	m.AI.PolicyCalls = []emit.AIPolicyCall{{ID: embeddingCall, Metrics: call}}
	return m
}

// results returns what the Route has counted of requests by their result, and skipped
// what it has counted of answers that were not stored by the reason.
func (m *routeMetrics) results() map[string]uint64 {
	return counted(m.AI.SemanticCache[:], catalog.AISemanticCacheResults())
}

func (m *routeMetrics) skipped() map[string]uint64 {
	return counted(m.AI.StoreSkipped[:], catalog.AISemanticCacheSkipReasons())
}

func counted(counters []emit.Counter, labels []string) map[string]uint64 {
	out := map[string]uint64{}
	for i, label := range labels {
		if n := counters[i].(*counter).n.Load(); n > 0 {
			out[label] = n
		}
	}
	return out
}

// config returns the config of a Policy with an embedding.
func config() *v1alpha1.AISemanticCacheConfig {
	return &v1alpha1.AISemanticCacheConfig{Embedding: v1alpha1.SemanticEmbedding{Provider: "embedder", Model: "embed-small", Dimensions: dimensions}}
}

// env returns what a Policy with the config is built from.
func (fx *fixture) env(cfg any) filter.BuildEnv {
	m := emit.PolicyMetrics{AI: emit.NoopPolicyAI()}
	m.AI.Calls = []emit.AICallID{embeddingCall}
	return filter.BuildEnv{
		Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: "answers"}, Spec: v1alpha1.PolicySpec{Type: Type}},
		Config: cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phase.OnRequestBody, phase.OnResponse),
		CEL: fx.cel.NewBuilder(nil, expr.InputCaps{}), StateStore: fx.store, Enqueuer: fx.queue, StateStoreTimeout: stateTimeout,
		Site: func(p expr.PlaceID) expr.Site {
			return expr.Site{Place: p, Scope: phase.ScopeRoute, PolicyType: Type, AI: true}
		},
		Metrics: &m,
	}
}

// build returns the Filter of the config.
func (fx *fixture) build(tb testing.TB, cfg *v1alpha1.AISemanticCacheConfig) *Filter {
	tb.Helper()
	f, err := fx.factory.Build(tb.Context(), fx.env(cfg))
	if err != nil {
		tb.Fatalf("Build: %v", err)
	}
	return f.(*Filter)
}

// model describes an AIModel with two candidates, each at 2 and 10 units of a currency
// for a million tokens in and out.
type model struct {
	// name is chat for "", currency USD, and dialect that of the façade.
	name, currency string
	dialect        v1alpha1.AIDialect
	// cache is cache.semantic.
	cache *v1alpha1.SemanticCache
}

// models returns the AIModels of an Upstream that has m alone.
func models(tb testing.TB, m model) []*modelcall.Model {
	tb.Helper()
	m.name, m.currency, m.dialect = cmp.Or(m.name, "chat"), cmp.Or(m.currency, "USD"), cmp.Or(m.dialect, v1alpha1.AIDialectOpenAI)
	spec := v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{
		{Name: "primary", Provider: "p1", Model: "m1"}, {Name: "backup", Provider: "p1", Model: "m1"},
	}}
	if m.cache != nil {
		spec.Cache = &v1alpha1.AIModelCache{Semantic: m.cache}
	}
	return []*modelcall.Model{modelcalltest.Model(tb, m.name, spec, []*modelcall.Provider{
		modelcalltest.Provider(tb, "p1", modelcalltest.Priced(m.dialect, "m1", m.currency, "2", "10")),
	})}
}

// semantic returns the parameters of a cache.semantic that keeps an answer for ttl.
func semantic(similarity float64) *v1alpha1.SemanticCache {
	return &v1alpha1.SemanticCache{SimilarityThreshold: similarity, TTL: v1alpha1.Duration(ttl)}
}

// api is an API of a model: how a client asks a question in it, for a stream or not, and
// the document with which a model answers it.
type api struct {
	name    string
	dialect v1alpha1.AIDialect
	// path is that of a request, and streams that of one for a stream where the API has
	// another for it. "" is that of the first operation of the dialect.
	path, streams string
	query         string
	ask           func(question string, stream bool) string
	doc           func(answer string) string
	// streamed is the Content-Type of its streams.
	streamed string
}

// flagged writes a request whose body says whether it asks for a stream.
func flagged(format string) func(string, bool) string {
	return func(question string, stream bool) string { return fmt.Sprintf(format, stream, question) }
}

// pathed writes one whose path says so.
func pathed(format string) func(string, bool) string {
	return func(question string, _ bool) string { return fmt.Sprintf(format, question) }
}

// written writes an answer.
func written(format string) func(string) string {
	return func(answer string) string { return fmt.Sprintf(format, answer) }
}

// apis returns every API that a client may ask in, the façade first.
func apis() []api {
	const (
		sse       = "text/event-stream"
		completed = `{"id":"c1","object":"chat.completion","created":1,"model":"chat","choices":[{"index":0,"message":{"role":"assistant","content":"%s"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
		responded = `{"id":"resp_1","object":"response","created_at":1,"status":"completed","model":"chat","output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant",` +
			`"content":[{"type":"output_text","text":"%s","annotations":[]}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`
		message = `{"id":"msg_1","type":"message","role":"assistant","model":"chat","content":[{"type":"text","text":"%s"}],"stop_reason":"end_turn","stop_sequence":null,` +
			`"usage":{"input_tokens":3,"output_tokens":2}}`
		generated = `{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"%s"}]},"finishReason":"STOP"}],` +
			`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5},"modelVersion":"chat"}`
		conversed = `{"output":{"message":{"role":"assistant","content":[{"text":"%s"}]}},"stopReason":"end_turn","usage":{"inputTokens":3,"outputTokens":2,"totalTokens":5},"metrics":{"latencyMs":1}}`
		chatted   = `{"model":"chat","created_at":"2026-10-17T10:20:00Z","message":{"role":"assistant","content":"%s"},"done_reason":"stop","done":true,"prompt_eval_count":3,"eval_count":2}`
		contents  = `{"contents":[{"role":"user","parts":[{"text":"%s"}]}]}`
		messages  = `{"model":"chat","stream":%t,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"%s"}]}`
		invoked   = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":9,"messages":[{"role":"user","content":"%s"}]}`
		input     = `{"model":"chat","stream":%t,"input":"%s"}`
	)
	// The client of Chat Completions says that it wants the usage only with a stream.
	completions := func(question string, stream bool) string {
		if !stream {
			return fmt.Sprintf(`{"model":"chat","messages":[{"role":"user","content":"%s"}]}`, question)
		}
		return fmt.Sprintf(messages, stream, question)
	}
	return []api{
		{name: "the façade", path: "/v1/chat/completions", ask: completions, doc: written(completed), streamed: sse},
		{name: "openai", dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", ask: completions, doc: written(completed), streamed: sse},
		{name: "openai, Responses", dialect: v1alpha1.AIDialectOpenAI, path: "/v1/responses", ask: flagged(input), doc: written(responded), streamed: sse},
		{name: "anthropic", dialect: v1alpha1.AIDialectAnthropic, ask: flagged(`{"model":"chat","max_tokens":9,"stream":%t,"messages":[{"role":"user","content":"%s"}]}`), doc: written(message), streamed: sse},
		{name: "gemini", dialect: v1alpha1.AIDialectGemini, ask: pathed(contents), doc: written(generated), streamed: sse},
		{name: "gemini as an array", dialect: v1alpha1.AIDialectGemini, query: "alt=json", ask: pathed(contents), doc: written(generated), streamed: "application/json"},
		{name: "bedrock", dialect: v1alpha1.AIDialectBedrock, ask: pathed(`{"messages":[{"role":"user","content":[{"text":"%s"}]}]}`), doc: written(conversed), streamed: "application/vnd.amazon.eventstream"},
		{
			name: "bedrock, InvokeModel", dialect: v1alpha1.AIDialectBedrock, path: "/model/chat/invoke", streams: "/model/chat/invoke-with-response-stream",
			ask: pathed(invoked), doc: written(message), streamed: "application/vnd.amazon.eventstream",
		},
		{name: "ollama", dialect: v1alpha1.AIDialectOllama, ask: flagged(`{"model":"chat","stream":%t,"messages":[{"role":"user","content":"%s"}]}`), doc: written(chatted), streamed: "application/x-ndjson"},
		{name: "mistral", dialect: v1alpha1.AIDialectMistral, path: "/v1/chat/completions", ask: flagged(`{"model":"chat","stream":%t,"messages":[{"role":"user","content":"%s"}]}`), doc: written(completed), streamed: sse},
		{name: "the façade, Responses", path: "/v1/responses", ask: flagged(input), doc: func(answer string) string {
			return responds(fmt.Sprintf(input, false, "a"), fmt.Sprintf(message, answer))
		}, streamed: sse},
	}
}

// facade returns the first of the apis.
func facade() api { return apis()[0] }

// request returns the request that asks the question.
func (a api) request(question string, stream bool) modelcalltest.Request {
	r := modelcalltest.Request{Dialect: a.dialect, Path: a.path, Query: a.query, Stream: stream, Body: a.ask(question, stream)}
	if !stream {
		r.Query = ""
	} else if a.streams != "" {
		r.Path = a.streams
	}
	return r
}

// trip is one request on its way past the Policy.
type trip struct {
	*modelcalltest.Exchange
	fx     *fixture
	flt    *Filter
	result filter.Result
	// before is what was reserved before the Policy saw the request.
	before int64
}

// visitor is who sends the requests of the tests.
func visitor(principal string) *filter.Identity {
	return &filter.Identity{Method: "api-key", Principal: principal, Consumer: celtest.Consumer(expr.Consumer{Name: principal})}
}

// begin sends r to flt, by default as the Consumer acme on the Route chat, to the AIModel
// that the request names. edits change the Exchange before.
func (fx *fixture) begin(tb testing.TB, flt *Filter, r modelcalltest.Request, edits ...func(x *modelcalltest.Exchange)) *trip {
	tb.Helper()
	return fx.within(tb.Context(), tb, flt, r, edits...)
}

// within is begin for a request that ctx ends.
func (fx *fixture) within(ctx context.Context, tb testing.TB, flt *Filter, r modelcalltest.Request, edits ...func(x *modelcalltest.Exchange)) *trip {
	tb.Helper()
	if r.Models == nil {
		r.Models = models(tb, model{dialect: r.Dialect, cache: semantic(threshold)})
	}
	if r.Options.Accounts == nil {
		r.Options.Accounts = fx.embedder
	}
	tr := &trip{Exchange: modelcalltest.New(tb, r), fx: fx, flt: flt}
	rb := statestore.NewRequestBudget(time.Second, 0)
	tr.Ident, tr.RouteV, tr.RouteMetricsV, tr.StateDeadline = visitor("acme"), &expr.Route{Name: "chat"}, fx.route.RouteMetrics, &rb
	for _, edit := range edits {
		edit(tr.Exchange)
	}
	tr.before = tr.Budget.Reserved
	tr.result = flt.Handle(ctx, phase.OnRequestBody, tr)
	return tr
}

// ending is how a request ends that the cache has not answered. The zero value is an
// answer that the client gets to its end.
type ending struct {
	// doc is the document that the model writes, wire what goes to the client in the
	// place of that or of its stream, and leg what the provider has sent, on a Route that
	// rewrites it for the client.
	doc, wire, leg string
	// end ends the attempt, reported and with StopEnd where it says nothing, and before
	// are attempts that failed before it.
	end    modelcall.End
	before []modelcall.End
	// untried says that no attempt was made.
	untried bool
	// status is that of the final response, 200 for 0, and gone says that the client left
	// before there was one, or after cut bytes of it.
	status int
	gone   bool
	cut    int
	// own says that a Policy that the cache hears nothing of has put an answer of its own
	// in the place of the model's, or an error with the code.
	own  bool
	code string
	// decided are the decisions of the guardrails.
	decided []usage.Guardrail
}

// answer ends the request as e says, and gives everything back.
func (tr *trip) answer(tb testing.TB, e ending) {
	tb.Helper()
	x := tr.Exchange
	if tr.result.Outcome != filter.Continue {
		tb.Fatalf("the Policy ended the request: %+v", tr.result)
	}
	for _, g := range e.decided {
		x.Call.Decide(g)
	}
	for _, end := range e.before {
		modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], end)
	}
	if !e.untried {
		if e.end.Settlement == "" {
			e.end.Settlement, e.end.Usage = usage.SettlementReported, ai.Usage{Input: 3, Output: 2}
		}
		if e.end.Stop == dialect.StopNone && e.end.Failure == nil {
			e.end.Stop = dialect.StopEnd
		}
		a := x.Call.Begin(x.Call.Candidates()[0], tr.fx.clk.Now())
		a.End(tr.fx.clk.Now(), e.end)
	}
	f := x.Format()
	contentType, body := f.Framing("").String(), e.wire
	if body == "" {
		stream, err := f.Replay([]byte(e.doc), dialect.ReplayOptions{MaxEvent: 1 << 20, MaxCost: 64 << 20}, nil)
		if err != nil {
			tb.Fatalf("the stream of %s: %v", e.doc, err)
		}
		body = string(stream)
	}
	if e.status == 0 {
		e.status = http.StatusOK
	}
	if e.leg != "" {
		x.LegStatusV, x.LegHeaderV = http.StatusOK, http.Header{"Content-Type": {contentType}}
		x.TeeV = &filtertest.Tee{Body: []byte(e.leg), Complete: true}
	}
	x.Answer(contentType, body)
	x.Msg.(*filtertest.Message).Code = e.status
	if r := tr.flt.Handle(tb.Context(), phase.OnResponse, tr); r.Outcome != filter.Continue {
		tb.Fatalf("onResponse = %+v, want Continue", r)
	}
	switch {
	case e.gone:
		x.FinalV = filter.Final{}
	case e.own:
		x.Msg = &filtertest.Message{Code: e.status, Gen: true, Raw: []byte(body)}
		x.FinalV = filter.Final{Status: e.status, Code: e.code, Committed: true}
	case e.cut > 0:
		x.FinalV = filter.Final{Status: e.status, Committed: true}
		x.Calls.Sent(x, []byte(body[:e.cut]), false)
	default:
		x.FinalV = filter.Final{Status: e.status, Committed: true}
		for piece := range slices.Chunk([]byte(body), 1000) {
			x.Calls.Sent(x, piece, false)
		}
		x.Calls.Sent(x, nil, true)
	}
	tr.end(tb)
}

// end ends the request, and checks that nothing stays reserved.
func (tr *trip) end(tb testing.TB) {
	tb.Helper()
	tr.flt.Finish(tb.Context(), tr)
	if n := tr.Budget.Reserved; n != tr.before {
		tb.Errorf("%d bytes are reserved after Finish, want the %d from before the Policy", n, tr.before)
	}
	if tr.State != nil {
		tb.Errorf("the PolicyState is %v after Finish", tr.State)
	}
}

// hit returns the response of a request that the cache has answered.
func (tr *trip) hit(tb testing.TB) *filter.Response {
	tb.Helper()
	r := tr.result.Response
	if tr.result.Outcome != filter.Respond || r == nil {
		tb.Fatalf("the Policy says %s, want a hit", tr.verdict())
	}
	want := http.Header{"Content-Type": r.Header["Content-Type"], "Cache-Status": r.Header["Cache-Status"]}
	if f := tr.Format(); f.API == dialect.APIInvoke && f.Stream {
		want["X-Amzn-Bedrock-Content-Type"] = []string{"application/json"}
	}
	if r.Status != http.StatusOK || !r.Cached || r.Code != "" || !maps.EqualFunc(r.Header, want, slices.Equal) || len(want["Cache-Status"]) != 1 {
		tb.Errorf("the response is %+v, want 200, cached, with the header fields %v alone", r, want)
	}
	return r
}

// verdict writes what the Policy made of the request: the result, with the reason if
// it gives one, and the code of a failure.
func (tr *trip) verdict() string {
	s := tr.CacheResult
	if why := tr.Annotations[catalog.AttrSemanticCacheReason]; why.Kind() == slog.KindString {
		s += " " + why.String()
	}
	if tr.result.Outcome == filter.CannotDecide {
		s += " undecided " + strconv.Quote(tr.result.Code)
	}
	return s
}

// learn has the model answer a question, and the cache keep the answer.
func (fx *fixture) learn(tb testing.TB, flt *Filter, a api, question, answer string) {
	tb.Helper()
	tr := fx.begin(tb, flt, a.request(question, false))
	tr.answer(tb, ending{doc: a.doc(answer)})
	stored := fx.flush(tb)
	if len(stored) != 1 || stored[0].Outcome != statestore.SemanticStored {
		tb.Fatalf("the cache %s: %v has been stored of %q, skipped %v", tr.verdict(), stored, answer, fx.route.skipped())
	}
}

// said returns the document that a client gets in the format f, whether as one or as a
// stream.
func said(tb testing.TB, f dialect.Format, contentType string, body []byte) string {
	tb.Helper()
	a := dialect.NewAssembly(f, f.Framing(contentType), dialect.AssemblyOptions{MaxDocument: 1 << 20, MaxFrame: 1 << 20, MaxCost: 64 << 20})
	if err := a.Write(body, nil); err != nil {
		tb.Fatalf("read %s: %v", body, err)
	}
	doc, err := a.Document(ai.Usage{}, dialect.UsageNone, nil)
	if err != nil {
		tb.Fatalf("read %s: %v", body, err)
	}
	return string(doc)
}

// toolInput returns the stream of Messages, of InvokeModel or of Converse in which a tool
// gets the input, which stands there between the quotes of a string, and the model is then
// cut off.
func toolInput(tb testing.TB, a dialect.API, input string) string {
	tb.Helper()
	var out []byte
	message := func(name, payload string) {
		var head []byte
		var err error
		for _, h := range [][2]string{{":event-type", name}, {":content-type", "application/json"}, {":message-type", "event"}} {
			if head, err = eventstream.AppendHeader(head, h[0], h[1]); err != nil {
				tb.Fatal(err)
			}
		}
		if out, err = eventstream.Append(out, eventstream.Message{HeaderBlock: head, Payload: []byte(payload)}); err != nil {
			tb.Fatal(err)
		}
	}
	if a != dialect.APIConverse {
		for _, e := range [][2]string{
			{"message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"chat","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":1}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"` + input + `"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":2}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			if a == dialect.APIInvoke {
				message("chunk", `{"bytes":"`+base64.StdEncoding.EncodeToString([]byte(e[1]))+`","p":"abc"}`)
				continue
			}
			out = fmt.Appendf(out, "event: %s\ndata: %s\n\n", e[0], e[1])
		}
		return string(out)
	}
	for _, e := range [][2]string{
		{"messageStart", `{"role":"assistant"}`},
		{"contentBlockStart", `{"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`},
		{"contentBlockDelta", `{"contentBlockIndex":0,"delta":{"toolUse":{"input":"` + input + `"}}}`},
		{"contentBlockStop", `{"contentBlockIndex":0}`},
		{"messageStop", `{"stopReason":"max_tokens"}`},
		{"metadata", `{"usage":{"inputTokens":3,"outputTokens":2,"totalTokens":5},"metrics":{"latencyMs":1}}`},
	} {
		message(e[0], e[1])
	}
	return string(out)
}

// sameJSON reports whether two documents have the same value.
func sameJSON(tb testing.TB, a, b string) bool {
	tb.Helper()
	var values [2]any
	for i, text := range []string{a, b} {
		if err := json.Unmarshal([]byte(text), &values[i]); err != nil {
			tb.Fatalf("%s: %v", text, err)
		}
	}
	return reflect.DeepEqual(values[0], values[1])
}
