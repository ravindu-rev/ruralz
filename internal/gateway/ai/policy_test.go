// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/testkit/aiclient"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// swap puts text in the place of the body of q, as filter.Message.SetBody does.
func swap(q *http.Request, text string) {
	open := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(text)), nil }
	q.Body, _ = open()
	q.GetBody, q.ContentLength = open, int64(len(text))
}

// rewrite reads the body of resp to its end and puts what f makes of it in its
// place, as a Policy does that calls filter.Message.Body and SetBody.
func rewrite(t *testing.T, resp *http.Response, f func([]byte) []byte) {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("a Policy reads the answer: %v", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(f(b)))
}

// refusing is a response of a Policy in the place of an answer.
func refusing() *filter.Response {
	return &filter.Response{Status: http.StatusBadGateway, Code: "RZ-RT-012"}
}

// TestUpstreamPoliciesChangeTheQuery: a parameter of the client that a Policy of the
// Upstream changes or takes out goes to the provider in that form alone, and the others go
// on. The format of the answer stays the one that the Node reads.
func TestUpstreamPoliciesChangeTheQuery(t *testing.T) {
	const generate = "/v1beta/models/chat:streamGenerateContent"
	version := http.Header{"Anthropic-Version": {"2023-06-01"}}
	list := request{method: http.MethodGet, path: "/v1/models", query: "limit=5&after_id=a%2Fb", header: version}
	message := request{
		path: "/v1/messages", query: "beta=true", header: version,
		body: `{"model":"chat","max_tokens":5,"messages":[{"role":"user","content":"Say hello."}]}`,
	}
	contents := request{path: generate, query: "alt=sse", body: `{"contents":[{"parts":[{"text":"Say hello."}]}]}`}
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		q       request
		// left is the query that the Policy leaves, and uri what the provider gets.
		left, uri string
	}{
		{"it leaves the page", v1alpha1.AIDialectAnthropic, list, "limit=5&after_id=a%2Fb", "/v1/models?limit=5&after_id=a%2Fb"},
		{"it changes a parameter of the page", v1alpha1.AIDialectAnthropic, list, "limit=10&after_id=a%2Fb", "/v1/models?after_id=a%2Fb&limit=10"},
		{"it takes out a parameter of the page", v1alpha1.AIDialectAnthropic, list, "limit=5", "/v1/models?limit=5"},
		{"it takes out the page", v1alpha1.AIDialectAnthropic, list, "", "/v1/models"},
		{"it takes out the switch of a beta call", v1alpha1.AIDialectAnthropic, message, "", "/v1/messages"},
		{"it adds the switch of a beta call", v1alpha1.AIDialectAnthropic, request{path: message.path, header: version, body: message.body}, "beta=true", "/v1/messages?beta=true"},
		{"it changes the format", v1alpha1.AIDialectGemini, contents, "alt=json", "/v1beta/models/acme-model:streamGenerateContent?alt=sse"},
		{"it takes out the format", v1alpha1.AIDialectGemini, contents, "", "/v1beta/models/acme-model:streamGenerateContent?alt=sse"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", tc.dialect)
			r := g.route(setup{native: tc.dialect, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			q := tc.q
			q.hooks = &hooks{request: func(leg *filter.Leg) *filter.Response {
				if leg.Request.URL.RawQuery != tc.q.query {
					t.Errorf("the Policy sees the query %q, want %q", leg.Request.URL.RawQuery, tc.q.query)
				}
				leg.Request.URL.RawQuery = tc.left
				return nil
			}}
			if s := g.send(r, q); s.status() != http.StatusOK {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			if c := g.call("acme", 0); c.URI != tc.uri {
				t.Errorf("the provider gets %s, want %s", c.URI, tc.uri)
			}
		})
	}
}

// TestUpstreamPoliciesSeeTheRequest: the Policies of the Upstream get the request in
// the API of the client, at the origin of the provider, with those fields alone that
// a provider may get and without any credential, once for each attempt.
func TestUpstreamPoliciesSeeTheRequest(t *testing.T) {
	g := newRig(t)
	acme, second := g.provider("acme", v1alpha1.AIDialectAnthropic), g.provider("second", v1alpha1.AIDialectOpenAI)
	g.enqueue("acme", mockai.Answer{Failure: mockai.Overloaded})
	h := &hooks{}
	r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{Attempts: ptr(int32(0))}}})
	s := g.send(r, request{body: chat(""), hooks: h, header: http.Header{
		"Authorization": {"Bearer " + clientKey}, "X-Api-Key": {clientKey}, "Cookie": {"a=b"}, "Openai-Organization": {"org"},
		"Accept": {"application/json"}, "X-Team": {"a"},
	}})
	if s.status() != http.StatusOK || len(h.legs) != 2 {
		t.Fatalf("answered %d %s after %d request Phases, want 200 after 2", s.status(), s.code(), len(h.legs))
	}
	for i, m := range []*mockai.Server{acme, second} {
		leg := h.legs[i]
		q := leg.Request
		if leg.Upstream != "llm" || leg.Step != "" || leg.Attempt != i+1 || leg.Endpoint != m.Addr() {
			t.Errorf("attempt %d: the leg is %+v", i+1, leg)
		}
		if got := q.Method + " " + q.URL.String(); got != "POST https://"+m.Addr()+"/v1/chat/completions" || q.Host != m.Addr() {
			t.Errorf("attempt %d: the request is %s at the host %s", i+1, got, q.Host)
		}
		want := http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}}
		for name, values := range q.Header {
			if name != "Traceparent" && !slices.Equal(want[name], values) {
				t.Errorf("attempt %d: the Policies see the field %s: %q", i+1, name, values)
			}
			delete(want, name)
		}
		if len(want) > 0 {
			t.Errorf("attempt %d: the Policies miss the fields %v", i+1, want)
		}
	}
}

