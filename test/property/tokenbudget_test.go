// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Scenarios of FuzzTokenBudget.
const (
	// tbHistory: a random history of requests on a random Route.
	tbHistory = iota
	// tbStreams: the scenario of SM-10 (docs/vision/01-vision-and-positioning.md
	// "Success metrics").
	tbStreams
	numTBScenarios
)

// FuzzTokenBudget is the Token Budget row of the Required properties. The
// requests of a Route with one to three ai.token-budget Policies, each by
// Consumer quota or by config.limits, in tokens and in currency, over
// windows and calendar months, run at once on a fake clock. Their estimates
// come from internal/ai/estimate, their reservations and charges from
// internal/ai and internal/ai/price, and the memory driver holds the
// counters, called as the Filter calls it: the budgets that share a hash
// tag in one script, the others in chain order up to the first that denies.
//
// The simulation plays the rest. A request asks one model, or is an
// aggregate that asks several; each model has up to limits.maxAttempts
// attempts at candidates that count more or fewer tokens than the estimate,
// lose their usage, report a part of it or reason beyond the cap; State
// Store calls fail before or after the script ran; settlements come late,
// in a later window, twice or never.
//
// Ledgers of its own judge every answer (docs/architecture/06-ai-llm-gateway.md
// "Settlement", "Shared and currency budgets"):
//
//   - R is reserved exactly when every counter of the script has it left,
//     for all its budgets or for none;
//   - a counter holds what each settled request was charged, the sum over
//     its attempts, and the R of every other one, so none goes below zero
//     and none keeps a reservation that was settled;
//   - it passes its budget by at most what the requests under way at the
//     last admission were charged above their R: for each the input its
//     estimate missed, attempts - 1 times R, and the reasoning above its cap.
//     What the providers used passes it by no more than that and the same
//     shares of the requests whose usage or settlement was lost;
//   - on the scenario of SM-10 it is 1% of the budget or less.
func FuzzTokenBudget(f *testing.F) {
	for _, s := range tbSeeds() {
		f.Add(s.seed, s.scenario, s.events)
	}
	f.Fuzz(func(t *testing.T, seed uint64, scenario uint8, events []byte) {
		if len(events) > 2000 {
			events = events[:2000]
		}
		runTokenBudgets(t, tbSeed{seed: seed, scenario: scenario, events: events}, nil)
	})
}

// tbSeed is one input of FuzzTokenBudget.
type tbSeed struct {
	name string
	// seed draws the Route, the providers and what the events leave open.
	seed     uint64
	scenario uint8
	// events are the steps of a history, or in the scenario of SM-10 the
	// streams that end, each with the share of its output cap that it used.
	events []byte
}

// tbSeeds returns the inputs the unit job runs.
func tbSeeds() []tbSeed {
	seeds := []tbSeed{
		{name: "SM-10, every stream uses all of its cap", scenario: tbStreams},
		{name: "SM-10, streams follow each other until the budget is spent", scenario: tbStreams, events: slices.Repeat([]byte{255}, 400)},
		{name: "SM-10, streams of every length", scenario: tbStreams, seed: 1, events: tbEvents(1, 900)},
		{name: "SM-10, short streams", scenario: tbStreams, seed: 2, events: make([]byte, 900)},
	}
	for seed := range uint64(24) {
		seeds = append(seeds, tbSeed{name: fmt.Sprintf("history %d", seed), seed: seed, scenario: tbHistory, events: tbEvents(seed, 250)})
	}
	return seeds
}

// tbEvents returns n random events.
func tbEvents(seed uint64, n int) []byte {
	r := newRand(seed)
	out := make([]byte, 0, n+8)
	for len(out) < n {
		out = binary.BigEndian.AppendUint64(out, r.Uint64())
	}
	return out[:n]
}

// TestTokenBudgetSeeds checks that the seeds of FuzzTokenBudget together
// come across everything the property is about, so that none of its rules
// holds because nothing tested it.
func TestTokenBudgetSeeds(t *testing.T) {
	saw := map[string]bool{}
	for _, s := range tbSeeds() {
		for what := range runTokenBudgets(t, s, nil) {
			saw[what] = true
		}
	}
	for _, what := range []string{
		"a denial", "a denial that kept the whole script", "a release after a later denial",
		"an aggregate", "a second attempt", "a lost usage", "a partial usage above R", "an unserved attempt",
		"an input above its estimate", "an input below its estimate", "reasoning above the cap", "a longPrompt price",
		"a call that never ran", "a reservation whose reply was lost", "a release that came first",
		"a lost settlement", "a settlement sent twice", "a settlement in a later window", "a settlement after its reservation expired",
		"an overshoot in tokens", "an overshoot in currency", "a window that rolled", "a month that rolled",
		"an input over limits.maxInputTokens", "a budget by Consumer quota", "a budget by config.limits",
	} {
		if !saw[what] {
			t.Errorf("no seed came across %s", what)
		}
	}
}

// Units of a budget.
const (
	tbTokens   = "tokens"
	tbCurrency = "USD"
)

// tbAmounts is one amount in both units: tokens and millionths of a USD.
type tbAmounts struct{ tokens, micros int64 }

// of returns the amount in unit.
func (a tbAmounts) of(unit string) int64 {
	if unit == tbTokens {
		return a.tokens
	}
	return a.micros
}

// tbPrices are the prices of one model in plain fractions, per token: the
// arithmetic that internal/ai/price is held against.
type tbPrices struct {
	in, out, read, write, extended *big.Rat
	above                          int64
	long                           *tbPrices
}

// at returns the prices of an attempt with input tokens of input.
func (p *tbPrices) at(input int64) *tbPrices {
	if p.long != nil && input > p.above {
		return p.long
	}
	return p
}

// dearest is the highest price an input token can have.
func (p *tbPrices) dearest() *big.Rat {
	d := p.in
	for _, q := range []*big.Rat{p.write, p.extended} {
		if q.Cmp(d) > 0 {
			d = q
		}
	}
	return d
}

