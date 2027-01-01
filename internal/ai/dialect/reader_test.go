// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// streamOf returns the format of a stream of an API.
func streamOf(d v1alpha1.AIDialect, a API) Format {
	return Format{Dialect: d, API: a, Operation: OpGenerate, Stream: true}
}

// frameOf writes payload, the JSON text of one event, as a frame of the
// framing. An AWS message has the name of its event before the payload.
func frameOf(tb testing.TB, framing Framing, payload string) []byte {
	tb.Helper()
	switch framing {
	case FramingSSE:
		return []byte("data: " + payload + "\n\n")
	case FramingEvents:
		return encodeEvents(tb, []byte("event "+payload))
	default:
		return []byte(payload)
	}
}

// TestCommits: the first content event of an API commits the response
// header, and nothing before it does.
func TestCommits(t *testing.T) {
	const (
		no  = false
		yes = true
	)
	for _, c := range []struct {
		name    string
		format  Format
		payload string
		want    bool
	}{
		{"Chat, a role", streamOf(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`, yes},
		{"Chat, text", streamOf(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[{"index":0,"delta":{"content":"a"}}]}`, yes},
		{"Chat, an empty delta", streamOf(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`, no},
		{"Chat, usage", streamOf(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[],"usage":{"prompt_tokens":1}}`, no},
		{"Chat, an annotation of the prompt", streamOf(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[],"moderation":{"input":{"flagged":false}}}`, no},

		{"Responses, created", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), `{"type":"response.created","response":{"id":"r"}}`, no},
		{"Responses, in progress", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), `{"type":"response.in_progress","response":{"id":"r"}}`, no},
		{"Responses, an item", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), `{"type":"response.output_item.added","output_index":0,"item":{"type":"message","content":[]}}`, no},
		{"Responses, a part", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), `{"type":"response.content_part.added","part":{"type":"output_text","text":""}}`, no},
		{"Responses, text", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), `{"type":"response.output_text.delta","delta":"a"}`, yes},
		{"Responses, arguments", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), `{"type":"response.function_call_arguments.delta","delta":"{"}`, yes},
		{"Responses, a delta of a new kind", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), `{"type":"response.new_text.delta","delta":"a"}`, yes},

		{"Messages, start", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"message_start","message":{"id":"m","usage":{"input_tokens":1}}}`, no},
		{"Messages, ping", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"ping"}`, no},
		{"Messages, a block", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`, no},
		{"Messages, text", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`, yes},
		{"Messages, tool input", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`, yes},
		{"Messages, thinking", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"a"}}`, yes},
		{"Messages, the end", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"message_delta","delta":{"stop_reason":"refusal"},"usage":{"output_tokens":1}}`, no},

		{"Gemini, text", streamOf(v1alpha1.AIDialectGemini, APIGemini), `{"candidates":[{"content":{"parts":[{"text":"a"}]}}]}`, yes},
		{"Gemini, usage", streamOf(v1alpha1.AIDialectGemini, APIGemini), `{"usageMetadata":{"promptTokenCount":1}}`, no},
		{"Gemini, no parts", streamOf(v1alpha1.AIDialectGemini, APIGemini), `{"candidates":[{"content":{"parts":[]},"finishReason":"SAFETY"}]}`, no},

		{"Converse, start", streamOf(v1alpha1.AIDialectBedrock, APIConverse), `messageStart {"role":"assistant"}`, no},
		{"Converse, a block", streamOf(v1alpha1.AIDialectBedrock, APIConverse), `contentBlockStart {"start":{"toolUse":{"toolUseId":"t","name":"f"}},"contentBlockIndex":0}`, no},
		{"Converse, a delta", streamOf(v1alpha1.AIDialectBedrock, APIConverse), `contentBlockDelta {"delta":{"text":"a"},"contentBlockIndex":0}`, yes},
		{"Converse, the end", streamOf(v1alpha1.AIDialectBedrock, APIConverse), `messageStop {"stopReason":"content_filtered"}`, no},

		{"InvokeModel, start", invokeStream(), chunkOf(`{"type":"message_start","message":{"id":"m","usage":{"input_tokens":1}}}`), no},
		{"InvokeModel, ping", invokeStream(), chunkOf(`{"type":"ping"}`), no},
		{"InvokeModel, text", invokeStream(), chunkOf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`), yes},
		{"InvokeModel, tool input", invokeStream(), chunkOf(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":""}}`), yes},
		{"InvokeModel, the trace of a guardrail", invokeStream(), chunkOf(`{"type":"message_stop","amazon-bedrock-trace":{"guardrail":{"modelOutput":["a b"]}}}`), no},
		{"InvokeModel, a chunk without a text", invokeStream(), `chunk {}`, no},

		{"Ollama, no content", streamOf(v1alpha1.AIDialectOllama, APIOllama), `{"message":{"role":"assistant","content":""},"done":false}`, no},
		{"Ollama, text", streamOf(v1alpha1.AIDialectOllama, APIOllama), `{"message":{"role":"assistant","content":"a"},"done":false}`, yes},
		{"Ollama, thinking", streamOf(v1alpha1.AIDialectOllama, APIOllama), `{"message":{"role":"assistant","content":"","thinking":"a"},"done":false}`, yes},
		{"Ollama, a tool", streamOf(v1alpha1.AIDialectOllama, APIOllama), `{"message":{"tool_calls":[{"function":{"name":"f","arguments":{}}}]},"done":false}`, yes},
	} {
		framing := c.format.Framing("")
		e, err := NewReader(c.format, framing, AnswerOptions{}).Read(frameOf(t, framing, c.payload))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if e.Commits != c.want {
			t.Errorf("%s: Commits = %v, want %v", c.name, e.Commits, c.want)
		}
	}
	// A frame without a payload is none.
	r := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{})
	if e, err := r.Read([]byte(": keep-alive\n\n")); err != nil || e.Commits {
		t.Errorf("a comment: %+v, %v", e, err)
	}
}

