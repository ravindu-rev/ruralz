// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"net/http"
	"slices"
	"strings"
)

// ProviderHeader returns the header fields of a native request that its
// provider gets: content-type, accept, anthropic-version, and the values of
// anthropic-beta and OpenAI-Beta that allowedBetas lists. Whatever else the
// client sent stays with the Node, so no credential, organization or
// project of a client reaches the provider, and no beta the operator has
// not allowed (docs/architecture/06-ai-llm-gateway.md "Native passthrough").
func ProviderHeader(in http.Header, allowedBetas []string) http.Header {
	out := http.Header{}
	for _, name := range []string{"Content-Type", "Accept", "Anthropic-Version"} {
		if v := in.Values(name); len(v) > 0 {
			out[name] = slices.Clone(v)
		}
	}
	for _, name := range []string{"Anthropic-Beta", "Openai-Beta"} {
		var keep []string
		for _, line := range in.Values(name) {
			for v := range strings.SplitSeq(line, ",") {
				if v = strings.TrimSpace(v); listed(allowedBetas, v) && !slices.Contains(keep, v) {
					keep = append(keep, v)
				}
			}
		}
		if len(keep) > 0 {
			out.Set(name, strings.Join(keep, ","))
		}
	}
	return out
}

// ClientHeader returns the header fields of a provider's answer that a client
// gets: how to read the body, whether and when to ask again, what went wrong,
// which request this was, in which time and in which version of the API, and for
// InvokeModel with which latency and tier it was served and how many tokens were
// counted. These are what the SDKs read and what is about this one request alone.
// Whatever else the provider sent stays with the Node: the organization and the
// project of the account, the state of its rate limits, which all callers share, and
// cookies (docs/architecture/06-ai-llm-gateway.md "Native passthrough"). It does not
// depend on the dialect, since a server that speaks the API of another provider has
// fields of both.
func ClientHeader(in http.Header) http.Header {
	out := http.Header{}
	for _, name := range []string{
		"Content-Type", "Content-Encoding", "Content-Length",
		"Retry-After", "Retry-After-Ms", "X-Should-Retry",
		"X-Amzn-Errortype",
		"X-Request-Id", "Request-Id", "X-Amzn-Requestid", "Openai-Processing-Ms", "Openai-Version",
		headerContent, headerLatency, headerTier,
		headerInput, headerOutput, headerCacheRead, headerCacheWrite, headerTook,
	} {
		if v := in.Values(name); len(v) > 0 {
			out[name] = slices.Clone(v)
		}
	}
	return out
}

// Header returns the header fields of an answer that the Node itself writes in the
// format, as an answer out of the Semantic Cache: how to read its body, and for a stream
// of InvokeModel what its chunks hold, which the API says beside it
// (https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_InvokeModelWithResponseStream.html).
func (f Format) Header() http.Header {
	h := http.Header{"Content-Type": {f.Framing("").String()}}
	if f.API == APIInvoke && f.Stream {
		h[headerContent] = []string{"application/json"}
	}
	return h
}

// listed reports whether the operator allowed the beta named.
func listed(allowed []string, name string) bool { return name != "" && slices.Contains(allowed, name) }
