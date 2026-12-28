// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/statestore"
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

// FuzzTokenBudget is the Token Budget row of the Required properties. A Route
// runs one to four ai.token-budget Policies, each by Consumer quota or by
// config.limits, in tokens and in currency, over windows and calendar months.
// Its Filters are those that the Factory builds, and the Filter Chain executor
// runs them on the exchanges of the Node, over the memory driver. The requests
// are under way at once, on a fake clock. Their estimates come from
// internal/ai/estimate, and their reservations and charges from the model calls
// (internal/ai/modelcall) with the prices of internal/ai/price.
//
// The simulation plays the rest. A request asks one model, or is an
// aggregate that asks several; each call makes up to limits.maxAttempts
// attempts at candidates that count more or fewer tokens than the estimate,
// lose their usage, report a part of it or reason beyond the cap, or gets its
// answer from the Semantic Cache. A later Policy refuses some of the requests.
// State Store calls fail before or after the script ran, under both values of
// failureMode; settlements come late, in a later window, twice or never.
//
// A model of its own says what every request gets, and ledgers what every
// counter holds (docs/architecture/06-ai-llm-gateway.md "Settlement", "Shared
// and currency budgets"):
//
//   - each request sends the reservations its Policies ask for, once for each
//     counter, the budgets that share a hash tag in one script and the others in
//     chain order up to the first that denies;
//   - R is reserved exactly when every counter of the script has it left,
//     for all its budgets or for none;
//   - every reservation that the State Store holds, or may hold, is settled
//     once: at the charge of the request when it ends or, after a lost reply, at
//     nothing and at once;
//   - a counter holds what each settled request was charged, the sum over
//     its attempts, and the R of every other one, so none goes below zero
//     and none keeps a reservation that was settled;
//   - it passes its budget by at most what the requests under way at the
//     last admission were charged above their R: for each the input its
//     estimate missed, attempts - 1 times R, the reasoning above its cap, and
//     what a stored completion used above R under chargeHits. What the
//     providers used passes it by no more than that and the same shares of the
//     requests whose usage or settlement was lost;
//   - on the scenario of SM-10 it is 1% of the budget or less.
func FuzzTokenBudget(f *testing.F) {
	for _, s := range tbSeeds() {
		f.Add(s.seed, s.scenario, s.events)
	}
	f.Fuzz(func(t *testing.T, seed uint64, scenario uint8, events []byte) {
		if len(events) > 2000 {
			events = events[:2000]
		}
		runTokenBudgets(t, tbSeed{seed: seed, scenario: scenario, events: events}, tbBroken{})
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
		for what := range runTokenBudgets(t, s, tbBroken{}) {
			saw[what] = true
		}
	}
	for _, what := range []string{
		"a budget by Consumer quota", "a budget by config.limits", "a Consumer without the quota", "a request without a Consumer",
		"a key that cannot be evaluated", "a Policy that its when leaves out", "a Policy that takes the decision of an earlier one",
		"a denial", "a denial that kept the whole script", "a second round trip", "a release after a later denial",
		"a request that a later Policy refuses", "an unmetered request", "a reservation of nothing",
		"a request for the model list", "an aggregate", "a second attempt", "a request without an attempt",
		"a lost usage", "a partial usage above R", "an unserved attempt", "an attempt that nobody ended", "a client that left",
		"a free hit", "a hit under chargeHits", "a hit under chargeHits that used more than R",
		"an input above its estimate", "an input below its estimate", "reasoning above the cap",
		"a longPrompt price", "a longPrompt price below the standard one",
		"a call that never ran", "a reservation whose reply was lost", "a release that came first",
		"a lost settlement", "a settlement that the queue drops", "a settlement sent twice",
		"a settlement in a later window", "a settlement after its reservation expired",
		"an overshoot in tokens", "an overshoot in currency", "a window that rolled", "a month that rolled",
		"an input over limits.maxInputTokens",
	} {
		if !saw[what] {
			t.Errorf("no seed came across %s", what)
		}
	}
}

// runTokenBudgets runs one input and returns what it came across. broken has the
// parts that take the place of those of the Node.
func runTokenBudgets(t testing.TB, in tbSeed, broken tbBroken) map[string]bool {
	t.Helper()
	w := newTBWorld(t, in.seed, broken)
	defer w.close()
	if in.scenario%numTBScenarios == tbStreams {
		w.streams(in.events)
	} else {
		w.history(in.events)
	}
	return w.saw
}

// history runs events on a random Route.
func (w *tbWorld) history(events []byte) {
	w.t.Helper()
	// Half a window of clock skew is the most the shortest window bears.
	w.node.ahead.Store((w.r.Int64N(59) - 29) * int64(time.Second))
	for i := range 1 + w.r.IntN(3) {
		w.models = append(w.models, w.model(i))
	}
	for i := range 1 + w.r.IntN(4) {
		w.policies = append(w.policies, w.policy(i))
	}
	w.play = w.attempts
	w.serve()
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
			// The reply was lost, and the queue sends the settlement again.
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
	case w.r.IntN(5) == 0:
		w.full = true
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
	model := w.modelOf(0, v1alpha1.AIModelLimits{MaxOutputTokens: new(int64(maxTokens)), MaxAttempts: new(int32(1))}, tbProvider{
		price:  v1alpha1.ModelPrice{Model: "m", InputPerMillionTokens: tbDecimal(3000), OutputPerMillionTokens: tbDecimal(15000)},
		counts: 1_020,
	})
	w.models = []*tbModel{model}
	w.policies = []*tbPolicy{{name: "tb-0", key: tbKeys()[0], budgets: []tbBudget{{
		counter: statestore.BudgetCounter{Policy: "tb-0", Unit: tbTokens, Window: 24 * time.Hour}, unit: tbTokens, limit: budget,
	}}}}
	text := []byte(strings.TrimSpace(strings.Repeat("hello ", prompt)))
	if n := w.est.Count(text); n != prompt {
		w.t.Fatalf("the prompt has %d tokens, want %d", n, prompt)
	}
	share := int64(256) // of 256 parts of the cap
	ended := 0
	w.play = func(s *tbStep) []tbAttempt {
		a := tbAttempt{at: model.candidates[0], ended: usage.SettlementReported}
		a.used = ai.Usage{Input: s.text * a.at.counts / 1000, Output: maxTokens * share / 256}
		a.read = a.used
		if ended++; ended%20 == 0 {
			a.ended, a.read = usage.SettlementNoneReported, ai.Usage{}
		}
		return []tbAttempt{a}
	}
	w.serve()
	begin := func() { w.send(&tbRequest{steps: []*tbStep{{model: model, most: maxTokens}}}, []tbPart{{text: text}}) }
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
	req := &tbRequest{consumer: w.consumers[0], team: "search"}
	quotas := map[string]bool{}
	for _, p := range w.policies {
		if quotas[p.quota] {
			continue // It is the budget of a Policy before.
		}
		quotas[p.quota] = p.quota != ""
		ask, code := w.ask(p, req)
		if code != "" {
			w.t.Fatalf("Policy %s answers a request of %s with %s", p.name, req.consumer.Name, code)
		}
		c := w.read(ask.key, ask.budgets...)
		for i := range c.Budget.Limits {
			c.Budget.Limits[i].Amount = c.Budget.Limits[i].Limit
		}
		script := []*statestore.Call{c}
		if w.take(nil, script, script); w.judge([]*tbHold{{req: req, ask: ask}}, script) > 0 {
			w.t.Fatalf("Policy %s: something is left of the windows before: %+v", p.name, c.Budget)
		}
	}
}