// cost is what an attempt that used u costs.
func (p *tbPrices) cost(u ai.Usage) *big.Rat {
	q := p.at(u.AllInput())
	return tbSum(tbTimes(u.Input, q.in), tbTimes(u.CacheRead, q.read), tbTimes(u.CacheWrite, q.write),
		tbTimes(u.ExtendedCacheWrite, q.extended), tbTimes(u.Output, q.out))
}

// reserve is R for e input and c output tokens.
func (p *tbPrices) reserve(e, c int64) *big.Rat {
	q := p
	if p.long != nil && 11*e > 10*p.above {
		q = p.long
	}
	return tbSum(tbTimes(e, q.dearest()), tbTimes(c, q.out))
}

// tbTimes returns n × p.
func tbTimes(n int64, p *big.Rat) *big.Rat { return new(big.Rat).Mul(new(big.Rat).SetInt64(n), p) }

// tbSum returns the sum of xs.
func tbSum(xs ...*big.Rat) *big.Rat {
	sum := new(big.Rat)
	for _, x := range xs {
		sum.Add(sum, x)
	}
	return sum
}

// tbMicros returns x in millionths, rounded up.
func tbMicros(x *big.Rat) int64 {
	m := new(big.Rat).Mul(x, big.NewRat(1_000_000, 1))
	n, rest := new(big.Int).QuoRem(m.Num(), m.Denom(), new(big.Int))
	if rest.Sign() > 0 {
		n.Add(n, big.NewInt(1))
	}
	return n.Int64()
}

// tbCandidate is one candidate of an AIModel: what its AIProvider authors,
// and how the provider behaves.
type tbCandidate struct {
	prices *price.Model
	ref    *tbPrices
	// counts is how many tokens the provider counts for a thousand of
	// o200k_base, whatever tokenEstimate says.
	counts int64
	// reasons is true for a provider whose reasoning comes on top of the
	// cap, as gemini's does.
	reasons bool
}

// tbModel is an AIModel.
type tbModel struct {
	candidates []*tbCandidate
	// ratio is the largest tokenEstimate among the candidates.
	ratio estimate.Ratio
	// maxInput, maxOutput and maxAttempts are its limits, maxInput 0 when
	// unset.
	maxInput, maxOutput int64
	maxAttempts         int
}

// tbPolicy is an ai.token-budget Policy.
type tbPolicy struct {
	// key returns the value a request's counters belong to: consumer.name,
	// or that of config.key.
	key func(req *tbRequest) string
	// limits are its counters and their budgets, units their units.
	limits []statestore.BudgetLimit
	units  []string
}

// tbStep is one call of an AIModel: a request's only one, or a step of an
// aggregate.
type tbStep struct {
	model *tbModel
	// e and c are the step's E and C, cost its R in currency and ref the
	// same in plain fractions.
	e, c int64
	cost price.Cost
	ref  *big.Rat
	// text and media are what the step's request holds: tokens of
	// o200k_base, those a transform added included, and the tokens the
	// provider counts for its media.
	text, media int64
}

// tbAttempt is one attempt of a step.
type tbAttempt struct {
	at      *tbCandidate
	outcome ai.Outcome
	// used is what the provider counted, read what of it the Node had read
	// when the attempt ended.
	used, read ai.Usage
}

// tbRequest is one request, and what it came to.
type tbRequest struct {
	consumer, team string
	steps          []*tbStep
	calls          []*statestore.Call // one per Policy, in chain order
	holds          []*tbHold
	// charge is what its settlements charge, spend what its providers used,
	// and allowance by how much the bound lets either pass its R.
	charge, spend, allowance tbAmounts
	// lost says that an attempt ended without its usage.
	lost bool
}

// tbState is what became of a reservation.
type tbState uint8

const (
	// tbWaiting: held at R until its settlement arrives.
	tbWaiting tbState = iota
	// tbSettled: charged what the request came to.
	tbSettled
	// tbLeft: held at R for good, its settlement lost or late.
	tbLeft
	// tbNever: not made, though the Node cannot know.
	tbNever
)

// tbHold is one Policy's reservation of a request.
type tbHold struct {
	req    *tbRequest
	policy int
	budget *statestore.Budget
	// until is when the State Store forgets the reservation.
	until time.Time
	state tbState
}

// tbCounter names one counter: limit i of a Policy, for one key, in the
// window that starts at start.
type tbCounter struct {
	policy, limit int
	key           string
	start         time.Time
}

// tbLedger is what one counter has to hold.
type tbLedger struct {
	budget int64
	unit   string
	// closes is the end of the window, gone when its counter expires.
	closes, gone time.Time
	holds        []tbShare
	// underWay are the reservations that waited for their settlement when
	// the counter last admitted something, that one included.
	underWay map[*tbHold]bool
}

// tbShare is the part of a reservation that one counter holds.
type tbShare struct {
	*tbHold
	amount int64
}

// charged returns what the counter holds for s.
func (s tbShare) charged(unit string) int64 {
	if s.state == tbSettled {
		return s.req.charge.of(unit)
	}
	return s.amount
}

// used returns what the counter has to hold.
func (l *tbLedger) used() int64 {
	var n int64
	for _, s := range l.holds {
		n += s.charged(l.unit)
	}
	return n
}

// tbClock is a clock some way ahead of another.
type tbClock struct {
	clock.Clock
	ahead atomic.Int64
}

// Now implements clock.Clock.
func (c *tbClock) Now() time.Time { return c.Clock.Now().Add(time.Duration(c.ahead.Load())) }

// tbFault is what becomes of a reservation's round trip.
type tbFault uint8

const (
	tbNoFault tbFault = iota
	// tbRefused: the call fails and the script never runs (RZ-STS-002).
	tbRefused
	// tbReplyLost: the script runs, and the Node waits for its reply until
	// the timeout (RZ-STS-001).
	tbReplyLost
	// tbOvertaken: the Node gives up, and its release arrives before the
	// script runs (RZ-STS-001).
	tbOvertaken
)

