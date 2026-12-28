// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tokenbudget

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// start is where the fake clock starts: at 10:20 UTC, so a window of 1h closes
// after 40 minutes, and the month after 14 days, 13 hours and 40 minutes.
func start() time.Time { return time.Date(2026, 10, 17, 10, 20, 0, 0, time.UTC) }

// stateTimeout is the stateStoreTimeout of the Policies.
const stateTimeout = 50 * time.Millisecond

// The request of asks: E, C and R in tokens, and R in millionths of a USD at the
// dearer of its two candidates.
const (
	askInput  = 1000
	askOutput = 500
	askTokens = askInput + askOutput
	askMicros = askInput*3 + askOutput*15
)

// fixture is the Node around a Filter: a fake clock, a State Store in memory
// whose round trips can fail, and a post-commit queue that writes when the test
// says so.
type fixture struct {
	clk   *clocktest.Fake
	store *store
	queue *queue
	cel   expr.Compiler
}

// shifted is the fake clock some way ahead, as the State Store reads it.
type shifted struct {
	*clocktest.Fake
	ahead atomic.Int64
}

// Now implements clock.Clock.
func (s *shifted) Now() time.Time { return s.Fake.Now().Add(time.Duration(s.ahead.Load())) }

func newFixture(tb testing.TB) *fixture {
	tb.Helper()
	clk := &shifted{Fake: clocktest.New(start())}
	// The sweeper never runs: it would take what usedAt reads a closed window
	// with for expired.
	never := 100 * 365 * 24 * time.Hour
	mem, err := memory.New(tb.Context(), statestore.Config{Driver: statestore.DriverMemory},
		statestore.Deps{Clock: clk, Logger: slog.New(slog.DiscardHandler)}, memory.Options{Shards: 4, MaxEntries: 4096, SweepInterval: never})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = mem.Close(context.Background()) })
	return &fixture{clk: clk.Fake, store: &store{Store: mem, clk: clk}, queue: &queue{}, cel: celtest.Compiler(tb)}
}

// store is a State Store whose round trips run through fault, when that is set.
type store struct {
	statestore.Store
	clk *shifted

	mu    sync.Mutex
	trips int
	fault func(calls []*statestore.Call, run func())
}

func (s *store) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	s.mu.Lock()
	s.trips++
	fault := s.fault
	s.mu.Unlock()
	if fault == nil {
		return s.Store.Consume(ctx, rb, calls)
	}
	fault(calls, func() { s.Store.Consume(ctx, rb, calls) })
	return len(calls)
}

// roundTrips returns how many round trips the store has seen.
func (s *store) roundTrips() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trips
}

// refuse makes every round trip fail with err before a script runs.
func (s *store) refuse(err *statestore.Error) {
	s.fault = func(calls []*statestore.Call, _ func()) {
		for _, c := range calls {
			c.Budget.Reset()
			c.Done, c.Err = false, err
		}
	}
}

// loseReply makes every round trip end without its reply. ran says whether the
// script has run, which the Node cannot tell.
func (s *store) loseReply(ran bool) {
	s.fault = func(calls []*statestore.Call, run func()) {
		if ran {
			run()
		}
		for _, c := range calls {
			c.Budget.Reset()
			c.Budget.Offered = s.clk.Now()
			c.Done, c.Err = false, statestore.ErrTimeout
		}
	}
}

// queue is a post-commit queue. It keeps what it gets until the test writes it,
// and drops everything when full.
type queue struct {
	mu     sync.Mutex
	writes []*statestore.Write
	full   bool
}

func (q *queue) Enqueue(class statestore.WriteClass, w *statestore.Write) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.full || class != statestore.ClassSettle {
		return false
	}
	q.writes = append(q.writes, w)
	return true
}

// waiting returns how many writes the queue holds.
func (q *queue) waiting() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.writes)
}

// flush writes what the queue holds and returns how many of the settlements
// found their reservation.
func (fx *fixture) flush(tb testing.TB) (applied int) {
	tb.Helper()
	writes := fx.queue.writes
	fx.queue.writes = nil
	fx.store.Write(tb.Context(), writes)
	for _, w := range writes {
		if w.Err != nil || w.Kind != statestore.OpSettle || w.Timeout != stateTimeout {
			tb.Fatalf("write = %+v, want a settlement with the Policy's timeout that the State Store takes", w)
		}
		if w.Applied {
			applied++
		}
	}
	return applied
}

// used returns what the counter c of the key value holds in the window of now,
// and usedAt what it holds in the window of at.
func (fx *fixture) used(tb testing.TB, c statestore.BudgetCounter, key string) int64 {
	tb.Helper()
	return fx.usedAt(tb, c, key, fx.clk.Now())
}

