// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// wish is one feature of the Responses API as a client asks the façade for it: members
// of the body, or input items, or both.
type wish struct{ name, fields, input string }

// Parts of the wishes.
const (
	userHi   = `{"role":"user","content":"Hi"}`
	function = `{"type":"function","name":"f","description":"Does it","parameters":{"type":"object","properties":{"a":{"type":"string"}}},"strict":false}`
	twoTools = `"tools":[` + function + `,{"type":"function","name":"g","parameters":null,"strict":null}]`
	itemCall = `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"f","arguments":"{\"a\":\"b\"}","status":"completed"}`
	itemDone = `{"type":"function_call_output","call_id":"call_1","output":"done"}`
	itemText = `{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello","annotations":[],"logprobs":[]}]}`
	oneShape = `"text":{"format":{"type":"json_schema","name":"city","description":"A city","strict":true,"schema":{"type":"object","properties":{"name":{"type":"string"}}}}}`
)

// shows returns a message of the user with these parts.
func shows(parts string) string { return `{"type":"message","role":"user","content":[` + parts + `]}` }

// returns gives the call of f and the result that these parts are.
func returns(parts string) string {
	return userHi + "," + itemCall + `,{"type":"function_call_output","call_id":"call_1","output":[` + parts + `]}`
}

// body returns the request of a wish.
func (a wish) body() string {
	input := a.input
	switch {
	case input == "":
		input = `[` + userHi + `]`
	case input[0] == '{':
		input = `[` + input + `]`
	}
	body := `{"model":"assistant","input":` + input
	if a.fields != "" {
		body += "," + a.fields
	}
	return body + "}"
}

