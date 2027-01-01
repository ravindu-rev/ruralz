// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// streams are the operations that stream.
func streams() []operation {
	return slices.DeleteFunc(operations(), func(o operation) bool { return !o.stream })
}

// framed cuts got, a stream that has the media type, into its frames, and fails where
// it does not end with one.
func framed(t *testing.T, o operation, mediaType, got string) []string {
	t.Helper()
	format := dialect.Format{Dialect: o.dialect, API: dialect.APIChat, Operation: dialect.OpGenerate, Stream: true}
	if e, err := dialect.Match(o.dialect, http.MethodPost, strings.Split(o.target, "?")[0]); err == nil {
		format.API, format.Array = e.API, mediaType == "application/json"
	}
	framing := format.Framing(mediaType)
	if framing == dialect.FramingNone {
		t.Fatalf("the media type %q is that of no stream", mediaType)
	}
	s := dialect.NewSplitter(framing, 1<<20)
	var out []string
	for rest := []byte(got); len(rest) > 0; {
		n, _, err := s.Split(rest, true)
		if err != nil || n == 0 {
			t.Fatalf("%q ends within a frame (%v)", got, err)
		}
		out, rest = append(out, string(rest[:n])), rest[n:]
	}
	return out
}

// TestStreamFailsBehindContent: once the client has got some content, a failure of the
// provider ends the stream with RZ-AI-009 in an event of the API, and no other
// candidate is asked (docs/architecture/06-ai-llm-gateway.md "Error answers").
func TestStreamFailsBehindContent(t *testing.T) {
	for _, o := range streams() {
		for _, kind := range []mockai.FaultKind{mockai.Cut, mockai.Quit, mockai.Report} {
			t.Run(o.name+", "+string(kind), func(t *testing.T) {
				g := newRig(t)
				r := g.native(o, Options{})
				answer := mockai.Answer{Text: []string{"one ", "two ", "three"}, Fault: &mockai.Fault{At: mockai.AfterPiece(2), Kind: kind}}
				if kind == mockai.Report && o.dialect != v1alpha1.AIDialectMistral {
					answer.Fault.Failure = mockai.Broken
				}
				g.enqueue("acme", answer)
				s := g.send(r, o.q)
				got := readable(s.got.String())
				if s.status() != http.StatusOK || s.code() != "RZ-AI-009" {
					t.Fatalf("answered %d, ended with %s (%v)", s.status(), s.code(), s.over)
				}
				if !strings.Contains(got, "one ") || !strings.Contains(got, "two ") || strings.Contains(got, "three") {
					t.Errorf("the client reads %s, want all that came before the fault", got)
				}
				frames := framed(t, o, s.u.Header.Get("Content-Type"), s.got.String())
				if last := frames[len(frames)-1]; o.name == "streamGenerateContent as an array" {
					var all []json.RawMessage
					if err := json.Unmarshal([]byte(got), &all); err != nil || !bytes.Contains(all[len(all)-1], []byte("RZ-AI-009")) {
						t.Errorf("the client reads %s (%v), want an array that ends with the problem", got, err)
					}
				} else if !strings.Contains(last, "RZ-AI-009") || strings.Count(got, "RZ-AI-009") != strings.Count(last, "RZ-AI-009") {
					t.Errorf("the stream ends with %q, want the problem there and nowhere else", last)
				}
				a := s.records[0].Attempts
				if len(a) != 1 || a[0].Settlement != "interrupted" {
					t.Errorf("the record holds %+v, want one attempt that broke off", a)
				}
				want := ai.Usage{}
				if o.messages() {
					want = ai.Usage{Input: 2, Output: 1} // what message_start says
				}
				if a[0].Usage != want {
					t.Errorf("the usage is %+v, want what came before the fault, %+v", a[0].Usage, want)
				}
			})
		}
	}
}

