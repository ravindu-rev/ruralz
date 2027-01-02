// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// replays are the bounds of a replay that none here goes past unless it is to.
func replays() ReplayOptions { return ReplayOptions{MaxEvent: 32 << 10, MaxCost: 1 << 20} }

// sameAnswer reports whether two documents have the same value, whatever the order of
// their members. A stream has no need to say what is null, and numbers the calls of
// tools where a document need not.
func sameAnswer(tb testing.TB, a, b []byte) bool {
	tb.Helper()
	var plain func(v any) any
	plain = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			if calls, ok := v["tool_calls"].([]any); ok {
				for _, call := range calls {
					if call, ok := call.(map[string]any); ok {
						delete(call, "index")
					}
				}
			}
			for name, member := range v {
				if v[name] = plain(member); member == nil {
					delete(v, name)
				}
			}
		case []any:
			for i := range v {
				v[i] = plain(v[i])
			}
		}
		return v
	}
	var values [2]any
	for i, text := range [][]byte{a, b} {
		if err := json.Unmarshal(text, &values[i]); err != nil {
			tb.Fatalf("%s: %v", text, err)
		}
		values[i] = plain(values[i])
	}
	return reflect.DeepEqual(values[0], values[1])
}

// checkReplay checks that the stream that f has for doc says what doc does, down to
// the usage and why it ended, and that an Assembly makes the same document of it. It
// returns the stream.
func checkReplay(tb testing.TB, f Format, doc []byte) []byte {
	tb.Helper()
	framing := f.Framing("")
	stream, err := f.Replay(doc, replays(), nil)
	if err != nil {
		tb.Fatalf("%s: %v", doc, err)
	}
	if a, b := said(tb, f, FramingNone, doc), said(tb, f, framing, stream); a != b {
		tb.Errorf("the document says\n%s\nand its stream\n%s", a, b)
	}
	whole, r := NewReader(f, FramingNone, AnswerOptions{}), NewReader(f, framing, AnswerOptions{})
	if _, err := whole.Read(doc); err != nil {
		tb.Fatal(err)
	}
	commits := false
	for _, frame := range frames(tb, framing, stream) {
		e, err := r.Read(frame)
		if err != nil {
			tb.Fatal(err)
		}
		commits = commits || e.Commits
	}
	if whole.HasContent && !commits || !r.Complete() || r.Reason != whole.Reason {
		tb.Errorf("the stream has content: %v, is complete: %v, and ends for %q, want %v, true, %q", commits, r.Complete(), r.Reason, whole.HasContent, whole.Reason)
	}
	if got, _ := r.Usage(); !f.HideUsage {
		if want, _ := whole.Usage(); got != want {
			tb.Errorf("the stream says the usage %+v, want %+v", got, want)
		}
	}
	if again, err := assembled(f, framing, stream, 1<<20, bounds()); err != nil || !f.HideUsage && !sameAnswer(tb, again, doc) {
		tb.Errorf("the document of the stream, %v:\n got %s\nwant %s", err, again, doc)
	}
	return stream
}

// TestReplayFixtures replays the documents of the documented answers of every API,
// and compares the streams with golden files.
func TestReplayFixtures(t *testing.T) {
	for _, fx := range answerFixtures() {
		if fx.operation != OpGenerate {
			continue
		}
		t.Run(fx.file, func(t *testing.T) {
			f := fx.format()
			doc, err := assembled(f, fx.framing(), fx.body(t), 1<<20, bounds())
			if err != nil {
				t.Skip("the answer makes no document")
			}
			f.Stream = true
			stream, err := f.Replay(doc, replays(), nil)
			switch {
			case err != nil:
				stream = []byte("error: " + err.Error() + "\n")
			case f.Framing("") == FramingEvents:
				stream = decodeEvents(t, checkReplay(t, f, doc))
			default:
				checkReplay(t, f, doc)
			}
			golden(t, stream, "replayed", fx.file+".txt")
		})
	}
}

// payloads returns the JSON texts of the events of a stream, those of AWS with the
// names of their messages in front.
func payloads(tb testing.TB, f Format, stream []byte) []string {
	tb.Helper()
	framing := f.Framing("")
	var out []string
	for _, frame := range frames(tb, framing, stream) {
		o, err := f.API.openFrame(framing, frame, new(budget))
		if err != nil {
			tb.Fatal(err)
		}
		text := strings.TrimSpace(string(o.payload))
		if framing == FramingEvents {
			text = o.name + " " + text
		}
		if text != "" {
			out = append(out, text)
		}
	}
	return out
}

