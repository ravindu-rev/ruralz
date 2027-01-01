// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/replay"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for the steps of a composition that call ai Upstreams
// (docs/architecture/06-ai-llm-gateway.md "Several models in one Route").

// modelStep returns the step name of a composition that sends path to upstream, with the
// further fields spec.
func modelStep(name, upstream, path, spec string) string {
	return "{name: " + name + ", upstream: " + upstream + ", path: \"" + path + "\"" + member(spec) + "}"
}

// stepRoute returns the Route digest for all requests with method, with the fields spec,
// whose composition has the steps in mode.
func stepRoute(method, mode, spec string, steps ...string) string {
	return document("Route", "digest", "{match: {path: {prefix: /}, methods: ["+method+"]}, "+
		"composition: {mode: "+mode+", steps: ["+strings.Join(steps, ", ")+"]}"+member(spec)+"}")
}

// choosing returns the Policy name, which gives the requests of its Upstream their model.
func choosing(name, model string) string {
	return document("Policy", name, "{type: transform.request, config: {set: [{target: body, name: model, valueExpression: \"'"+model+"'\"}]}}")
}

// bookkeeping returns the Policy books, for which a test puts a judge.
func bookkeeping() string {
	return document("Policy", "books", "{type: headers, config: {request: {set: [{name: x-seen, value: \"1\"}]}}}")
}

// attemptsOf returns the attempts of records as "<step>: <provider> <settlement>".
func attemptsOf(records []usage.Record) []string {
	var out []string
	for _, r := range records {
		for _, a := range r.Attempts {
			out = append(out, r.Step+": "+a.Provider+" "+string(a.Settlement))
		}
	}
	return out
}

// contentOf returns the text of the answer of a model that the path of names leads to in the
// JSON document b, or the document itself where there is none.
func contentOf(t *testing.T, b []byte, names ...string) string {
	t.Helper()
	for _, name := range names {
		var o map[string]json.RawMessage
		if err := json.Unmarshal(b, &o); err != nil {
			t.Fatalf("no JSON object: %v in %s", err, b)
		}
		b = o[name]
	}
	var c struct {
		Choices []struct{ Message struct{ Content string } }
		Output  []struct{ Content []struct{ Text string } }
	}
	switch err := json.Unmarshal(b, &c); {
	case err == nil && len(c.Choices) == 1:
		return c.Choices[0].Message.Content
	case err == nil && len(c.Output) == 1 && len(c.Output[0].Content) == 1:
		return c.Output[0].Content[0].Text
	default:
		return string(b)
	}
}

// prompt is a request of the client that leaves the model to the steps.
const prompt = `{"messages":[{"role":"user","content":"Say hello."}]}`

// twoModels gives n the models quick and deep, each at a provider of its own that says
// who it is, and the Policy books. It returns the documents, for which each model has an
// Upstream of its name without retries, so that an attempt has all of the time, and what
// the Policy keeps.
func twoModels(n *modelNode) (docs []string, books *judge) {
	n.t.Helper()
	for name, d := range map[string]v1alpha1.AIDialect{"one": v1alpha1.AIDialectOpenAI, "two": v1alpha1.AIDialectAnthropic} {
		if err := n.provider(name, d, "").SetAnswer(mockai.Generate, mockai.Answer{Text: []string{"From " + name + "."}, Usage: &ai.Usage{Input: 11, Output: 3}}); err != nil {
			n.t.Fatal(err)
		}
	}
	books = &judge{}
	n.scripts["books"] = books
	return []string{
		aiModel("quick", "", "one"), aiUpstreamNamed("quick", v1alpha1.AISurfaceOpenAI, "retries: {attempts: 0}, policies: [{name: ask-quick}]", "quick"), choosing("ask-quick", "quick"),
		aiModel("deep", "limits: {maxOutputTokens: 40}", "two"), aiUpstreamNamed("deep", v1alpha1.AISurfaceOpenAI, "retries: {attempts: 0}, policies: [{name: ask-deep}]", "deep"), choosing("ask-deep", "deep"),
		bookkeeping(),
	}, books
}

