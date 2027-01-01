// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// tapped is the runtime of a candidate that calls before with what the provider answers
// ahead of the Node, which may change it, and after once the Node has read as much of it
// as says whether it is an answer.
type tapped struct {
	Runtime
	before func(*http.Response)
	after  func()
}

// Leg implements Runtime.
func (r tapped) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	t.Caller = tappedCaller{t.Caller, r}
	return r.Runtime.Leg(ctx, o, t)
}

// tappedCaller is the upstream.Caller of a tapped runtime.
type tappedCaller struct {
	upstream.Caller
	r tapped
}

// Receive implements upstream.Caller.
func (c tappedCaller) Receive(ctx context.Context, resp *http.Response) (*http.Response, error) {
	c.r.before(resp)
	defer c.r.after()
	return c.Caller.Receive(ctx, resp)
}

// amend has f change each answer of the first candidate of r before the Node reads
// it.
func amend(r *Route, f func(*http.Response)) {
	t := r.up.Targets[r.up.Models[0].Candidates[0]]
	t.Runtime = tapped{t.Runtime, f, func() {}}
}

// overtake calls f whenever the Node has read the head of an answer of the first
// candidate of r, and before the upstream layer takes it.
func overtake(r *Route, f func()) {
	t := r.up.Targets[r.up.Models[0].Candidates[0]]
	t.Runtime = tapped{t.Runtime, func(*http.Response) {}, f}
}

// tappedBody is a body that calls wait whenever the Node is about to read on in it.
type tappedBody struct {
	io.ReadCloser
	wait func()
}

// Read implements io.Reader.
func (b *tappedBody) Read(p []byte) (int, error) {
	b.wait()
	return b.ReadCloser.Read(p)
}

// tap calls wait whenever r is about to read on in an answer of its first candidate.
func tap(r *Route, wait func()) {
	amend(r, func(resp *http.Response) { resp.Body = &tappedBody{resp.Body, wait} })
}

// returned is the runtime of a candidate that says when its leg is over.
type returned struct {
	Runtime
	over *atomic.Bool
}

// Leg implements Runtime.
func (r returned) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	defer r.over.Store(true)
	return r.Runtime.Leg(ctx, o, t)
}

