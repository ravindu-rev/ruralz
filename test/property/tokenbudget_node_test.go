// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/tokenbudget"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// tbTimeout is the stateStoreTimeout of every Policy.
const tbTimeout = 50 * time.Millisecond

// tbWhole is how much text of a prompt is encoded whole for its estimate
// (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and estimates").
const tbWhole = 256 << 10

// tbClock is a clock some way ahead of another.
type tbClock struct {
	clock.Clock
	ahead atomic.Int64
}

// Now implements clock.Clock.
func (c *tbClock) Now() time.Time { return c.Clock.Now().Add(time.Duration(c.ahead.Load())) }

// sharedEstimator loads the encoding once per test binary. Its clock stands still,
// so no estimate runs out of its CPU budget.
var sharedEstimator = sync.OnceValues(func() (*estimate.Estimator, error) { return estimate.New(clocktest.New(epoch())) })

// tbKey is a config.key.
type tbKey struct {
	cel string
	// of returns its value for a request, false where it has none.
	of func(req *tbRequest) (string, bool)
}

// tbKeys returns the keys that a Policy with config.limits may have: none, which
// makes the budgets those of the whole Route, the Consumer and a header.
func tbKeys() []tbKey {
	return []tbKey{
		{of: func(*tbRequest) (string, bool) { return "", true }},
		{cel: "consumer.name", of: func(req *tbRequest) (string, bool) {
			if req.consumer == nil {
				return "", false
			}
			return req.consumer.Name, true
		}},
		{cel: `request.headers["x-team"]`, of: func(req *tbRequest) (string, bool) { return req.team, req.team != "" }},
	}
}

// tbPolicy is an ai.token-budget Policy.
type tbPolicy struct {
	name string
	// quota is config.consumerQuota, or budgets are those of config.limits, which
	// key tells apart.
	quota   string
	budgets []tbBudget
	key     tbKey
	// open is failureMode open.
	open bool
	// spares says that its when leaves out the requests with the header x-spare.
	spares bool
}

// tbQuota names a quota of a Consumer.
type tbQuota struct{ consumer, name string }

// tbAnswer is what a request gets of its Policies, zero for one that goes on.
type tbAnswer struct {
	status     int
	code       string
	retryAfter string
}

// tbRequest is one request, and what it came to.
type tbRequest struct {
	// consumer is nil for a request without one, and team its header x-team.
	consumer *expr.Consumer
	team     string
	// spare is its header x-spare, and blocked says that a Policy after the budgets
	// refuses it.
	spare, blocked bool
	// steps are its model calls: none for a request for the model list, several for
	// an aggregate.
	steps []*tbStep
	calls *modelcall.Calls
	x     *exchange.Request
	run   *executor.Run

	// r is R. asks are the reservations it has left to ask for, in chain order,
	// holds those it has asked for, and answer what it has to get.
	r      tbAmounts
	asks   []*tbAsk
	holds  []*tbHold
	answer tbAnswer
	// charge is what its settlements charge, spend what its providers used, and
	// allowance by how much the bound lets either pass its R.
	charge, spend, allowance tbAmounts
	// lost says that an attempt ended without its usage.
	lost bool
}

// tbFault is what becomes of a round trip.
type tbFault uint8

const (
	tbNoFault tbFault = iota
	// tbRefused: the call fails and the script never runs.
	tbRefused
	// tbReplyLost: the script runs, and the Node waits for its reply until the
	// timeout (RZ-STS-001).
	tbReplyLost
	// tbOvertaken: the Node gives up, and its release arrives before the script
	// runs (RZ-STS-001).
	tbOvertaken
)

// tbLate is a script that runs after the Node has given up on it.
type tbLate struct {
	holds  []*tbHold
	script []*statestore.Call
}

// tbWorld is a Route with its budgets on a Node, the State Store and the providers
// behind it, and the requests on their way.
type tbWorld struct {
	t testing.TB
	r *rand.Rand
	// clk is the time, server the State Store's clock, which reads counters of
	// windows that closed, and node that of the Node.
	clk          *clocktest.Fake
	server, node *tbClock
	store        statestore.Driver
	est          *estimate.Estimator
	exec         *executor.Executor
	pool         *exchange.Pool
	broken       tbBroken

	models   []*tbModel
	policies []*tbPolicy
	// consumers are whom a request may come from, nil for nobody, the first one
	// with every quota that a Policy names, and quotas what they hold.
	consumers []*expr.Consumer
	quotas    map[tbQuota]tbBudget
	route     *snapshot.Route
	// play returns the attempts of one step of a request.
	play func(s *tbStep) []tbAttempt

	// sending is the request in onRequestBody, and ending the one in onLog.
	sending, ending *tbRequest
	open            []*tbRequest // admitted, not ended
	reservations    map[statestore.ReservationID]*tbHold
	queue           []*tbHold   // settled, not delivered: the post-commit queue
	late            []tbLate    // of the request in onRequestBody
	order           []tbCounter // the keys of ledgers, oldest first
	ledgers         map[tbCounter]*tbLedger
	fault           tbFault // of the next round trip
	full            bool    // the queue drops the next settlement
	ids             uint64
	// wrong is the first thing that a Filter did wrong in a call of the executor,
	// which recovers a panic, so that raise says it afterwards.
	wrong string
	saw   map[string]bool
}

