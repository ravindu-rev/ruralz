// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package dialect

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// attempt returns an attempt that makes every edit there is in r.
func attempt(r *Request) Attempt {
	limit := int64(1000)
	a := Attempt{
		Provider: &v1alpha1.AIProviderSpec{AllowedBetas: []string{"context-1m-2025-08-07"}},
		Model:    "vendor/model-1", OutputCap: &limit,
		PromptCacheKey: strings.Repeat("K", 43), DisablePromptCache: true,
		StoredIDs: []string{},
	}
	if r.API == APIInvoke {
		a.Model = claudeModel
	}
	for _, id := range r.StoredIDs {
		a.StoredIDs = append(a.StoredIDs, "own-"+id.ID)
	}
	return a
}

// TestEditFixtures makes every edit at once in a request with every field.
// The golden files show that nothing else changes: spacing, escapes, the
// order of members and everything the Node does not know stay as they are.
func TestEditFixtures(t *testing.T) {
	for _, f := range fixtures() {
		if f.facade {
			continue
		}
		t.Run(f.name, func(t *testing.T) {
			r, err := f.decode(f.body(t))
			if err != nil {
				t.Fatal(err)
			}
			c, err := r.Call(http.Header{}, attempt(r))
			if err != nil {
				t.Fatal(err)
			}
			if !strictJSON(string(c.Body)) {
				t.Errorf("the edited body is no strict JSON: %s", c.Body)
			}
			golden(t, c.Body, "requests", f.name+".edited.json")
		})
	}
}

// TestRedactFixtures redacts one word wherever a detector sees it, in
// strings, member names, arguments in a string and tool results.
func TestRedactFixtures(t *testing.T) {
	for _, f := range fixtures() {
		t.Run(f.name, func(t *testing.T) {
			body := f.body(t)
			r, err := f.decode(body)
			if err != nil {
				t.Fatal(err)
			}
			var rs []Replacement
			for i, text := range r.Texts {
				s := r.TextBytes(nil, text)
				for _, word := range []string{"Oslo", "city", "fox", "files"} {
					if at := bytes.Index(s, []byte(word)); at >= 0 {
						rs = append(rs, Replacement{Text: i, From: at, To: at + len(word), With: "<" + strings.Repeat("*", len(word)) + ">"})
						break
					}
				}
			}
			out, err := r.Redact(rs, 0)
			if err != nil {
				t.Fatal(err)
			}
			golden(t, out, "requests", f.name+".redacted.json")
			if len(rs) == 0 && &out[0] != &body[0] {
				t.Error("a body without a match is copied")
			}
		})
	}
}

// TestUneditedBodyIsTheSame: a request that needs no edit goes out as the
// very bytes that came in, so a Prompt Cache prefix survives.
func TestUneditedBodyIsTheSame(t *testing.T) {
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		limit   int64
	}{
		{"Chat Completions", v1alpha1.AIDialectOpenAI, chatPath, " {\"max_completion_tokens\" : 5,\r\n\t\"model\":\"m\", \"stream\":true,\"stream_options\":{\"include_usage\":true}, \"new\": 1.50e+1}\n", 5},
		{"Mistral", v1alpha1.AIDialectMistral, chatPath, `{"model":"\u006d","max_tokens":5,"stream":true}`, 5},
		{"Responses", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","max_output_tokens":5,"input":"caf\u00e9"}`, 5},
		{"Anthropic Messages", v1alpha1.AIDialectAnthropic, messagesPath, `{"max_tokens":5,"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral"}}]}]}`, 5},
		{"Gemini", v1alpha1.AIDialectGemini, geminiPath, `{"model":"models/m","generation_config":{"max_output_tokens":5}}`, 5},
		{"Bedrock Converse", v1alpha1.AIDialectBedrock, conversePath, `{"inferenceConfig":{"maxTokens":5},"additionalModelRequestFields":{"anthropic_beta":["b"]}}`, 5},
		{"Ollama", v1alpha1.AIDialectOllama, ollamaPath, `{"model":"m","options":{"num_predict":5}}`, 5},
		{"embeddings", v1alpha1.AIDialectOpenAI, embedPath, `{"input":"x","model":"m"}`, 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := []byte(c.body)
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: body}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			call, err := r.Call(nil, Attempt{Provider: &v1alpha1.AIProviderSpec{AllowedBetas: []string{"b"}}, Model: "m", OutputCap: &c.limit})
			if err != nil {
				t.Fatal(err)
			}
			if &call.Body[0] != &body[0] || len(call.Body) != len(body) {
				t.Errorf("the body is\n%s, want the bytes of\n%s", call.Body, body)
			}
			if string(body) != c.body {
				t.Errorf("the client's body changed to %s", body)
			}
		})
	}
}