// TestModelSteps: the steps of an aggregate ask two models at once, each with the body
// that the Policy of its Upstream has made of the client's, and their answers are merged
// into one document. Each step has a record of its own, which is settled when the onLog
// Policies read it, and the access record is that of the last step.
func TestModelSteps(t *testing.T) {
	eachModelAPI(t, func(t *testing.T, a modelAPI) {
		n := newModelNode(t, "")
		docs, books := twoModels(n)
		n.serve(append(docs, stepRoute("POST", "aggregate", "policies: [{name: books}]",
			modelStep("first", "quick", a.path, "group: first"), modelStep("second", "deep", a.path, "select: ["+a.answer+"], group: second")))...)
		res := n.do(a.request(n, a.asking("", "")))
		if first, second := contentOf(t, res.Body.Bytes(), "first"), contentOf(t, res.Body.Bytes(), "second"); res.Code != http.StatusOK || first != "From one." || second != "From two." {
			t.Fatalf("%d %s, want the merged answers of both", res.Code, res.Body)
		}
		if got := n.mocks["one"].Calls(); len(got) != 1 || string(got[0].Body) != strings.TrimSuffix(a.asking("", ""), "}")+`,"model":"one-model"}` || got[0].URI != a.path || got[0].Problem != "" {
			t.Errorf("one has got %+v, want the client's body with its own model", got)
		}
		if got := n.mocks["two"].Calls(); len(got) != 1 || got[0].Model != "two-model" || got[0].URI != "/v1/messages" || got[0].Problem != "" {
			t.Errorf("two has got %+v, want the request in its own API", got)
		}
		want := []usage.Record{
			{Step: "first", AIModel: "quick", Attempts: []usage.Attempt{{Candidate: "one", Provider: "one", Model: "one-model", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 11, Output: 3}}}},
			{Step: "second", AIModel: "deep", Attempts: []usage.Attempt{{Candidate: "two", Provider: "two", Model: "two-model", Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 11, Output: 3}}}},
		}
		if !slices.EqualFunc(books.records, want, func(got, want usage.Record) bool {
			return got.Step == want.Step && got.AIModel == want.AIModel && slices.Equal(got.Attempts, want.Attempts)
		}) {
			t.Errorf("the records are %+v, want %+v", books.records, want)
		}
		if rec := n.record(); rec.Upstream != "deep" || rec.Attempts != 1 || rec.Code != "" || rec.Status != http.StatusOK {
			t.Errorf("the access record has the Upstream %q with %d attempts, %d %q, want that of the last step", rec.Upstream, rec.Attempts, rec.Status, rec.Code)
		}
	})
}

// TestModelStepChoice: which models a composition asks. In a sequence a later step reads
// the answer of an earlier one, and conditional asks the first whose condition holds. The
// answer of the last step goes to the client as its model call gives it, with the fields
// of its header that are for a client.
func TestModelStepChoice(t *testing.T) {
	eachModelAPI(t, func(t *testing.T, a modelAPI) {
		first := modelStep("first", "quick", a.path, "")
		unsure := modelStep("second", "deep", a.path, `when: "steps.first.body.`+a.says+` == 'Not sure.'"`)
		hard := modelStep("hard", "deep", a.path, `when: "has(request.body.user) && request.body.user == 'expert'"`)
		ask := a.asking("", "")
		for _, tt := range []struct {
			name, mode string
			steps      []string
			body, says string
			want       string
			attempts   []string
		}{
			{"a later step runs", "sequential", []string{first, unsure}, ask, "Not sure.", "From two.", []string{"first: one reported", "second: two reported"}},
			{"a later step does not", "sequential", []string{first, unsure}, ask, "Sure.", "Sure.", []string{"first: one reported"}},
			{"the condition holds", "conditional", []string{hard, first}, a.asking("", `"user":"expert"`), "Sure.", "From two.", []string{"hard: two reported"}},
			{"the condition does not hold", "conditional", []string{hard, first}, ask, "Sure.", "Sure.", []string{"first: one reported"}},
		} {
			t.Run(tt.name, func(t *testing.T) {
				n := newModelNode(t, "")
				docs, books := twoModels(n)
				if err := n.mocks["one"].SetAnswer(mockai.Generate, mockai.Answer{Text: []string{tt.says}, Header: http.Header{"X-Request-Id": {"req-1"}, "Openai-Organization": {"org-1"}}}); err != nil {
					t.Fatal(err)
				}
				n.serve(append(docs, stepRoute("POST", tt.mode, "policies: [{name: books}]", tt.steps...))...)
				res := n.do(a.request(n, tt.body))
				if got := contentOf(t, res.Body.Bytes()); res.Code != http.StatusOK || got != tt.want || res.Header().Get("Content-Type") != "application/json" {
					t.Errorf("%d %s, want %q", res.Code, res.Body, tt.want)
				}
				if h := res.Header(); h.Get("Openai-Organization") != "" || (h.Get("X-Request-Id") == "req-1") != (tt.want == tt.says) {
					t.Errorf("the header is %v, want that of the answer for a client", h)
				}
				if got := attemptsOf(books.records); !slices.Equal(got, tt.attempts) {
					t.Errorf("the attempts are %q, want %q", got, tt.attempts)
				}
			})
		}
	})
}

