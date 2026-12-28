// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package semanticcache

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for the memory that the cache takes for a request, from the question to the entry
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").

// load is a request that costs the cache much memory for its length, and the answer of a
// model to it.
type load struct {
	name string
	// body is the request in the API a, which wants a stream or not.
	a      api
	body   string
	stream bool
	// doc is the document that the model answers with, which the client gets as that or
	// as a stream, wire what it gets instead, and leg what the provider has sent, on a
	// Route that changes it for the client. once says that the client gets it in one
	// piece, and gone that it leaves before the end.
	doc, wire, leg string
	once, gone     bool
	// skipped is why the answer is no entry, "" for one that is.
	skipped string
}

// request returns the request of l.
func (l *load) request(t *testing.T, acc modelcall.Accounts) modelcalltest.Request {
	r := l.a.request("", l.stream)
	r.Body = l.body
	r.Models = models(t, model{dialect: l.a.dialect, cache: semantic(threshold, ttl)})
	r.Options.Accounts, r.Options.Rewritten = acc, l.leg != ""
	return r
}

// The dimensions of the vectors in these tests, which are those of a common model.
const wide = 1536

// witness is what the Filter of a test has around it, all of which compares the heap in
// use with what is reserved where the Filter calls it, and keeps nothing: a provider that
// embeds, and a post-commit queue.
type witness struct {
	look func()
	// embeds, when set, runs before a vector is there, and takes gets each write.
	embeds func(ctx context.Context) error
	takes  func(w *statestore.Write)
}

var _ modelcall.Accounts = (*witness)(nil)

// Moderate implements modelcall.Accounts.
func (*witness) Moderate(context.Context, filter.Exchange, modelcall.Moderation) (bool, *usage.Attempt, error) {
	return false, nil, errors.New("the Semantic Cache moderates nothing")
}

// Embed implements modelcall.Accounts.
func (w *witness) Embed(ctx context.Context, _ filter.Exchange, e modelcall.Embedding) ([][]float32, *usage.Attempt, error) {
	w.look()
	a := &usage.Attempt{Provider: e.Provider, Model: e.Model, Settlement: usage.SettlementReported}
	if w.embeds != nil {
		if err := w.embeds(ctx); err != nil {
			return nil, a, err
		}
	}
	v := make([]float32, e.Dimensions)
	v[len(e.Texts[0])%len(v)] = 1
	w.look()
	return [][]float32{v}, a, nil
}

// Enqueue implements statestore.Enqueuer.
func (w *witness) Enqueue(_ statestore.WriteClass, write *statestore.Write) bool {
	w.look()
	if w.takes != nil {
		w.takes(write)
	}
	return true
}

