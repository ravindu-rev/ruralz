// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// anyFailure is a retryOn that retries whatever it may.
const anyFailure = `error != null || response.status >= 400`

// raw returns an answer of the bytes of body, with more header fields.
func raw(body string, header ...string) mockai.Answer {
	h := http.Header{}
	for i := 0; i+1 < len(header); i += 2 {
		h[header[i]] = []string{header[i+1]}
	}
	return mockai.Answer{Raw: &mockai.Raw{Writes: [][]byte{[]byte(body)}}, Header: h}
}

// declined is an answer in which the model writes nothing, since the content policy of
// its provider forbids it.
func declined() mockai.Answer { return mockai.Answer{Stop: mockai.StopRefused} }

// TestProviderFallback: each row of the fallback trigger matrix of
// docs/architecture/06-ai-llm-gateway.md "Provider Fallback", with a retryOn that
// holds for every failure: whether the same candidate is tried again, whether the
// next one is asked, what the client learns where there is none, and as which class
// the metrics count the attempts that failed, those of the last candidate too.
func TestProviderFallback(t *testing.T) {
	const wide = 200 << 10
	for _, tc := range []struct {
		name string
		// dialect is that of the first candidate, openai by default.
		dialect v1alpha1.AIDialect
		// native makes the surface that of the dialect, which the second candidate then has
		// too. q is the request, the chat completions of the façade with more by default.
		native bool
		q      request
		spec   v1alpha1.AIModelSpec
		more   string
		// answer is what the first candidate always does; nil is one that cannot be
		// reached.
		answer *mockai.Answer
		// retried and falls say what follows a failure, and settled is how each attempt
		// at the first candidate is settled, the last one of a call without another
		// candidate as alone, if that is something else. class is the error class of one
		// that has failed.
		retried, falls bool
		settled, alone usage.Settlement
		class          string
		status         int
		code, detail   string
	}{
		{
			name: "a provider that nobody can reach", retried: true, falls: true,
			settled: usage.SettlementFailed, class: "connect", status: 502, code: "RZ-AI-005",
		},
		{
			name: "a reset before the header", answer: &mockai.Answer{Fault: &mockai.Fault{Kind: mockai.Cut}}, retried: true, falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a server error", answer: &mockai.Answer{Failure: mockai.Broken}, retried: true, falls: true,
			settled: usage.SettlementFailed, class: "server_error", status: 502, code: "RZ-AI-005",
		},
		{
			name: "a provider without capacity", dialect: v1alpha1.AIDialectAnthropic, answer: &mockai.Answer{Failure: mockai.Overloaded}, retried: true, falls: true,
			settled: usage.SettlementFailed, class: "server_error", status: 502, code: "RZ-AI-005",
		},
		{
			name: "a rate limit", answer: &mockai.Answer{Failure: mockai.RateLimited}, falls: true,
			settled: usage.SettlementFailed, class: "rate_limit", status: 503, code: "RZ-AI-005",
		},
		{
			name: "a rate limit of bedrock", dialect: v1alpha1.AIDialectBedrock, answer: &mockai.Answer{Failure: mockai.RateLimited}, falls: true,
			settled: usage.SettlementFailed, class: "rate_limit", status: 503, code: "RZ-AI-005",
		},
		{
			name: "a rate limit of InvokeModel", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(false).q,
			answer: &mockai.Answer{Failure: mockai.RateLimited}, falls: true,
			settled: usage.SettlementFailed, class: "rate_limit", status: 503, code: "RZ-AI-005",
		},
		{
			name: "a stream of InvokeModel without capacity", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(true).q,
			answer: &mockai.Answer{Failure: mockai.Overloaded}, retried: true, falls: true,
			settled: usage.SettlementFailed, class: "server_error", status: 502, code: "RZ-AI-005",
		},
		{
			name: "a spend cap", dialect: v1alpha1.AIDialectAnthropic, answer: &mockai.Answer{Failure: mockai.SpendCapped}, falls: true,
			settled: usage.SettlementFailed, class: "spend_cap", status: 502, code: "RZ-AI-005",
		},
		{
			name: "a credential that the provider does not know", answer: &mockai.Answer{Failure: mockai.Unauthenticated}, falls: true,
			settled: usage.SettlementFailed, class: "credential", status: 502, code: "RZ-AI-005",
		},
		{
			name: "a credential that may not call the model", dialect: v1alpha1.AIDialectGemini, answer: &mockai.Answer{Failure: mockai.Forbidden}, falls: true,
			settled: usage.SettlementFailed, class: "credential", status: 502, code: "RZ-AI-005",
		},
		{
			name: "an input that the model cannot hold", answer: &mockai.Answer{Failure: mockai.ContextExceeded}, falls: true,
			settled: usage.SettlementFailed, class: "context_window", status: 400, code: "RZ-AI-011",
			detail: "the prompt is too long: the provider refuses the request with status 400 (context_length_exceeded)",
		},
		{
			name: "an input that the model of anthropic cannot hold", dialect: v1alpha1.AIDialectAnthropic, answer: &mockai.Answer{Failure: mockai.ContextExceeded}, falls: true,
			settled: usage.SettlementFailed, class: "context_window", status: 400, code: "RZ-AI-011",
			detail: "the prompt is too long: the provider refuses the request with status 400 (invalid_request_error)",
		},
		{
			name: "a model that the provider does not have", answer: &mockai.Answer{Failure: mockai.UnknownModel}, falls: true,
			settled: usage.SettlementFailed, class: "unknown_model", status: 502, code: "RZ-AI-005",
		},
		{
			name: "an invalid request", answer: &mockai.Answer{Failure: mockai.Invalid},
			settled: usage.SettlementFailed, class: "invalid_request", status: 400, code: "RZ-AI-011", detail: "the provider refuses the request with status 400 (invalid_request_error)",
		},
		{
			name: "a refusal for the content policy", answer: &mockai.Answer{Failure: mockai.PolicyRefused},
			settled: usage.SettlementFailed, class: "content_policy", status: 400, code: "RZ-AI-012", detail: "the content policy of the provider refuses the request with status 400 (invalid_prompt)",
		},
		{
			name: "a refusal under contentPolicyFallback", spec: v1alpha1.AIModelSpec{ContentPolicyFallback: ptr(true)}, answer: &mockai.Answer{Failure: mockai.PolicyRefused}, falls: true,
			settled: usage.SettlementFailed, class: "content_policy", status: 400, code: "RZ-AI-012", detail: "the content policy of the provider refuses the request with status 400 (invalid_prompt)",
		},
		{
			name: "an error in the place of the first content", dialect: v1alpha1.AIDialectAnthropic, more: `"stream":true`,
			answer: &mockai.Answer{Text: []string{"Hi"}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Report}}, falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "an exception in the place of the first content", dialect: v1alpha1.AIDialectBedrock, more: `"stream":true`,
			answer: &mockai.Answer{Text: []string{"Hi"}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Report, Failure: mockai.ModelFailed}}, falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "an exception in the place of the first content of InvokeModel", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(true).q,
			answer: &mockai.Answer{Text: []string{"Hi"}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Report, Failure: mockai.TimedOut}}, falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "an error in a chunk before any content", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(true).q,
			answer: ptr(raw(chunksOf(t, invokeStart, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`))), falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a stream of InvokeModel without a chunk", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(true).q,
			answer: ptr(raw("")), falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a stream that breaks off before any content", more: `"stream":true`,
			answer: &mockai.Answer{Text: []string{"Hi"}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Cut}}, falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a stream that ends before any content", more: `"stream":true`,
			answer: &mockai.Answer{Text: []string{"Hi"}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Quit}}, falls: true,
			settled: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "an empty answer", answer: ptr(raw("")), falls: true,
			settled: usage.SettlementNoneReported, status: 502, code: "RZ-AI-005",
		},
		{
			name: "an answer that is no JSON", dialect: v1alpha1.AIDialectAnthropic, answer: ptr(raw("<html>")), falls: true,
			settled: usage.SettlementNoneReported, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a page that would pass as it is", native: true, answer: ptr(raw("\r\n<!doctype html>\n", "Content-Type", "text/html")), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a string that would pass as it is", native: true, answer: ptr(raw(`"the service is not available"`, "Content-Type", "application/json")), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a stream of no events", more: `"stream":true`, answer: ptr(raw("data: <html>\n\n")), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a chunk that is no base64", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(true).q,
			answer: ptr(raw(payloadsOf(t, `{"bytes":"{\"type\":\"ping\"}"}`))), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a chunk that holds no event", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(true).q,
			answer: ptr(raw(chunksOf(t, "<html>"))), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "an answer in a coding that nobody has asked for", answer: ptr(raw("{}", "Content-Encoding", "gzip")), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-AI-005",
		},
		{
			name: "a frame over the cap before any content", more: `"stream":true`, answer: ptr(raw("data: " + strings.Repeat(" ", wide) + "{}\n\n")), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-RT-013",
		},
		{
			name: "a chunk over the cap before any content", dialect: v1alpha1.AIDialectBedrock, native: true, q: invocation(true).q,
			answer: ptr(raw(chunksOf(t, `{"type":"ping","x":"`+strings.Repeat("a", wide)+`"}`))), falls: true,
			settled: usage.SettlementAbandoned, alone: usage.SettlementInterrupted, status: 502, code: "RZ-RT-013",
		},
		{
			name: "an answer that the Node cannot hold", dialect: v1alpha1.AIDialectAnthropic,
			answer:  ptr(raw(`{"type":"message","content":[{"type":"text","text":"` + strings.Repeat("a", 1<<20) + `"}]}`)),
			settled: usage.SettlementOversized, status: 502, code: "RZ-AI-013",
		},
	} {
		for _, second := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, a second candidate: %v", tc.name, second), func(t *testing.T) {
				g := newRig(t)
				d := tc.dialect
				if d == "" {
					d = v1alpha1.AIDialectOpenAI
				}
				first, names := g.provider("acme", d), []string{"acme"}
				if tc.answer == nil {
					if err := first.Close(); err != nil {
						t.Fatal(err)
					}
				} else if err := first.SetAnswer(mockai.Generate, *tc.answer); err != nil {
					t.Fatal(err)
				}
				spec, native, other := tc.spec, v1alpha1.AIDialect(""), v1alpha1.AIDialectOpenAI
				spec.Limits = &v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(40))}
				if tc.native {
					native, other = d, d
				}
				if second {
					g.provider("second", other)
					names = append(names, "second")
				}
				m := g.model("chat", spec, names...)
				r := g.route(setup{native: native, models: []*modelcall.Model{m}, retryOn: anyFailure})
				q := tc.q
				if q.body == "" {
					q.body = chat(tc.more)
				}
				s := g.send(r, q)

				want := []string{"acme " + string(tc.settled)}
				if tc.retried {
					want = append(want, want[0])
				}
				if second && tc.falls {
					want = append(want, "second reported")
					if s.status() != http.StatusOK || !strings.Contains(readable(s.got.String()), "Hello") {
						t.Errorf("answered %d %s: %s, want the answer of the second candidate", s.status(), s.code(), s.got.String())
					}
				} else {
					if tc.alone != "" {
						want[len(want)-1] = "acme " + string(tc.alone)
					}
					if s.status() != tc.status || s.code() != tc.code || s.err != nil {
						t.Errorf("answered %d %s (%v), want %d %s", s.status(), s.code(), s.err, tc.status, tc.code)
					}
					if s.refused == nil || s.refused.Detail != tc.detail {
						t.Errorf("the detail is %+v, want %q", s.refused, tc.detail)
					}
					if s.u.Attempts != len(want) || s.u.Upstream != "llm" || s.u.Endpoint == "" {
						t.Errorf("the response says %d attempts at %q, Endpoint %q; want %d at llm", s.u.Attempts, s.u.Upstream, s.u.Endpoint, len(want))
					}
				}
				if got := s.attempts(); !slices.Equal(got, want) {
					t.Errorf("the attempts are %v, want %v", got, want)
				}
				var failures []string
				if tc.class != "" {
					tries := 1
					if tc.retried {
						tries = 2
					}
					failures = []string{fmt.Sprintf("%s %d", tc.class, tries)}
				}
				if got := g.failures(m, 0); !slices.Equal(got, failures) {
					t.Errorf("the failed attempts are counted as %v, want %v", got, failures)
				}
			})
		}
	}
}

// TestRetryOnDecides: without a retryOn that says so, a call, which is a POST, is
// tried again only where no connection came about, and retries.attempts counts the
// tries for each candidate.
func TestRetryOnDecides(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retries *v1alpha1.Retries
		retryOn string
		want    int
	}{
		{"by default", nil, "", 1},
		{"for a server error", nil, `response.status == 500`, 2},
		{"three times", &v1alpha1.Retries{Attempts: ptr(int32(3))}, `response.status == 500`, 4},
		{"never", &v1alpha1.Retries{Attempts: ptr(int32(0))}, `response.status == 500`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			for _, name := range []string{"acme", "second"} {
				if err := g.provider(name, v1alpha1.AIDialectOpenAI).SetAnswer(mockai.Generate, mockai.Answer{Failure: mockai.Broken}); err != nil {
					t.Fatal(err)
				}
			}
			s := g.send(g.route(setup{
				models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, retryOn: tc.retryOn, spec: v1alpha1.UpstreamSpec{Retries: tc.retries},
			}), request{body: chat("")})
			if s.status() != 502 || s.code() != "RZ-AI-005" {
				t.Errorf("answered %d %s, want 502 RZ-AI-005", s.status(), s.code())
			}
			for _, name := range []string{"acme", "second"} {
				if n := len(g.mocks[name].Calls()); n != tc.want {
					t.Errorf("the provider %s has got %d calls, want %d", name, n, tc.want)
				}
			}
			for i, a := range s.calls.One().Attempts() {
				if a.Number != i+1 {
					t.Errorf("the attempt %d has the number %d", i+1, a.Number)
				}
			}
		})
	}
}

// TestMaxAttempts: limits.maxAttempts bounds the attempts over all candidates, and a
// Route with a Token Budget makes two at most where the model says nothing
// (docs/architecture/06-ai-llm-gateway.md "Model routing").
func TestMaxAttempts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		most     *int32
		budgeted bool
		want     []string
	}{
		{"no bound", nil, false, []string{"acme failed", "acme failed", "second failed", "second failed", "third reported"}},
		{"three", ptr(int32(3)), false, []string{"acme failed", "acme failed", "second failed"}},
		{"one", ptr(int32(1)), false, []string{"acme failed"}},
		{"under a Token Budget", nil, true, []string{"acme failed", "acme failed"}},
		{"five under a Token Budget", ptr(int32(5)), true, []string{"acme failed", "acme failed", "second failed", "second failed", "third reported"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			for _, name := range []string{"acme", "second", "third"} {
				if m := g.provider(name, v1alpha1.AIDialectOpenAI); name != "third" {
					if err := m.SetAnswer(mockai.Generate, mockai.Answer{Failure: mockai.Broken}); err != nil {
						t.Fatal(err)
					}
				}
			}
			spec := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(40)), MaxAttempts: tc.most})
			s := g.send(g.route(setup{
				options: Options{Budgeted: tc.budgeted}, models: []*modelcall.Model{g.model("chat", spec, "acme", "second", "third")}, retryOn: anyFailure,
			}), request{body: chat("")})
			if got := s.attempts(); !slices.Equal(got, tc.want) {
				t.Errorf("the attempts are %v, want %v", got, tc.want)
			}
			if last := tc.want[len(tc.want)-1]; last != "third reported" && (s.status() != 502 || s.code() != "RZ-AI-005") {
				t.Errorf("answered %d %s, want 502 RZ-AI-005", s.status(), s.code())
			}
		})
	}
}

// TestNoCandidate: a request for which there is nobody to ask is refused before any
// attempt, and one that no candidate's API can express is refused with what stands in
// the way.
func TestNoCandidate(t *testing.T) {
	never := func(t *testing.T) expr.Program {
		return celtest.Program(t, celtest.At(expr.PlaceCandidateWhen), `ai.stream`)
	}
	t.Run("no condition holds", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		m := g.model("chat", capped(), "acme")
		m.Candidates[0].When = never(t)
		s := g.send(g.route(setup{models: []*modelcall.Model{m}}), request{body: chat("")})
		if s.status() != 503 || s.code() != "RZ-AI-004" || len(s.attempts()) != 0 {
			t.Errorf("answered %d %s after %v, want 503 RZ-AI-004 without an attempt", s.status(), s.code(), s.attempts())
		}
	})
	t.Run("a condition holds for the second", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		g.provider("second", v1alpha1.AIDialectOpenAI)
		m := g.model("chat", capped(), "acme", "second")
		m.Candidates[0].When = never(t)
		s := g.send(g.route(setup{models: []*modelcall.Model{m}}), request{body: chat("")})
		if got := s.attempts(); !slices.Equal(got, []string{"second reported"}) {
			t.Errorf("the attempts are %v, want one at the second candidate", got)
		}
	})
	t.Run("the circuit breaker of every candidate is open", func(t *testing.T) {
		g := newRig(t)
		for _, name := range []string{"acme", "second"} {
			if err := g.provider(name, v1alpha1.AIDialectOpenAI).SetAnswer(mockai.Generate, mockai.Answer{Failure: mockai.Overloaded}); err != nil {
				t.Fatal(err)
			}
		}
		r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}})
		for range 20 {
			if s := g.send(r, request{body: chat("")}); s.code() != "RZ-AI-005" || len(s.attempts()) != 2 {
				t.Fatalf("answered %s after %v, want RZ-AI-005 after both", s.code(), s.attempts())
			}
		}
		if s := g.send(r, request{body: chat("")}); s.status() != 503 || s.code() != "RZ-AI-004" || len(s.attempts()) != 0 {
			t.Errorf("answered %d %s after %v, want 503 RZ-AI-004 without an attempt", s.status(), s.code(), s.attempts())
		}
	})
	t.Run("the circuit breaker of the first is open", func(t *testing.T) {
		g := newRig(t)
		if err := g.provider("acme", v1alpha1.AIDialectOpenAI).SetAnswer(mockai.Generate, mockai.Answer{Failure: mockai.Overloaded}); err != nil {
			t.Fatal(err)
		}
		g.provider("second", v1alpha1.AIDialectOpenAI)
		r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}})
		for range 20 {
			g.send(r, request{body: chat("")})
		}
		if s := g.send(r, request{body: chat("")}); s.status() != http.StatusOK || !slices.Equal(s.attempts(), []string{"second reported"}) {
			t.Errorf("answered %d %s after %v, want an answer of the second alone", s.status(), s.code(), s.attempts())
		}
	})
	t.Run("no API can express the request", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectAnthropic)
		g.provider("second", v1alpha1.AIDialectBedrock)
		s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), request{body: chat(`"seed":7`)})
		if s.status() != 400 || s.code() != "RZ-AI-002" || len(s.attempts()) != 0 || !strings.Contains(s.got.String(), `"param":"seed"`) {
			t.Errorf("answered %d %s after %v: %s, want 400 RZ-AI-002 for the seed", s.status(), s.code(), s.attempts(), s.got.String())
		}
	})
	t.Run("the API of the first cannot", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectAnthropic)
		g.provider("second", v1alpha1.AIDialectMistral)
		s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), request{body: chat(`"seed":7`)})
		if s.status() != http.StatusOK || !slices.Equal(s.attempts(), []string{"second reported"}) || len(g.mocks["acme"].Calls()) != 0 {
			t.Errorf("answered %d %s after %v, want an answer of the second alone", s.status(), s.code(), s.attempts())
		}
	})
}

// TestRetryAfter: a client whose request has no answer because every candidate that could
// have taken it is at a limit learns when the first of them is back, in whole seconds and
// at least 1, on every surface and as the client of a step. It learns nothing where
// something else stands in the way (docs/architecture/06-ai-llm-gateway.md "Provider
// Fallback").
func TestRetryAfter(t *testing.T) {
	limited := func(field, after string) mockai.Answer {
		return mockai.Answer{Failure: mockai.RateLimited, Header: http.Header{field: {after}}}
	}
	// ask returns what the client of r gets, as "<status> <code> <Retry-After>".
	ask := func(g *rig, r *Route, q request, step bool) string {
		if step {
			s, _ := g.step(r, 1<<20, q)
			return fmt.Sprintf("%d %s %s", s.status, s.problem, s.header["Retry-After"])
		}
		s := g.send(r, q)
		if s.refused == nil {
			return fmt.Sprintf("%d %s", s.status(), s.code())
		}
		return fmt.Sprintf("%d %s %s", s.status(), s.code(), s.refused.Header["Retry-After"])
	}
	// two returns the Route of a model with a candidate for each answer, which that always
	// gives.
	two := func(t *testing.T, native v1alpha1.AIDialect, acme, second mockai.Answer) (*rig, *Route) {
		t.Helper()
		g := newRig(t)
		for name, answer := range map[string]mockai.Answer{"acme": acme, "second": second} {
			if err := g.provider(name, v1alpha1.AIDialectOpenAI).SetAnswer(mockai.Generate, answer); err != nil {
				t.Fatal(err)
			}
		}
		return g, g.route(setup{native: native, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()})
	}
	for _, tc := range []struct {
		name   string
		native v1alpha1.AIDialect
		more   string
		step   bool
	}{
		{name: "the façade"},
		{name: "the façade, streamed", more: `"stream":true`},
		{name: "the native API", native: v1alpha1.AIDialectOpenAI},
		{name: "the native API, streamed", native: v1alpha1.AIDialectOpenAI, more: `"stream":true`},
		{name: "a step", step: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, r := two(t, tc.native, limited("Retry-After", "60"), limited("Retry-After", "20"))
			for _, then := range []struct {
				after time.Duration
				want  string
			}{
				{0, "503 RZ-AI-005 [20]"},
				{5500 * time.Millisecond, "503 RZ-AI-004 [15]"},
				{14499 * time.Millisecond, "503 RZ-AI-004 [1]"},
			} {
				g.clk.Advance(then.after)
				if got := ask(g, r, request{body: chat(tc.more)}, tc.step); got != then.want {
					t.Errorf("%s later the client gets %s, want %s", then.after, got, then.want)
				}
			}
		})
	}
	for _, tc := range []struct {
		name         string
		acme, second mockai.Answer
		want         string
	}{
		{"a part of a second", limited("Retry-After-Ms", "1200"), limited("Retry-After", "20"), "503 RZ-AI-005 [2]"},
		{"no time at all", limited("Retry-After", "0"), limited("Retry-After", "20"), "503 RZ-AI-005 [1]"},
		{"a rate limit and a spend cap", limited("Retry-After", "60"), mockai.Answer{Failure: mockai.SpendCapped}, "502 RZ-AI-005 [30]"},
		{"a rate limit and a server that is down", limited("Retry-After", "60"), mockai.Answer{Failure: mockai.Broken}, "502 RZ-AI-005 []"},
		{"a refused credential and a rate limit", mockai.Answer{Failure: mockai.Unauthenticated}, limited("Retry-After", "60"), "502 RZ-AI-005 []"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, r := two(t, "", tc.acme, tc.second)
			if got := ask(g, r, request{body: chat("")}, false); got != tc.want {
				t.Errorf("the client gets %s, want %s", got, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name string
		more string
		// full says that the Node has no memory left to look at the dialects.
		full bool
		want string
	}{
		{"a request for both dialects", "", false, "503 RZ-AI-004 [5]"},
		{"a request for the dialect of the second alone", `"seed":7`, false, "503 RZ-AI-004 [60]"},
		{"a request for the dialect of the second alone, on a full Node", `"seed":7`, true, "503 RZ-AI-004 [5]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectAnthropic)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", limited("Retry-After", "5"))
			g.enqueue("second", limited("Retry-After", "60"))
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()})
			if got, want := ask(g, r, request{body: chat("")}, false), "503 RZ-AI-005 [5]"; got != want {
				t.Fatalf("the first client gets %s, want %s", got, want)
			}
			q := request{body: chat(tc.more), forward: func(*filtertest.Exchange) {
				if tc.full {
					g.budget.SetTotal(0)
				}
			}}
			if got := ask(g, r, q, false); got != tc.want {
				t.Errorf("the client gets %s, want %s", got, tc.want)
			}
		})
	}
}

// failing is the Credential of an account that the Node cannot authenticate to.
type failing struct{ err error }

// Attach implements Credential.
func (f failing) Attach(context.Context, emit.Excluder, *http.Request) error { return f.err }

// TestCredentialFailure: a credential that the Node cannot obtain costs nothing, for
// nothing goes to the provider, and the next candidate is asked.
func TestCredentialFailure(t *testing.T) {
	for _, second := range []bool{false, true} {
		g := newRig(t)
		names := []string{"acme"}
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		if second {
			g.provider("second", v1alpha1.AIDialectOpenAI)
			names = append(names, "second")
		}
		m := g.model("chat", capped(), names...)
		r := g.route(setup{models: []*modelcall.Model{m}, retryOn: anyFailure})
		r.up.Targets[m.Candidates[0]].Credential = failing{credential.ErrOrigin}
		s := g.send(r, request{body: chat("")})
		want := []string{"acme failed"}
		if second {
			want = append(want, "second reported")
		} else if s.status() != 502 || s.code() != "RZ-AI-005" {
			t.Errorf("answered %d %s, want 502 RZ-AI-005", s.status(), s.code())
		}
		if got := s.attempts(); !slices.Equal(got, want) || len(g.mocks["acme"].Calls()) != 0 {
			t.Errorf("the attempts are %v after %d calls, want %v without one", got, len(g.mocks["acme"].Calls()), want)
		}
		if f := s.calls.One().Attempts()[0].Failure; f.Class != dialect.FailureCredential || !errors.Is(f.Err, credential.ErrOrigin) {
			t.Errorf("the failure is %+v, want one of the credential", f)
		}
	}
}

// fetched is the Credential of an account whose token the Node has to get first, which
// takes d.
type fetched struct {
	Credential
	clk *clocktest.Fake
	d   time.Duration
}

// Attach implements Credential.
func (f fetched) Attach(ctx context.Context, wait emit.Excluder, r *http.Request) error {
	wait.Enter(f.clk.Now())
	f.clk.Advance(f.d)
	wait.Leave(f.clk.Now())
	return f.Credential.Attach(ctx, wait, r)
}

// TestCredentialWait: the time which an attempt waits for the credential of its provider
// is none that the gateway adds and none of the provider either
// (docs/architecture/10-observability.md "Gateway-added time").
func TestCredentialWait(t *testing.T) {
	const own, token = 3 * time.Millisecond, 700 * time.Millisecond
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	m := g.model("chat", capped(), "acme")
	r := g.route(setup{models: []*modelcall.Model{m}})
	to := r.up.Targets[m.Candidates[0]]
	to.Credential = fetched{to.Credential, g.clk, token}
	s := g.send(r, request{body: chat(""), forward: func(x *filtertest.Exchange) {
		x.Timer.Reset(g.clk.Now())
		g.clk.Advance(own)
	}})
	if s.status() != http.StatusOK {
		t.Fatalf("answered %d %s", s.status(), s.code())
	}
	if d, ok := s.x.Timer.Result(g.clk.Now()); !ok || d != own {
		t.Errorf("the gateway added %v (%t), want %v", d, ok, own)
	}
	if d, ok := s.apart.Result(g.clk.Now()); !ok || d != token {
		t.Errorf("%v (%t) of the attempt are no Upstream I/O, want %v: the token endpoint is not the provider", d, ok, token)
	}
}

// TestDeclinedAnswer: a provider that declines for its content policy within a whole
// answer has answered, unless the model says contentPolicyFallback: then the next
// candidate is asked, and the client gets the refusal as it came where none answers
// (docs/architecture/06-ai-llm-gateway.md "Provider Fallback").
func TestDeclinedAnswer(t *testing.T) {
	fallback := capped()
	fallback.ContentPolicyFallback = ptr(true)
	surfaces := []struct {
		name string
		// native says that the surface is that of the dialect of whole and streamed.
		native          bool
		whole, streamed operation
	}{
		{
			"the façade", false,
			operation{dialect: v1alpha1.AIDialectAnthropic, q: request{body: chat("")}},
			operation{dialect: v1alpha1.AIDialectAnthropic, q: request{body: chat(`"stream":true`)}},
		},
		{"Anthropic Messages", true, named("messages"), named("messages, streamed")},
		{"InvokeModel", true, invocation(false), invocation(true)},
	}
	for _, stream := range []bool{false, true} {
		for _, surface := range surfaces {
			ask := surface.whole
			if stream {
				ask = surface.streamed
			}
			for _, tc := range []struct {
				name string
				spec v1alpha1.AIModelSpec
				// second is what a second candidate does, nil without one.
				second *mockai.Answer
				want   []string
				// answered says that the client reads the answer of the second.
				answered bool
			}{
				{"no fallback", capped(), &mockai.Answer{Text: []string{hello}}, []string{"acme reported"}, false},
				{"the next candidate", fallback, &mockai.Answer{Text: []string{hello}}, []string{"acme reported", "second reported"}, true},
				{"no other candidate", fallback, nil, []string{"acme reported"}, false},
				{"the next candidate fails", fallback, &mockai.Answer{Failure: mockai.Broken}, []string{"acme reported", "second failed"}, false},
			} {
				t.Run(fmt.Sprintf("%s, streamed %v, %s", tc.name, stream, surface.name), func(t *testing.T) {
					g := newRig(t)
					names := []string{"acme"}
					if err := g.provider("acme", ask.dialect).SetAnswer(mockai.Generate, declined()); err != nil {
						t.Fatal(err)
					}
					if tc.second != nil {
						if err := g.provider("second", ask.dialect).SetAnswer(mockai.Generate, *tc.second); err != nil {
							t.Fatal(err)
						}
						names = append(names, "second")
					}
					o := setup{models: []*modelcall.Model{g.model("chat", tc.spec, names...)}}
					if surface.native {
						o.native = ask.dialect
					}
					s := g.send(g.route(o), ask.q)
					if s.status() != http.StatusOK || s.code() != "" {
						t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
					}
					if got := s.attempts(); !slices.Equal(got, tc.want) {
						t.Errorf("the attempts are %v, want %v", got, tc.want)
					}
					got := readable(s.got.String())
					refusal := map[bool]string{false: `"finish_reason":"content_filter"`, true: `"stop_reason":"refusal"`}[surface.native]
					if strings.Contains(got, hello) != tc.answered || strings.Contains(got, refusal) == tc.answered {
						t.Errorf("the client reads %s, want the answer of the second: %v", got, tc.answered)
					}
					a := s.calls.One().Attempts()[0]
					if a.Failure == nil || a.Failure.Class != dialect.FailureContentPolicy || a.Stop != dialect.StopPolicy || a.Reason != "refusal" {
						t.Errorf("the first attempt is %+v with %+v, want a refusal for the content policy", a, a.Failure)
					}
					if (s.u.Source != nil) != stream {
						t.Errorf("a stream: %v, want %v", s.u.Source != nil, stream)
					}
				})
			}
		}
	}
}

// TestAnswerPasses: the call says of the answer that the client gets, and of no other,
// whether the Policies of the Route read it event by event. On a native surface a provider
// may answer a request for a stream with a document, and a refusal that was kept goes out
// behind the failure of a later candidate.
func TestAnswerPasses(t *testing.T) {
	const whole = `{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"Hello."},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	document := raw(whole, "Content-Type", "application/json")
	refusal := raw(strings.NewReplacer(`"Hello."`, "null", `"stop"`, `"content_filter"`).Replace(whole), "Content-Type", "application/json")
	// A chunk with a delta commits a stream, so this one declines without.
	declining := raw(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`+"\n\ndata: [DONE]\n\n", "Content-Type", "text/event-stream")
	broken := mockai.Answer{Text: []string{"Hello."}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Cut}}
	stream, failed := mockai.Answer{Text: []string{"Hello."}}, mockai.Answer{Failure: mockai.Broken}
	fallback := capped()
	fallback.ContentPolicyFallback = ptr(true)
	for _, tc := range []struct {
		name          string
		first, second mockai.Answer
		streamed      bool
	}{
		{"a document behind a broken stream", broken, document, false},
		{"a stream behind a broken stream", broken, stream, true},
		{"a document behind a declined stream", declining, document, false},
		{"a stream behind a declined document", refusal, stream, true},
		{"a declined document, and a broken stream behind it", refusal, broken, false},
		{"a declined stream, and an error behind it", declining, failed, true},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, held %v", tc.name, held), func(t *testing.T) {
				g := newRig(t)
				for name, a := range map[string]mockai.Answer{"acme": tc.first, "second": tc.second} {
					if err := g.provider(name, v1alpha1.AIDialectOpenAI).SetAnswer(mockai.Generate, a); err != nil {
						t.Fatal(err)
					}
				}
				s := g.send(g.route(setup{
					native: v1alpha1.AIDialectOpenAI, options: Options{Chunks: true, HoldStreams: held, HoldDocuments: true},
					models: []*modelcall.Model{g.model("chat", fallback, "acme", "second")},
				}), request{body: chat(`"stream":true`)})
				if s.status() != http.StatusOK || s.code() != "" || len(s.attempts()) != 2 {
					t.Fatalf("answered %d %s behind %v", s.status(), s.code(), s.attempts())
				}
				if streamed := s.u.Source != nil || s.u.Held; streamed != tc.streamed {
					t.Errorf("a stream: %v, want %v", streamed, tc.streamed)
				}
				if got, want := s.calls.One().Passing(), tc.streamed && !held; got != want {
					t.Errorf("Passing = %v, want %v", got, want)
				}
			})
		}
	}
}

// TestDeadlines: what bounds the wait for an answer, and what the client and the
// record learn of it (docs/architecture/09-traffic-management-and-resilience.md
// "Deadlines").
func TestDeadlines(t *testing.T) {
	const route, leg, try = time.Minute, 20 * time.Second, 5 * time.Second
	for _, tc := range []struct {
		name string
		more string
		// at is where the provider stalls, for good.
		at mockai.Position
		// spec are timeout and perTryTimeout, and after is when the stall is over.
		spec   v1alpha1.UpstreamSpec
		after  time.Duration
		second bool
		status int
		code   string
		// ended says that a deadline of the whole leg ends the call.
		ended bool
		want  []string
	}{
		{
			name: "perTryTimeout, then the next candidate", at: mockai.BeforeHeaders(), after: try, second: true,
			spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{PerTryTimeout: dur(try)}}, status: 200, want: []string{"acme abandoned", "second reported"},
		},
		{
			name: "perTryTimeout and no other candidate", at: mockai.BeforeHeaders(), after: try,
			spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{PerTryTimeout: dur(try)}}, status: 502, code: "RZ-AI-005", want: []string{"acme interrupted"},
		},
		{
			name: "perTryTimeout before the first content", more: `"stream":true`, at: mockai.BeforeContent(), after: try, second: true,
			spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{PerTryTimeout: dur(try)}}, status: 200, want: []string{"acme abandoned", "second reported"},
		},
		{
			name: "timeout of the Upstream", at: mockai.BeforeHeaders(), after: leg, second: true,
			spec: v1alpha1.UpstreamSpec{Timeout: dur(leg), Retries: &v1alpha1.Retries{Attempts: ptr(int32(0))}},
			code: "RZ-UP-003", ended: true, want: []string{"acme interrupted"},
		},
		{
			name: "timeout of the Route", at: mockai.BeforeHeaders(), after: route, second: true,
			spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{Attempts: ptr(int32(0))}},
			code: "RZ-UP-003", ended: true, want: []string{"acme interrupted"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			names := []string{"acme"}
			if tc.second {
				g.provider("second", v1alpha1.AIDialectOpenAI)
				names = append(names, "second")
			}
			gate := mockai.NewGate()
			t.Cleanup(gate.Open)
			g.enqueue("acme", mockai.Answer{Text: []string{"Hi"}, Holds: []mockai.Hold{{At: tc.at, Gate: gate}}})
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), names...)}, spec: tc.spec})
			wait := g.beside(func(ctx context.Context) error {
				if err := gate.Wait(ctx, 1); err != nil {
					return err
				}
				g.clk.Advance(tc.after)
				return nil
			})
			s := g.send(r, request{body: chat(tc.more), timeout: route})
			wait()
			if s.status() != tc.status || s.code() != tc.code {
				t.Errorf("answered %d %s (%v), want %d %s", s.status(), s.code(), s.err, tc.status, tc.code)
			}
			var end *upstream.LegError
			if errors.As(s.err, &end) != tc.ended || end != nil && (end.Kind != resilience.KindTimeout || end.Upstream != "llm" || end.Attempts != 1 || end.Endpoint == "") {
				t.Errorf("the leg ends with %+v, want a timeout: %v", end, tc.ended)
			}
			if got := s.attempts(); !slices.Equal(got, tc.want) {
				t.Errorf("the attempts are %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("a deadline before any attempt", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
		s := g.send(r, request{body: chat(""), timeout: route, forward: func(*filtertest.Exchange) { g.clk.Advance(route) }})
		if s.code() != "RZ-RT-007" || len(s.attempts()) != 0 || len(g.mocks["acme"].Calls()) != 0 {
			t.Errorf("ended with %s (%v) after %v, want RZ-RT-007 without an attempt", s.code(), s.err, s.attempts())
		}
	})
}

// tokenless is the Credential of an account whose token never comes. It is called once
// an attempt waits for that.
type tokenless func()

// Attach implements Credential.
func (f tokenless) Attach(ctx context.Context, _ emit.Excluder, _ *http.Request) error {
	f()
	<-ctx.Done()
	return context.Cause(ctx)
}

// knowing returns the forward of a request that tells the Node before the first attempt
// how long the candidates of m take to the first content of an answer of its kind.
func (g *rig) knowing(r *Route, m *modelcall.Model, times ...time.Duration) func(*filtertest.Exchange) {
	return func(x *filtertest.Exchange) {
		calls, _ := x.ProtocolV.(*modelcall.Calls)
		now := g.clk.Now()
		for i, d := range times {
			of := r.up.Routers[m].Route(modelcall.Query{Call: calls.One(), Vars: x.VarsV})
			of.Served(&modelcall.Attempt{Candidate: m.Candidates[i], Started: now, FirstContent: now.Add(d)})
		}
	}
}

// TestHangingCandidate: under the strategy latency an attempt that its deadline has ended
// before the first content counts with the time it took, so the next request goes to
// another candidate first, long before a breaker opens. One that anything else has ended
// counts for nothing (docs/architecture/06-ai-llm-gateway.md "Model routing").
func TestHangingCandidate(t *testing.T) {
	const route, leg, try, late = time.Minute, 20 * time.Second, 5 * time.Second, 3 * time.Second
	perTry := v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{PerTryTimeout: dur(try)}}
	once := &v1alpha1.Retries{Attempts: ptr(int32(0))}
	for _, tc := range []struct {
		name   string
		native bool
		more   string
		spec   v1alpha1.UpstreamSpec
		// at is where the provider stalls, for good, and begun says that the Node has the
		// start of the answer by then. The request goes on after a while, with then where
		// that is no deadline, and fault breaks the answer off once it does.
		at    mockai.Position
		begun bool
		after time.Duration
		then  func(*session, *mockai.Gate)
		fault mockai.FaultKind
		// token says that the wait for the token takes the time instead.
		token bool
		// next is the candidate that the next request goes to.
		next string
	}{
		{name: "perTryTimeout before the header", at: mockai.BeforeHeaders(), spec: perTry, after: try, next: "second"},
		{name: "perTryTimeout before the body", at: mockai.BeforeBody(), spec: perTry, after: try, next: "second"},
		{name: "perTryTimeout before the body of a native document", native: true, at: mockai.BeforeBody(), spec: perTry, after: try, next: "second"},
		{name: "perTryTimeout before the first content of a stream", more: `"stream":true`, at: mockai.BeforeContent(), spec: perTry, after: try, next: "second"},
		{name: "timeout of the Upstream", at: mockai.BeforeHeaders(), spec: v1alpha1.UpstreamSpec{Timeout: dur(leg), Retries: once}, after: leg, next: "second"},
		{name: "timeout of the Route", at: mockai.BeforeHeaders(), spec: v1alpha1.UpstreamSpec{Retries: once}, after: route, next: "second"},
		{name: "a token that does not come", token: true, spec: perTry, after: try, next: "second"},
		{name: "perTryTimeout behind the start of a document", at: mockai.BeforeUsage(), begun: true, spec: perTry, after: try, next: "acme"},
		{name: "perTryTimeout behind the start of a native document", native: true, at: mockai.BeforeUsage(), begun: true, spec: perTry, after: try, next: "acme"},
		{
			name: "a provider that breaks off", at: mockai.BeforeHeaders(), spec: perTry, after: late, fault: mockai.Cut, next: "acme",
			then: func(_ *session, g *mockai.Gate) { g.Open() },
		},
		{
			name: "the client leaves", at: mockai.BeforeHeaders(), spec: perTry, after: late, next: "acme",
			then: func(s *session, _ *mockai.Gate) { s.leave() },
		},
		{
			name: "a Drain", at: mockai.BeforeHeaders(), spec: perTry, after: late, next: "acme",
			then: func(s *session, _ *mockai.Gate) { s.end(nil) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			spec := capped()
			// With contentPolicyFallback a native document is read whole before it is
			// committed, just as any document behind the façade.
			spec.Strategy, spec.ContentPolicyFallback = v1alpha1.AIModelStrategyLatency, &tc.native
			m := g.model("chat", spec, "acme", "second")
			o := setup{models: []*modelcall.Model{m}, spec: tc.spec}
			if tc.native {
				o.native = v1alpha1.AIDialectOpenAI
			}
			r := g.route(o)
			// The Node knows acme as the faster one.
			known := g.knowing(r, m, 100*time.Millisecond, 300*time.Millisecond)
			started, wait := make(chan *session, 1), func() {}
			reads, start := 0, make(chan struct{})
			tap(r, func() {
				// Who reads on has something.
				if reads++; reads == 2 {
					close(start)
				}
			})
			to := r.up.Targets[m.Candidates[0]]
			held := to.Credential
			if tc.token {
				to.Credential = tokenless(func() { g.clk.Advance(tc.after) })
			} else {
				gate := mockai.NewGate()
				t.Cleanup(gate.Open)
				w := mockai.Answer{Text: []string{"Hi"}, Holds: []mockai.Hold{{At: tc.at, Gate: gate}}}
				if tc.fault != "" {
					w.Fault = &mockai.Fault{At: tc.at, Kind: tc.fault}
				}
				g.enqueue("acme", w)
				wait = g.beside(func(ctx context.Context) error {
					if err := gate.Wait(ctx, 1); err != nil {
						return err
					}
					if tc.begun {
						select {
						case <-start:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					if g.clk.Advance(tc.after); tc.then != nil {
						tc.then(<-started, gate)
					}
					return nil
				})
			}
			first := g.send(r, request{body: chat(tc.more), timeout: route, forward: known, started: func(s *session) { started <- s }})
			wait()
			to.Credential = held
			if got := first.attempts(); len(got) == 0 || !strings.HasPrefix(got[0], "acme ") {
				t.Fatalf("the attempts are %v, want the first one at acme, the faster candidate", got)
			}
			if got, want := g.send(r, request{body: chat(tc.more)}).attempts(), []string{tc.next + " reported"}; !slices.Equal(got, want) {
				t.Errorf("the attempts of the next request are %v, want %v", got, want)
			}
		})
	}
}

// TestLateContent: a stream that the Node has committed after 64 KiB without any content
// gives its candidate a sample for the strategy latency as soon as its first content comes,
// with the time until then, and none where no content comes
// (docs/architecture/06-ai-llm-gateway.md "Model routing").
func TestLateContent(t *testing.T) {
	// The Node knows acme at 100 ms and second at 300 ms. A sample of less than 500 ms
	// leaves acme the faster one, unless it counts twice, and a longer one does not.
	const short, long, never = 460 * time.Millisecond, 540 * time.Millisecond, 10 * time.Second
	known := []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}
	named := func(name string) operation {
		all := streams()
		return all[slices.IndexFunc(all, func(o operation) bool { return o.name == name })]
	}
	messages, responses, completion := named("messages, streamed"), named("responses, streamed"), named("chat, streamed")
	pings := func(text ...string) mockai.Answer { return mockai.Answer{Text: text, Preamble: 3000} }
	// written is a stream of what comes before the content, the content and the end.
	written := func(writes ...string) mockai.Answer {
		a := raw(writes[0], "Content-Type", "text/event-stream")
		for _, w := range writes[1:] {
			a.Raw.Writes = append(a.Raw.Writes, []byte(w))
		}
		return a
	}
	state := func(event string, n int, more string) string {
		return fmt.Sprintf(`data: {"type":"response.%s","sequence_number":%d,"response":{"id":"resp_1","object":"response","model":"acme-model","output":[],%s}}`+"\n\n", event, n, more)
	}
	begun := `"status":"in_progress","instructions":"` + strings.Repeat("Be kind. ", 4500) + `"`
	for _, tc := range []struct {
		name string
		operation
		facade bool
		answer mockai.Answer
		// at is where the provider starts to think, behind all that it sends without
		// content, and after is how long it does. The content comes then, or what then does.
		at    mockai.Position
		after time.Duration
		then  func(*session)
		// says is the content, and "" where none comes.
		says string
		// next is the candidate that the next request goes to.
		next string
	}{
		{name: "content in good time", operation: messages, answer: pings("Hi"), at: mockai.BeforeContent(), after: short, says: "Hi", next: "acme"},
		{name: "content that takes longer", operation: messages, answer: pings("Hi"), at: mockai.BeforeContent(), after: long, says: "Hi", next: "second"},
		{
			name: "long instructions that Responses repeats", operation: responses, at: mockai.AfterPiece(1), after: long, says: "Hi", next: "second",
			answer: written(
				state("created", 0, begun)+state("in_progress", 1, begun),
				`data: {"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hi"}`+"\n\n",
				state("completed", 3, `"status":"completed","usage":{"input_tokens":9000,"output_tokens":1,"total_tokens":9001}`),
			),
		},
		{
			name: "comments behind the façade", operation: completion, facade: true, at: mockai.AfterPiece(1), after: long, says: "Hi", next: "second",
			answer: written(
				strings.Repeat(": the model is at work\n\n", 3000),
				`data: {"id":"c-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}`+"\n\n",
				`data: {"id":"c-1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n",
			),
		},
		{name: "an answer without content", operation: messages, answer: pings(), at: mockai.BeforeUsage(), after: never, next: "acme"},
		{
			name: "a provider that breaks off", operation: messages, at: mockai.BeforeContent(), after: never, next: "acme",
			answer: mockai.Answer{Text: []string{"Hi"}, Preamble: 3000, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Cut}},
		},
		{name: "a client that leaves", operation: messages, answer: pings("Hi"), at: mockai.BeforeContent(), after: never, then: (*session).leave, next: "acme"},
		{name: "content over the output cap", operation: messages, answer: pings(strings.Join(words(50), "")), at: mockai.BeforeContent(), after: never, next: "acme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", tc.dialect)
			g.provider("second", tc.dialect)
			spec := capped()
			spec.Strategy = v1alpha1.AIModelStrategyLatency
			m := g.model("chat", spec, "acme", "second")
			o := setup{native: tc.dialect, models: []*modelcall.Model{m}}
			if tc.facade {
				o.native = ""
			}
			r := g.route(o)
			thinks, ends := mockai.NewGate(), mockai.NewGate()
			t.Cleanup(thinks.Open)
			t.Cleanup(ends.Open)
			w := tc.answer
			if w.Holds = []mockai.Hold{{At: tc.at, Gate: thinks}}; tc.says != "" {
				w.Holds = append(w.Holds, mockai.Hold{At: mockai.BeforeEnd(), Gate: ends})
			}
			g.enqueue("acme", w)
			first := tc.q
			first.forward = g.knowing(r, m, known...)
			s := g.open(r, first)
			a := s.calls.One().Attempts()[0]
			if s.u == nil || a.Candidate.Name != "acme" || !a.FirstContent.IsZero() || a.Settlement != "" {
				t.Fatalf("the response is %+v (%v) after %+v, want one of acme without content", s.u, s.err, a)
			}
			g.clk.Advance(tc.after)
			if tc.then != nil {
				tc.then(s)
			} else {
				thinks.Open()
			}
			for sent, ok := "", true; ok && (tc.says == "" || !strings.Contains(sent, tc.says)); {
				sent, ok = s.next()
			}
			switch {
			case tc.says == "" && !a.FirstContent.IsZero(), tc.says != "" && a.FirstContent.Sub(a.Started) != tc.after:
				t.Errorf("the first content came at %v, and the attempt began at %v", a.FirstContent, a.Started)
			case (tc.says == "") != (a.Settlement != ""):
				t.Errorf("the attempt is settled as %q", a.Settlement)
			}
			// A stream with content is still open.
			if got, want := g.send(r, tc.q).attempts(), []string{tc.next + " reported"}; !slices.Equal(got, want) {
				t.Errorf("the attempts of the next request are %v, want %v", got, want)
			}
			ends.Open()
			s.rest()
		})
	}
	for after, next := range map[time.Duration]string{short: "acme", long: "second"} {
		t.Run(fmt.Sprintf("a stream that a Policy reads whole, with content after %v", after), func(t *testing.T) {
			// It commits at its end, and its first content counts once all the same.
			g := newRig(t)
			g.provider("acme", messages.dialect)
			g.provider("second", messages.dialect)
			spec := capped()
			spec.Strategy = v1alpha1.AIModelStrategyLatency
			m := g.model("chat", spec, "acme", "second")
			r := g.route(setup{native: messages.dialect, options: Options{HoldStreams: true}, models: []*modelcall.Model{m}})
			thinks := mockai.NewGate()
			w := pings("Hi")
			w.Holds = []mockai.Hold{{At: mockai.BeforeContent(), Gate: thinks}}
			g.enqueue("acme", w)
			first := messages.q
			first.forward = g.knowing(r, m, known...)
			wait := g.beside(func(ctx context.Context) error {
				defer thinks.Open()
				if err := thinks.Wait(ctx, 1); err != nil {
					return err
				}
				g.clk.Advance(after)
				return nil
			})
			s := g.send(r, first)
			wait()
			if got := s.attempts(); s.code() != "" || !slices.Equal(got, []string{"acme reported"}) {
				t.Fatalf("ended with %q after %v, want an answer of acme", s.code(), got)
			}
			if got, want := g.send(r, messages.q).attempts(), []string{next + " reported"}; !slices.Equal(got, want) {
				t.Errorf("the attempts of the next request are %v, want %v", got, want)
			}
		})
	}
}

// TestAnswerBehindTheEnd: an answer whose head the Node has just read as the attempt or
// the request ends is none
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines"), and its attempt
// ends like any other that got no answer.
func TestAnswerBehindTheEnd(t *testing.T) {
	const try = 5 * time.Second
	for _, tc := range []struct {
		name string
		end  func(*session)
		code string
		want []string
	}{
		{"perTryTimeout", func(s *session) { s.g.clk.Advance(try) }, "", []string{"acme abandoned", "second reported"}},
		{"the timeout of the Route", func(s *session) { s.g.clk.Advance(time.Minute) }, "RZ-UP-003", []string{"acme interrupted"}},
		{"the client leaves", (*session).leave, "RZ-UP-003", []string{"acme disconnect"}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, streamed %v", tc.name, stream), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", v1alpha1.AIDialectOpenAI)
				g.provider("second", v1alpha1.AIDialectOpenAI)
				gate := mockai.NewGate()
				t.Cleanup(gate.Open)
				at := mockai.BeforeUsage()
				if stream {
					at = mockai.AfterPiece(1)
				}
				g.enqueue("acme", mockai.Answer{Text: []string{"one ", "two"}, Holds: []mockai.Hold{{At: at, Gate: gate}}})
				r := g.route(setup{
					native: v1alpha1.AIDialectOpenAI, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")},
					spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{PerTryTimeout: dur(try)}},
				})
				var s *session
				overtake(r, func() { tc.end(s) })
				g.send(r, request{body: chat(fmt.Sprintf(`"stream":%v`, stream)), started: func(v *session) { s = v }})
				if s.code() != tc.code || !slices.Equal(s.attempts(), tc.want) {
					t.Errorf("ended with %q (%v) after %v, want %q after %v", s.code(), s.err, s.attempts(), tc.code, tc.want)
				}
			})
		}
	}
}

// TestClientLeavesBeforeTheAnswer: a client that leaves ends the attempt at once, and
// no other candidate is asked for nobody.
func TestClientLeavesBeforeTheAnswer(t *testing.T) {
	for _, at := range []mockai.Position{mockai.BeforeHeaders(), mockai.BeforeContent()} {
		g := newRig(t)
		m := g.provider("acme", v1alpha1.AIDialectAnthropic)
		g.provider("second", v1alpha1.AIDialectAnthropic)
		gate := mockai.NewGate()
		t.Cleanup(gate.Open)
		g.enqueue("acme", mockai.Answer{Text: []string{"Hi"}, Holds: []mockai.Hold{{At: at, Gate: gate}}})
		var s *session
		leave := make(chan *session, 1)
		wait := g.beside(func(ctx context.Context) error {
			if err := gate.Wait(ctx, 1); err != nil {
				return err
			}
			gone := <-leave
			gone.leave()
			return nil
		})
		s = g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, retryOn: anyFailure}), request{
			body: chat(`"stream":true`), started: func(s *session) { leave <- s },
		})
		wait()
		if !errors.Is(s.err, context.Canceled) {
			t.Errorf("%v: ended with %v, want the end of the request", at, s.err)
		}
		if got := s.attempts(); !slices.Equal(got, []string{"acme disconnect"}) || len(g.mocks["second"].Calls()) != 0 {
			t.Errorf("%v: the attempts are %v, want the one that nobody waits for", at, got)
		}
		if err := m.WaitEnded(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		if c := g.call("acme", 0); c.Outcome != mockai.Abandoned {
			t.Errorf("%v: the provider sees the call %q, want it dropped", at, c.Outcome)
		}
	}
}

// heard writes down what the Report of a Node learns of the attempts of its calls.
type heard struct{ lines []string }

func (h *heard) say(format string, a ...any) { h.lines = append(h.lines, fmt.Sprintf(format, a...)) }

// Skipped implements modelcall.Report.
func (h *heard) Skipped(_ *modelcall.Call, c *modelcall.Candidate, _ error) {
	h.say("skipped %s", c.Name)
}

// Unfit implements modelcall.Report.
func (h *heard) Unfit(_ *modelcall.Call, c *modelcall.Candidate, _ error) {
	h.say("unfit %s", c.Name)
}

// Failed implements modelcall.Report.
func (h *heard) Failed(a *modelcall.Attempt) {
	h.say("failed %d %s %s", a.Number, a.Candidate.Name, a.Settlement)
}

// Fallback implements modelcall.Report.
func (h *heard) Fallback(from, to *modelcall.Attempt) {
	h.say("fallback %d %s to %d %s", from.Number, from.Candidate.Name, to.Number, to.Candidate.Name)
}

// TestReports: a Node learns of each attempt that fails, once it is settled, of each
// candidate that is asked behind another one, before that is asked, and of each one whose
// API cannot express the request. An answer that the client gets has not failed, whatever
// becomes of it then.
func TestReports(t *testing.T) {
	broken := mockai.Answer{Failure: mockai.Broken}
	for _, tc := range []struct {
		name string
		more string
		// acme and second are what the two candidates answer, one call after the other.
		acme, second []mockai.Answer
		// speaks is the dialect of acme, openai where it is "".
		speaks   v1alpha1.AIDialect
		native   bool
		fallback bool
		want     []string
	}{
		{
			name: "an answer",
		},
		{
			name: "a candidate that cannot express the request", more: `"seed":7`, speaks: v1alpha1.AIDialectAnthropic,
			want: []string{"unfit acme"},
		},
		{
			name: "a candidate that cannot express the request, and one that fails", more: `"seed":7`, speaks: v1alpha1.AIDialectAnthropic,
			second: []mockai.Answer{broken, broken},
			want:   []string{"unfit acme", "failed 1 second failed", "failed 2 second failed"},
		},
		{
			name: "a stream", more: `"stream":true`,
		},
		{
			name: "a native document that passes", native: true,
		},
		{
			name: "a retry", acme: []mockai.Answer{broken},
			want: []string{"failed 1 acme failed"},
		},
		{
			name: "a fallback", acme: []mockai.Answer{broken, broken},
			want: []string{"failed 1 acme failed", "failed 2 acme failed", "fallback 2 acme to 3 second"},
		},
		{
			name: "no answer at all", acme: []mockai.Answer{broken, broken}, second: []mockai.Answer{broken, broken},
			want: []string{"failed 1 acme failed", "failed 2 acme failed", "fallback 2 acme to 3 second", "failed 3 second failed", "failed 4 second failed"},
		},
		{
			name: "an invalid request", acme: []mockai.Answer{{Failure: mockai.Invalid}},
			want: []string{"failed 1 acme failed"},
		},
		{
			name: "a stream that breaks off before any content", more: `"stream":true`,
			acme: []mockai.Answer{{Text: []string{"Hi"}, Fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Cut}}},
			want: []string{"failed 1 acme interrupted", "fallback 1 acme to 2 second"},
		},
		{
			name: "a stream that breaks off behind some content", more: `"stream":true`,
			acme: []mockai.Answer{{Text: []string{"Hi", " there"}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}}},
		},
		{
			name: "a refusal, then an answer", fallback: true, acme: []mockai.Answer{{Failure: mockai.PolicyRefused}},
			want: []string{"failed 1 acme failed", "fallback 1 acme to 2 second"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", cmp.Or(tc.speaks, v1alpha1.AIDialectOpenAI))
			g.provider("second", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", tc.acme...)
			g.enqueue("second", tc.second...)
			var h heard
			g.env.Report = &h
			spec := capped()
			spec.ContentPolicyFallback = &tc.fallback
			o := setup{models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}, retryOn: anyFailure}
			if tc.native {
				o.native = v1alpha1.AIDialectOpenAI
			}
			g.send(g.route(o), request{body: chat(tc.more)})
			if !slices.Equal(h.lines, tc.want) {
				t.Errorf("the Node learns\n%s\nwant\n%s", strings.Join(h.lines, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
	t.Run("a credential that nobody obtains", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		var h heard
		g.env.Report = &h
		m := g.model("chat", capped(), "acme")
		r := g.route(setup{models: []*modelcall.Model{m}, retryOn: anyFailure})
		r.up.Targets[m.Candidates[0]].Credential = failing{credential.ErrOrigin}
		g.send(r, request{body: chat("")})
		if want := []string{"failed 1 acme failed"}; !slices.Equal(h.lines, want) {
			t.Errorf("the Node learns %q, want %q", h.lines, want)
		}
	})
}

// TestAttemptTimes: an attempt says when it was sent, when its first content came and
// when it was over, by the clock of the Node.
func TestAttemptTimes(t *testing.T) {
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	sent, content := mockai.NewGate(), mockai.NewGate()
	g.enqueue("acme", mockai.Answer{Text: []string{"Hi", " there"}, Usage: &ai.Usage{Input: 7, Output: 3}, Holds: []mockai.Hold{
		{At: mockai.BeforeContent(), Gate: sent}, {At: mockai.BeforeEnd(), Gate: content},
	}})
	wait := g.beside(func(ctx context.Context) error {
		if err := sent.Wait(ctx, 1); err != nil {
			return err
		}
		g.clk.Advance(2 * time.Second)
		sent.Open()
		if err := content.Wait(ctx, 1); err != nil {
			return err
		}
		return nil
	})
	s := g.open(g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), request{body: chat(`"stream":true`)})
	wait()
	for !strings.Contains(s.got.String(), "there") {
		if _, ok := s.next(); !ok {
			t.Fatalf("the stream ends with %v: %s", s.over, s.got.String())
		}
	}
	g.clk.Advance(3 * time.Second)
	content.Open()
	s.rest()
	a := s.calls.One().Attempts()[0]
	if got := []time.Duration{a.Started.Sub(epoch()), a.FirstContent.Sub(epoch()), a.Ended.Sub(epoch())}; !slices.Equal(got, []time.Duration{0, 2 * time.Second, 5 * time.Second}) {
		t.Errorf("sent, answered and over after %v, want 0s, 2s and 5s", got)
	}
	if a.Usage != (ai.Usage{Input: 7, Output: 3}) || a.Stop != dialect.StopEnd || a.Reason != "stop" || a.Status != http.StatusOK || a.Failure != nil {
		t.Errorf("the attempt is %+v", a)
	}
}
