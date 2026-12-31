// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel"
	"github.com/ravindu-rev/ruralz/internal/config/loader"
	"github.com/ravindu-rev/ruralz/internal/config/pipeline"
	"github.com/ravindu-rev/ruralz/internal/egress"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/auth/upstreamcred"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/builtintest"
	"github.com/ravindu-rev/ruralz/internal/filter/builtin/checks"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/composition"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery/discoverytest"
	"github.com/ravindu-rev/ruralz/internal/milestone"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/secret/resolver"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/statestore/manager"
	"github.com/ravindu-rev/ruralz/internal/statestore/memory"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the AI Routes of a Node from their YAML to the access record: a snapshot
// that the snapshot compiler makes, the handler, the Filters and the calls to the
// providers, which are mocks on the loopback interface.

// modelToolchain is the configuration pipeline and the CEL compiler of a build that
// serves the milestone in progress, which all modelNodes share.
var modelToolchain = sync.OnceValues(func() (*modelTools, error) {
	c, err := cel.New()
	if err != nil {
		return nil, err
	}
	serving := milestone.Preview()
	p, err := pipeline.New(pipeline.Options{Checks: checks.Table(), ConfigSchemas: checks.ConfigSchemas(), Engines: checks.Engines(), CEL: c, Serving: &serving})
	if err != nil {
		return nil, err
	}
	return &modelTools{pipe: p, cel: c}, nil
})

type modelTools struct {
	pipe *pipeline.Pipeline
	cel  *cel.Compiler
}

// modelNode is a Node that serves AI Routes.
type modelNode struct {
	*kit
	tools    *modelTools
	compiler *compile.Compiler
	ca       *pki.CA
	// env is the environment of the secrets.
	env map[string]string
	// scripts are the Filters that a test puts in the place of those of a Policy, by
	// the name of the Policy.
	scripts map[string]filter.Filter
	mocks   map[string]*mockai.Server
	// providers are the documents of the AIProviders, and gateway further fields of the
	// Gateway.
	providers []string
	gateway   string
}

// providerSecret is the API key of every provider account.
const providerSecret = "key-of-the-provider" //nolint:gosec // G101: a test canary, not a credential.

// newModelNode returns a Node in region, which checks in the end that no request left a
// byte reserved, a unit taken, a stream open or a span running.
func newModelNode(t *testing.T, region string, edit ...func(*compile.Deps)) *modelNode {
	t.Helper()
	tools, err := modelToolchain()
	if err != nil {
		t.Fatal(err)
	}
	// Certificates are read against the real clock.
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	k := newKit(t, func(o *kitOptions) { o.decode, o.region = true, region })
	n := &modelNode{
		kit: k, tools: tools, ca: ca, scripts: map[string]filter.Filter{}, mocks: map[string]*mockai.Server{},
		env: map[string]string{"RURALZ_SECRET_CA": string(ca.CertPEM)},
	}
	lookup := func(name string) (string, bool) { v, ok := n.env[name]; return v, ok }
	res, err := resolver.NewResolver(resolver.Config{Root: t.TempDir(), LookupEnv: lookup, Clock: k.clk})
	if err != nil {
		t.Fatal(err)
	}
	stores := manager.New(t.Context(), manager.Config{Deps: statestore.Deps{Clock: k.clk}, Openers: manager.Openers{Memory: memory.Open}})
	t.Cleanup(func() { _ = stores.Close(context.Background()) })
	filters, err := builtintest.New(builtin.Options{Clock: k.clk, CEL: tools.cel})
	if err != nil {
		t.Fatal(err)
	}
	guard, err := egress.ParseAllow("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.Cert)
	factories := map[v1alpha1.PolicyType]filter.Factory{}
	for _, e := range tools.pipe.Registry().Entries() {
		if e.Served {
			f, _ := filters.Factory(e.Type)
			factories[e.Type] = scripted{node: n, Factory: f}
		}
	}
	var d net.Dialer
	deps := compile.Deps{
		Pipeline: tools.pipe, CEL: tools.cel, Filters: filter.NewRegistry(factories), Secrets: res, LookupEnv: lookup, StateStores: stores,
		Upstreams:   upstream.NewManager(upstream.Options{Clock: k.clk, Resolver: discoverytest.NoNames{}, Rand: lowDraws{}, Dial: d.DialContext, Tracer: k.tracer}),
		Composition: composition.New(composition.Deps{Clock: k.clk, Budget: k.budget, Units: k.units, Decoder: tools.cel}),
		Meter:       planMeter{plan: k.plan, node: k.node.M}, Clock: k.clk, Region: region,
		Models: compile.ModelDeps{
			Credentials: credential.Factory{
				Registry: upstreamcred.NewRegistry(upstreamcred.Options{Clock: k.clk}), Clock: k.clk, Guard: guard, TLS: tlsconf.Client(roots),
			},
			Budget: k.budget,
		},
	}
	for _, e := range edit {
		e(&deps)
	}
	if n.compiler, err = compile.New(deps); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if k.budget.Used() != 0 || k.units.InUse() != 0 {
			t.Errorf("%d bytes and %d units held after the requests", k.budget.Used(), k.units.InUse())
		}
		for _, s := range k.tracer.Spans("") {
			if ended, _, _ := s.Done(); !ended {
				t.Errorf("the span %s %s has not ended", s.Kind, s.Name)
			}
		}
	})
	return n
}