// newTBWorld returns a world without a Route.
func newTBWorld(t testing.TB, seed uint64, broken tbBroken) *tbWorld {
	t.Helper()
	w := &tbWorld{
		t: t, r: newRand(seed), clk: clocktest.New(epoch().Add(20*time.Minute + 7*time.Second)), broken: broken,
		pool: exchange.NewPool(exchange.Deps{}), quotas: map[tbQuota]tbBudget{},
		reservations: map[statestore.ReservationID]*tbHold{}, ledgers: map[tbCounter]*tbLedger{}, saw: map[string]bool{},
	}
	w.server = &tbClock{Clock: w.clk}
	w.node = &tbClock{Clock: w.server}
	w.exec = executor.New(executor.Deps{Clock: w.node, Logger: slog.New(tbLog{w})})
	var err error
	if w.est, err = sharedEstimator(); err != nil {
		t.Fatal(err)
	}
	// The sweeper never runs: it would take what count reads a closed window with
	// for expired.
	never := 100 * 365 * 24 * time.Hour
	mem, err := memory.New(t.Context(), statestore.Config{}, statestore.Deps{Clock: w.node}, memory.Options{ServerClock: w.server, SweepInterval: never})
	if err != nil {
		t.Fatal(err)
	}
	w.store = tbBrokenStore{Driver: mem, tbBroken: broken}
	return w
}

// close closes the State Store.
func (w *tbWorld) close() {
	w.t.Helper()
	if err := w.store.Close(context.WithoutCancel(w.t.Context())); err != nil {
		w.t.Error(err)
	}
}

// note records what the input came across.
func (w *tbWorld) note(when bool, what string) {
	if when {
		w.saw[what] = true
	}
}

// blame records what a Filter did wrong, and raise fails the test with it.
func (w *tbWorld) blame(format string, args ...any) {
	if w.wrong == "" {
		w.wrong = fmt.Sprintf(format, args...)
	}
}

func (w *tbWorld) raise() {
	w.t.Helper()
	if w.wrong != "" {
		w.t.Fatalf("%s", w.wrong)
	}
}

// tbLog is the executor's log, which has a Filter that panicked.
type tbLog struct{ w *tbWorld }

// Enabled implements slog.Handler.
func (tbLog) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelError }

// Handle implements slog.Handler.
func (l tbLog) Handle(_ context.Context, r slog.Record) error {
	said := r.Message
	r.Attrs(func(a slog.Attr) bool {
		said += " " + a.String()
		return true
	})
	l.w.blame("the executor: %s", said)
	return nil
}

// WithAttrs implements slog.Handler.
func (l tbLog) WithAttrs([]slog.Attr) slog.Handler { return l }

// WithGroup implements slog.Handler.
func (l tbLog) WithGroup(string) slog.Handler { return l }

// budget draws a budget over the window of c.
func (w *tbWorld) budget(c statestore.BudgetCounter, unit string) tbBudget {
	w.t.Helper()
	if unit == tbTokens {
		return tbBudget{counter: c, unit: unit, limit: 300 + w.r.Int64N(5000)}
	}
	n, err := price.Amount(v1alpha1.Decimal(fmt.Sprintf("0.%06d", 500+w.r.Int64N(40_000))))
	if err != nil {
		w.t.Fatal(err)
	}
	return tbBudget{counter: c, unit: unit, limit: int64(n)}
}

// tbWindows returns the windows that a budget may have.
func tbWindows() []statestore.BudgetCounter {
	return []statestore.BudgetCounter{{Window: time.Minute}, {Window: time.Hour}, {Window: 24 * time.Hour}, {Month: true}}
}

// tbPlans returns the names of the Consumer quotas that a Policy may name.
func tbPlans() []string { return []string{"plan-a", "plan-b"} }

