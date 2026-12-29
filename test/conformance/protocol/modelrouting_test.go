// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/internal/testkit/pki"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Documents of the rules of model routing.
const (
	modelRoutingDoc     = "docs/architecture/06-ai-llm-gateway.md#model-routing"
	providerFallbackDoc = "docs/architecture/06-ai-llm-gateway.md#provider-fallback"
)

// The AIProviders of the cases. North and south are two accounts of dialect
// openai, and west is one of dialect anthropic. The Node does not trust the
// certificate of the stranger, and keyless is the account north with a token
// endpoint at the stranger, so its credential cannot be had.
const (
	north    = "north"
	south    = "south"
	west     = "west"
	stranger = "stranger"
	keyless  = "keyless"
)

// The names of the candidates of every AIModel, in the order of the list.
const (
	first  = "first"
	second = "second"
	third  = "third"
)

// retried are the lines of an ai Upstream that asks a candidate twice after every
// failure that a retry may follow. The Node clock then walks while a request runs,
// for the backoff (routedNode.complete).
const retried = `
  retries:
    attempts: 1
    retryOn: "error != null || response.status >= 500"`

// routedModel is an AIModel of the cases. The candidate first of an AIModel m asks
// for the model m-first, and so on, so every AIModel has answers, cooldowns and
// breakers of its own.
type routedModel struct {
	name string
	// strategy is fallback where it is "".
	strategy v1alpha1.AIModelStrategy
	// more are further lines of its spec.
	more       string
	candidates []routedCandidate
}

// routedCandidate is a candidate of a routedModel.
type routedCandidate struct {
	provider string
	// more are further fields, such as "weight: 0".
	more string
	// answer is what the provider answers with. The zero value is a text that ends
	// with the name of the candidate and a full stop.
	answer mockai.Answer
}

// routedAccount is an AIProvider of the cases, and the account behind it.
type routedAccount struct {
	dialect v1alpha1.AIDialect
	mock    *mockai.Server
	// spec are the lines of its spec beside dialect and baseUrl.
	spec string
}

// routedOptions are what the Nodes of the cases differ in.
type routedOptions struct {
	// upstream are the lines of the ai Upstream that shape its attempts.
	upstream string
	// policy are the lines of the spec of a Policy that the Route has, and route
	// further lines of the Route itself.
	policy, route string
	// other adds the Upstream and the Route "other", which serve the same AIModels
	// to the requests with the header field X-Route: other.
	other bool
	// env is added to the environment of the Node.
	env []string
}

// routedNode is a Node with the façade over the AIModels of a test.
type routedNode struct {
	*gateway
	opt      routedOptions
	accounts map[string]routedAccount
}

// startRouted starts one Node that serves models over the accounts of the cases.
func startRouted(t *testing.T, opt routedOptions, models ...routedModel) *routedNode {
	t.Helper()
	node.NeedServed(t, agentTraffic())
	needsTestClock(t)
	top := newTopology(t)
	n := &routedNode{gateway: &gateway{top: top}, opt: opt, accounts: map[string]routedAccount{}}
	secrets := map[string][]byte{}
	trusted, err := top.ServerTLS()
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.NewCA(pki.CAOptions{})
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.Server("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	untrusted, err := leaf.ServerTLS(nil)
	if err != nil {
		t.Fatal(err)
	}
	account := func(name string, cfg mockai.Config, more string) {
		cfg.Credentials.APIKey = top.Canary()
		mock, err := mockai.Start(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = mock.Close() })
		key := "/etc/ruralz/ai/" + name + ".key"
		secrets["file:"+key] = []byte(cfg.Credentials.APIKey)
		n.accounts[name] = routedAccount{dialect: cfg.Dialect, mock: mock, spec: `
  region: eu
  credentials:
    apiKey: {secretRef: {provider: file, name: ` + key + `}}` + more}
	}
	price := func(model, each string) string {
		return `
  pricing:
    currency: USD
    version: "2026-12"
    models:
      - {model: ` + model + `, inputPerMillionTokens: "` + each + `", outputPerMillionTokens: "` + each + `"}`
	}
	account(north, mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, TLS: trusted}, price("cheapest-second-first", "10"))
	account(south, mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, TLS: trusted}, price("cheapest-second-second", "1"))
	account(west, mockai.Config{Dialect: v1alpha1.AIDialectAnthropic, TLS: trusted}, "")
	account(stranger, mockai.Config{Dialect: v1alpha1.AIDialectOpenAI, TLS: untrusted}, "")
	secrets["file:/etc/ruralz/ai/client.secret"] = []byte(top.Canary())
	n.accounts[keyless] = routedAccount{dialect: v1alpha1.AIDialectOpenAI, mock: n.accounts[north].mock, spec: `
  credentials:
    oauth2:
      tokenUrl: ` + n.accounts[stranger].mock.URL() + `/token
      clientId: ruralz
      clientSecret: {secretRef: {provider: file, name: /etc/ruralz/ai/client.secret}}`}
	for _, m := range models {
		for i, c := range m.candidates {
			n.answer(t, m, i, c.answer)
		}
	}
	nodes, err := top.AddNodes(t.Context(), 1, topology.NodeOptions{Bundle: n.bundle(models...), Secrets: secrets, Env: opt.env})
	if err != nil {
		t.Fatal(err)
	}
	n.node, n.tls = nodes[0], top.ClientTLS()
	return n
}

