// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"crypto/rand"
	"errors"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/ai/estimate"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// aiHarness returns a harness of a build that serves AI Routes, whose environment
// holds the keys of the AIProviders openai and anthropic.
func aiHarness(t *testing.T, edit ...func(*Deps)) *harness {
	t.Helper()
	h := newHarnessOf(t, previewToolchain, edit...)
	h.env.set("RURALZ_SECRET_OPENAI", "k1")
	h.env.set("RURALZ_SECRET_ANTHROPIC", "k2")
	return h
}

// aiModelDoc returns the AIModel name with the candidates, each a YAML flow mapping, and
// the spec lines extra.
func aiModelDoc(name, extra string, candidates ...string) string {
	out := "  strategy: fallback\n" + extra + "  candidates:\n"
	for _, c := range candidates {
		out += "    - {" + c + "}\n"
	}
	return doc("AIModel", name, out)
}

// tokenProviderDoc returns the AIProvider name of dialect openai, whose credentials are
// an access token.
func tokenProviderDoc(name string) string {
	return doc("AIProvider", name, "  dialect: openai\n  baseUrl: https://"+name+".example.com\n"+
		"  credentials:\n    oauth2: {tokenUrl: \"https://id.example.com/token\", clientId: ruralz, "+
		"clientSecret: {secretRef: {provider: env, name: RURALZ_SECRET_OPENAI}}}\n")
}

// chatDocs are a Gateway, the AIProviders openai and anthropic, the AIModel chat that
// falls back from the one to the other, and the ai Upstream llm that serves it.
func chatDocs(more ...string) []string {
	return append([]string{
		gateway(""), aiProviderDoc("openai", "openai", ""), aiProviderDoc("anthropic", "anthropic", ""),
		aiModelDoc("chat", "  limits: {maxOutputTokens: 256}\n", "name: primary, provider: openai, model: gpt-4.1-mini", "name: backup, provider: anthropic, model: claude-sonnet-4-5"),
		aiUpstreamDoc("llm", "chat"),
	}, more...)
}

// builtOf returns the finished compile of res, whose resources the test's end releases.
func builtOf(h *harness, res *pipeline.Result) *build {
	h.t.Helper()
	b, err := h.comp.newBuild(Input{Validated: res.Validated, Files: res.Files})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { b.opened.release() })
	b.collect()
	for _, step := range []func() (int, error){
		func() (int, error) { ds, err := b.fetch(h.t.Context()); return len(ds), err },
		func() (int, error) { ds, err := b.resolve(h.t.Context()); return len(ds), err },
		func() (int, error) { ds, err := b.stores(h.t.Context()); return len(ds), err },
		func() (int, error) { ds, err := b.compile(h.t.Context()); return len(ds), err },
	} {
		if n, err := step(); n != 0 || err != nil {
			h.t.Fatalf("compile: %d findings, %v", n, err)
		}
	}
	return b
}

// TestCandidateRuntimes covers what each candidate of an ai Upstream is called through:
// a runtime of its own for each Upstream that a Route reaches and each of its models,
// one Endpoint at the host of its provider's base URL, on port 443 unless the URL has
// another, and connections of its own
// (docs/architecture/06-ai-llm-gateway.md "Model routing").
func TestCandidateRuntimes(t *testing.T) {
	h := aiHarness(t)
	h.env.set("RURALZ_SECRET_LOCAL", "k3")
	c := h.mustCompile(h.validate(
		gateway(""),
		aiProviderDoc("openai", "openai", ""),
		aiProviderDoc("anthropic", "anthropic", ""),
		strings.Replace(aiProviderDoc("local", "openai", ""), "https://local.example.com", "https://10.0.0.7:8443/v1", 1),
		aiModelDoc("chat", "", "name: primary, provider: openai, model: gpt-4.1-mini", "name: near, provider: local, model: llama"),
		aiModelDoc("summary", "", "name: primary, provider: openai, model: gpt-4.1-mini"),
		aiModelDoc("claude", "  limits: {maxOutputTokens: 64}\n", "name: only, provider: anthropic, model: claude-sonnet-4-5"),
		aiUpstreamDoc("llm", "chat", "summary")+"  circuitBreaker: {maxConnections: 7}\n",
		aiUpstreamDoc("spare", "summary"),
		aiUpstreamDoc("idle", "claude"),
		upstreamDoc("orders", "127.0.0.1:9001", ""),
		routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "spare", ""), routeDoc("c", "/c", "llm", ""), routeDoc("d", "/d", "orders", ""),
	), nil)
	got := map[string][]string{}
	for _, s := range h.ups.Status() {
		for _, e := range s.Endpoints {
			got[s.Name] = append(got[s.Name], e.Identity)
		}
	}
	if want := map[string][]string{
		"llm/chat/primary": {"openai.example.com:443"}, "llm/chat/near": {"10.0.0.7:8443"}, "llm/summary/primary": {"openai.example.com:443"},
		"spare/summary/primary": {"openai.example.com:443"}, "orders": {"127.0.0.1:9001"},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("the runtimes and their Endpoints are %v, want %v", got, want)
	}
	if want := 3*7 + 1024 + 1024; c.UpstreamConnections != want {
		t.Errorf("the Upstreams hold up to %d connections, want %d: 7 for each candidate of llm, the default for that of spare and for orders", c.UpstreamConnections, want)
	}
}

