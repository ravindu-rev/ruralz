// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the one reservation of an ai.token-budget over the steps of an aggregate
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route"), from the YAML
// of the Route to the counters of its budgets.

// modelStore is the State Store of a modelNode: the memory driver, whose round trips it
// counts, and which hands the test every settlement that has arrived.
type modelStore struct {
	statestore.Driver
	trips   atomic.Int64
	settled chan *statestore.Write
}

// Consume implements statestore.Store.
func (s *modelStore) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	s.trips.Add(1)
	return s.Driver.Consume(ctx, rb, calls)
}

// Write implements statestore.Store.
func (s *modelStore) Write(ctx context.Context, batch []*statestore.Write) {
	s.Driver.Write(ctx, batch)
	for _, w := range batch {
		s.settled <- w
	}
}

// newBudgetedModelNode is newModelNode with a State Store that the test can look into. In
// the end no settlement is left that the test has not waited for.
func newBudgetedModelNode(t *testing.T, region string) (*modelNode, *modelStore) {
	t.Helper()
	s := &modelStore{settled: make(chan *statestore.Write, 64)}
	t.Cleanup(func() {
		if n := len(s.settled); n != 0 {
			t.Errorf("%d settlements more than the test has waited for", n)
		}
	})
	return newModelNode(t, region, func(d *compile.Deps) {
		stores := manager.New(t.Context(), manager.Config{Deps: statestore.Deps{Clock: d.Clock}, Openers: manager.Openers{
			Memory: func(ctx context.Context, cfg statestore.Config, deps statestore.Deps) (statestore.Driver, error) {
				var err error
				s.Driver, err = memory.Open(ctx, cfg, deps)
				return s, err
			},
		}})
		t.Cleanup(func() { _ = stores.Close(context.Background()) })
		d.StateStores = stores
	}), s
}

// settle waits for n settlements, each of which has to find its reservation.
func (s *modelStore) settle(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case w := <-s.settled:
			if w.Kind != statestore.OpSettle || w.Err != nil || !w.Applied {
				t.Errorf("a write of kind %v: applied %t, %v, want a settlement that applies", w.Kind, w.Applied, w.Err)
			}
		case <-t.Context().Done():
			t.Fatal("a settlement is missing")
		}
	}
}

// spending is what a request has reserved or used: tokens, and millionths of a USD.
type spending struct{ tokens, micros int64 }

// spent returns what the counters of the Policy hold, whose budgets are one hour long and
// have no key.
func (s *modelStore) spent(t *testing.T, policy string) spending {
	t.Helper()
	inUSD := hourly(policy)
	inUSD.Unit = "USD"
	return spending{usedOf(t, s.Driver, hourly(policy), ""), usedOf(t, s.Driver, inUSD, "")}
}

// budgetPolicy returns the ai.token-budget Policy name of so many tokens and USD an hour.
func budgetPolicy(name, tokens, usd string) string {
	return document("Policy", name, "{type: ai.token-budget, config: {limits: [{tokens: "+tokens+", window: 1h}, {amount: \""+usd+"\", currency: USD, window: 1h}]}}")
}

// What the steps of comparing reserve for prompt. Its text is 3 tokens, and its other 41
// bytes are a third of one each: 17 tokens. quick reserves those and its limit of 30, at
// the prices of its dearer candidate, and deep twice as many, for that is the ratio of its
// provider, and 40.
var (
	reservedQuick = spending{17 + 30, 17*2 + 30*8}
	reservedDeep  = spending{34 + 40, 34*3 + 40*15}
	reservedBoth  = spending{reservedQuick.tokens + reservedDeep.tokens, reservedQuick.micros + reservedDeep.micros}
)

