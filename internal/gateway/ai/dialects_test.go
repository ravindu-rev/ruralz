// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestNativeDialects: one native Upstream lists models of several dialects, each with
// the API of its own. A request goes to the model that it names, read as the dialect of
// that one reads it, where that has the operation of its path. One that names no model
// goes to the first that has the operation, and a refusal has the shape of the API that
// was called.
func TestNativeDialects(t *testing.T) {
	g := newRig(t)
	of := map[string]v1alpha1.AIDialect{
		"acme": v1alpha1.AIDialectOpenAI, "mist": v1alpha1.AIDialectMistral, "anth": v1alpha1.AIDialectAnthropic,
		"goog": v1alpha1.AIDialectGemini,
	}
	capped := limits(v1alpha1.AIModelLimits{MaxOutputTokens: ptr(int64(40))})
	var models []*modelcall.Model
	for _, m := range [][2]string{{"claude", "anth"}, {"gpt", "acme"}, {"large", "mist"}, {"flash", "goog"}} {
		g.provider(m[1], of[m[1]])
		models = append(models, g.model(m[0], capped, m[1]))
	}
	r := g.route(setup{native: v1alpha1.AIDialectAnthropic, models: models})

	version := func() http.Header { return http.Header{"Anthropic-Version": {"2023-06-01"}} }
	const messages = `"messages":[{"role":"user","content":"Say hello."}]`
	for _, tc := range []struct {
		name   string
		q      request
		status int
		code   string
		// provider is where the request goes, and sent what is in its body there.
		provider, sent string
		// reads is in what the client gets, and not is not.
		reads, not string
	}{
		{
			name:     "a model of the first dialect",
			q:        request{path: "/v1/messages", header: version(), body: `{"model":"claude",` + messages + `}`},
			provider: "anth", sent: `"max_tokens":40`, status: 200, reads: `"type":"message"`,
		},
		{
			name:     "a model of another API",
			q:        request{body: `{"model":"gpt",` + messages + `}`},
			provider: "acme", sent: `"max_completion_tokens":40`, status: 200, reads: `"chat.completion"`,
		},
		{
			name:     "a model whose dialect has the path of another one",
			q:        request{body: `{"model":"large",` + messages + `,"max_tokens":90}`},
			provider: "mist", sent: `"max_tokens":40`, status: 200, reads: `"chat.completion"`,
		},
		{
			name:     "a model in the path",
			q:        request{path: "/v1beta/models/flash:generateContent", body: `{"contents":[{"parts":[{"text":"Say hello."}]}]}`},
			provider: "goog", sent: `"maxOutputTokens":40`, status: 200, reads: `"candidates"`,
		},
		{
			name:     "the model list goes to the first dialect that has one at the path",
			q:        request{method: http.MethodGet, path: "/v1/models", header: version()},
			provider: "anth", status: 200, reads: `"has_more"`,
		},
		{
			name:     "the model list of another API",
			q:        request{method: http.MethodGet, path: "/v1beta/models"},
			provider: "goog", status: 200, reads: `"models"`,
		},
		{
			name:   "a model that does not have the API",
			q:      request{path: "/v1/messages", body: `{"model":"gpt",` + messages + `}`},
			status: 404, code: "RZ-AI-001", reads: `"type":"not_found_error"`, not: `"param"`,
		},
		{
			name:   "a model in the path that does not have the API",
			q:      request{path: "/v1beta/models/claude:generateContent", body: `{"contents":[{"parts":[{"text":"Say hello."}]}]}`},
			status: 404, code: "RZ-AI-001", reads: `"status":"NOT_FOUND"`,
		},
		{
			name:   "a name that no model has",
			q:      request{body: `{"model":"other",` + messages + `}`},
			status: 404, code: "RZ-AI-001", reads: `"param":"model"`, not: `"raw_status_code"`,
		},
		{
			name:   "a refusal of a request for a model whose dialect has the path of another one",
			q:      request{body: `{"model":"large",` + messages + `,"n":2}`},
			status: 400, code: "RZ-AI-002", reads: `"raw_status_code":400`,
		},
		{
			name:   "a path that no dialect has",
			q:      request{path: "/v1/other", body: `{"model":"gpt"}`},
			status: 400, code: "RZ-AI-002", reads: `"type":"invalid_request_error"`, not: `"param"`,
		},
		{
			name:   "another method than the one dialect with the path has",
			q:      request{method: http.MethodGet, path: "/v1/chat/completions"},
			status: 400, code: "RZ-AI-002", reads: `"param":"method"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := map[string]int{}
			for name, m := range g.mocks {
				before[name] = len(m.Calls())
			}
			s := g.send(r, tc.q)
			if s.status() != tc.status || s.code() != tc.code {
				t.Fatalf("answered %d %s (%v), want %d %s", s.status(), s.code(), s.err, tc.status, tc.code)
			}
			got := s.got.String()
			if !strings.Contains(got, tc.reads) || tc.not != "" && strings.Contains(got, tc.not) {
				t.Errorf("the client reads %s, want %s in it and no %s", got, tc.reads, tc.not)
			}
			for name, m := range g.mocks {
				switch calls := m.Calls()[before[name]:]; {
				case name != tc.provider && len(calls) != 0:
					t.Errorf("the provider %s has got %d calls", name, len(calls))
				case name != tc.provider:
				case len(calls) != 1 || calls[0].Problem != "" || !strings.Contains(string(calls[0].Body), tc.sent):
					t.Errorf("the provider %s has got %+v, want one request with %s", name, calls, tc.sent)
				}
			}
		})
	}

	t.Run("a Policy that names a model of another dialect", func(t *testing.T) {
		// The model of a call is that of the first body, and so is its dialect.
		n := len(g.mocks["mist"].Calls())
		s := g.send(r, request{body: `{"model":"large",` + messages + `}`, forward: func(x *filtertest.Exchange) {
			if err := x.Msg.SetBody(t.Context(), []byte(`{"model":"gpt",`+messages+`,"max_tokens":7}`)); err != nil {
				t.Error(err)
			}
		}})
		if s.status() != 200 {
			t.Fatalf("answered %d %s (%v)", s.status(), s.code(), s.err)
		}
		if b := string(g.call("mist", n).Body); !strings.Contains(b, `"model":"mist-model"`) || !strings.Contains(b, `"max_tokens":7`) {
			t.Errorf("the provider reads %s, want its own model and the cap as its dialect reads it", b)
		}
	})
}
