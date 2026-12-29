// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/gateway/admin"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
)

// Documents of the rules that model routing meets on a Route.
const (
	heldStreamDoc    = "docs/architecture/06-ai-llm-gateway.md#guardrail-hooks"
	dataResidencyDoc = "docs/architecture/06-ai-llm-gateway.md#data-residency-routing"
	estimatesDoc     = "docs/architecture/06-ai-llm-gateway.md#authoritative-usage-and-estimates"
)

// holding is a Policy that reads the body of a response whole, so the Node holds
// every stream of its Route to the last event, as it does for a guardrail with
// streaming: buffer.
const holding = `
  type: transform.response
  when: 'response.body == null'
  config:
    set: [{target: header, name: x-held, valueExpression: '"true"'}]`

// openAIEnd is the last event of a stream of Chat Completions.
const openAIEnd = "data: [DONE]\n\n"

// TestModelRoutingHeldStream checks the streams of a Route that holds them: the
// client gets one whole, as a response of known length, and a candidate whose stream
// breaks off after content gives way to the next one, since nothing of it has gone to
// the client.
func TestModelRoutingHeldStream(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", heldStreamDoc)
	n := runMatrix(t, routedOptions{upstream: retried, policy: holding}, []matrixRow{
		{name: "whole", body: streamed, tried: []string{first}, code: "first."},
		{
			name: "cut-after-content", one: broken(mockai.AfterPiece(1), mockai.Cut, ""),
			body: streamed, tried: []string{first, second}, class: "pre_content",
		},
		{
			name: "error-event-after-content", from: west, one: broken(mockai.AfterPiece(1), mockai.Report, mockai.Overloaded),
			body: streamed, tried: []string{first, second}, class: "pre_content",
		},
		{
			name: "cut-everywhere", one: broken(mockai.AfterPiece(1), mockai.Cut, ""), two: broken(mockai.AfterPiece(1), mockai.Cut, ""),
			body: streamed, tried: []string{first, second}, status: http.StatusBadGateway, code: "RZ-AI-005", class: "pre_content",
		},
		{
			// The cap of the request is 100 tokens.
			name: "over-the-cap", one: mockai.Answer{Text: slices.Repeat([]string{"wait "}, 120)},
			body: streamed, tried: []string{first}, status: http.StatusBadGateway, code: "RZ-AI-008",
		},
	})
	t.Run("one-answer", func(t *testing.T) {
		for _, name := range []string{"whole", "cut-after-content"} {
			r := n.complete(t, name, streamed)
			if got := strings.Count(string(r.Body), "The answer of the "); got != 1 || !strings.HasSuffix(string(r.Body), openAIEnd) {
				t.Errorf("%s: the client got the start of %d answers, want one whole stream: %q", name, got, r.Body)
			}
			if got := r.Header.Get("Content-Length"); got != strconv.Itoa(len(r.Body)) || r.Header.Get("Content-Type") != eventStreamType {
				t.Errorf("%s: header %v, want an event stream of %d bytes", name, r.Header, len(r.Body))
			}
		}
	})
}

