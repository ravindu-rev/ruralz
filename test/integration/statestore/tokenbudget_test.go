// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/tokenbudget"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/statestore/postcommit"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/respproxy"
	"github.com/ravindu-rev/ruralz/internal/testkit/faultproxy"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The model call of every request of a budgetRoute: E and C, R in tokens and in
// millionths of a USD at 2.50 and 10.00 USD per million tokens, and what its attempt
// uses.
const (
	askInput, askOutput   = 1000, 500
	askTokens, askSpend   = 1500, 7500
	usedInput, usedOutput = 1100, 300
	usedTokens, usedSpend = 1400, 5750
)

// budgetRoute is a Route with ai.token-budget Policies on a State Store: the Filters
// are those of the Factory, the Filter Chain executor runs them, and what they settle
// goes through a post-commit queue, as on a Node. The test plays the rest: a Consumer
// who asks one model, and the attempt that answers.
type budgetRoute struct {
	*direct
	exec     *executor.Executor
	pool     *exchange.Pool
	route    *snapshot.Route
	queue    *postcommit.Queue
	consumer *expr.Consumer
	upstream *modelcall.Upstream
}

// budgetPolicy is an ai.token-budget Policy of a budgetRoute.
type budgetPolicy struct {
	name string
	mode v1alpha1.FailureMode
	cfg  v1alpha1.AITokenBudgetConfig
}

// serveBudgets returns the Route of the Policies on d. Its Consumer acme has the quota
// plan of 100,000 tokens per window.
func serveBudgets(t *testing.T, d *direct, window v1alpha1.Duration, policies ...budgetPolicy) *budgetRoute {
	t.Helper()
	plan := v1alpha1.Quota{Name: "plan", Unit: v1alpha1.QuotaUnitTokens, Limit: new(int64(100_000)), Window: &window}
	chat := modelcalltest.Model(t, "chat", v1alpha1.AIModelSpec{
		Limits:     &v1alpha1.AIModelLimits{MaxOutputTokens: new(int64(askOutput))},
		Candidates: []v1alpha1.AIModelCandidate{{Name: "primary", Provider: "p1", Model: "m1"}},
	}, []*modelcall.Provider{modelcalltest.Provider(t, "p1", modelcalltest.Priced(v1alpha1.AIDialectOpenAI, "m1", "USD", "2.50", "10.00"))})
	b := &budgetRoute{
		direct: d, exec: executor.New(executor.Deps{Clock: d.node}), pool: exchange.NewPool(exchange.Deps{}),
		queue:    postcommit.New(context.Background(), statestore.Deps{Clock: d.node}, postcommit.Limits{}),
		consumer: celtest.Consumer(expr.Consumer{Name: "acme", Quotas: []string{"plan"}, QuotaByName: map[string]v1alpha1.Quota{"plan": plan}}),
		upstream: &modelcall.Upstream{Name: "llm", Models: []*modelcall.Model{chat}},
	}
	t.Cleanup(b.flush)
	phases := []phase.Phase{phase.OnRequestBody, phase.OnChunk, phase.OnLog}
	chain := make([]*snapshot.Policy, len(policies))
	for i, p := range policies {
		flt, err := tokenbudget.Factory{}.Build(t.Context(), filter.BuildEnv{
			Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: p.name}, Spec: v1alpha1.PolicySpec{Type: tokenbudget.Type, FailureMode: &p.mode}},
			Config: &p.cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phases...),
			CEL:        celtest.Compiler(t).NewBuilder(nil, celtest.Caps(nil, b.consumer)),
			StateStore: d.Driver, Enqueuer: b.queue.Bind(target{d}), StateStoreTimeout: callTimeout,
		})
		if err != nil {
			t.Fatalf("Policy %s: %v", p.name, err)
		}
		chain[i] = handlertest.Policy(p.name, phase.ClassAdmission, tokenbudget.Type, flt, phases...)
		chain[i].FailureMode, chain[i].StateStoreTimeout = p.mode, callTimeout
	}
	b.route = &snapshot.Route{Name: "chat", View: celtest.Route("chat", nil), StateStoreMax: callTimeout, Chain: *handlertest.Chain(chain, nil)}
	return b
}