// TestErrorEventCountsOn: the events of a stream of Responses have numbers, and the one
// with which the Node ends it has the number of the event that the client gets it in the
// place of, not of one that the provider has sent and that the client never sees
// (docs/architecture/06-ai-llm-gateway.md "Error answers").
func TestErrorEventCountsOn(t *testing.T) {
	all := streams()
	o := all[slices.IndexFunc(all, func(o operation) bool { return o.name == "responses, streamed" })]
	for _, tc := range []struct {
		name   string
		answer mockai.Answer
		chunk  func(filter.Chunk)
		code   string
	}{
		{
			name:   "a provider that breaks off",
			answer: mockai.Answer{Text: []string{"one ", "two "}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}}, code: "RZ-AI-009",
		},
		{
			name:   "a provider that reports an error",
			answer: mockai.Answer{Text: []string{"one ", "two "}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Report, Failure: mockai.Broken}}, code: "RZ-AI-009",
		},
		{name: "more than the cap", answer: mockai.Answer{Text: words(50)}, code: "RZ-AI-008"},
		{
			name: "a Policy", answer: mockai.Answer{Text: []string{"one ", "secret ", "two "}}, code: "RZ-AI-010",
			chunk: func(c filter.Chunk) {
				if bytes.Contains(c.Data(), []byte("secret ")) {
					c.End("RZ-AI-010")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			r := g.native(o, Options{Chunks: tc.chunk != nil})
			g.enqueue("acme", tc.answer)
			q := o.q
			q.chunk = tc.chunk
			s := g.send(r, q)
			if s.code() != tc.code {
				t.Fatalf("ended with %q (%v), want %s", s.code(), s.over, tc.code)
			}
			frames := framed(t, o, s.u.Header.Get("Content-Type"), s.got.String())
			for i, frame := range frames {
				var event struct {
					Number *int   `json:"sequence_number"`
					Code   string `json:"code"`
				}
				_, data, _ := strings.Cut(frame, "data: ")
				if err := json.Unmarshal([]byte(data), &event); err != nil || event.Number == nil || *event.Number != i {
					t.Errorf("event %d of %d is %q (%v), want the number %d", i, len(frames), frame, err, i)
				}
				if last := i == len(frames)-1; (event.Code == tc.code) != last {
					t.Errorf("event %d of %d is %q, want the problem at the end alone", i, len(frames), frame)
				}
			}
		})
	}
}

// TestStreamFailsBeforeContent: as long as no content has come, the next candidate can
// answer, whatever the provider has sent before.
func TestStreamFailsBeforeContent(t *testing.T) {
	for _, o := range streams() {
		for _, kind := range []mockai.FaultKind{mockai.Cut, mockai.Quit, mockai.Report} {
			t.Run(o.name+", "+string(kind), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", o.dialect)
				g.provider("second", o.dialect)
				g.enqueue("acme", mockai.Answer{Text: []string{"one "}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: kind}})
				r := g.route(setup{native: o.dialect, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, retryOn: anyFailure})
				s := g.send(r, o.q)
				if got := s.attempts(); !slices.Equal(got, []string{"acme interrupted", "second reported"}) || s.code() != "" {
					t.Errorf("ended with %q after %v, want an answer of the second", s.code(), got)
				}
				if got := readable(s.got.String()); strings.Contains(got, "one ") || !strings.Contains(got, "Hello") || strings.Contains(got, "acme") {
					t.Errorf("the client reads %s, want nothing of the first candidate", got)
				}
			})
		}
	}
}

// TestStreamStalls: behind the first content only the timeout of the Route bounds the
// wait, and it ends the stream as a failure of the provider.
func TestStreamStalls(t *testing.T) {
	const try, route = 5 * time.Second, time.Minute
	for _, api := range facades() {
		for _, d := range dialects()[:2] {
			t.Run(api.name+", "+string(d), func(t *testing.T) {
				g := newRig(t)
				m := g.provider("acme", d)
				gate := mockai.NewGate()
				t.Cleanup(gate.Open)
				g.enqueue("acme", mockai.Answer{Text: []string{"one ", "two "}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}})
				r := g.route(setup{
					models: []*modelcall.Model{g.model("chat", capped(), "acme")},
					spec:   v1alpha1.UpstreamSpec{Timeout: dur(2 * try), Retries: &v1alpha1.Retries{PerTryTimeout: dur(try)}},
				})
				q := api.ask(true, "")
				q.timeout = route
				s := g.open(r, q)
				for !strings.Contains(s.got.String(), "one ") {
					if _, ok := s.next(); !ok {
						t.Fatalf("ended with %v: %s", s.over, s.got.String())
					}
				}
				g.clk.Advance(3 * try)
				if err := s.ctx.Err(); err != nil {
					t.Fatalf("the timeouts of the attempt and of the leg end the stream: %v", err)
				}
				g.clk.Advance(route)
				s.rest()
				if s.code() != "RZ-AI-009" || !strings.Contains(s.got.String(), "RZ-AI-009") || !slices.Equal(s.attempts(), []string{"acme interrupted"}) {
					t.Errorf("ended with %q and %v: %s, want RZ-AI-009", s.code(), s.attempts(), s.got.String())
				}
				if err := m.WaitEnded(t.Context(), 1); err != nil {
					t.Fatal(err)
				}
				if c := g.call("acme", 0); c.Outcome != mockai.Abandoned {
					t.Errorf("the provider sees the call %q, want it dropped", c.Outcome)
				}
			})
		}
	}
}

