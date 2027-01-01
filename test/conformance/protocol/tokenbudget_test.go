// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Documents of the rules of a Token Budget on the wire.
const (
	tokenBudgetDoc   = "docs/architecture/06-ai-llm-gateway.md#token-budget"
	errorAnswersDoc  = "docs/architecture/06-ai-llm-gateway.md#error-answers"
	policyWhenAIVars = "docs/architecture/02-configuration-model.md#variables"
)

// apiCall is a call of one API, for a model that has the name of its dialect. One without
// a body is a GET.
type apiCall struct {
	name    string
	dialect v1alpha1.AIDialect
	// facade sends the call to the façade, any other goes to the native surface.
	facade       bool
	target, body string
	header       [][2]string
}

// dialects are those that an AIProvider can have.
func dialects() []v1alpha1.AIDialect {
	return []v1alpha1.AIDialect{
		v1alpha1.AIDialectOpenAI, v1alpha1.AIDialectAnthropic, v1alpha1.AIDialectGemini,
		v1alpha1.AIDialectBedrock, v1alpha1.AIDialectMistral, v1alpha1.AIDialectOllama,
	}
}

// apiCalls returns a call of each API that completes text, on both surfaces, with
// and without a stream, and one for an embedding.
func apiCalls() []apiCall {
	const (
		chat     = "/v1/chat/completions"
		message  = `"messages":[{"role":"user","content":"Say hello."}]`
		blocks   = `{"messages":[{"role":"user","content":[{"text":"Say hello."}]}]}`
		contents = `{"contents":[{"parts":[{"text":"Say hello."}]}]}`
		invoking = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":50,` + message + `}`
	)
	version := [][2]string{{"Anthropic-Version", "2023-06-01"}}
	calls := []apiCall{
		{name: "chat", dialect: v1alpha1.AIDialectOpenAI, target: chat, body: `{"model":"openai",` + message + `}`},
		{name: "chat-stream", dialect: v1alpha1.AIDialectOpenAI, target: chat, body: `{"model":"openai",` + message + streamed + `}`},
		{name: "responses", dialect: v1alpha1.AIDialectOpenAI, target: "/v1/responses", body: `{"model":"openai","input":"Say hello."}`},
		{name: "responses-stream", dialect: v1alpha1.AIDialectOpenAI, target: "/v1/responses", body: `{"model":"openai","input":"Say hello."` + streamed + `}`},
		{name: "embeddings", dialect: v1alpha1.AIDialectOpenAI, target: "/v1/embeddings", body: `{"model":"openai","input":"Say hello."}`},
		{name: "messages", dialect: v1alpha1.AIDialectAnthropic, target: "/v1/messages", header: version, body: `{"model":"anthropic","max_tokens":50,` + message + `}`},
		{
			name: "messages-stream", dialect: v1alpha1.AIDialectAnthropic, target: "/v1/messages", header: version,
			body: `{"model":"anthropic","max_tokens":50,` + message + streamed + `}`,
		},
		{name: "gemini", dialect: v1alpha1.AIDialectGemini, target: "/v1beta/models/gemini:generateContent", body: contents},
		{name: "gemini-array", dialect: v1alpha1.AIDialectGemini, target: "/v1beta/models/gemini:streamGenerateContent", body: contents},
		{name: "gemini-events", dialect: v1alpha1.AIDialectGemini, target: "/v1beta/models/gemini:streamGenerateContent?alt=sse", body: contents},
		{name: "converse", dialect: v1alpha1.AIDialectBedrock, target: "/model/bedrock/converse", body: blocks},
		{name: "converse-stream", dialect: v1alpha1.AIDialectBedrock, target: "/model/bedrock/converse-stream", body: blocks},
		{name: "invoke", dialect: v1alpha1.AIDialectBedrock, target: "/model/bedrock/invoke", body: invoking},
		{name: "invoke-stream", dialect: v1alpha1.AIDialectBedrock, target: "/model/bedrock/invoke-with-response-stream", body: invoking},
		{name: "mistral", dialect: v1alpha1.AIDialectMistral, target: chat, body: `{"model":"mistral",` + message + `}`},
		{name: "mistral-stream", dialect: v1alpha1.AIDialectMistral, target: chat, body: `{"model":"mistral",` + message + streamed + `}`},
		{name: "ollama", dialect: v1alpha1.AIDialectOllama, target: "/api/chat", body: `{"model":"ollama",` + message + `,"stream":false}`},
		{name: "ollama-stream", dialect: v1alpha1.AIDialectOllama, target: "/api/chat", body: `{"model":"ollama",` + message + `}`},
		{name: "facade-embeddings", dialect: v1alpha1.AIDialectMistral, facade: true, target: "/v1/embeddings", body: `{"model":"mistral","input":"Say hello."}`},
	}
	// The façade answers in the words of OpenAI, whatever the dialect behind it.
	for _, d := range dialects() {
		model := `{"model":"` + string(d) + `",`
		for _, call := range []apiCall{
			{name: "facade-" + string(d), target: chat, body: model + message},
			{name: "facade-responses-" + string(d), target: "/v1/responses", body: model + `"input":"Say hello."`},
		} {
			call.dialect, call.facade = d, true
			stream := call
			call.body += `}`
			stream.name, stream.body = stream.name+"-stream", stream.body+streamed+`}`
			calls = append(calls, call, stream)
		}
	}
	return calls
}

