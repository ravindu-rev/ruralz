// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package usage_test

import (
	"fmt"
	"os"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// A Node fills one Record per model call in onLog. Here the first candidate
// answered with an error status, and the second one served the request.
func ExampleAppend() {
	input, output := v1alpha1.Decimal("3"), v1alpha1.Decimal("15")
	table, err := price.NewTable(&v1alpha1.Pricing{
		Currency: "USD", Version: "2026-09-01",
		Models: []v1alpha1.ModelPrice{{Model: "claude-sonnet-4-5", InputPerMillionTokens: &input, OutputPerMillionTokens: &output}},
	})
	if err != nil {
		_, _ = fmt.Fprintln(os.Stdout, err)
		return
	}

	served := usage.Attempt{
		Candidate: "backup", Provider: "anthropic-prod", Model: "claude-sonnet-4-5",
		Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 2000, Output: 512},
	}
	if m, ok := table.Model(served.Model); ok {
		served.Currency, served.PricingVersion = table.Currency(), table.Version()
		served.Cost, served.Approximate = m.Cost(served.Usage, false)
	}
	line := usage.Append([]byte(`"ai":`), []usage.Record{{
		AIModel: "support-chat",
		Cache:   usage.CacheMiss,
		Attempts: []usage.Attempt{
			{Candidate: "primary", Provider: "openai-prod", Model: "gpt-4.1-mini", Settlement: usage.SettlementFailed},
			served,
		},
	}})
	_, _ = fmt.Fprintln(os.Stdout, string(line))
	// Output:
	// "ai":[{"aimodel":"support-chat","cache":"miss","attempts":[{"candidate":"primary","provider":"openai-prod","model":"gpt-4.1-mini","settlement":"failed"},{"candidate":"backup","provider":"anthropic-prod","model":"claude-sonnet-4-5","settlement":"reported","input":2000,"output":512,"currency":"USD","pricing_version":"2026-09-01","cost":"0.01368"}]}]
}
