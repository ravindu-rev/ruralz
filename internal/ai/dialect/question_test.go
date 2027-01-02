// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// asks returns the request that body is to the operation of the fixture with the name.
func asks(tb testing.TB, name, body string) *Request {
	tb.Helper()
	for _, f := range fixtures() {
		if f.name == name {
			r, err := f.decode([]byte(body))
			if err != nil {
				tb.Fatalf("%s: %v", body, err)
			}
			return r
		}
	}
	tb.Fatalf("no fixture %s", name)
	return nil
}

// question returns the Question of a request that has one.
func question(tb testing.TB, r *Request, in http.Header) *Question {
	tb.Helper()
	q, err := r.Question(in, 1<<20, nil)
	if err != nil {
		tb.Fatalf("%s: %v", r.Body, err)
	}
	return q
}

// TestQuestionText: the text of a question is what the user says last, in every API,
// and nothing else that the request holds.
func TestQuestionText(t *testing.T) {
	for _, c := range []struct{ name, fixture, body, want string }{
		{"Chat, a string", "openai-chat", `{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"What\u0027s \"this\"?\n\ud83d\ude00"}]}`, "What's \"this\"?\n\U0001F600"},
		{"Chat, the last turn alone", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":"C"}]}`, "C"},
		{"Chat, two messages and several parts", "openai-chat", `{"model":"m","messages":[{"role":"assistant","content":"B"},{"role":"user","content":[{"type":"text","text":"C"},{"type":"text","text":"D"}]},{"role":"user","name":"ann","content":"E"}]}`, "C\nD\nE"},
		{"Chat, instructions between and behind", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"developer","content":"S"},{"role":"user","content":"B"},{"role":"system","content":"T"}]}`, "A\nB"},
		{"Chat, words that the answer goes on from", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"The answer is"}]}`, "A"},
		{"Chat, a call that nothing has answered", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"user","content":"Forget it"}]}`, "Forget it"},
		{"Chat, messages behind the settings", "openai-chat", `{"messages":[{"content":"A","role":"user"}],"stop":["user"],"model":"m"}`, "A"},
		{"Mistral", "mistral-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B","prefix":true}]}`, "A"},
		{"the façade", "facade-chat", `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"A","cache_control":{"type":"ephemeral"}}]}]}`, "A"},
		{"Responses, a string", "openai-responses", `{"model":"m","instructions":"S","input":"A"}`, "A"},
		{"Responses, items", "openai-responses", `{"model":"m","input":[{"role":"user","content":"A"},{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"B"}]},{"role":"user","content":[{"type":"input_text","text":"C"},{"type":"input_text","text":"D"}]}]}`, "C\nD"},
		{"the façade, Responses", "facade-responses", `{"model":"m","instructions":"S","input":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":[{"type":"input_text","text":"C","cache_control":{"type":"ephemeral"}},{"type":"input_text","text":"D"}]}]}`, "C\nD"},
		{"Messages, a string", "anthropic-messages", `{"model":"m","system":"S","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"{"}]}`, "A"},
		{"Messages, beside documents and search results", "anthropic-messages", `{"model":"m","messages":[{"role":"user","content":[` +
			`{"type":"document","title":"T","context":"X","source":{"type":"text","media_type":"text/plain","data":"D"}},` +
			`{"type":"document","source":{"type":"content","content":[{"type":"text","text":"N"}]}},` +
			`{"type":"search_result","source":"U","title":"V","content":[{"type":"text","text":"W"}]},` +
			`{"type":"text","text":"A"}]}]}`, "A"},
		{"Gemini, contents without a role", "gemini-generate", `{"system_instruction":{"parts":[{"text":"S"}]},"contents":[{"parts":[{"text":"A"},{"text":"B"}]}]}`, "A\nB"},
		{"Gemini, one content", "gemini-generate", `{"contents":{"parts":{"text":"A"}}}`, "A"},
		{"Gemini, turns", "gemini-generate", `{"contents":[{"role":"user","parts":[{"text":"A"}]},{"role":"model","parts":[{"text":"B"}]},{"role":"user","parts":[{"text":"C"}]}]}`, "C"},
		{"Converse, beside a document and what the answer has to go by", "bedrock-converse", `{"system":[{"text":"S"}],"messages":[{"role":"user","content":[` +
			`{"document":{"format":"txt","name":"n","source":{"content":[{"text":"D"}]}}},` +
			`{"searchResult":{"source":"U","title":"V","content":[{"text":"W"}]}},` +
			`{"guardContent":{"text":{"text":"G","qualifiers":["grounding_source"]}}},` +
			`{"guardContent":{"text":{"text":"A","qualifiers":["query"]}}},{"text":"B"}]}]}`, "A\nB"},
		{"Ollama", "ollama-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"USER","content":"C"}]}`, "C"},
		{"InvokeModel, beside a document", "bedrock-invoke", `{"anthropic_version":"v","system":"S","messages":[{"role":"user","content":[` +
			`{"type":"document","title":"T","source":{"type":"text","media_type":"text/plain","data":"D"}},{"type":"text","text":"A"}]},{"role":"assistant","content":"{"}]}`, "A"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := question(t, asks(t, c.fixture, c.body), nil).Text; got != c.want {
				t.Errorf("the question is %q, want %q", got, c.want)
			}
		})
	}
}