// TestUsage: wherever a provider puts the usage of an answer, the last one counts, and
// an answer that ends in good order without any is settled as none_reported
// (docs/architecture/06-ai-llm-gateway.md "Streaming final-usage chunk").
func TestUsage(t *testing.T) {
	reported := &ai.Usage{Input: 70, CacheRead: 10, Output: 30}
	for _, o := range operations() {
		places := []mockai.UsageAt{mockai.UsageLast, mockai.UsageNever}
		switch {
		case o.dialect == v1alpha1.AIDialectAnthropic && o.stream:
			places = []mockai.UsageAt{mockai.UsageLast, mockai.UsageEvery}
		case o.dialect == v1alpha1.AIDialectAnthropic:
			places = places[:1]
		case o.dialect == v1alpha1.AIDialectGemini && o.stream:
			places = append(places, mockai.UsageEvery)
		case o.dialect == v1alpha1.AIDialectMistral && o.stream:
			places = append(places, mockai.UsageAfter)
		case o.invokes() && o.stream:
			places = append(places, mockai.UsageEvery)
		}
		for _, at := range places {
			for _, surface := range surfacesOf(o) {
				t.Run(fmt.Sprintf("%s, usage %q, %s", o.name, at, surface.name), func(t *testing.T) {
					g := newRig(t)
					g.provider("acme", o.dialect)
					answer := mockai.Answer{Text: []string{"one ", "two"}, UsageAt: at}
					want, settled := ai.Usage{}, "acme none_reported"
					if at != mockai.UsageNever {
						u := *reported
						if o.dialect == v1alpha1.AIDialectOllama {
							u.Input, u.CacheRead = 80, 0 // it counts no cached tokens
						}
						answer.Usage, want, settled = &u, u, "acme reported"
					}
					g.enqueue("acme", answer)
					s := g.send(g.route(setup{native: surface.native, models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), surface.q)
					if got := s.attempts(); s.code() != "" || !slices.Equal(got, []string{settled}) {
						t.Fatalf("ended with %q after %v, want %s", s.code(), got, settled)
					}
					if got := s.records[0].Attempts[0].Usage; got != want {
						t.Errorf("the usage is %+v, want %+v", got, want)
					}
				})
			}
		}
	}
}

// TestFacadeStreamsCutAnywhere: how the network cuts the events of another API into
// pieces changes nothing of what the façade makes of them.
func TestFacadeStreamsCutAnywhere(t *testing.T) {
	for _, d := range dialects() {
		g := newRig(t)
		g.provider("acme", d)
		r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
		for _, size := range []int{1, 13, 4096} {
			for _, api := range facades() {
				g.enqueue("acme", mockai.Answer{Text: []string{"one \u00e9 ", "two \U0001f600"}, Chunk: size})
				s := g.send(r, api.ask(true, ""))
				if got := api.read(t, s.got.String(), true); got.text != "one \u00e9 two \U0001f600" || got.finish != "stop" || s.code() != "" {
					t.Errorf("%s, %s in pieces of %d bytes: the client reads %+v, ended with %q", d, api.name, size, got, s.code())
				}
			}
		}
	}
}

// TestHeldEvents: events without any content wait until the first one comes, since
// another candidate can answer as long as they do, but no more than 64 KiB of them:
// then the attempt is the answer, whatever becomes of it
// (docs/architecture/06-ai-llm-gateway.md "Streaming").
func TestHeldEvents(t *testing.T) {
	o := streams()[2] // the messages of anthropic, which has pings
	if o.dialect != v1alpha1.AIDialectAnthropic {
		t.Fatalf("the operation is %s", o.name)
	}
	for _, tc := range []struct {
		name      string
		preamble  int
		committed bool
	}{
		{"a few pings", 100, false},
		{"more than 64 KiB of them", 3000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", o.dialect)
			g.provider("second", o.dialect)
			gate := mockai.NewGate()
			g.enqueue("acme", mockai.Answer{
				Text: []string{"one "}, Preamble: tc.preamble,
				Holds: []mockai.Hold{{At: mockai.BeforeContent(), Gate: gate}},
				Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Cut},
			})
			r := g.route(setup{native: o.dialect, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}})
			if !tc.committed {
				gate.Open()
			}
			s := g.open(r, o.q)
			if tc.committed {
				// The head of the response is there while the provider still thinks.
				a := s.calls.One().Attempts()[0]
				if s.u == nil || s.u.Status != http.StatusOK || !a.FirstContent.IsZero() || a.Settlement != "" {
					t.Fatalf("the response is %+v (%v), want one without content", s.u, s.err)
				}
				gate.Open()
			}
			s.rest()
			want, code := []string{"acme interrupted", "second reported"}, ""
			if tc.committed {
				want, code = want[:1], "RZ-AI-009"
			}
			if got := s.attempts(); !slices.Equal(got, want) || s.code() != code {
				t.Errorf("ended with %q after %v, want %q after %v", s.code(), got, code, want)
			}
		})
	}
}

