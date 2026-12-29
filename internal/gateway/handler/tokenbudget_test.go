// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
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
	"github.com/ravindu-rev/ruralz/internal/filter/ai/tokenbudget"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// budgetTimeout is the stateStoreTimeout of the Policies of a budgetNode.
const budgetTimeout = 50 * time.Millisecond

// The model calls of a budgetNode: E and C of each, and their sum.
const (
	budgetInput  = 1000
	budgetOutput = 500
	budgetR      = budgetInput + budgetOutput
)

// budgetNode is a Node whose Route makes model calls that a test scripts, behind
// ai.token-budget Policies built by their Factory, for the requests of one Consumer.
type budgetNode struct {
	*kit
	store    *budgetStore
	consumer *expr.Consumer
	upstream *modelcall.Upstream
}

func newBudgetNode(t *testing.T) *budgetNode {
	t.Helper()
	k := newKit(t)
	mem, err := memory.New(t.Context(), statestore.Config{}, statestore.Deps{Clock: k.clk}, memory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close(context.Background()) })
	daily := v1alpha1.Quota{Name: "daily", Unit: v1alpha1.QuotaUnitTokens, Limit: new(int64(100_000)), Window: new(v1alpha1.Duration(24 * time.Hour))}
	chat := modelcalltest.Model(t, "chat", v1alpha1.AIModelSpec{
		Limits:     &v1alpha1.AIModelLimits{MaxOutputTokens: new(int64(budgetOutput))},
		Candidates: []v1alpha1.AIModelCandidate{{Name: "primary", Provider: "p1", Model: "m1"}, {Name: "backup", Provider: "p2", Model: "m2"}},
	}, []*modelcall.Provider{
		modelcalltest.Provider(t, "p1", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "m1", "USD", "2.50", "10.00")),
		modelcalltest.Provider(t, "p2", modelcalltest.Priced(v1alpha1.AIDialectAnthropic, "m2", "USD", "3.00", "15.00")),
	})
	return &budgetNode{
		kit: k, store: &budgetStore{Driver: mem},
		consumer: celtest.Consumer(expr.Consumer{Name: "acme", Quotas: []string{"daily"}, QuotaByName: map[string]v1alpha1.Quota{"daily": daily}}),
		upstream: &modelcall.Upstream{Name: "llm", Surface: v1alpha1.AISurfaceOpenAI, Dialect: v1alpha1.AIDialectOpenAI, Models: []*modelcall.Model{chat}},
	}
}

// budgetStore is the State Store of a budgetNode: the memory driver, whose round trips
// it counts, with a post-commit queue that delivers when the test says so.
type budgetStore struct {
	statestore.Driver

	mu    sync.Mutex
	trips int
	// lost says that no reply comes back.
	lost   bool
	writes []*statestore.Write
}

func (s *budgetStore) Store() statestore.Store       { return s }
func (s *budgetStore) Enqueuer() statestore.Enqueuer { return s }
func (*budgetStore) Release()                        {}

func (s *budgetStore) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	n := s.Driver.Consume(ctx, rb, calls)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trips++
	if s.lost {
		for _, c := range calls[:n] {
			offered := c.Budget.Offered
			c.Budget.Reset()
			c.Done, c.Err, c.Budget.Offered = false, statestore.ErrTimeout, offered
		}
	}
	return n
}

func (s *budgetStore) Enqueue(_ statestore.WriteClass, w *statestore.Write) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = append(s.writes, w)
	return true
}

// queued returns how many settlements wait, and roundTrips how many round trips the
// requests have made.
func (s *budgetStore) queued() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.writes)
}

func (s *budgetStore) roundTrips() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trips
}