// ordinals are the names of the candidates by their index.
func ordinals() []string { return []string{first, second, third} }

// bundle renders the Bundle of the Node with models.
func (n *routedNode) bundle(models ...routedModel) []byte {
	var b strings.Builder
	doc := func(kind, name, spec string) {
		fmt.Fprintf(&b, "---\napiVersion: ruralz/v1alpha1\nkind: %s\nmetadata:\n  name: %s\nspec:%s\n", kind, name, spec)
	}
	doc("Gateway", "routed", `
  admin:
    port: 9901
  listeners:
    - name: web
      protocol: http
      port: 8080`)
	for _, name := range slices.Sorted(maps.Keys(n.accounts)) {
		a := n.accounts[name]
		doc("AIProvider", name, "\n  dialect: "+string(a.dialect)+"\n  baseUrl: "+a.mock.URL()+a.spec)
	}
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = "{name: " + m.name + "}"
		var list strings.Builder
		for i, c := range m.candidates {
			fmt.Fprintf(&list, "\n    - {name: %s, provider: %s, model: %s", ordinals()[i], c.provider, m.at(i))
			if c.more != "" {
				list.WriteString(", " + c.more)
			}
			list.WriteString("}")
		}
		limits := ""
		if !strings.Contains(m.more, "limits:") && slices.ContainsFunc(m.candidates, func(c routedCandidate) bool { return c.provider == west }) {
			// The dialect refuses a request without a cap, so the AIModel sets one, that of
			// the requests (RZ-CFG-034).
			limits = "\n  limits: {maxOutputTokens: 100}"
		}
		doc("AIModel", m.name, "\n  strategy: "+string(cmp.Or(m.strategy, v1alpha1.AIModelStrategyFallback))+m.more+limits+"\n  candidates:"+list.String())
	}
	policies := ""
	if n.opt.policy != "" {
		doc("Policy", "routed", n.opt.policy)
		policies = "\n  policies:\n    - name: routed"
	}
	serve := func(name, match string) {
		doc("Upstream", name, "\n  protocol: ai\n  ai:\n    surface: openai\n    models: ["+strings.Join(names, ", ")+"]"+n.opt.upstream)
		doc("Route", name, "\n  match:\n    path: {prefix: /v1/}"+match+"\n  upstreams:\n    - name: "+name+n.opt.route+policies)
	}
	serve("routed", "")
	if n.opt.other {
		serve("other", "\n    headers: [{name: x-route, exact: other}]")
	}
	return []byte(b.String())
}

// at returns the model that the candidate i asks its provider for.
func (m routedModel) at(i int) string { return m.name + "-" + ordinals()[i] }

// answer makes a what the provider of the candidate i of m answers with.
func (n *routedNode) answer(t testing.TB, m routedModel, i int, a mockai.Answer) {
	t.Helper()
	if reflect.ValueOf(a).IsZero() {
		a.Text = []string{"The answer of the ", ordinals()[i] + "."}
	}
	if err := n.accounts[m.candidates[i].provider].mock.SetModel(m.at(i), a); err != nil {
		t.Fatal(err)
	}
}

// calls returns how many calls of the candidate i of m its provider got.
func (n *routedNode) calls(m routedModel, i int) int {
	got := 0
	for _, c := range n.accounts[m.candidates[i].provider].mock.Calls() {
		if c.Model == m.at(i) {
			got++
		}
	}
	return got
}

// completion returns the request for a completion of the AIModel model in the
// trace, whose body has the members more. It sets an output cap, without which no
// request can go to dialect anthropic.
func completion(model, trace, more string, header ...[2]string) request {
	return request{
		Method: http.MethodPost, Target: "/v1/chat/completions",
		Header: append([][2]string{{"Content-Type", "application/json"}, {"Traceparent", "00-" + trace + "-00f067aa0ba902b7-01"}}, header...),
		Body:   []byte(`{"model":"` + model + `","max_completion_tokens":100,"messages":[{"role":"user","content":"Which candidate answers?"}]` + more + `}`),
	}
}

// routed is what became of a completion.
type routed struct {
	*response
	// attempts are those of the usage record in the access log, in their order.
	attempts []usage.Attempt
}

