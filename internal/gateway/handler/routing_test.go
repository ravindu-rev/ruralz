// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// logged is the telemetry of a Gateway that traces every request and logs none but those
// that accessLog.when does not decide about.
const logged = `telemetry: {traceSampling: 1, accessLog: {when: "false"}}`

// limited has every request to m refused for its rate limit.
func limited(t *testing.T, m *mockai.Server) {
	t.Helper()
	if err := m.SetAnswer(mockai.Generate, mockai.Answer{Failure: mockai.RateLimited}); err != nil {
		t.Fatal(err)
	}
}

// TestFallbackIsRecorded covers what a Node says of a Provider Fallback: the usage record
// in the access record has both attempts with their providers and how each was settled,
// the server span the virtual model and the candidates that were tried, and the metrics
// one fallback from the one provider to the other
// (docs/architecture/10-observability.md "AI observability"). The record is written
// whatever accessLog.when selects.
func TestFallbackIsRecorded(t *testing.T) {
	n := newModelNode(t, "")
	n.gateway = logged
	limited(t, n.provider("acme", v1alpha1.AIDialectOpenAI, ""))
	n.provider("side", v1alpha1.AIDialectAnthropic, `pricing: {currency: USD, version: "7", models: [{model: side-model, inputPerMillionTokens: "2", outputPerMillionTokens: "4"}]}`)
	n.serve(aiModel("support", "limits: {maxOutputTokens: 64}", "acme", "side"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "support"), aiRoute(""))
	if res := n.do(n.chatRequest(asking("support", ""))); res.Code != http.StatusOK {
		t.Fatalf("%d %s, want the answer of side", res.Code, res.Body)
	}

	rec := n.record()
	if len(rec.AI) != 1 || len(rec.AI[0].Attempts) != 2 {
		t.Fatalf("the access record has the calls %+v, want one with two attempts", rec.AI)
	}
	side := rec.AI[0].Attempts[1]
	want := usage.Record{AIModel: "support", Attempts: []usage.Attempt{
		{Candidate: "acme", Provider: "acme", Model: "acme-model", Settlement: usage.SettlementFailed, ErrorClass: "rate_limit"},
		{Candidate: "side", Provider: "side", Model: "side-model", Settlement: usage.SettlementReported, Usage: side.Usage, Currency: "USD", PricingVersion: "7", Cost: side.Cost},
	}}
	if !reflect.DeepEqual(rec.AI[0], want) || side.Usage == (ai.Usage{}) || side.Cost.IsZero() {
		t.Errorf("the usage record is %+v, want %+v with what side has reported", rec.AI[0], want)
	}
	if rec.Upstream != "llm" || rec.Attempts != 2 {
		t.Errorf("the access record names %d attempts at %q, want 2 at llm", rec.Attempts, rec.Upstream)
	}
	spans := n.tracer.Spans("server")
	if len(spans) != 1 || spans[0].Attr(catalog.AttrGenAIRequestModel) != "support" || spans[0].Attr(catalog.AttrAICandidates) != "[support/acme support/side]" {
		t.Errorf("the server span has the model %q and the candidates %q", spans[0].Attr(catalog.AttrGenAIRequestModel), spans[0].Attr(catalog.AttrAICandidates))
	}
	if got := n.plan.AIModelHandles("chat", "support").Fallbacks(); !reflect.DeepEqual(got, map[[3]int]int64{{0, 1, emit.AIErrorRateLimit}: 1}) {
		t.Errorf("the fallbacks counted by candidates and class are %v, want one from acme to side for a rate limit", got)
	}
}

// TestCoolingCandidateOnNode covers a candidate that its provider has limited for a time:
// the next requests go past it, in this Revision and in the next one, and come back once
// the time is over. A Revision that leaves the candidate out asks the others alone.
func TestCoolingCandidateOnNode(t *testing.T) {
	n := newModelNode(t, "")
	acme := n.provider("acme", v1alpha1.AIDialectOpenAI, "")
	n.provider("side", v1alpha1.AIDialectOpenAI, "")
	both := func(spec string) []string {
		return []string{aiModel("support", spec, "acme", "side"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "support"), aiRoute("")}
	}
	asks := func(want string) {
		t.Helper()
		if res := n.do(n.chatRequest(asking("support", ""))); res.Code != http.StatusOK {
			t.Fatalf("%d %s, want an answer", res.Code, res.Body)
		}
		records := n.alog.Records()
		got := ""
		for _, a := range records[len(records)-1].AI[0].Attempts {
			got += " " + a.Candidate
		}
		if got != " "+want {
			t.Errorf("the request went to%s, want %s", got, want)
		}
	}
	n.serve(both("")...)
	if err := acme.Enqueue(mockai.Generate, mockai.Answer{Failure: mockai.RateLimited, Header: http.Header{"Retry-After": {"60"}}}); err != nil {
		t.Fatal(err)
	}
	asks("acme side")
	asks("side")
	n.serve(both("limits: {maxAttempts: 3}")...)
	n.clk.Advance(time.Minute - 1)
	asks("side")
	n.clk.Advance(1)
	asks("acme")

	if err := acme.Enqueue(mockai.Generate, mockai.Answer{Failure: mockai.RateLimited, Header: http.Header{"Retry-After": {"3600"}}}); err != nil {
		t.Fatal(err)
	}
	asks("acme side")
	n.serve(aiModel("support", "", "side"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "support"), aiRoute(""))
	asks("side")
}

