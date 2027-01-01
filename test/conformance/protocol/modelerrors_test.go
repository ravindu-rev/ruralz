// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// responsesAPI names the second API of openai. Every other one has the name of its
// dialect, and the façade is an API of openai.
const responsesAPI = "responses"

// modelRequest is a request for a completion.
type modelRequest struct {
	name string
	// api is what the client speaks, and dialect that of the provider behind it.
	api     string
	dialect v1alpha1.AIDialect
	facade  bool
	request func(model string, header ...[2]string) request
}

// modelRequests returns a request in every API, and one in both APIs of the façade in front of
// every dialect: those whose answer is one document, or with stream those that stream it.
func modelRequests(stream bool) []modelRequest {
	var out []modelRequest
	for _, c := range nativeCalls() {
		if c.op != mockai.Generate || c.stream != stream || !stream && c.asks == "" {
			continue
		}
		api := string(c.dialect)
		if strings.HasSuffix(c.path, "/responses") {
			api = responsesAPI
		}
		out = append(out, modelRequest{name: c.name, api: api, dialect: c.dialect, request: c.request})
	}
	more := ""
	if stream {
		more = `,"stream":true`
	}
	for _, d := range spoken() {
		out = append(out, modelRequest{
			name: "façade in front of " + string(d), api: string(v1alpha1.AIDialectOpenAI), dialect: d, facade: true,
			request: func(model string, header ...[2]string) request { return chatRequest(model, more, header...) },
		}, modelRequest{
			name: "façade of Responses in front of " + string(d), api: responsesAPI, dialect: d, facade: true,
			request: func(model string, header ...[2]string) request { return responsesRequest(model, more, header...) },
		})
	}
	return out
}

// apiWord returns what an API calls an error with the status
// (docs/architecture/06-ai-llm-gateway.md "Error answers").
func apiWord(api string, status int) string {
	statuses := []int{http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}
	openai := []string{"invalid_request_error", "invalid_request_error", "invalid_request_error", "server_error", "service_unavailable_error", "server_error"}
	return map[string][]string{
		string(v1alpha1.AIDialectOpenAI): openai, responsesAPI: openai,
		string(v1alpha1.AIDialectAnthropic): {"invalid_request_error", "permission_error", "not_found_error", "api_error", "overloaded_error", "timeout_error"},
		string(v1alpha1.AIDialectGemini):    {"INVALID_ARGUMENT", "PERMISSION_DENIED", "NOT_FOUND", "UNAVAILABLE", "UNAVAILABLE", "DEADLINE_EXCEEDED"},
		string(v1alpha1.AIDialectBedrock):   {"ValidationException", "AccessDeniedException", "ResourceNotFoundException", "ModelErrorException", "ServiceUnavailableException", "ModelTimeoutException"},
		string(v1alpha1.AIDialectMistral):   {"invalid_request_error", "invalid_request_error", "invalid_request_error", "internal_server_error", "internal_server_error", "internal_server_error"},
		// A client of Ollama reads a sentence.
		string(v1alpha1.AIDialectOllama): make([]string, len(statuses)),
	}[api][slices.Index(statuses, status)]
}

