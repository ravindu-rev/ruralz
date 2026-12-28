// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/keys"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// tagOf returns the hash tag of the counters that the value of a key names.
func tagOf(value string) string {
	d := statestore.DigestOf(value)
	return "{" + hex.EncodeToString(d[:]) + "}"
}

// holds waits until the State Store holds so many reservations of the key value and
// checks what the counters of value hold then.
func (e *aiEnv) holds(what, value string, reservations int, want tallies) {
	e.t.Helper()
	dep, tag := e.stores["main"].Deployment(), tagOf(value)
	waitFor(e.t, what, func() bool {
		n := 0
		for key := range stored(e.t, dep, keys.PrefixReservation) {
			if strings.HasSuffix(key, tag) {
				n++
			}
		}
		return n == reservations
	})
	if got := tally(e.t, dep, tag); !maps.Equal(got, want) {
		e.t.Errorf("%s: the counters hold %v, want %v", what, got, want)
	}
}

// caseBudget is a Token Budget in tokens and in USD that has counters of its own for
// each value of the header field X-Case and leaves room for every request.
func caseBudget(window string) string {
	return policy("budget", "ai.token-budget", "config:", `  key: 'request.headers["x-case"]'`, "  limits:",
		"    - {tokens: 1000000, window: "+window+"}", `    - {amount: "100.00", currency: USD, window: `+window+"}")
}

// spent are the counters of caseBudget.
func spent(tokens, millionths int64) tallies {
	out := tallies{}
	if tokens > 0 {
		out["rz:tb:budget:tokens"] = tokens
	}
	if millionths > 0 {
		out["rz:tb:budget:USD"] = millionths
	}
	return out
}

