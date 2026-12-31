// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// aiProviderDoc returns the AIProvider name of dialect, whose key is the
// secret RURALZ_SECRET_ and its name, with the spec lines pricing.
func aiProviderDoc(name, dialect, pricing string) string {
	return doc("AIProvider", name, "  dialect: "+dialect+"\n  baseUrl: https://"+name+".example.com\n"+
		"  credentials:\n    apiKey: {secretRef: {provider: env, name: RURALZ_SECRET_"+strings.ToUpper(name)+"}}\n"+pricing)
}

// tierDoc returns the Consumer name with an API key of its own, whose hash
// repeats digit, and the spec lines extra.
func tierDoc(name, digit, extra string) string {
	return doc("Consumer", name, "  credentials:\n    apiKeys:\n      - name: k1\n        hash: \"sha256:"+strings.Repeat(digit, 64)+"\"\n"+extra)
}

// aiUpstreamDoc returns the ai Upstream name that serves models.
func aiUpstreamDoc(name string, models ...string) string {
	out := "  protocol: ai\n  ai:\n    surface: openai\n    models:\n"
	for _, m := range models {
		out += "      - name: " + m + "\n"
	}
	return doc("Upstream", name, out)
}

// TestAIShape covers what metric admission gets from the AI Routes of a
// Revision: the AIModels that a Route reaches through an Upstream or a
// composition step, each once with its candidates in config order and the
// currency of a price; for each Route its AIModels, the Policies that call a
// provider and its Semantic Cache; the calls of a Policy in the order of its
// config; and the Tiers, of which each Consumer holds its index. A Route
// without any of that is no AI Route, and a Policy or an AIModel that no
// Route reaches has no label set.
func TestAIShape(t *testing.T) {
	const usd = "  pricing:\n    currency: USD\n    version: v1\n    models:\n"
	price := func(model, output string) string {
		return "      - {model: " + model + ", inputPerMillionTokens: \"1\"" + output + "}\n"
	}
	h := newHarnessOf(t, previewToolchain)
	h.env.set("RURALZ_SECRET_OPENAI", "k1")
	h.env.set("RURALZ_SECRET_ANTHROPIC", "k2")
	res := h.validate(
		gateway(attach("moderate")),
		aiProviderDoc("openai", "openai", usd+price("gpt-4.1-mini", ", outputPerMillionTokens: \"4\"")+price("text-embedding-3-small", ", outputPerMillionTokens: \"0\"")),
		aiProviderDoc("anthropic", "anthropic", ""),
		doc("AIModel", "support-chat", "  strategy: fallback\n  candidates:\n"+
			"    - {name: primary, provider: openai, model: gpt-4.1-mini}\n"+
			"    - {name: backup, provider: anthropic, model: claude-sonnet-4-5}\n"+
			"    - {name: cheap, provider: openai, model: gpt-4.1-nano}\n  limits: {maxOutputTokens: 1024}\n"),
		doc("AIModel", "summary", "  strategy: fallback\n  candidates:\n    - {name: only, provider: openai, model: gpt-4.1-mini}\n"),
		doc("AIModel", "unreached", "  strategy: fallback\n  candidates:\n    - {name: only, provider: openai, model: gpt-4.1-mini}\n"),
		aiUpstreamDoc("llm", "support-chat", "summary"),
		aiUpstreamDoc("idle", "unreached"),
		upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("chat", "/chat", "llm", attach("answers", "words")),
		routeDoc("again", "/again", "llm", ""),
		routeDoc("web", "/web", "orders", ""),
		doc("Route", "digest", "  match:\n    path:\n      prefix: /digest\n    methods: [POST]\n  excludePolicies: [{name: moderate}]\n  composition:\n    mode: sequential\n    steps:\n"+
			"      - {name: order, upstream: orders, path: /orders}\n"+
			"      - {name: text, upstream: llm, path: /v1/chat/completions}\n"),
		policyDoc("answers", "ai.semantic-cache", `{"embedding":{"provider":"openai","model":"text-embedding-3-small","dimensions":256}}`, ""),
		policyDoc("moderate", "ai.guardrail", `{"detectors":[{"name":"b","moderation":{"provider":"openai","model":"omni-moderation-latest"}},`+
			`{"name":"a","pattern":"x"},{"name":"c","moderation":{"provider":"openai","model":"text-moderation-007"}}]}`, ""),
		policyDoc("words", "ai.guardrail", `{"detectors":[{"name":"a","pattern":"x"}]}`, ""),
		tierDoc("acme", "a", "  tier: gold\n"),
		tierDoc("globex", "b", "  tier: free\n"),
		tierDoc("hooli", "c", "  tier: gold\n"),
		tierDoc("initech", "d", "  tags: [eu]\n"),
	)
	h.mustCompile(res, nil)
	s := h.meter.lastShape(t)
	mini := emit.AICallShape{Provider: "openai", Model: "gpt-4.1-mini", Currency: "USD"}
	if want := []emit.AIModelShape{
		{Name: "summary", Candidates: []emit.AICallShape{mini}},
		{Name: "support-chat", Candidates: []emit.AICallShape{
			mini, {Provider: "anthropic", Model: "claude-sonnet-4-5"}, {Provider: "openai", Model: "gpt-4.1-nano"},
		}},
	}; !reflect.DeepEqual(s.AI.Models, want) {
		t.Errorf("AIModels %+v, want %+v", s.AI.Models, want)
	}
	both := []string{"summary", "support-chat"}
	if want := []emit.AIRouteShape{
		{Route: "again", Models: both, Policies: []string{"moderate"}},
		{Route: "chat", Models: both, Policies: []string{"moderate", "answers"}, SemanticCache: true},
		{Route: "digest", Models: both},
	}; !reflect.DeepEqual(s.AI.Routes, want) {
		t.Errorf("AI Routes %+v, want %+v", s.AI.Routes, want)
	}
	if want := []string{"", "free", "gold"}; !slices.Equal(s.AI.Tiers, want) {
		t.Errorf("Tiers %q, want %q", s.AI.Tiers, want)
	}
	calls := map[string][]emit.AICallShape{}
	for _, p := range s.Policies {
		calls[p.Name] = p.Calls
	}
	if want := map[string][]emit.AICallShape{
		"answers":  {{Provider: "openai", Model: "text-embedding-3-small", Currency: "USD"}},
		"moderate": {{Provider: "openai", Model: "omni-moderation-latest"}, {Provider: "openai", Model: "text-moderation-007"}},
		"words":    nil,
	}; !reflect.DeepEqual(calls, want) {
		t.Errorf("the Policies call %+v, want %+v", calls, want)
	}
}