// complete asks for a completion of the AIModel model. The Node clock stands still
// unless the Upstream makes retries.
func (n *routedNode) complete(t testing.TB, model, more string, header ...[2]string) routed {
	t.Helper()
	trace := newTraceID(t)
	ctx := guard(t, exchangeGuard)
	read := n.ask(ctx, t, h1, completion(model, trace, more, header...))
	if n.opt.upstream != retried {
		return routed{read(), n.attempts(t, trace)}
	}
	var r *response
	_ = advancing(ctx, n.top, func() error {
		r = read()
		return nil
	})
	return routed{r, n.attempts(t, trace)}
}

// attempts returns the attempts of the one model call in the access record of
// trace.
func (n *routedNode) attempts(t testing.TB, trace string) []usage.Attempt {
	t.Helper()
	field, err := json.Marshal(n.record(t, trace)["ai"])
	if err != nil {
		t.Fatal(err)
	}
	records, err := usage.Decode(field)
	if err != nil || len(records) != 1 {
		t.Fatalf("the field ai of the access record is %s (%v), want one usage record", field, err)
	}
	return records[0].Attempts
}

// want fails t unless the client got status, with code where the Node itself
// answered, after attempts at the candidates tried.
func (r routed) want(t testing.TB, status int, code string, tried ...string) {
	t.Helper()
	if code != "" && status != http.StatusOK {
		wantProblem(t, r.response, status, code)
	} else if r.Status != status || !strings.Contains(string(r.Body), code) {
		t.Fatalf("response %v, want %d with %q", r.response, status, code)
	}
	got := make([]string, len(r.attempts))
	for i, a := range r.attempts {
		got[i] = a.Candidate
	}
	if !slices.Equal(got, tried) {
		t.Fatalf("the request tried %q, want %q", got, tried)
	}
}

// failing returns the answer of a provider with an error status.
func failing(f mockai.Failure, header ...string) mockai.Answer {
	a := mockai.Answer{Failure: f, Header: http.Header{}}
	for field := range slices.Chunk(header, 2) {
		a.Header.Set(field[0], field[1])
	}
	return a
}

// broken returns an answer of the first candidate that breaks at a Position.
func broken(at mockai.Position, kind mockai.FaultKind, f mockai.Failure) mockai.Answer {
	return mockai.Answer{Text: []string{"The answer of the ", "first."}, Fault: &mockai.Fault{At: at, Kind: kind, Failure: f}}
}

// streamed is the member of a body that asks for a stream.
const streamed = `,"stream":true`

// matrixRow is a request for an AIModel of two candidates, and what becomes of it.
type matrixRow struct {
	name string
	// from and to are the providers of the candidates first and second, north and
	// south where they are "", and one and two what they answer with.
	from, to string
	one, two mockai.Answer
	// spec are further lines of the AIModel, and body further members of the body.
	spec, body string
	// tried are the candidates of the attempts, the first unsent of which never
	// reached a provider.
	tried  []string
	unsent int
	// status is 200 where it is 0, and code then what the body holds, else the code
	// of the problem document.
	status int
	code   string
	// class is the error class of the Provider Fallback, if there was one, and last
	// that of the failed attempts at the candidate that none followed, if any failed.
	class, last string
}

