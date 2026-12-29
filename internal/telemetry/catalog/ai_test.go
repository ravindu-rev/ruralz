// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package catalog

import (
	"slices"
	"strings"
	"testing"
)

// The labels of the AI families without an enumeration.
const (
	aiModelLabels    = "aimodel provider model"
	aiProviderLabels = "provider model"
)

// aiFamilySpecs are the families of docs/architecture/10-observability.md
// "AI metrics", in the order of its table.
func aiFamilySpecs() []family {
	R, P, M, V := ClassRoute, ClassPolicy, ClassAIModel, ClassAIProvider
	labels := func(names string, more ...string) []string { return append(strings.Fields(names), more...) }
	return []family{
		{AITokensTotal, Counter, BoundsNone, "{tokens}", labels("route "+aiModelLabels, "type=input|cache_read|cache_write|output|reasoning"), R, false},
		{AICostTotal, Counter, BoundsNone, "{currency_units}", labels("route " + aiModelLabels + " tier currency"), R, false},
		{AIUnpricedRequestsTotal, Counter, BoundsNone, "{requests}", labels(aiModelLabels), M, false},
		{AIRequestDurationSeconds, Histogram, BoundsControl, "s", labels(aiModelLabels), M, false},
		{AITimeToFirstTokenSeconds, Histogram, BoundsRequest, "s", labels(aiModelLabels), M, false},
		{AITimePerOutputChunkSeconds, Histogram, BoundsRequest, "s", labels(aiModelLabels), M, false},
		{AIFallbacksTotal, Counter, BoundsNone, "{fallbacks}", labels("aimodel from to", "error_class=connect|rate_limit|spend_cap|server_error|pre_content|credential|context_window|content_policy|unknown_model"), M, false},
		{AIUnfitCandidatesTotal, Counter, BoundsNone, "{candidates}", labels(aiModelLabels), M, false},
		{AIFailedAttemptsTotal, Counter, BoundsNone, "{attempts}", labels(aiProviderLabels, "error_class=connect|rate_limit|spend_cap|server_error|pre_content|credential|context_window|content_policy|unknown_model|invalid_request"), V, false},
		{AIAbandonedAttemptsTotal, Counter, BoundsNone, "{attempts}", labels(aiProviderLabels), V, false},
		{AIProviderTokenAgeSeconds, Gauge, BoundsNone, "s", labels("provider"), V, false},
		{AIProviderRefreshFailuresTotal, Counter, BoundsNone, "{failures}", labels("provider", "reason=secret|connect|timeout|denied|unavailable|invalid"), V, false},
		{AIBudgetDecisionsTotal, Counter, BoundsNone, "{decisions}", labels("policy", "result=reserved|denied|no_quota|fail_closed|fail_open"), P, false},
		{AISettlementsTotal, Counter, BoundsNone, "{settlements}", labels(aiProviderLabels), V, false},
		{AIUsageMissingTotal, Counter, BoundsNone, "{requests}", labels(aiProviderLabels, "reason=disconnect|interrupted|none_reported|abandoned|oversized"), V, false},
		{AIEstimateErrorRatio, Histogram, BoundsRatio, "1", labels(aiProviderLabels), V, false},
		{AISemanticCacheRequestsTotal, Counter, BoundsNone, "{requests}", labels("route", "result=hit|miss|bypass"), R, false},
		{AISemanticCacheStoreSkippedTotal, Counter, BoundsNone, "{stores}", labels("route", "reason=error|truncated|blocked|size_limit|buffer_budget|cap|memory|queue_full"), R, false},
		{AIGuardrailDecisionsTotal, Counter, BoundsNone, "{decisions}", labels("policy", ph, "action=block|redact|flag|skip"), P, false},
		{AICacheMarkersDroppedTotal, Counter, BoundsNone, "{markers}", labels(aiModelLabels), M, false},
		{AIIncompleteCapturesTotal, Counter, BoundsNone, "{captures}", []string{"reason=size_limit|buffer_budget"}, ClassListener, false},
		{
			AIMCPMessagesTotal, Counter, BoundsNone, "{messages}",
			labels("policy", "method=server/discover|initialize|ping|tools/list|tools/call|notifications/initialized|notifications/cancelled|_OTHER", "version=2026-07-28|2025-11-25|2025-06-18|_OTHER"), //nolint:misspell // the name in MCP.
			P, false,
		},
		{AIMCPRPCErrorsTotal, Counter, BoundsNone, "{errors}", labels("policy", "error=-32700|-32600|-32601|-32602|-32020|-32022"), P, false},
		{AIMCPToolDurationSeconds, Histogram, BoundsControl, "s", labels("policy tool"), P, false},
		{AIMCPToolErrorsTotal, Counter, BoundsNone, "{errors}", labels("policy tool"), P, false},
	}
}

// TestAIFamilies checks what the families of the AI gateway have in common:
// they follow those of every Route, only the token, cost and Semantic Cache
// counters carry a Route, and none carries a Consumer or folds with a class
// of another resource.
func TestAIFamilies(t *testing.T) {
	all, ai := Families(), aiFamilies()
	if len(ai) != len(aiFamilySpecs()) {
		t.Fatalf("%d AI families, want %d", len(ai), len(aiFamilySpecs()))
	}
	for i, f := range ai {
		if at := all[len(all)-len(ai)+i]; at.Name != f.Name {
			t.Errorf("family %s is not at the end of Families", f.Name)
		}
		if !strings.HasPrefix(f.Name, "ruralz_ai_") {
			t.Errorf("AI family %s has another prefix", f.Name)
		}
		if f.Striped {
			t.Errorf("%s is striped", f.Name)
		}
		names := make([]string, len(f.Labels))
		for k, l := range f.Labels {
			names[k] = l.Name
		}
		if slices.Contains(names, "consumer") {
			t.Errorf("%s has a Consumer label", f.Name)
		}
		perRoute := []string{AITokensTotal, AICostTotal, AISemanticCacheRequestsTotal, AISemanticCacheStoreSkippedTotal}
		if got, want := slices.Contains(names, "route"), slices.Contains(perRoute, f.Name); got != want {
			t.Errorf("%s has a route label: %v, want %v", f.Name, got, want)
		}
	}
	for _, f := range gatewayFamilies() {
		if f.Class == ClassAIModel || f.Class == ClassAIProvider {
			t.Errorf("%s folds per AIModel or AIProvider", f.Name)
		}
	}
}

// TestMCPMethods: the names that a span can have begin with those of the metric, in
// its order, so one search finds both, each stands there once, and every other name is
// MCPOther in both.
func TestMCPMethods(t *testing.T) {
	served, all := AIMCPMethods(), MCPMethods()
	n := len(served) - 1
	if served[n] != MCPOther || len(all) <= n || !slices.Equal(all[:n], served[:n]) {
		t.Errorf("the metric has the methods %q, the span %q: want the first ones the same", served, all)
	}
	if slices.Contains(all, MCPOther) {
		t.Errorf("%s stands for the methods without a name and is one", MCPOther)
	}
	if sorted := slices.Sorted(slices.Values(all)); len(slices.Compact(sorted)) != len(all) {
		t.Errorf("a method stands twice in %q", all)
	}
	if v := AIMCPVersions(); v[len(v)-1] != MCPOther {
		t.Errorf("the versions %q do not end with %s", v, MCPOther)
	}
}
