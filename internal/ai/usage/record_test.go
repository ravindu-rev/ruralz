// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package usage

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
)

// TestReported: what the calls of a request used is the sum over all their attempts, those
// that lost their final usage included, and a request that asked no provider used nothing.
func TestReported(t *testing.T) {
	attempt := func(s Settlement, u ai.Usage) Attempt {
		return Attempt{Provider: "p", Model: "m", Settlement: s, Usage: u}
	}
	for _, tt := range []struct {
		name  string
		calls []Record
		want  ai.Usage
		asked bool
	}{
		{"no call", nil, ai.Usage{}, false},
		{"calls without an attempt", []Record{{AIModel: "a", Cache: CacheHit}, {AIModel: "b", Guardrails: []Guardrail{{Policy: "g", Action: GuardrailBlock}}}}, ai.Usage{}, false},
		{"an attempt that used nothing", []Record{{AIModel: "a", Attempts: []Attempt{attempt(SettlementFailed, ai.Usage{})}}}, ai.Usage{}, true},
		{"attempts of several calls", []Record{
			{Attempts: []Attempt{attempt(SettlementReported, ai.Usage{Input: 3})}},
			{AIModel: "a", Attempts: []Attempt{
				attempt(SettlementFailed, ai.Usage{}),
				attempt(SettlementInterrupted, ai.Usage{Input: 20, CacheRead: 5}),
				attempt(SettlementReported, ai.Usage{Input: 100, CacheWrite: 7, Output: 40, Reasoning: 30}),
			}},
		}, ai.Usage{Input: 123, CacheRead: 5, CacheWrite: 7, Output: 40, Reasoning: 30}, true},
	} {
		if got, asked := Reported(tt.calls); got != tt.want || asked != tt.asked {
			t.Errorf("%s: %+v, asked a provider: %t, want %+v and %t", tt.name, got, asked, tt.want, tt.asked)
		}
	}
}