// words returns n words that are a token each.
func words(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = " word"
	}
	return out
}

// TestStreamingGuard: a stream ends once the model has written more than the cap by
// more than 10%, on every surface, with nothing of the event that goes too far, and one
// within that tolerance is let finish (docs/architecture/06-ai-llm-gateway.md
// "Streaming guard").
func TestStreamingGuard(t *testing.T) {
	for _, o := range streams() {
		for _, surface := range surfacesOf(o) {
			t.Run(o.name+", "+surface.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", o.dialect)
				r := g.route(setup{native: surface.native, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
				text := append(words(43), " last") // the 44 tokens that 40 allow
				g.enqueue("acme", mockai.Answer{Text: text}, mockai.Answer{Text: append(slices.Clone(text), " more", " evermore")})
				if s := g.send(r, surface.q); s.code() != "" || !strings.Contains(readable(s.got.String()), " last") || !slices.Equal(s.attempts(), []string{"acme reported"}) {
					t.Errorf("44 tokens: ended with %q after %v", s.code(), s.attempts())
				}
				s := g.send(r, surface.q)
				got := readable(s.got.String())
				if s.status() != http.StatusOK || s.code() != "RZ-AI-008" || !strings.Contains(got, "RZ-AI-008") {
					t.Fatalf("45 tokens: answered %d, ended with %q: %s", s.status(), s.code(), got)
				}
				if !strings.Contains(got, " last") || strings.Contains(got, " evermore") {
					t.Errorf("45 tokens: the client reads %s, want all up to the cap", got)
				}
				if got := s.attempts(); !slices.Equal(got, []string{"acme interrupted"}) {
					t.Errorf("45 tokens: the attempts are %v, want one that the Node has ended", got)
				}
			})
		}
	}
	t.Run("the ratio of the candidate", func(t *testing.T) {
		g := newRig(t)
		ratio := v1alpha1.Decimal("2.0")
		g.provider("acme", v1alpha1.AIDialectOpenAI, func(s *v1alpha1.AIProviderSpec) { s.TokenEstimate = &v1alpha1.TokenEstimate{Ratio: &ratio} })
		g.enqueue("acme", mockai.Answer{Text: append(words(30), " evermore")})
		s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), request{body: chat(`"stream":true`)})
		if s.code() != "RZ-AI-008" {
			t.Errorf("31 words at 2 tokens each end with %q, want RZ-AI-008", s.code())
		}
	})
	t.Run("nothing caps the output", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		g.enqueue("acme", mockai.Answer{Text: words(300)})
		s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme")}}), request{body: chat(`"stream":true`)})
		if s.code() != "" {
			t.Errorf("ended with %q, want an answer", s.code())
		}
	})
	t.Run("the first event goes too far", func(t *testing.T) {
		// The first delta of Messages has text already, and not only the role.
		for _, api := range facades() {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectAnthropic)
			g.provider("second", v1alpha1.AIDialectAnthropic)
			g.enqueue("acme", mockai.Answer{Text: []string{strings.Join(words(50), "")}})
			s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), api.ask(true, ""))
			if s.status() != 502 || s.code() != "RZ-AI-008" || !slices.Equal(s.attempts(), []string{"acme interrupted"}) {
				t.Errorf("%s: answered %d %s after %v, want 502 RZ-AI-008 and no other attempt", api.name, s.status(), s.code(), s.attempts())
			}
		}
	})
	t.Run("a document is not held to it", func(t *testing.T) {
		for _, api := range facades() {
			for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic} {
				g := newRig(t)
				g.provider("acme", d)
				g.enqueue("acme", mockai.Answer{Text: words(50)})
				s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), api.ask(false, ""))
				if s.status() != http.StatusOK || s.code() != "" {
					t.Errorf("%s, %s: answered %d %s, want the answer that is paid for", api.name, d, s.status(), s.code())
				}
			}
		}
	})
}

