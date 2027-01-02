// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// way is a way of an answer through the Node, by what that holds of it meanwhile.
type way struct {
	name string
	// dialect is that of the providers, and of the surface when native is set.
	dialect        v1alpha1.AIDialect
	native, stream bool
	// responses says that the client speaks the Responses API, which the façade translates.
	responses bool
	options   Options
	// one has the provider answer the request for a stream with one document.
	one bool
	// chunk has a Policy of the Upstream read the events, and read one that reads all
	// of the answer.
	chunk, read bool
	// whole says that the Node has all of the answer before the client gets any of it,
	// and early that a refusal has begun to go out by the time that it shows.
	whole, early bool
}

// ways are all of them.
func ways() []way {
	const openai, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	hold := Options{HoldStreams: true, HoldDocuments: true}
	return []way{
		{name: "a document that passes", dialect: openai, native: true},
		{name: "a document whose stored IDs get tags", dialect: openai, native: true, options: Options{Isolated: true}},
		{name: "a document that a Policy of the Route reads", dialect: openai, native: true, options: hold, whole: true},
		{name: "a document that a Policy of the Upstream reads", dialect: openai, native: true, options: Options{HoldDocuments: true}, read: true, whole: true},
		{name: "a document of the façade", dialect: openai, whole: true},
		{name: "a translated document", dialect: anthropic, whole: true},
		{name: "a document that becomes a stream", dialect: openai, stream: true, one: true, whole: true},
		{name: "a stream that passes", dialect: openai, native: true, stream: true, early: true},
		{name: "a translated stream", dialect: anthropic, stream: true},
		{name: "a stream that a Policy of the Route reads", dialect: openai, native: true, stream: true, options: hold, whole: true},
		{name: "a translated stream that a Policy of the Route reads", dialect: anthropic, stream: true, options: hold, whole: true},
		{name: "a stream that a Policy of the Upstream reads", dialect: openai, stream: true, read: true, whole: true},
		{name: "a stream that Policies of both read", dialect: openai, stream: true, options: hold, read: true, whole: true},
		{name: "a stream whose events a Policy of the Upstream reads", dialect: anthropic, stream: true, chunk: true},
		{name: "a stream whose events a Policy of the Upstream reads and that the Node holds", dialect: openai, stream: true, options: hold, chunk: true, whole: true},
		{name: "a document translated into Responses", dialect: anthropic, responses: true, whole: true},
		{name: "a document that becomes a stream of Responses", dialect: anthropic, responses: true, stream: true, one: true, whole: true},
		{name: "a stream translated into Responses", dialect: anthropic, responses: true, stream: true},
		{name: "a stream translated into Responses that a Policy of the Route reads", dialect: anthropic, responses: true, stream: true, options: hold, whole: true},
		{name: "a stream translated into Responses that a Policy of the Upstream reads", dialect: anthropic, responses: true, stream: true, read: true, whole: true},
		{name: "a stream translated into Responses whose events a Policy of the Upstream reads", dialect: anthropic, responses: true, stream: true, chunk: true},
	}
}

// policies are those of the Upstream, nil for none. One that reads the answer calls
// begins before, and where it cannot read that it refuses it, as failureMode: closed
// has it.
func (w way) policies(begins func()) *hooks {
	switch {
	case w.chunk:
		return &hooks{chunk: func(filter.Chunk) {}}
	case w.read:
		return &hooks{body: func(leg *filter.Leg) *filter.Response {
			begins()
			b, err := io.ReadAll(leg.Response.Body)
			if err != nil {
				return refusing()
			}
			leg.Response.Body = io.NopCloser(strings.NewReader(string(b)))
			return nil
		}}
	default:
		return nil
	}
}

// says returns the answer a, a text or a refusal, as the provider of w gives it.
func (w way) says(a mockai.Answer) mockai.Answer {
	if !w.one || a.Failure != "" {
		return a
	}
	format, finish := `{"id":"c1","object":"chat.completion","created":7,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":%q}],"usage":{"prompt_tokens":2,"completion_tokens":4,"total_tokens":6}}`, "stop"
	refused := a.Stop == mockai.StopRefused
	if refused {
		finish = "content_filter"
	}
	if w.dialect == v1alpha1.AIDialectAnthropic {
		format, finish = `{"id":"m1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":%q}],"stop_reason":%q,"usage":{"input_tokens":2,"output_tokens":4}}`, "end_turn"
		if refused {
			format, finish = strings.Replace(format, `{"type":"text","text":%q}`, "%.0s", 1), "refusal"
		}
	}
	b := fmt.Appendf(nil, format, strings.Join(a.Text, ""), finish)
	a.Text, a.Stop = nil, mockai.StopEnd
	a.Raw, a.Header = &mockai.Raw{Writes: pieces(b, len(b)/2+1)}, http.Header{"Content-Type": {"application/json"}}
	return a
}

