// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"slices"
	"strings"
	"testing"
)

// TestStageKOutputCap covers RZ-CFG-034: an AIModel without
// limits.maxOutputTokens that a Route whose effective chain holds an
// ai.token-budget Policy reaches through an ai Upstream it names, in
// upstreams or a composition step, reported once at its limits or, without
// them, at the resource, with every such Route as a related location in
// canonical order; nothing for a model with the cap or a Route without
// the Policy.
func TestStageKOutputCap(t *testing.T) {
	const inherit = "  policies:\n    - name: budget\n"
	composition := "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata:\n  name: agg\nspec:\n  match:\n    path: {prefix: /agg}\n" + inherit +
		"  composition:\n    mode: aggregate\n    steps:\n      - name: ask\n        upstream: llm\n        path: /v1/chat/completions\n"
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"model without limits", map[string]string{"ai.yaml": aiFiles("")}, []string{
			`ai.yaml:9:1 error RZ-CFG-034 AIModel/chat spec.limits.maxOutputTokens: AIModel "chat" sets no limits.maxOutputTokens, but a Route with an ai.token-budget Policy reaches it (set limits.maxOutputTokens: a Token Budget reserves it as the output cap when a client sends none) (reached from Route "chat" in ai.yaml:54:1)`,
		}},
		{"limits without the output cap", map[string]string{"ai.yaml": aiFiles("  limits: {maxInputTokens: 100}\n")}, []string{
			`ai.yaml:20:11 error RZ-CFG-034 AIModel/chat spec.limits.maxOutputTokens: AIModel "chat" sets no limits.maxOutputTokens, but a Route with an ai.token-budget Policy reaches it (set limits.maxOutputTokens: a Token Budget reserves it as the output cap when a client sends none) (reached from Route "chat" in ai.yaml:55:1)`,
		}},
		{"model with the output cap", map[string]string{"ai.yaml": aiFiles("  limits: {maxOutputTokens: 100}\n")}, nil},
		{"several Routes and a composition step", map[string]string{
			"ai.yaml": aiFiles(""),
			"r.yaml":  docs(routeDoc("other", "llm", inherit), routeDoc("plain", "llm", ""), composition),
		}, []string{
			`ai.yaml:9:1 error RZ-CFG-034 AIModel/chat spec.limits.maxOutputTokens: AIModel "chat" sets no limits.maxOutputTokens, but a Route with an ai.token-budget Policy reaches it (set limits.maxOutputTokens: a Token Budget reserves it as the output cap when a client sends none) (reached from Route "agg" in r.yaml:22:1) (reached from Route "chat" in ai.yaml:54:1) (reached from Route "other" in r.yaml:1:1)`,
		}},
	}
	p := newPipeline(t, Options{})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.files["ruralz.yaml"] = gatewayDoc
			res := run(t, p, bundle(tc.files), Request{})
			wantTexts(t, tc.name, res.Diagnostics, tc.want...)
		})
	}
}

// TestStageKGatewayBudget covers an ai.token-budget Policy attached at the
// Gateway: every Route inherits it, so each Route that reaches the model
// is related, and one that excludes the Policy is not.
func TestStageKGatewayBudget(t *testing.T) {
	res := run(t, newPipeline(t, Options{}), bundle(map[string]string{
		"ruralz.yaml": gatewayDoc + "  policies:\n    - name: budget\n",
		"ai.yaml":     aiFiles(""),
		"r.yaml":      docs(routeDoc("free", "llm", "  excludePolicies:\n    - name: budget\n"), routeDoc("paid", "llm", "")),
	}), Request{})
	wantTexts(t, "run", res.Diagnostics,
		`ai.yaml:9:1 error RZ-CFG-034 AIModel/chat spec.limits.maxOutputTokens: AIModel "chat" sets no limits.maxOutputTokens, but a Route with an ai.token-budget Policy reaches it (set limits.maxOutputTokens: a Token Budget reserves it as the output cap when a client sends none) (reached from Route "chat" in ai.yaml:54:1) (reached from Route "paid" in r.yaml:12:1)`,
	)
}

