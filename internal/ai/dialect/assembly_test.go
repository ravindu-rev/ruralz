// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// bounds are those of an Assembly that no answer here goes past unless it is to.
func bounds() AssemblyOptions {
	return AssemblyOptions{MaxDocument: 32 << 10, MaxFrame: 1 << 20, MaxCost: 1 << 20}
}

// assembled returns the document that an Assembly makes of an answer that comes in
// pieces of at most n bytes, or its error.
func assembled(f Format, framing Framing, body []byte, n int, o AssemblyOptions) ([]byte, error) {
	a := NewAssembly(f, framing, o)
	for p := range slices.Chunk(body, n) {
		if err := a.Write(p, nil); err != nil {
			return nil, err
		}
	}
	return a.Document(ai.Usage{Input: 7, CacheRead: 5, Output: 3, Reasoning: 2}, UsageFinal, nil)
}

// said returns all text of an answer by the message, the kind and what the API
// calls it, with the calls of its tools: what a stream says piece by piece and a
// document at once.
func said(tb testing.TB, f Format, framing Framing, body []byte) string {
	tb.Helper()
	texts, calls := map[string]string{}, map[string][]int{}
	r := NewReader(f, framing, AnswerOptions{})
	for _, frame := range frames(tb, framing, body) {
		e, err := r.Read(frame)
		if err != nil {
			tb.Fatal(err)
		}
		for i := range e.Parts {
			p := &e.Parts[i]
			if p.Repeat || p.Message < 0 {
				continue
			}
			of := fmt.Sprintf("message %d, block %d, %s", p.Message, p.Block, p.Kind)
			switch {
			case f.API != APIChat:
			case p.Kind != KindToolCall:
				// A stream of Chat Completions numbers the calls, and not the parts
				// of a text.
				of = fmt.Sprintf("message %d, %s", p.Message, p.Kind)
			default:
				// A document has its calls in their order, whatever numbers they have.
				of = fmt.Sprintf("message %d, %s %s", p.Message, p.Type, p.Kind)
				n := slices.Index(calls[of], p.Block)
				if n < 0 || framing == FramingNone {
					n = len(calls[of])
					calls[of] = append(calls[of], p.Block)
				}
				of += fmt.Sprintf(" %d", n)
			}
			for name, s := range map[string]Span{" ID": p.ID, " name": p.Name} {
				if raw := e.Raw(s); !blank(raw) {
					texts[of+name] = string(raw)
				}
			}
			switch raw := e.Raw(p.Value); {
			case blank(raw), string(raw) == "null":
			case f.API == APIGemini && p.Kind == KindToolCall:
				// The arguments are whole, or in pieces that say where they go.
				for at, value := range argued(raw) {
					texts[of+at] += value
				}
			case f.API == APIResponses && raw[0] != '"':
				// The events say the whole of what is no string more than once. No text
				// is one of those.
				if p.Kind != KindText && p.Kind != KindReasoning && p.Kind != KindRefusal {
					texts[of] = string(raw)
				}
			case f.API == APIConverse && p.Kind == KindToolCall && framing == FramingNone:
				// A document has the arguments as they are, and a stream the JSON text of
				// them in strings.
				texts[of] += string(raw)
			case raw[0] == '"' && p.Kind == KindToolCall:
				// The arguments are JSON text in a string, or that itself.
				texts[of] += string(jsonval.AppendUnescaped(nil, raw[1:len(raw)-1]))
			case raw[0] == '"':
				texts[of] += string(raw[1 : len(raw)-1])
			default:
				texts[of] += string(raw)
			}
		}
	}
	out := make([]string, 0, len(texts))
	for of, text := range texts {
		if blank([]byte(text)) {
			continue
		}
		out = append(out, of+": "+strings.Join(slices.Collect(func(yield func(string) bool) {
			for run := range runs([]byte(text)) {
				if !yield(string(run)) {
					return
				}
			}
		}), ""))
	}
	slices.Sort(out)
	return strings.Join(out, "\n") + "\nstop: " + r.Stop.String()
}

// argued returns what is in the arguments of a call of Gemini by its place there: in
// raw, the JSON text of the whole ones or of a list of partialArgs.
func argued(raw []byte) map[string]string {
	out := map[string]string{}
	var pieces []map[string]any
	if json.Unmarshal(raw, &pieces) == nil {
		for _, e := range pieces {
			for _, name := range []string{"stringValue", "numberValue", "boolValue", "nullValue"} {
				if value, ok := e[name]; ok {
					out[fmt.Sprintf(" %v", e["jsonPath"])] += fmt.Sprint(value)
				}
			}
		}
		return out
	}
	var leaves func(at string, value any)
	leaves = func(at string, value any) {
		switch value := value.(type) {
		case map[string]any:
			for name, v := range value {
				if strings.Contains(name, " ") {
					leaves(at+"['"+name+"']", v)
				} else {
					leaves(at+"."+name, v)
				}
			}
		case []any:
			for i, v := range value {
				leaves(fmt.Sprintf("%s[%d]", at, i), v)
			}
		default:
			out[at] = fmt.Sprint(value)
		}
	}
	var whole any
	if json.Unmarshal(raw, &whole) != nil {
		whole = string(raw)
	}
	leaves(" $", whole)
	return out
}

// TestAssemblyFixtures compares the documents of the documented answers of every
// API with golden files. How the answer is cut into pieces makes no difference, and
// the document of a stream says what the stream did.
func TestAssemblyFixtures(t *testing.T) {
	for _, f := range answerFixtures() {
		if f.operation != OpGenerate {
			continue
		}
		t.Run(f.file, func(t *testing.T) {
			var want string
			for _, n := range []int{1 << 20, 1, 7, 1000} {
				doc, err := assembled(f.format(), f.framing(), f.body(t), n, bounds())
				got := string(doc) + "\n"
				if err != nil {
					got = "error: " + err.Error() + "\n"
				} else if a, b := said(t, f.format(), f.framing(), f.body(t)), said(t, f.format(), FramingNone, doc); a != b {
					t.Errorf("the answer says\n%s\nand its document\n%s", a, b)
				}
				if want == "" {
					want = got
				} else if got != want {
					t.Errorf("in pieces of %d bytes:\n got %s\nwant %s", n, got, want)
				}
			}
			golden(t, []byte(want), "assembled", f.file+".txt")
		})
	}
}

// streamed returns the frames of a stream with the payloads.
func streamed(tb testing.TB, framing Framing, payloads ...string) []byte {
	tb.Helper()
	var out []byte
	for i, p := range payloads {
		switch {
		case framing == FramingArray && i > 0:
			out = append(out, ",\r\n"...)
		case framing == FramingArray:
			out = append(out, '[')
		}
		out = append(out, frameOf(tb, framing, p)...)
		if framing == FramingLines {
			out = append(out, '\n')
		}
	}
	if framing == FramingArray {
		out = append(out, ']')
	}
	return out
}

