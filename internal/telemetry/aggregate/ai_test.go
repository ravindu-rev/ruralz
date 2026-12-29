// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package aggregate

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// The candidates of support-chat in supportShape, Tiers, and the tools of shop.
const (
	primary = iota
	backup
	cheap

	noTier   = 0
	goldTier = 1

	listOrders = 0
	getOrder   = 1
)

// call is a provider call of an AIModel or a Policy.
func call(provider, model, currency string) emit.AICallShape {
	return emit.AICallShape{Provider: provider, Model: model, Currency: currency}
}

// supportShape is a Revision with two AI Routes. chat serves support-chat,
// which falls back from OpenAI to Anthropic and from there to another model
// of OpenAI, and has a Token Budget, a guardrail that moderates and a
// Semantic Cache. embed serves embedder, whose one model has no price. The Node
// fetches the credentials of OpenAI and of Anthropic. web is no AI Route but has
// the MCP Server shop, and nothing attaches the guardrail idle.
func supportShape() emit.Shape {
	body := phases(phase.OnRequestBody, phase.OnChunk, phase.OnResponse)
	return emit.Shape{
		Routes: []string{"web", "chat", "embed"},
		Policies: []emit.PolicyShape{
			{Name: "budget", Type: typeTokenBudget, Phases: phases(phase.OnRequestBody, phase.OnChunk, phase.OnLog)},
			{Name: "moderate", Type: typeGuardrail, Phases: body, Calls: []emit.AICallShape{call("openai-prod", "omni-moderation-latest", "")}},
			{Name: "idle", Type: typeGuardrail, Phases: phases(phase.OnRequestBody)},
			{
				Name: "answers", Type: "ai.semantic-cache", Phases: phases(phase.OnRequestBody, phase.OnResponse),
				Calls: []emit.AICallShape{call("openai-prod", "text-embedding-3-small", "USD")},
			},
			{
				Name: "shop", Type: typeMCP, Phases: phases(phase.OnRequestHeaders, phase.OnRequestBody),
				Tools: []string{listOrders: "list-orders", getOrder: "get-order"},
			},
		},
		AI: emit.AIShape{
			Tiers: []string{"", "gold"},
			Models: []emit.AIModelShape{
				{Name: "support-chat", Candidates: []emit.AICallShape{
					primary: call("openai-prod", "gpt-4.1-mini", "USD"),
					backup:  call("anthropic-prod", "claude-sonnet-4-5", "EUR"),
					cheap:   call("openai-prod", "gpt-4.1-nano", "USD"),
				}},
				{Name: "embedder", Candidates: []emit.AICallShape{call("ollama-local", "nomic-embed-text", "")}},
			},
			Routes: []emit.AIRouteShape{
				{Route: "embed", Models: []string{"embedder"}},
				{Route: "chat", Models: []string{"support-chat"}, Policies: []string{"moderate", "answers"}, SemanticCache: true},
			},
			Credentials: []string{"openai-prod", "anthropic-prod"},
		},
	}
}

// aiFamilyNames returns the names of the AI families.
func aiFamilyNames(r *Registry) []string {
	var out []string
	for _, f := range r.fams {
		if strings.HasPrefix(f.cat.Name, "ruralz_ai_") {
			out = append(out, f.cat.Name)
		}
	}
	return out
}

// recorded returns the AI series that are not at 0, the ones of a histogram
// with how many values they hold.
func recorded(pts map[string]point) map[string]float64 {
	out := map[string]float64{}
	for k, p := range pts {
		if strings.HasPrefix(k, "ruralz_ai_") && (p.value != 0 || p.count != 0) {
			out[k] = p.value + float64(p.count)
		}
	}
	return out
}