// await returns a function that waits until the leg to the first candidate of r, which
// is asked once, has returned and the Node reads on in the stream that it holds.
func await(r *Route) (wait func(ctx context.Context) error) {
	var over atomic.Bool
	var once sync.Once
	c := make(chan struct{})
	tap(r, func() {
		if over.Load() {
			once.Do(func() { close(c) })
		}
	})
	t := r.up.Targets[r.up.Models[0].Candidates[0]]
	t.Runtime = returned{t.Runtime, &over}
	return func(ctx context.Context) error {
		select {
		case <-c:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// limit gives the rig total bytes for limits.maxBufferedBytes.
func (g *rig) limit(total int64) {
	g.budget = body.NewBudget(total, nil)
	g.env.Budget = g.budget
}

// TestMemoryOfAWaitingStream: a stream that waits for its next event holds nothing of
// the last one, however large that was and whatever the Policies have made of it, and
// has no memory reserved for it any more; as long as the event is there, its memory is
// reserved. A stream of Responses that the Node writes ends with the whole answer, so
// what it says is there until then, reserved and no more than once
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func TestMemoryOfAWaitingStream(t *testing.T) {
	const size = 400 << 10
	large := strings.Repeat("b", size)
	first, second := []string{large, "one ", "two "}, []string{"one ", large, "two "}
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		// native is the operation of a native API that the client calls, "" for the façade.
		native string
		// responses has the client speak the Responses API on the façade.
		responses bool
		// policy has an onChunk Policy change the texts.
		policy bool
		text   []string
	}{
		{"native", v1alpha1.AIDialectAnthropic, anthropicStream, false, false, second},
		{"native, the first event", v1alpha1.AIDialectAnthropic, anthropicStream, false, false, first},
		{"native, changed by a Policy", v1alpha1.AIDialectAnthropic, anthropicStream, false, true, second},
		{"an event stream of AWS", v1alpha1.AIDialectBedrock, bedrockStream, false, false, second},
		{"a chunk of InvokeModel", v1alpha1.AIDialectBedrock, invokeStream, false, false, second},
		{"a chunk of InvokeModel, changed by a Policy", v1alpha1.AIDialectBedrock, invokeStream, false, true, second},
		{"façade", v1alpha1.AIDialectOpenAI, "", false, false, second},
		{"façade, translated", v1alpha1.AIDialectAnthropic, "", false, false, second},
		{"façade, translated, the first event", v1alpha1.AIDialectAnthropic, "", false, false, first},
		{"façade, translated and changed by a Policy", v1alpha1.AIDialectAnthropic, "", false, true, second},
		{"façade, Responses", v1alpha1.AIDialectOpenAI, "", true, false, second},
		{"façade, translated into Responses", v1alpha1.AIDialectAnthropic, "", true, false, second},
		{"façade, translated into Responses, the first event", v1alpha1.AIDialectAnthropic, "", true, false, first},
		{"façade, translated into Responses and changed by a Policy", v1alpha1.AIDialectAnthropic, "", true, true, second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.env.Limits.Chunk = 1 << 20
			g.provider("acme", tc.dialect)
			q, send := setup{options: Options{Chunks: tc.policy}}, request{body: chat(`"stream":true`)}
			if tc.responses {
				send = respond(`"stream":true`)
			}
			if tc.native != "" {
				q.native, send = tc.dialect, named(tc.native).q
				send.body = strings.Replace(send.body, `"max_tokens":50`, `"max_tokens":1000000`, 1)
			}
			spec := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))})
			spec.CaptureContent = ptr(false)
			q.models = []*modelcall.Model{g.model("chat", spec, "acme")}
			r := g.route(q)
			if tc.policy {
				send.chunk = policy(t, func(text *modelcall.Text) {
					if len(text.Bytes()) == size {
						text.Set([]byte(strings.Repeat("c", size)))
					}
				})
			}

			// The provider stops behind each piece until the Node waits for the next one.
			answer := mockai.Answer{Text: tc.text}
			gates := make([]*mockai.Gate, len(tc.text))
			for i := range gates {
				gates[i] = mockai.NewGate()
				t.Cleanup(gates[i].Open)
				answer.Holds = append(answer.Holds, mockai.Hold{At: mockai.AfterPiece(i + 1), Gate: gates[i]})
			}
			g.enqueue("acme", answer)

			var s *session
			var shown []weak.Pointer[dialect.Event]
			var sent []weak.Pointer[byte]
			var waiting []int64
			got := 0
			tap(r, func() {
				if s == nil || got == len(waiting) {
					return
				}
				waiting = append(waiting, g.budget.Used())
				runtime.GC()
				for _, e := range shown {
					if e.Value() != nil {
						t.Errorf("something refers to an event that the client got, as the stream waits behind piece %d", got)
					}
				}
				for _, b := range sent {
					if b.Value() != nil {
						t.Errorf("something holds the bytes of an event that the client got, as the stream waits behind piece %d", got)
					}
				}
				shown, sent = nil, nil
				gates[got-1].Open()
			})
			s = g.open(r, send)
			s.seen = func(p stream.Piece) {
				if at := s.u.Source.(*events).at; at.e != nil {
					shown = append(shown, weak.Make(at.e))
				}
				// A small event is in a buffer that the stream has all the time.
				if n := int64(len(p.Data)); n > stream.Reservation {
					sent = append(sent, weak.Make(&p.Data[0]))
					if used := g.budget.Used(); used < n {
						t.Errorf("%d bytes are reserved for an event of %d", used, n)
					}
				}
			}
			for {
				event, ok := s.next()
				if !ok {
					break
				}
				event = readable(event)
				if slices.ContainsFunc(tc.text, func(text string) bool {
					return strings.Contains(event, `"`+text+`"`) || len(text) == size && strings.Contains(event, `"cccc`)
				}) {
					got++
				}
			}
			s.close()
			if s.code() != "" || got != len(tc.text) {
				t.Fatalf("ended with %q (%v) after %d pieces", s.code(), s.over, got)
			}
			if len(waiting) != len(tc.text) {
				t.Fatalf("the stream waits %d times", len(waiting))
			}
			if tc.responses && tc.dialect != v1alpha1.AIDialectOpenAI {
				said := int64(0)
				for i, text := range tc.text {
					// The text has room to grow to twice its length.
					if said += int64(len(text)); waiting[i] < said || waiting[i] > 2*said+2*stream.Reservation {
						t.Errorf("behind %d bytes of text the stream has %d bytes reserved, want those and a few", said, waiting[i])
					}
				}
			} else if slices.Max(waiting) > 2*stream.Reservation || slices.Max(waiting) != slices.Min(waiting) {
				t.Errorf("behind its pieces the stream has %d bytes reserved, want the same few each time", waiting)
			}
		})
	}
}

