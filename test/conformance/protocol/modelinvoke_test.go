// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/testkit/awssig"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// The AIProviders of a Node that serves InvokeModel: two accounts of bedrock, which take the
// two kinds of a credential.
const (
	bySignature = "by-signature"
	byKey       = "by-key"
)

// spendingHost is the host of the Route with a Token Budget, which counts by X-Case.
const spendingHost = "spending" + modelsHost

// invokeNode is a Node with the native API of bedrock for the AIModels of the cases. The
// candidate first of each is one of the account by-signature, and second one of by-key.
type invokeNode struct {
	*gateway
	accounts map[string]*mockai.Server
}

// invokedModel is an AIModel of the cases.
type invokedModel struct {
	name string
	// more are further lines of its spec.
	more string
	// models are what the accounts call the candidates, those of a Claude model where
	// they are "".
	models [2]string
	// answer is that of the first candidate. The zero value, like every answer of the second
	// one, is a text that ends with the name of the candidate and a full stop.
	answer mockai.Answer
}

// at returns the model that the candidate i asks its account for. A Claude model goes by its
// name, and by the ARN of a profile of the account, which does not say what it stands for.
func (m invokedModel) at(i int) string {
	return cmp.Or(m.models[i], []string{
		"eu.anthropic.claude-" + m.name + "-v1:0", "arn:aws:bedrock:eu-central-1:111122223333:application-inference-profile/" + m.name,
	}[i])
}

// invokeFailure is a way in which the first candidate fails before the content of its
// answer has begun. It has an AIModel of its own.
type invokeFailure struct {
	invokedModel
	stream bool
	// class is the error class of the Provider Fallback.
	class string
}

