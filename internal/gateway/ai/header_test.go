// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// identity are the fields by which the answer of the provider called name says which
// request it is about, those of every API. A client gets them.
func identity(name string) http.Header {
	return http.Header{
		"X-Request-Id": {"req-of-" + name}, "Request-Id": {"req_of_" + name}, "X-Amzn-Requestid": {"aws-of-" + name},
		"Openai-Processing-Ms": {"7"}, "Openai-Version": {"2020-10-01"}, "X-Should-Retry": {"false"}, "Retry-After-Ms": {"20"},
	}
}

// answering returns a with the header of an answer of the provider called name:
// beside those of identity the fields that tell of its account.
func answering(name string, a mockai.Answer) mockai.Answer {
	h := identity(name)
	for field, value := range a.Header {
		h[field] = value
	}
	for field, value := range map[string]string{
		"Openai-Organization": "org-of-the-operator", "Openai-Project": "proj-of-the-operator",
		"Anthropic-Organization-Id": "org-of-the-operator", "Anthropic-Workspace-Id": "workspace-of-the-operator",
		"X-Ratelimit-Remaining-Requests": "17", "X-Ratelimit-Limit-Req-Minute": "60",
		"Anthropic-Ratelimit-Tokens-Remaining": "17", "Anthropic-Priority-Input-Tokens-Remaining": "17",
		"Set-Cookie": "__cf_bm=the-session-of-the-node; Path=/; Secure", "Server": "acme", "Via": "1.1 acme", "Cf-Ray": "8a",
		"Cache-Control": "no-cache", "Access-Control-Allow-Origin": "*", "X-New": "nobody knows this",
	} {
		h[field] = []string{value}
	}
	a.Header = h
	return a
}

// says checks that h, the header of a response, holds the fields of want and beside
// them nothing but how to read the body.
func says(t *testing.T, h, want http.Header) {
	t.Helper()
	got := h.Clone()
	delete(got, "Content-Length")
	if got.Get("Content-Type") == "" {
		t.Error("the client does not learn the type of the body")
	}
	delete(got, "Content-Type")
	// What the chunks of a stream of InvokeModel hold.
	delete(got, "X-Amzn-Bedrock-Content-Type")
	if want == nil {
		want = http.Header{}
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("beside the type and the length of the body the client gets the fields\n%v, want\n%v", got, want)
	}
}