// flush waits until the queue has written what it holds, and closes it.
func (b *budgetRoute) flush() {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), waitTimeout)
	defer cancel()
	if err := b.queue.Close(ctx); err != nil {
		b.t.Errorf("the queue did not drain: %v", err)
	}
}

// budgetRequest is one request of a budgetRoute, and answer what its Policies answer in
// onRequestBody, nil where it goes on.
type budgetRequest struct {
	b      *budgetRoute
	x      *exchange.Request
	run    *executor.Run
	call   *modelcall.Call
	answer *filter.Response
}

// send runs onRequestBody for a request of the Consumer.
func (b *budgetRoute) send() *budgetRequest {
	r := httptest.NewRequestWithContext(b.t.Context(), http.MethodPost, "/v1/chat/completions", http.NoBody)
	q := &budgetRequest{b: b, x: b.pool.Get()}
	q.x.Begin(r, &exchange.Start{Time: b.node.Now(), Listener: "web", Scheme: "http", Path: r.URL.Path, Limits: handlertest.DefaultLimits()})
	q.x.SetRoute(b.route, nil)
	if err := q.x.Exchange().SetIdentity(&filter.Identity{Method: filter.MethodAPIKey, Consumer: b.consumer}); err != nil {
		b.t.Errorf("SetIdentity: %v", err)
	}
	calls := modelcall.New(modelcall.Options{Budgeted: true})
	q.call = calls.Add("", b.upstream)
	q.call.Decode(modelcall.Decoded{Request: &dialect.Request{}, Model: b.upstream.Models[0], Input: askInput, Estimated: true, Output: new(int64(askOutput))})
	q.x.SetProtocol(calls)
	q.run = b.exec.Begin(q.x, &b.route.Chain, b.Driver)
	q.answer = q.run.Request(b.t.Context(), phase.OnRequestBody)
	return q
}

// sendLate is send for a request whose script runs, and whose reply does not come
// before the stateStoreTimeout.
func (b *budgetRoute) sendLate() *budgetRequest {
	b.t.Helper()
	before, deadline := len(b.stored(keys.PrefixReservation)), b.node.Now().Add(callTimeout)
	sent := make(chan *budgetRequest, 1)
	go func() { sent <- b.send() }()
	waitFor(b.t, "the script to run", func() bool { return len(b.stored(keys.PrefixReservation)) == before+1 })
	ctx, cancel := context.WithTimeout(b.t.Context(), waitTimeout)
	defer cancel()
	if err := b.node.BlockUntilDue(ctx, deadline); err != nil {
		b.t.Fatal(err)
	}
	b.node.Advance(callTimeout)
	return <-sent
}

// gets fails the test unless the request got status with code, or goes on for 0.
func (q *budgetRequest) gets(what string, status int, code string) {
	q.b.t.Helper()
	switch a := q.answer; {
	case a == nil && status != 0:
		q.b.t.Fatalf("%s goes on, want %d %s", what, status, code)
	case a != nil && (a.Status != status || a.Code != code):
		q.b.t.Fatalf("%s gets %d %s, want %d %s", what, a.Status, a.Code, status, code)
	}
}

// end runs onLog, for a request that goes on after the attempt that answers it.
func (q *budgetRequest) end() {
	now, f := q.b.node.Now(), filter.Final{Status: http.StatusOK, Committed: true, UpstreamReached: true}
	if a := q.answer; a != nil {
		f = filter.Final{Status: a.Status, Code: a.Code, Committed: true}
	} else {
		q.call.Begin(q.call.Candidates()[0], now).End(now, modelcall.End{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: usedInput, Output: usedOutput}})
	}
	q.x.SetFinal(f, 0)
	q.run.Log(q.b.t.Context())
	q.run.Release()
	q.b.pool.Put(q.x)
}

// tallies are what the counters of a State Store hold, without those that hold 0, by
// their keys up to the window: "rz:qt:<quota>" and "rz:tb:<policy>:<unit>".
type tallies map[string]int64

// holds waits until the State Store holds so many reservations and checks what its
// counters hold then: a script moves the counters of a reservation with its record.
func (d *direct) holds(what string, reservations int, want tallies) {
	d.t.Helper()
	waitFor(d.t, what, func() bool { return len(d.stored(keys.PrefixReservation)) == reservations })
	if got := tally(d.t, d.dep, ""); !maps.Equal(got, want) {
		d.t.Errorf("%s: the counters hold %v, want %v", what, got, want)
	}
}

