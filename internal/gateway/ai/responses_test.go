// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// facadeAPI is an API of the façade in which a model answers.
type facadeAPI struct {
	name string
	// ask returns a request for the model chat, streamed or not, with more members.
	ask func(stream bool, more string) request
	// read reads what the client has got of the answer.
	read func(t *testing.T, got string, stream bool) completion
}

// facades are the two APIs of the façade.
func facades() []facadeAPI {
	streamed := func(stream bool, more string) string {
		if !stream {
			return more
		}
		return strings.TrimSuffix(`"stream":true,`+more, ",")
	}
	return []facadeAPI{
		{"chat", func(stream bool, more string) request { return request{body: chat(streamed(stream, more))} }, readChat},
		{"responses", func(stream bool, more string) request { return respond(streamed(stream, more)) }, readResponses},
	}
}

// surface is where a provider of the dialect of an operation can answer, and a request that
// it answers there.
type surface struct {
	name string
	// native is the dialect of its API, "" for the façade.
	native v1alpha1.AIDialect
	q      request
}

// surfacesOf returns those of o: the API of the provider, and both of the façade, which asks
// for Converse and never for InvokeModel.
func surfacesOf(o operation) []surface {
	out := []surface{{"native", o.dialect, o.q}}
	if o.invokes() {
		return out
	}
	for _, api := range facades() {
		out = append(out, surface{"façade " + api.name, "", api.ask(o.stream, "")})
	}
	return out
}

// respond is a request of the Responses API for the model chat, with more members.
func respond(more string) request {
	if more != "" {
		more = "," + more
	}
	return request{path: "/v1/responses", body: `{"model":"chat","input":"Say hello."` + more + `}`}
}

// readAnswer reads got, a response or its stream. One that the Node has written itself has
// nothing that OpenAI would not send.
func readAnswer(t *testing.T, got string, stream bool) *aiclient.Reader {
	t.Helper()
	c := &aiclient.Reader{}
	c.ReadAll([]byte(got), stream)
	if c.Final == nil && c.Problem == nil {
		t.Fatalf("the answer has no end: %s", got)
	}
	if id := aiclient.String(c.Final, "id"); c.Final == nil || strings.HasPrefix(id, "resp_ruralz_") {
		c.Check(t, "the answer")
	}
	return c
}

// readResponses reads it as readChat reads a completion: what the model says, why it stops,
// in the words of Chat Completions, and the usage.
func readResponses(t *testing.T, got string, stream bool) completion {
	t.Helper()
	c := readAnswer(t, got, stream)
	out := completion{text: c.Text()}
	details, _ := c.Final["incomplete_details"].(map[string]any)
	switch status, reason := aiclient.String(c.Final, "status"), aiclient.String(details, "reason"); {
	case status == "completed":
		out.finish = "stop"
	case reason == "max_output_tokens":
		out.finish = "length"
	default:
		out.finish = reason
	}
	if u, some := c.Final["usage"].(map[string]any); some {
		in, _ := u["input_tokens"].(float64)
		of, _ := u["output_tokens"].(float64)
		out.usage = &struct {
			Prompt int64 `json:"prompt_tokens"`
			Output int64 `json:"completion_tokens"`
		}{int64(in), int64(of)}
	}
	return out
}

// TestFacadePassesToOpenAI: a provider of openai gets the client's own bytes from the façade,
// with nothing but the edits of docs/architecture/06-ai-llm-gateway.md "Native
// passthrough", and the client gets its answer byte for byte, in both APIs.
func TestFacadePassesToOpenAI(t *testing.T) {
	for _, o := range operations() {
		if o.dialect != v1alpha1.AIDialectOpenAI {
			continue
		}
		t.Run(o.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", o.dialect)
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			from, to := g.recorded(o)
			for _, size := range []int{len(from), 700, 1} {
				g.enqueue("acme", mockai.Answer{Raw: &mockai.Raw{Writes: pieces(from, size)}})
				s := g.send(r, o.q)
				if s.status() != http.StatusOK || s.code() != "" || !bytes.Equal(s.got.Bytes(), to) {
					t.Errorf("answered %d %s in pieces of %d bytes\n%q, want\n%q", s.status(), s.code(), size, s.got.Bytes(), to)
				}
				if got := s.records[0].Attempts; len(got) != 1 || got[0].Settlement != usage.SettlementReported || got[0].Usage != (ai.Usage{Input: 2, Output: 4}) {
					t.Errorf("the record holds %+v, want the usage that the provider reports", got)
				}
			}
			if c := g.call("acme", 1); c.URI != o.target || string(c.Body) != o.body {
				t.Errorf("the provider reads at %s\n%s, want at %s\n%s", c.URI, c.Body, o.target, o.body)
			}
		})
	}
}