// loads returns requests with a long question, one of many parts and one with much
// beside it, and answers that are long, of many parts, over the limit and broken, in
// every API and as what a client gets them.
func loads(t *testing.T) []load {
	t.Helper()
	each := func(n int, of func(i int) string) string {
		all := make([]string, n)
		for i := range all {
			all[i] = of(i)
		}
		return strings.Join(all, ",")
	}
	short, long := "Paris.", strings.Repeat("Paris. ", 4400)
	f := facade()
	chat := func(messages, more string) string {
		return `{"model":"chat","messages":[` + messages + `]` + more + `}`
	}
	calls := `{"id":"c1","object":"chat.completion","created":1,"model":"chat","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[` +
		each(150, func(i int) string {
			return `{"id":"t` + strconv.Itoa(i) + `","type":"function","function":{"name":"f","arguments":"{}"}}`
		}) + `]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`
	delta := `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"chat","choices":[{"index":0,"delta":{"content":"ab"},"finish_reason":null}]}`
	last := strings.Replace(strings.Replace(delta, `"content":"ab"`, "", 1), "null", `"stop"`, 1)
	event := func(data string) string { return "data: " + data + "\n\n" }
	many := strings.Repeat(event(delta), 8000)

	out := []load{
		{name: "a long question", a: f, body: f.ask(strings.Repeat("a", MaxText), false), doc: f.doc(short)},
		{name: "a question of escapes", a: f, body: f.ask(strings.Repeat(`\u00e9`, MaxText/2), false), doc: f.doc(short)},
		{name: "a question of many texts", a: f, body: chat(`{"role":"user","content":[`+each(8000, func(int) string { return `{"type":"text","text":"ab"}` })+`]}`, ""), doc: f.doc(short)},
		{name: "a question with many tools", a: f, body: chat(`{"role":"user","content":"a"}`, `,"tools":[`+each(4000, func(i int) string {
			return `{"type":"function","function":{"name":"f` + strconv.Itoa(i) + `"}}`
		})+`]`), doc: f.doc(short)},
		{name: "an answer in one piece", a: f, body: f.ask("a", false), doc: f.doc(long), once: true},
		{name: "an answer of many calls", a: f, body: f.ask("a", false), doc: calls},
		{name: "a stream of many calls", a: f, body: f.ask("a", true), stream: true, doc: calls},
		{name: "a stream of many events", a: f, body: f.ask("a", true), stream: true, wire: many + event(last) + event("[DONE]")},
		{name: "a stream that breaks off", a: f, body: f.ask("a", true), stream: true, wire: many, skipped: "error"},
		{name: "a stream with a fault at the end", a: f, body: f.ask("a", true), stream: true, wire: many + event(last+"]"), skipped: "error"},
		{name: "a stream whose client leaves", a: f, body: f.ask("a", true), stream: true, wire: many + event(last) + event("[DONE]"), gone: true, skipped: "truncated"},
		{name: "a stream that is too long", a: f, body: f.ask("a", true), stream: true, wire: many + many + many + event(last) + event("[DONE]"), skipped: "size_limit"},
		{name: "an answer that is too long", a: f, body: f.ask("a", false), doc: f.doc(long + long), skipped: "size_limit"},
		{name: "an answer with a fault in the last byte", a: f, body: f.ask("a", false), wire: strings.TrimSuffix(calls, "}") + "]", skipped: "error"},
		{name: "an answer that a Policy changes", a: f, body: f.ask("a", false), wire: f.doc("no"), leg: f.doc(long)},
		{name: "a stream that a Policy changes", a: f, body: f.ask("a", true), stream: true, wire: event(last), leg: many + event(last) + event("[DONE]")},
	}
	for _, a := range apis() {
		for _, stream := range []bool{false, true} {
			name := a.name + map[bool]string{false: ", a long document", true: ", a long stream"}[stream]
			out = append(out, load{name: name, a: a, body: a.ask("a", stream), stream: stream, doc: a.doc(long)})
		}
	}
	return out
}

// passage is one request on its way past the Policy, with all that it needs made before.
type passage struct {
	*modelcalltest.Exchange
	flt *Filter
	w   *witness
	// answer is that of the model as the client gets it, in pieces, and gone says that
	// the client leaves behind the last of them.
	answer [][]byte
	msg    filter.Message
	tee    *filtertest.Tee
	gone   bool
	// cost is what the request takes that the Node has read. It is there from the start,
	// so the budget of the test does not count it.
	cost int64
}