// awsProviderDoc returns the AIProvider name of dialect bedrock with the fields
// sigv4 of its credentials.
func awsProviderDoc(name, sigv4 string) string {
	return doc("AIProvider", name, "  dialect: bedrock\n  baseUrl: https://bedrock-runtime.eu-central-1.amazonaws.com\n"+
		"  credentials:\n    sigv4: {region: eu-central-1, "+sigv4+"}\n")
}

// TestAIShapeCredentials covers which AIProviders get the label sets of the
// credentials that the Node fetches: those with an access token or keyless AWS
// credentials that a candidate or a Policy of a Route calls, each once, and none with
// a key of the Revision or that nothing calls.
func TestAIShapeCredentials(t *testing.T) {
	h := aiHarness(t)
	h.env.set("RURALZ_SECRET_AWS", "k3")
	const role = "roleArn: \"arn:aws:iam::123456789012:role/gateway\""
	h.mustCompile(h.validate(
		gateway(""),
		tokenProviderDoc("token"), tokenProviderDoc("moderation"), tokenProviderDoc("uncalled"),
		aiProviderDoc("anthropic", "anthropic", ""),
		awsProviderDoc("web", "source: web-identity, "+role), awsProviderDoc("instance", "source: instance-metadata"),
		awsProviderDoc("static", "source: static, accessKeyId: AKIAEXAMPLE, secretAccessKey: {secretRef: {provider: env, name: RURALZ_SECRET_AWS}}"),
		aiModelDoc("chat", "  limits: {maxOutputTokens: 256}\n", "name: a, provider: token, model: gpt-4.1-mini", "name: b, provider: anthropic, model: claude-sonnet-4-5",
			"name: c, provider: web, model: amazon.nova-pro-v1:0", "name: d, provider: static, model: amazon.nova-pro-v1:0", "name: e, provider: token, model: gpt-4.1-nano"),
		aiModelDoc("other", "", "name: a, provider: instance, model: amazon.nova-pro-v1:0"),
		aiModelDoc("idle", "", "name: a, provider: uncalled, model: gpt-4.1-mini"),
		aiUpstreamDoc("llm", "chat", "other"), routeDoc("a", "/a", "llm", attach("moderate")),
		policyDoc("moderate", "ai.guardrail", `{"detectors":[{"name":"a","moderation":{"provider":"moderation","model":"omni-moderation-latest"}}]}`, ""),
	), nil)
	if got, want := h.meter.lastShape(t).AI.Credentials, []string{"instance", "moderation", "token", "web"}; !slices.Equal(got, want) {
		t.Errorf("the Node fetches the credentials of %q, want %q", got, want)
	}
}

