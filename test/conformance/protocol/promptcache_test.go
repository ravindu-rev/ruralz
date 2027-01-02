// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"cmp"
	"encoding/json"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// markedRequest is a request of a native API with a marker of the Prompt Cache in one of the
// places that the API has for one. In body, %k is where a marker stands, always behind a
// comma that belongs to it, and %m the model.
type markedRequest struct {
	place string
	body  string
}

// markedAPI is a native API whose requests have markers of the Prompt Cache.
type markedAPI struct {
	// name is that of the cases, and "" where the dialect names them.
	name    string
	dialect v1alpha1.AIDialect
	// path is where the request goes, and streamed where one goes whose answer streams,
	// with streams as the member that asks for it.
	path, streamed, streams string
	// markers are the ways to write a marker.
	markers  []string
	requests []markedRequest
}

// markedAPIs returns the APIs with every place that their documents have for a marker, and
// the markers as clients write them: with and without a lifetime, in any order of the
// members, with white space, with an escape sequence and with a member added later. The
// client asks for fewer tokens than the AIModel allows, so nothing but the name of the model
// has to change on the way to the provider.
func markedAPIs() []markedAPI {
	const (
		say     = `{"role":"user","content":"Say hello."}`
		png     = `"source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}`
		object  = `"input_schema":{"type":"object"}`
		spec    = `"inputSchema":{"json":{"type":"object"}}`
		image   = `{"image":{"format":"png","source":{"bytes":"iVBORw0KGgo="}}}`
		calling = `{"role":"user","content":"Look it up."},{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"look_up","input":{"city":"Oslo"}`
		look    = `"tools":[{"name":"look_up",` + object + `}]`
		search  = `{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query":"Oslo"}`
		found   = `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com","title":"A page","encrypted_content":"EqgfCioIARgB","page_age":null}]`
		finding = `"tools":[{"type":"web_search_20250305","name":"web_search"}]`
		chatCap = `"max_completion_tokens":9`
	)
	// https://platform.claude.com/docs/en/build-with-claude/prompt-caching
	messages := func(content string) string {
		return `{"model":"%m","max_tokens":9,"messages":[{"role":"user","content":[` + content + `]}]}`
	}
	anthropic := markedAPI{
		dialect: v1alpha1.AIDialectAnthropic, path: "/v1/messages", streamed: "/v1/messages", streams: `"stream":true,`,
		markers: []string{
			`"cache_control":{"type":"ephemeral"}`, `"cache_control":{"type":"ephemeral","ttl":"5m"}`, `"cache_control":{"type":"ephemeral","ttl":"1h"}`,
			`"cache_control":{"ttl":"1h","type":"ephemeral"}`, "\"cache_control\" :\t{ \"type\" : \"ephemeral\",\n  \"ttl\": \"1h\" }",
			`"cache\u005fcontrol":{"type":"\u0065phemeral","ttl":"1h"}`, `"cache_control":{"type":"ephemeral","ttl":"1h","added_later":[1,{"b":2,"a":null}]}`,
		},
		requests: []markedRequest{
			{"the request itself", `{"model":"%m","max_tokens":9,%k,"messages":[` + say + `]}`},
			{"a tool", `{"model":"%m","max_tokens":9,"tools":[{"name":"one",` + object + `},{"name":"two",` + object + `,%k}],"messages":[` + say + `]}`},
			{"a tool of the provider", `{"model":"%m","max_tokens":9,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":1,%k}],"messages":[` + say + `]}`},
			{"the instructions", `{"model":"%m","max_tokens":9,"system":[{"type":"text","text":"Be brief."},{"type":"text","text":"Be kind.",%k}],"messages":[` + say + `]}`},
			{"a text", messages(`{"type":"text","text":"One.",%k},{"type":"text","text":"Two."}`)},
			{"an image", messages(`{"type":"image",` + png + `,%k},{"type":"text","text":"Two."}`)},
			{"a document", messages(`{"type":"document","title":"Report","source":{"type":"text","media_type":"text/plain","data":"It rains."},%k},{"type":"text","text":"Two."}`)},
			{"a search result", messages(`{"type":"search_result","source":"https://example.com","title":"A page","content":[{"type":"text","text":"It rains."}],%k},{"type":"text","text":"Two."}`)},
			{"a text of the model", `{"model":"%m","max_tokens":9,"messages":[` + say + `,{"role":"assistant","content":[{"type":"text","text":"Hello.",%k}]},` + say + `]}`},
			{"a call of a tool", `{"model":"%m","max_tokens":9,` + look + `,"messages":[` + calling + `,%k}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"Rain"}]}]}`},
			{"the result of a tool", `{"model":"%m","max_tokens":9,` + look + `,"messages":[` + calling + `}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"Rain",%k}]}]}`},
			{"a text in the result of a tool", `{"model":"%m","max_tokens":9,` + look + `,"messages":[` + calling + `}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"Rain",%k}]}]}]}`},
			{"an image in the result of a tool", `{"model":"%m","max_tokens":9,` + look + `,"messages":[` + calling + `}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image",` + png + `,%k}]}]}]}`},
			{"a call of a tool of the provider", `{"model":"%m","max_tokens":9,` + finding + `,"messages":[` + say + `,{"role":"assistant","content":[` + search + `,%k},` + found + `}]},` + say + `]}`},
			{"the result of a tool of the provider", `{"model":"%m","max_tokens":9,` + finding + `,"messages":[` + say + `,{"role":"assistant","content":[` + search + `},` + found + `,%k}]},` + say + `]}`},
			{"four places at once", `{"model":"%m","max_tokens":9,"tools":[{"name":"one",` + object + `,%k}],"system":[{"type":"text","text":"Be brief.",%k}],"messages":[{"role":"user","content":[{"type":"text","text":"One.",%k},{"type":"text","text":"Two.",%k}]}]}`},
		},
	}
	// InvokeModel has the body and the markers of anthropic, but for the tools that Anthropic
	// runs itself, which bedrock does not have.
	invoke := anthropic
	invoke.name, invoke.dialect = "invoke", v1alpha1.AIDialectBedrock
	invoke.path, invoke.streamed, invoke.streams = "/model/%m/invoke", "/model/%m/invoke-with-response-stream", ""
	invoke.requests = nil
	for _, r := range anthropic.requests {
		if !strings.Contains(r.body, "web_search") {
			invoke.requests = append(invoke.requests, markedRequest{r.place, strings.Replace(r.body, `"model":"%m"`, `"anthropic_version":"bedrock-2023-05-31"`, 1)})
		}
	}
	// https://docs.aws.amazon.com/bedrock/latest/userguide/prompt-caching.html
	const few = `,"inferenceConfig":{"maxTokens":9}`
	bedrock := markedAPI{
		dialect: v1alpha1.AIDialectBedrock, path: "/model/%m/converse", streamed: "/model/%m/converse-stream",
		markers: []string{
			`{"cachePoint":{"type":"default"}}`, `{"cachePoint":{"type":"default","ttl":"5m"}}`, `{"cachePoint":{"type":"default","ttl":"1h"}}`,
			`{"cachePoint":{"ttl":"1h","type":"default"}}`, "{ \"cachePoint\" :\t{ \"type\": \"default\",\n \"ttl\" : \"1h\" } }", `{"cache\u0050oint":{"type":"default"}}`,
		},
		requests: []markedRequest{
			{"the instructions", `{"system":[{"text":"Be brief."},%k],"messages":[{"role":"user","content":[{"text":"One."}]}]` + few + `}`},
			{"a tool", `{"toolConfig":{"tools":[{"toolSpec":{"name":"one",` + spec + `}},%k,{"toolSpec":{"name":"two",` + spec + `}}]},"messages":[{"role":"user","content":[{"text":"One."}]}]` + few + `}`},
			{"a text", `{"messages":[{"role":"user","content":[{"text":"One."},%k,{"text":"Two."}]}]` + few + `}`},
			{"an image", `{"messages":[{"role":"user","content":[` + image + `,%k,{"text":"Two."}]}]` + few + `}`},
			{"the result of a tool", `{"toolConfig":{"tools":[{"toolSpec":{"name":"one",` + spec + `}}]},"messages":[{"role":"user","content":[{"text":"One."}]},{"role":"assistant","content":[{"toolUse":{"toolUseId":"a","name":"one","input":{}}},%k]},{"role":"user","content":[{"toolResult":{"toolUseId":"a","content":[{"text":"Rain"}]}},%k]}]` + few + `}`},
		},
	}
	// https://developers.openai.com/api/docs/guides/prompt-caching
	breakpoints := []string{
		`"prompt_cache_breakpoint":{"mode":"explicit"}`, `"prompt_cache_breakpoint":{"mode":"explicit","ttl":"30m"}`, `"prompt_cache_breakpoint":{"ttl":"12h","mode":"explicit"}`,
		"\"prompt_cache_breakpoint\" : { \"mode\" :\t\"explicit\" }",
	}
	chat := markedAPI{
		dialect: v1alpha1.AIDialectOpenAI, path: "/v1/chat/completions", streamed: "/v1/chat/completions", streams: `"stream":true,"stream_options":{"include_usage":true},`,
		markers: breakpoints,
		requests: []markedRequest{
			{"the instructions of a chat", `{"model":"%m",` + chatCap + `,"messages":[{"role":"system","content":[{"type":"text","text":"Be brief.",%k}]},` + say + `]}`},
			{"a text of a chat", `{"model":"%m",` + chatCap + `,"messages":[{"role":"user","content":[{"type":"text","text":"One.",%k},{"type":"text","text":"Two."}]}]}`},
			{"an image of a chat", `{"model":"%m",` + chatCap + `,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="},%k},{"type":"text","text":"Two."}]}]}`},
		},
	}
	responses := markedAPI{
		dialect: v1alpha1.AIDialectOpenAI, path: "/v1/responses", streamed: "/v1/responses", streams: `"stream":true,`,
		markers: breakpoints,
		requests: []markedRequest{
			{"a text of Responses", `{"model":"%m","max_output_tokens":9,"input":[{"role":"user","content":[{"type":"input_text","text":"One.",%k},{"type":"input_text","text":"Two."}]}]}`},
		},
	}
	return []markedAPI{anthropic, bedrock, invoke, chat, responses}
}

