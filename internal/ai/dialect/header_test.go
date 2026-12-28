// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"maps"
	"net/http"
	"slices"
	"testing"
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
			[]string{"content-type", "x-amzn-requestid", "x-amzn-errortype"},
			[]string{"x-amzn-trace-id", "x-amz-apigw-id"},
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