// The formats of the streams.
func chatStream() Format      { return streamOf(v1alpha1.AIDialectOpenAI, APIChat) }
func mistralStream() Format   { return streamOf(v1alpha1.AIDialectMistral, APIChat) }
func responsesStream() Format { return streamOf(v1alpha1.AIDialectOpenAI, APIResponses) }
func messagesStream() Format  { return streamOf(v1alpha1.AIDialectAnthropic, APIMessages) }
func geminiStream() Format    { return streamOf(v1alpha1.AIDialectGemini, APIGemini) }
func converseStream() Format  { return streamOf(v1alpha1.AIDialectBedrock, APIConverse) }
func invokeStream() Format    { return streamOf(v1alpha1.AIDialectBedrock, APIInvoke) }
func ollamaStream() Format    { return streamOf(v1alpha1.AIDialectOllama, APIOllama) }

// TestAssembly: the document of a stream has what each of its events adds.
func TestAssembly(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":5,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":2}}`
	start := `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":1}}}`
	begin := func(block string) string {
		return `{"type":"content_block_start","index":0,"content_block":` + block + `}`
	}
	delta := func(d string) string { return `{"type":"content_block_delta","index":0,"delta":` + d + `}` }
	stop := []string{`{"type":"content_block_stop","index":0}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":9}}`, `{"type":"message_stop"}`}
	message := func(block string) string {
		return `{"id":"m","type":"message","role":"assistant","content":[` + block + `],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":9},"stop_sequence":null}`
	}
	converse := func(content string) string {
		return `{"output":{"message":{"role":"assistant","content":[` + content + `]}},"stopReason":"end_turn","usage":{"inputTokens":1}}`
	}
	ends := []string{`contentBlockStop {"contentBlockIndex":0}`, `messageStop {"stopReason":"end_turn","p":"abc"}`, `metadata {"usage":{"inputTokens":1},"p":"ab"}`}
	for _, c := range []struct {
		name   string
		format Format
		events []string
		want   string
	}{
		{"Chat, usage that the client did not ask for", chatStream(), []string{
			`{"id":"a","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}`,
			`{"id":"a","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
		}, `{"id":"a","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Hi"},"finish_reason":"stop"}],` + usage + `}`},
		{"Chat, usage with a null in every chunk but the last", chatStream(), []string{
			`{"choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":"stop"}],"usage":null}`,
			`{"choices":[],"usage":{"prompt_tokens":1}}`,
		}, `{"choices":[{"index":0,"message":{"content":"Hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1}}`},
		{"Chat, usage that grows with every chunk", chatStream(), []string{
			`{"choices":[{"index":0,"delta":{"content":"H"}}],"usage":{"completion_tokens":1}}`,
			`{"choices":[{"index":0,"delta":{"content":"i"},"finish_reason":"stop"}],"usage":{"completion_tokens":2}}`,
		}, `{"choices":[{"index":0,"message":{"content":"Hi"},"finish_reason":"stop"}],"usage":{"completion_tokens":2}}`},
		{"Chat, two choices side by side", chatStream(), []string{
			`{"choices":[{"index":1,"delta":{"content":"B"}}],"usage":{}}`,
			`{"choices":[{"index":0,"delta":{"content":"A"}},{"index":1,"delta":{"content":"b"},"finish_reason":"length"}]}`,
			`{"choices":[{"index":0,"delta":{"content":"a"},"finish_reason":"stop"}]}`,
		}, `{"choices":[{"index":0,"message":{"content":"Aa"},"finish_reason":"stop"},{"index":1,"message":{"content":"Bb"},"finish_reason":"length"}],"usage":{}}`},
		{"Chat, a role and an empty name in every chunk", chatStream(), []string{
			`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":"}}]},"finish_reason":""}],"usage":{}}`,
			`{"choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"","type":"function","function":{"name":"","arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"choices":[{"index":0,"delta":{"role":"","content":null},"finish_reason":null}]}`,
		}, `{"choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}],"content":null},"finish_reason":"tool_calls"}],"usage":{}}`},
		{"Chat, two calls with one number", chatStream(), []string{
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"f","arguments":"{}"}}]}}],"usage":{}}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c2","function":{"name":"g","arguments":"{"}}]}}]}`,
			`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`,
		}, `{"choices":[{"index":0,"message":{"tool_calls":[{"id":"c1","function":{"name":"f","arguments":"{}"}},{"id":"c2","function":{"name":"g","arguments":"{}"}}],"content":null},"finish_reason":"tool_calls"}],"usage":{}}`},
		{"Chat, members with nothing in them behind others", chatStream(), []string{
			`{"choices":[{"index":0,"delta":{"role":"assistant","content":"A","tool_calls":[{"index":0,"id":"c","function":{"name":"f","arguments":"{}"}}]}}],"usage":{"prompt_tokens":1}}`,
			`{"choices":[{"index":0,"delta":{"role":"","content":[],"tool_calls":{}},"finish_reason":"tool_calls"}],"usage":{}}`,
		}, `{"choices":[{"index":0,"message":{"role":"assistant","content":"A","tool_calls":[{"id":"c","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1}}`},
		{"Chat, a legacy function", chatStream(), []string{
			`{"choices":[{"index":0,"delta":{"function_call":{"name":"f","arguments":"{\"a\""}}}],"usage":{}}`,
			`{"choices":[{"index":0,"delta":{"function_call":{"arguments":":1}"}},"finish_reason":"function_call"}]}`,
		}, `{"choices":[{"index":0,"message":{"function_call":{"name":"f","arguments":"{\"a\":1}"},"content":null},"finish_reason":"function_call"}],"usage":{}}`},
		{"Chat, a server that repeats the whole message", chatStream(), []string{
			`{"choices":[{"index":0,"message":{"content":"A"},"delta":{"content":"A"}}],"usage":{}}`,
			`{"choices":[{"index":0,"message":{"content":"Ab"},"delta":{"content":"b"},"finish_reason":"stop"}]}`,
		}, `{"choices":[{"index":0,"message":{"content":"Ab"},"finish_reason":"stop"}],"usage":{}}`},
		{"Chat, a character in two halves", chatStream(), []string{
			`{"choices":[{"index":0,"delta":{"content":"\ud83d"}}],"usage":{}}`,
			`{"choices":[{"index":0,"delta":{"content":"\ude80 caf` + "\xc3" + `"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":"` + "\xa9" + `"},"finish_reason":"stop"}]}`,
		}, `{"choices":[{"index":0,"message":{"content":"\ud83d\ude80 café"},"finish_reason":"stop"}],"usage":{}}`},
		{"Mistral, words around a part", mistralStream(), []string{
			`{"choices":[{"index":0,"delta":{"content":"See"}}],"usage":{}}`,
			`{"choices":[{"index":0,"delta":{"content":[{"type":"reference","reference_ids":[1]}]}}]}`,
			`{"choices":[{"index":0,"delta":{"content":" the"}}]}`,
			`{"choices":[{"index":0,"delta":{"content":""}}]}`,
			`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":" lamp"}]},"finish_reason":"stop"}]}`,
		}, `{"choices":[{"index":0,"message":{"content":[{"type":"text","text":"See"},{"type":"reference","reference_ids":[1]},{"type":"text","text":" the lamp"}]},"finish_reason":"stop"}],"usage":{}}`},
		{"Mistral, thoughts that have ended and others", mistralStream(), []string{
			`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"A"}],"closed":true}]}}],"usage":{}}`,
			`{"choices":[{"index":0,"delta":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"B"}]}]},"finish_reason":"stop"}]}`,
		}, `{"choices":[{"index":0,"message":{"content":[{"type":"thinking","thinking":[{"type":"text","text":"A"}],"closed":true},{"type":"thinking","thinking":[{"type":"text","text":"B"}]}]},"finish_reason":"stop"}],"usage":{}}`},
		{"Responses, one that its cap has cut", responsesStream(), []string{
			`{"type":"response.created","response":{"id":"r","status":"in_progress","output":[]}}`,
			`{"type":"response.incomplete","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}}`,
		}, `{"id":"r","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[]}`},
		{"Messages, a tool without input", messagesStream(), slices.Concat([]string{
			start, begin(`{"type":"tool_use","id":"t","name":"f","input":{}}`), delta(`{"type":"input_json_delta","partial_json":""}`),
		}, stop), message(`{"type":"tool_use","id":"t","name":"f","input":{}}`)},
		{"Messages, input with space between its tokens", messagesStream(), slices.Concat([]string{
			start, begin(`{"type":"tool_use","id":"t","name":"f","input":{}}`), delta(`{"type":"input_json_delta","partial_json":"{\n \"a\": "}`), delta(`{"type":"input_json_delta","partial_json":"\" \\\"b\"}"}`),
		}, stop), message(`{"type":"tool_use","id":"t","name":"f","input":{"a":" \"b"}}`)},
		{"Messages, two citations", messagesStream(), slices.Concat([]string{
			start, begin(`{"type":"text","text":"","citations":[]}`), delta(`{"type":"text_delta","text":"A"}`), delta(`{"type":"citations_delta","citation":{"title":"x y"}}`), delta(`{"type":"citations_delta","citation":{"title":"z"}}`),
		}, stop), message(`{"type":"text","text":"A","citations":[{"title":"x y"},{"title":"z"}]}`)},
		{"Gemini, thoughts, text and a signature", geminiStream(), []string{
			`{"candidates":[{"content":{"parts":[{"text":"T","thought":true}],"role":"model"}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"t","thought":true},{"text":"A"}],"role":"model"}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"b"}],"role":"model"}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"c","thoughtSignature":"s"}],"role":"model"}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"a":1}}`,
		}, `{"candidates":[{"content":{"parts":[{"text":"Tt","thought":true},{"text":"Ab"},{"text":"c","thoughtSignature":"s"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"a":1}}`},
		{"Gemini, a source that two chunks have", geminiStream(), []string{
			`{"candidates":[{"content":{"parts":[{"text":"A"}]},"citationMetadata":{"citationSources":[{"uri":"x"}]}}]}`,
			`{"candidates":[{"finishReason":"STOP","citationMetadata":{"citationSources":[{"uri": "x"},{"uri":"y"}]}}]}`,
		}, `{"candidates":[{"content":{"parts":[{"text":"A"}]},"citationMetadata":{"citationSources":[{"uri":"x"},{"uri":"y"}]},"finishReason":"STOP"}]}`},
		{"Gemini, a last chunk with nothing in its members", geminiStream(), []string{
			`{"candidates":[{"content":{"parts":[{"text":"A"}],"role":"model"}}],"usageMetadata":{"a":1}}`,
			`{"candidates":[{"content":[],"finishReason":"STOP"}],"usageMetadata":{}}`,
		}, `{"candidates":[{"content":{"parts":[{"text":"A"}],"role":"model"},"finishReason":"STOP"}],"usageMetadata":{"a":1}}`},
		{"Gemini, sources and something new beside them", geminiStream(), []string{
			`{"candidates":[{"content":{"parts":[{"text":"A"}]},"citationMetadata":{"new":1}}]}`,
			`{"candidates":[{"finishReason":"STOP","citationMetadata":{"new":2,"citationSources":[{"uri":"x"}]}}]}`,
		}, `{"candidates":[{"content":{"parts":[{"text":"A"}]},"citationMetadata":{"new":2,"citationSources":[{"uri":"x"}]},"finishReason":"STOP"}]}`},
		{"Gemini, the likelihood of each token", geminiStream(), []string{
			`{"candidates":[{"content":{"parts":[{"text":"A"}]},"logprobsResult":{"chosenCandidates":[{"token":"A"}]}}]}`,
			`{"candidates":[{"content":{"parts":[{"text":"b"}]},"finishReason":"STOP","logprobsResult":{"chosenCandidates":[{"token":"b"}]}}]}`,
		}, `{"candidates":[{"content":{"parts":[{"text":"Ab"}]},"logprobsResult":{"chosenCandidates":[{"token":"A"},{"token":"b"}]},"finishReason":"STOP"}]}`},
		{"Converse, thoughts, text and a call", converseStream(), []string{
			`messageStart {"role":"assistant","p":"abcd"}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"T"}},"p":"a"}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"t"}}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"s"}}}`,
			`contentBlockStop {"contentBlockIndex":0}`,
			`contentBlockDelta {"contentBlockIndex":1,"delta":{"reasoningContent":{"redactedContent":"AA=="}}}`,
			`contentBlockDelta {"contentBlockIndex":2,"delta":{"text":"A"}}`,
			`contentBlockDelta {"contentBlockIndex":2,"delta":{"text":"b"}}`,
			`contentBlockStart {"contentBlockIndex":3,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`,
			`contentBlockDelta {"contentBlockIndex":3,"delta":{"toolUse":{"input":"{\"a\":"}}}`,
			`contentBlockDelta {"contentBlockIndex":3,"delta":{"toolUse":{"input":" 1}"}}}`,
			`contentBlockStart {"contentBlockIndex":4,"start":{"toolUse":{"toolUseId":"u","name":"g"}}}`,
			`contentBlockStop {"contentBlockIndex":4}`,
			ends[1], ends[2],
		}, converse(`{"reasoningContent":{"reasoningText":{"text":"Tt","signature":"s"}}},{"reasoningContent":{"redactedContent":"AA=="}},{"text":"Ab"},{"toolUse":{"toolUseId":"t","name":"f","input":{"a":1}}},{"toolUse":{"toolUseId":"u","name":"g","input":{}}}`)},
		{"Converse, a text with its sources", converseStream(), slices.Concat([]string{
			`messageStart {"role":"assistant"}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"A"}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"citation":{"title":"x"}}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"b"}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"citation":{"title":"y"}}}`,
		}, ends), converse(`{"citationsContent":{"content":[{"text":"Ab"}],"citations":[{"title":"x"},{"title":"y"}]}}`)},
		{"Converse, thoughts that the model keeps to itself", converseStream(), slices.Concat([]string{
			`messageStart {"role":"assistant"}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"reasoningContent":{"signature":"s"}}}`,
		}, ends), converse(`{"reasoningContent":{"reasoningText":{"text":"","signature":"s"}}}`)},
		{"Converse, a message with more than a role", converseStream(), slices.Concat([]string{
			`messageStart {"p":"abcd","role":"assistant","new":"x"}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"A"}}`,
		}, ends), `{"output":{"message":{"role":"assistant","new":"x","content":[{"text":"A"}]}},"stopReason":"end_turn","usage":{"inputTokens":1}}`},
		{"InvokeModel, a call and what the call cost", invokeStream(), slices.Concat(chunksOf(
			start, begin(`{"type":"tool_use","id":"t","name":"f","input":{}}`), delta(`{"type":"input_json_delta","partial_json":"{\"a\":1}"}`),
		), chunksOf(stop[0], stop[1], `{"type":"message_stop","amazon-bedrock-invocationMetrics":{"inputTokenCount":3}}`)), message(`{"type":"tool_use","id":"t","name":"f","input":{"a":1}}`)},
		{"InvokeModel, what the call cost by itself", invokeStream(), chunksOf(
			start, begin(`{"type":"text","text":"A"}`), stop[0], stop[1], stop[2], `{"amazon-bedrock-invocationMetrics":{"inputTokenCount":3}}`,
		), message(`{"type":"text","text":"A"}`)},
		{"InvokeModel, what it cost beside the reason", invokeStream(), chunksOf(
			start, begin(`{"type":"text","text":"A"}`), stop[0], strings.TrimSuffix(stop[1], "}")+`,"amazon-bedrock-invocationMetrics":{"inputTokenCount":3}}`, stop[2],
		), message(`{"type":"text","text":"A"}`)},
		{"InvokeModel, a chunk without a text", invokeStream(), slices.Concat(
			chunksOf(start), []string{`chunk {"p":"abc"}`, `chunk {"bytes":null}`}, chunksOf(begin(`{"type":"text","text":"A"}`), stop[0], stop[1], stop[2]),
		), message(`{"type":"text","text":"A"}`)},
		{"InvokeModel, the last action of a guardrail", invokeStream(), chunksOf(
			strings.TrimSuffix(start, "}")+`,"amazon-bedrock-guardrailAction":"NONE"}`, begin(`{"type":"text","text":"A"}`), stop[0],
			strings.TrimSuffix(stop[1], "}")+`,"amazon-bedrock-guardrailAction":"INTERVENED"}`, `{"type":"message_stop","amazon-bedrock-trace":{"guardrail":{"outputs":[{"g":{}}]}}}`,
		), `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"A"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":9},` +
			`"amazon-bedrock-guardrailAction":"INTERVENED","stop_sequence":null,"amazon-bedrock-trace":{"guardrail":{"outputs":[{"g":{}}]}}}`},
		{"Ollama", ollamaStream(), []string{
			`{"model":"m","message":{"role":"assistant","content":"","thinking":"T"},"done":false}`,
			`{"model":"m","message":{"role":"assistant","content":"A"},"done":false}`,
			`{"model":"m","message":{"role":"assistant","content":"b","tool_calls":[{"function":{"name":"f","arguments":{"a":1}}}]},"done":false}`,
			`{"model":"m","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"g"}}]},"done":false}`,
			`{"model":"m","message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","eval_count":4}`,
		}, `{"model":"m","message":{"role":"assistant","content":"Ab","thinking":"T","tool_calls":[{"function":{"name":"f","arguments":{"a":1}}},{"function":{"name":"g"}}]},"done":true,"done_reason":"stop","eval_count":4}`},
	} {
		framing := c.format.Framing("")
		doc, err := assembled(c.format, framing, streamed(t, framing, c.events...), 1<<20, bounds())
		if err != nil || string(doc) != c.want {
			t.Errorf("%s: %v\n got %s\nwant %s", c.name, err, doc, c.want)
		}
	}
	// A Gemini stream is a JSON array without alt=sse, and an event may lack its
	// end.
	f := geminiStream()
	f.Array = true
	doc, err := assembled(f, FramingArray, streamed(t, FramingArray, `{"candidates":[{"content":{"parts":[{"text":"],[{"}]}}]}`, `{"candidates":[{"finishReason":"STOP"}]}`), 1, bounds())
	if want := `{"candidates":[{"content":{"parts":[{"text":"],[{"}]},"finishReason":"STOP"}]}`; err != nil || string(doc) != want {
		t.Errorf("an array: %v\n got %s\nwant %s", err, doc, want)
	}
	doc, err = assembled(ollamaStream(), FramingLines, []byte(`{"message":{"content":"A"},"done":true}`), 1, bounds())
	if want := `{"message":{"content":"A"},"done":true}`; err != nil || string(doc) != want {
		t.Errorf("a last line without an end: %v\n got %s\nwant %s", err, doc, want)
	}
}

