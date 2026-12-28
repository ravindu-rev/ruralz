// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package catalog

// AI gateway metric families (docs/architecture/10-observability.md "AI
// metrics"). Code uses these constants, never literals.
const (
	AITokensTotal                    = "ruralz_ai_tokens_total" //nolint:gosec // G101: a metric name, not a credential.
	AICostTotal                      = "ruralz_ai_cost_total"
	AIUnpricedRequestsTotal          = "ruralz_ai_unpriced_requests_total"
	AIRequestDurationSeconds         = "ruralz_ai_request_duration_seconds"
	AITimeToFirstTokenSeconds        = "ruralz_ai_time_to_first_token_seconds" //nolint:gosec // G101: a metric name, not a credential.
	AITimePerOutputChunkSeconds      = "ruralz_ai_time_per_output_chunk_seconds"
	AIFallbacksTotal                 = "ruralz_ai_fallbacks_total"
	AIFailedAttemptsTotal            = "ruralz_ai_failed_attempts_total"
	AIAbandonedAttemptsTotal         = "ruralz_ai_abandoned_attempts_total"
	AIBudgetDecisionsTotal           = "ruralz_ai_budget_decisions_total"
	AISettlementsTotal               = "ruralz_ai_settlements_total"
	AIUsageMissingTotal              = "ruralz_ai_usage_missing_total"
	AIEstimateErrorRatio             = "ruralz_ai_estimate_error_ratio"
	AISemanticCacheRequestsTotal     = "ruralz_ai_semantic_cache_requests_total"
	AISemanticCacheStoreSkippedTotal = "ruralz_ai_semantic_cache_store_skipped_total"
	AIGuardrailDecisionsTotal        = "ruralz_ai_guardrail_decisions_total"
	AICacheMarkersDroppedTotal       = "ruralz_ai_cache_markers_dropped_total"
)

// AITokenTypes returns the type values of ruralz_ai_tokens_total in label
// order: input tokens that the Prompt Cache neither gave nor took, those
// read from it, those written to it at either lifetime, output tokens, and
// the part of the output that was reasoning.
func AITokenTypes() []string {
	return []string{"input", "cache_read", "cache_write", "output", "reasoning"}
}

// AIErrorClasses returns the error_class values of
// ruralz_ai_fallbacks_total in label order: the failures of a candidate
// after which the next one is tried, in the order of the table of
// docs/architecture/06-ai-llm-gateway.md "Provider Fallback".
func AIErrorClasses() []string {
	return []string{
		"connect", "rate_limit", "spend_cap", "server_error", "pre_content", "credential", "context_window", "content_policy",
		"unknown_model",
	}
}

// AIAttemptErrorClasses returns the error_class values of
// ruralz_ai_failed_attempts_total in label order: those of AIErrorClasses, and
// then that of a request that the provider refuses for what it is, after which
// no other candidate is tried.
func AIAttemptErrorClasses() []string { return append(AIErrorClasses(), "invalid_request") }

// AIBudgetResults returns the result values of
// ruralz_ai_budget_decisions_total in label order: a Token Budget reserved
// for the request, refused it, had no quota for its Consumer, or could not
// decide and refused it or let it pass.
func AIBudgetResults() []string {
	return []string{"reserved", "denied", "no_quota", "fail_closed", "fail_open"}
}

// AIUsageMissingReasons returns the reason values of
// ruralz_ai_usage_missing_total in label order: why the final usage of an
// attempt that reached its provider was lost
// (docs/architecture/06-ai-llm-gateway.md "Settlement").
func AIUsageMissingReasons() []string {
	return []string{"disconnect", "interrupted", "none_reported", "abandoned", "oversized"}
}

// AISemanticCacheResults returns the result values of
// ruralz_ai_semantic_cache_requests_total in label order, which the member
// cache of the access log field ai repeats.
func AISemanticCacheResults() []string { return []string{"hit", "miss", "bypass"} }

// AISemanticCacheSkipReasons returns the reason values of
// ruralz_ai_semantic_cache_store_skipped_total in label order: why a
// completion was not stored. buffer_budget is that of the Node,
// limits.maxBufferedBytes, and memory covers every rule that keeps memory for
// the other data of the State Store, the store rate included
// (docs/architecture/06-ai-llm-gateway.md "Answers that the Semantic Cache does not
// keep").
func AISemanticCacheSkipReasons() []string {
	return []string{"error", "truncated", "blocked", "size_limit", "buffer_budget", "cap", "memory", "queue_full"}
}