// wishes returns every feature of the Responses API that a dialect may or may not have.
func wishes() []wish {
	return []wish{
		{"stream", `"stream":true`, ""},
		{"stream_options", `"stream":true,"stream_options":{"include_obfuscation":false}`, ""},
		{"max_output_tokens", `"max_output_tokens":50`, ""},
		{"max_output_tokens over the limit", `"max_output_tokens":5000`, ""},
		{"n", `"n":1`, ""},
		{"temperature", `"temperature":0.50`, ""},
		{"temperature of 1.2", `"temperature":1.2`, ""},
		{"temperature of 1.8", `"temperature":1.8`, ""},
		{"top_p", `"top_p":0.9`, ""},
		{"top_logprobs alone", `"top_logprobs":3`, ""},
		{"include of log probabilities", `"include":["message.output_text.logprobs"]`, ""},
		{"include of log probabilities with top_logprobs", `"include":["message.output_text.logprobs"],"top_logprobs":3`, ""},
		{"include of encrypted reasoning", `"include":["reasoning.encrypted_content"]`, ""},
		{"include of what tools of OpenAI find", `"include":["web_search_call.results","web_search_call.action.sources","file_search_call.results","code_interpreter_call.outputs","computer_call_output.output.image_url","message.input_image.image_url"]`, ""},
		{"include of something unknown", `"include":["message.output_text.tokens"]`, ""},
		{"reasoning effort none", `"reasoning":{"effort":"none"}`, ""},
		{"reasoning effort minimal", `"reasoning":{"effort":"minimal"}`, ""},
		{"reasoning effort low", `"reasoning":{"effort":"low"}`, ""},
		{"reasoning effort medium", `"reasoning":{"effort":"medium"}`, ""},
		{"reasoning effort high", `"reasoning":{"effort":"high"}`, ""},
		{"reasoning effort xhigh", `"reasoning":{"effort":"xhigh"}`, ""},
		{"reasoning effort max", `"reasoning":{"effort":"max"}`, ""},
		{"reasoning effort null", `"reasoning":{"effort":null,"summary":null}`, ""},
		{"reasoning summary", `"reasoning":{"summary":"auto"}`, ""},
		{"reasoning summary with an effort", `"reasoning":{"effort":"high","summary":"detailed"}`, ""},
		{"reasoning summary without reasoning", `"reasoning":{"effort":"none","summary":"concise"}`, ""},
		{"reasoning generate_summary", `"reasoning":{"generate_summary":"concise"}`, ""},
		{"reasoning summary of an unknown kind", `"reasoning":{"summary":"poem"}`, ""},
		{"reasoning context auto", `"reasoning":{"context":"auto","mode":"standard"}`, ""},
		{"reasoning context of all turns", `"reasoning":{"context":"all_turns"}`, ""},
		{"reasoning mode pro", `"reasoning":{"mode":"pro"}`, ""},
		{"reasoning experimental", `"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}`, ""},
		{"text format text", `"text":{"format":{"type":"text"}}`, ""},
		{"text format json_object", `"text":{"format":{"type":"json_object"}}`, ""},
		{"text format json_schema", oneShape, ""},
		{"text format json_schema without a name", `"text":{"format":{"type":"json_schema","schema":{}}}`, ""},
		{"text format of another type", `"text":{"format":{"type":"grammar"}}`, ""},
		{"text verbosity medium", `"text":{"verbosity":"medium"}`, ""},
		{"text verbosity high", `"text":{"verbosity":"high"}`, ""},
		{"metadata", `"metadata":{"team":"search"}`, ""},
		{"user", `"user":"u-1"`, ""},
		{"safety_identifier", `"safety_identifier":"s-1"`, ""},
		{"store true", `"store":true`, ""},
		{"store false", `"store":false`, ""},
		{"service_tier", `"service_tier":"flex"`, ""},
		{"max_tool_calls", `"max_tool_calls":3`, ""},
		{"moderation", `"moderation":{"policy":{"input":{"mode":"score"}}}`, ""},
		{"moderation by a model of the client", `"moderation":{"model":"omni-moderation-latest"}`, ""},
		{"prompt_cache_key", `"prompt_cache_key":"k-1"`, ""},
		{"prompt_cache_options", `"prompt_cache_options":{"mode":"explicit","ttl":"30m","prewarm":false}`, ""},
		{"prompt_cache_options prewarm", `"prompt_cache_options":{"prewarm":true}`, ""},
		{"prompt_cache_options comparison_response_id", `"prompt_cache_options":{"comparison_response_id":"resp_1"}`, ""},
		{"prompt_cache_retention", `"prompt_cache_retention":"24h"`, ""},
		{"truncation disabled", `"truncation":"disabled"`, ""},
		{"truncation auto", `"truncation":"auto"`, ""},
		{"context_management of nothing", `"context_management":[]`, ""},
		{"context_management", `"context_management":[{"type":"compaction","compact_threshold":1000}]`, ""},
		{"background false", `"background":false`, ""},
		{"background true", `"background":true`, ""},
		{"background_options", `"background_options":{"completion_window":"soonest","continuation_id":"job-1"}`, ""},
		{"background_options for later", `"background_options":{"completion_window":"24h"}`, ""},
		{"access_programs standard", `"access_programs":{"cyber":"standard"}`, ""},
		{"access_programs trusted", `"access_programs":{"cyber":"trusted"}`, ""},
		{"image context_compression auto", `"image":{"context_compression":"auto"}`, ""},
		{"image context_compression enabled", `"image":{"context_compression":"enabled"}`, ""},
		{"storage_routing", `"storage_routing":{"routing_key":"north"}`, ""},
		{"previous_response_id", `"previous_response_id":"resp_1"`, ""},
		{"previous_response_id of the façade", `"previous_response_id":"resp_ruralz_AAAABBBBCCCCDDDD"`, ""},
		{"conversation", `"conversation":"conv_1"`, ""},
		{"prompt", `"prompt":{"id":"pmpt_1"}`, ""},
		{"cache_control of the request", `"cache_control":{"type":"ephemeral"}`, ""},
		{"a member that OpenAI does not have", `"guardrailConfig":{"guardrailIdentifier":"g"}`, ""},
		{"a member that is null", `"guardrailConfig":null,"temperature":null,"tools":null,"reasoning":null,"text":null,"include":null,"previous_response_id":null,"truncation":null,"background":null`, ""},

		{"tools", twoTools, ""},
		{"tools that are strict", `"tools":[{"type":"function","name":"f","strict":true,"parameters":{"type":"object","properties":{},"additionalProperties":false}}]`, ""},
		{"tools without a type of parameters", `"tools":[{"type":"function","name":"f","description":" ","parameters":{}}]`, ""},
		{"tools with members that say nothing", `"tools":[{"type":"function","name":"f","defer_loading":false,"async":false,"allowed_callers":["direct","programmatic"]}]`, ""},
		{"tools that load later", `"tools":[{"type":"function","name":"f","defer_loading":true}]`, ""},
		{"tools that answer later", `"tools":[{"type":"function","name":"f","async":true}]`, ""},
		{"tools for programs alone", `"tools":[{"type":"function","name":"f","allowed_callers":["programmatic"]}]`, ""},
		{"tools with an output_schema", `"tools":[{"type":"function","name":"f","output_schema":{"type":"object"}}]`, ""},
		{"tools with a cache_control", `"tools":[{"type":"function","name":"f","cache_control":{"type":"ephemeral"}}]`, ""},
		{"custom tool", `"tools":[{"type":"custom","name":"f"}]`, ""},
		{"web search", `"tools":[{"type":"web_search"}]`, ""},
		{"file search", `"tools":[{"type":"file_search","vector_store_ids":["vs_1"]}]`, ""},
		{"code interpreter", `"tools":[{"type":"code_interpreter","container":{"type":"auto"}}]`, ""},
		{"MCP server", `"tools":[{"type":"mcp","server_label":"mail","server_url":"https://mail.example/mcp"}]`, ""},
		{"namespace of tools", `"tools":[{"type":"namespace","name":"n","tools":[]}]`, ""},
		{"tool of an unknown type", `"tools":[{"type":"time_travel"}]`, ""},
		{"tool_choice auto", twoTools + `,"tool_choice":"auto"`, ""},
		{"tool_choice none", twoTools + `,"tool_choice":"none"`, ""},
		{"tool_choice required", twoTools + `,"tool_choice":"required"`, ""},
		{"tool_choice of a function", twoTools + `,"tool_choice":{"type":"function","name":"f"}`, ""},
		{"tool_choice of a function that is not there", twoTools + `,"tool_choice":{"type":"function","name":"h"}`, ""},
		{"tool_choice of a custom tool", twoTools + `,"tool_choice":{"type":"custom","name":"f"}`, ""},
		{"tool_choice of a tool of OpenAI", twoTools + `,"tool_choice":{"type":"web_search_preview"}`, ""},
		{"tool_choice of allowed tools", twoTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"g"}]}`, ""},
		{"tool_choice of required allowed tools", twoTools + `,"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"g"}]}`, ""},
		{"tool_choice of no allowed tools", twoTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}`, ""},
		{"tool_choice of an allowed tool of OpenAI", twoTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"mcp","server_label":"mail"}]}`, ""},
		{"tool_choice of an allowed tool that is not there", twoTools + `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"h"}]}`, ""},
		{"tool_choice required without tools", `"tool_choice":"required"`, ""},
		{"parallel_tool_calls true", twoTools + `,"parallel_tool_calls":true`, ""},
		{"parallel_tool_calls false", twoTools + `,"parallel_tool_calls":false`, ""},

		{"input as text", "", `"Hi"`},
		{"input of nothing", "", `[]`},
		{"instructions", `"instructions":"Be kind."`, `"Hi"`},
		{"instructions and a system message", `"instructions":"Be kind."`, `{"role":"system","content":"Be brief."},` + userHi},
		{"instructions alone", `"instructions":"Be kind."`, `[]`},
		{"developer message later on", "", userHi + `,{"role":"developer","content":[{"type":"input_text","text":"Be kind."},{"type":"input_text","text":"Be brief."}]}`},
		{"messages of one speaker", "", userHi + `,` + shows(`{"type":"input_text","text":"there"}`)},
		{"message of the role tool", "", userHi + `,{"role":"tool","content":"x"}`},
		{"assistant message at the end", "", userHi + `,{"role":"assistant","content":"Hel"}`},
		{"assistant message with its ID, phase, annotations and log probabilities", "", userHi + `,{"type":"message","id":"msg_1","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"Hello","annotations":[{"type":"url_citation","url":"https://a.example","title":"A","start_index":0,"end_index":1}],"logprobs":[{"token":"Hello","bytes":[72],"logprob":-1,"top_logprobs":[]}]}]},` + userHi},
		{"assistant message with an ID of the façade", "", userHi + `,{"type":"message","id":"msg_ruralz_AAAABBBBCCCCDDDD","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Hello","annotations":[]}]},` + userHi},
		{"assistant message that is a refusal", "", userHi + `,{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":"I cannot."}]},` + userHi},
		{"assistant message of nothing", "", userHi + `,{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[]},` + userHi},
		{"assistant message with an image", "", userHi + `,{"role":"assistant","content":[{"type":"input_image","image_url":"https://images.example/a.png"}]}`},
		{"empty text", "", shows(`{"type":"input_text","text":""},{"type":"input_text","text":"Hi"}`)},
		{"text with escapes", "", shows(`{"type":"input_text","text":"caf\u00e9 \ud83d\ude00 \"x\""}`)},

		{"image as data", "", shows(`{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo=","detail":"high"}`)},
		{"TIFF as data", "", shows(`{"type":"input_image","image_url":"data:image/tiff;base64,SUkqAA=="}`)},
		{"image on the web", "", shows(`{"type":"input_image","image_url":"https://images.example/a/cat.JPG?size=1","detail":"original"}`)},
		{"image by its ID", "", shows(`{"type":"input_image","file_id":"file-1","detail":"auto"}`)},
		{"image of nothing", "", shows(`{"type":"input_image","detail":"auto"}`)},
		{"sound", "", shows(`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}`)},
		{"sound in a data URL", "", shows(`{"type":"input_audio","audio_url":"data:audio/mpeg;base64,SUQz"}`)},
		{"sound in a data URL with its format", "", shows(`{"type":"input_audio","audio_url":"data:application/octet-stream;base64,SUQz","format":{"type":"audio/x-wav"}}`)},
		{"sound of raw samples", "", shows(`{"type":"input_audio","audio_url":"data:audio/pcm;base64,AAAA","format":{"type":"audio/pcm","sample_rate":24000}}`)},
		{"sound of an unknown format", "", shows(`{"type":"input_audio","audio_url":"data:audio/midi;base64,TVRo"}`)},
		{"sound on the web", "", shows(`{"type":"input_audio","audio_url":"https://sounds.example/a.wav"}`)},
		{"sound by its ID", "", shows(`{"type":"input_audio","file_id":"file-1"}`)},
		{"PDF beside text", "", shows(`{"type":"input_file","filename":"a report.pdf","file_data":"data:application/pdf;base64,JVBERi0=","detail":"low"},{"type":"input_text","text":"Sum it up."}`)},
		{"PDF alone", "", shows(`{"type":"input_file","file_data":"data:application/pdf;base64,JVBERi0="}`)},
		{"plain text as a file", "", shows(`{"type":"input_file","filename":"a.txt","file_data":"data:text/plain;base64,Y2Fmw6kgIngiCg=="},{"type":"input_text","text":"Sum it up."}`)},
		{"CSV as a file", "", shows(`{"type":"input_file","file_data":"data:text/csv;base64,YSxiCg=="},{"type":"input_text","text":"Sum it up."}`)},
		{"PDF on the web", "", shows(`{"type":"input_file","file_url":"https://docs.example/a%20report.pdf"},{"type":"input_text","text":"Sum it up."}`)},
		{"file on the web without TLS", "", shows(`{"type":"input_file","filename":"a report","file_url":"http://docs.example/7"},{"type":"input_text","text":"Sum it up."}`)},
		{"file on the web whose type its URL does not say", "", shows(`{"type":"input_file","file_url":"https://docs.example/7"},{"type":"input_text","text":"Sum it up."}`)},
		{"file on the web and in the body", "", shows(`{"type":"input_file","file_url":"https://docs.example/7","file_data":"data:text/csv;base64,YSxiCg=="}`)},
		{"file by its ID", "", shows(`{"type":"input_file","file_id":"file-1"}`)},
		{"video", "", shows(`{"type":"input_video_reference","video_id":"video_1"}`)},
		{"part of an unknown type", "", shows(`{"type":"input_smell","smell":"rose"}`)},

		{"cache_control of a text", "", shows(`{"type":"input_text","text":"Hi","cache_control":{"type":"ephemeral","ttl":"1h"}}`)},
		{"cache_control of an instruction", "", `{"role":"system","content":[{"type":"input_text","text":"Be kind.","cache_control":{"type":"ephemeral"}}]},` + userHi},
		{"cache_control of an image", "", shows(`{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo=","cache_control":{"type":"ephemeral"}}`)},
		{"cache_control of the result of a function", twoTools, returns(`{"type":"input_text","text":"a"},{"type":"input_text","text":"b","cache_control":{"type":"ephemeral"}}`)},
		{"prompt_cache_breakpoint", "", shows(`{"type":"input_text","text":"Hi","prompt_cache_breakpoint":{"mode":"explicit"}}`)},

		{"function call and its result", twoTools, userHi + "," + itemCall + "," + itemDone},
		{"function calls without tools", "", userHi + "," + itemCall + "," + itemDone},
		{"function calls and a tool_choice of none", twoTools + `,"tool_choice":"none"`, userHi + "," + itemCall + "," + itemDone},
		{
			"text and calls of one answer, results in another order", twoTools, userHi + "," + itemText + "," + itemCall +
				`,{"type":"function_call","call_id":"call_2","name":"g","arguments":" {\"b\": [1, 2]} "}` +
				`,{"type":"function_call_output","call_id":"call_2","output":"two"},{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"on"},{"type":"input_text","text":"e"}]},` + userHi,
		},
		{"text behind a call", twoTools, userHi + "," + itemCall + "," + itemText + "," + itemDone},
		{"function call with an ID of the façade", twoTools, userHi + `,{"type":"function_call","id":"fc_ruralz_AAAABBBBCCCCDDDD","call_id":"call_ruralz_AAAABBBBCCCCDDDD_0","name":"f","arguments":"{}","status":"completed"},{"type":"function_call_output","call_id":"call_ruralz_AAAABBBBCCCCDDDD_0","output":"done"}`},
		{"function call without a call_id", twoTools, userHi + `,{"type":"function_call","name":"f","arguments":"{}"}`},
		{"function call with arguments that are no object", twoTools, userHi + `,{"type":"function_call","call_id":"call_1","name":"f","arguments":"[1]"},` + itemDone},
		{"function call that a program has made", twoTools, userHi + `,{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}","caller":{"type":"program","caller_id":"prog_1"}},` + itemDone},
		{"function call that the model has made itself", twoTools, userHi + `,{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}","caller":{"type":"direct"},"async":false},{"type":"function_call_output","call_id":"call_1","name":"f","output":"done","caller":{"type":"direct"}}`},
		{"function call that is answered later", twoTools, userHi + `,{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}","async":true},` + itemDone},
		{"function call of a namespace", twoTools, userHi + `,{"type":"function_call","call_id":"call_1","name":"f","namespace":"n","arguments":"{}"},` + itemDone},
		{"result of nothing", twoTools, userHi + "," + itemCall + `,{"type":"function_call_output","call_id":"call_1","output":""}`},
		{"result of an unknown call", twoTools, userHi + "," + itemCall + `,{"type":"function_call_output","call_id":"call_2","output":"x"}`},
		{"result without a call_id", twoTools, userHi + "," + itemCall + `,{"type":"function_call_output","output":"x"}`},
		{"result with an image", twoTools, returns(`{"type":"input_text","text":"See:"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}`)},
		{"result that is an image on the web", twoTools, returns(`{"type":"input_image","image_url":"https://images.example/a.png"}`)},
		{"result with a PDF", twoTools, returns(`{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}`)},
		{"result with a file on the web", twoTools, returns(`{"type":"input_file","file_url":"https://docs.example/a.pdf"}`)},
		{"result with a sound", twoTools, returns(`{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="}`)},

		{"item_reference", "", userHi + `,{"type":"item_reference","id":"msg_1"}`},
		{"item_reference without a type", "", userHi + `,{"id":"msg_1"}`},
		{"item_reference with an ID of the façade", "", userHi + `,{"type":"item_reference","id":"msg_ruralz_AAAABBBBCCCCDDDD"}`},
		{"compaction", "", userHi + `,{"type":"compaction","id":"cmp_1","encrypted_content":"gAAA"}`},
		{"call of a custom tool", "", userHi + `,{"type":"custom_tool_call","call_id":"call_1","name":"f","input":"x"}`},
		{"web search of an earlier answer", "", userHi + `,{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"x"}}`},
		{"item of an unknown type", "", userHi + `,{"type":"prophecy","text":"x"}`},
		{"reasoning of OpenAI", "", userHi + `,{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Think."}],"encrypted_content":"gAAAAABo"},` + itemText + "," + userHi},
		{"reasoning that OpenAI has in store", "", userHi + `,{"type":"reasoning","id":"rs_1","summary":[]},` + itemText + "," + userHi},
		{"reasoning with a text", "", userHi + `,{"type":"reasoning","id":"rs_1","summary":[],"content":[{"type":"reasoning_text","text":"Hm."}],"status":"completed"},` + itemText + "," + userHi},
	}
}