// TestAssemblyMakesNoDocument: of an answer that has failed or broken off, and of
// one with something in it whose place in the document nobody knows, there is
// none.
func TestAssemblyMakesNoDocument(t *testing.T) {
	const (
		started = `{"type":"message_start","message":{"type":"message","role":"assistant","content":[]}}`
		text    = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		tool    = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`
		stopped = `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`
		over    = `{"type":"message_stop"}`
	)
	for _, c := range []struct {
		name   string
		format Format
		events []string
	}{
		{"Chat, nothing", chatStream(), nil},
		{"Chat, no choice", chatStream(), []string{`{"choices":[]}`}},
		{"Chat, broken off", chatStream(), []string{`{"choices":[{"index":0,"delta":{"content":"A"}}]}`}},
		{"Chat, one of two choices broken off", chatStream(), []string{`{"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":"stop"},{"index":1,"delta":{"content":"A"}}]}`}},
		{"Chat, an error", chatStream(), []string{`{"choices":[{"index":0,"delta":{"content":"A"},"finish_reason":"stop"}]}`, `{"error":{"message":"m"}}`}},
		{"Chat, a number out of its range", chatStream(), []string{`{"choices":[{"index":-1,"delta":{"content":"A"},"finish_reason":"stop"}]}`}},
		{"Chat, no object", chatStream(), []string{`[1]`}},
		{"Chat, no JSON", chatStream(), []string{`{"choices":`}},
		{"Responses, broken off", responsesStream(), []string{`{"type":"response.created","response":{"id":"r","status":"in_progress","output":[]}}`}},
		{"Responses, failed", responsesStream(), []string{`{"type":"response.failed","response":{"id":"r","status":"failed","output":[]}}`}},
		{"Responses, an error", responsesStream(), []string{`{"type":"error","code":"c","message":"m"}`}},
		{"Responses, an end without the items that it had", responsesStream(), []string{`{"type":"response.output_item.done","output_index":0,"item":{}}`, `{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`}},
		{"Messages, broken off", messagesStream(), []string{started, text}},
		{"Messages, broken off after its last block", messagesStream(), []string{started, text, stopped}},
		{"Messages, an error", messagesStream(), []string{started, text, `{"type":"error","error":{"type":"overloaded_error"}}`}},
		{"Messages, a new event", messagesStream(), []string{started, text, `{"type":"message_addendum"}`, stopped, over}},
		{"Messages, a new delta", messagesStream(), []string{started, text, `{"type":"content_block_delta","index":0,"delta":{"type":"sound_delta"}}`, stopped, over}},
		{"Messages, content before its first block", messagesStream(), []string{`{"type":"message_start","message":{"type":"message","content":[{"type":"text","text":"A"}]}}`, stopped, over}},
		{"Messages, a delta without its text", messagesStream(), []string{started, tool, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta"}}`, stopped, over}},
		{"Messages, a signature that is not there", messagesStream(), []string{started, text, `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta"}}`, stopped, over}},
		{"Messages, a citation that is not there", messagesStream(), []string{started, text, `{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta"}}`, stopped, over}},
		{"Gemini, broken off", geminiStream(), []string{`{"candidates":[{"content":{"parts":[{"text":"A"}]}}]}`}},
		{"Gemini, a prompt that is blocked", geminiStream(), []string{`{"promptFeedback":{"blockReason":"SAFETY"}}`}},
		{"Gemini, an error", geminiStream(), []string{`{"error":{"code":500}}`}},
		{"Converse, a message without a role", converseStream(), []string{`messageStart {}`, `messageStop {"stopReason":"end_turn"}`}},
		{"Converse, a message that begins with content", converseStream(), []string{`messageStart {"role":"assistant","content":[{"text":"A"}]}`, `messageStop {"stopReason":"end_turn"}`}},
		{"Converse, broken off", converseStream(), []string{`messageStart {"role":"assistant"}`, `contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"A"}}`}},
		{"Converse, a new event", converseStream(), []string{`messageStart {"role":"assistant"}`, `messagePause {}`, `messageStop {"stopReason":"end_turn"}`}},
		{"Converse, a new block", converseStream(), []string{`messageStart {"role":"assistant"}`, `contentBlockStart {"contentBlockIndex":0,"start":{"image":{"format":"png"}}}`, `messageStop {"stopReason":"end_turn"}`}},
		{"Converse, a new delta", converseStream(), []string{`messageStart {"role":"assistant"}`, `contentBlockDelta {"contentBlockIndex":0,"delta":{"image":{}}}`, `messageStop {"stopReason":"end_turn"}`}},
		{"InvokeModel, broken off", invokeStream(), chunksOf(started, text)},
		{"InvokeModel, an error", invokeStream(), chunksOf(started, text, `{"type":"error","error":{"type":"overloaded_error"}}`)},
		{"InvokeModel, a new event of Messages", invokeStream(), chunksOf(started, text, `{"type":"message_addendum"}`, stopped, over)},
		{"InvokeModel, a new message", invokeStream(), slices.Concat(chunksOf(started, text), []string{`chunkSummary {"a":1}`}, chunksOf(stopped, over))},
		{"InvokeModel, a chunk with a text beside its own", invokeStream(), slices.Concat(chunksOf(started, text), []string{`chunk {"note":"two words"}`}, chunksOf(stopped, over))},
		{"Ollama, broken off", ollamaStream(), []string{`{"message":{"content":"A"},"done":false}`}},
		{"Ollama, an error", ollamaStream(), []string{`{"message":{"content":"A"},"done":false}`, `{"error":"m"}`}},
	} {
		framing := c.format.Framing("")
		body := streamed(t, framing, c.events...)
		if doc, err := assembled(c.format, framing, body, 1<<20, bounds()); !errors.Is(err, ErrMalformed) || doc != nil {
			t.Errorf("%s: %q, %v, want %v", c.name, doc, err, ErrMalformed)
		}
	}
	// A document that a Policy has replaced, or that never was an answer.
	for _, c := range []struct {
		name   string
		format Format
		body   string
	}{
		{"Chat, text", chatStream(), `Sorry.`},
		{"Chat, half of one", chatStream(), `{"choices":[{"index":0,"message":{"content":"A`},
		{"Chat, an error", chatStream(), `{"error":{"message":"m"}}`},
		{"Chat, a choice without an end", chatStream(), `{"choices":[{"index":0,"message":{"content":"A"},"finish_reason":null}]}`},
		{"Chat, a choice without a message", chatStream(), `{"choices":[{"index":0,"finish_reason":"stop"}]}`},
		{"Chat, a character that is none", chatStream(), `{"choices":[{"index":0,"message":{"content":"` + "\xff" + `"},"finish_reason":"stop"}]}`},
		{"Responses, in progress", responsesStream(), `{"status":"in_progress","output":[]}`},
		{"Responses, failed", responsesStream(), `{"status":"failed","output":[]}`},
		{"Messages, an error", messagesStream(), `{"type":"error","error":{}}`},
		{"Messages, no end", messagesStream(), `{"type":"message","content":[],"stop_reason":null}`},
		{"InvokeModel, an error", invokeStream(), `{"message":"m"}`},
		{"InvokeModel, no end", invokeStream(), `{"type":"message","content":[{"type":"text","text":"A"}],"amazon-bedrock-guardrailAction":"INTERVENED"}`},
		{"Gemini, no candidate", geminiStream(), `{"promptFeedback":{"blockReason":"SAFETY"}}`},
		{"Gemini, no end", geminiStream(), `{"candidates":[{"content":{}}]}`},
		{"Converse, no message", converseStream(), `{"stopReason":"end_turn"}`},
		{"Converse, a message without a role", converseStream(), `{"output":{"message":{"content":[]}},"stopReason":"end_turn"}`},
		{"Ollama, not done", ollamaStream(), `{"message":{},"done":false}`},
	} {
		if doc, err := assembled(c.format, FramingNone, []byte(c.body), 3, bounds()); !errors.Is(err, ErrMalformed) || doc != nil {
			t.Errorf("the document %s: %q, %v, want %v", c.name, doc, err, ErrMalformed)
		}
	}
	// An error is final, and so is a document.
	a := NewAssembly(chatStream(), FramingSSE, bounds())
	first := a.Write([]byte("data: {\n\n"), nil)
	if err := a.Write([]byte("data: {}\n\n"), nil); first == nil || !errors.Is(err, first) {
		t.Errorf("a stream goes on with %v after its error %v", err, first)
	}
	if _, err := a.Document(ai.Usage{}, UsageNone, nil); !errors.Is(err, first) {
		t.Errorf("its document ends with %v, want %v", err, first)
	}
}