// policy draws the i-th ai.token-budget Policy of the Route: a Consumer quota, which
// another Policy may name too, or one to four entries of config.limits.
func (w *tbWorld) policy(i int) *tbPolicy {
	w.t.Helper()
	p := &tbPolicy{name: fmt.Sprintf("tb-%d", i), open: w.r.IntN(3) == 0, spares: w.r.IntN(4) == 0}
	if w.r.IntN(2) == 0 {
		w.saw["a budget by Consumer quota"] = true
		p.quota = pick(w.r, tbPlans())
		return p
	}
	w.saw["a budget by config.limits"] = true
	p.key = pick(w.r, tbKeys())
	windows, units := tbWindows(), []string{tbTokens, tbCurrency}
	for _, n := range w.r.Perm(len(windows) * len(units))[:1+w.r.IntN(4)] {
		c, unit := windows[n/len(units)], units[n%len(units)]
		c.Policy, c.Unit = p.name, unit
		p.budgets = append(p.budgets, w.budget(c, unit))
	}
	return p
}

// callers returns whom a request may come from: two Consumers that hold every quota,
// each one of its own, one that holds none, and nobody.
func (w *tbWorld) callers() []*expr.Consumer {
	w.t.Helper()
	consumer := func(name string, plans ...string) *expr.Consumer {
		c := expr.Consumer{Name: name, Tags: []string{}, Labels: map[string]string{}, Quotas: plans, QuotaByName: map[string]v1alpha1.Quota{}}
		for _, plan := range plans {
			counter := pick(w.r, tbWindows())
			counter.Quota = plan
			b := w.budget(counter, pick(w.r, []string{tbTokens, tbCurrency}))
			w.quotas[tbQuota{name, plan}] = b
			l := b.authored()
			q := v1alpha1.Quota{Name: plan, Unit: v1alpha1.QuotaUnitTokens, Limit: l.Tokens, Amount: l.Amount, Currency: l.Currency, Window: l.Window, Calendar: l.Calendar}
			if l.Amount != nil {
				q.Unit = v1alpha1.QuotaUnitCurrency
			}
			c.QuotaByName[plan] = q
		}
		return celtest.Consumer(c)
	}
	acme, globex := consumer("acme", tbPlans()...), consumer("globex", tbPlans()...)
	return []*expr.Consumer{acme, acme, acme, globex, globex, globex, consumer("initech"), nil}
}

// serve builds the Route: a Filter for each Policy, by its Factory, and after them
// one that refuses what is blocked, in the place of an ai.guardrail.
func (w *tbWorld) serve() {
	w.t.Helper()
	w.consumers = w.callers()
	cel := tools(w.t).cel.NewBuilder(nil, celtest.Caps(nil, w.consumers...))
	phases := []phase.Phase{phase.OnRequestBody, phase.OnChunk, phase.OnLog}
	chain := make([]*snapshot.Policy, 0, len(w.policies)+1)
	for _, p := range w.policies {
		mode := v1alpha1.FailureModeClosed
		if p.open {
			mode = v1alpha1.FailureModeOpen
		}
		cfg := &v1alpha1.AITokenBudgetConfig{ConsumerQuota: p.quota, Key: p.key.cel}
		for _, b := range p.budgets {
			cfg.Limits = append(cfg.Limits, b.authored())
		}
		flt, err := tokenbudget.Factory{}.Build(w.t.Context(), filter.BuildEnv{
			Policy: &v1alpha1.Policy{Metadata: v1alpha1.ObjectMeta{Name: p.name}, Spec: v1alpha1.PolicySpec{Type: tokenbudget.Type, FailureMode: &mode}},
			Config: cfg, Scope: phase.ScopeRoute, Phases: phase.Of(phases...), CEL: cel,
			StateStore: w.store, Enqueuer: tbQueue{w}, StateStoreTimeout: tbTimeout,
		})
		if err != nil {
			w.t.Fatalf("Policy %s: %v", p.name, err)
		}
		if w.broken.prepare != nil || w.broken.complete != nil {
			flt = tbBrokenFilter{flt.(*tokenbudget.Filter), w.broken}
		}
		out := handlertest.Policy(p.name, phase.ClassAdmission, tokenbudget.Type, flt, phases...)
		out.FailureMode, out.StateStoreTimeout = mode, tbTimeout
		if p.spares {
			site := expr.Site{Place: expr.PlacePolicyWhen, Scope: phase.ScopeRoute, PolicyType: tokenbudget.Type, FirstPhase: phase.OnRequestBody}
			when, issues := cel.Compile(site, `!("x-spare" in request.headers)`)
			if when == nil {
				w.t.Fatalf("when: %+v", issues)
			}
			out.When = when
		}
		chain = append(chain, out)
	}
	guard := handlertest.FilterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		if w.sending.blocked {
			return filter.Deny(http.StatusBadRequest, "RZ-AI-010", nil)
		}
		return filter.Next()
	})
	chain = append(chain, handlertest.Policy("guard", phase.ClassValidation, v1alpha1.PolicyTypeAIGuardrail, guard, phase.OnRequestBody))
	w.route = &snapshot.Route{Name: "chat", View: celtest.Route("chat", nil), StateStoreMax: tbTimeout, Chain: *handlertest.Chain(chain, nil)}
}

