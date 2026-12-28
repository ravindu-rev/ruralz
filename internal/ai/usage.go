// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package ai holds what every part of the AI gateway shares about one call
// of a provider: the usage the provider reported for it
// (docs/architecture/06-ai-llm-gateway.md "Cost tracking and attribution")
// and what a Token Budget is charged for it ("Settlement").
package ai

// Usage is what a provider reported that one call used, whatever names its
// dialect has for the counts. Every count is at least zero and at most
// jsonval.MaxSafeInteger, which whoever reads a provider's report holds it
// to, so the sum over the calls of one request never overflows.
type Usage struct {
	// Input counts the input tokens that were neither read from the Prompt
	// Cache nor written to it. A provider that counts those among its prompt
	// tokens has them subtracted here.
	Input int64
	// CacheRead counts the input tokens read from the Prompt Cache.
	CacheRead int64
	// CacheWrite counts the input tokens written to the Prompt Cache at the
	// provider's default lifetime, ExtendedCacheWrite those written at its
	// longer one.
	CacheWrite, ExtendedCacheWrite int64
	// Output counts the output tokens, reasoning included.
	Output int64
	// Reasoning is the part of Output the provider reported as reasoning. It
	// is reported apart and never counted a second time.
	Reasoning int64
	// WebSearches and WebFetches count the calls of the tools the provider
	// ran itself.
	WebSearches, WebFetches int64
}

// AllInput returns every input token, those read from the Prompt Cache and
// written to it included: what a long prompt is measured by.
func (u Usage) AllInput() int64 {
	return u.Input + u.CacheRead + u.CacheWrite + u.ExtendedCacheWrite
}

// Tokens returns every token of the call, input and output, cached input
// included: what a Token Budget in tokens is charged.
func (u Usage) Tokens() int64 { return u.AllInput() + u.Output }

// Add returns what u and v used together, as the attempts of one request.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		Input: u.Input + v.Input, CacheRead: u.CacheRead + v.CacheRead,
		CacheWrite: u.CacheWrite + v.CacheWrite, ExtendedCacheWrite: u.ExtendedCacheWrite + v.ExtendedCacheWrite,
		Output: u.Output + v.Output, Reasoning: u.Reasoning + v.Reasoning,
		WebSearches: u.WebSearches + v.WebSearches, WebFetches: u.WebFetches + v.WebFetches,
	}
}
