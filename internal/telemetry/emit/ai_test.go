// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package emit

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// TestAILabelIndexes checks that every label index constant of the AI
// families is the position of its value in the catalog, and that every Num*
// constant is the length of the enumeration.
func TestAILabelIndexes(t *testing.T) {
	for _, tt := range []struct {
		family, label string
		want          string // the values in the order of the constants
		index         []int
		num           int
	}{
		{catalog.AITokensTotal, "type", "input cache_read cache_write output reasoning", []int{AITokensInput, AITokensCacheRead, AITokensCacheWrite, AITokensOutput, AITokensReasoning}, NumAITokenTypes},
		{catalog.AIFallbacksTotal, "error_class", "connect rate_limit spend_cap server_error pre_content credential context_window content_policy unknown_model", []int{AIErrorConnect, AIErrorRateLimit, AIErrorSpendCap, AIErrorServer, AIErrorPreContent, AIErrorCredential, AIErrorContextWindow, AIErrorContentPolicy, AIErrorUnknownModel}, NumAIErrorClasses},
		{catalog.AIFailedAttemptsTotal, "error_class", "connect rate_limit spend_cap server_error pre_content credential context_window content_policy unknown_model invalid_request", []int{AIErrorConnect, AIErrorRateLimit, AIErrorSpendCap, AIErrorServer, AIErrorPreContent, AIErrorCredential, AIErrorContextWindow, AIErrorContentPolicy, AIErrorUnknownModel, AIErrorInvalidRequest}, NumAIAttemptErrorClasses},
		{catalog.AIProviderRefreshFailuresTotal, "reason", "secret connect timeout denied unavailable invalid", []int{AIRefreshSecret, AIRefreshConnect, AIRefreshTimeout, AIRefreshDenied, AIRefreshUnavailable, AIRefreshInvalid}, NumAIRefreshFailureReasons},
		{catalog.AIBudgetDecisionsTotal, "result", "reserved denied no_quota fail_closed fail_open", []int{AIBudgetReserved, AIBudgetDenied, AIBudgetNoQuota, AIBudgetFailClosed, AIBudgetFailOpen}, NumAIBudgetResults},
		{catalog.AIUsageMissingTotal, "reason", "disconnect interrupted none_reported abandoned oversized", []int{AIUsageDisconnect, AIUsageInterrupted, AIUsageNoneReported, AIUsageAbandoned, AIUsageOversized}, NumAIUsageMissingReasons},
		{catalog.AISemanticCacheRequestsTotal, "result", "hit miss bypass", []int{AICacheHit, AICacheMiss, AICacheBypass}, NumAICacheResults},
		{catalog.AISemanticCacheStoreSkippedTotal, "reason", "error truncated blocked size_limit buffer_budget cap memory queue_full", []int{AISkipError, AISkipTruncated, AISkipBlocked, AISkipSizeLimit, AISkipBufferBudget, AISkipCap, AISkipMemory, AISkipQueueFull}, NumAISkipReasons},
		{catalog.AIGuardrailDecisionsTotal, "action", "block redact flag skip", []int{AIGuardrailBlock, AIGuardrailRedact, AIGuardrailFlag, AIGuardrailSkip}, NumAIGuardrailActions},
		{catalog.AIIncompleteCapturesTotal, "reason", "size_limit buffer_budget", []int{AICaptureSizeLimit, AICaptureBufferBudget}, NumAICaptureLossReasons},
		{catalog.AIMCPMessagesTotal, "method", "server/discover initialize ping tools/list tools/call notifications/initialized notifications/cancelled _OTHER", []int{AIMCPDiscover, AIMCPInitialize, AIMCPPing, AIMCPToolsList, AIMCPToolsCall, AIMCPInitialized, AIMCPCancelled, AIMCPMethodOther}, NumAIMCPMethods}, //nolint:misspell // the name in MCP.
		{catalog.AIMCPMessagesTotal, "version", "2026-07-28 2025-11-25 2025-06-18 _OTHER", []int{AIMCPVersion2026July, AIMCPVersion2025November, AIMCPVersion2025June, AIMCPVersionOther}, NumAIMCPVersions},
		{catalog.AIMCPRPCErrorsTotal, "error", "-32700 -32600 -32601 -32602 -32020 -32022", []int{AIMCPErrorParse, AIMCPErrorInvalidRequest, AIMCPErrorMethodNotFound, AIMCPErrorInvalidParams, AIMCPErrorHeaderMismatch, AIMCPErrorUnsupportedVersion}, NumAIMCPErrors},
	} {
		t.Run(tt.family+"/"+tt.label, func(t *testing.T) {
			values, want := labelValues(t, tt.family, tt.label), strings.Fields(tt.want)
			if tt.num != len(values) || len(tt.index) != len(values) || len(want) != len(values) {
				t.Fatalf("Num = %d, %d constants, catalog has %d values %v", tt.num, len(tt.index), len(values), values)
			}
			for i, at := range tt.index {
				if at != i || values[i] != want[i] {
					t.Errorf("the constant of %q is %d, which names %q in the catalog", want[i], at, values[at])
				}
			}
		})
	}
}