// TestCredentialMetrics: what the Node fetches for an AIProvider records in the label
// sets of that AIProvider.
func TestCredentialMetrics(t *testing.T) {
	h := aiHarness(t)
	c := h.mustCompile(h.validate(
		gateway(""),
		awsProviderDoc("aws", "source: web-identity, roleArn: \"arn:aws:iam::123456789012:role/gateway\", webIdentityTokenFile: "+filepath.ToSlash(filepath.Join(t.TempDir(), "absent"))),
		aiModelDoc("chat", "", "name: only, provider: aws, model: amazon.nova-pro-v1:0"),
		aiUpstreamDoc("llm", "chat"), routeDoc("a", "/a", "llm", ""),
	), nil)
	bind := h.meter.Bind(c.Snapshot.Metrics)
	t.Cleanup(bind.Release)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.tokens.Run(ctx) }()
	var creds []*credential.Credential
	for _, held := range c.opened.models {
		if cred, ok := held.(*credential.Credential); ok {
			creds = append(creds, cred)
		}
	}
	if len(creds) != 1 {
		t.Fatalf("the snapshot holds %d credentials, want that of aws", len(creds))
	}
	r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://bedrock-runtime.eu-central-1.amazonaws.com/model/m/converse", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if err := creds[0].Attach(t.Context(), emit.NoopExcluder(), r); err == nil {
		t.Error("Attach got credentials without a token file")
	}
	stop()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
	h.counted(1, catalog.AIProviderRefreshFailuresTotal, "aws", "secret")
	h.counted(0, catalog.AIProviderRefreshFailuresTotal, "aws", "connect")
	h.counted(0, catalog.AIProviderTokenAgeSeconds, "aws")
}

// TestAIShapeEmpty covers a Revision without an AI Route, which has nothing
// of the AI gateway in its shape, its Tiers included.
func TestAIShapeEmpty(t *testing.T) {
	h := newHarness(t)
	h.mustCompile(h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("a", "/a", "orders", ""), tierDoc("acme", "a", "  tier: gold\n"),
	), nil)
	if s := h.meter.lastShape(t); !reflect.DeepEqual(s.AI, emit.AIShape{}) {
		t.Errorf("AI shape %+v, want an empty one", s.AI)
	}
}

// TestMCPShape: metric admission gets the tools of an ai.mcp Policy by their names,
// in the order of its config, and the handles that the Factory gets stand in the same
// order. No other Policy has tools.
func TestMCPShape(t *testing.T) {
	h := newHarness(t)
	tool := func(name string) string {
		return `{"name":"` + name + `","route":"orders","method":"GET","description":"An order.",` +
			`"inputSchema":{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}}`
	}
	h.mustCompile(h.validate(
		gateway(""), upstreamDoc("orders", "127.0.0.1:9001", ""),
		doc("Route", "mcp", "  match:\n    hosts: [mcp.example]\n    path:\n      exact: /mcp\n"+attach("tools", "gw-hdr")),
		doc("Route", "orders", "  match:\n    hosts: [api.example]\n    path:\n      template: /orders/{id}\n  upstreams:\n    - name: orders\n"),
		policyDoc("gw-hdr", "headers", headersConfig, ""),
		policyDoc("tools", "ai.mcp", `{"serverName":"shop","tools":[`+tool("get_order")+`,`+tool("cancel_order")+`,`+tool("a_third")+`]}`, ""),
	), nil)
	tools := map[string][]string{}
	for _, p := range h.meter.lastShape(t).Policies {
		tools[p.Name] = p.Tools
	}
	want := []string{"get_order", "cancel_order", "a_third"}
	if len(tools) != 2 || !slices.Equal(tools["tools"], want) || tools["gw-hdr"] != nil {
		t.Errorf("the Policies have the tools %q, want tools with %q alone", tools, want)
	}
	envs := h.buildsOf("tools")
	if len(envs) != 1 || len(envs[0].Metrics.AI.MCP.Tools) != len(want) {
		t.Fatalf("%d builds of the Policy, want one with the handles of %d tools", len(envs), len(want))
	}
}
