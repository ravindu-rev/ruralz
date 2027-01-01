// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// claims is an object with a member for every name under which some API
// returns an ID of stored state, as a client, a model, a tool or an MCP server
// can write one. The ID canary is somebody else's.
const claims = `{"id":"canary","item_id":"canary","container_id":"canary","container":"canary",` +
	`"previous_response_id":"canary","comparison_response_id":"canary","approval_request_id":"canary",` +
	`"response_id":"canary","file_id":"canary","environment":{"type":"container_reference","container_id":"canary"},` +
	`"audio":{"id":"canary"},"prompt_cache_options":{"comparison_response_id":"canary"},` +
	`"message":{"id":"canary","container":{"id":"canary"}},"response":{"id":"canary","output":[{"id":"canary"}]},` +
	`"input_transformations":[{"id":"canary"}],"output":[{"type":"code_interpreter_call","id":"canary","container_id":"canary"}],` +
	`"tools":[{"container":"canary","environment":{"container_id":"canary"}}],"list":[{"container":{"id":"canary"}}]}`

// withClaims puts claims in place of every CLAIMS of an answer, and the string
// that holds it in place of every QUOTED.
func withClaims(tb testing.TB, answer string) string {
	tb.Helper()
	return strings.NewReplacer("CLAIMS", claims, "QUOTED", quoteJSON(tb, claims), "\n", "", "\t", "").Replace(answer)
}

// responsesItems are output items of a Response, one for each type that has an
// ID beside its own or holds what somebody else has written.
func responsesItems() []string {
	return []string{
		`{"type":"message","id":"minted_msg","role":"assistant","content":[
			{"type":"output_text","text":QUOTED,"logprobs":[{"token":"canary","extra":CLAIMS}],"extra":CLAIMS,"annotations":[
				{"type":"container_file_citation","container_id":"canary","file_id":"canary"},
				{"type":"file_citation","file_id":"canary"},CLAIMS]}],"extra":CLAIMS}`,
		`{"type":"reasoning","id":"minted_rs","summary":[{"type":"summary_text","text":QUOTED}],"content":[CLAIMS]}`,
		`{"type":"function_call","id":"minted_fc","call_id":"canary","name":"f","arguments":QUOTED,
			"container_id":"canary","environment":{"container_id":"canary"},"approval_request_id":"canary"}`,
		`{"type":"custom_tool_call","id":"minted_ctc","call_id":"canary","name":"c","input":QUOTED}`,
		`{"type":"code_interpreter_call","id":"minted_ci","container_id":"minted_cntr","code":QUOTED,"outputs":[CLAIMS],
			"environment":{"container_id":"canary"}}`,
		`{"type":"shell_call","id":"minted_sh","action":CLAIMS,"container_id":"canary",
			"environment":{"type":"container_reference","container_id":"minted_shell"}}`,
		`{"type":"shell_call_output","id":"minted_sho","call_id":"canary","output":[CLAIMS]}`,
		`{"type":"web_search_call","id":"minted_ws","action":CLAIMS,"results":[CLAIMS]}`,
		`{"type":"file_search_call","id":"minted_fs","queries":["canary"],"results":[CLAIMS]}`,
		`{"type":"computer_call","id":"minted_cu","action":CLAIMS,"actions":[CLAIMS],"pending_safety_checks":[CLAIMS]}`,
		`{"type":"mcp_list_tools","id":"minted_mcpl","server_label":"s","tools":[{"name":"t","input_schema":CLAIMS,"annotations":CLAIMS}]}`,
		`{"type":"mcp_approval_request","id":"minted_mcpr","server_label":"s","name":"t","arguments":QUOTED}`,
		`{"type":"mcp_call","id":"minted_mcp","approval_request_id":"repeat_mcpr","server_label":"s","name":"t","arguments":QUOTED,"output":QUOTED,"error":CLAIMS}`,
		`{"type":"mcp_approval_response","id":"minted_mcpa","approval_request_id":"repeat_mcpr2","approve":true}`,
		`{"type":"tool_search_output","id":"minted_tso","tools":[{"type":"code_interpreter","container":"canary"},CLAIMS]}`,
		`{"type":"program_output","id":"minted_prg","result":CLAIMS}`,
		`{"type":"image_generation_call","id":"minted_ig","result":"AAAA","extra":CLAIMS}`,
		`{"type":"new_item","id":"minted_new","container_id":"canary","environment":{"container_id":"canary"},"payload":CLAIMS}`,
	}
}