// checkRecorded fails unless want are all AI series of pts not at 0.
func checkRecorded(t *testing.T, pts map[string]point, want map[string]float64) {
	t.Helper()
	got := recorded(pts)
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if v, ok := got[k]; !ok || v != want[k] {
			t.Errorf("%s = %v, want %v", k, v, want[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			t.Errorf("%s = %v, want nothing recorded", k, got[k])
		}
	}
}

// TestAIFamiliesPrecreated: every label set that a Revision can record exists
// at 0 once it is admitted, so an alert rule or an objective sees the first
// event, and so does the _overflow set of each family; nothing else does.
func TestAIFamiliesPrecreated(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	_, bind := admitBind(t, r, supportShape())
	defer bind.Release()
	pts := collectNow(t, r, clk)
	checkRecorded(t, pts, nil)
	// chat calls the three models of support-chat and two for its Policies,
	// embed one.
	want := map[string]struct{ own, overflow int }{
		catalog.AITokensTotal:                    {6 * 5, 5},
		catalog.AICostTotal:                      {4 * 2, 2}, // priced calls times Tiers; one per currency
		catalog.AIUnpricedRequestsTotal:          {6, 1},
		catalog.AIRequestDurationSeconds:         {6, 1},
		catalog.AITimeToFirstTokenSeconds:        {4, 1},
		catalog.AITimePerOutputChunkSeconds:      {4, 1},
		catalog.AICacheMarkersDroppedTotal:       {4, 1},
		catalog.AIFallbacksTotal:                 {3 * 9, 9}, // two AIProviders both ways, and OpenAI to itself
		catalog.AIUnfitCandidatesTotal:           {4, 1},
		catalog.AIFailedAttemptsTotal:            {6 * 10, 10},
		catalog.AIAbandonedAttemptsTotal:         {6, 1},
		catalog.AIProviderTokenAgeSeconds:        {2, 1}, // one for an AIProvider, whatever its models
		catalog.AIProviderRefreshFailuresTotal:   {2 * 6, 6},
		catalog.AISettlementsTotal:               {6, 1},
		catalog.AIUsageMissingTotal:              {6 * 5, 5},
		catalog.AIEstimateErrorRatio:             {4, 1},
		catalog.AIBudgetDecisionsTotal:           {5, 5},
		catalog.AIGuardrailDecisionsTotal:        {4 * 4, 3 * 4}, // moderate in three Phases, idle in one
		catalog.AISemanticCacheRequestsTotal:     {3, 3},
		catalog.AISemanticCacheStoreSkippedTotal: {8, 8},
		catalog.AIIncompleteCapturesTotal:        {2, 0}, // of the Node, so it never folds
		catalog.AIMCPMessagesTotal:               {8 * 4, 8 * 4},
		catalog.AIMCPRPCErrorsTotal:              {6, 6},
		catalog.AIMCPToolDurationSeconds:         {2, 1}, // the tools of shop
		catalog.AIMCPToolErrorsTotal:             {2, 1},
	}
	if names := aiFamilyNames(r); len(names) != len(want) {
		t.Errorf("%d AI families, the test expects %d: %v", len(names), len(want), names)
	}
	for name, n := range want {
		own, overflow := 0, 0
		for k := range familySeries(pts, name) {
			if strings.Contains(k, `"_overflow"`) {
				overflow++
			} else {
				own++
			}
		}
		if own != n.own || overflow != n.overflow {
			t.Errorf("%s has %d label sets and %d of _overflow, want %d and %d", name, own, overflow, n.own, n.overflow)
		}
	}
	for _, k := range []string{
		`ruralz_ai_tokens_total{aimodel="support-chat",model="gpt-4.1-nano",provider="openai-prod",route="chat",type="reasoning"}`,
		`ruralz_ai_tokens_total{aimodel="",model="omni-moderation-latest",provider="openai-prod",route="chat",type="input"}`,
		`ruralz_ai_tokens_total{aimodel="embedder",model="nomic-embed-text",provider="ollama-local",route="embed",type="input"}`,
		`ruralz_ai_cost_total{aimodel="",currency="USD",model="text-embedding-3-small",provider="openai-prod",route="chat",tier="gold"}`,
		`ruralz_ai_cost_total{aimodel="_overflow",currency="EUR",model="_overflow",provider="_overflow",route="_overflow",tier="_overflow"}`,
		`ruralz_ai_fallbacks_total{aimodel="support-chat",error_class="credential",from="anthropic-prod",to="openai-prod"}`,
		`ruralz_ai_fallbacks_total{aimodel="support-chat",error_class="credential",from="openai-prod",to="openai-prod"}`,
		// The only candidate of an AIModel, and what a Policy calls.
		`ruralz_ai_failed_attempts_total{error_class="credential",model="nomic-embed-text",provider="ollama-local"}`,
		`ruralz_ai_failed_attempts_total{error_class="credential",model="omni-moderation-latest",provider="openai-prod"}`,
		`ruralz_ai_guardrail_decisions_total{action="flag",phase="onChunk",policy="moderate"}`,
		`ruralz_ai_mcp_messages_total{method="tools/call",policy="shop",version="2025-06-18"}`,
		`ruralz_ai_mcp_tool_duration_seconds{policy="shop",tool="get-order"}`,
		`ruralz_ai_mcp_tool_errors_total{policy="_overflow",tool="_overflow"}`,
		`ruralz_ai_provider_token_age_seconds{provider="openai-prod"}`,
		`ruralz_ai_provider_refresh_failures_total{provider="anthropic-prod",reason="denied"}`,
	} {
		mustGet(t, pts, k)
	}
}

// TestAIRecords: each record lands on the one series that the table "AI
// metrics" of docs/architecture/10-observability.md gives it, for every
// family, label value and outcome, and on no other.
func TestAIRecords(t *testing.T) {
	const (
		mini     = `model="gpt-4.1-mini",provider="openai-prod"`
		claude   = `model="claude-sonnet-4-5",provider="anthropic-prod"`
		moderate = `model="omni-moderation-latest",provider="openai-prod"`
		embed    = `model="text-embedding-3-small",provider="openai-prod"`
		nomic    = `model="nomic-embed-text",provider="ollama-local"`
	)
	chat := func(pl *Plan) *emit.AIModelMetrics { return pl.AIModel("chat", "support-chat") }
	settle := func(tier int, a usage.Attempt) func(*Plan) {
		return func(pl *Plan) { chat(pl).Candidates[primary].Settle(1, tier, &a) }
	}
	cost := func(s string) price.Cost {
		c, err := price.ParseCost(s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	type test struct {
		name   string
		record func(*Plan)
		want   map[string]float64
	}
	var tests []test
	add := func(name string, record func(*Plan), want map[string]float64) {
		tests = append(tests, test{name, record, want})
	}

	// An attempt that failed and reported nothing leaves the token families
	// alone; the cases of the types use one, so that nothing else counts but
	// ruralz_ai_failed_attempts_total.
	failedFor := func(class, call string) map[string]float64 {
		return map[string]float64{fmt.Sprintf(`ruralz_ai_failed_attempts_total{error_class=%q,%s}`, class, call): 1}
	}
	failed := failedFor("connect", mini)
	with := func(base map[string]float64, k string, v float64) map[string]float64 {
		out := maps.Clone(base)
		out[k] = v
		return out
	}
	tokens := func(typ string) string {
		return fmt.Sprintf(`ruralz_ai_tokens_total{aimodel="support-chat",%s,route="chat",type=%q}`, mini, typ)
	}
	for typ, used := range map[string]ai.Usage{
		"input": {Input: 7}, "cache_read": {CacheRead: 7}, "cache_write": {CacheWrite: 3, ExtendedCacheWrite: 4},
		"output": {Output: 7}, "reasoning": {Reasoning: 7},
	} {
		if !slices.Contains(catalog.AITokenTypes(), typ) {
			t.Errorf("the test names the token type %s, which the catalog lacks", typ)
		}
		add("tokens of type "+typ, settle(noTier, usage.Attempt{Settlement: usage.SettlementFailed, Usage: used}), with(failed, tokens(typ), 7))
	}

	reported := map[string]float64{`ruralz_ai_settlements_total{` + mini + `}`: 1}
	costSeries := func(currency, tier string) string {
		return fmt.Sprintf(`ruralz_ai_cost_total{aimodel="support-chat",currency=%q,%s,route="chat",tier=%q}`, currency, mini, tier)
	}
	priced := usage.Attempt{Settlement: usage.SettlementReported, Currency: "USD", Cost: cost("0.0071148")}
	add("a cost without a Tier", settle(noTier, priced), with(reported, costSeries("USD", ""), 0.0071148))
	add("a cost of a Tier", settle(goldTier, priced), with(reported, costSeries("USD", "gold"), 0.0071148))
	add("a cost of a Tier the Revision lacks", settle(9, priced), with(reported, costSeries("USD", ""), 0.0071148))
	add("a cost in another currency", func(pl *Plan) {
		chat(pl).Candidates[backup].Settle(0, goldTier, &usage.Attempt{Settlement: usage.SettlementReported, Currency: "EUR", Cost: cost("2.5")})
	}, map[string]float64{
		`ruralz_ai_settlements_total{` + claude + `}`:                                                         1,
		`ruralz_ai_cost_total{aimodel="support-chat",currency="EUR",` + claude + `,route="chat",tier="gold"}`: 2.5,
	})
	add("an attempt without a price", func(pl *Plan) {
		pl.AIModel("embed", "embedder").Candidates[0].Settle(0, noTier, &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 11}})
	}, map[string]float64{
		`ruralz_ai_settlements_total{` + nomic + `}`:                                          1,
		`ruralz_ai_unpriced_requests_total{aimodel="embedder",` + nomic + `}`:                 1,
		`ruralz_ai_tokens_total{aimodel="embedder",` + nomic + `,route="embed",type="input"}`: 11,
	})

	for s, reason := range map[usage.Settlement]string{
		usage.SettlementDisconnect: "disconnect", usage.SettlementInterrupted: "interrupted", usage.SettlementNoneReported: "none_reported",
		usage.SettlementAbandoned: "abandoned", usage.SettlementOversized: "oversized",
	} {
		want := map[string]float64{fmt.Sprintf(`ruralz_ai_usage_missing_total{%s,reason=%q}`, mini, reason): 1}
		if s == usage.SettlementAbandoned {
			want[`ruralz_ai_abandoned_attempts_total{`+mini+`}`] = 1
		}
		add("usage missing: "+reason, settle(noTier, usage.Attempt{Settlement: s, Currency: "USD"}), want)
	}
	add("a failed attempt", settle(noTier, usage.Attempt{Settlement: usage.SettlementFailed, Currency: "USD"}), failed)
	for _, name := range catalog.AIAttemptErrorClasses() {
		add("an attempt that failed for "+name, settle(noTier, usage.Attempt{Settlement: usage.SettlementFailed, ErrorClass: name, Currency: "USD"}), failedFor(name, mini))
	}

	add("the duration of an attempt", func(pl *Plan) { chat(pl).Candidates[primary].Duration.Record(0, 1_500_000_000) },
		map[string]float64{`ruralz_ai_request_duration_seconds{aimodel="support-chat",` + mini + `}`: 1})
	add("the first token", func(pl *Plan) { chat(pl).Candidates[primary].FirstToken.Record(0, 200_000_000) },
		map[string]float64{`ruralz_ai_time_to_first_token_seconds{aimodel="support-chat",` + mini + `}`: 1})
	add("the output chunks", func(pl *Plan) {
		chat(pl).Candidates[primary].PerOutputChunk.Record(0, 20_000_000)
		chat(pl).Candidates[primary].PerOutputChunk.Record(3, 30_000_000)
	}, map[string]float64{`ruralz_ai_time_per_output_chunk_seconds{aimodel="support-chat",` + mini + `}`: 2})
	add("lost cache markers", func(pl *Plan) { chat(pl).Candidates[backup].MarkersDropped.Add(0, 3) },
		map[string]float64{`ruralz_ai_cache_markers_dropped_total{aimodel="support-chat",` + claude + `}`: 3})
	add("a candidate that cannot express the request", func(pl *Plan) { chat(pl).Candidates[backup].Unfit.Add(0, 1) },
		map[string]float64{`ruralz_ai_unfit_candidates_total{aimodel="support-chat",` + claude + `}`: 1})
	add("an estimate", func(pl *Plan) { chat(pl).Candidates[primary].Estimated(0, 110, 100) },
		map[string]float64{`ruralz_ai_estimate_error_ratio{` + mini + `}`: 1})

	for class, name := range catalog.AIErrorClasses() {
		add("a Provider Fallback for "+name, func(pl *Plan) { chat(pl).Fallback(2, primary, backup, class) },
			map[string]float64{fmt.Sprintf(`ruralz_ai_fallbacks_total{aimodel="support-chat",error_class=%q,from="openai-prod",to="anthropic-prod"}`, name): 1})
	}
	add("a Provider Fallback the other way", func(pl *Plan) { chat(pl).Fallback(0, backup, cheap, emit.AIErrorServer) },
		map[string]float64{`ruralz_ai_fallbacks_total{aimodel="support-chat",error_class="server_error",from="anthropic-prod",to="openai-prod"}`: 1})
	add("a Provider Fallback within an AIProvider", func(pl *Plan) { chat(pl).Fallback(0, primary, cheap, emit.AIErrorContextWindow) },
		map[string]float64{`ruralz_ai_fallbacks_total{aimodel="support-chat",error_class="context_window",from="openai-prod",to="openai-prod"}`: 1})
	add("another try at the same candidate", func(pl *Plan) { chat(pl).Fallback(0, primary, primary, emit.AIErrorConnect) }, nil)

	add("the age of a token", func(pl *Plan) { pl.AICredential("openai-prod").Age.Set(90) },
		map[string]float64{`ruralz_ai_provider_token_age_seconds{provider="openai-prod"}`: 90})
	for i, name := range catalog.AIRefreshFailureReasons() {
		add("a failed fetch of a token: "+name, func(pl *Plan) { pl.AICredential("anthropic-prod").Failures[i].Add(0, 1) },
			map[string]float64{fmt.Sprintf(`ruralz_ai_provider_refresh_failures_total{provider="anthropic-prod",reason=%q}`, name): 1})
	}
	add("the credentials of an AIProvider that the Node fetches none for", func(pl *Plan) {
		for _, name := range []string{"ollama-local", "other", ""} {
			pl.AICredential(name).Age.Set(90)
			pl.AICredential(name).Failures[emit.AIRefreshSecret].Add(0, 1)
		}
	}, nil)

	for i, name := range catalog.AIBudgetResults() {
		add("a Token Budget result "+name, func(pl *Plan) { pl.Policy("budget").AI.Budget[i].Add(0, 1) },
			map[string]float64{fmt.Sprintf(`ruralz_ai_budget_decisions_total{policy="budget",result=%q}`, name): 1})
	}
	for _, p := range []phase.Phase{phase.OnRequestBody, phase.OnResponse, phase.OnChunk} {
		for _, a := range []usage.GuardrailAction{usage.GuardrailBlock, usage.GuardrailRedact, usage.GuardrailFlag, usage.GuardrailSkip} {
			add(fmt.Sprintf("a guardrail's %s in %s", a, p), func(pl *Plan) {
				pl.Policy("moderate").AI.Decided(0, usage.Guardrail{Policy: "moderate", Phase: p, Action: a})
			}, map[string]float64{fmt.Sprintf(`ruralz_ai_guardrail_decisions_total{action=%q,phase=%q,policy="moderate"}`, a, p): 1})
		}
	}
	for i, res := range []usage.CacheResult{usage.CacheHit, usage.CacheMiss, usage.CacheBypass} {
		name := catalog.AISemanticCacheResults()[i]
		add("a Semantic Cache "+name, func(pl *Plan) { pl.Route("chat").AI.Lookup(0, res) },
			map[string]float64{fmt.Sprintf(`ruralz_ai_semantic_cache_requests_total{result=%q,route="chat"}`, name): 1})
	}
	for i, name := range catalog.AISemanticCacheSkipReasons() {
		add("a completion not stored: "+name, func(pl *Plan) { pl.Route("chat").AI.StoreSkipped[i].Add(0, 1) },
			map[string]float64{fmt.Sprintf(`ruralz_ai_semantic_cache_store_skipped_total{reason=%q,route="chat"}`, name): 1})
	}

	for m, method := range catalog.AIMCPMethods() {
		for v, version := range catalog.AIMCPVersions() {
			add("a message "+method+" in "+version, func(pl *Plan) { pl.Policy("shop").AI.MCP.Messages[m][v].Add(0, 1) },
				map[string]float64{fmt.Sprintf(`ruralz_ai_mcp_messages_total{method=%q,policy="shop",version=%q}`, method, version): 1})
		}
	}
	for i, code := range catalog.AIMCPErrors() {
		add("the JSON-RPC error "+code, func(pl *Plan) { pl.Policy("shop").AI.MCP.Errors[i].Add(0, 1) },
			map[string]float64{fmt.Sprintf(`ruralz_ai_mcp_rpc_errors_total{error=%q,policy="shop"}`, code): 1})
	}
	add("calls of tools", func(pl *Plan) {
		tools := pl.Policy("shop").AI.MCP.Tools
		tools[listOrders].Duration.Record(0, 3_000_000)
		tools[getOrder].Duration.Record(0, 3_000_000)
		tools[getOrder].Duration.Record(1, 5_000_000)
		tools[getOrder].Errors.Add(0, 1)
	}, map[string]float64{
		`ruralz_ai_mcp_tool_duration_seconds{policy="shop",tool="list-orders"}`: 1,
		`ruralz_ai_mcp_tool_duration_seconds{policy="shop",tool="get-order"}`:   2,
		`ruralz_ai_mcp_tool_errors_total{policy="shop",tool="get-order"}`:       1,
	})

	ofPolicy := func(pl *Plan, route, policy string) *emit.AICallMetrics {
		return pl.Route(route).AI.Call(pl.Policy(policy).AI.Calls[0])
	}
	add("a cache embedding", func(pl *Plan) {
		c := ofPolicy(pl, "chat", "answers")
		c.Settle(0, goldTier, &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 9}, Currency: "USD", Cost: cost("0.00000018")})
		c.Duration.Record(0, 40_000_000)
	}, map[string]float64{
		`ruralz_ai_tokens_total{aimodel="",` + embed + `,route="chat",type="input"}`:             9,
		`ruralz_ai_cost_total{aimodel="",currency="USD",` + embed + `,route="chat",tier="gold"}`: 0.00000018,
		`ruralz_ai_settlements_total{` + embed + `}`:                                             1,
		`ruralz_ai_request_duration_seconds{aimodel="",` + embed + `}`:                           1,
	})
	add("a moderation call", func(pl *Plan) {
		c := ofPolicy(pl, "chat", "moderate")
		c.Settle(0, noTier, &usage.Attempt{Settlement: usage.SettlementReported})
		c.Duration.Record(0, 40_000_000)
	}, map[string]float64{
		`ruralz_ai_unpriced_requests_total{aimodel="",` + moderate + `}`:  1,
		`ruralz_ai_settlements_total{` + moderate + `}`:                   1,
		`ruralz_ai_request_duration_seconds{aimodel="",` + moderate + `}`: 1,
	})
	add("a moderation call that failed", func(pl *Plan) {
		ofPolicy(pl, "chat", "moderate").Settle(0, noTier, &usage.Attempt{Settlement: usage.SettlementFailed, ErrorClass: "credential"})
	}, failedFor("credential", moderate))
	add("what the call of a Policy never has", func(pl *Plan) {
		c := ofPolicy(pl, "chat", "answers")
		c.FirstToken.Record(0, 1)
		c.PerOutputChunk.Record(0, 1)
		c.MarkersDropped.Add(0, 1)
		c.Unfit.Add(0, 1)
		c.Estimated(0, 1, 1)
	}, nil)

	add("a Policy's call on a Route without the Policy", func(pl *Plan) {
		c := ofPolicy(pl, "embed", "answers")
		c.Settle(0, noTier, &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 1}})
	}, nil)
	add("a Semantic Cache on a Route without one", func(pl *Plan) {
		pl.Route("embed").AI.Lookup(0, usage.CacheHit)
		pl.Route("web").AI.StoreSkipped[emit.AISkipCap].Add(0, 1)
	}, nil)
	add("what another type of Policy decides", func(pl *Plan) {
		pl.Policy("answers").AI.Budget[emit.AIBudgetDenied].Add(0, 1)
		pl.Policy("budget").AI.Decided(0, usage.Guardrail{Phase: phase.OnRequestBody, Action: usage.GuardrailBlock})
		pl.Policy("budget").AI.MCP.Errors[emit.AIMCPErrorParse].Add(0, 1)
	}, nil)
	add("a guardrail in a Phase it does not run in", func(pl *Plan) {
		pl.Policy("idle").AI.Decided(0, usage.Guardrail{Phase: phase.OnChunk, Action: usage.GuardrailBlock})
		pl.Policy("moderate").AI.Decided(0, usage.Guardrail{Phase: phase.OnLog, Action: usage.GuardrailBlock})
	}, nil)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, clk := newTestRegistry(t, nil)
			pl, bind := admitBind(t, r, supportShape())
			defer bind.Release()
			tt.record(pl)
			checkRecorded(t, collectNow(t, r, clk), tt.want)
		})
	}
}