// TestFacadeResponses: a client of the façade speaks the Responses API to a provider of any
// dialect, streamed and not. One of another API than that of OpenAI gets a request of its
// own, and the client a response of the Node, which keeps none of it.
func TestFacadeResponses(t *testing.T) {
	targets := map[v1alpha1.AIDialect][2]string{
		v1alpha1.AIDialectOpenAI:    {"/v1/responses", "/v1/responses"},
		v1alpha1.AIDialectAnthropic: {"/v1/messages", "/v1/messages"},
		v1alpha1.AIDialectGemini:    {"/v1beta/models/acme-model:generateContent", "/v1beta/models/acme-model:streamGenerateContent?alt=sse"},
		v1alpha1.AIDialectBedrock:   {"/model/anthropic.claude-acme/converse", "/model/anthropic.claude-acme/converse-stream"},
		v1alpha1.AIDialectMistral:   {"/v1/chat/completions", "/v1/chat/completions"},
		v1alpha1.AIDialectOllama:    {"/v1/chat/completions", "/v1/chat/completions"},
	}
	for _, d := range dialects() {
		for i, stream := range []bool{false, true} {
			name := map[bool]string{false: "a document", true: "a stream"}[stream]
			t.Run(string(d)+", "+name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", d)
				s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), facades()[1].ask(stream, ""))
				if s.status() != http.StatusOK || s.code() != "" {
					t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
				}
				want := map[bool]string{false: "application/json", true: "text/event-stream"}[stream]
				if got := s.u.Header.Get("Content-Type"); !strings.HasPrefix(got, want) {
					t.Errorf("the client gets %s, want %s", got, want)
				}
				if got := readResponses(t, s.got.String(), stream); got.text != hello || got.finish != "stop" || got.usage == nil || got.usage.Prompt != 2 || got.usage.Output != 4 {
					t.Errorf("the client reads %+v (usage %+v), want %q with 2 and 4 tokens", got, got.usage, hello)
				}
				if a := s.records[0].Attempts; len(a) != 1 || a[0].Settlement != usage.SettlementReported || a[0].Usage != (ai.Usage{Input: 2, Output: 4}) {
					t.Errorf("the record holds %+v, want the usage that the provider reports", a)
				}
				c := g.call("acme", 0)
				if want := targets[d][i]; c.URI != want || c.Model != g.modelAt("acme") || c.Auth != mockai.AuthKey {
					t.Errorf("the provider is asked at %s for %q by %q, want %s, its own model and the key of the account", c.URI, c.Model, c.Auth, want)
				}
				if d == v1alpha1.AIDialectOpenAI {
					return
				}
				final := readAnswer(t, s.got.String(), stream).Final
				if id := aiclient.String(final, "id"); !strings.HasPrefix(id, "resp_ruralz_") || final["store"] != false || final["previous_response_id"] != nil {
					t.Errorf("the client reads the response %s, stored: %v", id, final["store"])
				}
				if !json.Valid(c.Body) || strings.Contains(string(c.Body), `"input"`) || !strings.Contains(string(c.Body), "Say hello.") {
					t.Errorf("the provider reads %s, want the words of the client in its own API", c.Body)
				}
			})
		}
	}
}

