// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestAnswer: every action on every text of a whole answer of each API that is one
// JSON document.
func TestAnswer(t *testing.T) {
	for _, s := range surfaces() {
		for n := range strings.Count(s.answer, "@") {
			t.Run(fmt.Sprintf("%s/%d", s.name, n), func(t *testing.T) {
				texts := func(text string) string { return fill(s.answer, only(s.answer, n, text, "fine")...) }
				before := texts("a Nightjar b")
				for _, c := range []struct {
					action v1alpha1.GuardrailAction
					want   string
				}{{block, ""}, {redact, texts(left(s.answer, n, "a "+mark+" b"))}, {flag, before}} {
					p := newPolicy(t, "guard", closed, detectors(c.action))
					x := modelcalltest.New(t, s.request(fill(s.ask, "fine")))
					x.Answer("application/json", before)
					resp := respond(t.Context(), x, p)
					if c.action == block {
						if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked || resp.Detail != "" {
							t.Errorf("block: the response is %+v, want 400 RZ-AI-010 without a detail", resp)
						}
					} else if resp != nil {
						t.Errorf("%s: the response is %+v, want the answer to go on", c.action, resp)
					}
					if got := x.Body(t); got != c.want {
						t.Errorf("%s: the body is\n%s\nwant\n%s", c.action, got, c.want)
					}
					if got, want := x.Call.Guardrails(), decided(phase.OnResponse, c.action); !slices.Equal(got, want) {
						t.Errorf("%s: the decisions are %v, want %v", c.action, got, want)
					}
				}
			})
		}
	}
}

