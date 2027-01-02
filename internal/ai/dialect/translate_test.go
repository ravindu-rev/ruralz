// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// target is a model of a provider that a façade request can go to.
type target struct {
	dialect v1alpha1.AIDialect
	model   string
}

// targets returns one model per dialect.
func targets() []target {
	return []target{
		{v1alpha1.AIDialectOpenAI, "gpt-5.6"},
		{v1alpha1.AIDialectAnthropic, "claude-opus-5-6"},
		{v1alpha1.AIDialectGemini, "gemini-3.5-flash"},
		{v1alpha1.AIDialectBedrock, "eu.anthropic.claude-opus-5-6-v1:0"},
		{v1alpha1.AIDialectMistral, "mistral-large-latest"},
		{v1alpha1.AIDialectOllama, "llama4"},
	}
}

// facadeCall decodes a request to the façade and returns the call that asks
// the provider of to for the same.
func facadeCall(path, body string, to target, change func(*Attempt)) (*Request, *Call, error) {
	in := Input{Method: http.MethodPost, Path: path, Body: []byte(body)}
	if body == "" {
		in.Method = http.MethodGet
	}
	r, err := DecodeFacade(in, Options{})
	if err != nil {
		return nil, nil, err
	}
	limit := int64(1000)
	a := Attempt{Provider: &v1alpha1.AIProviderSpec{Dialect: to.dialect}, Model: to.model}
	if r.Operation == OpGenerate {
		a.OutputCap = r.CapOutput(&limit)
	}
	if change != nil {
		change(&a)
	}
	c, err := r.Call(http.Header{}, a)
	return r, c, err
}

// facadeCallOf is facadeCall without the request.
func facadeCallOf(path, body string, to target, change func(*Attempt)) (*Call, error) {
	_, c, err := facadeCall(path, body, to, change)
	return c, err
}

// leaves lists everything in a JSON text that is no object and no array of
// anything, each with its path.
func leaves(t *testing.T, text []byte) map[string]string {
	t.Helper()
	x, err := jsonval.NewIndex(text, jsonval.IndexOptions{})
	if err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	out := map[string]string{}
	var walk func(p jsonval.Pos, path string)
	walk = func(p jsonval.Pos, path string) {
		if x.Len(p) == 0 {
			out[path] = string(x.Raw(p))
			return
		}
		for k, v := range x.Members(p) {
			walk(v, strings.TrimPrefix(path+"."+x.Text(k), "."))
		}
		for i, v := range x.Elements(p) {
			walk(v, fmt.Sprintf("%s[%d]", path, i))
		}
	}
	walk(0, "")
	return out
}

// changes says what is in got and not in base, or has another value there,
// and what is missing from it.
func changes(t *testing.T, base, got []byte) string {
	t.Helper()
	was, is := leaves(t, base), leaves(t, got)
	var lines []string
	for _, path := range slices.Sorted(maps.Keys(is)) {
		if was[path] != is[path] {
			lines = append(lines, path+" = "+is[path])
		}
	}
	for _, path := range slices.Sorted(maps.Keys(was)) {
		if _, ok := is[path]; !ok {
			lines = append(lines, path+" is gone")
		}
	}
	if len(lines) == 0 {
		return "nothing"
	}
	return strings.Join(lines, "\n             ")
}

// cell is one feature of Chat Completions as a client asks the façade for it:
// members of the body, or messages, or both.
type cell struct{ name, fields, messages string }

// Parts of the cells.
const (
	saysHi  = `{"role":"user","content":"Hi"}`
	tool    = `{"type":"function","function":{"name":"f","description":"Does it","parameters":{"type":"object","properties":{"a":{"type":"string"}}}}}`
	tools   = `"tools":[` + tool + `,{"type":"function","function":{"name":"g"}}]`
	callsF  = `{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{\"a\":\"b\"}"}}]}`
	answerF = `{"role":"tool","tool_call_id":"call_1","content":"done"}`
	schema  = `"response_format":{"type":"json_schema","json_schema":{"name":"city","description":"A city","strict":true,"schema":{"type":"object","properties":{"name":{"type":"string"}}}}}`
)