// setup returns the Route of w with two candidates, acme and second, that each take
// one connection, and the request that goes the way. fallback is that of the model for
// refusals.
func (g *rig) setup(w way, fallback bool) (*Route, request) {
	g.t.Helper()
	spec := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))})
	spec.ContentPolicyFallback = &fallback
	g.provider("acme", w.dialect)
	g.provider("second", w.dialect)
	q := setup{options: w.options, models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}, spec: v1alpha1.UpstreamSpec{
		Retries:        &v1alpha1.Retries{Attempts: ptr(int32(0))},
		CircuitBreaker: &v1alpha1.CircuitBreaker{MaxConnections: ptr(int32(1)), MaxPendingRequests: ptr(int32(0))},
	}}
	if w.native {
		q.native = w.dialect
	}
	ask := facades()[0]
	if w.responses {
		ask = facades()[1]
	}
	send := ask.ask(w.stream, "")
	send.principal = "user-1"
	return g.route(q), send
}

// TestEveryEndGivesTheMemoryBack: whatever becomes of an answer, and whatever the
// Node held of it by then, nothing stays reserved from limits.maxBufferedBytes behind
// the request (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic").
func TestEveryEndGivesTheMemoryBack(t *testing.T) {
	const answered, broken = "", "RZ-AI-009"
	type end struct {
		code     string
		attempts []string
	}
	good := []string{"acme reported"}
	short, long := mockai.Answer{Text: []string{"one ", "two"}}, mockai.Answer{Text: words(2 << 10)}
	other := mockai.Answer{Text: []string{hello}}
	for _, tc := range []struct {
		name         string
		acme, second mockai.Answer
		// fallback is contentPolicyFallback.
		fallback bool
		// ends is what ends the request while the provider waits behind the first piece,
		// and the Node for the rest of the answer.
		ends func(*session)
		// do is what becomes of the response, nil when the client reads it.
		do   func(*session)
		want func(way) end
	}{
		{
			name: "the client gets it", acme: short,
			want: func(way) end { return end{answered, good} },
		},
		{
			name: "the client reads none of it", acme: long, do: (*session).close,
			want: func(w way) end {
				if w.whole {
					return end{answered, good}
				}
				return end{answered, []string{"acme interrupted"}}
			},
		},
		{
			name: "refused, and the next candidate answers", acme: declined(), second: other, fallback: true,
			want: func(w way) end {
				if w.early {
					return end{answered, good}
				}
				return end{answered, []string{"acme reported", "second reported"}}
			},
		},
		{
			name: "refused, and no other candidate answers", acme: declined(), second: mockai.Answer{Failure: mockai.RateLimited}, fallback: true,
			want: func(w way) end {
				if w.early {
					return end{answered, good}
				}
				return end{answered, []string{"acme reported", "second failed"}}
			},
		},
		{
			name: "refused by both", acme: declined(), second: declined(), fallback: true,
			want: func(w way) end {
				if w.early {
					return end{answered, good}
				}
				return end{answered, []string{"acme reported", "second reported"}}
			},
		},
		{
			name: "refused, and nobody else is asked", acme: declined(), second: other,
			want: func(way) end { return end{answered, good} },
		},
		{
			name: "it breaks off", acme: mockai.Answer{Text: short.Text, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}}, second: other,
			want: func(w way) end {
				if w.whole {
					return end{answered, []string{"acme interrupted", "second reported"}}
				}
				return end{broken, []string{"acme interrupted"}}
			},
		},
		{
			name: "it is longer than an answer may be", acme: mockai.Answer{Text: slices.Repeat([]string{strings.Repeat("a", 60<<10)}, 20)}, second: other,
			want: func(w way) end {
				switch streams := w.responses && w.stream && !w.one; {
				case streams && w.whole:
					// The last event of Responses repeats the answer, for which it has no room.
					return end{answered, []string{"acme abandoned", "second reported"}}
				case streams:
					return end{"RZ-RT-013", []string{"acme interrupted"}}
				case w.whole:
					return end{"RZ-AI-013", []string{"acme oversized"}}
				default:
					return end{answered, good}
				}
			},
		},
		{
			name: "the client leaves meanwhile", acme: short, ends: (*session).leave,
			want: func(w way) end {
				if w.whole {
					return end{"RZ-UP-003", []string{"acme disconnect"}}
				}
				return end{answered, []string{"acme disconnect"}}
			},
		},
		{
			name: "the time of the Route is over meanwhile", acme: short, ends: func(s *session) { s.g.clk.Advance(time.Minute) },
			want: func(w way) end {
				switch {
				case w.whole && w.stream && !w.one:
					return end{"RZ-RT-034", []string{"acme interrupted"}}
				case w.whole:
					return end{"RZ-UP-003", []string{"acme interrupted"}}
				default:
					return end{broken, []string{"acme interrupted"}}
				}
			},
		},
	} {
		for _, w := range ways() {
			t.Run(tc.name+", "+w.name, func(t *testing.T) {
				g := newRig(t)
				r, q := g.setup(w, tc.fallback)
				acme, started, wait := w.says(tc.acme), make(chan *session, 1), func() {}
				q.started = func(s *session) { started <- s }
				q.hooks = w.policies(func() {
					if tc.ends != nil {
						tc.ends(<-started)
					}
				})
				if tc.ends != nil {
					gate := mockai.NewGate()
					t.Cleanup(gate.Open)
					acme.Holds = []mockai.Hold{{At: mockai.AfterPiece(1), Gate: gate}}
					if w.whole && (!w.read || !w.stream) {
						// The Node reads a document in the leg, and holds a stream behind it,
						// unless a Policy of the Upstream reads that.
						holds := func(context.Context) error { return nil }
						if w.stream && !w.one {
							holds = await(r)
						}
						wait = g.beside(func(ctx context.Context) error {
							if err := errors.Join(gate.Wait(ctx, 1), holds(ctx)); err != nil {
								return err
							}
							tc.ends(<-started)
							return nil
						})
					}
				}
				g.enqueue("acme", acme)
				g.enqueue("second", w.says(tc.second))
				s := g.open(r, q)
				switch {
				case tc.do != nil:
					tc.do(s)
				case tc.ends != nil && !w.whole:
					tc.ends(s)
					s.rest()
				default:
					s.rest()
				}
				wait()
				if want := tc.want(w); s.code() != want.code || !slices.Equal(s.attempts(), want.attempts) {
					t.Errorf("ended with %q (%v, %v) after %v, want %q after %v", s.code(), s.err, s.over, s.attempts(), want.code, want.attempts)
				}
				if n := g.budget.Used(); n != 0 {
					t.Errorf("%d bytes stay reserved", n)
				}
				if h := q.hooks; h != nil && h.begun != h.ended {
					t.Errorf("%d legs began and %d ended", h.begun, h.ended)
				}
			})
		}
	}
}