// TestAnswerInLists: an answer that is one document may have a text in several strings,
// as Mistral cuts one where it cites. A client puts them together, so a match may go
// from one into the next. A block of its own is a text of its own, there as in a stream.
func TestAnswerInLists(t *testing.T) {
	const (
		generate = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
		converse = `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
		messages = `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"hello"}]}`
	)
	result := func(blocks string) string {
		return `{"output":{"message":{"role":"assistant","content":[{"toolResult":{"toolUseId":"t1","content":[` + blocks + `]}}]}},"stopReason":"end_turn"}`
	}
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		request string
		// answer has the two strings in the places of the @, and one says that they make
		// one text.
		answer string
		one    bool
	}{
		{
			"two parts of Gemini", v1alpha1.AIDialectGemini, generate,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"@"},{"text":"@"}]},"finishReason":"STOP","index":0}],"modelVersion":"m"}`, true,
		},
		{
			"two thoughts of Gemini", v1alpha1.AIDialectGemini, generate,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"@","thought":true},{"text":"@","thought":true},{"text":"fine"}]},"finishReason":"STOP","index":0}],"modelVersion":"m"}`, true,
		},
		{
			"around a call of Gemini", v1alpha1.AIDialectGemini, generate,
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"@"},{"functionCall":{"name":"f","args":{}}},{"text":"@"}]},"finishReason":"STOP","index":0}],"modelVersion":"m"}`, false,
		},
		{
			"around a reference of Mistral", v1alpha1.AIDialectMistral, chat(user("hello")),
			`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"text","text":"@"},` +
				`{"type":"reference","reference_ids":[1]},{"type":"text","text":"@"}]},"finish_reason":"stop"}]}`, true,
		},
		{
			"in a thought of Mistral", v1alpha1.AIDialectMistral, chat(user("hello")),
			`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"thinking","thinking":[{"type":"text","text":"@"},{"type":"text","text":"@"}]},` +
				`{"type":"text","text":"fine"}]},"finish_reason":"stop"}]}`, true,
		},
		{
			"two choices of Mistral", v1alpha1.AIDialectMistral, chat(user("hello")),
			`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"@"},"finish_reason":"stop"},{"index":1,"message":{"role":"assistant","content":"@"},"finish_reason":"stop"}]}`, false,
		},
		{
			"with citations of Converse", v1alpha1.AIDialectBedrock, converse,
			`{"output":{"message":{"role":"assistant","content":[{"citationsContent":{"content":[{"text":"@"},{"text":"@"}],"citations":[]}}]}},"stopReason":"end_turn"}`, true,
		},
		{
			"two blocks of Converse", v1alpha1.AIDialectBedrock, converse,
			`{"output":{"message":{"role":"assistant","content":[{"text":"@"},{"text":"@"}]}},"stopReason":"end_turn"}`, false,
		},
		{"in a result of Converse, around a number", v1alpha1.AIDialectBedrock, converse, result(`{"text":"@"},{"json":4111},{"text":"@"}`), true},
		{"in a result of Converse, around strings of JSON", v1alpha1.AIDialectBedrock, converse, result(`{"json":"fine"},{"text":"@"},{"json":"fine"},{"json":{"text":"fine"}},{"text":"@"},{"json":"fine"}`), true},
		{
			"in a result of Converse, around what it has found", v1alpha1.AIDialectBedrock, converse,
			result(`{"text":"@"},{"searchResult":{"source":"s","title":"t","content":[{"text":"fine"}]}},{"document":{"format":"txt","name":"d","source":{"text":"fine"}}},{"text":"@"}`), true,
		},
		{"two strings of JSON of Converse", v1alpha1.AIDialectBedrock, converse, result(`{"json":"@"},{"json":"@"}`), false},
		{"a text and a string of JSON of Converse", v1alpha1.AIDialectBedrock, converse, result(`{"text":"@"},{"json":"@"},{"text":"fine"}`), false},
		{"two texts that Converse has found", v1alpha1.AIDialectBedrock, converse, result(`{"searchResult":{"source":"s","title":"t","content":[{"text":"@"},{"text":"@"}]}}`), false},
		{
			"two blocks of Messages", v1alpha1.AIDialectAnthropic, messages,
			`{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"@"},{"type":"text","text":"@"}],"stop_reason":"end_turn"}`, false,
		},
	} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			t.Run(c.name+"/"+string(action), func(t *testing.T) {
				before := fill(c.answer, "a Night", "jar b")
				want, code, did := before, "", decided(phase.OnResponse, action)
				switch {
				case !c.one:
					did = nil
				case action == block:
					want, code = "", CodeBlocked
				case action == redact:
					want = fill(c.answer, "a "+mark, " b")
				}
				x := modelcalltest.New(t, modelcalltest.Request{Dialect: c.dialect, Body: c.request})
				x.Answer("application/json", before)
				resp, got := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(action))), ""
				if resp != nil {
					got = resp.Code
				}
				if got != code || x.Body(t) != want {
					t.Errorf("the client gets the code %q and\n%s\nwant %q and\n%s", got, x.Body(t), code, want)
				}
				if got := x.Call.Guardrails(); !slices.Equal(got, did) {
					t.Errorf("the decisions are %v, want %v", got, did)
				}
			})
		}
	}
}