// user returns a message of the user with these parts.
func user(parts string) string { return `{"role":"user","content":[` + parts + `]}` }

// cells returns every feature of Chat Completions that a dialect may or may
// not have.
func cells() []cell {
	return []cell{
		{"stream", `"stream":true`, ""},
		{"stream with its usage", `"stream":true,"stream_options":{"include_usage":true,"include_obfuscation":false}`, ""},
		{"max_tokens", `"max_tokens":50`, ""},
		{"max_completion_tokens", `"max_completion_tokens":50`, ""},
		{"max_completion_tokens over the limit", `"max_completion_tokens":5000`, ""},
		{"n of one", `"n":1`, ""},
		{"temperature", `"temperature":0.50`, ""},
		{"temperature of 1.2", `"temperature":1.2`, ""},
		{"temperature of 1.8", `"temperature":1.8`, ""},
		{"top_p", `"top_p":0.9`, ""},
		{"presence_penalty", `"presence_penalty":0.5`, ""},
		{"frequency_penalty", `"frequency_penalty":-0.5`, ""},
		{"penalties of zero", `"presence_penalty":0,"frequency_penalty":0.0`, ""},
		{"seed", `"seed":7`, ""},
		{"seed below zero", `"seed":-7`, ""},
		{"seed over 32 bits", `"seed":7000000000`, ""},
		{"stop", `"stop":"END"`, ""},
		{"stop list", `"stop":["END","\n\n#"]`, ""},
		{"stop of space", `"stop":["\n"]`, ""},
		{"logprobs", `"logprobs":true,"top_logprobs":3`, ""},
		{"logprobs switched off", `"logprobs":false,"top_logprobs":0`, ""},
		{"top_logprobs alone", `"top_logprobs":3`, ""},
		{"reasoning_effort none", `"reasoning_effort":"none"`, ""},
		{"reasoning_effort minimal", `"reasoning_effort":"minimal"`, ""},
		{"reasoning_effort low", `"reasoning_effort":"low"`, ""},
		{"reasoning_effort medium", `"reasoning_effort":"medium"`, ""},
		{"reasoning_effort high", `"reasoning_effort":"high"`, ""},
		{"reasoning_effort xhigh", `"reasoning_effort":"xhigh"`, ""},
		{"reasoning_effort max", `"reasoning_effort":"max"`, ""},
		{"response_format text", `"response_format":{"type":"text"}`, ""},
		{"response_format json_object", `"response_format":{"type":"json_object"}`, ""},
		{"response_format json_schema", schema, ""},
		{"response_format json_schema without a name", `"response_format":{"type":"json_schema","json_schema":{"schema":{}}}`, ""},
		{"response_format of another type", `"response_format":{"type":"grammar"}`, ""},
		{"verbosity medium", `"verbosity":"medium"`, ""},
		{"verbosity high", `"verbosity":"high"`, ""},
		{"modalities text", `"modalities":["text"]`, ""},
		{"modalities audio", `"modalities":["text","audio"],"audio":{"voice":"alloy","format":"mp3"}`, ""},
		{"logit_bias of nothing", `"logit_bias":{}`, ""},
		{"logit_bias", `"logit_bias":{"50256":-100}`, ""},
		{"metadata", `"metadata":{"team":"search"}`, ""},
		{"user", `"user":"u-1"`, ""},
		{"safety_identifier", `"safety_identifier":"s-1"`, ""},
		{"store", `"store":true`, ""},
		{"service_tier", `"service_tier":"flex"`, ""},
		{"prediction", `"prediction":{"type":"content","content":"Hello"}`, ""},
		{"moderation", `"moderation":{"policy":{"input":{"mode":"score"}}}`, ""},
		{"moderation by a model of the client", `"moderation":{"model":"omni-moderation-latest"}`, ""},
		{"web_search_options", `"web_search_options":{}`, ""},
		{"prompt_cache_key", `"prompt_cache_key":"k-1"`, ""},
		{"prompt_cache_options", `"prompt_cache_options":{"mode":"explicit","ttl":"30m"}`, ""},
		{"prompt_cache_retention", `"prompt_cache_retention":"24h"`, ""},
		{"cache_control of the request", `"cache_control":{"type":"ephemeral"}`, ""},
		{"a member that OpenAI does not have", `"guardrailConfig":{"guardrailIdentifier":"g"}`, ""},
		{"a member that is null", `"guardrailConfig":null,"temperature":null,"tools":null,"stop":null`, ""},

		{"tools", tools, ""},
		{"tools that are strict", `"tools":[{"type":"function","function":{"name":"f","strict":true,"parameters":{"type":"object","properties":{},"additionalProperties":false}}}]`, ""},
		{"tools without a type of parameters", `"tools":[{"type":"function","function":{"name":"f","description":" ","parameters":{}}}]`, ""},
		{"tools with a member that OpenAI does not have", `"tools":[{"type":"function","function":{"name":"f"},"cache_control":{"type":"ephemeral"}}]`, ""},
		{"custom tools", `"tools":[{"type":"custom","custom":{"name":"f"}}]`, ""},
		{"tool_choice auto", tools + `,"tool_choice":"auto"`, ""},
		{"tool_choice none", tools + `,"tool_choice":"none"`, ""},
		{"tool_choice required", tools + `,"tool_choice":"required"`, ""},
		{"tool_choice of a function", tools + `,"tool_choice":{"type":"function","function":{"name":"f"}}`, ""},
		{"tool_choice of a tool that is not there", tools + `,"tool_choice":{"type":"function","function":{"name":"h"}}`, ""},
		{"tool_choice of a custom tool", tools + `,"tool_choice":{"type":"custom","custom":{"name":"f"}}`, ""},
		{"tool_choice of allowed tools", tools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[{"type":"function","function":{"name":"g"}}]}}`, ""},
		{"tool_choice of required allowed tools", tools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"required","tools":[{"type":"function","function":{"name":"g"}}]}}`, ""},
		{"tool_choice of no allowed tools", tools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[]}}`, ""},
		{"tool_choice required without tools", `"tool_choice":"required"`, ""},
		{"parallel_tool_calls true", tools + `,"parallel_tool_calls":true`, ""},
		{"parallel_tool_calls false", tools + `,"parallel_tool_calls":false`, ""},
		{"functions", `"functions":[{"name":"f","description":"Does it","parameters":{"type":"object"}}]`, ""},
		{"function_call of a function", `"functions":[{"name":"f"}],"function_call":{"name":"f"}`, ""},

		{"system message", "", `{"role":"system","content":"Be kind."},` + saysHi},
		{"developer message later on", "", saysHi + `,{"role":"developer","content":[{"type":"text","text":"Be kind."},{"type":"text","text":"Be brief."}]}`},
		{"system message alone", "", `{"role":"system","content":"Be kind."}`},
		{"messages of one speaker", "", saysHi + `,{"role":"user","content":[{"type":"text","text":"there"}]}`},
		{"assistant message at the end", "", saysHi + `,{"role":"assistant","content":"Hel"}`},
		{"assistant message that is a refusal", "", saysHi + `,{"role":"assistant","content":null,"refusal":"I cannot."},{"role":"assistant","content":[{"type":"refusal","refusal":"No."}]},` + saysHi},
		{"assistant message with audio", "", saysHi + `,{"role":"assistant","audio":{"id":"audio_1"}},` + saysHi},
		{"assistant message with annotations", "", saysHi + `,{"role":"assistant","content":"Hello","annotations":[{"type":"url_citation"}]},` + saysHi},
		{"assistant message of nothing", "", saysHi + `,{"role":"assistant","content":null},` + saysHi},
		{"name of a user", "", `{"role":"user","name":"ann","content":"Hi"}`},
		{"empty text", "", user(`{"type":"text","text":""},{"type":"text","text":"Hi"}`)},
		{"text of space", "", user(`{"type":"text","text":" \n"},{"type":"text","text":"Hi"}`)},
		{"text with escapes", "", user(`{"type":"text","text":"caf\u00e9 \ud83d\ude00 \"x\""}`)},

		{"image as data", "", user(`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo=","detail":"high"}}`)},
		{"image/jpg as data", "", user(`{"type":"image_url","image_url":{"url":"DATA:image\/jpg;base64,\/9j\/4AAQ"}}`)},
		{"GIF as data", "", user(`{"type":"image_url","image_url":{"url":"data:image/gif;base64,R0lGODlh"}}`)},
		{"TIFF as data", "", user(`{"type":"image_url","image_url":{"url":"data:image/tiff;base64,SUkqAA=="}}`)},
		{"image as data without base64", "", user(`{"type":"image_url","image_url":{"url":"data:image/png,%89PNG"}}`)},
		{"image on the web", "", user(`{"type":"image_url","image_url":{"url":"https://images.example/a/cat.JPG?size=1","detail":"auto"}}`)},
		{"image on the web without TLS", "", user(`{"type":"image_url","image_url":{"url":"http://images.example/cat"}}`)},
		{"image in a bucket", "", user(`{"type":"image_url","image_url":{"url":"gs://images/cat.png"}}`)},
		{"image of an unknown detail", "", user(`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo=","detail":"original"}}`)},
		{"sound", "", user(`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}`)},
		{"sound of an unknown format", "", user(`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"midi"}}`)},
		{"PDF beside text", "", user(`{"type":"file","file":{"filename":"a report.pdf","file_data":"data:application/pdf;base64,JVBERi0="}},{"type":"text","text":"Sum it up."}`)},
		{"PDF alone", "", user(`{"type":"file","file":{"file_data":"data:application/pdf;base64,JVBERi0="}}`)},
		{"plain text as a file", "", user(`{"type":"file","file":{"filename":"a.txt","file_data":"data:text/plain;base64,Y2Fmw6kgIngiCg=="}},{"type":"text","text":"Sum it up."}`)},
		{"CSV as a file", "", user(`{"type":"file","file":{"file_data":"data:text/csv;base64,YSxiCg=="}},{"type":"text","text":"Sum it up."}`)},
		{"file by its ID", "", user(`{"type":"file","file":{"file_id":"file-1"}}`)},
		{"part of an unknown type", "", user(`{"type":"video_url","video_url":{"url":"https://videos.example/a.mp4"}}`)},

		{"cache_control of a text", "", user(`{"type":"text","text":"Hi","cache_control":{"type":"ephemeral","ttl":"1h"}}`)},
		{"cache_control of an instruction", "", `{"role":"system","content":[{"type":"text","text":"Be kind.","cache_control":{"type":"ephemeral"}}]},` + saysHi},
		{"cache_control of an empty text", "", user(`{"type":"text","text":"","cache_control":{"type":"ephemeral"}},{"type":"text","text":"Hi"}`)},
		{"cache_control of the result of a tool", tools, saysHi + "," + callsF + `,{"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"a"},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}]}`},
		{"prompt_cache_breakpoint", "", user(`{"type":"text","text":"Hi","prompt_cache_breakpoint":{"mode":"explicit"}}`)},

		{"tool call and its result", tools, saysHi + "," + callsF + "," + answerF},
		{"tool calls without tools", "", saysHi + "," + callsF + "," + answerF},
		{"tool calls and a tool_choice of none", tools + `,"tool_choice":"none"`, saysHi + "," + callsF + "," + answerF},
		{
			"results in another order", tools, saysHi + `,{"role":"assistant","content":"Both.","tool_calls":[` +
				`{"id":"call_1","type":"function","function":{"name":"f","arguments":""}},` +
				`{"id":"call_2","type":"function","index":1,"function":{"name":"g","arguments":" {\"b\": [1, 2]} "}}]},` +
				`{"role":"tool","tool_call_id":"call_2","name":"g","content":"two"},{"role":"tool","tool_call_id":"call_1","content":[{"type":"text","text":"on"},{"type":"text","text":"e"}]},` + saysHi,
		},
		{"result of nothing", tools, saysHi + "," + callsF + `,{"role":"tool","tool_call_id":"call_1","content":""}`},
		{"result of an unknown call", tools, saysHi + "," + callsF + `,{"role":"tool","tool_call_id":"call_2","content":"x"}`},
		{"call with an ID of another provider", tools, saysHi + `,{"role":"assistant","tool_calls":[{"id":"functions.f:0","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"functions.f:0","content":"done"}`},
		{"call with an ID of Mistral", tools, saysHi + `,{"role":"assistant","tool_calls":[{"id":"D681PevKs","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"D681PevKs","content":"done"}`},
		{"call with an ID of the façade", tools, saysHi + `,{"role":"assistant","tool_calls":[{"id":"call_ruralz_7","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_ruralz_7","content":"done"}`},
		{"call with a thought signature", tools, saysHi + `,{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"},"extra_content":{"google":{"thought_signature":"CgYIARIAGgA="}}}]},` + answerF},
		{"call with arguments that are no object", tools, saysHi + `,{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"[1]"}}]},` + answerF},
		{"call of a custom tool", tools, saysHi + `,{"role":"assistant","tool_calls":[{"id":"call_1","type":"custom","custom":{"name":"f","input":"x"}}]},` + answerF},
		{"call of a function and its result", `"functions":[{"name":"f"}]`, saysHi + `,{"role":"assistant","content":null,"function_call":{"name":"f","arguments":"{}"}},{"role":"function","name":"f","content":"done"}`},
	}
}