// pricedModel returns an AIModel m of two candidates, one of AIProvider usd,
// which prices its model in USD, and one of the AIProvider second, with an
// ai Upstream llm that serves it and the two AIProviders. pricing is the
// YAML of the second provider's spec.pricing.
func pricedModel(pricing string) string {
	return docs(
		"apiVersion: ruralz/v1alpha1\nkind: AIModel\nmetadata: {name: m}\nspec:\n  strategy: fallback\n  limits: {maxOutputTokens: 100}\n  candidates:\n"+
			"    - {name: first, provider: usd, model: big}\n    - {name: second, provider: second, model: small}\n",
		"apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: llm}\nspec:\n  protocol: ai\n  ai: {models: [{name: m}]}\n",
		"apiVersion: ruralz/v1alpha1\nkind: AIProvider\nmetadata: {name: usd}\nspec:\n  dialect: ollama\n  baseUrl: https://usd.internal\n"+
			"  pricing: {currency: USD, version: v1, models: [{model: big, inputPerMillionTokens: \"1\", outputPerMillionTokens: \"2\"}]}\n",
		"apiVersion: ruralz/v1alpha1\nkind: AIProvider\nmetadata: {name: second}\nspec:\n  dialect: ollama\n  baseUrl: https://second.internal\n"+pricing,
	)
}

// TestStageKBudgetPrices covers RZ-CFG-056 at stage K: every candidate of an
// AIModel that a Route with a Token Budget in a currency reaches needs an
// input and an output price in that currency, since none is converted; a
// budget in tokens, and a Route without a budget, need none.
func TestStageKBudgetPrices(t *testing.T) {
	const (
		eur     = "  pricing: {currency: EUR, version: v1, models: [{model: small, inputPerMillionTokens: \"1\", outputPerMillionTokens: \"2\"}]}\n"
		inUSD   = "  pricing: {currency: USD, version: v1, models: [{model: small, inputPerMillionTokens: \"1\", outputPerMillionTokens: \"2\"}]}\n"
		other   = "  pricing: {currency: USD, version: v1, models: [{model: other, inputPerMillionTokens: \"1\", outputPerMillionTokens: \"2\"}]}\n"
		attach  = "  policies:\n    - name: budget\n"
		money   = "  config:\n    limits:\n      - {tokens: 1000, window: 1m}\n      - {amount: \"5\", currency: USD, window: 24h}\n"
		message = `, but a Token Budget in USD on a Route that reaches the AIModel charges its cost (no currency is converted: give AIProvider "second" an input and an output price for the model in USD) (budgeted in p.yaml:10:33) (reached from Route "chat" in r.yaml:1:1) (AIProvider "second" in ai.yaml:`
	)
	tests := []struct {
		name, pricing, budget, route string
		want                         []string
	}{
		{"every candidate priced in the budget's currency", inUSD, money, routeDoc("chat", "llm", attach), nil},
		{"a candidate priced in another currency", eur, money, routeDoc("chat", "llm", attach), []string{
			`ai.yaml:9:7 error RZ-CFG-056 AIModel/m spec.candidates[name=second]: candidate "second" is priced in EUR` + message + "32:12)",
		}},
		{"an AIProvider without prices", "", money, routeDoc("chat", "llm", attach), []string{
			`ai.yaml:9:7 error RZ-CFG-056 AIModel/m spec.candidates[name=second]: candidate "second" has no price for model "small"` + message + "30:3)",
		}},
		{"a price table without the model", other, money, routeDoc("chat", "llm", attach), []string{
			`ai.yaml:9:7 error RZ-CFG-056 AIModel/m spec.candidates[name=second]: candidate "second" has no price for model "small"` + message + "32:12)",
		}},
		{"a budget in tokens", eur, "  config:\n    limits: [{tokens: 1000, window: 1m}]\n", routeDoc("chat", "llm", attach), nil},
		{"a Route without the budget", eur, money, routeDoc("chat", "llm", ""), nil},
		{"through a composition step", eur, money, "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: chat}\nspec:\n  match:\n    path: {prefix: /agg}\n" + attach +
			"  composition:\n    mode: aggregate\n    steps: [{name: ask, upstream: llm, method: POST, path: /v1/chat/completions}]\n", []string{
			`ai.yaml:9:7 error RZ-CFG-056 AIModel/m spec.candidates[name=second]: candidate "second" is priced in EUR` + message + "32:12)",
		}},
	}
	p := newPipeline(t, Options{})
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, p, bundle(map[string]string{
				"ruralz.yaml": gatewayDoc,
				"ai.yaml":     pricedModel(tc.pricing),
				"p.yaml":      policyDoc("budget", "ai.token-budget", tc.budget),
				"r.yaml":      tc.route,
			}), Request{})
			wantTexts(t, tc.name, res.Diagnostics, tc.want...)
		})
	}
}