// TestModelStepRefusals: a step refuses what the surface decoder refuses, before a
// provider hears of it, and a request for a stream in each way in which an API asks for
// one. The refusal answers the request, in the problem document of any Route.
func TestModelStepRefusals(t *testing.T) {
	const contents, blocks = `{"contents":[{"parts":[{"text":"Say hello."}]}]}`, `{"messages":[{"role":"user","content":[{"text":"Say hello."}]}]}`
	const native, facade = v1alpha1.AISurfaceNative, v1alpha1.AISurfaceOpenAI
	responses := modelAPIs()[1]
	for _, tt := range []struct {
		name       string
		dialect    v1alpha1.AIDialect
		surface    v1alpha1.AISurface
		path, body string
		query      string
		model      string
		status     int
		code, says string
	}{
		{"stream of the façade", v1alpha1.AIDialectAnthropic, facade, "/v1/chat/completions", asking("chat", `"stream":true`), "", "limits: {maxOutputTokens: 40}", 400, "RZ-AI-002", "stream asks for a stream"},
		{"stream of openai", v1alpha1.AIDialectOpenAI, native, "/v1/chat/completions", asking("chat", `"stream":true`), "", "", 400, "RZ-AI-002", "stream asks for a stream"},
		{"stream of anthropic", v1alpha1.AIDialectAnthropic, native, "/v1/messages", asking("chat", `"max_tokens":9,"stream":true`), "", "", 400, "RZ-AI-002", "stream asks for a stream"},
		{"stream of gemini", v1alpha1.AIDialectGemini, native, "/v1beta/models/chat:streamGenerateContent", contents, "", "", 400, "RZ-AI-002", "path asks for a stream"},
		{"stream of bedrock", v1alpha1.AIDialectBedrock, native, "/model/chat/converse-stream", blocks, "", "", 400, "RZ-AI-002", "path asks for a stream"},
		{"stream of InvokeModel", v1alpha1.AIDialectBedrock, native, "/model/chat/invoke-with-response-stream", `{"anthropic_version":"bedrock-2023-05-31","max_tokens":9,"messages":[{"role":"user","content":"Say hello."}]}`, "", "", 400, "RZ-AI-002", "path asks for a stream"},
		{"stream of ollama", v1alpha1.AIDialectOllama, native, "/api/chat", asking("chat", ""), "", "", 400, "RZ-AI-002", "stream asks for a stream"},
		{"no body of the API", v1alpha1.AIDialectOpenAI, facade, "/v1/chat/completions", `{"model":"chat","messages":"Say hello."}`, "", "", 400, "RZ-AI-002", "messages"},
		{"stream of Responses on the façade", v1alpha1.AIDialectAnthropic, facade, responses.path, responses.asking("chat", `"stream":true`), "", "limits: {maxOutputTokens: 40}", 400, "RZ-AI-002", "stream asks for a stream"},
		{"stream of Responses on the façade, of openai", v1alpha1.AIDialectOpenAI, facade, responses.path, responses.asking("chat", `"stream":true`), "", "", 400, "RZ-AI-002", "stream asks for a stream"},
		{"no body of Responses", v1alpha1.AIDialectAnthropic, facade, responses.path, `{"model":"chat","input":7}`, "", "limits: {maxOutputTokens: 40}", 400, "RZ-AI-002", "input"},
		{"a conversation that no provider has", v1alpha1.AIDialectAnthropic, facade, responses.path, responses.asking("chat", `"previous_response_id":"resp_1"`), "", "limits: {maxOutputTokens: 40}", 400, "RZ-AI-002", "previous_response_id"},
		{"unknown path", v1alpha1.AIDialectOpenAI, facade, "/v1/engines", asking("chat", ""), "", "", 400, "RZ-AI-002", ""},
		{"query of the client", v1alpha1.AIDialectOpenAI, facade, "/v1/chat/completions", asking("chat", ""), "debug=1", "", 400, "RZ-AI-002", "query has a parameter"},
		{"unknown model", v1alpha1.AIDialectOpenAI, facade, "/v1/chat/completions", asking("other", ""), "", "", 404, "RZ-AI-001", "model names no model"},
		{"another Region", v1alpha1.AIDialectOpenAI, facade, "/v1/chat/completions", asking("chat", ""), "", "allowedRegions: [eu-west-1]", 403, "RZ-AI-015", ""},
		{"too much input", v1alpha1.AIDialectOpenAI, facade, "/v1/chat/completions", asking("chat", ""), "", "limits: {maxInputTokens: 1}", 400, "RZ-AI-003", "more than the 1 tokens"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newModelNode(t, "us-east-1")
			acme := n.provider("acme", tt.dialect, "region: eu-west-1")
			books := &judge{}
			n.scripts["books"] = books
			n.serve(aiModel("chat", tt.model, "acme"), aiUpstream(tt.surface, "", "chat"), bookkeeping(),
				stepRoute("POST", "sequential", "policies: [{name: books}]", modelStep("ask", "llm", tt.path, "")))
			r := n.chatRequest(tt.body)
			r.URL.RawQuery = tt.query
			doc := wantProblem(t, n.do(r), tt.status, tt.code)
			if !strings.Contains(doc.Detail, tt.says) {
				t.Errorf("the detail is %q, want one with %q", doc.Detail, tt.says)
			}
			if calls := acme.Calls(); len(calls) != 0 || len(attemptsOf(books.records)) != 0 {
				t.Errorf("the provider has got %+v, and the records are %+v, want no attempt", calls, books.records)
			}
			if rec := n.record(); rec.Status != tt.status || rec.Code != tt.code || rec.Upstream != "llm" || rec.Attempts != 0 {
				t.Errorf("the access record has %d %q of %q after %d attempts, want %d %q", rec.Status, rec.Code, rec.Upstream, rec.Attempts, tt.status, tt.code)
			}
		})
	}
	t.Run("a path with a query of its own", func(t *testing.T) {
		n := newModelNode(t, "")
		n.provider("acme", v1alpha1.AIDialectOpenAI, "")
		n.serve(aiModel("chat", "", "acme"), aiUpstream(facade, "", "chat"), stepRoute("POST", "sequential", "", modelStep("ask", "llm", "/v1/chat/completions?", "")))
		r := n.chatRequest(asking("chat", ""))
		r.URL.RawQuery = "debug=1"
		if res := n.do(r); res.Code != http.StatusOK {
			t.Errorf("%d %s, want the answer, since the step sends no query of the client", res.Code, res.Body)
		}
	})
}