// settle delivers the settlements that wait, each of which has to find its
// reservation, and returns how many they were.
func (b *budgetNode) settle() int {
	b.t.Helper()
	b.store.mu.Lock()
	writes := b.store.writes
	b.store.writes = nil
	b.store.mu.Unlock()
	b.store.Write(b.t.Context(), writes)
	for _, w := range writes {
		if w.Kind != statestore.OpSettle || w.Err != nil || !w.Applied {
			b.t.Errorf("a write of kind %v: applied %t, %v, want a settlement that applies", w.Kind, w.Applied, w.Err)
		}
	}
	return len(writes)
}

// used returns what the counter of key holds in the window that is open now.
func (b *budgetNode) used(c statestore.BudgetCounter, key string) int64 {
	b.t.Helper()
	return usedOf(b.t, b.store.Driver, c, key)
}

// usedOf is used for the counters that a driver holds.
func usedOf(t *testing.T, d statestore.Driver, c statestore.BudgetCounter, key string) int64 {
	t.Helper()
	call := &statestore.Call{Kind: statestore.OpBudget, Timeout: budgetTimeout, Budget: statestore.Budget{
		ID: statestore.ReservationID{1}, Digest: statestore.DigestOf(key), Limits: []statestore.BudgetLimit{{BudgetCounter: c}},
	}}
	d.Consume(t.Context(), nil, []*statestore.Call{call})
	if call.Err != nil || !call.Budget.Reserved {
		t.Fatalf("read counter %+v: %v", c, call.Err)
	}
	d.Write(t.Context(), []*statestore.Write{{Kind: statestore.OpSettle, Timeout: budgetTimeout, Settle: call.Budget.Release()}})
	return call.Budget.Limits[0].Used
}

// policy returns the ai.token-budget Policy with the name and the config, which fails
// closed, and policyIn one with the failureMode mode.
func (b *budgetNode) policy(name string, cfg v1alpha1.AITokenBudgetConfig) *snapshot.Policy {
	b.t.Helper()
	return b.policyIn(v1alpha1.FailureModeClosed, name, cfg)
}

func (b *budgetNode) policyIn(mode v1alpha1.FailureMode, name string, cfg v1alpha1.AITokenBudgetConfig) *snapshot.Policy {
	b.t.Helper()
	phases := []phase.Phase{phase.OnRequestBody, phase.OnChunk, phase.OnLog}
	f, err := tokenbudget.Factory{}.Build(b.t.Context(), filter.BuildEnv{
		Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: name}, Spec: v1alpha1.PolicySpec{Type: tokenbudget.Type, FailureMode: &mode}},
		Config: &cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phases...),
		CEL:        celtest.Compiler(b.t).NewBuilder(nil, celtest.Caps(nil, b.consumer)),
		StateStore: b.store, Enqueuer: b.store, StateStoreTimeout: budgetTimeout,
	})
	if err != nil {
		b.t.Fatalf("build the ai.token-budget Policy %s: %v", name, err)
	}
	p := handlertest.Policy(name, phase.ClassAdmission, tokenbudget.Type, f, phases...)
	p.FailureMode, p.StateStoreTimeout = mode, budgetTimeout
	return p
}

// hourlyTokens is a config of so many tokens an hour for each value of key, and
// hourly their counter in the Policy with the name.
func hourlyTokens(n int64, key string) v1alpha1.AITokenBudgetConfig {
	return v1alpha1.AITokenBudgetConfig{Key: key, Limits: []v1alpha1.TokenBudgetLimit{{Tokens: &n, Window: new(v1alpha1.Duration(time.Hour))}}}
}

func hourly(policy string) statestore.BudgetCounter {
	return statestore.BudgetCounter{Policy: policy, Unit: "tokens", Window: time.Hour}
}

// dailyQuota is the config that names the Consumer quota daily, and daily its counter.
func dailyQuota() v1alpha1.AITokenBudgetConfig {
	return v1alpha1.AITokenBudgetConfig{ConsumerQuota: "daily"}
}

func daily() statestore.BudgetCounter {
	return statestore.BudgetCounter{Quota: "daily", Window: 24 * time.Hour}
}