// calls is a stream of Chat Completions with the pieces of n tool calls, none of which
// ends before the last one.
func calls(n int, first string) string {
	var b strings.Builder
	if first != "" {
		b.WriteString(`data: {"choices":[{"index":0,"delta":{"content":"` + first + `"}}]}` + "\n\n")
	}
	for i := range n {
		fmt.Fprintf(&b, `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":"call_%d","type":"function","function":{"name":"f","arguments":"{"}}]}}]}`+"\n\n", i, i)
	}
	b.WriteString(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n")
	return b.String()
}

// TestTooMuchForAStream: a frame that is longer than limits.maxChunkBytes, and more
// texts and calls open at once than a Node follows, end a stream with RZ-RT-013
// (docs/architecture/03-data-plane.md "Streaming").
func TestTooMuchForAStream(t *testing.T) {
	const content = `data: {"choices":[{"index":0,"delta":{"content":"one "}}]}` + "\n\n"
	begun := []string{invokeStart, invokeBlock, invokeText}
	facade := operation{dialect: v1alpha1.AIDialectOpenAI, q: request{body: chat(`"stream":true`)}}
	for _, tc := range []struct {
		name, body string
		// native is the operation of a native API, and the façade is the surface without one.
		native  *operation
		options Options
		status  int
	}{
		{name: "a long frame behind content", body: content + "data: {" + strings.Repeat(" ", 70<<10) + "}\n\n", status: 200},
		{name: "a frame without an end", body: content + "data: {" + strings.Repeat(" ", 200<<10), status: 200},
		{name: "too many calls at once", body: calls(1100, "one "), options: Options{Chunks: true}, status: 200},
		{
			name: "a long chunk behind content", native: ptr(invocation(true)), status: 200,
			body: chunksOf(t, append(begun, `{"type":"ping","x":"`+strings.Repeat("a", 70<<10)+`"}`)...),
		},
		{
			name: "a chunk without an end", native: ptr(invocation(true)), status: 200,
			body: chunksOf(t, begun...) + chunksOf(t, `{"type":"ping","x":"`+strings.Repeat("a", 200<<10)+`"}`)[:190<<10],
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			ask, native := facade, v1alpha1.AIDialect("")
			if tc.native != nil {
				ask, native = *tc.native, tc.native.dialect
			}
			g.provider("acme", ask.dialect)
			g.enqueue("acme", raw(tc.body))
			r := g.route(setup{native: native, options: tc.options, models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme")}})
			ask.q.chunk = func(filter.Chunk) {}
			s := g.send(r, ask.q)
			got := readable(s.got.String())
			ended := strings.HasSuffix(got, "\n\n")
			if tc.native != nil {
				ended = strings.Contains(got[strings.LastIndex(got, ":message-type"):], "exception")
			}
			if s.status() != tc.status || s.code() != "RZ-RT-013" || !strings.Contains(got, "one ") || !ended {
				t.Errorf("answered %d, ended with %q (%v)", s.status(), s.code(), s.over)
			}
			if got := s.attempts(); !slices.Equal(got, []string{"acme interrupted"}) {
				t.Errorf("the attempts are %v, want one that the Node has ended", got)
			}
		})
	}
}

// TestDocumentForAStream: a provider that answers a request for a stream with one
// document answers it all the same: the façade makes a stream of that
// (docs/architecture/06-ai-llm-gateway.md "Façade answers", "Façade answers of
// Responses").
func TestDocumentForAStream(t *testing.T) {
	documents := map[v1alpha1.AIDialect]string{
		v1alpha1.AIDialectOpenAI:    `{"id":"c1","object":"chat.completion","created":7,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Hello there"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":4,"total_tokens":6}}`,
		v1alpha1.AIDialectAnthropic: `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"Hello there"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":4}}`,
		v1alpha1.AIDialectGemini:    `{"candidates":[{"content":{"parts":[{"text":"Hello there"}],"role":"model"},"finishReason":"STOP","index":0}],"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":4}}`,
		v1alpha1.AIDialectBedrock:   `{"output":{"message":{"role":"assistant","content":[{"text":"Hello there"}]}},"stopReason":"end_turn","usage":{"inputTokens":2,"outputTokens":4,"totalTokens":6}}`,
		v1alpha1.AIDialectMistral:   `{"id":"c1","object":"chat.completion","created":7,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Hello there"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":4,"total_tokens":6}}`,
	}
	const response = `{"id":"resp_1","object":"response","created_at":7,"status":"completed","model":"m","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant",` +
		`"content":[{"type":"output_text","text":"Hello there","annotations":[]}]}],"usage":{"input_tokens":2,"output_tokens":4,"total_tokens":6}}`
	for _, api := range facades() {
		for d, document := range documents {
			more := `"stream_options":{"include_usage":true}`
			if api.name == "responses" {
				more = ""
				if d == v1alpha1.AIDialectOpenAI {
					document = response
				}
			}
			t.Run(api.name+" "+string(d), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", d)
				g.enqueue("acme", raw(document, "Content-Type", "application/json"))
				s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), api.ask(true, more))
				if s.status() != http.StatusOK || s.code() != "" || !strings.HasPrefix(s.u.Header.Get("Content-Type"), "text/event-stream") {
					t.Fatalf("answered %d %s as %q", s.status(), s.code(), s.u.Header.Get("Content-Type"))
				}
				if v := s.u.Header.Get("Content-Length"); v != "" {
					t.Errorf("the stream declares the length %s", v)
				}
				got := api.read(t, s.got.String(), true)
				if got.text != "Hello there" || got.finish != "stop" || got.usage == nil || got.usage.Output != 4 {
					t.Errorf("the client reads %+v in %s", got, s.got.String())
				}
				if got := s.attempts(); !slices.Equal(got, []string{"acme reported"}) {
					t.Errorf("the attempts are %v", got)
				}
			})
		}
	}
}