// TestStageKBudgetPricesByConsumer covers an ai.token-budget Policy with
// consumerQuota: it budgets in the currency of every Consumer's quota of
// that name with unit currency, so each such currency needs the prices, at
// its first Consumer; a quota of another name or unit needs none.
func TestStageKBudgetPricesByConsumer(t *testing.T) {
	consumer := func(name, digit, quotas string) string {
		return "apiVersion: ruralz/v1alpha1\nkind: Consumer\nmetadata: {name: " + name + "}\nspec:\n  credentials:\n    apiKeys: [{name: k, hash: \"sha256:" +
			strings.Repeat(digit, 64) + "\"}]\n  quotas:\n" + quotas
	}
	const spend = "    - {name: spend, unit: currency, amount: \"5\", window: 24h, currency: "
	res := run(t, newPipeline(t, Options{}), bundle(map[string]string{
		"ruralz.yaml": gatewayDoc,
		"ai.yaml":     pricedModel("  pricing: {currency: USD, version: v1, models: [{model: small, inputPerMillionTokens: \"1\", outputPerMillionTokens: \"2\"}]}\n"),
		"p.yaml":      policyDoc("budget", "ai.token-budget", "  config: {consumerQuota: spend}\n"),
		"r.yaml":      routeDoc("chat", "llm", "  policies:\n    - name: budget\n"),
		"c.yaml": docs(
			consumer("a", "1", spend+"USD}\n    - {name: other, unit: currency, amount: \"5\", window: 24h, currency: GBP}\n"),
			consumer("b", "2", spend+"EUR}\n"),
			consumer("c", "3", spend+"EUR}\n    - {name: spent, unit: tokens, limit: 5, window: 24h}\n"),
		),
	}), Request{})
	tail := func(provider, at string) string {
		return `, but a Token Budget in EUR on a Route that reaches the AIModel charges its cost (no currency is converted: give AIProvider "` + provider +
			`" an input and an output price for the model in EUR) (budgeted in c.yaml:18:73) (reached from Route "chat" in r.yaml:1:1) (AIProvider "` + provider + `" in ai.yaml:` + at + `)`
	}
	wantTexts(t, "run", res.Diagnostics,
		`ai.yaml:8:7 error RZ-CFG-056 AIModel/m spec.candidates[name=first]: candidate "first" is priced in USD`+tail("usd", "24:12"),
		`ai.yaml:9:7 error RZ-CFG-056 AIModel/m spec.candidates[name=second]: candidate "second" is priced in USD`+tail("second", "32:12"),
	)
}