// tbPart is one part of a prompt: text, or without any, inline media that the
// provider counts as media tokens.
type tbPart struct {
	text []byte
	// tokens is the count of the text, 0 where nobody has made it yet.
	tokens int64
	media  int64
}

// tbRandom reads random bytes from the generator of a world.
type tbRandom struct{ *rand.Rand }

// Read implements io.Reader.
func (r tbRandom) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = byte(r.IntN(256)) //nolint:gosec // G115: below 256.
	}
	return len(b), nil
}

// arrive sends a random request: for one model with an optional cap of the client's,
// for the model list, or an aggregate of two or three steps, each of which may add text
// of its own.
func (w *tbWorld) arrive() {
	w.t.Helper()
	words := strings.Fields("hello budget the 1234567 tokenization naïve 日本語 {\"a\":[1,2]} func(x) 🙂 of and")
	text := func(most int) []byte {
		out := make([]string, 1+w.r.IntN(most))
		for i := range out {
			out[i] = pick(w.r, words)
		}
		return []byte(strings.Join(out, " "))
	}
	parts := []tbPart{{text: text(80)}}
	if w.r.IntN(6) == 0 {
		parts = append(parts, tbPart{media: 200 + w.r.Int64N(2000)})
	}
	req := &tbRequest{
		consumer: pick(w.r, w.consumers), team: pick(w.r, []string{"search", "search", "support", "support", ""}),
		spare: w.r.IntN(4) == 0, blocked: w.r.IntN(10) == 0,
	}
	step := func(model *tbModel) *tbStep {
		s := &tbStep{model: model, most: *model.MaxOutputTokens()}
		if w.r.IntN(2) == 0 {
			s.most = min(s.most, 1+w.r.Int64N(600))
		}
		return s
	}
	switch n := w.r.IntN(16); {
	case n == 0:
		w.saw["a request for the model list"] = true
	case n < 5:
		w.saw["an aggregate"] = true
		for range 2 + w.r.IntN(2) {
			upstream := []*tbModel{pick(w.r, w.models), pick(w.r, w.models)}[:1+w.r.IntN(2)]
			s := step(pick(w.r, upstream))
			s.upstream = upstream
			if w.r.IntN(3) == 0 {
				s.text = w.est.Count(text(10))
			}
			req.steps = append(req.steps, s)
		}
	default:
		req.steps = []*tbStep{step(pick(w.r, w.models))}
	}
	w.send(req, parts)
}

// estimate makes the model calls of a request of parts, as the Decoder of an AI Route
// does, and holds their R against plain fractions, but for that of a text which is too long
// to encode whole. It is false for a request over limits.maxInputTokens, which the Decoder
// refuses.
func (w *tbWorld) estimate(req *tbRequest, parts []tbPart) bool {
	w.t.Helper()
	size := 0
	for _, p := range parts {
		size += len(p.text)
	}
	in := w.est.Input(estimate.InputOptions{Size: int64(size), Random: tbRandom{w.r}})
	var text, media, inline int64
	for _, p := range parts {
		var err error
		if p.text == nil {
			err = in.Media()
			inline++
		} else {
			err = in.Text(p.text)
		}
		if err != nil {
			w.t.Fatal(err)
		}
		media += p.media
		if p.tokens == 0 {
			p.tokens = w.est.Count(p.text)
		}
		text += p.tokens
	}
	req.calls = modelcall.New(modelcall.Options{Budgeted: true, Composition: len(req.steps) > 1})
	if len(req.steps) == 0 {
		list := &dialect.Request{Endpoint: dialect.Endpoint{Operation: dialect.OpModels}}
		req.calls.Add("", &modelcall.Upstream{Name: "llm"}).Decode(modelcall.Decoded{Request: list})
	}
	ref := new(big.Rat)
	for i, s := range req.steps {
		s.text, s.media = s.text+text, media
		upstream := &modelcall.Upstream{Name: "llm", Models: []*modelcall.Model{s.model.Model}}
		candidates, limit := s.model.candidates, s.model.MaxInputTokens()
		s.c = s.most
		if s.upstream != nil {
			upstream, candidates, limit, s.c = &modelcall.Upstream{Name: "llm"}, nil, 0, 0
			for _, m := range s.upstream {
				upstream.Models = append(upstream.Models, m.Model)
				candidates = append(candidates, m.candidates...)
				s.c = max(s.c, *m.MaxOutputTokens())
			}
		}
		var err error
		if s.e, err = in.TokensAt(estimate.InputOptions{Ratio: upstream.Ratio(), MaxTokens: limit, Budgeted: true}); err != nil {
			w.saw["an input over limits.maxInputTokens"] = true
			return false
		}
		one := int64(estimate.One)
		want, off := (text*int64(upstream.Ratio())+one-1)/one+1500*inline, int64(0)
		if size > tbWhole {
			w.saw["a prompt with samples"] = true
			off = want / 10
		}
		if s.e < want-off || s.e > want+off {
			w.t.Fatalf("E is %d, want %d (%d more or less): %d tokens at the ratio %d, and %d parts of media", s.e, want, off, text, upstream.Ratio(), inline)
		}
		if s.upstream == nil {
			s.call = req.calls.Add("", upstream)
			s.call.Decode(modelcall.Decoded{Request: &dialect.Request{}, Model: s.model.Model, Input: s.e, Estimated: true, Output: &s.most})
		} else {
			s.call = req.calls.Add(fmt.Sprintf("step-%d", i), upstream)
			s.call.Reserve(upstream.Share(s.e))
		}
		s.ref = new(big.Rat)
		for _, c := range candidates {
			s.ref = tbMax(s.ref, c.ref.reserve(s.e, s.c))
			w.note(c.ref.margin(s.e) && c.ref.long.out.Cmp(c.ref.out) < 0, "a longPrompt price below the standard one")
		}
		req.r.tokens += s.e + s.c
		ref.Add(ref, s.ref)
	}
	req.r.micros = tbMicros(ref)
	if got := req.calls.Tokens(); got != req.r.tokens {
		w.t.Fatalf("R is %d tokens, want %d: E and C of every step", got, req.r.tokens)
	}
	if got, ok := req.calls.Cost(tbCurrency); !ok || int64(got.Micros()) != req.r.micros {
		w.t.Fatalf("R is %d millionths, want %d: the dearest candidate of every step, together", got.Micros(), req.r.micros)
	}
	return true
}