// TestRefused: an answer that ends for the content policy of the provider
// is a refusal as long as it has had no content, and one that a guardrail
// of the request ended is none.
func TestRefused(t *testing.T) {
	for _, c := range []struct {
		name     string
		format   Format
		payloads []string
		stop     Stop
		want     bool
	}{
		{"Chat", streamOf(v1alpha1.AIDialectOpenAI, APIChat), []string{`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`, `{"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`}, StopPolicy, true},
		{"Chat, after content", streamOf(v1alpha1.AIDialectOpenAI, APIChat), []string{`{"choices":[{"index":0,"delta":{"content":"a"}}]}`, `{"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`}, StopPolicy, false},
		{"Responses", streamOf(v1alpha1.AIDialectOpenAI, APIResponses), []string{`{"type":"response.incomplete","response":{"status":"incomplete","output":[],"incomplete_details":{"reason":"content_filter"}}}`}, StopPolicy, true},
		{"Messages", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), []string{`{"type":"message_start","message":{"content":[]}}`, `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`}, StopPolicy, true},
		{"Messages, after content", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), []string{`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`, `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`}, StopPolicy, false},
		{"Gemini, the prompt", streamOf(v1alpha1.AIDialectGemini, APIGemini), []string{`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`}, StopPolicy, true},
		{"Gemini, a candidate", streamOf(v1alpha1.AIDialectGemini, APIGemini), []string{`{"candidates":[{"finishReason":"SAFETY"}]}`}, StopPolicy, true},
		{"Converse", streamOf(v1alpha1.AIDialectBedrock, APIConverse), []string{`messageStart {"role":"assistant"}`, `messageStop {"stopReason":"content_filtered"}`}, StopPolicy, true},
		{"Converse, a guardrail of the request", streamOf(v1alpha1.AIDialectBedrock, APIConverse), []string{`messageStop {"stopReason":"guardrail_intervened"}`}, StopGuardrail, false},
		{"InvokeModel", invokeStream(), chunksOf(`{"type":"message_start","message":{"content":[]}}`, `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`), StopPolicy, true},
		{"InvokeModel, after content", invokeStream(), chunksOf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`, `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`), StopPolicy, false},
		{"InvokeModel, a guardrail of the request", invokeStream(), chunksOf(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"amazon-bedrock-guardrailAction":"INTERVENED"}`), StopGuardrail, false},
	} {
		o := readAll(t, c.format, c.payloads...)
		if o.Stop != c.stop || o.Refused() != c.want || !o.Complete() {
			t.Errorf("%s: stop %s, refused %v, complete %v, want %s, %v, true", c.name, o.Stop, o.Refused(), o.Complete(), c.stop, c.want)
		}
	}
}

// TestReasonsThatFail: the reason with which Chat Completions says that the
// provider has failed is a failure of the answer, streamed or not, with the usage
// beside it. The reasons of other APIs that find fault with what the model wrote
// are for the client, who speaks the API, and only a Translator has no word for
// them.
func TestReasonsThatFail(t *testing.T) {
	const (
		usage   = `"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`
		broken  = `"finish_reason":"error"`
		mistral = v1alpha1.AIDialectMistral
		openai  = v1alpha1.AIDialectOpenAI
	)
	for _, c := range []struct {
		name    string
		format  Format
		payload string
		want    string
	}{
		{"a stream of mistral", streamOf(mistral, APIChat), `{"choices":[{"index":0,"delta":{"content":""},` + broken + `}],` + usage + `}`, "error"},
		{"a stream of a server with the API of OpenAI", streamOf(openai, APIChat), `{"choices":[{"index":0,"delta":{},` + broken + `}],` + usage + `}`, "error"},
		{"a document of mistral", Format{Dialect: mistral, API: APIChat, Operation: OpGenerate}, `{"choices":[{"index":0,"message":{"content":"a"},` + broken + `}],` + usage + `}`, "error"},
		{"an error beside the reason", streamOf(openai, APIChat), `{"error":{"message":"x","type":"server_error"},"choices":[{"index":0,"delta":{},` + broken + `}],` + usage + `}`, "server_error"},
		{"the schema of Messages", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), `{"type":"message_delta","delta":{"stop_reason":"schema_enforcement_failed"},"usage":{"input_tokens":3,"output_tokens":2}}`, ""},
		{"the schema of InvokeModel", invokeStream(), chunkOf(`{"type":"message_delta","delta":{"stop_reason":"schema_enforcement_failed"},"usage":{"input_tokens":3,"output_tokens":2}}`), ""},
		{"a call of Gemini", streamOf(v1alpha1.AIDialectGemini, APIGemini), `{"candidates":[{"finishReason":"MALFORMED_FUNCTION_CALL"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":2,"totalTokenCount":5}}`, ""},
	} {
		framing := FramingNone
		if c.format.Stream {
			framing = c.format.Framing("")
		}
		r := NewReader(c.format, framing, AnswerOptions{})
		e, err := r.Read(frameOf(t, framing, c.payload))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := ""
		if e.Failure != nil {
			got = e.Failure.Code
			if e.Failure.Class != FailurePreContent {
				t.Errorf("%s: a failure of the class %s", c.name, e.Failure.Class)
			}
		}
		if got != c.want || r.Stop != StopError {
			t.Errorf("%s: the failure %q and the stop %s, want %q and %s", c.name, got, r.Stop, c.want, StopError)
		}
		if u, state := r.Usage(); state != UsageFinal || u.Input != 3 || u.Output != 2 {
			t.Errorf("%s: the usage %+v is of the state %v", c.name, u, state)
		}
		if c.format.Stream {
			continue
		}
		s := NewScanner(c.format, AnswerOptions{})
		s.Feed([]byte(c.payload))
		if err := s.Close(); err != nil || s.Failure == nil || s.Failure.Code != c.want {
			t.Errorf("%s: a Scanner says %+v, %v", c.name, s.Failure, err)
		}
	}
}