// comparing gives n the models quick, which falls back from the provider one to the
// provider spare, and deep, at the provider two, with prices in USD per million tokens
// and an Upstream each that is called like the model.
func comparing(n *modelNode) []string {
	n.t.Helper()
	priced := func(model, input, output string) string {
		return "region: eu-west-1, pricing: {currency: USD, version: \"1\", models: [{model: " + model + ", inputPerMillionTokens: \"" + input + "\", outputPerMillionTokens: \"" + output + "\"}]}"
	}
	n.provider("one", v1alpha1.AIDialectOpenAI, priced("one-model", "1", "4"))
	n.provider("spare", v1alpha1.AIDialectOpenAI, priced("spare-model", "2", "8"))
	n.provider("two", v1alpha1.AIDialectAnthropic, priced("two-model", "3", "15")+", tokenEstimate: {ratio: \"2\"}")
	upstream := func(name string) string {
		return aiUpstreamNamed(name, v1alpha1.AISurfaceOpenAI, "retries: {attempts: 0}, policies: [{name: ask-"+name+"}]", name)
	}
	return []string{
		aiModel("quick", "limits: {maxOutputTokens: 30}", "one", "spare"), upstream("quick"), choosing("ask-quick", "quick"),
		aiModel("deep", "limits: {maxOutputTokens: 40}", "two"), upstream("deep"), choosing("ask-deep", "deep"),
		bookkeeping(),
	}
}