// TestCandidateConfigs covers which fields of an ai Upstream apply for each of its
// candidates: TLS, by default with the system roots, health checks, retries, the circuit
// breaker with its expressions and the connect timeout. Its timeout does not: it bounds
// the whole call.
func TestCandidateConfigs(t *testing.T) {
	h := aiHarness(t)
	fields := "  timeout: 20m\n  connectTimeout: 2s\n  tls: {sni: llm.example.com}\n  retries: {attempts: 2, perTryTimeout: 30s, retryOn: \"response.status == 529\"}\n" +
		"  circuitBreaker: {consecutiveFailures: 3, maxPendingRequests: 9, failureWhen: \"response.status == 500\"}\n  healthCheck: {active: {path: /health, interval: 5s}}\n"
	b := builtOf(h, h.validate(chatDocs(
		doc("Upstream", "tuned", "  protocol: ai\n  ai: {models: [{name: chat}]}\n"+fields), routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "tuned", ""),
	)...))
	for _, name := range []string{"llm", "tuned"} {
		u, ok := b.b.Upstream(name)
		if !ok {
			t.Fatalf("no Upstream %s", name)
		}
		in := upstream.Config{Upstream: u, RetryOn: &anyProgram{}, FailureWhen: &anyProgram{}}
		of := b.candidateConfigs(in)
		if len(of) != 2 {
			t.Fatalf("%s: %d candidates, want 2", name, len(of))
		}
		for i, runtime := range []string{name + "/chat/primary", name + "/chat/backup"} {
			sp := of[i].Upstream.Spec
			want := v1alpha1.UpstreamSpec{
				Protocol: v1alpha1.UpstreamProtocolHTTP, Endpoints: []v1alpha1.Endpoint{{Address: []string{"openai", "anthropic"}[i] + ".example.com:443"}},
				TLS: &v1alpha1.UpstreamTLS{}, HealthCheck: u.Spec.HealthCheck, Retries: u.Spec.Retries, CircuitBreaker: u.Spec.CircuitBreaker, ConnectTimeout: u.Spec.ConnectTimeout,
			}
			if name == "tuned" {
				want.TLS = u.Spec.TLS
				if want.TLS == nil || want.HealthCheck == nil || want.Retries == nil || want.CircuitBreaker == nil || want.ConnectTimeout == nil {
					t.Fatalf("the Upstream lost a field: %+v", u.Spec)
				}
			}
			if of[i].Runtime != runtime || of[i].Upstream.Metadata.Name != name || !reflect.DeepEqual(sp, want) {
				t.Errorf("%s: runtime %s of %s with %+v, want %s with %+v", name, of[i].Runtime, of[i].Upstream.Metadata.Name, sp, runtime, want)
			}
			if of[i].RetryOn != in.RetryOn || of[i].FailureWhen != in.FailureWhen {
				t.Errorf("%s: a candidate lost an expression of its Upstream", runtime)
			}
		}
	}
	if got := b.ai.upstreams["tuned"].Timeout; got != 20*time.Minute {
		t.Errorf("the whole call may take %v, want spec.timeout", got)
	}
}

// anyProgram is a compiled expression that no test runs, told apart by its address.
type anyProgram struct{ expr.Program }

// TestModelRoute covers what a Route to an ai Upstream serves with: one ai.Route as its
// Decoder and Forwarder, which gates the request body and refuses it itself, and an hour
// for each request; the surface and the dialect of the Upstream, and the models it lists,
// in the order of their names, which two Upstreams share.
func TestModelRoute(t *testing.T) {
	h := aiHarness(t)
	b := builtOf(h, h.validate(chatDocs(
		aiModelDoc("claude", "  limits: {maxOutputTokens: 64}\n", "name: only, provider: anthropic, model: claude-sonnet-4-5"),
		doc("Upstream", "native", "  protocol: ai\n  ai: {surface: native, models: [{name: claude}]}\n"),
		doc("Upstream", "plain", "  protocol: ai\n  ai: {models: [{name: claude}, {name: chat}]}\n"),
		routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "native", ""), routeDoc("c", "/c", "plain", ""), routeDoc("d", "/d", "llm", ""),
	)...))
	for _, rt := range b.routes {
		r, ok := rt.Forward.(*ai.Route)
		if !ok || rt.Decoder != snapshot.Decoder(r) || rt.Upgrade != nil || rt.Calls != nil || len(rt.Mirrors) != 0 {
			t.Errorf("Route %s serves with %T and the Decoder %T, want one ai.Route for both", rt.Name, rt.Forward, rt.Decoder)
		}
		if want := (snapshot.BodyNeeds{RequestGate: true}); rt.Body != want || rt.Timeout != time.Hour || rt.StreamTimeout != time.Hour {
			t.Errorf("Route %s needs %+v within %v and %v, want %+v within an hour", rt.Name, rt.Body, rt.Timeout, rt.StreamTimeout, want)
		}
	}
	if b.routes[0].Forward == b.routes[3].Forward {
		t.Error("two Routes to one Upstream share their Forwarder, which knows the Policies of one")
	}
	for name, want := range map[string]struct {
		surface v1alpha1.AISurface
		dialect v1alpha1.AIDialect
		models  []string
	}{
		"llm":    {v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectOpenAI, []string{"chat"}},
		"native": {v1alpha1.AISurfaceNative, v1alpha1.AIDialectAnthropic, []string{"claude"}},
		"plain":  {v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectOpenAI, []string{"chat", "claude"}},
	} {
		up := b.ai.upstreams[name]
		var models []string
		for _, m := range up.Models {
			models = append(models, m.Name)
			for _, c := range m.Candidates {
				if at := up.Targets[c]; at == nil || at.Runtime == nil || at.Credential == nil || at.Base == nil {
					t.Errorf("Upstream %s cannot call the candidate %s of %s: %+v", name, c.Name, m.Name, at)
				}
			}
		}
		if up.Name != name || up.Surface != want.surface || up.Dialect != want.dialect || !slices.Equal(models, want.models) {
			t.Errorf("Upstream %s serves %v on the surface %s of %s, want %+v", name, models, up.Surface, up.Dialect, want)
		}
	}
	if b.ai.upstreams["llm"].Models[0] != b.ai.upstreams["plain"].Models[0] {
		t.Error("two Upstreams that list one AIModel hold two of it")
	}
}