// TestComplete: a stream that breaks off has not said how it ends, and one
// that has may close its connection at once.
func TestComplete(t *testing.T) {
	for _, c := range []struct {
		name     string
		format   Format
		payloads []string
		want     bool
	}{
		{"Chat, text", streamOf(v1alpha1.AIDialectOpenAI, APIChat), []string{`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":null}]}`}, false},
		{"Chat, the reason", streamOf(v1alpha1.AIDialectOpenAI, APIChat), []string{`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`}, true},
		{"Chat, the end alone", streamOf(v1alpha1.AIDialectOpenAI, APIChat), []string{`[DONE]`}, true},
		{"Gemini, the reason", streamOf(v1alpha1.AIDialectGemini, APIGemini), []string{`{"candidates":[{"content":{"parts":[{"text":"a"}]},"finishReason":"STOP"}]}`}, true},
		{"Gemini, no reason yet", streamOf(v1alpha1.AIDialectGemini, APIGemini), []string{`{"candidates":[{"content":{"parts":[{"text":"a"}]},"finishReason":"FINISH_REASON_UNSPECIFIED"}]}`}, false},
		{"Messages, the end", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), []string{`{"type":"message_stop"}`}, true},
		{"Messages, a block", streamOf(v1alpha1.AIDialectAnthropic, APIMessages), []string{`{"type":"content_block_stop","index":0}`}, false},
		{"InvokeModel, the end", invokeStream(), chunksOf(`{"type":"message_stop"}`), true},
		{"InvokeModel, a block", invokeStream(), chunksOf(`{"type":"content_block_stop","index":0}`), false},
		{"InvokeModel, a guardrail before the end", invokeStream(), chunksOf(`{"type":"content_block_stop","index":0,"amazon-bedrock-guardrailAction":"INTERVENED"}`), false},
		{"Ollama, not done", streamOf(v1alpha1.AIDialectOllama, APIOllama), []string{`{"message":{"content":"a"},"done":false}`}, false},
		{"Ollama, done", streamOf(v1alpha1.AIDialectOllama, APIOllama), []string{`{"message":{"content":""},"done":true}`}, true},
	} {
		if got := readAll(t, c.format, c.payloads...).Complete(); got != c.want {
			t.Errorf("%s: Complete() = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestRequestFormat: what a request asks for says how its answer is read.
func TestRequestFormat(t *testing.T) {
	const (
		openai  = v1alpha1.AIDialectOpenAI
		gemini  = v1alpha1.AIDialectGemini
		bedrock = v1alpha1.AIDialectBedrock
		ollama  = v1alpha1.AIDialectOllama

		gen = `{"contents":[{"parts":[{"text":"a"}]}]}`
	)
	for _, c := range []struct {
		name        string
		dialect     v1alpha1.AIDialect
		path, query string
		body        string
		want        Format
		contentType string
		framing     Framing
	}{
		{"Chat", openai, "/v1/chat/completions", "", `{"model":"m"}`, Format{Dialect: openai, API: APIChat, Operation: OpGenerate}, "application/json", FramingNone},
		{"a Chat stream", openai, "/v1/chat/completions", "", `{"model":"m","stream":true}`, Format{Dialect: openai, API: APIChat, Operation: OpGenerate, Stream: true, HideUsage: true}, "text/event-stream; charset=utf-8", FramingSSE},
		{"a Chat stream that wants its usage", openai, "/v1/chat/completions", "", `{"model":"m","stream":true,"stream_options":{"include_usage":true}}`, Format{Dialect: openai, API: APIChat, Operation: OpGenerate, Stream: true}, "text/event-stream", FramingSSE},
		{"a Chat stream answered with a document", openai, "/v1/chat/completions", "", `{"model":"m","stream":true}`, Format{Dialect: openai, API: APIChat, Operation: OpGenerate, Stream: true, HideUsage: true}, "application/json; charset=utf-8", FramingNone},
		{"a Responses stream with the longer cache", openai, "/v1/responses", "", `{"model":"m","stream":true,"prompt_cache_options":{"ttl":"12h"}}`, Format{Dialect: openai, API: APIResponses, Operation: OpGenerate, Stream: true, ExtendedCache: true}, "text/event-stream", FramingSSE},
		{"embeddings", openai, "/v1/embeddings", "", `{"model":"m","input":"a"}`, Format{Dialect: openai, API: APIChat, Operation: OpEmbed}, "application/json", FramingNone},
		{"a Gemini stream", gemini, "/v1beta/models/m:streamGenerateContent", "alt=sse", gen, Format{Dialect: gemini, API: APIGemini, Operation: OpGenerate, Stream: true}, "text/event-stream", FramingSSE},
		{"a Gemini stream in one array", gemini, "/v1beta/models/m:streamGenerateContent", "", gen, Format{Dialect: gemini, API: APIGemini, Operation: OpGenerate, Stream: true, Array: true}, "application/json; charset=UTF-8", FramingArray},
		{"a Gemini stream in one array by name", gemini, "/v1beta/models/m:streamGenerateContent", "alt=json", gen, Format{Dialect: gemini, API: APIGemini, Operation: OpGenerate, Stream: true, Array: true}, "", FramingArray},
		{"Gemini", gemini, "/v1beta/models/m:generateContent", "alt=json", gen, Format{Dialect: gemini, API: APIGemini, Operation: OpGenerate}, "application/json", FramingNone},
		{"a Converse stream", bedrock, "/model/m/converse-stream", "", `{}`, Format{Dialect: bedrock, API: APIConverse, Operation: OpGenerate, Stream: true}, eventstream.ContentType, FramingEvents},
		{"an InvokeModel stream", bedrock, invokeStreamPath, "", invokeBody(""), Format{Dialect: bedrock, API: APIInvoke, Operation: OpGenerate, Stream: true}, eventstream.ContentType, FramingEvents},
		{"an InvokeModel stream answered with a document", bedrock, invokeStreamPath, "", invokeBody(""), Format{Dialect: bedrock, API: APIInvoke, Operation: OpGenerate, Stream: true}, "application/json", FramingNone},
		{"InvokeModel", bedrock, invokePath, "", invokeBody(""), Format{Dialect: bedrock, API: APIInvoke, Operation: OpGenerate}, "application/json", FramingNone},
		{"an Ollama stream", ollama, "/api/chat", "", `{"model":"m"}`, Format{Dialect: ollama, API: APIOllama, Operation: OpGenerate, Stream: true}, "application/x-ndjson", FramingLines},
		{"Ollama", ollama, "/api/chat", "", `{"model":"m","stream":false}`, Format{Dialect: ollama, API: APIOllama, Operation: OpGenerate}, "application/json; charset=utf-8", FramingNone},
	} {
		r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Query: c.query, Body: []byte(c.body)}, Options{})
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := r.Format(); got != c.want {
			t.Errorf("%s: Format() = %+v, want %+v", c.name, got, c.want)
		}
		if got := r.Format().Framing(c.contentType); got != c.framing {
			t.Errorf("%s: Framing(%q) = %v, want %v", c.name, c.contentType, got, c.framing)
		}
	}
}

// TestHiddenUsage: the usage chunk goes to a client that asked for it and is
// hidden from any other, and its counts are read in both cases.
func TestHiddenUsage(t *testing.T) {
	for _, hide := range []bool{true, false} {
		f := streamOf(v1alpha1.AIDialectOpenAI, APIChat)
		f.HideUsage = hide
		r := NewReader(f, FramingSSE, AnswerOptions{})
		for _, c := range []struct {
			payload string
			hidden  bool
		}{
			{`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2}}`, false},
			{`{"choices":[],"moderation":{}}`, false},
			{`{"choices":[],"usage":null}`, false},
			{`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`, hide},
			{`[DONE]`, false},
		} {
			e, err := r.Read(frameOf(t, FramingSSE, c.payload))
			if err != nil {
				t.Fatal(err)
			}
			if e.Hidden != c.hidden {
				t.Errorf("HideUsage %v: %s is hidden: %v, want %v", hide, c.payload, e.Hidden, c.hidden)
			}
		}
		if u, s := r.Usage(); s != UsageFinal || u.Input != 1 || u.Output != 2 {
			t.Errorf("HideUsage %v: usage %+v, %s", hide, u, s)
		}
	}
}

// TestReaderRefusesOtherAnswers: a frame that is not what its API documents
// ends the answer, as does one over the budget for its memory.
func TestReaderRefusesOtherAnswers(t *testing.T) {
	chat := streamOf(v1alpha1.AIDialectOpenAI, APIChat)
	converse := streamOf(v1alpha1.AIDialectBedrock, APIConverse)
	broken := encodeEvents(t, []byte(`event messageStart {"role":"assistant"}`))
	broken[len(broken)-1] ^= 1
	long := `data: {"choices":[{"index":0,"delta":{"content":"` + strings.Repeat("a", 100) + "\"}}]}\n\n"
	for _, c := range []struct {
		name    string
		format  Format
		framing Framing
		cost    int64
		frame   []byte
		want    error
	}{
		{"half a document", chat, FramingSSE, 0, []byte("data: {\"choices\":[\n\n"), ErrMalformed},
		{"no document", chat, FramingSSE, 0, []byte("data: hello\n\n"), ErrMalformed},
		{"an array", chat, FramingSSE, 0, []byte("data: [1]\n\n"), ErrMalformed},
		{"two documents", streamOf(v1alpha1.AIDialectOllama, APIOllama), FramingLines, 0, []byte("{} {}\n"), ErrMalformed},
		{"a page of HTML", chat, FramingNone, 0, []byte("<html></html>"), ErrMalformed},
		{"a message with a wrong checksum", converse, FramingEvents, 0, broken, ErrMalformed},
		{"a document that nests too deep", chat, FramingNone, 0, []byte(`{"a":` + strings.Repeat("[", 20000) + strings.Repeat("]", 20000) + `}`), ErrMalformed},
		{"an index over the budget", chat, FramingSSE, 3 * jsonval.IndexEntryBytes, []byte(long), jsonval.ErrTooLarge},
		{"parts over the budget", chat, FramingSSE, 14*jsonval.IndexEntryBytes + 16, []byte(long), jsonval.ErrTooLarge},
	} {
		r := NewReader(c.format, c.framing, AnswerOptions{MaxCost: c.cost})
		if e, err := r.Read(c.frame); !errors.Is(err, c.want) || e != nil {
			t.Errorf("%s: Read = %+v, %v, want %v", c.name, e, err, c.want)
		}
	}
	if _, err := NewReader(chat, FramingSSE, AnswerOptions{MaxCost: 1 << 10}).Read([]byte(long)); err != nil {
		t.Errorf("within the budget: %v", err)
	}
}

// TestReaderTakesHalfCharacters: some providers cut a character in two
// between two events. The client gets both halves as they came, and
// everything around them is read and edited as ever.
func TestReaderTakesHalfCharacters(t *testing.T) {
	for _, c := range []struct{ name, text, want string }{
		{"half of a sequence", "ab \xe2\x82", "ab ??"},
		{"the rest of it", "\xac cd", "? cd"},
		{"a high surrogate", `ab \ud83d`, "ab \ufffd"},
		{"a low surrogate", `\ude00 cd`, "\ufffd cd"},
		{"two high surrogates", `\ud83d\ud83d\ude00`, "\ufffd\U0001F600"},
		{"a surrogate before another escape", `\ud83d\n\\`, "\ufffd\n\\"},
		{"a whole pair beside half of one", `\ud83d\ude00\udc00 \u00e9`, "\U0001F600\ufffd é"},
	} {
		frame := []byte(`data: {"choices":[{"index":0,"delta":{"audio":{"id":"audio_1","transcript":"` + c.text + ` amber"}}}]}` + "\n\n")
		r := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{Tag: func(string) string { return "~T" }})
		e, err := r.Read(frame)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if len(e.Texts) != 1 || string(e.TextBytes(nil, e.Texts[0])) != c.want+" amber" {
			t.Errorf("%s: the texts are %q, want %q", c.name, e.TextBytes(nil, e.Texts[0]), c.want+" amber")
		}
		tagged := bytes.Replace(frame, []byte(`audio_1`), []byte(`audio_1~T`), 1)
		if got, err := e.Bytes(); err != nil || !bytes.Equal(got, tagged) {
			t.Errorf("%s: Bytes() = %q, %v, want %q", c.name, got, err, tagged)
		}
		if got, err := e.Redact(find(&e.Content, "amber", "#"), 0); err != nil || !bytes.Equal(got, bytes.Replace(tagged, []byte("amber"), []byte("#"), 1)) {
			t.Errorf("%s: Redact() = %q, %v", c.name, got, err)
		}

		// A whole answer whose arguments have the word in a name.
		body := []byte(`{"content":[{"type":"text","text":"` + c.text + `"},{"type":"tool_use","name":"f","input":{"amber":1}}]}`)
		whole, err := NewReader(Format{Dialect: v1alpha1.AIDialectAnthropic, API: APIMessages, Operation: OpGenerate}, FramingNone, AnswerOptions{}).Read(body)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got, err := whole.Redact(find(&whole.Content, "amber", "#"), 0); err != nil || !bytes.Equal(got, bytes.Replace(body, []byte("amber"), []byte("#"), 1)) {
			t.Errorf("%s in a whole answer: Redact() = %q, %v", c.name, got, err)
		}
	}
}

