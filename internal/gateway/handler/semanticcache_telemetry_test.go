// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestTelemetryOfSemanticCache: what a Node tells of the requests to a Route with
// ai.semantic-cache. Their usage records say what the cache has answered, and each embedding
// of a question has one of its own, which names no AIModel, and moves the metrics of the
// Route with an empty aimodel. A hit has no attempt at a candidate, and so no span of one,
// and no text under captureContent. What the client of a miss gets goes to the span of the
// attempt and to the cache.
func TestTelemetryOfSemanticCache(t *testing.T) {
	const (
		embedded = `{"attempts":[{"provider":"embedder","model":"embed","settlement":"reported","input":2,"currency":"USD","pricing_version":"7","cost":"0.00002"}]}`
		moved    = `
			cost_total chat//embedder/embed//USD 4e-05
			cost_total chat/chat/acme/acme-model//USD 4e-05
			request_duration_seconds /embedder/embed 2x 0
			request_duration_seconds chat/acme/acme-model 2x 0
			semantic_cache_requests_total chat/bypass 1
			semantic_cache_requests_total chat/hit 1
			semantic_cache_requests_total chat/miss 1
			settlements_total acme/acme-model 2
			settlements_total embedder/embed 2
			tokens_total chat//embedder/embed/input 4
			tokens_total chat/chat/acme/acme-model/input 4
			tokens_total chat/chat/acme/acme-model/output 4`
	)
	answered := attempted("acme", "reported", `"input":2,"output":2`, "0.00002")
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream %t", stream), func(t *testing.T) {
			// The stream of a hit has no part in the times of a provider.
			moved, attempt := moved, "upstream in server: candidate=acme operation.name=chat provider.name=openai provider=acme request.model=acme-model "
			if stream {
				moved += `
					time_per_output_chunk_seconds chat/acme/acme-model 4x 0
					time_to_first_token_seconds chat/acme/acme-model 2x 0`
				attempt += "request.stream=true "
			}
			store, connect := newVectorStore(t)
			n := newMeteredNode(t, "", connect)
			n.accounts()
			n.answer("acme", mockai.Answer{Text: []string{"Hello", " there."}})
			n.provider("embedder", v1alpha1.AIDialectOpenAI, `pricing: {currency: USD, version: "7", models: [{model: embed, inputPerMillionTokens: "10", outputPerMillionTokens: "0"}]}`)
			n.serve(
				aiModel("chat", "captureContent: true, cache: {semantic: {similarityThreshold: 0.9, ttl: 1h}}", "acme"),
				aiUpstream(v1alpha1.AISurfaceOpenAI, "", "chat"), aiRoute("", "keys", "answers"), consumer("ann"),
				document("Policy", "keys", "{type: auth.api-key, config: {header: "+clientKey+"}}"),
				document("Policy", "answers", "{type: ai.semantic-cache, config: {embedding: {provider: embedder, model: embed, dimensions: 16}}}"),
			)
			for i, content := range []string{`"Say hello."`, `"Say hello."`, `[{"type":"text","text":"Say hello."},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]`} {
				res := n.do(n.chatRequest(fmt.Sprintf(`{"model":"chat","stream":%t,"messages":[{"role":"user","content":%s}]}`, stream, content), clientKey, "key-of-ann"))
				if got := answeredWith(res.Body.String()); res.Code != http.StatusOK || got != "Hello there." {
					t.Fatalf("the request %d gets %d %q, want the answer of the model", i+1, res.Code, got)
				}
				if i > 0 {
					continue
				}
				if e := <-store.written; !strings.Contains(string(e.Entry.Completion), "Hello there.") {
					t.Errorf("the entry is %s, want what the client has got", e.Entry.Completion)
				}
			}
			var records []string
			for _, r := range n.alog.Records() {
				records = append(records, string(usage.Append(nil, r.AI)))
			}
			wantLines(t, "the usage records", records, []string{
				`[{"aimodel":"chat","cache":"miss","attempts":[` + answered + `]},` + embedded + `]`,
				`[{"aimodel":"chat","cache":"hit"},` + embedded + `]`,
				`[{"aimodel":"chat","cache":"bypass","attempts":[` + answered + `]}]`,
			})
			wantLines(t, "the metrics that have moved", n.moved(), sortedLines(moved))
			wantLines(t, "the spans", n.traced(), []string{
				"server: candidates=[chat/acme] request.model=chat",
				attempt + `response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=2 asks "Say hello." says "Hello there."`,
				"server: request.model=chat",
				"server: candidates=[chat/acme] request.model=chat",
				attempt + `response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=2 asks "Say hello.<blob>" says "Hello there."`,
			})
		})
	}
}