// TestAnswerAsItsStream: the Policy finds the same in an answer that is one document, in
// its stream and in one that the Node holds, whatever stands between the texts of the
// blocks that a tool of Bedrock has answered with. The JSON of a block, and each string and
// number in it, is no piece of the text around it.
func TestAnswerAsItsStream(t *testing.T) {
	s := named("Converse")
	for _, c := range []struct {
		name   string
		blocks []string
		// want are the texts that a client reads behind redact, and found says that one of
		// them had a match.
		want  []string
		found bool
	}{
		{"over a number", []string{`{"text":"a Night"}`, `{"json":5}`, `{"text":"jar b"}`}, []string{"a " + mark + " b", "5"}, true},
		{"over what is no text", []string{`{"text":"a Night"}`, `{"json":true}`, `{"json":null}`, `{"json":[]}`, `{"text":"jar b"}`}, []string{"a " + mark + " b"}, true},
		{"over a string of JSON", []string{`{"text":"a Night"}`, `{"json":"fine"}`, `{"text":"jar b"}`}, []string{"a " + mark + " b", "fine"}, true},
		{
			"over a search result",
			[]string{`{"text":"a Night"}`, `{"searchResult":{"source":"s","title":"t","content":[{"text":"x"},{"text":"y"}]}}`, `{"text":"jar b"}`},
			[]string{"a " + mark + " b", "s", "t", "x", "y"},
			true,
		},
		{
			"over two types that take turns",
			[]string{`{"text":"a Ni"}`, `{"json":4}`, `{"text":"ght"}`, `{"json":"fine"}`, `{"text":"jar b"}`},
			[]string{"a " + mark + " b", "4", "fine"},
			true,
		},
		{"in a string of JSON", []string{`{"text":"a "}`, `{"json":"Nightjar"}`, `{"text":"b"}`}, []string{"a b", mark}, true},
		{"in a number", []string{`{"json":4111111111111111}`, `{"json":1}`}, []string{mark, "1"}, true},
		{"in a member of JSON that is called text", []string{`{"text":"a night"}`, `{"json":{"text":"a nightjar"}}`, `{"text":"ingale"}`}, []string{"a nightingale", "a " + mark}, true},
		{"in a text of a search result", []string{`{"text":"a night"}`, `{"searchResult":{"content":[{"text":"a nightjar"}]}}`, `{"text":"ingale"}`}, []string{"a nightingale", "a " + mark}, true},
		{"over two strings of JSON", []string{`{"json":"a night"}`, `{"json":"jar"}`}, []string{"a night", "jar"}, false},
		{"over numbers", []string{`{"json":4111}`, `{"json":1111}`, `{"json":1111}`, `{"json":1111}`}, []string{"4111", "1111", "1111", "1111"}, false},
		{
			"over numbers of one digit", append([]string{`{"json":4}`}, slices.Repeat([]string{`{"json":1}`}, 15)...),
			append([]string{"4"}, slices.Repeat([]string{"1"}, 15)...),
			false,
		},
		{"over a text and a string of JSON", []string{`{"text":"a night"}`, `{"json":"jar"}`, `{"text":"s"}`}, []string{"a nights", "jar"}, false},
		{"over a text and a member of JSON", []string{`{"text":"a night"}`, `{"json":{"text":"jar"}}`, `{"text":"s"}`}, []string{"a nights", "jar"}, false},
		{"over a text and one of a search result", []string{`{"text":"a night"}`, `{"searchResult":{"content":[{"text":"jar"}]}}`, `{"text":"s"}`}, []string{"a nights", "jar"}, false},
	} {
		document := `{"output":{"message":{"role":"assistant","content":[{"toolResult":{"content":[` + strings.Join(c.blocks, ",") + `]}}]}},"stopReason":"end_turn"}`
		frames := []string{`messageStart {"role":"assistant"}`, `contentBlockStart {"contentBlockIndex":0,"start":{"toolResult":{"status":"success"}}}`}
		for _, b := range c.blocks {
			frames = append(frames, `contentBlockDelta {"contentBlockIndex":0,"delta":{"toolResult":[`+b+`]}}`)
		}
		frames = append(frames, `contentBlockStop {"contentBlockIndex":0}`, `messageStop {"stopReason":"end_turn"}`, `metadata {"usage":{"inputTokens":1,"outputTokens":2,"totalTokens":3}}`)
		slices.Sort(c.want)
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			for _, way := range []string{"whole", "stream", "held"} {
				t.Run(c.name+"/"+string(action)+"/"+way, func(t *testing.T) {
					cfg, ph, request, sent := detectors(action), phase.OnResponse, s.streaming(), s.frame(t, frames)
					switch way {
					case "whole":
						request.Stream, sent = false, document
					case "stream":
						ph = phase.OnChunk
					default:
						cfg = buffered(cfg)
					}
					x, p := modelcalltest.New(t, request), newPolicy(t, "guard", closed, cfg)
					var got, code string
					var read client
					if way == "stream" {
						f := flow(t.Context(), t, x, s, frames, p)
						got, code, read = strings.Join(f.sent, ""), f.code, f.client
					} else {
						x.Answer(map[bool]string{true: array, false: s.media}[way == "whole"], sent)
						if resp := respond(t.Context(), x, p); resp != nil {
							code = resp.Code
						}
						switch got = x.Body(t); {
						case code != "":
						case way == "whole":
							read.whole = wholeTexts(t, x.Format(), got)
						default:
							read = s.read(t, x.Format(), got, true)
						}
					}
					var decisions []usage.Guardrail
					if c.found {
						decisions = decided(ph, action)
					}
					if got := x.Call.Guardrails(); !slices.Equal(got, decisions) {
						t.Errorf("the decisions are %v, want %v", got, decisions)
					}
					if c.found && action == block {
						if code != CodeBlocked {
							t.Errorf("the code is %q, want %s", code, CodeBlocked)
						}
						return
					}
					if action == flag && got != sent {
						t.Errorf("the client gets %q, want what the provider sent", got)
					}
					if action == flag && c.found {
						return
					}
					// The names of the members of a block are texts in a stream, which has it as a value.
					names := []string{"text", "json", "searchResult", "source", "title", "content"}
					texts := slices.DeleteFunc(slices.Concat(read.runs, read.whole), func(s string) bool { return slices.Contains(names, s) })
					if slices.Sort(texts); code != "" || !slices.Equal(texts, c.want) {
						t.Errorf("the client reads %q with the code %q, want %q", texts, code, c.want)
					}
				})
			}
		}
	}
}