// tbWorld is a Route with its budgets, the providers behind it and the
// requests on their way.
type tbWorld struct {
	t testing.TB
	r *rand.Rand
	// clk is the time, server the State Store's clock, which reads counters
	// of windows that closed, and node that of the Node.
	clk          *clocktest.Fake
	server, node *tbClock
	store        statestore.Driver
	est          *estimate.Estimator

	policies []tbPolicy
	models   []*tbModel
	// play returns the attempts of one step of a request.
	play func(s *tbStep) []tbAttempt

	open    []*tbRequest // admitted, not ended
	queue   []*tbHold    // ended, not settled
	order   []tbCounter  // the keys of ledgers, oldest first
	ledgers map[tbCounter]*tbLedger
	fault   tbFault // of the next reservation
	ids     uint64
	saw     map[string]bool
}

// sharedEstimator loads the encoding once per test binary. Its clock stands
// still, so no estimate runs out of its CPU budget.
var sharedEstimator = sync.OnceValues(func() (*estimate.Estimator, error) { return estimate.New(clocktest.New(epoch())) })

// runTokenBudgets runs one input and returns what it came across; broken,
// when not nil, takes the place of the driver it gets.
func runTokenBudgets(t testing.TB, in tbSeed, broken func(statestore.Driver) statestore.Driver) map[string]bool {
	t.Helper()
	w := &tbWorld{
		t: t, r: newRand(in.seed), clk: clocktest.New(epoch().Add(20*time.Minute + 7*time.Second)),
		ledgers: map[tbCounter]*tbLedger{}, saw: map[string]bool{},
	}
	w.server = &tbClock{Clock: w.clk}
	w.node = &tbClock{Clock: w.server}
	var err error
	if w.est, err = sharedEstimator(); err != nil {
		t.Fatal(err)
	}
	// The sweeper never runs: it would take what count reads a closed window
	// with for expired.
	never := 100 * 365 * 24 * time.Hour
	mem, err := memory.New(t.Context(), statestore.Config{}, statestore.Deps{Clock: w.node}, memory.Options{ServerClock: w.server, SweepInterval: never})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := mem.Close(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	w.store = mem
	if broken != nil {
		w.store = broken(mem)
	}
	if in.scenario%numTBScenarios == tbStreams {
		w.streams(in.events)
	} else {
		w.history(in.events)
	}
	return w.saw
}

// note records what the input came across.
func (w *tbWorld) note(when bool, what string) {
	if when {
		w.saw[what] = true
	}
}

// history runs events on a random Route.
func (w *tbWorld) history(events []byte) {
	w.t.Helper()
	// Half a window of clock skew is the most the shortest window bears.
	w.node.ahead.Store((w.r.Int64N(59) - 29) * int64(time.Second))
	for range 1 + w.r.IntN(3) {
		w.models = append(w.models, w.model())
	}
	for i := range 1 + w.r.IntN(3) {
		w.policies = append(w.policies, w.policy(i))
	}
	w.play = w.attempts
	for _, b := range events {
		w.event(b)
		w.check()
	}
	w.finish()
	w.whole()
}

// event runs one step of a history.
func (w *tbWorld) event(b byte) {
	w.t.Helper()
	switch n := b % 16; {
	case n < 6:
		w.arrive()
	case n < 10:
		if len(w.open) > 0 {
			w.end(w.r.IntN(len(w.open)))
		}
	case n < 12:
		w.settleOne()
	case n == 12:
		for len(w.queue) > 0 {
			w.settleOne()
		}
	case n == 13:
		if len(w.queue) == 0 {
			return
		}
		i := w.r.IntN(len(w.queue))
		h := w.queue[i]
		w.queue = slices.Delete(w.queue, i, i+1)
		if w.r.IntN(2) == 0 {
			// The reply was lost, and the settlement is sent again.
			w.settle(h)
			w.settle(h)
			w.saw["a settlement sent twice"] = true
			return
		}
		if h.state == tbWaiting {
			h.state = tbLeft
			w.saw["a lost settlement"] = true
		}
	case n == 14:
		most := pick(w.r, []time.Duration{20 * time.Second, 3 * time.Minute, 2 * time.Hour, 30 * time.Hour, 40 * 24 * time.Hour})
		w.clk.Advance(time.Duration(1+w.r.Int64N(most.Milliseconds())) * time.Millisecond)
	default:
		w.fault = pick(w.r, []tbFault{tbRefused, tbReplyLost, tbReplyLost, tbOvertaken})
	}
}

// streams runs the scenario of SM-10: a budget of 1,000,000 tokens and 200
// concurrent streams of 2,000-token prompts with max_tokens = 4,096, whose
// provider counts 2% more prompt tokens than the Node and drops the usage of
// every twentieth. Each event ends a stream, and another takes its place.
func (w *tbWorld) streams(events []byte) {
	w.t.Helper()
	const budget, streams, prompt, maxTokens = 1_000_000, 200, 2_000, 4_096
	provider := &tbCandidate{counts: 1_020}
	provider.prices, provider.ref = w.prices(v1alpha1.ModelPrice{Model: "m", InputPerMillionTokens: new(v1alpha1.Decimal("3.000")), OutputPerMillionTokens: new(v1alpha1.Decimal("15.000"))})
	w.models = []*tbModel{{candidates: []*tbCandidate{provider}, ratio: estimate.One, maxOutput: maxTokens, maxAttempts: 1}}
	w.policies = []tbPolicy{{
		key:   func(*tbRequest) string { return "team" },
		units: []string{tbTokens},
		limits: []statestore.BudgetLimit{{
			BudgetCounter: statestore.BudgetCounter{Policy: "tb-0", Unit: tbTokens, Window: 24 * time.Hour}, Limit: budget,
		}},
	}}
	text := []byte(strings.TrimSpace(strings.Repeat("hello ", prompt)))
	if n := w.est.Count(text); n != prompt {
		w.t.Fatalf("the prompt has %d tokens, want %d", n, prompt)
	}
	share := int64(256) // of 256 parts of the cap
	ended := 0
	w.play = func(s *tbStep) []tbAttempt {
		a := tbAttempt{at: provider, outcome: ai.OutcomeReported}
		a.used = ai.Usage{Input: s.text * provider.counts / 1000, Output: s.c * share / 256}
		a.read = a.used
		if ended++; ended%20 == 0 {
			a.outcome, a.read = ai.OutcomeUsageLost, ai.Usage{}
		}
		return []tbAttempt{a}
	}
	begin := func() {
		req := &tbRequest{consumer: "acme", steps: []*tbStep{{model: w.models[0], c: maxTokens}}}
		w.send(req, []tbPart{{text: text}})
	}
	for range streams {
		begin()
	}
	if want := budget / (prompt + maxTokens); len(w.open) != want {
		w.t.Fatalf("SM-10: %d of %d streams admitted at once, want %d", len(w.open), streams, want)
	}
	w.check()
	for _, b := range events {
		if len(w.open) == 0 {
			break
		}
		share = int64(b) + 1
		w.end(w.r.IntN(len(w.open)))
		w.settleOne()
		begin()
		w.check()
	}
	share = 256
	w.finish()

	l := w.ledgers[w.order[0]]
	var spend, missed int64
	for _, s := range l.holds {
		spend += s.req.spend.tokens
		missed += s.req.allowance.tokens
	}
	for what, over := range map[string]int64{"charged": l.used() - budget, "used": spend - budget} {
		if over > missed || over > budget/100 {
			w.t.Fatalf("SM-10: %d tokens %s beyond the budget, want at most the estimate errors, %d, and 1%% of it, %d", over, what, missed, budget/100)
		}
	}
	w.whole()
}

// finish ends every request and settles what is left to settle.
func (w *tbWorld) finish() {
	w.t.Helper()
	for len(w.open) > 0 {
		w.end(0)
	}
	for len(w.queue) > 0 {
		w.settleOne()
	}
	w.check()
}

// whole checks that once every window of the history is over, each budget
// is whole again: a request may reserve all of it.
func (w *tbWorld) whole() {
	w.t.Helper()
	w.clk.Advance(70 * 24 * time.Hour)
	w.check()
	for i, p := range w.policies {
		req := &tbRequest{consumer: "acme", team: "search"}
		c := w.call(p, req)
		for j := range c.Budget.Limits {
			c.Budget.Limits[j].Amount = c.Budget.Limits[j].Limit
		}
		script := []*statestore.Call{c}
		if w.take(script, script); w.judge(req, i, script) == nil {
			w.t.Fatalf("Policy %d: something is left of the windows before: %+v", i, c.Budget)
		}
	}
}

// model draws an AIModel of one to three candidates.
func (w *tbWorld) model() *tbModel {
	w.t.Helper()
	m := &tbModel{maxOutput: 16 + w.r.Int64N(500), maxAttempts: 1 + w.r.IntN(3)}
	if w.r.IntN(3) == 0 {
		m.maxInput = 60 + w.r.Int64N(2000)
	}
	for range 1 + w.r.IntN(3) {
		c := &tbCandidate{counts: 700 + w.r.Int64N(700), reasons: w.r.IntN(3) == 0}
		in := w.r.Int64N(8) * 700
		out := in * (1 + w.r.Int64N(6))
		p := v1alpha1.ModelPrice{Model: "m", InputPerMillionTokens: tbDecimal(in), OutputPerMillionTokens: tbDecimal(out)}
		if w.r.IntN(2) == 0 {
			p.CachedInputPerMillionTokens = tbDecimal(in / 10)
		}
		if w.r.IntN(2) == 0 {
			p.CacheWriteInputPerMillionTokens = tbDecimal(in * 5 / 4)
		}
		if w.r.IntN(3) == 0 {
			p.ExtendedCacheWriteInputPerMillionTokens = tbDecimal(in * 2)
		}
		if w.r.IntN(2) == 0 {
			// A long prompt never costs less, at any provider.
			p.LongPrompt = &v1alpha1.LongPromptPrice{AboveTokens: 20 + w.r.Int64N(150), InputPerMillionTokens: *tbDecimal(in * 2), OutputPerMillionTokens: *tbDecimal(out * 3 / 2)}
			if w.r.IntN(2) == 0 {
				p.LongPrompt.CacheWriteInputPerMillionTokens = tbDecimal(in * 5 / 2)
			}
		}
		c.prices, c.ref = w.prices(p)
		authored := pick(w.r, []v1alpha1.Decimal{"0.9", "1.0", "1.15", "1.3"})
		ratio, err := estimate.RatioOf(&v1alpha1.TokenEstimate{Models: []v1alpha1.ModelTokenEstimate{{Model: "m", Ratio: authored}}}, "m")
		if err != nil {
			w.t.Fatal(err)
		}
		m.ratio = max(m.ratio, ratio)
		m.candidates = append(m.candidates, c)
	}
	return m
}

// tbDecimal returns thousandths as an authored price.
func tbDecimal(thousandths int64) *v1alpha1.Decimal {
	return new(v1alpha1.Decimal(fmt.Sprintf("%d.%03d", thousandths/1000, thousandths%1000)))
}

// prices reads the prices of a model with internal/ai/price and in plain
// fractions.
func (w *tbWorld) prices(p v1alpha1.ModelPrice) (*price.Model, *tbPrices) {
	w.t.Helper()
	table, err := price.NewTable(&v1alpha1.Pricing{Currency: tbCurrency, Version: "2026-10", Models: []v1alpha1.ModelPrice{p}})
	if err != nil {
		w.t.Fatal(err)
	}
	m, ok := table.Model(p.Model)
	if !ok || !m.Complete() {
		w.t.Fatalf("no complete prices of %+v", p)
	}
	perToken := func(d, otherwise *v1alpha1.Decimal) *big.Rat {
		if d == nil {
			d = otherwise
		}
		x, ok := new(big.Rat).SetString(string(*d))
		if !ok {
			w.t.Fatalf("price %q", *d)
		}
		return x.Quo(x, big.NewRat(1_000_000, 1))
	}
	tier := func(in, out, read, write, extended *v1alpha1.Decimal) *tbPrices {
		if write == nil {
			write = in
		}
		return &tbPrices{in: perToken(in, nil), out: perToken(out, nil), read: perToken(read, in), write: perToken(write, in), extended: perToken(extended, write)}
	}
	ref := tier(p.InputPerMillionTokens, p.OutputPerMillionTokens, p.CachedInputPerMillionTokens, p.CacheWriteInputPerMillionTokens, p.ExtendedCacheWriteInputPerMillionTokens)
	if l := p.LongPrompt; l != nil {
		ref.above = l.AboveTokens
		ref.long = tier(&l.InputPerMillionTokens, &l.OutputPerMillionTokens, l.CachedInputPerMillionTokens, l.CacheWriteInputPerMillionTokens, l.ExtendedCacheWriteInputPerMillionTokens)
	}
	return m, ref
}

// policy draws the i-th ai.token-budget Policy of the Route: a Consumer
// quota, or one to three entries of config.limits for each team, for each
// Consumer, or for all requests together.
func (w *tbWorld) policy(i int) tbPolicy {
	w.t.Helper()
	byConsumer := func(req *tbRequest) string { return req.consumer }
	budget := func(unit string) int64 {
		if unit == tbTokens {
			return 300 + w.r.Int64N(5000)
		}
		n, err := price.Amount(v1alpha1.Decimal(fmt.Sprintf("0.%06d", 500+w.r.Int64N(40_000))))
		if err != nil {
			w.t.Fatal(err)
		}
		return int64(n)
	}
	counters := []statestore.BudgetCounter{{Window: time.Minute}, {Window: time.Hour}, {Window: 24 * time.Hour}, {Month: true}}
	unit := func() string { return pick(w.r, []string{tbTokens, tbCurrency}) }
	if w.r.IntN(2) == 0 {
		w.saw["a budget by Consumer quota"] = true
		c, u := pick(w.r, counters), unit()
		c.Quota = fmt.Sprintf("plan-%d", i)
		return tbPolicy{key: byConsumer, units: []string{u}, limits: []statestore.BudgetLimit{{BudgetCounter: c, Limit: budget(u)}}}
	}
	w.saw["a budget by config.limits"] = true
	p := tbPolicy{key: pick(w.r, []func(*tbRequest) string{
		byConsumer,
		func(req *tbRequest) string { return req.team },
		func(*tbRequest) string { return "" },
	})}
	for _, n := range w.r.Perm(len(counters))[:1+w.r.IntN(3)] {
		c, u := counters[n], unit()
		c.Policy, c.Unit = fmt.Sprintf("tb-%d", i), u
		p.units = append(p.units, u)
		p.limits = append(p.limits, statestore.BudgetLimit{BudgetCounter: c, Limit: budget(u)})
	}
	return p
}

// tbPart is one part of a prompt: text, or without any, inline media that
// the provider counts as media tokens.
type tbPart struct {
	text  []byte
	media int64
}

// arrive sends a random request: one model with an optional cap of the
// client's, or an aggregate of two or three steps, each of which may add
// text of its own.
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
	req := &tbRequest{consumer: pick(w.r, []string{"acme", "globex"}), team: pick(w.r, []string{"search", "support"})}
	steps := 1
	if w.r.IntN(4) == 0 {
		steps = 2 + w.r.IntN(2)
		w.saw["an aggregate"] = true
	}
	for range steps {
		s := &tbStep{model: pick(w.r, w.models)}
		s.c = s.model.maxOutput
		if w.r.IntN(2) == 0 {
			s.c = min(s.c, 1+w.r.Int64N(600))
		}
		if steps > 1 && w.r.IntN(3) == 0 {
			s.text = w.est.Count(text(10))
		}
		req.steps = append(req.steps, s)
	}
	w.send(req, parts)
}

