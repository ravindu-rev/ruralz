// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// france is the question of most tests.
const france = "What is the capital of France?"

// TestHit: what a model has answered once is the answer to the same question from then
// on, in every API, whether that answer was a stream or not and whichever of the two the
// next client asks for. No attempt is made for it, and it is free.
func TestHit(t *testing.T) {
	for _, a := range apis() {
		for _, streamed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, streamed %v", a.name, streamed), func(t *testing.T) {
				fx := newFixture(t, Options{})
				flt := fx.build(t, config())
				first := fx.begin(t, flt, a.request(france, streamed))
				if got := first.verdict(); got != "miss" {
					t.Fatalf("the first request: %s, want a miss", got)
				}
				first.answer(t, ending{doc: a.doc("Paris.")})
				fx.flush(t)
				for _, stream := range []bool{false, true} {
					x := fx.begin(t, flt, a.request(france, stream))
					r := x.hit(t)
					want := "application/json"
					if stream {
						want = a.streamed
					}
					contentType := r.Header.Get("Content-Type")
					if contentType != want {
						t.Errorf("stream %v: the Content-Type is %q, want %q", stream, contentType, want)
					}
					doc := said(t, x.Format(), contentType, r.Body)
					if !strings.Contains(doc, `"Paris."`) {
						t.Errorf("stream %v: the client reads %s, want Paris", stream, doc)
					}
					reader := dialect.NewReader(x.Format(), dialect.FramingNone, dialect.AnswerOptions{})
					if _, err := reader.Read([]byte(doc)); err != nil {
						t.Fatal(err)
					}
					if u, _ := reader.Usage(); u != (ai.Usage{Input: 3, Output: 2}) {
						t.Errorf("stream %v: the client reads the usage %+v, want that of the answer", stream, u)
					}
					record := x.Call.Record()
					if record.Cache != usage.CacheHit || len(record.Attempts) > 0 {
						t.Errorf("the usage record is %+v, want a hit without an attempt", record)
					}
					h := x.Call.Hit()
					if h == nil || h.Charge || h.Usage != (ai.Usage{Input: 3, Output: 2}) || h.Currency != "USD" || h.Cost.Micros() != 26 {
						t.Errorf("the hit is %+v, want the usage and the 26 millionths of the answer, free", h)
					}
					if n := x.Calls.Charge(); n != 0 {
						t.Errorf("a Token Budget is charged %d tokens", n)
					}
					// The Policy has nothing more to do with an answer of its own.
					x.Answer(contentType, string(r.Body))
					flt.Handle(t.Context(), phase.OnResponse, x)
					x.Calls.Sent(x, r.Body, true)
					x.FinalV = filter.Final{Status: http.StatusOK, Committed: true}
					x.end(t)
				}
				if stored := fx.flush(t); len(stored) != 0 {
					t.Errorf("%d hits are stored again", len(stored))
				}
				if got, want := fx.route.results(), map[string]uint64{"miss": 1, "hit": 2}; !maps.Equal(got, want) {
					t.Errorf("the Route counts %v, want %v", got, want)
				}
				if got := fx.route.skipped(); len(got) != 0 {
					t.Errorf("the Route counts the skipped stores %v, want none", got)
				}
			})
		}
	}
}

// TestSimilarity: an answer serves the questions whose vectors are as near to that of its
// own as the AIModel asks, and no others.
func TestSimilarity(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	v := statestoretest.Embedding("france", dimensions)
	fx.embedder.means(france, v)
	fx.learn(t, flt, facade(), france, "Paris.")
	strict := func(r *modelcalltest.Request) { r.Models = models(t, model{cache: semantic(0.99)}) }
	for _, c := range []struct {
		question string
		cos      float64
		edit     func(*modelcalltest.Request)
		want     string
	}{
		{"Which city is the capital of France?", 0.95, nil, "hit"},
		{"France's capital?", threshold, nil, "hit"},
		{"What is the largest city of France?", threshold - 0.0001, nil, "miss"},
		{"What is the capital of Spain?", 0.2, nil, "miss"},
		{"What is not the capital of France?", -1, nil, "miss"},
		{"Which city is the capital of France?", 0.95, strict, "miss"},
	} {
		fx.embedder.means(c.question, statestoretest.Leaning(v, c.cos, c.question))
		r := facade().request(c.question, false)
		if c.edit != nil {
			c.edit(&r)
		}
		x := fx.begin(t, flt, r)
		if got := x.verdict(); got != c.want {
			t.Errorf("a question at %v: %s, want a %s", c.cos, got, c.want)
		}
		if x.result.Response != nil {
			x.end(t)
		}
	}
}

// change is what makes a request another one than that of an entry: a different Policy, a
// different request, or a different place on the Node.
type change struct {
	name    string
	config  func(*v1alpha1.AISemanticCacheConfig)
	request func(*modelcalltest.Request)
	place   func(*modelcalltest.Exchange)
}

// body changes the body of the request.
func body(from, to string) func(*modelcalltest.Request) {
	return func(r *modelcalltest.Request) {
		if !strings.Contains(r.Body, from) {
			panic("no " + from + " in " + r.Body)
		}
		r.Body = strings.Replace(r.Body, from, to, 1)
	}
}

