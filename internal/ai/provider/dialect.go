// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"bytes"
	"errors"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Embeds reports whether the dialect d has an embedding operation
// (docs/architecture/06-ai-llm-gateway.md "Native APIs, caps and events"),
// which an ai.semantic-cache Policy needs of its provider.
func Embeds(d v1alpha1.AIDialect) bool {
	switch d {
	case v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectGemini, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama:
		return true
	default:
		return false
	}
}

// Moderates reports whether the dialect d has a moderation operation,
// POST /v1/moderations, which a moderation detector of an ai.guardrail
// Policy needs of its provider
// (docs/architecture/06-ai-llm-gateway.md "Guardrail hooks").
func Moderates(d v1alpha1.AIDialect) bool {
	return d == v1alpha1.AIDialectOpenAI || d == v1alpha1.AIDialectMistral
}

// BetaHeader returns the header field in which the dialect d takes the
// beta features a client asks for, whose values an AIProvider's
// allowedBetas lists; "" for a dialect without one.
func BetaHeader(d v1alpha1.AIDialect) string {
	switch d {
	case v1alpha1.AIDialectOpenAI:
		return "OpenAI-Beta"
	case v1alpha1.AIDialectAnthropic:
		return "Anthropic-Beta"
	default:
		return ""
	}
}

// ServerTools returns the server tools whose calls the usage of the
// dialect d counts, in the order of the configuration model; none for a
// dialect that reports no such calls
// (docs/architecture/06-ai-llm-gateway.md "Cost tracking and
// attribution").
func ServerTools(d v1alpha1.AIDialect) []v1alpha1.AIServerTool {
	switch d {
	case v1alpha1.AIDialectOpenAI:
		return []v1alpha1.AIServerTool{v1alpha1.AIServerToolWebSearch}
	case v1alpha1.AIDialectAnthropic:
		return []v1alpha1.AIServerTool{v1alpha1.AIServerToolWebSearch, v1alpha1.AIServerToolWebFetch}
	default:
		return nil
	}
}

// amzPrefix starts the header fields AWS signs and authenticates with.
const amzPrefix = "x-amz-"

// CredentialHeader reports whether name is, in any letter case, a header
// field that authenticates to a provider: authorization, x-api-key,
// x-goog-api-key or one that starts with x-amz-. No Policy of an ai
// Upstream reads or sets one, and none that a client sends reaches a
// provider (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries").
func CredentialHeader(name string) bool {
	if len(name) >= len(amzPrefix) && strings.EqualFold(name[:len(amzPrefix)], amzPrefix) {
		return true
	}
	return slices.ContainsFunc([]string{"authorization", "x-api-key", "x-goog-api-key"}, func(h string) bool {
		return strings.EqualFold(name, h)
	})
}

// ErrKey refuses a credentials.apiKey that is no key; it does not repeat it.
var ErrKey = errors.New("credentials.apiKey is empty or holds a character that no key has")

// Key returns the API key in value, what the secret of credentials.apiKey
// holds, without the white space around it, as a key file ends with a
// newline. An empty key, and one with anything but visible ASCII, which no
// header field could carry as it is, is ErrKey.
func Key(value []byte) (string, error) {
	key := bytes.TrimSpace(value)
	if len(key) == 0 || slices.ContainsFunc(key, func(b byte) bool { return b <= ' ' || b > '~' }) {
		return "", ErrKey
	}
	return string(key), nil
}

// KeyHeader returns the header field that carries key, the API key of a
// provider of dialect d, and its value: x-api-key for anthropic
// (https://platform.claude.com/docs/en/api/overview), x-goog-api-key for
// gemini (https://ai.google.dev/gemini-api/docs/api-key), and a bearer
// token in authorization for openai, mistral, a proxy in front of ollama
// and an API key of Amazon Bedrock
// (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries").
//
// Anthropic's own API takes a key as a bearer token too. x-api-key is the
// field that Microsoft Foundry, which serves the same dialect, takes one in
// as well, while it reads a bearer token as one of Entra ID
// (https://platform.claude.com/docs/en/build-with-claude/claude-in-microsoft-foundry).
func KeyHeader(d v1alpha1.AIDialect, key string) (name, value string) {
	switch d {
	case v1alpha1.AIDialectAnthropic:
		return "X-Api-Key", key
	case v1alpha1.AIDialectGemini:
		return "X-Goog-Api-Key", key
	default:
		return "Authorization", "Bearer " + key
	}
}

// Price returns the entry of p's price table for the provider model
// named model; nil when the account has none.
func Price(p *v1alpha1.AIProviderSpec, model string) *v1alpha1.ModelPrice {
	if p == nil || p.Pricing == nil {
		return nil
	}
	for i := range p.Pricing.Models {
		if p.Pricing.Models[i].Model == model {
			return &p.Pricing.Models[i]
		}
	}
	return nil
}

// Priced returns the currency that p prices the provider model named model
// in, and whether it prices it: an estimate and a reservation multiply
// input and output tokens, so an entry without one of the two prices is no
// price (docs/architecture/06-ai-llm-gateway.md "Shared and currency
// budgets").
func Priced(p *v1alpha1.AIProviderSpec, model string) (currency string, ok bool) {
	e := Price(p, model)
	if e == nil || e.InputPerMillionTokens == nil || e.OutputPerMillionTokens == nil {
		return "", false
	}
	return p.Pricing.Currency, true
}