// TestMemoryOfAWholeAnswer: the bytes of an answer that the Node holds stay reserved
// until the request ends, for a Policy may refer to them until then.
func TestMemoryOfAWholeAnswer(t *testing.T) {
	const size = 400 << 10
	document, held := request{body: chat("")}, request{body: chat(`"stream":true`)}
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		native  bool
		q       request
		options Options
	}{
		{"a Policy reads it", v1alpha1.AIDialectOpenAI, true, document, Options{HoldDocuments: true}},
		{"façade", v1alpha1.AIDialectOpenAI, false, document, Options{}},
		{"translated", v1alpha1.AIDialectAnthropic, false, document, Options{}},
		{"translated into Responses", v1alpha1.AIDialectAnthropic, false, respond(""), Options{}},
		{"a stream that a Policy reads", v1alpha1.AIDialectOpenAI, true, held, Options{HoldStreams: true, HoldDocuments: true}},
		{"a translated stream that a Policy reads", v1alpha1.AIDialectAnthropic, false, held, Options{HoldStreams: true, HoldDocuments: true}},
		{"a stream translated into Responses that a Policy reads", v1alpha1.AIDialectAnthropic, false, respond(`"stream":true`), Options{HoldStreams: true, HoldDocuments: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.env.Limits.Chunk = 1 << 20
			g.provider("acme", tc.dialect)
			g.enqueue("acme", mockai.Answer{Text: []string{strings.Repeat("a", size)}})
			spec := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))})
			spec.CaptureContent = ptr(false)
			q := setup{options: tc.options, models: []*modelcall.Model{g.model("chat", spec, "acme")}}
			if tc.native {
				q.native = tc.dialect
			}
			g.env.Limits.ResponseBody = 4 << 20 // a stream of Responses says a text four times
			s := g.open(g.route(q), tc.q)
			if s.u == nil || s.u.Source != nil {
				t.Fatalf("answered %d, %v, want a body to read", s.status(), s.err)
			}
			if _, err := io.Copy(&s.got, s.u.Body); err != nil {
				t.Fatal(err)
			}
			if used := g.budget.Used(); s.got.Len() < size || used < int64(s.got.Len()) {
				t.Errorf("%d bytes are reserved before the request ends, want the %d of the answer", used, s.got.Len())
			}
			s.close()
			if used := g.budget.Used(); used != 0 {
				t.Errorf("%d bytes are reserved behind the request", used)
			}
		})
	}
}