// TestPartitions: an entry answers the requests of its own partition alone, however near
// their questions are. Each part of the partition is one that sets two requests apart,
// and nothing else does.
func TestPartitions(t *testing.T) {
	team := func(name string) func(*modelcalltest.Exchange) {
		return func(x *modelcalltest.Exchange) {
			x.VarsV.Consumer = celtest.Consumer(expr.Consumer{Name: "acme", Labels: map[string]string{"team": name}})
		}
	}
	const byTeam = `consumer.labels["team"]`
	keyed := func(key string) func(*v1alpha1.AISemanticCacheConfig) {
		return func(c *v1alpha1.AISemanticCacheConfig) { c.Key = key }
	}
	embedding := func(edit func(*v1alpha1.SemanticEmbedding)) func(*v1alpha1.AISemanticCacheConfig) {
		return func(c *v1alpha1.AISemanticCacheConfig) { edit(&c.Embedding) }
	}
	other := []change{
		{name: "another principal", place: func(x *modelcalltest.Exchange) { x.Ident = visitor("other") }},
		{name: "another Route", place: func(x *modelcalltest.Exchange) { x.RouteV = &expr.Route{Name: "chat-2"} }},
		{name: "the native surface of the same API", request: func(r *modelcalltest.Request) { r.Dialect = v1alpha1.AIDialectOpenAI }},
		{name: "another AIModel", request: func(r *modelcalltest.Request) {
			body(`"chat"`, `"chat-2"`)(r)
			r.Models = models(t, model{name: "chat-2", cache: semantic(threshold)})
		}},
		{name: "another embedding provider", config: embedding(func(e *v1alpha1.SemanticEmbedding) { e.Provider = "embedder-2" })},
		{name: "another embedding model", config: embedding(func(e *v1alpha1.SemanticEmbedding) { e.Model = "embed-large" })},
		{name: "another length of the vectors", config: embedding(func(e *v1alpha1.SemanticEmbedding) { e.Dimensions = 2 * dimensions })},
		{name: "another value of config.key", place: team("blue")},
		{name: "another config.key", config: keyed(`"red" + "!"`)},
		{name: "no config.key", config: keyed("")},
		{name: "a config.key that says nothing", config: keyed(`""`)},
		{name: "another cap on the output", request: func(r *modelcalltest.Request) { r.Output = ptr[int64](200) }},
		{name: "no cap on the output", request: func(r *modelcalltest.Request) { r.Output = nil }},
		{name: "other guardrails", request: func(r *modelcalltest.Request) { r.Options.Guards = [32]byte{1} }},
		{name: "a system prompt", request: body(`"messages":[`, `"messages":[{"role":"system","content":"Be brief."},`)},
		{name: "an earlier turn", request: body(`"messages":[`, `"messages":[{"role":"user","content":"Hi"},{"role":"assistant","content":"Hello"},`)},
		{name: "a sampling parameter", request: body(`{`, `{"temperature":0.5,`)},
		{name: "a tool", request: body(`{`, `{"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],`)},
		{name: "a response format", request: body(`{`, `{"response_format":{"type":"json_object"},`)},
	}
	same := []change{
		{name: "the same request"},
		{name: "a stream", request: func(r *modelcalltest.Request) { r.Body = facade().ask(france, true) }},
		{name: "white space and escapes", request: body(`"messages":[{"role":"user","content":"What`, "\n\"messages\" : [ {\"role\":\"user\",\"content\":\"\\u0057hat")},
		{name: "what a provider files its records under", request: body(`{`, `{"metadata":{"ticket":"7"},`)},
		{name: "chargeHits", config: func(c *v1alpha1.AISemanticCacheConfig) { c.ChargeHits = ptr(true) }},
		{name: "another timeout of the embedding", config: embedding(func(e *v1alpha1.SemanticEmbedding) { e.Timeout = ptr(v1alpha1.Duration(time.Second)) })},
		{name: "another Consumer of the same principal", place: func(x *modelcalltest.Exchange) {
			x.Ident = &filter.Identity{Method: "jwt", Principal: "acme"}
		}},
	}
	// ask sends the question as the change makes it, with its vector at the angle cos to
	// that of the entry.
	ask := func(t *testing.T, fx *fixture, c change) *trip {
		cfg := config()
		cfg.Key = byTeam
		if c.config != nil {
			c.config(cfg)
		}
		r := facade().request(france, false)
		r.Output = ptr[int64](100)
		if c.request != nil {
			c.request(&r)
		}
		edits := []func(*modelcalltest.Exchange){team("red")}
		if c.place != nil {
			edits = append(edits, c.place)
		}
		return fx.begin(t, fx.build(t, cfg), r, edits...)
	}
	learned := func(t *testing.T) *fixture {
		fx := newFixture(t, Options{})
		tr := ask(t, fx, change{})
		tr.answer(t, ending{doc: facade().doc("Paris.")})
		if stored := fx.flush(t); len(stored) != 1 {
			t.Fatalf("%d entries are stored: %s, %v", len(stored), tr.verdict(), fx.route.skipped())
		}
		return fx
	}
	for _, c := range other {
		t.Run("not "+c.name, func(t *testing.T) {
			if got := ask(t, learned(t), c).verdict(); got != "miss" {
				t.Errorf("the entry answers it: %s, want a miss", got)
			}
		})
	}
	for _, c := range same {
		t.Run(c.name, func(t *testing.T) {
			if got := ask(t, learned(t), c).verdict(); got != "hit" {
				t.Errorf("the entry does not answer it: %s, want a hit", got)
			}
		})
	}
}