// TestBudgetOfModelSteps: an ai.token-budget reserves once for both steps of an aggregate,
// before a provider hears of either, and is settled once at what the attempts of both have
// used, whatever becomes of a step. An attempt whose usage is lost is charged what its own
// step has reserved, and a step that has asked no provider nothing.
func TestBudgetOfModelSteps(t *testing.T) {
	const path = "/v1/chat/completions"
	used := func(input, output int64) mockai.Answer {
		return mockai.Answer{Usage: &ai.Usage{Input: input, Output: output}}
	}
	overloaded, broken := mockai.Answer{Failure: mockai.Overloaded}, mockai.Answer{Failure: mockai.Broken}
	first := modelStep("first", "quick", path, "group: first")
	second := func(upstream, spec string) string {
		return modelStep("second", upstream, path, "group: second"+member(spec))
	}
	for _, tt := range []struct {
		name string
		// answers are those of the providers, and end acts once both steps wait for theirs.
		// late is a provider that answers only once the other one writes, empty for none.
		answers map[string]mockai.Answer
		end     func(n *modelNode, leave context.CancelFunc)
		late    string
		// second is the second step, and more the further documents that it needs.
		second string
		more   []string
		body   string
		status int
		code   string
		// attempts are those of both steps, and used what they are charged.
		attempts []string
		used     spending
	}{
		{
			name: "both answer", second: second("deep", ""),
			answers: map[string]mockai.Answer{"one": used(11, 3), "two": used(20, 5)}, status: 200,
			attempts: []string{"first: one reported", "second: two reported"}, used: spending{11 + 3 + 20 + 5, 11 + 3*4 + 20*3 + 5*15},
		},
		{
			name: "a step falls back", second: second("deep", ""),
			answers: map[string]mockai.Answer{"one": overloaded, "spare": used(11, 3), "two": used(20, 5)}, status: 200,
			attempts: []string{"first: one failed", "first: spare reported", "second: two reported"}, used: spending{11 + 3 + 20 + 5, 11*2 + 3*8 + 20*3 + 5*15},
		},
		{
			name: "an optional step fails", second: second("deep", "optional: true"),
			answers: map[string]mockai.Answer{"one": used(11, 3), "two": broken}, status: 200,
			attempts: []string{"first: one reported", "second: two failed"}, used: spending{11 + 3, 11 + 3*4},
		},
		{
			name: "a step fails while the provider of the other writes", second: second("deep", ""),
			answers: map[string]mockai.Answer{"one": {Holds: []mockai.Hold{{At: mockai.BeforeEnd()}}}, "two": broken}, late: "two", status: 502, code: "RZ-AI-005",
			attempts: []string{"first: one interrupted", "second: two failed"}, used: reservedQuick,
		},
		{
			name: "a step answers without its usage", second: second("deep", ""),
			answers: map[string]mockai.Answer{"one": {UsageAt: mockai.UsageNever}, "two": used(20, 5)}, status: 200,
			attempts: []string{"first: one none_reported", "second: two reported"}, used: spending{reservedQuick.tokens + 20 + 5, reservedQuick.micros + 20*3 + 5*15},
		},
		{
			name: "the Route has no time left", second: second("deep", ""),
			answers: map[string]mockai.Answer{"one": {Holds: []mockai.Hold{{At: mockai.BeforeHeaders()}}}, "two": {Holds: []mockai.Hold{{At: mockai.BeforeHeaders()}}}},
			end:     func(n *modelNode, _ context.CancelFunc) { n.clk.Advance(9 * time.Second) }, status: 504, code: "RZ-UP-003",
			attempts: []string{"first: one interrupted", "second: two interrupted"}, used: reservedBoth,
		},
		{
			name: "the client leaves", second: second("deep", ""),
			answers:  map[string]mockai.Answer{"one": {Holds: []mockai.Hold{{At: mockai.BeforeHeaders()}}}, "two": {Holds: []mockai.Hold{{At: mockai.BeforeHeaders()}}}},
			end:      func(_ *modelNode, leave context.CancelFunc) { leave() },
			attempts: []string{"first: one disconnect", "second: two disconnect"}, used: reservedBoth,
		},
		{
			name: "a step asks for a model that its Upstream does not have", second: second("deep-two", "optional: true"),
			more: []string{
				aiUpstreamNamed("deep-two", v1alpha1.AISurfaceOpenAI, "policies: [{name: ask-other}]", "deep"), choosing("ask-other", "quick"),
			},
			answers: map[string]mockai.Answer{"one": used(11, 3)}, status: 200, attempts: []string{"first: one reported"}, used: spending{11 + 3, 11 + 3*4},
		},
		{
			name: "a step asks for a model of another Region", second: second("bound", "optional: true"),
			more: []string{
				aiModel("bound", "allowedRegions: [eu-west-1], limits: {maxOutputTokens: 40}", "two"),
				aiUpstreamNamed("bound", v1alpha1.AISurfaceOpenAI, "policies: [{name: ask-bound}]", "bound"), choosing("ask-bound", "bound"),
			},
			answers: map[string]mockai.Answer{"one": used(11, 3)}, status: 200, attempts: []string{"first: one reported"}, used: spending{11 + 3, 11 + 3*4},
		},
		{
			name: "a picture by reference for models without a limit", second: second("deep", ""),
			body: `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.example.com/bee.png"}}]}]}`, status: 400, code: "RZ-AI-002",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, store := newBudgetedModelNode(t, "us-east-1")
			docs := comparing(n)
			never, late := mockai.NewGate(), mockai.NewGate()
			defer never.Open()
			for name, a := range tt.answers {
				for i := range a.Holds {
					a.Holds[i].Gate = never
				}
				if name == tt.late {
					a.Holds = append(a.Holds, mockai.Hold{At: mockai.BeforeHeaders(), Gate: late})
				}
				if err := n.mocks[name].SetAnswer(mockai.Generate, a); err != nil {
					t.Fatal(err)
				}
			}
			books := &judge{}
			n.scripts["books"] = books
			n.serve(append(append(docs, tt.more...), budgetPolicy("budget", "10000", "1"),
				stepRoute("POST", "aggregate", "timeout: 9s, policies: [{name: books}, {name: budget}]", first, tt.second))...)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			var wait sync.WaitGroup
			if tt.late != "" {
				wait.Go(func() {
					defer late.Open()
					if err := never.Wait(ctx, 1); err != nil {
						t.Error(err)
					}
				})
			}
			if tt.end != nil {
				wait.Go(func() {
					if err := never.Wait(ctx, 2); err != nil {
						t.Error(err)
					}
					if got := store.spent(t, "budget"); got != reservedBoth { //nolint:contextcheck // the test reads the counters, not the request.
						t.Errorf("the budget holds %+v while the providers answer, want %+v", got, reservedBoth)
					}
					tt.end(n, leave)
				})
			}
			body := tt.body
			if body == "" {
				body = prompt
			}
			res := n.do(n.chatRequest(body).WithContext(ctx))
			wait.Wait()
			switch {
			case tt.code != "":
				wantProblem(t, res, tt.status, tt.code)
			case res.aborted != (tt.status == 0) || !res.aborted && res.Code != tt.status:
				t.Errorf("%d %s, aborted: %t, want %d", res.Code, res.Body, res.aborted, tt.status)
			}
			if got := attemptsOf(books.records); !slices.Equal(got, tt.attempts) {
				t.Errorf("the attempts are %q, want %q", got, tt.attempts)
			}
			store.settle(t, 1)
			if got := store.spent(t, "budget"); got != tt.used {
				t.Errorf("the request is charged %+v, want %+v", got, tt.used)
			}
			if got := store.trips.Load(); got != 1 {
				t.Errorf("%d round trips, want one for both steps", got)
			}
		})
	}
}

