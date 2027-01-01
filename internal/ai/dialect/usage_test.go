// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// readAll reads payloads, each the JSON text of one event, as the stream of
// f, and returns how the answer ended. An empty framing of the format reads
// them as one document each.
func readAll(tb testing.TB, f Format, payloads ...string) *Outcome {
	tb.Helper()
	framing := f.Framing("")
	r := NewReader(f, framing, AnswerOptions{})
	for _, p := range payloads {
		frame := []byte(p)
		switch framing {
		case FramingSSE:
			frame = []byte("data: " + p + "\n\n")
		case FramingEvents:
			frame = encodeEvents(tb, []byte("event "+p))
		default:
		}
		if _, err := r.Read(frame); err != nil {
			tb.Fatalf("%s: %v", p, err)
		}
	}
	return &r.Outcome
}

// TestUsagePlacement: the usage of an answer is the same wherever its
// provider puts it, and it is final only once the provider can add nothing
// to it.
func TestUsagePlacement(t *testing.T) {
	chat := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, Operation: OpGenerate, Stream: true}
	responses := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate, Stream: true}
	messages := Format{Dialect: v1alpha1.AIDialectAnthropic, API: APIMessages, Operation: OpGenerate, Stream: true}
	gemini := Format{Dialect: v1alpha1.AIDialectGemini, API: APIGemini, Operation: OpGenerate, Stream: true}
	converse := Format{Dialect: v1alpha1.AIDialectBedrock, API: APIConverse, Operation: OpGenerate, Stream: true}
	ollama := Format{Dialect: v1alpha1.AIDialectOllama, API: APIOllama, Operation: OpGenerate, Stream: true}
	whole := func(f Format) Format { f.Stream = false; return f }
	extended := func(f Format) Format { f.ExtendedCache = true; return f }

	const (
		chatText  = `{"choices":[{"index":0,"delta":{"role":"assistant","content":"a"},"finish_reason":null}],"usage":null}`
		chatStop  = `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
		chatCount = `"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":4}}`

		messagesStart = `{"type":"message_start","message":{"id":"m","content":[],"usage":{"input_tokens":10,"cache_creation_input_tokens":6,"cache_read_input_tokens":4,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":4},"output_tokens":1}}}`
		messagesText  = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`
		messagesEnd   = `{"type":"message_stop"}`

		geminiText = `{"candidates":[{"content":{"parts":[{"text":"a"}]}}]}`
	)
	chatUsage := ai.Usage{Input: 6, CacheRead: 4, Output: 5}
	messagesUsage := ai.Usage{Input: 10, CacheRead: 4, CacheWrite: 2, ExtendedCacheWrite: 4, Output: 9}
	geminiUsage := ai.Usage{Input: 10, Output: 9, Reasoning: 2}

	for _, c := range []struct {
		name     string
		format   Format
		payloads []string
		state    UsageState
		want     ai.Usage
	}{
		{"Chat, a chunk of its own", chat, []string{chatText, chatStop, `{"choices":[],` + chatCount + `}`, `[DONE]`}, UsageFinal, chatUsage},
		{"Chat, a chunk of its own without choices", chat, []string{chatText, chatStop, `{` + chatCount + `}`, `[DONE]`}, UsageFinal, chatUsage},
		{"Chat, a chunk of its own before the reason", chat, []string{chatText, `{"choices":[],` + chatCount + `}`, chatStop, `[DONE]`}, UsageFinal, chatUsage},
		{"Chat, the chunk with the reason", chat, []string{chatText, `{"choices":[{"index":0,"delta":{"content":""},"finish_reason":"stop"}],` + chatCount + `}`, `[DONE]`}, UsageFinal, chatUsage},
		{"Chat, a chunk with a choice after the reason", chat, []string{chatText, chatStop, `{"choices":[{"index":0,"delta":{},"finish_reason":null}],` + chatCount + `}`}, UsageFinal, chatUsage},
		{"Chat, every chunk", chat, []string{
			`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":4}}}`,
			`{"choices":[{"index":0,"delta":{"content":"b"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		}, UsageFinal, chatUsage},
		{"Chat, the last chunk with text", chat, []string{
			`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}],` + chatCount + `}`, chatStop, `[DONE]`,
		}, UsageFinal, chatUsage},
		{"Chat, every chunk of a stream cut off", chat, []string{
			`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":1}}`,
		}, UsagePartial, ai.Usage{Input: 10, Output: 1}},
		{"Chat, none", chat, []string{chatText, chatStop, `[DONE]`}, UsageNone, ai.Usage{}},
		{"Chat, whole", whole(chat), []string{`{"choices":[{"index":0,"message":{"content":"a"},"finish_reason":"stop"}],` + chatCount + `}`}, UsageFinal, chatUsage},
		{"Chat, writes to the cache", whole(chat), []string{`{"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":3}}}`}, UsageFinal, ai.Usage{Input: 3, CacheRead: 4, CacheWrite: 3, Output: 5}},
		{"Chat, writes to the cache for longer", extended(whole(chat)), []string{`{"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":3}}}`}, UsageFinal, ai.Usage{Input: 3, CacheRead: 4, ExtendedCacheWrite: 3, Output: 5}},
		{"Chat, more cached than sent", whole(chat), []string{`{"usage":{"prompt_tokens":1,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":4}}}`}, UsageFinal, ai.Usage{CacheRead: 4, Output: 5}},
		{"Chat, counts out of range", whole(chat), []string{`{"usage":{"prompt_tokens":-1,"completion_tokens":9007199254740991,"completion_tokens_details":{"reasoning_tokens":1.5}}}`}, UsageFinal, ai.Usage{Output: jsonval.MaxSafeInteger}},

		{"Responses, completed", responses, []string{
			`{"type":"response.created","response":{"status":"in_progress","usage":null}}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":5}}}`,
		}, UsageFinal, chatUsage},
		{"Responses, incomplete", responses, []string{`{"type":"response.incomplete","response":{"status":"incomplete","usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":5}}}`}, UsageFinal, chatUsage},
		{"Responses, failed", responses, []string{`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error"},"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":4},"output_tokens":5}}}`}, UsageFinal, chatUsage},
		{"Responses, cut off", responses, []string{`{"type":"response.created","response":{"status":"in_progress","usage":null}}`, `{"type":"response.output_text.delta","delta":"a"}`}, UsageNone, ai.Usage{}},
		{"Responses, searches the usage leaves out", whole(responses), []string{
			`{"status":"completed","output":[{"type":"web_search_call","action":{"type":"search"}},{"type":"web_search_call","action":{"type":"open_page"}},{"type":"web_search_call","action":{"type":"search"}}],"usage":{"input_tokens":10,"output_tokens":5}}`,
		}, UsageFinal, ai.Usage{Input: 10, Output: 5, WebSearches: 2}},
		{"Responses, searches the usage has", whole(responses), []string{
			`{"status":"completed","output":[{"type":"web_search_call","action":{"type":"search"}}],"tool_usage":{"web_search":{"num_requests":0}},"usage":{"input_tokens":10,"output_tokens":5}}`,
		}, UsageFinal, ai.Usage{Input: 10, Output: 5}},

		{"Messages, the counts of the output at the end", messages, []string{messagesStart, messagesText, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`, messagesEnd}, UsageFinal, messagesUsage},
		{"Messages, all counts again at the end", messages, []string{
			messagesStart, messagesText,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":10,"cache_creation_input_tokens":6,"cache_read_input_tokens":4,"output_tokens":9}}`, messagesEnd,
		}, UsageFinal, messagesUsage},
		{"Messages, counts that are null at the end", messages, []string{
			messagesStart, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":null,"cache_creation_input_tokens":null,"cache_read_input_tokens":null,"output_tokens":9}}`,
		}, UsageFinal, messagesUsage},
		{"Messages, several deltas", messages, []string{
			messagesStart, `{"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":3}}`, messagesText,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`,
		}, UsageFinal, messagesUsage},
		{"Messages, all counts at the end only", messages, []string{
			`{"type":"message_start","message":{"id":"m","content":[]}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":10,"cache_creation_input_tokens":6,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":4},"cache_read_input_tokens":4,"output_tokens":9}}`,
		}, UsageFinal, messagesUsage},
		{"Messages, cut off", messages, []string{messagesStart, messagesText}, UsagePartial, ai.Usage{Input: 10, CacheRead: 4, CacheWrite: 2, ExtendedCacheWrite: 4, Output: 1}},
		{"Messages, no input at all", messages, []string{`{"type":"message_start","message":{"id":"m","content":[]}}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`, messagesEnd}, UsagePartial, ai.Usage{Output: 9}},
		{"Messages, none", messages, []string{`{"type":"message_start","message":{"id":"m","content":[]}}`, messagesText, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, messagesEnd}, UsageNone, ai.Usage{}},
		{"Messages, a write that is not split", whole(messages), []string{`{"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation_input_tokens":6,"output_tokens":2}}`}, UsageFinal, ai.Usage{Input: 1, CacheWrite: 6, Output: 2}},
		{"Messages, a write that is not split for longer", extended(whole(messages)), []string{`{"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation_input_tokens":6,"output_tokens":2}}`}, UsageFinal, ai.Usage{Input: 1, ExtendedCacheWrite: 6, Output: 2}},
		{"Messages, a split without the sum", whole(messages), []string{`{"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":4},"output_tokens":2}}`}, UsageFinal, ai.Usage{Input: 1, CacheWrite: 2, ExtendedCacheWrite: 4, Output: 2}},
		{"Messages, tools of the provider", whole(messages), []string{`{"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":2,"server_tool_use":{"web_search_requests":3,"web_fetch_requests":4}}}`}, UsageFinal, ai.Usage{Input: 1, Output: 2, WebSearches: 3, WebFetches: 4}},

		{"Gemini, every chunk", gemini, []string{
			`{"candidates":[{"content":{"parts":[{"text":"a"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1,"thoughtsTokenCount":2}}`,
			`{"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":7,"thoughtsTokenCount":2}}`,
		}, UsageFinal, geminiUsage},
		{"Gemini, the last chunk", gemini, []string{geminiText, `{"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":7,"thoughtsTokenCount":2}}`}, UsageFinal, geminiUsage},
		{"Gemini, a chunk after the reason", gemini, []string{geminiText, `{"candidates":[{"finishReason":"STOP"}]}`, `{"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":7,"thoughtsTokenCount":2}}`}, UsageFinal, geminiUsage},
		{"Gemini, cut off", gemini, []string{`{"candidates":[{"content":{"parts":[{"text":"a"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1}}`}, UsagePartial, ai.Usage{Input: 10, Output: 1}},
		{"Gemini, a last chunk without the counts", gemini, []string{`{"candidates":[{"content":{"parts":[{"text":"a"}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1}}`, `{"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP"}]}`}, UsagePartial, ai.Usage{Input: 10, Output: 1}},
		{"Gemini, its own tools", whole(gemini), []string{`{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"cachedContentTokenCount":4,"toolUsePromptTokenCount":3,"candidatesTokenCount":7}}`}, UsageFinal, ai.Usage{Input: 9, CacheRead: 4, Output: 7}},

		{"Converse, metadata", converse, []string{`messageStop {"stopReason":"end_turn"}`, `metadata {"usage":{"inputTokens":10,"outputTokens":5,"cacheReadInputTokens":4}}`}, UsageFinal, ai.Usage{Input: 10, CacheRead: 4, Output: 5}},
		{"Converse, metadata lost", converse, []string{`contentBlockDelta {"delta":{"text":"a"},"contentBlockIndex":0}`, `messageStop {"stopReason":"end_turn"}`}, UsageNone, ai.Usage{}},
		{"Converse, a write that is not split", whole(converse), []string{`{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2,"cacheWriteInputTokens":6}}`}, UsageFinal, ai.Usage{Input: 1, CacheWrite: 6, Output: 2}},
		{"Converse, a write that is not split for longer", extended(whole(converse)), []string{`{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2,"cacheWriteInputTokens":6}}`}, UsageFinal, ai.Usage{Input: 1, ExtendedCacheWrite: 6, Output: 2}},
		{"Converse, a split write", whole(converse), []string{`{"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":2,"cacheWriteInputTokens":6,"cacheDetails":[{"ttl":"1h","inputTokens":4},{"ttl":"5m","inputTokens":2}]}}`}, UsageFinal, ai.Usage{Input: 1, CacheWrite: 2, ExtendedCacheWrite: 4, Output: 2}},

		{"InvokeModel, the counts of the output at the end", invokeStream(), chunksOf(messagesStart, messagesText, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`, messagesEnd), UsageFinal, messagesUsage},
		{"InvokeModel, cut off", invokeStream(), chunksOf(messagesStart, messagesText), UsagePartial, ai.Usage{Input: 10, CacheRead: 4, CacheWrite: 2, ExtendedCacheWrite: 4, Output: 1}},
		{"InvokeModel, what Bedrock counts alone", invokeStream(), chunksOf(`{"type":"message_start","message":{"id":"m","content":[]}}`, messagesText, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":10,"outputTokenCount":9}}`), UsageNone, ai.Usage{}},
		{"InvokeModel, whole, a write that is not split for longer", extended(whole(invokeStream())), []string{`{"stop_reason":"end_turn","usage":{"input_tokens":1,"cache_creation_input_tokens":6,"output_tokens":2}}`}, UsageFinal, ai.Usage{Input: 1, ExtendedCacheWrite: 6, Output: 2}},

		{"Ollama, the last object", ollama, []string{`{"message":{"content":"a"},"done":false}`, `{"message":{"content":""},"done":true,"done_reason":"stop","prompt_eval_count":10,"prompt_eval_cached_count":4,"eval_count":5}`}, UsageFinal, chatUsage},
		{"Ollama, cut off", ollama, []string{`{"message":{"content":"a"},"done":false}`}, UsageNone, ai.Usage{}},
		{"Ollama, nothing counted", ollama, []string{`{"message":{"content":""},"done":true,"done_reason":"load"}`}, UsageNone, ai.Usage{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, state := readAll(t, c.format, c.payloads...).Usage()
			if got != c.want || state != c.state {
				t.Errorf("Usage = %+v, %s, want %+v, %s", got, state, c.want, c.state)
			}
		})
	}
}

// TestUsageOfCutAnswers: an answer cut off after any of its frames either
// has the usage of the whole one or does not say that its usage is final,
// so an attempt is never settled at counts that miss a part of it.
func TestUsageOfCutAnswers(t *testing.T) {
	for _, f := range answerFixtures() {
		if f.framing() == FramingNone {
			continue
		}
		t.Run(f.file, func(t *testing.T) {
			all := frames(t, f.framing(), f.body(t))
			want := readFrames(t, f, all)
			usage, state := want.Usage()
			for n := range all {
				got, s := readFrames(t, f, all[:n]).Usage()
				if s == UsageFinal && (state != UsageFinal || got != usage) {
					t.Errorf("after %d of %d frames the final usage is %+v, want %+v", n, len(all), got, usage)
				}
			}
		})
	}
}

// readFrames reads frames of the fixture f.
func readFrames(tb testing.TB, f answerFixture, frames [][]byte) *Outcome {
	tb.Helper()
	r := NewReader(f.format(), f.framing(), AnswerOptions{})
	for _, frame := range frames {
		if _, err := r.Read(frame); err != nil {
			tb.Fatal(err)
		}
	}
	return &r.Outcome
}