// responseWith is a Response that repeats its request, with the output items
// given.
func responseWith(status, output string) string {
	return `{"id":"minted_resp","object":"response","status":"` + status + `","previous_response_id":"repeat_prev",
		"prompt_cache_options":{"mode":"explicit","comparison_response_id":"repeat_cmp","extra":CLAIMS},
		"input_transformations":[{"id":"repeat_item","type":"reasoning","action":"removed","extra":CLAIMS}],
		"instructions":[{"type":"message","id":"canary","role":"developer","content":[{"type":"input_text","text":QUOTED,"extra":CLAIMS}]},
			{"type":"code_interpreter_call","id":"canary","container_id":"canary"},{"type":"item_reference","id":"canary"}],
		"metadata":{"id":"canary","container_id":"canary","previous_response_id":"canary"},
		"prompt":{"id":"canary","variables":CLAIMS},"conversation":{"id":"canary"},"reasoning":CLAIMS,
		"text":{"format":{"type":"json_schema","name":"n","schema":CLAIMS}},"tool_choice":{"type":"function","name":"canary","extra":CLAIMS},
		"tools":[{"type":"code_interpreter","container":"repeat_cntr"},
			{"type":"code_interpreter","container":{"type":"auto","file_ids":["canary"],"id":"canary"}},
			{"type":"shell","environment":{"type":"container_reference","container_id":"repeat_shell"}},
			{"type":"function","name":"f","parameters":CLAIMS},{"type":"custom","name":"c","format":CLAIMS},
			{"type":"mcp","server_label":"s","server_url":"https://example.com","headers":CLAIMS,"allowed_tools":CLAIMS},
			{"type":"namespace","name":"n","tools":[{"type":"code_interpreter","container":"canary"}]}],
		"output":[` + output + `],"usage":{"input_tokens":1,"output_tokens":1},"extra":CLAIMS}`
}