// serve publishes the Route: the Consumer is known in onRequestHeaders, decode makes
// the model calls of a request, and forward serves them.
func (b *budgetNode) serve(decode snapshot.Decoder, forward snapshot.Forwarder, policies ...*snapshot.Policy) {
	b.t.Helper()
	keys := handlertest.Policy("keys", phase.ClassAuth, v1alpha1.PolicyTypeAuthAPIKey, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		if err := x.SetIdentity(&filter.Identity{Method: filter.MethodAPIKey, Policy: "keys", Consumer: b.consumer}); err != nil {
			b.t.Errorf("SetIdentity: %v", err)
		}
		return filter.Next()
	}), phase.OnRequestHeaders)
	s := handlertest.Snapshot(b.t, handlertest.Spec{Metrics: b.plan, StateStore: b.store, Routes: []handlertest.Route{{
		Name: "chat", Protocol: v1alpha1.UpstreamProtocolAI, Body: snapshot.BodyNeeds{RequestGate: true},
		Decoder: decode, Forward: forward, Policies: append([]*snapshot.Policy{keys}, policies...),
	}}})
	s.Listeners[0].Metrics, s.Routes[0].Metrics = b.plan.Listener(s.Listeners[0].Name), b.plan.Route("chat")
	s.Routes[0].StateStoreMax = budgetTimeout
	if _, err := b.holder.Publish(s); err != nil {
		b.t.Fatalf("Publish: %v", err)
	}
}

// decode is the Decoder of a Route with an ai Upstream: one call of the model chat.
func (b *budgetNode) decode() snapshot.Decoder {
	return handlertest.DecoderFunc(func(ctx context.Context, x filter.Exchange) (any, *filter.Response) {
		body, err := x.Message().Body(ctx)
		if err != nil {
			b.t.Errorf("Body: %v", err)
		}
		calls := modelcall.New(modelcall.Options{Limits: modelcalltest.Limits(), Budgeted: true})
		b.ask(calls.Add("", b.upstream), body)
		return calls, nil
	})
}

// ask records the request body as that of the call.
func (b *budgetNode) ask(call *modelcall.Call, body []byte) {
	in := dialect.Input{Method: http.MethodPost, Path: "/v1/chat/completions", Header: http.Header{"Content-Type": {"application/json"}}, Body: body}
	request, err := b.upstream.Decode(in, dialect.Options{MaxCost: 1 << 20})
	if err != nil {
		b.t.Errorf("decode the request: %v", err)
		return
	}
	call.Decode(modelcall.Decoded{In: in, Request: request, Model: b.upstream.Model(request.Model), Input: budgetInput, Estimated: true, Output: new(int64(budgetOutput))})
}

// budgetBody is a request for the model chat.
const budgetBody = `{"model":"chat","messages":[{"role":"user","content":"hi"}]}`

// post sends the request body with the header fields kv, by name and value.
func (b *budgetNode) post(kv ...string) result {
	b.t.Helper()
	return b.do(budgetRequest(b.t.Context(), budgetBody, kv...))
}

func budgetRequest(ctx context.Context, body string, kv ...string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(kv); i += 2 {
		r.Header.Set(kv[i], kv[i+1])
	}
	return r
}

// reportedUsage is the end of an attempt whose provider has reported all it used.
func reportedUsage(input, output int64) modelcall.End {
	return modelcall.End{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: input, Output: output}}
}

// provider answers with a whole completion: one attempt at the first candidate, which
// runs seen and ends as e says.
func (b *budgetNode) provider(e modelcall.End, seen func()) snapshot.Forwarder {
	return handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		call := modelcall.Of(o.X).One()
		attempt := call.Begin(call.Candidates()[0], b.clk.Now())
		seen()
		attempt.End(b.clk.Now(), e)
		return textResp(http.StatusOK, "completed"), nil
	})
}