// TestPoliciesOfLaterCandidates: the Policies of an Upstream run for every candidate that
// is asked, each time on the request of the client, and not on what they have made of it
// before, on an AI Route and in a step alike. A candidate that cannot express the request
// is none that was asked.
func TestPoliciesOfLaterCandidates(t *testing.T) {
	signed := document("Policy", "sign", "{type: transform.request, config: {set: [{target: body, name: user, valueExpression: \"request.body.user + '+'\"}]}}")
	for _, tt := range []struct {
		name  string
		first v1alpha1.AIDialect
		body  string
	}{
		{"the first fails", v1alpha1.AIDialectOpenAI, asking("chat", `"user":"ann"`)},
		{"the first cannot express the request", v1alpha1.AIDialectAnthropic, asking("chat", `"user":"ann","seed":1`)},
	} {
		for _, route := range []struct{ name, doc string }{
			{"AI Route", aiRoute("")},
			{"step", stepRoute("POST", "sequential", "", modelStep("ask", "llm", "/v1/chat/completions", ""))},
		} {
			t.Run(tt.name+", "+route.name, func(t *testing.T) {
				n := newModelNode(t, "")
				if err := n.provider("one", tt.first, "").SetAnswer(mockai.Generate, mockai.Answer{Failure: mockai.Overloaded}); err != nil {
					t.Fatal(err)
				}
				two := n.provider("two", v1alpha1.AIDialectOpenAI, "")
				n.serve(aiModel("chat", "limits: {maxOutputTokens: 40}", "one", "two"), aiUpstream(v1alpha1.AISurfaceOpenAI, "policies: [{name: sign}], retries: {attempts: 0}", "chat"), signed, route.doc)
				if res := n.do(n.chatRequest(tt.body)); res.Code != http.StatusOK {
					t.Fatalf("%d %s, want the answer of the second candidate", res.Code, res.Body)
				}
				calls := append(n.mocks["one"].Calls(), two.Calls()...)
				if want := 2 - strings.Count(tt.body, "seed"); len(calls) != want {
					t.Errorf("the providers have got %d calls, want %d", len(calls), want)
				}
				for _, c := range calls {
					if !strings.Contains(string(c.Body), `"user":"ann+"`) {
						t.Errorf("a provider has got %s, want the user of the client signed once", c.Body)
					}
				}
			})
		}
	}
}