// scripted is the Factory of a Policy type: it builds what the test has for the Policy,
// and else what the type builds.
type scripted struct {
	node *modelNode
	filter.Factory
}

// Build implements filter.Factory.
func (s scripted) Build(ctx context.Context, env filter.BuildEnv) (filter.Filter, error) {
	if f, ok := s.node.scripts[env.Policy.Metadata.Name]; ok {
		return f, nil
	}
	return s.Factory.Build(ctx, env)
}

// planMeter is an emit.Meter that gives every Revision the same handles.
type planMeter struct {
	emit.Meter
	plan emit.Plan
	node *emit.NodeMetrics
}

// Admit implements emit.Meter.
func (m planMeter) Admit(emit.Shape) (emit.Plan, error) { return m.plan, nil }

// Node implements emit.Meter.
func (m planMeter) Node() *emit.NodeMetrics { return m.node }

// provider starts the mock of an account of dialect d, the AIProvider name with the
// further fields spec.
func (n *modelNode) provider(name string, d v1alpha1.AIDialect, spec string) *mockai.Server {
	n.t.Helper()
	leaf, err := n.ca.Server("127.0.0.1")
	if err != nil {
		n.t.Fatal(err)
	}
	config, err := leaf.ServerTLS(nil)
	if err != nil {
		n.t.Fatal(err)
	}
	// The mock outlives the context of the test, whose end comes before the cleanups.
	m, err := mockai.Start(context.WithoutCancel(n.t.Context()), mockai.Config{Dialect: d, TLS: config, Credentials: mockai.Credentials{APIKey: providerSecret}})
	if err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(func() { _ = m.Close() })
	n.mocks[name] = m
	// One secret goes to one destination.
	key := "RURALZ_SECRET_" + strings.ToUpper(name)
	n.env[key] = providerSecret
	n.providers = append(n.providers, document("AIProvider", name, "{dialect: "+string(d)+", baseUrl: \""+m.URL()+"\", credentials: {apiKey: {secretRef: {provider: env, name: "+key+"}}}"+member(spec)+"}"))
	return m
}

// document returns the YAML of a resource, whose spec is a flow mapping.
func document(kind, name, spec string) string {
	return "apiVersion: ruralz/v1alpha1\nkind: " + kind + "\nmetadata: {name: " + name + "}\nspec: " + spec + "\n"
}

// aiModel returns the AIModel name with the fields spec, whose candidates are called like
// the providers that they are at, each with a model of its own there.
func aiModel(name, spec string, providers ...string) string {
	var candidates []string
	for _, p := range providers {
		candidates = append(candidates, "{name: "+p+", provider: "+p+", model: "+p+"-model}")
	}
	return document("AIModel", name, "{strategy: fallback, candidates: ["+strings.Join(candidates, ", ")+"]"+member(spec)+"}")
}

// aiUpstream returns the ai Upstream llm with the fields spec, which serves the models on
// surface and trusts the mocks.
func aiUpstream(surface v1alpha1.AISurface, spec string, models ...string) string {
	return aiUpstreamNamed("llm", surface, spec, models...)
}

// aiUpstreamNamed is aiUpstream for the Upstream name.
func aiUpstreamNamed(name string, surface v1alpha1.AISurface, spec string, models ...string) string {
	return document("Upstream", name, "{protocol: ai, tls: {caCertificate: {secretRef: {provider: env, name: RURALZ_SECRET_CA}}}, "+
		"ai: {surface: "+string(surface)+", models: [{name: "+strings.Join(models, "}, {name: ")+"}]}"+member(spec)+"}")
}

