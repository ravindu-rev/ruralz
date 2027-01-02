// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cel

import (
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestResolveRefinesBySite checks each refinement a site applies to its
// place: the response of Policy.spec.when by first Phase, the bodies by
// gate, upstream by scope, ai by the Route's one ai Upstream and by the
// Phase that decodes its request, and the composition fields.
func TestResolveRefinesBySite(t *testing.T) {
	base := expr.VarsBase
	cases := []struct {
		name              string
		site              expr.Site
		vars              expr.Var
		reqBody, respBody bool
	}{
		{"match when", expr.Site{Place: expr.PlaceRouteMatchWhen}, expr.VarRequest | expr.VarSource | expr.VarNow | expr.VarRegion, false, false},
		{"when at a request Phase", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnRequestHeaders}, base, false, false},
		{"when of a body gate", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnRequestBody, GatesBody: true}, base, true, false},
		{"when at a response Phase", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnResponse, PolicyType: v1alpha1.PolicyTypeHeaders}, base | expr.VarResponse, false, false},
		{"when at onUpstreamResponseHeaders", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnUpstreamResponseHeaders}, base | expr.VarResponse, false, false},
		{"when of transform.response", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnResponse, PolicyType: v1alpha1.PolicyTypeTransformResponse}, base | expr.VarResponse, false, true},
		{"when of transform.response at a request Phase", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnRequestHeaders, PolicyType: v1alpha1.PolicyTypeTransformResponse}, base, false, false},
		// auth.jwt-sign gates the response body it signs into, so its when
		// may read it.
		{"when of auth.jwt-sign", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnResponse, PolicyType: v1alpha1.PolicyTypeAuthJWTSign, Scope: phase.ScopeRoute}, base | expr.VarResponse, false, true},
		// config.claims reads response, consumer and auth, the response body
		// included, and no other variable.
		{"auth.jwt-sign claims", expr.Site{Place: expr.PlaceJWTSignClaims, Scope: phase.ScopeRoute, PolicyType: v1alpha1.PolicyTypeAuthJWTSign}, expr.VarResponse | expr.VarConsumer | expr.VarAuth, false, true},
		{"authz.cel rule", expr.Site{Place: expr.PlaceAuthzCELRule}, base, true, false},
		{"step path", expr.Site{Place: expr.PlaceStepPathExpression, Mode: v1alpha1.CompositionModeSequential}, base | expr.VarSteps, true, false},
		{"step when", expr.Site{Place: expr.PlaceStepWhen, Mode: v1alpha1.CompositionModeConditional}, base | expr.VarSteps, true, false},
		{"rate limit key", expr.Site{Place: expr.PlaceRateLimitKey, Scope: phase.ScopeGateway}, base, false, false},
		{"headers request at Upstream", expr.Site{Place: expr.PlaceHeadersRequestValue, Scope: phase.ScopeUpstream}, base, false, false},
		{"headers response", expr.Site{Place: expr.PlaceHeadersResponseValue, Scope: phase.ScopeRoute}, base | expr.VarResponse | expr.VarUpstream, false, false},
		{"transform.request at Route", expr.Site{Place: expr.PlaceTransformRequestBody, Scope: phase.ScopeRoute}, base, true, false},
		{"transform.request at Upstream", expr.Site{Place: expr.PlaceTransformRequestValue, Scope: phase.ScopeUpstream}, base | expr.VarUpstream, true, false},
		{"transform.response at Gateway", expr.Site{Place: expr.PlaceTransformResponseBody, Scope: phase.ScopeGateway}, base | expr.VarResponse, false, true},
		{"transform.response at Upstream", expr.Site{Place: expr.PlaceTransformResponseValue, Scope: phase.ScopeUpstream}, base | expr.VarResponse | expr.VarUpstream, false, true},
		{"retryOn", expr.Site{Place: expr.PlaceRetryOn}, expr.VarRequest | expr.VarResponse | expr.VarError | expr.VarAttempt | expr.VarUpstream, false, false},
		{"access log", expr.Site{Place: expr.PlaceAccessLogWhen}, base | expr.VarResponse | expr.VarUpstream | expr.VarDuration, false, false},
		// ai is the decoded request of a Route's one ai Upstream: a when has
		// it from onRequestBody on, and a config field that runs there or
		// later always.
		{"when with ai before the body", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnRequestHeaders, AI: true}, base, false, false},
		{"when with ai at onRequestBody", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnRequestBody, GatesBody: true, AI: true}, base | expr.VarAI, true, false},
		{"when with ai at onUpstreamRequest", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnUpstreamRequest, Scope: phase.ScopeUpstream, AI: true}, base | expr.VarAI, false, false},
		{"when with ai at a response Phase", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnResponse, AI: true}, base | expr.VarResponse | expr.VarAI, false, false},
		{"when without ai at onRequestBody", expr.Site{Place: expr.PlacePolicyWhen, FirstPhase: phase.OnRequestBody, GatesBody: true}, base, true, false},
		{"semantic cache key", expr.Site{Place: expr.PlaceSemanticCacheKey, AI: true}, base | expr.VarAI, false, false},
		{"semantic cache key without ai", expr.Site{Place: expr.PlaceSemanticCacheKey}, base, false, false},
		{"token budget key", expr.Site{Place: expr.PlaceTokenBudgetKey, AI: true}, base | expr.VarAI, false, false},
		{"token budget key without ai", expr.Site{Place: expr.PlaceTokenBudgetKey}, base, false, false},
		{"candidate when", expr.Site{Place: expr.PlaceCandidateWhen}, base | expr.VarAI, false, false},
		// A fixed GraphQL operation reads the complete body for its
		// variables.
		{"operation variables", expr.Site{Place: expr.PlaceOperationVariables}, base, true, false},
		// What a message is made of is read once its body is whole.
		{"messaging key", expr.Site{Place: expr.PlaceMessagingKey}, base, true, false},
		{"messaging topic", expr.Site{Place: expr.PlaceMessagingTopic}, base, true, false},
		{"messaging headers", expr.Site{Place: expr.PlaceMessagingHeaders}, base, true, false},
		{"messaging message ID", expr.Site{Place: expr.PlaceMessagingID}, base, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			se, ok := resolve(tc.site)
			if !ok {
				t.Fatalf("resolve(%+v) failed", tc.site)
			}
			if se.vars != tc.vars {
				t.Errorf("vars = %v, want %v", se.vars.Names(), tc.vars.Names())
			}
			if se.reqBody != tc.reqBody || se.respBody != tc.respBody {
				t.Errorf("bodies = request %v, response %v; want %v, %v", se.reqBody, se.respBody, tc.reqBody, tc.respBody)
			}
		})
	}
}