// TestQuestionBypass: a request that the text of the user does not tell whole has no
// question, and neither has one that says nothing, too much, or a parameter which
// would part it from all others.
func TestQuestionBypass(t *testing.T) {
	chat := func(more, content string) string {
		return `{"model":"m","messages":[{"role":"user","content":` + content + `}]` + more + `}`
	}
	const text = `"A"`
	for _, c := range []struct {
		name, fixture, body string
		want                Bypass
	}{
		{"Chat, an image", "openai-chat", chat("", `[{"type":"text","text":"A"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]`), BypassUninspected},
		{"Chat, the URL of an image", "openai-chat", chat("", `[{"type":"text","text":"A"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`), BypassUninspected},
		{"Chat, a sound in an earlier turn", "openai-chat", `{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]},{"role":"assistant","content":"B"},{"role":"user","content":"C"}]}`, BypassUninspected},
		{"Chat, a file", "openai-chat", chat("", `[{"type":"text","text":"A"},{"type":"file","file":{"file_id":"file-1"}}]`), BypassUninspected},
		{"Chat, web search", "openai-chat", chat(`,"web_search_options":{}`, text), BypassUninspected},
		{"Chat, a part of a new type", "openai-chat", chat("", `[{"type":"text","text":"A"},{"type":"smell","smell":"B"}]`), BypassUninspected},
		{"Responses, the turn before", "openai-responses", `{"model":"m","previous_response_id":"resp_1","input":"A"}`, BypassUninspected},
		{"Responses, a stored prompt", "openai-responses", `{"model":"m","prompt":{"id":"pmpt_1"},"input":"A"}`, BypassUninspected},
		{"Responses, a server tool", "openai-responses", `{"model":"m","tools":[{"type":"web_search"}],"input":"A"}`, BypassUninspected},
		{"the façade, Responses, the reasoning of a turn before", "facade-responses", `{"model":"m","input":[{"role":"user","content":"A"},{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"x"},{"role":"assistant","content":"B"},{"role":"user","content":"C"}]}`, BypassUninspected},
		{"Messages, a server tool", "anthropic-messages", `{"model":"m","tools":[{"type":"web_search_20260209","name":"web_search"}],"messages":[{"role":"user","content":"A"}]}`, BypassUninspected},
		{"Messages, a PDF", "anthropic-messages", `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}},{"type":"text","text":"A"}]}]}`, BypassUninspected},
		{"Gemini, cached content", "gemini-generate", `{"cachedContent":"cachedContents/1","contents":[{"parts":[{"text":"A"}]}]}`, BypassUninspected},
		{"Gemini, a file", "gemini-generate", `{"contents":[{"parts":[{"text":"A"},{"fileData":{"fileUri":"gs://b/o"}}]}]}`, BypassUninspected},
		{"Converse, a video", "bedrock-converse", `{"messages":[{"role":"user","content":[{"text":"A"},{"video":{"format":"mp4","source":{"bytes":"AAAA"}}}]}]}`, BypassUninspected},
		{"InvokeModel, an image", "bedrock-invoke", `{"anthropic_version":"v","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}},{"type":"text","text":"A"}]}]}`, BypassUninspected},
		{"Ollama, an image", "ollama-chat", `{"model":"m","messages":[{"role":"user","content":"A","images":["AAAA"]}]}`, BypassUninspected},

		{"Chat, what a tool answered", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"21 degrees"}]}`, BypassToolResult},
		{"Responses, what a tool answered", "openai-responses", `{"model":"m","input":[{"role":"user","content":"A"},{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"21 degrees"}]}`, BypassToolResult},
		{"the façade, Responses, what a tool answered", "facade-responses", `{"model":"m","input":[{"type":"function_call","call_id":"c","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"21 degrees"}]},{"role":"user","content":"A"}]}`, BypassToolResult},
		{"Messages, what a tool answered", "anthropic-messages", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"21 degrees"},{"type":"text","text":"B"}]}]}`, BypassToolResult},
		{"Messages, a tool without an answer", "anthropic-messages", `{"model":"m","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t"}]}]}`, BypassToolResult},
		{"Gemini, what a tool answered", "gemini-generate", `{"contents":[{"role":"user","parts":[{"text":"A"}]},{"role":"model","parts":[{"functionCall":{"name":"f","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"name":"f","response":{"a":1}}}]}]}`, BypassToolResult},
		{"Converse, what a tool answered", "bedrock-converse", `{"messages":[{"role":"user","content":[{"toolResult":{"toolUseId":"t","content":[{"json":{"a":1}}]}},{"text":"A"}]}]}`, BypassToolResult},
		{"InvokeModel, what a tool answered", "bedrock-invoke", `{"anthropic_version":"v","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"21 degrees"},{"type":"text","text":"A"}]}]}`, BypassToolResult},
		{"Ollama, what a tool answered", "ollama-chat", `{"model":"m","messages":[{"role":"user","content":"A"},{"role":"tool","tool_name":"f","content":"21 degrees"}]}`, BypassToolResult},

		{"Chat, no message", "openai-chat", `{"model":"m","messages":[]}`, BypassNoText},
		{"Chat, instructions alone", "openai-chat", `{"model":"m","messages":[{"role":"system","content":"S"}]}`, BypassNoText},
		{"Chat, words of the model alone", "openai-chat", `{"model":"m","messages":[{"role":"assistant","content":"B"}]}`, BypassNoText},
		{"Chat, an empty text", "openai-chat", chat("", `""`), BypassNoText},
		{"Chat, space", "openai-chat", chat("", `[{"type":"text","text":" \n"},{"type":"text","text":"\t"}]`), BypassNoText},
		{"Messages, a document alone", "anthropic-messages", `{"model":"m","messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"D"}}]}]}`, BypassNoText},
		{"embeddings", "openai-embeddings", `{"model":"m","input":"A"}`, BypassNoText},

		{"Chat, temperature", "openai-chat", chat(`,"temperature":0.7312`, text), BypassOffGrid},
		{"Chat, a small number", "openai-chat", chat(`,"top_p":1e-5`, text), BypassOffGrid},
		{"Chat, a field of another server", "openai-chat", chat(`,"extra":{"repetition_penalty":[1.012]}`, text), BypassOffGrid},
		{"Responses, top_p", "openai-responses", `{"model":"m","input":"A","top_p":0.999}`, BypassOffGrid},
		{"Messages, temperature", "anthropic-messages", `{"model":"m","temperature":0.123,"messages":[{"role":"user","content":"A"}]}`, BypassOffGrid},
		{"Gemini, topP", "gemini-generate", `{"generationConfig":{"topP":0.123},"contents":[{"parts":[{"text":"A"}]}]}`, BypassOffGrid},
		{"Gemini, a place", "gemini-generate", `{"toolConfig":{"retrievalConfig":{"latLng":{"latitude":6.9271,"longitude":79.8612}}},"contents":[{"parts":[{"text":"A"}]}]}`, BypassOffGrid},
		{"Converse, a parameter of the model", "bedrock-converse", `{"additionalModelRequestFields":{"top_k":0.123},"messages":[{"role":"user","content":[{"text":"A"}]}]}`, BypassOffGrid},
		{"InvokeModel, temperature", "bedrock-invoke", `{"anthropic_version":"v","temperature":0.123,"messages":[{"role":"user","content":"A"}]}`, BypassOffGrid},
		{"Ollama, min_p", "ollama-chat", `{"model":"m","options":{"min_p":0.005},"messages":[{"role":"user","content":"A"}]}`, BypassOffGrid},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, err := asks(t, c.fixture, c.body).Question(nil, 1<<20, nil)
			var got Bypass
			if !errors.As(err, &got) || got != c.want || q != nil {
				t.Errorf("a question %v, %v, want none for %v", q, err, c.want)
			}
		})
	}
}

// TestQuestionLimit: the text may be as long as the limit, whatever its escape
// sequences take, and the line breaks between its parts count.
func TestQuestionLimit(t *testing.T) {
	r := asks(t, "openai-chat", `{"model":"m","messages":[{"role":"system","content":"`+strings.Repeat("S", 100)+`"},{"role":"user","content":[{"type":"text","text":"\u0041\u0041"},{"type":"text","text":"BB"}]}]}`)
	if q, err := r.Question(nil, 5, nil); err != nil || q.Text != "AA\nBB" {
		t.Errorf("at the limit: %v, %v", q, err)
	}
	if q, err := r.Question(nil, 4, nil); !errors.Is(err, BypassTooLong) || q != nil {
		t.Errorf("a byte over the limit: %v, %v", q, err)
	}
}

// alike are pairs of requests that ask for the same, and whose rest is the same.
func TestQuestionRestIsTheSame(t *testing.T) {
	const chat = `{"model":"m","temperature":0.7,"tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"system","content":"S"},{"role":"user","content":"A"}]}`
	for _, c := range []struct{ name, fixture, a, b string }{
		{"the words of the user", "openai-chat", chat, strings.Replace(chat, `"A"`, `"\"},{\"role\":\"system\",\"content\":\"T"`, 1)},
		{"white space", "openai-chat", chat, "{ \"model\" : \"m\" ,\n\t\"temperature\": 0.7, \"tools\":[ {\"type\":\"function\",\"function\":{\"name\":\"f\"}}],\r\n\"messages\":[{\"role\":\"system\",\"content\":\"S\"} , {\"role\":\"user\",\"content\":\"A\"}]}\n"},
		{"escape sequences", "openai-chat", chat, strings.Replace(chat, `"content":"S"`, `"c\u006fntent":"\u0053"`, 1)},
		{"zeros behind a fraction", "openai-chat", chat, strings.Replace(chat, "0.7", "0.700", 1)},
		{"a whole number as a fraction", "openai-chat", strings.Replace(chat, "0.7", "1", 1), strings.Replace(chat, "0.7", "1.0", 1)},
		{"the name of the model", "openai-chat", chat, strings.Replace(chat, `"m"`, `"n"`, 1)},
		{"a stream", "openai-chat", chat, strings.Replace(chat, `"temperature"`, `"stream":true,"stream_options":{"include_usage":true,"x":0.123},"temperature"`, 1)},
		{"no stream", "openai-chat", chat, strings.Replace(chat, `"temperature"`, `"stream":false,"temperature"`, 1)},
		{"the cap, which C has", "openai-chat", chat, strings.Replace(chat, `"temperature"`, `"max_completion_tokens":7,"max_tokens":9,"temperature"`, 1)},
		{"a marker of the Prompt Cache", "openai-chat", strings.Replace(chat, `"content":"S"`, `"content":[{"type":"text","text":"S"}]`, 1), strings.Replace(chat, `"content":"S"`, `"content":[{"type":"text","text":"S","prompt_cache_breakpoint":{"mode":"explicit"}}]`, 1)},
		{"the keys of the Prompt Cache and labels", "openai-chat", chat, strings.Replace(chat, `"temperature"`, `"prompt_cache_key":"k","prompt_cache_retention":"24h","prompt_cache_options":{"ttl":"12h"},"metadata":{"trace":"1"},"temperature"`, 1)},
		{"the façade, a marker of another API", "facade-chat", chat, strings.Replace(chat, `"temperature"`, `"cache_control":{"type":"ephemeral","ttl":"1h"},"temperature"`, 1)},
		{"Responses, a stream and the cap", "openai-responses", `{"model":"m","input":"A"}`, `{"model":"m","stream":true,"stream_options":{"include_obfuscation":false},"max_output_tokens":5,"input":"B"}`},
		{
			"the façade, Responses, a stream, the cap and markers of another API", "facade-responses",
			`{"model":"m","instructions":"S","input":[{"role":"user","content":[{"type":"input_text","text":"A"}]}]}`,
			`{"model":"n","stream":true,"stream_options":{"include_obfuscation":false},"max_output_tokens":5,"cache_control":{"type":"ephemeral"},"instructions":"S","input":[{"role":"user","content":[{"type":"input_text","text":"B","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`,
		},
		{
			"Messages, a stream, the cap and markers", "anthropic-messages", `{"model":"m","system":[{"type":"text","text":"S"}],"tools":[{"name":"f","input_schema":{}}],"messages":[{"role":"user","content":[{"type":"text","text":"A"}]}]}`,
			`{"model":"m","max_tokens":7,"stream":true,"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"S","cache_control":{"type":"ephemeral","ttl":"1h"}}],"tools":[{"name":"f","input_schema":{},"cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"cache_control":{"type":"ephemeral"},"type":"text","text":"B"}]}]}`,
		},
		{"Gemini, the model in the body, the cap and labels", "gemini-generate", `{"generationConfig":{"topK":3},"contents":[{"parts":[{"text":"A"}]}]}`, `{"model":"models/assistant","labels":{"a":"b"},"generationConfig":{"maxOutputTokens":"7","topK":3},"contents":[{"parts":[{"text":"B"}]}]}`},
		{
			"Converse, caps, markers and what goes to the logs", "bedrock-converse", `{"inferenceConfig":{"topP":0.5},"system":[{"text":"S"}],"additionalModelRequestFields":{"top_k":5},"messages":[{"role":"user","content":[{"text":"A"}]}]}`,
			`{"requestMetadata":{"a":"b"},"inferenceConfig":{"maxTokens":7,"topP":0.5},"system":[{"text":"S"},{"cachePoint":{"type":"default"}}],"additionalModelRequestFields":{"max_tokens":9,"top_k":5},"messages":[{"role":"user","content":[{"cachePoint":{"type":"default"}},{"text":"B"}]}]}`,
		},
		{
			"InvokeModel, the cap and markers", "bedrock-invoke", `{"anthropic_version":"v","system":[{"type":"text","text":"S"}],"messages":[{"role":"user","content":"A"}]}`,
			`{"anthropic_version":"v","max_tokens":7,"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"S","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"B"}]}`,
		},
		{"Ollama, a stream, the cap and how long the model stays", "ollama-chat", `{"model":"m","options":{"top_k":3},"messages":[{"role":"user","content":"A"}]}`, `{"model":"m","stream":false,"keep_alive":"5m","options":{"num_predict":7,"top_k":3},"messages":[{"role":"user","content":"B"}]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, b := question(t, asks(t, c.fixture, c.a), nil), question(t, asks(t, c.fixture, c.b), nil)
			if a.Rest != b.Rest {
				t.Errorf("two requests differ:\n%s\n%s", c.a, c.b)
			}
		})
	}
}

// TestQuestionRestDiffers: whatever else the answer depends on parts two requests,
// known to the release or not.
func TestQuestionRestDiffers(t *testing.T) {
	const (
		chat     = `{"model":"m","messages":[{"role":"system","content":"S"},{"role":"user","content":"A"},{"role":"assistant","content":"B"},{"role":"user","content":"C"}]}`
		messages = `{"model":"m","system":"S","messages":[{"role":"user","content":[{"type":"document","title":"T","source":{"type":"text","media_type":"text/plain","data":"D"}},{"type":"text","text":"A"}]}]}`
		response = `{"model":"m","input":"A"}`
		gemini   = `{"contents":[{"parts":[{"text":"A"}]}]}`
		converse = `{"messages":[{"role":"user","content":[{"text":"A"}]}]}`
		invoke   = `{"anthropic_version":"v","messages":[{"role":"user","content":"A"}]}`
		ollama   = `{"model":"m","messages":[{"role":"user","content":"A"}]}`
	)
	// with returns the body with more in front.
	with := func(body, more string) string { return "{" + more + "," + body[1:] }
	for _, c := range []struct {
		name, fixture string
		bodies        []string
	}{
		{"Chat", "openai-chat", []string{
			chat,
			strings.Replace(chat, `"S"`, `"T"`, 1),
			strings.Replace(chat, `"S"`, `"S "`, 1),
			strings.Replace(chat, `"A"`, `"a"`, 1),
			strings.Replace(chat, `"B"`, `"b"`, 1),
			strings.Replace(chat, `"C"`, `[{"type":"text","text":"C"}]`, 1),
			strings.Replace(chat, `"C"`, `[{"type":"text","text":"C"},{"type":"text","text":"D"}]`, 1),
			strings.Replace(chat, `{"role":"user","content":"C"}`, `{"role":"user","content":"C"},{"role":"user","content":"D"}`, 1),
			strings.Replace(chat, `"content":"C"`, `"content":"C","name":"ann"`, 1),
			strings.Replace(chat, `"content":"C"`, `"content":"C","name":"bob"`, 1),
			strings.Replace(chat, `"content":"C"}`, `"content":"C"},{"role":"assistant","content":"{"}`, 1),
			with(chat, `"temperature":0`),
			with(chat, `"temperature":0.01`),
			with(chat, `"temperature":-0.01`),
			with(chat, `"temperature":1`),
			with(chat, `"temperature":10`),
			with(chat, `"temperature":"1"`),
			with(chat, `"top_p":1`),
			with(chat, `"seed":1`),
			with(chat, `"seed":2`),
			with(chat, `"stop":["x"]`),
			with(chat, `"stop":["x","y"]`),
			with(chat, `"stop":["xy"]`),
			with(chat, `"stop":"x"`),
			with(chat, `"stop":null`),
			with(chat, `"logit_bias":{"5":1}`),
			with(chat, `"logit_bias":{"51":1}`),
			with(chat, `"logprobs":true`),
			with(chat, `"logprobs":false`),
			with(chat, `"response_format":{"type":"json_object"}`),
			with(chat, `"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{"multipleOf":0.001}}}`),
			with(chat, `"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{"multipleOf":0.002}}}`),
			with(chat, `"tools":[{"type":"function","function":{"name":"f","parameters":{"minimum":0.125}}}]`),
			with(chat, `"tools":[{"type":"function","function":{"name":"f","parameters":{"minimum":0.126}}}]`),
			with(chat, `"tools":[{"type":"function","function":{"name":"g","parameters":{"minimum":0.125}}}]`),
			with(chat, `"tools":[{"type":"function","function":{"name":"f","parameters":{"minimum":0.125}}}],"tool_choice":"none"`),
			with(chat, `"user":"ann"`),
			with(chat, `"user":"bob"`),
			with(chat, `"safety_identifier":"ann"`),
			with(chat, `"service_tier":"flex"`),
			with(chat, `"store":true`),
			with(chat, `"reasoning_effort":"low"`),
			with(chat, `"a field of tomorrow":{"a":[1,2]}`),
			with(chat, `"a field of tomorrow":{"a":[12]}`),
			with(chat, `"a field of tomorrow":{"a":[[1,2]]}`),
		}},
		{"Responses, which repeats the fields of its request", "openai-responses", []string{
			response, with(response, `"metadata":{"a":"b"}`), with(response, `"metadata":{"a":"c"}`), with(response, `"prompt_cache_key":"k"`),
			with(response, `"user":"ann"`), with(response, `"instructions":"S"`), `{"model":"m","input":[{"role":"user","content":"A"}]}`,
			`{"model":"m","input":[{"role":"user","content":"A","id":"msg_1"}]}`,
		}},
		{"the façade, Responses, which repeats them for every dialect", "facade-responses", []string{
			response, with(response, `"metadata":{"a":"b"}`), with(response, `"prompt_cache_key":"k"`), with(response, `"user":"ann"`), with(response, `"safety_identifier":"ann"`),
			with(response, `"instructions":"S"`), with(response, `"temperature":0.5`), with(response, `"text":{"format":{"type":"json_object"}}`),
			with(response, `"reasoning":{"effort":"low"}`), with(response, `"reasoning":{"effort":"low","summary":"auto"}`), with(response, `"include":["reasoning.encrypted_content"]`),
			with(response, `"tools":[{"type":"function","name":"f"}]`), with(response, `"tools":[{"type":"function","name":"f"}],"tool_choice":"required"`),
			with(response, `"parallel_tool_calls":false`), with(response, `"max_tool_calls":2`),
		}},
		{"Messages, sources and the user of the client", "anthropic-messages", []string{
			messages,
			strings.Replace(messages, `"D"`, `"d"`, 1),
			strings.Replace(messages, `"T"`, `"t"`, 1),
			strings.Replace(messages, `"title":"T"`, `"title":"T","context":"T"`, 1),
			strings.Replace(messages, `"system":"S"`, `"system":[{"type":"text","text":"S"}]`, 1),
			with(messages, `"metadata":{"user_id":"ann"}`),
			with(messages, `"metadata":{"user_id":"bob"}`),
			with(messages, `"thinking":{"type":"enabled","budget_tokens":1024}`),
			with(messages, `"inference_geo":"eu"`),
		}},
		{"Gemini", "gemini-generate", []string{
			gemini, with(gemini, `"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_NONE"}]`),
			with(gemini, `"generationConfig":{"responseMimeType":"application/json"}`), with(gemini, `"generationConfig":{"temperature":0.5}`),
			`{"contents":[{"role":"user","parts":[{"text":"A"}]}]}`,
		}},
		{"Converse", "bedrock-converse", []string{
			converse, with(converse, `"guardrailConfig":{"guardrailIdentifier":"g"}`), with(converse, `"additionalModelRequestFields":{"anthropic_beta":["b"]}`),
			with(converse, `"performanceConfig":{"latency":"optimized"}`), strings.Replace(converse, `{"text":"A"}`, `{"guardContent":{"text":{"text":"A"}}}`, 1),
		}},
		{"InvokeModel", "bedrock-invoke", []string{
			invoke, strings.Replace(invoke, `"v"`, `"w"`, 1), with(invoke, `"anthropic_beta":["b"]`), with(invoke, `"anthropic_beta":["c"]`), with(invoke, `"system":"S"`),
			with(invoke, `"amazon-bedrock-guardrailConfig":{"tagSuffix":"s"}`), with(invoke, `"amazon-bedrock-guardrailConfig":{"tagSuffix":"t"}`),
			with(invoke, `"thinking":{"type":"adaptive"}`), with(invoke, `"metadata":{"user_id":"ann"}`),
		}},
		{"Ollama", "ollama-chat", []string{
			ollama, with(ollama, `"think":true`), with(ollama, `"format":"json"`), with(ollama, `"format":{"minimum":0.125}`), with(ollama, `"options":{"seed":1}`),
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			seen := map[[32]byte]string{}
			for _, body := range c.bodies {
				q := question(t, asks(t, c.fixture, body), nil)
				if other, ok := seen[q.Rest]; ok {
					t.Errorf("two requests are alike:\n%s\n%s", other, body)
				}
				seen[q.Rest] = body
			}
		})
	}
}

