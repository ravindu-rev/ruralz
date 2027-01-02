// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor/descriptortest"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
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
	composition := "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata:\n  name: agg\nspec:\n  match:\n    path: {prefix: /agg}\n" + inherit +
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
		"apiVersion: ruralz/v1beta1\nkind: AIModel\nmetadata: {name: m}\nspec:\n  strategy: fallback\n  limits: {maxOutputTokens: 100}\n  candidates:\n"+
			"    - {name: first, provider: usd, model: big}\n    - {name: second, provider: second, model: small}\n",
		"apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: llm}\nspec:\n  protocol: ai\n  ai: {models: [{name: m}]}\n",
		"apiVersion: ruralz/v1beta1\nkind: AIProvider\nmetadata: {name: usd}\nspec:\n  dialect: ollama\n  baseUrl: https://usd.internal\n"+
			"  pricing: {currency: USD, version: v1, models: [{model: big, inputPerMillionTokens: \"1\", outputPerMillionTokens: \"2\"}]}\n",
		"apiVersion: ruralz/v1beta1\nkind: AIProvider\nmetadata: {name: second}\nspec:\n  dialect: ollama\n  baseUrl: https://second.internal\n"+pricing,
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
		{"through a composition step", eur, money, "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: chat}\nspec:\n  match:\n    path: {prefix: /agg}\n" + attach +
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
		return "apiVersion: ruralz/v1beta1\nkind: Consumer\nmetadata: {name: " + name + "}\nspec:\n  credentials:\n    apiKeys: [{name: k, hash: \"sha256:" +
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
					"apiVersion: ruralz/v1beta1\nkind: AIProvider\nmetadata: {name: provider}\nspec: {dialect: openai, credentials: {apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_AI}}}}\n",
					"apiVersion: ruralz/v1beta1\nkind: AIModel\nmetadata: {name: chat}\nspec: {strategy: fallback, candidates: [{name: primary, provider: provider, model: gpt}]}\n",
					upstreamDoc("web"),
					"apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: llm}\nspec:\n  protocol: ai\n  ai: {models: [{name: chat}]}\n"+tc.upstream,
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
			route: "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: talk}\nspec:\n  match:\n    path: {prefix: /talk}\n  policies: [{name: guard}]\n" +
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

// callDescriptors is the hook of a binary for the descriptors that an Upstream pins.
func callDescriptors(ctx context.Context, data []byte) (any, []hub.PinnedFinding, error) {
	set, err := descriptor.Parse(ctx, data, descriptor.DefaultLimits())
	if err != nil {
		return nil, []hub.PinnedFinding{{Code: descriptor.CodeUnusable, Message: "no descriptors"}}, nil //nolint:nilerr // the finding stands for the error.
	}
	return transcode.Share(set), nil, nil
}

// TestStageKMissedCalls covers RZ-CFG-066: a warning at the mirrors of a Route that get
// only the calls in Connect's unary form, since the descriptors of an Upstream are
// missing or do not have what match.grpc names. It names each such Upstream, and the
// Bundle is valid all the same. A Route whose methods the Node knows has none, whatever
// their type, and neither has one without a mirror that gets calls.
func TestStageKMissedCalls(t *testing.T) {
	set := func(name, services string) string {
		return string(descriptortest.Compile(t, descriptortest.Source{Name: name + ".proto", Text: `syntax = "proto3"; package shop; message M {} ` + services}))
	}
	cart := set("cart", `service Cart { rpc Get(M) returns (M); rpc Watch(M) returns (stream M); } service Empty {}`)
	feed := set("feed", `service Feed { rpc Watch(M) returns (stream M); }`)
	const mirrors = "  mirrors: [{upstream: shadow}]\n"
	plain := func(name string) string {
		return "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: " + name + "}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"" + name + ".internal:9090\"}]\n"
	}
	pinned := func(name, file, content string) string { return grpcUpstream(name, filePin(file, content)) }
	route := func(match, more string, ups ...string) string {
		return "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: cart}\nspec:\n  match: {" + match + "}\n  upstreams: [{name: " + strings.Join(ups, "}, {name: ") + "}]\n" + more
	}
	// The mirrors of the Route are on line 7 of r.yaml, and an Upstream pins on line 7
	// of its document.
	warning := func(has, what, related string) string {
		return "r.yaml:7:12 warning RZ-CFG-066 Route/cart spec.mirrors: mirrors get only the calls in Connect's unary form, since the Node cannot tell which others are unary: " +
			has + " no grpc.descriptors of " + what + " (pin a FileDescriptorSet that declares it as spec.grpc.descriptors of each Upstream in upstreams) " + related
	}
	const (
		service = `service "shop.Cart"`
		calls   = "grpc: {service: shop.Cart}"
	)
	var many, manyNames, manyRelated []string
	for i := range 12 {
		name := fmt.Sprintf("u%02d", i)
		many, manyNames = append(many, plain(name)), append(manyNames, name)
		if i < 10 {
			manyRelated = append(manyRelated, fmt.Sprintf("(declared in u.yaml:%d:1)", max(7*i, 1)))
		}
	}
	for _, tc := range []struct {
		name      string
		upstreams []string
		route     string
		want      []string
	}{
		{
			name: "without descriptors", upstreams: []string{plain("cart")}, route: route(calls, mirrors, "cart"),
			want: []string{warning(`Upstream "cart" has`, service, "(declared in u.yaml:1:1)")},
		},
		{
			name: "a method without descriptors", upstreams: []string{plain("cart")}, route: route("grpc: {service: shop.Cart, method: Get}", mirrors, "cart"),
			want: []string{warning(`Upstream "cart" has`, `method "Get" of `+service, "(declared in u.yaml:1:1)")},
		},
		{name: "descriptors of the service", upstreams: []string{pinned("cart", "cart.pb", cart)}, route: route(calls, mirrors, "cart")},
		{name: "descriptors of the method", upstreams: []string{pinned("cart", "cart.pb", cart)}, route: route("grpc: {service: shop.Cart, method: Get}", mirrors, "cart")},
		{name: "descriptors that make every call a stream", upstreams: []string{pinned("cart", "feed.pb", feed)}, route: route("grpc: {service: shop.Feed}", mirrors, "cart")},
		{
			name: "descriptors of another service", upstreams: []string{pinned("cart", "feed.pb", feed)}, route: route(calls, mirrors, "cart"),
			want: []string{warning(`Upstream "cart" has`, service, "(descriptors pinned in u.yaml:7:23)")},
		},
		{
			name: "descriptors without the method", upstreams: []string{pinned("cart", "cart.pb", cart)}, route: route("grpc: {service: shop.Cart, method: Put}", mirrors, "cart"),
			want: []string{warning(`Upstream "cart" has`, `method "Put" of `+service, "(descriptors pinned in u.yaml:7:23)")},
		},
		{
			name: "a service without methods", upstreams: []string{pinned("cart", "cart.pb", cart)}, route: route("grpc: {service: shop.Empty}", mirrors, "cart"),
			want: []string{warning(`Upstream "cart" has`, `service "shop.Empty"`, "(descriptors pinned in u.yaml:7:23)")},
		},
		{
			name: "one Upstream of two", upstreams: []string{pinned("cart", "cart.pb", cart), plain("next")}, route: route(calls, mirrors, "cart", "next"),
			want: []string{warning(`Upstream "next" has`, service, "(declared in u.yaml:8:1)")},
		},
		{
			name: "both Upstreams of two", upstreams: []string{pinned("cart", "feed.pb", feed), plain("next")}, route: route(calls, mirrors, "next", "cart"),
			want: []string{warning(`Upstreams "cart", "next" have`, service, "(descriptors pinned in u.yaml:7:23) (declared in u.yaml:8:1)")},
		},
		{
			name: "many Upstreams", upstreams: many, route: route(calls, mirrors, manyNames...),
			want: []string{warning(`Upstreams "u00", "u01", "u02", "u03", "u04", "u05", "u06", "u07", "u08", "u09" and 2 more have`, service, strings.Join(manyRelated, " "))},
		},
		{name: "without mirrors", upstreams: []string{plain("cart")}, route: route(calls, "", "cart")},
		{name: "a mirror that gets no request", upstreams: []string{plain("cart")}, route: route(calls, "  mirrors: [{upstream: shadow, percent: 0}]\n", "cart")},
		{
			name: "one mirror of two that gets requests", upstreams: []string{plain("cart")},
			route: route(calls, "  mirrors: [{upstream: shadow, percent: 0}, {upstream: shadow-b, percent: 1}]\n", "cart"),
			want:  []string{warning(`Upstream "cart" has`, service, "(declared in u.yaml:1:1)")},
		},
		{name: "requests without calls", upstreams: []string{upstreamDoc("web"), upstreamDoc("copy")}, route: route("path: {prefix: /}", "  mirrors: [{upstream: copy}]\n", "web")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, newPipeline(t, Options{Pinned: hub.PinnedHooks{hub.PinnedDescriptors: callDescriptors}}), bundle(map[string]string{
				"ruralz.yaml": gatewayDoc, "u.yaml": docs(tc.upstreams...), "s.yaml": docs(plain("shadow"), plain("shadow-b")), "r.yaml": tc.route,
				"cart.pb": cart, "feed.pb": feed,
			}), Request{})
			wantTexts(t, "run", res.Diagnostics, tc.want...)
			if res.HasErrors() || res.Validated == nil {
				t.Errorf("the Bundle has no Revision, want a warning alone")
			}
		})
	}
}