// TestModelStepWithoutBody: a step whose method is not the client's sends none of the
// client's body, so the Policy of its Upstream writes the whole request. It may make it of
// the query, which is no part of the call once the Policy has removed it.
func TestModelStepWithoutBody(t *testing.T) {
	n := newModelNode(t, "")
	acme := n.provider("acme", v1alpha1.AIDialectOpenAI, "")
	n.serve(aiModel("chat", "", "acme"), aiUpstream(v1alpha1.AISurfaceOpenAI, "policies: [{name: write}]", "chat"),
		document("Policy", "write", `{type: transform.request, config: {body: "{'model': 'chat', 'messages': [{'role': 'user', 'content': 'About ' + request.query.topic + '.'}]}", remove: [{target: query, name: topic}]}}`),
		stepRoute("GET", "sequential", "", modelStep("ask", "llm", "/v1/chat/completions", "method: POST")))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/digest?topic=bees", http.NoBody)
	res := n.do(r)
	if got := contentOf(t, res.Body.Bytes()); res.Code != http.StatusOK || got != "Hello from the mock" {
		t.Fatalf("%d %s, want the answer of the provider", res.Code, res.Body)
	}
	if calls := acme.Calls(); len(calls) != 1 || calls[0].URI != "/v1/chat/completions" || !strings.Contains(string(calls[0].Body), "About bees.") || calls[0].Header.Get("Content-Type") != "application/json" {
		t.Errorf("the provider has got %+v, want what the Policy has written", calls)
	}
}