// wantAnswer checks the status of a response and, for a request that the Node refuses,
// the code in its body, whatever shape the client's API gives its errors.
func wantAnswer(t *testing.T, res result, status int, code string) {
	t.Helper()
	if res.Code != status || !strings.Contains(res.Body.String(), code) {
		t.Fatalf("response = %d %q, want %d %s", res.Code, res.Body.String(), status, code)
	}
}

// wantNoRateLimit checks that no RateLimit field of the response names a Token
// Budget (docs/architecture/09-traffic-management-and-resilience.md "RateLimit
// response headers").
func wantNoRateLimit(t *testing.T, res result) {
	t.Helper()
	for _, name := range []string{"RateLimit-Policy", "RateLimit"} {
		if got := res.Header().Values(name); len(got) != 0 {
			t.Errorf("the %d carries %s: %q, want none", res.Code, name, got)
		}
	}
}

// TestTokenBudgetServes follows requests through a Node: R is charged before the
// provider sees the request, and the settlement comes once the response has ended, at
// what the attempt used. A request that the budget does not cover gets 429 RZ-AI-006
// with the seconds to the end of the window, and no provider sees it, until the window
// has closed.
func TestTokenBudgetServes(t *testing.T) {
	b := newBudgetNode(t)
	b.clk.Advance(20 * time.Minute)
	served := 0
	b.serve(b.decode(), b.provider(reportedUsage(1100, 300), func() {
		served++
		if got := b.used(hourly("budget"), ""); got != budgetR {
			t.Errorf("the counter holds %d while the provider answers, want R, %d", got, budgetR)
		}
		if n := b.store.queued(); n != 0 {
			t.Errorf("%d settlements are queued before the response has ended", n)
		}
	}), b.policy("budget", hourlyTokens(2000, "")))

	res := b.post()
	if res.Code != http.StatusOK || res.Body.String() != "completed" {
		t.Fatalf("response = %d %q, want the provider's 200", res.Code, res.Body.String())
	}
	wantNoRateLimit(t, res)
	if n := b.settle(); n != 1 {
		t.Errorf("%d settlements, want 1", n)
	}
	if got := b.used(hourly("budget"), ""); got != 1400 {
		t.Errorf("the request is charged %d tokens, want the 1400 it used", got)
	}

	res = b.post()
	wantAnswer(t, res, http.StatusTooManyRequests, tokenbudget.CodeExhausted)
	wantNoRateLimit(t, res)
	if got := res.Header().Get("Retry-After"); got != "2400" {
		t.Errorf("Retry-After = %q, want the 2400 s to the end of the hour", got)
	}
	if n := b.settle(); n != 0 || served != 1 {
		t.Errorf("the denied request left %d settlements, and the provider served %d requests, want 0 and 1", n, served)
	}

	b.clk.Advance(40 * time.Minute)
	if res := b.post(); res.Code != http.StatusOK || served != 2 {
		t.Errorf("response = %d after the window, %d requests served, want 200 and 2", res.Code, served)
	}
	if b.budget.Used() != 0 || b.units.InUse() != 0 {
		t.Errorf("%d bytes and %d units held after the requests", b.budget.Used(), b.units.InUse())
	}
}