// TestStageKMissedCallsOfRefusedRoutes: where a finding says already what is wrong with
// the Upstreams of a Route, there is no RZ-CFG-066 beside it: one is missing, speaks
// another protocol, makes requests of the calls or pins descriptors that nobody can read.
func TestStageKMissedCallsOfRefusedRoutes(t *testing.T) {
	const upstream = "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: %s}\nspec:\n  protocol: %s\n  endpoints: [{address: \"a.internal:9090\"}]\n"
	for _, tc := range []struct {
		name, upstreams, entries, mirror string
		want                             []string
	}{
		{"an Upstream that is missing", fmt.Sprintf(upstream, "cart", "grpc"), "[{name: cart}, {name: none}]", "grpc", []string{"RZ-CFG-009"}},
		{"an Upstream of another protocol", docs(fmt.Sprintf(upstream, "cart", "grpc"), fmt.Sprintf(upstream, "web", "http")), "[{name: cart}, {name: web}]", "grpc", []string{"RZ-CFG-005"}},
		{"calls that become requests", fmt.Sprintf(upstream, "cart", "http"), "[{name: cart}]", "http", []string{"RZ-CFG-061"}},
		{"descriptors that nobody can read", grpcUpstream("cart", filePin("cart.pb", "none")), "[{name: cart}]", "grpc", []string{"RZ-CFG-061"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, newPipeline(t, Options{Pinned: hub.PinnedHooks{hub.PinnedDescriptors: callDescriptors}}), bundle(map[string]string{
				"ruralz.yaml": gatewayDoc, "u.yaml": docs(tc.upstreams, fmt.Sprintf(upstream, "shadow", tc.mirror)), "cart.pb": "none",
				"r.yaml": "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: cart}\nspec:\n  match: {grpc: {service: shop.Cart}}\n  upstreams: " + tc.entries + "\n  mirrors: [{upstream: shadow}]\n",
			}), Request{})
			if got := codes(res.Diagnostics); !slices.Equal(got, tc.want) {
				t.Errorf("the run reports\n%s\nwant %q alone", strings.Join(texts(res.Diagnostics), "\n"), tc.want)
			}
		})
	}
}