// invokeFailures returns the failures of the cases.
func invokeFailures(t testing.TB) []invokeFailure {
	t.Helper()
	// An error can also come as an event of Anthropic in a chunk.
	inChunk := eventstream.Message{Payload: []byte(`{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)) + `"}`)}
	for _, h := range [][2]string{{":event-type", "chunk"}, {":content-type", "application/json"}, {":message-type", "event"}} {
		var err error
		if inChunk.HeaderBlock, err = eventstream.AppendHeader(inChunk.HeaderBlock, h[0], h[1]); err != nil {
			t.Fatal(err)
		}
	}
	frame, err := eventstream.Append(nil, inChunk)
	if err != nil {
		t.Fatal(err)
	}
	return []invokeFailure{
		{invokedModel{name: "rate-limit", answer: failing(mockai.RateLimited)}, false, "rate_limit"},
		{invokedModel{name: "no-capacity", answer: failing(mockai.Overloaded)}, true, "server_error"},
		{invokedModel{name: "no-permission", answer: failing(mockai.Forbidden)}, false, "credential"},
		{invokedModel{name: "unknown-model", answer: failing(mockai.UnknownModel)}, true, "unknown_model"},
		{invokedModel{name: "too-long", answer: failing(mockai.ContextExceeded)}, false, "context_window"},
		{invokedModel{name: "exception", answer: broken(mockai.BeforeContent(), mockai.Report, mockai.Overloaded)}, true, "pre_content"},
		{invokedModel{name: "error-in-a-chunk", answer: mockai.Answer{Raw: &mockai.Raw{Writes: [][]byte{frame}}}}, true, "pre_content"},
		{invokedModel{name: "cut", answer: broken(mockai.BeforeContent(), mockai.Cut, "")}, true, "pre_content"},
		{invokedModel{name: "refusal", more: "\n  contentPolicyFallback: true", answer: mockai.Answer{Stop: mockai.StopRefused}}, false, "content_policy"},
		{invokedModel{name: "refusal-in-a-stream", more: "\n  contentPolicyFallback: true", answer: mockai.Answer{Stop: mockai.StopRefused}}, true, "content_policy"},
	}
}

// The other AIModels of the cases.
var (
	// servedModel answers from its first candidate, and spentModel says what it has used.
	servedModel = invokedModel{name: "served"}
	spentModel  = invokedModel{name: "spent", answer: mockai.Answer{
		Text: []string{"The answer of the ", "first."}, Usage: &ai.Usage{Input: 1000, CacheRead: 2000, CacheWrite: 3000, ExtendedCacheWrite: 4000, Output: 20},
	}}
	// guardedModel is stopped by the guardrail of the request.
	guardedModel = invokedModel{name: "guarded", more: "\n  contentPolicyFallback: true", answer: mockai.Answer{
		Text: []string{"The guardrail says no."}, Stop: mockai.StopGuardrail,
	}}
	// mixedModel has a Claude model behind another one, and foreignModel has none.
	mixedModel   = invokedModel{name: "mixed", models: [2]string{"amazon.nova-pro-v1:0", ""}}
	foreignModel = invokedModel{name: "foreign", models: [2]string{"amazon.nova-lite-v1:0", "meta.llama3-70b-instruct-v1:0"}}
)

// startInvoke starts the Node of the cases.
func startInvoke(t *testing.T) *invokeNode {
	t.Helper()
	node.NeedServed(t, agentTraffic())
	top := newTopology(t)
	n := &invokeNode{gateway: &gateway{top: top}, accounts: map[string]*mockai.Server{}}
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	doc := func(kind, name, spec string) { b.WriteString(document(kind, name, spec)) }
	doc("Gateway", "invoke", `
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080`)
	models := []invokedModel{servedModel, spentModel, guardedModel, mixedModel, foreignModel}
	for _, f := range invokeFailures(t) {
		models = append(models, f.invokedModel)
	}
	secrets := map[string][]byte{}
	secret := func(name string) (value, ref string) {
		value = top.Canary()
		secrets["file:/etc/ruralz/ai/"+name] = []byte(value)
		return value, "{secretRef: {provider: file, name: /etc/ruralz/ai/" + name + "}}"
	}
	signing, signingRef := secret("signing.key")
	key, keyRef := secret("api.key")
	for name, account := range map[string]struct {
		credentials mockai.Credentials
		spec        string
	}{
		bySignature: {
			mockai.Credentials{AWS: awssig.Keys{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: signing}, Region: "eu-central-1"}, `
  credentials:
    sigv4: {region: eu-central-1, source: static, accessKeyId: AKIDEXAMPLE, secretAccessKey: ` + signingRef + `}
  pricing:
    currency: USD
    version: "2027-01"
    models:
      - {model: "` + spentModel.at(0) + `", inputPerMillionTokens: "1", outputPerMillionTokens: "10", cachedInputPerMillionTokens: "0.1",
         cacheWriteInputPerMillionTokens: "1.25", extendedCacheWriteInputPerMillionTokens: "2"}`,
		},
		byKey: {mockai.Credentials{APIKey: key}, "\n  credentials:\n    apiKey: " + keyRef},
	} {
		mock, err := mockai.Start(t.Context(), mockai.Config{Dialect: v1alpha1.AIDialectBedrock, TLS: trusted, Credentials: account.credentials})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		n.accounts[name] = mock
		doc("AIProvider", name, "\n  dialect: bedrock\n  baseUrl: "+mock.URL()+account.spec)
	}
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = "{name: " + m.name + "}"
		doc("AIModel", m.name, "\n  strategy: fallback\n  limits: {maxOutputTokens: "+nodeCap+"}"+m.more+fmt.Sprintf(`
  candidates:
    - {name: first, provider: %s, model: %q}
    - {name: second, provider: %s, model: %q}`, bySignature, m.at(0), byKey, m.at(1)))
		for i, name := range []string{bySignature, byKey} {
			a := mockai.Answer{Text: []string{"The answer of the ", ordinals()[i] + "."}}
			if i == 0 && !reflect.ValueOf(m.answer).IsZero() {
				a = m.answer
			}
			if err := n.accounts[name].SetModel(m.at(i), a); err != nil {
				t.Fatal(err)
			}
		}
	}
	upstream := func(name, models, more string) {
		doc("Upstream", name, "\n  protocol: ai\n  ai:\n    surface: native\n    models: ["+models+"]"+more)
	}
	upstream("native", strings.Join(names, ", "), "")
	doc("Route", "native", "\n  match:\n    path: {prefix: /model/}\n  upstreams:\n    - name: native")
	doc("Policy", "spending", "\n  type: ai.token-budget\n  config: {key: 'request.headers[\"x-case\"]', limits: [{tokens: 5000, window: 1h}]}")
	doc("Route", "spending", "\n  match:\n    hosts: ["+spendingHost+"]\n    path: {prefix: /model/}\n  policies:\n    - name: spending\n  upstreams:\n    - name: native")
	// The Route steps asks the same model in both APIs of bedrock. The Policy of the step
	// that invokes it writes the body and asks for the trace of the client's guardrail.
	steps := ""
	for _, s := range []struct{ name, operation, body, target, more string }{
		{
			"invoked", "invoke", `{'anthropic_version': 'bedrock-2023-05-31', 'max_tokens': 30, 'messages': [{'role': 'user', 'content': request.body.text}]}`, "content.0",
			`, set: [{target: header, name: x-amzn-bedrock-trace, valueExpression: "'ENABLED'"}]`,
		},
		{"conversed", "converse", `{'messages': [{'role': 'user', 'content': [{'text': request.body.text}]}]}`, "output.message.content.0", ""},
	} {
		doc("Policy", s.name, "\n  type: transform.request\n  config: {body: \""+s.body+"\""+s.more+"}")
		upstream(s.name, "{name: "+servedModel.name+"}", "\n  policies:\n    - name: "+s.name)
		steps += fmt.Sprintf("\n      - {name: %s, upstream: %s, path: \"/model/%s/%s?\", target: %s, select: [text], rename: {text: answer}, group: %s}",
			s.name, s.name, servedModel.name, s.operation, s.target, s.name)
	}
	doc("Route", "steps", "\n  match:\n    path: {exact: /ask}\n    methods: [POST]\n  composition:\n    mode: aggregate\n    steps:"+steps)
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: []byte(b.String()), Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	n.node, n.tls = nodes[0], top.ClientTLS()
	return n
}

// invocation returns a request of InvokeModel for the AIModel model in the trace.
func invocation(model, trace string, stream bool, header ...[2]string) request {
	path := "/model/" + model + "/invoke"
	if stream {
		path += "-with-response-stream"
	}
	return request{
		Method: http.MethodPost, Target: path,
		Header: append([][2]string{{"Content-Type", "application/json"}, {"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"}}, header...),
		Body:   []byte(`{"anthropic_version":"bedrock-2023-05-31", "max_tokens":30, "messages":[{"role":"user","content":"Which candidate answers?"}]}`),
	}
}

// send sends r, which is in the trace, and returns what became of it. Its body has the events
// of a stream as JSON has them.
func (n *invokeNode) send(t testing.TB, r request, trace string) routed {
	t.Helper()
	got := n.do(t, h1, r)
	got.Body = readable(t, got.Body)
	return routed{got, n.attempts(t, trace)}
}

// calls returns the calls that the candidate i of m has got.
func (n *invokeNode) calls(m invokedModel, i int) []mockai.Call {
	return slices.DeleteFunc(n.accounts[[]string{bySignature, byKey}[i]].Calls(), func(c mockai.Call) bool { return c.Model != m.at(i) })
}

// guardrailOf returns the header fields with which a client asks InvokeModel for a guardrail,
// and for a tier.
func guardrailOf() [][2]string {
	return [][2]string{{"X-Amzn-Bedrock-GuardrailIdentifier", "abc123"}, {"X-Amzn-Bedrock-GuardrailVersion", "7"}, {"X-Amzn-Bedrock-Service-Tier", "flex"}}
}

// wantSettings fails t unless the provider has got the header fields want, and of the others
// of InvokeModel none.
func wantSettings(t testing.TB, c mockai.Call, want ...[2]string) {
	t.Helper()
	got := map[string][]string{}
	for name, values := range c.Header {
		if strings.HasPrefix(name, "X-Amzn-Bedrock-") {
			got[name] = values
		}
	}
	wanted := map[string][]string{}
	for _, f := range want {
		wanted[http.CanonicalHeaderKey(f[0])] = []string{f[1]}
	}
	if !reflect.DeepEqual(got, wanted) {
		t.Errorf("%s gets the settings %q, want %q", c.Endpoint, got, wanted)
	}
}

// TestInvokeModel checks what InvokeModel of Bedrock has that no other API of a provider has:
// its settings are in the header, its path names the model of a body for one family of
// models, and the events of its streams are in base64. The cases that every API has are in
// the other tests of the suite.
func TestInvokeModel(t *testing.T) {
	t.Parallel()
	n := startInvoke(t)
	for _, c := range []struct {
		name, rule string
		run        func(t *testing.T, n *invokeNode)
	}{
		{"fallback", providerFallbackDoc, caseInvokeFallback},
		{"settings of a step", passthroughDoc, caseInvokeStep},
		{"refused settings", passthroughDoc, caseInvokeRefused},
		{"other models", modelRoutingDoc, caseInvokeModels},
		{"a guardrail of the client", providerFallbackDoc, caseInvokeGuardrail},
		{"usage and cost", estimatesDoc, caseInvokeUsage},
		{"a Token Budget", tokenBudgetDoc, caseInvokeBudget},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Logf("rule: %s", c.rule)
			c.run(t, n)
		})
	}
}