// request returns the request r of a for the AIModel model at host, whose answer streams or
// not, with the marker in its places.
func (a markedAPI) request(r markedRequest, host, model, marker string, stream bool) request {
	path, body := a.path, r.body
	if stream {
		path, body = a.streamed, strings.Replace(body, "{", "{"+a.streams, 1)
	}
	out := request{
		Method: http.MethodPost, Target: written(path, model, ""), Host: host, Header: [][2]string{{"Content-Type", "application/json"}},
		Body: []byte(marked(body, model, marker)),
	}
	if a.dialect == v1alpha1.AIDialectAnthropic {
		out.Header = append(out.Header, [2]string{"Anthropic-Version", "2023-06-01"})
	}
	return out
}

// marked returns body for the model with the marker in its places, and without one where
// that is empty.
func marked(body, model, marker string) string {
	if marker == "" {
		body = strings.ReplaceAll(strings.ReplaceAll(body, ",%k", ""), "%k,", "")
	}
	return strings.NewReplacer("%m", model, "%k", marker).Replace(body)
}

// TestPromptCacheMarkers checks that the markers of the Prompt Cache that a client writes
// reach the provider unless the AIModel turns the cache off
// (docs/architecture/06-ai-llm-gateway.md "Prompt Cache"). On a native surface that is byte
// for byte: for each place and each way to write a marker the provider reads the client's own
// body, with nothing in it changed but the name of the model.
func TestPromptCacheMarkers(t *testing.T) {
	t.Parallel()
	n := startDialects(t)
	t.Logf("rule: %s", promptCacheDoc)
	for _, a := range markedAPIs() {
		own, account := string(a.dialect), n.accounts[a.dialect]
		// sent asks for the AIModel model and returns the body that the provider reads.
		sent := func(t *testing.T, p proto, r request) string {
			t.Helper()
			before := n.count(a.dialect)
			if got := n.do(t, p, r); got.Status != http.StatusOK || got.Broken != nil || got.WasReset || n.count(a.dialect) != before+1 {
				t.Fatalf("response %v after %d calls to %s", got, n.count(a.dialect)-before, r.Body)
			}
			return string(n.called(t, a.dialect).Body)
		}
		for _, r := range a.requests {
			t.Run(cmp.Or(a.name, own)+", "+r.place, func(t *testing.T) {
				eachProto(t, servedProtos(), func(t *testing.T, p proto) {
					for i, marker := range a.markers {
						stream := i%2 == 1
						out := a.request(r, own+modelsHost, own, marker, stream)
						if got, want := sent(t, p, out), strings.Replace(string(out.Body), `"model":"`+own+`"`, `"model":"`+account.model+`"`, 1); got != want {
							t.Errorf("the provider reads\n%s, want\n%s", got, want)
						}
					}
					// A Policy that tells the callers apart changes no marker either.
					out := a.request(r, own+callersHost, own, a.markers[0], false)
					out.Header = append(out.Header, [2]string{"X-Api-Key", n.keys["ann"]})
					want := strings.Replace(string(out.Body), `"model":"`+own+`"`, `"model":"`+account.model+`"`, 1)
					got := sent(t, p, out)
					if a.dialect == v1alpha1.AIDialectOpenAI {
						got = withoutKey.ReplaceAllString(got, "")
					}
					if got != want {
						t.Errorf("the provider reads\n%s of a Consumer, want\n%s", got, want)
					}
				})
				t.Run("turned off", func(t *testing.T) {
					for _, marker := range a.markers {
						bare := a.request(r, own+modelsHost, own+"-bare", marker, false)
						if got, want := sent(t, h2c, bare), marked(r.body, account.model, ""); got != want {
							t.Errorf("the provider reads\n%s, want\n%s", got, want)
						}
					}
				})
			})
		}
	}
	t.Run("façade", func(t *testing.T) { casePromptCacheFacade(t, n) })
	t.Run("gemini, a cache by its name", func(t *testing.T) { caseCachedContent(t, n) })
}

