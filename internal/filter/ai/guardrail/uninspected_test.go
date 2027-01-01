// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	media     = v1alpha1.GuardrailInputInlineMedia
	reference = v1alpha1.GuardrailInputByReference
	servers   = v1alpha1.GuardrailInputServerTools
)

// input is a request with one input, and the class of that, "" for input that the
// detectors read.
type input struct {
	name  string
	class v1alpha1.GuardrailInput
	body  string
	// field is the path of the input, which a refusal names.
	field string
}

// inputs returns the rows of the table of
// docs/architecture/06-ai-llm-gateway.md "Uninspected input" for the surface.
func inputs(s surface) []input {
	const data, base64 = "data:image/png;base64,aGk=", "aGk="
	switch {
	case s.path == "/v1/responses":
		item := func(item string) string { return `{"model":"chat","input":[` + item + `]}` }
		part := func(part string) string { return item(`{"role":"user","content":[` + part + `]}`) }
		tool := func(tool string) string { return `{"model":"chat","input":"hello","tools":[` + tool + `]}` }
		const field = "input[0].content[0]"
		return []input{
			{"a function tool", "", tool(`{"type":"function","name":"f","parameters":{}}`), ""},
			{"a custom tool", "", tool(`{"type":"custom","name":"f"}`), ""},
			{"input_image with a data URL", media, part(`{"type":"input_image","image_url":"` + data + `"}`), field + ".image_url"},
			{"input_audio in base64", media, part(`{"type":"input_audio","input_audio":{"data":"` + base64 + `","format":"wav"}}`), field + ".input_audio.data"},
			{"input_file with data", media, part(`{"type":"input_file","file_data":"` + base64 + `"}`), field + ".file_data"},
			{"input_file with a data URL", media, part(`{"type":"input_file","file_data":"data:application/pdf;base64,aGk="}`), field + ".file_data"},
			{"input_image with another URL", reference, part(`{"type":"input_image","image_url":"https://img.example/a.png"}`), field + ".image_url"},
			{"input_image with a file", reference, part(`{"type":"input_image","file_id":"file-1"}`), field + ".file_id"},
			{"input_audio that is no data", reference, part(`{"type":"input_audio","input_audio":{"data":"https://snd.example/a.wav","format":"wav"}}`), field + ".input_audio.data"},
			{"input_file with a file", reference, part(`{"type":"input_file","file_id":"file-1"}`), field + ".file_id"},
			{"input_file with a URL", reference, part(`{"type":"input_file","file_url":"https://doc.example/a.pdf"}`), field + ".file_url"},
			{"input_file with data that is none", reference, part(`{"type":"input_file","file_data":"https://doc.example/a.pdf"}`), field + ".file_data"},
			{"an earlier response", reference, `{"model":"chat","input":"hello","previous_response_id":"resp_1"}`, "previous_response_id"},
			{"a conversation", reference, `{"model":"chat","input":"hello","conversation":"conv_1"}`, "conversation"},
			{"a stored prompt", reference, `{"model":"chat","input":"hello","prompt":{"id":"pmpt_1"}}`, "prompt.id"},
			{"an item reference", reference, item(`{"type":"item_reference","id":"msg_1"}`), "input[0]"},
			{"a reasoning item", reference, item(`{"type":"reasoning","id":"rs_1","summary":[]}`), "input[0]"},
			{"a part that no provider documents", reference, part(`{"type":"input_hologram","hologram":"x"}`), field},
			{"an item that no provider documents", reference, item(`{"type":"hologram","id":"h_1"}`), "input[0]"},
			{"a tool that the provider runs", servers, tool(`{"type":"web_search"}`), "tools[0]"},
			{"a tool that no provider documents", servers, tool(`{"type":"telepathy"}`), "tools[0]"},
		}
	case s.chunked():
		out := inputs(named("Messages"))
		for i := range out {
			out[i].body = versioned(out[i].body)
		}
		return out
	case s.dialect == v1alpha1.AIDialectAnthropic:
		part := func(part string) string {
			return `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":[` + part + `]}]}`
		}
		tool := func(rest string) string {
			return `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"hello"}],` + rest + `}`
		}
		const field = "messages[0].content[0]"
		return []input{
			{"a tool without a type", "", tool(`"tools":[{"name":"f","input_schema":{"type":"object"}}]`), ""},
			{"a custom tool", "", tool(`"tools":[{"type":"custom","name":"f","input_schema":{"type":"object"}}]`), ""},
			{"a cache marker", "", part(`{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}`), ""},
			{"an image in base64", media, part(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + base64 + `"}}`), field + ".source.data"},
			{"a document in base64", media, part(`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"` + base64 + `"}}`), field + ".source.data"},
			{"an image with a URL", reference, part(`{"type":"image","source":{"type":"url","url":"https://img.example/a.png"}}`), field + ".source"},
			{"a document with a file", reference, part(`{"type":"document","source":{"type":"file","file_id":"file_1"}}`), field + ".source"},
			{"a container upload", reference, part(`{"type":"container_upload","file_id":"file_1"}`), field},
			{"redacted thinking", reference, `{"model":"chat","max_tokens":5,"messages":[{"role":"assistant","content":[{"type":"redacted_thinking","data":"eA=="}]}]}`, field},
			{"a container", reference, tool(`"container":"container_1"`), "container"},
			{"a part that no provider documents", reference, part(`{"type":"hologram","source":"x"}`), field},
			{"a source that no provider documents", reference, part(`{"type":"image","source":{"type":"hologram","data":"x"}}`), field + ".source"},
			{"a tool that the provider runs", servers, tool(`"tools":[{"type":"web_search_20250305","name":"web_search"}]`), "tools[0]"},
			{"a tool that no provider documents", servers, tool(`"tools":[{"type":"telepathy_20300101","name":"telepathy"}]`), "tools[0]"},
		}
	case s.dialect == v1alpha1.AIDialectGemini:
		part := func(part string) string { return `{"contents":[{"role":"user","parts":[` + part + `]}]}` }
		with := func(rest string) string {
			return `{"contents":[{"role":"user","parts":[{"text":"hello"}]}],` + rest + `}`
		}
		const field = "contents[0].parts[0]"
		return []input{
			{"a function", "", with(`"tools":[{"functionDeclarations":[{"name":"f"}]}]`), ""},
			{"a thought signature", "", `{"contents":[{"role":"model","parts":[{"text":"hello","thoughtSignature":"eA=="}]}]}`, ""},
			{"inline data", media, part(`{"inlineData":{"mimeType":"image/png","data":"` + base64 + `"}}`), field + ".inlineData.data"},
			{"file data", reference, part(`{"fileData":{"fileUri":"https://files.example/a.png"}}`), field + ".fileData.fileUri"},
			{"cached content", reference, with(`"cachedContent":"cachedContents/1"`), "cachedContent"},
			{"a part that no provider documents", reference, part(`{"hologram":{"data":"x"}}`), field + ".hologram"},
			{"a tool that the provider runs", servers, with(`"tools":[{"googleSearch":{}}]`), "tools[0].googleSearch"},
			{"a tool that no provider documents", servers, with(`"tools":[{"telepathy":{}}]`), "tools[0].telepathy"},
		}
	case s.dialect == v1alpha1.AIDialectBedrock:
		part := func(part string) string { return `{"messages":[{"role":"user","content":[` + part + `]}]}` }
		tool := func(tool string) string {
			return `{"messages":[{"role":"user","content":[{"text":"hello"}]}],"toolConfig":{"tools":[` + tool + `]}}`
		}
		const field = "messages[0].content[0]"
		const s3 = `{"s3Location":{"uri":"s3://bucket/a"}}`
		return []input{
			{"a toolSpec", "", tool(`{"toolSpec":{"name":"f","inputSchema":{"json":{"type":"object"}}}}`), ""},
			{"a cache marker", "", part(`{"text":"hello"},{"cachePoint":{"type":"default"}}`), ""},
			{"an image in bytes", media, part(`{"image":{"format":"png","source":{"bytes":"` + base64 + `"}}}`), field + ".image.source.bytes"},
			{"a document in bytes", media, part(`{"document":{"format":"pdf","name":"d","source":{"bytes":"` + base64 + `"}}}`), field + ".document.source.bytes"},
			{"audio in bytes", media, part(`{"audio":{"format":"wav","source":{"bytes":"` + base64 + `"}}}`), field + ".audio.source.bytes"},
			{"a video in bytes", media, part(`{"video":{"format":"mp4","source":{"bytes":"` + base64 + `"}}}`), field + ".video.source.bytes"},
			{"an image in S3", reference, part(`{"image":{"format":"png","source":` + s3 + `}}`), field + ".image.source.s3Location"},
			{"a document in S3", reference, part(`{"document":{"format":"pdf","name":"d","source":` + s3 + `}}`), field + ".document.source.s3Location"},
			{"a video in S3", reference, part(`{"video":{"format":"mp4","source":` + s3 + `}}`), field + ".video.source.s3Location"},
			{"a part that no provider documents", reference, part(`{"hologram":{"source":"x"}}`), field + ".hologram"},
			{"a tool that the provider runs", servers, tool(`{"systemTool":{"name":"nova_grounding"}}`), "toolConfig.tools[0].systemTool"},
			{"a tool that no provider documents", servers, tool(`{"telepathy":{"name":"t"}}`), "toolConfig.tools[0].telepathy"},
		}
	case s.dialect == v1alpha1.AIDialectOllama:
		tool := func(tool string) string {
			return `{"model":"chat","stream":false,"messages":[{"role":"user","content":"hello"}],"tools":[` + tool + `]}`
		}
		return []input{
			{"a function tool", "", tool(`{"type":"function","function":{"name":"f","parameters":{}}}`), ""},
			{"images", media, `{"model":"chat","stream":false,"messages":[{"role":"user","content":"hello","images":["` + base64 + `"]}]}`, "messages[0].images[0]"},
			{"a tool that no provider documents", servers, tool(`{"type":"telepathy"}`), "tools[0]"},
		}
	}
	// Chat Completions, for OpenAI, for Mistral and as the façade.
	part := func(part string) string {
		return `{"model":"chat","messages":[{"role":"user","content":[` + part + `]}]}`
	}
	with := func(rest string) string {
		return `{"model":"chat","messages":[{"role":"user","content":"hello"}],` + rest + `}`
	}
	const field = "messages[0].content[0]"
	out := []input{
		{"a function tool", "", with(`"tools":[{"type":"function","function":{"name":"f","parameters":{}}}]`), ""},
		{"image_url with a data URL", media, part(`{"type":"image_url","image_url":{"url":"` + data + `"}}`), field + ".image_url.url"},
		{"image_url with another URL", reference, part(`{"type":"image_url","image_url":{"url":"https://img.example/a.png"}}`), field + ".image_url.url"},
		{"a part that no provider documents", reference, part(`{"type":"hologram","hologram":"x"}`), field},
		{"a tool that no provider documents", servers, with(`"tools":[{"type":"telepathy"}]`), "tools[0]"},
	}
	if s.dialect == v1alpha1.AIDialectMistral {
		return append(
			out,
			input{"document_url with a data URL", media, part(`{"type":"document_url","document_url":"data:application/pdf;base64,aGk="}`), field + ".document_url"},
			input{"input_audio in base64", media, part(`{"type":"input_audio","input_audio":"` + base64 + `"}`), field + ".input_audio"},
			input{"document_url with another URL", reference, part(`{"type":"document_url","document_url":"https://doc.example/a.pdf"}`), field + ".document_url"},
			input{"input_audio with a URL", reference, part(`{"type":"input_audio","input_audio":"https://snd.example/a.wav"}`), field + ".input_audio"},
			input{"a file", reference, part(`{"type":"file","file_id":"f1"}`), field + ".file_id"},
			input{"a reference", reference, part(`{"type":"reference","reference_ids":[1]}`), field},
			input{"a resource", reference, part(`{"type":"resource","resource":{"uri":"r"}}`), field},
			input{"a resource link", reference, part(`{"type":"resource_link","uri":"r"}`), field},
			input{"a tool that the provider runs", servers, with(`"tools":[{"type":"web_search"}]`), "tools[0]"},
		)
	}
	return append(
		out,
		input{"a custom tool", "", with(`"tools":[{"type":"custom","custom":{"name":"f"}}]`), ""},
		input{"a function", "", with(`"functions":[{"name":"f","parameters":{}}]`), ""},
		input{"input_audio in base64", media, part(`{"type":"input_audio","input_audio":{"data":"` + base64 + `","format":"wav"}}`), field + ".input_audio.data"},
		input{"a file with data", media, part(`{"type":"file","file":{"file_data":"` + base64 + `"}}`), field + ".file.file_data"},
		input{"a file with a data URL", media, part(`{"type":"file","file":{"file_data":"data:application/pdf;base64,aGk="}}`), field + ".file.file_data"},
		input{"input_audio that is no data", reference, part(`{"type":"input_audio","input_audio":{"data":"https://snd.example/a.wav","format":"wav"}}`), field + ".input_audio.data"},
		input{"a file with data that is none", reference, part(`{"type":"file","file":{"file_data":"https://doc.example/a.pdf"}}`), field + ".file.file_data"},
		input{"a file with an ID", reference, part(`{"type":"file","file":{"file_id":"file-1"}}`), field + ".file.file_id"},
		input{"an earlier audio answer", reference, `{"model":"chat","messages":[{"role":"assistant","audio":{"id":"audio_1"}}]}`, "messages[0].audio"},
		input{"a tool that the provider runs", servers, with(`"web_search_options":{}`), "web_search_options"},
	)
}

