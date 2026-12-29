// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// deed is a decision of the usage record, without the names of its detectors.
type deed struct {
	policy string
	phase  phase.Phase
	action v1alpha1.GuardrailAction
}

// decided returns the one decision of the Policy named guard.
func decided(ph phase.Phase, action v1alpha1.GuardrailAction) []deed {
	return []deed{{"guard", ph, action}}
}

// decisions returns those of the usage record of x.
func decisions(x *modelcalltest.Exchange) []deed {
	var out []deed
	for _, g := range x.Call.Guardrails() {
		out = append(out, deed{g.Policy, g.Phase, v1alpha1.GuardrailAction(g.Action)})
	}
	return out
}

// detectorsOf returns the names of the detectors in the usage record of x: for each
// decision its action, and behind it the names in their order there.
func detectorsOf(x *modelcalltest.Exchange) []string {
	var out []string
	for _, g := range x.Call.Guardrails() {
		out = append(out, strings.Join(append([]string{string(g.Action)}, g.Detectors...), " "))
	}
	return out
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
				}{{block, before}, {redact, texts(left(s.ask, n, "a "+mark+" b"))}, {flag, before}} {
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
					if got, want := decisions(x), decided(phase.OnRequestBody, c.action); !slices.Equal(got, want) {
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
			var want []deed
			if c.decision != "" {
				want = decided(phase.OnRequestBody, c.decision)
			}
			if got := decisions(x); !slices.Equal(got, want) {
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
	if got := decisions(x); !slices.Equal(got, decided(phase.OnRequestBody, block)) {
		t.Errorf("two members that get one name: the decisions are %v, want one block", got)
	}
}

// sideBySide is a request of an API with three text parts side by side in one message, an
// @ in each, and the paths of these texts.
type sideBySide struct {
	name   string
	s      surface
	ask    string
	fields [3]string
}

// rows returns requests of every API whose messages have parts.
func rows() []sideBySide {
	three := func(part string) string { return part + "," + part + "," + part }
	fields := func(list string) (out [3]string) {
		for i := range out {
			out[i] = list + "[" + strconv.Itoa(i) + "].text"
		}
		return out
	}
	const text, input = `{"type":"text","text":"@"}`, `{"type":"input_text","text":"@"}`
	said := chat(`{"role":"user","content":[` + three(text) + `]}`)
	return []sideBySide{
		{"the façade", named("the façade"), said, fields("messages[0].content")},
		{"Chat Completions", chatSurface(), said, fields("messages[0].content")},
		{
			"Chat Completions, the result of a tool", chatSurface(),
			chat(`{"role":"tool","tool_call_id":"t1","content":[` + three(text) + `]}`), fields("messages[0].content"),
		},
		{
			"Mistral, with what a text cites", named("Mistral"),
			chat(`{"role":"assistant","content":[` + text + `,{"type":"reference","reference_ids":[1]},` + text + `,` + text + `]}`),
			[3]string{"messages[0].content[0].text", "messages[0].content[2].text", "messages[0].content[3].text"},
		},
		{
			"Responses", named("Responses"), `{"model":"chat","input":[{"role":"user","content":[` + three(input) + `]}]}`,
			fields("input[0].content"),
		},
		{
			"Messages", named("Messages"), `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":[` + three(text) + `]}]}`,
			fields("messages[0].content"),
		},
		{
			"Messages, the system prompt", named("Messages"),
			`{"model":"chat","max_tokens":5,"system":[` + three(text) + `],"messages":[{"role":"user","content":"hi"}]}`,
			fields("system"),
		},
		{
			"generateContent", geminiSurface(), `{"contents":[{"role":"user","parts":[` + three(`{"text":"@"}`) + `]}]}`,
			fields("contents[0].parts"),
		},
		{
			"Converse, with what a guardrail of the provider reads", named("Converse"),
			`{"messages":[{"role":"user","content":[{"text":"@"},{"guardContent":{"text":{"text":"@"}}},{"text":"@"}]}]}`,
			[3]string{"messages[0].content[0].text", "messages[0].content[1].guardContent.text.text", "messages[0].content[2].text"},
		},
	}
}

// TestRequestTextInParts: text parts side by side in one message are one text, so nobody
// can split a phrase over them. A refusal names the part where the match starts, and a
// redaction writes one marker there and leaves the rest of each part where it was. A part
// that would be left without a text gets a marker too, since providers refuse such a part.
func TestRequestTextInParts(t *testing.T) {
	for _, r := range rows() {
		for _, c := range []struct {
			name string
			// in are the texts of the parts, and out what a redaction leaves there.
			in, out [3]string
			// at is the part in which the first match starts.
			at int
		}{
			{"over two parts", [3]string{"a night", "jar b", " c"}, [3]string{"a " + mark, " b", " c"}, 0},
			{"over three parts", [3]string{"a nig", "htj", "ar b"}, [3]string{"a " + mark, mark, " b"}, 0},
			{"behind the first part", [3]string{"fine, ", "a nightj", "ar"}, [3]string{"fine, ", "a " + mark, mark}, 1},
			{"several matches", [3]string{"Nightjar, night", "jar and ", "nightjar b"}, [3]string{mark + ", " + mark, " and ", mark + " b"}, 0},
			{"matches that touch", [3]string{secret, secret, secret}, [3]string{mark, mark, mark}, 0},
			{"with white space behind it", [3]string{"a night", "jar \n", "b"}, [3]string{"a " + mark, mark + " \n", "b"}, 0},
			{"with an empty part in it", [3]string{"a night", "", "jar b"}, [3]string{"a " + mark, "", " b"}, 0},
			{"a pattern", [3]string{"a 4111 1111 ", "1111", " 1111."}, [3]string{"a " + mark, mark, "."}, 0},
			{"in one part", [3]string{"fine, ", "a \"nightjar\"", " b"}, [3]string{"fine, ", `a "` + mark + `"`, " b"}, 1},
		} {
			t.Run(r.name+"/"+c.name, func(t *testing.T) {
				before := fill(r.ask, c.in[:]...)
				for _, a := range []struct {
					action v1alpha1.GuardrailAction
					want   string
				}{{block, before}, {redact, fill(r.ask, c.out[:]...)}, {flag, before}} {
					cfg := detectors(a.action)
					cfg.Allow = []v1alpha1.GuardrailInput{reference}
					x := modelcalltest.New(t, r.s.request(before))
					resp := ask(t.Context(), x, newPolicy(t, "guard", closed, cfg))
					if want := r.fields[c.at] + " holds text that a guardrail refuses"; a.action == block {
						if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked || resp.Detail != want {
							t.Errorf("block: the response is %+v, want 400 RZ-AI-010 with the detail %q", resp, want)
						}
					} else if resp != nil {
						t.Errorf("%s: the response is %+v, want the request to go on", a.action, resp)
					}
					if got := x.Body(t); got != a.want {
						t.Errorf("%s: the body is\n%s\nwant\n%s", a.action, got, a.want)
					}
					if got, want := decisions(x), decided(phase.OnRequestBody, a.action); !slices.Equal(got, want) {
						t.Errorf("%s: the decisions are %v, want one: %v", a.action, got, want)
					}
					if a.action != redact {
						continue
					}
					cfg.Action = ptr(block)
					if resp := ask(t.Context(), x, newPolicy(t, "next", closed, cfg)); resp != nil {
						t.Errorf("the next Policy finds something in %s", x.Body(t))
					}
				}
			})
		}
	}
}

// TestRequestPartsByThemselves: the text beside a part may hide what the part alone shows,
// such as a word between two edges, and a part what only all of them do. So the detectors
// look at both, and what they find in either counts: a refusal names the part where the
// first match starts, one marker stands for matches that overlap or touch, and a detector is
// named whichever look has found something for it.
func TestRequestPartsByThemselves(t *testing.T) {
	word := v1alpha1.GuardrailDetector{Name: "word", Pattern: `\bnightjar\b`}
	all := v1alpha1.GuardrailDetector{Name: "all", Pattern: `^nightjar$`}
	phrase := v1alpha1.GuardrailDetector{Name: "phrase", DenyList: []string{secret}}
	four := v1alpha1.GuardrailDetector{Name: "four", Pattern: `[0-9]{4}`}
	over := v1alpha1.GuardrailDetector{Name: "over", Pattern: `cnight`}
	for _, r := range rows() {
		for _, c := range []struct {
			name      string
			detectors []v1alpha1.GuardrailDetector
			// in are the texts of the parts, and out what a redaction leaves there.
			in, out [3]string
			// at is the part in which the first match starts, and names the detectors that
			// find something.
			at    int
			names string
		}{
			{"a word", []v1alpha1.GuardrailDetector{word}, [3]string{"abc", secret, "def"}, [3]string{"abc", mark, "def"}, 1, "word"},
			{"a whole part", []v1alpha1.GuardrailDetector{all}, [3]string{"abc", secret, "def"}, [3]string{"abc", mark, "def"}, 1, "all"},
			{"a phrase", []v1alpha1.GuardrailDetector{phrase}, [3]string{"abc", secret, "def"}, [3]string{"abc", mark, "def"}, 1, "phrase"},
			{"a word at the end", []v1alpha1.GuardrailDetector{word}, [3]string{"abc", "def", secret + " "}, [3]string{"abc", "def", mark + " "}, 2, "word"},
			{"a word in all parts alone", []v1alpha1.GuardrailDetector{word}, [3]string{"a night", "ja", "r b"}, [3]string{"a " + mark, mark, " b"}, 0, "word"},
			{
				"a word in all parts, and one in a part behind it",
				[]v1alpha1.GuardrailDetector{word},
				[3]string{"a night", "jar b", secret},
				[3]string{"a " + mark, " b", mark},
				0, "word",
			},
			{
				"a word in all parts, and one in a part before it",
				[]v1alpha1.GuardrailDetector{word},
				[3]string{secret, "a night", "jar"},
				[3]string{mark, "a " + mark, mark},
				0, "word",
			},
			{"matches that overlap", []v1alpha1.GuardrailDetector{four}, [3]string{"a 12", "3456 b", "."}, [3]string{"a " + mark, " b", "."}, 0, "four"},
			{"matches that touch", []v1alpha1.GuardrailDetector{word, over}, [3]string{"a", "cnight", secret}, [3]string{"a", mark, mark}, 1, "word,over"},
			{"a detector for each look", []v1alpha1.GuardrailDetector{all, over}, [3]string{"abc", secret, "def"}, [3]string{"ab" + mark, mark, "def"}, 0, "all,over"},
			{"no match in either", []v1alpha1.GuardrailDetector{word, all}, [3]string{"abc", "a nightjars", "def"}, [3]string{"abc", "a nightjars", "def"}, -1, ""},
		} {
			t.Run(r.name+"/"+c.name, func(t *testing.T) {
				before := fill(r.ask, c.in[:]...)
				for _, a := range []struct {
					action v1alpha1.GuardrailAction
					want   string
				}{{block, before}, {redact, fill(r.ask, c.out[:]...)}, {flag, before}} {
					cfg := &v1alpha1.AIGuardrailConfig{Action: &a.action, Detectors: c.detectors, Allow: []v1alpha1.GuardrailInput{reference}}
					x := modelcalltest.New(t, r.s.request(before))
					resp := ask(t.Context(), x, newPolicy(t, "guard", closed, cfg))
					if a.action == block && c.at >= 0 {
						if want := r.fields[c.at] + " holds text that a guardrail refuses"; resp == nil || resp.Code != CodeBlocked || resp.Detail != want {
							t.Errorf("block: the response is %+v, want RZ-AI-010 with the detail %q", resp, want)
						}
					} else if resp != nil {
						t.Errorf("%s: the response is %+v, want the request to go on", a.action, resp)
					}
					if got := x.Body(t); got != a.want {
						t.Errorf("%s: the body is\n%s\nwant\n%s", a.action, got, a.want)
					}
					names := ""
					if v, ok := x.Annotations[catalog.AttrGuardrailDetectors]; ok {
						names = v.String()
					}
					if names != c.names {
						t.Errorf("%s: the span names the detectors %q, want %q", a.action, names, c.names)
					}
				}
			})
		}
	}
}

// TestRequestAnotherKindBetween: a phrase is one with an empty text of another kind between
// its two halves, since the model reads nothing there. A text of another kind that says
// something keeps them apart.
func TestRequestAnotherKindBetween(t *testing.T) {
	const text, refusal = `{"type":"text","text":"@"}`, `{"type":"refusal","refusal":"@"}`
	said := func(between string) string {
		return chat(`{"role":"assistant","content":[` + text + `,` + between + `,` + text + `]}`)
	}
	item := func(between string) string {
		return `{"model":"chat","input":[{"role":"assistant","content":[{"type":"output_text","text":"@"},` + between + `,{"type":"output_text","text":"@"}]}]}`
	}
	for _, c := range []struct {
		name string
		s    surface
		// ask has the two halves of a phrase around a part of another kind.
		ask, field string
	}{
		{"the façade", named("the façade"), said(refusal), "messages[0].content[0].text"},
		{"Chat Completions", chatSurface(), said(refusal), "messages[0].content[0].text"},
		{"Mistral", named("Mistral"), said(`{"type":"thinking","thinking":[` + text + `]}`), "messages[0].content[0].text"},
		{"Responses, a refusal", named("Responses"), item(refusal), "input[0].content[0].text"},
		{"Responses, a thought", named("Responses"), item(`{"type":"reasoning_text","text":"@"}`), "input[0].content[0].text"},
		{
			"Messages", named("Messages"),
			`{"model":"chat","max_tokens":5,"messages":[{"role":"assistant","content":[` + text + `,{"type":"thinking","thinking":"@","signature":"c2ln"},` + text + `]}]}`,
			"messages[0].content[0].text",
		},
		{
			"generateContent", geminiSurface(), `{"contents":[{"role":"model","parts":[{"text":"@"},{"text":"@","thought":true},{"text":"@"}]}]}`,
			"contents[0].parts[0].text",
		},
		{
			"Converse", named("Converse"),
			`{"messages":[{"role":"assistant","content":[{"text":"@"},{"reasoningContent":{"reasoningText":{"text":"@","signature":"c2ln"}}},{"text":"@"}]}]}`,
			"messages[0].content[0].text",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			empty, says := fill(c.ask, "a night", "", "jar b"), fill(c.ask, "a night", "so", "jar b")
			x := modelcalltest.New(t, c.s.request(empty))
			resp := ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(block)))
			if want := c.field + " holds text that a guardrail refuses"; resp == nil || resp.Code != CodeBlocked || resp.Detail != want {
				t.Errorf("an empty part between: the response is %+v, want RZ-AI-010 with the detail %q", resp, want)
			}
			x = modelcalltest.New(t, c.s.request(empty))
			if resp = ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(redact))); resp != nil {
				t.Errorf("an empty part between: the response is %+v, want the request to go on", resp)
			}
			if got, want := x.Body(t), fill(c.ask, "a "+mark, "", " b"); got != want {
				t.Errorf("an empty part between: the body is\n%s\nwant\n%s", got, want)
			}
			x = modelcalltest.New(t, c.s.request(says))
			if resp = ask(t.Context(), x, newPolicy(t, "guard", closed, detectors(block))); resp != nil {
				t.Errorf("a part that says something between: the response is %+v, want the request to go on", resp)
			}
		})
	}
}