// TestTokenBudgetNodeCharges checks what a request costs a budget in tokens and one in
// currency, through a Node, a provider and a State Store
// (docs/architecture/06-ai-llm-gateway.md "Settlement"): what the provider reported,
// summed over the attempts; the reservation, or the partial usage where that is more,
// of each attempt that reached a provider and ended without its usage; and nothing for
// an attempt that failed and for a request without one.
func TestTokenBudgetNodeCharges(t *testing.T) {
	const (
		openAI, anthropic, gemini = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini
		// largeInput is an input that alone passes the reservation in tokens, but not
		// the one in currency.
		largeInput = 2000
	)
	broken := func(a mockai.Answer, at mockai.Position) mockai.Answer {
		a.Fault = &mockai.Fault{At: at, Kind: mockai.Cut}
		return a
	}
	unreported := answering()
	unreported.UsageAt = mockai.UsageNever
	refused := using(ai.Usage{Input: usedInput, Output: 1})
	refused.Text, refused.Stop = nil, mockai.StopRefused
	thought := using(ai.Usage{Input: usedInput, Output: 900, Reasoning: 700})
	thought.Thinking = []string{"The user says hello."}
	overlong := answering()
	overlong.Text = make([]string, askOutput*6/5)
	for i := range overlong.Text {
		overlong.Text[i] = "hello "
	}
	oversized := answering()
	oversized.Text = []string{strings.Repeat("x", 100<<10)}
	slow, gate := answering(), mockai.NewGate()
	slow.Holds = []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}

	cases := []struct {
		name string
		// spec are further lines of the AIModel, and path and body the request, a
		// completion of the façade where they are "". The members more are added to it.
		spec             []string
		candidates       []aiCandidate
		path, body, more string
		// gate holds the first attempt until its perTryTimeout is over.
		gate   *mockai.Gate
		status int
		// code is that of a problem document, or in the stream of a 200.
		code string
		// tokens and spend are what the request is charged.
		tokens, spend int64
	}{
		{name: "document", candidates: []aiCandidate{{openAI, "", answering()}}, tokens: usedTokens, spend: usedSpend},
		{
			name: "cached-input", candidates: []aiCandidate{{openAI, "", using(ai.Usage{Input: 100, CacheRead: 1000, Output: usedOutput})}},
			tokens: usedTokens, spend: 100*2.5 + 1000*0.25 + usedOutput*10,
		},
		{name: "stream", candidates: []aiCandidate{{openAI, "", answering()}}, more: streamed, tokens: usedTokens, spend: usedSpend},
		{
			name: "thoughts-beyond-the-cap", candidates: []aiCandidate{{gemini, "", thought}}, more: streamed,
			tokens: usedInput + 900, spend: usedInput*2.5 + 900*10,
		},
		{name: "embedding", candidates: []aiCandidate{{openAI, "", answering()}}, path: "/v1/embeddings", tokens: usedInput, spend: usedInput * 2.5},
		{name: "document-without-usage", candidates: []aiCandidate{{openAI, "", unreported}}, tokens: askTokens, spend: askSpend},
		{name: "stream-without-usage", candidates: []aiCandidate{{openAI, "", unreported}}, more: streamed, tokens: askTokens, spend: askSpend},
		{
			name: "second-after-an-error", candidates: []aiCandidate{{openAI, "", mockai.Answer{Failure: mockai.Broken}}, {openAI, "", answering()}},
			tokens: usedTokens, spend: usedSpend,
		},
		{
			name: "second-after-a-timeout", candidates: []aiCandidate{{openAI, "", slow}, {openAI, "", answering()}}, gate: gate,
			tokens: askTokens + usedTokens, spend: askSpend + usedSpend,
		},
		{
			name: "second-after-a-cut", candidates: []aiCandidate{{openAI, "", broken(answering(), mockai.BeforeContent())}, {openAI, "", answering()}},
			more: streamed, tokens: askTokens + usedTokens, spend: askSpend + usedSpend,
		},
		{
			name: "second-after-a-refusal", spec: []string{"contentPolicyFallback: true"},
			candidates: []aiCandidate{{anthropic, "", refused}, {openAI, "", answering()}},
			tokens:     usedInput + 1 + usedTokens, spend: usedInput*2.5 + 10 + usedSpend,
		},
		{
			name: "cut-after-content", candidates: []aiCandidate{{openAI, "", broken(answering(), mockai.AfterPiece(1))}},
			more: streamed, code: "RZ-AI-009", tokens: askTokens, spend: askSpend,
		},
		{
			// The start of a message reports its input and one token of output.
			name: "cut-after-a-large-input", candidates: []aiCandidate{{anthropic, "", broken(using(ai.Usage{Input: largeInput, Output: usedOutput}), mockai.AfterPiece(1))}},
			more: streamed, code: "RZ-AI-009", tokens: largeInput + 1, spend: askSpend,
		},
		{
			name: "overlong-stream", candidates: []aiCandidate{{openAI, "", overlong}},
			more: streamed, code: "RZ-AI-008", tokens: askTokens, spend: askSpend,
		},
		{
			name: "oversized-document", candidates: []aiCandidate{{openAI, "", oversized}},
			status: http.StatusBadGateway, code: "RZ-AI-013", tokens: askTokens, spend: askSpend,
		},
		{
			name: "invalid", candidates: []aiCandidate{{openAI, "", mockai.Answer{Failure: mockai.Invalid}}},
			status: http.StatusBadRequest, code: "RZ-AI-011",
		},
		{
			name: "no-candidate", candidates: []aiCandidate{{openAI, "when: ai.stream", answering()}},
			status: http.StatusServiceUnavailable, code: "RZ-AI-004",
		},
		{
			name: "no-dialect-can", candidates: []aiCandidate{{anthropic, "", answering()}},
			more: `,"logprobs":true`, status: http.StatusBadRequest, code: "RZ-AI-002",
		},
	}
	e := newAIEnv(t, envOptions{})
	models := make([]aiModel, len(cases))
	for i, c := range cases {
		models[i] = aiModel{name: c.name, spec: c.spec, candidates: c.candidates}
	}
	if err := e.mocks[openAI].SetAnswer(mockai.Embed, mockai.Answer{Usage: &ai.Usage{Input: usedInput}}); err != nil {
		t.Fatal(err)
	}
	e.startAI(1, append(e.serve(models...), caseBudget(quotaWindow(time.Now())), aiRoute("budgeted", facade, "budget")))
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, body := chatPath, chat(c.name, c.more)
			if c.path != "" {
				path, body = c.path, []byte(`{"model":"`+c.name+`","input":"`+prompt(askInput)+`"}`)
			}
			answer := make(chan response, 1)
			go func() { answer <- e.post("budgeted", path, body, "X-Case", c.name) }()
			if c.gate != nil {
				if err := c.gate.Wait(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
				e.holds("the request is under way", c.name, 1, spent(askTokens, askSpend))
				wait, err := time.ParseDuration(tryTimeout)
				if err != nil {
					t.Fatal(err)
				}
				e.advance(wait)
			}
			r := <-answer
			if c.status == 0 {
				expect(t, "the request", r, http.StatusOK, "")
				if !strings.Contains(string(r.body), c.code) {
					t.Errorf("the answer lacks %s: %s", c.code, r.body)
				}
			} else {
				expect(t, "the request", r, c.status, c.code)
			}
			e.holds("the request is settled", c.name, 0, spent(c.tokens, c.spend))
		})
	}
}

