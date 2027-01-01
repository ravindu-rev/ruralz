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

// TestCallURL: the path of the API follows that of the base URL, and a Gemini
// path gets no second version.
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
		{"the query of the call", v1alpha1.AIDialectGemini, "https://a.example", "/v1beta/models/m:streamGenerateContent", "alt=sse", "https://a.example/v1beta/models/m:streamGenerateContent?alt=sse"},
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

// TestRunsGuardrails: the runtime endpoints of Amazon Bedrock run the guardrail that a request
// in the API of OpenAI names, under each name that AWS gives them. A server behind another
// name, one that only looks like them and a provider of another dialect do not.
func TestRunsGuardrails(t *testing.T) {
	for base, want := range map[string]bool{
		"https://bedrock-runtime.eu-west-1.amazonaws.com/openai":                          true,
		"https://bedrock-runtime.eu-west-1.amazonaws.com:443/openai":                      true,
		"https://Bedrock-Runtime.EU-West-1.AmazonAWS.com./openai":                         true,
		"https://bedrock-runtime-fips.us-gov-west-1.amazonaws.com/openai":                 true,
		"https://bedrock-runtime.eu-west-1.api.aws/openai":                                true,
		"https://bedrock-runtime.eusc-de-east-1.amazonaws.eu/openai":                      true,
		"https://vpce-0a1b-2c3d.bedrock-runtime.eu-west-1.vpce.amazonaws.com/openai":      true,
		"https://vpce-0a1b-2c3d-eu-west-1a.bedrock-runtime.eu-west-1.vpce.amazonaws.com/": true,

		"":                       false,
		"https://api.openai.com": false,
		"https://bedrock-mantle.eu-west-1.api.aws":                                      false,
		"https://bedrock.eu-west-1.amazonaws.com/openai":                                false,
		"https://bedrock-runtime.eu-west-1.amazonaws.com.example/openai":                false,
		"https://bedrock-runtime.eusc-de-east-1.amazonaws.com/openai":                   false,
		"https://bedrock-runtime.example/openai":                                        false,
		"https://eu-west-1.amazonaws.com/openai":                                        false,
		"https://a.bedrock-runtime.eu-west-1.amazonaws.com/openai":                      false,
		"https://vpce-0a1b-2c3d.bedrock-runtime.eu-west-1.amazonaws.com/openai":         false,
		"https://vpce-0a1b-2c3d.bedrock-runtime.eu-west-1.vpce.amazonaws.com.example/x": false,
		"https://[::1]/openai":                                                          false,
	} {
		if got := RunsGuardrails(&v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI, BaseURL: base}); got != want {
			t.Errorf("%q runs guardrails: %v, want %v", base, got, want)
		}
	}
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectAnthropic} {
		if RunsGuardrails(&v1alpha1.AIProviderSpec{Dialect: d, BaseURL: "https://bedrock-runtime.eu-west-1.amazonaws.com"}) {
			t.Errorf("a provider of dialect %s runs the guardrail of the API of OpenAI", d)
		}
	}
}