// echoOf returns the members that the answer to c repeats of its request, as an object.
func echoOf(c *Call) []byte { return []byte("{" + string(c.Echo) + "}") }

// TestResponsesMatrix sends every feature of the Responses API to every dialect. The
// golden file has what each adds at the provider to the plain request, or to the one that
// offers tools where it does that too, and at the end of each feature what the answer
// says of it. What a dialect cannot express is refused with the field that it is about.
func TestResponsesMatrix(t *testing.T) {
	calls := func(a wish) map[v1alpha1.AIDialect]*Call {
		out := map[v1alpha1.AIDialect]*Call{}
		for _, to := range targets() {
			c, err := facadeCallOf(responsesPath, a.body(), to, nil)
			if err != nil {
				t.Fatal(err)
			}
			out[to.dialect] = c
		}
		return out
	}
	plain, offering := calls(wish{}), calls(wish{fields: twoTools})
	var out strings.Builder
	for _, to := range targets() {
		fmt.Fprintf(&out, "%-10s %s\n", to.dialect, plain[to.dialect].Body)
	}
	fmt.Fprintf(&out, "%-10s %s\n", "answer", echoOf(plain[v1alpha1.AIDialectAnthropic]))
	for _, a := range wishes() {
		over, note := plain, ""
		if strings.HasPrefix(a.fields, twoTools) && a.name != "tools" {
			over, note = offering, ", beside tools"
		}
		fmt.Fprintf(&out, "\n%s%s\n", a.name, note)
		echoes := map[string][]string{}
		for _, to := range targets() {
			c, err := facadeCallOf(responsesPath, a.body(), to, nil)
			said := ""
			var refusal *Refusal
			switch {
			case errors.As(err, &refusal):
				said = err.Error()
			case err != nil:
				t.Fatalf("%s, %s: %v", a.name, to.dialect, err)
			default:
				if !strictJSON(string(c.Body)) {
					t.Errorf("%s, %s: no strict JSON: %s", a.name, to.dialect, c.Body)
				}
				said = changes(t, over[to.dialect].Body, c.Body)
				if c.DroppedMarkers > 0 {
					said += fmt.Sprintf("\n             %d markers dropped", c.DroppedMarkers)
				}
				if (c.Echo == nil) != (to.dialect == v1alpha1.AIDialectOpenAI) {
					t.Errorf("%s, %s: the answer repeats %s", a.name, to.dialect, c.Echo)
				}
			}
			fmt.Fprintf(&out, "  %-10s %s\n", to.dialect, said)
			if c != nil && c.Echo != nil {
				if !strictJSON(string(echoOf(c))) || bytes.ContainsAny(c.Echo, "\r\n") {
					t.Errorf("%s, %s: the answer cannot repeat %s", a.name, to.dialect, c.Echo)
				}
				repeats := changes(t, echoOf(over[to.dialect]), echoOf(c))
				echoes[repeats] = append(echoes[repeats], string(to.dialect))
			}
		}
		if len(echoes) > 1 {
			t.Errorf("%s: the answers of the dialects repeat the request in several ways: %v", a.name, echoes)
		}
		for repeats := range echoes {
			fmt.Fprintf(&out, "  %-10s %s\n", "answer", repeats)
		}
	}
	golden(t, []byte(out.String()), "facade", "responses.txt")
}