// cellBody returns the request of a cell.
func (c cell) body() string {
	messages := c.messages
	if messages == "" {
		messages = saysHi
	}
	body := `{"model":"assistant","messages":[` + messages + `]`
	if c.fields != "" {
		body += "," + c.fields
	}
	return body + "}"
}

// TestTranslationMatrix sends every feature of Chat Completions to every
// dialect. The golden file has what each adds at the provider to the plain
// request, or to the one that offers tools where it does that too. So nothing
// is where nothing changes: a field that makes no difference to the answer,
// and is left out. What a dialect cannot express is refused with the field
// that it is about.
func TestTranslationMatrix(t *testing.T) {
	// The bodies that the provider gets for the request of f.
	bodies := func(f cell) map[v1alpha1.AIDialect][]byte {
		out := map[v1alpha1.AIDialect][]byte{}
		for _, to := range targets() {
			_, c, err := facadeCall("/v1/chat/completions", f.body(), to, nil)
			if err != nil {
				t.Fatal(err)
			}
			out[to.dialect] = c.Body
		}
		return out
	}
	plain, offering := bodies(cell{}), bodies(cell{fields: tools})
	var out strings.Builder
	for _, to := range targets() {
		fmt.Fprintf(&out, "%-10s %s\n", to.dialect, plain[to.dialect])
	}
	for _, f := range cells() {
		over, note := plain, ""
		if strings.HasPrefix(f.fields, tools) && f.name != "tools" {
			over, note = offering, ", beside tools"
		}
		fmt.Fprintf(&out, "\n%s%s\n", f.name, note)
		for _, to := range targets() {
			_, c, err := facadeCall("/v1/chat/completions", f.body(), to, nil)
			said := ""
			var refusal *Refusal
			switch {
			case errors.As(err, &refusal):
				said = err.Error()
			case err != nil:
				t.Fatalf("%s, %s: %v", f.name, to.dialect, err)
			default:
				if !strictJSON(string(c.Body)) {
					t.Errorf("%s, %s: no strict JSON: %s", f.name, to.dialect, c.Body)
				}
				said = changes(t, over[to.dialect], c.Body)
				if c.DroppedMarkers > 0 {
					said += fmt.Sprintf("\n             %d markers dropped", c.DroppedMarkers)
				}
			}
			fmt.Fprintf(&out, "  %-10s %s\n", to.dialect, said)
		}
	}
	golden(t, []byte(out.String()), "facade", "matrix.txt")
}