// ask returns the reservation that p has to ask for on behalf of req, or the code with
// which it answers a request that it can ask nothing for.
func (w *tbWorld) ask(p *tbPolicy, req *tbRequest) (a *tbAsk, code string) {
	if p.quota != "" {
		if req.consumer == nil {
			w.saw["a request without a Consumer"] = true
			return nil, "RZ-AI-007"
		}
		b, ok := w.quotas[tbQuota{req.consumer.Name, p.quota}]
		if !ok {
			w.saw["a Consumer without the quota"] = true
			return nil, "RZ-AI-007"
		}
		return &tbAsk{policy: p, key: req.consumer.Name, budgets: []tbBudget{b}}, ""
	}
	key, ok := p.key.of(req)
	if !ok {
		w.saw["a key that cannot be evaluated"] = true
		return nil, "RZ-AI-014"
	}
	return &tbAsk{policy: p, key: key, budgets: p.budgets}, ""
}

// plan works out what the Policies have to do about req: the reservations they ask the
// State Store for, in chain order, or the first answer that one of them gives on the
// Node, which comes before any round trip. A request for the model list costs nothing,
// so it passes every one of them.
func (w *tbWorld) plan(req *tbRequest) {
	if len(req.steps) == 0 {
		return
	}
	charged := map[string]bool{}
	for _, p := range w.policies {
		if p.spares && req.spare {
			w.saw["a Policy that its when leaves out"] = true
			continue
		}
		a, code := w.ask(p, req)
		switch {
		case code == "RZ-AI-007":
			req.asks, req.answer = nil, tbAnswer{status: http.StatusForbidden, code: code}
			return
		case code != "" && !p.open:
			req.asks, req.answer = nil, tbAnswer{status: http.StatusServiceUnavailable, code: code}
			return
		case code != "":
			w.saw["an unmetered request"] = true
		case p.quota != "" && charged[p.quota]:
			// The Policy that charged it decides for both, and settles for both.
			w.saw["a Policy that takes the decision of an earlier one"] = true
		default:
			charged[p.quota] = true
			req.asks = append(req.asks, a)
		}
	}
}

