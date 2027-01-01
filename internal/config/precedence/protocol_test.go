// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package precedence

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/diag"
	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/config/tree"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The protocol rules of docs/architecture/07-multi-protocol.md "Validation
// rules" and of docs/architecture/06-ai-llm-gateway.md "Several models in
// one Route", and the one of foundation pack section 8.12 on the Gateway
// Policies that read one protocol. FuzzPrecedenceInvariants compares them
// with a reference model; these tests pin what each says.

// fitText renders a finding without its location: code, resource, path and
// message, then the hint in parentheses.
func fitText(d diag.Diagnostic) string {
	s := fmt.Sprintf("%s %s/%s %s: %s", d.Code, d.Resource.Kind, d.Resource.Name, d.Path, d.Message)
	if d.Hint != "" {
		s += " (" + d.Hint + ")"
	}
	return s
}

// runFit runs stage I with every test oracle over the Bundle build makes.
func runFit(t *testing.T, build func(b *builder)) (map[string]*hub.Chain, []string) {
	t.Helper()
	b := newBuilder()
	build(b)
	chains, ds, err := mustNew(t, nil, oracles()).Run(t.Context(), b.bundle(), nil, 1)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var out []string
	for _, d := range ds {
		if d.Severity != diag.SeverityError {
			t.Errorf("%s has severity %v", fitText(d), d.Severity)
		}
		out = append(out, fitText(d))
	}
	return chains, out
}

// grpcCalls makes rt match every method of a service.
func grpcCalls(rt *v1alpha1.Route) {
	rt.Spec.Match.GRPC = &v1alpha1.GRPCMatch{Service: "shop.Orders"}
}

// composed gives rt a composition of mode that calls each of upstreams.
func composed(rt *v1alpha1.Route, mode v1alpha1.CompositionMode, upstreams ...string) *v1alpha1.Route {
	rt.Spec.Composition = &v1alpha1.Composition{Mode: mode}
	for i, u := range upstreams {
		rt.Spec.Composition.Steps = append(rt.Spec.Composition.Steps, v1alpha1.CompositionStep{Name: fmt.Sprintf("s%d", i), Upstream: u})
	}
	return rt
}

// federated gives rt a supergraph with one subgraph per Upstream.
func federated(rt *v1alpha1.Route, upstreams ...string) {
	rt.Spec.GraphQL = &v1alpha1.RouteGraphQL{Supergraph: &v1alpha1.PinnedContent{File: "supergraph.graphql", Digest: "sha256:0"}}
	for _, u := range upstreams {
		rt.Spec.GraphQL.Subgraphs = append(rt.Spec.GraphQL.Subgraphs, v1alpha1.RouteSubgraph{Name: u, Upstream: u})
	}
}

// describe sets the descriptors of a grpc Upstream.
func describe(u *v1alpha1.Upstream, d *v1alpha1.PinnedContent) {
	u.Spec.GRPC = &v1alpha1.UpstreamGRPC{Descriptors: d}
}