// TestUpstreamPoliciesChangeTheRequest: what the Policies of the Upstream do to the
// fields and to the query of the request goes to the provider, but for what frames the
// message, for credentials and for the path.
func TestUpstreamPoliciesChangeTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
		// uri is that of the call, and header what it holds, "" for a field that is
		// not there.
		uri    string
		header map[string]string
	}{
		{"it adds a field", func(q *http.Request) { q.Header.Set("X-Team", "a") }, "", map[string]string{"X-Team": "a"}},
		{"it takes a field out", func(q *http.Request) { q.Header.Del("Openai-Beta") }, "", map[string]string{"Openai-Beta": ""}},
		{"it changes a field", func(q *http.Request) { q.Header.Set("Openai-Beta", "b=2") }, "", map[string]string{"Openai-Beta": "b=2"}},
		{"it names a client", func(q *http.Request) { q.Header.Set("User-Agent", "team-a") }, "", map[string]string{"User-Agent": "team-a"}},
		{
			"it frames the message in another way",
			func(q *http.Request) {
				q.Header.Set("Accept-Encoding", "gzip")
				q.Header.Set("Content-Encoding", "gzip")
				q.Header.Set("Content-Length", "1")
				q.Header.Set("Te", "trailers")
				q.Header.Set("Expect", "100-continue")
				q.Host = "elsewhere.example.com"
			}, "",
			map[string]string{"Accept-Encoding": "identity", "Content-Encoding": "", "Te": "", "Expect": ""},
		},
		{
			"it sets a credential",
			func(q *http.Request) {
				q.Header.Set("Authorization", "Bearer "+clientKey)
				q.Header.Set("X-Api-Key", clientKey)
			}, "",
			map[string]string{"Authorization": "Bearer " + providerKey, "X-Api-Key": ""},
		},
		{"it adds a query parameter", func(q *http.Request) { q.URL.RawQuery = "team=a+b" }, "/v1/chat/completions?team=a+b", nil},
		{"it adds a credential to the query", func(q *http.Request) { q.URL.RawQuery = "key=" + clientKey + "&access_token=" + clientKey }, "/v1/chat/completions", nil},
		{"it changes the path", func(q *http.Request) { q.URL.Path = "/v1/files" }, "/v1/chat/completions", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			m := g.provider("acme", v1alpha1.AIDialectOpenAI, func(s *v1alpha1.AIProviderSpec) { s.AllowedBetas = []string{"a=1"} })
			r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			s := g.send(r, request{body: chat(""), header: http.Header{"Openai-Beta": {"a=1"}}, hooks: &hooks{request: func(leg *filter.Leg) *filter.Response {
				tc.change(leg.Request)
				return nil
			}}})
			if ok := s.status() == http.StatusOK; ok == strings.Contains(tc.uri, "team") {
				// The provider knows no such parameter, and says so.
				t.Fatalf("answered %d %s", s.status(), s.code())
			}
			c := g.call("acme", 0)
			if tc.uri != "" && c.URI != tc.uri {
				t.Errorf("the provider gets %s, want %s", c.URI, tc.uri)
			}
			for name, want := range tc.header {
				if got := c.Header.Get(name); got != want {
					t.Errorf("the provider gets the field %s: %q, want %q", name, got, want)
				}
			}
			if c.Host != m.Addr() || c.Auth != mockai.AuthKey || !strings.Contains(string(c.Body), `"acme-model"`) {
				t.Errorf("the provider gets the request %s %q at %s, authenticated by %q", c.URI, c.Body, c.Host, c.Auth)
			}
		})
	}
}

