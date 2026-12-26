// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package provider says where the Node calls the LLM provider account that
// an AIProvider describes
// (docs/architecture/02-configuration-model.md "AIProvider"). Validation
// binds the account's secrets to that place, and the Node sends them
// nowhere else.
package provider

import (
	"github.com/ravindu-rev/ruralz/internal/awspartition"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// BaseURL returns the base URL the Node calls the provider p at: its
// baseUrl, else the public API of its dialect, which for bedrock is that of
// the AWS Region credentials.sigv4 signs for. It is "" where nothing names
// one: an ollama server runs where its operator puts it, and the API key of
// a bedrock provider tells no Region.
func BaseURL(p *v1alpha1.AIProviderSpec) string {
	if p.BaseURL != "" {
		return p.BaseURL
	}
	switch p.Dialect {
	case v1alpha1.AIDialectOpenAI:
		return "https://api.openai.com"
	case v1alpha1.AIDialectAnthropic:
		return "https://api.anthropic.com"
	case v1alpha1.AIDialectGemini:
		return "https://generativelanguage.googleapis.com"
	case v1alpha1.AIDialectMistral:
		return "https://api.mistral.ai"
	case v1alpha1.AIDialectBedrock:
		if p.Credentials == nil || p.Credentials.SigV4 == nil || p.Credentials.SigV4.Region == "" {
			return ""
		}
		region := p.Credentials.SigV4.Region
		return "https://bedrock-runtime." + region + "." + awspartition.Domain(region)
	default:
		return ""
	}
}
