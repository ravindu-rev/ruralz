// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package provider

import (
	"errors"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestDialectFacts: what each dialect offers, per dialect, so a dialect
// added later has to be placed here.
func TestDialectFacts(t *testing.T) {
	search, fetch := v1alpha1.AIServerToolWebSearch, v1alpha1.AIServerToolWebFetch
	tests := []struct {
		dialect           v1alpha1.AIDialect
		embeds, moderates bool
		beta              string
		tools             []v1alpha1.AIServerTool
	}{
		{v1alpha1.AIDialectOpenAI, true, true, "OpenAI-Beta", []v1alpha1.AIServerTool{search}},
		{v1alpha1.AIDialectAnthropic, false, false, "Anthropic-Beta", []v1alpha1.AIServerTool{search, fetch}},
		{v1alpha1.AIDialectGemini, true, false, "", nil},
		{v1alpha1.AIDialectBedrock, false, false, "", nil},
		{v1alpha1.AIDialectMistral, true, true, "", nil},
		{v1alpha1.AIDialectOllama, true, false, "", nil},
	}
	for _, tt := range tests {
		t.Run(string(tt.dialect), func(t *testing.T) {
			if got := Embeds(tt.dialect); got != tt.embeds {
				t.Errorf("Embeds = %v, want %v", got, tt.embeds)
			}
			if got := Moderates(tt.dialect); got != tt.moderates {
				t.Errorf("Moderates = %v, want %v", got, tt.moderates)
			}
			if got := BetaHeader(tt.dialect); got != tt.beta {
				t.Errorf("BetaHeader = %q, want %q", got, tt.beta)
			}
			if got := ServerTools(tt.dialect); !slices.Equal(got, tt.tools) {
				t.Errorf("ServerTools = %v, want %v", got, tt.tools)
			}
		})
	}
}

// TestCredentialHeader: the fields that authenticate to a provider, in any
// letter case, and names that only look like one.
func TestCredentialHeader(t *testing.T) {
	for _, name := range []string{
		"authorization", "Authorization", "AUTHORIZATION", "x-api-key", "X-Api-Key", "x-goog-api-key",
		"X-Goog-Api-Key", "x-amz-date", "X-Amz-Security-Token", "X-AMZ-", "x-amz-anything",
	} {
		if !CredentialHeader(name) {
			t.Errorf("CredentialHeader(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"", "x-amz", "x-amzn-requestid", "proxy-authorization", "x-api-key-id", "x-goog-user-project", "anthropic-version",
	} {
		if CredentialHeader(name) {
			t.Errorf("CredentialHeader(%q) = true, want false", name)
		}
	}
}

// TestKeyHeader: the field that takes the API key, per dialect, which is a
// credential header no Policy and no client may set.
func TestKeyHeader(t *testing.T) {
	for _, tt := range []struct {
		dialect     v1alpha1.AIDialect
		name, value string
	}{
		{v1alpha1.AIDialectOpenAI, "Authorization", "Bearer k"},
		{v1alpha1.AIDialectAnthropic, "X-Api-Key", "k"},
		{v1alpha1.AIDialectGemini, "X-Goog-Api-Key", "k"},
		{v1alpha1.AIDialectBedrock, "Authorization", "Bearer k"},
		{v1alpha1.AIDialectMistral, "Authorization", "Bearer k"},
		{v1alpha1.AIDialectOllama, "Authorization", "Bearer k"},
	} {
		name, value := KeyHeader(tt.dialect, "k")
		if name != tt.name || value != tt.value {
			t.Errorf("KeyHeader(%s) = %q, %q; want %q, %q", tt.dialect, name, value, tt.name, tt.value)
		}
		if !CredentialHeader(name) {
			t.Errorf("CredentialHeader(%q) = false for the key of %s", name, tt.dialect)
		}
	}
}

// TestKey: the key without the white space around it, and no key where it is
// empty or holds what no header field carries as it is.
func TestKey(t *testing.T) {
	for _, tt := range []struct{ name, value, want string }{
		{"a key", "sk-1.~", "sk-1.~"},
		{"the line of a key file", " \tsk-1\r\n", "sk-1"},
		{"nothing", "", ""},
		{"white space alone", " \r\n", ""},
		{"a space within", "sk 1", ""},
		{"a second line", "sk-1\nsk-2", ""},
		{"a control byte", "sk-\x7f", ""},
		{"a letter outside ASCII", "sk-\u00e9", ""},
	} {
		got, err := Key([]byte(tt.value))
		if got != tt.want || (err == nil) != (tt.want != "") || (err != nil && !errors.Is(err, ErrKey)) {
			t.Errorf("%s: Key = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

// TestParseBaseURL: only an https URL with a host is a base URL.
func TestParseBaseURL(t *testing.T) {
	for _, raw := range []string{"https://llm.example", "HTTPS://llm.example:8443/v1", "https://[2001:db8::1]/"} {
		if u, err := ParseBaseURL(raw); err != nil || u == nil {
			t.Errorf("ParseBaseURL(%q) = %v, %v; want a URL", raw, u, err)
		}
	}
	for _, raw := range []string{
		"", "http://llm.example", "llm.example", "https:", "https://", "https:///v1", "https:llm.example",
		"https://llm.example:port", "//llm.example", "ftp://llm.example", "https://:443", "https://llm example",
	} {
		if u, err := ParseBaseURL(raw); !errors.Is(err, ErrNotHTTPS) || u != nil {
			t.Errorf("ParseBaseURL(%q) = %v, %v; want ErrNotHTTPS", raw, u, err)
		}
	}
}

// TestPriced: a price is an entry of the model with an input and an output
// price; a free model prices both at zero.
func TestPriced(t *testing.T) {
	price := func(s string) *v1alpha1.Decimal { d := v1alpha1.Decimal(s); return &d }
	p := &v1alpha1.AIProviderSpec{Pricing: &v1alpha1.Pricing{Currency: "EUR", Version: "1", Models: []v1alpha1.ModelPrice{
		{Model: "full", InputPerMillionTokens: price("3.00"), OutputPerMillionTokens: price("15.00")},
		{Model: "free", InputPerMillionTokens: price("0"), OutputPerMillionTokens: price("0")},
		{Model: "input", InputPerMillionTokens: price("3.00")},
		{Model: "output", OutputPerMillionTokens: price("15.00")},
		{Model: "cached", CachedInputPerMillionTokens: price("0.30")},
	}}}
	tests := []struct {
		name  string
		spec  *v1alpha1.AIProviderSpec
		model string
		want  bool
	}{
		{"both prices", p, "full", true},
		{"both prices zero", p, "free", true},
		{"no output price", p, "input", false},
		{"no input price", p, "output", false},
		{"cached input alone", p, "cached", false},
		{"no entry of the model", p, "other", false},
		{"no price table", &v1alpha1.AIProviderSpec{}, "full", false},
		{"no provider", nil, "full", false},
	}
	for _, tt := range tests {
		currency, ok := Priced(tt.spec, tt.model)
		want := ""
		if tt.want {
			want = "EUR"
		}
		if ok != tt.want || currency != want {
			t.Errorf("%s: Priced = %q, %v; want %q, %v", tt.name, currency, ok, want, tt.want)
		}
	}
	if e := Price(p, "input"); e == nil || e.Model != "input" {
		t.Errorf("Price(input) = %+v, want its entry", e)
	}
}