// TestClientLeavesAStream: a client that leaves, and one that takes no more, end the
// call of the provider at once, whose usage is lost for that.
func TestClientLeavesAStream(t *testing.T) {
	for _, tc := range []struct {
		name  string
		leave func(*session)
	}{
		{"it leaves while the provider writes", func(s *session) {
			s.leave()
			if s.rest(); !errors.Is(s.over, context.Canceled) {
				s.g.t.Errorf("the stream ends with %v, want the end of the request", s.over)
			}
		}},
		{"it does not take an event", func(s *session) {
			// The handler writes what Next has returned, and that fails.
			if _, err := s.u.Source.Next(s.ctx, s.half); err != nil {
				s.g.t.Error(err)
			}
			s.close()
		}},
	} {
		for _, api := range facades() {
			for _, d := range dialects()[:2] {
				t.Run(tc.name+", "+api.name+", "+string(d), func(t *testing.T) {
					g := newRig(t)
					m := g.provider("acme", d)
					gate := mockai.NewGate()
					t.Cleanup(gate.Open)
					g.enqueue("acme", mockai.Answer{Text: []string{"one ", "two ", "three "}, Holds: []mockai.Hold{{At: mockai.AfterPiece(2), Gate: gate}}})
					s := g.open(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), api.ask(true, ""))
					for !strings.Contains(s.got.String(), "one ") {
						if _, ok := s.next(); !ok {
							t.Fatalf("ended with %v", s.over)
						}
					}
					tc.leave(s)
					if got := s.attempts(); !slices.Equal(got, []string{"acme disconnect"}) {
						t.Errorf("the attempts are %v, want one whose client left", got)
					}
					if err := m.WaitEnded(t.Context(), 1); err != nil {
						t.Fatal(err)
					}
					if c := g.call("acme", 0); c.Outcome != mockai.Abandoned {
						t.Errorf("the provider sees the call %q, want it dropped", c.Outcome)
					}
				})
			}
		}
	}
}

// TestDrainEndsAStream: a Node that ends the stream itself, as at the hard end of a
// Drain, has the attempt settled as interrupted, and tells the client in an event of
// the API.
func TestDrainEndsAStream(t *testing.T) {
	for _, api := range facades() {
		for _, d := range dialects()[:2] {
			t.Run(api.name+", "+string(d), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", d)
				gate := mockai.NewGate()
				t.Cleanup(gate.Open)
				g.enqueue("acme", mockai.Answer{Text: []string{"one ", "two "}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}})
				s := g.open(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), api.ask(true, ""))
				for !strings.Contains(s.got.String(), "one ") {
					if _, ok := s.next(); !ok {
						t.Fatalf("ended with %v", s.over)
					}
				}
				// The handler asks the Source how the API says it, and for no other event.
				s.over = errDrained
				s.goodbye(errDrained)
				s.close()
				frames := strings.Split(strings.TrimSuffix(s.got.String(), "\n\n"), "\n\n")
				if last := frames[len(frames)-1]; !strings.HasPrefix(last, "event: error\n") || !strings.Contains(last, "RZ-UP-009") {
					t.Errorf("the stream ends with %q, want the problem", last)
				}
				if api.name == "responses" {
					numbered(t, s.got.String())
				}
				if got := s.attempts(); !slices.Equal(got, []string{"acme interrupted"}) {
					t.Errorf("the attempts are %v, want one that broke off", got)
				}
			})
		}
	}
}

// errDrained is why the Node of a test ends a stream.
var errDrained = errors.New("the Node drains")