// apiErrors are the words of an API for the statuses that a Token Budget refuses a
// request with, and where they stand.
type apiErrors struct {
	// kind and message are the paths of the word and of the sentence. A kind that
	// starts with a capital is a header field.
	kind, message string
	words         map[int]string
	// more are further members and their values, "CODE" being the RZ code and
	// "REQUEST" the request ID.
	more map[string]string
}

// errorsOf returns how the API of c says an error.
func errorsOf(c apiCall) apiErrors {
	const denied, spent, down = http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable
	openAI := apiErrors{
		kind: "error.type", message: "error.message",
		words: map[int]string{denied: "invalid_request_error", spent: "rate_limit_error", down: "service_unavailable_error"},
		more:  map[string]string{"error.code": "CODE", "error.param": "<nil>"},
	}
	switch {
	case c.facade:
		return openAI
	case c.dialect == v1alpha1.AIDialectAnthropic:
		return apiErrors{
			kind: "error.type", message: "error.message",
			words: map[int]string{denied: "permission_error", spent: "rate_limit_error", down: "overloaded_error"},
			more:  map[string]string{"type": "error", "error.details.error_code": "CODE", "request_id": "REQUEST"},
		}
	case c.dialect == v1alpha1.AIDialectGemini:
		return apiErrors{
			kind: "error.status", message: "error.message",
			words: map[int]string{denied: "PERMISSION_DENIED", spent: "RESOURCE_EXHAUSTED", down: "UNAVAILABLE"},
			more:  map[string]string{"error.code": "STATUS"},
		}
	case c.dialect == v1alpha1.AIDialectBedrock:
		return apiErrors{
			kind: "X-Amzn-Errortype", message: "message",
			words: map[int]string{denied: "AccessDeniedException", spent: "ThrottlingException", down: "ServiceUnavailableException"},
		}
	case c.dialect == v1alpha1.AIDialectMistral:
		return apiErrors{
			kind: "type", message: "message",
			words: map[int]string{denied: "invalid_request_error", spent: "rate_limited", down: "internal_server_error"},
			more:  map[string]string{"object": "error", "code": "CODE", "raw_status_code": "STATUS", "error.code": "CODE"},
		}
	case c.dialect == v1alpha1.AIDialectOllama:
		return apiErrors{message: "error"}
	default:
		return openAI
	}
}

// memberAt returns the member of doc at path, whose names are joined by dots, as text.
func memberAt(doc map[string]any, path string) string {
	name, rest, deeper := strings.Cut(path, ".")
	v, ok := doc[name]
	if !ok {
		return "absent"
	}
	if !deeper {
		return fmt.Sprint(v)
	}
	in, ok := v.(map[string]any)
	if !ok {
		return "no object"
	}
	return memberAt(in, rest)
}

// budgetedNode is a Node with an AIModel of the name of each dialect, behind the
// native surface and, for a request with the header field X-Surface: openai, behind
// the façade. Which of its Policies a request meets says its header field X-Case.
type budgetedNode struct {
	*gateway
	mocks []*mockai.Server
}