// TestTokenBudgetsOfARoute checks what the budgets of one request come to: the round
// trips that reserve them, the answer, and what each counter holds in the end.
func TestTokenBudgetsOfARoute(t *testing.T) {
	const used = 1100 + 300
	type (
		budgets []*snapshot.Policy
		// tally is what the counter of the value key holds.
		tally struct {
			counter statestore.BudgetCounter
			key     string
			holds   int64
		}
	)
	for _, tt := range []struct {
		name     string
		policies func(b *budgetNode) budgets
		// lost loses every reply of the State Store.
		lost bool
		// status and code are the answer, trips the round trips it took, and
		// settled how many reservations are settled or released.
		status  int
		code    string
		trips   int
		settled int
		// tallies are what the counters hold then.
		tallies []tally
	}{
		{
			name: "two budgets of one Consumer reserve in one round trip",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", dailyQuota()), b.policy("second", hourlyTokens(100_000, "consumer.name"))}
			},
			status: http.StatusOK, trips: 1, settled: 2,
			tallies: []tally{{daily(), "acme", used}, {hourly("second"), "acme", used}},
		},
		{
			name: "two budgets that share no hash tag reserve in two",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", dailyQuota()), b.policy("second", hourlyTokens(100_000, ""))}
			},
			status: http.StatusOK, trips: 2, settled: 2,
			tallies: []tally{{daily(), "acme", used}, {hourly("second"), "", used}},
		},
		{
			name: "a second budget denies after the first has reserved",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", dailyQuota()), b.policy("second", hourlyTokens(budgetR-1, ""))}
			},
			status: http.StatusTooManyRequests, code: tokenbudget.CodeExhausted, trips: 2, settled: 1,
			tallies: []tally{{daily(), "acme", 0}, {hourly("second"), "", 0}},
		},
		{
			name: "a second budget of the script denies, so the first reserves nothing",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", dailyQuota()), b.policy("second", hourlyTokens(budgetR-1, "consumer.name"))}
			},
			status: http.StatusTooManyRequests, code: tokenbudget.CodeExhausted, trips: 1, settled: 0,
			tallies: []tally{{daily(), "acme", 0}, {hourly("second"), "acme", 0}},
		},
		{
			name: "a Policy after the budgets refuses",
			policies: func(b *budgetNode) budgets {
				guard := filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
					return filter.Deny(http.StatusBadRequest, codeGuardrail, nil)
				})
				return budgets{b.policy("first", dailyQuota()), handlertest.Policy("guard", phase.ClassValidation, v1alpha1.PolicyTypeAIGuardrail, guard, phase.OnRequestBody)}
			},
			status: http.StatusBadRequest, code: codeGuardrail, trips: 1, settled: 1,
			tallies: []tally{{daily(), "acme", 0}},
		},
		{
			name: "two Policies that name one quota charge it once",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", dailyQuota()), b.policy("second", dailyQuota())}
			},
			status: http.StatusOK, trips: 1, settled: 1,
			tallies: []tally{{daily(), "acme", used}},
		},
		{
			name: "the second of them charges it where the when of the first leaves the request out",
			policies: func(b *budgetNode) budgets {
				first := b.policy("first", dailyQuota())
				first.When = celtest.Program(b.t, expr.Site{Place: expr.PlacePolicyWhen, Scope: phase.ScopeRoute, PolicyType: tokenbudget.Type, FirstPhase: phase.OnRequestBody}, `!("x-spare" in request.headers)`)
				return budgets{first, b.policy("second", dailyQuota())}
			},
			status: http.StatusOK, trips: 1, settled: 1,
			tallies: []tally{{daily(), "acme", used}},
		},
		{
			name: "a Consumer without the quota",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", v1alpha1.AITokenBudgetConfig{ConsumerQuota: "monthly"})}
			},
			status: http.StatusForbidden, code: tokenbudget.CodeNoQuota,
		},
		{
			name: "a key that cannot be evaluated refuses the request before a budget reserves anything",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", dailyQuota()), b.policy("second", hourlyTokens(100_000, `request.headers["x-team"]`))}
			},
			status: http.StatusServiceUnavailable, code: tokenbudget.CodeUndecided,
			tallies: []tally{{daily(), "acme", 0}},
		},
		{
			name: "a reply that is lost gives back what every budget of the script has reserved",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policy("first", dailyQuota()), b.policy("second", hourlyTokens(100_000, "consumer.name"))}
			},
			lost: true, status: http.StatusServiceUnavailable, code: statestore.ErrTimeout.Code(), trips: 1, settled: 2,
			tallies: []tally{{daily(), "acme", 0}, {hourly("second"), "acme", 0}},
		},
		{
			name: "a reply that is lost under failureMode open admits the request unmetered",
			policies: func(b *budgetNode) budgets {
				return budgets{b.policyIn(v1alpha1.FailureModeOpen, "first", dailyQuota())}
			},
			lost: true, status: http.StatusOK, trips: 1, settled: 1,
			tallies: []tally{{daily(), "acme", 0}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := newBudgetNode(t)
			b.store.lost = tt.lost
			served := 0
			b.serve(b.decode(), b.provider(reportedUsage(1100, 300), func() { served++ }), tt.policies(b)...)
			wantAnswer(t, b.post("X-Spare", "yes"), tt.status, tt.code)
			if admitted := tt.status == http.StatusOK; admitted != (served == 1) {
				t.Errorf("the provider served %d requests, admitted: %t", served, admitted)
			}
			if got := b.store.roundTrips(); got != tt.trips {
				t.Errorf("%d round trips, want %d", got, tt.trips)
			}
			if got := b.settle(); got != tt.settled {
				t.Errorf("%d settlements, want %d", got, tt.settled)
			}
			for _, c := range tt.tallies {
				if got := b.used(c.counter, c.key); got != c.holds {
					t.Errorf("counter %+v of %q holds %d, want %d", c.counter, c.key, got, c.holds)
				}
			}
		})
	}
}