// TestTokenBudgetNodeClientLeaves checks what a request costs whose client leaves it:
// its call ends at once and is charged as one that lost its usage, whether the client
// had an answer or not (docs/architecture/06-ai-llm-gateway.md "Settlement").
func TestTokenBudgetNodeClientLeaves(t *testing.T) {
	const largeInput = 2000
	held := func(input int64, at mockai.Position, gate *mockai.Gate) mockai.Answer {
		a := using(ai.Usage{Input: input, Output: usedOutput})
		a.Holds = []mockai.Hold{{At: at, Gate: gate}}
		return a
	}
	gate := mockai.NewGate()
	models := []aiModel{
		{name: "before-content", candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", held(usedInput, mockai.BeforeHeaders(), gate)}}},
		{name: "after-content", candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", held(usedInput, mockai.AfterPiece(1), mockai.NewGate())}}},
		{name: "after-a-large-input", candidates: []aiCandidate{{v1alpha1.AIDialectAnthropic, "", held(largeInput, mockai.AfterPiece(1), mockai.NewGate())}}},
	}
	e := newAIEnv(t, envOptions{})
	n := e.startAI(1, append(e.serve(models...), caseBudget(quotaWindow(time.Now())), aiRoute("budgeted", facade, "budget")))[0]
	ended := func(m aiModel) {
		t.Helper()
		if err := e.mocks[m.candidates[0].dialect].WaitEnded(t.Context(), e.mocks[m.candidates[0].dialect].Stats().Received); err != nil {
			t.Fatalf("%s: the call goes on: %v", m.name, err)
		}
	}

	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	gone := make(chan error, 1)
	req := e.request(ctx, n, "budgeted", chatPath, chat(models[0].name, ""), "X-Case", models[0].name)
	go func() {
		resp, err := e.client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		gone <- err
	}()
	if err := gate.Wait(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	leave()
	if err := <-gone; !errors.Is(err, context.Canceled) {
		t.Errorf("the client that left got %v", err)
	}
	ended(models[0])
	e.holds("the client left before content", models[0].name, 0, spent(askTokens, askSpend))

	for i, want := range []tallies{spent(askTokens, askSpend), spent(largeInput+1, askSpend)} {
		m := models[1+i]
		s := e.open(n, "budgeted", chatPath, chat(m.name, streamed), "Hello", "X-Case", m.name)
		e.holds(m.name+" is under way", m.name, 1, spent(askTokens, askSpend))
		s.leave()
		ended(m)
		e.holds("the client left "+m.name, m.name, 0, want)
	}
}

// TestTokenBudgetNodeDrain checks the budget of the streams that a Drain finds under
// way (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Long-lived WebSocket
// and SSE connections"): one that ends in time is charged its usage, and one that the
// Drain deadline ends its reservation, or the partial usage where that is more. The
// Node has settled both before it exits.
func TestTokenBudgetNodeDrain(t *testing.T) {
	const largeInput = 2000
	gates := []*mockai.Gate{mockai.NewGate(), mockai.NewGate(), mockai.NewGate()}
	var models []aiModel
	for i, m := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		input   int64
	}{
		{"in-time", v1alpha1.AIDialectOpenAI, usedInput}, {"late", v1alpha1.AIDialectOpenAI, usedInput}, {"late-large-input", v1alpha1.AIDialectAnthropic, largeInput},
	} {
		a := using(ai.Usage{Input: m.input, Output: usedOutput})
		a.Holds = []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gates[i]}}
		models = append(models, aiModel{name: m.name, candidates: []aiCandidate{{m.dialect, "", a}}})
	}
	e := newAIEnv(t, envOptions{})
	n := e.startAI(1, append(e.serve(models...), caseBudget(quotaWindow(time.Now())), aiRoute("budgeted", facade, "budget")))[0]
	streams := make([]*aiStream, len(models))
	for i, m := range models {
		streams[i] = e.open(n, "budgeted", chatPath, chat(m.name, streamed), "Hello", "X-Case", m.name)
	}
	if err := n.Signal(t.Context(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the Drain", func() bool {
		doc, status, err := n.Readyz(t.Context())
		return err == nil && status == http.StatusServiceUnavailable && slices.ContainsFunc(doc.Reasons, func(r adminapi.ReadyReason) bool {
			return r.Reason == adminapi.ReasonDraining
		})
	})
	gates[0].Open()
	if got, err := streams[0].rest(); err != nil || !strings.HasSuffix(got, "data: [DONE]\n\n") {
		t.Errorf("the stream that ends in time ends with %v: %s", err, got)
	}
	e.holds("the first stream has ended", models[0].name, 0, spent(usedTokens, usedSpend))
	e.advance(drain.AcceptWindow + drain.Deadline)
	for i, want := range []tallies{spent(askTokens, askSpend), spent(largeInput+1, askSpend)} {
		if got, err := streams[1+i].rest(); err == nil {
			t.Errorf("the stream %s that the Drain deadline ended reads as whole: %s", models[1+i].name, got)
		}
		e.holds("the Drain deadline", models[1+i].name, 0, want)
	}
	// The Node ends by itself: Stop would send it another SIGTERM, which a process at
	// its very end no longer handles.
	ctx, stop := context.WithTimeout(t.Context(), waitTimeout)
	defer stop()
	if code, err := n.Process().Wait(ctx); err != nil || code != 0 {
		t.Errorf("the Node exited %d (%v) after the Drain, want 0", code, err)
	}
}