// runMatrix sends the request of each row to a Node with opt, and checks what the
// client gets, which candidates it took and how many calls each provider got. A
// Provider Fallback counts once in ruralz_ai_fallbacks_total, with the class of the
// failure before it, and each attempt that the usage record calls failed once in
// ruralz_ai_failed_attempts_total, with the class of its own failure. It returns the
// Node.
func runMatrix(t *testing.T, opt routedOptions, rows []matrixRow) *routedNode {
	t.Helper()
	models := make([]routedModel, len(rows))
	for i, c := range rows {
		models[i] = routedModel{name: c.name, more: c.spec, candidates: []routedCandidate{
			{provider: cmp.Or(c.from, north), answer: c.one}, {provider: cmp.Or(c.to, south), answer: c.two},
		}}
	}
	n := startRouted(t, opt, models...)
	// failed are the failed attempts at each candidate of a row.
	failed := make([][2]float64, len(rows))
	for i, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			r := n.complete(t, c.name, c.body)
			for _, a := range r.attempts {
				if a.Settlement == usage.SettlementFailed {
					failed[i][slices.Index(ordinals(), a.Candidate)]++
				}
			}
			if c.status == 0 && c.code == "" {
				c.code = "second."
			}
			r.want(t, cmp.Or(c.status, http.StatusOK), c.code, c.tried...)
			if how := r.attempts[len(r.attempts)-1].Settlement; (how == usage.SettlementFailed) != (c.last != "") {
				t.Errorf("the last attempt settled as %q, and its class is %q", how, c.last)
			}
			for k, name := range []string{first, second} {
				want := 0
				for _, tried := range c.tried[c.unsent:] {
					if tried == name {
						want++
					}
				}
				if got := n.calls(models[i], k); got != want {
					t.Errorf("the provider of the candidate %s got %d calls, want %d", name, got, want)
				}
			}
		})
	}
	t.Run("counted", func(t *testing.T) {
		got := n.metrics(guard(t, exchangeGuard), t)
		for i, c := range rows {
			classes := []string{cmp.Or(c.class, c.last), c.last}
			for k, want := range failed[i] {
				at := []string{"provider", models[i].candidates[k].provider, "model", models[i].at(k)}
				all, one := promtext.L(at...), promtext.L(append(at, "error_class", classes[k])...)
				if a, b := got.Sum("ruralz_ai_failed_attempts_total", one), got.Sum("ruralz_ai_failed_attempts_total", all); a != want || b != want {
					t.Errorf("%s: ruralz_ai_failed_attempts_total is %v of %v, want %v with %v", c.name, a, b, want, one)
				}
			}
			all := promtext.L("aimodel", c.name)
			if c.class == "" {
				if sum := got.Sum("ruralz_ai_fallbacks_total", all); sum != 0 {
					t.Errorf("%s: ruralz_ai_fallbacks_total is %v, want 0", c.name, sum)
				}
				continue
			}
			one := promtext.L("aimodel", c.name, "from", models[i].candidates[0].provider, "to", models[i].candidates[1].provider, "error_class", c.class)
			if a, b := got.Sum("ruralz_ai_fallbacks_total", one), got.Sum("ruralz_ai_fallbacks_total", all); a != 1 || b != 1 {
				t.Errorf("%s: ruralz_ai_fallbacks_total is %v of %v, want 1 with %v", c.name, a, b, one)
			}
		}
	})
	return n
}

// TestModelRoutingFallback checks the rows of the fallback trigger matrix that a
// provider can cause: which candidates a request tries, how often each, and what
// the client gets in the end.
func TestModelRoutingFallback(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", providerFallbackDoc)
	const onPolicy = "\n  contentPolicyFallback: true"
	declined := mockai.Answer{Stop: mockai.StopRefused}
	runMatrix(t, routedOptions{upstream: retried}, []matrixRow{
		{name: "tls-failure", from: stranger, tried: []string{first, first, second}, unsent: 2, class: "connect"},
		{name: "reset-before-headers", one: broken(mockai.BeforeHeaders(), mockai.Cut, ""), tried: []string{first, first, second}, class: "connect"},
		{name: "rate-limit", one: failing(mockai.RateLimited), tried: []string{first, second}, class: "rate_limit"},
		{name: "spend-cap", one: failing(mockai.SpendCapped), tried: []string{first, second}, class: "spend_cap"},
		{name: "server-error", one: failing(mockai.Broken), tried: []string{first, first, second}, class: "server_error"},
		{name: "overloaded", from: west, one: failing(mockai.Overloaded), tried: []string{first, first, second}, class: "server_error"},
		{
			name: "error-event-before-content", from: west, one: broken(mockai.BeforeContent(), mockai.Report, mockai.Overloaded),
			body: streamed, tried: []string{first, second}, class: "pre_content",
		},
		{
			name: "cut-before-content", one: broken(mockai.BeforeContent(), mockai.Cut, ""),
			body: streamed, tried: []string{first, second}, class: "pre_content",
		},
		{name: "unauthenticated", one: failing(mockai.Unauthenticated), tried: []string{first, second}, class: "credential"},
		{name: "forbidden", one: failing(mockai.Forbidden), tried: []string{first, second}, class: "credential"},
		{name: "no-credential", from: keyless, tried: []string{first, second}, unsent: 1, class: "credential"},
		{
			name: "no-credential-works", one: failing(mockai.Unauthenticated), two: failing(mockai.Forbidden),
			tried: []string{first, second}, status: http.StatusBadGateway, code: "RZ-AI-005", class: "credential", last: "credential",
		},
		{name: "context-window", one: failing(mockai.ContextExceeded), tried: []string{first, second}, class: "context_window"},
		{
			name: "too-long-everywhere", to: west, one: failing(mockai.ContextExceeded), two: failing(mockai.ContextExceeded),
			tried: []string{first, second}, status: http.StatusBadRequest, code: "RZ-AI-011", class: "context_window", last: "context_window",
		},
		{
			name: "too-long-then-rate-limit", one: failing(mockai.ContextExceeded), two: failing(mockai.RateLimited),
			tried: []string{first, second}, status: http.StatusBadGateway, code: "RZ-AI-005", class: "context_window", last: "rate_limit",
		},
		{name: "unknown-model", one: failing(mockai.UnknownModel), tried: []string{first, second}, class: "unknown_model"},
		{name: "invalid", one: failing(mockai.Invalid), tried: []string{first}, status: http.StatusBadRequest, code: "RZ-AI-011", last: "invalid_request"},
		{name: "content-policy", one: failing(mockai.PolicyRefused), tried: []string{first}, status: http.StatusBadRequest, code: "RZ-AI-012", last: "content_policy"},
		{name: "content-policy-answer", from: west, one: declined, tried: []string{first}, code: `"finish_reason":"content_filter"`},
		{
			name: "content-policy-fallback", one: failing(mockai.PolicyRefused), spec: onPolicy,
			tried: []string{first, second}, class: "content_policy",
		},
		{
			name: "content-policy-answer-fallback", from: west, one: declined, spec: onPolicy,
			tried: []string{first, second}, class: "content_policy",
		},
		{
			name: "last-of-two-refusals", to: west, one: failing(mockai.PolicyRefused), two: declined, spec: onPolicy,
			tried: []string{first, second}, code: `"finish_reason":"content_filter"`, class: "content_policy",
		},
		{
			name: "refusal-then-rate-limit", one: failing(mockai.PolicyRefused), two: failing(mockai.RateLimited), spec: onPolicy,
			tried: []string{first, second}, status: http.StatusBadRequest, code: "RZ-AI-012", class: "content_policy", last: "rate_limit",
		},
		{
			name: "refusal-then-invalid", one: failing(mockai.PolicyRefused), two: failing(mockai.Invalid), spec: onPolicy,
			tried: []string{first, second}, status: http.StatusBadRequest, code: "RZ-AI-011", class: "content_policy", last: "invalid_request",
		},
		{
			name: "cut-after-content", one: broken(mockai.AfterPiece(1), mockai.Cut, ""),
			body: streamed, tried: []string{first}, code: "RZ-AI-009",
		},
		{
			name: "server-errors-everywhere", one: failing(mockai.Broken), two: failing(mockai.Broken),
			tried: []string{first, first, second, second}, status: http.StatusBadGateway, code: "RZ-AI-005", class: "server_error", last: "server_error",
		},
		{
			name: "rate-limits-everywhere", one: failing(mockai.RateLimited), two: failing(mockai.RateLimited),
			tried: []string{first, second}, status: http.StatusServiceUnavailable, code: "RZ-AI-005", class: "rate_limit", last: "rate_limit",
		},
		{
			name: "attempts-used-up", one: failing(mockai.Broken), spec: "\n  limits: {maxAttempts: 2}",
			tried: []string{first, first}, status: http.StatusBadGateway, code: "RZ-AI-005", last: "server_error",
		},
	})
}