// TestTokenBudgetOfAModelList: a request for the model list passes the Token Budgets of its
// Route without a round trip and leaves nothing to settle, while the State Store is down and
// where they refuse a completion. The Policy behind them runs as on any request.
func TestTokenBudgetOfAModelList(t *testing.T) {
	b := newBudgetNode(t)
	b.store.lost = true
	guarded := 0
	guard := filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		guarded++
		return filter.Next()
	})
	b.serve(handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) {
		calls := modelcall.New(modelcall.Options{Limits: modelcalltest.Limits(), Budgeted: true})
		call, in := calls.Add("", b.upstream), dialect.Input{Method: http.MethodGet, Path: "/v1/models"}
		request, err := b.upstream.Decode(in, dialect.Options{MaxCost: 1 << 20})
		if err != nil {
			t.Errorf("decode the request: %v", err)
			return calls, nil
		}
		call.Decode(modelcall.Decoded{In: in, Request: request})
		return calls, nil
	}), handlertest.ForwardFunc(func(context.Context, *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		return textResp(http.StatusOK, "the list"), nil
	}), b.policy("daily", dailyQuota()), b.policy("monthly", v1alpha1.AITokenBudgetConfig{ConsumerQuota: "monthly"}),
		b.policy("keyed", hourlyTokens(100_000, `request.headers["x-team"]`)),
		handlertest.Policy("guard", phase.ClassValidation, v1alpha1.PolicyTypeAIGuardrail, guard, phase.OnRequestBody))

	if res := b.do(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)); res.Code != http.StatusOK || res.Body.String() != "the list" {
		t.Errorf("response = %d %q, want the list", res.Code, res.Body.String())
	}
	if trips, settled := b.store.roundTrips(), b.settle(); trips != 0 || settled != 0 || guarded != 1 {
		t.Errorf("%d round trips, %d settlements, and the last Policy ran %d times, want 0, 0 and 1", trips, settled, guarded)
	}
}