// TestOneProtocolPolicies covers the Route Policies of a type that reads
// one protocol: they need a Route that serves it, through spec.upstreams, a
// composition step or a supergraph; an Upstream that does not resolve may
// be one that serves it, so nothing is reported beside it; and ai.mcp takes
// no part.
func TestOneProtocolPolicies(t *testing.T) {
	const (
		noAI      = "RZ-CFG-064 Route/r spec.policies[name=%s]: Policy %q (%s) reads ai requests, but the Route has no ai Upstream"
		noGraphQL = `RZ-CFG-064 Route/r spec.policies[name=gql]: Policy "gql" (validation.graphql) reads graphql requests, but the Route has no graphql Upstream and no supergraph`
	)
	ai := func(names ...string) []string {
		types := map[string]string{"budget": "ai.token-budget", "guard": "ai.guardrail", "sem": "ai.semantic-cache"}
		var out []string
		for _, n := range names {
			out = append(out, fmt.Sprintf(noAI, n, n, types[n]))
		}
		return out
	}
	all := []string{"budget", "gql", "guard", "sem"}
	for _, tc := range []struct {
		name  string
		route func(b *builder)
		want  []string
	}{
		{"http Upstream", func(b *builder) { b.route("r", all, nil, []string{"web"}) }, append(ai("budget"), noGraphQL, ai("guard")[0], ai("sem")[0])},
		{"no protocol authored", func(b *builder) { b.route("r", []string{"guard"}, nil, []string{"plain"}) }, ai("guard")},
		{"no Upstream", func(b *builder) { b.route("r", []string{"budget"}, nil, nil) }, ai("budget")},
		{"ai Upstream", func(b *builder) { b.route("r", all, nil, []string{"llm"}) }, []string{noGraphQL}},
		{"graphql Upstream", func(b *builder) { b.route("r", all, nil, []string{"api"}) }, ai("budget", "guard", "sem")},
		{"supergraph", func(b *builder) { federated(b.route("r", all, nil, nil), "api") }, ai("budget", "guard", "sem")},
		{"supergraph with an unresolved subgraph Upstream", func(b *builder) { federated(b.route("r", all, nil, nil), "ghost") }, ai("budget", "guard", "sem")},
		{"fixed operations without a supergraph", func(b *builder) {
			b.route("r", []string{"gql"}, nil, []string{"web"}).Spec.GraphQL = &v1alpha1.RouteGraphQL{Operation: &v1alpha1.GraphQLOperation{}}
		}, []string{noGraphQL}},
		{"a composition step to an ai Upstream", func(b *builder) {
			composed(b.route("r", []string{"budget"}, nil, nil), v1alpha1.CompositionModeAggregate, "web", "llm")
		}, nil},
		{"unresolved Upstream", func(b *builder) { b.route("r", all, nil, []string{"ghost"}) }, nil},
		{"unresolved Upstream of a step", func(b *builder) {
			composed(b.route("r", all, nil, nil), v1alpha1.CompositionModeSequential, "web", "ghost")
		}, nil},
		{"ai.mcp without Upstreams", func(b *builder) { b.route("r", []string{"mcp"}, nil, nil) }, nil},
		{"ai.mcp on a session, which stage H refuses", func(b *builder) { b.route("r", []string{"mcp"}, nil, []string{"ws"}) }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := runFit(t, func(b *builder) {
				b.policy("budget", v1alpha1.PolicyTypeAITokenBudget, nil)
				b.policy("guard", v1alpha1.PolicyTypeAIGuardrail, nil)
				b.policy("sem", v1alpha1.PolicyTypeAISemanticCache, nil)
				b.policy("gql", v1alpha1.PolicyTypeValidationGraphQL, nil)
				b.policy("mcp", v1alpha1.PolicyTypeAIMCP, nil)
				b.upstream("plain")
				b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
				b.speaking(v1alpha1.UpstreamProtocolAI, "llm")
				b.speaking(v1alpha1.UpstreamProtocolGraphQL, "api")
				b.speaking(v1alpha1.UpstreamProtocolWebSocket, "ws")
				tc.route(b)
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestGatewayPolicyJoins covers foundation pack section 8.12 rule 1 for the
// Gateway Policies of a type that reads one protocol: each joins only the
// Routes known to serve it, one with overridable: false included, and one
// that does not join is in Removed with that protocol, takes its slot from
// nobody, and is no finding.
func TestGatewayPolicyJoins(t *testing.T) {
	gone := func(names ...string) []hub.Removed {
		var out []hub.Removed
		for _, n := range names {
			r := hub.Removed{Policy: n, Slot: n, Protocol: v1alpha1.UpstreamProtocolAI, Reason: hub.NotServed}
			if n == "gql" {
				r.Slot, r.Protocol = "graphql", v1alpha1.UpstreamProtocolGraphQL
			}
			out = append(out, r)
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		route   func(b *builder)
		body    []string // onRequestBody of the client leg
		removed []hub.Removed
	}{
		{"http", func(b *builder) { b.route("r", nil, nil, []string{"web"}) }, []string{"xform"}, gone("gql", "budget", "guard")},
		{"no Upstream", func(b *builder) { b.route("r", nil, nil, nil) }, []string{"xform"}, gone("gql", "budget", "guard")},
		{"graphql", func(b *builder) { b.route("r", nil, nil, []string{"api"}) }, []string{"gql", "xform"}, gone("budget", "guard")},
		{"supergraph", func(b *builder) { federated(b.route("r", nil, nil, nil), "api") }, []string{"gql", "xform"}, gone("budget", "guard")},
		{"ai", func(b *builder) { b.route("r", nil, nil, []string{"llm"}) }, []string{"budget", "guard", "xform"}, gone("gql")},
		{"a composition step to an ai Upstream", func(b *builder) {
			composed(b.route("r", nil, []string{"guard2"}, nil), v1alpha1.CompositionModeAggregate, "web", "llm")
		}, []string{"budget", "guard", "xform"}, gone("gql")},
		{"unresolved", func(b *builder) { b.route("r", nil, nil, []string{"ghost"}) }, []string{"xform"}, gone("gql", "budget", "guard")},
		{"unresolved beside an ai step", func(b *builder) {
			composed(b.route("r", nil, nil, nil), v1alpha1.CompositionModeAggregate, "ghost", "llm")
		}, []string{"budget", "guard", "xform"}, gone("gql")},
		{
			"excluded instead", func(b *builder) { b.route("r", nil, []string{"budget"}, []string{"web"}) },
			[]string{"xform"},
			append([]hub.Removed{{Policy: "budget", Slot: "budget", Reason: hub.Excluded}}, gone("gql", "guard")...),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chains, found := runFit(t, func(b *builder) {
				b.policy("gql", v1alpha1.PolicyTypeValidationGraphQL, nil)
				b.policy("budget", v1alpha1.PolicyTypeAITokenBudget, nil)
				b.policy("guard", v1alpha1.PolicyTypeAIGuardrail, nil, locked)
				b.policy("xform", v1alpha1.PolicyTypeTransformRequest, headerReqCfg())
				b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
				b.speaking(v1alpha1.UpstreamProtocolAI, "llm")
				b.speaking(v1alpha1.UpstreamProtocolGraphQL, "api")
				b.gateway("xform", "gql", "budget", "guard")
				tc.route(b)
			})
			c := chains["r"]
			if got := names(c.Client[phase.OnRequestBody]); !slices.Equal(got, tc.body) {
				t.Errorf("onRequestBody = %q, want %q", got, tc.body)
			}
			if !slices.Equal(c.Removed, tc.removed) {
				t.Errorf("Removed = %+v, want %+v", c.Removed, tc.removed)
			}
			for _, f := range found {
				if !strings.HasPrefix(f, "RZ-CFG-005 ") { // the guardrail beside a composition
					t.Errorf("finding %s", f)
				}
			}
		})
	}

	// A Route Policy in the slot of a Gateway Policy that did not join
	// replaces nothing, and overridable: false does not protect that slot.
	chains, found := runFit(t, func(b *builder) {
		b.policy("gql", v1alpha1.PolicyTypeValidationGraphQL, nil, locked)
		b.policy("own", v1alpha1.PolicyTypeValidationJSONSchema, nil, slot("graphql"))
		b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
		b.gateway("gql")
		b.route("r", []string{"own"}, nil, []string{"web"})
	})
	c := chains["r"]
	if body := c.Client[phase.OnRequestBody]; len(body) != 1 || body[0].Policy != "own" || body[0].Replaces != "" {
		t.Errorf("onRequestBody = %+v, want own replacing nothing", body)
	}
	if !slices.Equal(c.Removed, gone("gql")) || len(found) != 0 {
		t.Errorf("Removed = %+v with findings %q, want gql not served and none", c.Removed, found)
	}
}

// streamPolicies adds one Policy per way to need, or not to need, what no
// stream has, and returns the names of those that need it on the client
// leg, and what each needs. A transform.request needs a body or none.
func streamPolicies(b *builder) (unfit []string, needs map[string]string) {
	for name, p := range map[string]v1alpha1.Phase{
		"pl-body": v1alpha1.PhaseOnRequestBody, "pl-head": v1alpha1.PhaseOnRequestHeaders, "pl-resp": v1alpha1.PhaseOnResponse,
		"pl-chunk": v1alpha1.PhaseOnChunk, "pl-up": v1alpha1.PhaseOnUpstreamResponseBody,
	} {
		b.plugin(name, p)
		b.policy("x-"+name, v1alpha1.PolicyTypePlugin, nil, pluginOf(name, v1alpha1.FilterClassCustom))
	}
	b.policy("cache", v1alpha1.PolicyTypeCache, nil)
	b.policy("schema", v1alpha1.PolicyTypeValidationJSONSchema, nil)
	b.policy("t-head", v1alpha1.PolicyTypeTransformRequest, headerReqCfg())
	b.policy("t-path", v1alpha1.PolicyTypeTransformRequest, &v1alpha1.TransformRequestConfig{
		Set:    []v1alpha1.TransformRequestSet{{Target: v1alpha1.TransformRequestTargetPath, ValueExpression: "'/v2' + request.path"}},
		Remove: []v1alpha1.TransformRequestRemove{{Target: v1alpha1.TransformRequestTargetQuery, Name: "token"}},
	})
	b.policy("t-req-body", v1alpha1.PolicyTypeTransformRequest, transformReqCfg("request.body"))
	b.policy("t-req-value", v1alpha1.PolicyTypeTransformRequest, &v1alpha1.TransformRequestConfig{Set: []v1alpha1.TransformRequestSet{
		{Target: v1alpha1.TransformRequestTargetQuery, Name: "id", ValueExpression: "request.body.id"},
	}})
	b.policy("authz-body", v1alpha1.PolicyTypeAuthzCEL, authzCfg("request.body.ok"))
	b.policy("authz-head", v1alpha1.PolicyTypeAuthzCEL, authzCfg("auth.ok"))
	b.policy("sign", v1alpha1.PolicyTypeAuthJWTSign, nil)
	b.policy("t-rhead", v1alpha1.PolicyTypeTransformResponse, headerRespCfg("auth.claims.sub"))
	b.policy("t-resp-body", v1alpha1.PolicyTypeTransformResponse, transformRespCfg("response.body"))
	b.policy("t-resp-value", v1alpha1.PolicyTypeTransformResponse, headerRespCfg("response.body.id"))
	when := func(src string) func(*v1alpha1.PolicySpec) { return func(p *v1alpha1.PolicySpec) { p.When = src } }
	b.policy("t-resp-when", v1alpha1.PolicyTypeTransformResponse, headerRespCfg("auth.claims.sub"), when("response.body.ok"))
	b.policy("t-resp-status", v1alpha1.PolicyTypeTransformResponse, headerRespCfg("auth.claims.sub"), when("response.status == 200"))
	b.policy("headers", v1alpha1.PolicyTypeHeaders, headersCfg(true, true))
	b.policy("cors", v1alpha1.PolicyTypeCORS, nil)
	b.policy("jwt", v1alpha1.PolicyTypeAuthJWT, nil)
	b.policy("limit", v1alpha1.PolicyTypeRateLimit, nil)
	b.policy("quota", v1alpha1.PolicyTypeQuota, nil)
	b.policy("sigv4", v1alpha1.PolicyTypeAuthUpstreamSigV4, nil)
	b.policy("sigv4-unsigned", v1alpha1.PolicyTypeAuthUpstreamSigV4, sigV4Cfg(v1alpha1.SigV4PayloadUnsigned))
	b.policy("oauth2", v1alpha1.PolicyTypeAuthUpstreamOAuth2, nil)
	const response, request, whole = "needs the whole response body", "needs onRequestBody", "needs the whole request body"
	needs = map[string]string{
		"authz-body": request, "cache": "needs a response to cache", "schema": request, "sign": response, "t-req-body": whole,
		"t-req-value": whole, "t-resp-body": response, "t-resp-value": response, "t-resp-when": response, "x-pl-body": request,
	}
	for name := range needs {
		unfit = append(unfit, name)
	}
	slices.Sort(unfit)
	return unfit, needs
}

// clientPolicies are the Policies of streamPolicies a Gateway or a Route
// may attach, less cache and sign for a Gateway.
func clientPolicies(gateway bool) []string {
	out := []string{
		"authz-body", "authz-head", "cors", "headers", "jwt", "limit", "quota", "t-head", "t-path", "t-req-body", "t-req-value", "t-rhead",
		"t-resp-body", "t-resp-status", "t-resp-value", "t-resp-when", "x-pl-body", "x-pl-chunk", "x-pl-head", "x-pl-resp",
	}
	if !gateway {
		out = append(out, "cache", "schema", "sign")
	}
	return out
}

// TestStreamPolicies covers the client leg of a stream, a session with a
// websocket Upstream or a gRPC call no descriptors prove unary: every
// Policy that caches or reads a body whole is RZ-CFG-064, at its PolicyRef
// when the Route attaches it and at spec.excludePolicies when it inherits
// it. No other Policy is, so a transform.request that sets the path, the
// query or header fields without the body runs on both.
func TestStreamPolicies(t *testing.T) {
	const (
		session  = `which a session with websocket Upstream "up" never has: its messages are chunks`
		plain    = `which a gRPC stream never has: Upstream "up" has no grpc.descriptors that prove every matched method unary`
		streamed = `which a gRPC stream never has: the grpc.descriptors of Upstream "up" do not prove every matched method unary`
	)
	types := map[string]string{
		"authz-body": "authz.cel", "cache": "cache", "schema": "validation.json-schema", "sign": "auth.jwt-sign",
		"t-req-body": "transform.request", "t-req-value": "transform.request",
		"t-resp-body": "transform.response", "t-resp-value": "transform.response", "t-resp-when": "transform.response", "x-pl-body": "plugin",
	}
	for _, tc := range []struct {
		name  string
		up    func(b *builder)
		grpc  bool
		why   string // "" when the Route carries no stream
		hint  string
		ghint string
	}{
		{"session", func(b *builder) { b.speaking(v1alpha1.UpstreamProtocolWebSocket, "up") }, false, session, "", "name %q in spec.excludePolicies"},
		{
			"gRPC without descriptors", func(b *builder) { b.speaking(v1alpha1.UpstreamProtocolGRPC, "up") }, true, plain,
			`set spec.grpc.descriptors on Upstream "up"`, `set spec.grpc.descriptors on Upstream "up", or name %q in spec.excludePolicies`,
		},
		{
			"gRPC with a streaming method", func(b *builder) { describe(b.speaking(v1alpha1.UpstreamProtocolGRPC, "up"), streamPin()) }, true, streamed,
			"", "name %q in spec.excludePolicies",
		},
		{"gRPC proven unary", func(b *builder) { describe(b.speaking(v1alpha1.UpstreamProtocolGRPC, "up"), unaryPin()) }, true, "", "", ""},
		{"gRPC with descriptors not at hand", func(b *builder) { describe(b.speaking(v1alpha1.UpstreamProtocolGRPC, "up"), imagePin()) }, true, "", "", ""},
		{"gRPC transcoded to an http Upstream", func(b *builder) { b.speaking(v1alpha1.UpstreamProtocolHTTP, "up") }, true, "", "", ""},
		{"JSON transcoded to a grpc Upstream", func(b *builder) { b.speaking(v1alpha1.UpstreamProtocolGRPC, "up") }, false, "", "", ""},
		{"http", func(b *builder) { b.speaking(v1alpha1.UpstreamProtocolHTTP, "up") }, false, "", "", ""},
	} {
		for _, inherited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/inherited=%v", tc.name, inherited), func(t *testing.T) {
				var want []string
				_, got := runFit(t, func(b *builder) {
					unfit, needs := streamPolicies(b)
					tc.up(b)
					attached := clientPolicies(inherited)
					var own []string
					if inherited {
						b.gateway(attached...)
					} else {
						own = attached
					}
					rt := b.route("r", own, nil, []string{"up"})
					if tc.grpc {
						grpcCalls(rt)
					}
					for _, name := range unfit {
						if tc.why == "" || !slices.Contains(attached, name) {
							continue
						}
						path, prefix, hint := fieldPolicies, "", tc.hint
						if inherited {
							path, prefix, hint = fieldExclude, "Gateway ", fmt.Sprintf(tc.ghint, name)
						}
						line := fmt.Sprintf("RZ-CFG-064 Route/r spec.%s[name=%s]: %sPolicy %q (%s) %s, %s", path, name, prefix, name, types[name], needs[name], tc.why)
						if hint != "" {
							line += " (" + hint + ")"
						}
						want = append(want, line)
					}
				})
				// cache beside a Policy that a hit would skip is RZ-CFG-038
				// on every protocol.
				got = slices.DeleteFunc(got, func(s string) bool { return strings.HasPrefix(s, "RZ-CFG-038 ") })
				if !slices.Equal(got, want) {
					t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			})
		}
	}
}

// TestStreamExclusion covers the two ways a Route is rid of an inherited
// Policy no stream can run, excluding and replacing it, and the hint where
// neither is open: overridable: false, whose exclusion is RZ-CFG-019 and
// leaves the Policy in the chain.
func TestStreamExclusion(t *testing.T) {
	base := func(b *builder, mods ...func(*v1alpha1.PolicySpec)) {
		b.policy("check", v1alpha1.PolicyTypeAuthzCEL, authzCfg("request.body.ok"), append(mods, slot("check"))...)
		b.policy("own", v1alpha1.PolicyTypeAuthzCEL, authzCfg("auth.ok"), slot("check"))
		b.speaking(v1alpha1.UpstreamProtocolWebSocket, "ws")
		b.gateway("check")
	}
	for _, tc := range []struct {
		name  string
		build func(b *builder)
		want  []string
	}{
		{"excluded", func(b *builder) { base(b); b.route("r", nil, []string{"check"}, []string{"ws"}) }, nil},
		{"replaced", func(b *builder) { base(b); b.route("r", []string{"own"}, nil, []string{"ws"}) }, nil},
		{"locked", func(b *builder) { base(b, locked); b.route("r", nil, []string{"check"}, []string{"ws"}) }, []string{
			"RZ-CFG-019 Route/r spec.excludePolicies[name=check]: cannot exclude a Policy with overridable: false",
			`RZ-CFG-064 Route/r spec.excludePolicies[name=check]: Gateway Policy "check" (authz.cel) needs onRequestBody, ` +
				`which a session with websocket Upstream "ws" never has: its messages are chunks ("check" has overridable: false, so no Route can exclude it)`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := runFit(t, tc.build)
			if !slices.Equal(got, tc.want) {
				t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// amend applies mods to the Policy name of b.
func amend(b *builder, name string, mods ...func(*v1alpha1.PolicySpec)) {
	for _, r := range b.rs {
		if p, ok := r.Object.(*v1alpha1.Policy); ok && r.Name == name {
			for _, mod := range mods {
				mod(&p.Spec)
			}
		}
	}
}

// brokerProtocols are the protocols of the Upstreams that take messages.
func brokerProtocols() []v1alpha1.UpstreamProtocol {
	return []v1alpha1.UpstreamProtocol{v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS, v1alpha1.UpstreamProtocolMQTT}
}

// TestMessagePolicies covers the client leg of a Route that publishes to a
// message broker: a Policy that caches or reads the response body whole is
// RZ-CFG-064, since the confirmation of a message has no body, at its
// PolicyRef when the Route attaches it and at spec.excludePolicies when it
// inherits it. The request has its body, so no Policy that reads that one is a
// finding, which on a stream it would be.
func TestMessagePolicies(t *testing.T) {
	const why = `which no message to Upstream "up" gets: its broker answers with a confirmation, which has no body`
	unfit := []string{"cache", "sign", "t-resp-body", "t-resp-value", "t-resp-when"}
	types := map[string]string{
		"cache": "cache", "sign": "auth.jwt-sign", "t-resp-body": "transform.response", "t-resp-value": "transform.response", "t-resp-when": "transform.response",
	}
	for _, protocol := range brokerProtocols() {
		for _, tc := range []struct {
			name, field, prefix, hint string
			inherited                 bool
			mods                      []func(*v1alpha1.PolicySpec)
		}{
			{"own", fieldPolicies, "", "", false, nil},
			{"inherited", fieldExclude, "Gateway ", " (name %q in spec.excludePolicies)", true, nil},
			{"inherited and locked", fieldExclude, "Gateway ", " (%q has overridable: false, so no Route can exclude it)", true, []func(*v1alpha1.PolicySpec){locked}},
		} {
			t.Run(string(protocol)+"/"+tc.name, func(t *testing.T) {
				attached := clientPolicies(tc.inherited)
				var want []string
				_, got := runFit(t, func(b *builder) {
					_, needs := streamPolicies(b)
					b.speaking(protocol, "up")
					for _, name := range attached {
						amend(b, name, tc.mods...)
					}
					if tc.inherited {
						b.gateway(attached...)
						b.route("r", nil, nil, []string{"up"})
					} else {
						b.route("r", attached, nil, []string{"up"})
					}
					for _, name := range unfit {
						if !slices.Contains(attached, name) {
							continue
						}
						line := fmt.Sprintf("RZ-CFG-064 Route/r spec.%s[name=%s]: %sPolicy %q (%s) %s, %s", tc.field, name, tc.prefix, name, types[name], needs[name], why)
						if tc.hint != "" {
							line += fmt.Sprintf(tc.hint, name)
						}
						want = append(want, line)
					}
				})
				// cache beside a Policy that a hit would skip is RZ-CFG-038
				// on every protocol.
				got = slices.DeleteFunc(got, func(s string) bool { return strings.HasPrefix(s, "RZ-CFG-038 ") })
				if !slices.Equal(got, want) {
					t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			})
		}
	}
}

// TestMessageRoutes covers which Routes publish: those that name an Upstream
// of a message broker in spec.upstreams. One that no longer inherits the
// Policy, by excluding or replacing it, has nothing to report; an Upstream
// that only a composition step or a subgraph names, which stage H refuses,
// makes no Route publish; and beside a websocket Upstream, which stage H
// refuses too, a Policy is one finding, not two.
func TestMessageRoutes(t *testing.T) {
	const answer = `"reply" (transform.response) needs the whole response body, which `
	const message = answer + `no message to Upstream "events" gets: its broker answers with a confirmation, which has no body`
	for _, tc := range []struct {
		name  string
		route func(b *builder)
		want  []string
	}{
		{"its own Upstream", func(b *builder) { b.route("r", nil, nil, []string{"events"}) }, []string{
			"RZ-CFG-064 Route/r spec.excludePolicies[name=reply]: Gateway Policy " + message + ` (name "reply" in spec.excludePolicies)`,
		}},
		{"the first of two", func(b *builder) { b.route("r", nil, nil, []string{"later", "events"}) }, []string{
			"RZ-CFG-064 Route/r spec.excludePolicies[name=reply]: Gateway Policy " + strings.Replace(message, "events", "later", 1) + ` (name "reply" in spec.excludePolicies)`,
		}},
		{"excluded", func(b *builder) { b.route("r", nil, []string{"reply"}, []string{"events"}) }, nil},
		{"replaced", func(b *builder) { b.route("r", []string{"fields"}, nil, []string{"events"}) }, nil},
		{"no Upstream of its own", func(b *builder) { b.route("r", nil, nil, nil) }, nil},
		{"an http Upstream", func(b *builder) { b.route("r", nil, nil, []string{"web"}) }, nil},
		{"an unresolved Upstream beside it", func(b *builder) { b.route("r", nil, nil, []string{"ghost", "events"}) }, []string{
			"RZ-CFG-064 Route/r spec.excludePolicies[name=reply]: Gateway Policy " + message + ` (name "reply" in spec.excludePolicies)`,
		}},
		{"a composition step", func(b *builder) {
			composed(b.route("r", nil, nil, nil), v1alpha1.CompositionModeSequential, "web", "events")
		}, nil},
		{"a subgraph", func(b *builder) { federated(b.route("r", nil, nil, nil), "events") }, nil},
		{"beside a websocket Upstream", func(b *builder) { b.route("r", nil, nil, []string{"events", "ws"}) }, []string{
			"RZ-CFG-064 Route/r spec.excludePolicies[name=reply]: Gateway Policy " + answer +
				`a session with websocket Upstream "ws" never has: its messages are chunks (name "reply" in spec.excludePolicies)`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := runFit(t, func(b *builder) {
				b.policy("reply", v1alpha1.PolicyTypeTransformResponse, transformRespCfg("response.body"), slot("reply"))
				b.policy("fields", v1alpha1.PolicyTypeTransformResponse, headerRespCfg("auth.claims.sub"), slot("reply"))
				b.speaking(v1alpha1.UpstreamProtocolKafka, "events")
				b.speaking(v1alpha1.UpstreamProtocolKafka, "later")
				b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
				b.speaking(v1alpha1.UpstreamProtocolWebSocket, "ws")
				b.gateway("reply")
				tc.route(b)
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestBrokerUpstreamPolicies covers the Policies of an Upstream of a message
// broker: every auth.upstream-* one, whatever it signs, and every one that
// runs in onUpstreamResponseBody are findings of its own list, once, whatever
// Routes reach it, and no other is: one that reads the request body computes
// what the message says, and a headers Policy sees the confirmation.
func TestBrokerUpstreamPolicies(t *testing.T) {
	const (
		signs = `signs HTTP requests, and Upstream "up" takes messages (set spec.messaging.credentials, with which a Node signs in to its brokers)`
		body  = `needs onUpstreamResponseBody, which no message to Upstream "up" gets: its broker answers with a confirmation, which has no body`
	)
	all := []string{"headers", "oauth2", "sigv4", "sigv4-unsigned", "t-head", "t-req-body", "t-resp-body", "t-rhead", "x-pl-chunk", "x-pl-up"}
	want := []string{
		`RZ-CFG-064 Upstream/up spec.policies[name=oauth2]: Policy "oauth2" (auth.upstream-oauth2) ` + signs,
		`RZ-CFG-064 Upstream/up spec.policies[name=sigv4-unsigned]: Policy "sigv4-unsigned" (auth.upstream-sigv4) ` + signs,
		`RZ-CFG-064 Upstream/up spec.policies[name=sigv4]: Policy "sigv4" (auth.upstream-sigv4) ` + signs,
		`RZ-CFG-064 Upstream/up spec.policies[name=t-resp-body]: Policy "t-resp-body" (transform.response) ` + body,
		`RZ-CFG-064 Upstream/up spec.policies[name=t-rhead]: Policy "t-rhead" (transform.response) ` + body,
		`RZ-CFG-064 Upstream/up spec.policies[name=x-pl-up]: Policy "x-pl-up" (plugin) ` + body,
	}
	for _, protocol := range brokerProtocols() {
		for _, routes := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/%d Routes", protocol, routes), func(t *testing.T) {
				_, got := runFit(t, func(b *builder) {
					streamPolicies(b)
					// In one slot they would be findings of their own.
					for _, name := range []string{"oauth2", "sigv4", "sigv4-unsigned"} {
						amend(b, name, slot(name))
					}
					b.speaking(protocol, "up", all...)
					for i := range routes {
						b.route(fmt.Sprintf("r%d", i), nil, nil, []string{"up"})
					}
				})
				if !slices.Equal(got, want) {
					t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
			})
		}
	}
}

// TestUpstreamPolicies covers the Policies of an Upstream that carries
// streams. Those of a websocket Upstream that read a body whole, or run in
// onUpstreamResponseBody as each transform.response there does, are
// findings of its own list, once, whatever Routes reach it, and one that
// signs its payload is none, since the body of an upgrade is empty. Where
// the clients share connections, so is one that runs in onChunk, which it
// may do on the Route and the Gateway. Those of a grpc Upstream are
// findings of each match.grpc Route whose calls are streams, at its entry
// for the Upstream, the signing one included.
func TestUpstreamPolicies(t *testing.T) {
	const session = `which a session with websocket Upstream "up" never has: its messages are chunks`
	const plain = `which a gRPC stream never has: Upstream "up" has no grpc.descriptors that prove every matched method unary`
	all := []string{"headers", "sigv4", "t-head", "t-req-body", "t-resp-body", "t-rhead", "x-pl-chunk", "x-pl-up"}
	needs := map[string]string{
		"sigv4": "(auth.upstream-sigv4) needs the whole request body", "t-req-body": "(transform.request) needs the whole request body",
		"t-resp-body": "(transform.response) needs onUpstreamResponseBody", "t-rhead": "(transform.response) needs onUpstreamResponseBody",
		"x-pl-up": "(plugin) needs onUpstreamResponseBody",
	}
	var sessions, shared, streams []string
	for _, name := range all {
		need, ok := needs[name]
		if name == "x-pl-chunk" {
			shared = append(shared, `RZ-CFG-064 Upstream/up spec.policies[name=x-pl-chunk]: Policy "x-pl-chunk" (plugin) needs onChunk, which runs for each client, `+
				`while the Policies of websocket Upstream "up" run once for the connection that its clients share (attach it to the Route or the Gateway, or set spec.websocket.mode: direct)`)
		}
		if !ok {
			continue
		}
		if name != "sigv4" {
			session := fmt.Sprintf("RZ-CFG-064 Upstream/up spec.policies[name=%s]: Policy %q %s, %s", name, name, need, session)
			sessions, shared = append(sessions, session), append(shared, session)
		}
		streams = append(streams, fmt.Sprintf(`RZ-CFG-064 Route/r spec.upstreams[name=up]: Upstream Policy %q %s, %s (set spec.grpc.descriptors on Upstream "up")`, name, need, plain))
	}
	for _, tc := range []struct {
		name  string
		build func(b *builder)
		want  []string
	}{
		{"websocket, no Route", func(b *builder) { b.speaking(v1alpha1.UpstreamProtocolWebSocket, "up", all...) }, sessions},
		{"websocket, two Routes", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolWebSocket, "up", all...)
			b.route("r", nil, nil, []string{"up"})
			b.route("s", nil, nil, []string{"up"})
		}, sessions},
		{"websocket, unsigned payload", func(b *builder) { b.speaking(v1alpha1.UpstreamProtocolWebSocket, "up", "sigv4-unsigned") }, nil},
		{"websocket with shared connections", func(b *builder) {
			sharing(b.speaking(v1alpha1.UpstreamProtocolWebSocket, "up", all...))
			b.route("r", nil, nil, []string{"up"})
		}, shared},
		{"websocket with shared connections, onChunk elsewhere", func(b *builder) {
			sharing(b.speaking(v1alpha1.UpstreamProtocolWebSocket, "up", "headers"))
			b.gateway("x-pl-chunk")
			b.route("r", nil, nil, []string{"up"})
			b.route("s", []string{"x-pl-chunk"}, []string{"x-pl-chunk"}, []string{"up"})
		}, nil},
		{"grpc on match.grpc", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolGRPC, "up", all...)
			grpcCalls(b.route("r", nil, nil, []string{"up"}))
		}, streams},
		{"grpc, unsigned payload", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolGRPC, "up", "sigv4-unsigned")
			grpcCalls(b.route("r", nil, nil, []string{"up"}))
		}, nil},
		{"grpc proven unary", func(b *builder) {
			describe(b.speaking(v1alpha1.UpstreamProtocolGRPC, "up", all...), unaryPin())
			grpcCalls(b.route("r", nil, nil, []string{"up"}))
		}, nil},
		{"grpc transcoded to, whose calls are unary", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolGRPC, "up", all...)
			b.route("r", nil, nil, []string{"up"})
			grpcCalls(b.route("other", nil, nil, []string{"web"}))
		}, nil},
		{"http", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolHTTP, "up", all...)
			grpcCalls(b.route("r", nil, nil, []string{"up"}))
		}, nil},
		// A second Upstream makes the calls streams, and its message says
		// so; only the Policies of grpc Upstreams run on them.
		{"grpc beside an undescribed one", func(b *builder) {
			describe(b.speaking(v1alpha1.UpstreamProtocolGRPC, "a", "t-req-body"), unaryPin())
			b.speaking(v1alpha1.UpstreamProtocolGRPC, "b")
			b.speaking(v1alpha1.UpstreamProtocolHTTP, "c", "t-req-body")
			grpcCalls(b.route("r", nil, nil, []string{"c", "b", "a"}))
		}, []string{`RZ-CFG-064 Route/r spec.upstreams[name=a]: Upstream Policy "t-req-body" (transform.request) needs the whole request body, ` +
			`which a gRPC stream never has: Upstream "b" has no grpc.descriptors that prove every matched method unary (set spec.grpc.descriptors on Upstream "b")`}},
		// Stage H refuses these; stage I reads no stream into them.
		{"websocket Upstream of a composition step", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolWebSocket, "up")
			composed(b.route("r", []string{"schema"}, nil, nil), v1alpha1.CompositionModeSequential, "up")
		}, nil},
		{"grpc Upstream of a composition step", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolGRPC, "up", all...)
			grpcCalls(composed(b.route("r", []string{"schema"}, nil, nil), v1alpha1.CompositionModeSequential, "up"))
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := runFit(t, func(b *builder) {
				streamPolicies(b)
				b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
				tc.build(b)
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestCompositionPolicies covers the ai.* Policies in the chain of a
// composition that calls an ai Upstream: only ai.token-budget may run
// there, and only in mode: aggregate, where every ai step runs. A
// composition that calls none has no ai request to read.
func TestCompositionPolicies(t *testing.T) {
	const (
		reads = `reads the one decoded request of its Route, and a composition sends one per ai step`
		once  = `reserves once for every ai step, but in mode: %s a when decides, after earlier answers, which steps run (a Token Budget needs mode: aggregate`
	)
	for _, tc := range []struct {
		name  string
		build func(b *builder)
		want  []string
	}{
		{"aggregate, own", func(b *builder) {
			composed(b.route("r", []string{"budget", "guard", "sem"}, nil, nil), v1alpha1.CompositionModeAggregate, "llm", "llm2")
		}, []string{
			`RZ-CFG-005 Route/r spec.policies[name=guard]: Policy "guard" (ai.guardrail) ` + reads,
			`RZ-CFG-005 Route/r spec.policies[name=sem]: Policy "sem" (ai.semantic-cache) ` + reads,
		}},
		{"sequential, own", func(b *builder) {
			composed(b.route("r", []string{"budget"}, nil, nil), v1alpha1.CompositionModeSequential, "web", "llm")
		}, []string{`RZ-CFG-005 Route/r spec.policies[name=budget]: Policy "budget" (ai.token-budget) ` + fmt.Sprintf(once, "sequential") + ")"}},
		{"conditional, own", func(b *builder) {
			composed(b.route("r", []string{"budget"}, nil, nil), v1alpha1.CompositionModeConditional, "web", "llm")
		}, []string{`RZ-CFG-005 Route/r spec.policies[name=budget]: Policy "budget" (ai.token-budget) ` + fmt.Sprintf(once, "conditional") + ")"}},
		{"aggregate, inherited", func(b *builder) {
			b.gateway("budget", "guard")
			composed(b.route("r", nil, nil, nil), v1alpha1.CompositionModeAggregate, "llm")
		}, []string{`RZ-CFG-005 Route/r spec.excludePolicies[name=guard]: Gateway Policy "guard" (ai.guardrail) ` + reads + ` (name "guard" in spec.excludePolicies)`}},
		{"sequential, inherited", func(b *builder) {
			b.gateway("budget")
			composed(b.route("r", nil, nil, nil), v1alpha1.CompositionModeSequential, "llm")
		}, []string{
			`RZ-CFG-005 Route/r spec.excludePolicies[name=budget]: Gateway Policy "budget" (ai.token-budget) ` + fmt.Sprintf(once, "sequential") +
				`, or name "budget" in spec.excludePolicies)`,
		}},
		{"inherited and excluded", func(b *builder) {
			b.gateway("budget", "guard")
			composed(b.route("r", nil, []string{"guard", "budget"}, nil), v1alpha1.CompositionModeSequential, "llm")
		}, nil},
		{"no ai step", func(b *builder) {
			b.gateway("budget", "guard")
			composed(b.route("r", nil, nil, nil), v1alpha1.CompositionModeSequential, "web")
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := runFit(t, func(b *builder) {
				b.policy("budget", v1alpha1.PolicyTypeAITokenBudget, nil)
				b.policy("guard", v1alpha1.PolicyTypeAIGuardrail, nil)
				b.policy("sem", v1alpha1.PolicyTypeAISemanticCache, nil)
				b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
				b.speaking(v1alpha1.UpstreamProtocolAI, "llm")
				b.speaking(v1alpha1.UpstreamProtocolAI, "llm2")
				tc.build(b)
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

// TestProtocolLocations covers where each protocol finding points: the
// PolicyRef of the Route, websocket or broker Upstream that attaches the
// Policy;
// for an inherited one the Route's spec.excludePolicies, or spec where the
// Route authors none; for one of a grpc Upstream the Route's entry for the
// Upstream; and for the last two, the PolicyRef as the related location.
func TestProtocolLocations(t *testing.T) {
	b := newBuilder()
	b.policy("other", v1alpha1.PolicyTypeRateLimit, nil)
	b.policy("t-gw", v1alpha1.PolicyTypeTransformRequest, transformReqCfg("request.body"))
	b.policy("t-own", v1alpha1.PolicyTypeTransformRequest, transformReqCfg("request.body"))
	b.policy("t-up", v1alpha1.PolicyTypeTransformRequest, transformReqCfg("request.body"))
	b.policy("t-reply", v1alpha1.PolicyTypeTransformResponse, transformRespCfg("response.body"))
	b.gateway("other", "t-gw")
	b.speaking(v1alpha1.UpstreamProtocolGRPC, "calls", "other-up", "t-up")
	b.speaking(v1alpha1.UpstreamProtocolWebSocket, "ws", "t-up")
	b.speaking(v1alpha1.UpstreamProtocolNATS, "events", "other-up", "t-up", "t-reply")
	b.route("chat", []string{"other-own", "t-own"}, nil, []string{"ws"})
	b.route("publish", []string{"t-own", "t-reply"}, nil, []string{"events"})
	grpcCalls(b.route("rpc", nil, []string{"other"}, []string{"a-missing", "calls"}))
	files := positionAll(b.bundle())
	// The Route chat authors no spec.excludePolicies.
	res, _ := b.bundle().Get(hub.ID{Kind: v1alpha1.KindRoute, Name: "chat"})
	spec := member(res.Tree, "spec").Value
	spec.Members = slices.DeleteFunc(spec.Members, func(m tree.Member) bool { return m.Key == fieldExclude })
	_, ds, err := mustNew(t, nil, oracles()).Run(t.Context(), b.bundle(), files, 2)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range ds {
		s := fmt.Sprintf("%s:%d:%d %s %s", d.File, d.Line, d.Column, d.Code, d.Path)
		for _, r := range d.Related {
			s += fmt.Sprintf(" (%s %s:%d:%d)", r.Message, r.File, r.Line, r.Column)
		}
		got = append(got, s)
	}
	want := []string{
		"route/chat.yaml:4:3 RZ-CFG-064 spec.excludePolicies[name=t-gw] (attached at gateway/edge.yaml:11:7)",
		"route/chat.yaml:11:7 RZ-CFG-064 spec.policies[name=t-own]",
		"route/publish.yaml:11:7 RZ-CFG-064 spec.policies[name=t-reply]",
		"route/rpc.yaml:999:5 RZ-CFG-064 spec.excludePolicies[name=t-gw] (attached at gateway/edge.yaml:11:7)",
		"route/rpc.yaml:2001:7 RZ-CFG-064 spec.upstreams[name=calls] (attached at upstream/calls.yaml:11:7)",
		"upstream/events.yaml:12:7 RZ-CFG-064 spec.policies[name=t-reply]",
		"upstream/ws.yaml:10:7 RZ-CFG-064 spec.policies[name=t-up]",
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// recordingOracle records what stage I asks a MethodOracle, and proves
// every method of the service shop.Unary unary.
type recordingOracle struct {
	mu    sync.Mutex
	asked []string
}

func (o *recordingOracle) Unary(b *hub.Bundle, d *v1alpha1.PinnedContent, service, method string) (unary, known bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.asked = append(o.asked, fmt.Sprintf("%d resources, %s %s/%s", len(b.Resources()), d.File, service, method))
	return service == "shop.Unary", true
}

// TestMethodOracle covers Options.Methods: it is asked once per match.grpc
// Route and grpc Upstream with descriptors, for the service and method the
// Route matches, its answer decides, and without one descriptors are never
// a finding, while their absence is.
func TestMethodOracle(t *testing.T) {
	b := newBuilder()
	b.policy("t", v1alpha1.PolicyTypeTransformRequest, transformReqCfg("request.body"))
	describe(b.speaking(v1alpha1.UpstreamProtocolGRPC, "described"), unaryPin())
	b.speaking(v1alpha1.UpstreamProtocolGRPC, "bare")
	b.route("unary", []string{"t"}, nil, []string{"described"}).Spec.Match.GRPC = &v1alpha1.GRPCMatch{Service: "shop.Unary", Method: "Get"}
	b.route("stream", []string{"t"}, nil, []string{"described"}).Spec.Match.GRPC = &v1alpha1.GRPCMatch{Service: "shop.Stream"}
	b.route("bare", []string{"t"}, nil, []string{"bare"}).Spec.Match.GRPC = &v1alpha1.GRPCMatch{Service: "shop.Unary"}
	b.route("rest", []string{"t"}, nil, []string{"described"})
	bundle := b.bundle()
	routes := func(ds diag.List) []string {
		var out []string
		for _, d := range ds {
			out = append(out, d.Resource.Name)
		}
		slices.Sort(out)
		return out
	}

	o := oracles()
	rec := &recordingOracle{}
	o.Methods = rec
	for _, workers := range []int{1, 4} {
		rec.asked = nil
		_, ds, err := mustNew(t, nil, o).Run(t.Context(), bundle, nil, workers)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := routes(ds), []string{"bare", "stream"}; !slices.Equal(got, want) {
			t.Errorf("workers %d: findings on %q, want %q", workers, got, want)
		}
		slices.Sort(rec.asked)
		if want := []string{"7 resources, unary.binpb shop.Stream/", "7 resources, unary.binpb shop.Unary/Get"}; !slices.Equal(rec.asked, want) {
			t.Errorf("workers %d: asked %q, want %q", workers, rec.asked, want)
		}
	}

	o.Methods = nil
	_, ds, err := mustNew(t, nil, o).Run(t.Context(), bundle, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := routes(ds), []string{"bare"}; !slices.Equal(got, want) {
		t.Errorf("without an oracle: findings on %q, want %q", got, want)
	}
}

// TestRefsNeeded covers Options.Refs: Resolve asks it only in a Bundle whose
// requests or responses may lack a body, which one with a websocket or broker
// Upstream or a match.grpc Route is, and fails without it there, at client and
// at Upstream scope alike, rather than guess whether a CEL field of a transform
// reads a body.
func TestRefsNeeded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(b *builder)
		asks  bool
	}{
		{"Route transform.response, a websocket Upstream", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolWebSocket, "ws")
			b.route("r", []string{"t-rhead"}, nil, nil)
		}, true},
		{"Route transform.request, a websocket Upstream", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolWebSocket, "ws")
			b.route("r", []string{"t-head"}, nil, []string{"ws"})
		}, true},
		{"Route transform.response, a kafka Upstream", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolKafka, "events")
			b.route("r", []string{"t-rhead"}, nil, []string{"events"})
		}, true},
		{"Gateway transform.response, a nats Upstream", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolNATS, "events")
			b.gateway("t-rhead")
		}, true},
		{"Route transform.response, an mqtt Upstream", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolMQTT, "events")
			b.route("r", []string{"t-rhead"}, nil, nil)
		}, true},
		{"Route transform.request, a match.grpc Route", func(b *builder) {
			b.upstream("up")
			grpcCalls(b.route("r", []string{"t-head"}, nil, []string{"up"}))
		}, true},
		{"Upstream transform.request, a match.grpc Route", func(b *builder) {
			b.upstream("up", "t-head")
			grpcCalls(b.route("r", nil, nil, nil))
		}, true},
		{"neither", func(b *builder) {
			b.speaking(v1alpha1.UpstreamProtocolGRPC, "up", "t-head")
			b.route("r", []string{"t-rhead"}, nil, []string{"up"})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBuilder()
			b.policy("t-head", v1alpha1.PolicyTypeTransformRequest, headerReqCfg())
			b.policy("t-rhead", v1alpha1.PolicyTypeTransformResponse, headerRespCfg("auth.claims.sub"))
			tc.build(b)
			o := oracles()
			o.Refs = nil
			chains, ds, err := mustNew(t, nil, o).Run(t.Context(), b.bundle(), nil, 2)
			if tc.asks {
				if !errors.Is(err, registry.ErrNoCELRefs) || !strings.HasPrefix(err.Error(), "precedence: Policy ") || chains != nil || ds != nil {
					t.Errorf("Run = %v, %v, %v; want ErrNoCELRefs and no result", chains, ds, err)
				}
			} else if err != nil || len(ds) != 0 {
				t.Errorf("Run = %v, %v; want no finding", ds, err)
			}
			if _, ds, err := mustNew(t, nil, oracles()).Run(t.Context(), b.bundle(), nil, 2); err != nil || len(ds) != 0 {
				t.Errorf("Run with Refs = %v, %v; want no finding", ds, err)
			}
		})
	}
}

// TestSubgraphLegs covers the legs of a supergraph Route: the Upstream of
// each subgraph in list order, once, with the Policies of the Upstream in
// its Phases; subgraphs without a supergraph, which stage H refuses, make
// none.
func TestSubgraphLegs(t *testing.T) {
	b := newBuilder()
	b.policy("h", v1alpha1.PolicyTypeHeaders, headersCfg(true, false))
	for _, u := range []string{"accounts", "orders", "reviews"} {
		b.speaking(v1alpha1.UpstreamProtocolGraphQL, u, "h")
	}
	federated(b.route("r", nil, nil, nil), "reviews", "ghost", "accounts", "reviews")
	bare := b.route("bare", nil, nil, []string{"orders"})
	bare.Spec.GraphQL = &v1alpha1.RouteGraphQL{Subgraphs: []v1alpha1.RouteSubgraph{{Name: "reviews", Upstream: "reviews"}}}
	chains, ds := resolve(t, b.bundle())
	if len(ds) != 0 {
		t.Fatalf("findings: %v", ds)
	}
	for route, want := range map[string][]string{"r": {"reviews", "accounts"}, "bare": {"orders"}} {
		var got []string
		for _, l := range chains[route].Legs {
			got = append(got, l.Upstream)
			if ps := names(l.Phases[phase.OnUpstreamRequest]); !slices.Equal(ps, []string{"h"}) {
				t.Errorf("%s leg %s onUpstreamRequest = %q", route, l.Upstream, ps)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s legs = %q, want %q", route, got, want)
		}
	}
}