// TestAssemblyOfOtherKinds: nobody knows what an event means that says something in a
// kind of value which the API does not have in that place, so there is no document. A
// value with nothing in it says nothing, whatever its kind.
func TestAssemblyOfOtherKinds(t *testing.T) {
	const (
		begin = `{"type":"message_start","message":{"type":"message","role":"assistant","content":[]}}`
		stop  = `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`
		over  = `{"type":"message_stop"}`
		role  = `messageStart {"role":"assistant"}`
		ended = `messageStop {"stopReason":"end_turn"}`
	)
	for _, c := range []struct {
		format Format
		// events have HERE where said is what the API has, and lost what it has not.
		events []string
		said   string
		lost   []string
	}{
		{chatStream(), []string{`{"choices":HERE}`, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`}, `[{"delta":{"content":"A"}}]`, []string{
			`"A"`, `{"delta":{"content":"A"}}`, `["A"]`, `[{"delta":"A"}]`, `[{"delta":["A"]}]`, `[{"delta":{"tool_calls":["A"]}}]`,
		}},
		{messagesStream(), []string{`{"type":"message_start","message":{"type":"message","role":"assistant","content":HERE}}`, stop, over}, `[]`, []string{`"A"`, `{"type":"text"}`, `[{"type":"text"}]`}},
		{messagesStream(), []string{begin, `{"type":"content_block_start","index":0,"content_block":HERE}`, stop, over}, `{"type":"text","text":"A"}`, []string{
			`"A"`, `["A"]`, `{"type":"text","text":["A"]}`, `{"type":"thinking","thinking":7}`,
		}},
		{messagesStream(), []string{begin, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":HERE}}`, stop, over}, `"A"`, []string{`["A"]`, `{"a":"A"}`, `7`}},
		{messagesStream(), []string{begin, `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":HERE}}`, stop, over}, `"A"`, []string{`["A"]`, `true`}},
		{messagesStream(), []string{begin, stop, `{"type":"message_delta","delta":HERE}`, over}, `{"stop_reason":"end_turn"}`, []string{`"A"`, `["A"]`}},
		{messagesStream(), []string{begin, stop, `{"type":"message_delta","usage":HERE}`, over}, `{"output_tokens":1}`, []string{`1`, `["A"]`}},
		{geminiStream(), []string{`{"candidates":HERE}`, `{"candidates":[{"finishReason":"STOP"}]}`}, `[{"content":{"parts":[{"text":"A"}]}}]`, []string{
			`"A"`, `{"content":{}}`, `["A"]`, `[{"content":"A"}]`, `[{"content":["A"]}]`, `[{"content":{"parts":"A"}}]`, `[{"content":{"parts":{"text":"A"}}}]`,
		}},
		{converseStream(), []string{role, `contentBlockStart {"contentBlockIndex":0,"start":HERE}`, ended}, `{"toolUse":{"toolUseId":"t","name":"f"}}`, []string{`"A"`, `["A"]`, `{"toolUse":"f"}`}},
		{converseStream(), []string{role, `contentBlockDelta {"contentBlockIndex":0,"delta":HERE}`, ended}, `{"text":"A"}`, []string{
			`"A"`, `["A"]`, `{"text":["A"]}`, `{"text":7}`, `{"reasoningContent":"A"}`, `{"reasoningContent":{"text":["A"]}}`, `{"toolUse":{"input":{"a":1}}}`,
		}},
		{ollamaStream(), []string{`{"message":HERE,"done":false}`, `{"message":{"content":""},"done":true}`}, `{"content":"A"}`, []string{`"A"`, `["A"]`, `{"content":["A"]}`, `{"thinking":7}`}},
	} {
		framing := c.format.Framing("")
		document := func(value string) error {
			events := strings.Split(strings.ReplaceAll(strings.Join(c.events, "\n"), "HERE", value), "\n")
			_, err := assembled(c.format, framing, streamed(t, framing, events...), 1<<20, bounds())
			return err
		}
		for _, value := range []string{c.said, `null`, `""`, `[]`, `{}`} {
			if err := document(value); err != nil {
				t.Errorf("%s, %s in %q: %v", c.format.API, value, c.events, err)
			}
		}
		for _, value := range c.lost {
			if err := document(value); !errors.Is(err, ErrMalformed) {
				t.Errorf("%s, %s in %q: %v, want %v", c.format.API, value, c.events, err, ErrMalformed)
			}
		}
	}
}