func (fx *fixture) usedAt(tb testing.TB, c statestore.BudgetCounter, key string, at time.Time) int64 {
	tb.Helper()
	fx.store.clk.ahead.Store(int64(at.Sub(fx.clk.Now())))
	defer fx.store.clk.ahead.Store(0)
	call := statestore.Call{Kind: statestore.OpBudget, Timeout: stateTimeout, Batch: -1, Budget: statestore.Budget{
		ID: statestore.ReservationID{1}, Digest: statestore.DigestOf(key),
		Limits: []statestore.BudgetLimit{{BudgetCounter: c, Limit: statestore.MaxBudgetCount}},
	}}
	rb := statestore.NewRequestBudget(time.Second, 0)
	fx.store.Store.Consume(tb.Context(), &rb, []*statestore.Call{&call})
	if call.Err != nil || !call.Budget.Reserved {
		tb.Fatalf("read counter %+v: %v", c, call.Err)
	}
	fx.store.Write(tb.Context(), []*statestore.Write{{Kind: statestore.OpSettle, Timeout: stateTimeout, Settle: call.Budget.Release()}})
	return call.Budget.Limits[0].Used
}

// counter counts the decisions of a Policy that have one result.
type counter struct {
	mu sync.Mutex
	n  uint64
}

func (c *counter) Add(_ emit.Stripe, n uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n += n
}

// decided returns the decisions that the Filter has counted, by their label in
// docs/architecture/10-observability.md "AI metrics".
func decided(f *Filter) map[string]uint64 {
	out := map[string]uint64{}
	for i, label := range catalog.AIBudgetResults() {
		if n := f.decisions[i].(*counter).n; n > 0 {
			out[label] = n
		}
	}
	return out
}

// env returns what a Policy with the config is built from, at Route scope.
func (fx *fixture) env(name string, mode v1alpha1.FailureMode, cfg any) filter.BuildEnv {
	return filter.BuildEnv{
		Policy: &v1alpha1.Policy{
			Metadata: v1alpha1.ObjectMeta{Name: name},
			Spec:     v1alpha1.PolicySpec{Type: Type, FailureMode: &mode},
		},
		Config: cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phase.OnRequestBody, phase.OnChunk, phase.OnLog),
		CEL: fx.cel.NewBuilder(nil, expr.InputCaps{}), StateStore: fx.store, Enqueuer: fx.queue, StateStoreTimeout: stateTimeout,
		Site: func(p expr.PlaceID) expr.Site {
			return expr.Site{Place: p, Scope: phase.ScopeRoute, PolicyType: Type, AI: true}
		},
	}
}

// build returns the Filter of the config under the failureMode, with counters
// for its decisions.
func (fx *fixture) build(tb testing.TB, name string, mode v1alpha1.FailureMode, cfg *v1alpha1.AITokenBudgetConfig) *Filter {
	tb.Helper()
	env := fx.env(name, mode, cfg)
	env.Metrics = &emit.PolicyMetrics{}
	for i := range env.Metrics.AI.Budget {
		env.Metrics.AI.Budget[i] = &counter{}
	}
	built, err := Factory{}.Build(tb.Context(), env)
	if err != nil {
		tb.Fatalf("Build: %v", err)
	}
	return built.(*Filter)
}

// Failure modes, short.
const (
	closed = v1alpha1.FailureModeClosed
	open   = v1alpha1.FailureModeOpen
)

// ptr returns a pointer to v.
func ptr[T any](v T) *T { return &v }

// tokens and amount are limits per window.
func tokens(n int64, window time.Duration) v1alpha1.TokenBudgetLimit {
	return v1alpha1.TokenBudgetLimit{Tokens: &n, Window: ptr(v1alpha1.Duration(window))}
}

func amount(d v1alpha1.Decimal, window time.Duration) v1alpha1.TokenBudgetLimit {
	return v1alpha1.TokenBudgetLimit{Amount: &d, Currency: "USD", Window: ptr(v1alpha1.Duration(window))}
}

// monthly is the limit per calendar month.
func monthly(l v1alpha1.TokenBudgetLimit) v1alpha1.TokenBudgetLimit {
	l.Window, l.Calendar = nil, v1alpha1.QuotaCalendarMonth
	return l
}

// limits is a config of limits, whose key is that of every request.
func limits(l ...v1alpha1.TokenBudgetLimit) *v1alpha1.AITokenBudgetConfig {
	return &v1alpha1.AITokenBudgetConfig{Limits: l}
}

