// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// aiDashboard charts the AI gateway: what the calls to providers use, cost and
// take, where they fail and fall back, whether their usage was reported, what
// Token Budgets, the Semantic Cache and guardrails decide, and what MCP Servers
// are asked for and answer. Costs are never added up over currencies, nor
// reasoning tokens to the output tokens that they are a part of.
func aiDashboard() dashboardDef {
	const (
		onRoute  = `route=~"$route"`
		called   = `aimodel=~"$aimodel",provider=~"$provider"`
		provider = `provider=~"$provider"`
	)
	sel := func(matchers string) string {
		if matchers == "" {
			return rateWindow
		}
		return "{" + matchers + "}" + rateWindow
	}
	// share is a percentage: the rate of the series of name that part
	// selects, of the rate of those that whole selects.
	share := func(name, by, part, whole string) string {
		return fmt.Sprintf("sum by (%[1]s) (rate(%[2]s%[3]s)) / sum by (%[1]s) (rate(%[2]s%[4]s))", by, name, sel(part), sel(whole))
	}
	// quantilesBy charts quantiles of the histogram name per value of the two
	// labels by, and quantiles per model.
	quantilesBy := func(by [2]string, name, matchers string, qs ...int) []targetDef {
		var out []targetDef
		for _, p := range qs {
			out = append(out, q(fmt.Sprintf("histogram_quantile(%s, sum by (le, %s, %s) (rate(%s_bucket%s)))",
				scaled(p*objectiveScale/100), by[0], by[1], name, sel(matchers)), fmt.Sprintf("p%d {{%s}} {{%s}}", p, by[0], by[1])))
		}
		return out
	}
	quantiles := func(name, matchers string, qs ...int) []targetDef {
		return quantilesBy([2]string{"provider", "model"}, name, matchers, qs...)
	}
	// costPer charts the cost per hour by the given label and currency.
	costPer := func(label string) targetDef {
		return q(fmt.Sprintf("3600 * sum by (%s, currency) (rate(%s%s))", label, catalog.AICostTotal, sel(onRoute+","+called)),
			"{{"+label+"}} {{currency}}")
	}
	const (
		tokens, cache = catalog.AITokensTotal, catalog.AISemanticCacheRequestsTotal
		toolCalls     = `sum by (policy, tool) (rate(` + catalog.AIMCPToolDurationSeconds + `_count` + rateWindow + `))`
	)
	return dashboardDef{
		uid: "ruralz-ai-gateway", title: dashAI,
		description: "Tokens, cost, attempts and their times, Provider Fallbacks and failures, lost usage, and Token Budget, Semantic Cache and guardrail decisions of the selected AIModels and AIProviders; only tokens, cost and the Semantic Cache have a Route. The messages and tool calls of every MCP Server.",
		vars: []queryVar{
			{name: "route", label: "Route", metric: catalog.AITokensTotal},
			{name: "aimodel", label: "AIModel", metric: catalog.AITokensTotal},
			{name: "provider", label: "AIProvider", metric: catalog.AITokensTotal},
		},
		panels: []panelDef{
			ts("Tokens per second by type", unitShort,
				q(`sum by (type) (rate(`+tokens+sel(onRoute+","+called)+`))`, "{{type}}")).
				withDescription("input leaves out the tokens a Prompt Cache served (cache_read) or stored (cache_write); reasoning is a part of output."),
			ts("Tokens per second by model", unitShort,
				q(`sum by (provider, model) (rate(`+tokens+sel(onRoute+","+called+`,type!="reasoning"`)+`))`, "{{provider}} {{model}}")).
				withDescription("Input and output, those of a Prompt Cache included."),
			ts("Cost per hour by AIModel", unitShort, costPer("aimodel")).
				withDescription("In the currency of each AIProvider's pricing. A line without an AIModel is what embeddings and moderations of Policies cost."),
			ts("Cost per hour by Route", unitShort, costPer("route")),
			ts("Cost per hour by Tier", unitShort, costPer("tier")).
				withDescription("A line without a Tier is of requests without a Consumer or whose Consumer has none. The cost of each Consumer is in the access log, which ruralz ai cost adds up."),
			ts("Attempts without a price", unitShort,
				q(`sum by (provider, model) (increase(`+catalog.AIUnpricedRequestsTotal+sel(called)+`)) > 0`, "{{provider}} {{model}}")).
				withDescription("The model has no entry in the pricing of its AIProvider, so the cost panels leave these attempts out."),
			ts("Attempts by model", unitOps,
				q(`sum by (provider, model) (rate(`+catalog.AIRequestDurationSeconds+`_count`+sel(called)+`))`, "{{provider}} {{model}}")),
			ts("Attempt duration", unitSeconds, quantiles(catalog.AIRequestDurationSeconds, called, 50, 99)...).
				withDescription("From sending the request of an attempt until its answer, a streamed one included, was received whole or ended otherwise."),
			ts("Time to first token", unitSeconds, quantiles(catalog.AITimeToFirstTokenSeconds, called, 50, 99)...).
				withDescription("Streamed answers: from sending the request to the first content event."),
			ts("Time per output chunk", unitSeconds, quantiles(catalog.AITimePerOutputChunkSeconds, called, 50, 99)...).
				withDescription("Streamed answers: from each content event to the next."),
			ts("Provider Fallbacks", unitShort,
				q(`sum by (aimodel, from, to, error_class) (increase(`+catalog.AIFallbacksTotal+sel(`aimodel=~"$aimodel",from=~"$provider"`)+`)) > 0`,
					"{{aimodel}} {{from}} to {{to}} {{error_class}}")).
				withDescription("From the AIProvider that failed to the one that followed."),
			ts("Candidates that cannot take the request", unitShort,
				q(`sum by (aimodel, provider, model) (increase(`+catalog.AIUnfitCandidatesTotal+sel(called)+`)) > 0`, "{{aimodel}} {{provider}} {{model}}")).
				withDescription("The API of the candidate has no place for something that the client asks for, or its model does not go with InvokeModel of Bedrock, so the request went on to the next one. Where no candidate can take it, the client gets RZ-AI-002."),
			ts("Share of attempts that failed", unitPercent,
				q(`sum by (provider, model) (rate(`+catalog.AIFailedAttemptsTotal+sel(provider)+`)) / sum by (provider, model) (rate(`+
					catalog.AIRequestDurationSeconds+`_count`+sel(provider)+`))`, "{{provider}} {{model}}")),
			ts("Failed and abandoned attempts", unitOps,
				q(`sum by (provider, model, error_class) (rate(`+catalog.AIFailedAttemptsTotal+sel(provider)+`)) > 0`, "failed {{provider}} {{model}} {{error_class}}"),
				q(`sum by (provider, model) (rate(`+catalog.AIAbandonedAttemptsTotal+sel(provider)+`))`, "abandoned {{provider}} {{model}}")).
				withDescription("failed: an error status, or the provider was never reached. The first one for a credential tickets (RuralzAIProviderCredential). abandoned: Provider Fallback went on, and the provider may bill what it had done."),
			ts("Age of fetched credentials", unitSeconds,
				q(`max by (provider) (`+catalog.AIProviderTokenAgeSeconds+`{`+provider+`})`, "{{provider}}")).
				withDescription("The access token or the keyless AWS credentials that the last attempt used. A Node fetches the next ones at two thirds of their lifetime."),
			ts("Failed fetches of credentials", unitShort,
				q(`sum by (provider, reason) (increase(`+catalog.AIProviderRefreshFailuresTotal+sel(provider)+`)) > 0`, "{{provider}} {{reason}}")).
				withDescription("Each one tickets (RuralzAIProviderRefresh). The Node uses the credentials it holds until they expire; attempts without any fail with the class credential."),
			ts("Settled and missing usage", unitOps,
				q(`sum by (provider) (rate(`+catalog.AISettlementsTotal+sel(provider)+`))`, "settled {{provider}}"),
				q(`sum by (provider, reason) (rate(`+catalog.AIUsageMissingTotal+sel(provider)+`)) > 0`, "{{reason}} {{provider}}")).
				withDescription("settled: the provider reported the final usage. none_reported, interrupted and oversized are lost usage; disconnect and abandoned are not."),
			ts("Model calls with reported usage", unitPercent,
				q("1 - "+lostUsage("sum by (provider) ", provider, strings.Trim(rateWindow, "[]")), "{{provider}}")).
				withDescription("SLO-AI-1 by AIProvider."),
			ts("Estimated to reported input tokens", unitPercent, quantiles(catalog.AIEstimateErrorRatio, provider, 10, 50, 90)...).
				withDescription("Above 100% a Token Budget reserves more than a request uses, below it less. ruralz ai calibrate measures the tokenEstimate of an AIProvider."),
			ts("Token Budget decisions", unitOps,
				q(`sum by (policy, result) (rate(`+catalog.AIBudgetDecisionsTotal+rateWindow+`))`, "{{policy}} {{result}}")).
				withDescription("denied and no_quota refuse the request. fail_closed refuses it and fail_open lets it pass while the State Store cannot decide."),
			ts("Share of requests a Token Budget refused", unitPercent,
				q(share(catalog.AIBudgetDecisionsTotal, "policy", `result=~"denied|no_quota|fail_closed"`, ""), "{{policy}}")),
			ts("Semantic Cache results", unitReqps,
				q(`sum by (route, result) (rate(`+cache+sel(onRoute)+`))`, "{{route}} {{result}}")),
			ts("Semantic Cache hit ratio", unitPercent,
				q(share(cache, "route", onRoute+`,result="hit"`, onRoute+`,result!="bypass"`), "{{route}}")).
				withDescription("Hits over every result but bypass."),
			ts("Semantic Cache stores skipped", unitOps,
				q(`sum by (route, reason) (rate(`+catalog.AISemanticCacheStoreSkippedTotal+sel(onRoute)+`)) > 0`, "{{route}} {{reason}}")).
				withDescription("memory: the deployment is over its memory watermark, or the Node over its share of the store rate; it tickets after 10 minutes (RuralzAISemanticCacheMemory)."),
			ts("Semantic Cache degraded reasons", unitShort,
				q(`max by (instance, reason) (`+catalog.NodeDegradedInfo+`{reason=~"`+
					reasonAlternation(catalog.ReasonSemanticCacheUnsupported, catalog.ReasonStateStoreEvictionPolicy)+`"}) > 0`, "{{instance}} {{reason}}")).
				withDescription("semantic_cache_unsupported: the deployment has no vector commands. state_store_eviction_policy: a deployment, this one or another, may evict what must stay."),
			ts("Guardrail decisions", unitOps,
				q(`sum by (policy, phase, action) (rate(`+catalog.AIGuardrailDecisionsTotal+rateWindow+`))`, "{{policy}} {{phase}} {{action}}")),
			ts("Calls of Policies", unitOps,
				q(`sum by (provider, model) (rate(`+catalog.AIRequestDurationSeconds+`_count`+sel(`aimodel="",`+provider)+`))`, "{{provider}} {{model}}")).
				withDescription("Embeddings of the Semantic Cache and moderations of guardrails, which have no AIModel."),
			ts("Prompt Cache share of input tokens", unitPercent,
				q(share(tokens, "provider, model", onRoute+","+called+`,type="cache_read"`, onRoute+","+called+`,type=~"input|cache_read|cache_write"`), "{{provider}} {{model}}")).
				withDescription("Input tokens that the Prompt Cache of the provider served."),
			ts("Prompt Cache markers dropped", unitShort,
				q(`sum by (provider, model) (increase(`+catalog.AICacheMarkersDroppedTotal+sel(called)+`)) > 0`, "{{provider}} {{model}}")).
				withDescription("Markers that the API of the answering provider has no place for."),
			ts("Model calls with missing or cut text", unitShort,
				q(`sum by (reason) (increase(`+catalog.AIIncompleteCapturesTotal+rateWindow+`)) > 0`, "{{reason}}")).
				withDescription("Sampled calls under captureContent. size_limit: a prompt or an answer is longer than an attribute may be, and the span has a part of it. buffer_budget: the memory for captured text was used up, as when the collector takes no spans, and the span has none."),
			ts("MCP messages by method", unitOps,
				q(`sum by (policy, method) (rate(`+catalog.AIMCPMessagesTotal+rateWindow+`))`, "{{policy}} {{method}}")).
				withDescription("_OTHER: a method that the MCP Server does not have."),
			ts("MCP messages by protocol version", unitOps,
				q(`sum by (policy, version) (rate(`+catalog.AIMCPMessagesTotal+rateWindow+`))`, "{{policy}} {{version}}")).
				withDescription("_OTHER: a message in no version, or in one that the MCP Server does not speak."),
			ts("MCP messages refused", unitOps,
				q(`sum by (policy, error) (rate(`+catalog.AIMCPRPCErrorsTotal+rateWindow+`)) > 0`, "{{policy}} {{error}}")).
				withDescription("By JSON-RPC error. -32700: no JSON. -32600: no message. -32601: an unknown method. -32602: an unknown tool or wrong params. -32020: a header field that is missing or differs from the body. -32022: a version not spoken."),
			ts("Calls of MCP tools", unitOps, q(toolCalls, "{{policy}} {{tool}}")),
			ts("Duration of the calls of MCP tools", unitSeconds,
				quantilesBy([2]string{"policy", "tool"}, catalog.AIMCPToolDurationSeconds, "", 50, 99)...).
				withDescription("From the message of a call until its result, the request to the Route of the tool included."),
			ts("Share of the calls of MCP tools that failed", unitPercent,
				q(`sum by (policy, tool) (rate(`+catalog.AIMCPToolErrorsTotal+rateWindow+`)) / `+toolCalls, "{{policy}} {{tool}}")).
				withDescription("Results with isError: the arguments did not fit, or the Route of the tool did not answer with a success."),
		},
	}
}