// caseInvokeFallback checks a first candidate that fails before the content of its answer: the
// second one gets the request of the client, its settings included, for its own model and with
// its own credential, and the client its answer alone.
func caseInvokeFallback(t *testing.T, n *invokeNode) {
	for _, c := range invokeFailures(t) {
		t.Run(c.name, func(t *testing.T) {
			trace := newTraceID(t)
			ask := invocation(c.name, trace, c.stream, guardrailOf()...)
			r := n.send(t, ask, trace)
			r.want(t, http.StatusOK, "second.", first, second)
			if strings.Contains(string(r.Body), "error") || strings.Contains(string(r.Body), "refusal") {
				t.Errorf("the client reads %s, want nothing of the first candidate", r.Body)
			}
			for i, auth := range []mockai.Auth{mockai.AuthSignature, mockai.AuthKey} {
				calls := n.calls(c.invokedModel, i)
				if len(calls) != 1 {
					t.Fatalf("the candidate %s has got %d calls, want 1", ordinals()[i], len(calls))
				}
				got := calls[0]
				if got.Problem != "" || got.Auth != auth {
					t.Errorf("the candidate %s finds the fault %q in a call with the credential %q, want none in one with %q", ordinals()[i], got.Problem, got.Auth, auth)
				}
				want := strings.Replace(ask.Target, c.name, c.at(i), 1)
				if target, err := url.PathUnescape(got.URI); err != nil || target != want || strings.Count(got.URI, "/") != 3 {
					t.Errorf("the candidate %s is asked at %s (%v), want %s with the model as one segment", ordinals()[i], got.URI, err, want)
				}
				if string(got.Body) != string(ask.Body) {
					t.Errorf("the candidate %s reads %s, want %s", ordinals()[i], got.Body, ask.Body)
				}
				wantSettings(t, got, guardrailOf()...)
			}
		})
	}
	counted := n.metrics(guard(t, exchangeGuard), t)
	for _, c := range invokeFailures(t) {
		one := promtext.L("aimodel", c.name, "from", bySignature, "to", byKey, "error_class", c.class)
		if a, b := counted.Sum("ruralz_ai_fallbacks_total", one), counted.Sum("ruralz_ai_fallbacks_total", promtext.L("aimodel", c.name)); a != 1 || b != 1 {
			t.Errorf("%s: ruralz_ai_fallbacks_total is %v of %v, want 1 with %v", c.name, a, b, one)
		}
	}
}