// wholeTexts returns the texts of an answer that is one document as a client reads them.
func wholeTexts(t testing.TB, format dialect.Format, body string) []string {
	t.Helper()
	e, err := dialect.NewReader(format, dialect.FramingNone, dialect.AnswerOptions{}).Read([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := range e.Texts {
		next, first := e.Next(i)
		if !first {
			continue
		}
		text := string(e.TextBytes(nil, e.Texts[i]))
		for ; next >= 0; next, _ = e.Next(next) {
			text += string(e.TextBytes(nil, e.Texts[next]))
		}
		out = append(out, text)
	}
	return out
}

// buffered returns cfg with streaming: buffer.
func buffered(cfg *v1alpha1.AIGuardrailConfig) *v1alpha1.AIGuardrailConfig {
	cfg.Streaming = ptr(v1alpha1.GuardrailStreamingBuffer)
	return cfg
}

// redacted returns what a client reads with each match of the deny list replaced.
func redacted(c client) client {
	replace := strings.NewReplacer("Nightjar", mark, "nightjar", mark)
	for i := range c.runs {
		c.runs[i] = replace.Replace(c.runs[i])
	}
	for i := range c.whole {
		c.whole[i] = replace.Replace(c.whole[i])
	}
	return c
}

// TestAnswerHeldStream: every action on a stream of each API that the Node holds for
// streaming: buffer. The detectors read each text whole, wherever the provider has cut
// it, and the client gets nothing of a stream that is blocked.
func TestAnswerHeldStream(t *testing.T) {
	const text, args = "a Nightjar b", `{"q":"x nightjar y"}`
	for _, s := range surfaces() {
		for _, c := range []struct {
			name       string
			text, args []string
		}{
			{"in one piece", []string{text}, []string{args}},
			{"cut in two", []string{"a Night", "jar b"}, []string{`{"q":"x nig`, `htjar y"}`}},
			{"cut everywhere", cuts(text, 1), cuts(args, 1)},
		} {
			for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
				t.Run(s.name+"/"+c.name+"/"+string(action), func(t *testing.T) {
					body := s.frame(t, s.stream(c.text, c.args))
					x := modelcalltest.New(t, s.streaming())
					x.Answer(s.media, body)
					resp := respond(t.Context(), x, newPolicy(t, "guard", closed, buffered(detectors(action))))
					switch got := x.Body(t); action {
					case block:
						if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked || got != "" {
							t.Errorf("the response is %+v with the body %q, want 400 RZ-AI-010 alone", resp, got)
						}
					case redact:
						want := redacted(s.read(t, x.Format(), body, true))
						if f := s.read(t, x.Format(), got, true); resp != nil || !slices.Equal(f.runs, want.runs) || !slices.Equal(f.whole, want.whole) {
							t.Errorf("the client reads %q and %q with the response %+v, want %q and %q", f.runs, f.whole, resp, want.runs, want.whole)
						}
					default:
						if resp != nil || got != body {
							t.Errorf("the client gets %q with the response %+v, want what the provider sent", got, resp)
						}
					}
					if got, want := x.Call.Guardrails(), decided(phase.OnResponse, action); !slices.Equal(got, want) {
						t.Errorf("the decisions are %v, want %v", got, want)
					}
				})
			}
		}
	}
}

// TestHeldStreamGoesOut: a stream that the Node has held goes to the client as
// onResponse has left it, through the onChunk Policies, whichever of them has asked for
// streaming: buffer. What onResponse has decided about is not looked at again.
func TestHeldStreamGoesOut(t *testing.T) {
	incremental := detectors(redact)
	for _, s := range surfaces() {
		body := s.frame(t, s.stream([]string{"a Night", "jar b"}, []string{`{"q":"x nig`, `htjar y"}`}))
		for _, c := range []struct {
			name           string
			gateway, route *v1alpha1.AIGuardrailConfig
			// want is what the two make of the stream.
			want []v1alpha1.GuardrailAction
		}{
			{"the Gateway buffers", buffered(detectors(redact)), incremental, []v1alpha1.GuardrailAction{redact}},
			{"the Route buffers", incremental, buffered(detectors(redact)), []v1alpha1.GuardrailAction{redact}},
			{"both buffer", buffered(detectors(flag)), buffered(detectors(flag)), []v1alpha1.GuardrailAction{flag, flag}},
			{"a provider is asked", incremental, buffered(moderated(flag, "asked")), []v1alpha1.GuardrailAction{redact}},
		} {
			for _, mode := range []v1alpha1.FailureMode{closed, open} {
				t.Run(s.name+"/"+c.name+"/"+string(mode), func(t *testing.T) {
					acc := &modelcalltest.Accounts{}
					r := s.streaming()
					r.Options.Accounts = acc
					x := modelcalltest.New(t, r)
					x.Answer(s.media, body)
					gateway, route := newPolicy(t, "gateway", mode, c.gateway), newPolicy(t, "route", mode, c.route)
					if resp := respond(t.Context(), x, gateway, route); resp != nil {
						t.Fatalf("the response is %+v, want the stream to go on", resp)
					}
					held, asked := x.Body(t), len(acc.Moderations)
					out := x.Replay(t.Context(), t, route, gateway)
					if got := strings.Join(out.Sent, ""); got != held || out.Ended || out.Undecided != nil {
						t.Errorf("the client gets\n%q\nended %v with the code %q, undecided %+v, want\n%q", got, out.Ended, out.Code, out.Undecided, held)
					}
					want := s.read(t, x.Format(), body, true)
					if c.want[0] == redact {
						want = redacted(want)
					}
					if f := s.read(t, x.Format(), held, true); !slices.Equal(f.runs, want.runs) || !slices.Equal(f.whole, want.whole) {
						t.Errorf("the client reads %q and %q, want %q and %q", f.runs, f.whole, want.runs, want.whole)
					}
					var did []v1alpha1.GuardrailAction
					for _, g := range x.Call.Guardrails() {
						did = append(did, v1alpha1.GuardrailAction(g.Action))
						if g.Phase != phase.OnResponse {
							t.Errorf("the decision %v is one of another Phase than onResponse", g)
						}
					}
					if !slices.Equal(did, c.want) || len(gateway.failed)+len(route.failed) != 0 || len(acc.Moderations) != asked {
						t.Errorf("the decisions are %v, the failures %+v and %+v and the questions %d and %d more, want %v and nothing behind onResponse",
							did, gateway.failed, route.failed, asked, len(acc.Moderations)-asked, c.want)
					}
				})
			}
		}
	}
}

// TestAnswerReplayed: a completion of the Semantic Cache is read like one that a
// provider has just written, as a document and as a stream: other detectors may have
// looked at it when it was stored, or none.
func TestAnswerReplayed(t *testing.T) {
	s := chatSurface()
	for _, streamed := range []bool{false, true} {
		for _, action := range []v1alpha1.GuardrailAction{block, redact, flag} {
			t.Run(fmt.Sprintf("%s/streamed %v", action, streamed), func(t *testing.T) {
				r, contentType, body := s.request(fill(s.ask, "fine")), "application/json", fill(s.answer, "a nightjar")
				want := fill(s.answer, "a "+mark)
				if streamed {
					r, contentType = s.streaming(), s.media
					body, want = s.frame(t, s.stream([]string{"a nightjar"}, nil)), s.frame(t, s.stream([]string{"a " + mark}, nil))
				}
				x := modelcalltest.New(t, r)
				x.Call.Cached(usage.CacheHit, &modelcall.Hit{})
				x.Answer(contentType, body)
				resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(action)))
				switch got := x.Body(t); {
				case action == block:
					if resp == nil || resp.Status != http.StatusBadRequest || resp.Code != CodeBlocked {
						t.Errorf("the response is %+v, want 400 RZ-AI-010", resp)
					}
				case action == flag && got != body, action == redact && got != want, resp != nil:
					t.Errorf("the client gets %q with the response %+v, want %q", got, resp, want)
				}
				if got, want := x.Call.Guardrails(), decided(phase.OnResponse, action); !slices.Equal(got, want) {
					t.Errorf("the decisions are %v, want %v", got, want)
				}
			})
		}
	}
}

