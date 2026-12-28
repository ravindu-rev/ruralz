// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"net/url"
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

// TestCallURL: the path of the API follows that of the base URL, whose query
// stays, and a Gemini path gets no second version.
func TestCallURL(t *testing.T) {
	const vertex = "https://aiplatform.example/v1/projects/p/locations/global/publishers/google"
	for _, tt := range []struct {
		name              string
		dialect           v1alpha1.AIDialect
		base, path, query string
		want              string
	}{
		{"an origin", v1alpha1.AIDialectOpenAI, "https://a.example", "/v1/responses", "", "https://a.example/v1/responses"},
		{"the root", v1alpha1.AIDialectOpenAI, "https://a.example/", "/v1/responses", "", "https://a.example/v1/responses"},
		{"a path", v1alpha1.AIDialectAnthropic, "https://a.example/x", "/v1/messages", "", "https://a.example/x/v1/messages"},
		{"a path with a slash", v1alpha1.AIDialectAnthropic, "https://a.example/x/", "/v1/messages", "", "https://a.example/x/v1/messages"},
		{"an escaped path", v1alpha1.AIDialectOllama, "https://a.example/a%2Fb", "/api/chat", "", "https://a.example/a%2Fb/api/chat"},
		{
			"an escaped model", v1alpha1.AIDialectBedrock, "https://a.example", "/model/arn%3Aaws%2Fx/converse", "",
			"https://a.example/model/arn%3Aaws%2Fx/converse",
		},
		{"the query of the base", v1alpha1.AIDialectMistral, "https://a.example/x?tenant=a%20b", "/v1/models", "", "https://a.example/x/v1/models?tenant=a%20b"},
		{"the query of the call", v1alpha1.AIDialectGemini, "https://a.example", "/v1beta/models/m:streamGenerateContent", "alt=sse", "https://a.example/v1beta/models/m:streamGenerateContent?alt=sse"},
		{"both queries", v1alpha1.AIDialectGemini, "https://a.example?t=1", "/v1/models", "alt=json", "https://a.example/v1/models?t=1&alt=json"},
		{"what no request carries", v1alpha1.AIDialectOpenAI, "https://user:secret@a.example/x#part", "/v1/models", "", "https://a.example/x/v1/models"},
		{"Gemini behind a path", v1alpha1.AIDialectGemini, "https://a.example/google", "/v1beta/models", "", "https://a.example/google/v1beta/models"},
		{"Gemini on Vertex AI", v1alpha1.AIDialectGemini, vertex, "/v1beta/models/m:generateContent", "", vertex + "/models/m:generateContent"},
		{
			"a beta version of Vertex AI", v1alpha1.AIDialectGemini, "https://a.example/v1beta1/publishers/google", "/v1/models/m:embedContent", "",
			"https://a.example/v1beta1/publishers/google/models/m:embedContent",
		},
		{"names that only start as a version", v1alpha1.AIDialectGemini, "https://a.example/v1-eu/v/vertex", "/v1beta/models", "", "https://a.example/v1-eu/v/vertex/v1beta/models"},
		{"a version in the base of another dialect", v1alpha1.AIDialectOpenAI, "https://a.example/v1", "/v1/models", "", "https://a.example/v1/v1/models"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base, err := ParseBaseURL(tt.base)
			if err != nil {
				t.Fatal(err)
			}
			before := *base
			got, err := CallURL(tt.dialect, base, tt.path, tt.query)
			if err != nil || got.String() != tt.want {
				t.Errorf("CallURL = %v, %v; want %s", got, err, tt.want)
			}
			if *base != before {
				t.Errorf("CallURL changed the base URL to %v", base)
			}
		})
	}
	if u, err := CallURL(v1alpha1.AIDialectOpenAI, &url.URL{Scheme: "https", Host: "a.example"}, "/%zz", ""); err == nil {
		t.Errorf("CallURL of a path that is no escaped path = %v, want an error", u)
	}
}