// TestResponsesEndWithAProblem: a stream that ends behind some content, for whatever reason,
// ends with an event of the name error, whose number follows that of the last event that the
// client has got, and no other candidate is asked
// (docs/architecture/06-ai-llm-gateway.md "Error answers").
func TestResponsesEndWithAProblem(t *testing.T) {
	type end struct {
		name   string
		answer mockai.Answer
		chunk  func(filter.Chunk)
		code   string
	}
	fault := func(kind mockai.FaultKind) mockai.Answer {
		return mockai.Answer{Text: []string{"one ", "two ", "three"}, Fault: &mockai.Fault{At: mockai.AfterPiece(2), Kind: kind}}
	}
	for _, d := range dialects() {
		report := fault(mockai.Report)
		if d != v1alpha1.AIDialectMistral {
			report.Fault.Failure = mockai.Broken
		}
		for _, tc := range []end{
			{"a provider that breaks off", fault(mockai.Cut), nil, "RZ-AI-009"},
			{"a provider that ends too early", fault(mockai.Quit), nil, "RZ-AI-009"},
			{"a provider that reports an error", report, nil, "RZ-AI-009"},
			{"more than the cap", mockai.Answer{Text: append([]string{"one ", "two "}, words(50)...)}, nil, "RZ-AI-008"},
			{"a Policy", mockai.Answer{Text: []string{"one ", "two ", "three"}}, func(c filter.Chunk) {
				if bytes.Contains(c.Data(), []byte("two ")) {
					c.End("RZ-AI-010")
				}
			}, "RZ-AI-010"},
		} {
			t.Run(string(d)+", "+tc.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", d)
				g.provider("second", d)
				g.enqueue("acme", tc.answer)
				q := respond(`"stream":true`)
				q.chunk = tc.chunk
				s := g.send(g.route(setup{options: Options{Chunks: tc.chunk != nil}, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, retryOn: anyFailure}), q)
				if got := s.attempts(); s.status() != http.StatusOK || s.code() != tc.code || !slices.Equal(got, []string{"acme interrupted"}) {
					t.Fatalf("answered %d, ended with %q (%v) after %v, want %s", s.status(), s.code(), s.over, got, tc.code)
				}
				c, text := &aiclient.Reader{}, chatText(t, s.got.String())
				if c.ReadAll(s.got.Bytes(), true); d != v1alpha1.AIDialectOpenAI {
					c.Check(t, "the stream")
				}
				if c.Problem == nil || c.Problem["code"] != tc.code || !strings.HasPrefix(text, "one two ") || strings.Contains(text, "three") {
					t.Errorf("the client reads %q, and then %v", text, c.Problem)
				}
				numbered(t, s.got.String())
			})
		}
	}
}

// numbered fails where the events in got do not have the numbers from 0 on.
func numbered(t *testing.T, got string) {
	t.Helper()
	for i, d := range data(got) {
		var event struct {
			Number *int `json:"sequence_number"`
		}
		if err := json.Unmarshal([]byte(d), &event); err != nil || event.Number == nil || *event.Number != i {
			t.Errorf("event %d is %s (%v)", i, d, err)
		}
	}
}

// TestResponsesFallBack: until there is content another candidate can answer, one of another
// dialect too, and the client gets a whole stream of that alone.
func TestResponsesFallBack(t *testing.T) {
	for i, d := range dialects() {
		second := dialects()[(i+1)%len(dialects())]
		for _, kind := range []mockai.FaultKind{mockai.Cut, mockai.Quit, mockai.Report} {
			t.Run(string(d)+", "+string(kind)+", then "+string(second), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", d)
				g.provider("second", second)
				g.enqueue("acme", mockai.Answer{Text: []string{"one "}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: kind}})
				s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, retryOn: anyFailure}), respond(`"stream":true`))
				if got := s.attempts(); !slices.Equal(got, []string{"acme interrupted", "second reported"}) || s.code() != "" {
					t.Fatalf("ended with %q after %v, want an answer of the second", s.code(), got)
				}
				got := s.got.String()
				if read := readResponses(t, got, true); read.text != hello || strings.Contains(got, "one ") || strings.Contains(got, "acme-model") {
					t.Errorf("the client reads %s, want nothing of the first candidate", got)
				}
				numbered(t, got)
			})
		}
	}
}