// TestUpstreamPoliciesReplaceTheBody: a body that a Policy of the Upstream puts in the
// place of the request goes to the provider of that attempt alone, by the rules for a
// request of the client; the model, the cap and whether it is a stream stay those that
// the client has asked for.
func TestUpstreamPoliciesReplaceTheBody(t *testing.T) {
	const (
		openai, anthropic = v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic
		other             = `{"model":"chat","messages":[{"role":"user","content":"Say goodbye."}]}`
		prompt            = `{"model":"chat","input":"Say goodbye.","instructions":"Be brief."}`
	)
	ask, responses, long := request{body: chat("")}, respond(""), strings.Repeat("a", 64<<10)
	// with returns the request b with more members.
	with := func(b, more string) string { return strings.Replace(b, `"model"`, more+`,"model"`, 1) }
	for _, tc := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		options Options
		// ask is what the client sends, and body what the Policy puts in its place.
		ask    request
		body   string
		status int
		code   string
		// want is in the body of the call.
		want []string
	}{
		{"another prompt", openai, Options{}, ask, other, 200, "", []string{"Say goodbye.", `"acme-model"`, `"max_completion_tokens":40`}},
		{"another prompt, translated", anthropic, Options{}, ask, other, 200, "", []string{"Say goodbye.", `"acme-model"`, `"max_tokens":40`}},
		{"a larger cap", openai, Options{}, ask, with(other, `"max_tokens":900`), 200, "", []string{`"max_completion_tokens":40`}},
		{"a smaller cap", openai, Options{}, ask, with(other, `"max_tokens":9`), 200, "", []string{`"max_completion_tokens":9`}},
		{"another model", openai, Options{}, ask, strings.Replace(other, `"chat"`, `"other"`, 1), 200, "", []string{`"acme-model"`}},
		{"a stream that the client did not ask for", openai, Options{}, ask, with(other, `"stream":true`), 400, "RZ-AI-002", nil},
		{"no JSON", openai, Options{}, ask, `{"model"`, 400, "RZ-AI-002", nil},
		{"a tool of the provider beside a Token Budget", openai, Options{Budgeted: true}, ask, with(other, `"web_search_options":{}`), 400, "RZ-AI-002", nil},
		{"more than a request may have", openai, Options{}, ask, strings.Replace(other, "Say", strings.Repeat("a", 1<<20), 1), 413, "RZ-RT-003", nil},

		{"responses, another prompt", openai, Options{}, responses, prompt, 200, "", []string{"Say goodbye.", `"acme-model"`, `"max_output_tokens":40`}},
		{"responses, another prompt, translated", anthropic, Options{}, responses, prompt, 200, "", []string{"Say goodbye.", "Be brief.", `"acme-model"`, `"max_tokens":40`}},
		{"responses, a larger cap", anthropic, Options{}, responses, with(prompt, `"max_output_tokens":900`), 200, "", []string{`"max_tokens":40`}},
		{"responses, a smaller cap", anthropic, Options{}, responses, with(prompt, `"max_output_tokens":9`), 200, "", []string{`"max_tokens":9`}},
		{"responses, a stream that the client did not ask for", anthropic, Options{}, responses, with(prompt, `"stream":true`), 400, "RZ-AI-002", nil},
		{"responses, a stream", anthropic, Options{}, respond(`"stream":true`), with(prompt, `"stream":true`), 200, "", []string{"Say goodbye.", `"stream":true`}},
		{"responses, more than the events of a stream have room for", anthropic, Options{}, respond(`"stream":true`), with(strings.Replace(prompt, "Be brief.", long, 1), `"stream":true`), 400, "RZ-AI-002", nil},
		{"responses, more than that for a document", anthropic, Options{}, responses, strings.Replace(prompt, "Be brief.", long, 1), 200, "", []string{long}},
		{"responses, what only a provider keeps", anthropic, Options{}, responses, with(prompt, `"previous_response_id":"resp_1"`), 400, "RZ-AI-002", nil},
		{"responses, a tool of the provider beside a Token Budget", openai, Options{Budgeted: true}, responses, with(prompt, `"tools":[{"type":"web_search"}]`), 400, "RZ-AI-002", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", tc.dialect)
			r := g.route(setup{options: tc.options, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
			h := &hooks{request: func(leg *filter.Leg) *filter.Response {
				swap(leg.Request, tc.body)
				return nil
			}}
			tc.ask.hooks = h
			s := g.send(r, tc.ask)
			if s.status() != tc.status || s.code() != tc.code || h.begun != 1 || h.ended != 1 {
				t.Fatalf("answered %d %s (%v) in %d legs that ended %d times, want %d %s in one", s.status(), s.code(), s.err, h.begun, h.ended, tc.status, tc.code)
			}
			if tc.want == nil {
				if n := len(g.mocks["acme"].Calls()); n != 0 || len(s.attempts()) != 0 {
					t.Errorf("the provider gets %d calls in the attempts %v, want none", n, s.attempts())
				}
				return
			}
			body := string(g.call("acme", 0).Body)
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("the provider reads %.500s, want %.100s in it", body, want)
				}
			}
			if tc.ask.path == responses.path && tc.dialect == anthropic {
				// A response repeats what the model was asked.
				said := aiclient.String(readAnswer(t, s.got.String(), s.u.Source != nil).Final, "instructions")
				if !strings.Contains(tc.body, `"instructions":"`+said+`"`) {
					t.Errorf("the client reads the instructions %.100q, want those of the Policy", said)
				}
			}
		})
	}
	t.Run("for one attempt", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		g.provider("second", v1alpha1.AIDialectAnthropic)
		g.enqueue("acme", mockai.Answer{Failure: mockai.Broken})
		r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{Attempts: ptr(int32(0))}}})
		s := g.send(r, request{body: chat(""), hooks: &hooks{request: func(leg *filter.Leg) *filter.Response {
			if leg.Attempt == 1 {
				swap(leg.Request, other)
			}
			return nil
		}}})
		if s.status() != http.StatusOK {
			t.Fatalf("answered %d %s, want 200", s.status(), s.code())
		}
		if first, last := string(g.call("acme", 0).Body), string(g.call("second", 0).Body); !strings.Contains(first, "goodbye") || !strings.Contains(last, "Say hello.") {
			t.Errorf("the providers read\n%s\n%s\nwant the body of the Policy, then that of the client", first, last)
		}
	})
	t.Run("one that the dialect of the first candidate cannot express", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectAnthropic)
		g.provider("second", v1alpha1.AIDialectOpenAI)
		r := g.route(setup{models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}})
		s := g.send(r, request{body: chat(""), hooks: &hooks{request: func(leg *filter.Leg) *filter.Response {
			swap(leg.Request, strings.Replace(other, `"model"`, `"seed":7,"model"`, 1))
			return nil
		}}})
		if got := s.attempts(); s.status() != http.StatusOK || !slices.Equal(got, []string{"second reported"}) {
			t.Errorf("answered %d %s after %v, want the answer of the second", s.status(), s.code(), got)
		}
	})
	t.Run("stored state of another account", func(t *testing.T) {
		g := newRig(t)
		g.provider("acme", v1alpha1.AIDialectOpenAI)
		r := g.route(setup{native: v1alpha1.AIDialectOpenAI, options: Options{Isolated: true}, models: []*modelcall.Model{g.model("chat", capped(), "acme")}})
		s := g.send(r, request{path: "/v1/responses", body: `{"model":"chat","input":"Say hello."}`, principal: "user-1", hooks: &hooks{request: func(leg *filter.Leg) *filter.Response {
			swap(leg.Request, `{"model":"chat","input":"Say hello.","previous_response_id":"resp_of_another"}`)
			return nil
		}}})
		if s.status() != http.StatusBadRequest || s.code() != "RZ-AI-002" || len(g.mocks["acme"].Calls()) != 0 {
			t.Errorf("answered %d %s, want 400 RZ-AI-002 without a call", s.status(), s.code())
		}
	})
}