// send estimates a request of parts, reserves for it and, unless a budget
// denies it, lets it go on.
func (w *tbWorld) send(req *tbRequest, parts []tbPart) {
	w.t.Helper()
	in := w.est.Input(estimate.InputOptions{})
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
		text += w.est.Count(p.text)
	}
	var r tbAmounts
	var cost price.Cost
	ref := new(big.Rat)
	for _, s := range req.steps {
		s.text, s.media = s.text+text, media
		var err error
		if s.e, err = in.TokensAt(estimate.InputOptions{Ratio: s.model.ratio, MaxTokens: s.model.maxInput, Budgeted: true}); err != nil {
			w.saw["an input over limits.maxInputTokens"] = true
			return
		}
		one := int64(estimate.One)
		if want := (text*int64(s.model.ratio)+one-1)/one + 1500*inline; s.e != want {
			w.t.Fatalf("E is %d, want %d: %d tokens at the ratio %d, and %d parts of media", s.e, want, text, s.model.ratio, inline)
		}
		models := make([]*price.Model, len(s.model.candidates))
		s.ref = new(big.Rat)
		for i, c := range s.model.candidates {
			models[i] = c.prices
			if x := c.ref.reserve(s.e, s.c); x.Cmp(s.ref) > 0 {
				s.ref = x
			}
		}
		s.cost = price.Dearest(models, s.e, s.c)
		r.tokens += s.e + s.c
		cost = cost.Add(s.cost)
		ref.Add(ref, s.ref)
	}
	r.micros = int64(cost.Micros())
	if want := tbMicros(ref); r.micros != want {
		w.t.Fatalf("R is %d millionths, want %d: the dearest candidate of every step, together", r.micros, want)
	}
	for _, p := range w.policies {
		c := w.call(p, req)
		for i := range c.Budget.Limits {
			c.Budget.Limits[i].Amount = r.of(p.units[i])
		}
		req.calls = append(req.calls, c)
	}
	if w.reserve(req) {
		w.open = append(w.open, req)
		return
	}
	// onLog releases what the State Store holds, or may hold, of a request
	// that goes no further.
	w.queue = append(w.queue, req.holds...)
}

