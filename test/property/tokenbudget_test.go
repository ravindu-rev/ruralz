// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"bytes"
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
	// tbLongPrompts: the same with prompts that are too long to encode whole.
	tbLongPrompts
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
//   - on the scenario of SM-10, and with prompts that are too long to encode whole, it
//     is 1% of the budget or less.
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
	// events are the steps of a history, or in the other scenarios the streams that
	// end, each with the share of its output cap that it used.
	events []byte
}

// tbSeeds returns the inputs the unit job runs.
func tbSeeds() []tbSeed {
	seeds := []tbSeed{
		{name: "SM-10, every stream uses all of its cap", scenario: tbStreams},
		{name: "SM-10, streams follow each other until the budget is spent", scenario: tbStreams, events: slices.Repeat([]byte{255}, 400)},
		{name: "SM-10, streams of every length", scenario: tbStreams, seed: 1, events: tbEvents(1, 900)},
		{name: "SM-10, short streams", scenario: tbStreams, seed: 2, events: make([]byte, 900)},
		{name: "prompts of 512 KiB", scenario: tbLongPrompts, seed: 1, events: tbEvents(1, 5)},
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
		"an input over limits.maxInputTokens", "a prompt with samples",
	} {
		if !saw[what] {
			t.Errorf("no seed came across %s", what)
		}
	}
}

// TestTokenBudgetOvershoot is the SM-10 measurement
// (docs/vision/01-vision-and-positioning.md "Success metrics"), an exit criterion of the
// AI gateway track (docs/roadmap/01-roadmap-and-milestones.md): concurrent streams pass a
// Token Budget by what their estimates missed at most, and by 1% of it or less. So do
// streams of prompts that are too long to encode whole. It runs the seeds of these scenarios
// by themselves and logs what each comes to.
func TestTokenBudgetOvershoot(t *testing.T) {
	for _, s := range tbSeeds() {
		if s.scenario == tbHistory {
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			w := newTBWorld(t, s.seed, tbBroken{})
			defer w.close()
			o := w.streams(w.load(s.scenario), s.events)
			t.Logf("SM-10: overshoot %d of %d tokens, %.2f%%: %+d charged, %+d used, and the estimates missed %d",
				o.most(), o.budget, 100*float64(o.most())/float64(o.budget), o.charged, o.used, o.missed)
			// Without an overshoot there is nothing that the bound could catch.
			if short := slices.ContainsFunc(s.events, func(b byte) bool { return b < 255 }); !short && (o.charged <= 0 || o.used <= 0) {
				t.Error("streams that use all of their cap stay within the budget")
			}
		})
	}
}