// TestUpstreamPoliciesRefuse: a Policy of the Upstream may answer in the place of the
// provider in each of its Phases. The leg ends once, and the attempt is settled with
// what is known of it by then, before the onLog Policies read that.
func TestUpstreamPoliciesRefuse(t *testing.T) {
	asked := func() *hooks { return &hooks{request: func(*filter.Leg) *filter.Response { return refusing() }} }
	headers := func() *hooks {
		return &hooks{headers: func(*filter.Leg) (bool, *filter.Response) { return false, refusing() }}
	}
	unread := func() *hooks { return &hooks{body: func(*filter.Leg) *filter.Response { return refusing() }} }
	read := func() *hooks {
		return &hooks{body: func(leg *filter.Leg) *filter.Response {
			_, _ = io.Copy(io.Discard, leg.Response.Body)
			return refusing()
		}}
	}
	for _, tc := range []struct {
		name   string
		hooks  func() *hooks
		native bool
		stream bool
		broken bool
		want   []string
	}{
		{"the request", asked, false, false, false, nil},
		{"the header of a document", headers, false, false, false, []string{"acme reported"}},
		{"the header of a document that passes", headers, true, false, false, []string{"acme interrupted"}},
		{"the header of a stream", headers, false, true, false, []string{"acme interrupted"}},
		{"the header of an error", headers, false, false, true, []string{"acme failed"}},
		{"a document that it has not read", unread, true, false, false, []string{"acme interrupted"}},
		{"a document that it has read", read, true, false, false, []string{"acme reported"}},
		{"a stream that it has not read", unread, true, true, false, []string{"acme interrupted"}},
		{"a stream that it has read", read, true, true, false, []string{"acme reported"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			// Behind its first piece the document has more than the Node has read by then.
			answer := mockai.Answer{Text: words(2 << 10)}
			if tc.broken {
				answer = mockai.Answer{Failure: mockai.Broken}
			}
			g.enqueue("acme", answer)
			q := setup{models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme", "second")}}
			if tc.native {
				q.native = v1alpha1.AIDialectOpenAI
			}
			h := tc.hooks()
			s := g.send(g.route(q), request{body: chat(fmt.Sprintf(`"stream":%v`, tc.stream)), hooks: h})
			if s.status() != http.StatusBadGateway || s.code() != "RZ-RT-012" || s.u.Upstream != "llm" || s.u.Attempts != len(tc.want) {
				t.Errorf("answered %d %s after %d attempts at %s, want 502 RZ-RT-012 of the Policy after %d", s.status(), s.code(), s.u.Attempts, s.u.Upstream, len(tc.want))
			}
			if got := s.attempts(); !slices.Equal(got, tc.want) {
				t.Errorf("the attempts are %v, want %v", got, tc.want)
			}
			if h.begun != 1 || h.ended != 1 {
				t.Errorf("%d legs began and %d ended, want one", h.begun, h.ended)
			}
		})
	}
}

// TestUpstreamPoliciesAskForAnotherAttempt: a Policy of the Upstream may ask for a
// retry in onUpstreamResponseHeaders, of a good answer too. What that has used is
// charged, and one that the Node has cut short for it is abandoned. Without another
// attempt to make, the client gets the answer that is there.
func TestUpstreamPoliciesAskForAnotherAttempt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stream   bool
		answer   mockai.Answer
		attempts int32
		most     int32
		status   int
		code     string
		want     []string
	}{
		{"for a document", false, mockai.Answer{}, 1, 0, 200, "", []string{"acme reported", "acme reported"}},
		{"for a stream", true, mockai.Answer{}, 1, 0, 200, "", []string{"acme abandoned", "acme reported"}},
		{"for an error that retryOn does not retry", false, mockai.Answer{Failure: mockai.Broken}, 1, 0, 200, "", []string{"acme failed", "acme reported"}},
		{"for a request that a provider calls invalid", false, mockai.Answer{Failure: mockai.Invalid}, 1, 0, 200, "", []string{"acme failed", "acme reported"}},
		{"with retries.attempts used up", false, mockai.Answer{}, 0, 0, 200, "", []string{"acme reported"}},
		{"with limits.maxAttempts used up", true, mockai.Answer{}, 3, 1, 200, "", []string{"acme reported"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			tc.answer.Text = []string{"one"}
			g.enqueue("acme", tc.answer, mockai.Answer{Text: []string{"two"}})
			spec := v1alpha1.AIModelSpec{}
			if tc.most > 0 {
				spec = limits(v1alpha1.AIModelLimits{MaxAttempts: &tc.most})
			}
			h := &hooks{headers: func(leg *filter.Leg) (bool, *filter.Response) { return leg.Attempt == 1, nil }}
			s := g.send(g.route(setup{
				models: []*modelcall.Model{g.model("chat", spec, "acme")}, spec: v1alpha1.UpstreamSpec{Retries: &v1alpha1.Retries{Attempts: &tc.attempts}},
			}), request{body: chat(fmt.Sprintf(`"stream":%v`, tc.stream)), hooks: h})
			if s.status() != tc.status || s.code() != tc.code || !slices.Equal(s.attempts(), tc.want) {
				t.Errorf("answered %d %s after %v, want %d %s after %v", s.status(), s.code(), s.attempts(), tc.status, tc.code, tc.want)
			}
			answer := "one"
			if len(tc.want) == 2 {
				answer = "two"
			}
			if got := readChat(t, s.got.String(), tc.stream).text; got != answer {
				t.Errorf("the client reads %q, want %q", got, answer)
			}
			if len(h.legs) != len(tc.want) || h.begun != 1 || h.ended != 1 {
				t.Errorf("%d request Phases in %d legs that ended %d times, want %d in one", len(h.legs), h.begun, h.ended, len(tc.want))
			}
		})
	}
}