// TestModelRoutingOrder checks which candidates a request may use, and in which
// order it tries them: conditions, the strategies as far as they draw nothing, and
// a request that the dialect of a candidate cannot express.
func TestModelRoutingOrder(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", modelRoutingDoc)
	const (
		golden   = `when: 'request.headers["x-tier"] == "gold"'`
		short    = `when: "ai.estimatedInputTokens < 100"`
		inEU     = `when: "region == \"eu\""`
		inUS     = `when: "region == \"us\""`
		logprobs = `,"logprobs":true`
		weighted = v1alpha1.AIModelStrategyWeighted
	)
	limited := failing(mockai.RateLimited)
	// The estimate counts the texts of a tool.
	long := `,"tools":[{"type":"function","function":{"name":"wait","description":"` + strings.Repeat("Wait and see. ", 100) + `"}}]`
	cases := []struct {
		routedModel
		body   string
		header [][2]string
		status int
		code   string
		tried  []string
		// skipped is how many candidates a runtime error of their when skips, and unfit
		// how many are passed over since their dialect cannot express the request: the
		// first ones.
		skipped, unfit int
	}{
		{
			routedModel: routedModel{name: "the-node-is-there", candidates: []routedCandidate{{provider: north, more: inEU}, {provider: south, more: inUS}}},
			code:        "second.", tried: []string{second},
		},
		{
			routedModel: routedModel{name: "the-node-is-elsewhere", candidates: []routedCandidate{{provider: north, more: inEU}}},
			status:      http.StatusServiceUnavailable, code: "RZ-AI-004",
		},
		{
			routedModel: routedModel{name: "a-short-prompt", candidates: []routedCandidate{{provider: north, more: short}, {provider: south}}},
			code:        "first.", tried: []string{first},
		},
		{
			routedModel: routedModel{name: "a-condition-that-fails", candidates: []routedCandidate{{provider: north, more: golden}, {provider: south}}},
			code:        "second.", tried: []string{second}, skipped: 1,
		},
		{
			routedModel: routedModel{name: "a-condition-that-holds", candidates: []routedCandidate{{provider: north, more: golden}, {provider: south}}},
			header:      [][2]string{{"X-Tier", "gold"}}, code: "first.", tried: []string{first},
		},
		{
			routedModel: routedModel{name: "no-weight-no-first-pick", strategy: weighted, candidates: []routedCandidate{
				{provider: north, more: "weight: 0"}, {provider: south, more: "weight: 1"},
			}},
			code: "second.", tried: []string{second},
		},
		{
			routedModel: routedModel{name: "no-weight-second-pick", strategy: weighted, candidates: []routedCandidate{
				{provider: north, more: "weight: 0"}, {provider: south, more: "weight: 1", answer: limited},
			}},
			code: "first.", tried: []string{second, first},
		},
		{
			routedModel: routedModel{name: "cheapest-second", strategy: v1alpha1.AIModelStrategyCost, candidates: []routedCandidate{
				{provider: north, answer: limited}, {provider: south, answer: limited}, {provider: west, answer: limited},
			}},
			status: http.StatusServiceUnavailable, code: "RZ-AI-005", tried: []string{second, first, third},
		},
		{
			routedModel: routedModel{name: "one-dialect-cannot", candidates: []routedCandidate{{provider: west}, {provider: south}}},
			body:        logprobs, code: "second.", tried: []string{second}, unfit: 1,
		},
		{
			routedModel: routedModel{name: "no-dialect-can", candidates: []routedCandidate{{provider: west}}},
			body:        logprobs, status: http.StatusBadRequest, code: "RZ-AI-002", unfit: 1,
		},
		{
			routedModel: routedModel{name: "the-second-dialect-cannot", candidates: []routedCandidate{{provider: north}, {provider: west}}},
			body:        logprobs, code: "first.", tried: []string{first},
		},
		{
			routedModel: routedModel{name: "two-models-of-one-account", candidates: []routedCandidate{{provider: north, answer: limited}, {provider: north}}},
			code:        "second.", tried: []string{first, second},
		},
	}
	models := make([]routedModel, len(cases))
	for i, c := range cases {
		models[i] = c.routedModel
	}
	n := startRouted(t, routedOptions{upstream: retried, env: []string{"RURALZ_REGION=us"}}, models...)
	skipped := func(t *testing.T) int {
		return int(n.metrics(guard(t, exchangeGuard), t).Sum("ruralz_upstream_cel_errors_total", promtext.L("upstream", "routed", "field", "when")))
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := skipped(t)
			n.complete(t, c.name, c.body, c.header...).want(t, cmp.Or(c.status, http.StatusOK), c.code, c.tried...)
			if got := skipped(t) - before; got != c.skipped {
				t.Errorf("ruralz_upstream_cel_errors_total rose by %d, want %d", got, c.skipped)
			}
			counted := n.metrics(guard(t, exchangeGuard), t)
			for i, candidate := range c.candidates {
				want := 0.0
				if i < c.unfit {
					want = 1
				}
				at := promtext.L("aimodel", c.name, "provider", candidate.provider, "model", c.at(i))
				if got := counted.Sum("ruralz_ai_unfit_candidates_total", at); got != want {
					t.Errorf("ruralz_ai_unfit_candidates_total is %v with %v, want %v", got, at, want)
				}
			}
		})
	}
	t.Run("a-long-prompt", func(t *testing.T) {
		n.complete(t, "a-short-prompt", long).want(t, http.StatusOK, "second.", second)
	})
}

