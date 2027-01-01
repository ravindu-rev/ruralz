// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestClientHeader: of the fields that each API documents for its answers the client
// gets those that the SDKs read and those about the one request, and none that say
// something of the account (docs/architecture/06-ai-llm-gateway.md "Native
// passthrough").
func TestClientHeader(t *testing.T) {
	for _, tc := range []struct {
		name string
		// kept and left are the fields that go on and those that stay.
		kept, left []string
	}{
		{
			"openai",
			[]string{"content-type", "content-length", "x-request-id", "openai-processing-ms", "openai-version", "retry-after", "retry-after-ms", "x-should-retry"},
			[]string{
				"openai-organization", "openai-project", "x-ratelimit-limit-requests", "x-ratelimit-remaining-tokens", "x-ratelimit-reset-requests",
				"x-ratelimit-remaining-project-tokens", "set-cookie", "cf-ray", "server", "access-control-expose-headers",
			},
		},
		{
			"anthropic",
			[]string{"content-type", "content-encoding", "request-id", "retry-after", "x-should-retry"},
			[]string{
				"anthropic-organization-id", "anthropic-workspace-id", "anthropic-ratelimit-requests-limit", "anthropic-ratelimit-tokens-remaining",
				"anthropic-ratelimit-input-tokens-reset", "anthropic-priority-input-tokens-remaining", "anthropic-fast-input-tokens-remaining", "via",
			},
		},
		{
			"anthropic on AWS",
			[]string{"content-type", "request-id", "x-amzn-requestid"},
			[]string{"anthropic-organization-id"},
		},
		{
			"bedrock",
			[]string{
				"content-type", "x-amzn-requestid", "x-amzn-errortype",
				"x-amzn-bedrock-content-type", "x-amzn-bedrock-performanceconfig-latency", "x-amzn-bedrock-service-tier",
				"x-amzn-bedrock-input-token-count", "x-amzn-bedrock-output-token-count", "x-amzn-bedrock-invocation-latency",
				"x-amzn-bedrock-cache-read-input-token-count", "x-amzn-bedrock-cache-write-input-token-count",
			},
			[]string{"x-amzn-trace-id", "x-amz-apigw-id", "x-amzn-bedrock-of-the-account"},
		},
		{
			"gemini",
			[]string{"content-type"},
			[]string{"alt-svc", "server-timing", "x-goog-project", "cache-control", "vary"},
		},
		{
			"mistral",
			[]string{"content-type", "retry-after", "retry-after-ms"},
			[]string{"x-ratelimit-limit-req-minute", "x-ratelimit-remaining-tokens-minute", "x-kong-upstream-latency"},
		},
		{"ollama", []string{"content-type", "retry-after"}, []string{"date", "x-build-time"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, want := http.Header{}, http.Header{}
			for _, name := range slices.Concat(tc.kept, tc.left) {
				in.Add(name, "a value of "+name)
				in.Add(name, "and another one")
			}
			for _, name := range tc.kept {
				want[http.CanonicalHeaderKey(name)] = []string{"a value of " + name, "and another one"}
			}
			got := ClientHeader(in)
			if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
				t.Errorf("ClientHeader() = %v, want %v", got, want)
			}
			for name := range got {
				got[name][0] = "changed"
			}
			if v := in.Get("Content-Type"); v != "a value of content-type" {
				t.Errorf("the client's header shares the values of the provider's, which now holds %q", v)
			}
		})
	}
}

// TestHeaderOfAnAnswer: an answer that the Node writes says how to read it, as one of the
// provider does, and a stream of InvokeModel also what its chunks hold.
func TestHeaderOfAnAnswer(t *testing.T) {
	const (
		document = "application/json"
		sse      = "text/event-stream"
		events   = "application/vnd.amazon.eventstream"
	)
	for _, tc := range []struct {
		name string
		f    Format
		want http.Header
	}{
		{"Chat Completions", Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat}, http.Header{"Content-Type": {document}}},
		{"a stream of Chat Completions", Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, Stream: true}, http.Header{"Content-Type": {sse}}},
		{"a stream of Responses", Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Stream: true}, http.Header{"Content-Type": {sse}}},
		{"a stream of Messages", Format{Dialect: v1alpha1.AIDialectAnthropic, API: APIMessages, Stream: true}, http.Header{"Content-Type": {sse}}},
		{"a stream of Gemini", Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Stream: true}, http.Header{"Content-Type": {sse}}},
		{"a stream of Gemini as an array", Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Stream: true, Array: true}, http.Header{"Content-Type": {document}}},
		{"a stream of Ollama", Format{Dialect: v1alpha1.AIDialectOllama, API: APIOllama, Stream: true}, http.Header{"Content-Type": {"application/x-ndjson"}}},
		{"Converse", Format{Dialect: v1alpha1.AIDialectBedrock, API: APIConverse}, http.Header{"Content-Type": {document}}},
		{"ConverseStream", Format{Dialect: v1alpha1.AIDialectBedrock, API: APIConverse, Stream: true}, http.Header{"Content-Type": {events}}},
		{"InvokeModel", Format{Dialect: v1alpha1.AIDialectBedrock, API: APIInvoke}, http.Header{"Content-Type": {document}}},
		{
			"InvokeModelWithResponseStream",
			Format{Dialect: v1alpha1.AIDialectBedrock, API: APIInvoke, Stream: true},
			http.Header{"Content-Type": {events}, "X-Amzn-Bedrock-Content-Type": {document}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.f.Header(); !maps.EqualFunc(got, tc.want, slices.Equal[[]string]) {
				t.Errorf("Header() = %v, want %v", got, tc.want)
			}
		})
	}
}