// The span of an ai.semantic-cache Policy that has looked at a request: what the
// cache has answered, one of AISemanticCacheResults, and why it was bypassed, was not
// searched, or has an answer that did not serve.
const (
	AttrSemanticCacheResult = "ruralz.semantic_cache.result"
	AttrSemanticCacheReason = "ruralz.semantic_cache.reason"
)

// KeyResult is the key of a result in the process log, such as that of a lookup in the
// Semantic Cache.
const KeyResult = "result"

// AIGuardrailActions returns the action values of
// ruralz_ai_guardrail_decisions_total in label order.
func AIGuardrailActions() []string { return []string{"block", "redact", "flag", "skip"} }

// aiFamilies returns the families of the AI gateway. The label aimodel is
// empty on what a Policy calls a provider for: a cache embedding or a
// moderation has no virtual model.
func aiFamilies() []Family {
	route := Label{Name: "route"}
	pol := Label{Name: "policy"}
	aimodel := Label{Name: "aimodel"}
	provider := Label{Name: "provider"}
	model := Label{Name: "model"}
	return []Family{
		{AITokensTotal, Counter, BoundsNone, "{tokens}", []Label{route, aimodel, provider, model, {Name: "type", Values: AITokenTypes()}}, ClassRoute, false},
		{AICostTotal, Counter, BoundsNone, "{currency_units}", []Label{route, aimodel, provider, model, {Name: "tier"}, {Name: "currency"}}, ClassRoute, false},
		{AIUnpricedRequestsTotal, Counter, BoundsNone, "{requests}", []Label{aimodel, provider, model}, ClassAIModel, false},
		{AIRequestDurationSeconds, Histogram, BoundsControl, "s", []Label{aimodel, provider, model}, ClassAIModel, false},
		{AITimeToFirstTokenSeconds, Histogram, BoundsRequest, "s", []Label{aimodel, provider, model}, ClassAIModel, false},
		{AITimePerOutputChunkSeconds, Histogram, BoundsRequest, "s", []Label{aimodel, provider, model}, ClassAIModel, false},
		{AIFallbacksTotal, Counter, BoundsNone, "{fallbacks}", []Label{aimodel, {Name: "from"}, {Name: "to"}, {Name: "error_class", Values: AIErrorClasses()}}, ClassAIModel, false},
		{AIFailedAttemptsTotal, Counter, BoundsNone, "{attempts}", []Label{provider, model, {Name: "error_class", Values: AIAttemptErrorClasses()}}, ClassAIProvider, false},
		{AIAbandonedAttemptsTotal, Counter, BoundsNone, "{attempts}", []Label{provider, model}, ClassAIProvider, false},
		{AIBudgetDecisionsTotal, Counter, BoundsNone, "{decisions}", []Label{pol, {Name: "result", Values: AIBudgetResults()}}, ClassPolicy, false},
		{AISettlementsTotal, Counter, BoundsNone, "{settlements}", []Label{provider, model}, ClassAIProvider, false},
		{AIUsageMissingTotal, Counter, BoundsNone, "{requests}", []Label{provider, model, {Name: "reason", Values: AIUsageMissingReasons()}}, ClassAIProvider, false},
		{AIEstimateErrorRatio, Histogram, BoundsRatio, "1", []Label{provider, model}, ClassAIProvider, false},
		{AISemanticCacheRequestsTotal, Counter, BoundsNone, "{requests}", []Label{route, {Name: "result", Values: AISemanticCacheResults()}}, ClassRoute, false},
		{AISemanticCacheStoreSkippedTotal, Counter, BoundsNone, "{stores}", []Label{route, {Name: "reason", Values: AISemanticCacheSkipReasons()}}, ClassRoute, false},
		{AIGuardrailDecisionsTotal, Counter, BoundsNone, "{decisions}", []Label{pol, phaseLabel(), {Name: "action", Values: AIGuardrailActions()}}, ClassPolicy, false},
		{AICacheMarkersDroppedTotal, Counter, BoundsNone, "{markers}", []Label{aimodel, provider, model}, ClassAIModel, false},
	}
}