// TestBudgetOfPictures: nobody knows the size of a picture that the body only names, so an
// ai.token-budget reserves limits.maxInputTokens of its model for each step that sends one,
// and is settled at what the steps have used. A budget that does not cover the limits denies
// the request, and a model without a limit is not asked.
func TestBudgetOfPictures(t *testing.T) {
	const (
		path    = "/v1/chat/completions"
		picture = `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://images.example.com/bee.png"}}]}]}`
	)
	// seeing and looking are what the models with a limit reserve at the prices of comparing,
	// and blind what deep does, which has none: all bytes of the body count as a third of a
	// token, at the ratio of 2.
	seeing, looking := spending{2000 + 30, 2000*2 + 30*8}, spending{5000 + 40, 5000*3 + 40*15}
	unlimited := int64(2*len(picture)+2) / 3
	blind := spending{unlimited + 40, unlimited*3 + 40*15}
	for _, tt := range []struct {
		name string
		// second is the Upstream of the second step, and tokens the limit of the budget.
		second, tokens string
		// asked are the providers that get a call.
		asked  []string
		status int
		code   string
		// held is what the budget holds while they answer, and used what it is charged.
		held, used spending
	}{
		{
			"two models with a limit", "looking", "7070",
			[]string{"one", "two"},
			200, "",
			spending{seeing.tokens + looking.tokens, seeing.micros + looking.micros},
			spending{900 + 3 + 800 + 5, 900 + 3*4 + 800*3 + 5*15},
		},
		{"a budget that does not cover both limits", "looking", "7069", nil, 429, "RZ-AI-006", spending{}, spending{}},
		{
			"an optional step whose model has no limit", "deep", "10000",
			[]string{"one"},
			200, "",
			spending{seeing.tokens + blind.tokens, seeing.micros + blind.micros},
			spending{900 + 3, 900 + 3*4},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, store := newBudgetedModelNode(t, "")
			docs, gate := comparing(n), mockai.NewGate()
			defer gate.Open()
			for name, u := range map[string]ai.Usage{"one": {Input: 900, Output: 3}, "two": {Input: 800, Output: 5}} {
				if err := n.mocks[name].SetAnswer(mockai.Generate, mockai.Answer{Usage: &u, Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}}); err != nil {
					t.Fatal(err)
				}
			}
			for name, spec := range map[string][]string{"seeing": {"2000, maxOutputTokens: 30", "one", "spare"}, "looking": {"5000, maxOutputTokens: 40", "two"}} {
				docs = append(docs, aiModel(name, "limits: {maxInputTokens: "+spec[0]+"}", spec[1:]...), choosing("ask-"+name, name),
					aiUpstreamNamed(name, v1alpha1.AISurfaceOpenAI, "retries: {attempts: 0}, policies: [{name: ask-"+name+"}]", name))
			}
			n.serve(append(docs, budgetPolicy("budget", tt.tokens, "1"), stepRoute("POST", "aggregate", "policies: [{name: budget}]",
				modelStep("first", "seeing", path, "group: first"), modelStep("second", tt.second, path, "group: second, optional: true")))...)
			var wait sync.WaitGroup
			if len(tt.asked) != 0 {
				wait.Go(func() {
					defer gate.Open()
					if err := gate.Wait(t.Context(), len(tt.asked)); err != nil {
						t.Error(err)
					}
					if got := store.spent(t, "budget"); got != tt.held {
						t.Errorf("the budget holds %+v while the providers answer, want %+v", got, tt.held)
					}
				})
			}
			res := n.do(n.chatRequest(picture))
			wait.Wait()
			if tt.code != "" {
				wantProblem(t, res, tt.status, tt.code)
			} else {
				if res.Code != tt.status {
					t.Errorf("%d %s, want %d", res.Code, res.Body, tt.status)
				}
				store.settle(t, 1)
			}
			if got := store.spent(t, "budget"); got != tt.used {
				t.Errorf("the request is charged %+v, want %+v", got, tt.used)
			}
			for _, name := range []string{"one", "spare", "two"} {
				if calls := n.mocks[name].Calls(); (len(calls) == 1) != slices.Contains(tt.asked, name) || len(calls) == 1 && !strings.Contains(string(calls[0].Body), "bee.png") {
					t.Errorf("the provider %s has got %+v, want the picture where it is one of %q", name, calls, tt.asked)
				}
			}
		})
	}
}