// TestUpstreamPoliciesReadTheAnswer: a Policy of the Upstream may read an answer whole
// and put another one in its place, on every surface and for a stream too, which the
// client gets as a stream all the same.
func TestUpstreamPoliciesReadTheAnswer(t *testing.T) {
	upper := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("mock"), []byte("MOCK")) }
	loud := func(b []byte) []byte {
		return inChunks(upper(b), func(event []byte) []byte { return base64.StdEncoding.AppendEncode(nil, upper(event)) })
	}
	for _, o := range operations() {
		t.Run(o.name, func(t *testing.T) {
			g := newRig(t)
			r := g.native(o, Options{})
			from, to := g.recorded(o)
			for _, tc := range []struct {
				name string
				f    func([]byte) []byte
				want []byte
			}{
				{"as it is", func(b []byte) []byte { return b }, to},
				{"changed", loud, loud(to)},
			} {
				h := &hooks{}
				h.body = func(leg *filter.Leg) *filter.Response {
					rewrite(t, leg.Response, tc.f)
					return nil
				}
				g.enqueue("acme", mockai.Answer{Raw: &mockai.Raw{Writes: pieces(from, 100)}})
				q := o.q
				q.hooks = h
				s := g.send(r, q)
				if s.status() != http.StatusOK || s.code() != "" || !bytes.Equal(s.got.Bytes(), tc.want) {
					t.Errorf("%s: answered %d %s (%v): the client reads\n%q, want\n%q", tc.name, s.status(), s.code(), s.over, s.got.Bytes(), tc.want)
				}
				if (s.u.Source != nil) != o.stream {
					t.Errorf("%s: a stream: %v, want %v", tc.name, s.u.Source != nil, o.stream)
				}
				if got := s.attempts(); !slices.Equal(got, []string{"acme reported"}) || h.ended != 1 {
					t.Errorf("%s: the attempts are %v in a leg that ended %d times", tc.name, got, h.ended)
				}
			}
		})
	}
	all := streams()
	messages := all[slices.IndexFunc(all, func(o operation) bool { return o.dialect == v1alpha1.AIDialectAnthropic })]
	for _, on := range surfacesOf(messages) {
		t.Run("in front of the onChunk Policies of the Route, "+on.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectAnthropic)
			q, send := setup{native: on.native, options: Options{Chunks: true}}, on.q
			q.models = []*modelcall.Model{g.model("chat", capped(), "acme")}
			send.hooks = &hooks{body: func(leg *filter.Leg) *filter.Response {
				rewrite(t, leg.Response, loud)
				return nil
			}}
			var read []string
			send.chunk = policy(t, func(text *modelcall.Text) {
				if text.Piece && len(text.Bytes()) > 0 {
					read = append(read, string(text.Bytes()))
				}
				if bytes.Contains(text.Bytes(), []byte("MOCK")) {
					text.Set([]byte(" end"))
				}
			})
			s := g.send(g.route(q), send)
			if want := []string{"Hello", " from", " the", " MOCK"}; !slices.Equal(read, want) {
				t.Errorf("the Policies of the Route read %q, want %q", read, want)
			}
			if got := s.got.String(); s.code() != "" || strings.Contains(got, "MOCK") || !strings.Contains(got, " end") {
				t.Errorf("ended with %q: the client reads %s, want what they have made of it", s.code(), got)
			}
		})
	}
}