// claude is a stream of anthropic with the blocks, which breaks off behind them
// where whole is not set.
func claude(whole bool, blocks ...string) mockai.Answer {
	var b strings.Builder
	say := func(name, document string) { fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", name, document) }
	say("message_start", `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":2,"output_tokens":1}}}`)
	for i, block := range blocks {
		say("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, i, block))
		if whole || i < len(blocks)-1 {
			say("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i))
		}
	}
	if whole {
		say("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`)
		say("message_stop", `{"type":"message_stop"}`)
	}
	return raw(b.String(), "Content-Type", "text/event-stream")
}

// TestResponsesHeldEvents: no more than 64 KiB of events wait for the first content, and what
// the two events in front of them repeat of the request is not counted, so that a long
// request commits its answer no sooner than a short one
// (docs/architecture/06-ai-llm-gateway.md "Streaming").
func TestResponsesHeldEvents(t *testing.T) {
	hidden := `{"type":"redacted_thinking","data":"` + strings.Repeat("a", 30_000) + `"}`
	for _, tc := range []struct {
		name string
		// long is the length of the instructions, which both of the first events repeat.
		long      int
		blocks    []string
		committed bool
	}{
		{"a short request", 10, []string{`{"type":"thinking","thinking":"","signature":""}`}, false},
		{"a long one", 50 << 10, []string{`{"type":"thinking","thinking":"","signature":""}`}, false},
		{"a short one behind encrypted reasoning", 10, []string{hidden, hidden, hidden}, false},
		{"a long one behind encrypted reasoning", 50 << 10, []string{hidden, hidden, hidden}, false},
		{"a short one behind more than 64 KiB", 10, []string{hidden, hidden, hidden, hidden}, true},
		{"a long one behind more than 64 KiB", 50 << 10, []string{hidden, hidden, hidden, hidden}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.env.Limits.Chunk = 1 << 20 // the last event repeats all of them
			g.provider("acme", v1alpha1.AIDialectAnthropic)
			g.provider("second", v1alpha1.AIDialectAnthropic)
			g.enqueue("acme", claude(false, tc.blocks...))
			s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}),
				respond(`"stream":true,"include":["reasoning.encrypted_content"],"instructions":"`+strings.Repeat("a", tc.long)+`"`))
			want, code := []string{"acme interrupted", "second reported"}, ""
			if tc.committed {
				want, code = want[:1], "RZ-AI-009"
			}
			if got := s.attempts(); !slices.Equal(got, want) || s.code() != code {
				t.Errorf("ended with %q after %v, want %q after %v", s.code(), got, code, want)
			}
			c := readAnswer(t, s.got.String(), true)
			if got := aiclient.String(c.First, "instructions"); len(got) != tc.long || (c.Problem != nil) != tc.committed {
				t.Errorf("the client reads instructions of %d bytes, and the problem %v", len(got), c.Problem)
			}
		})
	}
}