// aiRoute returns a Route of all paths to the ai Upstream llm, with the fields spec and
// the policies.
func aiRoute(spec string, policies ...string) string {
	if len(policies) > 0 {
		spec = "policies: [{name: " + strings.Join(policies, "}, {name: ") + "}]" + member(spec)
	}
	return document("Route", "chat", "{match: {path: {prefix: /}}, upstreams: [{name: llm}]"+member(spec)+"}")
}

// member returns more fields of a flow mapping behind others.
func member(more string) string {
	if more == "" {
		return ""
	}
	return ", " + more
}

// serve publishes the Revision that docs describe, beside a Gateway and the providers.
func (n *modelNode) serve(docs ...string) *snapshot.Snapshot {
	n.t.Helper()
	all := append([]string{document("Gateway", "edge", "{listeners: [{name: public, protocol: http, port: 8080}]"+member(n.gateway)+"}")}, n.providers...)
	fs := fstest.MapFS{"ruralz.yaml": {Data: []byte(strings.Join(append(all, docs...), "---\n"))}}
	res, err := n.tools.pipe.Run(n.t.Context(), pipeline.Request{Source: loader.Source{FS: fs, Path: "."}})
	if err != nil {
		n.t.Fatal(err)
	}
	if res.Validated == nil {
		for _, d := range res.Diagnostics {
			n.t.Errorf("%s", d.AppendText(nil))
		}
		n.t.FailNow()
	}
	c, ds, err := n.compiler.Compile(n.t.Context(), compile.Input{Validated: res.Validated, Files: res.Files})
	if err != nil || len(ds) > 0 {
		n.t.Fatalf("compile: %v %v", err, ds)
	}
	if _, err := n.holder.Publish(c.Snapshot); err != nil {
		n.t.Fatal(err)
	}
	c.Activate()
	return c.Snapshot
}