// call returns the call of a Policy for a request, its amounts still 0.
func (w *tbWorld) call(p tbPolicy, req *tbRequest) *statestore.Call {
	w.ids++
	b := statestore.Budget{Digest: statestore.DigestOf(p.key(req)), Limits: slices.Clone(p.limits)}
	binary.BigEndian.PutUint64(b.ID[:], w.ids)
	return &statestore.Call{Kind: statestore.OpBudget, Timeout: 50 * time.Millisecond, Budget: b}
}

// tbScript returns how many of calls run in the first script: those that
// follow each other with one hash tag.
func tbScript(calls []*statestore.Call) int {
	n := 1
	for n < len(calls) && calls[n].Budget.Digest == calls[0].Budget.Digest {
		n++
	}
	return n
}

// reserve sends the budgets of a request under failureMode closed, as the
// Filter does, and reports whether every one was reserved.
func (w *tbWorld) reserve(req *tbRequest) bool {
	w.t.Helper()
	for first := 0; first < len(req.calls); {
		script := req.calls[first : first+tbScript(req.calls[first:])]
		fault := w.fault
		w.fault = tbNoFault
		if !w.script(req, first, script, req.calls[first:], fault) {
			w.note(first > 0, "a release after a later denial")
			return false
		}
		first += len(script)
	}
	return true
}