// TestTokenBudgetNodeRoundTrips checks what a request costs in calls of the State Store
// on every kind (docs/adr/0008-rate-limiting-local-bucket-and-gcra.md): the Token
// Budgets whose counters share a hash tag reserve in one script and the others in one
// each, in order and up to the first that denies; the settlements, one for each
// reservation, follow the response; an aggregate that asks two models costs no more than
// a request of one; and a request that is refused without a look at a counter sends
// nothing.
func TestTokenBudgetNodeRoundTrips(t *testing.T) {
	served := func(name string, spec ...string) aiModel {
		return aiModel{name: name, spec: spec, candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", answering()}}}
	}
	models := []aiModel{served("chat"), served("listed", "allowedRegions: [eu, us]"), served("elsewhere", "allowedRegions: [eu]"), served("small")}
	models[3].limits = fmt.Sprintf("maxInputTokens: %d, maxOutputTokens: %d", askInput-1, askOutput)
	routes := map[string][]string{
		"one": {"own"}, "one-script": {"own", "same"}, "two-scripts": {"own", "other"},
		"denied": {"spent"}, "denied-with-another": {"other", "spent"}, "denied-after-another": {"own", "spent"},
		"no-quota": {"own", "plan"}, "no-key": {"own", "keyless"},
	}
	// The aggregates among the Routes ask two models each.
	aggregates := map[string][]string{"steps": {"own", "same"}, "steps-denied": {"other", "one-step"}, "steps-denied-after-another": {"own", "one-step"}}
	cases := []struct {
		route, model string
		status       int
		code         string
		// scripts are those that the request waits for, and settlements those that
		// follow its response.
		scripts, settlements int
	}{
		{"one", "chat", http.StatusOK, "", 1, 1},
		{"one", "listed", http.StatusOK, "", 1, 1},
		{"one-script", "chat", http.StatusOK, "", 1, 2},
		{"two-scripts", "chat", http.StatusOK, "", 2, 2},
		{"denied", "chat", http.StatusTooManyRequests, "RZ-AI-006", 1, 0},
		{"denied-with-another", "chat", http.StatusTooManyRequests, "RZ-AI-006", 1, 0},
		{"denied-after-another", "chat", http.StatusTooManyRequests, "RZ-AI-006", 2, 1},
		{"no-quota", "chat", http.StatusForbidden, "RZ-AI-007", 0, 0},
		{"no-key", "chat", http.StatusServiceUnavailable, "RZ-AI-014", 0, 0},
		{"one", "unknown", http.StatusNotFound, "RZ-AI-001", 0, 0},
		{"one", "elsewhere", http.StatusForbidden, "RZ-AI-015", 0, 0},
		{"one", "small", http.StatusBadRequest, "RZ-AI-003", 0, 0},
		{"steps", "chat", http.StatusOK, "", 1, 2},
		{"steps-denied", "chat", http.StatusTooManyRequests, "RZ-AI-006", 1, 0},
		{"steps-denied-after-another", "chat", http.StatusTooManyRequests, "RZ-AI-006", 2, 1},
	}
	for _, k := range allKinds() {
		t.Run(string(k), func(t *testing.T) {
			e := newAIEnv(t, envOptions{kind: k})
			window := quotaWindow(time.Now())
			budget := func(name, config string) string { return policy(name, "ai.token-budget", config) }
			docs := append(e.serve(models...),
				budget("own", tokenLimits("x-own", 1_000_000, window)), budget("same", tokenLimits("x-own", 1_000_000, window)),
				budget("other", tokenLimits("x-other", 1_000_000, window)), budget("spent", tokenLimits("x-other", 1, window)),
				budget("one-step", tokenLimits("x-other", 2*askTokens, window)),
				budget("keyless", tokenLimits("x-none", 1_000_000, window)), budget("plan", "config: {consumerQuota: plan}"),
				document("Consumer", "acme", "credentials: {apiKeys: [{name: primary, hash: "+apiKeyHash+"}]}", "quotas: [{name: plan, unit: tokens, limit: 1000, window: "+window+"}]"))
			for name, policies := range routes {
				docs = append(docs, aiRoute(name, facade, policies...))
			}
			for name, policies := range aggregates {
				docs = append(docs, stepsRoute(name, []string{"chat", "listed"}, "", policies...)...)
			}
			e.startAI(1, docs, "RURALZ_REGION=us")
			m := e.meter("main")
			for _, c := range cases {
				what := "a request of " + c.model + " to " + c.route
				before, calls := m.read(), e.calls()
				release := m.hold(replyHold)
				r := e.post(c.route, chatPath, chat(c.model, ""), "X-Own", "o", "X-Other", "p")
				at := m.since(before)
				release()
				expect(t, what, r, c.status, c.code)
				if m.proxied() && answered(at.log) != c.scripts {
					t.Errorf("%s waited for %d scripts, want %d: %v", what, answered(at.log), c.scripts, at.log)
				}
				all := c.scripts + c.settlements
				m.e.waitFor("the settlements of "+what, func() bool { return m.since(before).requestPath["EVALSHA"] >= int64(all) })
				expectCommands(t, what, m.settled(before, all), evalsha(int64(all)), -1)
				want := 0
				if c.status == http.StatusOK {
					want = 1
					if _, ok := aggregates[c.route]; ok {
						want = 2
					}
				}
				if got := e.calls() - calls; got != want {
					t.Errorf("%s made %d calls of the provider, want %d", what, got, want)
				}
			}
			e.holds("every request has ended", "o", 0, tallies{"rz:tb:own:tokens": 6 * usedTokens, "rz:tb:same:tokens": 3 * usedTokens})
			e.holds("every request has ended", "p", 0, tallies{"rz:tb:other:tokens": usedTokens})
		})
	}
}

// keyHash returns the hash under which a Consumer holds the API key.
func keyHash(key string) string {
	d := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(d[:])
}

// TestTokenBudgetNodeCounters checks which requests share a Token Budget: those of one
// Consumer, for a Consumer quota; those of one Tier or one model, by the when of their
// Policies; and that the budgets of one Consumer reserve all or nothing.
func TestTokenBudgetNodeCounters(t *testing.T) {
	const otherKey = "rz-statestore-suite-key-of-globex-0123456789"
	served := func(name string) aiModel {
		return aiModel{name: name, candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", answering()}}}
	}
	e := newAIEnv(t, envOptions{})
	window := quotaWindow(time.Now())
	// tight leaves room for one request, and none for a second one.
	const tight = askTokens + usedTokens - 1
	account := func(name, tier, key string) string {
		return document("Consumer", name, "tier: "+tier, "credentials: {apiKeys: [{name: primary, hash: "+keyHash(key)+"}]}", "quotas:",
			fmt.Sprintf("  - {name: wide, unit: tokens, limit: 1000000, window: %s}", window),
			fmt.Sprintf("  - {name: tight, unit: tokens, limit: %d, window: %s}", tight, window))
	}
	limited := func(name, when string, limit int) string {
		return policy(name, "ai.token-budget", "when: '"+when+"'", fmt.Sprintf("config: {limits: [{tokens: %d, window: %s}]}", limit, window))
	}
	e.startAI(1, append(e.serve(served("dear"), served("cheap")), apiKeyPolicy(),
		account("acme", "gold", apiKey), account("globex", "silver", otherKey),
		policy("wide", "ai.token-budget", "config: {consumerQuota: wide}"), policy("tight", "ai.token-budget", "config: {consumerQuota: tight}"),
		limited("gold", `consumer.tier == "gold"`, 1_000_000), limited("silver", `consumer.tier == "silver"`, tight),
		limited("dear", `ai.model == "dear"`, tight),
		aiRoute("consumer", facade, "apikey", "wide", "tight"), aiRoute("tier", facade, "apikey", "gold", "silver"), aiRoute("model", facade, "dear")))
	ask := func(route, model, key string, status int, code string) {
		t.Helper()
		expect(t, "a request of "+model+" to "+route, e.post(route, chatPath, chat(model, ""), "X-Api-Key", key), status, code)
	}
	const ok, spent = http.StatusOK, http.StatusTooManyRequests

	ask("consumer", "dear", apiKey, ok, "")
	once := tallies{"rz:qt:wide": usedTokens, "rz:qt:tight": usedTokens}
	e.holds("the first request of acme", "acme", 0, once)
	ask("consumer", "dear", apiKey, spent, "RZ-AI-006")
	e.holds("the second request of acme", "acme", 0, once)
	ask("consumer", "dear", otherKey, ok, "")
	e.holds("the first request of globex", "globex", 0, once)

	for _, key := range []string{apiKey, otherKey} {
		ask("tier", "dear", key, ok, "")
	}
	// Without a key all requests of a Policy share one counter.
	e.holds("a request of each Tier", "", 0, tallies{"rz:tb:gold:tokens": usedTokens, "rz:tb:silver:tokens": usedTokens})
	ask("tier", "dear", apiKey, ok, "")
	ask("tier", "dear", otherKey, spent, "RZ-AI-006")

	ask("model", "dear", "", ok, "")
	e.holds("a request of the model", "", 0, tallies{"rz:tb:gold:tokens": 2 * usedTokens, "rz:tb:silver:tokens": usedTokens, "rz:tb:dear:tokens": usedTokens})
	ask("model", "dear", "", spent, "RZ-AI-006")
	ask("model", "cheap", "", ok, "")
	e.holds("a request of another model", "", 0, tallies{"rz:tb:gold:tokens": 2 * usedTokens, "rz:tb:silver:tokens": usedTokens, "rz:tb:dear:tokens": usedTokens})
}

// TestTokenBudgetNodeFails checks a Token Budget whose State Store takes no writes: by
// default the request is 503 with the code of the failure, in the words of its API, and
// no provider hears of it, while failureMode open has it served and charges nothing.
func TestTokenBudgetNodeFails(t *testing.T) {
	model := func(name string, d v1alpha1.AIDialect) aiModel {
		return aiModel{name: name, candidates: []aiCandidate{{d, "", answering()}}}
	}
	e := newAIEnv(t, envOptions{})
	window := quotaWindow(time.Now())
	e.startAI(1, append(e.serve(model("chat", v1alpha1.AIDialectOpenAI), model("claude", v1alpha1.AIDialectAnthropic)),
		policy("strict", "ai.token-budget", tokenLimits("x-case", 1_000_000, window)),
		policy("lax", "ai.token-budget", tokenLimits("x-case", 1_000_000, window), "failureMode: open"),
		aiRoute("strict", facade, "strict"), aiRoute("strict-native", native, "strict"), aiRoute("lax", facade, "lax")))
	message := []byte(`{"model":"claude","max_tokens":100,"messages":[{"role":"user","content":"Say hello."}]}`)
	ask := func(route, path string, body []byte) response {
		return e.post(route, path, body, "X-Case", "fails", "Anthropic-Version", "2023-06-01")
	}
	expect(t, "a request before the failure", ask("strict", chatPath, chat("chat", "")), http.StatusOK, "")
	before := tallies{"rz:tb:strict:tokens": usedTokens}
	e.holds("a request before the failure", "fails", 0, before)
	if _, err := e.stores["main"].Deployment().Primary().Do(t.Context(), "CONFIG", "SET", "maxmemory", "1"); err != nil {
		t.Fatal(err)
	}
	calls := e.calls()
	for _, c := range []struct {
		route, path string
		body        []byte
		// said is what the API says of a 503, before the code.
		said string
	}{
		{"strict", chatPath, chat("chat", ""), `"type":"service_unavailable_error"`},
		{"strict", chatPath, chat("chat", streamed), `"type":"service_unavailable_error"`},
		{"strict-native", "/v1/messages", message, `"type":"overloaded_error"`},
	} {
		r := ask(c.route, c.path, c.body)
		expect(t, "a request to "+c.route, r, http.StatusServiceUnavailable, "RZ-STS-002")
		if _, rest, ok := strings.Cut(string(r.body), c.said); !ok || !strings.Contains(rest, "RZ-STS-002") {
			t.Errorf("the answer of %s lacks %s with the code: %s", c.path, c.said, r.body)
		}
	}
	if got := e.calls() - calls; got != 0 {
		t.Errorf("refused requests made %d calls of a provider, want none", got)
	}
	expect(t, "a request under failureMode open", ask("lax", chatPath, chat("chat", "")), http.StatusOK, "")
	if got := e.calls() - calls; got != 1 {
		t.Errorf("the request under failureMode open made %d calls of the provider, want 1", got)
	}
	e.holds("the State Store has failed", "fails", 0, before)
}

// TestTokenBudgetNodes checks that the Nodes on one State Store spend one budget: of
// requests that ask both at once as many are admitted as the budget covers, and what
// the ones charge is spent for the other too.
func TestTokenBudgetNodes(t *testing.T) {
	const covered, asked = 10, 24
	gate := mockai.NewGate()
	held := answering()
	held.Holds = []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}
	e := newAIEnv(t, envOptions{})
	nodes := e.startAI(2, append(e.serve(aiModel{name: "chat", candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", held}}}),
		policy("shared", "ai.token-budget", tokenLimits("x-case", covered*askTokens, quotaWindow(time.Now()))), aiRoute("shared", facade, "shared")))
	answers := make(chan response, asked)
	ask := func(n *topology.Node) {
		r, err := e.sendTo(n, e.client, http.MethodPost, chatPath, chat("chat", ""), aiHeader("shared", []string{"X-Case", "both"})...)
		if err != nil {
			t.Error(err)
		}
		answers <- r
	}
	for i := range asked {
		go ask(nodes[i%len(nodes)])
	}
	for range asked - covered {
		expect(t, "a request beyond the budget", <-answers, http.StatusTooManyRequests, "RZ-AI-006")
	}
	e.holds("the admitted requests are under way", "both", covered, tallies{"rz:tb:shared:tokens": covered * askTokens})
	gate.Open()
	for range covered {
		expect(t, "a request within the budget", <-answers, http.StatusOK, "")
	}
	e.holds("the admitted requests are settled", "both", 0, tallies{"rz:tb:shared:tokens": covered * usedTokens})
	for _, n := range nodes {
		ask(n)
		expect(t, "a request to "+n.Name()+" once the budget is spent", <-answers, http.StatusTooManyRequests, "RZ-AI-006")
	}
	if got := e.calls(); got != covered {
		t.Errorf("the provider got %d calls, want %d", got, covered)
	}
}

// TestTokenBudgetNodeOvershoot runs the scenario of SM-10
// (docs/vision/01-vision-and-positioning.md "Success metrics") through two Nodes: 200
// streams ask at once, and none ends before all of them asked. The budget admits those
// that it covers, and what they are charged passes it by what their estimates missed at
// most, and by 1% of it or less.
func TestTokenBudgetNodeOvershoot(t *testing.T) {
	const (
		reserve = streamInput + streamOutput
		// covered streams fit the budget, and every 20th of them reports no usage.
		covered = streamBudget / reserve
		lost    = covered / 20
		charged = (covered-lost)*(streamCounted+streamOutput) + lost*reserve
	)
	gate := mockai.NewGate()
	answers := make([]mockai.Answer, covered)
	for i := range answers {
		answers[i] = using(ai.Usage{Input: streamCounted, Output: streamOutput})
		answers[i].Text = slices.Repeat([]string{strings.Repeat(" hello", streamOutput/16)}, 16)
		answers[i].Holds = []mockai.Hold{{At: mockai.BeforeContent(), Gate: gate}}
		if i%20 == 19 {
			answers[i].UsageAt = mockai.UsageNever
		}
	}
	e := newAIEnv(t, envOptions{})
	model := aiModel{name: "chat", limits: fmt.Sprintf("maxOutputTokens: %d", streamOutput), candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", answering()}}}
	nodes := e.startAI(2, append(e.serve(model),
		policy("shared", "ai.token-budget", tokenLimits("x-case", streamBudget, quotaWindow(time.Now()))), aiRoute("shared", facade, "shared")))
	if err := e.mocks[v1alpha1.AIDialectOpenAI].Enqueue(mockai.Generate, answers...); err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"model":"chat","stream":true,"messages":[{"role":"user","content":"` + prompt(streamInput) + `"}]}`)
	ended := make(chan response, streamCount)
	ask := func(n *topology.Node) {
		r, err := e.sendTo(n, e.client, http.MethodPost, chatPath, body, aiHeader("shared", []string{"X-Case", "streams"})...)
		if err != nil {
			t.Error(err)
		}
		ended <- r
	}
	for i := range streamCount {
		go ask(nodes[i%len(nodes)])
	}
	for range streamCount - covered {
		expect(t, "a stream beyond the budget", <-ended, http.StatusTooManyRequests, "RZ-AI-006")
	}
	e.holds("the admitted streams are under way", "streams", covered, tallies{"rz:tb:shared:tokens": covered * reserve})
	gate.Open()
	for range covered {
		r := <-ended
		expect(t, "a stream within the budget", r, http.StatusOK, "")
		if !strings.HasSuffix(string(r.body), "data: [DONE]\n\n") {
			t.Errorf("a stream within the budget ends with %q", r.body[max(0, len(r.body)-200):])
		}
	}
	e.holds("the admitted streams are settled", "streams", 0, tallies{"rz:tb:shared:tokens": charged})
	over := tally(t, e.stores["main"].Deployment(), tagOf("streams"))["rz:tb:shared:tokens"] - streamBudget
	const missed = covered * (streamCounted - streamInput)
	t.Logf("SM-10: overshoot %d of %d tokens, %.2f%%, and the estimates missed %d", over, streamBudget, 100*float64(over)/streamBudget, missed)
	if over <= 0 || over > missed || over > streamBudget/100 {
		t.Errorf("the budget is passed by %d tokens, want more than none, at most %d and at most 1%% of it", over, missed)
	}
	for _, n := range nodes {
		ask(n)
		expect(t, "a stream of "+n.Name()+" once the budget is spent", <-ended, http.StatusTooManyRequests, "RZ-AI-006")
	}
}