// TestEdits makes one edit at a time.
func TestEdits(t *testing.T) {
	limit := func(v int64) *int64 { return &v }
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		path    string
		body    string
		attempt Attempt
		want    string
	}{
		// The model, in the form the client used.
		{"model", v1alpha1.AIDialectOpenAI, chatPath, `{ "model" : "m" }`, Attempt{Model: "a\"b"}, `{ "model" : "a\"b" }`},
		{"model of a Gemini body", v1alpha1.AIDialectGemini, geminiPath, `{"model":"models/m"}`, Attempt{Model: "n"}, `{"model":"models/n"}`},
		{"bare model of a Gemini body", v1alpha1.AIDialectGemini, geminiPath, `{"model":"m"}`, Attempt{Model: "n"}, `{"model":"n"}`},

		// The cap goes into the field of the API and every other one goes.
		{"cap added", v1alpha1.AIDialectOpenAI, chatPath, "{\"model\":\"m\"\n}", Attempt{Model: "m", OutputCap: limit(9)}, "{\"model\":\"m\",\"max_completion_tokens\":9\n}"},
		{"cap lowered", v1alpha1.AIDialectOpenAI, chatPath, `{"max_completion_tokens": 90, "model":"m"}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"max_completion_tokens": 9, "model":"m"}`},
		{"cap renamed", v1alpha1.AIDialectOpenAI, chatPath, `{"max_tokens" : 9, "model":"m"}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"max_completion_tokens" : 9, "model":"m"}`},
		{"cap renamed for mistral", v1alpha1.AIDialectMistral, chatPath, `{"model":"m","max_completion_tokens":10}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"model":"m","max_tokens":9}`},
		{"other cap removed", v1alpha1.AIDialectOpenAI, chatPath, `{"max_tokens":10 , "model":"m","max_completion_tokens":9}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"model":"m","max_completion_tokens":9}`},
		{"other cap removed at the end", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","max_completion_tokens":9 , "max_tokens":10}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"model":"m","max_completion_tokens":9 }`},
		{"null cap", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","max_completion_tokens":null}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"model":"m","max_completion_tokens":9}`},
		{"real cap written as an integer", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","max_tokens":9.0}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"model":"m","max_tokens":9}`},
		{"no cap to write", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","max_tokens":9.0}`, Attempt{Model: "m"}, `{"model":"m","max_tokens":9.0}`},
		{"cap in a new object", v1alpha1.AIDialectGemini, geminiPath, `{"contents":[]}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"contents":[],"generationConfig":{"maxOutputTokens":9}}`},
		{"cap in an empty body", v1alpha1.AIDialectGemini, geminiPath, ` { } `, Attempt{Model: "m", OutputCap: limit(9)}, ` {"generationConfig":{"maxOutputTokens":9} } `},
		{"cap in an empty object", v1alpha1.AIDialectGemini, geminiPath, `{"generation_config":{}}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"generation_config":{"maxOutputTokens":9}}`},
		{"cap in the place of null", v1alpha1.AIDialectBedrock, conversePath, `{"inferenceConfig":null}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"inferenceConfig":{"maxTokens":9}}`},
		{"cap under its snake_case name", v1alpha1.AIDialectGemini, geminiPath, `{"generationConfig":{"max_output_tokens":"10"}}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"generationConfig":{"max_output_tokens":9}}`},
		{"caps of a Bedrock model", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"max_tokens":10,"top_k":1,"textGenerationConfig":{"maxTokenCount":10}}}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"additionalModelRequestFields":{"top_k":1,"textGenerationConfig":{}},"inferenceConfig":{"maxTokens":9}}`},
		{"unlimited Ollama", v1alpha1.AIDialectOllama, ollamaPath, `{"model":"m","options":{"num_predict":-1,"seed":1}}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"model":"m","options":{"num_predict":9,"seed":1}}`},
		{"no cap for embeddings", v1alpha1.AIDialectOpenAI, embedPath, `{"model":"m","input":"x"}`, Attempt{Model: "m", OutputCap: limit(9)}, `{"model":"m","input":"x"}`},

		// include_usage goes into a streamed Chat Completions request of openai.
		{"usage chunk", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","stream":true}`, Attempt{Model: "m"}, `{"model":"m","stream":true,"stream_options":{"include_usage":true}}`},
		{"usage chunk beside another option", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","stream":true,"stream_options":{"include_obfuscation":false}}`, Attempt{Model: "m"}, `{"model":"m","stream":true,"stream_options":{"include_obfuscation":false,"include_usage":true}}`},
		{"usage chunk turned on", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","stream":true,"stream_options":{"include_usage":false}}`, Attempt{Model: "m"}, `{"model":"m","stream":true,"stream_options":{"include_usage":true}}`},
		{"no usage chunk without a stream", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m"}`, Attempt{Model: "m"}, `{"model":"m"}`},
		{"no usage chunk to ask mistral for", v1alpha1.AIDialectMistral, chatPath, `{"model":"m","stream":true}`, Attempt{Model: "m"}, `{"model":"m","stream":true}`},

		// The prompt cache key of openai and mistral.
		{"cache key added", v1alpha1.AIDialectMistral, chatPath, `{"model":"m"}`, Attempt{Model: "m", PromptCacheKey: "k"}, `{"model":"m","prompt_cache_key":"k"}`},
		{"cache key replaced", v1alpha1.AIDialectOpenAI, responsesPath, `{"prompt_cache_key":"mine","model":"m"}`, Attempt{Model: "m", PromptCacheKey: "k"}, `{"prompt_cache_key":"k","model":"m"}`},
		{"cache key left", v1alpha1.AIDialectOpenAI, responsesPath, `{"prompt_cache_key":"mine","model":"m"}`, Attempt{Model: "m"}, `{"prompt_cache_key":"mine","model":"m"}`},
		{"no cache key for embeddings", v1alpha1.AIDialectOpenAI, embedPath, `{"model":"m"}`, Attempt{Model: "m", PromptCacheKey: "k"}, `{"model":"m"}`},
		{"no cache key elsewhere", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m"}`, Attempt{Model: "m", PromptCacheKey: "k"}, `{"model":"m"}`},

		// Stored IDs, in their order.
		{"stored IDs", v1alpha1.AIDialectOpenAI, responsesPath, `{"model":"m","previous_response_id":"~a","input":[{"type":"item_reference","id":"~b"}]}`, Attempt{Model: "m", StoredIDs: []string{"resp_1", "msg_1"}}, `{"model":"m","previous_response_id":"resp_1","input":[{"type":"item_reference","id":"msg_1"}]}`},

		// Explicit Prompt Cache markers.
		{"markers left", v1alpha1.AIDialectAnthropic, messagesPath, `{"model":"m","cache_control":{"type":"ephemeral"}}`, Attempt{Model: "m"}, `{"model":"m","cache_control":{"type":"ephemeral"}}`},
		{"markers of Anthropic", v1alpha1.AIDialectAnthropic, messagesPath, `{"cache_control":{"type":"ephemeral"},"model":"m","system":[{"type":"text", "cache_control":{"type":"ephemeral"}, "text":"x"}]}`, Attempt{Model: "m", DisablePromptCache: true}, `{"model":"m","system":[{"type":"text", "text":"x"}]}`},
		{"markers of Bedrock", v1alpha1.AIDialectBedrock, conversePath, `{"system":[{"cachePoint":{"type":"default"}}],"messages":[{"role":"user","content":[{"text":"x"}, {"cachePoint":{"type":"default"}}]}],"toolConfig":{"tools":[{"cachePoint":{"type":"default"}},{"toolSpec":{"name":"f"}}]}}`, Attempt{Model: "m", DisablePromptCache: true}, `{"system":[],"messages":[{"role":"user","content":[{"text":"x"}]}],"toolConfig":{"tools":[{"toolSpec":{"name":"f"}}]}}`},
		{"markers of openai", v1alpha1.AIDialectOpenAI, chatPath, `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x","prompt_cache_breakpoint":{"mode":"explicit"}}]}]}`, Attempt{Model: "m", DisablePromptCache: true}, `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`},

		// The betas in a Bedrock body, of which the operator allows one.
		{"betas", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"anthropic_beta":["x", "allowed", "y"]}}`, Attempt{Model: "m"}, `{"additionalModelRequestFields":{"anthropic_beta":["allowed"]}}`},
		{"no beta left", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"anthropic_beta":["x","y"], "top_k":1}}`, Attempt{Model: "m"}, `{"additionalModelRequestFields":{"top_k":1}}`},
		{"one beta as a string", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"anthropic_beta":"x"}}`, Attempt{Model: "m"}, `{"additionalModelRequestFields":{}}`},
		{"beta allowed", v1alpha1.AIDialectBedrock, conversePath, `{"additionalModelRequestFields":{"anthropic_beta":"allowed"}}`, Attempt{Model: "m"}, `{"additionalModelRequestFields":{"anthropic_beta":"allowed"}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Decode(c.dialect, Input{Method: "POST", Path: c.path, Body: []byte(c.body)}, Options{})
			if err != nil {
				t.Fatal(err)
			}
			c.attempt.Provider = &v1alpha1.AIProviderSpec{AllowedBetas: []string{"allowed"}}
			call, err := r.Call(nil, c.attempt)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(call.Body); got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

// TestCallRefusesOtherStoredIDs: an attempt with IDs of another request is a
// mistake of the caller, and no ID goes into the wrong place.
func TestCallRefusesOtherStoredIDs(t *testing.T) {
	r, err := Decode(v1alpha1.AIDialectOpenAI, Input{Method: "POST", Path: responsesPath, Body: []byte(`{"model":"m","previous_response_id":"a"}`)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Call(nil, Attempt{Provider: &v1alpha1.AIProviderSpec{}, Model: "m", StoredIDs: []string{"a", "b"}}); !errors.Is(err, errStoredIDs) {
		t.Errorf("got %v, want %v", err, errStoredIDs)
	}
}

// TestApplyEdits: what is inside something taken out goes with it, and two
// edits that contradict each other are an error, never a body edited in
// part.
func TestApplyEdits(t *testing.T) {
	const body = "0123456789"
	for _, c := range []struct {
		name  string
		edits []edit
		want  string
	}{
		{"none", nil, body},
		{"one that changes nothing", []edit{{2, 4, []byte("23")}}, body},
		{"in any order", []edit{{8, 9, []byte("b")}, {1, 2, []byte("a")}}, "0a234567b9"},
		{"neighbors", []edit{{2, 4, []byte("a")}, {4, 6, []byte("b")}}, "01ab6789"},
		{"one inside another", []edit{{4, 5, []byte("a")}, {2, 8, nil}}, "0189"},
		{"one inside another from its start", []edit{{2, 4, []byte("a")}, {2, 8, []byte("b")}}, "01b89"},
		{"one inside another at its end", []edit{{6, 8, []byte("a")}, {2, 8, []byte("b")}}, "01b89"},
		{"three deep", []edit{{4, 5, []byte("a")}, {3, 6, []byte("b")}, {2, 8, []byte("c")}}, "01c89"},
		{"the same twice", []edit{{2, 4, []byte("a")}, {2, 4, []byte("a")}}, "01a456789"},
		{"an insertion before a change", []edit{{2, 4, []byte("a")}, {2, 2, []byte("b")}}, "01ba456789"},
		{"an insertion after a change", []edit{{2, 4, []byte("a")}, {4, 4, []byte("b")}}, "01ab456789"},
		{"an insertion inside a change", []edit{{2, 6, []byte("a")}, {4, 4, []byte("b")}}, "01a6789"},
		{"at both ends", []edit{{0, 0, []byte("a")}, {10, 10, []byte("b")}}, "a0123456789b"},
		{"everything", []edit{{0, 10, nil}}, ""},
		{"two that overlap", []edit{{2, 5, []byte("a")}, {4, 8, []byte("b")}}, ""},
		{"two ways for one place", []edit{{2, 4, []byte("a")}, {2, 4, []byte("b")}}, ""},
		{"two insertions in one place", []edit{{2, 2, []byte("a")}, {2, 2, []byte("b")}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err := applyEdits([]byte(body), c.edits, 0, nil)
			if c.want == "" && c.name != "everything" {
				if !errors.Is(err, errOverlap) || out != nil {
					t.Errorf("got %q, %v, want %v", out, err, errOverlap)
				}
				return
			}
			if err != nil || string(out) != c.want {
				t.Errorf("got %q, %v, want %q", out, err, c.want)
			}
		})
	}
}

// TestEditLists takes members out of an object and adds others, with every
// subset of them and at each place, and out of lists inside of what goes
// itself: no comma is left over and none is missing.
func TestEditLists(t *testing.T) {
	const body = "{ \"a\" : 1 ,\n\"b\":[2 , 3], \"c\":{ \"d\":4 } }"
	x := Content{Body: []byte(body)}
	at := func(s string) Span {
		i := strings.Index(body, s)
		return Span{i, i + len(s)}
	}
	members := []Span{at(`"a" : 1`), at(`"b":[2 , 3]`), at(`"c":{ "d":4 }`)}
	top := list{span: Span{0, len(body)}, n: 3}
	for set := range 1 << 3 {
		for _, adds := range []int{0, 1, 2} {
			e := newEditor(x.Body, top, 0, 0)
			want := []string{}
			for i, m := range members {
				if set>>i&1 != 0 {
					// Twice, as two markers of one block would.
					e.remove(slot{m, 0})
					e.remove(slot{m, 0})
				} else {
					want = append(want, string(x.Raw(m)))
				}
			}
			// The lists inside b and c lose everything as well.
			for _, s := range []string{"2", "3"} {
				e.remove(slot{at(s), at("[2 , 3]").Start})
			}
			e.remove(slot{at(`"d":4`), at(`{ "d":4 }`).Start})
			for i := range adds {
				m := []byte(`"new` + string(rune('0'+i)) + `":0`)
				e.add(top, m)
				want = append(want, string(m))
			}
			out, err := e.bytes(0, nil)
			if err != nil || !strictJSON(string(out)) {
				t.Fatalf("without %03b and with %d more: %s, %v", set, adds, out, err)
			}
			tight := strings.NewReplacer(" ", "", "\n", "")
			emptied := strings.NewReplacer("[2,3]", "[]", `{"d":4}`, "{}")
			got, flat := tight.Replace(string(out)), "{"+emptied.Replace(tight.Replace(strings.Join(want, ",")))+"}"
			if got != flat {
				t.Errorf("without %03b and with %d more:\ngot  %s\nwant %s", set, adds, got, flat)
			}
		}
	}
}

// TestEditInsideAMarker: what sits inside a marker goes with it, whatever
// else would have changed it.
func TestEditInsideAMarker(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x","cache_control":{"type":"ephemeral","note":"a secret"}}]}]}`
	r, err := Decode(v1alpha1.AIDialectAnthropic, Input{Method: "POST", Path: messagesPath, Body: []byte(body)}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(r.Texts, func(text Text) bool { return string(r.TextBytes(nil, text)) == "a secret" })
	edits, _, err := r.redactions([]Replacement{{Text: i, From: 2, To: 8, With: "***"}}, new(budget))
	if err != nil {
		t.Fatal(err)
	}
	e := newEditor(r.Body, r.top, 0, 0)
	e.edits = append(e.edits, edits...)
	if err = r.edit(e, Attempt{Provider: &v1alpha1.AIProviderSpec{}, Model: "m", DisablePromptCache: true}); err != nil {
		t.Fatal(err)
	}
	out, err := e.bytes(0, nil)
	if want := `{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"x"}]}]}`; err != nil || string(out) != want {
		t.Errorf("got %s, %v, want %s", out, err, want)
	}
}

// TestCapOutput: C is the smaller of the client's cap and the Gateway's.
func TestCapOutput(t *testing.T) {
	five, nine := int64(5), int64(9)
	for _, c := range []struct {
		name                string
		client, limit, want *int64
	}{
		{"neither", nil, nil, nil},
		{"the client's alone", &five, nil, &five},
		{"the limit alone", nil, &five, &five},
		{"a smaller one of the client", &five, &nine, &five},
		{"a larger one of the client", &nine, &five, &five},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := (&Request{OutputCap: c.client}).CapOutput(c.limit)
			if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// TestCall: the method, the path, the query and the header of the call.
func TestCall(t *testing.T) {
	header := http.Header{
		"Content-Type": {"application/json"}, "Accept": {"text/event-stream"}, "Anthropic-Version": {"2026-10-21"},
		"Anthropic-Beta": {"one, two", "three,one"}, "Openai-Beta": {"four"},
		"Authorization": {"Bearer x"}, "X-Api-Key": {"x"}, "Openai-Organization": {"org"}, "Openai-Project": {"p"},
		"X-Goog-User-Project": {"p"}, "Anthropic-Workspace-Id": {"w"}, "Cookie": {"a=b"}, "Content-Length": {"2"},
	}
	kept := http.Header{
		"Content-Type": {"application/json"}, "Accept": {"text/event-stream"}, "Anthropic-Version": {"2026-10-21"},
		"Anthropic-Beta": {"one,three"},
	}
	longest := strings.Repeat("a", 256)
	for _, c := range []struct {
		name                           string
		dialect                        v1alpha1.AIDialect
		method, path, query            string
		wantMethod, wantPath, wantAsks string
	}{
		{"Chat Completions", v1alpha1.AIDialectOpenAI, "POST", chatPath, "", "POST", chatPath, ""},
		{"embeddings", v1alpha1.AIDialectOpenAI, "POST", embedPath, "", "POST", embedPath, ""},
		{"models of openai", v1alpha1.AIDialectOpenAI, "GET", "/v1/models", "", "GET", "/v1/models", ""},
		{"a page of the models of openai", v1alpha1.AIDialectOpenAI, "GET", "/v1/models", "order=asc&limit=5&after=ft%3Agpt", "GET", "/v1/models", "order=asc&limit=5&after=ft%3Agpt"},
		{"Responses", v1alpha1.AIDialectOpenAI, "POST", responsesPath, "", "POST", responsesPath, ""},
		{"Anthropic Messages", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "", "POST", messagesPath, ""},
		{"a beta call of Anthropic Messages", v1alpha1.AIDialectAnthropic, "POST", messagesPath, "beta=true", "POST", messagesPath, "beta=true"},
		{"models of anthropic", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "", "GET", "/v1/models", ""},
		{"a page of the models of anthropic", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "limit=1000&after_id=claude-a", "GET", "/v1/models", "limit=1000&after_id=claude-a"},
		{"the page before of the models of anthropic", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "before_id=claude-a", "GET", "/v1/models", "before_id=claude-a"},
		{"the models of anthropic of a beta call", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "beta=true", "GET", "/v1/models", "beta=true"},
		{"a page of the models of anthropic of a beta call", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "beta=true&limit=20&after_id=claude-a", "GET", "/v1/models", "beta=true&limit=20&after_id=claude-a"},
		{"the models of anthropic in one stage", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "lifecycle[]=" + longest, "GET", "/v1/models", "lifecycle[]=" + longest},
		{
			"a page of the models of anthropic in every stage", v1alpha1.AIDialectAnthropic, "GET", "/v1/models", "lifecycle%5B%5D=retired&limit=5&lifecycle[]=active&lifecycle%5b%5d=deprecated",
			"GET", "/v1/models", "lifecycle%5B%5D=retired&limit=5&lifecycle[]=active&lifecycle%5b%5d=deprecated",
		},
		{"models of mistral", v1alpha1.AIDialectMistral, "GET", "/v1/models", "", "GET", "/v1/models", ""},
		{"the models of mistral of one name", v1alpha1.AIDialectMistral, "GET", "/v1/models", "model=" + longest, "GET", "/v1/models", "model=" + longest},
		{"the models of mistral of one name and provider", v1alpha1.AIDialectMistral, "GET", "/v1/models", "provider=a%2Fb&model=", "GET", "/v1/models", "provider=a%2Fb&model="},
		{"generateContent", v1alpha1.AIDialectGemini, "POST", "/v1/models/m:generateContent", "alt=json", "POST", "/v1/models/vendor%2Fmodel%201:generateContent", "alt=json"},
		{"streamGenerateContent", v1alpha1.AIDialectGemini, "POST", "/v1beta/models/m%3AstreamGenerateContent", "alt=sse", "POST", "/v1beta/models/vendor%2Fmodel%201:streamGenerateContent", "alt=sse"},
		{"embedContent", v1alpha1.AIDialectGemini, "POST", "/v1beta/models/m:embedContent", "", "POST", "/v1beta/models/vendor%2Fmodel%201:embedContent", ""},
		{"models of gemini", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "", "GET", "/v1beta/models", ""},
		{"a page of the models of gemini", v1alpha1.AIDialectGemini, "GET", "/v1beta/models", "pageToken=Cg%2F%3D+a&pageSize=50&alt=json", "GET", "/v1beta/models", "pageToken=Cg%2F%3D+a&pageSize=50&alt=json"},
		{"Converse", v1alpha1.AIDialectBedrock, "POST", "/model/arn%3Aaws/converse", "", "POST", "/model/vendor%2Fmodel%201/converse", ""},
		{"ConverseStream", v1alpha1.AIDialectBedrock, "POST", "/model/m/converse-stream", "", "POST", "/model/vendor%2Fmodel%201/converse-stream", ""},
		{"chat of Ollama", v1alpha1.AIDialectOllama, "POST", ollamaPath, "", "POST", ollamaPath, ""},
		{"embeddings of Ollama", v1alpha1.AIDialectOllama, "POST", ollamaEmbed, "", "POST", ollamaEmbed, ""},
		{"models of Ollama", v1alpha1.AIDialectOllama, "GET", "/api/tags", "", "GET", "/api/tags", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := Input{Method: c.method, Path: c.path, Query: c.query, Header: header}
			if c.method == "POST" {
				in.Body = []byte(`{"model":"m"}`)
				if c.dialect == v1alpha1.AIDialectGemini || c.dialect == v1alpha1.AIDialectBedrock {
					in.Body = []byte(`{}`)
				}
			}
			r, err := Decode(c.dialect, in, Options{})
			if err != nil {
				t.Fatal(err)
			}
			call, err := r.Call(header, Attempt{Provider: &v1alpha1.AIProviderSpec{AllowedBetas: []string{"three", "one"}}, Model: "vendor/model 1"})
			if err != nil {
				t.Fatal(err)
			}
			if call.Method != c.wantMethod || call.Path != c.wantPath || call.Query != c.wantAsks {
				t.Errorf("got %s %s?%s, want %s %s?%s", call.Method, call.Path, call.Query, c.wantMethod, c.wantPath, c.wantAsks)
			}
			want := kept.Clone()
			if c.method == "GET" {
				want.Del("Content-Type")
				if call.Body != nil {
					t.Errorf("a GET request has the body %q", call.Body)
				}
			}
			if len(call.Header) != len(want) {
				t.Errorf("the header is %v, want %v", call.Header, want)
			}
			for name, v := range want {
				if !slices.Equal(call.Header[name], v) {
					t.Errorf("%s is %q, want %q", name, call.Header[name], v)
				}
			}
		})
	}
}