// caseInvokeStep checks a composition that asks a model in both APIs of bedrock with a body
// that a Policy writes: what the client asks of InvokeModel in its header, and what the Policy
// adds to that, goes to InvokeModel alone.
func caseInvokeStep(t *testing.T, n *invokeNode) {
	before := len(n.calls(servedModel, 0))
	r := n.do(t, h1, request{
		Method: http.MethodPost, Target: "/ask", Header: append(guardrailOf(), [2]string{"Content-Type", "application/json"}), Body: []byte(`{"text":"Say \"hello\"."}`),
	})
	const says = "The answer of the first."
	want := map[string]map[string]string{"invoked": {"answer": says}, "conversed": {"answer": says}}
	var got map[string]map[string]string
	if err := json.Unmarshal(r.Body, &got); err != nil || r.Status != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Fatalf("response %v (%v), want %v", r, err, want)
	}
	calls := n.calls(servedModel, 0)[before:]
	if len(calls) != 2 {
		t.Fatalf("the provider has got %d calls, want one for each step", len(calls))
	}
	for _, c := range calls {
		body, settings := `{"messages":[{"role":"user","content":[{"text":"Say \"hello\"."}]}],"inferenceConfig":{"maxTokens":`+nodeCap+`}}`, [][2]string(nil)
		if strings.HasSuffix(c.URI, "/invoke") {
			body = `{"anthropic_version":"bedrock-2023-05-31","max_tokens":30,"messages":[{"role":"user","content":"Say \"hello\"."}]}`
			settings = append(guardrailOf(), [2]string{"X-Amzn-Bedrock-Trace", "ENABLED"})
		}
		var sent, wanted any
		if err := json.Unmarshal([]byte(body), &wanted); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(c.Body, &sent); err != nil || c.Problem != "" || !reflect.DeepEqual(sent, wanted) {
			t.Errorf("the provider reads %s (%v, %q), want %s", c.Body, err, c.Problem, body)
		}
		wantSettings(t, c, settings...)
	}
}

