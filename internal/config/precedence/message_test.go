// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package precedence

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/hub"
	"github.com/ravindu-rev/ruralz/internal/config/registry"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The chain of a Route with match.topic (docs/architecture/07-multi-protocol.md
// "Routes of an event source" and "MQTT listeners"). FuzzPrecedenceInvariants
// compares it with the reference model; these tests pin what each rule says.

// Why a message cannot run a Policy, as its finding says after the Policy.
const (
	noCredential  = "needs the credential of a client, which no message of an event source has"
	signedInBy    = `needs a credential in the request, and the device of a message has signed in by Policy "token" when it connected`
	signedInAny   = "needs a credential in the request, and a device signs in when it connects, by no Policy that all listeners of the Route name"
	noConsumer    = "needs the Consumer of a request, which no message of an event source has"
	noAddress     = "needs the address of a client, which no message of an event source has"
	noBrowser     = "answers browsers, and no message comes from one"
	noMCP         = "answers MCP clients, and no message comes from one"
	noStore       = "needs a response to cache, and nobody gets the answer to a message"
	responsesOnly = "runs for responses alone, and nobody gets the answer to a message"
)

// TestAuthSlot holds the slot that the rule on messages names to the one that the
// registry gives the Policies that sign in a client, and no other type.
func TestAuthSlot(t *testing.T) {
	for _, e := range registry.New().Entries() {
		signsIn := slices.Contains([]v1alpha1.PolicyType{
			v1alpha1.PolicyTypeAuthJWT, v1alpha1.PolicyTypeAuthAPIKey, v1alpha1.PolicyTypeAuthBasic, v1alpha1.PolicyTypeAuthMTLS,
		}, e.Type)
		if (e.Slot == authSlot) != signsIn {
			t.Errorf("%s has slot %q, and the rule on messages names %q", e.Type, e.Slot, authSlot)
		}
	}
}

// TestMessagesRunPolicies covers every Policy type that a Gateway or a Route may
// attach on a Route that takes the messages of an event source, and on one that takes
// those of devices: which of them no message can run is RZ-CFG-064, at its
// PolicyRef when the Route attaches it and at spec.excludePolicies when it
// inherits it, and the message says what a message does not have. A Policy that
// reads the requests of one protocol joins neither as the Gateway's. A new type needs a row.
func TestMessagesRunPolicies(t *testing.T) {
	type needs struct{ events, devices string }
	all := func(s string) needs { return needs{s, s} }
	reads := func(p string) needs {
		return all(map[string]string{
			"ai":      "reads ai requests, but the Route has no ai Upstream",
			"graphql": "reads graphql requests, but the Route has no graphql Upstream and no supergraph",
		}[p])
	}
	rows := map[v1alpha1.PolicyType]struct {
		needs
		cfg  any
		mods []func(*v1alpha1.PolicySpec)
		// own is set for a type whose Gateway Policies never join the Route.
		own bool
	}{
		v1alpha1.PolicyTypeAuthJWT:              {needs: needs{noCredential, signedInBy}},
		v1alpha1.PolicyTypeAuthAPIKey:           {needs: needs{noCredential, signedInBy}},
		v1alpha1.PolicyTypeAuthBasic:            {needs: needs{noCredential, signedInBy}},
		v1alpha1.PolicyTypeAuthMTLS:             {needs: needs{noCredential, signedInBy}},
		v1alpha1.PolicyTypeAuthJWTSign:          {needs: all(responsesOnly)},
		v1alpha1.PolicyTypeAuthzCEL:             {cfg: authzCfg("request.body.ok")},
		v1alpha1.PolicyTypeAuthzOPA:             {cfg: &v1alpha1.AuthzOPAConfig{}},
		v1alpha1.PolicyTypeAuthzCedar:           {cfg: &v1alpha1.AuthzCedarConfig{}},
		v1alpha1.PolicyTypeAuthzIP:              {needs: needs{events: noAddress}},
		v1alpha1.PolicyTypeAuthzGeoIP:           {needs: needs{events: noAddress}},
		v1alpha1.PolicyTypeRateLimit:            {},
		v1alpha1.PolicyTypeQuota:                {needs: needs{events: noConsumer}},
		v1alpha1.PolicyTypeValidationJSONSchema: {},
		v1alpha1.PolicyTypeValidationGraphQL:    {needs: reads("graphql"), own: true},
		v1alpha1.PolicyTypeCORS:                 {needs: all(noBrowser)},
		v1alpha1.PolicyTypeCache:                {needs: all(noStore)},
		v1alpha1.PolicyTypeHeaders:              {cfg: headersCfg(true, true)},
		v1alpha1.PolicyTypeTransformRequest:     {cfg: transformReqCfg("request.body")},
		v1alpha1.PolicyTypeTransformResponse:    {needs: all(responsesOnly), cfg: headerRespCfg("request.path")},
		v1alpha1.PolicyTypeAITokenBudget: {
			needs: reads("ai"), own: true,
			cfg: &v1alpha1.AITokenBudgetConfig{ConsumerQuota: "tokens"},
		},
		v1alpha1.PolicyTypeAISemanticCache: {needs: reads("ai"), own: true},
		v1alpha1.PolicyTypeAIGuardrail:     {needs: reads("ai"), own: true},
		v1alpha1.PolicyTypeAIMCP:           {needs: all(noMCP)},
		v1alpha1.PolicyTypePlugin:          {mods: []func(*v1alpha1.PolicySpec){pluginOf("pl", v1alpha1.FilterClassAuth)}},
	}
	for _, e := range registry.New().Entries() {
		if !e.Scopes.Has(phase.ScopeGateway) && !e.Scopes.Has(phase.ScopeRoute) {
			continue
		}
		row, ok := rows[e.Type]
		if !ok {
			t.Errorf("no row says whether a message runs a Policy of type %s", e.Type)
			continue
		}
		for _, tc := range []struct {
			name, field, prefix, hint string
			scope                     phase.Scope
			mods                      []func(*v1alpha1.PolicySpec)
		}{
			{"own", fieldPolicies, "", "", phase.ScopeRoute, nil},
			{"inherited", fieldExclude, "Gateway ", ` (name "x" in spec.excludePolicies)`, phase.ScopeGateway, nil},
			{
				"inherited and locked", fieldExclude, "Gateway ", ` ("x" has overridable: false, so no Route can exclude it)`,
				phase.ScopeGateway,
				[]func(*v1alpha1.PolicySpec){locked},
			},
		} {
			if !e.Scopes.Has(tc.scope) {
				continue
			}
			for from, need := range map[string]string{"events": row.events, "devices": row.devices} {
				t.Run(fmt.Sprintf("%s/%s/%s", e.Type, tc.name, from), func(t *testing.T) {
					chains, got := runFit(t, func(b *builder) {
						b.plugin("pl", v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog)
						b.policy("token", v1alpha1.PolicyTypeAuthJWT, nil)
						b.policy("x", e.Type, row.cfg, slices.Concat(row.mods, tc.mods)...)
						b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
						var gw, own []string
						if tc.scope == phase.ScopeGateway {
							gw = []string{"x"}
						} else {
							own = []string{"x"}
						}
						devices(b.gateway(gw...), "iot", "token")
						rt := messages(b.route("r", own, nil, []string{"web"}))
						if from == "events" {
							messages(rt, "orders")
						}
					})
					var want []string
					if need != "" && (!row.own || tc.scope == phase.ScopeRoute) {
						want = []string{fmt.Sprintf("RZ-CFG-064 Route/r spec.%s[name=x]: %sPolicy \"x\" (%s) %s%s", tc.field, tc.prefix, e.Type, need, tc.hint)}
					}
					if !slices.Equal(got, want) {
						t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
					}
					if c := chains["r"]; len(c.Client[phase.OnResponse])+len(c.Client[phase.OnChunk]) > 0 {
						t.Errorf("onResponse = %q, onChunk = %q, want none", names(c.Client[phase.OnResponse]), names(c.Client[phase.OnChunk]))
					}
				})
			}
		}
	}
}

// TestMessagesRunNoResponsePhase covers the chain of a Policy with response Phases
// beside others: a Route that takes messages has it in the others alone, as the
// Gateway's and as its own, while another Route has it in all, and the Policies of
// its Upstream, which run in their leg, keep every Phase.
func TestMessagesRunNoResponsePhase(t *testing.T) {
	chains, found := runFit(t, func(b *builder) {
		b.plugin("client", v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnRequestBody, v1alpha1.PhaseOnRoute, v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnChunk, v1alpha1.PhaseOnLog)
		b.plugin("leg", v1alpha1.PhaseOnUpstreamRequest, v1alpha1.PhaseOnUpstreamResponseHeaders, v1alpha1.PhaseOnUpstreamResponseBody, v1alpha1.PhaseOnChunk)
		b.policy("gw-fields", v1alpha1.PolicyTypeHeaders, headersCfg(true, true))
		b.policy("gw-plugin", v1alpha1.PolicyTypePlugin, nil, pluginOf("client", v1alpha1.FilterClassCustom))
		b.policy("own-fields", v1alpha1.PolicyTypeHeaders, headersCfg(true, true))
		b.policy("own-plugin", v1alpha1.PolicyTypePlugin, nil, pluginOf("client", v1alpha1.FilterClassCustom))
		b.policy("up-plugin", v1alpha1.PolicyTypePlugin, nil, pluginOf("leg", v1alpha1.FilterClassCustom))
		b.speaking(v1alpha1.UpstreamProtocolHTTP, "web", "up-plugin")
		b.gateway("gw-fields", "gw-plugin")
		own := []string{"own-fields", "own-plugin"}
		b.route("http", own, nil, []string{"web"})
		messages(b.route("devices", own, nil, []string{"web"}))
		messages(b.route("events", own, nil, []string{"web"}), "orders")
		// Without a Policy of its own in them, a Route shares the Phases of the
		// Gateway, which has the response ones.
		messages(b.route("shared", nil, nil, []string{"web"}))
		messages(b.route("excluding", nil, []string{"gw-fields"}, []string{"web"}))
	})
	if len(found) != 0 {
		t.Errorf("findings %q, want none", found)
	}
	plugins := []string{"gw-plugin", "own-plugin"}
	reversed := []string{"own-plugin", "gw-plugin"}
	before := map[phase.Phase][]string{
		phase.OnRequestHeaders: {"gw-fields", "own-fields", "gw-plugin", "own-plugin"}, phase.OnRequestBody: plugins, phase.OnRoute: plugins, phase.OnLog: plugins,
	}
	for route, want := range map[string]map[phase.Phase][]string{
		"http": {
			phase.OnRequestHeaders: before[phase.OnRequestHeaders], phase.OnRequestBody: plugins, phase.OnRoute: plugins, phase.OnLog: plugins,
			phase.OnResponse: {"own-plugin", "gw-plugin", "own-fields", "gw-fields"}, phase.OnChunk: reversed,
		},
		"devices": before, "events": before,
		"shared": {
			phase.OnRequestHeaders: {"gw-fields", "gw-plugin"}, phase.OnRequestBody: plugins[:1], phase.OnRoute: plugins[:1], phase.OnLog: plugins[:1],
		},
		"excluding": {
			phase.OnRequestHeaders: plugins[:1], phase.OnRequestBody: plugins[:1], phase.OnRoute: plugins[:1], phase.OnLog: plugins[:1],
		},
	} {
		c := chains[route]
		for p := range phase.Count {
			if got := names(c.Client[p]); !slices.Equal(got, want[p]) {
				t.Errorf("%s: %s = %q, want %q", route, p, got, want[p])
			}
		}
		for _, p := range []phase.Phase{phase.OnUpstreamRequest, phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnChunk} {
			if got := names(c.Legs[0].Phases[p]); !slices.Equal(got, []string{"up-plugin"}) {
				t.Errorf("%s: %s of the leg = %q, want up-plugin", route, p, got)
			}
		}
	}
}

// TestMessagesRunForResponsesAlone covers a Policy and a Plugin that do nothing but
// change an answer, which is a finding, beside those that do something else as
// well, or nothing at all.
func TestMessagesRunForResponsesAlone(t *testing.T) {
	plugin := func(phases ...v1alpha1.Phase) func(*builder) {
		return func(b *builder) {
			b.plugin("pl", phases...)
			b.policy("x", v1alpha1.PolicyTypePlugin, nil, pluginOf("pl", v1alpha1.FilterClassCustom))
		}
	}
	for _, tc := range []struct {
		name   string
		policy func(b *builder)
		want   string
	}{
		{"headers of the response", func(b *builder) { b.policy("x", v1alpha1.PolicyTypeHeaders, headersCfg(false, true)) }, "headers"},
		{"headers of both", func(b *builder) { b.policy("x", v1alpha1.PolicyTypeHeaders, headersCfg(true, true)) }, ""},
		{"headers of neither", func(b *builder) { b.policy("x", v1alpha1.PolicyTypeHeaders, headersCfg(false, false)) }, ""},
		{"transform.response", func(b *builder) {
			b.policy("x", v1alpha1.PolicyTypeTransformResponse, transformRespCfg())
		}, "transform.response"},
		{"onResponse", plugin(v1alpha1.PhaseOnResponse), "plugin"},
		{"onChunk", plugin(v1alpha1.PhaseOnChunk), "plugin"},
		{"onResponse and onChunk", plugin(v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnChunk), "plugin"},
		{"onResponse and onLog", plugin(v1alpha1.PhaseOnResponse, v1alpha1.PhaseOnLog), ""},
		{"onChunk and onRoute", plugin(v1alpha1.PhaseOnChunk, v1alpha1.PhaseOnRoute), ""},
		{"onLog", plugin(v1alpha1.PhaseOnLog), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got := runFit(t, func(b *builder) {
				tc.policy(b)
				b.gateway()
				messages(b.route("r", []string{"x"}, nil, nil), "orders")
				b.route("http", []string{"x"}, nil, nil)
			})
			var want []string
			if tc.want != "" {
				want = []string{fmt.Sprintf("RZ-CFG-064 Route/r spec.policies[name=x]: Policy \"x\" (%s) %s", tc.want, responsesOnly)}
			}
			if !slices.Equal(got, want) {
				t.Errorf("findings %q, want %q", got, want)
			}
		})
	}
}