// TestHeaderOfAnAnswer: whichever way an answer takes to the client, it brings no
// field that tells of the account of the operator, nor one that nobody knows, but
// those by which the client can ask the provider about it
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough"). An answer that the
// Node has translated has a header of its own.
func TestHeaderOfAnAnswer(t *testing.T) {
	type answered struct {
		name    string
		dialect v1alpha1.AIDialect
		native  bool
		stream  bool
		// operation is what the mock is asked for.
		operation mockai.Operation
		q         request
	}
	var all []answered
	for _, o := range operations() {
		all = append(all, answered{"native, " + o.name, o.dialect, true, o.stream, mockai.Generate, o.q})
	}
	for _, d := range dialects() {
		all = append(all,
			answered{"façade, " + string(d), d, false, false, mockai.Generate, request{body: chat("")}},
			answered{"façade, " + string(d) + ", streamed", d, false, true, mockai.Generate, request{body: chat(`"stream":true`)}},
		)
		if d != v1alpha1.AIDialectAnthropic && d != v1alpha1.AIDialectBedrock {
			all = append(all, answered{"façade, " + string(d) + ", embeddings", d, false, false, mockai.Embed, request{path: "/v1/embeddings", body: `{"model":"chat","input":"hello"}`}})
		}
	}
	for _, e := range []struct {
		dialect    v1alpha1.AIDialect
		path, body string
	}{
		{v1alpha1.AIDialectOpenAI, "/v1/embeddings", `{"model":"chat","input":"hello"}`},
		{v1alpha1.AIDialectMistral, "/v1/embeddings", `{"model":"chat","input":"hello"}`},
		{v1alpha1.AIDialectGemini, "/v1beta/models/chat:embedContent", `{"content":{"parts":[{"text":"hello"}]}}`},
		{v1alpha1.AIDialectOllama, "/api/embed", `{"model":"chat","input":"hello"}`},
	} {
		all = append(all, answered{"native, embeddings of " + string(e.dialect), e.dialect, true, false, mockai.Embed, request{path: e.path, body: e.body}})
	}
	for d, path := range map[v1alpha1.AIDialect]string{
		v1alpha1.AIDialectOpenAI: "/v1/models", v1alpha1.AIDialectAnthropic: "/v1/models", v1alpha1.AIDialectGemini: "/v1beta/models",
		v1alpha1.AIDialectMistral: "/v1/models", v1alpha1.AIDialectOllama: "/api/tags",
	} {
		q := request{method: http.MethodGet, path: path}
		if d == v1alpha1.AIDialectAnthropic {
			q.header = http.Header{"Anthropic-Version": {"2023-06-01"}}
		}
		all = append(all, answered{"native, models of " + string(d), d, true, false, mockai.ListModels, q})
	}

	reads := func(leg *filter.Leg) *filter.Response {
		b, err := io.ReadAll(leg.Response.Body)
		if err != nil {
			return refusing()
		}
		leg.Response.Body = io.NopCloser(strings.NewReader(string(b)))
		return nil
	}
	for _, way := range []struct {
		name    string
		options Options
		body    func(*filter.Leg) *filter.Response
	}{
		{"as it comes", Options{}, nil},
		{"held for a Policy of the Route", Options{HoldStreams: true, HoldDocuments: true}, nil},
		{"read by a Policy of the Upstream", Options{}, reads},
	} {
		for _, tc := range all {
			t.Run(tc.name+", "+way.name, func(t *testing.T) {
				g := newRig(t)
				if err := g.provider("acme", tc.dialect).SetAnswer(tc.operation, answering("acme", mockai.Answer{})); err != nil {
					t.Fatal(err)
				}
				o := setup{options: way.options, models: []*modelcall.Model{g.model("chat", capped(), "acme")}}
				if tc.native {
					o.native = tc.dialect
				}
				q := tc.q
				q.hooks = &hooks{body: way.body}
				s := g.send(g.route(o), q)
				if s.status() != http.StatusOK || s.code() != "" || s.u.Generated != nil {
					t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
				}
				if got := s.u.Source != nil || s.u.Held; got != tc.stream {
					t.Errorf("a stream: %v, want %v", got, tc.stream)
				}
				want := identity("acme")
				if !tc.native && tc.dialect != v1alpha1.AIDialectOpenAI {
					want = nil
				}
				if tc.name == "native, invoke" {
					// Bedrock repeats there what it has counted for a document.
					maps.Copy(want, http.Header{
						"X-Amzn-Bedrock-Input-Token-Count": {"2"}, "X-Amzn-Bedrock-Output-Token-Count": {"0"}, "X-Amzn-Bedrock-Invocation-Latency": {"42"},
						"X-Amzn-Bedrock-Cache-Read-Input-Token-Count": {"0"}, "X-Amzn-Bedrock-Cache-Write-Input-Token-Count": {"0"},
					})
				}
				says(t, s.u.Header, want)
			})
		}
	}
}

// TestHeaderOfAFailedAttempt: an error that a provider answers with is the Node's to
// tell, and brings the client no field of that provider, whether the client gets the
// error, the answer of the next candidate, or a refusal that the Node has kept for
// the case that none answers.
func TestHeaderOfAFailedAttempt(t *testing.T) {
	fallback := capped()
	fallback.ContentPolicyFallback = ptr(true)
	for _, d := range dialects() {
		for _, native := range []bool{true, false} {
			for _, stream := range []bool{false, true} {
				i := slices.IndexFunc(operations(), func(o operation) bool { return o.dialect == d && o.stream == stream })
				o, q := setup{native: d}, operations()[i].q
				if !native {
					o.native, q = "", request{body: chat(fmt.Sprintf(`"stream":%v`, stream))}
				}
				passes := native || d == v1alpha1.AIDialectOpenAI
				name := fmt.Sprintf("%s, native %v, streamed %v", d, native, stream)

				for _, failure := range []mockai.Failure{mockai.RateLimited, mockai.Invalid, mockai.Broken, mockai.Unauthenticated} {
					t.Run(name+", "+string(failure), func(t *testing.T) {
						g := newRig(t)
						if err := g.provider("acme", d).SetAnswer(mockai.Generate, answering("acme", mockai.Answer{Failure: failure})); err != nil {
							t.Fatal(err)
						}
						o.models = []*modelcall.Model{g.model("chat", capped(), "acme")}
						s := g.send(g.route(o), q)
						if s.refused == nil || s.code() == "" {
							t.Fatalf("answered %d %s, want an error of the Node", s.status(), s.got.String())
						}
						var want http.Header
						if failure == mockai.RateLimited {
							// The Node says itself when to come back.
							want = http.Header{"Retry-After": {"1"}}
						}
						if !maps.EqualFunc(s.refused.Header, want, slices.Equal[[]string]) || strings.Contains(s.got.String(), "of-the-operator") {
							t.Errorf("the error brings the fields %v with %s, want %v", s.refused.Header, s.got.String(), want)
						}
					})
				}

				t.Run(name+", the next candidate", func(t *testing.T) {
					g := newRig(t)
					g.provider("acme", d)
					g.provider("second", d)
					g.enqueue("acme", answering("acme", mockai.Answer{Failure: mockai.RateLimited}))
					g.enqueue("second", answering("second", mockai.Answer{}))
					o.models = []*modelcall.Model{g.model("chat", capped(), "acme", "second")}
					s := g.send(g.route(o), q)
					if s.status() != http.StatusOK || len(s.attempts()) != 2 {
						t.Fatalf("answered %d %s after %v", s.status(), s.code(), s.attempts())
					}
					want := identity("second")
					if !passes {
						want = nil
					}
					says(t, s.u.Header, want)
				})

				if d == v1alpha1.AIDialectMistral || d == v1alpha1.AIDialectOllama {
					// The API has no refusal for the content policy.
					continue
				}
				t.Run(name+", a refusal given in the end", func(t *testing.T) {
					g := newRig(t)
					g.provider("acme", d)
					g.provider("second", d)
					g.enqueue("acme", answering("acme", declined()))
					g.enqueue("second", answering("second", mockai.Answer{Failure: mockai.RateLimited}))
					o.models = []*modelcall.Model{g.model("chat", fallback, "acme", "second")}
					// The first event of a stream of openai commits it, unless the Node holds
					// the stream to its end.
					o.options.HoldStreams = d == v1alpha1.AIDialectOpenAI
					s := g.send(g.route(o), q)
					if s.status() != http.StatusOK || len(s.attempts()) != 2 {
						t.Fatalf("answered %d %s after %v", s.status(), s.code(), s.attempts())
					}
					want := identity("acme")
					if !passes {
						want = nil
					}
					says(t, s.u.Header, want)
				})
			}
		}
	}
}