// TestModelSteps covers the compositions with steps to an ai Upstream: those steps, and
// no other one, are the Decoder of the Route, which gates the request body for them. A
// composition without any has no Decoder.
func TestModelSteps(t *testing.T) {
	h := aiHarness(t)
	digest := func(name string, upstreams ...string) string {
		steps := ""
		for i, up := range upstreams {
			steps += "      - {name: s" + strconv.Itoa(i+1) + ", upstream: " + up + ", path: /v1/chat/completions, group: g" + strconv.Itoa(i+1) + "}\n"
		}
		return doc("Route", name, "  match:\n    path:\n      prefix: /"+name+"\n    methods: [POST]\n  composition:\n    mode: sequential\n    steps:\n"+steps)
	}
	b := builtOf(h, h.validate(chatDocs(
		upstreamDoc("orders", "127.0.0.1:9001", ""),
		digest("a", "llm"), digest("b", "orders", "llm", "llm"), digest("c", "orders"),
	)...))
	for i, want := range [][]string{{"s1"}, {"s2", "s3"}, nil} {
		rt := b.routes[i]
		if _, ok := rt.Forward.(*composition.Composition); !ok || rt.Body.RequestGate != (want != nil) {
			t.Errorf("Route %s serves with %T and needs %+v, want a composition with a body that is there for %v", rt.Name, rt.Forward, rt.Body, want)
		}
		if want == nil {
			if rt.Decoder != nil {
				t.Errorf("Route %s has the Decoder %T, want none", rt.Name, rt.Decoder)
			}
			continue
		}
		v, refused := rt.Decoder.Decode(t.Context(), nil)
		calls, ok := v.(*modelcall.Calls)
		if !ok || refused != nil {
			t.Fatalf("Route %s: Decode = %T, %+v, want the calls of its steps", rt.Name, v, refused)
		}
		var got []string
		for _, c := range calls.All() {
			if got = append(got, c.Step()); c.Upstream() != b.ai.upstreams["llm"].Upstream {
				t.Errorf("Route %s: the step %s calls %+v, want llm", rt.Name, c.Step(), c.Upstream())
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("Route %s has calls for the steps %q, want %q", rt.Name, got, want)
		}
	}
}

// TestModelEnv covers what the calls of an AI Route know of their Node and their Gateway:
// each field comes from the Deps or from spec.limits, and none is left out but what is
// told of the calls, which each Route has for itself (TestModelTelemetry). Without its
// Region a Node would refuse every AIModel that has allowedRegions.
func TestModelEnv(t *testing.T) {
	keeper, err := isolation.NewKeeper([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	random := strings.NewReader("random")
	var budget *body.Budget
	h := aiHarness(t, func(d *Deps) {
		d.Region, d.Models.Keeper, d.Models.Random, budget = "eu-central-1", keeper, random, d.Models.Budget
	})
	h.clk.Advance(time.Hour)
	docs := chatDocs(routeDoc("a", "/a", "llm", ""))
	docs[0] = gateway("  limits: {maxRequestBodyBytes: 100Ki, maxResponseBodyBytes: 200Ki, maxChunkBytes: 40Ki}\n")
	env := builtOf(h, h.validate(docs...)).ai.env
	estimator, err := h.comp.estimator()
	if err != nil {
		t.Fatal(err)
	}
	if env.Clock != clock.Clock(h.clk) || env.Region != "eu-central-1" || env.Estimator != estimator || env.Keeper != keeper || env.Budget != budget || env.Random != io.Reader(random) {
		t.Errorf("the calls have %+v, want the parts of the Node", env)
	}
	if want := (modelcall.Limits{RequestBody: 100 << 10, ResponseBody: 200 << 10, Chunk: 40 << 10}); env.Limits != want {
		t.Errorf("the calls have the limits %+v, want %+v", env.Limits, want)
	}
	if want := t0.Add(time.Hour); !env.Created.Equal(want) {
		t.Errorf("the models are there since %v, want the time of the compile, %v", env.Created, want)
	}
	without := []string{"Telemetry", "Report"}
	for _, v := range []reflect.Value{reflect.ValueOf(env), reflect.ValueOf(env.Limits)} {
		for f, value := range v.Fields() {
			if value.IsZero() != slices.Contains(without, f.Name) {
				t.Errorf("%s.%s is %v", v.Type(), f.Name, value)
			}
		}
	}

	h = aiHarness(t)
	if env := builtOf(h, h.validate(chatDocs(routeDoc("a", "/a", "llm", ""))...)).ai.env; env.Random != rand.Reader || env.Region != "" || env.Keeper != nil {
		t.Errorf("a Node without a Region, a MAC key and a source of its own has %+v", env)
	}
}

// TestPolicyAccounts covers the AIProviders that the Policies of AI Routes call
// themselves: each that one names, once, through the egress guard of the Node and with
// connections of its own, and none that only a Route without a model attaches or that
// nobody calls.
func TestPolicyAccounts(t *testing.T) {
	h := aiHarness(t)
	var docs []string
	for _, name := range []string{"judge", "vectors", "idle"} {
		h.env.set("RURALZ_SECRET_"+strings.ToUpper(name), "k")
		docs = append(docs, strings.Replace(aiProviderDoc(name, "openai", ""), "https://"+name+".example.com", "https://127.0.0.1", 1))
	}
	guard := `{"detectors":[{"name":"a","moderation":{"provider":"judge","model":"m"}},{"name":"b","moderation":{"provider":"judge","model":"n"}}]}`
	docs = append(docs,
		policyDoc("guard", "ai.guardrail", guard, ""),
		policyDoc("answers", "ai.semantic-cache", `{"embedding":{"provider":"vectors","model":"m","dimensions":256}}`, ""),
		policyDoc("spare", "ai.guardrail", strings.ReplaceAll(guard, "judge", "idle"), ""),
		routeDoc("a", "/a", "llm", attach("guard", "answers")), routeDoc("b", "/b", "llm", attach("guard")),
	)
	res := h.validate(chatDocs(docs...)...)
	b := builtOf(h, res)
	for _, tt := range []struct{ provider, want string }{
		{"judge", "its address is one that RURALZ_FETCH_ALLOW does not list"},
		{"vectors", "its address is one that RURALZ_FETCH_ALLOW does not list"},
		{"idle", "no Policy of the Revision calls it"},
		{"openai", "no Policy of the Revision calls it"},
	} {
		x := &filtertest.Exchange{}
		_, _, err := b.ai.env.Accounts.Embed(t.Context(), x, modelcall.Embedding{Provider: tt.provider, Model: "m", Timeout: time.Second, Texts: []string{"a"}})
		if want := "RZ-AI-014: AIProvider " + tt.provider + ": " + tt.want; err == nil || err.Error() != want {
			t.Errorf("a call of %s: %v, want %q", tt.provider, err, want)
		}
	}
	if want := 2*1024 + 2*1024; b.connectionsOf() != want {
		t.Errorf("the Revision holds up to %d connections, want %d: the default for each candidate and for each AIProvider that a Policy calls", b.connectionsOf(), want)
	}
	closers := 0
	for _, r := range b.opened.models {
		if _, ok := r.(idleConnections); ok {
			closers++
		}
	}
	if closers != 2 {
		t.Errorf("the connections of %d AIProviders close with the snapshot, want those of 2", closers)
	}

	h.env.set("RURALZ_SECRET_JUDGE", "")
	if got := h.rejects(res); len(got) != 1 || !strings.Contains(got[0], "AIProvider/judge") {
		t.Errorf("findings %q, want one of the AIProvider without its key", got)
	}
}

// TestModelOptions covers what the Policies and the CEL fields of a Route decide of its
// model calls and of the responses it holds.
func TestModelOptions(t *testing.T) {
	h := aiHarness(t)
	h.env.set(signingKeyEnv, "unread")
	const (
		budget   = `{"limits":[{"tokens":1000,"window":"1h"}]}`
		header   = `{"set":[{"target":"header","name":"x-t","valueExpression":"\"1\""}]}`
		estimate = "  when: \"ai.estimatedInputTokens > 100\"\n"
		model    = "  when: \"ai.model == 'chat'\"\n"
	)
	guard := func(more string) string { return `{"detectors":[{"name":"a","pattern":"x"}]` + more + `}` }
	policies := []string{
		policyDoc("budget", "ai.token-budget", budget, ""),
		policyDoc("events", "ai.guardrail", guard(""), ""),
		policyDoc("told", "ai.guardrail", guard(`,"streaming":"incremental"`), ""),
		policyDoc("whole", "ai.guardrail", guard(`,"streaming":"buffer"`), ""),
		policyDoc("answers", "ai.semantic-cache", `{"embedding":{"provider":"openai","model":"text-embedding-3-small","dimensions":256}}`, ""),
		policyDoc("keys", "auth.api-key", `{}`, ""),
		policyDoc("rewrite", "transform.response", `{"remove":[{"target":"body","name":"secret"}]}`, ""),
		policyDoc("stamp", "transform.response", header, ""),
		policyDoc("long", "ai.token-budget", budget, estimate),
		policyDoc("mini", "ai.token-budget", budget, model),
		policyDoc("tells", "transform.request", header, estimate),
		policyDoc("names", "transform.request", header, model),
		policyDoc("marks", "transform.response", header, ""),
		policyDoc("sign", "auth.jwt-sign", signConfig("ES256"), ""),
		pluginDoc("chunk-module", "onChunk", ""),
		pluginPolicyDoc("words", "chunk-module"),
		pluginPolicyDoc("filter", "chunk-module") + "  filterClass: validation\n",
		pluginDoc("header-module", "onResponse", ""),
		pluginPolicyDoc("counter", "header-module"),
	}
	budgeted := snapshot.BodyNeeds{Chunks: true, Readable: true}
	for _, tt := range []struct {
		name     string
		attached []string
		// upstream are the Policies of the Upstream.
		upstream []string
		want     ai.Options
		body     snapshot.BodyNeeds
		// gated says that a Policy of the Upstream reads a stream whole.
		gated bool
	}{
		{name: "nothing", body: snapshot.BodyNeeds{}},
		{name: "a Token Budget", attached: []string{"budget"}, want: ai.Options{Budgeted: true, Chunks: true}, body: budgeted},
		{
			name: "a guardrail that reads events", attached: []string{"events"},
			want: ai.Options{HoldDocuments: true, Chunks: true}, body: snapshot.BodyNeeds{DocumentGate: true, Chunks: true, Readable: true},
		},
		{
			name: "a guardrail told to read events", attached: []string{"told"},
			want: ai.Options{HoldDocuments: true, Chunks: true}, body: snapshot.BodyNeeds{DocumentGate: true, Chunks: true, Readable: true},
		},
		{
			name: "a guardrail that reads streams whole", attached: []string{"whole"},
			want: ai.Options{HoldStreams: true, HoldDocuments: true, Chunks: true}, body: snapshot.BodyNeeds{ResponseGate: true, DocumentGate: true, Chunks: true, Readable: true},
		},
		{
			name: "both guardrails", attached: []string{"events", "whole"},
			want: ai.Options{HoldStreams: true, HoldDocuments: true, Chunks: true}, body: snapshot.BodyNeeds{ResponseGate: true, DocumentGate: true, Chunks: true, Readable: true},
		},
		{name: "a Semantic Cache", attached: []string{"answers"}},
		{
			name: "a Semantic Cache behind guardrails", attached: []string{"answers", "whole", "filter"},
			want: ai.Options{HoldStreams: true, HoldDocuments: true, Chunks: true}, body: snapshot.BodyNeeds{ResponseGate: true, DocumentGate: true, Chunks: true, Readable: true},
		},
		{name: "a Semantic Cache and Policies that change header fields", attached: []string{"answers", "marks", "counter"}},
		{
			name: "a Semantic Cache and a transform of the body", attached: []string{"answers", "rewrite"},
			want: ai.Options{HoldStreams: true, HoldDocuments: true, Rewritten: true}, body: snapshot.BodyNeeds{ResponseGate: true, ResponseTee: true, Readable: true},
		},
		{
			name: "a Semantic Cache and a Policy that signs", attached: []string{"answers", "sign"},
			want: ai.Options{HoldStreams: true, HoldDocuments: true, Rewritten: true}, body: snapshot.BodyNeeds{ResponseGate: true, ResponseTee: true, Readable: true},
		},
		{
			name: "a Semantic Cache and a Plugin that reads events", attached: []string{"answers", "words"},
			want: ai.Options{Chunks: true, Rewritten: true}, body: snapshot.BodyNeeds{Chunks: true, ResponseTee: true, Readable: true},
		},
		{name: "a transform of the body", attached: []string{"rewrite"}, want: ai.Options{HoldStreams: true, HoldDocuments: true}, body: snapshot.BodyNeeds{ResponseGate: true, Readable: true}},
		{name: "an auth-class Policy", attached: []string{"keys"}, want: ai.Options{Isolated: true}},
		{name: "a when that reads the estimate", attached: []string{"long"}, want: ai.Options{Budgeted: true, Estimated: true, Chunks: true}, body: budgeted},
		{name: "a when that reads the model", attached: []string{"mini"}, want: ai.Options{Budgeted: true, Chunks: true}, body: budgeted},
		{name: "a Policy of the Upstream that reads the estimate", upstream: []string{"tells"}, want: ai.Options{Estimated: true}},
		{name: "a Policy of the Upstream that reads the model", upstream: []string{"names"}},
		{name: "a Policy of the Upstream that reads the answer", upstream: []string{"rewrite"}, want: ai.Options{HoldDocuments: true}, body: snapshot.BodyNeeds{Readable: true}, gated: true},
		{name: "a Policy of the Upstream that sets a header", upstream: []string{"stamp"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h.t = t
			up := aiUpstreamDoc("llm", "chat")
			docs := chatDocs(slices.DeleteFunc(slices.Clone(policies), func(d string) bool {
				return strings.Contains(d, "kind: Policy\n") &&
					!slices.ContainsFunc(slices.Concat(tt.attached, tt.upstream), func(name string) bool { return strings.Contains(d, "  name: "+name+"\n") })
			})...)
			if len(tt.upstream) > 0 {
				docs[slices.Index(docs, up)] = up + attach(tt.upstream...)
			}
			extra := ""
			if len(tt.attached) > 0 {
				extra = attach(tt.attached...)
			}
			b := builtOf(h, h.validate(append(docs, routeDoc("a", "/a", "llm", extra))...))
			rt, ok := b.b.Route("a")
			if !ok {
				t.Fatal("no Route a")
			}
			got := b.modelOptions(rt)
			if cached := slices.Contains(tt.attached, "answers"); (got.Guards != ai.Options{}.Guards) != cached {
				t.Errorf("the calls of the Route have the guardrails %x, want a digest for a Semantic Cache alone", got.Guards)
			}
			if got.Guards = tt.want.Guards; got != tt.want {
				t.Errorf("the calls of the Route have %+v, want %+v", got, tt.want)
			}
			tt.body.RequestGate = true
			if got := b.routes[0].Body; got != tt.body {
				t.Errorf("the Route needs %+v, want %+v", got, tt.body)
			}
			if got := h.meter.lastShape(t).GatedRoutes; (len(got) == 1) != (tt.gated || tt.body.ResponseGate) {
				t.Errorf("the Routes %q count buffered event streams, want that of a gate", got)
			}
		})
	}
}

// TestUnreadStreams: validation warns of a moderation detector that reads no streamed
// answer (RZ-CFG-065) on exactly the Routes whose streams the Node does not hold for a
// Policy (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks").
func TestUnreadStreams(t *testing.T) {
	h := aiHarness(t)
	h.env.set(signingKeyEnv, "unread")
	const moderation = `{"detectors":[{"name":"harm","moderation":{"provider":"openai","model":"omni"}}]`
	policies := map[string]string{
		"moderated": policyDoc("moderated", "ai.guardrail", moderation+`}`, ""),
		"buffered":  policyDoc("buffered", "ai.guardrail", moderation+`,"streaming":"buffer"}`, ""),
		"whole":     policyDoc("whole", "ai.guardrail", `{"detectors":[{"name":"a","pattern":"x"}],"streaming":"buffer"}`, ""),
		"events":    policyDoc("events", "ai.guardrail", `{"detectors":[{"name":"a","pattern":"x"}]}`, ""),
		"rewrite":   policyDoc("rewrite", "transform.response", `{"remove":[{"target":"body","name":"secret"}]}`, ""),
		"stamp":     policyDoc("stamp", "transform.response", `{"remove":[{"target":"header","name":"x-secret"}]}`, ""),
		"seen":      policyDoc("seen", "transform.response", `{"remove":[{"target":"header","name":"x-secret"}]}`, "  when: \"has(response.body.id)\"\n"),
		"sign":      policyDoc("sign", "auth.jwt-sign", signConfig("ES256"), ""),
		"answers":   policyDoc("answers", "ai.semantic-cache", `{"embedding":{"provider":"openai","model":"text-embedding-3-small","dimensions":256}}`, ""),
		"budget":    policyDoc("budget", "ai.token-budget", `{"limits":[{"tokens":1000,"window":"1h"}]}`, ""),
		"words":     pluginDoc("chunk-module", "onChunk", "") + "---\n" + pluginPolicyDoc("words", "chunk-module"),
	}
	for _, tt := range []struct {
		attached []string
		// upstream are the Policies of the Upstream.
		upstream []string
		held     bool
	}{
		{attached: []string{"moderated"}},
		{attached: []string{"buffered"}, held: true},
		{attached: []string{"moderated", "buffered"}, held: true},
		{attached: []string{"whole", "moderated"}, held: true},
		{attached: []string{"moderated", "events"}},
		{attached: []string{"moderated", "rewrite"}, held: true},
		{attached: []string{"moderated", "stamp"}},
		{attached: []string{"moderated", "seen"}, held: true},
		{attached: []string{"moderated", "sign"}, held: true},
		{attached: []string{"moderated", "answers"}},
		{attached: []string{"moderated", "budget"}},
		{attached: []string{"moderated", "words"}},
		{attached: []string{"moderated"}, upstream: []string{"rewrite"}},
	} {
		t.Run(strings.Join(slices.Concat(tt.attached, tt.upstream), " "), func(t *testing.T) {
			h.t = t
			up := aiUpstreamDoc("llm", "chat")
			docs := chatDocs(routeDoc("a", "/a", "llm", attach(tt.attached...)))
			for _, name := range slices.Concat(tt.attached, tt.upstream) {
				docs = append(docs, policies[name])
			}
			if len(tt.upstream) > 0 {
				docs[slices.Index(docs, up)] = up + attach(tt.upstream...)
			}
			res := h.validate(docs...)
			b := builtOf(h, res)
			rt, ok := b.b.Route("a")
			if !ok {
				t.Fatal("no Route a")
			}
			if got := b.modelOptions(rt).HoldStreams; got != tt.held {
				t.Errorf("the Node holds the streams of the Route: %v, want %v", got, tt.held)
			}
			if warned := strings.Contains(text(res.Diagnostics), " RZ-CFG-065 Policy/moderated "); warned == tt.held {
				t.Errorf("validation warns: %v, want %v; it reports\n%s", warned, !tt.held, text(res.Diagnostics))
			}
		})
	}
}

// TestGuardrailDigest: what tells the Semantic Caches of two Routes apart by their
// guardrails is the spec of each ai.guardrail and of each Plugin of class validation with
// that of its Plugin, in the order in which they run, and nothing else of the Route.
func TestGuardrailDigest(t *testing.T) {
	const (
		words   = `{"detectors":[{"name":"a","pattern":"x"}]}`
		answers = `{"embedding":{"provider":"openai","model":"text-embedding-3-small","dimensions":256}}`
		checks  = "  filterClass: validation\n"
	)
	module := func(digit string) string {
		return strings.Replace(pluginDoc("module", "onChunk", ""), strings.Repeat("a", 64), strings.Repeat(digit, 64), 1)
	}
	digest := func(docs []string, attached ...string) [32]byte {
		t.Helper()
		h := aiHarness(t)
		docs = append(docs, policyDoc("answers", "ai.semantic-cache", answers, ""), routeDoc("a", "/a", "llm", attach(append(attached, "answers")...)))
		return builtOf(h, h.validate(chatDocs(docs...)...)).ai.guards["a"]
	}
	guarded := digest([]string{policyDoc("g", "ai.guardrail", words, "")}, "g")
	plugged := digest([]string{module("a"), pluginPolicyDoc("p", "module") + checks}, "p")
	two := []string{
		policyDoc("g", "ai.guardrail", words, "  slot: one\n"), policyDoc("h", "ai.guardrail", strings.Replace(words, `"x"`, `"y"`, 1), "  slot: two\n"),
	}
	both := digest(two, "g", "h")
	for _, tt := range []struct {
		name string
		got  [32]byte
		// as is what the digest is held against, and same whether it is that.
		as   [32]byte
		same bool
	}{
		{"the same guardrail by another name", digest([]string{policyDoc("other", "ai.guardrail", words, "  slot: g\n")}, "other"), guarded, true},
		{"beside Policies that inspect nothing", digest([]string{
			policyDoc("g", "ai.guardrail", words, ""), policyDoc("keys", "auth.api-key", `{}`, ""), module("a"), pluginPolicyDoc("p", "module"),
		}, "g", "keys", "p"), guarded, true},
		{"none", digest(nil), guarded, false},
		{"another pattern", digest([]string{policyDoc("g", "ai.guardrail", strings.Replace(words, `"x"`, `"y"`, 1), "")}, "g"), guarded, false},
		{"another condition", digest([]string{policyDoc("g", "ai.guardrail", words, "  when: \"ai.model == 'chat'\"\n")}, "g"), guarded, false},
		{"another failureMode", digest([]string{policyDoc("g", "ai.guardrail", words, "  failureMode: open\n")}, "g"), guarded, false},
		{"a second one", both, guarded, false},
		{"two in the other order", digest(two, "h", "g"), both, false},
		{"the same Plugin", digest([]string{module("a"), pluginPolicyDoc("p", "module") + checks}, "p"), plugged, true},
		{"another module of the Plugin", digest([]string{module("b"), pluginPolicyDoc("p", "module") + checks}, "p"), plugged, false},
	} {
		if (tt.got == tt.as) != tt.same || tt.got == [32]byte{} {
			t.Errorf("%s: the digests %x and %x, want the same: %t", tt.name, tt.got, tt.as, tt.same)
		}
	}
}

// TestStrictJSONOfModelSteps: a composition with ai steps holds the body of the client to
// strict JSON where a CEL field or a Policy reads it, since that is before a step has made
// a request of it. The Decoder of an ai Route reads the body first, and refuses any other
// itself (docs/architecture/06-ai-llm-gateway.md "Surface decoder").
func TestStrictJSONOfModelSteps(t *testing.T) {
	const reads = `{"set":[{"target":"body","name":"model","valueExpression":"\"chat\""}]}`
	steps := func(when, extra string) string {
		return doc("Route", "a", "  match:\n    path: {prefix: /a}\n    methods: [POST]\n  composition:\n    mode: conditional\n    steps:\n"+
			"      - {name: ask, upstream: llm, path: /v1/chat/completions"+when+"}\n"+extra)
	}
	for _, tt := range []struct {
		name, route string
		// upstream are the fields of the Upstream llm.
		upstream string
		want     bool
		// decoded says the same of a Route whose Decoder refuses the body.
		decoded bool
	}{
		{name: "nothing reads it", route: steps("", "")},
		{name: "a step reads the head", route: steps(", when: \"request.path == '/a/b'\"", "")},
		{name: "a step reads it", route: steps(", when: \"request.body.kind == 'a'\"", ""), want: true},
		{name: "a Policy of the Route reads it", route: steps("", attach("edit")), want: true},
		{name: "a Policy of the Upstream reads it", route: steps("", ""), upstream: attach("edit"), want: true},
		{name: "an ai Route with a Policy that reads it", route: routeDoc("a", "/a", "llm", attach("edit")), decoded: true},
		{name: "an ai Route whose Upstream has one", route: routeDoc("a", "/a", "llm", ""), upstream: attach("edit"), decoded: true},
		{name: "an ai Route where nothing reads it", route: routeDoc("a", "/a", "llm", "")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := aiHarness(t)
			h.behave("transform.request", "edit", behavior{readsJSON: true})
			docs := chatDocs(tt.route, policyDoc("edit", "transform.request", reads, ""))
			docs[len(docs)-3] += tt.upstream
			s := h.mustCompile(h.validate(docs...), nil).Snapshot
			got := routeOf(t, s, "a").Body
			if !got.RequestGate || got.StrictJSON != tt.want || got.DecodedJSON != tt.decoded {
				t.Errorf("Body = %+v, want a gate, StrictJSON %t and DecodedJSON %t", got, tt.want, tt.decoded)
			}
			if got.RequestJSON() != (tt.want || tt.decoded) {
				t.Errorf("RequestJSON() = %t, want what a CEL field or a Policy does", got.RequestJSON())
			}
		})
	}
}

// TestSharesOfModelSteps: what a Token Budget reserves for a step follows from the method and
// the path that the Bundle gives its request. Where only the run tells the path, since an
// expression computes it or a Policy of the Upstream sets it, the step may ask for anything.
func TestSharesOfModelSteps(t *testing.T) {
	const chat, vectors = "/v1/chat/completions", "/v1/embeddings"
	sets := func(target, value string) string {
		return `{"set":[{"target":"` + target + `","valueExpression":"\"` + value + `\""}]}`
	}
	for _, tt := range []struct {
		// step are fields of the step, and policy is the config of the one Policy of its
		// Upstream.
		name, step, policy string
		// input says that the body of the client counts, and output is the cap.
		input  bool
		output int64
	}{
		{"a chat", "path: " + chat, "", true, 256},
		{"embeddings", "path: " + vectors, "", true, 0},
		{"embeddings with a query", "path: \"" + vectors + "?to=" + chat + "\"", "", true, 0},
		{"a chat with the method of the client", "method: POST, path: " + chat, "", true, 256},
		{"the model list", "method: GET, path: /v1/models", "", false, 0},
		{"an expression that computes the path", "pathExpression: \"'" + vectors + "'\"", "", true, 256},
		{"a Policy that sets the path", "path: " + vectors, sets("path", chat), true, 256},
		{"a Policy that sets a parameter", "path: " + vectors, sets(`query","name":"to`, chat), true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := aiHarness(t)
			docs := chatDocs(policyDoc("budget", "ai.token-budget", `{"limits":[{"tokens":100000,"window":"1h"}]}`, ""),
				doc("Route", "a", "  match:\n    path: {prefix: /a}\n    methods: [POST]\n  composition:\n    mode: aggregate\n    steps:\n"+
					"      - {name: ask, upstream: llm, "+tt.step+"}\n"+attach("budget")))
			if tt.policy != "" {
				docs[4] += attach("edit")
				docs = append(docs, policyDoc("edit", "transform.request", tt.policy, ""))
			}
			b := builtOf(h, h.validate(docs...))
			v, refused := b.routes[0].Decoder.Decode(t.Context(), &filtertest.Exchange{
				MethodV: "POST", Msg: &filtertest.Message{Raw: []byte(`{"messages":[{"role":"user","content":"Hi"}]}`)},
			})
			if refused != nil {
				t.Fatalf("the request is refused with %+v", refused)
			}
			share := v.(*modelcall.Calls).Step("ask").Share()
			if (share.Input > 0) != tt.input || share.Output != tt.output {
				t.Errorf("the step may use %d + %d tokens, want an input: %t, and %d", share.Input, share.Output, tt.input, tt.output)
			}
		})
	}
}

// TestModelRefusals covers what a compile refuses of an AIProvider and an AIModel that
// validation let pass, each once at its field, however many Upstreams and candidates name
// it: a base URL or a host that no attempt could reach, credentials the dialect does not
// take, and a condition of a candidate.
func TestModelRefusals(t *testing.T) {
	const when = "ai.stream"
	docs := chatDocs(
		aiModelDoc("again", "  limits: {maxOutputTokens: 256}\n", "name: far, provider: anthropic, model: claude-sonnet-4-5, when: \""+when+"\"", "name: near, provider: openai, model: gpt-4.1-mini"),
		aiUpstreamDoc("spare", "chat", "again"),
		routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "spare", ""),
	)
	provider := func(name string, change func(*v1alpha1.AIProviderSpec)) func(*harness, *pipeline.Result) {
		return func(h *harness, res *pipeline.Result) {
			for _, r := range res.Validated.Bundle.Resources() {
				if p, ok := r.Object.(*v1alpha1.AIProvider); ok && p.Metadata.Name == name {
					change(&p.Spec)
					return
				}
			}
			h.t.Fatalf("no AIProvider %s", name)
		}
	}
	for _, tt := range []struct {
		name string
		edit func(*harness, *pipeline.Result)
		want []string
	}{
		{"a base URL over http", provider("anthropic", func(p *v1alpha1.AIProviderSpec) { p.BaseURL = "http://anthropic.example.com" }), []string{
			"error RZ-CFG-058 AIProvider/anthropic spec.baseUrl: ",
		}},
		{"a host that is no DNS name", provider("anthropic", func(p *v1alpha1.AIProviderSpec) { p.BaseURL = "https://änthropic.example.com" }), []string{
			"error RZ-CFG-058 AIProvider/anthropic spec.baseUrl: ",
		}},
		{"credentials of another dialect", provider("openai", func(p *v1alpha1.AIProviderSpec) {
			p.Credentials = &v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{Region: "eu-central-1"}}
		}), []string{"error RZ-CFG-005 AIProvider/openai spec.credentials: "}},
		{"no credentials at all", provider("openai", func(p *v1alpha1.AIProviderSpec) { p.Credentials = nil }), []string{
			"error RZ-CFG-005 AIProvider/openai spec.credentials: ",
		}},
		{"a condition of a candidate", func(h *harness, _ *pipeline.Result) { h.cel.refuse(when, "RZ-CFG-015") }, []string{
			"error RZ-CFG-015 AIModel/again spec.candidates[name=far].when: ",
		}},
		{"both providers and a condition", func(h *harness, res *pipeline.Result) {
			provider("openai", func(p *v1alpha1.AIProviderSpec) { p.BaseURL = "http://openai.example.com" })(h, res)
			provider("anthropic", func(p *v1alpha1.AIProviderSpec) { p.Credentials = nil })(h, res)
			h.cel.refuse(when, "RZ-CFG-014")
		}, []string{
			"error RZ-CFG-058 AIProvider/openai spec.baseUrl: ",
			"error RZ-CFG-005 AIProvider/anthropic spec.credentials: ",
			"error RZ-CFG-014 AIModel/again spec.candidates[name=far].when: ",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := aiHarness(t)
			res := h.validate(docs...)
			tt.edit(h, res)
			got := h.rejects(res)
			if len(got) != len(tt.want) {
				t.Fatalf("findings %q, want %q", got, tt.want)
			}
			for i, want := range tt.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("finding %q, want one that holds %q", got[i], want)
				}
			}
			if got := h.runtimes(); len(got) != 0 {
				t.Errorf("a refused compile left the runtimes %v", got)
			}
		})
	}
}