// TestAnswerTooLarge: an answer that takes more memory than the Node allows for one is
// 502 RZ-AI-013 under either failureMode, as a document and as a stream, and no
// decision of the Policy.
func TestAnswerTooLarge(t *testing.T) {
	s := chatSurface()
	limits := modelcalltest.Limits()
	limits.ResponseBody = 256
	for name, body := range map[string][2]string{
		"a document": {"application/json", fill(s.answer, strings.Repeat("a bird ", 1000))},
		"a stream":   {s.media, s.frame(t, s.stream(slices.Repeat([]string{"a bird "}, 100), nil))},
	} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			r := s.request(fill(s.ask, "fine"))
			if body[0] == s.media {
				r = s.streaming()
			}
			r.Options.Limits = limits
			x := modelcalltest.New(t, r)
			x.Answer(body[0], body[1])
			p := newPolicy(t, "guard", mode, buffered(detectors(redact)))
			if resp := respond(t.Context(), x, p); resp == nil || resp.Status != http.StatusBadGateway || resp.Code != "RZ-AI-013" {
				t.Errorf("%s under %s: the response is %+v, want 502 RZ-AI-013", name, mode, resp)
			}
			if got := x.Call.Guardrails(); len(got) != 0 || len(p.failed) != 0 {
				t.Errorf("%s under %s: the decisions are %v and the failures %+v, want none", name, mode, got, p.failed)
			}
		}
	}
}