// TestAIRecordedValues: the histograms hold what they are given in seconds
// and as a ratio.
func TestAIRecordedValues(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, bind := admitBind(t, r, supportShape())
	defer bind.Release()
	c := pl.AIModel("chat", "support-chat").Candidates[primary]
	c.Duration.Record(0, 1_500_000_000)
	c.FirstToken.Record(0, 250_000_000)
	c.PerOutputChunk.Record(0, 20_000_000)
	c.Estimated(0, 5, 4)
	pts := collectNow(t, r, clk)
	const mini = `model="gpt-4.1-mini",provider="openai-prod"}`
	for k, want := range map[string]float64{
		`ruralz_ai_request_duration_seconds{aimodel="support-chat",` + mini:      1.5,
		`ruralz_ai_time_to_first_token_seconds{aimodel="support-chat",` + mini:   0.25,
		`ruralz_ai_time_per_output_chunk_seconds{aimodel="support-chat",` + mini: 0.02,
		`ruralz_ai_estimate_error_ratio{` + mini:                                 1.25,
	} {
		if p := mustGet(t, pts, k); p.count != 1 || p.sum != want {
			t.Errorf("%s holds %d values of %v together, want one of %v", k, p.count, p.sum, want)
		}
	}
}

// TestAIModelOfPlan: a Plan returns the handles of a candidate by its place in
// the AIModel, those of an AIModel only for a Route that serves it, and
// candidates that call the same model share theirs.
func TestAIModelOfPlan(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	s := supportShape()
	s.AI.Models = append(s.AI.Models, emit.AIModelShape{Name: "twice", Candidates: []emit.AICallShape{
		call("openai-prod", "gpt-4.1-mini", "USD"), call("anthropic-prod", "claude-sonnet-4-5", "EUR"), call("openai-prod", "gpt-4.1-mini", "USD"),
	}})
	s.AI.Routes[0].Models = []string{"twice", "embedder"}
	pl, bind := admitBind(t, r, s)
	defer bind.Release()
	twice := pl.AIModel("embed", "twice")
	if len(twice.Candidates) != 3 || twice.Candidates[0] != twice.Candidates[2] || twice.Candidates[0] == twice.Candidates[1] {
		t.Errorf("the handles of the candidates are %p, want those of the first and the third alike", twice.Candidates)
	}
	one := usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 1}, Currency: "USD"}
	twice.Candidates[0].Settle(0, noTier, &one)
	twice.Candidates[2].Settle(0, noTier, &one)
	twice.Fallback(0, 0, 2, emit.AIErrorConnect)
	pl.AIModel("chat", "support-chat").Candidates[primary].Settle(0, noTier, &one)
	pts := collectNow(t, r, clk)
	for k, want := range map[string]float64{
		`ruralz_ai_tokens_total{aimodel="twice",model="gpt-4.1-mini",provider="openai-prod",route="embed",type="input"}`:       2,
		`ruralz_ai_tokens_total{aimodel="support-chat",model="gpt-4.1-mini",provider="openai-prod",route="chat",type="input"}`: 1,
		`ruralz_ai_fallbacks_total{aimodel="twice",error_class="connect",from="openai-prod",to="openai-prod"}`:                 1,
		// Both AIModels call the same model, whose settlements are one series.
		`ruralz_ai_settlements_total{model="gpt-4.1-mini",provider="openai-prod"}`: 3,
	} {
		if got := mustGet(t, pts, k).value; got != want {
			t.Errorf("%s = %v, want %v", k, got, want)
		}
	}
	for _, tt := range []struct{ name, route, model string }{
		{"an AIModel that another Route serves", "embed", "support-chat"},
		{"a Route that is no AI Route", "web", "support-chat"},
		{"an AIModel the Revision lacks", "chat", "other"},
		{"the calls of the Policies", "chat", ""},
		{"a Route the Revision lacks", "other", "support-chat"},
	} {
		if m := pl.AIModel(tt.route, tt.model); m == nil || len(m.Candidates) != 0 || m.Fallbacks == nil {
			t.Errorf("%s has the handles %+v, want some of no candidate", tt.name, m)
		}
	}
	if calls := pl.Policy("budget").AI.Calls; len(calls) != 0 {
		t.Errorf("a Policy without a provider call has the calls %v", calls)
	}
}