// TestAILabelsOfRecords checks that the values which other packages already
// hold are those of the catalog's labels, all of them and no other: how an
// attempt ends, what the Semantic Cache answers, what a guardrail does and
// why a candidate fails.
func TestAILabelsOfRecords(t *testing.T) {
	var lost []string
	for _, s := range []usage.Settlement{
		usage.SettlementReported, usage.SettlementFailed, usage.SettlementDisconnect, usage.SettlementInterrupted,
		usage.SettlementNoneReported, usage.SettlementAbandoned, usage.SettlementOversized,
	} {
		if s.Outcome() == ai.OutcomeUsageLost {
			lost = append(lost, string(s))
		}
	}
	var classes []string
	for c := dialect.FailureInvalid; c.String() != "unknown"; c++ {
		if i := c.Label(); i >= 0 {
			if i != len(classes) {
				t.Errorf("class %s has the label index %d, want %d", c, i, len(classes))
			}
			classes = append(classes, c.String())
		} else if c != dialect.FailureInvalid {
			t.Errorf("class %s has no label", c)
		}
	}
	attempts := append(slices.Clone(classes), dialect.FailureInvalid.String())
	if i := dialect.FailureClass(0).Label(); i != -1 {
		t.Errorf("no class has the label index %d", i)
	}
	if i := (dialect.FailureUnknownModel + 1).Label(); i != -1 {
		t.Errorf("an unknown class has the label index %d", i)
	}
	for _, tt := range []struct {
		family, label string
		got           []string
	}{
		{catalog.AIUsageMissingTotal, "reason", lost},
		{catalog.AIFallbacksTotal, "error_class", classes},
		{catalog.AIFailedAttemptsTotal, "error_class", attempts},
		{catalog.AISemanticCacheRequestsTotal, "result", []string{string(usage.CacheHit), string(usage.CacheMiss), string(usage.CacheBypass)}},
		{catalog.AIGuardrailDecisionsTotal, "action", []string{string(usage.GuardrailBlock), string(usage.GuardrailRedact), string(usage.GuardrailFlag), string(usage.GuardrailSkip)}},
	} {
		if want := labelValues(t, tt.family, tt.label); !slices.Equal(tt.got, want) {
			t.Errorf("%s{%s} takes %v, and the records hold %v", tt.family, tt.label, want, tt.got)
		}
	}
}

// ledger is what fake handles recorded, by the name of each.
type ledger struct {
	counts map[string]uint64
	money  map[string]string
	ratios map[string][]uint64
}

// fakeCounter, fakeMoney and fakeHistogram record into a ledger.
type (
	fakeCounter struct {
		l    *ledger
		name string
	}
	fakeMoney struct {
		l    *ledger
		name string
	}
	fakeHistogram struct {
		l    *ledger
		name string
	}
)