// TestStageKBudgetPricesOnce covers how often stage K reports a price: each
// candidate and currency once, however many Routes and budgets need it, for
// the first Route in canonical order, a Gateway Policy on the Routes that
// do not exclude it included; and nothing for a candidate whose AIProvider
// does not resolve, which stage H reports.
func TestStageKBudgetPricesOnce(t *testing.T) {
	money := func(currencies ...string) string {
		b := "  config:\n    limits:\n"
		for _, c := range currencies {
			b += "      - {amount: \"5\", window: 24h, currency: " + c + "}\n"
		}
		return b
	}
	const attach = "  policies:\n    - name: euros\n"
	res := run(t, newPipeline(t, Options{}), bundle(map[string]string{
		"ruralz.yaml": gatewayDoc + "  policies:\n    - name: both\n",
		"ai.yaml":     strings.Replace(pricedModel(""), "provider: second", "provider: missing", 1),
		"p.yaml":      docs(policyDoc("both", "ai.token-budget", money("USD", "EUR")), policyDoc("euros", "ai.token-budget", money("EUR", "GBP"))),
		"r.yaml": docs(
			routeDoc("a", "llm", "  excludePolicies:\n    - name: both\n"),
			routeDoc("b", "llm", ""),
			routeDoc("c", "llm", attach),
			routeDoc("d", "llm", attach),
		),
	}), Request{})
	tail := func(currency, budget, route string) string {
		return `, but a Token Budget in ` + currency + ` on a Route that reaches the AIModel charges its cost (no currency is converted: give AIProvider "usd" an input and an output price for the model in ` + currency +
			`) (budgeted in p.yaml:` + budget + `) (reached from Route ` + route + `) (AIProvider "usd" in ai.yaml:24:12)`
	}
	wantTexts(t, "run", res.Diagnostics,
		`ai.yaml:8:7 error RZ-CFG-056 AIModel/m spec.candidates[name=first]: candidate "first" is priced in USD`+tail("EUR", "10:46", `"b" in r.yaml:12:1`),
		`ai.yaml:8:7 error RZ-CFG-056 AIModel/m spec.candidates[name=first]: candidate "first" is priced in USD`+tail("GBP", "21:46", `"c" in r.yaml:22:1`),
		`ai.yaml:9:32 error RZ-CFG-009 AIModel/m spec.candidates[name=second].provider: AIProvider "missing" not found`,
	)
}