// TestModelStepFailures: a step whose model call has no answer fails with the status and
// the code of the call, in a merge as at its end, and an answer over the maxBodyBytes of
// the step with that of any step. One that is optional is left out. What the provider was
// asked for is on the record of the step all the same.
func TestModelStepFailures(t *testing.T) {
	const long = "A long answer that no step of this size can hold."
	eachModelAPI(t, func(t *testing.T, a modelAPI) {
		for _, tt := range []struct {
			name    string
			dialect v1alpha1.AIDialect
			answer  mockai.Answer
			spec    string
			status  int
			code    string
			// after is the Retry-After of the client, which has none where it is "".
			after   string
			settled usage.Settlement
		}{
			{"broken", v1alpha1.AIDialectOpenAI, mockai.Answer{Failure: mockai.Broken}, "", 502, "RZ-AI-005", "", usage.SettlementFailed},
			{"broken in a merge", v1alpha1.AIDialectOpenAI, mockai.Answer{Failure: mockai.Broken}, "group: ask", 502, "RZ-AI-005", "", usage.SettlementFailed},
			{"rate limited", v1alpha1.AIDialectAnthropic, mockai.Answer{Failure: mockai.RateLimited}, "group: ask", 503, "RZ-AI-005", "30", usage.SettlementFailed},
			{"refused", v1alpha1.AIDialectOpenAI, mockai.Answer{Failure: mockai.Invalid}, "group: ask", 400, "RZ-AI-011", "", usage.SettlementFailed},
			{"a prompt too long", v1alpha1.AIDialectOpenAI, mockai.Answer{Failure: mockai.ContextExceeded}, "group: ask", 400, "RZ-AI-011", "", usage.SettlementFailed},
			{"content policy", v1alpha1.AIDialectOpenAI, mockai.Answer{Failure: mockai.PolicyRefused}, "group: ask", 400, "RZ-AI-012", "", usage.SettlementFailed},
			{"cut", v1alpha1.AIDialectOpenAI, mockai.Answer{Fault: &mockai.Fault{At: mockai.BeforeUsage(), Kind: mockai.Cut}}, "", 502, "RZ-AI-005", "", usage.SettlementInterrupted},
			{"too long", v1alpha1.AIDialectOpenAI, mockai.Answer{Text: []string{long}}, "maxBodyBytes: 64", 502, "RZ-RT-015", "", usage.SettlementOversized},
			{"too long in a merge", v1alpha1.AIDialectAnthropic, mockai.Answer{Text: []string{long}}, "maxBodyBytes: 64, group: ask", 502, "RZ-RT-015", "", usage.SettlementOversized},
			{"too long once translated", v1alpha1.AIDialectMistral, mockai.Answer{Text: []string{long}}, "maxBodyBytes: 400", 502, "RZ-RT-015", "", usage.SettlementReported},
			{"left out", v1alpha1.AIDialectOpenAI, mockai.Answer{Failure: mockai.Broken}, "optional: true, group: ask", 200, "", "", usage.SettlementFailed},
			{"rate limited and left out", v1alpha1.AIDialectOpenAI, mockai.Answer{Failure: mockai.RateLimited}, "optional: true, group: ask", 200, "", "", usage.SettlementFailed},
		} {
			t.Run(tt.name, func(t *testing.T) {
				n := newModelNode(t, "")
				if err := n.provider("acme", tt.dialect, "").SetAnswer(mockai.Generate, tt.answer); err != nil {
					t.Fatal(err)
				}
				books := &judge{}
				n.scripts["books"] = books
				n.serve(aiModel("chat", "limits: {maxOutputTokens: 40}", "acme"), aiUpstream(v1alpha1.AISurfaceOpenAI, "retries: {attempts: 0}", "chat"), bookkeeping(),
					stepRoute("POST", "sequential", "policies: [{name: books}]", modelStep("ask", "llm", a.path, tt.spec)))
				res := n.do(a.request(n, a.asking("chat", "")))
				if tt.code != "" {
					wantProblem(t, res, tt.status, tt.code)
				} else if res.Code != tt.status || res.Body.String() != "{}" || res.Header().Get("Ruralz-Partial") != "true" {
					t.Errorf("%d %s with the header %v, want an empty merge that says so", res.Code, res.Body, res.Header())
				}
				if got := res.Header().Get("Retry-After"); got != tt.after {
					t.Errorf("Retry-After = %q, want %q", got, tt.after)
				}
				if got, want := attemptsOf(books.records), []string{"ask: acme " + string(tt.settled)}; !slices.Equal(got, want) {
					t.Errorf("the attempts are %q, want %q", got, want)
				}
				if rec := n.record(); rec.Status != tt.status || rec.Code != tt.code || rec.Attempts != 1 || rec.Upstream != "llm" {
					t.Errorf("the access record has %d %q of %q after %d attempts, want %d %q after one", rec.Status, rec.Code, rec.Upstream, rec.Attempts, tt.status, tt.code)
				}
			})
		}
	})
}

// TestModelStepEnds: whatever ends a composition while a step waits for its provider ends
// the call of the step: another step that fails, whose code the client gets, the timeout
// of the Route and the client that leaves. The attempt is on the record of its step, as
// interrupted unless the client is why.
func TestModelStepEnds(t *testing.T) {
	const path = "/v1/chat/completions"
	for _, tt := range []struct {
		name     string
		end      func(n *modelNode, fails *mockai.Gate, leave context.CancelFunc)
		status   int
		code     string
		attempts []string
	}{
		{
			"another step fails", func(_ *modelNode, fails *mockai.Gate, _ context.CancelFunc) { fails.Open() },
			502, "RZ-AI-005",
			[]string{"first: one interrupted", "second: two failed"},
		},
		{
			"the Route has no time left", func(n *modelNode, _ *mockai.Gate, _ context.CancelFunc) { n.clk.Advance(9 * time.Second) },
			504, "RZ-UP-003",
			[]string{"first: one interrupted", "second: two interrupted"},
		},
		{
			"the client leaves", func(_ *modelNode, _ *mockai.Gate, leave context.CancelFunc) { leave() },
			0, "",
			[]string{"first: one disconnect", "second: two disconnect"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newModelNode(t, "")
			docs, books := twoModels(n)
			never, fails := mockai.NewGate(), mockai.NewGate()
			defer never.Open()
			defer fails.Open()
			for name, a := range map[string]mockai.Answer{
				"one": {Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: never}}},
				"two": {Failure: mockai.Broken, Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: fails}}},
			} {
				if err := n.mocks[name].SetAnswer(mockai.Generate, a); err != nil {
					t.Fatal(err)
				}
			}
			n.serve(append(docs, stepRoute("POST", "aggregate", "timeout: 9s, policies: [{name: books}]",
				modelStep("first", "quick", path, "group: first"), modelStep("second", "deep", path, "group: second")))...)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			var wait sync.WaitGroup
			wait.Go(func() {
				for _, m := range n.mocks {
					if err := m.WaitCalls(t.Context(), 1); err != nil {
						t.Error(err)
					}
				}
				tt.end(n, fails, leave)
			})
			res := n.do(n.chatRequest(prompt).WithContext(ctx))
			wait.Wait()
			if tt.code != "" {
				wantProblem(t, res, tt.status, tt.code)
			} else if !res.aborted {
				t.Errorf("%d %s, want nothing for a client that is gone", res.Code, res.Body)
			}
			if got := attemptsOf(books.records); !slices.Equal(got, tt.attempts) {
				t.Errorf("the attempts are %q, want %q", got, tt.attempts)
			}
			if rec := n.record(); rec.Status != tt.status || rec.Code != tt.code {
				t.Errorf("the access record has %d %q, want %d %q", rec.Status, rec.Code, tt.status, tt.code)
			}
		})
	}
}