// TestPartitionsByAPI: an answer is one in the API that the client speaks, so a client of
// another one never gets it, though both ask the same model the same.
func TestPartitionsByAPI(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	for _, a := range apis() {
		x := fx.begin(t, flt, a.request(france, false))
		want := "miss"
		if a.name == "gemini as an array" {
			// The API is that of gemini, whose streams have two forms.
			want = "hit"
		}
		if got := x.verdict(); got != want {
			t.Errorf("%s: %s, want a %s", a.name, got, want)
		}
		if want == "miss" {
			x.answer(t, ending{doc: a.doc("Paris.")})
			fx.flush(t)
		}
	}
}

// TestPartitionDigest: no two partitions have one name, where one part ends as the next
// begins or a part is missing.
func TestPartitionDigest(t *testing.T) {
	seen := map[statestore.Digest]int{}
	for i, p := range []partition{
		{},
		{route: "a", surface: "b"},
		{route: "ab"},
		{surface: "ab"},
		{capped: true},
		{output: 1, capped: true},
		{output: 256, capped: true},
		{keyed: true},
		{key: statestore.Digest{1}, keyed: true},
		{guards: [32]byte{1}},
		{rest: [32]byte{1}},
	} {
		d := p.digest()
		if j, twice := seen[d]; twice {
			t.Errorf("the partitions %d and %d have one name", i, j)
		}
		seen[d] = i
	}
}

// TestBypass: a request that the cache does not compare goes to the model as if there
// were no cache, whatever failureMode is, and its answer is not stored. Its reason is on
// the span and in the debug log.
func TestBypass(t *testing.T) {
	ask := func(question string) modelcalltest.Request { return facade().request(question, false) }
	changed := func(edit func(*modelcalltest.Request)) modelcalltest.Request {
		r := ask(france)
		edit(&r)
		return r
	}
	cached := func(cache *v1alpha1.SemanticCache) modelcalltest.Request {
		return changed(func(r *modelcalltest.Request) { r.Models = models(t, model{cache: cache}) })
	}
	content := func(parts string) modelcalltest.Request {
		return changed(body(`"`+france+`"`, `[`+parts+`]`))
	}
	// items is a question with other items before it.
	items := func(before string) modelcalltest.Request {
		r := responses().request(france, false)
		body(`"`+france+`"`, `[`+before+`,{"role":"user","content":"`+france+`"}]`)(&r)
		return r
	}
	const byName = "consumer.labels[\"team\"]"
	for _, c := range []struct {
		name    string
		options Options
		key     string
		request modelcalltest.Request
		edit    func(*modelcalltest.Exchange)
		prepare func(*fixture)
		// reason is that of the bypass, and paid says that a provider has been asked for a
		// vector.
		reason string
		paid   bool
	}{
		{name: "an AIModel without cache.semantic", request: cached(nil), reason: "model"},
		{name: "a Route without an auth-class Policy", request: ask(france), edit: func(x *modelcalltest.Exchange) { x.Ident = nil }, reason: "principal"},
		{name: "a client without a principal", request: ask(france), edit: func(x *modelcalltest.Exchange) { x.Ident = &filter.Identity{Method: "jwt"} }, reason: "principal"},
		{name: "a client that wants nothing stored", request: directed(france, "no-store"), reason: "no_store"},
		{name: "a config.key with a runtime error", key: byName, request: ask(france), edit: func(x *modelcalltest.Exchange) {
			x.VarsV.Consumer = celtest.Consumer(expr.Consumer{Name: "acme"})
		}, reason: "key"},
		{name: "a body that an earlier Policy has broken", request: ask(france), edit: func(x *modelcalltest.Exchange) {
			if err := x.Msg.SetBody(t.Context(), []byte(`{"model":`)); err != nil {
				t.Fatal(err)
			}
			// As the data plane has it for every body that a Policy replaces.
			x.Calls.LetGo(x, false)
		}, reason: "request"},
		{name: "an image", request: content(`{"type":"text","text":"What is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}`), reason: "uninspected"},
		{name: "a server tool", request: modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Path: "/v1/responses", Body: `{"model":"chat","input":"News?","tools":[{"type":"web_search"}]}`}, reason: "uninspected"},
		{name: "a tool result", request: changed(body(`]`, `,{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"21 degrees"}]`)), reason: "tool_result"},
		{name: "the façade, Responses, with the reasoning of a model", request: items(`{"type":"reasoning","id":"rs_1","summary":[]},{"role":"assistant","content":"Hi."}`), reason: "uninspected"},
		{name: "the façade, Responses, with a tool result", request: items(`{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"21 degrees"}`), reason: "tool_result"},
		{name: "a user who says nothing", request: ask(" "), reason: "no_text"},
		{name: "a question over the limit", request: ask(strings.Repeat("a", MaxText+1)), reason: "length"},
		{name: "a question that the embedding model finds too long", request: ask(france), prepare: func(fx *fixture) {
			fx.embedder.err = errcode.Wrap(CodeEmbedding, fmt.Errorf("the provider has refused it: %w", modelcall.ErrTooLong))
		}, reason: "length", paid: true},
		{name: "a parameter off the grid", request: changed(body(`{`, `{"temperature":0.123,`)), reason: "parameter"},
		{name: "a Node that makes as many embedding calls as it may", options: Options{MaxEmbeddings: 1}, request: ask(france), prepare: func(fx *fixture) {
			if !fx.factory.enter() {
				t.Fatal("no place for the first call")
			}
		}, reason: "embeddings"},
		{name: "a shard that answers as many lookups as it may", request: ask(france), prepare: func(fx *fixture) {
			fx.store.fault = func(c *statestore.Call, _ func()) {
				c.Semantic.Reset()
				c.Done, c.Err, c.Semantic.Capped = false, statestore.ErrNotAttempted, true
			}
		}, reason: "lookups", paid: true},
		{name: "a buffer budget without room", request: ask(france), edit: func(x *modelcalltest.Exchange) { x.Budget.Limit = x.Budget.Reserved + 1 }, reason: "buffer_budget"},
		{name: "a provider call that finds no room", request: ask(france), prepare: func(fx *fixture) { fx.embedder.err = filter.ErrBudget }, reason: "buffer_budget", paid: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, c.options)
			if c.prepare != nil {
				c.prepare(fx)
			}
			cfg := config()
			cfg.Key = c.key
			edits := []func(*modelcalltest.Exchange){}
			if c.edit != nil {
				edits = append(edits, c.edit)
			}
			tr := fx.begin(t, fx.build(t, cfg), c.request, edits...)
			if got, want := tr.verdict(), "bypass "+c.reason; got != want {
				t.Fatalf("the Policy says %s, want %s", got, want)
			}
			if n := tr.Budget.Reserved; n != tr.before {
				t.Errorf("%d bytes stay reserved for a request that the cache has nothing to do with", n-tr.before)
			}
			if tr.Call.Record().Cache != usage.CacheBypass || tr.Call.Hit() != nil {
				t.Errorf("the usage record is %+v, want a bypass", tr.Call.Record())
			}
			if paid := len(fx.embedder.calls) > 0; paid != c.paid {
				t.Errorf("a provider is asked for a vector: %v, want %v", paid, c.paid)
			}
			lines := fx.log.lines(t)
			if len(lines) != 1 || lines[0]["reason"] != c.reason || lines[0]["result"] != "bypass" || lines[0]["policy"] != "answers" {
				t.Errorf("the debug log has %v, want one line with the reason", lines)
			}
			tr.answer(t, ending{wire: facade().doc("Paris.")})
			if stored := fx.flush(t); len(stored) != 0 || len(fx.route.skipped()) != 0 {
				t.Errorf("%d answers are stored and %v skipped, want none of either", len(stored), fx.route.skipped())
			}
			if got, want := fx.route.results(), map[string]uint64{"bypass": 1}; !maps.Equal(got, want) {
				t.Errorf("the Route counts %v, want %v", got, want)
			}
		})
	}
}