func (c fakeCounter) Add(_ Stripe, n uint64)   { c.l.counts[c.name] += n }
func (m fakeMoney) Add(_ Stripe, c price.Cost) { m.l.money[m.name] += "+" + c.String() }

func (h fakeHistogram) Record(_ Stripe, v uint64)                     { h.l.ratios[h.name] = append(h.l.ratios[h.name], v) }
func (h fakeHistogram) RecordExemplar(s Stripe, v uint64, _ Exemplar) { h.Record(s, v) }

// newLedger returns the handles of a priced call of tiers Tiers, and what
// they record.
func newLedger(tiers int) (*AICallMetrics, *ledger) {
	l := &ledger{counts: map[string]uint64{}, money: map[string]string{}, ratios: map[string][]uint64{}}
	m := NoopAICall()
	for i, v := range catalog.AITokenTypes() {
		m.Tokens[i] = fakeCounter{l, "tokens/" + v}
	}
	m.Cost = nil
	for i := range tiers {
		m.Cost = append(m.Cost, fakeMoney{l, fmt.Sprint("tier ", i)})
	}
	m.Unpriced = fakeCounter{l, "unpriced"}
	m.Settled, m.Abandoned = fakeCounter{l, "settled"}, fakeCounter{l, "abandoned"}
	for i, v := range catalog.AIAttemptErrorClasses() {
		m.Failed[i] = fakeCounter{l, "failed/" + v}
	}
	for i, v := range catalog.AIUsageMissingReasons() {
		m.UsageMissing[i] = fakeCounter{l, "missing/" + v}
	}
	m.EstimateError = fakeHistogram{l, "estimate"}
	return m, l
}

