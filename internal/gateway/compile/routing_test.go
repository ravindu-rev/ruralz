// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate/aggregatetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// asked is a request for the model chat on its way through the Router that a compile
// has given the ai Upstream up.
type asked struct {
	call    *modelcall.Call
	routing modelcall.Routing
}

// ask sends a request for the model chat through up, whose Report is r.
func ask(t *testing.T, up *ai.Upstream, r modelcall.Report) asked {
	t.Helper()
	x := modelcalltest.New(t, modelcalltest.Request{
		Upstream: up.Name, Body: `{"model":"chat","messages":[{"role":"user","content":"hello"}]}`, Models: up.Models,
	})
	return asked{call: x.Call, routing: up.Routers[x.Call.Model()].Route(modelcall.Query{Call: x.Call, Vars: x.Vars(), Report: r})}
}

// next begins an attempt at the candidate whose turn it is, and returns its name.
func (a asked) next(h *harness) string {
	h.t.Helper()
	c := a.routing.Next()
	if c == nil {
		return ""
	}
	a.call.Begin(c, h.clk.Now())
	return c.Name
}

// unfit says that the dialect of the candidate whose turn it is cannot express the
// request, and returns its name.
func (a asked) unfit(h *harness) string {
	h.t.Helper()
	c := a.routing.Next()
	if c == nil || !a.call.Unfit(c, dialect.Refuse("seed", "has no place there")) {
		h.t.Fatalf("no refusal of the candidate %v", c)
	}
	return c.Name
}

// fail ends the last attempt with a failure of the class.
func (a asked) fail(h *harness, class dialect.FailureClass) {
	h.t.Helper()
	attempts := a.call.Attempts()
	last := attempts[len(attempts)-1]
	last.End(h.clk.Now(), modelcall.End{Settlement: usage.SettlementFailed, Failure: &modelcall.Failure{Class: class}})
	a.routing.Failed(last)
}

// limit has the first candidate that a request through up asks refuse it for its rate
// limit, without a word of when to come back.
func limit(h *harness, up *ai.Upstream, want string) {
	h.t.Helper()
	r := ask(h.t, up, nil)
	if got := r.next(h); got != want {
		h.t.Fatalf("a request through %s goes to %q first, want %s", up.Name, got, want)
	}
	r.fail(h, dialect.FailureRateLimit)
}

// TestCooldownOfEachUpstream covers how long a candidate cools whose provider names no
// time: for circuitBreaker.openDuration of the Upstream that the request came through,
// 30 s where that sets none, and not at all with 0s. Two Routes and three Upstreams that
// share an AIModel share what the Node knows of its candidates
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback").
func TestCooldownOfEachUpstream(t *testing.T) {
	h := aiHarness(t)
	b := builtOf(h, h.validate(chatDocs(
		aiUpstreamDoc("quick", "chat")+"  circuitBreaker: {openDuration: 5s}\n", aiUpstreamDoc("eager", "chat")+"  circuitBreaker: {openDuration: 0s}\n",
		aiUpstreamDoc("tuned", "chat")+"  circuitBreaker: {consecutiveFailures: 3}\n",
		routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "llm", ""), routeDoc("c", "/c", "quick", ""), routeDoc("d", "/d", "eager", ""), routeDoc("e", "/e", "tuned", ""),
	)...))
	first := func(want string) {
		t.Helper()
		for name, up := range b.ai.upstreams {
			if got := ask(t, up, nil).next(h); got != want {
				t.Errorf("%v after the start a request through %s goes to %q first, want %s", h.clk.Now().Sub(t0), name, got, want)
			}
		}
	}
	for _, tt := range []struct {
		upstream string
		cools    time.Duration
	}{{"llm", 30 * time.Second}, {"quick", 5 * time.Second}, {"eager", 0}, {"tuned", 30 * time.Second}} {
		limit(h, b.ai.upstreams[tt.upstream], "primary")
		if tt.cools > 0 {
			first("backup")
			h.clk.Advance(tt.cools - 1)
			first("backup")
			h.clk.Advance(1)
		}
		first("primary")
	}
}