// passes returns the passage of l past flt.
func (l *load) passes(t *testing.T, fx *fixture, flt *Filter, w *witness) *passage {
	t.Helper()
	p := &passage{Exchange: modelcalltest.New(t, l.request(t, w)), flt: flt, w: w, gone: l.gone}
	rb := statestore.NewRequestBudget(time.Second, 0)
	p.Ident, p.RouteV, p.RouteMetricsV, p.StateDeadline = visitor("acme"), &expr.Route{Name: "chat"}, fx.route.RouteMetrics, &rb
	f, wire := p.Format(), l.wire
	if wire == "" {
		stream, err := f.Replay([]byte(l.doc), dialect.ReplayOptions{MaxEvent: 1 << 20, MaxCost: 64 << 20}, nil)
		if err != nil {
			t.Fatal(err)
		}
		wire = string(stream)
	}
	contentType := f.Framing("").String()
	p.msg = &filtertest.Message{Hdr: http.Header{"Content-Type": {contentType}}, Code: http.StatusOK}
	size := 1000
	if l.once {
		size = len(wire)
	}
	p.answer = slices.Collect(slices.Chunk([]byte(wire), size))
	if l.leg != "" {
		p.LegStatusV, p.LegHeaderV = http.StatusOK, http.Header{"Content-Type": {contentType}}
		p.tee = &filtertest.Tee{Body: []byte(l.leg), Complete: true}
	}
	p.cost, p.Budget.Reserved = p.Budget.Reserved, 0
	return p
}

// asks takes the request past the Policy, and returns what that says.
func (p *passage) asks(ctx context.Context) filter.Result {
	return p.flt.Handle(ctx, phase.OnRequestBody, p)
}

// answers takes the answer of the model past it.
func (p *passage) answers(ctx context.Context) {
	a := p.Call.Begin(p.Call.Candidates()[0], start())
	a.End(start(), modelcall.End{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 3, Output: 2}, Stop: dialect.StopEnd})
	p.Msg = p.msg
	if p.tee != nil {
		p.TeeV = p.tee
	}
	p.flt.Handle(ctx, phase.OnResponse, p)
	p.FinalV = filter.Final{Status: http.StatusOK, Committed: true}
	for i, piece := range p.answer {
		p.Calls.Sent(p, piece, false)
		if i%64 == 0 {
			p.w.look()
		}
	}
	if !p.gone {
		p.Calls.Sent(p, nil, true)
	}
	p.w.look()
}

// rest returns how many bytes stay reserved once nobody needs the request any more.
func (p *passage) rest() int64 {
	p.Calls.LetGo(p, false)
	return p.Budget.Reserved + p.cost
}

// caching returns a Filter for the tests of memory, whose queue and provider are w.
func (fx *fixture) caching(t *testing.T, w *witness) *Filter {
	t.Helper()
	cfg := config()
	cfg.Embedding.Dimensions = wide
	env := fx.env(cfg)
	env.Enqueuer = w
	fx.store.fault = func(_ *statestore.Call, run func()) {
		w.look()
		run()
		w.look()
	}
	f, err := fx.factory.Build(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	return f.(*Filter)
}

// learned has the State Store know the answers to the requests of ls.
func (fx *fixture) learned(t *testing.T, l *load) {
	t.Helper()
	w := &witness{look: func() {}}
	cfg := config()
	cfg.Embedding.Dimensions = wide
	flt := fx.build(t, cfg)
	p := l.passes(t, fx, flt, w)
	if r := p.asks(t.Context()); r.Outcome != filter.Continue {
		t.Fatalf("the cache answers what nobody has asked: %+v", r)
	}
	p.answers(t.Context())
	flt.Finish(t.Context(), p)
	if stored := fx.flush(t); len(stored) != 1 || stored[0].Outcome != statestore.SemanticStored {
		t.Fatalf("%v is stored, %v skipped", stored, fx.route.skipped())
	}
}

// quiet returns the Options of a Factory whose debug log takes no memory.
func quiet() Options { return Options{Logger: slog.New(slog.DiscardHandler)} }

// TestReservesFirst: whatever the cache takes for a request is reserved before it is
// there: the question, its vector, the lookup, the stream of an entry, the document of an
// answer and what the queue gets of it. Everything goes back at the end.
func TestReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("small allocations take more under the race detector")
	}
	// The records of an attempt and of a request, which do not grow with either.
	const ofARequest = 4 << 10
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, l := range loads(t) {
		for _, hit := range []bool{false, true} {
			if hit && l.skipped != "" {
				continue
			}
			t.Run(l.name+map[bool]string{false: ", new", true: ", known"}[hit], func(t *testing.T) {
				fx, w := newFixture(t, quiet()), &witness{look: func() {}}
				if hit {
					fx.learned(t, &l)
				}
				flt := fx.caching(t, w)
				// The first time leaves what is made once.
				run := func(ready func(p *passage)) (p *passage) {
					p = l.passes(t, fx, flt, w)
					ready(p)
					r := p.asks(t.Context())
					w.look()
					switch {
					case hit != (r.Outcome == filter.Respond), !hit && r.Outcome != filter.Continue:
						t.Fatalf("the cache says %+v, want a hit %t", r, hit)
					case !hit:
						p.answers(t.Context())
					}
					r = filter.Result{}
					flt.Finish(t.Context(), p)
					w.look()
					return p
				}
				run(func(*passage) {})
				before := fx.route.skipped()
				var heap *allocs.Heap
				p := run(func(p *passage) {
					heap = allocs.Watch()
					p.Budget.Heap, w.look = heap, func() { heap.Measure(p.Budget.Reserved) }
				})
				t.Logf("%8d over, %9d reserved at most", heap.Over, p.Budget.Peak)
				if heap.Over > ofARequest {
					t.Errorf("the heap was %d bytes above what was reserved, which was %d bytes at most", heap.Over, p.Budget.Peak)
				}
				if n := p.rest(); n != 0 {
					t.Errorf("%d bytes stay reserved", n)
				}
				want := maps.Clone(before)
				if l.skipped != "" {
					want[l.skipped]++
				}
				if got := fx.route.skipped(); !maps.Equal(got, want) {
					t.Errorf("the skipped stores are %v, want %v", got, want)
				}
			})
		}
	}
}