// TestResponsesTooLong: no event of a stream is longer than limits.maxChunkBytes, and the
// last one of Responses repeats the whole answer, as the first two do the request. So a
// request that leaves no room for an answer is not one for a candidate of another API, and
// an answer that grows too long ends with RZ-RT-013, or goes to the next candidate while
// there is no content yet. A document has no such bound
// (docs/architecture/06-ai-llm-gateway.md "Streaming").
func TestResponsesTooLong(t *testing.T) {
	const openai, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	long := slices.Repeat([]string{strings.Repeat("a", 1<<10)}, 70)
	document := raw(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"`+strings.Join(long, "")+
		`"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":4}}`, "Content-Type", "application/json")
	instructions := `"instructions":"` + strings.Repeat("b", 64<<10) + `"`
	for _, tc := range []struct {
		name string
		// second is the dialect of another candidate, "" for none.
		second   v1alpha1.AIDialect
		more     string
		answer   mockai.Answer
		status   int
		code     string
		attempts []string
		// field is what the refusal is about, and says what the client reads.
		field, says string
	}{
		{
			name: "a long request for a stream", more: `"stream":true,` + instructions,
			status: 400, code: "RZ-AI-002", field: "stream",
		},
		{
			name: "a long request for a stream, and a candidate of openai", second: openai, more: `"stream":true,` + instructions,
			status: 200, attempts: []string{"second reported"}, says: hello,
		},
		{
			name: "a long request for a document", more: instructions,
			status: 200, attempts: []string{"acme reported"}, says: hello,
		},
		{
			name: "a long answer", second: anthropic, more: `"stream":true`, answer: mockai.Answer{Text: long},
			status: 200, code: "RZ-RT-013", attempts: []string{"acme interrupted"}, says: long[0],
		},
		{
			name: "a long answer as a document", answer: mockai.Answer{Text: long},
			status: 200, attempts: []string{"acme reported"}, says: strings.Join(long, ""),
		},
		{
			name: "a long document for a stream", more: `"stream":true`, answer: document,
			status: 502, code: "RZ-RT-013", attempts: []string{"acme reported"},
		},
		{
			name: "a long document for a stream, and another candidate", second: anthropic, more: `"stream":true`, answer: document,
			status: 200, attempts: []string{"acme reported", "second reported"}, says: hello,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", anthropic)
			names := []string{"acme"}
			if tc.second != "" {
				g.provider("second", tc.second)
				names = append(names, "second")
			}
			if tc.answer.Text != nil || tc.answer.Raw != nil {
				g.enqueue("acme", tc.answer)
			}
			s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))}), names...)}}), respond(tc.more))
			if got := s.attempts(); s.status() != tc.status || s.code() != tc.code || !slices.Equal(got, tc.attempts) {
				t.Fatalf("answered %d, ended with %q (%v) after %v, want %d, %q after %v", s.status(), s.code(), s.over, got, tc.status, tc.code, tc.attempts)
			}
			got := s.got.String()
			if tc.field != "" && !strings.Contains(got, `"param":"`+tc.field+`"`) {
				t.Errorf("the client reads %s, want the field %s", got, tc.field)
			}
			if tc.status != http.StatusOK {
				return
			}
			c := readAnswer(t, got, s.u.Source != nil)
			if text := c.Text(); tc.code == "" && text != tc.says || tc.code != "" && c.Problem["code"] != tc.code || !strings.Contains(got, tc.says) {
				t.Errorf("the client reads %.200q, and the problem %v", text, c.Problem)
			}
		})
	}
}

// TestResponsesUnfit: what the API of a provider has no place for makes its candidate unfit
// for the request, which goes to one of openai. Where there is none the client learns which
// field stands in the way, and the fields that only what OpenAI keeps or runs can answer are
// among them (docs/architecture/06-ai-llm-gateway.md "OpenAI-compatible façade").
func TestResponsesUnfit(t *testing.T) {
	for _, tc := range []struct{ field, more string }{
		{"previous_response_id", `"previous_response_id":"resp_1"`},
		{"conversation", `"conversation":"conv_1"`},
		{"prompt", `"prompt":{"id":"pmpt_1"}`},
		{"truncation", `"truncation":"auto"`},
		{"tools[0]", `"tools":[{"type":"web_search"}]`},
		{"tools[1]", `"tools":[{"type":"function","name":"f","parameters":null,"strict":null},{"type":"code_interpreter","container":{"type":"auto"}}]`},
	} {
		for _, d := range dialects()[1:] {
			t.Run(tc.field+", "+string(d), func(t *testing.T) {
				g := newRig(t)
				var h heard
				g.env.Report = &h
				g.provider("acme", d)
				g.provider("second", v1alpha1.AIDialectOpenAI).Store("resp_1", "conv_1", "pmpt_1")
				s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), respond(tc.more))
				if got := s.got.String(); s.status() != http.StatusBadRequest || s.code() != "RZ-AI-002" || !strings.Contains(got, `"param":"`+tc.field) || !strings.Contains(got, `"type":"invalid_request_error"`) {
					t.Errorf("answered %d %s: %s, want 400 RZ-AI-002 for %s", s.status(), s.code(), got, tc.field)
				}
				s = g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), respond(tc.more))
				if got := s.attempts(); s.status() != http.StatusOK || !slices.Equal(got, []string{"second reported"}) || !slices.Equal(h.lines, []string{"unfit acme", "unfit acme"}) {
					t.Errorf("answered %d %s after %v, and the Node learns %q", s.status(), s.code(), got, h.lines)
				}
				if n := len(g.mocks["acme"].Calls()); n != 0 {
					t.Errorf("the provider whose API cannot express it has got %d calls", n)
				}
				if got := string(g.call("second", 0).Body); !strings.Contains(got, tc.more) {
					t.Errorf("the provider of openai reads %s, want %s in it", got, tc.more)
				}
			})
		}
	}
}