// toolInput returns the streams of Messages and of Converse in which a tool gets its
// input in pieces: what stands between the quotes of each.
func toolInput(tb testing.TB, pieces ...string) map[Format][]byte {
	tb.Helper()
	messages := []string{
		`{"type":"message_start","message":{"type":"message","role":"assistant","content":[]}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}`,
	}
	converse := []string{`messageStart {"role":"assistant"}`, `contentBlockStart {"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"t","name":"f"}}}`}
	for _, p := range pieces {
		messages = append(messages, `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"`+p+`"}}`)
		converse = append(converse, `contentBlockDelta {"contentBlockIndex":0,"delta":{"toolUse":{"input":"`+p+`"}}}`)
	}
	messages = append(messages, `{"type":"content_block_stop","index":0}`, `{"type":"message_delta","delta":{"stop_reason":"max_tokens"}}`, `{"type":"message_stop"}`)
	converse = append(converse, `contentBlockStop {"contentBlockIndex":0}`, `messageStop {"stopReason":"max_tokens"}`)
	return map[Format][]byte{
		messagesStream(): streamed(tb, FramingSSE, messages...),
		converseStream(): streamed(tb, FramingEvents, converse...),
	}
}

// TestAssemblyOfABrokenInput: a stream that its cap ends in the middle of a tool's
// input says nothing that a document could hold, wherever the input is cut: behind
// its first bracket, inside of a string or in the middle of a character. The
// Assembly takes all of the stream, which goes to the client as it is, and refuses
// to make a document of it.
func TestAssemblyOfABrokenInput(t *testing.T) {
	for name, pieces := range map[string][]string{
		"an open object":                   {`{`},
		"an open array":                    {`[`},
		"an open object and a space":       {`{ `},
		"an open object in two pieces":     {`{`, ` `},
		"a cut string":                     {`{\"city\":\"Por`},
		"a quote":                          {`\"`},
		"a name without a value":           {`{\"city\":`},
		"half a character":                 {`{\"city\":\"\ud83d`},
		"half a character and other words": {`{\"city\":\"\ud83d`, `Porto\"}`},
		"a cut escape of its own":          {`{\"city\":\"\\`},
		"half of a byte sequence":          {"{\\\"city\\\":\\\"\xc3"},
		"a value and something behind it":  {`{}}],\"model\":\"x\",\"a\":[{\"b\":{}`},
		"two values":                       {`{},{}`},
		"two values without a comma":       {`{}`, `{}`},
	} {
		for f, stream := range toolInput(t, pieces...) {
			a := NewAssembly(f, f.Framing(""), bounds())
			if err := a.Write(stream, nil); err != nil {
				t.Errorf("%s, %s: the stream itself ends with %v", f.API, name, err)
			}
			if doc, err := a.Document(ai.Usage{}, UsageNone, nil); !errors.Is(err, ErrMalformed) || doc != nil {
				t.Errorf("%s, %s: %q, %v, want %v", f.API, name, doc, err, ErrMalformed)
			}
		}
	}
	// A character whose halves are in two pieces is whole, and so is input that has
	// nothing but space.
	for name, c := range map[string]struct {
		pieces []string
		want   string
	}{
		"halves":         {[]string{`{\"a\":\"\ud83d`, `\ude80\"}`}, "{\"a\":\"\U0001f680\"}"},
		"halves escaped": {[]string{`{\"a\":\"\\ud83d`, `\\ude80\"}`}, `{"a":"\ud83d\ude80"}`},
		"space":          {[]string{` `, `\n`}, `{}`},
		"nothing":        {[]string{``}, `{}`},
	} {
		for f, stream := range toolInput(t, c.pieces...) {
			doc, err := assembled(f, f.Framing(""), stream, 1<<20, bounds())
			if err != nil || !strings.Contains(string(doc), `"input":`+c.want+`}`) {
				t.Errorf("%s, %s: %s, %v, want the input %s", f.API, name, doc, err, c.want)
			}
		}
	}
}

