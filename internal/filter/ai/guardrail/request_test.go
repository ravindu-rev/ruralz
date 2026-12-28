// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// decided returns the one decision of the Policy named guard.
func decided(ph phase.Phase, action v1alpha1.GuardrailAction) []usage.Guardrail {
	return []usage.Guardrail{{Policy: "guard", Phase: ph, Action: usage.GuardrailAction(action)}}
}

// TestRequest: every action on every text that the document names for each API. A
// block names the field and refuses, a redaction leaves every other byte of the
// body as it was, and a flag changes nothing.
func TestRequest(t *testing.T) {
	for _, s := range surfaces() {
		for n, field := range s.fields {
			t.Run(s.name+"/"+field, func(t *testing.T) {
				texts := func(text string) string { return fill(s.ask, only(s.ask, n, text, "fine")...) }
				before := texts("a Nightjar b")
				for _, c := range []struct {
					action v1alpha1.GuardrailAction
					want   string
				}{{block, before}, {redact, texts("a " + mark + " b")}, {flag, before}} {
					p := newPolicy(t, "guard", closed, detectors(c.action))
					x := modelcalltest.New(t, s.request(before))
					resp := ask(t.Context(), x, p)
					if c.action == block {
						want := field + " holds text that a guardrail refuses"
						if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked || resp.Detail != want {
							t.Errorf("block: the response is %+v, want 400 RZ-AI-010 with the detail %q", resp, want)
						}
					} else if resp != nil {
						t.Errorf("%s: the response is %+v, want the request to go on", c.action, resp)
					}
					if got := x.Body(t); got != c.want {
						t.Errorf("%s: the body is\n%s\nwant\n%s", c.action, got, c.want)
					}
					if got, want := x.Call.Guardrails(), decided(phase.OnRequestBody, c.action); !slices.Equal(got, want) {
						t.Errorf("%s: the decisions are %v, want %v", c.action, got, want)
					}
				}
			})
		}
	}
}

// chat returns the body of a request of Chat Completions with the messages.
func chat(messages string) string { return `{"model":"chat","messages":[` + messages + `]}` }

// user returns a message of the user with the text, as JSON writes it.
func user(text string) string { return `{"role":"user","content":"` + text + `"}` }

// openai returns a request of Chat Completions, whose moderations acc answers.
func openai(body string, acc *modelcalltest.Accounts) modelcalltest.Request {
	r := modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Body: body}
	if acc != nil {
		r.Options.Accounts = acc
	}
	return r
}

// TestRequestOrder: input that no detector reads is refused first, then what the
// Node finds itself, and a provider is asked about nothing that this has settled.
// Under flag the one decision has all of it.
func TestRequestOrder(t *testing.T) {
	const image = `{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://img.example/a.png"}}]}`
	for _, c := range []struct {
		name, body string
		action     v1alpha1.GuardrailAction
		flagged    bool
		code       string
		detail     string
		decision   v1alpha1.GuardrailAction
		// detectors and classes are what the span names.
		detectors, classes string
		asked              int
	}{
		{
			"input that nothing reads, behind a match", chat(user("a nightjar") + "," + image), block, true,
			"RZ-AI-002", "messages[1].content[0].image_url.url is input of the class by-reference, which ai.guardrail does not read or allow", block, "", "by-reference", 0,
		},
		{"a match, and a provider that would flag it", chat(user("a nightjar")), block, true, CodeBlocked, "messages[0].content holds text that a guardrail refuses", block, "words", "", 0},
		{"no match, and a provider that flags it", chat(user("a bird")), block, true, CodeBlocked, "", block, "asked", "", 1},
		{"nothing", chat(user("a bird")), block, false, "", "", "", "", "", 1},
		{"all under flag", chat(user("a nightjar") + "," + image), flag, true, "", "", flag, "words,asked", "by-reference", 1},
		{"input that nothing reads alone under flag", chat(image), flag, true, "", "", flag, "", "by-reference", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			acc := &modelcalltest.Accounts{Flagged: c.flagged}
			x := modelcalltest.New(t, openai(c.body, acc))
			resp := ask(t.Context(), x, newPolicy(t, "guard", closed, asking(detectors(c.action), "asked")))
			if resp == nil {
				resp = &filter.Response{}
			}
			if resp.Code != c.code || resp.Detail != c.detail && c.detail != "" {
				t.Errorf("the response is %+v, want %s %q", resp, c.code, c.detail)
			}
			var want []usage.Guardrail
			if c.decision != "" {
				want = decided(phase.OnRequestBody, c.decision)
			}
			if got := x.Call.Guardrails(); !slices.Equal(got, want) {
				t.Errorf("the decisions are %v, want %v", got, want)
			}
			names := func(key string) string {
				if v, ok := x.Annotations[key]; ok {
					return v.String()
				}
				return ""
			}
			if d, u := names(catalog.AttrGuardrailDetectors), names(catalog.AttrGuardrailUninspected); d != c.detectors || u != c.classes {
				t.Errorf("the span names the detectors %q and the classes %q, want %q and %q", d, u, c.detectors, c.classes)
			}
			if len(acc.Moderations) != c.asked {
				t.Errorf("the provider is asked %d times, want %d", len(acc.Moderations), c.asked)
			}
		})
	}
}