// TestOnlineMissedCalls: descriptors in an image say nothing offline. Once the online
// stage has them it warns with RZ-CFG-066 of an Upstream whose image lacks the service of
// the Route, and does not repeat what the first run said of another Upstream.
func TestOnlineMissedCalls(t *testing.T) {
	compiled := func(service string) string {
		return string(descriptortest.Compile(t, descriptortest.Source{Name: "a.proto", Text: `syntax = "proto3"; package shop; message M {} service ` + service + ` { rpc Get(M) returns (M); }`}))
	}
	images := map[string]string{imageOf("cart"): compiled("Cart"), imageOf("feed"): compiled("Feed")}
	const plain = "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: %s}\nspec:\n  protocol: grpc\n  endpoints: [{address: \"a.internal:9090\"}]\n"
	for _, tc := range []struct {
		name, first, second string
		// offline and online are the Upstreams that each run is told of.
		offline, online []string
	}{
		{name: "images with the service", first: "cart", second: "cart"},
		{name: "an image without the service", first: "cart", second: "feed", online: []string{"b"}},
		{name: "two images without the service", first: "feed", second: "feed", online: []string{"a", "b"}},
		{name: "beside an Upstream without descriptors", second: "feed", offline: []string{"a"}, online: []string{"b"}},
		{name: "beside an image with the service", first: "cart", offline: []string{"b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := func(name, image string) string {
				if image == "" {
					return fmt.Sprintf(plain, name)
				}
				return grpcUpstream(name, imagePin(imageOf(image)))
			}
			files := bundle(map[string]string{
				"ruralz.yaml": gatewayDoc, "u.yaml": docs(upstream("a", tc.first), upstream("b", tc.second), fmt.Sprintf(plain, "shadow")),
				"r.yaml": "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: cart}\nspec:\n  match: {grpc: {service: shop.Cart}}\n  upstreams: [{name: a}, {name: b}]\n  mirrors: [{upstream: shadow}]\n",
			})
			p := newPipeline(t, Options{Pinned: hub.PinnedHooks{hub.PinnedDescriptors: callDescriptors}, PinnedImages: &fakeImages{data: images}})
			for _, r := range []struct {
				online bool
				want   [][]string
			}{{false, [][]string{tc.offline}}, {true, [][]string{tc.offline, tc.online}}} {
				res := run(t, p, files, Request{Online: r.online})
				var want []string
				for _, names := range r.want {
					if len(names) > 0 {
						want = append(want, `"`+strings.Join(names, `", "`)+`" ha`)
					}
				}
				slices.Sort(want)
				got := texts(res.Diagnostics)
				ok := len(got) == len(want) && !res.HasErrors() && !res.Unanswered && res.Validated != nil
				for i := range min(len(got), len(want)) {
					ok = ok && strings.Contains(got[i], " warning RZ-CFG-066 Route/cart spec.mirrors: ") && strings.Contains(got[i], want[i])
				}
				if !ok {
					t.Errorf("online %v: the run reports\n%s\nwant a warning of each of %q", r.online, strings.Join(got, "\n"), want)
				}
			}
		})
	}
}