// script sends one script, the first of rest, whose round trip ends as
// fault says, and judges it.
func (w *tbWorld) script(req *tbRequest, first int, script, rest []*statestore.Call, fault tbFault) bool {
	w.t.Helper()
	// fail answers as a driver does whose round trip failed: offered is set
	// when the State Store may hold the reservations.
	fail := func(err *statestore.Error, offered time.Time) {
		for _, c := range script {
			c.Budget.Reset()
			c.Done, c.Err, c.Budget.Offered = false, err, offered
		}
	}
	sent := time.UnixMilli(w.node.Now().UnixMilli()).UTC()
	switch fault {
	case tbRefused:
		w.saw["a call that never ran"] = true
		fail(statestore.ErrFailed, time.Time{})
		return false
	case tbOvertaken:
		// The release finds nothing. Then the script runs, and what it
		// reserves stays.
		w.saw["a release that came first"] = true
		fail(statestore.ErrTimeout, sent)
		for i, c := range script {
			w.settle(&tbHold{req: req, policy: first + i, budget: &c.Budget, state: tbNever})
		}
		w.take(script, script)
		for _, h := range w.judge(req, first, script) {
			h.state = tbLeft
		}
		return false
	default:
	}
	w.take(script, rest)
	held := w.judge(req, first, script)
	if fault == tbReplyLost {
		fail(statestore.ErrTimeout, sent)
		w.note(len(held) > 0, "a reservation whose reply was lost")
		if held == nil {
			for i, c := range script {
				held = append(held, &tbHold{req: req, policy: first + i, budget: &c.Budget, state: tbNever})
			}
		}
		req.holds = append(req.holds, held...)
		return false
	}
	req.holds = append(req.holds, held...)
	return held != nil
}

// take runs the first script of rest, which has to be script.
func (w *tbWorld) take(script, rest []*statestore.Call) {
	w.t.Helper()
	if n := w.store.Consume(w.t.Context(), nil, rest); n != len(script) {
		w.t.Fatalf("one script took %d budgets, want the %d that share a hash tag", n, len(script))
	}
}

// judge holds the answers of one script against the ledgers, enters what it
// reserved, and returns those reservations, nil when a budget denied it.
func (w *tbWorld) judge(req *tbRequest, first int, script []*statestore.Call) []*tbHold {
	w.t.Helper()
	now := w.clk.Now()
	denied, by := -1, -1
	var closes time.Time
	for i, c := range script {
		for j := range c.Budget.Limits {
			l := w.ledger(first+i, j, c.Budget.Digest, req, now)
			amount := c.Budget.Limits[j].Amount
			if amount == 0 || l.used()+amount <= l.budget {
				continue
			}
			if by < 0 || l.closes.After(closes) {
				denied, by, closes = i, j, l.closes
			}
		}
		if denied >= 0 {
			break
		}
	}
	for i, c := range script {
		b := &c.Budget
		switch {
		case denied >= 0 && i > denied:
			if c.Done || c.Err != nil || b.Allowed || b.Reserved {
				w.t.Fatalf("Policy %d, after a denial in its script: done %v, %v, %+v", first+i, c.Done, c.Err, *b)
			}
			continue
		case i == denied:
			if b.Allowed || b.Reserved || b.Denied != by || b.RetryAfter != closes.Sub(now) {
				w.t.Fatalf("Policy %d: %+v, want a denial by limit %d until %v", first+i, *b, by, closes)
			}
		case !b.Allowed || b.Denied != -1 || b.Reserved != (denied < 0):
			w.t.Fatalf("Policy %d: %+v, want allowed and reserved %v", first+i, *b, denied < 0)
		}
		if !c.Done || c.Err != nil {
			w.t.Fatalf("Policy %d: done %v, %v, want an answer", first+i, c.Done, c.Err)
		}
		for j := range b.Limits {
			l, got := w.ledger(first+i, j, b.Digest, req, now), &b.Limits[j]
			want := l.used()
			if b.Reserved {
				want += got.Amount
			}
			if got.Used != want || !got.WindowEnd.Equal(l.closes) {
				w.t.Fatalf("Policy %d, limit %d: %d used in the window to %v, want %d to %v", first+i, j, got.Used, got.WindowEnd, want, l.closes)
			}
		}
	}
	if denied >= 0 {
		w.saw["a denial"] = true
		w.note(denied > 0, "a denial that kept the whole script")
		return nil
	}
	held := make([]*tbHold, len(script))
	for i, c := range script {
		h := &tbHold{req: req, policy: first + i, budget: &c.Budget}
		for j := range c.Budget.Limits {
			l := w.ledger(first+i, j, c.Budget.Digest, req, now)
			s := tbShare{h, c.Budget.Limits[j].Amount}
			if s.amount > 0 {
				clear(l.underWay)
				for _, o := range l.holds {
					if o.state == tbWaiting {
						l.underWay[o.tbHold] = true
					}
				}
			}
			l.holds = append(l.holds, s)
			l.underWay[h] = true
			if l.gone.After(h.until) {
				h.until = l.gone
			}
		}
		if most := now.Add(statestore.ReservationTTL); h.until.After(most) {
			h.until = most
		}
		held[i] = h
	}
	return held
}