// TestTokenBudgetOfAnAggregate: a composition reserves once for the calls of all its
// steps, before any of them has a request, and is settled once at what they used
// together, one of them with a fallback and one that lost its usage.
func TestTokenBudgetOfAnAggregate(t *testing.T) {
	b := newBudgetNode(t)
	steps := []string{"summary", "sentiment"}
	decode := handlertest.DecoderFunc(func(context.Context, filter.Exchange) (any, *filter.Response) {
		calls := modelcall.New(modelcall.Options{Limits: modelcalltest.Limits(), Budgeted: true, Composition: true})
		for _, name := range steps {
			calls.Add(name, b.upstream).Reserve(b.upstream.Share(budgetInput))
		}
		return calls, nil
	})
	ends := map[string][]modelcall.End{
		"summary":   {{Settlement: usage.SettlementFailed}, reportedUsage(900, 100)},
		"sentiment": {{Settlement: usage.SettlementInterrupted, Usage: ai.Usage{Input: 900, Output: 20}}},
	}
	b.serve(decode, handlertest.ForwardFunc(func(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		if got := b.used(hourly("budget"), ""); got != 2*budgetR { //nolint:contextcheck // the test reads the counter, not the request.
			t.Errorf("the counter holds %d while the steps run, want R of both, %d", got, 2*budgetR)
		}
		var running sync.WaitGroup
		for _, name := range steps {
			call := modelcall.Of(o.X).Step(name)
			running.Go(func() {
				b.ask(call, []byte(budgetBody))
				for i, e := range ends[name] {
					call.Begin(call.Candidates()[i], b.clk.Now()).End(b.clk.Now(), e)
				}
			})
		}
		running.Wait()
		return textResp(http.StatusOK, "merged"), nil
	}), b.policy("budget", hourlyTokens(100_000, "")))

	if res := b.post(); res.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", res.Code, res.Body.String())
	}
	if trips, settled := b.store.roundTrips(), b.settle(); trips != 1 || settled != 1 {
		t.Errorf("%d round trips and %d settlements, want one of each", trips, settled)
	}
	if got := b.used(hourly("budget"), ""); got != 1000+budgetR {
		t.Errorf("the request is charged %d tokens, want the 1000 of one step and R of the other, %d", got, 1000+budgetR)
	}
}

// streamLeg is the leg of a provider's stream, on which no Policy runs.
type streamLeg struct{ snapshot.LegRun }

func (streamLeg) End(context.Context) {}

// stream answers with the events that the test sends to up: one attempt, which ends as e
// says with its leg, once the stream is over for the client, however it ended.
func (b *budgetNode) stream(up *liveBody, e modelcall.End) snapshot.Forwarder {
	return handlertest.ForwardFunc(func(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		call := modelcall.Of(o.X).One()
		attempt := call.Begin(call.Candidates()[0], b.clk.Now())
		u, err := up.forward(eventHeader()).Forward(ctx, o)
		u.Leg = snapshot.NewLegStream(streamLeg{}, func() { attempt.End(b.clk.Now(), e) })
		return u, err
	})
}

// streamBody is a request for a stream of the model chat.
const streamBody = `{"model":"chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`

// TestTokenBudgetOfAStream: nothing is settled while a stream runs, and one settlement
// follows its end, whether the provider ends it, the client leaves in the middle or its
// Node cuts it when a Drain runs out: at the usage that was reported, or, where some of
// it is lost, at R or the partial usage, whichever is more.
func TestTokenBudgetOfAStream(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop func(b *budgetNode, up *liveBody, leave context.CancelFunc)
		cut  bool
		end  modelcall.End
		want int64
	}{
		{
			"the provider ends it", func(_ *budgetNode, up *liveBody, _ context.CancelFunc) { close(up.parts) }, false,
			reportedUsage(1100, 300), 1400,
		},
		{
			"the client leaves", func(_ *budgetNode, _ *liveBody, leave context.CancelFunc) { leave() }, true,
			modelcall.End{Settlement: usage.SettlementDisconnect, Usage: ai.Usage{Input: 2000, Output: 40}},
			2040,
		},
		{
			"a Drain runs out", func(b *budgetNode, _ *liveBody, _ context.CancelFunc) { b.ended(b.t.Context()) }, true,
			modelcall.End{Settlement: usage.SettlementInterrupted, Usage: ai.Usage{Input: 900}},
			budgetR,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b, up := newBudgetNode(t), newLive()
			b.serve(b.decode(), b.stream(up, tt.end), b.policy("budget", hourlyTokens(100_000, "")))
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			c := b.liveDo(budgetRequest(ctx, streamBody))
			c.began()
			up.parts <- "data: {}\n\n"
			c.next()
			if n := b.store.queued(); n != 0 {
				t.Errorf("%d settlements are queued while the stream runs", n)
			}
			tt.stop(b, up, leave)
			if _, cut := c.ends(); cut != tt.cut {
				t.Errorf("the stream was cut: %t, want %t", cut, tt.cut)
			}
			if n := b.settle(); n != 1 {
				t.Errorf("%d settlements, want 1", n)
			}
			if got := b.used(hourly("budget"), ""); got != tt.want {
				t.Errorf("the request is charged %d tokens, want %d", got, tt.want)
			}
		})
	}
}