// TestSignedInPolicy covers the slot auth on a Route that takes the messages of
// devices: the Policy by which the devices of every listener of the Route sign in is
// not in its chain, overridable or not, wherever it is attached, and any other
// in that slot is a finding, that Policy too where the listeners differ.
func TestSignedInPolicy(t *testing.T) {
	gone := func(policy string) hub.Removed {
		return hub.Removed{Policy: policy, Slot: authSlot, Reason: hub.SignedIn}
	}
	own := func(r hub.Removed) hub.Removed { r.Own = true; return r }
	finding := func(field, prefix, policy, needs, hint string) string {
		s := fmt.Sprintf("RZ-CFG-064 Route/r spec.%s[name=%s]: %sPolicy %q (auth.jwt) %s", field, policy, prefix, policy, needs)
		if hint != "" {
			s += " (" + hint + ")"
		}
		return s
	}
	for _, tc := range []struct {
		name string
		// listeners are the Policies that the listeners l0, l1 and so on name.
		listeners []string
		gateway   string
		route     func(b *builder) *v1alpha1.Route
		amend     func(b *builder, g *v1alpha1.Gateway)
		signs     []string // the auth Policies of onRequestHeaders
		removed   []hub.Removed
		want      []string
	}{
		{
			name: "the Gateway's", listeners: []string{"token"}, gateway: "token",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			removed: []hub.Removed{gone("token")},
		},
		{
			name: "the Gateway's, with overridable: false", listeners: []string{"token"}, gateway: "token",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			amend:   func(b *builder, _ *v1alpha1.Gateway) { amend(b, "token", locked) },
			removed: []hub.Removed{gone("token")},
		},
		{
			name: "the Route's", listeners: []string{"token"},
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", []string{"token"}, nil, nil) },
			removed: []hub.Removed{own(gone("token"))},
		},
		{
			name: "of both", listeners: []string{"token"}, gateway: "token",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", []string{"token"}, nil, nil) },
			removed: []hub.Removed{gone("token"), own(gone("token"))},
		},
		{
			name: "the Route's instead of the Gateway's", listeners: []string{"token"}, gateway: "browser",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", []string{"token"}, nil, nil) },
			removed: []hub.Removed{{Policy: "browser", Slot: authSlot, By: "token", Reason: hub.Replaced}, own(gone("token"))},
		},
		{
			name: "excluded", listeners: []string{"token"}, gateway: "token",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", nil, []string{"token"}, nil) },
			removed: []hub.Removed{{Policy: "token", Slot: authSlot, Reason: hub.Excluded}},
		},
		{
			name: "attached nowhere", listeners: []string{"token"},
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
		},
		{
			name: "another one inherited", listeners: []string{"token"}, gateway: "browser",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"browser"},
			want:  []string{finding(fieldExclude, "Gateway ", "browser", signedInBy, `name "browser" in spec.excludePolicies`)},
		},
		{
			name: "another one inherited and excluded", listeners: []string{"token"}, gateway: "browser",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", nil, []string{"browser"}, nil) },
			removed: []hub.Removed{{Policy: "browser", Slot: authSlot, Reason: hub.Excluded}},
		},
		{
			name: "another one that no Route can replace", listeners: []string{"token"}, gateway: "browser",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", []string{"token"}, nil, nil) },
			amend: func(b *builder, _ *v1alpha1.Gateway) { amend(b, "browser", locked) },
			signs: []string{"browser"},
			want: []string{
				`RZ-CFG-019 Route/r spec.policies[name=token]: cannot replace Gateway Policy "browser" in slot "auth": it has overridable: false`,
				finding(fieldExclude, "Gateway ", "browser", signedInBy, `"browser" has overridable: false, so no Route can exclude it`),
			},
		},
		{
			name: "another one beside the Gateway's", listeners: []string{"token"}, gateway: "token",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", []string{"browser"}, nil, nil) },
			signs:   []string{"browser"},
			removed: []hub.Removed{gone("token")},
			want:    []string{finding(fieldPolicies, "", "browser", signedInBy, "")},
		},
		{
			name: "every listener names it", listeners: []string{"token", "token"}, gateway: "token",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			removed: []hub.Removed{gone("token")},
		},
		{
			name: "listeners that differ", listeners: []string{"token", "browser"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", signedInAny, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "the last listener names none", listeners: []string{"token", ""}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", signedInAny, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "the first listener names none", listeners: []string{"", "token"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", signedInAny, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "the listeners of the Route alone", listeners: []string{"browser", "token", "token"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route {
				rt := b.route("r", nil, nil, nil)
				rt.Spec.Listeners = []string{"l1", "l2"}
				return rt
			},
			removed: []hub.Removed{gone("token")},
		},
		{
			name: "listeners of the Route that differ", listeners: []string{"token", "token", "browser"},
			route: func(b *builder) *v1alpha1.Route {
				rt := b.route("r", []string{"token"}, nil, nil)
				rt.Spec.Listeners = []string{"l1", "l2"}
				return rt
			},
			signs: []string{"token"},
			want:  []string{finding(fieldPolicies, "", "token", signedInAny, "")},
		},
		{
			name: "a listener of requests and one that is not there beside it", listeners: []string{"token"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route {
				rt := b.route("r", nil, nil, nil)
				rt.Spec.Listeners = []string{"ghost", "l0", "web"}
				return rt
			},
			amend: func(_ *builder, g *v1alpha1.Gateway) {
				g.Spec.Listeners = append(g.Spec.Listeners, v1alpha1.Listener{Name: "web", Protocol: v1alpha1.ListenerProtocolHTTPS})
			},
			removed: []hub.Removed{gone("token")},
		},
		{
			name: "mqtts beside mqtt", listeners: []string{"token", "token"}, gateway: "token",
			route:   func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			amend:   func(_ *builder, g *v1alpha1.Gateway) { g.Spec.Listeners[1].Protocol = v1alpha1.ListenerProtocolMQTTS },
			removed: []hub.Removed{gone("token")},
		},
		{
			name: "a name too long for any Policy", listeners: []string{strings.Repeat("t", 64)}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", signedInAny, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "no listener of devices", gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", signedInAny, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "an event source beside the listener", listeners: []string{"token"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return messages(b.route("r", nil, nil, nil), "orders") },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", noCredential, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "an event source and a listener that the Route names", listeners: []string{"token"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route {
				rt := messages(b.route("r", nil, nil, nil), "orders")
				rt.Spec.Listeners = []string{"l0"}
				return rt
			},
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", noCredential, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "an event source, and the Policy is the Route's", listeners: []string{"token"},
			route: func(b *builder) *v1alpha1.Route { return messages(b.route("r", []string{"token"}, nil, nil), "orders") },
			signs: []string{"token"},
			want:  []string{finding(fieldPolicies, "", "token", noCredential, "")},
		},
		{
			name: "a listener that names a Policy of another type", listeners: []string{"token", "access"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", signedInAny, `name "token" in spec.excludePolicies`)},
		},
		{
			name: "a listener that names no Policy there is", listeners: []string{"token", "ghost"}, gateway: "token",
			route: func(b *builder) *v1alpha1.Route { return b.route("r", nil, nil, nil) },
			signs: []string{"token"},
			want:  []string{finding(fieldExclude, "Gateway ", "token", signedInAny, `name "token" in spec.excludePolicies`)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chains, got := runFit(t, func(b *builder) {
				b.policy("token", v1alpha1.PolicyTypeAuthJWT, nil)
				b.policy("browser", v1alpha1.PolicyTypeAuthJWT, nil)
				b.policy("access", v1alpha1.PolicyTypeAuthzCEL, authzCfg("source.ip != \"\""))
				var policies []string
				if tc.gateway != "" {
					policies = []string{tc.gateway}
				}
				g := b.gateway(policies...)
				for i, p := range tc.listeners {
					devices(g, fmt.Sprintf("l%d", i), p)
				}
				rt := tc.route(b)
				messages(rt, rt.Spec.EventSources...)
				b.route("http", nil, nil, nil)
				if tc.amend != nil {
					tc.amend(b, g)
				}
			})
			if !slices.Equal(got, tc.want) {
				t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
			c := chains["r"]
			if got := names(c.Client[phase.OnRequestHeaders]); !slices.Equal(got, tc.signs) && len(got)+len(tc.signs) > 0 {
				t.Errorf("onRequestHeaders = %q, want %q", got, tc.signs)
			}
			if !slices.Equal(c.Removed, tc.removed) {
				t.Errorf("Removed = %+v, want %+v", c.Removed, tc.removed)
			}
			// An HTTP request has no connection that signed in.
			if got := names(chains["http"].Client[phase.OnRequestHeaders]); tc.gateway != "" && !slices.Equal(got, []string{tc.gateway}) {
				t.Errorf("onRequestHeaders of an HTTP Route = %q, want %s", got, tc.gateway)
			}
		})
	}
}

// TestOnlyASignInIsLeftOut covers a Policy of each type that mqtt.authentication names and the
// Gateway or the Route attaches, overridable or not. One of the four types that take the credential of a
// client has signed the devices in, so it is not in the chain of a Route that takes their messages. One
// of any other type has decided on nothing when the device connected: it stays in every Phase in which
// it runs while the listener names another Policy, an authz.* one above all, or what it forbids would pass.
func TestOnlyASignInIsLeftOut(t *testing.T) {
	signIns := []v1alpha1.PolicyType{v1alpha1.PolicyTypeAuthJWT, v1alpha1.PolicyTypeAuthAPIKey, v1alpha1.PolicyTypeAuthBasic, v1alpha1.PolicyTypeAuthMTLS}
	configs := map[v1alpha1.PolicyType]any{
		v1alpha1.PolicyTypeAuthzCEL: authzCfg("request.body.ok"), v1alpha1.PolicyTypeHeaders: headersCfg(true, true),
		v1alpha1.PolicyTypeTransformRequest: transformReqCfg("request.body"),
	}
	authz := 0
	for _, e := range registry.New().Entries() {
		for _, scope := range []phase.Scope{phase.ScopeGateway, phase.ScopeRoute} {
			if !e.Scopes.Has(scope) {
				continue
			}
			for _, overridable := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/overridable=%t", e.Type, scope, overridable), func(t *testing.T) {
					// chain returns that of a Route on the one listener, whose authentication is name, and
					// that of a Route for requests.
					chain := func(name string) (topic, requests *hub.Chain) {
						chains, _ := runFit(t, func(b *builder) {
							b.plugin("pl", v1alpha1.PhaseOnRequestHeaders, v1alpha1.PhaseOnLog)
							b.policy("token", v1alpha1.PolicyTypeAuthJWT, nil)
							var mods []func(*v1alpha1.PolicySpec)
							if !overridable {
								mods = append(mods, locked)
							}
							if e.Type == v1alpha1.PolicyTypePlugin {
								mods = append(mods, pluginOf("pl", v1alpha1.FilterClassAuth))
							}
							b.policy("x", e.Type, configs[e.Type], mods...)
							var gw, own []string
							if scope == phase.ScopeGateway {
								gw = []string{"x"}
							} else {
								own = []string{"x"}
							}
							b.speaking(v1alpha1.UpstreamProtocolHTTP, "web")
							devices(b.gateway(gw...), "iot", name)
							messages(b.route("r", own, nil, []string{"web"}))
							b.route("http", own, nil, []string{"web"})
						})
						return chains["r"], chains["http"]
					}
					named, requests := chain("x")
					other, before := chain("token")
					signsIn := slices.Contains(signIns, e.Type)
					for p := range phase.Count {
						want := names(other.Client[p])
						if signsIn {
							want = nil
						}
						if got := names(named.Client[p]); !slices.Equal(got, want) {
							t.Errorf("%s = %q, want %q", p, got, want)
						}
						if got, want := names(requests.Client[p]), names(before.Client[p]); !slices.Equal(got, want) {
							t.Errorf("%s of a request = %q, want %q", p, got, want)
						}
					}
					if gone := slices.ContainsFunc(named.Removed, func(r hub.Removed) bool { return r.Reason == hub.SignedIn }); gone != signsIn {
						t.Errorf("Removed = %+v, signed in %t", named.Removed, signsIn)
					}
					if e.Class == phase.ClassAuthz {
						authz++
						if len(named.Client[phase.OnRequestHeaders])+len(named.Client[phase.OnRequestBody]) == 0 {
							t.Error("the Policy runs in no Phase of the request")
						}
					}
				})
			}
		}
	}
	if authz == 0 {
		t.Error("no authz.* type was tried")
	}
}