// TestModelRoutingHeldStreamTime checks the time of a stream that the Node holds:
// perTryTimeout ends with its first content event, and the timeout of the Route
// bounds the rest.
func TestModelRoutingHeldStreamTime(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", heldStreamDoc)
	const attempt, all = 30 * time.Minute, time.Hour
	gates := []*mockai.Gate{mockai.NewGate(), mockai.NewGate()}
	models := make([]routedModel, len(gates))
	for i, name := range []string{"slow", "stalled"} {
		models[i] = routedModel{name: name, candidates: []routedCandidate{{provider: north, answer: mockai.Answer{
			Text: []string{"The answer of the ", "first."}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gates[i]}},
		}}, {provider: south}}}
	}
	n := startRouted(t, routedOptions{
		policy: holding, route: "\n  timeout: " + all.String(), upstream: "\n  retries: {attempts: 0, perTryTimeout: " + attempt.String() + "}",
	}, models...)
	ctx := guard(t, exchangeGuard)
	traces := []string{newTraceID(t), newTraceID(t)}
	answers := make([]func() *response, len(models))
	for i, m := range models {
		answers[i] = n.ask(ctx, t, h1, completion(m.name, traces[i], streamed))
		if err := gates[i].Wait(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	// What a provider has sent, the Node may not have read yet. It holds a stream once
	// the metric counts it, and each look at that moves the clock by a second or so.
	for n.metrics(ctx, t).Sum("ruralz_sse_buffered_total", promtext.L("route", "routed")) < float64(len(models)) {
		select {
		case <-ctx.Done():
			t.Fatal("the Node does not hold the streams")
		case <-time.After(topology.PollInterval):
		}
	}
	if err := n.top.Advance(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	gates[0].Open()
	routed{answers[0](), n.attempts(t, traces[0])}.want(t, http.StatusOK, "first.", first)
	if err := n.top.Advance(ctx, all-attempt); err != nil {
		t.Fatal(err)
	}
	routed{answers[1](), n.attempts(t, traces[1])}.want(t, http.StatusGatewayTimeout, "RZ-RT-034", first)
	for _, m := range models {
		if got := n.calls(m, 1); got != 0 {
			t.Errorf("the provider of the second candidate of %s got %d calls, want none", m.name, got)
		}
	}
}

// TestModelRoutingLocalDecisions checks the refusals that the Node decides on its own:
// no candidate is asked, no Provider Fallback counts, and one that comes before the
// Policies reserves nothing.
func TestModelRoutingLocalDecisions(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", providerFallbackDoc)
	const output = "maxOutputTokens: 100"
	pair := []routedCandidate{{provider: north}, {provider: south}}
	models := []routedModel{
		{name: "fitting", more: "\n  limits: {" + output + "}", candidates: pair},
		{name: "small", more: "\n  limits: {maxInputTokens: 2, " + output + "}", candidates: pair},
		{name: "elsewhere", more: "\n  limits: {" + output + "}\n  allowedRegions: [eu]", candidates: pair},
	}
	n := startRouted(t, routedOptions{upstream: retried, env: []string{"RURALZ_REGION=us"}, policy: `
  type: ai.token-budget
  config:
    limits:
      - {tokens: 50, window: 1h}`}, models...)
	for _, c := range []struct {
		name, model string
		status      int
		code        string
		// reserving says that the request got as far as the Token Budget.
		reserving bool
	}{
		{"unknown-model", "unknown", http.StatusNotFound, "RZ-AI-001", false},
		{"too-long", "small", http.StatusBadRequest, "RZ-AI-003", false},
		{"no-budget-left", "fitting", http.StatusTooManyRequests, "RZ-AI-006", true},
		{"wrong-region", "elsewhere", http.StatusForbidden, "RZ-AI-015", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			decisions := func() float64 {
				return n.metrics(guard(t, exchangeGuard), t).Sum("ruralz_ai_budget_decisions_total", promtext.L("policy", "routed"))
			}
			before, trace := decisions(), newTraceID(t)
			wantProblem(t, n.do(t, h1, completion(c.model, trace, "")), c.status, c.code)
			want := 0.
			if c.reserving {
				want = 1
			}
			if got := decisions() - before; got != want {
				t.Errorf("the Token Budget decided %v times, want %v", got, want)
			}
			if got := n.record(t, trace)["code"]; got != c.code {
				t.Errorf("the access record names the code %v, want %s", got, c.code)
			}
			if !c.reserving {
				return
			}
			if got := n.attempts(t, trace); len(got) != 0 {
				t.Errorf("the usage record holds the attempts %+v, want none", got)
			}
		})
	}
	n.wantAlone(t)
}

// TestModelRoutingLongPrompt checks limits.maxInputTokens for prompts that are too long to
// encode whole. Samples say how many tokens they have, so one within the limit is served
// though its tokens are long ones, and one beyond it is refused.
func TestModelRoutingLongPrompt(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", estimatesDoc)
	m := routedModel{name: "long", more: "\n  limits: {maxInputTokens: 180000}", candidates: []routedCandidate{{provider: north}}}
	n := startRouted(t, routedOptions{}, m)
	for _, c := range []struct {
		// tokens are those of the prompt, of 4 bytes each.
		tokens, status int
		code           string
	}{
		{160_000, http.StatusOK, ""},
		{200_000, http.StatusBadRequest, "RZ-AI-003"},
	} {
		r := completion(m.name, newTraceID(t), "")
		r.Body = bytes.Replace(r.Body, []byte("Which candidate answers?"), bytes.Repeat([]byte(" the"), c.tokens), 1)
		got := n.do(t, h1, r)
		if c.code != "" {
			wantProblem(t, got, c.status, c.code)
		} else if got.Status != c.status {
			t.Errorf("a prompt of %d tokens gets %d: %s", c.tokens, got.Status, got.Body)
		}
	}
	if got := n.calls(m, 0); got != 1 {
		t.Errorf("the provider got %d calls, want 1", got)
	}
}

// TestModelRoutingGuardrailBlock checks that a guardrail that refuses a request
// decides on its own too.
func TestModelRoutingGuardrailBlock(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", providerFallbackDoc)
	m := routedModel{name: "guarded", candidates: []routedCandidate{{provider: north}, {provider: south}}}
	n := startRouted(t, routedOptions{upstream: retried, policy: `
  type: ai.guardrail
  config:
    detectors: [{name: asked, denyList: [which candidate]}]`}, m)
	for _, more := range []string{"", streamed} {
		trace := newTraceID(t)
		wantProblem(t, n.do(t, h1, completion(m.name, trace, more)), http.StatusBadRequest, "RZ-AI-010")
		if got := n.attempts(t, trace); len(got) != 0 {
			t.Errorf("the usage record holds the attempts %+v, want none", got)
		}
	}
	n.wantAlone(t)
}

// wantAlone checks that no request has asked a provider or counted as a Provider
// Fallback.
func (n *routedNode) wantAlone(t testing.TB) {
	t.Helper()
	for name, a := range n.accounts {
		if got := a.mock.Calls(); len(got) != 0 {
			t.Errorf("the provider %s got %d calls, want none", name, len(got))
		}
	}
	if got := n.metrics(guard(t, exchangeGuard), t).Sum("ruralz_ai_fallbacks_total", nil); got != 0 {
		t.Errorf("ruralz_ai_fallbacks_total is %v, want 0", got)
	}
}

// TestModelRoutingRegion checks allowedRegions against the Region of a Node, which it
// has from its environment: one in the list serves the model, one outside it or
// without a Region does not, and an empty list allows none.
func TestModelRoutingRegion(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", dataResidencyDoc)
	open := routedModel{name: "open", candidates: []routedCandidate{{provider: north}}}
	listed := routedModel{name: "listed", more: "\n  allowedRegions: [eu, eu-central-1]", candidates: open.candidates}
	for _, c := range []struct {
		name   string
		env    []string
		serves bool
	}{
		{"in-the-list", []string{"RURALZ_REGION=eu-central-1"}, true},
		{"outside-the-list", []string{"RURALZ_REGION=eu-central-2"}, false},
		{"no-region", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			n := startRouted(t, routedOptions{env: c.env}, open, listed)
			n.complete(t, open.name, "").want(t, http.StatusOK, "first.", first)
			if c.serves {
				n.complete(t, listed.name, "").want(t, http.StatusOK, "first.", first)
				return
			}
			wantProblem(t, n.do(t, h1, completion(listed.name, newTraceID(t), "")), http.StatusForbidden, "RZ-AI-015")
			if got := n.calls(listed, 0); got != 0 {
				t.Errorf("the provider got %d calls for the model, want none", got)
			}
		})
	}
}