// TestAnswerOfNoModel: what the Node or a provider answers in the place of a
// completion is not looked at.
func TestAnswerOfNoModel(t *testing.T) {
	s := chatSurface()
	for _, c := range []struct {
		name string
		r    modelcalltest.Request
		msg  filtertest.Message
	}{
		{"an answer of the Node", s.request(fill(s.ask, "fine")), filtertest.Message{Code: http.StatusOK, Gen: true}},
		{"an error of the provider", s.request(fill(s.ask, "fine")), filtertest.Message{Code: http.StatusTooManyRequests}},
		{"vectors", modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":"a"}`}, filtertest.Message{Code: http.StatusOK}},
	} {
		x := modelcalltest.New(t, c.r)
		c.msg.Raw = []byte(`{"error":{"message":"a nightjar"}}`)
		x.Msg = &c.msg
		p := newPolicy(t, "guard", closed, detectors(block))
		if resp := respond(t.Context(), x, p); resp != nil || len(p.failed) != 0 || len(x.Call.Guardrails()) != 0 {
			t.Errorf("%s: the response is %+v, the failures %+v and the decisions %v, want it to go on", c.name, resp, p.failed, x.Call.Guardrails())
		}
	}
}

// TestAnswerUnread: an answer that is none of the API is one that the Policy cannot
// decide about, 502 RZ-AI-014 or let through as failureMode says.
func TestAnswerUnread(t *testing.T) {
	s := chatSurface()
	for name, body := range map[string][2]string{
		"no JSON":        {"application/json", `<html>a nightjar</html>`},
		"cut off":        {"application/json", fill(s.answer, "a nightjar")[:90]},
		"a broken event": {s.media, "data: {\"choices\":[{\n\n"},
	} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			r := s.request(fill(s.ask, "fine"))
			if body[0] == s.media {
				r = s.streaming()
			}
			x := modelcalltest.New(t, r)
			x.Answer(body[0], body[1])
			p := newPolicy(t, "guard", mode, detectors(block))
			resp := respond(t.Context(), x, p)
			if mode == closed && (resp == nil || resp.Status != http.StatusBadGateway || resp.Code != CodeUndecided) || mode == open && (resp != nil || x.Body(t) != body[1]) {
				t.Errorf("%s under %s: the response is %+v, want 502 RZ-AI-014 under closed and the answer under open", name, mode, resp)
			}
			if why := (*reason)(nil); len(p.failed) != 1 || !errors.As(p.failed[0].Err, &why) || why.ErrorType() != errTypeInput {
				t.Errorf("%s under %s: the failures are %+v, want one of the input", name, mode, p.failed)
			}
		}
	}
}