// TestAIPolicyCalls: a Policy has a call for each it names, in its order; two
// Policies that call the same model share its label sets; and the ID of one
// finds the handles on each Route that has the Policy.
func TestAIPolicyCalls(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	s := supportShape()
	moderation, second := call("openai-prod", "omni-moderation-latest", ""), call("mistral-eu", "mistral-moderation-latest", "EUR")
	s.Policies[1].Calls = []emit.AICallShape{second, moderation}
	s.Policies[2].Calls = []emit.AICallShape{moderation}
	s.AI.Routes[0].Policies = []string{"idle"}
	s.AI.Routes[1].Policies = []string{"moderate", "idle", "answers"}
	pl, bind := admitBind(t, r, s)
	defer bind.Release()
	ids := pl.Policy("moderate").AI.Calls
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("the calls of moderate are %v, want two", ids)
	}
	settled := usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 1}}
	chat, embed := &pl.Route("chat").AI, &pl.Route("embed").AI
	chat.Call(ids[0]).Settle(0, noTier, &settled)
	chat.Call(ids[1]).Settle(0, noTier, &settled)
	chat.Call(pl.Policy("idle").AI.Calls[0]).Settle(0, noTier, &settled)
	embed.Call(pl.Policy("idle").AI.Calls[0]).Settle(0, noTier, &settled)
	embed.Call(ids[0]).Settle(0, noTier, &settled) // no Policy of the Route
	pts := collectNow(t, r, clk)
	for k, want := range map[string]float64{
		`ruralz_ai_tokens_total{aimodel="",model="mistral-moderation-latest",provider="mistral-eu",route="chat",type="input"}`: 1,
		`ruralz_ai_tokens_total{aimodel="",model="omni-moderation-latest",provider="openai-prod",route="chat",type="input"}`:   2,
		`ruralz_ai_tokens_total{aimodel="",model="omni-moderation-latest",provider="openai-prod",route="embed",type="input"}`:  1,
		`ruralz_ai_settlements_total{model="omni-moderation-latest",provider="openai-prod"}`:                                   3,
		`ruralz_ai_settlements_total{model="mistral-moderation-latest",provider="mistral-eu"}`:                                 1,
	} {
		if got := mustGet(t, pts, k).value; got != want {
			t.Errorf("%s = %v, want %v", k, got, want)
		}
	}
	if k := `ruralz_ai_tokens_total{aimodel="",model="mistral-moderation-latest",provider="mistral-eu",route="embed",type="input"}`; pts[k].kind != "" {
		t.Errorf("%s exists on a Route without the Policy", k)
	}
}