// caseInvokeRefused checks a field of the header that asks for what only the operator may
// choose, or that the Node does not know: no provider hears of the request, and the client
// learns which field it is, from a native Route and from a composition.
func caseInvokeRefused(t *testing.T, n *invokeNode) {
	for _, c := range []struct{ name, value, says string }{
		{"X-Amzn-Bedrock-ProjectIdentifier", "project-of-the-client", "names a project"},
		{"X-Amzn-Bedrock-GuardrailIdentifier", "arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc", "names an account"},
		{"X-Amzn-Bedrock-Next-Setting", "on", "is a field that this API does not forward"},
	} {
		t.Run(c.name, func(t *testing.T) {
			setting := [2]string{c.name, c.value}
			for _, native := range []bool{true, false} {
				trace := newTraceID(t)
				ask := invocation(servedModel.name, trace, false, setting)
				if !native {
					ask.Target, ask.Body = "/ask", []byte(`{"text":"Hello."}`)
				}
				// The other step of the composition may have begun to ask its model.
				before := len(n.calls(servedModel, 0))
				r := n.do(t, h1, ask)
				wantProblem(t, r, http.StatusBadRequest, "RZ-AI-002")
				var doc struct{ Detail string }
				if err := json.Unmarshal(r.Body, &doc); err != nil || !strings.HasPrefix(doc.Detail, "header."+strings.ToLower(c.name)+" "+c.says) {
					t.Errorf("the client reads %s (%v), want that %s %s", r.Body, err, c.name, c.says)
				}
				if native {
					wantAPIError(t, string(v1alpha1.AIDialectBedrock), r.Body, http.StatusBadRequest, "RZ-AI-002", "")
				}
				for _, got := range n.calls(servedModel, 0)[before:] {
					if native || strings.HasSuffix(got.URI, "/invoke") {
						t.Errorf("the provider has got a call at %s with %v", got.URI, got.Header)
					}
				}
				if rec := n.record(t, trace); rec["code"] != "RZ-AI-002" || rec["status"] != float64(http.StatusBadRequest) {
					t.Errorf("access record %v, want 400 RZ-AI-002", rec)
				}
			}
		})
	}
}

// caseInvokeModels checks candidates that are no Claude models: the body of InvokeModel goes
// past them to one that is, and to none where there is none. Converse goes with every model.
func caseInvokeModels(t *testing.T, n *invokeNode) {
	unfit := func(m invokedModel) (out [2]float64) {
		counted := n.metrics(guard(t, exchangeGuard), t)
		for i, name := range []string{bySignature, byKey} {
			out[i] = counted.Sum("ruralz_ai_unfit_candidates_total", promtext.L("aimodel", m.name, "provider", name, "model", m.at(i)))
		}
		return out
	}
	for i, stream := range []bool{false, true} {
		trace := newTraceID(t)
		n.send(t, invocation(mixedModel.name, trace, stream), trace).want(t, http.StatusOK, "second.", second)

		trace = newTraceID(t)
		r := n.send(t, invocation(foreignModel.name, trace, stream), trace)
		r.want(t, http.StatusBadRequest, "RZ-AI-002")
		all := wantAPIError(t, string(v1alpha1.AIDialectBedrock), r.Body, http.StatusBadRequest, "RZ-AI-002", "")
		if got := all["detail"]; got != "path asks for InvokeModel, which goes with a Claude model alone" {
			t.Errorf("the detail is %q, want what InvokeModel goes with", got)
		}
		if got, want := unfit(mixedModel), [2]float64{float64(i + 1), 0}; got != want {
			t.Errorf("ruralz_ai_unfit_candidates_total of %s is %v, want %v", mixedModel.name, got, want)
		}
		if got, want := unfit(foreignModel), [2]float64{float64(i + 1), float64(i + 1)}; got != want {
			t.Errorf("ruralz_ai_unfit_candidates_total of %s is %v, want %v", foreignModel.name, got, want)
		}
	}
	if got := len(n.calls(mixedModel, 0)) + len(n.calls(foreignModel, 0)) + len(n.calls(foreignModel, 1)); got != 0 {
		t.Errorf("the models that are no Claude have got %d calls of InvokeModel", got)
	}
	trace := newTraceID(t)
	ask := invocation(mixedModel.name, trace, false)
	ask.Target, ask.Body = "/model/"+mixedModel.name+"/converse", []byte(`{"messages":[{"role":"user","content":[{"text":"Which candidate answers?"}]}]}`)
	n.send(t, ask, trace).want(t, http.StatusOK, "first.", first)
}