// TestUpstreamPoliciesReadAnAnswerThatFails: the client gets an answer that a Policy of the
// Upstream reads whole behind the end of it, and until then another candidate can answer
// (docs/architecture/06-ai-llm-gateway.md "Streaming"), whether that Policy fails closed or
// open on what it could not read. Its answer goes through the Policies as the first one.
func TestUpstreamPoliciesReadAnAnswerThatFails(t *testing.T) {
	two := []string{"one ", "two"}
	fault := func(f mockai.Fault) mockai.Answer {
		f.At = mockai.AfterPiece(1)
		return mockai.Answer{Text: two, Fault: &f}
	}
	cut, reported := fault(mockai.Fault{Kind: mockai.Cut}), fault(mockai.Fault{Kind: mockai.Report, Failure: mockai.Broken})
	large := mockai.Answer{Text: slices.Repeat([]string{strings.Repeat("a", 60<<10)}, 20)}
	most := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(1 << 20))})
	for _, tc := range []struct {
		name string
		// dialect is that of the providers, "" for openai.
		dialect        v1alpha1.AIDialect
		native, stream bool
		// responses says that it is about that API of the façade alone.
		responses bool
		options   Options
		spec      v1alpha1.AIModelSpec
		acme      mockai.Answer
		settled   string
		// falls says that another candidate can answer, and ends that it is the Node that
		// ends the answer for it.
		falls, ends bool
		code        string
	}{
		{name: "a stream that breaks off", stream: true, acme: cut, settled: "interrupted", falls: true, code: "RZ-AI-005"},
		{name: "a native stream that breaks off", native: true, stream: true, acme: cut, settled: "interrupted", falls: true, code: "RZ-AI-005"},
		{name: "a stream that reports an error", stream: true, acme: reported, settled: "interrupted", falls: true, code: "RZ-AI-005"},
		{name: "a stream over its cap", stream: true, spec: capped(), acme: mockai.Answer{Text: words(50)}, settled: "interrupted", code: "RZ-AI-008"},
		{name: "a stream that is too large", stream: true, acme: large, settled: "oversized", code: "RZ-AI-013"},
		{name: "a translated stream that breaks off", dialect: v1alpha1.AIDialectAnthropic, stream: true, spec: capped(), acme: cut, settled: "interrupted", falls: true, code: "RZ-AI-005"},
		{
			name: "a translated stream whose last event is too long", dialect: v1alpha1.AIDialectAnthropic, stream: true, responses: true, spec: most,
			acme: mockai.Answer{Text: slices.Repeat([]string{strings.Repeat("a", 1<<10)}, 70)}, settled: "interrupted", falls: true, ends: true, code: "RZ-RT-013",
		},
		{name: "a native document that breaks off", native: true, options: Options{HoldDocuments: true}, acme: mockai.Answer{Text: two, Fault: &mockai.Fault{At: mockai.BeforeUsage(), Kind: mockai.Cut}}, settled: "interrupted", falls: true, code: "RZ-AI-005"},
		{name: "a native document that is too large", native: true, options: Options{HoldDocuments: true}, acme: large, settled: "oversized", code: "RZ-AI-013"},
	} {
		d := cmp.Or(tc.dialect, v1alpha1.AIDialectOpenAI)
		for i, second := range []bool{false, true, false, true} {
			api := facades()[i/2]
			if tc.native && api.name != "chat" || tc.responses && api.name != "responses" {
				continue
			}
			for _, mode := range []v1alpha1.FailureMode{v1alpha1.FailureModeClosed, v1alpha1.FailureModeOpen} {
				t.Run(fmt.Sprintf("%s, %s, a second candidate: %v, failing %s", tc.name, api.name, second, mode), func(t *testing.T) {
					g := newRig(t)
					g.provider("acme", d)
					g.enqueue("acme", tc.acme)
					names := []string{"acme"}
					if second {
						g.provider("second", d)
						names = append(names, "second")
					}
					q := setup{options: tc.options, models: []*modelcall.Model{g.model("chat", tc.spec, names...)}}
					if tc.native {
						q.native = v1alpha1.AIDialectOpenAI
					}
					whole := 0
					h := &hooks{body: func(leg *filter.Leg) *filter.Response {
						b, err := io.ReadAll(leg.Response.Body)
						switch {
						case err == nil:
							whole++
							leg.Response.Body = io.NopCloser(bytes.NewReader(b))
							return nil
						case mode == v1alpha1.FailureModeClosed:
							return refusing()
						default:
							return nil
						}
					}}
					send := api.ask(tc.stream, "")
					send.hooks = h
					s := g.send(g.route(q), send)
					want := []string{"acme " + tc.settled}
					if tc.ends && second {
						want = []string{"acme abandoned"}
					}
					if tc.falls && second {
						want = append(want, "second reported")
						if s.status() != http.StatusOK || s.code() != "" || whole != 1 || api.read(t, s.got.String(), tc.stream).text != hello {
							t.Errorf("answered %d %s after the Policy read %d whole answers: %s, want the answer of the second candidate", s.status(), s.code(), whole, s.got.String())
						}
					} else if s.status() != http.StatusBadGateway || s.code() != tc.code {
						t.Errorf("answered %d %s, want 502 %s", s.status(), s.code(), tc.code)
					}
					if got := s.attempts(); !slices.Equal(got, want) {
						t.Errorf("the attempts are %v, want %v", got, want)
					}
					if h.ended != h.begun {
						t.Errorf("%d legs began and %d ended", h.begun, h.ended)
					}
				})
			}
		}
	}
}

// TestUpstreamPoliciesAnswerUnread: what a Policy of the Upstream puts in the place of an
// answer goes to the client, also where it has not read that, which has not failed then.
func TestUpstreamPoliciesAnswerUnread(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed %v", stream), func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", mockai.Answer{Text: words(2 << 10)})
			own, want := `{"object":"chat.completion"}`, "acme interrupted"
			if stream {
				own = "data: " + `{"object":"chat.completion.chunk"}` + "\n\ndata: [DONE]\n\n"
			}
			h := &hooks{body: func(leg *filter.Leg) *filter.Response {
				leg.Response.Body = io.NopCloser(strings.NewReader(own))
				return nil
			}}
			r := g.route(setup{native: v1alpha1.AIDialectOpenAI, models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme", "second")}})
			s := g.send(r, request{body: chat(fmt.Sprintf(`"stream":%v`, stream)), hooks: h})
			if s.status() != http.StatusOK || s.code() != "" || s.got.String() != own {
				t.Errorf("answered %d %s: the client reads %q, want %q", s.status(), s.code(), s.got.String(), own)
			}
			if got := s.attempts(); !slices.Equal(got, []string{want}) || h.begun != 1 || h.ended != 1 {
				t.Errorf("the attempts are %v in %d legs, of which %d ended, want %s in one", got, h.begun, h.ended, want)
			}
		})
	}
}