// withoutKey is the key that the Node writes for each caller of openai.
var withoutKey = regexp.MustCompile(`,?"prompt_cache_key":"[A-Za-z0-9_-]{43}"`)

// casePromptCacheFacade checks what becomes of the markers of a client of the façade, which
// writes them as anthropic has them: they reach anthropic as they are and the Claude models
// of bedrock as a cachePoint with the same lifetime behind the block, and no other provider.
// OpenAI's own marker reaches openai alone.
func casePromptCacheFacade(t *testing.T, n *dialectNode) {
	const (
		hour  = `{"type":"ephemeral","ttl":"1h"}`
		point = `{"mode":"explicit","ttl":"30m"}`
	)
	chat := chatRequest("%m", "")
	chat.Body = []byte(`{"model":"%m","max_tokens":9,"cache_control":{"type":"ephemeral"},"messages":[` +
		`{"role":"system","content":[{"type":"text","text":"Be brief.","cache_control":` + hour + `}]},` +
		`{"role":"user","content":[{"type":"text","text":"One.","cache_control":` + hour + `,"prompt_cache_breakpoint":` + point + `},{"type":"text","text":"Two."}]}]}`)
	responses := responsesRequest("%m", "")
	responses.Body = []byte(`{"model":"%m","max_output_tokens":9,"cache_control":{"type":"ephemeral"},"input":[` +
		`{"role":"system","content":[{"type":"input_text","text":"Be brief.","cache_control":` + hour + `}]},` +
		`{"role":"user","content":[{"type":"input_text","text":"One.","cache_control":` + hour + `,"prompt_cache_breakpoint":` + point + `},{"type":"input_text","text":"Two."}]}]}`)
	for _, d := range spoken() {
		t.Run(string(d), func(t *testing.T) {
			facadeMarkers(t, n, d, chat, hour, point)
		})
		t.Run(string(d)+", Responses", func(t *testing.T) {
			facadeMarkers(t, n, d, responses, hour, point)
		})
	}
}