// TestWithoutMemory: a request goes on to the model wherever the budget has no room for
// what the cache needs, and an answer is no entry then, for that reason alone. Nothing
// stays reserved, neither then nor where the request is canceled.
func TestWithoutMemory(t *testing.T) {
	for _, l := range loads(t) {
		for _, hit := range []bool{false, true} {
			if hit && l.skipped != "" {
				continue
			}
			t.Run(l.name+map[bool]string{false: ", new", true: ", known"}[hit], func(t *testing.T) {
				fx, w := newFixture(t, quiet()), &witness{look: func() {}}
				if hit {
					fx.learned(t, &l)
				}
				flt := fx.caching(t, w)
				bypassed, skipped := 0, 0
				for after, done := 1, false; !done && !t.Failed(); after += 1 + after/8 {
					p := l.passes(t, fx, flt, w)
					p.Budget.Calls, p.Budget.After = 0, after
					before := fx.route.skipped()
					r := p.asks(t.Context())
					done = p.Budget.Calls <= after
					said := p.CacheResult
					switch {
					case said == "hit" && hit && r.Outcome == filter.Respond:
					case said == "miss" && !hit && r.Outcome == filter.Continue:
						p.answers(t.Context())
					case said == "bypass" && !done && r.Outcome == filter.Continue:
						bypassed++
					default:
						t.Errorf("with %d reservations the cache says %q, %+v", after, said, r)
					}
					flt.Finish(t.Context(), p)
					done = p.Budget.Calls <= after
					if n := p.rest(); n != 0 {
						t.Errorf("with %d reservations %d bytes stay reserved behind a %s", after, n, said)
					}
					want := maps.Clone(before)
					got := fx.route.skipped()
					if !done && said == "miss" && got["buffer_budget"] > before["buffer_budget"] {
						want["buffer_budget"]++
						skipped++
					} else if said == "miss" && l.skipped != "" {
						want[l.skipped]++
					}
					if !maps.Equal(got, want) {
						t.Errorf("with %d reservations the skipped stores are %v, want %v", after, got, want)
					}
				}
				if bypassed == 0 || !hit && skipped == 0 {
					t.Errorf("%d requests and %d stores have found no room, want some of each", bypassed, skipped)
				}
			})
		}
	}
}