// TestUninspected: every row of the table of uninspected input for each API. Under
// block and redact input that no detector reads is refused with its place and its
// class, unless config.allow has the class, and under flag it is recorded. Nothing
// is said about what the detectors do read.
func TestUninspected(t *testing.T) {
	for _, s := range surfaces() {
		for _, in := range inputs(s) {
			t.Run(s.name+"/"+in.name, func(t *testing.T) {
				run := func(action v1alpha1.GuardrailAction, allow ...v1alpha1.GuardrailInput) (*modelcalltest.Exchange, string, string) {
					cfg := detectors(action)
					cfg.Allow = allow
					x := modelcalltest.New(t, s.request(in.body))
					resp := ask(t.Context(), x, newPolicy(t, "guard", closed, cfg))
					if got := x.Body(t); got != in.body {
						t.Errorf("%s: the body has changed to %s", action, got)
					}
					if resp == nil {
						return x, "", ""
					}
					if resp.Status != http.StatusBadRequest {
						t.Errorf("%s: the status is %d, want 400", action, resp.Status)
					}
					return x, resp.Code, resp.Detail
				}
				others := slices.DeleteFunc([]v1alpha1.GuardrailInput{media, reference, servers}, func(c v1alpha1.GuardrailInput) bool { return c == in.class })
				for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
					for _, allow := range [][]v1alpha1.GuardrailInput{nil, others} {
						x, code, detail := run(action, allow...)
						did, uninspected := decisions(x), x.Annotations[catalog.AttrGuardrailUninspected].String()
						switch {
						case in.class == "":
							if code != "" || len(did) > 0 {
								t.Errorf("%s, allow %q: %s %q with %v, want nothing", action, allow, code, detail, did)
							}
						case action == flag:
							if code != "" || !slices.Equal(did, decided(phase.OnRequestBody, flag)) || uninspected != string(in.class) {
								t.Errorf("flag, allow %q: %s %q with %v and the class %q, want it recorded", allow, code, detail, did, uninspected)
							}
						default:
							want := in.field + " is input of the class " + string(in.class) + ", which ai.guardrail does not read or allow"
							if code != "RZ-AI-002" || detail != want {
								t.Errorf("%s, allow %q: %s %q, want RZ-AI-002 %q", action, allow, code, detail, want)
							}
							if !slices.Equal(did, decided(phase.OnRequestBody, block)) || uninspected != string(in.class) {
								t.Errorf("%s, allow %q: the decisions are %v with the class %q, want one block", action, allow, did, uninspected)
							}
						}
					}
					if in.class == "" {
						continue
					}
					if x, code, detail := run(action, in.class); code != "" || len(decisions(x)) > 0 {
						t.Errorf("%s with the class allowed: %s %q with %v, want nothing", action, code, detail, decisions(x))
					}
				}
			})
		}
	}
}

