// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package usage is the usage record: the object the access log field ai
// holds for one model call of a request, with what each attempt at a
// provider used and what it cost
// (docs/architecture/10-observability.md "Usage in the access log"). The
// Node's access log writes it and ruralz ai cost reads it, both through this
// package, so there is one definition of its members.
//
// # Writing
//
// In onLog a Node fills one Record per model call: one for the ai Upstream
// of a Route, or one for each ai step of a composition that ran, and one for
// each cache embedding and each moderation call, which have one attempt and
// no virtual model. Every attempt gets the Settlement it ended with, the
// usage its provider reported, a partial one included, and, when the
// AIProvider's pricing has an entry for the model, the cost of that usage:
//
//	a := usage.Attempt{Candidate: "primary", Provider: "anthropic-prod", Model: model, Settlement: usage.SettlementReported, Usage: u}
//	if m, ok := table.Model(model); ok { // table is the provider's price.Table
//		a.Currency, a.PricingVersion = table.Currency(), table.Version()
//		a.Cost, a.Approximate = m.Cost(u, otherTools)
//	}
//
// Append then writes all the records of the request as one JSON array, the
// value of the access record's member ai, which goes into the line as it is.
// It keeps each object to MaxRecordBytes: attempts that do not fit are added
// up by currency, so the usage and the cost of a request stay complete, and
// guardrail decisions and names of detectors that do not fit are left out.
// Truncated names what was cut. The Consumer, Tier, Route and Revision of a
// record are those of its access record, which has members of its own for them.
//
// # Reading
//
// Decode reads that array from JSON text, and DecodeValue from a decoded
// tree, for a reader that got the record in another encoding, such as the
// attributes of an OpenTelemetry log record. Both ignore members they do not
// know, which a newer Node may write, and refuse every known member that is
// not what Append writes. Their errors say where a record is damaged and
// never quote it.
package usage