// TestQuestionAtTheLimit: a question of the longest length is compared.
func TestQuestionAtTheLimit(t *testing.T) {
	fx := newFixture(t, Options{})
	tr := fx.begin(t, fx.build(t, config()), facade().request(strings.Repeat("a", MaxText), false))
	if got := tr.verdict(); got != "miss" {
		t.Errorf("%s, want a miss", got)
	}
}

// TestNoGeneration: a request that asks no model for an answer is nothing to the cache,
// and is counted as nothing.
func TestNoGeneration(t *testing.T) {
	embeddings := modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":"hi"}`}
	models := modelcalltest.Request{Method: http.MethodGet, Path: "/v1/models"}
	for _, r := range []modelcalltest.Request{embeddings, models} {
		t.Run(r.Path, func(t *testing.T) {
			fx := newFixture(t, Options{})
			flt := fx.build(t, config())
			tr := fx.begin(t, flt, r)
			if tr.result.Outcome != filter.Continue || tr.CacheResult != "" || len(tr.Annotations) != 0 || tr.Call.Record().Cache != "" {
				t.Errorf("the Policy says %s and the record has %q, want nothing", tr.verdict(), tr.Call.Record().Cache)
			}
			tr.Answer("application/json", `{}`)
			flt.Handle(t.Context(), phase.OnResponse, tr)
			tr.end(t)
			if got := fx.route.results(); len(got) != 0 {
				t.Errorf("the Route counts %v, want nothing", got)
			}
		})
	}
	t.Run("a composition", func(t *testing.T) {
		fx := newFixture(t, Options{})
		tr := &trip{Exchange: modelcalltest.New(t, facade().request(france, false)), fx: fx, flt: fx.build(t, config())}
		tr.ProtocolV = modelcalltest.Aggregate(map[string]modelcall.Share{"a": {}}, "a")
		tr.before = tr.Budget.Reserved
		if r := tr.flt.Handle(t.Context(), phase.OnRequestBody, tr); r.Outcome != filter.Continue || tr.CacheResult != "" {
			t.Errorf("the Policy says %s, want nothing", tr.verdict())
		}
		tr.end(t)
	})
}

// zeros is a vector without a direction.
func zeros() []float32 { return make([]float32, dimensions) }