// TestModelRoutingSharedModel checks two Routes whose Upstreams serve one AIModel: a
// candidate that reached a limit on the one is left alone on the other.
func TestModelRoutingSharedModel(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", modelRoutingDoc)
	other := [2]string{"X-Route", "other"}
	m := routedModel{name: "shared", candidates: []routedCandidate{
		{provider: north, answer: failing(mockai.RateLimited, "Retry-After", "600")}, {provider: south},
	}}
	n := startRouted(t, routedOptions{other: true}, m)
	n.complete(t, m.name, "").want(t, http.StatusOK, "second.", first, second)
	n.complete(t, m.name, "", other).want(t, http.StatusOK, "second.", second)
	if err := n.top.Advance(guard(t, exchangeGuard), 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	n.complete(t, m.name, "", other).want(t, http.StatusOK, "second.", first, second)
	n.complete(t, m.name, "").want(t, http.StatusOK, "second.", second)
}

// TestModelRoutingRevisionUnderWay checks a Hot Reload that gives an AIModel other
// candidates while requests run: each ends on the candidates of the Revision it began
// with, and what they learn of those is there again when a later Revision names them,
// as long as one of the requests holds on to the first Revision.
func TestModelRoutingRevisionUnderWay(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", modelRoutingDoc)
	content, headers := mockai.NewGate(), mockai.NewGate()
	limited := failing(mockai.RateLimited, "Retry-After", "600")
	limited.Holds = []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: headers}}
	reading := routedModel{name: "reading", candidates: []routedCandidate{{provider: north, answer: mockai.Answer{
		Text: []string{"The answer of the ", "first."}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: content}},
	}}}}
	waiting := routedModel{name: "waiting", candidates: []routedCandidate{{provider: north, answer: limited}, {provider: south}}}
	n := startRouted(t, routedOptions{}, reading, waiting)
	ctx := guard(t, exchangeGuard)
	traces := []string{newTraceID(t), newTraceID(t)}
	stream := n.ask(ctx, t, h1, completion(reading.name, traces[0], streamed))
	if err := content.Wait(ctx, 1); err != nil {
		t.Fatal(err)
	}
	document := n.ask(ctx, t, h1, completion(waiting.name, traces[1], ""))
	if err := headers.Wait(ctx, 1); err != nil {
		t.Fatal(err)
	}

	moved := []routedModel{
		{name: reading.name, candidates: []routedCandidate{{provider: west}}}, {name: waiting.name, candidates: []routedCandidate{{provider: west}}},
	}
	for _, m := range moved {
		n.answer(t, m, 0, mockai.Answer{})
	}
	n.reload(t, n.bundle(moved...))
	n.complete(t, waiting.name, "").want(t, http.StatusOK, "first.", first)
	if got := n.calls(moved[1], 0); got != 1 {
		t.Errorf("the provider that the new Revision names got %d calls, want 1", got)
	}
	headers.Open()
	routed{document(), n.attempts(t, traces[1])}.want(t, http.StatusOK, "second.", first, second)

	back := waiting
	back.more = "\n  limits: {maxAttempts: 3}"
	n.reload(t, n.bundle(reading, back))
	n.complete(t, waiting.name, "").want(t, http.StatusOK, "second.", second)
	content.Open()
	r := routed{stream(), n.attempts(t, traces[0])}
	r.want(t, http.StatusOK, "first.", first)
	if !strings.HasSuffix(string(r.Body), openAIEnd) || r.attempts[0].Settlement != usage.SettlementReported {
		t.Errorf("the stream under way ended as %q with %q, want a whole one", r.attempts[0].Settlement, r.Body)
	}

	// Without a request or a Revision that names the candidate, the Node forgets it.
	n.reload(t, n.bundle(moved...))
	n.waitAlone(t)
	n.answer(t, waiting, 0, mockai.Answer{})
	n.reload(t, n.bundle(reading, waiting))
	n.complete(t, waiting.name, "").want(t, http.StatusOK, "first.", first)
}

// waitAlone waits until the Node holds the snapshot of its active Revision alone.
func (g *gateway) waitAlone(t testing.TB) {
	t.Helper()
	ctx := guard(t, exchangeGuard)
	for {
		resp, err := g.node.Admin(ctx, admin.PathSnapshots)
		if err != nil {
			t.Fatalf("waiting for the snapshots of earlier Revisions to go: %v", err)
		}
		var doc adminapi.Snapshots
		if err := json.Unmarshal(resp.Body, &doc); err != nil {
			t.Fatalf("%s %q: %v", admin.PathSnapshots, resp.Body, err)
		}
		if len(doc.Snapshots) == 1 {
			return
		}
		time.Sleep(clockTick)
	}
}