// TestRoutingOfSnapshots covers how long a Node remembers what it has learned of a
// candidate: as long as one snapshot names it, whatever else the next Revision changes,
// and not beyond the last one. A compile that ends in a finding, a snapshot that is
// discarded and one that is retired all let go of it.
func TestRoutingOfSnapshots(t *testing.T) {
	h := aiHarness(t)
	docs := func(more string) []string {
		all := chatDocs(routeDoc("a", "/a", "llm", attach("hdr")), policyDoc("hdr", "headers", headersConfig, ""))
		all[3] = aiModelDoc("chat", "  limits: {maxOutputTokens: 64}\n", "name: primary, provider: openai, model: gpt-4.1-mini"+more, "name: backup, provider: anthropic, model: claude-sonnet-4-5")
		return all
	}
	first := func(b *build, want string) {
		t.Helper()
		if got := ask(t, b.ai.upstreams["llm"], nil).next(h); got != want {
			t.Errorf("a request goes to %q first, want %s", got, want)
		}
	}
	one := builtOf(h, h.validate(docs("")...))
	limit(h, one.ai.upstreams["llm"], "primary")

	two := builtOf(h, h.validate(docs(", weight: 7")...))
	first(two, "backup")
	one.opened.release()
	first(two, "backup")

	h.behave(v1alpha1.PolicyTypeHeaders, "hdr", behavior{err: errcode.Errorf("RZ-CFG-005", "hdr is refused")})
	if got := h.rejects(h.validate(docs("")...)); len(got) != 1 {
		t.Errorf("findings %q, want that of hdr", got)
	}
	h.behave(v1alpha1.PolicyTypeHeaders, "hdr", behavior{})
	discarded, ds, err := h.compile(h.validate(docs("")...), nil)
	if err != nil || len(ds) > 0 {
		t.Fatalf("Compile = %v\n%s", err, text(ds))
	}
	discarded.Discard()
	first(two, "backup")

	// The retirer closes the Resources of a snapshot from the last to the first.
	for _, c := range slices.Backward(two.result().Snapshot.Resources) {
		if err := c.Close(); err != nil {
			t.Errorf("close a Resource: %v", err)
		}
	}
	first(builtOf(h, h.validate(docs("")...)), "primary")
}

// TestRoutingWithoutModels: a Revision without an ai Upstream that a Route reaches has
// nothing of model routing to close.
func TestRoutingWithoutModels(t *testing.T) {
	h := aiHarness(t)
	b := builtOf(h, h.validate(chatDocs(upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("a", "/a", "orders", ""))...))
	if b.ai != nil || len(b.opened.models) != 0 {
		t.Errorf("the compile has opened %v for model calls that no Route makes", b.opened.models)
	}
}

// TestModelTelemetry covers what is told of the calls that a Route makes: for each
// AIModel that it reaches, through its one ai Upstream or through those of the steps of
// its composition, and for no other one, the metrics that carry the name of the Route,
// and what the span of an attempt says of each candidate
// (docs/architecture/10-observability.md "AI observability").
func TestModelTelemetry(t *testing.T) {
	h := aiHarness(t)
	const composed = "  match:\n    path:\n      prefix: /c\n    methods: [POST]\n  composition:\n    mode: sequential\n    steps:\n" +
		"      - {name: order, upstream: orders, path: /orders}\n" +
		"      - {name: text, upstream: llm, path: /v1/chat/completions}\n" +
		"      - {name: check, upstream: spare, path: /v1/chat/completions}\n"
	b := builtOf(h, h.validate(chatDocs(
		aiModelDoc("claude", "  limits: {maxOutputTokens: 64}\n", "name: only, provider: anthropic, model: claude-haiku-4-5"),
		aiUpstreamDoc("spare", "claude", "chat"), upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "spare", ""), doc("Route", "c", composed),
	)...))
	h.meter.Bind(b.plan)
	said := map[string][]string{
		"chat":   {"primary openai gpt-4.1-mini openai", "backup anthropic claude-sonnet-4-5 anthropic"},
		"claude": {"only anthropic claude-haiku-4-5 anthropic"},
	}
	for _, rt := range b.b.Routes() {
		route := rt.Metadata.Name
		want := map[string][]string{"a": {"chat"}, "b": {"chat", "claude"}, "c": {"chat", "claude"}}[route]
		got := map[string][]string{}
		for m, told := range b.modelEnv(rt).Telemetry {
			if told.Metrics != b.plan.AIModel(route, m.Name) || len(told.Metrics.Candidates) != len(m.Candidates) {
				t.Errorf("Route %s counts the calls to %s in %+v, want its own metrics of that AIModel", route, m.Name, told.Metrics)
			}
			for _, c := range m.Candidates {
				var tracer handlertest.Tracer
				_, span := tracer.StartUpstream(t.Context(), "llm", emit.UpstreamAttrs{})
				told.Spans.Candidate(c.Index).Start(span, dialect.Format{API: dialect.APIChat, Operation: dialect.OpGenerate})
				attrs, words := tracer.Spans("upstream")[0].Attributes(), ""
				for _, key := range []string{catalog.AttrAICandidate, catalog.AttrAIProvider, catalog.AttrGenAIRequestModel, catalog.AttrGenAIProvider} {
					words += " " + attrs[key]
				}
				got[m.Name] = append(got[m.Name], words[1:])
			}
		}
		if names := slices.Sorted(maps.Keys(got)); !slices.Equal(names, want) {
			t.Errorf("Route %s tells of the calls to %q, want %q", route, names, want)
		}
		for name, words := range got {
			if !slices.Equal(words, said[name]) {
				t.Errorf("Route %s: the spans say %q of the candidates of %s, want %q", route, words, name, said[name])
			}
		}
	}
}

// counted fails unless the series of name with the label values labels holds want.
func (h *harness) counted(want float64, name string, labels ...string) {
	h.t.Helper()
	if got, ok := h.series(name, labels...); !ok || got != want {
		h.t.Errorf("%s%q = %v, %t, want %v", name, labels, got, ok, want)
	}
}