// TestMemoryOfAPassingAnswer: an answer that no Policy reads is not held, so it takes
// the same memory whatever its length, with tags for its stored IDs too.
func TestMemoryOfAPassingAnswer(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		r := g.route(setup{native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: isolated}, models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{CaptureContent: ptr(false)}, "acme")}})
		most := int64(0)
		tap(r, func() { most = max(most, g.budget.Used()) })
		var took []int64
		for _, size := range []int{200 << 10, 900 << 10} {
			most = 0
			g.enqueue("acme", mockai.Answer{Text: []string{strings.Repeat("a", size)}})
			s := g.open(r, request{body: chat(""), principal: "user-1"})
			if s.u == nil {
				t.Fatalf("answered %d, %v", s.status(), s.err)
			}
			if _, err := io.CopyBuffer(struct{ io.Writer }{&s.got}, s.u.Body, make([]byte, 16<<10)); err != nil || s.got.Len() < size {
				t.Fatalf("the client reads %d of more than %d bytes, %v", s.got.Len(), size, err)
			}
			took = append(took, max(most, g.budget.Used()))
			s.close()
		}
		if took[0] != took[1] || took[0] > 512<<10 {
			t.Errorf("isolated %v: answers of 200 and of 900 KiB have %d bytes reserved, want the same few", isolated, took)
		}
	}
}

// TestMemoryOfARequest: what the Node has made of the request of the client for a
// provider goes back as soon as that answers and has read it, and not only when a
// stream of minutes ends. What the last event of Responses repeats of the request is
// there, and reserved, as long as the stream is.
func TestMemoryOfARequest(t *testing.T) {
	const size = 400 << 10
	long := strings.Repeat("a b ", size/4)
	ask, responses := request{body: chat(`"stream":true`)}, respond(`"stream":true`)
	for _, tc := range []struct {
		name string
		q    request
		// stays is how much of the request does.
		stays int64
	}{
		{"chat", request{body: strings.Replace(ask.body, "Say hello.", long, 1)}, 0},
		{"responses", request{path: responses.path, body: strings.Replace(responses.body, "Say hello.", long, 1)}, 0},
		{"responses, its instructions", respond(`"stream":true,"instructions":"` + long + `"`), size},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.env.Limits.Chunk = 1 << 20
			g.provider("acme", v1alpha1.AIDialectAnthropic)
			gate := mockai.NewGate()
			t.Cleanup(gate.Open)
			g.enqueue("acme", mockai.Answer{Text: []string{"one ", "two "}, Holds: []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}})
			spec := capped()
			spec.CaptureContent = ptr(false)
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme")}})
			before, waiting := int64(0), int64(-1)
			var s *session
			tap(r, func() {
				if s == nil {
					before = max(before, g.budget.Used())
				} else if waiting < 0 && strings.Contains(s.got.String(), `"one "`) {
					waiting = g.budget.Used()
					gate.Open()
				}
			})
			s = g.open(r, tc.q)
			s.rest()
			// The budget counts in steps of a Reservation.
			if s.code() != "" || before < size || waiting < tc.stays || waiting > tc.stays+3*stream.Reservation {
				t.Errorf("ended with %q: %d bytes are reserved before the answer, and %d as the stream waits, want %d and a few", s.code(), before, waiting, tc.stays)
			}
			if n := g.budget.Used(); n != 0 {
				t.Errorf("%d bytes stay reserved behind the request", n)
			}
		})
	}
}