// facadeMarkers checks what the provider of dialect d gets of the markers in ask, of which
// some have the value hour and one has point.
func facadeMarkers(t *testing.T, n *dialectNode, d v1alpha1.AIDialect, ask request, hour, point string) {
	t.Helper()
	ask.Body = bytes.Replace(ask.Body, []byte("%m"), []byte(d), 1)
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		if got := n.do(t, p, ask); got.Status != http.StatusOK {
			t.Fatalf("response %v, want 200", got)
		}
		sent := n.called(t, d).Body
		var got struct {
			CacheControl any `json:"cache_control"`
			System       []map[string]any
			Messages     []struct{ Content any }
		}
		if err := json.Unmarshal(sent, &got); err != nil {
			t.Fatalf("%v in %s", err, sent)
		}
		value := func(text string) (v any) {
			if err := json.Unmarshal([]byte(text), &v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		var system, content, whole any
		switch d {
		case v1alpha1.AIDialectAnthropic:
			system = value(`[{"type":"text","text":"Be brief.","cache_control":` + hour + `}]`)
			content = value(`[{"type":"text","text":"One.","cache_control":` + hour + `},{"type":"text","text":"Two."}]`)
			whole = value(`{"type":"ephemeral"}`)
		case v1alpha1.AIDialectBedrock:
			system = value(`[{"text":"Be brief."},{"cachePoint":{"type":"default","ttl":"1h"}}]`)
			content = value(`[{"text":"One."},{"cachePoint":{"type":"default","ttl":"1h"}},{"text":"Two."},{"cachePoint":{"type":"default"}}]`)
		default:
			if text := string(sent); strings.Contains(text, "cache_control") || strings.Contains(text, "cachePoint") || strings.Contains(text, `"prompt_cache_breakpoint":`+point) != (d == v1alpha1.AIDialectOpenAI) {
				t.Errorf("the provider reads %s, want no marker but its own", text)
			}
			return
		}
		blocks := make([]any, len(got.System))
		for i, b := range got.System {
			blocks[i] = b
		}
		if len(got.Messages) != 1 || !reflect.DeepEqual(any(blocks), system) || !reflect.DeepEqual(got.Messages[0].Content, content) || !reflect.DeepEqual(got.CacheControl, whole) {
			t.Errorf("the provider reads %s, want the instructions %v, the content %v and %v for the whole", sent, system, content, whole)
		}
	})
}

