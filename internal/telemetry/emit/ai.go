// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package emit

import (
	"math/bits"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The metrics of the AI gateway (docs/architecture/10-observability.md "AI
// metrics"). A compile resolves every handle:
//
//   - Plan.AIModel(route, aimodel) is what a Route records about an AIModel
//     it serves: for each candidate, in the order of spec.candidates, an
//     AICallMetrics, and the Provider Fallbacks between them.
//   - Plan.Route(route).AI is what a Route records about its Semantic Cache
//     and about the provider calls that its Policies make.
//   - Plan.Policy(policy).AI is what a Token Budget, a guardrail and an MCP
//     Server record, with the IDs of the provider calls that the Policy makes.
//   - Plan.AICredential(provider) is what the Node records about the token or
//     the keyless credentials that it fetches for an AIProvider.
//   - NodeMetrics.AICaptures is what every AIModel with captureContent records
//     about the text on its spans.
//
// During a request, a streamed answer records the time to its first content
// event and between the content events (AIModelCallMetrics), and a candidate that
// is passed over (AIModelCallMetrics.Unfit) and a Provider Fallback
// (AIModelMetrics.Fallback) are counted as they happen. Once nothing
// changes an attempt any more, it records its duration, Settle takes the
// usage.Attempt that the access log gets, and Estimated the input tokens that
// the Node estimated for it.

// Token types, in catalog.AITokenTypes() order: input, cache_read,
// cache_write, output, reasoning.
const (
	AITokensInput = iota
	AITokensCacheRead
	AITokensCacheWrite
	AITokensOutput
	AITokensReasoning
	NumAITokenTypes
)

// Error classes of a failed attempt, in catalog.AIAttemptErrorClasses() order:
// connect, rate_limit, spend_cap, server_error, pre_content, credential,
// context_window, content_policy, unknown_model, invalid_request. The first
// NumAIErrorClasses are those of a Provider Fallback, in
// catalog.AIErrorClasses() order, onto which dialect.FailureClass.Label maps.
const (
	AIErrorConnect = iota
	AIErrorRateLimit
	AIErrorSpendCap
	AIErrorServer
	AIErrorPreContent
	AIErrorCredential
	AIErrorContextWindow
	AIErrorContentPolicy
	AIErrorUnknownModel
	AIErrorInvalidRequest
	NumAIAttemptErrorClasses
	NumAIErrorClasses = AIErrorInvalidRequest
)

// Reasons for a failed fetch of the token or the keyless credentials of an
// AIProvider or of the Upstream of a message broker, in
// catalog.RefreshFailureReasons() order: secret, connect, timeout, denied,
// unavailable, invalid.
const (
	RefreshSecret = iota
	RefreshConnect
	RefreshTimeout
	RefreshDenied
	RefreshUnavailable
	RefreshInvalid
	NumRefreshFailureReasons
)

// Token Budget results, in catalog.AIBudgetResults() order: reserved,
// denied, no_quota, fail_closed, fail_open.
const (
	AIBudgetReserved = iota
	AIBudgetDenied
	AIBudgetNoQuota
	AIBudgetFailClosed
	AIBudgetFailOpen
	NumAIBudgetResults
)

// Reasons for a lost final usage, in catalog.AIUsageMissingReasons() order:
// disconnect, interrupted, none_reported, abandoned, oversized.
const (
	AIUsageDisconnect = iota
	AIUsageInterrupted
	AIUsageNoneReported
	AIUsageAbandoned
	AIUsageOversized
	NumAIUsageMissingReasons
)

// Semantic Cache results, in catalog.AISemanticCacheResults() order: hit,
// miss, bypass.
const (
	AICacheHit = iota
	AICacheMiss
	AICacheBypass
	NumAICacheResults
)

// Reasons for a completion the Semantic Cache did not store, in
// catalog.AISemanticCacheSkipReasons() order: error, truncated, blocked,
// size_limit, buffer_budget (that of the Node), cap, memory (every rule that
// keeps memory for other data, the store rate included), queue_full.
const (
	AISkipError = iota
	AISkipTruncated
	AISkipBlocked
	AISkipSizeLimit
	AISkipBufferBudget
	AISkipCap
	AISkipMemory
	AISkipQueueFull
	NumAISkipReasons
)

// Guardrail actions, in catalog.AIGuardrailActions() order: block, redact,
// flag, skip.
const (
	AIGuardrailBlock = iota
	AIGuardrailRedact
	AIGuardrailFlag
	AIGuardrailSkip
	NumAIGuardrailActions
)

// Reasons for a model call whose span lacks text that it should show, in
// catalog.AICaptureLossReasons() order: size_limit, buffer_budget.
const (
	AICaptureSizeLimit = iota
	AICaptureBufferBudget
	NumAICaptureLossReasons
)

// Methods of a message to an MCP Server, in catalog.AIMCPMethods() order:
// server/discover, initialize, ping, tools/list, tools/call, the two
// notifications, _OTHER.
const (
	AIMCPDiscover = iota
	AIMCPInitialize
	AIMCPPing
	AIMCPToolsList
	AIMCPToolsCall
	AIMCPInitialized
	AIMCPCancelled
	AIMCPMethodOther
	NumAIMCPMethods
)

// Protocol versions of a message to an MCP Server, in catalog.AIMCPVersions()
// order: 2026-07-28, 2025-11-25, 2025-06-18, _OTHER.
const (
	AIMCPVersion2026July = iota
	AIMCPVersion2025November
	AIMCPVersion2025June
	AIMCPVersionOther
	NumAIMCPVersions
)

// JSON-RPC errors of an MCP Server, in catalog.AIMCPErrors() order: -32700,
// -32600, -32601, -32602, -32020, -32022.
const (
	AIMCPErrorParse = iota
	AIMCPErrorInvalidRequest
	AIMCPErrorMethodNotFound
	AIMCPErrorInvalidParams
	AIMCPErrorHeaderMismatch
	AIMCPErrorUnsupportedVersion
	NumAIMCPErrors
)

// MoneyCounter is a monotonic counter of money in one currency. It adds
// costs up exactly; only its exported value is a float64.
type MoneyCounter interface {
	Add(s Stripe, c price.Cost)
}

// AIProviderMetrics are the handles of one model of an AIProvider, whoever
// calls it.
type AIProviderMetrics struct {
	// Settled counts ruralz_ai_settlements_total: attempts whose final usage
	// the provider reported. Failed counts ruralz_ai_failed_attempts_total by the
	// AIError* class, Abandoned ruralz_ai_abandoned_attempts_total, and
	// UsageMissing ruralz_ai_usage_missing_total by the AIUsage* reason.
	// AICallMetrics.Settle records into all of them.
	Settled      Counter
	Failed       [NumAIAttemptErrorClasses]Counter
	Abandoned    Counter
	UsageMissing [NumAIUsageMissingReasons]Counter
	// EstimateError records ruralz_ai_estimate_error_ratio, for
	// AICallMetrics.Estimated.
	EstimateError Histogram
}

// CredentialMetrics are the handles of the token or the keyless credentials
// that the Node fetches for one AIProvider, or to sign in at the brokers of one
// Upstream.
type CredentialMetrics struct {
	// Age records ruralz_ai_provider_token_age_seconds: how long ago the one that
	// an attempt used was asked for. For an Upstream it records
	// ruralz_upstream_token_age_seconds, of the one that a sign-in used.
	Age Gauge
	// Failures count ruralz_ai_provider_refresh_failures_total, or
	// ruralz_upstream_token_refresh_failures_total, by the Refresh* reason.
	Failures [NumRefreshFailureReasons]Counter
}

// AIModelCallMetrics are the handles of one model of an AIProvider as a
// candidate of one AIModel, or as what a Policy calls. A Policy's call has
// neither content events, nor Prompt Cache markers, nor an estimate, and it is
// never passed over: those handles are no-ops there.
type AIModelCallMetrics struct {
	// Unpriced counts ruralz_ai_unpriced_requests_total, for
	// AICallMetrics.Settle.
	Unpriced Counter
	// Duration records ruralz_ai_request_duration_seconds: one attempt, from
	// sending its request until its answer was received whole or it ended
	// otherwise.
	Duration Histogram
	// FirstToken records ruralz_ai_time_to_first_token_seconds: from sending
	// the request to the first content event of a streamed answer.
	FirstToken Histogram
	// PerOutputChunk records ruralz_ai_time_per_output_chunk_seconds: once
	// for each event with content that the provider sends after the first, the
	// time since the one before it.
	PerOutputChunk Histogram
	// MarkersDropped counts ruralz_ai_cache_markers_dropped_total: the
	// Prompt Cache markers that a translation left out.
	MarkersDropped Counter
	// Unfit counts ruralz_ai_unfit_candidates_total: the requests that passed
	// the candidate over because its API or its model cannot take them.
	Unfit Counter
	*AIProviderMetrics
}

// AICallMetrics are the handles of the calls that one Route makes to one
// model of an AIProvider, for an AIModel or for one of its Policies.
type AICallMetrics struct {
	// Tokens counts ruralz_ai_tokens_total by the AITokens* type.
	Tokens [NumAITokenTypes]Counter
	// Cost counts ruralz_ai_cost_total by the index of the Consumer's Tier
	// in AIShape.Tiers. It is empty for a model without a pricing entry.
	Cost []MoneyCounter
	*AIModelCallMetrics
}

// Settle counts what the attempt a used, what that cost and how it ended
// (docs/architecture/06-ai-llm-gateway.md "Settlement"). It is called once
// per attempt, with the attempt as the usage record holds it. tier is
// expr.Consumer.TierIndex, or 0 for a request without a Consumer.
func (m *AICallMetrics) Settle(s Stripe, tier int, a *usage.Attempt) {
	u := &a.Usage
	for typ, n := range [NumAITokenTypes]int64{
		AITokensInput:      u.Input,
		AITokensCacheRead:  u.CacheRead,
		AITokensCacheWrite: u.CacheWrite + u.ExtendedCacheWrite,
		AITokensOutput:     u.Output,
		AITokensReasoning:  u.Reasoning,
	} {
		if n > 0 {
			m.Tokens[typ].Add(s, uint64(n))
		}
	}
	switch {
	case a.Currency != "" && len(m.Cost) > 0:
		if uint(tier) >= uint(len(m.Cost)) {
			tier = 0
		}
		m.Cost[tier].Add(s, a.Cost)
	case a.Settlement.Outcome() != ai.OutcomeUnserved:
		m.Unpriced.Add(s, 1)
	}
	switch a.Settlement {
	case usage.SettlementReported:
		m.Settled.Add(s, 1)
	case usage.SettlementFailed:
		// One that was given up before it was sent has no class of its own.
		class := slices.Index(catalog.AIAttemptErrorClasses(), a.ErrorClass)
		m.Failed[max(class, AIErrorConnect)].Add(s, 1)
	case usage.SettlementDisconnect:
		m.UsageMissing[AIUsageDisconnect].Add(s, 1)
	case usage.SettlementInterrupted:
		m.UsageMissing[AIUsageInterrupted].Add(s, 1)
	case usage.SettlementNoneReported:
		m.UsageMissing[AIUsageNoneReported].Add(s, 1)
	case usage.SettlementAbandoned:
		m.UsageMissing[AIUsageAbandoned].Add(s, 1)
		m.Abandoned.Add(s, 1)
	case usage.SettlementOversized:
		m.UsageMissing[AIUsageOversized].Add(s, 1)
	default:
	}
}

// ratioUnit is what Histogram records for a ratio of 1, and maxRatio the
// largest ratio Estimated records, far above every bound.
const (
	ratioUnit = 1_000_000
	maxRatio  = 1_000_000 * ratioUnit
)

// Estimated records how far off the Node's estimate of the input tokens of
// an attempt was: estimated divided by actual, the usage.Attempt's
// Usage.AllInput() of an attempt that reported its final usage. An attempt
// without input tokens has no such ratio.
func (m *AICallMetrics) Estimated(s Stripe, estimated, actual int64) {
	if estimated < 0 || actual <= 0 {
		return
	}
	// Rounded up, a ratio above a bound of the histogram never falls below
	// it.
	hi, lo := bits.Mul64(uint64(estimated), ratioUnit)
	lo, carry := bits.Add64(lo, uint64(actual)-1, 0)
	hi += carry
	ratio := uint64(maxRatio)
	if hi < uint64(actual) {
		ratio, _ = bits.Div64(hi, lo, uint64(actual))
	}
	m.EstimateError.Record(s, min(ratio, maxRatio))
}

// AIModelMetrics are the handles of one AIModel as one Route serves it.
type AIModelMetrics struct {
	// Candidates are the handles of the candidates, in the order of
	// AIModel.spec.candidates.
	Candidates []*AICallMetrics
	// Fallbacks count ruralz_ai_fallbacks_total, for Fallback.
	Fallbacks *AIFallbackMetrics
}

// Fallback counts one Provider Fallback: candidate from failed in class, an
// AIError* index such as dialect.FailureClass.Label returns, and the request
// went on to candidate to. Another try at the same candidate is none, and
// neither is a failure that no candidate follows.
func (m *AIModelMetrics) Fallback(s Stripe, from, to, class int) {
	if from == to || uint(class) >= NumAIErrorClasses {
		return
	}
	f := m.Fallbacks
	f.Counters[f.Provider[from]*f.Providers+f.Provider[to]][class].Add(s, 1)
}

// AIFallbackMetrics are the handles of ruralz_ai_fallbacks_total for one
// AIModel. Its label sets name AIProviders, so candidates of one AIProvider
// share them.
type AIFallbackMetrics struct {
	// Provider holds, by candidate, the index of its AIProvider, below
	// Providers.
	Provider  []int
	Providers int
	// Counters holds the counters by AIError* class of every pair of
	// AIProviders, at the index of the one that failed times Providers plus
	// that of the one that followed.
	Counters [][NumAIErrorClasses]Counter
}

// AICallID names a provider call that a Policy makes, within one Plan:
// PolicyAIMetrics.Calls holds those of a Policy.
type AICallID int

// AIPolicyCall are the handles of one call of a Policy on one Route.
type AIPolicyCall struct {
	ID      AICallID
	Metrics *AICallMetrics
}

// RouteAIMetrics are the handles of what the Policies of a Route record
// about AI requests.
type RouteAIMetrics struct {
	// SemanticCache counts ruralz_ai_semantic_cache_requests_total by the
	// AICache* result, and StoreSkipped
	// ruralz_ai_semantic_cache_store_skipped_total by the AISkip* reason.
	// Both are no-ops on a Route without an ai.semantic-cache Policy.
	SemanticCache [NumAICacheResults]Counter
	StoreSkipped  [NumAISkipReasons]Counter
	// PolicyCalls are the calls of the Policies of the Route, for Call.
	PolicyCalls []AIPolicyCall
}

// Lookup counts what the Semantic Cache answered a request.
func (m *RouteAIMetrics) Lookup(s Stripe, r usage.CacheResult) {
	switch r {
	case usage.CacheHit:
		m.SemanticCache[AICacheHit].Add(s, 1)
	case usage.CacheMiss:
		m.SemanticCache[AICacheMiss].Add(s, 1)
	case usage.CacheBypass:
		m.SemanticCache[AICacheBypass].Add(s, 1)
	default:
	}
}

// Call returns the handles of the call id of a Policy, one of its
// PolicyAIMetrics.Calls, on this Route: the token and cost counters carry
// the Route, which a Policy knows only once a request is there. They are
// no-ops for a call that no Policy of the Route makes.
func (m *RouteAIMetrics) Call(id AICallID) *AICallMetrics {
	for i := range m.PolicyCalls {
		if c := &m.PolicyCalls[i]; c.ID == id {
			return c.Metrics
		}
	}
	return NoopAICall()
}

// PolicyAIMetrics are the handles of an ai.token-budget, ai.guardrail,
// ai.semantic-cache or ai.mcp Policy, which its Factory takes from
// filter.BuildEnv.Metrics.AI. Those that its type never records are no-ops.
type PolicyAIMetrics struct {
	// Budget counts ruralz_ai_budget_decisions_total by the AIBudget* result:
	// one decision per request and Policy, also for a Consumer quota whose
	// reservation another Policy of the request made.
	Budget [NumAIBudgetResults]Counter
	// Guardrail counts ruralz_ai_guardrail_decisions_total by Phase and
	// AIGuardrail* action, for Decided.
	Guardrail [phase.Count][NumAIGuardrailActions]Counter
	// Calls are the calls of the Policy, in the order of PolicyShape.Calls.
	Calls []AICallID
	// MCP is what an ai.mcp Policy records.
	MCP AIMCPMetrics
}

// AIMCPMetrics are the handles of an MCP Server.
type AIMCPMetrics struct {
	// Messages counts ruralz_ai_mcp_messages_total by the AIMCP* method and the
	// AIMCPVersion* version: each JSON-RPC message that the server could read,
	// whatever became of it.
	Messages [NumAIMCPMethods][NumAIMCPVersions]Counter
	// Errors counts ruralz_ai_mcp_rpc_errors_total by the AIMCPError* code: the
	// JSON-RPC errors that the server answered with.
	Errors [NumAIMCPErrors]Counter
	// Tools are the handles of the tools, in the order of PolicyShape.Tools.
	Tools []AIMCPToolMetrics
}

// AIMCPToolMetrics are the handles of one tool of an MCP Server.
type AIMCPToolMetrics struct {
	// Duration records ruralz_ai_mcp_tool_duration_seconds: one call of the tool,
	// from its message to its result.
	Duration Histogram
	// Errors counts ruralz_ai_mcp_tool_errors_total: the calls whose result says
	// that they failed.
	Errors Counter
}

// Decided counts one decision of an ai.guardrail Policy, as the usage record
// of the request holds it.
func (m *PolicyAIMetrics) Decided(s Stripe, g usage.Guardrail) {
	if g.Phase >= phase.Count {
		return
	}
	switch g.Action {
	case usage.GuardrailBlock:
		m.Guardrail[g.Phase][AIGuardrailBlock].Add(s, 1)
	case usage.GuardrailRedact:
		m.Guardrail[g.Phase][AIGuardrailRedact].Add(s, 1)
	case usage.GuardrailFlag:
		m.Guardrail[g.Phase][AIGuardrailFlag].Add(s, 1)
	case usage.GuardrailSkip:
		m.Guardrail[g.Phase][AIGuardrailSkip].Add(s, 1)
	default:
	}
}

// AIShape is what admission needs from the AI Routes of a compiled Revision.
type AIShape struct {
	// Tiers are the Tiers that a cost is counted by, at the index of
	// expr.Consumer.TierIndex: the first is "", for a request without one.
	Tiers []string
	// Models are the AIModels that Routes serve, each once.
	Models []AIModelShape
	// Routes are the Routes that serve an AIModel or have a Policy with
	// PolicyShape.Calls or a Semantic Cache.
	Routes []AIRouteShape
	// Credentials name the AIProviders of all these calls for which the Node
	// fetches a token or keyless credentials, each once: only they get the label
	// sets of CredentialMetrics.
	Credentials []string
}

// AIModelShape describes one AIModel for admission.
type AIModelShape struct {
	Name string
	// Candidates are what the candidates call, in the order of
	// AIModel.spec.candidates.
	Candidates []AICallShape
}

// AICallShape names what a provider call goes to.
type AICallShape struct {
	// Provider is the name of the AIProvider, and Model the identifier it
	// knows the model by.
	Provider, Model string
	// Currency is that of the AIProvider's pricing when it has an entry for
	// Model, and "" otherwise: its calls are unpriced.
	Currency string
}

// AIRouteShape describes what one Route calls a provider for.
type AIRouteShape struct {
	// Route is one of Shape.Routes.
	Route string
	// Models name the AIModels it serves, of AIShape.Models. Routes that
	// serve the same ones may share the slice, which the Plan keeps.
	Models []string
	// Policies name its Policies with PolicyShape.Calls, whatever scope
	// attaches them.
	Policies []string
	// SemanticCache says that it has an ai.semantic-cache Policy, whose
	// label sets no other Route gets.
	SemanticCache bool
}

// No-op handles of the AI metrics, and of those of GraphQL sessions, for what a
// resource never records; those of emit's callers in tests too.
type (
	noopAICounter   struct{}
	noopAIGauge     struct{}
	noopAIMoney     struct{}
	noopAIHistogram struct{}
)

// Add implements Counter.
func (noopAICounter) Add(Stripe, uint64) {}

// Add implements Gauge.
func (noopAIGauge) Add(Stripe, int64) {}

// Set implements Gauge.
func (noopAIGauge) Set(int64) {}

// Clear implements OptionalGauge.
func (noopAIGauge) Clear() {}

// Add implements MoneyCounter.
func (noopAIMoney) Add(Stripe, price.Cost) {}

// Record implements Histogram.
func (noopAIHistogram) Record(Stripe, uint64) {}

// RecordExemplar implements Histogram.
func (noopAIHistogram) RecordExemplar(Stripe, uint64, Exemplar) {}

// NoopAIProvider returns handles of a model of an AIProvider that record
// nothing.
func NoopAIProvider() *AIProviderMetrics {
	m := &AIProviderMetrics{Settled: noopAICounter{}, Abandoned: noopAICounter{}, EstimateError: noopAIHistogram{}}
	for i := range m.Failed {
		m.Failed[i] = noopAICounter{}
	}
	for i := range m.UsageMissing {
		m.UsageMissing[i] = noopAICounter{}
	}
	return m
}

// NoopCredential returns handles of the credentials of an AIProvider or an
// Upstream that record nothing.
func NoopCredential() *CredentialMetrics {
	m := &CredentialMetrics{Age: noopAIGauge{}}
	for i := range m.Failures {
		m.Failures[i] = noopAICounter{}
	}
	return m
}

// NoopAIModelCall returns handles of a model of an AIProvider, as an AIModel
// calls it, that record nothing.
func NoopAIModelCall() *AIModelCallMetrics {
	return &AIModelCallMetrics{
		Unpriced: noopAICounter{}, Duration: noopAIHistogram{}, FirstToken: noopAIHistogram{},
		PerOutputChunk: noopAIHistogram{}, MarkersDropped: noopAICounter{}, Unfit: noopAICounter{},
		AIProviderMetrics: NoopAIProvider(),
	}
}

// NoopAICall returns handles of a provider call that record nothing.
func NoopAICall() *AICallMetrics {
	m := &AICallMetrics{Cost: []MoneyCounter{noopAIMoney{}}, AIModelCallMetrics: NoopAIModelCall()}
	for i := range m.Tokens {
		m.Tokens[i] = noopAICounter{}
	}
	return m
}

// NoopAIFallbacks returns the handles of the Provider Fallbacks of an
// AIModel of candidates that record nothing.
func NoopAIFallbacks(candidates int) *AIFallbackMetrics {
	m := &AIFallbackMetrics{Provider: make([]int, candidates), Providers: 1, Counters: make([][NumAIErrorClasses]Counter, 1)}
	for i := range m.Counters[0] {
		m.Counters[0][i] = noopAICounter{}
	}
	return m
}

// NoopAIModel returns handles of an AIModel of candidates that record
// nothing.
func NoopAIModel(candidates int) *AIModelMetrics {
	m := &AIModelMetrics{Candidates: make([]*AICallMetrics, candidates), Fallbacks: NoopAIFallbacks(candidates)}
	call := NoopAICall()
	for i := range m.Candidates {
		m.Candidates[i] = call
	}
	return m
}

// NoopRouteAI returns the AI handles of a Route that record nothing.
func NoopRouteAI() RouteAIMetrics {
	var m RouteAIMetrics
	for i := range m.SemanticCache {
		m.SemanticCache[i] = noopAICounter{}
	}
	for i := range m.StoreSkipped {
		m.StoreSkipped[i] = noopAICounter{}
	}
	return m
}

// NoopPolicyAI returns the AI handles of a Policy that record nothing.
func NoopPolicyAI() PolicyAIMetrics {
	var m PolicyAIMetrics
	for i := range m.Budget {
		m.Budget[i] = noopAICounter{}
	}
	for p := range m.Guardrail {
		for i := range m.Guardrail[p] {
			m.Guardrail[p][i] = noopAICounter{}
		}
	}
	for method := range m.MCP.Messages {
		for version := range m.MCP.Messages[method] {
			m.MCP.Messages[method][version] = noopAICounter{}
		}
	}
	for i := range m.MCP.Errors {
		m.MCP.Errors[i] = noopAICounter{}
	}
	return m
}

// NoopAIMCPTools returns the handles of tools of an MCP Server that record
// nothing.
func NoopAIMCPTools(tools int) []AIMCPToolMetrics {
	m := make([]AIMCPToolMetrics, tools)
	for i := range m {
		m[i] = AIMCPToolMetrics{Duration: noopAIHistogram{}, Errors: noopAICounter{}}
	}
	return m
}