// TestRequestTextsApart: a phrase is none where something that the model reads stands
// between its two halves, or the end of the message.
func TestRequestTextsApart(t *testing.T) {
	const (
		one, two = `{"type":"text","text":"a night"}`, `{"type":"text","text":"jar b"}`
		image    = `{"type":"image_url","image_url":{"url":"data:image/png;base64,QQ=="}}`
		use      = `{"type":"tool_use","id":"t1","name":"f","input":{}}`
	)
	messages := func(messages string) string { return `{"model":"chat","max_tokens":5,"messages":[` + messages + `]}` }
	for _, c := range []struct {
		name string
		s    surface
		body string
	}{
		{"an image", chatSurface(), chat(`{"role":"user","content":[` + one + `,` + image + `,` + two + `]}`)},
		{"a tool call", named("Messages"), messages(`{"role":"assistant","content":[` + one + `,` + use + `,` + two + `]}`)},
		{"another role", chatSurface(), chat(`{"role":"user","content":[` + one + `]},{"role":"assistant","content":[` + two + `]}`)},
		{"another message of the same role", chatSurface(), chat(`{"role":"user","content":[` + one + `]},{"role":"user","content":[` + two + `]}`)},
		{"another result of a tool", named("Messages"), messages(
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[` + one + `]},{"type":"tool_result","tool_use_id":"t2","content":[` + two + `]}]}`)},
		{"another input", surface{dialect: v1alpha1.AIDialectOpenAI, path: "/v1/embeddings"}, `{"model":"chat","input":["a night","jar b"]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := detectors(block)
			cfg.Allow = []v1alpha1.GuardrailInput{media}
			x := modelcalltest.New(t, c.s.request(c.body))
			if resp := ask(t.Context(), x, newPolicy(t, "guard", closed, cfg)); resp != nil || len(decisions(x)) != 0 {
				t.Errorf("the response is %+v with the decisions %v, want the request to go on", resp, decisions(x))
			}
		})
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
		if ph == phase.OnResponse {
			x.Msg = &filtertest.Message{Code: http.StatusOK}
		}
		for _, cfg := range []*v1alpha1.AIGuardrailConfig{detectors(block), moderated(block, "asked")} {
			p := newPolicy(t, "guard", closed, cfg)
			if r := p.Handle(t.Context(), ph, x); r.Outcome != filter.CannotDecide || r.Code != CodeUndecided {
				t.Errorf("%s: %+v, want RZ-AI-014", ph, r)
			}
		}
	}
}