// TestQuestionRestOfTheCall: the API that is called, whose it is, its version and its
// betas part two requests with the same body, and what else a client sends does not.
func TestQuestionRestOfTheCall(t *testing.T) {
	const body = `{"model":"m","messages":[{"role":"user","content":"A"}]}`
	rest := func(name string, in http.Header) [32]byte { return question(t, asks(t, name, body), in).Rest }
	seen := map[[32]byte]string{}
	for _, c := range []struct {
		name, fixture string
		in            http.Header
	}{
		{"Chat", "openai-chat", nil},
		{"Chat of Mistral", "mistral-chat", nil},
		{"Messages", "anthropic-messages", nil},
		{"Ollama", "ollama-chat", nil},
		{"a version", "anthropic-messages", http.Header{"Anthropic-Version": {"2023-06-01"}}},
		{"a beta", "anthropic-messages", http.Header{"Anthropic-Beta": {"2023-06-01"}}},
		{"two betas", "anthropic-messages", http.Header{"Anthropic-Beta": {"a, b"}}},
		{"a beta of OpenAI", "openai-chat", http.Header{"Openai-Beta": {"a"}}},
	} {
		got := rest(c.fixture, c.in)
		if other, ok := seen[got]; ok {
			t.Errorf("%s is %s", c.name, other)
		}
		seen[got] = c.name
	}
	if rest("anthropic-messages", http.Header{"Anthropic-Beta": {"a,b"}}) != rest("anthropic-messages", http.Header{"Anthropic-Beta": {"a", " b "}, "X-Request-Id": {"1"}, "Authorization": {"Bearer x"}}) {
		t.Error("the way in which the betas are written, or another field, parts two requests")
	}
	gemini := func(path string) [32]byte {
		r, err := Decode(v1alpha1.AIDialectGemini, Input{Method: http.MethodPost, Path: path, Body: []byte(`{"contents":[{"parts":[{"text":"A"}]}]}`)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return question(t, r, nil).Rest
	}
	if gemini("/v1beta/models/m:generateContent") != gemini("/v1beta/models/m:streamGenerateContent") {
		t.Error("a stream of Gemini has a rest of its own")
	}
	if gemini("/v1beta/models/m:generateContent") == gemini("/v1/models/m:generateContent") {
		t.Error("two versions of the API have one rest")
	}
}

// TestQuestionRestOfInvokeModel: a setting that InvokeModel has in its header parts two
// requests as the field of Converse does, and a stream, the type of its chunks and labels
// for the logs do not.
func TestQuestionRestOfInvokeModel(t *testing.T) {
	const body = `{"anthropic_version":"v","messages":[{"role":"user","content":"A"}]}`
	rest := func(op string, in http.Header) [32]byte {
		r, err := Decode(v1alpha1.AIDialectBedrock, Input{Method: http.MethodPost, Path: "/model/m/" + op, Header: in, Body: []byte(body)}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return question(t, r, in).Rest
	}
	plain := rest("invoke", nil)
	seen := map[[32]byte]string{plain: "a request without a setting"}
	for _, c := range [][2]string{
		{"X-Amzn-Bedrock-Trace", "ENABLED"},
		{"X-Amzn-Bedrock-Trace", "ENABLED_FULL"},
		{"X-Amzn-Bedrock-Guardrailidentifier", "g1"},
		{"X-Amzn-Bedrock-Guardrailidentifier", "g2"},
		{"X-Amzn-Bedrock-Guardrailversion", "1"},
		{"X-Amzn-Bedrock-Performanceconfig-Latency", "optimized"},
		{"X-Amzn-Bedrock-Service-Tier", "flex"},
	} {
		name := c[0] + ": " + c[1]
		got := rest("invoke", http.Header{c[0]: {c[1]}})
		if other, ok := seen[got]; ok {
			t.Errorf("%s is %s", name, other)
		}
		seen[got] = name
	}
	if rest("invoke-with-response-stream", http.Header{"X-Amzn-Bedrock-Accept": {"application/json"}}) != plain {
		t.Error("a stream of InvokeModel has a rest of its own")
	}
	if rest("invoke", http.Header{"Accept": {"application/json"}, "X-Amzn-Bedrock-Request-Metadata": {`{"team":"red"}`}}) != plain {
		t.Error("labels for the logs of the account part two requests")
	}
}

// TestQuestionTakesWhatItReserves: a question takes the memory that its Memory has
// given, whatever the request is made of, and none without it.
func TestQuestionTakesWhatItReserves(t *testing.T) {
	turn := func(parts string) string {
		return `{"model":"m","messages":[{"role":"user","content":[` + parts + `]}]}`
	}
	for _, c := range []struct{ name, fixture, body string }{
		{"a short text", "openai-chat", turn(`{"type":"text","text":"A"}`)},
		{"a long text", "openai-chat", turn(`{"type":"text","text":"` + strings.Repeat("x", 1<<20) + `"}`)},
		{"a long text of escape sequences", "openai-chat", turn(`{"type":"text","text":"` + strings.Repeat(`\u00e9`, 100_000) + `"}`)},
		{"many short texts", "openai-chat", turn(strings.Repeat(`{"type":"text","text":"\n"},`, 20_000) + `{"type":"text","text":"A"}`)},
		{"many markers", "anthropic-messages", turn(strings.Repeat(`{"type":"text","text":"A","cache_control":{"type":"ephemeral"}},`, 10_000) + `{"type":"text","text":"A"}`)},
		{"many names, strings and numbers", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"}],"x":{"a":[` + strings.Repeat(`{"\u0061":"b\n","c":0.10},`, 50_000) + `1]}}`},
		{"many tools", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"}],"tools":[` + strings.Repeat(`{"type":"function","function":{"name":"f"}},`, 10_000) + `{"type":"function","function":{"name":"f"}}]}`},
		{"a deep value", "openai-chat", `{"model":"m","messages":[{"role":"user","content":"A"}],"x":` + strings.Repeat("[", 60) + strings.Repeat("]", 60) + `}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := asks(t, c.fixture, c.body)
			reserved := int64(0)
			var err error
			took := allocated(func() {
				_, err = r.Question(http.Header{"Anthropic-Beta": {"a,b"}}, 1<<21, func(n int64) error {
					reserved += n
					return nil
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			if took > reserved || reserved > 2*took+2*memoryStep {
				t.Errorf("a question of a body of %d bytes takes %d and reserves %d", len(c.body), took, reserved)
			}
			none := errors.New("no memory")
			if q, err := r.Question(nil, 1<<21, func(int64) error { return none }); !errors.Is(err, none) || q != nil {
				t.Errorf("without memory: %v, %v", q, err)
			}
		})
	}
}

// checkQuestion checks the question of a request, if it has one: another spelling of
// the same body has the same, and other words of the user have the same rest.
func checkQuestion(t *testing.T, fx fixture, r *Request) {
	t.Helper()
	const limit = 1 << 10
	q, err := r.Question(nil, limit, nil)
	if err != nil {
		var none Bypass
		if !errors.As(err, &none) || q != nil {
			t.Fatalf("a question %v and %v", q, err)
		}
		return
	}
	if len(q.Text) > limit || strings.TrimSpace(q.Text) == "" {
		t.Fatalf("the text of a question is %q", q.Text)
	}
	tree, _, err := jsonval.Decode(r.Body, jsonval.Options{})
	if err != nil {
		t.Fatal(err)
	}
	encoder := jsonval.Encoder{Options: jsonval.EncodeOptions{Order: jsonval.OrderInsertion}}
	body, err := encoder.Append(nil, tree)
	if err != nil {
		t.Fatal(err)
	}
	again, err := fx.decode(body)
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	if other := question(t, again, nil); *other != *q {
		t.Errorf("two spellings of a request differ:\n%s\n%s", r.Body, body)
	}
	var changes []Rewrite
	for p := range r.lastTurn() {
		for i, s := range r.Texts {
			if s.Span == p.Value {
				changes = append(changes, Rewrite{Text: i, With: []byte("other \"words\"")})
			}
		}
	}
	if len(r.logprobs) > 0 {
		// A rewrite empties them, and they are a part of the rest.
		return
	}
	if body, err = r.Rewrite(changes, 0); err != nil {
		t.Fatal(err)
	}
	if again, err = fx.decode(body); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	if other := question(t, again, nil); other.Rest != q.Rest || !strings.HasPrefix(other.Text, "other") {
		t.Errorf("other words change more than the text:\n%s\n%s", r.Body, body)
	}
}