// TestTags: a tag goes behind the IDs that the provider itself has given to
// what it keeps, called minted here, and behind those that the answer repeats
// from its request, called repeat, where the request had them with a tag of its
// own. It never goes behind an ID anywhere else, whatever its name: the tag of
// this caller would open what belongs to another one
// (docs/architecture/06-ai-llm-gateway.md "Shared provider accounts").
func TestTags(t *testing.T) {
	const (
		openai    = v1alpha1.AIDialectOpenAI
		anthropic = v1alpha1.AIDialectAnthropic
		gemini    = v1alpha1.AIDialectGemini
		bedrock   = v1alpha1.AIDialectBedrock
		mistral   = v1alpha1.AIDialectMistral
		ollama    = v1alpha1.AIDialectOllama
	)
	whole := func(d v1alpha1.AIDialect, a API) Format { return Format{Dialect: d, API: a, Operation: OpGenerate} }

	message := `{"role":"assistant","content":[{"type":"text","text":QUOTED},{"type":"new","payload":CLAIMS}],
		"audio":{"id":"minted_audio","data":"AAAA","expires_at":1,"transcript":QUOTED,"extra":CLAIMS},
		"tool_calls":[{"id":"canary","index":0,"type":"function","function":{"name":"f","arguments":QUOTED}},
			{"id":"canary","index":1,"type":"custom","custom":{"name":"c","input":QUOTED}}],
		"function_call":{"name":"f","arguments":QUOTED},"annotations":[{"type":"url_citation","url_citation":CLAIMS}],"extra":CLAIMS}`
	chat := func(field string) string {
		return `{"id":"canary","choices":[{"index":0,"` + field + `":` + message + `,"logprobs":{"content":[{"token":"canary","extra":CLAIMS}]},"extra":CLAIMS}],
			"metadata":CLAIMS,"moderation":CLAIMS,"extra":CLAIMS}`
	}

	responses := []string{`{"type":"response.created","response":` + responseWith("in_progress", "") + `}`}
	for i, item := range responsesItems() {
		for _, event := range []string{"added", "done"} {
			responses = append(responses, fmt.Sprintf(`{"type":"response.output_item.%s","output_index":%d,"item":%s,"extra":CLAIMS}`, event, i, item))
		}
	}
	responses = append(
		responses,
		`{"type":"response.function_call_arguments.delta","item_id":"minted_fc","output_index":30,"delta":QUOTED,"extra":CLAIMS}`,
		`{"type":"response.function_call_arguments.done","item_id":"minted_fc","output_index":30,"name":"f","arguments":QUOTED}`,
		`{"type":"response.mcp_call_arguments.done","item_id":"minted_mcp","output_index":31,"arguments":QUOTED}`,
		`{"type":"response.content_part.added","item_id":"minted_msg","output_index":32,"part":{"type":"output_text","text":QUOTED,"annotations":[CLAIMS],"extra":CLAIMS}}`,
		`{"type":"response.output_text.annotation.added","item_id":"minted_msg","output_index":32,
			"annotation":{"type":"container_file_citation","container_id":"canary","file_id":"canary","extra":CLAIMS}}`,
		`{"type":"response.shell_call_output_content.delta","item_id":"minted_sh","output_index":33,"delta":{"stdout":QUOTED,"extra":CLAIMS}}`,
		`{"type":"response.mcp_list_tools.completed","item_id":"minted_mcpl","output_index":34}`,
		`{"type":"response.new.delta","item_id":"minted_new","output_index":35,"delta":CLAIMS,"container_id":"canary","extra":CLAIMS}`,
		`{"type":"response.completed","response":`+responseWith("completed", strings.Join(responsesItems(), ","))+`}`,
		`{"type":"error","code":"canary","message":QUOTED,"param":null,"extra":CLAIMS}`,
	)

	blocks := []string{
		`{"type":"text","text":QUOTED,"citations":[{"type":"char_location","cited_text":"canary","file_id":"canary","extra":CLAIMS}]}`,
		`{"type":"thinking","thinking":QUOTED,"signature":"AAAA"}`,
		`{"type":"tool_use","id":"canary","name":"f","input":CLAIMS}`,
		`{"type":"server_tool_use","id":"canary","name":"code_execution","input":CLAIMS,"caller":{"type":"direct","tool_id":"canary"}}`,
		`{"type":"code_execution_tool_result","tool_use_id":"canary","content":{"type":"code_execution_result","stdout":QUOTED,
			"content":[{"type":"code_execution_output","file_id":"canary"}],"container":{"id":"canary"},"extra":CLAIMS}}`,
		`{"type":"mcp_tool_result","tool_use_id":"canary","content":[CLAIMS]}`,
		`{"type":"container_upload","file_id":"canary"}`,
		`{"type":"new_block","id":"canary","container":{"id":"canary"},"payload":CLAIMS}`,
	}
	answer := func(content string) string {
		return `{"id":"minted_msg","type":"message","role":"assistant","model":"m","content":[` + content + `],
			"container":{"id":"minted_cntr","expires_at":"2026-01-01T00:00:00Z","skills":[{"type":"custom","skill_id":"canary","version":"1"}],"extra":CLAIMS},
			"diagnostics":CLAIMS,"usage":{"input_tokens":1,"output_tokens":1},"extra":CLAIMS}`
	}
	messages := []string{`{"type":"message_start","message":` + answer("") + `}`}
	for i, block := range blocks {
		messages = append(messages, fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s,"extra":CLAIMS}`, i, block))
	}
	messages = append(
		messages,
		`{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":CLAIMS}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":QUOTED}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":QUOTED,"container":{"id":"canary"}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","container":{"id":"minted_cntr"},"extra":CLAIMS},"usage":{"output_tokens":1}}`,
		`{"type":"new_event","id":"canary","message":{"id":"canary"},"payload":CLAIMS}`,
		`{"type":"error","error":{"type":"api_error","message":QUOTED,"extra":CLAIMS},"request_id":"canary"}`,
	)

	generated := `{"responseId":"canary","candidates":[{"content":{"role":"model","parts":[{"text":QUOTED},
		{"functionCall":{"id":"canary","name":"f","args":CLAIMS}},{"functionResponse":{"id":"canary","name":"f","response":CLAIMS}},
		{"executableCode":{"id":"canary","code":QUOTED}},{"codeExecutionResult":{"id":"canary","output":QUOTED}},
		{"toolCall":{"id":"canary","args":CLAIMS}},{"toolResponse":{"id":"canary","response":CLAIMS}},{"new":CLAIMS}]},
		"groundingMetadata":CLAIMS,"continuationToken":"canary"}],"extra":CLAIMS}`

	for _, c := range []struct {
		name     string
		format   Format
		payloads []string
	}{
		{"Chat", whole(openai, APIChat), []string{chat("message")}},
		{"Chat, a stream", streamOf(openai, APIChat), []string{chat("delta")}},
		{"Chat of mistral", whole(mistral, APIChat), []string{chat("message")}},
		{"Chat of ollama, a stream", streamOf(ollama, APIChat), []string{chat("delta")}},
		{"Responses", whole(openai, APIResponses), []string{responseWith("completed", strings.Join(responsesItems(), ","))}},
		{"Responses, a stream", streamOf(openai, APIResponses), responses},
		{"Messages", whole(anthropic, APIMessages), []string{answer(strings.Join(blocks, ","))}},
		{"Messages, a stream", streamOf(anthropic, APIMessages), messages},
		{"Gemini", whole(gemini, APIGemini), []string{generated}},
		{"Gemini, a stream", streamOf(gemini, APIGemini), []string{generated}},
		{"Converse", whole(bedrock, APIConverse), []string{
			`{"output":{"message":{"role":"assistant","content":[{"text":QUOTED},{"toolUse":{"toolUseId":"canary","name":"f","input":CLAIMS}},
				{"toolResult":{"toolUseId":"canary","content":[{"json":CLAIMS}]}},{"new":CLAIMS}]}},
				"stopReason":"end_turn","additionalModelResponseFields":CLAIMS,"trace":CLAIMS,"extra":CLAIMS}`,
		}},
		{"Converse, a stream", streamOf(bedrock, APIConverse), []string{
			`contentBlockStart {"contentBlockIndex":0,"start":{"toolUse":{"toolUseId":"canary","name":"f"}}}`,
			`contentBlockDelta {"contentBlockIndex":0,"delta":{"toolUse":{"input":QUOTED}}}`,
			`contentBlockDelta {"contentBlockIndex":1,"delta":{"toolResult":[{"json":CLAIMS}]}}`,
			`messageStop {"stopReason":"end_turn","additionalModelResponseFields":CLAIMS}`,
			`metadata {"usage":{"inputTokens":1},"trace":CLAIMS,"extra":CLAIMS}`,
		}},
		{"InvokeModel", whole(bedrock, APIInvoke), []string{strings.TrimSuffix(answer(strings.Join(blocks, ",")), "}") + `,"amazon-bedrock-trace":CLAIMS}`}},
		{"InvokeModel, a stream", streamOf(bedrock, APIInvoke), append(slices.Clip(messages), `{"type":"message_stop","amazon-bedrock-trace":CLAIMS,"extra":CLAIMS}`)},
		{"Ollama", whole(ollama, APIOllama), []string{
			`{"message":{"role":"assistant","content":QUOTED,"tool_calls":[{"id":"canary","function":{"name":"f","arguments":CLAIMS}}],"extra":CLAIMS},"done":true,"extra":CLAIMS}`,
		}},
		{"Ollama, a stream", streamOf(ollama, APIOllama), []string{
			`{"message":{"role":"assistant","content":QUOTED,"tool_calls":[{"id":"canary","function":{"name":"f","arguments":CLAIMS}}],"extra":CLAIMS},"done":false,"extra":CLAIMS}`,
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			framing := c.format.Framing("")
			minted := regexp.MustCompile(`"(minted_[a-z]+)"`)
			repeated := regexp.MustCompile(`"(repeat_[a-z0-9]+)"`)
			ids := []string{"canary"}
			for _, m := range repeated.FindAllStringSubmatch(strings.Join(c.payloads, ""), -1) {
				if !slices.Contains(ids, m[1]) {
					ids = append(ids, m[1])
				}
			}
			tag := func(string) string { return "~TAG" }
			frame := func(payload string) []byte {
				if c.format.API == APIInvoke && framing == FramingEvents {
					payload = chunkOf(payload)
				}
				return frameOf(t, framing, payload)
			}
			// The request had none of the IDs, all of them with their tags, and
			// all but one.
			for _, checked := range [][]string{nil, ids, ids[:len(ids)-1]} {
				r := NewReader(c.format, framing, AnswerOptions{Tag: tag, StoredIDs: checked})
				for _, payload := range c.payloads {
					payload = withClaims(t, payload)
					want := repeated.ReplaceAllStringFunc(minted.ReplaceAllString(payload, `"$1~TAG"`), func(id string) string {
						if id = strings.Trim(id, `"`); slices.Contains(checked, id) {
							id += "~TAG"
						}
						return `"` + id + `"`
					})
					e, err := r.Read(frame(payload))
					if err != nil {
						t.Fatalf("%s: %v", payload, err)
					}
					got, err := e.Bytes()
					if err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(got, frame(want)) {
						t.Errorf("with the tags of %v:\ngot  %s\nwant %s", checked, got, want)
					}
					if framing != FramingNone {
						continue
					}
					s := NewScanner(c.format, AnswerOptions{Tag: tag, StoredIDs: checked})
					if got := s.Feed([]byte(payload)); string(got) != want || s.Close() != nil {
						t.Errorf("a Scanner with the tags of %v:\ngot  %s\nwant %s", checked, got, want)
					}
				}
			}
		})
	}
}