// TestRequestModerationNamesNoField: a provider does not say which text it means,
// so neither does the refusal.
func TestRequestModerationNamesNoField(t *testing.T) {
	x := modelcalltest.New(t, openai(chat(user("a")+","+user("b")), &modelcalltest.Accounts{Flagged: true}))
	resp := ask(t.Context(), x, newPolicy(t, "guard", closed, moderated(block, "asked")))
	if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked || resp.Detail != "the body holds text that a guardrail refuses" {
		t.Errorf("the response is %+v, want 400 RZ-AI-010 without a field", resp)
	}
}

// TestRequestRedaction: what a redaction leaves of a request is one that the API
// has: a text of another length, the JSON text in a string and the objects of a
// tool call stay what they are, and a request that would not is refused.
func TestRequestRedaction(t *testing.T) {
	call := func(args string) string {
		return chat(`{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":` + quote(args) + `}}]}`)
	}
	use := func(input string) string {
		return `{"model":"chat","max_tokens":5,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":` + input + `}]}]}`
	}
	const openai, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	for _, c := range []struct {
		name       string
		dialect    v1alpha1.AIDialect
		body, want string
	}{
		{"several matches in one text", openai, chat(user("nightjar, Nightjar and " + card)), chat(user(mark + ", " + mark + " and " + mark))},
		{"all of a text", openai, chat(user("nightjar")), chat(user(mark))},
		{"a match that overlaps another", openai, chat(user("4111 1111 1111 1111nightjar")), chat(user("4111 1111 1111 1111" + mark))},
		{"text beside escapes", openai, chat(user(`\u00e9\n\"nightjar\"`)), chat(user(`é\n\"` + mark + `\"`))},
		{"a match in escapes", openai, chat(user(`a \u006eightjar b`)), chat(user("a " + mark + " b"))},
		{"a string of arguments", openai, call(`{"q": "a nightjar", "n": 1}`), call(`{"q": "a ` + mark + `", "n": 1}`)},
		{"a string of arguments in escapes", openai, call(`{"q":"a \u006eight\u006aar"}`), call(`{"q":"a ` + mark + `"}`)},
		{"a name of arguments", openai, call(`{"nightjar":true}`), call(`{"` + mark + `":true}`)},
		{"a number of arguments", openai, call(`{"n":4111111111111111}`), call(`{"n":"` + mark + `"}`)},
		{"a string of an object", anthropic, use(`{"q": "a nightjar", "n": 1}`), use(`{"q": "a ` + mark + `", "n": 1}`)},
		{"a name of an object", anthropic, use(`{"nightjar":true}`), use(`{"` + mark + `":true}`)},
		{"a number of an object", anthropic, use(`{"n":4111111111111111}`), use(`{"n":"` + mark + `"}`)},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, modelcalltest.Request{Dialect: c.dialect, Body: c.body})
			if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil {
				t.Fatalf("the response is %+v, want the request to go on", resp)
			}
			if got := x.Body(t); got != c.want {
				t.Errorf("the body is\n%s\nwant\n%s", got, c.want)
			}
			if r, err := x.Call.Request(t.Context(), x); err != nil || len(r.Decoded.Texts) == 0 {
				t.Errorf("a Policy behind it reads %v, %v", r, err)
			}
		})
	}

	// Two members would have one name, which no two parsers read alike.
	x := modelcalltest.New(t, modelcalltest.Request{Dialect: anthropic, Body: use(`{"nightjar":1,"NIGHTJAR":2}`)})
	resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact)))
	if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != "RZ-AI-002" || strings.Contains(strings.ToLower(resp.Detail), secret) {
		t.Errorf("two members that get one name: the response is %+v, want 400 RZ-AI-002 without the text", resp)
	}
	if got := x.Call.Guardrails(); !slices.Equal(got, decided(phase.OnRequestBody, block)) {
		t.Errorf("two members that get one name: the decisions are %v, want one block", got)
	}
}