// failure is a request that the Policy cannot decide about.
type failure struct {
	name    string
	prepare func(fx *fixture, leave context.CancelFunc)
	edit    func(*modelcalltest.Exchange)
	// reason is the one of the verdict and code that of who has failed, "" for the end of
	// the request, whose error.type is kind.
	reason, code, kind string
	// paid says that a provider is asked for a vector.
	paid bool
}

// failures returns every way in which the provider or the State Store does not answer.
func failures() []failure {
	lost := errcode.Wrap(CodeEmbedding, errors.New("the provider cannot be reached"))
	fail := func(err *statestore.Error) func(*fixture, context.CancelFunc) {
		return func(fx *fixture, _ context.CancelFunc) {
			fx.store.fault = func(c *statestore.Call, _ func()) {
				c.Semantic.Reset()
				c.Done, c.Err = false, err
			}
		}
	}
	return []failure{
		{name: "a provider that fails", prepare: func(fx *fixture, _ context.CancelFunc) { fx.embedder.err = lost }, reason: "failure", code: "RZ-AI-014", paid: true},
		{name: "a vector without a direction", prepare: func(fx *fixture, _ context.CancelFunc) { fx.embedder.means(france, zeros()) }, reason: "failure", code: "RZ-AI-014", paid: true},
		{name: "a State Store without vector search", prepare: func(fx *fixture, _ context.CancelFunc) { fx.store.Semantic = nil }, reason: "failure", code: "RZ-STS-005"},
		{name: "a State Store behind an open breaker", prepare: func(fx *fixture, _ context.CancelFunc) { fx.store.hopeless = statestore.ErrBreakerOpen }, reason: "failure", code: "RZ-STS-003"},
		{name: "a request without time left for the State Store", edit: func(x *modelcalltest.Exchange) { x.StateDeadline.Spend(time.Second) }, reason: "failure", code: "RZ-STS-004"},
		{name: "a lookup that takes too long", prepare: fail(statestore.ErrTimeout), reason: "failure", code: "RZ-STS-001", paid: true},
		{name: "a lookup that fails", prepare: fail(statestore.ErrFailed), reason: "failure", code: "RZ-STS-002", paid: true},
		{name: "a request that ends during the embedding", prepare: func(fx *fixture, leave context.CancelFunc) {
			fx.embedder.block = func(ctx context.Context) error {
				leave()
				return errcode.Wrap(CodeEmbedding, ctx.Err())
			}
		}, reason: "canceled", kind: "deadline", paid: true},
		{name: "a request that ends during the lookup", prepare: func(fx *fixture, leave context.CancelFunc) {
			fx.store.fault = func(c *statestore.Call, _ func()) {
				leave()
				c.Done, c.Err = false, statestore.ErrTimeout
			}
		}, reason: "canceled", kind: "deadline", paid: true},
	}
}

// begin asks flt the question about France with these lines of Cache-Control, and has the
// Policy fail as f says.
func (f *failure) begin(t *testing.T, fx *fixture, flt *Filter, lines ...string) *trip {
	t.Helper()
	ctx, leave := context.WithCancel(t.Context())
	t.Cleanup(leave)
	if f.prepare != nil {
		f.prepare(fx, leave)
	}
	return fx.within(ctx, t, flt, directed(france, lines...), func(x *modelcalltest.Exchange) {
		if f.edit != nil {
			f.edit(x)
		}
	})
}

// TestFailures: where the provider or the State Store does not answer, failureMode
// decides, with the code of who has failed. Nobody pays for a vector that the State Store
// cannot search for.
func TestFailures(t *testing.T) {
	for _, c := range failures() {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			tr := c.begin(t, fx, fx.build(t, config()))
			if got, want := tr.verdict(), fmt.Sprintf("bypass %s undecided %q", c.reason, c.code); got != want {
				t.Errorf("the Policy says %s, want %s", got, want)
			}
			if paid := len(fx.embedder.calls) > 0; paid != c.paid {
				t.Errorf("a provider is asked for a vector: %v, want %v", paid, c.paid)
			}
			var typed interface{ ErrorType() string }
			if errors.As(tr.result.Err, &typed) != (c.kind != "") || c.kind != "" && typed.ErrorType() != c.kind {
				t.Errorf("the error is %v, want one of the type %q", tr.result.Err, c.kind)
			}
			if tr.State == nil || tr.Budget.Reserved != tr.before {
				t.Errorf("%d bytes stay reserved", tr.Budget.Reserved-tr.before)
			}
			// Under failureMode open the request goes on without the Policy.
			tr.end(t)
			if stored := fx.flush(t); len(stored) != 0 || len(fx.route.skipped()) != 0 {
				t.Errorf("%d answers are stored and %v skipped, want none of either", len(stored), fx.route.skipped())
			}
			if got, want := fx.route.results(), map[string]uint64{"bypass": 1}; !maps.Equal(got, want) {
				t.Errorf("the Route counts %v, want %v", got, want)
			}
			// The place of the embedding call is free again.
			if n := fx.factory.embedding.Load(); n != 0 {
				t.Errorf("%d embedding calls are under way", n)
			}
		})
	}
}