// TestTagsOfOddIDs: an ID that is empty, is no string or is longer than any
// that a provider has given gets no tag, and one with escape sequences is
// tagged as what it reads as.
func TestTagsOfOddIDs(t *testing.T) {
	format := Format{Dialect: v1alpha1.AIDialectOpenAI, API: APIResponses, Operation: OpGenerate}
	for _, c := range []struct{ id, want string }{
		{`""`, `""`},
		{`null`, `null`},
		{`7`, `7`},
		{`["resp_1"]`, `["resp_1"]`},
		{`{"id":"resp_1"}`, `{"id":"resp_1"}`},
		{`"resp\u005f1"`, `"resp\u005f1~<resp_1>"`},
		{`"` + strings.Repeat("a", MaxIDBytes) + `"`, `"` + strings.Repeat("a", MaxIDBytes) + `~<` + strings.Repeat("a", MaxIDBytes) + `>"`},
		{`"` + strings.Repeat("a", MaxIDBytes+1) + `"`, `"` + strings.Repeat("a", MaxIDBytes+1) + `"`},
	} {
		r := NewReader(format, FramingNone, AnswerOptions{Tag: func(id string) string { return "~<" + id + ">" }})
		e, err := r.Read([]byte(`{"id":` + c.id + `}`))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := e.Bytes(); err != nil || string(got) != `{"id":`+c.want+`}` {
			t.Errorf("the ID %.40s becomes %.60s, %v, want %.60s", c.id, got, err, c.want)
		}
		s := NewScanner(format, AnswerOptions{Tag: func(id string) string { return "~<" + id + ">" }})
		if got := s.Feed([]byte(`{"id":` + c.id + `}`)); string(got) != `{"id":`+c.want+`}` {
			t.Errorf("a Scanner makes %.60s of the ID %.40s, want %.60s", got, c.id, c.want)
		}
	}
}