// TestModelStepAccounts: on a Route with an auth-class Policy the steps of a composition
// keep the callers of a shared provider account apart as an AI Route does. Each step
// sends the prompt cache key of its caller, and the ID of a stored response goes out with
// a tag, which only the caller that got it can send back.
func TestModelStepAccounts(t *testing.T) {
	keeper, err := isolation.NewKeeper(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, surface := range []v1alpha1.AISurface{v1alpha1.AISurfaceNative, v1alpha1.AISurfaceOpenAI} {
		t.Run(string(surface), func(t *testing.T) {
			n := newModelNode(t, "", func(d *compile.Deps) { d.Models.Keeper = keeper })
			acme := n.provider("acme", v1alpha1.AIDialectOpenAI, "")
			n.scripts["keys"] = filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
				if err := x.SetIdentity(&filter.Identity{Method: filter.MethodAPIKey, Policy: "keys", Principal: x.Header().Get("X-Caller")}); err != nil {
					t.Errorf("SetIdentity: %v", err)
				}
				return filter.Next()
			})
			n.serve(aiModel("chat", "", "acme"), aiUpstream(surface, "", "chat"), document("Policy", "keys", "{type: auth.api-key, config: {}}"),
				stepRoute("POST", "sequential", "policies: [{name: keys}]", modelStep("ask", "llm", "/v1/responses", "")))
			ask := func(caller, more string) result {
				return n.do(n.chatRequest(`{"model":"chat","input":"Say hello."`+member(more)+`}`, "X-Caller", caller))
			}
			var first struct{ ID string }
			if res := ask("ann", ""); res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &first) != nil || !strings.Contains(first.ID, "~") {
				t.Fatalf("%d %s, want an answer whose ID has a tag", res.Code, res.Body)
			}
			next := `"previous_response_id":"` + first.ID + `"`
			wantProblem(t, ask("bob", next), http.StatusBadRequest, "RZ-AI-002")
			if res := ask("ann", next); res.Code != http.StatusOK {
				t.Errorf("%d %s, want an answer to the caller that has the state", res.Code, res.Body)
			}
			if res := ask("bob", ""); res.Code != http.StatusOK {
				t.Errorf("%d %s, want an answer to another caller", res.Code, res.Body)
			}
			calls := acme.Calls()
			if len(calls) != 3 {
				t.Fatalf("the provider has got %d calls, want 3", len(calls))
			}
			var sent [3]struct {
				Key  string `json:"prompt_cache_key"`
				Last string `json:"previous_response_id"`
			}
			for i, c := range calls {
				if err := json.Unmarshal(c.Body, &sent[i]); err != nil {
					t.Fatal(err)
				}
			}
			if id, _, _ := strings.Cut(first.ID, "~"); sent[1].Last != id {
				t.Errorf("the provider reads the ID %q, want %q", sent[1].Last, id)
			}
			if ann, bob := sent[0].Key, sent[2].Key; ann == "" || bob == "" || ann == bob || sent[1].Key != ann {
				t.Errorf("the prompt cache keys are %+v, want one for each caller", sent)
			}
		})
	}
}