// series returns what the series of name with the label values labels holds, and whether
// the Node has it.
func (h *harness) series(name string, labels ...string) (float64, bool) {
	h.t.Helper()
	registry, ok := h.meter.Meter.(*aggregate.Registry)
	if !ok {
		h.t.Fatalf("the Meter is a %T", h.meter.Meter)
	}
	h.clk.Advance(aggregate.ReuseWindow)
	v, ok, err := aggregatetest.Value(h.t.Context(), registry, name, labels...)
	if err != nil {
		h.t.Fatal(err)
	}
	return v, ok
}

// TestModelReport covers what a Node counts of model routing
// (docs/architecture/10-observability.md "AI metrics"): a Provider Fallback by its
// AIModel, the AIProviders that it leads from and to and the class of the failure, a
// candidate whose when fails by the ai Upstream of the call, of which a composition may
// have several, and a candidate whose dialect cannot express the request by its AIModel,
// its AIProvider and its model. All start at 0 with the snapshot. Another attempt that a
// Policy asks for is no failure of the candidate, so a fallback behind it has no class and
// is not counted.
func TestModelReport(t *testing.T) {
	h := aiHarness(t)
	docs := chatDocs(aiUpstreamDoc("spare", "chat"), routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "llm", ""), routeDoc("c", "/c", "spare", ""))
	docs[3] = aiModelDoc("chat", "  limits: {maxOutputTokens: 256}\n", "name: primary, provider: openai, model: gpt-4.1-mini",
		"name: gold, provider: openai, model: gpt-4.1, when: 'request.headers[\"x-tier\"] == \"gold\"'", "name: backup, provider: anthropic, model: claude-sonnet-4-5")
	b := builtOf(h, h.validate(docs...))
	h.meter.Bind(b.plan)
	const from, to = "openai", "anthropic"
	h.counted(0, catalog.AIFallbacksTotal, "chat", from, to, "rate_limit")
	h.counted(0, catalog.UpstreamCELErrorsTotal, "llm", "when")
	h.counted(0, catalog.UpstreamCELErrorsTotal, "spare", "when")
	h.counted(0, catalog.AIUnfitCandidatesTotal, "chat", "openai", "gpt-4.1-mini")
	h.counted(0, catalog.AIUnfitCandidatesTotal, "chat", "anthropic", "claude-sonnet-4-5")

	routes := map[string]*v1alpha1.Route{}
	for _, rt := range b.b.Routes() {
		routes[rt.Metadata.Name] = rt
	}
	steps := *routes["c"]
	steps.Spec.Upstreams = nil
	steps.Spec.Composition = &v1alpha1.Composition{Steps: []v1alpha1.CompositionStep{{Name: "one", Upstream: "llm"}, {Name: "two", Upstream: "spare"}}}
	for _, tt := range []struct {
		rt       *v1alpha1.Route
		upstream string
		class    dialect.FailureClass
	}{
		{routes["a"], "llm", dialect.FailureRateLimit},
		{routes["b"], "llm", dialect.FailureServer},
		{&steps, "llm", 0},
		{&steps, "spare", dialect.FailureServer},
	} {
		r := ask(t, b.ai.upstreams[tt.upstream], b.modelEnv(tt.rt).Report)
		if got := r.next(h); got != "primary" {
			t.Fatalf("a request goes to %q first, want primary", got)
		}
		r.fail(h, tt.class)
		if got := r.next(h); got != "backup" {
			t.Fatalf("behind primary the request goes to %q, want backup", got)
		}
		h.clk.Advance(time.Minute)
	}
	h.counted(1, catalog.AIFallbacksTotal, "chat", from, to, "rate_limit")
	h.counted(2, catalog.AIFallbacksTotal, "chat", from, to, "server_error")
	h.counted(0, catalog.AIFallbacksTotal, "chat", to, from, "rate_limit")
	h.counted(3, catalog.UpstreamCELErrorsTotal, "llm", "when")
	h.counted(1, catalog.UpstreamCELErrorsTotal, "spare", "when")

	// The two of the first request count apart, and those of all Routes together.
	r := ask(t, b.ai.upstreams["llm"], b.modelEnv(routes["a"]).Report)
	if one, two := r.unfit(h), r.unfit(h); one != "primary" || two != "backup" {
		t.Fatalf("a request passes %q and %q over, want primary and backup", one, two)
	}
	for _, rt := range []*v1alpha1.Route{routes["b"], &steps} {
		if got := ask(t, b.ai.upstreams["llm"], b.modelEnv(rt).Report).unfit(h); got != "primary" {
			t.Fatalf("a request passes %q over, want primary", got)
		}
	}
	h.counted(3, catalog.AIUnfitCandidatesTotal, "chat", "openai", "gpt-4.1-mini")
	h.counted(1, catalog.AIUnfitCandidatesTotal, "chat", "anthropic", "claude-sonnet-4-5")
	h.counted(0, catalog.AIUnfitCandidatesTotal, "chat", "openai", "gpt-4.1")
	h.counted(2, catalog.AIFallbacksTotal, "chat", from, to, "server_error")
}