// TestModelRoutingBudget checks that a Route with a Token Budget allows a request
// two attempts where its AIModel sets no limits.maxAttempts.
func TestModelRoutingBudget(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", modelRoutingDoc)
	limited := failing(mockai.RateLimited)
	m := routedModel{name: "budgeted", more: "\n  limits: {maxOutputTokens: 100}", candidates: []routedCandidate{
		{provider: north, answer: limited}, {provider: south, answer: limited}, {provider: west},
	}}
	n := startRouted(t, routedOptions{upstream: retried, policy: `
  type: ai.token-budget
  config:
    limits:
      - {tokens: 100000, window: 1h}`}, m)
	n.complete(t, m.name, "").want(t, http.StatusServiceUnavailable, "RZ-AI-005", first, second)
	if got := n.calls(m, 2); got != 0 {
		t.Errorf("the provider of the third candidate got %d calls, want none", got)
	}
}

// TestModelRoutingCooldown checks how long a candidate that reached a limit is left
// alone: as long as its provider asks for, in each form, and for openDuration of the
// Upstream where it asks for no time. A client whose request has no candidate left for
// that reason alone learns when the first of them is back. A cooldown runs on the Node
// clock.
func TestModelRoutingCooldown(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", providerFallbackDoc)
	const cooldown = 10 * time.Minute
	cases := []struct {
		name, provider string
		answer         func(now time.Time) mockai.Answer
	}{
		{"retry-after-seconds", north, func(time.Time) mockai.Answer {
			return failing(mockai.RateLimited, "Retry-After", strconv.Itoa(int(cooldown/time.Second)))
		}},
		{"retry-after-milliseconds", north, func(time.Time) mockai.Answer {
			return failing(mockai.RateLimited, "Retry-After-Ms", strconv.Itoa(int(cooldown/time.Millisecond)))
		}},
		{"retry-after-date", north, func(now time.Time) mockai.Answer {
			return failing(mockai.RateLimited, "Retry-After", now.Add(cooldown).UTC().Format(http.TimeFormat))
		}},
		{"reset-of-a-used-up-limit", west, func(now time.Time) mockai.Answer {
			return failing(mockai.RateLimited, "Anthropic-Ratelimit-Requests-Remaining", "0",
				"Anthropic-Ratelimit-Requests-Reset", now.Add(cooldown).UTC().Format(time.RFC3339))
		}},
		{"spend-cap-without-a-time", north, func(time.Time) mockai.Answer { return failing(mockai.SpendCapped) }},
	}
	models := make([]routedModel, len(cases))
	for i, c := range cases {
		models[i] = routedModel{name: c.name, candidates: []routedCandidate{{provider: c.provider}, {provider: south}}}
	}
	limited := failing(mockai.RateLimited)
	// asked is a request that no candidate answers.
	type asked struct {
		// after is how long it comes behind the one before.
		after  time.Duration
		status int
		code   string
		// back is the Retry-After that its client gets.
		back  []string
		tried []string
	}
	unanswered := []struct {
		routedModel
		asks []asked
	}{
		{routedModel{name: "no-candidate-left", candidates: []routedCandidate{{provider: north, answer: limited}}}, []asked{
			{0, http.StatusServiceUnavailable, "RZ-AI-005", []string{"600"}, []string{first}},
			{0, http.StatusServiceUnavailable, "RZ-AI-004", []string{"600"}, nil},
			{200500 * time.Millisecond, http.StatusServiceUnavailable, "RZ-AI-004", []string{"400"}, nil},
		}},
		{routedModel{name: "the-first-one-back", candidates: []routedCandidate{
			{provider: north, answer: limited}, {provider: south, answer: failing(mockai.RateLimited, "Retry-After-Ms", "239001")},
		}}, []asked{{0, http.StatusServiceUnavailable, "RZ-AI-005", []string{"240"}, []string{first, second}}}},
		{routedModel{name: "another-failure-beside-a-limit", candidates: []routedCandidate{
			{provider: north, answer: limited}, {provider: south, answer: failing(mockai.Broken)},
		}}, []asked{{0, http.StatusBadGateway, "RZ-AI-005", nil, []string{first, second}}}},
	}
	served := slices.Clone(models)
	for _, c := range unanswered {
		served = append(served, c.routedModel)
	}
	n := startRouted(t, routedOptions{upstream: "\n  circuitBreaker: {openDuration: 10m}"}, served...)
	pass := func(t *testing.T, d time.Duration) {
		t.Helper()
		if err := n.top.Advance(guard(t, exchangeGuard), d); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n.answer(t, models[i], 0, c.answer(n.top.Now()))
			n.complete(t, c.name, "").want(t, http.StatusOK, "second.", first, second)
			n.complete(t, c.name, "").want(t, http.StatusOK, "second.", second)
			pass(t, cooldown/2)
			n.complete(t, c.name, "").want(t, http.StatusOK, "second.", second)
			pass(t, cooldown/2)
			n.answer(t, models[i], 0, mockai.Answer{})
			n.complete(t, c.name, "").want(t, http.StatusOK, "first.", first)
		})
	}
	for _, c := range unanswered {
		t.Run(c.name, func(t *testing.T) {
			for _, a := range c.asks {
				pass(t, a.after)
				r := n.complete(t, c.name, "")
				r.want(t, a.status, a.code, a.tried...)
				if got := r.Header.Values("Retry-After"); !slices.Equal(got, a.back) {
					t.Errorf("Retry-After = %q, want %q", got, a.back)
				}
			}
		})
	}
}