// TestEmbedding: the question goes to the provider that the config names, with its model,
// the length of the vectors and the timeout, and the call is a usage record of its own,
// which no Token Budget is charged for.
func TestEmbedding(t *testing.T) {
	fx := newFixture(t, Options{})
	cfg := config()
	cfg.Embedding.Timeout = ptr(v1alpha1.Duration(700 * time.Millisecond))
	fx.embedder.block = func(context.Context) error { fx.clk.Advance(30 * time.Millisecond); return nil }
	tr := fx.begin(t, fx.build(t, cfg), facade().request(france, false))
	if len(fx.embedder.calls) != 1 {
		t.Fatalf("%d embedding calls, want 1", len(fx.embedder.calls))
	}
	e := fx.embedder.calls[0]
	if e.Provider != "embedder" || e.Model != "embed-small" || e.Dimensions != dimensions || e.Timeout != 700*time.Millisecond || !slices.Equal(e.Texts, []string{france}) {
		t.Errorf("the call is %+v, want that of the config with the question", e)
	}
	records := tr.Calls.Records()
	if len(records) != 2 || records[0].Cache != usage.CacheMiss || records[1].AIModel != "" || len(records[1].Attempts) != 1 ||
		records[1].Attempts[0].Provider != "embedder" || records[1].Attempts[0].Usage != (ai.Usage{Input: 7}) {
		t.Errorf("the usage records are %+v, want one of the call and one of the embedding", records)
	}
	if n := tr.Calls.Charge(); n != 0 {
		t.Errorf("a Token Budget is charged %d tokens for the embedding", n)
	}
	if settled, input := fx.route.settled.n.Load(), fx.route.input.n.Load(); settled != 1 || input != 7 {
		t.Errorf("the Route counts %d embedding calls of %d tokens, want 1 of 7", settled, input)
	}
	if want := []uint64{uint64(30 * time.Millisecond)}; !slices.Equal(fx.route.duration.values, want) {
		t.Errorf("the Route records the times %v, want %v", fx.route.duration.values, want)
	}
	if cfg = config(); fx.build(t, cfg).embedding.Timeout != 2*time.Second {
		t.Error("a config without a timeout does not wait 2s")
	}
}

// TestEmbeddingCap: a Node makes only so many embedding calls at once for all of its
// Semantic Caches. A question beyond them goes by, and the place of a call is free once
// that is over, however it ends.
func TestEmbeddingCap(t *testing.T) {
	fx := newFixture(t, Options{MaxEmbeddings: 2})
	one, two := fx.build(t, config()), fx.build(t, config())
	asked := func(flt *Filter) string {
		return fx.begin(t, flt, facade().request(france, false)).verdict()
	}
	inside := 0
	fx.embedder.block = func(context.Context) error {
		if inside++; inside < 3 {
			// Another question comes while the provider thinks about this one.
			want := map[int]string{1: "miss", 2: "bypass embeddings"}[inside]
			if got := asked(two); got != want {
				t.Errorf("the question beside %d calls: %s, want %s", inside, got, want)
			}
		}
		return nil
	}
	if got := asked(one); got != "miss" {
		t.Errorf("the first question: %s, want a miss", got)
	}
	fx.embedder.block = nil
	fx.embedder.err = errors.New("lost")
	for range 3 {
		asked(one)
	}
	fx.embedder.err = nil
	if got := asked(two); got != "miss" {
		t.Errorf("after three failed calls: %s, want a miss", got)
	}
}

// TestChargeHits: under config.chargeHits a Token Budget is charged what the completion
// used, or cost, when it was made, and an entry that does not say so is a miss.
func TestChargeHits(t *testing.T) {
	budgeted := func(currencies ...string) func(*modelcalltest.Exchange) {
		return func(x *modelcalltest.Exchange) {
			for _, c := range currencies {
				x.Calls.Reserved(c)
			}
		}
	}
	for _, c := range []struct {
		name       string
		charge     bool
		budgeted   bool
		currencies []string
		// priced is the currency of the pricing when the answer was made, "USD" for "",
		// and lost says that its usage was not reported.
		priced string
		lost   bool
		want   string
		// tokens and micros are what a budget in tokens and one in USD are charged.
		tokens, micros int64
	}{
		{name: "free", budgeted: true, currencies: []string{"USD"}, want: "hit"},
		{name: "free although the usage was lost", budgeted: true, currencies: []string{"USD"}, lost: true, want: "hit"},
		{name: "charged in tokens", charge: true, budgeted: true, want: "hit", tokens: 5, micros: 26},
		{name: "charged in a currency", charge: true, budgeted: true, currencies: []string{"USD"}, want: "hit", tokens: 5, micros: 26},
		{name: "a cost in another currency than the budget", charge: true, budgeted: true, currencies: []string{"USD"}, priced: "EUR", want: "miss cost"},
		{name: "budgets in two currencies", charge: true, budgeted: true, currencies: []string{"USD", "EUR"}, want: "miss cost"},
		{name: "another currency, with a budget in tokens alone", charge: true, budgeted: true, priced: "EUR", want: "hit", tokens: 5},
		{name: "a usage that was not reported", charge: true, budgeted: true, lost: true, want: "miss cost"},
		{name: "no Token Budget on the Route", charge: true, priced: "EUR", lost: true, want: "hit"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t, Options{})
			cfg := config()
			cfg.ChargeHits = &c.charge
			flt := fx.build(t, cfg)
			ask := func(currency string, edits ...func(*modelcalltest.Exchange)) *trip {
				r := facade().request(france, false)
				r.Models = models(t, model{currency: currency, cache: semantic(threshold)})
				r.Options.Budgeted = c.budgeted
				return fx.begin(t, flt, r, edits...)
			}
			e := ending{doc: facade().doc("Paris.")}
			if c.lost {
				e.end = modelcall.End{Settlement: usage.SettlementNoneReported, Usage: ai.Usage{Input: 3}}
			}
			ask(c.priced).answer(t, e)
			fx.flush(t)
			tr := ask("USD", budgeted(c.currencies...))
			if got := tr.verdict(); got != c.want {
				t.Fatalf("the Policy says %s, want %s", got, c.want)
			}
			if n, m := tr.Calls.Charge(), int64(tr.Calls.ChargeCost("USD").Micros()); n != c.tokens || m != c.micros {
				t.Errorf("the budgets are charged %d tokens and %d millionths, want %d and %d", n, m, c.tokens, c.micros)
			}
			if c.want == "hit" {
				tr.end(t)
				return
			}
			// The answer of the model takes the place of the one that does not serve.
			tr.answer(t, ending{doc: facade().doc("Paris, again.")})
			if stored := fx.flush(t); len(stored) != 1 || stored[0].Entry.Currency != "USD" {
				t.Errorf("stored %v, want the new answer with its cost", stored)
			}
		})
	}
}