// TestNoMemory: what the Node has no memory for ends the request with 503 RZ-RT-004,
// which no other candidate makes good, and with nothing left over.
func TestNoMemory(t *testing.T) {
	large := mockai.Answer{Text: []string{strings.Repeat("a", 400<<10)}}
	openai, anthropic := v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	ask, streamed := request{body: chat("")}, request{body: chat(`"stream":true`)}
	for _, tc := range []struct {
		name   string
		total  int64
		native v1alpha1.AIDialect
		// dialect is that of the providers.
		dialect v1alpha1.AIDialect
		options Options
		q       request
		answer  mockai.Answer
		want    []string
	}{
		{"for the request", 64 << 10, "", openai, Options{}, request{body: strings.Replace(ask.body, "Say hello.", strings.Repeat("a b ", 100<<10), 1)}, large, nil},
		{"for an answer that a Policy reads", 512 << 10, openai, openai, Options{HoldDocuments: true}, ask, large, []string{"acme interrupted"}},
		{"for an answer of the façade", 512 << 10, "", openai, Options{}, ask, large, []string{"acme interrupted"}},
		{"for a translated answer", 512 << 10, "", anthropic, Options{}, ask, large, []string{"acme interrupted"}},
		{"for an answer translated into Responses", 512 << 10, "", anthropic, Options{}, respond(""), large, []string{"acme interrupted"}},
		{"for the first event of a stream", 512 << 10, "", anthropic, Options{}, streamed, large, []string{"acme interrupted"}},
		{"for the first event of a stream of Responses", 512 << 10, "", anthropic, Options{}, respond(`"stream":true`), large, []string{"acme interrupted"}},
		{"for a stream that a Policy reads", 512 << 10, "", anthropic, Options{HoldStreams: true}, streamed, large, []string{"acme interrupted"}},
		{"for a stream of Responses that a Policy reads", 1 << 20, "", anthropic, Options{HoldStreams: true}, respond(`"stream":true`), large, []string{"acme interrupted"}},
		{"for the words of an error", 512 << 10, "", openai, Options{}, ask, mockai.Answer{Failure: mockai.ContextExceeded}, []string{"acme failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.limit(tc.total)
			g.env.Limits.Chunk = 1 << 20
			g.provider("acme", tc.dialect)
			g.provider("second", tc.dialect)
			g.enqueue("acme", tc.answer)
			spec := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))})
			s := g.send(g.route(setup{native: tc.native, options: tc.options, models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}}), tc.q)
			if s.status() != http.StatusServiceUnavailable || s.code() != "RZ-RT-004" || !slices.Equal(s.attempts(), tc.want) {
				t.Errorf("answered %d %s after %v, want 503 RZ-RT-004 after %v", s.status(), s.code(), s.attempts(), tc.want)
			}
		})
	}
}

// TestPayload: a transport that still reads the body of a call finds it gone once the
// call is over, and the Node knows when no transport needs it any more: HTTP/2 closes
// the body with the end of the answer only.
func TestPayload(t *testing.T) {
	p := newPayload([]byte("0123456789"))
	if !p.idle() {
		t.Error("a payload that nobody reads is not idle")
	}
	first, second, third := p.reader(), p.reader(), p.reader()
	b := make([]byte, 4)
	if n, err := first.Read(b); n != 4 || err != nil || string(b) != "0123" {
		t.Errorf("Read() = %d, %v with %q", n, err, b)
	}
	if rest, err := io.ReadAll(second); err != nil || string(rest) != "0123456789" {
		t.Errorf("another reader reads %q, %v", rest, err)
	}
	_ = third.Close()
	if _ = third.Close(); p.idle() {
		t.Error("the payload is idle while a transport has read half of it")
	}
	if _ = first.Close(); !p.idle() {
		t.Error("the payload is not idle once each transport has read it or closed it")
	}
	late := p.reader()
	p.drop()
	if _, err := late.Read(b); !errors.Is(err, errDropped) {
		t.Errorf("a read behind the end of the call: %v, want %v", err, errDropped)
	}
	if _, err := second.Read(b); !errors.Is(err, io.EOF) {
		t.Errorf("a read behind the last byte: %v, want io.EOF", err)
	}
	if _, err := first.Read(b); !errors.Is(err, errDropped) {
		t.Errorf("a read of a closed body: %v, want an error", err)
	}
	if empty := newPayload(nil); !empty.idle() || empty.reader() == nil || !empty.idle() {
		t.Error("an empty payload is busy")
	}
}