// TestReplayEvents: the stream of a document has the events in which the API gives
// such an answer.
func TestReplayEvents(t *testing.T) {
	head := func(more string) string {
		return `{"id":"c","object":"chat.completion.chunk","model":"m",` + more + `}`
	}
	const usage = `"usage":{"prompt_tokens":1}`
	hidden, array := chatStream(), geminiStream()
	hidden.HideUsage, array.Array = true, true
	mistral := mistralStream()
	mistral.HideUsage = true
	for _, c := range []struct {
		name   string
		format Format
		doc    string
		want   []string
	}{
		{"Chat, with its usage", chatStream(), `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],` + usage + `}`, []string{
			head(`"choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}],"usage":null`),
			head(`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null`),
			head(`"choices":[],` + usage),
			"[DONE]",
		}},
		{"Chat, for a client that did not ask for the usage", hidden, `{"id":"c","model":"m","choices":[{"index":0,"message":{"content":"Hi"},"finish_reason":"stop"}],` + usage + `}`, []string{
			head(`"choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}]`),
			head(`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]`),
			"[DONE]",
		}},
		{"Chat, a document without usage", chatStream(), `{"id":"c","model":"m","choices":[{"message":{"content":"Hi"},"finish_reason":"stop"}]}`, []string{
			head(`"choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}],"usage":null`),
			head(`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null`),
			"[DONE]",
		}},
		{"Chat, two choices, and what a server says beside them", hidden, `{"id":"c","model":"m","citations":["x"],"choices":[{"index":1,"message":{"content":"A"},"stop_reason":7,"finish_reason":"stop"},{"index":0,"message":{},"finish_reason":"length"}]}`, []string{
			head(`"choices":[{"index":1,"delta":{"content":"A"},"finish_reason":null}]`),
			head(`"choices":[{"index":1,"delta":{},"stop_reason":7,"finish_reason":"stop"}]`),
			head(`"choices":[{"index":0,"delta":{},"finish_reason":null}]`),
			head(`"choices":[{"index":0,"delta":{},"finish_reason":"length"}],"citations":["x"]`),
			"[DONE]",
		}},
		{"Mistral, whose client always gets the usage", mistral, `{"id":"c","model":"m","choices":[{"index":0,"message":{"content":"A"},"finish_reason":"stop"},{"index":1,"message":{"content":"B"},"finish_reason":"stop"}],` + usage + `}`, []string{
			head(`"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":null}]`),
			head(`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]`),
			head(`"choices":[{"index":1,"delta":{"content":"B"},"finish_reason":null}]`),
			head(`"choices":[{"index":1,"delta":{},"finish_reason":"stop"}],` + usage),
			"[DONE]",
		}},
		{"Responses, the client's own tools", responsesStream(), `{"id":"r","status":"incomplete","tool_usage":{},"completed_at":1,"output":[` +
			`{"id":"a","type":"function_call","status":"completed","name":"f","call_id":"c1","arguments":"{\"a\":1}"},{"type":"custom_tool_call","call_id":"c2","name":"g","input":""}]}`, []string{
			`{"type":"response.created","sequence_number":0,"response":{"id":"r","status":"in_progress","completed_at":null,"output":[]}}`,
			`{"type":"response.in_progress","sequence_number":1,"response":{"id":"r","status":"in_progress","completed_at":null,"output":[]}}`,
			`{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"a","type":"function_call","status":"in_progress","name":"f","call_id":"c1","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","sequence_number":3,"item_id":"a","output_index":0,"delta":"{\"a\":1}"}`,
			`{"type":"response.function_call_arguments.done","sequence_number":4,"item_id":"a","output_index":0,"name":"f","arguments":"{\"a\":1}"}`,
			`{"type":"response.output_item.done","sequence_number":5,"output_index":0,"item":{"id":"a","type":"function_call","status":"completed","name":"f","call_id":"c1","arguments":"{\"a\":1}"}}`,
			`{"type":"response.output_item.added","sequence_number":6,"output_index":1,"item":{"type":"custom_tool_call","call_id":"c2","name":"g","input":""}}`,
			`{"type":"response.custom_tool_call_input.done","sequence_number":7,"output_index":1,"name":"g","input":""}`,
			`{"type":"response.output_item.done","sequence_number":8,"output_index":1,"item":{"type":"custom_tool_call","call_id":"c2","name":"g","input":""}}`,
			`{"type":"response.incomplete","sequence_number":9,"response":{"id":"r","status":"incomplete","tool_usage":{},"completed_at":1,"output":[` +
				`{"id":"a","type":"function_call","status":"completed","name":"f","call_id":"c1","arguments":"{\"a\":1}"},{"type":"custom_tool_call","call_id":"c2","name":"g","input":""}]}}`,
		}},
		{"Messages, a tool without input and one with", messagesStream(), `{"type":"message","content":[{"type":"tool_use","id":"t","name":"f","input":{}},{"type":"tool_use","id":"u","name":"g","input":{"a": "\"b"}}],` +
			`"stop_reason":"tool_use","context_management":{"applied_edits":[]},"usage":{"input_tokens":3,"output_tokens":9}}`, []string{
			`{"type":"message_start","message":{"type":"message","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"u","name":"g","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"a\":\"\\\"b\"}"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"context_management":{"applied_edits":[]},"usage":{"input_tokens":3,"output_tokens":9}}`,
			`{"type":"message_stop"}`,
		}},
		{"Messages, blocks that come at once", messagesStream(), `{"type":"message","content":[{"type":"redacted_thinking","data":"AA=="},{"type":"new","input":{"a":1}}],"stop_reason":"end_turn"}`, []string{
			`{"type":"message_start","message":{"type":"message","content":[],"stop_reason":null}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"redacted_thinking","data":"AA=="}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"new","input":{"a":1}}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`{"type":"message_stop"}`,
		}},
		{"Messages, members that say nothing", messagesStream(), `{"type":"message","content":[{"type":"text","text":"","citations":null},{"type":"thinking","thinking":"","signature":"s"},{"type":"tool_use","name":"f","input":null}],"stop_reason":"end_turn"}`, []string{
			`{"type":"message_start","message":{"type":"message","content":[],"stop_reason":null}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"","citations":null}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"s"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"f","input":null}}`,
			`{"type":"content_block_stop","index":2}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			`{"type":"message_stop"}`,
		}},
		{"InvokeModel, what a guardrail says", invokeStream(), `{"type":"message","content":[{"type":"text","text":"A"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":9},` +
			`"amazon-bedrock-trace":{"guardrail":{"modelOutput":["B"]}},"amazon-bedrock-guardrailAction":"INTERVENED"}`, []string{
			`chunk {"type":"message_start","message":{"type":"message","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":0}},"amazon-bedrock-guardrailAction":"INTERVENED"}`,
			`chunk {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""},"amazon-bedrock-guardrailAction":"INTERVENED"}`,
			`chunk {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"A"},"amazon-bedrock-guardrailAction":"INTERVENED"}`,
			`chunk {"type":"content_block_stop","index":0,"amazon-bedrock-guardrailAction":"INTERVENED"}`,
			`chunk {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":3,"output_tokens":9},"amazon-bedrock-guardrailAction":"INTERVENED"}`,
			`chunk {"type":"message_stop","amazon-bedrock-trace":{"guardrail":{"modelOutput":["B"]}},"amazon-bedrock-guardrailAction":"INTERVENED"}`,
		}},
		{"InvokeModel, a tool and no guardrail", invokeStream(), `{"type":"message","content":[{"type":"tool_use","id":"u","name":"g","input":{"a": 1}}],"stop_reason":"tool_use"}`, []string{
			`chunk {"type":"message_start","message":{"type":"message","content":[],"stop_reason":null}}`,
			`chunk {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"u","name":"g","input":{}}}`,
			`chunk {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`,
			`chunk {"type":"content_block_stop","index":0}`,
			`chunk {"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
			`chunk {"type":"message_stop"}`,
		}},
		{"Gemini, candidates that the document does not number", array, `{"candidates":[{"content":{"parts":[{"text":"A"}]},"finishReason":"STOP"},{"content":{"parts":[{"text":"B"}]},"finishReason":"STOP"}]}`, []string{
			`{"candidates":[{"content":{"parts":[{"text":"A"}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP"}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"B"}]},"index":1}]}`,
			`{"candidates":[{"content":{"parts":[{"text":""}]},"index":1,"finishReason":"STOP"}]}`,
		}},
		{"Gemini, two candidates, one of them without content", array, `{"candidates":[{"content":{"parts":[{"text":"A","thought":true},{"functionCall":{"name":"f"}}],"role":"model"},"finishReason":"STOP","index":0},` +
			`{"content":{"role":"model"},"finishReason":"MAX_TOKENS","index":1}],"usageMetadata":{"a":1},"responseId":"r"}`, []string{
			`{"candidates":[{"content":{"parts":[{"text":"A","thought":true}],"role":"model"},"index":0}],"responseId":"r"}`,
			`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"f"}}],"role":"model"},"index":0}],"responseId":"r"}`,
			`{"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"index":0,"finishReason":"STOP"}],"responseId":"r"}`,
			`{"candidates":[{"content":{"role":"model"},"index":1,"finishReason":"MAX_TOKENS"}],"responseId":"r","usageMetadata":{"a":1}}`,
		}},
		{"Gemini, texts that are none", array, `{"candidates":[{"content":{"parts":[{"text":true},{"thoughtSignature":"s","text":null},{"text":"A","thought":true}]},"finishReason":"STOP"}]}`, []string{
			`{"candidates":[{"content":{"parts":[{"text":true}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":null,"thoughtSignature":"s"}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"A","thought":true}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":""}]},"finishReason":"STOP"}]}`,
		}},
		{"Converse, every block that has events", converseStream(), `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"T","signature":"s"}}},{"reasoningContent":{"redactedContent":"AA=="}},` +
			`{"citationsContent":{"content":[{"text":"A"}],"citations":[{"title":"x"}]}},{"toolUse":{"toolUseId":"t","name":"f","input":{"a":1}}}]}},"stopReason":"tool_use","usage":{"inputTokens":1},"metrics":{"latencyMs":2}}`, []string{
			`messageStart {"role":"assistant"}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"T"}}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"s"}}}`,
			`contentBlockStop {"contentBlockIndex":0}`,
			`contentBlockDelta {"contentBlockIndex":1,"delta":{"reasoningContent":{"redactedContent":"AA=="}}}`,
			`contentBlockStop {"contentBlockIndex":1}`,
			`contentBlockDelta {"contentBlockIndex":2,"delta":{"text":"A"}}`,
			`contentBlockDelta {"contentBlockIndex":2,"delta":{"citation":{"title":"x"}}}`,
			`contentBlockStop {"contentBlockIndex":2}`,
			`contentBlockStart {"contentBlockIndex":3,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`,
			`contentBlockDelta {"contentBlockIndex":3,"delta":{"toolUse":{"input":"{\"a\":1}"}}}`,
			`contentBlockStop {"contentBlockIndex":3}`,
			`messageStop {"stopReason":"tool_use"}`,
			`metadata {"usage":{"inputTokens":1},"metrics":{"latencyMs":2}}`,
		}},
		{"Converse, texts with nothing in them", converseStream(), `{"output":{"message":{"role":"assistant","content":[{"text":"","image":null},{"reasoningContent":{"reasoningText":{"text":"","signature":"s"},"redactedContent":null}},` +
			`{"citationsContent":{"content":[{"text":""}],"citations":null}}]}},"stopReason":"end_turn"}`, []string{
			`messageStart {"role":"assistant"}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":""}}`,
			`contentBlockStop {"contentBlockIndex":0}`,
			`contentBlockDelta {"contentBlockIndex":1,"delta":{"reasoningContent":{"text":""}}}`,
			`contentBlockDelta {"contentBlockIndex":1,"delta":{"reasoningContent":{"signature":"s"}}}`,
			`contentBlockStop {"contentBlockIndex":1}`,
			`contentBlockDelta {"contentBlockIndex":2,"delta":{"text":""}}`,
			`contentBlockStop {"contentBlockIndex":2}`,
			`messageStop {"stopReason":"end_turn"}`,
			`metadata {}`,
		}},
		{"Converse, an input that is a list, and a message with more than a role", converseStream(), `{"output":{"message":{"role":"assistant","new":"x","content":[{"toolUse":{"toolUseId":"t","name":"f","input":["a"]}}]}},"stopReason":"tool_use"}`, []string{
			`messageStart {"role":"assistant","new":"x"}`,
			`contentBlockStart {"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"toolUse":{"input":"[\"a\"]"}}}`,
			`contentBlockStop {"contentBlockIndex":0}`,
			`messageStop {"stopReason":"tool_use"}`,
			`metadata {}`,
		}},
		{"Ollama, a call alone, with the likelihood of its tokens", ollamaStream(), `{"model":"m","message":{"role":"assistant","content":"","images":null,"tool_calls":[{"function":{"name":"f"}}]},"done":true,"logprobs":[1],"eval_count":2}`, []string{
			`{"model":"m","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"f"}}]},"done":false}`,
			`{"model":"m","message":{"role":"assistant","content":""},"done":true,"logprobs":[1],"eval_count":2}`,
		}},
	} {
		stream, err := c.format.Replay([]byte(c.doc), replays(), nil)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := payloads(t, c.format, stream); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n got %s\nwant %s", c.name, strings.Join(got, "\n     "), strings.Join(c.want, "\n     "))
		}
	}
}

// TestReplayOfADocument: a request without a stream gets the document itself.
func TestReplayOfADocument(t *testing.T) {
	for _, f := range apis() {
		f.Stream = false
		l := ledger{}
		doc, _ := answerWith(t, f, "Hi")
		if got, err := f.Replay([]byte(doc), ReplayOptions{}, l.reserve); err != nil || string(got) != doc || l.calls > 0 {
			t.Errorf("%s: %s, %v, with %d reservations, want %s", f.API, got, err, l.calls, doc)
		}
	}
}

// TestReplayMakesNoStream: what is no whole answer of the API has no stream, and
// neither has one that says something for which no event is known. The client would
// miss that without a sign of it.
func TestReplayMakesNoStream(t *testing.T) {
	for name, c := range map[string]struct {
		format Format
		doc    string
	}{
		"no JSON":             {chatStream(), `{"choices":[`},
		"nothing":             {messagesStream(), ``},
		"an error":            {messagesStream(), `{"type":"error","error":{"type":"api_error","message":"m"}}`},
		"no end":              {geminiStream(), `{"candidates":[{"content":{"parts":[{"text":"A"}]}}]}`},
		"an answer of others": {converseStream(), `{"type":"message","content":[],"stop_reason":"end_turn"}`},
		"one of Converse":     {invokeStream(), `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"end_turn"}`},
		"more than a message": {converseStream(), `{"output":{"message":{"role":"assistant","content":[]},"new":"A"},"stopReason":"end_turn"}`},
	} {
		if got, err := c.format.Replay([]byte(c.doc), replays(), nil); !errors.Is(err, ErrMalformed) || got != nil {
			t.Errorf("%s: %q, %v, want %v", name, got, err, ErrMalformed)
		}
	}
	for _, c := range []struct {
		format        Format
		before, after string
		// said is what the document says in the one place, and lost what no event says there.
		said string
		lost []string
	}{
		{chatStream(), `{"choices":[{"message":{"tool_calls":`, `},"finish_reason":"stop"}]}`, `[{"function":{"name":"f"}}]`, []string{`["A"]`, `[null]`, `"A"`, `{"function":{}}`}},
		{messagesStream(), `{"type":"message","content":[`, `],"stop_reason":"end_turn"}`, `{"type":"text","text":"A"}`, []string{
			`"A"`, `null`, `[]`, `{"type":"text","text":["A"]}`, `{"type":"text","text":"A","citations":"B"}`, `{"type":"text","text":"A","citations":["B"]}`,
			`{"type":"thinking","thinking":7}`, `{"type":"thinking","thinking":"A","signature":{"a":1}}`, `{"type":"tool_use","input":"A"}`, `{"type":"tool_use","input":true}`,
		}},
		{invokeStream(), `{"type":"message","content":[`, `],"stop_reason":"end_turn","amazon-bedrock-guardrailAction":"NONE"}`, `{"type":"text","text":"A"}`, []string{`"A"`, `{"type":"text","text":["A"]}`}},
		{geminiStream(), `{"candidates":[{"content":`, `,"finishReason":"STOP"}]}`, `{"parts":[{"text":"A"}]}`, []string{`"A"`, `[{"text":"A"}]`, `{"parts":"A"}`, `{"parts":{"text":"A"}}`, `{"parts":["A"]}`}},
		{ollamaStream(), `{"message":{`, `},"done":true}`, `"thinking":"A","content":"B"`, []string{`"content":["A"]`, `"content":7`, `"thinking":{"a":"A"}`}},
		{converseStream(), `{"output":{"message":{"role":"assistant","content":[`, `]}},"stopReason":"end_turn"}`, `{"text":"A"}`, []string{
			`"A"`, `null`, `{"image":{"format":"png","source":{"bytes":"AA=="}}}`, `{"text":7}`, `{"text":["A"]}`,
			`{"toolUse":"f"}`,
			`{"reasoningContent":"A"}`, `{"reasoningContent":{"text":"A"}}`, `{"reasoningContent":{"reasoningText":"A"}}`, `{"reasoningContent":{"reasoningText":{"text":["A"]}}}`,
			`{"reasoningContent":{"reasoningText":{"text":"A","signature":7}}}`, `{"reasoningContent":{"reasoningText":{"text":"A","new":"B"}}}`, `{"reasoningContent":{"redactedContent":7}}`,
			`{"citationsContent":"A"}`, `{"citationsContent":{"content":"A"}}`, `{"citationsContent":{"content":["A"]}}`, `{"citationsContent":{"content":[{"text":7}]}}`,
			`{"citationsContent":{"content":[{"text":"A"},{"new":"B"}]}}`, `{"citationsContent":{"content":[{"text":"A","new":"B"}]}}`,
			`{"citationsContent":{"content":[],"citations":{"title":"x"}}}`, `{"citationsContent":{"content":[],"citations":["x"]}}`, `{"citationsContent":{"content":[],"new":"A"}}`,
		}},
	} {
		if _, err := c.format.Replay([]byte(c.before+c.said+c.after), replays(), nil); err != nil {
			t.Errorf("%s, %s: %v", c.format.API, c.said, err)
		}
		for _, lost := range c.lost {
			if got, err := c.format.Replay([]byte(c.before+lost+c.after), replays(), nil); !errors.Is(err, ErrMalformed) || got != nil {
				t.Errorf("%s, %s: %q, %v, want %v", c.format.API, lost, got, err, ErrMalformed)
			}
		}
	}
}

// changed returns doc with something else in each of its places: a value of every kind
// that says something, and a member or an element more.
func changed(t *testing.T, doc []byte) [][]byte {
	t.Helper()
	var out [][]byte
	x := index(t, doc)
	var walk func(p jsonval.Pos)
	walk = func(p jsonval.Pos) {
		at := x.Token(p)
		put := func(from int, value string, to int) {
			out = append(out, slices.Concat(doc[:from], []byte(value), doc[to:]))
		}
		for _, value := range []string{`"x y"`, `["x y"]`, `{"new":"x y"}`} {
			put(at.Offset, value, at.End)
		}
		comma := ","
		if blank(x.Raw(p)) {
			comma = ""
		}
		switch at.Kind {
		case jsonval.KindObjectStart:
			put(at.Offset+1, `"new":"x y"`+comma, at.Offset+1)
		case jsonval.KindArrayStart:
			put(at.Offset+1, `"x y"`+comma, at.Offset+1)
		default:
		}
		for _, v := range x.Members(p) {
			walk(v)
		}
		for _, v := range x.Elements(p) {
			walk(v)
		}
	}
	walk(0)
	return out
}

// TestReplayLosesNothing: whatever stands in some place of a document, the stream says
// that too, or there is none.
func TestReplayLosesNothing(t *testing.T) {
	for _, c := range []struct {
		format Format
		doc    string
	}{
		{chatStream(), `{"id":"c","model":"m","choices":[{"message":{"role":"assistant","content":"A","refusal":"B","reasoning_content":"C","audio":{"id":"a","transcript":"D"},"annotations":[{"type":"url_citation"}],` +
			`"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}},{"id":"c2","type":"custom","custom":{"name":"g","input":"E"}}]},"logprobs":{"content":[]},"finish_reason":"tool_calls"},` +
			`{"message":{"content":[{"type":"text","text":"F"}],"function_call":{"name":"f","arguments":"{}"}},"finish_reason":"stop"}],"usage":{"prompt_tokens":1}}`},
		{responsesStream(), `{"id":"r","status":"completed","output":[{"id":"a","type":"reasoning","summary":[{"type":"summary_text","text":"A"}],"content":[{"type":"reasoning_text","text":"B"}]},` +
			`{"id":"b","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"C","annotations":[{"type":"url_citation"}],"logprobs":[1]},{"type":"refusal","refusal":"D"}]},` +
			`{"id":"c","type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"id":"d","type":"custom_tool_call","call_id":"c2","name":"g","input":"E"},{"type":"web_search_call","action":{"query":"F"}}],"usage":{"input_tokens":1}}`},
		{messagesStream(), `{"id":"m","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"A","signature":"s"},{"type":"redacted_thinking","data":"AA=="},{"type":"text","text":"B","citations":[{"title":"C"}]},` +
			`{"type":"tool_use","id":"t","name":"f","input":{"a":"D"}}],"stop_reason":"tool_use","stop_sequence":null,"container":{"id":"c"},"context_management":{"applied_edits":[]},"usage":{"input_tokens":3,"output_tokens":9}}`},
		{invokeStream(), `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"A"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":9},` +
			`"amazon-bedrock-trace":{"guardrail":{"modelOutput":["B"]}},"amazon-bedrock-guardrailAction":"INTERVENED"}`},
		{geminiStream(), `{"candidates":[{"content":{"parts":[{"text":"A","thought":true},{"text":"B"},{"functionCall":{"name":"f","args":{"a":"C"}},"thoughtSignature":"s"},{"inlineData":{"mimeType":"image/png","data":"AA=="}}],"role":"model"},` +
			`"finishReason":"STOP","citationMetadata":{"citationSources":[{"uri":"D"}]}},{"content":{"role":"model"},"finishReason":"MAX_TOKENS"}],"usageMetadata":{"a":1},"responseId":"r"}`},
		{converseStream(), `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"A","signature":"s"}}},{"reasoningContent":{"redactedContent":"AA=="}},{"text":"B"},` +
			`{"citationsContent":{"content":[{"text":"C"}],"citations":[{"title":"D"}]}},{"toolUse":{"toolUseId":"t","name":"f","input":{"a":"E"}}}]}},"stopReason":"tool_use","additionalModelResponseFields":{"a":1},"usage":{"inputTokens":1}}`},
		{ollamaStream(), `{"model":"m","message":{"role":"assistant","content":"A","thinking":"B","images":["AA=="],"tool_calls":[{"function":{"name":"f","arguments":{"a":"C"}}}]},"done":true,"done_reason":"stop","logprobs":[{"token":"A"}],"eval_count":2}`},
	} {
		streams := 0
		for _, doc := range changed(t, []byte(c.doc)) {
			stream, err := c.format.Replay(doc, replays(), nil)
			if err != nil {
				continue
			}
			if c.format.API == APIInvoke {
				stream = decodeEvents(t, stream)
			}
			if streams++; !strings.Contains(string(stream), "x y") {
				t.Errorf("the stream of %s lacks something: %q", doc, stream)
			}
			checkReplayed(t, c.format, doc)
		}
		if streams == 0 {
			t.Errorf("%s: no document has a stream", c.format.API)
		}
	}
}

// TestReplayCutsLongTexts: every text that a stream may say piece by piece goes out in
// pieces of at most 4 KiB, each of them whole characters.
func TestReplayCutsLongTexts(t *testing.T) {
	long := strings.Repeat(`a\"\ud83d\ude80é`+"\U0001f680"+`\\ `, 500)
	input := `"{\"a\":\"` + strings.Repeat(`b\\n`, 4000) + `\"}"`
	object := `{"a":"` + long + `"}`
	for _, c := range []struct {
		format Format
		doc    string
		// texts is how many of them the document has.
		texts int
	}{
		{chatStream(), `{"choices":[{"index":0,"message":{"reasoning_content":"` + long + `","role":"assistant","content":"` + long + `","refusal":"` + long + `","tool_calls":[]},"logprobs":{},"finish_reason":"stop"}],"usage":{}}`, 3},
		{responsesStream(), `{"status":"completed","output":[{"id":"a","type":"reasoning","summary":[{"type":"summary_text","text":"` + long + `"}],"content":[{"type":"reasoning_text","text":"` + long + `"}]},` +
			`{"id":"b","type":"message","content":[{"type":"output_text","text":"` + long + `","annotations":[],"logprobs":[]},{"type":"refusal","refusal":"` + long + `"}]},` +
			`{"id":"c","type":"function_call","name":"f","arguments":` + input + `},{"id":"d","type":"custom_tool_call","name":"g","input":"` + long + `"}]}`, 6},
		{messagesStream(), `{"type":"message","content":[{"type":"thinking","thinking":"` + long + `","signature":"s"},{"type":"text","text":"` + long + `","citations":[]},{"type":"tool_use","id":"t","name":"f","input":` + object + `}],"stop_reason":"tool_use","usage":{}}`, 3},
		{invokeStream(), `{"type":"message","content":[{"type":"thinking","thinking":"` + long + `","signature":"s"},{"type":"text","text":"` + long + `"}],"stop_reason":"end_turn","amazon-bedrock-guardrailAction":"NONE"}`, 2},
		{geminiStream(), `{"candidates":[{"content":{"parts":[{"text":"` + long + `","thought":true},{"text":"` + long + `"}]},"finishReason":"STOP"}]}`, 2},
		{converseStream(), `{"output":{"message":{"role":"assistant","content":[{"reasoningContent":{"reasoningText":{"text":"` + long + `"}}},{"text":"` + long + `"},{"citationsContent":{"content":[{"text":"` + long + `"}],"citations":[{}]}},` +
			`{"toolUse":{"toolUseId":"t","name":"f","input":` + object + `}}]}},"stopReason":"tool_use"}`, 4},
		{ollamaStream(), `{"message":{"role":"assistant","thinking":"` + long + `","content":"` + long + `"},"done":true}`, 2},
	} {
		o := replays()
		o.MaxEvent = 1 << 20
		stream, err := c.format.Replay([]byte(c.doc), o, nil)
		if err != nil {
			t.Fatal(err)
		}
		if a, b := said(t, c.format, FramingNone, []byte(c.doc)), said(t, c.format, c.format.Framing(""), stream); a != b {
			t.Errorf("%s: the document and its stream do not say the same", c.format.API)
		}
		pieces := 0
		for _, p := range payloads(t, c.format, stream) {
			if c.format.API == APIResponses && !strings.Contains(p[:60], ".delta") {
				// These events have a text once more, and whole.
				continue
			}
			if len(p) > replayPiece+300 {
				t.Errorf("%s: an event of %d bytes: %.100s", c.format.API, len(p), p)
			}
			if len(p) > replayPiece-300 {
				pieces++
			}
			_, text, _ := strings.Cut(p, "{")
			if err := jsonval.Validate([]byte("{"+text), jsonval.ScanOptions{}); p != "[DONE]" && err != nil {
				t.Errorf("%s: %v in %.100s", c.format.API, err, p)
			}
		}
		if pieces < 3*c.texts {
			t.Errorf("%s: %d pieces of %d texts", c.format.API, pieces, c.texts)
		}
	}
}

// TestReplayMaxEvent: a stream whose longest event is just what the Node allows for
// one is whole, and a Framer with this limit reads it. An event of a byte more is too
// large, and nothing comes back.
func TestReplayMaxEvent(t *testing.T) {
	array := geminiStream()
	array.Array = true
	for _, f := range append(apis(), array) {
		doc, _ := answerWith(t, f, strings.Repeat("a", 1000))
		framing, o := f.Framing(""), replays()
		stream, err := f.Replay([]byte(doc), o, nil)
		if err != nil {
			t.Fatal(err)
		}
		most := 0
		for _, frame := range frames(t, framing, stream) {
			most = max(most, len(frame))
		}
		for n, fits := range map[int]bool{most: true, most - 1: false} {
			o.MaxEvent = n
			got, err := f.Replay([]byte(doc), o, nil)
			if fits != (err == nil) || !fits && (!errors.Is(err, jsonval.ErrTooLarge) || got != nil) {
				t.Errorf("%s, %s: an event of %d bytes with a limit of %d: %v", f.API, framing, most, n, err)
			}
			if _, err := split(t, answerFixture{file: extension(framing)}, n, stream); fits != (err == nil) {
				t.Errorf("%s, %s: a Framer with a limit of %d: %v", f.API, framing, n, err)
			}
		}
	}
}

// TestReplayTakesWhatItReserves: a replay has a Memory reserve what it takes before it
// does, the stream included, and no more than ReplayOptions.MaxCost.
func TestReplayTakesWhatItReserves(t *testing.T) {
	for _, f := range apis() {
		for name, text := range map[string]string{"a short text": "Hi", "a long text": strings.Repeat("a b ", 7<<10)} {
			doc, _ := answerWith(t, f, text)
			o := ReplayOptions{MaxEvent: 1 << 20, MaxCost: 1 << 20}
			l := ledger{most: 1 << 40}
			var stream []byte
			held := allocs.Held(func() any {
				var err error
				if stream, err = f.Replay([]byte(doc), o, l.reserve); err != nil {
					t.Fatal(err)
				}
				return stream
			})
			if held > l.reserved || l.reserved > o.MaxCost {
				t.Errorf("%s, %s: a stream of %d bytes holds %d, has reserved %d and may take %d", f.API, name, len(stream), held, l.reserved, o.MaxCost)
			}
			some := ledger{most: l.reserved - 1}
			if got, err := f.Replay([]byte(doc), o, some.reserve); !errors.Is(err, errNone) || errors.Is(err, jsonval.ErrTooLarge) || got != nil {
				t.Errorf("%s, %s: with %d of %d bytes: %v, want %v", f.API, name, some.most, l.reserved, err, errNone)
			}
			o.MaxCost = int64(len(doc))
			if got, err := f.Replay([]byte(doc), o, nil); !errors.Is(err, jsonval.ErrTooLarge) || got != nil {
				t.Errorf("%s, %s: with a bound of %d of %d bytes: %v, want %v", f.API, name, o.MaxCost, l.reserved, err, jsonval.ErrTooLarge)
			}
		}
	}
}