// TestAIFolding: what does not fit a limit of a family folds into its
// _overflow label set, whose every resource label reads _overflow but the
// currency of a cost, since amounts of two currencies have no sum. The rest
// keeps its own, and Plan.Folded and the folded gauge count what folded.
func TestAIFolding(t *testing.T) {
	record := func(pl *Plan) {
		for i, m := range pl.AIModel("chat", "support-chat").Candidates {
			c, err := price.ParseCost("0.1")
			if err != nil {
				t.Fatal(err)
			}
			currency := "USD"
			if i == backup {
				currency = "EUR"
			}
			m.Settle(0, i%2, &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Output: 10}, Currency: currency, Cost: c})
			m.Duration.Record(0, 1)
		}
		pl.AIModel("chat", "support-chat").Fallback(0, primary, backup, emit.AIErrorConnect)
		pl.AIModel("chat", "support-chat").Fallback(0, backup, cheap, emit.AIErrorConnect)
		pl.Route("chat").AI.Lookup(0, usage.CacheHit)
		for _, name := range []string{"anthropic-prod", "openai-prod"} {
			pl.AICredential(name).Failures[emit.AIRefreshDenied].Add(0, 1)
			pl.AICredential(name).Age.Set(90)
		}
		shop := pl.Policy("shop").AI.MCP
		shop.Messages[emit.AIMCPToolsCall][emit.AIMCPVersion2026July].Add(0, 1)
		shop.Errors[emit.AIMCPErrorInvalidParams].Add(0, 1)
		for _, tool := range shop.Tools {
			tool.Duration.Record(0, 1)
			tool.Errors.Add(0, 1)
		}
	}
	const (
		overModel = `aimodel="_overflow",model="_overflow",provider="_overflow"`
		claude    = `model="claude-sonnet-4-5",provider="anthropic-prod"`
		mini      = `model="gpt-4.1-mini",provider="openai-prod"`
		nano      = `model="gpt-4.1-nano",provider="openai-prod"`
	)
	fallback := func(aimodel, from, to string) string {
		return fmt.Sprintf(`ruralz_ai_fallbacks_total{aimodel=%q,error_class="connect",from=%q,to=%q}`, aimodel, from, to)
	}
	message := func(policy string) string {
		return fmt.Sprintf(`ruralz_ai_mcp_messages_total{method="tools/call",policy=%q,version="2026-07-28"}`, policy)
	}
	rpcError := func(policy string) string {
		return fmt.Sprintf(`ruralz_ai_mcp_rpc_errors_total{error="-32602",policy=%q}`, policy)
	}
	calls := func(policy, tool string) string {
		return fmt.Sprintf(`ruralz_ai_mcp_tool_duration_seconds{policy=%q,tool=%q}`, policy, tool)
	}
	failures := func(policy, tool string) string {
		return fmt.Sprintf(`ruralz_ai_mcp_tool_errors_total{policy=%q,tool=%q}`, policy, tool)
	}
	for _, tt := range []struct {
		name   string
		limits Limits
		folded map[string]int
		want   map[string]float64
	}{
		{
			name:   "one token label set too few",
			limits: Limits{CounterFamily: 29},
			// embed's come last, in the order of the Routes.
			folded: map[string]int{catalog.AITokensTotal: 5, catalog.AIUsageMissingTotal: 5, catalog.AIFailedAttemptsTotal: 40, catalog.AIMCPMessagesTotal: 32},
			want: map[string]float64{
				message(Overflow):               1,
				rpcError("shop"):                1,
				calls("shop", "list-orders"):    1,
				calls("shop", "get-order"):      1,
				failures("shop", "list-orders"): 1,
				failures("shop", "get-order"):   1,
				`ruralz_ai_tokens_total{aimodel="support-chat",` + claude + `,route="chat",type="output"}`:            10,
				`ruralz_ai_tokens_total{aimodel="support-chat",` + mini + `,route="chat",type="output"}`:              10,
				`ruralz_ai_tokens_total{aimodel="support-chat",` + nano + `,route="chat",type="output"}`:              10,
				`ruralz_ai_cost_total{aimodel="support-chat",currency="EUR",` + claude + `,route="chat",tier="gold"}`: 0.1,
				`ruralz_ai_cost_total{aimodel="support-chat",currency="USD",` + mini + `,route="chat",tier=""}`:       0.1,
				`ruralz_ai_cost_total{aimodel="support-chat",currency="USD",` + nano + `,route="chat",tier=""}`:       0.1,
				fallback("support-chat", "openai-prod", "anthropic-prod"):                                             1,
				fallback("support-chat", "anthropic-prod", "openai-prod"):                                             1,
				`ruralz_ai_settlements_total{` + claude + `}`:                                                         1,
				`ruralz_ai_settlements_total{` + mini + `}`:                                                           1,
				`ruralz_ai_settlements_total{` + nano + `}`:                                                           1,
				`ruralz_ai_request_duration_seconds{aimodel="support-chat",` + claude + `}`:                           1,
				`ruralz_ai_request_duration_seconds{aimodel="support-chat",` + mini + `}`:                             1,
				`ruralz_ai_request_duration_seconds{aimodel="support-chat",` + nano + `}`:                             1,
				`ruralz_ai_semantic_cache_requests_total{result="hit",route="chat"}`:                                  1,
				`ruralz_ai_provider_refresh_failures_total{provider="anthropic-prod",reason="denied"}`:                1,
				`ruralz_ai_provider_refresh_failures_total{provider="openai-prod",reason="denied"}`:                   1,
				`ruralz_ai_provider_token_age_seconds{provider="anthropic-prod"}`:                                     90,
				`ruralz_ai_provider_token_age_seconds{provider="openai-prod"}`:                                        90,
			},
		},
		{
			name:   "room for one call",
			limits: Limits{CounterFamily: 5, HistogramFamily: 1},
			folded: map[string]int{
				catalog.AITokensTotal: 25, catalog.AICostTotal: 4, catalog.AIUnpricedRequestsTotal: 1, catalog.AIRequestDurationSeconds: 5,
				catalog.AITimeToFirstTokenSeconds: 3, catalog.AITimePerOutputChunkSeconds: 3, catalog.AIEstimateErrorRatio: 3,
				catalog.AIFallbacksTotal: 27, catalog.AIUsageMissingTotal: 25, catalog.AIFailedAttemptsTotal: 60,
				catalog.AIAbandonedAttemptsTotal: 1, catalog.AISettlementsTotal: 1, catalog.AIGuardrailDecisionsTotal: 12,
				catalog.AISemanticCacheStoreSkippedTotal: 8, catalog.AIMCPMessagesTotal: 32, catalog.AIMCPRPCErrorsTotal: 6,
				catalog.AIMCPToolDurationSeconds: 2, catalog.AIProviderRefreshFailuresTotal: 12,
			},
			want: map[string]float64{
				message(Overflow):  1,
				rpcError(Overflow): 1,
				// The tools of an MCP Server fold together.
				calls(Overflow, Overflow):       2,
				failures("shop", "list-orders"): 1,
				failures("shop", "get-order"):   1,
				// The calls of the Policies come first: one has the token label
				// sets, and one a price, beside which Anthropic's has room.
				`ruralz_ai_tokens_total{` + overModel + `,route="_overflow",type="output"}`:                                                          30,
				`ruralz_ai_cost_total{aimodel="support-chat",currency="EUR",` + claude + `,route="chat",tier="gold"}`:                                0.1,
				`ruralz_ai_cost_total{aimodel="_overflow",currency="USD",model="_overflow",provider="_overflow",route="_overflow",tier="_overflow"}`: 0.2,
				fallback(Overflow, Overflow, Overflow):                                            2,
				`ruralz_ai_settlements_total{` + claude + `}`:                                     1,
				`ruralz_ai_settlements_total{` + mini + `}`:                                       1,
				`ruralz_ai_settlements_total{` + nano + `}`:                                       1,
				`ruralz_ai_request_duration_seconds{` + overModel + `}`:                           3,
				`ruralz_ai_semantic_cache_requests_total{result="hit",route="chat"}`:              1,
				`ruralz_ai_provider_refresh_failures_total{provider="_overflow",reason="denied"}`: 2,
				`ruralz_ai_provider_token_age_seconds{provider="anthropic-prod"}`:                 90,
				`ruralz_ai_provider_token_age_seconds{provider="openai-prod"}`:                    90,
			},
		},
		{
			name:   "no room for a series",
			limits: Limits{Revision: 1},
			folded: map[string]int{
				catalog.AITokensTotal: 30, catalog.AICostTotal: 8, catalog.AIUnpricedRequestsTotal: 5, catalog.AIRequestDurationSeconds: 6,
				catalog.AITimeToFirstTokenSeconds: 4, catalog.AITimePerOutputChunkSeconds: 4, catalog.AIEstimateErrorRatio: 4,
				catalog.AIFallbacksTotal: 27, catalog.AIUsageMissingTotal: 30, catalog.AIFailedAttemptsTotal: 60,
				catalog.AIAbandonedAttemptsTotal: 6, catalog.AISettlementsTotal: 6, catalog.AIGuardrailDecisionsTotal: 16,
				catalog.AIBudgetDecisionsTotal: 5, catalog.AISemanticCacheRequestsTotal: 3, catalog.AISemanticCacheStoreSkippedTotal: 8,
				catalog.AICacheMarkersDroppedTotal: 4, catalog.AIMCPMessagesTotal: 32, catalog.AIMCPRPCErrorsTotal: 6,
				catalog.AIMCPToolDurationSeconds: 2, catalog.AIMCPToolErrorsTotal: 2, catalog.AIUnfitCandidatesTotal: 4,
				catalog.AIProviderTokenAgeSeconds: 2, catalog.AIProviderRefreshFailuresTotal: 12,
			},
			want: map[string]float64{
				message(Overflow):            1,
				rpcError(Overflow):           1,
				calls(Overflow, Overflow):    2,
				failures(Overflow, Overflow): 2,
				`ruralz_ai_tokens_total{` + overModel + `,route="_overflow",type="output"}`:                                                          30,
				`ruralz_ai_cost_total{aimodel="_overflow",currency="EUR",model="_overflow",provider="_overflow",route="_overflow",tier="_overflow"}`: 0.1,
				`ruralz_ai_cost_total{aimodel="_overflow",currency="USD",model="_overflow",provider="_overflow",route="_overflow",tier="_overflow"}`: 0.2,
				fallback(Overflow, Overflow, Overflow):                                            2,
				`ruralz_ai_settlements_total{model="_overflow",provider="_overflow"}`:             3,
				`ruralz_ai_request_duration_seconds{` + overModel + `}`:                           3,
				`ruralz_ai_semantic_cache_requests_total{result="hit",route="_overflow"}`:         1,
				`ruralz_ai_provider_refresh_failures_total{provider="_overflow",reason="denied"}`: 2,
				`ruralz_ai_provider_token_age_seconds{provider="_overflow"}`:                      90,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, clk := newTestRegistry(t, func(o *Options) { o.Limits = tt.limits })
			pl, bind := admitBind(t, r, supportShape())
			defer bind.Release()
			pts := collectNow(t, r, clk)
			for _, name := range aiFamilyNames(r) {
				if r.byName[name].role == roleNode {
					continue
				}
				if got := pl.Folded(name); got != tt.folded[name] {
					t.Errorf("%s: %d label sets folded, want %d", name, got, tt.folded[name])
				}
				if got := mustGet(t, pts, fmt.Sprintf("%s{instrument=%q}", catalog.TelemetryFoldedLabelSets, name)).value; got != float64(tt.folded[name]) {
					t.Errorf("%s: the folded gauge says %v, want %d", name, got, tt.folded[name])
				}
			}
			checkRecorded(t, pts, nil)
			record(pl)
			checkRecorded(t, collectNow(t, r, clk), tt.want)
		})
	}
}

// TestAIFoldedFallbacks: the Provider Fallbacks of an AIModel are admitted or
// folded together, so its pairs never split between their own label sets and
// _overflow.
func TestAIFoldedFallbacks(t *testing.T) {
	pairs := 3 * emit.NumAIErrorClasses
	for _, tt := range []struct{ limit, folded, own int }{{pairs, 0, 3}, {pairs - 1, pairs, 0}} {
		r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: tt.limit} })
		pl, bind := admitBind(t, r, supportShape())
		if got := pl.Folded(catalog.AIFallbacksTotal); got != tt.folded {
			t.Errorf("limit %d: %d label sets folded, want %d", tt.limit, got, tt.folded)
		}
		m := pl.AIModel("chat", "support-chat")
		m.Fallback(0, primary, backup, emit.AIErrorCredential)
		m.Fallback(0, backup, cheap, emit.AIErrorCredential)
		m.Fallback(0, cheap, primary, emit.AIErrorCredential)
		own := 0
		for k, p := range familySeries(collectNow(t, r, clk), catalog.AIFallbacksTotal) {
			if p.value != 0 && !strings.Contains(k, Overflow) {
				own++
			}
		}
		if own != tt.own {
			t.Errorf("limit %d: %d pairs recorded into label sets of their own, want %d", tt.limit, own, tt.own)
		}
		bind.Release()
	}
}