// TestLimitedCandidatesOnNode covers a request for which each candidate is at a limit: its
// client learns when the first of them is back, and so does the next one, which no
// candidate gets.
func TestLimitedCandidatesOnNode(t *testing.T) {
	n := newModelNode(t, "")
	for name, after := range map[string]string{"acme": "60", "side": "20"} {
		limit := mockai.Answer{Failure: mockai.RateLimited, Header: http.Header{"Retry-After": {after}}}
		if err := n.provider(name, v1alpha1.AIDialectOpenAI, "").SetAnswer(mockai.Generate, limit); err != nil {
			t.Fatal(err)
		}
	}
	n.serve(aiModel("support", "", "acme", "side"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "support"), aiRoute(""))
	for _, then := range []struct {
		after      time.Duration
		code, back string
	}{
		{0, "RZ-AI-005", "20"},
		{5 * time.Second, "RZ-AI-004", "15"},
	} {
		n.clk.Advance(then.after)
		res := n.do(n.chatRequest(asking("support", "")))
		wantProblem(t, res, http.StatusServiceUnavailable, then.code)
		if got := res.Header().Get("Retry-After"); got != then.back {
			t.Errorf("%s later Retry-After = %q, want %q", then.after, got, then.back)
		}
	}
}

// TestConditionOfACandidate covers a candidate whose when fails for a request, as one that
// reads a field which is not there: the request goes past it, and the ai Upstream counts
// the error. One whose when is false is no error.
func TestConditionOfACandidate(t *testing.T) {
	n := newModelNode(t, "us")
	n.provider("acme", v1alpha1.AIDialectOpenAI, "")
	n.provider("side", v1alpha1.AIDialectOpenAI, "")
	n.serve(
		document("AIModel", "support", `{strategy: fallback, candidates: [{name: gold, provider: acme, model: large, when: 'request.headers["x-tier"] == "gold"'}, `+
			`{name: near, provider: acme, model: small, when: 'region == "eu"'}, {name: rest, provider: side, model: small}]}`),
		aiUpstream(v1alpha1.AISurfaceOpenAI, "", "support"), aiRoute(""),
	)
	errs := n.plan.UpstreamHandles("llm").CELErrors[emit.CELWhen]
	for i, tt := range []struct {
		fields []string
		want   string
		errors int64
	}{
		{nil, "rest", 1},
		{[]string{"X-Tier", "free"}, "rest", 1},
		{[]string{"X-Tier", "gold"}, "gold", 1},
		{nil, "rest", 2},
	} {
		if res := n.do(n.chatRequest(asking("support", ""), tt.fields...)); res.Code != http.StatusOK {
			t.Fatalf("request %d: %d %s, want an answer", i, res.Code, res.Body)
		}
		records := n.alog.Records()
		if a := records[len(records)-1].AI[0].Attempts; len(a) != 1 || a[0].Candidate != tt.want || errs.Value() != tt.errors {
			t.Errorf("request %d went to %+v with %d errors of a when in all, want %s and %d", i, a, errs.Value(), tt.want, tt.errors)
		}
	}
	if got := n.plan.AIModelHandles("chat", "support").Fallbacks(); len(got) != 0 {
		t.Errorf("the fallbacks counted are %v, want none", got)
	}
}