// TestCandidateRefusal covers a field of an ai Upstream that the Upstream layer refuses
// for each of its candidates, a client certificate that does not pair with its key: one
// finding, at the Upstream.
func TestCandidateRefusal(t *testing.T) {
	h := aiHarness(t)
	for name, pem := range map[string]func(*pki.CA) []byte{
		"RURALZ_SECRET_CERT": func(ca *pki.CA) []byte { return ca.CertPEM }, "RURALZ_SECRET_KEY": func(ca *pki.CA) []byte { return ca.KeyPEM },
	} {
		ca, err := pki.NewCA(pki.CAOptions{NotBefore: t0.Add(-time.Hour), NotAfter: t0.Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		h.env.set(name, string(pem(ca)))
	}
	got := h.rejects(h.validate(chatDocs(
		doc("Upstream", "own", "  protocol: ai\n  ai: {models: [{name: chat}]}\n  tls:\n"+
			"    clientCertificate: {secretRef: {provider: env, name: RURALZ_SECRET_CERT}}\n    clientKey: {secretRef: {provider: env, name: RURALZ_SECRET_KEY}}\n"),
		routeDoc("a", "/a", "llm", ""), routeDoc("b", "/b", "own", ""),
	)...))
	if len(got) != 1 || !strings.Contains(got[0], "error RZ-CFG-026 Upstream/own spec: ") {
		t.Errorf("findings %q, want one RZ-CFG-026 at the Upstream own", got)
	}
}

// TestCredentialsReleased covers who gives back the hold on an AIProvider's token: a
// rejected compile, Discard, and the snapshot's Resources, which the retirer closes from
// the last to the first, so behind the Upstream set. Two snapshots share one token.
func TestCredentialsReleased(t *testing.T) {
	docs := []string{
		gateway(""), tokenProviderDoc("openai"),
		aiModelDoc("chat", "", "name: only, provider: openai, model: gpt-4.1-mini"),
		aiUpstreamDoc("llm", "chat"), routeDoc("a", "/a", "llm", attach("hdr")), policyDoc("hdr", "headers", headersConfig, ""),
	}
	h := aiHarness(t)
	compile := func() *Compiled {
		t.Helper()
		c, ds, err := h.compile(h.validate(docs...), nil)
		if err != nil || len(ds) > 0 {
			t.Fatalf("Compile = %v\n%s", err, text(ds))
		}
		return c
	}
	first, second := compile(), compile()
	if n := h.tokens.Len(); n != 1 {
		t.Fatalf("%d tokens for one AIProvider in two snapshots, want 1", n)
	}
	first.Discard()
	first.Discard()
	if n := h.tokens.Len(); n != 1 {
		t.Errorf("%d tokens while a snapshot still holds one, want 1", n)
	}
	second.Activate()
	second.Discard()
	if n := h.tokens.Len(); n != 1 {
		t.Errorf("%d tokens after a Discard of the active snapshot, want 1", n)
	}
	rs := second.Snapshot.Resources
	if i := slices.IndexFunc(rs, func(c io.Closer) bool { return c == io.Closer(second.Upstreams) }); i != 2 {
		t.Errorf("the Upstream set is the Resource %d of %d, want it right after the routing and the credential", i, len(rs))
	}
	for _, c := range slices.Backward(rs) {
		if err := c.Close(); err != nil {
			t.Errorf("close a Resource: %v", err)
		}
	}
	second.opened.handles.Release()
	if n := h.tokens.Len(); n != 0 {
		t.Errorf("%d tokens after the last snapshot, want none", n)
	}

	h.behave(v1alpha1.PolicyTypeHeaders, "hdr", behavior{err: errcode.Errorf("RZ-CFG-005", "hdr is refused")})
	if got := h.rejects(h.validate(docs...)); len(got) != 1 {
		t.Errorf("findings %q, want that of hdr", got)
	}
	if n := h.tokens.Len(); n != 0 {
		t.Errorf("%d tokens after a rejected compile, want none", n)
	}
}

// TestModelDeps covers what a Revision needs of the Node for its AI Routes: one without
// such a Route needs nothing and loads no vocabulary, an ai Upstream that no Route reaches
// included, and one with them fails as a fault of the Node, with no finding, where the
// memory of its calls or the token estimator is missing.
func TestModelDeps(t *testing.T) {
	fault := errors.New("no vocabulary")
	loads := 0
	bare := func(t *testing.T, models func(*Deps)) *harness {
		h := aiHarness(t, models)
		h.comp.estimator = func() (*estimate.Estimator, error) { loads++; return nil, fault }
		return h
	}
	none := func(d *Deps) { d.Models = ModelDeps{} }
	h := bare(t, none)
	h.mustCompile(h.validate(chatDocs(upstreamDoc("orders", "127.0.0.1:9001", ""), routeDoc("a", "/a", "orders", ""))...), nil)
	if got := h.runtimes(); !slices.Equal(got, []string{"orders"}) || loads != 0 {
		t.Errorf("the runtimes are %v and the vocabulary was loaded %d times, want those of orders alone and none", got, loads)
	}
	for _, tt := range []struct {
		name   string
		models func(*Deps)
		want   error
	}{{"no buffer budget", none, errNoBudget}, {"no estimator", func(*Deps) {}, fault}} {
		h := bare(t, tt.models)
		c, ds, err := h.compile(h.validate(chatDocs(routeDoc("a", "/a", "llm", ""))...), nil)
		if c != nil || len(ds) != 0 || !errors.Is(err, tt.want) {
			t.Errorf("%s: Compile = %v, %s, %v; want the fault %v alone", tt.name, c, text(ds), err, tt.want)
		}
	}
}