// heldWhole reads the whole answer that the Policies of onResponse get.
func heldWhole(t *testing.T, s *session) string {
	t.Helper()
	if s.u == nil {
		t.Fatalf("there is no answer: %v, %+v", s.err, s.refused)
	}
	if !s.u.Held && s.u.Source != nil {
		t.Fatal("the Node does not hold the answer")
	}
	b, err := io.ReadAll(s.u.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestHeldStream: under a Policy that reads a stream whole in onResponse the Node
// holds it to its last event within limits.maxResponseBodyBytes, and until then
// another candidate can answer (docs/architecture/06-ai-llm-gateway.md "Streaming").
func TestHeldStream(t *testing.T) {
	long := mockai.Answer{Text: words(10_000)} // more than 1 MiB in its events, and no long one
	for _, tc := range []struct {
		name       string
		acme       mockai.Answer
		want       []string
		status     int
		code, text string
	}{
		{"a stream", mockai.Answer{Text: []string{"one ", "two"}}, []string{"acme reported"}, 200, "", "one two"},
		{"one that breaks off behind content", mockai.Answer{Text: []string{"one ", "two"}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}}, []string{"acme interrupted", "second reported"}, 200, "", hello},
		{"one that reports an error behind content", mockai.Answer{Text: []string{"one ", "two"}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Report, Failure: mockai.Broken}}, []string{"acme interrupted", "second reported"}, 200, "", hello},
		{"one that is too large", long, []string{"acme oversized"}, 502, "RZ-AI-013", ""},
	} {
		for _, api := range facades() {
			for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectMistral} {
				if d == v1alpha1.AIDialectMistral && tc.acme.Fault != nil {
					tc.acme.Fault = &mockai.Fault{At: tc.acme.Fault.At, Kind: tc.acme.Fault.Kind} // the one that it documents
				}
				t.Run(tc.name+", "+api.name+" "+string(d), func(t *testing.T) {
					g := newRig(t)
					g.provider("acme", d)
					g.provider("second", d)
					g.enqueue("acme", tc.acme)
					r := g.route(setup{options: Options{HoldStreams: true, HoldDocuments: true}, models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme", "second")}, retryOn: anyFailure})
					s := g.open(r, api.ask(true, ""))
					if s.status() != tc.status || s.code() != tc.code {
						t.Fatalf("answered %d %s, want %d %s", s.status(), s.code(), tc.status, tc.code)
					}
					if tc.code == "" {
						got := heldWhole(t, s)
						if v := s.u.Header.Get("Content-Length"); v != strconv.Itoa(len(got)) {
							t.Errorf("the answer of %d bytes declares %s", len(got), v)
						}
						if got := api.read(t, got, true); got.text != tc.text {
							t.Errorf("the Policies read %q, want %q", got.text, tc.text)
						}
					}
					s.close()
					if got := s.attempts(); !slices.Equal(got, tc.want) {
						t.Errorf("the attempts are %v, want %v", got, tc.want)
					}
				})
			}
		}
	}
	t.Run("the timeout of the Route while the Node holds it", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		g.provider("second", v1alpha1.AIDialectOpenAI)
		gate := mockai.NewGate()
		t.Cleanup(gate.Open)
		g.enqueue("acme", mockai.Answer{Text: []string{"one ", "two"}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}})
		r := g.route(setup{options: Options{HoldStreams: true}, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}})
		holds := await(r)
		wait := g.beside(func(ctx context.Context) error {
			if err := errors.Join(gate.Wait(ctx, 1), holds(ctx)); err != nil {
				return err
			}
			g.clk.Advance(time.Minute)
			return nil
		})
		s := g.send(r, request{body: chat(`"stream":true`), timeout: time.Minute})
		wait()
		if s.code() != "RZ-RT-034" || !slices.Equal(s.attempts(), []string{"acme interrupted"}) {
			t.Errorf("ended with %q (%v) after %v, want RZ-RT-034", s.code(), s.err, s.attempts())
		}
	})
}

// TestHeldDocument: under a Policy that reads a document in onResponse the Node holds
// it, within the same limit, in the API of a provider as in that of the façade.
func TestHeldDocument(t *testing.T) {
	for _, native := range []v1alpha1.AIDialect{"", v1alpha1.AIDialectOpenAI} {
		for _, tc := range []struct {
			name string
			text []string
			want []string
			code string
		}{
			{"a document", []string{"one ", "two"}, []string{"acme reported"}, ""},
			{"one that is too large", []string{strings.Repeat("a", 2<<20)}, []string{"acme oversized"}, "RZ-AI-013"},
		} {
			for _, api := range facades() {
				for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic} {
					if native != "" && native != d {
						continue
					}
					t.Run(fmt.Sprintf("%s, surface %q, %s %s", tc.name, native, api.name, d), func(t *testing.T) {
						g := newRig(t)
						g.provider("acme", d)
						g.enqueue("acme", mockai.Answer{Text: tc.text})
						s := g.open(g.route(setup{native: native, options: Options{HoldDocuments: true}, models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), api.ask(false, ""))
						if s.code() != tc.code || tc.code != "" && s.status() != 502 {
							t.Fatalf("answered %d %s, want %s", s.status(), s.code(), tc.code)
						}
						if tc.code == "" {
							if a := s.calls.One().Attempts()[0]; a.Settlement != "reported" {
								t.Errorf("the attempt is settled as %q while the Policies read its answer", a.Settlement)
							}
							if got := api.read(t, heldWhole(t, s), false); got.text != "one two" {
								t.Errorf("the Policies read %+v", got)
							}
						}
						s.close()
						if got := s.attempts(); !slices.Equal(got, tc.want) {
							t.Errorf("the attempts are %v, want %v", got, tc.want)
						}
					})
				}
			}
		}
	}
}