// TestStoredInput sends what names a file elsewhere, or could, to every
// dialect. The golden file has the part that each provider gets, and what the
// Node takes the client's for, which config.allow of a guardrail goes by.
func TestStoredInput(t *testing.T) {
	part := func(body []byte) []byte {
		x, err := jsonval.NewIndex(body, jsonval.IndexOptions{})
		if err != nil {
			t.Fatal(err)
		}
		first := func(p jsonval.Pos) jsonval.Pos {
			for _, v := range x.Elements(p) {
				return v
			}
			return jsonval.NoPos
		}
		if list := x.Get(0, "contents"); list != jsonval.NoPos {
			return x.Raw(first(x.Get(first(list), "parts")))
		}
		return x.Raw(first(x.Get(first(x.Get(0, "messages")), "content")))
	}
	var out strings.Builder
	for _, f := range stored() {
		r, _, err := facadeCall("/v1/chat/completions", f.body(), targets()[0], nil)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&out, "%s: %s\n", f.name, strings.Join(slices.Sorted(maps.Keys(classes(r))), ", "))
		for _, to := range targets() {
			_, c, err := facadeCall("/v1/chat/completions", f.body(), to, nil)
			var refusal *Refusal
			switch {
			case errors.As(err, &refusal):
				fmt.Fprintf(&out, "  %-10s %v\n", to.dialect, err)
			case err != nil:
				t.Fatal(err)
			default:
				fmt.Fprintf(&out, "  %-10s %s\n", to.dialect, part(c.Body))
			}
		}
		out.WriteByte('\n')
	}
	golden(t, []byte(out.String()), "facade", "stored.txt")
}