// send runs onRequestBody for a request of parts and holds its answer against the
// plan. One that goes on is open until end, and any other one ends at once.
func (w *tbWorld) send(req *tbRequest, parts []tbPart) {
	w.t.Helper()
	if !w.estimate(req, parts) {
		return
	}
	w.plan(req)
	r := httptest.NewRequestWithContext(w.t.Context(), http.MethodPost, "/v1/chat/completions", http.NoBody)
	if req.team != "" {
		r.Header.Set("X-Team", req.team)
	}
	if req.spare {
		r.Header.Set("X-Spare", "yes")
	}
	req.x = w.pool.Get()
	req.x.Begin(r, &exchange.Start{Time: w.node.Now(), Listener: "public", Scheme: "http", Path: r.URL.Path, Limits: handlertest.DefaultLimits()})
	req.x.SetRoute(w.route, nil)
	if req.consumer != nil {
		if err := req.x.Exchange().SetIdentity(&filter.Identity{Method: filter.MethodAPIKey, Consumer: req.consumer}); err != nil {
			w.t.Fatal(err)
		}
	}
	req.x.SetProtocol(req.calls)
	req.run = w.exec.Begin(req.x, &w.route.Chain, tbStore{w.store, w})

	w.sending = req
	resp := req.run.Request(w.t.Context(), phase.OnRequestBody)
	w.sending = nil
	w.raise()
	if len(req.asks) > 0 {
		w.t.Fatalf("%d reservations were never asked for", len(req.asks))
	}
	want := req.answer
	if want == (tbAnswer{}) && req.blocked {
		w.saw["a request that a later Policy refuses"] = true
		want = tbAnswer{status: http.StatusBadRequest, code: "RZ-AI-010"}
	}
	var got tbAnswer
	if resp != nil {
		got = tbAnswer{resp.Status, resp.Code, resp.Header.Get("Retry-After")}
	}
	if got != want {
		w.t.Fatalf("the request gets %+v, want %+v", got, want)
	}
	currencies := 0
	for _, h := range req.holds {
		if h.lost && !h.sent {
			w.t.Fatalf("Policy %s: the reply was lost, and no release is on its way", h.ask.policy.name)
		}
		if h.state == tbWaiting && !h.lost && slices.ContainsFunc(h.ask.budgets, func(b tbBudget) bool { return b.unit == tbCurrency }) {
			currencies = 1
		}
	}
	if said := req.calls.Currencies(); len(said) != currencies || currencies > 0 && said[0] != tbCurrency {
		w.t.Fatalf("the Semantic Cache is told of reservations in %q, want %d", said, currencies)
	}
	w.overtake()
	if resp == nil {
		w.open = append(w.open, req)
		return
	}
	for i, h := range req.holds {
		w.note(i > 0 && req.holds[0].state == tbWaiting && !req.holds[0].lost && h.state != tbWaiting, "a release after a later denial")
	}
	w.log(req, filter.Final{Status: resp.Status, Code: resp.Code, Committed: true})
}

// overtake runs the scripts that the Node has given up on, each after its release has
// arrived and found nothing: what one reserves then stays.
func (w *tbWorld) overtake() {
	w.t.Helper()
	for _, l := range w.late {
		for _, h := range l.holds {
			if i := slices.Index(w.queue, h); i >= 0 {
				w.queue = slices.Delete(w.queue, i, i+1)
				w.settle(h)
			}
		}
		w.take(nil, l.script, l.script)
		if w.judge(l.holds, l.script) > 0 {
			continue
		}
		w.saw["a release that came first"] = true
		for _, h := range l.holds {
			h.state = tbLeft
		}
	}
	w.late = nil
}