// TestUninspectedShapes: inside of a shape that it knows, the Node reads as text
// what it does not know, the names of members included.
func TestUninspectedShapes(t *testing.T) {
	for _, c := range []struct{ name, body, field string }{
		{"a value", `{"type":"text","text":"fine","aside":"a nightjar b"}`, "messages[0].content[0].aside"},
		{"a value further in", `{"type":"text","text":"fine","aside":{"to":["a nightjar b"]}}`, "messages[0].content[0].aside.to[0]"},
		{"a name", `{"type":"text","text":"fine","nightjar":"x"}`, "messages[0].content[0].*"},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := `{"model":"chat","messages":[{"role":"user","content":[` + c.body + `]}]}`
			x := modelcalltest.New(t, modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Body: body})
			resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(block)))
			if want := c.field + " holds text that a guardrail refuses"; resp == nil || resp.Code != CodeBlocked || resp.Detail != want {
				t.Errorf("block: the response is %+v, want RZ-AI-010 %q", resp, want)
			}
			x = modelcalltest.New(t, modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Body: body})
			if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil {
				t.Errorf("redact: the response is %+v, want the request to go on", resp)
			}
			if got, want := x.Body(t), strings.ReplaceAll(body, secret, mark); got != want {
				t.Errorf("redact: the body is\n%s\nwant\n%s", got, want)
			}
		})
	}
}