// wantAPIError fails the test unless doc is a problem document with status and code that
// has, in front of its own members, those in which a client of api looks for an error:
// they say the title, the detail and the code, and name the field that the error is about,
// if any. It returns the members of doc.
func wantAPIError(t testing.TB, api string, doc []byte, status int, code, field string) map[string]any {
	t.Helper()
	var p problem
	all := map[string]any{}
	if err := errors.Join(json.Unmarshal(doc, &p), json.Unmarshal(doc, &all)); err != nil {
		t.Fatalf("%v in the error %q", err, doc)
	}
	if p.Status != status || p.Code != code || p.Title == "" || len(p.RequestID) != 32 {
		t.Errorf("problem document %+v, want status %d, code %s, a title and a 32-hex requestId", p, status, code)
	}
	said, word := p.Title, apiWord(api, status)
	if detail, _ := all["detail"].(string); detail != "" {
		said += ": " + detail
	}
	said += " (" + code + ")"
	var param any
	if field != "" {
		param = field
	}
	want := map[string]any{"error": map[string]any{"message": said, "type": word, "param": param, "code": code}}
	switch api {
	case string(v1alpha1.AIDialectAnthropic):
		want["type"], want["request_id"] = "error", p.RequestID
		want["error"] = map[string]any{"type": word, "message": said, "details": map[string]any{"error_code": code}}
	case string(v1alpha1.AIDialectGemini):
		want["error"] = map[string]any{"code": float64(status), "message": said, "status": word}
	case string(v1alpha1.AIDialectBedrock):
		want = map[string]any{"message": said}
	case string(v1alpha1.AIDialectMistral):
		want["object"], want["message"], want["type"], want["param"], want["raw_status_code"] = "error", said, word, param, float64(status)
	case string(v1alpha1.AIDialectOllama):
		want["error"] = said
	}
	for name, value := range want {
		if got, ok := all[name]; !ok || !reflect.DeepEqual(got, value) {
			t.Errorf("a client of %s reads %s: %v, want %v, in %s", api, name, got, value, doc)
		}
	}
	if bytes.Index(doc, []byte(`"title":`)) < bytes.Index(doc, []byte(said)) {
		t.Errorf("the members of the API stand behind those of the problem document in %s", doc)
	}
	return all
}

// modelError is a way in which a request for a completion fails before its answer has
// begun.
type modelError struct {
	name string
	// request asks as the client does, and answer is that of the provider, nil where the
	// Node never asks it.
	request func(header ...[2]string) request
	answer  *mockai.Answer
	status  int
	code    string
	// field is what the error is about, if the Node names it.
	field string
	// back is the Retry-After that the client gets.
	back []string
	// says is how the detail begins.
	says string
}

// modelErrors returns those of c.
func modelErrors(c modelRequest) []modelError {
	ask := func(model string, change func(*request)) func(header ...[2]string) request {
		return func(header ...[2]string) request {
			r := c.request(model, header...)
			change(&r)
			return r
		}
	}
	model, as := string(c.dialect), func(*request) {}
	short := func(r *request) { r.Body = r.Body[:len(r.Body)-1] }
	failing := func(f mockai.Failure) *mockai.Answer { return &mockai.Answer{Failure: f, Header: accountOnly()} }
	// The provider asks for no pause, or the cooldown of its candidate would keep the
	// requests of the next cases from it. The client is to wait for a second at least.
	limited := failing(mockai.RateLimited)
	limited.Header.Set("Retry-After", "0")
	page := &mockai.Answer{Raw: &mockai.Raw{Writes: [][]byte{[]byte("<html>Sign in</html>")}}, Header: http.Header{"Content-Type": {"text/html"}}}
	out := []modelError{
		{"a model that nobody serves", ask("nobody", as), nil, http.StatusNotFound, "RZ-AI-001", "model", nil, ""},
		{"a body cut short", ask(model, short), nil, http.StatusBadRequest, "RZ-AI-002", "", nil, ""},
		{"a prompt over the limit", ask(model+"-short", as), nil, http.StatusBadRequest, "RZ-AI-003", "", nil, ""},
		{"a provider at its rate limit", ask(model, as), limited, http.StatusServiceUnavailable, "RZ-AI-005", "", []string{"1"}, ""},
		{"a provider that fails", ask(model, as), failing(mockai.Broken), http.StatusBadGateway, "RZ-AI-005", "", nil, ""},
		{"a page in place of an answer", ask(model, as), page, http.StatusBadGateway, "RZ-AI-005", "", nil, ""},
		{"a request that the provider refuses", ask(model, as), failing(mockai.Invalid), http.StatusBadRequest, "RZ-AI-011", "", nil, "the provider refuses the request "},
		{"a prompt that is too long for the model", ask(model, as), failing(mockai.ContextExceeded), http.StatusBadRequest, "RZ-AI-011", "", nil, "the prompt is too long: "},
	}
	if c.dialect == v1alpha1.AIDialectOpenAI {
		// The other providers refuse a prompt in an answer, which passes.
		out = append(out, modelError{"a prompt that the provider refuses", ask(model, as), failing(mockai.PolicyRefused), http.StatusBadRequest, "RZ-AI-012", "", nil, "the content policy of the provider refuses the request "})
	}
	if c.facade || c.dialect == v1alpha1.AIDialectOpenAI {
		const id, version = "header.x-amzn-bedrock-guardrailidentifier", "header.x-amzn-bedrock-guardrailversion"
		half := func(r *request) { r.Header = append(r.Header, [2]string{"X-Amzn-Bedrock-GuardrailIdentifier", "gr1"}) }
		out = append(out, modelError{"a guardrail without its version", ask(model, half), nil, http.StatusBadRequest, "RZ-AI-002", version, nil, version + " is missing"})
		if c.dialect != v1alpha1.AIDialectBedrock {
			// Amazon Bedrock runs it, and no provider of another dialect is there.
			guarded := func(r *request) {
				half(r)
				r.Header = append(r.Header, [2]string{"X-Amzn-Bedrock-GuardrailVersion", "1"})
			}
			out = append(out, modelError{"a guardrail that the provider does not run", ask(model, guarded), nil, http.StatusBadRequest, "RZ-AI-002", id, nil, id + " names a guardrail"})
		}
	}
	if c.facade {
		// On the other surface the answer passes without the Node holding it.
		long := &mockai.Answer{Text: []string{strings.Repeat("x", answerLimit)}}
		out = append(out, modelError{"an answer over the limit", ask(model, as), long, http.StatusBadGateway, "RZ-AI-013", "", nil, ""})
	}
	return out
}