// TestStageKUnansweredPhases covers the warning RZ-CFG-064: a Policy that runs in
// onResponse or onChunk beside other Phases does nothing there on a Route with
// match.topic, since nobody gets the answer to a message. Each PolicyRef is one
// warning, that of the Gateway with the first Route that inherits it, and the Bundle is
// valid. A Policy without another Phase, or that no message can run, is an error
// of stage I and has no warning beside it.
func TestStageKUnansweredPhases(t *testing.T) {
	const (
		both     = "  config:\n    request: {set: [{name: x-from, value: ruralz}]}\n    response: {set: [{name: x-from, value: ruralz}]}\n"
		request  = "  config:\n    request: {set: [{name: x-from, value: ruralz}]}\n"
		response = "  config:\n    response: {set: [{name: x-from, value: ruralz}]}\n"
		signIn   = "  config: {issuers: [{issuer: \"https://id.shop\", jwksUrl: \"https://id.shop/jwks\", audiences: [shop]}]}\n"
	)
	plugin := func(name, phases string) string {
		return "apiVersion: ruralz/v1beta1\nkind: Plugin\nmetadata: {name: " + name + "}\nspec: {image: \"oci://registry.shop/" + name + ":1@sha256:" + strings.Repeat("0", 64) + "\", abi: ruralz.plugin.v1, phases: [" + phases + "]}\n"
	}
	attached := func(policies ...string) string {
		return "  policies: [{name: " + strings.Join(policies, "}, {name: ") + "}]\n"
	}
	// The Policies of a Route start on line 8 of its document, one after the other.
	message := func(name, source, more string) string {
		return "apiVersion: ruralz/v1beta1\nkind: Route\nmetadata: {name: " + name + "}\nspec:\n  match: {topic: " + name + "}\n  " + source + "\n  upstreams: [{name: web}]\n" + more
	}
	const events, devices = "eventSources: [orders]", "listeners: [devices]"
	warning := func(at, resource, policy, phases, rest string) string {
		return at + " warning RZ-CFG-064 " + resource + " spec.policies[name=" + policy + `]: Policy "` + policy + `" (` + phases +
			" on a Route with match.topic, since nobody gets the answer to a message" + rest
	}
	const exclude = " (name it in spec.excludePolicies of such a Route that needs nothing else of it)"
	for _, tc := range []struct {
		name, gateway string
		routes        []string
		want          []string
		errors        bool
	}{
		{
			name: "its own Policies", routes: []string{message("a", events, attached("both", "request", "after")), message("b", devices, attached("log", "both"))},
			want: []string{
				warning("r.yaml:8:14", "Route/a", "both", "headers) does nothing in onResponse", ""),
				warning("r.yaml:8:45", "Route/a", "after", "plugin) does nothing in onResponse and onChunk", ""),
				warning("r.yaml:17:14", "Route/b", "log", "plugin) does nothing in onChunk", ""),
				warning("r.yaml:17:27", "Route/b", "both", "headers) does nothing in onResponse", ""),
			},
		},
		{
			name: "a Policy of the Gateway once, at the first Route that has it", gateway: attached("request", "both"),
			routes: []string{message("a", events, "  excludePolicies: [{name: both}]\n"), message("c", events, ""), message("b", devices, ""), routeDoc("http", "web", "")},
			want:   []string{warning("ruralz.yaml:14:31", "Gateway/edge", "both", "headers) does nothing in onResponse", exclude+` (run by Route "b" in r.yaml:17:1)`)},
		},
		{
			name: "one that a Route replaces by its own", gateway: attached("both"),
			routes: []string{message("a", events, attached("both"))},
			want:   []string{warning("r.yaml:8:14", "Route/a", "both", "headers) does nothing in onResponse", "")},
		},
		{name: "on requests over HTTP alone", gateway: attached("both"), routes: []string{routeDoc("http", "web", attached("after")), message("a", events, "  excludePolicies: [{name: both}]\n")}},
		{
			name: "an error alone", gateway: attached("browsers"), errors: true,
			routes: []string{message("a", events, attached("response", "token"))},
			want: []string{
				`r.yaml:5:3 error RZ-CFG-064 Route/a spec.excludePolicies[name=browsers]: Gateway Policy "browsers" (cors) answers browsers, and no message comes from one (name "browsers" in spec.excludePolicies) (attached at ruralz.yaml:14:14)`,
				`r.yaml:8:14 error RZ-CFG-064 Route/a spec.policies[name=response]: Policy "response" (headers) runs for responses alone, and nobody gets the answer to a message`,
				`r.yaml:8:32 error RZ-CFG-064 Route/a spec.policies[name=token]: Policy "token" (plugin) needs the credential of a client, which no message of an event source has`,
			},
		},
		{
			name: "one Route refuses what another has without the Phase", gateway: attached("token"), errors: true,
			routes: []string{message("a", events, ""), message("b", events, attached("both"))},
			want: []string{
				`r.yaml:5:3 error RZ-CFG-064 Route/a spec.excludePolicies[name=token]: Gateway Policy "token" (plugin) needs the credential of a client, which no message of an event source has (name "token" in spec.excludePolicies) (attached at ruralz.yaml:14:14)`,
				`r.yaml:13:3 error RZ-CFG-064 Route/b spec.excludePolicies[name=token]: Gateway Policy "token" (plugin) needs the credential of a client, which no message of an event source has (name "token" in spec.excludePolicies) (attached at ruralz.yaml:14:14)`,
				warning("r.yaml:16:14", "Route/b", "both", "headers) does nothing in onResponse", ""),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := run(t, newPipeline(t, Options{}), bundle(map[string]string{
				"ruralz.yaml": "apiVersion: ruralz/v1beta1\nkind: Gateway\nmetadata:\n  name: edge\nspec:\n  listeners:\n    - {name: http, protocol: http, port: 8080}\n" +
					"    - {name: devices, protocol: mqtt, port: 1883, mqtt: {authentication: jwt}}\n  eventSources:\n" +
					"    - name: orders\n      upstream: broker\n      topics: [a, b, c]\n      group: shop\n" + tc.gateway,
				"u.yaml": docs(upstreamDoc("web"), "apiVersion: ruralz/v1beta1\nkind: Upstream\nmetadata: {name: broker}\nspec: {protocol: kafka, endpoints: [{address: \"kafka:9092\"}]}\n"),
				"p.yaml": docs(
					policyDoc("both", "headers", both), policyDoc("request", "headers", request), policyDoc("response", "headers", response),
					policyDoc("browsers", "cors", "  config: {allowOrigins: [\"https://shop\"]}\n"), policyDoc("jwt", "auth.jwt", signIn),
					policyDoc("after", "plugin", "  plugin: after\n  filterClass: custom\n  config: {}\n"), policyDoc("log", "plugin", "  plugin: log\n  filterClass: custom\n  config: {}\n"),
					policyDoc("token", "plugin", "  plugin: after\n  filterClass: auth\n  slot: auth\n  config: {}\n"),
					plugin("after", "onRequestHeaders, onResponse, onChunk"), plugin("log", "onChunk, onLog"),
				),
				"r.yaml": docs(tc.routes...),
			}), Request{})
			wantTexts(t, "run", res.Diagnostics, tc.want...)
			if res.HasErrors() != tc.errors || (res.Validated == nil) != tc.errors {
				t.Errorf("errors %v with a Revision %v, want errors %v", res.HasErrors(), res.Validated != nil, tc.errors)
			}
		})
	}
}