// startBudgeted starts a budgetedNode with policies, the specs of its Policies by their
// names, each with a when that asks for X-Case. store is the address of its State Store, ""
// for one in the memory of the Node.
func startBudgeted(t *testing.T, store string, policies [][2]string) *budgetedNode {
	t.Helper()
	node.NeedServed(t, agentTraffic())
	needsTestClock(t)
	top := newTopology(t)
	n := &budgetedNode{gateway: &gateway{top: top}}
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	doc := func(kind, name, spec string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1beta1\nkind: %s\nmetadata:\n  name: %s\nspec:%s\n", kind, name, spec)
	}
	secrets, names, shared := map[string][]byte{}, make([]string, 0, len(dialects())), ""
	if store != "" {
		const file = "/etc/ruralz/state-store-url"
		secrets["file:"+file] = []byte("redis://node:" + top.Canary() + "@" + store)
		shared = `
  stateStore:
    driver: redis
    topology: standalone
    url: {secretRef: {provider: file, name: ` + file + `}}`
	}
	doc("Gateway", "budgeted", `
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080`+shared)
	for _, d := range dialects() {
		name, key := string(d), top.Canary()
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: d, TLS: trusted, Credentials: mockai.Credentials{APIKey: key}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		n.mocks = append(n.mocks, mock)
		file := "/etc/ruralz/ai/" + name + ".key"
		secrets["file:"+file] = []byte(key)
		doc("AIProvider", name, `
  dialect: `+name+`
  baseUrl: `+mock.URL()+`
  credentials:
    apiKey: {secretRef: {provider: file, name: `+file+`}}`)
		model := name + "-model"
		if d == v1alpha1.AIDialectBedrock {
			// InvokeModel takes the models of Anthropic alone.
			model = "anthropic.claude-model"
		}
		doc("AIModel", name, `
  strategy: fallback
  candidates:
    - {name: only, provider: `+name+`, model: `+model+`}
  limits: {maxOutputTokens: 100}`)
		names = append(names, "{name: "+name+"}")
	}
	// A Bundle needs a Consumer with the quota that a Policy names.
	doc("Consumer", "someone", `
  credentials:
    apiKeys: [{name: primary, hash: "`+apiKeyHash(top.Canary())+`"}]
  quotas:
    - {name: tokens, unit: tokens, limit: 1000, window: 1h}`)
	var chain strings.Builder
	for _, p := range policies {
		doc("Policy", p[0], p[1])
		chain.WriteString("\n    - name: " + p[0])
	}
	for surface, match := range map[string]string{"native": "", "openai": "\n    headers: [{name: x-surface, exact: openai}]"} {
		doc("Upstream", surface, "\n  protocol: ai\n  ai:\n    surface: "+surface+"\n    models: ["+strings.Join(names, ", ")+"]")
		doc("Route", surface, "\n  match:\n    path: {prefix: /}"+match+"\n  upstreams:\n    - name: "+surface+"\n  policies:"+chain.String())
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: []byte(b.String()), Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	n.node, n.tls = nodes[0], top.ClientTLS()
	return n
}

// send sends c with the header field X-Case.
func (n *budgetedNode) send(t testing.TB, c apiCall, name string) *response {
	t.Helper()
	header := append([][2]string{{"Content-Type", "application/json"}, {"X-Case", name}}, c.header...)
	if c.facade {
		header = append(header, [2]string{"X-Surface", "openai"})
	}
	method := http.MethodPost
	if c.body == "" {
		method = http.MethodGet
	}
	return n.do(t, h1, request{Method: method, Target: c.target, Header: header, Body: []byte(c.body)})
}

// calls returns how many calls the providers got so far.
func (n *budgetedNode) calls() int {
	all := 0
	for _, m := range n.mocks {
		all += len(m.Calls())
	}
	return all
}

// TestTokenBudgetRefusals checks what a Token Budget that refuses a request tells the
// client, in each API and on both surfaces, for a stream as for a document: a problem
// document with the words of that API in front. No provider hears of the request, and
// the same request without the Policy is served.
func TestTokenBudgetRefusals(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s, %s", tokenBudgetDoc, errorAnswersDoc)
	refusals := []struct {
		// name is that of the Policy.
		name, config, result string
		status               int
		code                 string
	}{
		{"denied", "{limits: [{tokens: 1, window: 1h}]}", "denied", http.StatusTooManyRequests, "RZ-AI-006"},
		{"no-quota", "{consumerQuota: tokens}", "no_quota", http.StatusForbidden, "RZ-AI-007"},
		{
			"undecided", `{key: 'request.headers["x-missing"]', limits: [{tokens: 1, window: 1h}]}`, "fail_closed",
			http.StatusServiceUnavailable, "RZ-AI-014",
		},
	}
	policies := make([][2]string, len(refusals))
	for i, r := range refusals {
		policies[i] = [2]string{r.name, `
  type: ai.token-budget
  when: 'request.headers["x-case"] == "` + r.name + `"'
  config: ` + r.config}
	}
	n := startBudgeted(t, "", policies)
	for _, c := range apiCalls() {
		t.Run(c.name, func(t *testing.T) {
			before := n.calls()
			for _, r := range refusals {
				got := n.send(t, c, r.name)
				wantProblem(t, got, r.status, r.code)
				wantWords(t, c, got, r.code)
				if after := got.Header.Get("Retry-After"); (after != "") != (r.status == http.StatusTooManyRequests) {
					t.Errorf("%s: retry-after is %q", r.name, after)
				}
			}
			if got := n.calls() - before; got != 0 {
				t.Errorf("the providers got %d calls for refused requests, want none", got)
			}
			if got := n.send(t, c, "none"); got.Status != http.StatusOK || n.calls()-before != 1 {
				t.Errorf("without a budget the client gets %v and the provider %d calls, want 200 after 1", got, n.calls()-before)
			}
		})
	}
	metrics := n.metrics(guard(t, exchangeGuard), t)
	for _, r := range refusals {
		one, all := promtext.L("policy", r.name, "result", r.result), promtext.L("policy", r.name)
		want := float64(len(apiCalls()))
		if a, b := metrics.Sum("ruralz_ai_budget_decisions_total", one), metrics.Sum("ruralz_ai_budget_decisions_total", all); a != want || b != want {
			t.Errorf("%s decided %v of %v times as %s, want %v", r.name, a, b, r.result, want)
		}
	}
}

// deadStore returns the address of a State Store that is down: it ends each connection
// before it has said a word.
func deadStore(t *testing.T) string {
	t.Helper()
	ln, done := listenTCP(t), make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return ln.Addr().String()
}

// TestTokenBudgetModelList checks that a Token Budget has no part in a request for the
// model list, on either surface: the client gets the list while the State Store is down,
// without the quota and where the key of a budget fails. A completion is refused then, and
// only that counts as decided. A Rate Limit of the Route that fails closed refuses both.
func TestTokenBudgetModelList(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", tokenBudgetDoc)
	const budget, storeDown = "ai.token-budget", "RZ-STS-"
	cases := []struct {
		// name is that of the Policy. It refuses a request with status and a code that
		// starts with code.
		name, kind, config string
		status             int
		code               string
	}{
		{"store-down", budget, "{limits: [{tokens: 100000, window: 1h}]}", http.StatusServiceUnavailable, storeDown},
		{"no-quota", budget, "{consumerQuota: tokens}", http.StatusForbidden, "RZ-AI-007"},
		{
			"undecided", budget, `{key: 'request.headers["x-missing"]', limits: [{tokens: 100000, window: 1h}]}`,
			http.StatusServiceUnavailable, "RZ-AI-014",
		},
		{"rate", "ratelimit", "{key: source.ip, limits: [{requests: 1000, window: 1s}]}", http.StatusServiceUnavailable, storeDown},
	}
	policies := make([][2]string, len(cases))
	for i, c := range cases {
		policies[i] = [2]string{c.name, `
  type: ` + c.kind + `
  failureMode: closed
  when: 'request.headers["x-case"] == "` + c.name + `"'
  config: ` + c.config}
	}
	n := startBudgeted(t, deadStore(t), policies)

	version := [][2]string{{"Anthropic-Version", "2023-06-01"}}
	const message = `{"model":"anthropic","max_tokens":50,"messages":[{"role":"user","content":"Say hello."}]}`
	completions := []apiCall{
		{name: "messages", target: "/v1/messages", header: version, body: message},
		{name: "facade", facade: true, target: "/v1/chat/completions", body: message},
	}
	lists := []struct {
		apiCall
		// holds is a name in the list, and calls how many calls of a provider it takes:
		// that of the façade is the Node's own.
		holds string
		calls int
	}{
		{apiCall{name: "models of anthropic", target: "/v1/models", header: version}, "mock-model", 1},
		{apiCall{name: "models of gemini", target: "/v1beta/models"}, "mock-model", 1},
		{apiCall{name: "models of ollama", target: "/api/tags"}, "mock-model", 1},
		{apiCall{name: "models of the façade", facade: true, target: "/v1/models"}, `"id":"bedrock"`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			refused := func(call apiCall) {
				before, r := n.calls(), n.send(t, call, c.name)
				var doc problem
				if err := json.Unmarshal(r.Body, &doc); err != nil || !r.isProblem() || r.Status != c.status || !strings.HasPrefix(doc.Code, c.code) {
					t.Errorf("%s: response %v with %q, want a %d with a code %s", call.name, r, r.Body, c.status, c.code)
				}
				if got := n.calls() - before; got != 0 {
					t.Errorf("%s: a provider got %d calls for a refused request", call.name, got)
				}
			}
			for _, call := range completions {
				refused(call)
			}
			for _, list := range lists {
				if c.kind != budget {
					refused(list.apiCall)
					continue
				}
				before, r := n.calls(), n.send(t, list.apiCall, c.name)
				if got := n.calls() - before; r.Status != http.StatusOK || !strings.Contains(string(r.Body), list.holds) || got != list.calls {
					t.Errorf("%s: response %v with %q after %d calls, want 200 with %s after %d", list.name, r, r.Body, got, list.holds, list.calls)
				}
			}
		})
	}
	metrics := n.metrics(guard(t, exchangeGuard), t)
	for _, c := range cases {
		if got := metrics.Sum("ruralz_ai_budget_decisions_total", promtext.L("policy", c.name)); c.kind == budget && got != float64(len(completions)) {
			t.Errorf("%s has decided %v times, want once for each of the %d completions", c.name, got, len(completions))
		}
	}
}