// faults counts down to the place where the Node of a test panics.
type faults struct{ left int }

// here is such a place.
func (f *faults) here() {
	if f.left--; f.left == 0 {
		panic("a fault")
	}
}

// faultyClock is a clock whose every look is such a place.
type faultyClock struct {
	clock.Clock
	*faults
}

// Now implements clock.Clock.
func (c faultyClock) Now() time.Time {
	c.here()
	return c.Clock.Now()
}

// survive takes q through r as the request handler does, for which a panic ends the
// request: it closes what it has and asks for nothing else.
func (g *rig) survive(r *Route, q request) (s *session, fault any) {
	g.t.Helper()
	q.started = func(v *session) { s = v }
	defer func() {
		if fault = recover(); fault == nil {
			return
		}
		s.closed = true
		if s.stream != nil {
			s.stream.Close()
		}
		if s.u != nil && s.u.Body != nil {
			_ = s.u.Body.Close()
		}
		s.span.End(http.StatusInternalServerError, "", "")
	}()
	return g.send(r, q), nil
}

// TestAFaultGivesEverythingBack: a panic wherever the Node reads an answer or looks at
// its clock costs the request, for which the request handler answers, and nothing
// else: no reserved byte, no slot of the candidate, no span and no leg.
func TestAFaultGivesEverythingBack(t *testing.T) {
	for _, w := range ways() {
		for _, tc := range []struct {
			name         string
			acme, second mockai.Answer
		}{
			{"it answers", mockai.Answer{Text: []string{"one ", "two"}}, mockai.Answer{}},
			{"it refuses", declined(), mockai.Answer{Failure: mockai.RateLimited}},
		} {
			for _, clocked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, %s, at the clock %v", w.name, tc.name, clocked), func(t *testing.T) {
					g := newRig(t)
					f := &faults{}
					if clocked {
						g.env.Clock = faultyClock{g.clk, f}
					}
					r, q := g.setup(w, true)
					if !clocked {
						tap(r, f.here)
					}
					for name, a := range map[string]mockai.Answer{"acme": tc.acme, "second": tc.second} {
						if err := g.mocks[name].SetAnswer(mockai.Generate, w.says(a)); err != nil {
							t.Fatal(err)
						}
					}
					for n := 1; ; n++ {
						f.left = n
						q.hooks = w.policies(func() {})
						s, fault := g.survive(r, q)
						if used, open := g.budget.Used(), g.spans.open(); used != 0 || len(open) != 0 {
							t.Fatalf("a fault at the place %d leaves %d bytes reserved and the spans of the attempts %v open", n, used, open)
						}
						if h := q.hooks; h != nil && h.begun != h.ended {
							t.Fatalf("a fault at the place %d leaves %d of %d legs open", n, h.begun-h.ended, h.begun)
						}
						if fault != nil {
							continue
						}
						if s.status() != http.StatusOK || s.code() != "" || n < 3 {
							t.Errorf("behind %d faults the Node answers %d %s (%v): are the slots taken?", n-1, s.status(), s.code(), s.err)
						}
						break
					}
				})
			}
		}
	}
}
