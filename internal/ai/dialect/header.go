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

// listed reports whether the operator allowed the beta named.
func listed(allowed []string, name string) bool { return name != "" && slices.Contains(allowed, name) }