// TestAIManyRoutes: a Revision whose Routes serve every AIModel holds
// decisions and handles for the label sets it admits, and one more of each
// family for all that fold, however many calls that are.
func TestAIManyRoutes(t *testing.T) {
	const routes, models = 300, 60
	s := emit.Shape{}
	var names []string
	for m := range models {
		names = append(names, fmt.Sprintf("m%d", m))
		s.AI.Models = append(s.AI.Models, emit.AIModelShape{Name: names[m], Candidates: []emit.AICallShape{call("p0", names[m], "USD"), call("p1", names[m], "USD")}})
	}
	for i := range routes {
		s.Routes = append(s.Routes, fmt.Sprintf("r%d", i))
		s.AI.Routes = append(s.AI.Routes, emit.AIRouteShape{Route: s.Routes[i], Models: names})
	}
	r, _ := newTestRegistry(t, func(o *Options) { o.Limits = Limits{CounterFamily: 600} })
	units := 0
	for _, u := range decideShape(t, r, s) {
		if u.fam.perCall() {
			units++
		}
	}
	// 600 label sets are 120 calls of five token types and 600 of one Tier.
	if want := 120 + 600 + 2; units != want {
		t.Errorf("%d decisions about the calls of the Routes, want %d", units, want)
	}
	pl, bind := admitBind(t, r, s)
	defer bind.Release()
	calls := routes * models * 2
	if got, want := pl.Folded(catalog.AITokensTotal), 5*calls-600; got != want {
		t.Errorf("%d token label sets folded, want %d", got, want)
	}
	if got, want := pl.Folded(catalog.AICostTotal), calls-600; got != want {
		t.Errorf("%d cost label sets folded, want %d", got, want)
	}
	if pl.AIModel("r9", "m5") != pl.AIModel("r99", "m5") {
		t.Error("two Routes whose label sets fold have handles of their own")
	}
	if pl.AIModel("r0", "m0") == pl.AIModel("r99", "m0") {
		t.Error("a Route with label sets of its own has the handles of those that fold")
	}
}

// TestAIReload: the counts of an AI Route go on over a Hot Reload, also when
// the order of the candidates changes, and a price in another currency
// starts from 0.
func TestAIReload(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	pl, first := admitBind(t, r, supportShape())
	cents, err := price.ParseCost("0.01")
	if err != nil {
		t.Fatal(err)
	}
	used := func(currency string) *usage.Attempt {
		return &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 1}, Currency: currency, Cost: cents}
	}
	pl.AIModel("chat", "support-chat").Candidates[primary].Settle(0, noTier, used("USD"))
	pl.AIModel("chat", "support-chat").Candidates[backup].Settle(0, noTier, used("EUR"))
	s := supportShape()
	c := s.AI.Models[0].Candidates
	c[primary], c[backup] = c[backup], c[primary]
	c[0].Currency = "CHF"
	next, second := admitBind(t, r, s)
	defer second.Release()
	first.Release()
	next.AIModel("chat", "support-chat").Candidates[1].Settle(0, noTier, used("USD"))
	next.AIModel("chat", "support-chat").Candidates[0].Settle(0, noTier, used("CHF"))
	pts := collectNow(t, r, clk)
	for k, want := range map[string]float64{
		`ruralz_ai_cost_total{aimodel="support-chat",currency="USD",model="gpt-4.1-mini",provider="openai-prod",route="chat",tier=""}`:         0.02,
		`ruralz_ai_cost_total{aimodel="support-chat",currency="CHF",model="claude-sonnet-4-5",provider="anthropic-prod",route="chat",tier=""}`: 0.01,
		`ruralz_ai_settlements_total{model="claude-sonnet-4-5",provider="anthropic-prod"}`:                                                     2,
		`ruralz_ai_settlements_total{model="gpt-4.1-mini",provider="openai-prod"}`:                                                             2,
	} {
		if got := mustGet(t, pts, k).value; got != want {
			t.Errorf("%s = %v, want %v", k, got, want)
		}
	}
	for k := range familySeries(pts, catalog.AICostTotal) {
		if strings.Contains(k, `currency="EUR"`) && !strings.Contains(k, Overflow) {
			t.Errorf("%s outlived its Revision", k)
		}
	}
}

// TestAIRetiringFolds: past the ceiling of the retiring series the label sets
// of an AI Route fold too: what an old Revision still records goes to
// _overflow, a cost to that of its currency, and what it recorded before
// never does.
func TestAIRetiringFolds(t *testing.T) {
	r, clk := newTestRegistry(t, func(o *Options) { o.Limits = Limits{Retiring: 1} })
	old, first := admitBind(t, r, supportShape())
	ten, err := price.ParseCost("10")
	if err != nil {
		t.Fatal(err)
	}
	record := func() {
		m := old.AIModel("chat", "support-chat")
		m.Candidates[primary].Settle(0, noTier, &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 5}, Currency: "USD", Cost: ten})
		m.Candidates[backup].Settle(0, goldTier, &usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 5}, Currency: "EUR", Cost: ten})
		m.Candidates[primary].Duration.Record(0, 1)
		m.Fallback(0, primary, backup, emit.AIErrorRateLimit)
		old.Route("chat").AI.Lookup(0, usage.CacheMiss)
		old.Policy("moderate").AI.Decided(0, usage.Guardrail{Phase: phase.OnChunk, Action: usage.GuardrailFlag})
		old.Policy("shop").AI.MCP.Tools[getOrder].Duration.Record(0, 1)
		old.AICredential("openai-prod").Failures[emit.AIRefreshTimeout].Add(0, 1)
		old.AICredential("openai-prod").Age.Set(90)
	}
	record()
	collectNow(t, r, clk)
	_, second := admitBind(t, r, emit.Shape{Routes: []string{"web"}})
	defer second.Release()
	first.Retire()
	pts := collectNow(t, r, clk)
	checkRecorded(t, pts, nil)
	for k := range pts {
		if strings.HasPrefix(k, "ruralz_ai_") && !strings.HasPrefix(k, catalog.AIIncompleteCapturesTotal) && !strings.Contains(k, Overflow) {
			t.Errorf("%s is still exported", k)
		}
	}
	record()
	const over = `aimodel="_overflow",model="_overflow",provider="_overflow"`
	checkRecorded(t, collectNow(t, r, clk), map[string]float64{
		`ruralz_ai_tokens_total{` + over + `,route="_overflow",type="input"}`:                                                                10,
		`ruralz_ai_cost_total{aimodel="_overflow",currency="USD",model="_overflow",provider="_overflow",route="_overflow",tier="_overflow"}`: 10,
		`ruralz_ai_cost_total{aimodel="_overflow",currency="EUR",model="_overflow",provider="_overflow",route="_overflow",tier="_overflow"}`: 10,
		`ruralz_ai_settlements_total{model="_overflow",provider="_overflow"}`:                                                                2,
		`ruralz_ai_request_duration_seconds{` + over + `}`:                                                                                   1,
		`ruralz_ai_fallbacks_total{aimodel="_overflow",error_class="rate_limit",from="_overflow",to="_overflow"}`:                            1,
		`ruralz_ai_semantic_cache_requests_total{result="miss",route="_overflow"}`:                                                           1,
		`ruralz_ai_guardrail_decisions_total{action="flag",phase="onChunk",policy="_overflow"}`:                                              1,
		`ruralz_ai_mcp_tool_duration_seconds{policy="_overflow",tool="_overflow"}`:                                                           1,
		`ruralz_ai_provider_refresh_failures_total{provider="_overflow",reason="timeout"}`:                                                   1,
		`ruralz_ai_provider_token_age_seconds{provider="_overflow"}`:                                                                         90,
	})
	first.Release()
}