// TestRequestFieldHidesNames: the path in a refusal ends with a member name of the
// client, and where a detector has found something in that very name, with a *.
func TestRequestFieldHidesNames(t *testing.T) {
	for _, c := range []struct{ name, input, field string }{
		{"in the value", `{"bird":"a nightjar"}`, "input.bird"},
		{"in the name", `{"nightjar":"a"}`, "input.*"},
		{"in a name further out", `{"nightjar":{"b":"nightjar"}}`, "input.*"},
		{"in a part of the name", `{"my_nightjar":"a"}`, "input.*"},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := `{"model":"chat","max_tokens":5,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":` + c.input + `}]}]}`
			x := modelcalltest.New(t, modelcalltest.Request{Dialect: v1alpha1.AIDialectAnthropic, Body: body})
			resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(block)))
			if want := "messages[0].content[0]." + c.field + " holds text that a guardrail refuses"; resp == nil || resp.Detail != want {
				t.Errorf("the response is %+v, want the detail %q", resp, want)
			}
		})
	}
}

// TestRequestOfAnEarlierPolicy: the Policy reads the body that the Policies before
// it have left, and refuses one that is no request of the API.
func TestRequestOfAnEarlierPolicy(t *testing.T) {
	for _, c := range []struct {
		name, body, code, detail string
	}{
		{"with a match", chat(user("a nightjar")), CodeBlocked, "messages[0].content holds text that a guardrail refuses"},
		{"without one", chat(user("a bird")), "", ""},
		{"that is no JSON", `{"model":`, "RZ-AI-002", ""},
		{"that asks for a stream", `{"model":"chat","stream":true,"messages":[` + user("a") + `]}`, "RZ-AI-002", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, openai(chat(user("a nightjar in the first body")), nil))
			if err := x.Msg.SetBody(t.Context(), []byte(c.body)); err != nil {
				t.Fatal(err)
			}
			p := newPolicy(t, "guard", closed, detectors(block))
			resp := ask(t.Context(), x, p)
			if resp == nil {
				resp = &filter.Response{}
			}
			if resp.Code != c.code || c.code != "" && resp.Status != http.StatusBadRequest || c.detail != "" && resp.Detail != c.detail {
				t.Errorf("the response is %+v, want %s %q", resp, c.code, c.detail)
			}
			if len(p.failed) > 0 {
				t.Errorf("the Policy could not decide: %v", p.failed[0].Err)
			}
		})
	}
}

// TestRequestOperations: the text of every operation is read, and a request
// without any goes on without a question to a provider.
func TestRequestOperations(t *testing.T) {
	for _, c := range []struct {
		name  string
		r     modelcalltest.Request
		code  string
		asked int
	}{
		{"embeddings", modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":["a bird","a nightjar"]}`}, CodeBlocked, 0},
		{"embeddings without a match", modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":["a bird"]}`}, "", 1},
		{"embeddings of token IDs", modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":[1,2,3]}`}, "RZ-AI-002", 0},
		{
			"embedContent",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectGemini, Path: "/v1beta/models/chat:embedContent", Body: `{"content":{"parts":[{"text":"a nightjar"}]}}`},
			CodeBlocked, 0,
		},
		{
			"the embeddings of Ollama",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectOllama, Path: "/api/embed", Body: `{"model":"chat","input":"a nightjar"}`},
			CodeBlocked, 0,
		},
		{
			"the model list",
			modelcalltest.Request{Dialect: v1alpha1.AIDialectOpenAI, Method: http.MethodGet, Path: "/v1/models", Models: []*modelcall.Model{
				modelcalltest.Model(t, "chat", v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "a", Provider: "p", Model: "m"}}},
					[]*modelcall.Provider{modelcalltest.Provider(t, "p", v1alpha1.AIProviderSpec{Dialect: v1alpha1.AIDialectOpenAI})}),
			}},
			"", 0,
		},
		{"an empty text", modelcalltest.Request{Body: chat(user(""))}, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			acc := new(modelcalltest.Accounts)
			c.r.Options.Accounts = acc
			x := modelcalltest.New(t, c.r)
			resp := ask(t.Context(), x, newPolicy(t, "guard", closed, asking(detectors(block), "asked")))
			if resp == nil {
				resp = &filter.Response{}
			}
			if resp.Code != c.code || len(acc.Moderations) != c.asked {
				t.Errorf("the response is %+v after %d questions, want %q after %d", resp, len(acc.Moderations), c.code, c.asked)
			}
		})
	}
}

// TestRequestWithoutACall: on a Route whose model calls are steps of a composition
// there is none that the Policy sees, so it cannot decide.
func TestRequestWithoutACall(t *testing.T) {
	x := &modelcalltest.Exchange{Exchange: &filtertest.Exchange{
		ProtocolV: modelcalltest.Aggregate(map[string]modelcall.Share{"a": {}}, "a"), Msg: &filtertest.Message{},
	}}
	for _, ph := range phases() {
		p := newPolicy(t, "guard", closed, detectors(block))
		if ph == phase.OnResponse {
			x.Msg = &filtertest.Message{Code: http.StatusOK}
		}
		if r := p.Handle(t.Context(), ph, x); r.Outcome != filter.CannotDecide || r.Code != CodeUndecided {
			t.Errorf("%s: %+v, want RZ-AI-014", ph, r)
		}
	}
}