// TestUpstreamPoliciesReadEvents: an onChunk Policy of the Upstream gets the events of
// a stream, whoever holds it, and its leg ends with the stream and once.
func TestUpstreamPoliciesReadEvents(t *testing.T) {
	for _, o := range streams() {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, held %v", o.name, held), func(t *testing.T) {
				g := newRig(t)
				r := g.native(o, Options{HoldStreams: held, HoldDocuments: held})
				from, to := g.recorded(o)
				g.enqueue("acme", mockai.Answer{Raw: &mockai.Raw{Writes: pieces(from, 100)}})
				var read bytes.Buffer
				h := &hooks{chunk: func(c filter.Chunk) { read.Write(c.Data()) }}
				q := o.q
				q.hooks = h
				s := g.open(r, q)
				if s.u == nil || s.u.Source == nil || s.u.Leg == nil || s.u.Held != held || h.ended != 0 {
					t.Fatalf("answered %d %s, %+v, want an open leg", s.status(), s.code(), s.u)
				}
				s.rest()
				if !bytes.Equal(s.got.Bytes(), to) || s.code() != "" {
					t.Errorf("ended with %q: the client reads\n%q, want\n%q", s.code(), s.got.Bytes(), to)
				}
				// The end of a JSON array is no event.
				if got := read.Bytes(); !bytes.HasPrefix(to, got) || len(got) < len(to)*9/10 {
					t.Errorf("the Policy reads\n%q, want\n%q", got, to)
				}
				if h.begun != 1 || h.ended != 1 {
					t.Errorf("%d legs began and %d ended, want one", h.begun, h.ended)
				}
			})
		}
	}
}

// TestOneLegForAllCandidates: whatever becomes of a request, the Policies of the
// Upstream see one leg, over all candidates and their retries, which ends once
// (docs/architecture/03-data-plane.md "Phases").
func TestOneLegForAllCandidates(t *testing.T) {
	broken, refused := mockai.Answer{Failure: mockai.Broken}, declined()
	for _, tc := range []struct {
		name         string
		acme, second []mockai.Answer
		body         string
		legs         int
		code         string
	}{
		{"an answer", nil, nil, chat(""), 1, ""},
		{"an answer after a fallback", []mockai.Answer{broken, broken}, nil, chat(""), 3, ""},
		{"no answer", []mockai.Answer{broken, broken}, []mockai.Answer{broken, broken}, chat(""), 4, "RZ-AI-005"},
		{"a refusal of both", []mockai.Answer{refused}, []mockai.Answer{refused}, chat(""), 2, ""},
		{"an invalid request", []mockai.Answer{{Failure: mockai.Invalid}}, nil, chat(""), 1, "RZ-AI-011"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", tc.acme...)
			g.enqueue("second", tc.second...)
			spec := capped()
			spec.ContentPolicyFallback = ptr(true)
			h := &hooks{}
			s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}, retryOn: anyFailure}), request{body: tc.body, hooks: h})
			if s.code() != tc.code || len(h.legs) != tc.legs || h.begun != 1 || h.ended != 1 {
				t.Errorf("ended with %q after %d request Phases in %d legs that ended %d times, want %q after %d in one", s.code(), len(h.legs), h.begun, h.ended, tc.code, tc.legs)
			}
			for i, leg := range h.legs {
				if leg.Attempt != i+1 {
					t.Errorf("the Phase %d is that of the attempt %d", i+1, leg.Attempt)
				}
			}
		})
	}
}

// TestUpstreamPoliciesOfARefusal: a refusal for the content policy that the client gets
// in the end, since no other candidate answers, goes through the Phases of the Upstream
// like any answer, for the attempt that it is of.
func TestUpstreamPoliciesOfARefusal(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name  string
			hooks func(t *testing.T, read *[]int) *hooks
			code  string
			want  string
		}{
			{"a Policy reads it", func(t *testing.T, read *[]int) *hooks {
				return &hooks{body: func(leg *filter.Leg) *filter.Response {
					*read = append(*read, leg.Attempt)
					rewrite(t, leg.Response, func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("content_filter"), []byte("stop")) })
					return nil
				}}
			}, "", `"stop"`},
			{"a Policy answers", func(_ *testing.T, read *[]int) *hooks {
				return &hooks{body: func(leg *filter.Leg) *filter.Response {
					*read = append(*read, leg.Attempt)
					return refusing()
				}}
			}, "RZ-RT-012", "RZ-RT-012"},
			{"a Policy reads its events", func(_ *testing.T, read *[]int) *hooks {
				return &hooks{
					body:  func(leg *filter.Leg) *filter.Response { *read = append(*read, leg.Attempt); return nil },
					chunk: func(filter.Chunk) {},
				}
			}, "", `"content_filter"`},
		} {
			t.Run(fmt.Sprintf("%s, streamed %v", tc.name, stream), func(t *testing.T) {
				// The first delta of Chat Completions, which has the role, commits a stream.
				g := newRig(t)
				g.provider("acme", v1alpha1.AIDialectAnthropic)
				g.provider("second", v1alpha1.AIDialectOpenAI)
				g.enqueue("acme", declined())
				g.enqueue("second", mockai.Answer{Failure: mockai.RateLimited})
				spec := capped()
				spec.ContentPolicyFallback = ptr(true)
				var read []int
				h := tc.hooks(t, &read)
				s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}}), request{body: chat(fmt.Sprintf(`"stream":%v`, stream)), hooks: h})
				if s.code() != tc.code || !strings.Contains(s.got.String(), tc.want) || !slices.Equal(read, []int{1}) {
					t.Errorf("ended with %q after the body Phases of %v: %s, want %s after that of the first attempt", s.code(), read, s.got.String(), tc.want)
				}
				if h.begun != 1 || h.ended != 1 || s.u.Attempts != 2 {
					t.Errorf("%d legs began and %d ended after %d attempts, want one after 2", h.begun, h.ended, s.u.Attempts)
				}
				if got := s.attempts(); !slices.Equal(got, []string{"acme reported", "second failed"}) {
					t.Errorf("the attempts are %v", got)
				}
			})
		}
	}
}