// wantWords fails t unless the problem document r with code says its error where a
// client of the API of c looks for it.
func wantWords(t *testing.T, c apiCall, r *response, code string) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(r.Body, &doc); err != nil {
		t.Fatalf("%q: %v", r.Body, err)
	}
	in := errorsOf(c)
	said := memberAt(doc, in.message)
	if !strings.HasPrefix(said, memberAt(doc, "title")) || !strings.HasSuffix(said, " ("+code+")") {
		t.Errorf("the member %s is %q, want the title and the code %s", in.message, said, code)
	}
	switch {
	case in.kind == "":
	case in.kind[0] >= 'A' && in.kind[0] <= 'Z':
		if got := r.Header.Get(in.kind); got != in.words[r.Status] {
			t.Errorf("the header field %s of a %d is %q, want %q", in.kind, r.Status, got, in.words[r.Status])
		}
	default:
		if got := memberAt(doc, in.kind); got != in.words[r.Status] {
			t.Errorf("the member %s of a %d is %q, want %q", in.kind, r.Status, got, in.words[r.Status])
		}
	}
	for path, want := range in.more {
		want = strings.NewReplacer("CODE", code, "STATUS", fmt.Sprint(r.Status), "REQUEST", memberAt(doc, "requestId")).Replace(want)
		if got := memberAt(doc, path); got != want {
			t.Errorf("the member %s is %q, want %q", path, got, want)
		}
	}
}