// TestUpstreamPoliciesSeeTheHeader: the Policies of an Upstream see of the header of
// an answer what a client may, of an error too, and what they set themselves reaches
// the client.
func TestUpstreamPoliciesSeeTheHeader(t *testing.T) {
	for _, d := range []v1alpha1.AIDialect{v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic} {
		t.Run(string(d), func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", d)
			g.provider("second", d)
			g.enqueue("acme", answering("acme", mockai.Answer{Failure: mockai.RateLimited, Header: http.Header{"Retry-After": {"7"}}}))
			g.enqueue("second", answering("second", mockai.Answer{}))
			i := slices.IndexFunc(operations(), func(o operation) bool { return o.dialect == d })
			q := operations()[i].q
			var seen []http.Header
			q.hooks = &hooks{headers: func(leg *filter.Leg) (bool, *filter.Response) {
				seen = append(seen, leg.Response.Header.Clone())
				leg.Response.Header.Set("X-Of-A-Policy", "yes")
				if leg.Response.Request != nil && leg.Response.Request.Header.Get("Authorization")+leg.Response.Request.Header.Get("X-Api-Key") != "" {
					t.Error("the Policy can read the credential of the provider")
				}
				return false, nil
			}}
			s := g.send(g.route(setup{native: d, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}}), q)
			if s.status() != http.StatusOK || len(seen) != 2 {
				t.Fatalf("answered %d %s, and the Policy has seen %d answers", s.status(), s.code(), len(seen))
			}
			refused := identity("acme")
			refused["Retry-After"] = []string{"7"}
			says(t, seen[0], refused)
			says(t, seen[1], identity("second"))
			own := identity("second")
			own["X-Of-A-Policy"] = []string{"yes"}
			says(t, s.u.Header, own)
		})
	}
}

// TestHopByHopFieldsOfAnAnswer: a field that the provider names in Connection is for
// the Node alone, whatever it says, and so is a trailer section, which no API has.
func TestHopByHopFieldsOfAnAnswer(t *testing.T) {
	for _, o := range operations() {
		if o.dialect != v1alpha1.AIDialectOpenAI {
			continue
		}
		t.Run(o.name, func(t *testing.T) {
			g := newRig(t)
			r := g.native(o, Options{})
			g.enqueue("acme", answering("acme", mockai.Answer{}))
			amend(r, func(resp *http.Response) {
				resp.Header["Connection"] = []string{"x-request-id"}
				resp.Trailer = http.Header{"X-Ratelimit-Remaining-Requests": {"17"}}
			})
			s := g.send(r, o.q)
			if s.status() != http.StatusOK || s.code() != "" {
				t.Fatalf("answered %d %s", s.status(), s.code())
			}
			want := identity("acme")
			delete(want, "X-Request-Id")
			says(t, s.u.Header, want)
			b, ok := s.u.Body.(interface{ Trailer() http.Header })
			if len(s.u.Trailer) != 0 || ok && len(b.Trailer()) != 0 {
				t.Errorf("the client gets the trailer fields %v", s.u.Trailer)
			}
		})
	}
}