// TestTranslationOfEmbeddings sends embeddings requests to every dialect.
func TestTranslationOfEmbeddings(t *testing.T) {
	var out strings.Builder
	for _, f := range vectorCells() {
		if strings.Contains(f.name, "long") {
			continue
		}
		fmt.Fprintf(&out, "%s\n", f.name)
		for _, to := range targets() {
			_, c, err := facadeCall("/v1/embeddings", f.vectors(), to, nil)
			var refusal *Refusal
			if errors.As(err, &refusal) {
				fmt.Fprintf(&out, "  %-10s %v\n", to.dialect, err)
				continue
			} else if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&out, "  %-10s %s %s\n", to.dialect, c.Path, c.Body)
		}
		out.WriteByte('\n')
	}
	golden(t, []byte(out.String()), "facade", "embeddings.txt")
}

// TestDroppedFieldsSayNothing: the plain request and one with the fields that
// change no answer make one body, down to the byte.
func TestDroppedFieldsSayNothing(t *testing.T) {
	const (
		both    = `"user":"u","safety_identifier":"s","store":true,"service_tier":"flex","prompt_cache_options":{"mode":"explicit"},"prompt_cache_retention":"24h",`
		dropped = both + `"prediction":{"type":"content","content":"x"},"verbosity":"medium","logit_bias":{},"modalities":["text"]`
		said    = both + `"max_tool_calls":3,"truncation":"disabled","background":false,"background_options":{"completion_window":"soonest"},` +
			`"text":{"format":{"type":"text"},"verbosity":"medium"},"reasoning":{"context":"auto","mode":"standard"},"context_management":[],` +
			`"image":{"context_compression":"auto"},"access_programs":{"cyber":"standard"},"top_logprobs":3,` +
			`"include":["web_search_call.results","message.input_image.image_url"]`
	)
	for path, bodies := range map[string][2]string{
		"/v1/chat/completions": {cell{}.body(), cell{fields: dropped}.body()},
		"/v1/responses":        {wish{}.body(), wish{fields: said}.body()},
	} {
		for _, to := range targets()[1:] {
			plain, err := facadeCallOf(path, bodies[0], to, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := facadeCallOf(path, bodies[1], to, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Body, plain.Body) {
				t.Errorf("%s, %s: %s, want %s", to.dialect, path, got.Body, plain.Body)
			}
		}
	}
}

// TestFilesOfGeminiHaveOneRule: the façade sends Gemini the URLs of an image
// that its native surface takes for the open web, and no other, however one is
// written. Any other may name a file that is stored with the account.
func TestFilesOfGeminiHaveOneRule(t *testing.T) {
	gemini := targets()[2]
	open := 0
	for _, c := range stored() {
		_, rest, ok := strings.Cut(c.messages, `"image_url":{"url":`)
		if !ok {
			continue
		}
		link := strings.TrimSuffix(rest, "}}]}")
		body := `{"contents":[{"parts":[{"fileData":{"fileUri":` + link + `}}]}]}`
		native, err := Decode(gemini.dialect, Input{Method: "POST", Path: "/v1beta/models/m:generateContent", Body: []byte(body)}, Options{})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, _, err = facadeCall("/v1/chat/completions", c.body(), gemini, nil)
		if passes := len(native.StoredIDs) == 0; passes != (err == nil) {
			t.Errorf("%s: %d stored IDs on the native surface, and the façade says %v", c.name, len(native.StoredIDs), err)
		} else if passes {
			open++
		}
		if want := strings.HasPrefix(c.name, "image at"); want != (err == nil) && !strings.HasSuffix(c.name, "with a zone") {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	if open != 3 {
		t.Errorf("%d URLs are open, want 3", open)
	}
}

// TestOpenWeb: a URL is one of the open web only where every reader finds the
// same host in it, and that is none of the Gemini API.
func TestOpenWeb(t *testing.T) {
	for _, c := range []struct {
		name, url string
		open      bool
	}{
		{"plain", `https://images.example/a.png`, true},
		{"no path", `http://images.example`, true},
		{"space around it", ` \n\thttps://images.example/a.png\r\n`, true},
		{"escapes", `\u0068ttps:\/\/images.example\/a.png`, true},
		{"query and fragment", `https://images.example?a=b#c`, true},
		{"port", `https://images.example:8443/`, true},
		{"IPv6 address with a port", `https://[2001:db8::7]:8443/`, true},
		{"the name of the API in the path", `https://images.example/generativelanguage`, true},
		{"nothing", ``, false},
		{"no scheme", `images.example/a.png`, false},
		{"no host", `https:///a.png`, false},
		{"another scheme", `gs://bucket/a.png`, false},
		{"scheme alone", `https:images.example`, false},
		{"port that is none", `https://images.example:80a/`, false},
		{"address without an end", `https://[2001:db8::7/`, false},
		{"host of the API", `https://generativelanguage.googleapis.com/v1beta/files/a`, false},
		{"regional host of the API", `https://us-generativelanguage.googleapis.com/v1beta/files/a`, false},
		{"tab in the host", `https://images\t.example/a.png`, false},
		{"tab in the path", `https://images.example/a\tb.png`, false},
		{"line break in the path", `https://images.example/a\nb.png`, false},
		{"other control characters", `https://images.example/a\u0000.png`, false},
		{"delete", "https://images.example/a\x7f.png", false},
		{"space in the host", `https://images .example/a.png`, false},
		{"backslash", `https://images.example\\@generativelanguage.googleapis.com/a`, false},
		{"user info", `https://a@images.example/a.png`, false},
		{"underscore", `https://my_images.example/a.png`, false},
		{"letters of another alphabet", `https://bilder.exämple/a.png`, false},
		{"longest authority that is read", `https://` + strings.Repeat("a", urlHead-9) + `/a.png`, true},
		{"authority without an end in sight", `https://` + strings.Repeat("a", urlHead-8) + `/a.png`, false},
	} {
		if got := openWeb([]byte(c.url), geminiHost); got != c.open {
			t.Errorf("%s: openWeb(%.60s) = %v, want %v", c.name, c.url, got, c.open)
		}
	}
}

// TestCallHasOneResult: a second result of a call is refused by every dialect
// that repeats something of the call beside a result, or keeps results apart
// by the calls. An ID that comes again in a later turn is one of a new call.
func TestCallHasOneResult(t *testing.T) {
	const (
		old    = `{"role":"assistant","function_call":{"name":"f","arguments":"{}"}}`
		result = `{"role":"function","name":"f","content":"done"}`
		twice  = "answers a call that has a result before it"
		none   = "names no call before it that it answers"
	)
	refuses := func(name, path, body, field, reason string) {
		for _, to := range targets()[1:] {
			_, err := facadeCallOf(path, body, to, nil)
			var refusal *Refusal
			switch {
			case field == "":
				if err != nil {
					t.Errorf("%s, %s: %v", name, to.dialect, err)
				}
			case !errors.As(err, &refusal) || refusal.Field != field || refusal.Reason != reason:
				t.Errorf("%s, %s: %v, want %s %s", name, to.dialect, err, field, reason)
			}
		}
	}
	for name, c := range map[string]struct{ messages, field, reason string }{
		"by ID":                   {callsF + "," + answerF + "," + answerF, "messages[3]", twice},
		"by ID, much later":       {callsF + "," + answerF + "," + saysHi + "," + answerF, "messages[4]", twice},
		"without an ID":           {old + "," + result + "," + result, "messages[3]", twice},
		"without a call":          {answerF, "messages[1]", none},
		"before its call":         {answerF + "," + callsF, "messages[1]", none},
		"by an ID of nothing":     {callsF + `,{"role":"tool","content":"done"}`, "messages[2]", none},
		"without an ID, by ID":    {old + "," + answerF, "messages[2]", none},
		"of a call in a new turn": {callsF + "," + answerF + "," + callsF + "," + answerF, "", ""},
		"of an old call again":    {old + "," + result + "," + old + "," + result, "", ""},
	} {
		refuses(name, "/v1/chat/completions", cell{fields: tools, messages: saysHi + "," + c.messages}.body(), c.field, c.reason)
	}
	for name, c := range map[string]struct{ items, field, reason string }{
		"twice":            {itemCall + "," + itemDone + "," + itemDone, "input[3]", twice},
		"twice, later on":  {itemCall + "," + itemDone + "," + userHi + "," + itemDone, "input[4]", twice},
		"without a call":   {itemDone, "input[1]", none},
		"before its call":  {itemDone + "," + itemCall, "input[1]", none},
		"of a second call": {itemCall + "," + itemDone + "," + itemCall + "," + itemDone, "", ""},
	} {
		refuses(name, "/v1/responses", wish{fields: twoTools, input: userHi + "," + c.items}.body(), c.field, c.reason)
	}
}

// TestCallLimits: Call keeps to the memory that its caller has reserved for the
// body, and says so with an error that is no Refusal. The client's own body
// takes none of it.
func TestCallLimits(t *testing.T) {
	const path = "/v1/chat/completions"
	tooLarge := func(name string, err error, limit int64) {
		t.Helper()
		var refusal *Refusal
		var size *SizeError
		if !errors.Is(err, jsonval.ErrTooLarge) || errors.As(err, &refusal) || !errors.As(err, &size) || size.Limit != limit {
			t.Errorf("%s: %v", name, err)
		}
	}
	limited := func(limit int64) func(*Attempt) { return func(a *Attempt) { a.MaxBody = limit } }
	for _, to := range targets()[1:] {
		for _, c := range []struct{ path, body string }{
			{path, cell{fields: tools}.body()},
			{"/v1/responses", wish{fields: twoTools}.body()},
			{"/v1/embeddings", `{"model":"assistant","input":["a","b"]}`},
		} {
			_, free, err := facadeCall(c.path, c.body, to, nil)
			if err != nil {
				if c.path == path || embeds(to.dialect) == nil {
					t.Errorf("%s: %v", to.dialect, err)
				}
				continue
			}
			// What the answer repeats of a Responses request is under the same limit.
			size := int64(max(len(free.Body), len(free.Echo)))
			call, err := facadeCallOf(c.path, c.body, to, limited(size))
			if err != nil || !bytes.Equal(call.Body, free.Body) {
				t.Errorf("%s: a body of its limit: %v", to.dialect, err)
			}
			for _, limit := range []int64{1, size - 1} {
				call, err = facadeCallOf(c.path, c.body, to, limited(limit))
				if tooLarge(string(to.dialect), err, limit); call != nil {
					t.Errorf("%s: with an error comes the call %+v", to.dialect, call)
				}
			}
		}
	}

	body := cell{}.body()
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: path, Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	a := Attempt{Provider: &v1alpha1.AIProviderSpec{}, Model: "assistant", MaxBody: 1}
	if c, err := r.Call(nil, a); err != nil || string(c.Body) != body {
		t.Errorf("the client's own body: %v", err)
	}
	a.Model, a.MaxBody = "gpt-5.6-longer", int64(len(body)+len("gpt-5.6-longer")-len("assistant"))
	if c, err := r.Call(nil, a); err != nil || int64(len(c.Body)) != a.MaxBody {
		t.Errorf("an edited body of its limit: %v", err)
	}
	a.MaxBody--
	_, err = r.Call(nil, a)
	tooLarge("an edited body", err, a.MaxBody)
}