// TestModelStepRouting covers what a Node says of the candidates that the steps of a
// composition ask, as it does for an AI Route: it counts a Provider Fallback by the AIModel
// of the step and a candidate whose when fails by the ai Upstream of the step, and the
// access record has the usage record of each step.
func TestModelStepRouting(t *testing.T) {
	const path = "/v1/chat/completions"
	n := newModelNode(t, "")
	limited(t, n.provider("acme", v1alpha1.AIDialectOpenAI, ""))
	n.provider("side", v1alpha1.AIDialectOpenAI, "")
	n.serve(
		aiModel("quick", "", "acme", "side"), aiUpstreamNamed("quick", v1alpha1.AISurfaceOpenAI, "policies: [{name: ask-quick}]", "quick"), choosing("ask-quick", "quick"),
		document("AIModel", "deep", `{strategy: fallback, candidates: [{name: gold, provider: acme, model: large, when: 'request.headers["x-tier"] == "gold"'}, `+
			`{name: rest, provider: side, model: small}]}`),
		aiUpstreamNamed("deep", v1alpha1.AISurfaceOpenAI, "policies: [{name: ask-deep}]", "deep"), choosing("ask-deep", "deep"),
		stepRoute("POST", "aggregate", "", modelStep("first", "quick", path, "group: first"), modelStep("second", "deep", path, "group: second")),
	)
	if res := n.do(n.chatRequest(prompt)); res.Code != http.StatusOK {
		t.Fatalf("%d %s, want the merged answers of side", res.Code, res.Body)
	}
	for model, want := range map[string]map[[3]int]int64{"quick": {{0, 1, emit.AIErrorRateLimit}: 1}, "deep": {}} {
		if got := n.plan.AIModelHandles("digest", model).Fallbacks(); !reflect.DeepEqual(got, want) {
			t.Errorf("the fallbacks of %s counted by candidates and class are %v, want %v", model, got, want)
		}
	}
	for upstream, want := range map[string]int64{"quick": 0, "deep": 1} {
		if got := n.plan.UpstreamHandles(upstream).CELErrors[emit.CELWhen].Value(); got != want {
			t.Errorf("%s counts %d errors of a when, want %d", upstream, got, want)
		}
	}
	asked := map[string][]string{}
	for _, r := range n.record().AI {
		for _, a := range r.Attempts {
			asked[r.Step] = append(asked[r.Step], a.Candidate)
		}
	}
	if want := map[string][]string{"first": {"acme", "side"}, "second": {"rest"}}; !reflect.DeepEqual(asked, want) {
		t.Errorf("the access record has the candidates %v by step, want %v", asked, want)
	}
}

// TestUsageRecords covers which requests of an AI Route have a usage record, each once: one
// that a provider has answered, with the calls that a Policy has made beside it, one that a
// Policy refuses before any attempt, which names the model alone and leaves the access
// record to accessLog.when, and none for the list of models, which names no model.
func TestUsageRecords(t *testing.T) {
	n := newModelNode(t, "")
	n.provider("acme", v1alpha1.AIDialectOpenAI, "")
	n.provider("side", v1alpha1.AIDialectOpenAI, "")
	policy := &judge{ask: func(ctx context.Context, x filter.Exchange) filter.Result {
		calls := modelcall.Of(x)
		switch {
		case calls.One().Model() == nil:
			return filter.Next()
		case x.Header().Get("X-Refuse") != "":
			return filter.Deny(http.StatusForbidden, "RZ-AI-010", nil)
		}
		texts := func(yield func([]byte) bool) { yield([]byte("hello")) }
		if flagged, err := calls.Moderate(ctx, x, modelcall.Moderation{Provider: "side", Model: "omni", Timeout: 2 * time.Second, Texts: texts}); flagged || err != nil {
			t.Errorf("Moderate = %t, %v, want no objection", flagged, err)
		}
		return filter.Next()
	}}
	n.scripts["guard"] = policy
	docs := []string{
		aiModel("support", "", "acme"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "support"), aiRoute("", "guard"),
		document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: omni, moderation: {provider: side, model: omni}}]}}"),
	}
	n.serve(docs...)
	last := func(r *http.Request, status int) emit.AccessRecord {
		t.Helper()
		if res := n.do(r); res.Code != status {
			t.Fatalf("%s %s: %d %s, want %d", r.Method, r.URL, res.Code, res.Body, status)
		}
		records := n.alog.Records()
		return records[len(records)-1]
	}
	rec := last(n.chatRequest(asking("support", "")), http.StatusOK)
	if len(rec.AI) != 2 || !reflect.DeepEqual(rec.AI, policy.records) || rec.AI[0].AIModel != "support" || rec.AI[1].AIModel != "" || rec.AI[1].Attempts[0].Provider != "side" {
		t.Errorf("the calls of the request are %+v, want those that onLog has seen: %+v", rec.AI, policy.records)
	}
	if rec := last(n.chatRequest(asking("support", ""), "X-Refuse", "1"), http.StatusForbidden); !reflect.DeepEqual(rec.AI, []usage.Record{{AIModel: "support"}}) {
		t.Errorf("the calls of a refused request are %+v, want one of support without an attempt", rec.AI)
	}
	list := n.chatRequest("")
	list.Method, list.URL.Path = http.MethodGet, "/v1/models"
	if rec := last(list, http.StatusOK); len(rec.AI) != 0 {
		t.Errorf("the calls of a request for the models are %+v, want none", rec.AI)
	}
	before := len(n.alog.Records())
	n.gateway = logged
	n.serve(docs...)
	if res := n.do(n.chatRequest(asking("support", ""), "X-Refuse", "1")); res.Code != http.StatusForbidden || len(n.alog.Records()) != before {
		t.Errorf("a request without an attempt that accessLog.when leaves out: %d with %d records, want 403 and none", res.Code, len(n.alog.Records())-before)
	}
}