// TestModelListStep: a step may ask for the models. On the OpenAI surface the Node knows
// them itself, and on a native one the provider lists its own.
func TestModelListStep(t *testing.T) {
	n := newModelNode(t, "")
	n.provider("acme", v1alpha1.AIDialectOpenAI, "")
	books := &judge{}
	n.scripts["books"] = books
	n.serve(aiModel("chat", "", "acme"), aiUpstreamNamed("own", v1alpha1.AISurfaceOpenAI, "", "chat"), aiUpstreamNamed("theirs", v1alpha1.AISurfaceNative, "", "chat"), bookkeeping(),
		stepRoute("GET", "aggregate", "policies: [{name: books}]", modelStep("own", "own", "/v1/models", "group: own"), modelStep("theirs", "theirs", "/v1/models", "group: theirs")))
	res := n.do(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/digest", http.NoBody))
	var got struct {
		Own, Theirs struct{ Data []struct{ ID string } }
	}
	if err := json.Unmarshal(res.Body.Bytes(), &got); err != nil || res.Code != http.StatusOK || len(got.Own.Data) != 1 || got.Own.Data[0].ID != "chat" {
		t.Errorf("%d %s, want the models of the Upstream", res.Code, res.Body)
	}
	if calls := n.mocks["acme"].Calls(); len(calls) != 1 || calls[0].Operation != mockai.ListModels || calls[0].Problem != "" || len(got.Theirs.Data) == 0 {
		t.Errorf("the provider has got %+v and the client %s, want the provider's own list too", calls, res.Body)
	}
	if got, want := attemptsOf(books.records), []string{"theirs: acme reported"}; !slices.Equal(got, want) {
		t.Errorf("the attempts are %q, want %q", got, want)
	}
}

// replay asks again for the response to r, as the Response Cache does for one that it holds
// of the Route route or of its Upstream upstream.
func (n *modelNode) replay(route, upstream string, r *http.Request) result {
	n.t.Helper()
	p, err := replay.New(replay.Deps{
		Snapshots: n.holder, Units: n.units, Tracer: n.tracer, Clock: n.clk,
		Exchanges: exchange.NewPool(exchange.Deps{Budget: n.budget, Decoder: n.tools.cel}),
		Executor:  executor.New(executor.Deps{Clock: n.clk, Tracer: n.tracer}),
	})
	if err != nil {
		n.t.Fatal(err)
	}
	resp, _, err := p.Replay(n.t.Context(), route, upstream, "", r)
	if err != nil {
		n.t.Fatalf("Replay of the Route %s = %v", route, err)
	}
	defer func() { _ = resp.Body.Close() }()
	res := result{ResponseRecorder: httptest.NewRecorder()}
	res.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(res, resp.Body); err != nil {
		n.t.Errorf("the replayed response: %v", err)
	}
	return res
}

// TestReplayOfModelCalls: the Response Cache may ask again for what it holds of an AI
// Route or of a composition with model calls. The replay reads the saved request like
// that of a client and calls the providers, and no onLog Policy runs for it.
func TestReplayOfModelCalls(t *testing.T) {
	n := newModelNode(t, "")
	docs, books := twoModels(n)
	n.serve(append(docs, aiUpstream(v1alpha1.AISurfaceNative, "", "quick"),
		document("Route", "chat", "{match: {path: {prefix: /v1/}, methods: [GET]}, upstreams: [{name: llm}], policies: [{name: books}]}"),
		stepRoute("POST", "aggregate", "policies: [{name: books}]",
			modelStep("first", "quick", "/v1/chat/completions", "group: first"), modelStep("second", "deep", "/v1/chat/completions", "group: second")))...)
	for _, tt := range []struct {
		name, route, upstream string
		request               *http.Request
		want                  []string
		calls                 [2]int
	}{
		{"model list of an AI Route", "chat", "llm", httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", http.NoBody), []string{`"object":"list"`}, [2]int{1, 0}},
		{"composition", "digest", "", n.chatRequest(prompt), []string{"From one.", "From two."}, [2]int{2, 1}},
	} {
		res := n.replay(tt.route, tt.upstream, tt.request)
		for _, want := range tt.want {
			if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), want) {
				t.Errorf("%s: %d %s, want %q in it", tt.name, res.Code, res.Body, want)
			}
		}
		if got := [2]int{len(n.mocks["one"].Calls()), len(n.mocks["two"].Calls())}; got != tt.calls {
			t.Errorf("%s: the providers have got %v calls, want %v", tt.name, got, tt.calls)
		}
	}
	if len(books.records) != 0 || len(n.alog.Records()) != 0 {
		t.Errorf("the replays have the records %+v and %d in the access log, want none", books.records, len(n.alog.Records()))
	}
}