// watched is the Exchange of an onChunk call.
type watched struct {
	*filtertest.Exchange
	chunk filter.Chunk
}

// Chunk implements filter.Exchange.
func (w watched) Chunk() filter.Chunk { return w.chunk }

// policy is an onChunk Policy that reads the texts of a stream with f.
func policy(t *testing.T, f func(*modelcall.Text)) func(filter.Chunk) {
	return func(chunk filter.Chunk) {
		x := watched{&filtertest.Exchange{}, chunk}
		c, err := modelcall.ChunkOf(x)
		if err != nil {
			t.Error(err)
			return
		}
		texts := c.Texts()
		for text := range texts.All() {
			f(text)
		}
		if err := texts.Apply(t.Context(), x); err != nil {
			t.Error(err)
		}
	}
}

// TestChunkPolicies: the onChunk Policies read each text of a stream once, on every
// surface, whatever they change of it goes to the client in the place of what the model
// wrote, and an event that they take out leaves the framing whole.
func TestChunkPolicies(t *testing.T) {
	for _, o := range streams() {
		t.Run(o.name, func(t *testing.T) {
			for _, surface := range surfacesOf(o) {
				g := newRig(t)
				native, send := surface.native != "", surface.q
				g.provider("acme", o.dialect)
				r := g.route(setup{native: surface.native, options: Options{Chunks: true}, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
				var read []string
				send.chunk = policy(t, func(text *modelcall.Text) {
					if len(text.Bytes()) > 0 && !text.Repeat && !text.Echo {
						read = append(read, string(text.Bytes()))
					}
					if bytes.Equal(text.Bytes(), []byte(" secret")) {
						text.Set([]byte(" [redacted]"))
					}
				})
				g.enqueue("acme", mockai.Answer{Text: []string{"a", " secret", " word"}})
				s := g.send(r, send)
				if want := []string{"a", " secret", " word"}; !slices.Equal(read, want) {
					t.Errorf("%s: the Policy reads %q, want %q", surface.name, read, want)
				}
				got := readable(s.got.String())
				if s.code() != "" || !strings.Contains(got, " [redacted]") {
					t.Errorf("%s: ended with %q: %s, want the text of the Policy", surface.name, s.code(), got)
				}
				// Responses repeat the text at its end, which is the Policy's to change.
				if surface.q.path != "/v1/responses" && strings.Contains(got, " secret") {
					t.Errorf("%s: the client reads the secret in %s", surface.name, got)
				}
				if native {
					framed(t, o, s.u.Header.Get("Content-Type"), s.got.String())
				}

				// One that takes the first event out, and one that ends the stream.
				first := true
				send.chunk = func(c filter.Chunk) {
					if first {
						_ = c.Replace(nil)
					}
					first = false
				}
				g.enqueue("acme", mockai.Answer{Text: []string{"a", " b", " c"}})
				s = g.send(r, send)
				if s.code() != "" || !strings.Contains(readable(s.got.String()), " c") {
					t.Errorf("%s: without its first event the stream ends with %q: %s", surface.name, s.code(), s.got.String())
				}
				if native {
					framed(t, o, s.u.Header.Get("Content-Type"), s.got.String())
				}
				if o.name == "streamGenerateContent as an array" && native {
					var all []json.RawMessage
					if err := json.Unmarshal(s.got.Bytes(), &all); err != nil {
						t.Errorf("the client reads %s: %v", s.got.String(), err)
					}
				}

				send.chunk = policy(t, func(*modelcall.Text) {})
				ended := send.chunk
				send.chunk = func(c filter.Chunk) {
					ended(c)
					if strings.Contains(readable(string(c.Data())), " secret") {
						c.End("RZ-AI-010")
					}
				}
				g.enqueue("acme", mockai.Answer{Text: []string{"a", " secret", " word"}})
				s = g.send(r, send)
				if got := readable(s.got.String()); s.code() != "RZ-AI-010" || !strings.Contains(got, "RZ-AI-010") || strings.Contains(got, " word") {
					t.Errorf("%s: a Policy ends the stream with %q: %s", surface.name, s.code(), got)
				}
				if got := s.attempts(); !slices.Equal(got, []string{"acme interrupted"}) {
					t.Errorf("%s: the attempts are %v, want one that a Policy has ended", surface.name, got)
				}
			}
		})
	}
}