// TestCanceledGivesBack: nothing stays reserved of a request that ends while a provider
// embeds its question, or while the State Store looks for an entry.
func TestCanceledGivesBack(t *testing.T) {
	for _, l := range loads(t)[:4] {
		for _, embeds := range []bool{true, false} {
			fx, w := newFixture(t, quiet()), &witness{look: func() {}}
			flt := fx.caching(t, w)
			p := l.passes(t, fx, flt, w)
			ctx, cancel := context.WithCancel(t.Context())
			if embeds {
				w.embeds = func(ctx context.Context) error {
					cancel()
					return ctx.Err()
				}
			} else {
				fx.store.fault = func(c *statestore.Call, _ func()) {
					cancel()
					c.Semantic.Reset()
					c.Done, c.Err = false, statestore.ErrTimeout
				}
			}
			if r := p.asks(ctx); r.Outcome != filter.CannotDecide || !errors.Is(r.Err, context.Canceled) {
				t.Errorf("%s: the cache says %+v, want the end of the request", l.name, r)
			}
			flt.Finish(ctx, p)
			if n := p.rest(); n != 0 {
				t.Errorf("%s: %d bytes stay reserved", l.name, n)
			}
		}
	}
}

// TestLookupIsReserved: while the State Store looks for an entry, a request has reserved
// all that this may take, and from then on what the lookup has left: the vector for a
// miss, and the answer for a hit.
func TestLookupIsReserved(t *testing.T) {
	fx, w := newFixture(t, quiet()), &witness{look: func() {}}
	l := load{a: facade(), body: facade().ask("a", false), doc: facade().doc(strings.Repeat("Paris. ", 4000))}
	for _, known := range []bool{false, true} {
		if known {
			fx.learned(t, &l)
		}
		p := l.passes(t, fx, fx.caching(t, w), w)
		during := int64(0)
		fx.store.fault = func(_ *statestore.Call, run func()) {
			during = p.Budget.Reserved
			run()
		}
		r := p.asks(t.Context())
		index := statestore.SemanticIndex{Dimensions: wide}
		if want := vectorSize(wide) + index.LookupSize(); during != want {
			t.Errorf("known %t: %d bytes are reserved during the lookup, want %d", known, during, want)
		}
		want := vectorSize(wide)
		if known {
			if r.Response == nil {
				t.Fatalf("the cache says %+v, want a hit", r)
			}
			want = jsonval.AllocSize(int64(cap(r.Response.Body)), false)
		}
		if got := p.Budget.Reserved; got != want {
			t.Errorf("known %t: %d bytes are reserved behind the lookup, want %d", known, got, want)
		}
		p.flt.Finish(t.Context(), p)
	}
}

// TestEntryIsReserved: an entry is reserved, beside the answer that it is made of, until the
// queue has it, which counts it by itself from then on.
func TestEntryIsReserved(t *testing.T) {
	fx, w := newFixture(t, quiet()), &witness{look: func() {}}
	for _, l := range loads(t) {
		if l.skipped != "" {
			continue
		}
		p := l.passes(t, fx, fx.caching(t, w), w)
		stored := false
		w.takes = func(write *statestore.Write) {
			stored = true
			answer := jsonval.AllocSize(int64(cap(write.Semantic.Entry.Completion)), false)
			if got, want := p.Budget.Reserved, vectorSize(wide)+2*answer; got < want {
				t.Errorf("%s: %d bytes are reserved as the queue gets the entry, want %d", l.name, got, want)
			}
		}
		p.asks(t.Context())
		p.answers(t.Context())
		if p.flt.Finish(t.Context(), p); !stored {
			t.Errorf("%s: nothing is stored: %v", l.name, fx.route.skipped())
		}
	}
}