// TestAILabelValues: a model identifier and a Tier are free text. One that
// holds the byte that separates the labels of a key reads U+FFFD in its
// place, and those that then look alike share their label sets.
func TestAILabelValues(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	s := emit.Shape{Routes: []string{"r"}, AI: emit.AIShape{
		Tiers: []string{"", "a\x00b", "a\uFFFDb", "_overflow"},
		Models: []emit.AIModelShape{{Name: "m", Candidates: []emit.AICallShape{
			call("p", "x\x00y", "USD"), call("p", "arn:aws:bedrock:eu-west-1::model/\"é\"", "USD"),
		}}},
		Routes: []emit.AIRouteShape{{Route: "r", Models: []string{"m"}}},
	}}
	pl, bind := admitBind(t, r, s)
	defer bind.Release()
	one, err := price.ParseCost("1")
	if err != nil {
		t.Fatal(err)
	}
	m := pl.AIModel("r", "m")
	for tier := range s.AI.Tiers {
		m.Candidates[0].Settle(0, tier, &usage.Attempt{Settlement: usage.SettlementReported, Currency: "USD", Cost: one})
	}
	m.Candidates[1].Settle(0, noTier, &usage.Attempt{Settlement: usage.SettlementReported, Currency: "USD", Cost: one})
	got := familySeries(collectNow(t, r, clk), catalog.AICostTotal)
	for k, want := range map[string]float64{
		seriesOfCost("x\uFFFDy", ""):                                       1,
		seriesOfCost("x\uFFFDy", "a\uFFFDb"):                               2,
		seriesOfCost("x\uFFFDy", Overflow):                                 1,
		seriesOfCost("arn:aws:bedrock:eu-west-1::model/\"é\"", ""):         1,
		seriesOfCost("arn:aws:bedrock:eu-west-1::model/\"é\"", "a\uFFFDb"): 0,
	} {
		if v := mustGet(t, got, k).value; v != want {
			t.Errorf("%s = %v, want %v", k, v, want)
		}
	}
}

// seriesOfCost is a series of the cost of the AIModel m on the Route r.
func seriesOfCost(model, tier string) string {
	return fmt.Sprintf(`ruralz_ai_cost_total{aimodel="m",currency="USD",model=%q,provider="p",route="r",tier=%q}`, model, tier)
}

// TestAIShapeErrors: a Shape that no Revision produces is refused.
func TestAIShapeErrors(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	for name, change := range map[string]func(*emit.Shape){
		"a first Tier with a name":             func(s *emit.Shape) { s.AI.Tiers = []string{"gold"} },
		"a Tier twice":                         func(s *emit.Shape) { s.AI.Tiers = []string{"", "a", "a"} },
		"no Tier twice":                        func(s *emit.Shape) { s.AI.Tiers = []string{"", ""} },
		"an AIModel without a name":            func(s *emit.Shape) { s.AI.Models[0].Name = "" },
		"an AIModel with a reserved name":      func(s *emit.Shape) { s.AI.Models[0].Name = Overflow },
		"an AIModel twice":                     func(s *emit.Shape) { s.AI.Models = append(s.AI.Models, s.AI.Models[0]) },
		"an AIModel without a candidate":       func(s *emit.Shape) { s.AI.Models[1].Candidates = nil },
		"a candidate without an AIProvider":    func(s *emit.Shape) { s.AI.Models[0].Candidates[0].Provider = "" },
		"a reserved AIProvider":                func(s *emit.Shape) { s.AI.Models[0].Candidates[0].Provider = Overflow },
		"a candidate without a model":          func(s *emit.Shape) { s.AI.Models[0].Candidates[0].Model = "" },
		"a model priced in two currencies":     func(s *emit.Shape) { s.AI.Models[0].Candidates[2] = call("openai-prod", "gpt-4.1-mini", "EUR") },
		"a Policy's call without a model":      func(s *emit.Shape) { s.Policies[1].Calls[0].Model = "" },
		"a Policy's call at another price":     func(s *emit.Shape) { s.Policies[1].Calls[0] = call("openai-prod", "gpt-4.1-mini", "") },
		"an AI Route that is no Route":         func(s *emit.Shape) { s.AI.Routes[0].Route = "other" },
		"an AI Route twice":                    func(s *emit.Shape) { s.AI.Routes[0].Route = "chat" },
		"an AI Route of an unknown AIModel":    func(s *emit.Shape) { s.AI.Routes[0].Models = []string{"other"} },
		"an AI Route of the Policies' AIModel": func(s *emit.Shape) { s.AI.Routes[0].Models = []string{""} },
		"a Policy that calls nothing":          func(s *emit.Shape) { s.AI.Routes[0].Policies = []string{"budget"} },
		"a Policy the Revision lacks":          func(s *emit.Shape) { s.AI.Routes[0].Policies = []string{"other"} },
		"a tool without a name":                func(s *emit.Shape) { s.Policies[4].Tools[getOrder] = "" },
		"a tool twice":                         func(s *emit.Shape) { s.Policies[4].Tools[getOrder] = "list-orders" },
		"a tool of another type of Policy":     func(s *emit.Shape) { s.Policies[0].Tools = []string{"get-order"} },
		"credentials of no AIProvider":         func(s *emit.Shape) { s.AI.Credentials[0] = "" },
		"credentials of a reserved AIProvider": func(s *emit.Shape) { s.AI.Credentials[0] = Overflow },
		"credentials of an AIProvider twice":   func(s *emit.Shape) { s.AI.Credentials[0] = s.AI.Credentials[1] },
		"credentials that nothing uses":        func(s *emit.Shape) { s.AI.Credentials[0] = "mistral-eu" },
	} {
		s := supportShape()
		change(&s)
		if _, err := r.Admit(s); !errors.Is(err, ErrShape) {
			t.Errorf("%s: Admit err = %v, want ErrShape", name, err)
		}
	}
	if _, err := r.Admit(supportShape()); err != nil {
		t.Errorf("Admit of the shape itself: %v", err)
	}
}

// TestMCPToolNames: a tool is named by its author and may read like a reserved
// label value. Its series stay its own, since the Policy beside it says whose they
// are, and a name goes on counting when the tools of the next Revision stand in
// another order.
func TestMCPToolNames(t *testing.T) {
	r, clk := newTestRegistry(t, nil)
	shape := func(tools ...string) emit.Shape {
		return emit.Shape{Policies: []emit.PolicyShape{{Name: "shop", Type: typeMCP, Phases: phases(phase.OnRequestBody), Tools: tools}}}
	}
	pl, first := admitBind(t, r, shape(Overflow, "get.order"))
	pl.Policy("shop").AI.MCP.Tools[0].Errors.Add(0, 1)
	pl.Policy("shop").AI.MCP.Tools[1].Errors.Add(0, 2)
	next, second := admitBind(t, r, shape("get.order", "cancel_order", Overflow))
	defer second.Release()
	first.Release()
	next.Policy("shop").AI.MCP.Tools[0].Errors.Add(0, 4)
	next.Policy("shop").AI.MCP.Tools[1].Errors.Add(0, 8)
	next.Policy("shop").AI.MCP.Tools[2].Errors.Add(0, 16)
	checkRecorded(t, collectNow(t, r, clk), map[string]float64{
		`ruralz_ai_mcp_tool_errors_total{policy="shop",tool="_overflow"}`:    1 + 16,
		`ruralz_ai_mcp_tool_errors_total{policy="shop",tool="get.order"}`:    2 + 4,
		`ruralz_ai_mcp_tool_errors_total{policy="shop",tool="cancel_order"}`: 8,
	})
}

// TestAIRepeatedNames: a Route may name a Policy or an AIModel once for each
// scope or Upstream that brings it, which counts once.
func TestAIRepeatedNames(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	s := supportShape()
	want := decisionString(decideShape(t, r, s))
	s.AI.Routes[1].Models = []string{"support-chat", "support-chat"}
	s.AI.Routes[1].Policies = []string{"answers", "moderate", "answers"}
	if got := decisionString(decideShape(t, r, s)); got != want {
		t.Errorf("repeated names are admitted as\n%s\nwant\n%s", got, want)
	}
}

// TestAIAdmissionOrder: label sets are admitted by the bytes of the kind,
// then those of the name: AIModels, the models of AIProviders before the
// credentials that the Node fetches, Policies, Routes, and what the Routes call
// after what every Route has of its own.
func TestAIAdmissionOrder(t *testing.T) {
	r, _ := newTestRegistry(t, nil)
	s := supportShape()
	s.Listeners, s.Upstreams = []string{"public"}, []string{"llm"}
	s.Mirrors = []emit.MirrorShape{{Route: "web", Upstream: "llm"}}
	var order []string
	for _, u := range decideShape(t, r, s) {
		var kind string
		switch {
		case u.fam.perCall():
			kind = "call of a Route"
		case u.fam.perMirror():
			kind = "mirror"
		case u.fam.perCredential():
			kind = "credentials of " + u.res
		default:
			kind = map[role]string{
				roleListener: "listener", roleAIModel: "AIModel", roleAIProvider: "AIProvider", rolePolicy: "Policy", roleRoute: "Route", roleUpstream: "Upstream",
			}[u.kind]
		}
		if n := len(order); n == 0 || order[n-1] != kind {
			order = append(order, kind)
		}
	}
	want := []string{
		"listener", "AIModel", "AIProvider", "credentials of anthropic-prod", "credentials of openai-prod", "Policy", "Route", "mirror", "call of a Route", "Upstream",
	}
	if !slices.Equal(order, want) {
		t.Errorf("admission order %v, want %v", order, want)
	}
}