// TestNoCacheGuardrailForMessages covers a cache Policy beside one that a cache hit
// would skip: on a Route that takes messages it is one finding, that no
// message has a cache, and not RZ-CFG-038 as well.
func TestNoCacheGuardrailForMessages(t *testing.T) {
	_, got := runFit(t, func(b *builder) {
		b.policy("cache", v1alpha1.PolicyTypeCache, nil)
		b.policy("check", v1alpha1.PolicyTypeAuthzCEL, authzCfg("request.body.ok"))
		b.gateway("check")
		messages(b.route("r", []string{"cache"}, nil, nil), "orders")
	})
	if want := []string{`RZ-CFG-064 Route/r spec.policies[name=cache]: Policy "cache" (cache) ` + noStore}; !slices.Equal(got, want) {
		t.Errorf("findings %q, want %q", got, want)
	}
}

// TestMessagePolicyLocations covers where the findings on a Route that takes
// messages point: its own Policy at the PolicyRef, an inherited one at the
// Route's spec.excludePolicies, with the PolicyRef of the Gateway as the related
// location.
func TestMessagePolicyLocations(t *testing.T) {
	b := newBuilder()
	b.policy("limit", v1alpha1.PolicyTypeRateLimit, nil)
	b.policy("browsers", v1alpha1.PolicyTypeCORS, nil)
	b.policy("cache", v1alpha1.PolicyTypeCache, nil)
	b.gateway("limit", "browsers")
	messages(b.route("r", []string{"cache"}, []string{"ghost"}, nil), "orders")
	files := positionAll(b.bundle())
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
		"route/r.yaml:10:7 RZ-CFG-064 spec.policies[name=cache]",
		"route/r.yaml:999:5 RZ-CFG-064 spec.excludePolicies[name=browsers] (attached at gateway/edge.yaml:11:7)",
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