// TestModelRoutingBreaker checks that each candidate has a breaker of its own, that
// a request passes over one whose breaker is open, and that it comes back after
// openDuration.
func TestModelRoutingBreaker(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", modelRoutingDoc)
	// legs is how many failed legs of a window open a breaker
	// (docs/architecture/09-traffic-management-and-resilience.md "Circuit breakers").
	const legs = 20
	down := failing(mockai.Overloaded)
	pair := routedModel{name: "pair", candidates: []routedCandidate{{provider: north, answer: down}, {provider: south}}}
	alone := routedModel{name: "alone", candidates: []routedCandidate{{provider: north, answer: down}}}
	n := startRouted(t, routedOptions{upstream: "\n  retries: {attempts: 0}\n  circuitBreaker: {openDuration: 10m}"}, pair, alone)
	for range legs {
		n.complete(t, pair.name, "").want(t, http.StatusOK, "second.", first, second)
		n.complete(t, alone.name, "").want(t, http.StatusBadGateway, "RZ-AI-005", first)
	}
	n.complete(t, pair.name, "").want(t, http.StatusOK, "second.", second)
	n.complete(t, alone.name, "").want(t, http.StatusServiceUnavailable, "RZ-AI-004")
	n.answer(t, pair, 0, mockai.Answer{})
	// The jitter of openDuration is at most a fifth of it.
	if err := n.top.Advance(guard(t, exchangeGuard), 13*time.Minute); err != nil {
		t.Fatal(err)
	}
	n.complete(t, pair.name, "").want(t, http.StatusOK, "first.", first)
}