// TestBlank: only a value that ends is one without anything in it.
func TestBlank(t *testing.T) {
	for raw, want := range map[string]bool{
		"": true, `""`: true, "{}": true, "[]": true, "{ \n}": true, "[\t]": true,
		"{": false, "[": false, `"`: false, "{ ": false, "[ ": false, `" `: false, "{]": false, "[}": false, `"a`: false,
		"[1]": false, `{"a":1}`: false, `"a"`: false, "0": false, "null": false,
	} {
		if got := blank([]byte(raw)); got != want {
			t.Errorf("blank(%q) = %v, want %v", raw, got, want)
		}
	}
}

// answerWith returns an answer of an API with the text and next to nothing else, as a
// document and as a stream.
func answerWith(tb testing.TB, f Format, text string) (doc string, stream []byte) {
	tb.Helper()
	framing := f.Framing("")
	switch f.API {
	case APIMessages, APIInvoke:
		events := []string{
			`{"type":"message_start","message":{"type":"message","content":[]}}`, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"` + text + `"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`,
		}
		if f.API == APIInvoke {
			events = chunksOf(events...)
		}
		return `{"type":"message","content":[{"type":"text","text":"` + text + `"}],"stop_reason":"end_turn"}`, streamed(tb, framing, events...)
	case APIResponses:
		doc = `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"` + text + `"}]}]}`
		return doc, streamed(tb, framing, `{"type":"response.completed","response":`+doc+`}`)
	case APIGemini:
		return `{"candidates":[{"content":{"parts":[{"text":"` + text + `"}]},"finishReason":"STOP"}]}`, streamed(tb, framing, `{"candidates":[{"content":{"parts":[{"text":"`+text+`"}]},"finishReason":"STOP"}]}`)
	case APIConverse:
		return `{"output":{"message":{"role":"a","content":[{"text":"` + text + `"}]}},"stopReason":"end_turn"}`, streamed(tb, framing,
			`messageStart {"role":"a"}`, `contentBlockDelta {"contentBlockIndex":0,"delta":{"text":"`+text+`"}}`, `messageStop {"stopReason":"end_turn"}`)
	case APIOllama:
		return `{"message":{"content":"` + text + `"},"done":true}`, streamed(tb, framing, `{"message":{"content":"`+text+`"},"done":true}`)
	default:
		return `{"choices":[{"message":{"content":"` + text + `"},"finish_reason":"stop"}],"usage":{}}`, streamed(tb, framing, `{"choices":[{"delta":{"content":"`+text+`"},"finish_reason":"stop"}],"usage":{}}`)
	}
}

// apis are the streams of every API.
func apis() []Format {
	return []Format{chatStream(), responsesStream(), messagesStream(), geminiStream(), converseStream(), ollamaStream(), invokeStream()}
}

// TestAssemblyMaxDocument: an answer of just the size that the caller allows makes
// a document, however it came, and one of a byte more is too large.
func TestAssemblyMaxDocument(t *testing.T) {
	const most = 1000
	for _, f := range apis() {
		empty, _ := answerWith(t, f, "")
		for n, fits := range map[int]bool{most: true, most + 1: false} {
			doc, stream := answerWith(t, f, strings.Repeat("a", n-len(empty)))
			for framing, body := range map[Framing][]byte{f.Framing(""): stream, FramingNone: []byte("\n " + doc + strings.Repeat(" ", most))} {
				got, err := assembled(f, framing, body, 1<<20, AssemblyOptions{MaxDocument: most, MaxFrame: 1 << 20})
				if fits && (err != nil || string(got) != doc) {
					t.Errorf("%s, %s: a document of %d bytes: %v\n got %s\nwant %s", f.API, framing, n, err, got, doc)
				}
				if !fits && !errors.Is(err, jsonval.ErrTooLarge) {
					t.Errorf("%s, %s: a document of %d bytes: %v, want %v", f.API, framing, n, err, jsonval.ErrTooLarge)
				}
			}
		}
	}
}

// crowd is a stream that is nothing but what an Assembly takes most memory for.
type crowd struct {
	format Format
	events []string
}

// crowds returns a stream with n of each of the things that an answer may have many of.
func crowds(n int) map[string]crowd {
	of := func(event func(i string) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = event(strconv.Itoa(i))
		}
		return out
	}
	each := func(event func(i string) string) crowd {
		return crowd{chatStream(), append(of(event), `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{}}`)}
	}
	// One call of Gemini, whose arguments come in pieces.
	call := func(piece func(i string) string, last ...string) crowd {
		parts := slices.Concat([]string{named}, of(piece), last, []string{called})
		for i, p := range parts {
			parts[i] = geminiChunk(p, "")
		}
		return crowd{geminiStream(), append(parts, geminiChunk("", "STOP"))}
	}
	return map[string]crowd{
		"short texts": each(func(string) string { return `{"choices":[{"index":0,"delta":{"content":"ab"}}]}` }),
		"calls": each(func(i string) string {
			return `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":` + i + `,"id":"c"}]}}]}`
		}),
		"choices":      each(func(i string) string { return `{"choices":[{"index":` + i + `,"delta":{},"finish_reason":"stop"}]}` }),
		"other fields": each(func(i string) string { return `{"f` + i + `":1}` }),
		"annotations":  each(func(string) string { return `{"choices":[{"index":0,"delta":{"annotations":[{},{}]}}]}` }),
		"parts": each(func(string) string {
			return `{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"a"},{"type":"p"}]}}]}`
		}),
		"calls in pieces": call(func(string) string { return called + "," + named }),
		"arguments":       call(func(i string) string { return calling(entry("$.a"+i, "x", false)) }),
		"elements":        call(func(i string) string { return calling(`{"jsonPath":"$.a[` + i + `]","numberValue":1}`) }),
		"long paths":      call(func(i string) string { return calling(entry("$"+strings.Repeat(" ", 2000)+".a"+i, "x", false)) }),
		"short pieces":    call(func(string) string { return calling(entry("$.a", "ab", true)) }, calling(entry("$.a", "", false))),
	}
}