// TestHeldStreamCounts covers ruralz_sse_buffered_total on an AI Route with a Policy that
// reads the response whole (docs/architecture/07-multi-protocol.md "Server-Sent Events"):
// a request counts once, as soon as the Node reads its stream to the end, whether that
// comes, gives way to another candidate, is too long or runs out of time. A document
// does not count, and neither does a stream that no Policy holds.
func TestHeldStreamCounts(t *testing.T) {
	const streams = `"stream":true`
	broken := &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}
	for _, tt := range []struct {
		name   string
		answer mockai.Answer
		more   string
		// open leaves the Policy out.
		open   bool
		status int
		code   string
		want   int64
	}{
		{name: "whole", more: streams, status: http.StatusOK, want: 1},
		{name: "broken off", answer: mockai.Answer{Text: []string{"one ", "two"}, Fault: broken}, more: streams, status: http.StatusOK, want: 1},
		{name: "too long", answer: mockai.Answer{Text: slices.Repeat([]string{strings.Repeat("a", 1<<10)}, 9)}, more: streams, status: http.StatusBadGateway, code: "RZ-AI-013", want: 1},
		{name: "a document", status: http.StatusOK},
		{name: "event by event", more: streams, open: true, status: http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n, first := newHoldingNode(t, !tt.open)
			if err := first.SetAnswer(mockai.Generate, tt.answer); err != nil {
				t.Fatal(err)
			}
			res := n.do(n.chatRequest(asking("support", tt.more)))
			if res.Code != tt.status || n.record().Code != tt.code {
				t.Errorf("%d %s with the code %q, want %d %s", res.Code, res.Body, n.record().Code, tt.status, tt.code)
			}
			if got := n.plan.RouteHandles("chat").Buffered.Value(); got != tt.want {
				t.Errorf("buffered event streams = %d, want %d", got, tt.want)
			}
		})
	}
	t.Run("out of time", func(t *testing.T) {
		n, first := newHoldingNode(t, true)
		gate := mockai.NewGate()
		t.Cleanup(gate.Open)
		if err := first.SetAnswer(mockai.Generate, mockai.Answer{Text: []string{"one ", "two"}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}}); err != nil {
			t.Fatal(err)
		}
		c := n.liveDo(n.chatRequest(asking("support", streams)))
		waitUntil(t, "the Node to hold the stream", func() bool { return n.plan.RouteHandles("chat").Buffered.Value() == 1 })
		n.clk.Advance(time.Hour)
		if body, _ := c.ends(); c.status != http.StatusGatewayTimeout || !strings.Contains(body, codeStreamTimeout) {
			t.Errorf("response = %d %q, want 504 RZ-RT-034", c.status, body)
		}
		if got := n.plan.RouteHandles("chat").Buffered.Value(); got != 1 {
			t.Errorf("buffered event streams = %d, want 1", got)
		}
	})
}

// newHoldingNode returns a Node with the AIModel support, whose first candidate is at the
// provider that is returned, and an AI Route that holds its streams when holds is set.
func newHoldingNode(t *testing.T, holds bool) (*modelNode, *mockai.Server) {
	t.Helper()
	n := newModelNode(t, "")
	n.gateway = "limits: {maxResponseBodyBytes: 8Ki}"
	first := n.provider("acme", v1alpha1.AIDialectOpenAI, "")
	n.provider("side", v1alpha1.AIDialectOpenAI, "")
	docs := []string{aiModel("support", "", "acme", "side"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "support")}
	if !holds {
		n.serve(append(docs, aiRoute(""))...)
		return n, first
	}
	n.serve(append(docs, aiRoute("", "reader"), document("Policy", "reader",
		`{type: transform.response, when: 'response.body == null', config: {set: [{target: header, name: x-held, valueExpression: '"true"'}]}}`))...)
	return n, first
}