// TestTokenBudgetWhen checks each member of ai in the when of a Policy: a Token
// Budget that has nothing left refuses the requests that its when names, and leaves
// the others alone.
func TestTokenBudgetWhen(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", policyWhenAIVars)
	body := func(model, content, more string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"` + content + `"}]` + more + `}`
	}
	const short = "Say hello."
	cases := []struct {
		name, when string
		// meets is a body for which when is true, and misses one for which it is not.
		meets, misses string
	}{
		{"model", `ai.model == "gemini"`, body("gemini", short, ""), body("openai", short, "")},
		{"stream", `ai.stream`, body("openai", short, streamed), body("openai", short, "")},
		{"estimate", `ai.estimatedInputTokens > 100`, body("openai", strings.Repeat("hello ", 200), ""), body("openai", short, "")},
		// The output cap of a request is at most that of its model, 100.
		{"output", `ai.maxOutputTokens > 60`, body("openai", short, ""), body("openai", short, `,"max_completion_tokens":60`)},
		{"lowered-output", `ai.maxOutputTokens == 100`, body("openai", short, `,"max_completion_tokens":500`), body("openai", short, `,"max_completion_tokens":99`)},
	}
	policies := make([][2]string, len(cases))
	for i, c := range cases {
		policies[i] = [2]string{c.name, `
  type: ai.token-budget
  when: 'request.headers["x-case"] == "` + c.name + `" && ` + c.when + `'
  config:
    limits: [{tokens: 1, window: 1h}]`}
	}
	n := startBudgeted(t, "", policies)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			call := apiCall{facade: true, target: "/v1/chat/completions", body: c.meets}
			wantProblem(t, n.send(t, call, c.name), http.StatusTooManyRequests, "RZ-AI-006")
			call.body = c.misses
			if r := n.send(t, call, c.name); r.Status != http.StatusOK {
				t.Errorf("response %v, want 200 for a request that the Policy does not name", r)
			}
		})
	}
}