// TestAssemblyHoldsWhatItReserves: an Assembly has a Memory reserve what it holds
// before it takes that, whatever the answer is made of, and holds no more than
// AssemblyOptions.MaxCost. An answer that needs more is too large.
func TestAssemblyHoldsWhatItReserves(t *testing.T) {
	const most = 256 << 10
	for name, c := range crowds(100) {
		body := streamed(t, FramingSSE, c.events...)
		o := bounds()
		o.MaxCost = most
		l := ledger{most: 1 << 40}
		var a *Assembly
		write := func(m Memory) (err error) {
			for p := range slices.Chunk(body, 100) {
				if err = a.Write(p, m); err != nil {
					break
				}
			}
			return err
		}
		held := allocs.Held(func() any {
			a = NewAssembly(c.format, FramingSSE, o)
			if err := write(l.reserve); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return a
		})
		if held > l.reserved+fewKiB || l.reserved > most {
			t.Errorf("%s: holds %d bytes, has reserved %d and may take %d", name, held, l.reserved, most)
		}
		if _, err := a.Document(ai.Usage{}, UsageNone, l.reserve); err != nil || l.reserved > most {
			t.Errorf("%s: the document has %d bytes reserved, %v", name, l.reserved, err)
		}
		// A Memory that has less ends the answer with its own error, and what the
		// Assembly held goes with it.
		some := ledger{most: l.reserved - 1}
		a = NewAssembly(c.format, FramingSSE, o)
		err := write(some.reserve)
		if err == nil {
			_, err = a.Document(ai.Usage{}, UsageNone, some.reserve)
		}
		if !errors.Is(err, errNone) || errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("%s: with %d of %d bytes: %v, want %v", name, some.most, l.reserved, err, errNone)
		}
		if a.buf != nil || a.doc != nil || a.x.Kept() != 0 {
			t.Errorf("%s: an Assembly that has failed holds on to the answer", name)
		}
	}
	// More parts than any answer has, within a document of the size that is
	// allowed.
	for name, c := range crowds(maxEntries) {
		o := bounds()
		o.MaxDocument, o.MaxCost = 1<<20, 0
		_, err := assembled(c.format, FramingSSE, streamed(t, FramingSSE, c.events...), 1<<20, o)
		few := slices.Contains([]string{"short texts", "annotations", "short pieces"}, name)
		if few != (err == nil) || !few && !errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("%d %s: %v", maxEntries, name, err)
		}
	}
	// A frame over its limit, and one whose index takes more than there is.
	long := streamed(t, FramingSSE, `{"a":[`+strings.Repeat("1,", 40<<10)+`1]}`)
	for name, o := range map[string]AssemblyOptions{"frame": {MaxDocument: 1 << 20, MaxFrame: 1000}, "index": {MaxDocument: 1 << 20, MaxFrame: 1 << 20, MaxCost: 100 << 10}} {
		if _, err := assembled(chatStream(), FramingSSE, long, 100, o); !errors.Is(err, jsonval.ErrTooLarge) {
			t.Errorf("a long %s: %v, want %v", name, err, jsonval.ErrTooLarge)
		}
	}
}