// ledger returns the ledger of the window that holds now.
func (w *tbWorld) ledger(policy, limit int, d statestore.Digest, req *tbRequest, now time.Time) *tbLedger {
	w.t.Helper()
	p := w.policies[policy]
	key := p.key(req)
	if statestore.DigestOf(key) != d {
		w.t.Fatalf("Policy %d: the digest is not that of %q", policy, key)
	}
	start, end := tbWindow(p.limits[limit].BudgetCounter, now)
	k := tbCounter{policy, limit, key, start}
	l, ok := w.ledgers[k]
	if !ok {
		l = &tbLedger{
			budget: p.limits[limit].Limit, unit: p.units[limit],
			closes: end, gone: end.Add(end.Sub(start)), underWay: map[*tbHold]bool{},
		}
		w.ledgers[k] = l
		w.order = append(w.order, k)
	}
	return l
}

// tbWindow returns the window of c that holds now: a UTC calendar month, or
// one aligned to the Unix epoch.
func tbWindow(c statestore.BudgetCounter, now time.Time) (start, end time.Time) {
	if c.Month {
		start = time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 1, 0)
	}
	ms := now.UnixMilli()
	start = time.UnixMilli(ms - ms%c.Window.Milliseconds()).UTC()
	return start, start.Add(c.Window)
}

// attempts draws the attempts of one step: at most limits.maxAttempts, and
// none when its when, a guardrail or a cache answered before any was sent.
func (w *tbWorld) attempts(s *tbStep) []tbAttempt {
	n := w.r.IntN(s.model.maxAttempts + 1)
	w.note(n > 1, "a second attempt")
	out := make([]tbAttempt, 0, n)
	for range n {
		a := tbAttempt{at: pick(w.r, s.model.candidates)}
		input := (s.text*a.at.counts+999)/1000 + s.media
		u := ai.Usage{Output: w.r.Int64N(s.c + 1)}
		if w.r.IntN(3) == 0 {
			u.Output = s.c
		}
		if a.at.reasons && w.r.IntN(2) == 0 {
			u.Reasoning = w.r.Int64N(2*s.c + 1)
			u.Output += u.Reasoning
		}
		u.Input = w.r.Int64N(input + 1)
		u.CacheRead = w.r.Int64N(input - u.Input + 1)
		u.CacheWrite = w.r.Int64N(input - u.Input - u.CacheRead + 1)
		u.ExtendedCacheWrite = input - u.Input - u.CacheRead - u.CacheWrite
		a.outcome, a.used, a.read = ai.OutcomeReported, u, u
		switch w.r.IntN(6) {
		case 0:
			a.outcome, a.used, a.read = ai.OutcomeUnserved, ai.Usage{}, ai.Usage{}
			w.saw["an unserved attempt"] = true
		case 1:
			// What the Node read before the attempt ended: nothing, the
			// input alone, or some of the output too.
			a.outcome = ai.OutcomeUsageLost
			a.read.Output = w.r.Int64N(u.Output + 1)
			a.read.Reasoning = min(a.read.Reasoning, a.read.Output)
			if w.r.IntN(3) == 0 {
				a.read = ai.Usage{}
			}
			w.saw["a lost usage"] = true
			w.note(a.read.Tokens() > s.e+s.c, "a partial usage above R")
		}
		out = append(out, a)
	}
	return out
}