// TestStageKUnreadStreams covers RZ-CFG-065: a warning at each moderation detector
// of an ai.guardrail Policy that misses the streams of a Route, with the first such
// Route in canonical order, and a Bundle that is valid all the same. It is about the
// Routes whose effective chain runs the Policy, and none of these on which the Node
// holds a stream: for a guardrail with streaming: buffer, or for another Policy
// of the Route that reads the body of the response whole.
func TestStageKUnreadStreams(t *testing.T) {
	const (
		moderation = "{provider: provider, model: omni}"
		body       = "  config: {remove: [{target: body, name: secret}]}\n"
		header     = "  config: {remove: [{target: header, name: x-secret}]}\n"
	)
	config := func(more string, detectors ...string) string {
		return "  config:\n    detectors:\n      - " + strings.Join(detectors, "\n      - ") + "\n" + more
	}
	harm := "{name: harm, moderation: " + moderation + "}"
	attach := func(names ...string) string {
		return "  policies:\n    - name: " + strings.Join(names, "\n    - name: ") + "\n"
	}
	chat := func(name string, policies ...string) string { return routeDoc(name, "llm", attach(policies...)) }
	warning := func(at, policy, detector, route string) string {
		return "p.yaml:" + at + " warning RZ-CFG-065 Policy/" + policy + " spec.config.detectors[name=" + detector + `]: moderation detector "` + detector +
			`" reads no streamed answer, since streaming: incremental gives it to the client as it arrives (set streaming: buffer, so that the Node holds a stream until every detector has read it) (run by Route ` +
			route + ")"
	}
	guard := policyDoc("guard", "ai.guardrail", config("", harm))
	plain := []string{warning("9:9", "guard", "harm", `"chat" in r.yaml:1:1`)}
	for _, tc := range []struct {
		name string
		// gateway and upstream are what the Gateway and the ai Upstream have beside
		// the rest of their spec.
		gateway, upstream string
		policies, routes  []string
		want              []string
	}{
		{name: "without streaming", policies: []string{guard}, routes: []string{chat("chat", "guard")}, want: plain},
		{
			name: "streaming incremental", policies: []string{policyDoc("guard", "ai.guardrail", config("    streaming: incremental\n", harm))},
			routes: []string{chat("chat", "guard")}, want: plain,
		},
		{
			name: "streaming buffer", policies: []string{policyDoc("guard", "ai.guardrail", config("    streaming: buffer\n", harm))},
			routes: []string{chat("chat", "guard")},
		},
		{
			name:     "each moderation detector and no other",
			policies: []string{policyDoc("guard", "ai.guardrail", config("", harm, "{name: words, denyList: [nightjar]}", "{name: hate, moderation: "+moderation+"}", "{name: card, pattern: '[0-9]{16}'}"))},
			routes:   []string{chat("chat", "guard")},
			want:     []string{plain[0], warning("11:9", "guard", "hate", `"chat" in r.yaml:1:1`)},
		},
		{
			name: "no moderation detector", policies: []string{policyDoc("guard", "ai.guardrail", config("", "{name: words, denyList: [nightjar]}"))},
			routes: []string{chat("chat", "guard")},
		},
		{name: "a Policy that no Route runs", policies: []string{guard}, routes: []string{routeDoc("chat", "llm", "")}},
		{
			name: "a Policy of the Gateway", gateway: attach("guard"), policies: []string{guard},
			routes: []string{routeDoc("a-web", "web", ""), routeDoc("b-free", "llm", "  excludePolicies:\n    - name: guard\n"), routeDoc("d-chat", "llm", ""), routeDoc("c-chat", "llm", "")},
			want:   []string{warning("9:9", "guard", "harm", `"c-chat" in r.yaml:32:1`)},
		},
		{name: "a Policy of the Gateway that no Route has", gateway: attach("guard"), policies: []string{guard}, routes: []string{routeDoc("web", "web", "")}},
		{
			name: "beside a guardrail that holds the stream", policies: []string{guard, policyDoc("whole", "ai.guardrail", config("    streaming: buffer\n", "{name: words, denyList: [nightjar]}"))},
			routes: []string{chat("chat", "guard", "whole")},
		},
		{
			name: "held on one Route alone", policies: []string{guard, policyDoc("whole", "ai.guardrail", config("    streaming: buffer\n", harm))},
			routes: []string{chat("a-held", "whole", "guard"), chat("chat", "guard")},
			want:   []string{warning("9:9", "guard", "harm", `"chat" in r.yaml:13:1`)},
		},
		{
			name: "two Policies on two Routes", policies: []string{guard, policyDoc("other", "ai.guardrail", config("", harm))},
			routes: []string{chat("chat", "guard"), chat("both", "other", "guard")},
			want:   []string{warning("9:9", "guard", "harm", `"both" in r.yaml:12:1`), warning("19:9", "other", "harm", `"both" in r.yaml:12:1`)},
		},
		{name: "beside a transform of the body", policies: []string{guard, policyDoc("rewrite", "transform.response", body)}, routes: []string{chat("chat", "guard", "rewrite")}},
		{
			name:     "beside a transform with a condition on the body",
			policies: []string{guard, policyDoc("rewrite", "transform.response", "  when: 'has(response.body.id)'\n"+header)},
			routes:   []string{chat("chat", "guard", "rewrite")},
		},
		{
			name: "beside a transform of a header field", policies: []string{guard, policyDoc("rewrite", "transform.response", header)},
			routes: []string{chat("chat", "guard", "rewrite")}, want: plain,
		},
		{
			name:     "beside a Policy that signs",
			policies: []string{guard, policyDoc("sign", "auth.jwt-sign", "  config: {paths: [token], algorithm: ES256, signingKey: {secretRef: {provider: env, name: RURALZ_SECRET_SIGN}}}\n")},
			routes:   []string{chat("chat", "guard", "sign")},
		},
		{
			name: "a Policy of the Upstream that reads the body", upstream: attach("rewrite"), policies: []string{guard, policyDoc("rewrite", "transform.response", body)},
			routes: []string{chat("chat", "guard")}, want: plain,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, newPipeline(t, Options{}), bundle(map[string]string{
				"ruralz.yaml": gatewayDoc + tc.gateway,
				"ai.yaml": docs(
					"apiVersion: ruralz/v1alpha1\nkind: AIProvider\nmetadata: {name: provider}\nspec: {dialect: openai, credentials: {apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_AI}}}}\n",
					"apiVersion: ruralz/v1alpha1\nkind: AIModel\nmetadata: {name: chat}\nspec: {strategy: fallback, candidates: [{name: primary, provider: provider, model: gpt}]}\n",
					upstreamDoc("web"),
					"apiVersion: ruralz/v1alpha1\nkind: Upstream\nmetadata: {name: llm}\nspec:\n  protocol: ai\n  ai: {models: [{name: chat}]}\n"+tc.upstream,
				),
				"p.yaml": docs(tc.policies...),
				"r.yaml": docs(tc.routes...),
			}), Request{})
			wantTexts(t, "run", res.Diagnostics, tc.want...)
			if res.HasErrors() || res.Validated == nil {
				t.Errorf("the Bundle has no Revision, want a warning alone")
			}
		})
	}
}