// TestAICallSettle checks what one attempt counts: its tokens by type, its
// cost under the Tier of the Consumer or, without a price, itself, and how it
// ended.
func TestAICallSettle(t *testing.T) {
	cost, err := price.ParseCost("0.0071148")
	if err != nil {
		t.Fatal(err)
	}
	whole := ai.Usage{Input: 812, CacheRead: 4096, CacheWrite: 7, ExtendedCacheWrite: 5, Output: 230, Reasoning: 64, WebSearches: 2, WebFetches: 1}
	for _, tt := range []struct {
		name    string
		tiers   int // of the handles; 0 for a model without a price
		tier    int
		attempt usage.Attempt
		counts  map[string]uint64
		money   map[string]string
	}{
		{
			name: "every kind of token, with a price", tiers: 3, tier: 2,
			attempt: usage.Attempt{Settlement: usage.SettlementReported, Usage: whole, Currency: "USD", Cost: cost},
			counts:  map[string]uint64{"tokens/input": 812, "tokens/cache_read": 4096, "tokens/cache_write": 12, "tokens/output": 230, "tokens/reasoning": 64, "settled": 1},
			money:   map[string]string{"tier 2": "+0.0071148"},
		},
		{
			name: "a request without a Tier", tiers: 3,
			attempt: usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Output: 1}, Currency: "USD", Cost: cost},
			counts:  map[string]uint64{"tokens/output": 1, "settled": 1},
			money:   map[string]string{"tier 0": "+0.0071148"},
		},
		{
			name: "a Tier the Revision does not know", tiers: 2, tier: 2,
			attempt: usage.Attempt{Settlement: usage.SettlementReported, Currency: "USD", Cost: cost},
			counts:  map[string]uint64{"settled": 1},
			money:   map[string]string{"tier 0": "+0.0071148"},
		},
		{
			name: "a Tier below zero", tiers: 2, tier: -1,
			attempt: usage.Attempt{Settlement: usage.SettlementReported, Currency: "USD", Cost: cost},
			counts:  map[string]uint64{"settled": 1},
			money:   map[string]string{"tier 0": "+0.0071148"},
		},
		{
			name:    "without a price",
			attempt: usage.Attempt{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 3}},
			counts:  map[string]uint64{"tokens/input": 3, "unpriced": 1, "settled": 1},
		},
		{
			name:    "without a price, its usage lost",
			attempt: usage.Attempt{Settlement: usage.SettlementInterrupted, Usage: ai.Usage{Input: 3}},
			counts:  map[string]uint64{"tokens/input": 3, "unpriced": 1, "missing/interrupted": 1},
		},
		{
			name:    "without a price, never served",
			attempt: usage.Attempt{Settlement: usage.SettlementFailed, ErrorClass: "connect"},
			counts:  map[string]uint64{"failed/connect": 1},
		},
		{
			name: "failed", tiers: 1,
			attempt: usage.Attempt{Settlement: usage.SettlementFailed, ErrorClass: "credential", Currency: "USD"},
			counts:  map[string]uint64{"failed/credential": 1}, money: map[string]string{"tier 0": "+0"},
		},
		{
			name:    "never sent, since the client left",
			attempt: usage.Attempt{Settlement: usage.SettlementFailed},
			counts:  map[string]uint64{"failed/connect": 1},
		},
		{
			name: "the client left", tiers: 1,
			attempt: usage.Attempt{Settlement: usage.SettlementDisconnect, Usage: ai.Usage{Input: 9, Output: 4}, Currency: "USD", Cost: cost},
			counts:  map[string]uint64{"tokens/input": 9, "tokens/output": 4, "missing/disconnect": 1}, money: map[string]string{"tier 0": "+0.0071148"},
		},
		{
			name: "no usage in the answer", tiers: 1,
			attempt: usage.Attempt{Settlement: usage.SettlementNoneReported, Currency: "USD"},
			counts:  map[string]uint64{"missing/none_reported": 1}, money: map[string]string{"tier 0": "+0"},
		},
		{
			name: "canceled by Provider Fallback", tiers: 1,
			attempt: usage.Attempt{Settlement: usage.SettlementAbandoned, Currency: "USD"},
			counts:  map[string]uint64{"missing/abandoned": 1, "abandoned": 1}, money: map[string]string{"tier 0": "+0"},
		},
		{
			name: "an answer too large", tiers: 1,
			attempt: usage.Attempt{Settlement: usage.SettlementOversized, Currency: "USD"},
			counts:  map[string]uint64{"missing/oversized": 1}, money: map[string]string{"tier 0": "+0"},
		},
		{name: "no settlement", tiers: 1, attempt: usage.Attempt{Currency: "USD"}, money: map[string]string{"tier 0": "+0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, got := newLedger(tt.tiers)
			m.Settle(3, tt.tier, &tt.attempt)
			if !maps.Equal(got.counts, tt.counts) {
				t.Errorf("counted %v, want %v", got.counts, tt.counts)
			}
			if !maps.Equal(got.money, tt.money) {
				t.Errorf("costs %v, want %v", got.money, tt.money)
			}
		})
	}
}

// TestErrorClassOfAnAttempt checks that an attempt which failed counts once for each
// class of the catalog, under the name that a provider's failure has, and under no
// other.
func TestErrorClassOfAnAttempt(t *testing.T) {
	want := map[string]uint64{}
	m, got := newLedger(0)
	for c := dialect.FailureInvalid; c <= dialect.FailureUnknownModel; c++ {
		m.Settle(0, 0, &usage.Attempt{Settlement: usage.SettlementFailed, ErrorClass: c.String()})
		want["failed/"+c.String()] = 1
	}
	if len(want) != NumAIAttemptErrorClasses || !maps.Equal(got.counts, want) {
		t.Errorf("counted %v, want %d classes: %v", got.counts, NumAIAttemptErrorClasses, want)
	}
}