// TestResolveResponseCode checks where response.code may be selected: in what a Policy
// evaluates in onResponse, and in accessLog.when. A response in an upstream leg and that
// of a chunk are an Upstream's, and every other place is evaluated without a response.
func TestResolveResponseCode(t *testing.T) {
	client := []phase.Scope{phase.ScopeGateway, phase.ScopeRoute}
	every := append(slices.Clone(client), phase.ScopeUpstream)
	reads := map[expr.PlaceID][]phase.Scope{
		expr.PlaceHeadersResponseValue:   client,
		expr.PlaceTransformResponseBody:  client,
		expr.PlaceTransformResponseValue: client,
		// The scope says nothing of a type that no Upstream takes, and of no Policy.
		expr.PlaceJWTSignClaims: every,
		expr.PlaceAccessLogWhen: every,
	}
	for _, p := range expr.Places() {
		for _, scope := range every {
			for first := range phase.Count {
				site := expr.Site{Place: p.ID, Scope: scope, FirstPhase: first}
				se, ok := resolve(site)
				if !ok {
					t.Fatalf("resolve(%+v) failed", site)
				}
				want := slices.Contains(reads[p.ID], scope)
				if p.ID == expr.PlacePolicyWhen {
					want = first == phase.OnResponse
				}
				if se.respCode != want {
					t.Errorf("%s at %s scope, first in %s, selects response.code: %v, want %v", p.ID, scope, first, se.respCode, want)
				}
			}
		}
	}

	// The same variables and the same client request, so the code alone tells the
	// programs apart.
	a, _ := resolve(expr.Site{Place: expr.PlacePolicyWhen, Scope: phase.ScopeRoute, FirstPhase: phase.OnResponse})
	b, _ := resolve(expr.Site{Place: expr.PlacePolicyWhen, Scope: phase.ScopeRoute, FirstPhase: phase.OnChunk})
	if a.key() == b.key() {
		t.Error("a when that may read response.code shares its key with one that may not")
	}
}

// TestResolveKeepsCompositionFields checks that only the composition places
// carry the mode and earlier steps into the site key.
func TestResolveKeepsCompositionFields(t *testing.T) {
	earlier := []string{"order", "stock"}
	se, _ := resolve(expr.Site{Place: expr.PlaceStepWhen, Mode: v1alpha1.CompositionModeSequential, EarlierSteps: earlier})
	if !se.composition || se.mode != v1alpha1.CompositionModeSequential || !slices.Equal(se.earlier, earlier) {
		t.Errorf("composition site = %+v", se)
	}
	other, _ := resolve(expr.Site{Place: expr.PlaceRouteMatchWhen, Mode: v1alpha1.CompositionModeSequential, EarlierSteps: earlier})
	if other.composition || other.key().steps != "" {
		t.Errorf("match site carries composition fields: %+v", other)
	}
	a, _ := resolve(expr.Site{Place: expr.PlaceStepWhen, Mode: v1alpha1.CompositionModeSequential, EarlierSteps: []string{"order"}})
	if a.key() == se.key() {
		t.Error("sites with different earlier steps share a key")
	}
}
