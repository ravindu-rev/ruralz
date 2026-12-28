// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// marks are pieces of memory that a test watches without holding them.
type marks struct {
	mu  sync.Mutex
	all []weak.Pointer[byte]
}

// add marks b.
func (m *marks) add(b []byte) {
	if len(b) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.all = append(m.all, weak.Make(&b[0]))
}

// left returns how many of the pieces somebody still refers to, and how many there
// were.
func (m *marks) left() (n, of int) {
	// The first collection moves what a sync.Pool keeps, and the second one frees it.
	runtime.GC()
	runtime.GC()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.all {
		if p.Value() != nil {
			n++
		}
	}
	return n, len(m.all)
}

// marked is the runtime of a candidate that marks the memory which the Node reads the
// answers of its provider into.
type marked struct {
	Runtime
	into *marks
}

// Leg implements Runtime.
func (r marked) Leg(ctx context.Context, o *snapshot.Outbound, t upstream.Target) (*snapshot.UpstreamResponse, error) {
	t.Caller = markedCaller{t.Caller, r.into}
	return r.Runtime.Leg(ctx, o, t)
}

// markedCaller is the upstream.Caller of a marked runtime.
type markedCaller struct {
	upstream.Caller
	into *marks
}

// Receive implements upstream.Caller.
func (c markedCaller) Receive(ctx context.Context, resp *http.Response) (*http.Response, error) {
	resp.Body = markedBody{resp.Body, c.into}
	return c.Caller.Receive(ctx, resp)
}

// markedBody is the body of an answer to a markedCaller.
type markedBody struct {
	io.ReadCloser
	into *marks
}

// Read implements io.Reader.
func (b markedBody) Read(p []byte) (int, error) {
	b.into.add(p)
	return b.ReadCloser.Read(p)
}

// markedCall is the credential of a candidate that marks the body of each call to it.
type markedCall struct {
	Credential
	into *marks
}

// Attach implements Credential.
func (c markedCall) Attach(ctx context.Context, wait emit.Excluder, r *http.Request) error {
	if p, ok := r.Body.(*payloadReader); ok {
		c.into.add(p.p.data)
	}
	return c.Credential.Attach(ctx, wait, r)
}

// TestMemoryOfAFallback: while the next candidate is asked, and once that has
// answered, a request holds what it would hold had nobody been asked before. Neither
// the call of a candidate that failed nor what the Node has read of its answer stays
// reserved, and nothing refers to them. The last refusal for a content policy waits
// until another candidate answers, for the client gets it where none does
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback", "Memory of AI traffic").
func TestMemoryOfAFallback(t *testing.T) {
	const size = 400 << 10
	long := strings.Repeat("a b ", size/4)
	openai, anthropic := v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
	hold := Options{HoldStreams: true, HoldDocuments: true}
	broken := mockai.Answer{Text: []string{long, "end"}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}}
	// A refusal has no content, so what makes it long is a field that no client needs.
	refusal := raw(`{"id":"c1","object":"chat.completion","created":7,"model":"m","system_fingerprint":"`+long+
		`","choices":[{"index":0,"message":{"role":"assistant","content":null},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":2,"completion_tokens":0,"total_tokens":2}}`,
		"Content-Type", "application/json")
	refusals := raw(`data: {"id":"c1","object":"chat.completion.chunk","created":7,"model":"m","system_fingerprint":"`+long+
		`","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`+"\n\ndata: [DONE]\n\n",
		"Content-Type", "text/event-stream")
	apart := raw(long)
	apart.Raw.Status = http.StatusInternalServerError

	for _, tc := range []struct {
		name string
		// dialect is that of the providers that fail, and answer what they say.
		dialect v1alpha1.AIDialect
		options Options
		stream  bool
		prompt  string
		answer  mockai.Answer
		// waits says that the last answer waits for another candidate's.
		waits bool
	}{
		{"the request in the API of the provider", anthropic, Options{}, false, long, mockai.Answer{Failure: mockai.Broken}, false},
		{"the words of an error", openai, Options{}, false, hello, apart, false},
		{"a document that breaks off", openai, Options{}, false, hello, broken, false},
		{"a translated document that breaks off", anthropic, Options{}, false, hello, broken, false},
		{"a held stream that breaks off", openai, hold, true, hello, broken, false},
		{"a translated and held stream that breaks off", anthropic, hold, true, hello, broken, false},
		{"a refusal", openai, Options{}, false, hello, refusal, true},
		{"a held stream that is a refusal", openai, hold, true, hello, refusals, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// takes returns what the request has reserved while the last of the candidates is
			// asked, and once that has answered.
			takes := func(candidates ...string) (asked, answered int64) {
				g := newRig(t)
				g.env.Limits.Chunk = 1 << 20
				spec := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))})
				spec.ContentPolicyFallback = ptr(true)
				gate := mockai.NewGate()
				t.Cleanup(gate.Open)
				for _, name := range candidates {
					if name == "last" {
						g.provider(name, v1alpha1.AIDialectGemini)
						g.enqueue(name, mockai.Answer{Text: []string{"one ", "two"}, Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}})
						continue
					}
					g.provider(name, tc.dialect)
					g.enqueue(name, tc.answer)
				}
				r := g.route(setup{options: tc.options, models: []*modelcall.Model{g.model("chat", spec, candidates...)}})
				calls, answers := map[string]*marks{}, map[string]*marks{}
				for _, c := range r.up.Models[0].Candidates {
					calls[c.Name], answers[c.Name] = &marks{}, &marks{}
					target := r.up.Targets[c]
					target.Runtime = marked{target.Runtime, answers[c.Name]}
					target.Credential = markedCall{target.Credential, calls[c.Name]}
				}

				gone := func(when, what string, m *marks) {
					if n, of := m.left(); n > 0 || of == 0 {
						t.Errorf("%s: something refers to %d of %d pieces of %s", when, n, of, what)
					}
				}
				wait := g.beside(func(ctx context.Context) error {
					defer gate.Open()
					if err := gate.Wait(ctx, 1); err != nil {
						return err
					}
					asked = g.budget.Used()
					for i, name := range candidates[:len(candidates)-1] {
						gone("while the last candidate is asked", "the call of "+name, calls[name])
						if !tc.waits || i < len(candidates)-2 {
							gone("while the last candidate is asked", "the answer of "+name, answers[name])
						}
					}
					return nil
				})
				body := strings.Replace(chat(fmt.Sprintf(`"stream":%v`, tc.stream)), "Say hello.", tc.prompt, 1)
				s := g.open(r, request{body: body})
				answered = g.budget.Used()
				wait()
				if len(candidates) > 1 {
					gone("once the last candidate has answered", "the answer of the one before", answers[candidates[len(candidates)-2]])
				}
				s.rest()
				if s.status() != http.StatusOK || s.code() != "" || len(s.attempts()) != len(candidates) || !strings.Contains(s.got.String(), "two") {
					t.Fatalf("answered %d %s after %v: %.200s", s.status(), s.code(), s.attempts(), s.got.String())
				}
				return asked, answered
			}
			alone, whole := takes("last")
			want := alone
			if tc.waits {
				if want, _ = takes("next", "last"); want-alone < size {
					t.Errorf("a refusal of %d bytes that waits has %d reserved", size, want-alone)
				}
			}
			asked, answered := takes("first", "next", "last")
			if asked != want {
				t.Errorf("behind two candidates that failed the request has %d bytes reserved, want %d", asked, want)
			}
			if answered != whole {
				t.Errorf("with the answer the request has %d bytes reserved, want the %d of one that asks nobody else", answered, whole)
			}
		})
	}
}