// named is a Consumer quota that allows what the limit does.
func named(name string, l v1alpha1.TokenBudgetLimit) v1alpha1.Quota {
	q := v1alpha1.Quota{Name: name, Unit: v1alpha1.QuotaUnitTokens, Limit: l.Tokens, Window: l.Window, Calendar: l.Calendar}
	if l.Amount != nil {
		q.Unit, q.Amount, q.Currency = v1alpha1.QuotaUnitCurrency, l.Amount, l.Currency
	}
	return q
}

// consumer returns the Consumer acme with the quotas, of the team red.
func consumer(quotas ...v1alpha1.Quota) *expr.Consumer {
	c := expr.Consumer{Name: "acme", Tags: []string{}, Labels: map[string]string{"team": "red"}, Quotas: []string{}, QuotaByName: map[string]v1alpha1.Quota{}}
	for _, q := range quotas {
		c.Quotas = append(c.Quotas, q.Name)
		c.QuotaByName[q.Name] = q
	}
	return celtest.Consumer(c)
}

// chat returns an AIModel with the candidates primary, at 2.50 and 10.00 USD for a
// million tokens in and out, and backup, at 3.00 and 15.00.
func chat(tb testing.TB) *modelcall.Model {
	tb.Helper()
	return modelcalltest.Model(tb, "chat", v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{
		{Name: "primary", Provider: "p1", Model: "m1"}, {Name: "backup", Provider: "p2", Model: "m2"},
	}}, []*modelcall.Provider{
		modelcalltest.Provider(tb, "p1", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "m1", "USD", "2.50", "10.00")),
		modelcalltest.Provider(tb, "p2", modelcalltest.Priced(v1alpha1.AIDialectAnthropic, "m2", "USD", "3.00", "15.00")),
	})
}

// asks returns a request of the Consumer, nil for none, that may use askInput and
// askOutput tokens of the model chat.
func asks(tb testing.TB, c *expr.Consumer) *modelcalltest.Exchange {
	tb.Helper()
	x := modelcalltest.New(tb, modelcalltest.Request{
		Body:   `{"model":"chat","messages":[{"role":"user","content":"hi"}]}`,
		Models: []*modelcall.Model{chat(tb)}, Input: askInput, Output: ptr[int64](askOutput),
	})
	x.VarsV.Consumer = c
	return x
}

// of returns the Exchange that the Policy with the name sees of the request of x,
// with its own PolicyState.
func of(x *modelcalltest.Exchange, policy string) *filtertest.Exchange {
	if x.Charged == nil {
		x.Charged = &filtertest.Charges{}
	}
	return &filtertest.Exchange{ProtocolV: x.Calls, VarsV: x.VarsV, Charged: x.Charged, PolicyName: policy}
}

// admit runs onRequestBody of the Filter as a batch of the executor does, and
// returns the answer with the call that went out, nil without one.
func (fx *fixture) admit(tb testing.TB, f *Filter, x filter.Exchange) (filter.Result, *statestore.Call) {
	tb.Helper()
	call := &statestore.Call{Batch: -1}
	r, done := f.Prepare(tb.Context(), x, call)
	if done {
		return r, nil
	}
	rb := statestore.NewRequestBudget(time.Second, 0)
	fx.store.Consume(tb.Context(), &rb, []*statestore.Call{call})
	return f.Complete(tb.Context(), x, call), call
}

// end runs onLog and Finish of the Filter.
func end(tb testing.TB, f *Filter, x filter.Exchange) {
	tb.Helper()
	if r := f.Handle(tb.Context(), phase.OnLog, x); r.Outcome != filter.Continue {
		tb.Fatalf("onLog = %+v, want Continue", r)
	}
	f.Finish(tb.Context(), x)
}

// admitted fails the test unless the answer lets the request go on.
func admitted(tb testing.TB, r filter.Result) {
	tb.Helper()
	if r.Outcome != filter.Continue {
		tb.Fatalf("answer = %s, want the request admitted", answer(r))
	}
}

// answer writes a Result as a test expects it: "admitted", the status, code and
// Retry-After of a response, or the code with which a Policy cannot decide.
func answer(r filter.Result) string {
	switch {
	case r.Outcome == filter.Continue:
		return "admitted"
	case r.Outcome == filter.CannotDecide:
		return "undecided " + r.Code
	case r.Response == nil:
		return "an outcome without a response"
	}
	s := map[int]string{403: "403 ", 429: "429 "}[r.Response.Status] + r.Response.Code
	if h := r.Response.Header.Get("Retry-After"); h != "" {
		s += " after " + h
	}
	return s
}