// chatRequest is a request of the chat completions with the body and the header fields
// kv, by name and value.
func (n *modelNode) chatRequest(body string, kv ...string) *http.Request {
	r := httptest.NewRequestWithContext(n.t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(kv); i += 2 {
		r.Header.Set(kv[i], kv[i+1])
	}
	return r
}

// asking is a body of the chat completions for model, with more members.
func asking(model, more string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"Say hello."}]` + member(more) + `}`
}

// TestAllowedRegions covers data residency from the Region of a Node to its answer
// (docs/architecture/06-ai-llm-gateway.md "Data residency routing"): a model with
// allowedRegions is served on a Node in one of them, and refused with 403 RZ-AI-015,
// before a provider hears of the request, on a Node elsewhere or without a Region. One
// without the list is served on all of them.
func TestAllowedRegions(t *testing.T) {
	for _, tt := range []struct {
		name, region string
		served       bool
	}{
		{"a Region of the list", "eu-west-1", true},
		{"another Region", "us-east-1", false},
		{"no Region", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newModelNode(t, tt.region)
			acme := n.provider("acme", v1alpha1.AIDialectOpenAI, "region: eu-west-1")
			n.serve(
				aiModel("bound", "allowedRegions: [eu-central-1, eu-west-1]", "acme"), aiModel("free", "", "acme"),
				aiUpstream(v1alpha1.AISurfaceOpenAI, "", "bound", "free"), aiRoute(""),
			)
			if res := n.do(n.chatRequest(asking("free", ""))); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Hello") {
				t.Errorf("a model for all Regions: %d %s, want the answer of the provider", res.Code, res.Body)
			}
			res := n.do(n.chatRequest(asking("bound", "")))
			records := n.alog.Records()
			rec, calls := records[len(records)-1], len(acme.Calls())
			if tt.served {
				if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "Hello") || calls != 2 || rec.Code != "" {
					t.Errorf("a model for this Region: %d %s with %d calls and the record %q, want the answer of the provider", res.Code, res.Body, calls, rec.Code)
				}
				return
			}
			if wantProblem(t, res, http.StatusForbidden, "RZ-AI-015"); calls != 1 || rec.Code != "RZ-AI-015" || rec.Status != http.StatusForbidden {
				t.Errorf("a model for other Regions has reached the provider: %d calls, the record %d %q", calls, rec.Status, rec.Code)
			}
		})
	}
}

// judge is a Policy that asks a provider about the prompt itself, in onRequestBody, and
// keeps what its request has cost by onLog.
type judge struct {
	ask     func(ctx context.Context, x filter.Exchange) filter.Result
	records []usage.Record
}

// Handle implements filter.Filter.
func (j *judge) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	if p == phase.OnRequestBody {
		return j.ask(ctx, x)
	}
	return filter.Next()
}

// Finish implements filter.Finisher.
func (j *judge) Finish(_ context.Context, x filter.Exchange) { j.records = modelcall.Of(x).Records() }

// TestCallsOfPolicies: a Policy of an AI Route asks an AIProvider for a moderation and
// for embeddings, with the credential of that account and beside the attempts of the
// request, which take nothing of it. What it waits is no time that the gateway adds.
func TestCallsOfPolicies(t *testing.T) {
	n := newModelNode(t, "")
	n.provider("acme", v1alpha1.AIDialectOpenAI, "")
	side := n.provider("side", v1alpha1.AIDialectOpenAI, `pricing: {currency: USD, version: "7", models: [{model: embedder, inputPerMillionTokens: "2", outputPerMillionTokens: "0"}]}`)
	for _, op := range []mockai.Operation{mockai.Moderate, mockai.Embed} {
		gate := mockai.NewGate()
		if err := side.SetAnswer(op, mockai.Answer{Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}}); err != nil {
			t.Fatal(err)
		}
		go func() {
			if gate.Wait(t.Context(), 1) == nil {
				n.clk.Advance(20 * time.Millisecond)
			}
			gate.Open()
		}()
	}
	policy := &judge{ask: func(ctx context.Context, x filter.Exchange) filter.Result {
		calls := modelcall.Of(x)
		request, err := calls.One().Request(ctx, x)
		if err != nil {
			return filter.Undecided("", err)
		}
		texts := func(yield func([]byte) bool) {
			for text := range request.Texts().All() {
				if !yield(text.Bytes()) {
					return
				}
			}
		}
		if flagged, err := calls.Moderate(ctx, x, modelcall.Moderation{Provider: "side", Model: "omni", Timeout: 2 * time.Second, Texts: texts}); flagged || err != nil {
			t.Errorf("Moderate = %t, %v, want no objection", flagged, err)
		}
		vectors, err := calls.Embed(ctx, x, modelcall.Embedding{Provider: "side", Model: "embedder", Dimensions: 8, Timeout: 2 * time.Second, Texts: []string{"Say hello."}})
		if len(vectors) != 1 || err != nil {
			t.Errorf("Embed = %v, %v, want one vector", vectors, err)
		}
		return filter.Next()
	}}
	n.scripts["guard"] = policy
	n.serve(
		aiModel("chat", "", "acme"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "chat"), aiRoute("", "guard"),
		document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: omni, moderation: {provider: side, model: omni}}]}}"),
	)
	if res := n.do(n.chatRequest(asking("chat", ""))); res.Code != http.StatusOK {
		t.Fatalf("%d %s, want the answer of the provider", res.Code, res.Body)
	}
	if calls := side.Calls(); len(calls) != 2 || calls[0].URI != "/v1/moderations" || calls[1].URI != "/v1/embeddings" || calls[0].Header.Get("Traceparent") != "" {
		t.Errorf("the account of the Policy has got %+v, want one moderation and one call for embeddings", calls)
	}
	if got := n.record(); got.Duration != 40*time.Millisecond || got.GatewayDuration != 0 {
		t.Errorf("the request took %v, of which the gateway has added %v, want 40ms and nothing", got.Duration, got.GatewayDuration)
	}
	if len(policy.records) != 3 || policy.records[0].AIModel != "chat" || len(policy.records[0].Attempts) != 1 || policy.records[0].Attempts[0].Provider != "acme" {
		t.Fatalf("the records are %+v, want that of the call and two beside it", policy.records)
	}
	for i, want := range []usage.Attempt{
		{Provider: "side", Model: "omni", Settlement: usage.SettlementReported},
		{Provider: "side", Model: "embedder", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 2}, Currency: "USD", PricingVersion: "7"},
	} {
		got := policy.records[i+1]
		want.Cost = got.Attempts[0].Cost
		if len(got.Attempts) != 1 || got.Attempts[0] != want || (got.Attempts[0].Cost == price.Cost{}) != (i == 0) {
			t.Errorf("the record %d is %+v, want %+v", i+1, got, want)
		}
	}
}