// caseInvokeGuardrail checks an answer that the guardrail of the client has stopped: it is an
// answer, which no other candidate is asked for, and the client reads what the guardrail did.
func caseInvokeGuardrail(t *testing.T, n *invokeNode) {
	for _, stream := range []bool{false, true} {
		trace := newTraceID(t)
		r := n.send(t, invocation(guardedModel.name, trace, stream, append(guardrailOf(), [2]string{"X-Amzn-Bedrock-Trace", "ENABLED"})...), trace)
		r.want(t, http.StatusOK, "The guardrail says no.", first)
		for _, want := range []string{`"amazon-bedrock-guardrailAction":"INTERVENED"`, `"amazon-bedrock-trace":{"guardrail":{`} {
			if !strings.Contains(string(r.Body), want) {
				t.Errorf("the client reads %s, want %s", r.Body, want)
			}
		}
	}
	if got := n.metrics(guard(t, exchangeGuard), t).Sum("ruralz_ai_fallbacks_total", promtext.L("aimodel", guardedModel.name)); got != 0 {
		t.Errorf("ruralz_ai_fallbacks_total is %v, want 0", got)
	}
}

// caseInvokeUsage checks what the access record says of an answer of InvokeModel, a document
// and a stream: the tokens of each kind, and what they cost.
func caseInvokeUsage(t *testing.T, n *invokeNode) {
	for _, stream := range []bool{false, true} {
		trace := newTraceID(t)
		r := n.send(t, invocation(spentModel.name, trace, stream), trace)
		r.want(t, http.StatusOK, "first.", first)
		got := r.attempts[0]
		if got.Settlement != usage.SettlementReported || got.Provider != bySignature || got.Model != spentModel.at(0) || got.Usage != *spentModel.answer.Usage {
			t.Errorf("the attempt is %+v, want one at %s of %s with the usage %+v", got, bySignature, spentModel.at(0), *spentModel.answer.Usage)
		}
		// 1,000 * 1 + 2,000 * 0.1 + 3,000 * 1.25 + 4,000 * 2 + 20 * 10 millionths.
		if cost := got.Cost.String(); got.Currency != "USD" || got.PricingVersion != "2027-01" || cost != "0.01315" || got.Approximate {
			t.Errorf("the attempt costs %s %s by the prices of %s (approximate %v), want 0.01315 USD by those of 2027-01", cost, got.Currency, got.PricingVersion, got.Approximate)
		}
	}
}

// caseInvokeBudget checks that a Token Budget is charged what an answer of InvokeModel says it
// has used, a document and a stream: a request that fits is served, and the next one is not.
func caseInvokeBudget(t *testing.T, n *invokeNode) {
	needsTestClock(t)
	for _, stream := range []bool{false, true} {
		ask := func() *response {
			trace := newTraceID(t)
			r := invocation(spentModel.name, trace, stream, [2]string{"X-Case", fmt.Sprint(stream)})
			r.Host = spendingHost
			got := n.do(t, h1, r)
			n.record(t, trace)
			return got
		}
		if r := ask(); r.Status != http.StatusOK {
			t.Fatalf("response %v, want an answer within the budget", r)
		}
		r := ask()
		wantProblem(t, r, http.StatusTooManyRequests, "RZ-AI-006")
		if got := r.Header.Get("X-Amzn-Errortype"); got != "ThrottlingException" || r.Header.Get("Retry-After") == "" {
			t.Errorf("the client gets the exception %q and the header %v, want a ThrottlingException and a Retry-After", got, r.Header)
		}
	}
}