// TestBudgetsThatDenyModelSteps: where one budget of the Route does not cover all steps, no
// provider is asked for any of them, and nothing stays charged, in another budget neither.
func TestBudgetsThatDenyModelSteps(t *testing.T) {
	const path = "/v1/chat/completions"
	for _, tt := range []struct {
		name string
		// budget is the first Policy, and tight the one behind it.
		budget, tight string
		// asked is how many requests the budgets cover first. The one after them takes so
		// many round trips to deny, and so many of its reservations go back.
		asked, trips, released int
	}{
		{"a budget that covers one step and not both", budgetPolicy("budget", "90", "1"), "", 0, 1, 0},
		{"an amount that covers one step and not both", budgetPolicy("budget", "10000", "0.0008"), "", 0, 1, 0},
		{"a budget that another request has used", budgetPolicy("budget", "130", "1"), "", 1, 1, 0},
		{"the second of two budgets", budgetPolicy("budget", "10000", "1"), budgetPolicy("tight", "90", "1"), 0, 1, 0},
		{"the second of two budgets that another request has used", budgetPolicy("budget", "10000", "1"), budgetPolicy("tight", "130", "1"), 1, 1, 0},
		{
			"the second of two budgets that share no hash tag", budgetPolicy("budget", "10000", "1"),
			document("Policy", "tight", "{type: ai.token-budget, config: {key: request.path, limits: [{tokens: 90, window: 1h}]}}"), 0, 2, 1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, store := newBudgetedModelNode(t, "")
			docs, policies := append(comparing(n), tt.budget), []string{"{name: budget}"}
			if tt.tight != "" {
				docs, policies = append(docs, tt.tight), append(policies, "{name: tight}")
			}
			for _, name := range []string{"one", "two"} {
				if err := n.mocks[name].SetAnswer(mockai.Generate, mockai.Answer{Usage: &ai.Usage{Input: 5, Output: 5}}); err != nil {
					t.Fatal(err)
				}
			}
			n.serve(append(docs, stepRoute("POST", "aggregate", "policies: ["+strings.Join(policies, ", ")+"]",
				modelStep("first", "quick", path, "group: first"), modelStep("second", "deep", path, "group: second")))...)
			for range tt.asked {
				if res := n.do(n.chatRequest(prompt)); res.Code != http.StatusOK {
					t.Fatalf("%d %s, want an answer within the budgets", res.Code, res.Body)
				}
				store.settle(t, len(policies))
			}
			before := store.trips.Load()
			res := n.do(n.chatRequest(prompt))
			if wantProblem(t, res, http.StatusTooManyRequests, "RZ-AI-006"); res.Header().Get("Retry-After") != "3600" {
				t.Errorf("Retry-After = %q, want the hour of the window", res.Header().Get("Retry-After"))
			}
			store.settle(t, tt.released)
			if got := store.trips.Load() - before; got != int64(tt.trips) {
				t.Errorf("%d round trips, want %d", got, tt.trips)
			}
			for i, name := range []string{"budget", "tight"}[:len(policies)] {
				if got := store.spent(t, name).tokens; got != int64(tt.asked*20) && (i == 0 || tt.asked != 0) {
					t.Errorf("the Policy %s holds %d tokens, want the %d of the requests before", name, got, tt.asked*20)
				}
			}
			if one, two := len(n.mocks["one"].Calls()), len(n.mocks["two"].Calls()); one != tt.asked || two != tt.asked {
				t.Errorf("the providers have got %d and %d calls, want %d each", one, two, tt.asked)
			}
			if recs := n.alog.Records(); recs[len(recs)-1].Code != "RZ-AI-006" || recs[len(recs)-1].Attempts != 0 {
				t.Errorf("the access record is %+v, want RZ-AI-006 after no attempt", recs[len(recs)-1])
			}
		})
	}
}