// TestReplayThatDoesNotFit: an entry that the API of the client has no stream for is a
// miss, and the answer of the model takes its place. The limit on an event has gone down
// since it was stored. The same answer needs more room in the Responses API, whose last
// event has all of it beside what it repeats of the request.
func TestReplayThatDoesNotFit(t *testing.T) {
	for _, c := range []struct {
		api   api
		chunk int64
		want  string
	}{
		{facade(), 256, "miss replay"},
		{facade(), 7500, "hit"},
		{responses(), 7500, "miss replay"},
		{responses(), 32 << 10, "hit"},
	} {
		t.Run(fmt.Sprintf("%s, %d bytes", c.api.name, c.chunk), func(t *testing.T) {
			fx := newFixture(t, Options{})
			flt := fx.build(t, config())
			fx.learn(t, flt, c.api, france, strings.Repeat("Paris. ", 1000))
			limits := modelcalltest.Limits()
			limits.Chunk = c.chunk
			r := c.api.request(france, true)
			r.Options.Limits = limits
			tr := fx.begin(t, flt, r)
			if got := tr.verdict(); got != c.want {
				t.Errorf("the Policy says %s, want %s", got, c.want)
			}
			// Whoever asks for no stream gets it all the same.
			whole := c.api.request(france, false)
			whole.Options.Limits = limits
			x := fx.begin(t, flt, whole)
			x.hit(t)
			x.end(t)
		})
	}
}

// TestExpiry: an entry serves for as long as the ttl of the AIModel says, from the end of
// the answer on.
func TestExpiry(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	tr := fx.begin(t, flt, facade().request(france, false))
	tr.answer(t, ending{doc: facade().doc("Paris.")})
	// The queue is slow.
	fx.clk.Advance(time.Minute)
	if stored := fx.flush(t); len(stored) != 1 || stored[0].TTL != ttl {
		t.Fatalf("stored %v, want one entry with the ttl of the AIModel", stored)
	}
	fx.clk.Advance(ttl - time.Minute)
	x := fx.begin(t, flt, facade().request(france, false))
	x.hit(t)
	x.end(t)
	fx.clk.Advance(time.Millisecond)
	if got := fx.begin(t, flt, facade().request(france, false)).verdict(); got != "miss" {
		t.Errorf("after the ttl: %s, want a miss", got)
	}
}

// TestCacheStatus: a client learns from the Cache-Status of a hit that its answer comes
// from the cache, and for how many whole seconds the cache has it still. An answer that a
// model has written says nothing of the cache.
func TestCacheStatus(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	fx.learn(t, flt, facade(), france, "Paris.")
	for _, c := range []struct {
		after time.Duration
		want  string
	}{
		{0, "ruralz;hit;ttl=3600"},
		{time.Millisecond, "ruralz;hit;ttl=3599"},
		{ttl - time.Second - time.Millisecond, "ruralz;hit;ttl=1"},
		{time.Millisecond, "ruralz;hit;ttl=0"},
	} {
		fx.clk.Advance(c.after)
		for _, stream := range []bool{false, true} {
			x := fx.begin(t, flt, facade().request(france, stream))
			if got := x.hit(t).Header["Cache-Status"]; !slices.Equal(got, []string{c.want}) {
				t.Errorf("%v after the answer, stream %v: Cache-Status %q, want %q", fx.clk.Now().Sub(start()), stream, got, c.want)
			}
			x.end(t)
		}
	}
	x := fx.begin(t, flt, facade().request("What does it cost?", false))
	x.answer(t, ending{doc: facade().doc("Nothing.")})
	if got := x.Msg.Header()["Cache-Status"]; got != nil {
		t.Errorf("the answer of a model has the Cache-Status %q, want none", got)
	}
}