// end plays the attempts of the i-th open request, works out what it is charged, and
// ends it.
func (w *tbWorld) end(i int) {
	w.t.Helper()
	req := w.open[i]
	w.open = slices.Delete(w.open, i, i+1)
	now := w.node.Now()
	final := filter.Final{Status: http.StatusOK, Committed: true}
	charge, spend, allowance := new(big.Rat), new(big.Rat), new(big.Rat)
	for _, s := range req.steps {
		if s.upstream != nil {
			s.call.Decode(modelcall.Decoded{Request: &dialect.Request{}, Model: s.model.Model, Input: s.e, Estimated: true, Output: &s.most})
		}
		r := s.e + s.c
		for k, a := range w.play(s) {
			at := s.call.Begin(a.at.Candidate, now)
			if a.ended != "" {
				at.End(now, modelcall.End{Settlement: a.ended, Usage: a.read})
			}
			final.UpstreamReached = final.UpstreamReached || a.ended != usage.SettlementFailed
			if a.ended == usage.SettlementDisconnect && w.r.IntN(2) == 0 {
				final.Status, final.Committed = 0, false
			}
			// The usage that was reported, R or more where it was lost, and nothing
			// for an attempt that was not served.
			switch a.ended {
			case usage.SettlementReported:
				req.charge.tokens += a.read.Tokens()
				charge.Add(charge, a.at.ref.cost(a.read))
			case usage.SettlementFailed:
			default:
				req.lost = true
				req.charge.tokens += max(r, a.read.Tokens())
				charge.Add(charge, tbMax(s.ref, a.at.ref.cost(a.read)))
			}
			req.spend.tokens += a.used.Tokens()
			spend.Add(spend, a.at.ref.cost(a.used))
			// What the bound lets the attempt use beyond R.
			if k > 0 {
				req.allowance.tokens += r
				allowance.Add(allowance, s.ref)
			}
			input := a.used.AllInput()
			q := a.at.ref.at(input)
			w.note(q != a.at.ref, "a longPrompt price")
			w.note(a.ended != usage.SettlementFailed && input < s.e, "an input below its estimate")
			if input > s.e {
				w.saw["an input above its estimate"] = true
				req.allowance.tokens += input - s.e
				allowance.Add(allowance, tbAbove(q.most(input, s.c), s.ref))
			}
			if above := a.used.Output - s.c; above > 0 {
				w.saw["reasoning above the cap"] = true
				req.allowance.tokens += above
				allowance.Add(allowance, tbTimes(above, q.out))
			}
		}
		if h := s.hit; h != nil {
			paid, _ := h.at.Price.Cost(h.used, false)
			s.call.Cached(usage.CacheHit, &modelcall.Hit{Usage: h.used, Currency: tbCurrency, Cost: paid, Charge: h.charged})
			w.note(!h.charged, "a free hit")
			if h.charged {
				w.saw["a hit under chargeHits"] = true
				w.note(h.used.Tokens() > r, "a hit under chargeHits that used more than R")
				cost := h.at.ref.cost(h.used)
				req.charge.tokens += h.used.Tokens()
				charge.Add(charge, cost)
				req.allowance.tokens += max(h.used.Tokens()-r, 0)
				allowance.Add(allowance, tbAbove(cost, s.ref))
			}
		}
	}
	req.charge.micros, req.spend.micros, req.allowance.micros = tbMicros(charge), tbMicros(spend), tbMicros(allowance)
	if got := (tbAmounts{req.calls.Charge(), int64(req.calls.ChargeCost(tbCurrency).Micros())}); got != req.charge {
		w.t.Fatalf("the request is charged %+v, want %+v: the sum over its attempts", got, req.charge)
	}
	w.log(req, final)
}

// log runs onLog of a request, which ended as f says, and checks that every
// reservation of it that the State Store holds, or may hold, has been settled.
func (w *tbWorld) log(req *tbRequest, f filter.Final) {
	w.t.Helper()
	req.x.SetFinal(f, 0)
	w.ending = req
	req.run.Log(w.t.Context())
	w.ending = nil
	req.run.Release()
	w.pool.Put(req.x)
	w.raise()
	for _, h := range req.holds {
		if h.state != tbNone && !h.sent {
			w.t.Fatalf("Policy %s: the request has ended, and its reservation is not settled", h.ask.policy.name)
		}
	}
}

// tbStore is the State Store as the executor of the Node calls it.
type tbStore struct {
	statestore.Store
	w *tbWorld
}

// Consume implements statestore.Store. It holds the calls against what the request has
// left to ask for, and plays one round trip, that of the budgets which share the hash
// tag of the first.
func (s tbStore) Consume(_ context.Context, rb *statestore.RequestBudget, rest []*statestore.Call) int {
	w := s.w
	w.t.Helper()
	req := w.sending
	if req == nil || rb != req.x.Budget() || len(rest) != len(req.asks) {
		w.t.Fatalf("a round trip of %d reservations, want one on the time of the request that is being sent, of the %d it has left to ask for", len(rest), len(req.asks))
	}
	for i, c := range rest {
		w.asked(req, req.asks[i], c)
	}
	script := rest[:tbScript(rest)]
	holds := make([]*tbHold, len(script))
	for i, c := range script {
		holds[i] = &tbHold{req: req, ask: req.asks[i]}
		w.reservations[c.Budget.ID] = holds[i]
	}
	w.note(len(req.holds) > 0, "a second round trip")
	req.holds, req.asks = append(req.holds, holds...), req.asks[len(script):]

	// fail answers as a driver does whose round trip failed: offered is set when the
	// State Store may hold the reservations.
	fault := w.fault
	w.fault = tbNoFault
	fail := func(err *statestore.Error, offered time.Time) {
		for i, c := range script {
			c.Budget.Reset()
			c.Done, c.Err, c.Budget.Offered = false, err, offered
			if !offered.IsZero() {
				holds[i].lost, holds[i].state = true, max(holds[i].state, tbNever)
			}
		}
	}
	sent := time.UnixMilli(w.node.Now().UnixMilli()).UTC()
	switch fault {
	case tbRefused:
		w.saw["a call that never ran"] = true
		fail(pick(w.r, []*statestore.Error{statestore.ErrFailed, statestore.ErrBreakerOpen, statestore.ErrNotAttempted, statestore.ErrUnsupported}), time.Time{})
	case tbOvertaken:
		l := tbLate{holds: holds}
		for _, c := range script {
			again := *c
			again.Budget.Limits = slices.Clone(c.Budget.Limits)
			l.script = append(l.script, &again)
		}
		w.late = append(w.late, l)
		fail(statestore.ErrTimeout, sent)
	case tbReplyLost:
		w.take(rb, script, rest) //nolint:contextcheck // the world's State Store runs on the test's context.
		w.note(w.judge(holds, script) == 0, "a reservation whose reply was lost")
		fail(statestore.ErrTimeout, sent)
	default:
		w.take(rb, script, rest) //nolint:contextcheck // the world's State Store runs on the test's context.
		if wait := w.judge(holds, script); wait > 0 {
			seconds := int64((wait + time.Second - 1) / time.Second)
			req.asks, req.answer = nil, tbAnswer{http.StatusTooManyRequests, "RZ-AI-006", strconv.FormatInt(seconds, 10)}
		}
		return len(script)
	}
	// Each Policy of the script applies its own failureMode.
	for _, h := range holds {
		if !h.ask.policy.open {
			req.asks, req.answer = nil, tbAnswer{status: http.StatusServiceUnavailable, code: script[0].Err.Code()}
			break
		}
		w.saw["an unmetered request"] = true
	}
	return len(script)
}