// TestBudgetCountsWhatLooksLikeMedia: a Consumer whose quota is nearly used does not get past
// it with input that looks like media, or like nothing at all, where the API takes any
// JSON. The quota refuses the request before a provider hears of it, and still covers what
// is left.
func TestBudgetCountsWhatLooksLikeMedia(t *testing.T) {
	const path = "/v1/chat/completions"
	letters, sum := strings.Repeat("abcdefgh", 3000), sha256.Sum256([]byte(callerKey))
	schema := func(of string) string {
		return `"tools":[{"type":"function","function":{"name":"f","parameters":` + of + `}}]`
	}
	for name, more := range map[string]string{
		"sound in the schema of a tool": schema(`{"input_audio":"` + letters + `"}`),
		"an image in metadata":          `"metadata":{"image_url":{"url":"data:image/png;base64,` + letters + `"}}`,
		"literals":                      schema(`{"enum":[null` + strings.Repeat(",null", 5000) + `]}`),
		"long numbers":                  `"metadata":{"a":[1` + strings.Repeat(strings.Repeat("0", 999)+",1", 20) + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			n, store := newBudgetedModelNode(t, "")
			docs := comparing(n)
			for _, name := range []string{"one", "two"} {
				if err := n.mocks[name].SetAnswer(mockai.Generate, mockai.Answer{Usage: &ai.Usage{Input: 2900, Output: 30}}); err != nil {
					t.Fatal(err)
				}
			}
			n.serve(append(docs,
				document("Consumer", "acme", `{credentials: {apiKeys: [{name: main, hash: "sha256:`+hex.EncodeToString(sum[:])+`"}]}, quotas: [{name: models, unit: tokens, limit: 10000, window: 24h}]}`),
				document("Policy", "keys", "{type: auth.api-key, config: {}}"),
				document("Policy", "budget", "{type: ai.token-budget, config: {consumerQuota: models}}"),
				stepRoute("POST", "aggregate", "policies: [{name: keys}, {name: budget}]",
					modelStep("first", "quick", path, "group: first"), modelStep("second", "deep", path, "group: second")))...)
			send := func(body string) result { return n.do(n.chatRequest(body, "X-Api-Key", callerKey)) }
			if res := send(prompt); res.Code != http.StatusOK {
				t.Fatalf("%d %s, want an answer within the quota", res.Code, res.Body)
			}
			store.settle(t, 1)
			wantProblem(t, send(strings.TrimSuffix(prompt, "}")+","+more+"}"), http.StatusTooManyRequests, "RZ-AI-006")
			if one, two := len(n.mocks["one"].Calls()), len(n.mocks["two"].Calls()); one != 1 || two != 1 {
				t.Errorf("the providers have got %d and %d calls, want none but those of the first request", one, two)
			}
			if res := send(prompt); res.Code != http.StatusOK {
				t.Errorf("%d %s, want an answer from what is left of the quota", res.Code, res.Body)
			}
			store.settle(t, 1)
		})
	}
}

// TestReplayOfBudgetedModelSteps: a replay for the Response Cache runs no Policy that would
// reserve, and charges no budget. Its steps have their shares all the same, so each sends
// the output cap that it sends for a client.
func TestReplayOfBudgetedModelSteps(t *testing.T) {
	const path = "/v1/chat/completions"
	n, store := newBudgetedModelNode(t, "")
	n.serve(append(comparing(n), budgetPolicy("budget", "10000", "1"), stepRoute("POST", "aggregate", "policies: [{name: budget}]",
		modelStep("first", "quick", path, "group: first"), modelStep("second", "deep", path, "group: second")))...)
	res := n.replay("digest", "", n.chatRequest(prompt))
	if res.Code != http.StatusOK || contentOf(t, res.Body.Bytes(), "first") == "" || contentOf(t, res.Body.Bytes(), "second") == "" {
		t.Errorf("%d %s, want the answers of both", res.Code, res.Body)
	}
	for name, want := range map[string]string{"one": `"max_completion_tokens":30`, "two": `"max_tokens":40`} {
		if calls := n.mocks[name].Calls(); len(calls) != 1 || !strings.Contains(string(calls[0].Body), want) {
			t.Errorf("the provider %s has got %+v, want one call with %s", name, calls, want)
		}
	}
	if got := store.spent(t, "budget"); got != (spending{}) || store.trips.Load() != 0 {
		t.Errorf("the replay is charged %+v in %d round trips, want nothing", got, store.trips.Load())
	}
}
