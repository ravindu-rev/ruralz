// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package statestore

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// What each step of a stepsRoute reserves for its stepsBody, in tokens and in
// millionths of a USD: the text and, at 3 bytes a token, the 41 other bytes, and the
// output cap of its AIModel (docs/architecture/06-ai-llm-gateway.md "Several models in one
// Route").
const (
	stepInput  = askInput + 14
	stepTokens = stepInput + askOutput
	stepSpend  = stepInput*5/2 + askOutput*10
)

// stepsBody returns the body of a client that leaves the choice of a model to the steps.
func stepsBody() []byte {
	return []byte(`{"messages":[{"role":"user","content":"` + prompt(askInput) + `"}]}`)
}

// stepsRoute returns the documents of the Route name, whose aggregate asks each of models
// in a step of its own, with the fields more, through an Upstream that gives the request
// its model.
func stepsRoute(name string, models []string, more string, policies ...string) []string {
	spec := []string{"match:", "  path: {prefix: /}", "  headers: [{name: x-route, exact: " + name + "}]", "policies:"}
	for _, p := range policies {
		spec = append(spec, "  - name: "+p)
	}
	spec = append(spec, "composition:", "  mode: aggregate", "  steps:")
	var docs []string
	for _, m := range models {
		up := name + "-" + m
		spec = append(spec, "    - {name: "+m+", upstream: "+up+", path: "+chatPath+", group: "+m+more+"}")
		docs = append(docs, policy(up, "transform.request", `config: {set: [{target: body, name: model, valueExpression: "'`+m+`'"}]}`),
			document("Upstream", up, "protocol: ai", "ai: {surface: openai, models: [{name: "+m+"}]}", "retries: {attempts: 0}", "policies: [{name: "+up+"}]"))
	}
	return append(docs, document("Route", name, spec...))
}

// TestTokenBudgetNodeSteps checks what an aggregate that asks two models costs a budget in
// tokens and one in currency (docs/architecture/06-ai-llm-gateway.md "Several models in one
// Route"): while the providers answer one reservation holds what both steps may use, and
// at the end the one settlement charges what both have used, whatever has become of each.
func TestTokenBudgetNodeSteps(t *testing.T) {
	failed, silent := mockai.Answer{Failure: mockai.Broken}, answering()
	silent.UsageAt = mockai.UsageNever
	cases := []struct {
		name string
		// first and second are the answers to the steps. That of the first never comes where
		// stays is set.
		first, second mockai.Answer
		stays         bool
		// more are further fields of both steps.
		more string
		// leaves says that the client leaves while it waits for both.
		leaves bool
		status int
		code   string
		// tokens and spend are what the request is charged.
		tokens, spend int64
	}{
		{name: "both-answer", first: answering(), second: answering(), status: http.StatusOK, tokens: 2 * usedTokens, spend: 2 * usedSpend},
		{
			name: "one-without-usage", first: silent, second: answering(), status: http.StatusOK,
			tokens: stepTokens + usedTokens, spend: stepSpend + usedSpend,
		},
		{name: "an-optional-one-fails", first: answering(), second: failed, more: ", optional: true", status: http.StatusOK, tokens: usedTokens, spend: usedSpend},
		{
			name: "one-fails-beside-the-other", first: answering(), stays: true, second: failed, status: http.StatusBadGateway, code: "RZ-AI-005",
			tokens: stepTokens, spend: stepSpend,
		},
		{name: "the-client-leaves", first: answering(), stays: true, second: answering(), leaves: true, tokens: 2 * stepTokens, spend: 2 * stepSpend},
	}
	e := newAIEnv(t, envOptions{})
	type gates struct{ first, second *mockai.Gate }
	held := map[string]gates{}
	var models []aiModel
	docs := []string{caseBudget(quotaWindow(time.Now()))}
	for _, c := range cases {
		g := gates{mockai.NewGate(), mockai.NewGate()}
		c.first.Holds = []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: g.first}}
		c.second.Holds = []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: g.second}}
		held[c.name] = g
		asked := []string{c.name + "-1", c.name + "-2"}
		models = append(models,
			aiModel{name: asked[0], candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", c.first}}},
			aiModel{name: asked[1], candidates: []aiCandidate{{v1alpha1.AIDialectAnthropic, "", c.second}}})
		docs = append(docs, stepsRoute(c.name, asked, c.more, "budget")...)
	}
	n := e.startAI(1, append(e.serve(models...), docs...))[0]
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			req := e.request(ctx, n, c.name, chatPath, stepsBody(), "X-Case", c.name)
			var r response
			ended := make(chan error, 1)
			go func() {
				var err error
				r, err = roundTrip(e.client, req)
				ended <- err
			}()
			g := held[c.name]
			for _, gate := range []*mockai.Gate{g.first, g.second} {
				if err := gate.Wait(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
			}
			e.holds("both steps are under way", c.name, 1, spent(2*stepTokens, 2*stepSpend))
			if c.leaves {
				leave()
			} else {
				g.second.Open()
			}
			if !c.stays {
				g.first.Open()
			}
			switch err := <-ended; {
			case c.leaves:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("the client that left got %v (%v)", r, err)
				}
			case err != nil:
				t.Fatal(err)
			default:
				expect(t, "the request", r, c.status, c.code)
			}
			e.holds("the request is settled", c.name, 0, spent(c.tokens, c.spend))
		})
	}
}

// TestTokenBudgetNodesSteps checks that Nodes on one State Store admit an aggregate whole
// or not at all: of the requests that ask them at once as many are served as the budget
// covers with both their steps, and the providers get no call for a step of any other.
func TestTokenBudgetNodesSteps(t *testing.T) {
	const covered, asked = 7, 20
	gate := mockai.NewGate()
	answer := answering()
	answer.Holds = []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}
	e := newAIEnv(t, envOptions{})
	// Beside the reservations of the covered requests there is room for one step.
	const limit = covered*2*stepTokens + stepTokens
	docs := append(e.serve(
		aiModel{name: "small", candidates: []aiCandidate{{v1alpha1.AIDialectOpenAI, "", answer}}},
		aiModel{name: "large", candidates: []aiCandidate{{v1alpha1.AIDialectAnthropic, "", answer}}},
	), policy("shared", "ai.token-budget", tokenLimits("x-case", limit, quotaWindow(time.Now()))))
	nodes := e.startAI(2, append(docs, stepsRoute("both", []string{"small", "large"}, "", "shared")...))
	answers := make(chan response, asked)
	ask := func(n *topology.Node) {
		r, err := e.sendTo(n, e.client, http.MethodPost, chatPath, stepsBody(), aiHeader("both", []string{"X-Case", "steps"})...)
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
	e.holds("the admitted requests are under way", "steps", covered, tallies{"rz:tb:shared:tokens": covered * 2 * stepTokens})
	gate.Open()
	for range covered {
		r := <-answers
		expect(t, "a request within the budget", r, http.StatusOK, "")
		if body := string(r.body); !strings.Contains(body, `"small":`) || !strings.Contains(body, `"large":`) {
			t.Errorf("a request within the budget gets %s, want both answers", body)
		}
	}
	e.holds("the admitted requests are settled", "steps", 0, tallies{"rz:tb:shared:tokens": covered * 2 * usedTokens})
	if got := e.calls(); got != covered*2 {
		t.Errorf("the providers got %d calls, want %d", got, covered*2)
	}
}
