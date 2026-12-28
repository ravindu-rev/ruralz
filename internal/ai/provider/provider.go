// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package provider says what the Node knows of the LLM provider account
// that an AIProvider describes
// (docs/architecture/02-configuration-model.md "AIProvider"): where it is
// called, what its dialect offers, which header fields hold credentials
// and what it prices. Validation binds the account's secrets to the place
// it is called at, and the Node sends them nowhere else.
package provider

import (
	"errors"
	"net/url"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/awspartition"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// ErrNotHTTPS is a base URL the Node never calls: one that is no absolute
// https URL with a host. The caller names the field.
var ErrNotHTTPS = errors.New("is not an https URL")

// ParseBaseURL parses raw, the base URL of a provider, and refuses with
// ErrNotHTTPS one that is not an https URL with a host: every call to a
// provider runs over TLS
// (docs/architecture/06-ai-llm-gateway.md "Credentials and trust
// boundaries").
func ParseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return nil, ErrNotHTTPS
	}
	return u, nil
}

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