// strange returns an answer of the surface, and the events of a stream, that have the
// text in a shape that the documentation of no provider has.
func strange(s surface, text string) (answer string, events []string) {
	text = quote(text)
	var event string
	switch {
	case s.path == "/v1/responses":
		answer = `{"id":"r1","object":"response","status":"completed","model":"m","output":[{"type":"poem","verses":[{"line":` + text + `}]}]}`
		event = `{"type":"response.poem.added","sequence_number":1,"output_index":0,"poem":{"line":` + text + `}}`
	case s.dialect == v1alpha1.AIDialectAnthropic:
		answer = `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"poem","verses":[` + text + `]}],"stop_reason":"end_turn"}`
		event = `{"type":"content_block_start","index":5,"content_block":{"type":"poem","verses":[` + text + `]}}`
	case s.dialect == v1alpha1.AIDialectGemini:
		answer = `{"candidates":[{"content":{"role":"model","parts":[{"poem":{"line":` + text + `}}]},"finishReason":"STOP","index":0}],"modelVersion":"m"}`
		event = parts(false, `{"poem":{"line":`+text+`}}`)
	case s.dialect == v1alpha1.AIDialectBedrock:
		answer = `{"output":{"message":{"role":"assistant","content":[{"poem":{"line":` + text + `}}]}},"stopReason":"end_turn"}`
		event = `contentBlockStart {"contentBlockIndex":5,"start":{"poem":{"line":` + text + `}}}`
	case s.dialect == v1alpha1.AIDialectOllama:
		answer = `{"model":"m","message":{"role":"assistant","content":"","poem":{"line":` + text + `}},"done":true}`
		event = strings.Replace(answer, `"done":true`, `"done":false`, 1)
	default:
		answer = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","poem":{"line":` + text + `}},"finish_reason":"stop"}]}`
		event = chunkOf(`{"poem":{"line":`+text+`}}`, "null")
	}
	return answer, slices.Insert(s.stream([]string{"fine"}, nil), 1, event)
}

