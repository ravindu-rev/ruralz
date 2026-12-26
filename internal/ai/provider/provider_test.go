// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestBaseURL: an authored baseUrl wins, every other dialect has its public
// API, bedrock that of the Region its signature names, and a provider
// without a place to be called at has none.
func TestBaseURL(t *testing.T) {
	sigv4 := func(region string) *v1alpha1.AICredentials {
		return &v1alpha1.AICredentials{SigV4: &v1alpha1.AISigV4{Region: region, Source: v1alpha1.SigV4CredentialsInstanceMetadata}}
	}
	tests := []struct {
		name string
		spec v1alpha1.AIProviderSpec
		want string
	}{
		{"openai", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI}, "https://api.openai.com"},
		{"anthropic", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectAnthropic}, "https://api.anthropic.com"},
		{"gemini", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectGemini}, "https://generativelanguage.googleapis.com"},
		{"mistral", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectMistral}, "https://api.mistral.ai"},
		{"bedrock by its signature's Region", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock, Credentials: sigv4("eu-central-1")}, "https://bedrock-runtime.eu-central-1.amazonaws.com"},
		{"bedrock in another partition", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock, Credentials: sigv4("eusc-de-east-1")}, "https://bedrock-runtime.eusc-de-east-1.amazonaws.eu"},
		{"bedrock with an API key", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock, Credentials: &v1alpha1.AICredentials{APIKey: &v1alpha1.SecretValue{}}}, ""},
		{"bedrock without credentials", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectBedrock}, ""},
		{"ollama", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOllama}, ""},
		{"authored", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectAnthropic, BaseURL: "https://proxy.example/anthropic"}, "https://proxy.example/anthropic"},
	}
	for _, tt := range tests {
		if got := BaseURL(&tt.spec); got != tt.want {
			t.Errorf("%s: BaseURL = %q, want %q", tt.name, got, tt.want)
		}
	}
}