// caseModelErrors checks the errors that a request for a completion can end with before its
// answer has begun: the status, the document as a client of the API reads it, and the
// access record. What the Node decides by itself never reaches the provider.
func caseModelErrors(t *testing.T, n *dialectNode) {
	for _, c := range modelRequests(false) {
		for i, e := range modelErrors(c) {
			ps, calls := servedProtos(), 0
			if e.answer != nil {
				// A breaker opens where an Upstream fails too often, so each of its
				// failures comes over one protocol.
				ps, calls = ps[i%len(ps):i%len(ps)+1], 1
			}
			t.Run(c.name+", "+e.name, func(t *testing.T) {
				eachProto(t, ps, func(t *testing.T, p proto) {
					if e.answer != nil {
						n.enqueue(t, c.dialect, mockai.Generate, *e.answer)
					}
					before, trace := n.count(c.dialect), newTraceID(t)
					r := n.do(t, p, e.request([2]string{"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"}))
					wantProblem(t, r, e.status, e.code)
					if detail, _ := wantAPIError(t, c.api, r.Body, e.status, e.code, e.field)["detail"].(string); !strings.HasPrefix(detail, e.says) {
						t.Errorf("the detail is %q, want one that begins with %q", detail, e.says)
					}
					word := ""
					if c.api == string(v1alpha1.AIDialectBedrock) {
						word = apiWord(c.api, e.status)
					}
					if got := r.Header.Get("X-Amzn-Errortype"); got != word {
						t.Errorf("the client gets the exception %q, want %q", got, word)
					}
					for name := range accountOnly() {
						if got := r.Header.Values(name); len(got) > 0 {
							t.Errorf("the client gets %s: %q, which is for the Node alone", name, got)
						}
					}
					if got := r.Header.Values("Retry-After"); !slices.Equal(got, e.back) {
						t.Errorf("Retry-After = %q, want %q", got, e.back)
					}
					if got := n.count(c.dialect) - before; got != calls {
						t.Errorf("the provider has got %d calls, want %d", got, calls)
					}
					if rec := n.record(t, trace); rec["code"] != e.code || rec["status"] != float64(e.status) {
						t.Errorf("access record %v, want %d %s", rec, e.status, e.code)
					}
				})
			})
		}
	}
	t.Run("a field that has no place in front of the provider", func(t *testing.T) {
		r := n.do(t, h2c, chatRequest(string(v1alpha1.AIDialectAnthropic), `,"seed":1`))
		wantProblem(t, r, http.StatusBadRequest, "RZ-AI-002")
		wantAPIError(t, string(v1alpha1.AIDialectOpenAI), r.Body, http.StatusBadRequest, "RZ-AI-002", "seed")
	})
}