// TestAICallEstimated checks the ratio of the estimated to the actual input
// tokens in millionths: rounded up, so that no ratio above a bound of the
// histogram lands below it, and without overflow or division by zero.
func TestAICallEstimated(t *testing.T) {
	for _, tt := range []struct {
		name              string
		estimated, actual int64
		want              []uint64
	}{
		{"exact", 4096, 4096, []uint64{1_000_000}},
		{"exactly a bound", 101, 100, []uint64{1_010_000}},
		{"just above a bound", 1_010_000_001, 1_000_000_000, []uint64{1_010_001}},
		{"too low", 1, 3, []uint64{333_334}},
		{"nothing estimated", 0, 10, []uint64{0}},
		{"no input", 10, 0, nil},
		{"negative", -1, 10, nil},
		{"the largest counts", math.MaxInt64, math.MaxInt64, []uint64{1_000_000}},
		{"far off", math.MaxInt64, 1, []uint64{1_000_000_000_000}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, got := newLedger(1)
			m.Estimated(0, tt.estimated, tt.actual)
			if !slices.Equal(got.ratios["estimate"], tt.want) {
				t.Errorf("Estimated(%d, %d) records %v, want %v", tt.estimated, tt.actual, got.ratios["estimate"], tt.want)
			}
		})
	}
}

// TestAIModelFallback checks that a Provider Fallback counts the AIProviders
// of its two candidates and its class, and that another try at a candidate
// and a class that never falls back count nothing.
func TestAIModelFallback(t *testing.T) {
	got := &ledger{counts: map[string]uint64{}}
	// The first and the third candidate call the same AIProvider.
	providers := []string{"openai", "anthropic"}
	f := &AIFallbackMetrics{Provider: []int{0, 1, 0}, Providers: 2, Counters: make([][NumAIErrorClasses]Counter, 4)}
	for from := range providers {
		for to := range providers {
			for i, class := range catalog.AIErrorClasses() {
				f.Counters[from*2+to][i] = fakeCounter{got, providers[from] + ">" + providers[to] + " " + class}
			}
		}
	}
	m := &AIModelMetrics{Fallbacks: f}
	m.Fallback(0, 0, 1, dialect.FailureRateLimit.Label())
	m.Fallback(0, 1, 2, dialect.FailureCredential.Label())
	m.Fallback(0, 1, 0, dialect.FailureCredential.Label())
	m.Fallback(0, 0, 2, dialect.FailureContentPolicy.Label())
	m.Fallback(0, 1, 1, dialect.FailureServer.Label())
	m.Fallback(0, 0, 1, dialect.FailureInvalid.Label())
	m.Fallback(0, 0, 1, NumAIErrorClasses)
	want := map[string]uint64{"openai>anthropic rate_limit": 1, "anthropic>openai credential": 2, "openai>openai content_policy": 1}
	if !maps.Equal(got.counts, want) {
		t.Errorf("counted %v, want %v", got.counts, want)
	}
}

// TestRouteAI checks the counters of the Semantic Cache by result, and that
// a Policy finds the handles of its calls on each Route by their ID.
func TestRouteAI(t *testing.T) {
	got := &ledger{counts: map[string]uint64{}}
	m := NoopRouteAI()
	for i, v := range catalog.AISemanticCacheResults() {
		m.SemanticCache[i] = fakeCounter{got, v}
	}
	for _, r := range []usage.CacheResult{usage.CacheHit, usage.CacheMiss, usage.CacheMiss, usage.CacheBypass, "", "stale"} {
		m.Lookup(0, r)
	}
	if want := (map[string]uint64{"hit": 1, "miss": 2, "bypass": 1}); !maps.Equal(got.counts, want) {
		t.Errorf("lookups %v, want %v", got.counts, want)
	}
	first, second := NoopAICall(), NoopAICall()
	m.PolicyCalls = []AIPolicyCall{{ID: 4, Metrics: first}, {ID: 9, Metrics: second}}
	if m.Call(4) != first || m.Call(9) != second {
		t.Error("Call returns the handles of another call")
	}
	if c := m.Call(5); c == nil || c == first || c == second {
		t.Errorf("Call of a call the Route does not make = %p", c)
	}
}