// TestAnswerOfAnotherShape: the detectors read what a model writes in a shape that a
// provider has added since the release was built, in a whole answer and in an event.
func TestAnswerOfAnotherShape(t *testing.T) {
	for _, s := range surfaces() {
		t.Run(s.name, func(t *testing.T) {
			answer, events := strange(s, "a nightjar b")
			marked, _ := strange(s, "a "+mark+" b")
			for _, action := range []v1alpha1.GuardrailAction{block, redact} {
				x := modelcalltest.New(t, s.request(fill(s.ask, "fine")))
				x.Answer("application/json", answer)
				resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(action)))
				if got := x.Body(t); action == block && (resp == nil || resp.Code != CodeBlocked) || action == redact && (resp != nil || got != marked) {
					t.Errorf("%s: the response is %+v and the body %q", action, resp, got)
				}

				x = modelcalltest.New(t, s.streaming())
				f := flow(t.Context(), t, x, s, events, newPolicy(t, "guard", closed, detectors(action)))
				if got := strings.Join(f.sent, ""); strings.Contains(got, secret) || action == block && f.code != CodeBlocked || action == redact && !strings.Contains(got, "a "+mark+" b") {
					t.Errorf("%s: the client gets %q and the code %q", action, got, f.code)
				}
			}
		})
	}

	// A member that is there twice hides nothing, whichever of the two a client takes.
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat(user("a"))})
	x.Answer("application/json", `{"choices":[{"index":0,"message":{"content":"a nightjar","content":"a bird"}}]}`)
	if resp := respond(t.Context(), x, newPolicy(t, "guard", closed, detectors(block))); resp == nil || resp.Code != CodeBlocked {
		t.Errorf("a member twice: the response is %+v, want RZ-AI-010", resp)
	}
}

// TestAnswerOfTwoPolicies: a guardrail of the Gateway sees an answer as that of the
// Route has left it. Each decides for itself, and a block of the first is no answer
// for the second one.
func TestAnswerOfTwoPolicies(t *testing.T) {
	const written = "a nightjar with " + card + ", b"
	only := func(action v1alpha1.GuardrailAction, i int) *v1alpha1.AIGuardrailConfig {
		cfg := detectors(action)
		cfg.Detectors = cfg.Detectors[i : i+1]
		return cfg
	}
	guard := func(policy string, action v1alpha1.GuardrailAction) usage.Guardrail {
		return usage.Guardrail{Policy: policy, Phase: phase.OnResponse, Action: usage.GuardrailAction(action)}
	}
	s := chatSurface()
	for _, c := range []struct {
		name           string
		gateway, route *v1alpha1.AIGuardrailConfig
		code, want     string
		decisions      []usage.Guardrail
	}{
		{
			"both redact", only(redact, 0), only(redact, 1), "", "a " + mark + " with " + mark + ", b",
			[]usage.Guardrail{guard("route", redact), guard("gateway", redact)},
		},
		{"both redact the same", only(redact, 0), only(redact, 0), "", "a " + mark + " with " + card + ", b", []usage.Guardrail{guard("route", redact)}},
		{"the one of the Route redacts and the other blocks the same", only(block, 0), only(redact, 0), "", "a " + mark + " with " + card + ", b", []usage.Guardrail{guard("route", redact)}},
		{
			"the one of the Route redacts and the other blocks", only(block, 0), only(redact, 1), CodeBlocked, "",
			[]usage.Guardrail{guard("route", redact), guard("gateway", block)},
		},
		{"the one of the Route blocks", only(redact, 0), only(block, 1), CodeBlocked, "", []usage.Guardrail{guard("route", block)}},
		{"both flag", only(flag, 0), only(flag, 1), "", written, []usage.Guardrail{guard("route", flag), guard("gateway", flag)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, s.request(fill(s.ask, "fine")))
			x.Answer("application/json", fill(s.answer, written, "fine"))
			resp := respond(t.Context(), x, newPolicy(t, "gateway", closed, c.gateway), newPolicy(t, "route", closed, c.route))
			if code := ""; resp != nil && resp.Code != c.code || resp == nil && c.code != code {
				t.Errorf("the response is %+v, want the code %q", resp, c.code)
			}
			if got := x.Body(t); c.code == "" && got != fill(s.answer, c.want, "fine") {
				t.Errorf("the body is\n%s\nwant\n%s", got, fill(s.answer, c.want, "fine"))
			}
			if got := x.Call.Guardrails(); !slices.Equal(got, c.decisions) {
				t.Errorf("the decisions are %v, want %v", got, c.decisions)
			}
		})
	}
}