// TestTokenBudgetOfAClientThatLeft: a client that leaves before anything of the response
// is committed leaves R charged, since what the provider has done by then is not known.
func TestTokenBudgetOfAClientThatLeft(t *testing.T) {
	b := newBudgetNode(t)
	ctx, leave := context.WithCancel(t.Context())
	b.serve(b.decode(), handlertest.ForwardFunc(func(leg context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
		call := modelcall.Of(o.X).One()
		attempt := call.Begin(call.Candidates()[0], b.clk.Now())
		leave()
		<-leg.Done()
		attempt.End(b.clk.Now(), modelcall.End{Settlement: usage.SettlementDisconnect})
		return nil, errcode.Wrap("RZ-UP-003", leg.Err())
	}), b.policy("budget", hourlyTokens(100_000, "")))
	if res := b.do(budgetRequest(ctx, streamBody)); !res.aborted {
		t.Errorf("response = %d %q, want an abort", res.Code, res.Body.String())
	}
	if n := b.settle(); n != 1 {
		t.Errorf("%d settlements, want 1", n)
	}
	if got := b.used(hourly("budget"), ""); got != budgetR {
		t.Errorf("the request is charged %d tokens, want R, %d", got, budgetR)
	}
}

// TestTokenBudgetAfterASlowBody: a budget reserves however long the client took to send
// its body after a Policy of onRequestHeaders had called the State Store, as only the
// time that a request waits for the State Store counts toward its deadline (pack 8.7
// rule 2).
func TestTokenBudgetAfterASlowBody(t *testing.T) {
	b := newBudgetNode(t)
	early := handlertest.Policy("early", phase.ClassAdmission, "", filterFunc(func(ctx context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		call := &statestore.Call{Kind: statestore.OpBudget, Timeout: budgetTimeout, Batch: -1, Budget: statestore.Budget{
			ID: statestore.ReservationID{2}, Limits: []statestore.BudgetLimit{{BudgetCounter: hourly("early")}},
		}}
		if b.store.Consume(ctx, x.StateBudget(), []*statestore.Call{call}); call.Err != nil {
			t.Errorf("the call of onRequestHeaders: %v", call.Err)
		}
		return filter.Next()
	}), phase.OnRequestHeaders)
	decode := b.decode()
	b.serve(handlertest.DecoderFunc(func(ctx context.Context, x filter.Exchange) (any, *filter.Response) {
		b.clk.Advance(10 * budgetTimeout) // The rest of the body arrives.
		return decode.Decode(ctx, x)
	}), b.provider(reportedUsage(1100, 300), func() {}), early, b.policy("budget", hourlyTokens(100_000, "")))

	wantAnswer(t, b.post(), http.StatusOK, "")
	if got := b.store.roundTrips(); got != 2 {
		t.Errorf("%d round trips, want one in each Phase", got)
	}
	if got := b.used(hourly("budget"), ""); got != budgetR {
		t.Errorf("the counter holds %d, want R, %d", got, budgetR)
	}
}