// caseCachedContent checks a Prompt Cache of gemini, which a request names instead of
// marking it: on a Route where nothing tells the callers apart the name reaches the provider,
// and behind an auth-class Policy it is refused, since anybody on the account could have made
// that cache.
func caseCachedContent(t *testing.T, n *dialectNode) {
	const d = v1alpha1.AIDialectGemini
	n.accounts[d].mock.Store("cachedContents/abc-123")
	ask := func(host string, header ...[2]string) request {
		return request{
			Method: http.MethodPost, Target: "/v1beta/models/gemini:generateContent", Host: string(d) + host, Header: append(slices.Clone(header), [2]string{"Content-Type", "application/json"}),
			Body: []byte(`{"cachedContent":"cachedContents/abc-123","contents":[{"parts":[{"text":"Say hello."}]}],"generationConfig":{"maxOutputTokens":9}}`),
		}
	}
	eachProto(t, servedProtos(), func(t *testing.T, p proto) {
		out := ask(modelsHost)
		if r := n.do(t, p, out); r.Status != http.StatusOK || string(n.called(t, d).Body) != string(out.Body) {
			t.Errorf("response %v, and the provider reads %s, want %s", r, n.called(t, d).Body, out.Body)
		}
		before := n.count(d)
		wantProblem(t, n.do(t, p, ask(callersHost, [2]string{"X-Api-Key", n.keys["ann"]})), http.StatusBadRequest, "RZ-AI-002")
		if got := n.count(d) - before; got != 0 {
			t.Errorf("the provider has got %d calls", got)
		}
	})
}