// openings are streams of the APIs that open a part, or an entry of one, with
// every frame, and how each part ends again.
func openings() []struct {
	name       string
	format     Format
	begin, end func(i int) string
} {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		bedrock   = v1alpha1.AIDialectBedrock
	)
	return []struct {
		name       string
		format     Format
		begin, end func(i int) string
	}{
		{
			"Chat, choices", streamOf(openai, APIChat),
			func(i int) string {
				return fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a"}}]}}]}`, i)
			},
			func(i int) string {
				return fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\":1}"}}]},"finish_reason":"tool_calls"}]}`, i)
			},
		},
		{
			"Responses, text", streamOf(openai, APIResponses),
			func(i int) string {
				return fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"delta":"a"}`, i)
			},
			func(i int) string {
				return fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"message","content":[{"type":"output_text","text":"a"}]}}`, i)
			},
		},
		{
			"Responses, arguments", streamOf(openai, APIResponses),
			func(i int) string {
				return fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":%d,"delta":"{\"a"}`, i)
			},
			func(i int) string {
				return fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"function_call","arguments":"{\"a\":1}"}}`, i)
			},
		},
		{
			"Messages", streamOf(anthropic, APIMessages),
			func(i int) string {
				return fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"a"}}`, i)
			},
			func(i int) string { return fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i) },
		},
		{
			"Converse", streamOf(bedrock, APIConverse),
			func(i int) string {
				return fmt.Sprintf(`contentBlockDelta {"contentBlockIndex":%d,"delta":{"toolUse":{"input":"{\"a"}}}`, i)
			},
			func(i int) string { return fmt.Sprintf(`contentBlockStop {"contentBlockIndex":%d}`, i) },
		},
		{
			"InvokeModel", invokeStream(),
			func(i int) string {
				return chunkOf(fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":"{\"a"}}`, i))
			},
			func(i int) string { return chunkOf(fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i)) },
		},
	}
}

// TestReaderIsBounded: a stream that opens parts without end is over the limit
// of what a Reader keeps apart, and ends there, before the Reader takes one of
// them for another. One that ends its parts goes on, however many there are.
func TestReaderIsBounded(t *testing.T) {
	for _, c := range openings() {
		framing := c.format.Framing("")
		read := func(r *Reader, payload string) error {
			_, err := r.Read(frameOf(t, framing, payload))
			checkEntries(t, r)
			return err
		}
		r := NewReader(c.format, framing, AnswerOptions{})
		n := 0
		var err error
		for ; err == nil && n < 2*maxEntries; n++ {
			err = read(r, c.begin(n))
		}
		if !errors.Is(err, jsonval.ErrTooLarge) || n < maxEntries/2 {
			t.Errorf("%s: after %d parts without an end: %v, want %v", c.name, n, err, jsonval.ErrTooLarge)
		}
		r = NewReader(c.format, framing, AnswerOptions{})
		for i := range 3 * maxEntries {
			if err := errors.Join(read(r, c.begin(i)), read(r, c.end(i))); err != nil {
				t.Fatalf("%s: part %d: %v", c.name, i, err)
			}
			if len(r.open) != 0 || r.entries != 0 || len(r.ended.ahead) != 0 {
				t.Fatalf("%s: after the end of part %d a Reader keeps %d parts", c.name, i, len(r.open))
			}
		}
	}
	// Items that end before one in front of them.
	format := streamOf(v1alpha1.AIDialectOpenAI, APIResponses)
	r := NewReader(format, FramingSSE, AnswerOptions{})
	end := openings()[1].end
	n := 1
	for ; n < 2*maxEntries; n++ {
		if _, err := r.Read(frameOf(t, FramingSSE, end(n))); err != nil {
			if !errors.Is(err, jsonval.ErrTooLarge) {
				t.Fatal(err)
			}
			break
		}
		checkEntries(t, r)
	}
	if n > maxEntries+1 {
		t.Errorf("a Reader keeps %d items that have ended ahead of the first one", n)
	}
	// The storage of one long frame is not kept for the rest of the stream.
	r = NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIChat), FramingSSE, AnswerOptions{})
	if _, err := r.Read(frameOf(t, FramingSSE, `{"a":[`+strings.Repeat("1,", 1<<20)+`1]}`)); err != nil {
		t.Fatal(err)
	}
	checkEntries(t, r)
}

// TestEndedItems: a Reader knows of every item whether it has ended, in
// whatever order they do, and keeps nothing of those that ended in turn.
func TestEndedItems(t *testing.T) {
	var e endedItems
	ended := map[int]bool{}
	for _, i := range []int{0, 1, 4, 3, 1, 2, 7, 6, 5} {
		e.add(i)
		ended[i] = true
		for j := range 9 {
			if e.has(j) != ended[j] {
				t.Errorf("after item %d: has(%d) = %v, want %v", i, j, e.has(j), ended[j])
			}
		}
	}
	if e.below != 8 || len(e.ahead) != 0 {
		t.Errorf("below %d and %d ahead, want 8 and none", e.below, len(e.ahead))
	}
}

// TestNumbersOfParts: a stream that numbers its parts as no API does ends, and
// a whole answer, in which nothing goes on, does not.
func TestNumbersOfParts(t *testing.T) {
	for _, c := range openings() {
		for _, i := range []int{-1, maxIndex} {
			framing := c.format.Framing("")
			if _, err := NewReader(c.format, framing, AnswerOptions{}).Read(frameOf(t, framing, c.begin(i))); !errors.Is(err, jsonval.ErrTooLarge) {
				t.Errorf("%s: part %d: %v, want %v", c.name, i, err, jsonval.ErrTooLarge)
			}
		}
	}
	for _, i := range []int{-1, summaryBlock} {
		payload := fmt.Sprintf(`{"type":"response.output_text.delta","output_index":0,"content_index":%d,"delta":"a"}`, i)
		if _, err := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIResponses), FramingSSE, AnswerOptions{}).Read(frameOf(t, FramingSSE, payload)); !errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("the content %d of an item: %v, want %v", i, err, jsonval.ErrTooLarge)
		}
	}
	whole := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIChat, Operation: OpGenerate}
	if _, err := NewReader(whole, FramingNone, AnswerOptions{}).Read([]byte(`{"choices":[{"index":-1,"message":{"content":"a"}}]}`)); err != nil {
		t.Errorf("a whole answer: %v", err)
	}
}

// TestRepeats: what the events at the end of a text, an item and a Response say
// again is marked as a repeat, also once the item has ended, and what they say
// for the first time is not.
func TestRepeats(t *testing.T) {
	r := NewReader(streamOf(v1alpha1.AIDialectOpenAI, APIResponses), FramingSSE, AnswerOptions{})
	for _, c := range []struct {
		payload string
		want    string
	}{
		{`{"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"a"}`, "a"},
		{`{"type":"response.output_text.done","output_index":0,"content_index":0,"text":"a"}`, ""},
		{`{"type":"response.output_text.done","output_index":0,"content_index":1,"text":"b"}`, "b"},
		{`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","content":[{"type":"output_text","text":"a"},{"type":"output_text","text":"b"},{"type":"output_text","text":"c"}]}}`, "c"},
		{`{"type":"response.output_item.done","output_index":2,"item":{"type":"message","content":[{"type":"output_text","text":"d"}]}}`, "d"},
		{`{"type":"response.output_text.delta","output_index":1,"content_index":0,"delta":"e"}`, "e"},
		{`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"a"},{"type":"output_text","text":"b"},{"type":"output_text","text":"c"}]},{"type":"message","content":[{"type":"output_text","text":"e"},{"type":"output_text","text":"f"}]},{"type":"message","content":[{"type":"output_text","text":"d"}]},{"type":"message","content":[{"type":"output_text","text":"g"}]}]}}`, "fg"},
	} {
		e, err := r.Read(frameOf(t, FramingSSE, c.payload))
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for piece := range e.Output() {
			got += string(piece)
		}
		if got != c.want {
			t.Errorf("%s: the output is %q, want %q", c.payload, got, c.want)
		}
	}
}

// TestReadIsLinear: an answer with twice the blocks takes at most twice the
// work.
func TestReadIsLinear(t *testing.T) {
	const n = 1000
	whole := func(d v1alpha1.AIDialect, a API) Format { return Format{Dialect: d, API: a, Operation: OpGenerate} }
	for _, c := range []struct {
		name                 string
		format               Format
		before, block, after string
	}{
		{"Chat, choices", whole(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[`, `{"index":0,"message":{"audio":{"id":"a"},"content":"a","annotations":[{"url_citation":{"title":"a b"}}]},"finish_reason":"stop"}`, `]}`},
		{"Chat, calls", whole(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[{"message":{"tool_calls":[`, `{"id":"a","type":"function","function":{"name":"f","arguments":"{}"}}`, `]}}]}`},
		{"Chat, log probabilities", whole(v1alpha1.AIDialectOpenAI, APIChat), `{"choices":[{"message":{"content":"a"},"logprobs":{"content":[`, `{"token":"a b","top_logprobs":[{"token":"c d"}]}`, `]}}]}`},
		{"Responses, items", whole(v1alpha1.AIDialectOpenAI, APIResponses), `{"status":"completed","output":[`, `{"type":"web_search_call","id":"a","action":{"type":"search","query":"a b"}}`, `]}`},
		{"Responses, transformations", whole(v1alpha1.AIDialectOpenAI, APIResponses), `{"input_transformations":[`, `{"id":"a","type":"reasoning"}`, `]}`},
		{"Responses, tools", whole(v1alpha1.AIDialectOpenAI, APIResponses), `{"tools":[`, `{"type":"code_interpreter","container":"a"}`, `]}`},
		{"Messages, blocks", whole(v1alpha1.AIDialectAnthropic, APIMessages), `{"content":[`, `{"type":"web_search_tool_result","tool_use_id":"t","content":[{"type":"web_search_result","title":"a b","encrypted_content":"a"}]}`, `]}`},
		{"Messages, iterations", whole(v1alpha1.AIDialectAnthropic, APIMessages), `{"usage":{"iterations":[`, `{"input_tokens":1,"cache_creation":{"ephemeral_5m_input_tokens":1}}`, `]}}`},
		{"Gemini, parts", whole(v1alpha1.AIDialectGemini, APIGemini), `{"candidates":[{"content":{"parts":[`, `{"functionCall":{"name":"f","args":{"a":"b c"}},"thoughtSignature":"a"}`, `]}}]}`},
		{"Gemini, pieces of arguments", whole(v1alpha1.AIDialectGemini, APIGemini), `{"candidates":[{"content":{"parts":[`, `{"functionCall":{"partialArgs":[{"jsonPath":"$.a","stringValue":"b c"}],"willContinue":true}}`, `]}}]}`},
		{"Gemini, citations", whole(v1alpha1.AIDialectGemini, APIGemini), `{"candidates":[{"citationMetadata":{"citationSources":[`, `{"uri":"a b"}`, `]}}]}`},
		{"Converse, blocks", whole(v1alpha1.AIDialectBedrock, APIConverse), `{"output":{"message":{"content":[`, `{"toolUse":{"toolUseId":"a","name":"f","input":{"a":"b c"}}}`, `]}}}`},
		{"Converse, cache details", whole(v1alpha1.AIDialectBedrock, APIConverse), `{"usage":{"cacheDetails":[`, `{"ttl":"1h","inputTokens":1}`, `]}}`},
		{"Ollama, calls", whole(v1alpha1.AIDialectOllama, APIOllama), `{"message":{"tool_calls":[`, `{"function":{"name":"f","arguments":{"a":"b c"}}}`, `]},"done":true}`},
		{"unknown members", whole(v1alpha1.AIDialectOpenAI, APIChat), `{"added":[`, `{"a":"b c"}`, `]}`},
	} {
		steps := func(n int) int64 {
			r := NewReader(c.format, FramingNone, AnswerOptions{Tag: tagOf})
			body := c.before + strings.Join(slices.Repeat([]string{c.block}, n), ",") + c.after
			if _, err := r.Read([]byte(body)); err != nil {
				t.Fatal(err)
			}
			return r.index.Visits()
		}
		if once, twice := steps(n), steps(2*n); twice > 2*once {
			t.Errorf("%s: %d blocks take %d steps, %d blocks %d", c.name, n, once, 2*n, twice)
		}
	}
}

// TestFramerLimit: a frame of limits.maxChunkBytes passes and one byte more
// ends the stream, before the Framer holds more than the limit, whatever
// the framing and however the bytes arrive.
func TestFramerLimit(t *testing.T) {
	text := strings.Repeat("a", 100)
	for _, c := range []struct {
		name    string
		framing Framing
		frame   []byte
	}{
		{"SSE", FramingSSE, []byte("data: " + text + "\n\n")},
		{"lines", FramingLines, []byte(`"` + text + "\"\n")},
		{"an array", FramingArray, []byte(`[{"a":"` + text + `"}`)},
		{"AWS messages", FramingEvents, encodeEvents(t, []byte("event a "+text))},
		{"a document", FramingNone, []byte(text)},
	} {
		for _, step := range []int{1, 7, len(c.frame)} {
			for _, over := range []int{0, 1} {
				f := NewFramer(c.framing, len(c.frame)-over)
				var got []byte
				var err error
				for piece := range slices.Chunk(c.frame, step) {
					for frame, e := range f.Feed(piece) {
						got, err = append(got, frame...), errors.Join(err, e)
					}
					if len(f.buf) > len(c.frame)-over {
						t.Errorf("%s in pieces of %d: the Framer holds %d bytes over a limit of %d", c.name, step, len(f.buf), len(c.frame)-over)
					}
				}
				rest, closed := f.Close()
				switch got = append(got, rest...); {
				case over == 0 && (err != nil || closed != nil || !bytes.Equal(got, c.frame)):
					t.Errorf("%s in pieces of %d: got %q, %v, %v", c.name, step, got, err, closed)
				case over == 1 && (!errors.Is(err, ErrFrameTooLarge) || !errors.Is(closed, ErrFrameTooLarge) || len(got) > 0):
					t.Errorf("%s in pieces of %d, over the limit: got %q, %v, %v, want %v", c.name, step, got, err, closed, ErrFrameTooLarge)
				}
			}
		}
	}
	// The length of an AWS message is in its first bytes, and one over the
	// limit is refused there.
	f := NewFramer(FramingEvents, 64)
	message := encodeEvents(t, []byte("event a "+text))
	for _, err := range f.Feed(message[:eventstream.PreludeBytes]) {
		if !errors.Is(err, ErrFrameTooLarge) {
			t.Errorf("the prelude of a long message: %v, want %v", err, ErrFrameTooLarge)
		}
	}
	if f.err == nil {
		t.Error("the prelude of a long message passes")
	}
}

// TestFramerEnds: what a stream ends with is a frame too, but for a message
// of AWS that is cut in two, and a Framer that failed or that its caller
// left reads nothing more. Frames ends as that and its Close do.
func TestFramerEnds(t *testing.T) {
	for _, c := range []struct {
		name    string
		framing Framing
		body    []byte
		frames  int
		rest    string
		err     error
	}{
		{"an event without its empty line", FramingSSE, []byte("data: a\n\ndata: b\n"), 1, "data: b\n", nil},
		{"a line without its end", FramingLines, []byte("{}\n{\"a\":1}"), 1, `{"a":1}`, nil},
		{"space behind the last line", FramingLines, []byte("{}\n \n"), 1, " \n", nil},
		{"an array without its bracket", FramingArray, []byte(`[{},{"a":`), 1, `,{"a":`, nil},
		{"half a message", FramingEvents, encodeEvents(t, []byte("event a {}"))[:20], 0, "", ErrMalformed},
		{"a prelude with a wrong checksum", FramingEvents, bytes.Repeat([]byte{1}, 40), 0, "", ErrMalformed},
	} {
		f := NewFramer(c.framing, 1<<10)
		n := 0
		var failed error
		for _, err := range f.Feed(c.body) {
			if err != nil {
				failed = err
			} else {
				n++
			}
		}
		rest, err := f.Close()
		if failed == nil {
			failed = err
		}
		if n != c.frames || string(rest) != c.rest || !errors.Is(failed, c.err) {
			t.Errorf("%s: %d frames, then %q, %v, want %d, then %q, %v", c.name, n, rest, failed, c.frames, c.rest, c.err)
		}
		for frame, err := range f.Feed([]byte("data: c\n\n")) {
			if err == nil {
				t.Errorf("%s: a closed Framer yields %q", c.name, frame)
			}
		}
		n, failed = 0, nil
		last := ""
		for frame, err := range Frames(c.framing, c.body) {
			n, failed, last = n+1, err, string(frame)
		}
		if want := c.frames + 1; n != want || last != c.rest || !errors.Is(failed, c.err) {
			t.Errorf("%s: Frames ends with the %dth, %q, %v, want the %dth, %q, %v", c.name, n, last, failed, want, c.rest, c.err)
		}
	}
	f := NewFramer(FramingSSE, 1<<10)
	for _, err := range f.Feed([]byte("data: a\n\ndata: b\n\n")) {
		if err != nil {
			t.Error(err)
		}
		break
	}
	if _, err := f.Close(); err == nil {
		t.Error("a Framer that was left in the middle of a piece closes without an error")
	}
}

// TestAnswerNames: the member names of an answer are the provider's, so no
// detector sees them and no redaction breaks the shape of an answer; but for
// those in the arguments and results of tools, and for names that no
// provider would write, which are text like any other.
func TestAnswerNames(t *testing.T) {
	whole := func(d v1alpha1.AIDialect, a API) Format { return Format{Dialect: d, API: a, Operation: OpGenerate} }
	for _, c := range []struct {
		name    string
		format  Format
		payload string
		want    []string
	}{
		{"a new member", whole(v1alpha1.AIDialectOpenAI, APIChat), `{"added":{"amber":["a b"],"plain":"word"}}`, []string{"a b", "word"}},
		{"a new member with a name that is a sentence", whole(v1alpha1.AIDialectOpenAI, APIChat), `{"added":{"amber lamp":["a b"]}}`, []string{"amber lamp", "a b"}},
		{"a new member without a text", whole(v1alpha1.AIDialectOpenAI, APIChat), `{"added":{"amber":[true,null],"b":{}}}`, nil},
		{"the arguments of a call", whole(v1alpha1.AIDialectAnthropic, APIMessages), `{"content":[{"type":"tool_use","id":"t","name":"f","input":{"amber":1}}]}`, []string{"f", "amber", "1"}},
		{"what a tool of the provider gave", whole(v1alpha1.AIDialectAnthropic, APIMessages), `{"content":[{"type":"code_execution_tool_result","tool_use_id":"t","content":{"type":"code_execution_result","stdout":"a b","return_code":0}}]}`, []string{"a b"}},
		{"the action of a tool that the API defines", whole(v1alpha1.AIDialectOpenAI, APIResponses), `{"output":[{"type":"computer_call","call_id":"c","action":{"type":"type","text":"a b"}}]}`, []string{"type", "a b"}},
		{"a response of a function", whole(v1alpha1.AIDialectGemini, APIGemini), `{"candidates":[{"content":{"parts":[{"toolResponse":{"toolType":"T","response":{"amber":"a b"}}}]}}]}`, []string{"amber", "a b"}},
		{"a type that is a sentence", whole(v1alpha1.AIDialectAnthropic, APIMessages), `{"content":[{"type":"a b_tool_result","content":"c d"}]}`, []string{"a b_tool_result", "c d"}},
		{"a call ID that is a sentence", whole(v1alpha1.AIDialectOpenAI, APIResponses), `{"output":[{"type":"new_item","call_id":"a b"}]}`, []string{"a b"}},
		{
			"the trace of a guardrail", whole(v1alpha1.AIDialectBedrock, APIInvoke),
			`{"amazon-bedrock-trace":{"guardrail":{"input":{"gr1":{"topicPolicy":{"topics":[{"name":"amber lamps","type":"DENY"}]},"amber lamp":{}}}}},"amazon-bedrock-guardrailAction":"NONE"}`,
			[]string{"amber lamps", "DENY", "amber lamp"},
		},
	} {
		e, err := NewReader(c.format, FramingNone, AnswerOptions{}).Read([]byte(c.payload))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		var got []string
		for _, s := range e.Texts {
			got = append(got, string(e.TextBytes(nil, s)))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: the texts are %q, want %q", c.name, got, c.want)
		}
		checkContent(t, &e.Content)
	}
}