// end plays the attempts of the i-th open request, works out what it is
// charged, and queues its settlements.
func (w *tbWorld) end(i int) {
	w.t.Helper()
	req := w.open[i]
	w.open = slices.Delete(w.open, i, i+1)
	var cost price.Cost
	charge, spend, allowance := new(big.Rat), new(big.Rat), new(big.Rat)
	var tokens int64
	for _, s := range req.steps {
		r := s.e + s.c
		for k, a := range w.play(s) {
			// As the Filter settles it.
			tokens += a.outcome.Charge(r, a.read.Tokens())
			paid, _ := a.at.prices.Cost(a.read, false)
			cost = cost.Add(price.Charge(a.outcome, s.cost, paid))
			// As the design has it: the usage that was reported, R or more
			// where it was lost, and nothing for an attempt not served.
			switch a.outcome {
			case ai.OutcomeReported:
				req.charge.tokens += a.read.Tokens()
				charge.Add(charge, a.at.ref.cost(a.read))
			case ai.OutcomeUsageLost:
				req.lost = true
				req.charge.tokens += max(r, a.read.Tokens())
				partial := a.at.ref.cost(a.read)
				if partial.Cmp(s.ref) < 0 {
					partial = s.ref
				}
				charge.Add(charge, partial)
			default:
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
			w.note(a.outcome != ai.OutcomeUnserved && input < s.e, "an input below its estimate")
			if input > s.e {
				w.saw["an input above its estimate"] = true
				req.allowance.tokens += input - s.e
				if x := tbSum(tbTimes(input, q.dearest()), tbTimes(s.c, q.out)); x.Cmp(s.ref) > 0 {
					allowance.Add(allowance, x.Sub(x, s.ref))
				}
			}
			if above := a.used.Output - s.c; above > 0 {
				w.saw["reasoning above the cap"] = true
				req.allowance.tokens += above
				allowance.Add(allowance, tbTimes(above, q.out))
			}
		}
	}
	req.charge.micros, req.spend.micros, req.allowance.micros = tbMicros(charge), tbMicros(spend), tbMicros(allowance)
	if got := (tbAmounts{tokens, int64(cost.Micros())}); got != req.charge {
		w.t.Fatalf("the request is charged %+v, want %+v: the sum over its attempts", got, req.charge)
	}
	w.queue = append(w.queue, req.holds...)
}

// settleOne settles a queued reservation, not always the oldest.
func (w *tbWorld) settleOne() {
	w.t.Helper()
	if len(w.queue) == 0 {
		return
	}
	i := w.r.IntN(min(len(w.queue), 4))
	h := w.queue[i]
	w.queue = slices.Delete(w.queue, i, i+1)
	w.settle(h)
}

// settle sends the settlement of a reservation, which has to apply once,
// and only while the State Store still knows the reservation.
func (w *tbWorld) settle(h *tbHold) {
	w.t.Helper()
	units := w.policies[h.policy].units
	st := &statestore.Write{Kind: statestore.OpSettle, Timeout: time.Second, Settle: h.budget.Settle(func(i int) int64 {
		return h.req.charge.of(units[i])
	})}
	w.store.Write(w.t.Context(), []*statestore.Write{st})
	now := w.clk.Now()
	applies := h.state == tbWaiting && !now.After(h.until)
	if st.Err != nil || st.Applied != applies {
		w.t.Fatalf("Policy %d: the settlement of a reservation in state %d: applied %v, %v; want applied %v", h.policy, h.state, st.Applied, st.Err, applies)
	}
	if h.state != tbWaiting {
		return
	}
	h.state = tbSettled
	if !applies {
		h.state = tbLeft
		w.saw["a settlement after its reservation expired"] = true
	}
	for i := range h.budget.Limits {
		if end := h.budget.Limits[i].WindowEnd; applies && !end.IsZero() && !now.Before(end) {
			w.saw["a settlement in a later window"] = true
		}
	}
}

// check holds every live counter against its ledger, and its overshoot
// against the bound.
func (w *tbWorld) check() {
	w.t.Helper()
	now, order := w.clk.Now(), w.order
	w.order = w.order[:0]
	for _, k := range order {
		l := w.ledgers[k]
		if now.After(l.gone) {
			w.saw["a window that rolled"] = true
			w.note(w.policies[k.policy].limits[k.limit].Month, "a month that rolled")
			delete(w.ledgers, k)
			continue
		}
		w.order = append(w.order, k)
		used := l.used()
		if got := w.count(k, l); got != used {
			w.t.Fatalf("Policy %d, limit %d, key %q, window of %v: the counter holds %d, want %d", k.policy, k.limit, k.key, k.start, got, used)
		}
		// What the requests may pass their R by: those under way whose charge
		// the counter has, all of them, and those whose providers used more
		// than the Node knows.
		var spend, settled, all int64
		for _, s := range l.holds {
			spend += s.req.spend.of(l.unit)
			allowance := s.req.allowance.of(l.unit)
			if l.underWay[s.tbHold] && s.state == tbSettled {
				settled += allowance
			}
			if l.underWay[s.tbHold] || s.state == tbLeft || s.req.lost {
				all += allowance
			}
		}
		if over := used - l.budget; over > 0 {
			w.saw["an overshoot in "+map[bool]string{true: "tokens", false: "currency"}[l.unit == tbTokens]] = true
			if over > settled {
				w.t.Fatalf("Policy %d, limit %d, key %q: %d %s beyond the budget of %d, want at most the %d that the requests under way at the last admission may add",
					k.policy, k.limit, k.key, over, l.unit, l.budget, settled)
			}
		}
		if over := spend - l.budget; over > all {
			w.t.Fatalf("Policy %d, limit %d, key %q: the providers used %d %s beyond the budget of %d, want at most %d", k.policy, k.limit, k.key, over, l.unit, l.budget, all)
		}
	}
}

// count reads a counter from the State Store. Every budget covers nothing,
// and the answer says what the window holds. For a window that closed the
// store's clock goes back to its start.
func (w *tbWorld) count(k tbCounter, l *tbLedger) int64 {
	w.t.Helper()
	if now := w.clk.Now(); !now.Before(l.closes) {
		w.server.ahead.Store(int64(k.start.Sub(now)))
		defer w.server.ahead.Store(0)
	}
	w.ids++
	c := &statestore.Call{Kind: statestore.OpBudget, Timeout: 50 * time.Millisecond, Budget: statestore.Budget{
		Digest: statestore.DigestOf(k.key),
		Limits: []statestore.BudgetLimit{{BudgetCounter: w.policies[k.policy].limits[k.limit].BudgetCounter}},
	}}
	binary.BigEndian.PutUint64(c.Budget.ID[:], w.ids)
	w.store.Consume(w.t.Context(), nil, []*statestore.Call{c})
	if !c.Budget.Reserved || !c.Budget.Limits[0].WindowStart.Equal(k.start) {
		w.t.Fatalf("reading a counter: %v, %+v", c.Err, c.Budget)
	}
	st := &statestore.Write{Kind: statestore.OpSettle, Timeout: time.Second, Settle: c.Budget.Release()}
	if w.store.Write(w.t.Context(), []*statestore.Write{st}); st.Err != nil || !st.Applied {
		w.t.Fatalf("releasing nothing: applied %v, %v", st.Applied, st.Err)
	}
	return c.Budget.Limits[0].Used
}