// tally returns the tallies of the counters of dep whose keys end with tag.
func tally(t *testing.T, dep *redisserver.Deployment, tag string) tallies {
	t.Helper()
	got := tallies{}
	for prefix, parts := range map[string]int{keys.PrefixQuota: 3, keys.PrefixBudget: 4} {
		for key, v := range stored(t, dep, prefix) {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				t.Fatalf("counter %s holds %q", key, v)
			}
			if n != 0 && strings.HasSuffix(key, tag) {
				got[strings.Join(strings.Split(key, ":")[:parts], ":")] = n
			}
		}
	}
	return got
}

// budgetWindow returns a window that stays open for a whole test.
func (d *direct) budgetWindow() v1alpha1.Duration {
	d.t.Helper()
	w, err := time.ParseDuration(quotaWindow(d.node.Now()))
	if err != nil {
		d.t.Fatal(err)
	}
	return v1alpha1.Duration(w)
}

// TestTokenBudgetFilter follows two requests through three ai.token-budget Policies on
// every kind: a Consumer quota in tokens and a budget in USD of the Consumer, which
// share a hash tag, and a budget of the whole Route, which does not. A request reserves
// R in all of them with two scripts, and its settlements move each counter to what the
// request used. The next one the budget of the Route does not cover: it gets 429
// RZ-AI-006 with the seconds to the end of the window by the servers' clock, and what
// the other two have reserved goes back whole once it has ended.
func TestTokenBudgetFilter(t *testing.T) {
	for _, k := range allKinds() {
		t.Run(string(k), func(t *testing.T) {
			d := openRedis(t, k)
			window := d.budgetWindow()
			closed := v1alpha1.FailureModeClosed
			b := serveBudgets(
				t, d, window,
				budgetPolicy{"plan", closed, v1alpha1.AITokenBudgetConfig{ConsumerQuota: "plan"}},
				budgetPolicy{"spend", closed, v1alpha1.AITokenBudgetConfig{Key: "consumer.name", Limits: []v1alpha1.TokenBudgetLimit{{Amount: new(v1alpha1.Decimal("1.00")), Currency: "USD", Window: &window}}}},
				budgetPolicy{"route", closed, v1alpha1.AITokenBudgetConfig{Limits: []v1alpha1.TokenBudgetLimit{{Tokens: new(int64(usedTokens + askTokens - 1)), Window: &window}}}},
			)

			before := d.scripts()
			first := b.send()
			first.gets("the first request", 0, "")
			if n := d.scripts() - before; n != 2 {
				t.Errorf("%d scripts reserved, want 2: the budgets of the Consumer share one", n)
			}
			d.holds("the first request is under way", 3, tallies{"rz:qt:plan": askTokens, "rz:tb:spend:USD": askSpend, "rz:tb:route:tokens": askTokens})
			first.end()
			settled := tallies{"rz:qt:plan": usedTokens, "rz:tb:spend:USD": usedSpend, "rz:tb:route:tokens": usedTokens}
			d.holds("the first request is settled", 0, settled)

			// A driver takes the milliseconds of the servers' clock.
			from := d.serverTime().Truncate(time.Millisecond)
			second := b.send()
			to := d.serverTime()
			second.gets("the second request", http.StatusTooManyRequests, tokenbudget.CodeExhausted)
			end := from.Truncate(time.Duration(window)).Add(time.Duration(window))
			seconds := func(at time.Time) int { return int((end.Sub(at) + time.Second - 1) / time.Second) }
			if got, err := strconv.Atoi(second.answer.Header.Get("Retry-After")); err != nil || got < seconds(to) || got > seconds(from) {
				t.Errorf("Retry-After = %q, want the %d to %d s to the end of the window", second.answer.Header.Get("Retry-After"), seconds(to), seconds(from))
			}
			d.holds("the second request was denied", 2, tallies{"rz:qt:plan": usedTokens + askTokens, "rz:tb:spend:USD": usedSpend + askSpend, "rz:tb:route:tokens": usedTokens})
			second.end()
			d.holds("the denied request has ended", 0, settled)
		})
	}
}