// TestMemory: whatever room limits.maxBufferedBytes leaves, a request with a cache is
// answered as one without: by the cache where there is room for that, and by the model
// where there is none. Nothing stays reserved.
func TestMemory(t *testing.T) {
	for _, stream := range []bool{false, true} {
		fx := newFixture(t, Options{})
		flt := fx.build(t, config())
		answer := strings.Repeat("Paris. ", 3000)
		fx.learn(t, flt, facade(), france, answer)
		seen := map[string]int64{}
		for room := int64(0); seen["hit"] == 0; room += 1 << 10 {
			if room > 4<<20 {
				t.Fatalf("stream %v: no hit with 4 MiB of room, saw %v", stream, seen)
			}
			calls := len(fx.embedder.calls)
			x := fx.begin(t, flt, facade().request(france, stream), func(x *modelcalltest.Exchange) { x.Budget.Limit = x.Budget.Reserved + room + 1 })
			got := x.verdict()
			switch got {
			case "hit":
				if r := x.hit(t); x.Budget.Reserved-x.before < int64(cap(r.Body)) {
					t.Errorf("%d bytes are reserved for an answer that takes %d", x.Budget.Reserved-x.before, cap(r.Body))
				}
			case "bypass buffer_budget":
				if len(fx.embedder.calls) > calls {
					got = "paid"
				}
			default:
				t.Fatalf("stream %v with %d bytes of room: %s", stream, room, got)
			}
			if seen[got] == 0 {
				seen[got] = room + 1
			}
			x.end(t)
		}
		// Each step that takes memory is one that can fail.
		if seen["bypass buffer_budget"] == 0 || seen["paid"] == 0 {
			t.Errorf("stream %v: the first of each kind came with these bytes of room: %v", stream, seen)
		}
	}
}

// TestSaysNothingOfTheRequest: neither the span nor the log of the Policy has a part of
// what was asked or answered, or of who asked.
func TestSaysNothingOfTheRequest(t *testing.T) {
	const secret = "sesame"
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	who := func(x *modelcalltest.Exchange) { x.Ident = visitor(secret + "-principal") }
	ask := func(stream bool) *trip {
		return fx.begin(t, flt, facade().request("Is it "+secret+"?", stream), who)
	}
	tr := ask(false)
	tr.answer(t, ending{doc: facade().doc("Yes, " + secret + "."), cut: 20})
	ask(true).answer(t, ending{doc: facade().doc("Yes, " + secret + ".")})
	fx.flush(t)
	hit := ask(false)
	hit.hit(t)
	fx.embedder.err = errcode.Wrap(CodeEmbedding, errors.New("the provider answers 500"))
	lost := ask(false)
	for _, x := range []*trip{tr, hit, lost} {
		if len(x.Annotations) == 0 {
			t.Error("the span has nothing to say")
		}
		for key, v := range x.Annotations {
			if v.Kind() != slog.KindString || strings.Contains(v.String(), secret) {
				t.Errorf("the span has %s = %v", key, v)
			}
		}
	}
	lines := fx.log.lines(t)
	if len(lines) != 5 {
		t.Errorf("the debug log has %d lines, want one for each request and one for the answer that broke off: %v", len(lines), lines)
	}
	if text := fmt.Sprint(lines); strings.Contains(text, secret) {
		t.Errorf("the debug log has a part of the request: %s", text)
	}
}

// TestAnnotations: the span says what the cache has made of the request, and why it is
// no hit where there is a reason.
func TestAnnotations(t *testing.T) {
	fx := newFixture(t, Options{})
	flt := fx.build(t, config())
	x := fx.begin(t, flt, facade().request(france, false))
	want := map[string]slog.Value{catalog.AttrSemanticCacheResult: slog.StringValue("miss")}
	if !maps.EqualFunc(x.Annotations, want, slog.Value.Equal) {
		t.Errorf("the span of a miss has %v, want %v", x.Annotations, want)
	}
	x = fx.begin(t, flt, facade().request(" ", false))
	want = map[string]slog.Value{catalog.AttrSemanticCacheResult: slog.StringValue("bypass"), catalog.AttrSemanticCacheReason: slog.StringValue("no_text")}
	if !maps.EqualFunc(x.Annotations, want, slog.Value.Equal) {
		t.Errorf("the span of a bypass has %v, want %v", x.Annotations, want)
	}
}

// TestManyAtOnce: one Filter serves any number of requests at once, and what it knows of
// one never gets into another.
func TestManyAtOnce(t *testing.T) {
	fx := newFixture(t, Options{MaxEmbeddings: 64})
	flt := fx.build(t, config())
	for i := range 4 {
		fx.learn(t, flt, facade(), fmt.Sprintf("Question %d?", i), fmt.Sprintf("Answer %d.", i))
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for n := range 20 {
				q := (i + n) % 5
				x := fx.begin(t, flt, facade().request(fmt.Sprintf("Question %d?", q), n%2 == 0))
				if q == 4 {
					x.answer(t, ending{doc: facade().doc("Answer 4.")})
					continue
				}
				if doc := said(t, x.Format(), x.hit(t).Header.Get("Content-Type"), x.result.Response.Body); !strings.Contains(doc, fmt.Sprintf(`"Answer %d."`, q)) {
					t.Errorf("question %d: %s", q, doc)
				}
				x.end(t)
			}
		})
	}
	wg.Wait()
}