import (
	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// Record is one model call of a request.
type Record struct {
	// Step is the composition step that made the call, empty on a Route
	// without a composition.
	Step string
	// AIModel is the metadata.name of the AIModel, the virtual model that
	// was called. A cache embedding and a moderation call have none.
	AIModel string
	// Cache is what the Semantic Cache answered, empty when the call asked
	// none.
	Cache CacheResult
	// Attempts are the attempts at a provider, in the order they were made.
	// A call that the Semantic Cache or a guardrail answered has none.
	Attempts []Attempt
	// Guardrails are the decisions of the ai.guardrail Policies.
	Guardrails []Guardrail
	// Truncated names what Append cut, by the Truncated constants. Decode
	// sets it, and Append does not read it.
	Truncated []string
}

// What Append cuts to keep an object to MaxRecordBytes, as Record.Truncated
// names it.
const (
	// TruncatedStep and TruncatedAIModel say that the name is cut short.
	TruncatedStep    = memberStep
	TruncatedAIModel = memberAIModel
	// TruncatedAttempts says that the last attempts are sums of others.
	TruncatedAttempts = memberAttempts
	// TruncatedGuardrails says that guardrail decisions are missing.
	TruncatedGuardrails = memberGuardrails
	// TruncatedDetectors says that a guardrail decision lacks names of its
	// detectors.
	TruncatedDetectors = memberDetectors
)

// Attempt is one attempt at a provider or, when Summed is above zero, what
// several attempts add up to that did not fit into their record.
type Attempt struct {
	// Candidate is the name of the AIModel's candidate. The attempt of a
	// cache embedding or a moderation call has none.
	Candidate string
	// Provider is the metadata.name of the AIProvider, and Model the
	// identifier the provider knows the model by.
	Provider, Model string
	// Settlement is how the attempt ended.
	Settlement Settlement
	// ErrorClass is why an attempt that ended as SettlementFailed has failed, under
	// the name ruralz_ai_failed_attempts_total counts it by. It is for that metric
	// alone: the object does not hold it.
	ErrorClass string
	// Usage is what the provider reported, the partial usage of an attempt
	// that lost its final one included.
	Usage ai.Usage
	// Currency and PricingVersion are those of the AIProvider's pricing, and
	// Cost what Usage costs by it. Currency is empty and Cost zero when the
	// pricing has no entry for Model: the attempt is unpriced.
	Currency, PricingVersion string
	Cost                     price.Cost
	// Approximate says that the pricing lacks a price that Usage needs
	// (price.Model.Cost).
	Approximate bool
	// Summed is how many attempts this one adds up, and SummedLost how many
	// of those lost their usage. It then has no Candidate, Provider, Model,
	// Settlement or PricingVersion, and one Currency, or none for attempts
	// without a price. Append makes such an attempt; a writer never does.
	Summed, SummedLost int64
}

// LostUsage returns how many attempts of a ended without their final usage,
// so that the provider may bill more than Usage says.
func (a *Attempt) LostUsage() int64 {
	switch {
	case a.Summed > 0:
		return a.SummedLost
	case a.Settlement.Outcome() == ai.OutcomeUsageLost:
		return 1
	default:
		return 0
	}
}

// Reported returns what the providers reported for calls together, the partial usage of
// attempts that lost their final one included. asked is false where none of them made an
// attempt at a provider, as when a Policy refused the request before one.
func Reported(calls []Record) (all ai.Usage, asked bool) {
	for i := range calls {
		for j := range calls[i].Attempts {
			all, asked = all.Add(calls[i].Attempts[j].Usage), true
		}
	}
	return all, asked
}

// Settlement is how an attempt ended
// (docs/architecture/06-ai-llm-gateway.md "Settlement"): reported, failed,
// or the reason why its usage was lost, under the name
// ruralz_ai_usage_missing_total counts it by.
type Settlement string

// Settlements.
const (
	// SettlementReported is an attempt whose final usage the provider
	// reported.
	SettlementReported Settlement = "reported"
	// SettlementFailed is an attempt that never reached the provider, or
	// that the provider answered with an error status. It used nothing.
	SettlementFailed Settlement = "failed"
	// SettlementDisconnect is an attempt whose client left.
	SettlementDisconnect Settlement = "disconnect"
	// SettlementInterrupted is an attempt whose answer broke off, as after a
	// reset, a timeout or a stream that the Node ended.
	SettlementInterrupted Settlement = "interrupted"
	// SettlementNoneReported is an attempt whose whole answer held no usage.
	SettlementNoneReported Settlement = "none_reported"
	// SettlementAbandoned is an attempt that Provider Fallback canceled.
	SettlementAbandoned Settlement = "abandoned"
	// SettlementOversized is an attempt whose answer was too large to read
	// its usage from.
	SettlementOversized Settlement = "oversized"
)

// Outcome returns the outcome by which a Token Budget charges an attempt
// that ended as s.
func (s Settlement) Outcome() ai.Outcome {
	switch s {
	case SettlementReported:
		return ai.OutcomeReported
	case SettlementDisconnect, SettlementInterrupted, SettlementNoneReported, SettlementAbandoned, SettlementOversized:
		return ai.OutcomeUsageLost
	case SettlementFailed:
		return ai.OutcomeUnserved
	default:
		return ai.OutcomeUnserved
	}
}

// CacheResult is what the Semantic Cache answered, under the name
// ruralz_ai_semantic_cache_requests_total counts it by.
type CacheResult string

// Semantic Cache results.
const (
	// CacheHit is a completion from the cache, without an attempt.
	CacheHit CacheResult = "hit"
	// CacheMiss is a lookup that found nothing similar enough.
	CacheMiss CacheResult = "miss"
	// CacheBypass is a request the cache does not serve.
	CacheBypass CacheResult = "bypass"
)

// Guardrail is one decision of an ai.guardrail Policy.
type Guardrail struct {
	// Policy is the metadata.name of the Policy.
	Policy string
	// Phase is where it decided.
	Phase phase.Phase
	// Action is what it did.
	Action GuardrailAction
	// Detectors are the names of the detectors that have found something, or under
	// GuardrailSkip of those that do not read the answer, sorted, each once. A
	// decision about input that no detector reads has none.
	Detectors []string
}

// GuardrailAction is what an ai.guardrail Policy did with what it found, or that
// some of its detectors did not look, under the name
// ruralz_ai_guardrail_decisions_total counts it by.
type GuardrailAction string

// Guardrail actions.
const (
	// GuardrailBlock refused the request or ended the answer.
	GuardrailBlock GuardrailAction = "block"
	// GuardrailRedact took what it found out of the text.
	GuardrailRedact GuardrailAction = "redact"
	// GuardrailFlag only recorded it.
	GuardrailFlag GuardrailAction = "flag"
	// GuardrailSkip let a streamed answer pass by its moderation detectors, which
	// read no events.
	GuardrailSkip GuardrailAction = "skip"
)

// Names of the members of the object, in the order Append writes them.
const (
	memberStep       = "step"
	memberAIModel    = "aimodel"
	memberCache      = "cache"
	memberAttempts   = "attempts"
	memberGuardrails = "guardrails"
	memberTruncated  = "truncated"
)

// Names of the members of an attempt, in the order Append writes them.
const (
	memberSummed             = "summed"
	memberUsageMissing       = "usage_missing"
	memberCandidate          = "candidate"
	memberProvider           = "provider"
	memberModel              = "model"
	memberSettlement         = "settlement"
	memberInput              = "input"
	memberCacheRead          = "cache_read"
	memberCacheWrite         = "cache_write"
	memberExtendedCacheWrite = "extended_cache_write"
	memberOutput             = "output"
	memberReasoning          = "reasoning"
	memberWebSearch          = "web_search"
	memberWebFetch           = "web_fetch"
	memberCurrency           = "currency"
	memberPricingVersion     = "pricing_version"
	memberCost               = "cost"
	memberApproximate        = "approximate"
)

// Names of the members of a guardrail decision, in the order Append writes
// them.
const (
	memberPolicy    = "policy"
	memberPhase     = "phase"
	memberAction    = "action"
	memberDetectors = "detectors"
)