// TestPolicyAI checks the counters of guardrail decisions by Phase and
// action.
func TestPolicyAI(t *testing.T) {
	got := &ledger{counts: map[string]uint64{}}
	m := NoopPolicyAI()
	for p := range m.Guardrail {
		for i, v := range catalog.AIGuardrailActions() {
			m.Guardrail[p][i] = fakeCounter{got, phase.Phase(p).String() + " " + v}
		}
	}
	for _, g := range []usage.Guardrail{
		{Policy: "pii", Phase: phase.OnRequestBody, Action: usage.GuardrailRedact},
		{Policy: "pii", Phase: phase.OnChunk, Action: usage.GuardrailBlock},
		{Policy: "pii", Phase: phase.OnResponse, Action: usage.GuardrailFlag},
		{Policy: "pii", Phase: phase.OnChunk, Action: usage.GuardrailSkip},
		{Policy: "pii", Phase: phase.OnResponse, Action: "allow"},
		{Policy: "pii", Phase: phase.Count, Action: usage.GuardrailBlock},
	} {
		m.Decided(0, g)
	}
	want := map[string]uint64{"onRequestBody redact": 1, "onChunk block": 1, "onResponse flag": 1, "onChunk skip": 1}
	if !maps.Equal(got.counts, want) {
		t.Errorf("counted %v, want %v", got.counts, want)
	}
}

// TestAINoops checks that the handles of what a resource never records are
// whole: every method records nothing instead of failing on a nil handle.
func TestAINoops(t *testing.T) {
	a := &usage.Attempt{Settlement: usage.SettlementAbandoned, Usage: ai.Usage{Input: 1, CacheRead: 1, CacheWrite: 1, Output: 1, Reasoning: 1}}
	record := func(c *AICallMetrics) {
		for _, s := range []usage.Settlement{usage.SettlementReported, usage.SettlementFailed, usage.SettlementAbandoned, usage.SettlementOversized} {
			for _, currency := range []string{"", "USD"} {
				a.Settlement, a.Currency = s, currency
				c.Settle(0, 5, a)
			}
		}
		c.Estimated(0, 1, 1)
		c.Duration.Record(0, 1)
		c.FirstToken.RecordExemplar(0, 1, Exemplar{})
		c.PerOutputChunk.Record(0, 1)
		c.MarkersDropped.Add(0, 1)
		c.Unfit.Add(0, 1)
	}
	m := NoopAIModel(3)
	if len(m.Candidates) != 3 {
		t.Fatalf("%d candidates, want 3", len(m.Candidates))
	}
	for from := range m.Candidates {
		record(m.Candidates[from])
		for to := range m.Candidates {
			for class := -1; class <= NumAIErrorClasses; class++ {
				m.Fallback(0, from, to, class)
			}
		}
	}
	r := NoopRouteAI()
	r.Lookup(0, usage.CacheHit)
	r.StoreSkipped[AISkipMemory].Add(0, 1)
	record(r.Call(0))
	p := NoopPolicyAI()
	p.Budget[AIBudgetReserved].Add(0, 1)
	p.Decided(0, usage.Guardrail{Phase: phase.OnRequestBody, Action: usage.GuardrailBlock})
	for _, versions := range p.MCP.Messages {
		for _, c := range versions {
			c.Add(0, 1)
		}
	}
	for _, c := range p.MCP.Errors {
		c.Add(0, 1)
	}
	tools := NoopAIMCPTools(2)
	if len(p.MCP.Tools) != 0 || len(tools) != 2 {
		t.Fatalf("%d tools of no Policy and %d, want none and 2", len(p.MCP.Tools), len(tools))
	}
	for _, tool := range tools {
		tool.Duration.Record(0, 1)
		tool.Errors.Add(0, 1)
	}
}