// TestStageKUnreadStreamsOfRefusedRoutes: a Route that is refused has no RZ-CFG-065
// beside the finding that says why: a composition, whose Policies read no answer of a
// model, and a Route or a Gateway with a Policy that the Bundle lacks or that failed an
// earlier stage, since that one may have the Node hold the streams.
func TestStageKUnreadStreamsOfRefusedRoutes(t *testing.T) {
	const (
		guard = "  config: {detectors: [{name: harm, moderation: {provider: provider, model: omni}}]}\n"
		both  = "  policies:\n    - name: guard\n    - name: whole\n"
	)
	for _, tc := range []struct {
		name, gateway, policies, route string
		want                           []string
	}{
		{
			name: "a composition", policies: policyDoc("guard", "ai.guardrail", guard),
			route: "apiVersion: ruralz/v1alpha1\nkind: Route\nmetadata: {name: talk}\nspec:\n  match:\n    path: {prefix: /talk}\n  policies: [{name: guard}]\n" +
				"  composition:\n    mode: aggregate\n    steps: [{name: ask, upstream: llm, method: POST, path: /v1/chat/completions}]\n",
			want: []string{"RZ-CFG-005"},
		},
		{name: "a Policy that is missing", policies: policyDoc("guard", "ai.guardrail", guard), route: routeDoc("talk", "llm", both), want: []string{"RZ-CFG-009"}},
		{
			name: "a Policy that failed", policies: docs(policyDoc("guard", "ai.guardrail", guard), policyDoc("whole", "ai.guardrail", "  bogus: 1\n"+guard)),
			route: routeDoc("talk", "llm", both), want: []string{"RZ-CFG-006"},
		},
		{
			name: "a Policy of the Gateway that is missing", gateway: both, policies: policyDoc("guard", "ai.guardrail", guard),
			route: routeDoc("talk", "llm", ""), want: []string{"RZ-CFG-009"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, newPipeline(t, Options{}), bundle(map[string]string{
				"ruralz.yaml": gatewayDoc + tc.gateway,
				"ai.yaml":     aiFiles("  limits: {maxOutputTokens: 100}\n"),
				"p.yaml":      tc.policies,
				"r.yaml":      tc.route,
			}), Request{})
			if got := codes(res.Diagnostics); !slices.Equal(got, tc.want) {
				t.Errorf("the run reports\n%s\nwant %q alone", strings.Join(texts(res.Diagnostics), "\n"), tc.want)
			}
		})
	}
}