// TestARefusalBehindAnAnswerThatFails: a refusal that the client gets since the answer of
// the next candidate has failed behind its first content goes through the Phases of the
// Upstream too, whose Policies have had a leg for that answer.
func TestARefusalBehindAnAnswerThatFails(t *testing.T) {
	for name, hold := range map[string]bool{"a Policy of the Upstream reads it": false, "the Node holds it": true} {
		t.Run(name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectAnthropic)
			g.provider("second", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", declined())
			g.enqueue("second", mockai.Answer{Text: []string{"one ", "two"}, Fault: &mockai.Fault{At: mockai.AfterPiece(1), Kind: mockai.Cut}})
			spec := capped()
			spec.ContentPolicyFallback = ptr(true)
			var read []int
			h := &hooks{body: func(leg *filter.Leg) *filter.Response {
				read = append(read, leg.Attempt)
				if hold && leg.Attempt == 2 {
					return nil
				}
				b, err := io.ReadAll(leg.Response.Body)
				if err != nil {
					return refusing()
				}
				leg.Response.Body = io.NopCloser(bytes.NewReader(bytes.ReplaceAll(b, []byte("content_filter"), []byte("stop"))))
				return nil
			}}
			s := g.send(g.route(setup{options: Options{HoldStreams: hold}, models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}}), request{body: chat(`"stream":true`), hooks: h})
			if s.status() != http.StatusOK || s.code() != "" || !strings.Contains(s.got.String(), `"stop"`) || strings.Contains(s.got.String(), "content_filter") {
				t.Errorf("answered %d %s: %s, want the refusal as the Policy has left it", s.status(), s.code(), s.got.String())
			}
			if !slices.Equal(read, []int{2, 1}) || h.begun != 2 || h.ended != 2 {
				t.Errorf("the Policies saw the answers %v in %d legs, of which %d ended, want 2 and 1 in a leg each", read, h.begun, h.ended)
			}
			if got := s.attempts(); !slices.Equal(got, []string{"acme reported", "second interrupted"}) {
				t.Errorf("the attempts are %v", got)
			}
		})
	}
}

// TestARefusalThatNobodyGets: a refusal that the Node keeps while it asks the next
// candidate goes with the request, when that ends meanwhile.
func TestARefusalThatNobodyGets(t *testing.T) {
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectOpenAI)
	g.provider("second", v1alpha1.AIDialectOpenAI)
	gate := mockai.NewGate()
	t.Cleanup(gate.Open)
	g.enqueue("acme", declined())
	g.enqueue("second", mockai.Answer{Text: []string{"Hi"}, Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}})
	spec := capped()
	spec.ContentPolicyFallback = ptr(true)
	h := &hooks{}
	leave := make(chan *session, 1)
	wait := g.beside(func(ctx context.Context) error {
		if err := gate.Wait(ctx, 1); err != nil {
			return err
		}
		(<-leave).leave()
		return nil
	})
	s := g.send(g.route(setup{models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}}), request{
		body: chat(""), hooks: h, started: func(s *session) { leave <- s },
	})
	wait()
	if got := s.attempts(); s.err == nil || !slices.Equal(got, []string{"acme reported", "second disconnect"}) || h.ended != 1 {
		t.Errorf("ended with %v after %v in a leg that ended %d times", s.err, got, h.ended)
	}
}

// TestSettledBeforeTheLogPolicies: the onLog Policies, which charge what a request has
// used, find every attempt settled, also where the client has read nothing of its
// answer and nobody has closed the body yet
// (docs/architecture/06-ai-llm-gateway.md "Settlement").
func TestSettledBeforeTheLogPolicies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		native  bool
		stream  bool
		options Options
		hooks   *hooks
		want    string
	}{
		{"a document that passes", true, false, Options{}, nil, "acme interrupted"},
		{"a document that the Node holds", false, false, Options{}, nil, "acme reported"},
		{"a document that a Policy of the Route reads", true, false, Options{HoldDocuments: true}, nil, "acme reported"},
		{"a stream", true, true, Options{}, nil, "acme interrupted"},
		{"a stream of the façade", false, true, Options{}, nil, "acme interrupted"},
		{"a stream that a Policy of the Route reads", false, true, Options{HoldStreams: true}, nil, "acme reported"},
		{"a stream whose events a Policy of the Upstream reads", false, true, Options{}, &hooks{chunk: func(filter.Chunk) {}}, "acme interrupted"},
		{"a stream that both read", false, true, Options{HoldStreams: true}, &hooks{chunk: func(filter.Chunk) {}}, "acme reported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectOpenAI)
			g.enqueue("acme", mockai.Answer{Text: words(2 << 10)})
			q := setup{options: tc.options, models: []*modelcall.Model{g.model("chat", v1alpha1.AIModelSpec{}, "acme")}}
			if tc.native {
				q.native = v1alpha1.AIDialectOpenAI
			}
			s := g.open(g.route(q), request{body: chat(fmt.Sprintf(`"stream":%v`, tc.stream)), hooks: tc.hooks})
			if s.u == nil || s.u.Leg == nil {
				t.Fatalf("answered %d %s (%v), want an answer", s.status(), s.code(), s.err)
			}
			// close reads the records between the end of the leg and that of the body.
			if s.close(); !slices.Equal(s.attempts(), []string{tc.want}) {
				t.Errorf("the onLog Policies read %v, want %s", s.attempts(), tc.want)
			}
			if h := tc.hooks; h != nil && h.ended != 1 {
				t.Errorf("the leg ended %d times", h.ended)
			}
		})
	}
}