// TestModelRoutingRevision checks what a Hot Reload leaves of a cooldown: all of it
// while the candidate names the same model of the same account, and nothing once it
// names another.
func TestModelRoutingRevision(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", modelRoutingDoc)
	m := routedModel{name: "changing", candidates: []routedCandidate{
		{provider: north, answer: failing(mockai.RateLimited, "Retry-After", "600")}, {provider: south},
	}}
	n := startRouted(t, routedOptions{}, m)
	n.complete(t, m.name, "").want(t, http.StatusOK, "second.", first, second)
	kept := m
	kept.more = "\n  limits: {maxAttempts: 3}"
	n.reload(t, n.bundle(kept))
	n.complete(t, m.name, "").want(t, http.StatusOK, "second.", second)

	moved := kept
	moved.more = "\n  limits: {maxAttempts: 3, maxOutputTokens: 100}"
	moved.candidates = []routedCandidate{{provider: west}, {provider: south}}
	n.answer(t, moved, 0, mockai.Answer{})
	n.reload(t, n.bundle(moved))
	n.complete(t, m.name, "").want(t, http.StatusOK, "first.", first)
}

// TestModelRoutingTimeout checks that a candidate whose provider does not answer
// within perTryTimeout gets no retry, whatever retryOn says, and that the next one
// is asked. The provider may charge for the attempt, so its usage counts as lost.
func TestModelRoutingTimeout(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", providerFallbackDoc)
	gate := mockai.NewGate()
	m := routedModel{name: "slow", candidates: []routedCandidate{
		{provider: north, answer: mockai.Answer{Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}}}, {provider: south},
	}}
	n := startRouted(t, routedOptions{upstream: `
  retries: {attempts: 1, perTryTimeout: 2s, retryOn: "true"}`}, m)
	ctx, trace := guard(t, exchangeGuard), newTraceID(t)
	read := n.ask(ctx, t, h1, completion(m.name, trace, ""))
	if err := gate.Wait(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := n.top.Advance(ctx, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	r := routed{read(), n.attempts(t, trace)}
	r.want(t, http.StatusOK, "second.", first, second)
	if got := r.attempts[0].Settlement; got != usage.SettlementAbandoned {
		t.Errorf("the attempt that timed out settled as %q, want %q", got, usage.SettlementAbandoned)
	}
	if err := n.accounts[north].mock.WaitEnded(ctx, 1); err != nil {
		t.Errorf("the call of the attempt that timed out goes on: %v", err)
	}
}

// TestModelRoutingClientLeaves checks a client that leaves while the Node waits for
// the candidate behind a Provider Fallback: that call ends at once, and no further
// candidate is asked.
func TestModelRoutingClientLeaves(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", providerFallbackDoc)
	gate := mockai.NewGate()
	m := routedModel{name: "left", candidates: []routedCandidate{
		{provider: north, answer: failing(mockai.RateLimited)},
		{provider: south, answer: mockai.Answer{Holds: []mockai.Hold{{At: mockai.BeforeHeaders(), Gate: gate}}}},
		{provider: west},
	}}
	n := startRouted(t, routedOptions{upstream: retried}, m)
	ctx, trace := guard(t, exchangeGuard), newTraceID(t)
	client := n.dialH1(t, h1)
	client.write(completion(m.name, trace, "").h1Bytes(n.addr(h1)))
	if err := gate.Wait(ctx, 1); err != nil {
		t.Fatal(err)
	}
	client.close()
	if err := n.accounts[south].mock.WaitEnded(ctx, 1); err != nil {
		t.Fatalf("the call for a client that left goes on: %v", err)
	}
	if got := n.accounts[south].mock.Calls()[0].Outcome; got != mockai.Abandoned {
		t.Errorf("the call for a client that left ended as %q, want %q", got, mockai.Abandoned)
	}
	attempts := n.attempts(t, trace)
	if len(attempts) != 2 || attempts[1].Settlement != usage.SettlementDisconnect {
		t.Errorf("attempts %+v, want two, the second settled as %q", attempts, usage.SettlementDisconnect)
	}
	if got := n.calls(m, 2); got != 0 {
		t.Errorf("the provider of the third candidate got %d calls for a client that left", got)
	}
}