// asked holds one call against the reservation that it has to ask for.
func (w *tbWorld) asked(req *tbRequest, a *tbAsk, c *statestore.Call) {
	w.t.Helper()
	b := &c.Budget
	if c.Kind != statestore.OpBudget || c.Timeout != tbTimeout || b.ID.IsZero() || w.reservations[b.ID] != nil ||
		b.Digest != statestore.DigestOf(a.key) || len(b.Limits) != len(a.budgets) {
		w.t.Fatalf("Policy %s asks with kind %v, timeout %v, ID %x, digest %x and %d limits, want a new reservation in the %d budgets of %q",
			a.policy.name, c.Kind, c.Timeout, b.ID, b.Digest, len(b.Limits), len(a.budgets), a.key)
	}
	for i, want := range a.budgets {
		got := &b.Limits[i]
		if got.BudgetCounter != want.counter || got.Limit != want.limit || got.Amount != req.r.of(want.unit) {
			w.t.Fatalf("Policy %s asks for %d of %d in %+v, want R, %d, of %d in %+v",
				a.policy.name, got.Amount, got.Limit, got.BudgetCounter, req.r.of(want.unit), want.limit, want.counter)
		}
		w.note(got.Amount == 0, "a reservation of nothing")
	}
}

// tbQueue is the post-commit queue, which holds a settlement until an event delivers
// it.
type tbQueue struct{ w *tbWorld }

// Enqueue implements statestore.Enqueuer.
func (q tbQueue) Enqueue(class statestore.WriteClass, wr *statestore.Write) bool {
	if q.w.broken.enqueue != nil {
		return q.w.broken.enqueue(q.w.enqueue, class, wr)
	}
	return q.w.enqueue(class, wr)
}

// enqueue holds a settlement against the reservation that it is for: it comes once,
// when the request has ended, at the charge of that, or after a lost reply at once
// and at nothing.
func (w *tbWorld) enqueue(class statestore.WriteClass, wr *statestore.Write) bool {
	st := wr.Settle
	if class != statestore.ClassSettle || wr.Kind != statestore.OpSettle || wr.Timeout != tbTimeout || !st.Valid() {
		w.blame("the queue gets no settlement: class %d, kind %v, timeout %v", class, wr.Kind, wr.Timeout)
		return false
	}
	h := w.reservations[st.ID]
	if h == nil || h.state == tbNone {
		w.blame("a settlement of what the State Store has never reserved")
		return false
	}
	name := h.ask.policy.name
	switch {
	case h.sent:
		w.blame("Policy %s settles a reservation twice", name)
	case !h.lost && w.ending != h.req:
		w.blame("Policy %s settles a reservation before the request has ended", name)
	case len(st.Charges) != len(h.ask.budgets):
		w.blame("Policy %s settles %d budgets, want %d", name, len(st.Charges), len(h.ask.budgets))
	default:
		for i, b := range h.ask.budgets {
			if c, want := st.Charges[i], h.part(h.req.charge, b.unit); c.BudgetCounter != b.counter || c.Amount != want {
				w.blame("Policy %s charges %d in %+v, want %d in %+v", name, c.Amount, c.BudgetCounter, want, b.counter)
			}
		}
	}
	h.sent = true
	if w.full {
		w.full = false
		w.saw["a settlement that the queue drops"] = true
		if h.state == tbWaiting {
			h.state = tbLeft
		}
		return false
	}
	h.write = wr
	w.queue = append(w.queue, h)
	return true
}