// checkAssembled makes a document of an answer, whatever is in that. No answer makes
// an Assembly panic or hold more than it reserves, it makes no difference where the
// answer is cut in two, and a document is one that the API may give.
func checkAssembled(t *testing.T, f Format, framing Framing, body []byte, cut int) {
	t.Helper()
	o := bounds()
	o.MaxFrame = 16 << 10
	want, failed := assembled(f, framing, body, max(len(body), 1), o)
	if failed != nil && !errors.Is(failed, ErrMalformed) && !errors.Is(failed, jsonval.ErrTooLarge) {
		t.Fatalf("%q: %v", body, failed)
	}
	l := ledger{most: o.MaxCost}
	a := NewAssembly(f, framing, o)
	cut = min(cut, len(body))
	err := a.Write(body[:cut], l.reserve)
	if err == nil {
		err = a.Write(body[cut:], l.reserve)
	}
	var doc []byte
	if err == nil {
		doc, err = a.Document(ai.Usage{Input: 7, CacheRead: 5, Output: 3, Reasoning: 2}, UsageFinal, l.reserve)
	}
	if (err == nil) != (failed == nil) || !bytes.Equal(doc, want) {
		t.Fatalf("%q in two pieces, %d bytes first: %q, %v, want %q, %v", body, cut, doc, err, want, failed)
	}
	if err != nil {
		return
	}
	if len(doc) > o.MaxDocument || !f.whole(index(t, doc)) {
		t.Fatalf("%q makes the document %q", body, doc)
	}
	checkReplayed(t, f, doc)
}

// checkReplayed replays the document of an answer, whatever is in that. The stream has
// no event over its limit, takes no more than it reserves, and says what the document
// does, down to another document that is as good.
func checkReplayed(t *testing.T, f Format, doc []byte) {
	t.Helper()
	f.Stream = true
	framing, o := f.Framing(""), replays()
	l := ledger{most: o.MaxCost}
	stream, err := f.Replay(doc, o, l.reserve)
	if err != nil {
		if !errors.Is(err, ErrMalformed) && !errors.Is(err, jsonval.ErrTooLarge) {
			t.Fatalf("the stream of %q: %v", doc, err)
		}
		return
	}
	if _, err = split(t, answerFixture{file: extension(framing)}, o.MaxEvent, stream); err != nil {
		t.Fatalf("the stream of %q is %q: %v", doc, stream, err)
	}
	again := AssemblyOptions{MaxDocument: 2*len(doc) + 1000, MaxFrame: o.MaxEvent, MaxCost: 4 << 20}
	if _, err = assembled(f, framing, stream, len(stream), again); err != nil && !inPieces(index(t, doc)) {
		t.Fatalf("the stream of %q is %q, which makes no document: %v", doc, stream, err)
	}
	if a, b := said(t, f, FramingNone, doc), said(t, f, framing, stream); a != b {
		t.Fatalf("the document %q says\n%s\nand its stream %q\n%s", doc, a, stream, b)
	}
}

// inPieces reports whether the document in x has a call of Gemini in pieces. No provider
// writes one, for a document has the arguments whole, and the pieces may be such that
// nobody can put them together.
func inPieces(x *jsonval.Index) bool {
	for _, c := range x.Elements(x.Get(0, "candidates")) {
		for _, p := range x.Elements(x.Get(c, "content", "parts")) {
			if call := x.Get(p, "functionCall"); x.Get(call, "partialArgs") != jsonval.NoPos || x.Get(call, "willContinue") != jsonval.NoPos {
				return true
			}
		}
	}
	return false
}

// extension returns the one of the fixtures that have the framing.
func extension(f Framing) string {
	switch f {
	case FramingSSE:
		return ".sse"
	case FramingLines:
		return ".ndjson"
	case FramingArray:
		return ".array"
	case FramingEvents:
		return ".events"
	default:
		return ".json"
	}
}

// index returns the Index of a document.
func index(t *testing.T, doc []byte) *jsonval.Index {
	t.Helper()
	x, err := jsonval.NewIndex(doc, jsonval.IndexOptions{MaxDepth: jsonval.MaxDepthLimit, AllowDuplicateNames: true})
	if err != nil {
		t.Fatalf("the document %q: %v", doc, err)
	}
	return x
}