// moneyCounter returns the counter of money of an AI Route, the only one of its
// registry, and what a scrape of that shows.
func moneyCounter(t testing.TB) (*moneyH, func() float64) {
	t.Helper()
	r, clk := newTestRegistry(t, nil)
	pl, _ := admitBind(t, r, emit.Shape{Routes: []string{"r"}, AI: emit.AIShape{
		Models: []emit.AIModelShape{{Name: "m", Candidates: []emit.AICallShape{call("p", "x", "USD")}}},
		Routes: []emit.AIRouteShape{{Route: "r", Models: []string{"m"}}},
	}})
	h, ok := pl.AIModel("r", "m").Candidates[0].Cost[0].(*moneyH)
	if !ok {
		t.Fatalf("the counter of money is a %T", pl.AIModel("r", "m").Candidates[0].Cost[0])
	}
	return h, func() float64 {
		return mustGet(t, collectNow(t, r, clk), seriesOfCost("x", "")).value
	}
}

// mustCost parses a cost.
func mustCost(t testing.TB, s string) price.Cost {
	t.Helper()
	c, err := price.ParseCost(s)
	if err != nil {
		t.Fatalf("ParseCost(%q): %v", s, err)
	}
	return c
}

// TestMoneyExact: a counter of money adds costs up as decimal numbers, so a
// sum has no error of a float64 in it, and exports the float64 nearest to the
// sum.
func TestMoneyExact(t *testing.T) {
	for _, tt := range []struct {
		name  string
		cost  string
		times int
		want  float64
	}{
		{"nothing", "0", 3, 0},
		{"a tenth, whose sum as float64 is 0.9999999999999999", "0.1", 10, 1},
		{"a price of a token", "0.00000015", 1_000_000, 0.15},
		{"the finest unit", "0.000000000000000001", 1000, 1e-15},
		{"finer than the unit, rounded to the nearest", "0.0000000000000000016", 10, 2e-17},
		{"more digits than 64 bits hold", "123456789.123456789123456789", 2, 246913578.246913578246913578},
		{"a rest that makes whole millionths", "0.0000006", 5, 0.000003},
		{"whole units", "12", 4, 48},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, value := moneyCounter(t)
			c := mustCost(t, tt.cost)
			for i := range tt.times {
				h.Add(stripe(i), c)
			}
			if got := value(); got != tt.want {
				t.Errorf("%d times %s = %v, want %v", tt.times, tt.cost, got, tt.want)
			}
		})
	}
}

// TestMoneyIsTheNearestFloat: whatever costs are added, the exported value is
// the float64 nearest to their exact sum, which is the sum that `ruralz ai
// cost` computes from the access log.
func TestMoneyIsTheNearestFloat(t *testing.T) {
	rng := testRand(7, 19)
	for i := range 40 {
		h, value := moneyCounter(t)
		var sum price.Cost
		for range 1 + rng.IntN(200) {
			c := randomCost(t, rng)
			sum = sum.Add(c)
			h.Add(stripe(rng.IntN(8)), c)
		}
		want, err := strconv.ParseFloat(sum.String(), 64)
		if err != nil {
			t.Fatal(err)
		}
		if got := value(); got != want {
			t.Fatalf("case %d: exported %v of the sum %s, want %v", i, got, sum, want)
		}
	}
}

// randomCost returns a cost of up to 18 decimals.
func randomCost(t testing.TB, rng *rand.Rand) price.Cost {
	t.Helper()
	fraction := fmt.Sprintf("%018d", rng.Int64N(1_000_000_000_000_000_000))
	return mustCost(t, fmt.Sprintf("%d.%s", rng.IntN(50), fraction[:1+rng.IntN(18)]))
}

// TestMoneyCarry: the word of the rests never overflows, however long nobody
// collects: a record that takes it past its limit moves the whole millionths
// to their word, which changes no sum.
func TestMoneyCarry(t *testing.T) {
	h, value := moneyCounter(t)
	s := h.p.Load()
	micros, rest := s.wordAt(0, moneyMicros), s.wordAt(0, moneyRest)
	rest.Store(carryAt - 1)
	h.Add(0, mustCost(t, "0.000000000000000001"))
	if got, want := rest.Load(), uint64(carryAt%price.RestUnits); got != want {
		t.Errorf("the rest is %d after the carry, want %d", got, want)
	}
	if got, want := micros.Load(), uint64(carryAt/price.RestUnits); got != want {
		t.Errorf("%d whole millionths after the carry, want %d", got, want)
	}
	// 2^60 units of 10^-18.
	if got, want := value(), float64(1<<60)/1e18; math.Abs(got-want) > 1e-15 {
		t.Errorf("the sum is %v after the carry, want %v", got, want)
	}
}

// TestMoneyNeverFalls: a collection between the two words of one record, or
// between the two steps of a carry, sees less than was spent. What a counter
// exports never falls, so the last value stands until the record is whole.
func TestMoneyNeverFalls(t *testing.T) {
	h, value := moneyCounter(t)
	h.Add(0, mustCost(t, "1.0000005"))
	s := h.p.Load()
	micros, rest := s.wordAt(0, moneyMicros), s.wordAt(0, moneyRest)
	rest.Add(3 * price.RestUnits)
	if got := value(); got != 1.0000035 {
		t.Fatalf("the sum is %v, want 1.0000035", got)
	}
	rest.Add(^uint64(3*price.RestUnits - 1)) // the first step of a carry of three millionths
	if got := value(); got != 1.0000035 {
		t.Errorf("the sum fell to %v within a carry, want 1.0000035", got)
	}
	micros.Add(3)
	if got := value(); got != 1.0000035 {
		t.Errorf("the sum is %v after the carry, want 1.0000035", got)
	}
	h.Add(0, mustCost(t, "0.5"))
	if got := value(); got != 1.5000035 {
		t.Errorf("the sum is %v after another cost, want 1.5000035", got)
	}
}

// TestMoneyConcurrent: costs that many requests add at once, across carries,
// add up exactly, and no collection meanwhile sees the counter fall.
func TestMoneyConcurrent(t *testing.T) {
	const writers, each = 8, 5000
	h, value := moneyCounter(t)
	h.p.Load().wordAt(0, moneyRest).Store(carryAt - carryAt%price.RestUnits - 1000*price.RestUnits)
	before := h.p.Load().wordAt(0, moneyRest).Load() / price.RestUnits
	c := mustCost(t, "0.000001999999999999")
	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for range each {
				h.Add(stripe(w), c)
			}
		})
	}
	last := 0.0
	for range 50 {
		got := value()
		if got < last {
			t.Errorf("the counter fell from %v to %v", last, got)
		}
		last = got
	}
	wg.Wait()
	sum := mustCost(t, fmt.Sprintf("%d.%06d", before/1_000_000, before%1_000_000))
	for range writers * each {
		sum = sum.Add(c)
	}
	want, err := strconv.ParseFloat(sum.String(), 64)
	if err != nil {
		t.Fatal(err)
	}
	if got := value(); got != want {
		t.Errorf("the sum is %v, want %v", got, want)
	}
}

// TestAIRecordingZeroAllocs: a record takes no lookup by name and allocates
// nothing, whether its label sets have room or fold.
func TestAIRecordingZeroAllocs(t *testing.T) {
	for name, limits := range map[string]Limits{"own label sets": {}, "folded": {Revision: 1}} {
		t.Run(name, func(t *testing.T) {
			r, _ := newTestRegistry(t, func(o *Options) { o.Limits = limits })
			pl, bind := admitBind(t, r, supportShape())
			defer bind.Release()
			m, route, guard := pl.AIModel("chat", "support-chat"), pl.Route("chat"), pl.Policy("moderate")
			id, credential := pl.Policy("answers").AI.Calls[0], pl.AICredential("openai-prod")
			a := usage.Attempt{
				Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 812, CacheRead: 4096, CacheWrite: 1, Output: 230, Reasoning: 7},
				Currency: "USD", Cost: mustCost(t, "0.0071148"),
			}
			if n := testing.AllocsPerRun(1000, func() {
				c := m.Candidates[primary]
				c.Settle(1, goldTier, &a)
				c.Estimated(1, 900, 800)
				c.Duration.Record(1, 1)
				c.FirstToken.Record(1, 1)
				c.PerOutputChunk.Record(1, 1)
				c.MarkersDropped.Add(1, 1)
				c.Unfit.Add(1, 1)
				m.Fallback(1, primary, backup, emit.AIErrorCredential)
				route.AI.Call(id).Settle(1, noTier, &a)
				route.AI.Lookup(1, usage.CacheMiss)
				route.AI.StoreSkipped[emit.AISkipMemory].Add(1, 1)
				guard.AI.Decided(1, usage.Guardrail{Phase: phase.OnChunk, Action: usage.GuardrailBlock})
				credential.Age.Set(90)
				credential.Failures[emit.AIRefreshDenied].Add(1, 1)
			}); n != 0 {
				t.Errorf("%v allocations per request, want 0", n)
			}
		})
	}
}