// runTokenBudgets runs one input and returns what it came across. broken has the
// parts that take the place of those of the Node.
func runTokenBudgets(t testing.TB, in tbSeed, broken tbBroken) map[string]bool {
	t.Helper()
	w := newTBWorld(t, in.seed, broken)
	defer w.close()
	switch scenario := in.scenario % numTBScenarios; scenario {
	case tbHistory:
		w.history(in.events)
	case tbLongPrompts:
		// Each of these takes the time of a long estimate.
		w.streams(w.load(scenario), in.events[:min(len(in.events), 10)])
	default:
		w.streams(w.load(scenario), in.events)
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

// tbLoad is what comes upon one budget at once, in tokens: streams with max_tokens = 4,096
// that all have the same prompt.
type tbLoad struct {
	budget int64
	// streams are the requests, and admitted those of them that the budget has to take.
	streams, admitted int
	prompt            tbPart
	// counts is how many prompt tokens the provider counts for 1,000 of the Node.
	counts int64
}

// tbMaxTokens is max_tokens of every stream of a load.
const tbMaxTokens = 4_096

// load returns the load of a scenario.
func (w *tbWorld) load(scenario uint8) tbLoad {
	w.t.Helper()
	if scenario == tbLongPrompts {
		// The prompt is a table, of which the Node encodes one half whole and samples of the
		// other. All that an estimate misses is what these do, for the provider counts as the
		// Node does.
		const streams = 30
		var text bytes.Buffer
		for text.Len() < 2*tbWhole {
			fmt.Fprintf(&text, "%d,%d.%d,%s\n", w.r.IntN(100), w.r.IntN(10), w.r.IntN(10), pick(w.r, []string{"hello", "budget", "of", "and"}))
		}
		tokens := w.est.Count(text.Bytes())
		return tbLoad{budget: streams * (tokens + tbMaxTokens), streams: streams + 3, admitted: streams, prompt: tbPart{text: text.Bytes(), tokens: tokens}, counts: 1_000}
	}
	const budget, prompt = 1_000_000, 2_000
	text := []byte(strings.TrimSpace(strings.Repeat("hello ", prompt)))
	if n := w.est.Count(text); n != prompt {
		w.t.Fatalf("the prompt has %d tokens, want %d", n, prompt)
	}
	return tbLoad{budget: budget, streams: 200, admitted: budget / (prompt + tbMaxTokens), prompt: tbPart{text: text, tokens: prompt}, counts: 1_020}
}

// tbOvershoot is what such a load measures, in tokens.
type tbOvershoot struct {
	budget int64
	// charged is how far what the streams were charged passes the budget, and used how
	// far what their provider used does, below 0 for what is left of it.
	charged, used int64
	// missed is the sum of what the estimates of the streams missed.
	missed int64
}

// most returns the overshoot: the larger of charged and used, and 0 or more.
func (o tbOvershoot) most() int64 { return max(o.charged, o.used, 0) }

// streams runs a load and checks its overshoot. That of SM-10 is a budget of 1,000,000
// tokens and 200 concurrent streams of 2,000-token prompts with max_tokens = 4,096, whose
// provider counts 2% more prompt tokens than the Node. The provider of any load drops the
// usage of every twentieth. Each event ends a stream, and another takes its place.
func (w *tbWorld) streams(l tbLoad, events []byte) tbOvershoot {
	w.t.Helper()
	model := w.modelOf(0, v1alpha1.AIModelLimits{MaxOutputTokens: new(int64(tbMaxTokens)), MaxAttempts: new(int32(1))}, tbProvider{
		price:  v1alpha1.ModelPrice{Model: "m", InputPerMillionTokens: *tbDecimal(3000), OutputPerMillionTokens: *tbDecimal(15000)},
		counts: l.counts,
	})
	w.models = []*tbModel{model}
	w.policies = []*tbPolicy{{name: "tb-0", key: tbKeys()[0], budgets: []tbBudget{{
		counter: statestore.BudgetCounter{Policy: "tb-0", Unit: tbTokens, Window: 24 * time.Hour}, unit: tbTokens, limit: l.budget,
	}}}}
	share := int64(256) // of 256 parts of the cap
	ended := 0
	w.play = func(s *tbStep) []tbAttempt {
		a := tbAttempt{at: model.candidates[0], ended: usage.SettlementReported}
		a.used = ai.Usage{Input: s.text * a.at.counts / 1000, Output: tbMaxTokens * share / 256}
		a.read = a.used
		if ended++; ended%20 == 0 {
			a.ended, a.read = usage.SettlementNoneReported, ai.Usage{}
		}
		return []tbAttempt{a}
	}
	w.serve()
	begin := func() { w.send(&tbRequest{steps: []*tbStep{{model: model, most: tbMaxTokens}}}, []tbPart{l.prompt}) }
	for range l.streams {
		begin()
	}
	// The estimates of long prompts are a little too high or too low together.
	if got := len(w.open); got != l.admitted && (len(l.prompt.text) <= tbWhole || got < l.admitted-1 || got > l.admitted+1) {
		w.t.Fatalf("SM-10: %d of %d streams admitted at once, want %d", got, l.streams, l.admitted)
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

	ledger := w.ledgers[w.order[0]]
	o := tbOvershoot{budget: l.budget, charged: ledger.used() - l.budget, used: -l.budget}
	for _, s := range ledger.holds {
		o.used += s.req.spend.tokens
		o.missed += s.req.allowance.tokens
	}
	if over := o.most(); over > o.missed || over > l.budget/100 {
		w.t.Fatalf("SM-10: the budget is passed by %d tokens charged and %d used, want at most what the estimates missed, %d, and 1%% of it, %d", o.charged, o.used, o.missed, l.budget/100)
	}
	w.whole()
	return o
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