// TestTokenBudgetFilterFails checks, on a Redis and on a Valkey server, what the Filter
// makes of a State Store that is slow, full, a replica or gone while a request is under
// way. Under failureMode closed the next request gets 503 with the code of the failure,
// and under open it goes on unmetered; neither leaves anything reserved, although the
// scripts of a slow State Store have run. The request that is under way is settled at
// what it used by a State Store that is slow or full, and stays charged R where its
// settlement fails.
func TestTokenBudgetFilterFails(t *testing.T) {
	admin := func(d *direct, args ...string) {
		d.t.Helper()
		if _, err := d.dep.Primary().Do(d.t.Context(), args...); err != nil {
			d.t.Fatalf("%s: %v", strings.Join(args, " "), err)
		}
	}
	proxied := func(d *direct, err error) {
		d.t.Helper()
		if err != nil {
			d.t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name string
		// begin and stop start and end the failure, with whose code closed answers.
		begin, stop func(d *direct)
		code        string
		// late says that the scripts run, without a reply in time.
		late bool
		// settles says that a settlement goes through.
		settles bool
	}{
		{
			name: "slow", code: statestore.ErrTimeout.Code(), late: true, settles: true,
			begin: func(d *direct) {
				proxied(d, d.proxy.SetReplyDelays(respproxy.ReplyDelay{Command: "EVALSHA", Delay: queueHold}))
			},
			stop: func(d *direct) { proxied(d, d.proxy.SetReplyDelays()) },
		},
		{
			name: "full", code: statestore.ErrFailed.Code(), settles: true,
			begin: func(d *direct) { admin(d, "CONFIG", "SET", "maxmemory", "1") },
			stop:  func(d *direct) { admin(d, "CONFIG", "SET", "maxmemory", "0") },
		},
		{
			name: "a replica", code: statestore.ErrFailed.Code(),
			begin: func(d *direct) { admin(d, "REPLICAOF", "127.0.0.1", "1") },
			stop:  func(d *direct) { admin(d, "REPLICAOF", "NO", "ONE") },
		},
		{
			name: "gone", code: statestore.ErrFailed.Code(),
			begin: func(d *direct) { proxied(d, d.proxy.SetMode(faultproxy.Reset{})) },
			stop:  func(d *direct) { proxied(d, d.proxy.SetMode(faultproxy.Pass{})) },
		},
	} {
		for _, k := range []redisserver.Kind{redisserver.Process, redisserver.Redis8, redisserver.Valkey9} {
			t.Run(tt.name+"/"+string(k), func(t *testing.T) {
				d := openRedis(t, k)
				window := d.budgetWindow()
				tokens := v1alpha1.AITokenBudgetConfig{Limits: []v1alpha1.TokenBudgetLimit{{Tokens: new(int64(100_000)), Window: &window}}}
				strict := serveBudgets(t, d, window, budgetPolicy{"strict", v1alpha1.FailureModeClosed, tokens})
				lax := serveBudgets(t, d, window, budgetPolicy{"lax", v1alpha1.FailureModeOpen, tokens})
				send := func(b *budgetRoute) *budgetRequest {
					if tt.late {
						return b.sendLate()
					}
					return b.send()
				}

				under := strict.send()
				under.gets("the request that is under way", 0, "")
				reserved := tallies{"rz:tb:strict:tokens": askTokens}
				tt.begin(d)
				refused := send(strict)
				refused.gets("a request under failureMode closed", http.StatusServiceUnavailable, tt.code)
				refused.end()
				d.holds("the refused request has ended", 1, reserved)
				unmetered := send(lax)
				unmetered.gets("a request under failureMode open", 0, "")
				unmetered.end()
				d.holds("the unmetered request has ended", 1, reserved)

				under.end()
				if tt.settles {
					d.holds("the request under way is settled", 0, tallies{"rz:tb:strict:tokens": usedTokens})
				}
				if tt.late {
					tt.stop(d)
				}
				strict.flush()
				lax.flush()
				if !tt.late {
					tt.stop(d)
				}
				if !tt.settles {
					d.holds("the settlement has failed", 1, reserved)
				}
			})
		}
	}
}
