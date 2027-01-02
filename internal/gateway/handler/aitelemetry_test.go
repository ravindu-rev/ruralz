// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/gateway/compile"
	"github.com/ravindu-rev/ruralz/internal/gateway/exchange"
	"github.com/ravindu-rev/ruralz/internal/gateway/executor"
	"github.com/ravindu-rev/ruralz/internal/gateway/replay"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate"
	"github.com/ravindu-rev/ruralz/internal/telemetry/aggregate/aggregatetest"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for what a Node tells of its AI requests: the usage records of the access log, the
// metrics and the spans (docs/architecture/10-observability.md "AI observability").

// meteredNode is a modelNode that traces every request, with the metrics of a real
// registry.
type meteredNode struct {
	*modelNode
	registry *aggregate.Registry
}

// newMeteredNode returns a Node in region, with what edit makes of its parts, which checks
// in the end that no span waits for a text.
func newMeteredNode(t *testing.T, region string, edit ...func(*compile.Deps)) *meteredNode {
	t.Helper()
	m := &meteredNode{}
	m.modelNode = newModelNode(t, region, append(edit, func(d *compile.Deps) {
		r, err := aggregate.New(aggregate.Options{Clock: d.Clock, Stripes: 1})
		if err != nil {
			t.Fatal(err)
		}
		m.registry, d.Meter = r, r
	})...)
	m.gateway = "telemetry: {traceSampling: 1}"
	t.Cleanup(func() {
		for _, s := range m.tracer.Spans("") {
			if _, _, _, awaits := s.Texts(); awaits {
				t.Errorf("the span %s %s waits for its text", s.Kind, s.Name)
			}
		}
	})
	return m
}

// serve publishes the Revision that docs describe, for which the registry then counts.
func (m *meteredNode) serve(docs ...string) *snapshot.Snapshot {
	m.t.Helper()
	s := m.modelNode.serve(docs...)
	m.registry.Bind(s.Metrics)
	return s
}

// moved returns the series of the AI gateway that are not at 0, sorted, each as its name
// behind ruralz_ai_, the values of its labels in the order of the catalog and its value,
// which is for a histogram how often it has recorded and the sum of that.
func (m *meteredNode) moved() []string {
	m.t.Helper()
	const prefix = "ruralz_ai_"
	series, err := aggregatetest.Moved(m.t.Context(), m.registry, prefix)
	if err != nil {
		m.t.Fatal(err)
	}
	var out []string
	for _, s := range series {
		line := strings.TrimPrefix(s.Name, prefix) + " " + strings.Join(s.Labels, "/")
		if s.Count > 0 {
			line += fmt.Sprintf(" %dx", s.Count)
		}
		out = append(out, fmt.Sprintf("%s %v", line, s.Value))
	}
	slices.Sort(out)
	return out
}

// logged returns the member ai of the only access record as the access log writes it.
func (m *meteredNode) logged() string {
	m.t.Helper()
	return string(usage.Append(nil, m.record().AI))
}

// traced returns the server spans, those of the attempts and those of the tools that ran, in
// the order in which they began, each as its kind, that of the span it began in and its
// attributes of the gen_ai conventions and of ruralz.ai, by their keys behind that, with its
// text where it has one. No other span may have such an attribute, or a text.
func (m *meteredNode) traced() []string {
	m.t.Helper()
	var out []string
	for _, s := range m.tracer.Spans("") {
		line, attrs := s.Kind, s.Attributes()
		if s.Under != nil {
			line += " in " + s.Under.Kind
		}
		var said []string
		for key, v := range attrs {
			if name, ok := strings.CutPrefix(key, "gen_ai."); ok {
				said = append(said, name+"="+v)
			} else if name, ok := strings.CutPrefix(key, "ruralz.ai."); ok {
				said = append(said, name+"="+v)
			}
		}
		slices.Sort(said)
		system, input, output, _ := s.Texts()
		if system+input+output != "" {
			said = append(said, fmt.Sprintf("asks %q", spokenIn(m.t, input)), fmt.Sprintf("says %q", spokenIn(m.t, output)))
		}
		if s.Kind == "server" || s.Kind == "upstream" || attrs["gen_ai.operation.name"] == "execute_tool" {
			out = append(out, strings.TrimSuffix(line+": "+strings.Join(said, " "), ": "))
		} else if len(said) > 0 {
			m.t.Errorf("a span of the kind %s says %q of a model call", s.Kind, said)
		}
	}
	return out
}

// spokenIn returns the texts of messages, the JSON text of an attribute of a span.
func spokenIn(t *testing.T, messages string) string {
	t.Helper()
	if messages == "" {
		return ""
	}
	var all []struct {
		Parts []struct{ Type, Content string }
	}
	if err := json.Unmarshal([]byte(messages), &all); err != nil {
		t.Errorf("%v in the messages of a span: %s", err, messages)
	}
	text := ""
	for _, m := range all {
		for _, p := range m.Parts {
			if p.Type != "text" {
				text += "<" + p.Type + ">"
			}
			text += p.Content
		}
	}
	return text
}

// answeredWith returns what the model says in body, a completion or a response of OpenAI or a
// message of Anthropic, or a stream of one as far as the client has got it.
func answeredWith(body string) string {
	type message struct{ Content string }
	type block struct{ Text string }
	text := ""
	read := func(document string) {
		var r struct {
			Object, Type, Delta string
			Output              []struct{ Content []block }
		}
		if json.Unmarshal([]byte(document), &r) == nil && (r.Object == "response" || r.Type == "response.output_text.delta") {
			text += r.Delta
			for _, item := range r.Output {
				for _, b := range item.Content {
					text += b.Text
				}
			}
			return
		}
		var c struct {
			Choices []struct{ Message, Delta message }
			Content []block
			Delta   block
		}
		if json.Unmarshal([]byte(document), &c) != nil {
			return
		}
		for _, choice := range c.Choices {
			text += choice.Message.Content + choice.Delta.Content
		}
		for _, b := range append(c.Content, c.Delta) {
			text += b.Text
		}
	}
	read(body)
	for line := range strings.Lines(body) {
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			read(data)
		}
	}
	return text
}

// accounts gives m the provider accounts of the tests: acme, which speaks the API of
// OpenAI and has prices, and spare, which speaks that of Anthropic and has none.
func (m *meteredNode) accounts() {
	m.t.Helper()
	m.provider("acme", v1alpha1.AIDialectOpenAI, `region: eu-west-1, pricing: {currency: USD, version: "7", models: [`+
		`{model: acme-model, inputPerMillionTokens: "2", cachedInputPerMillionTokens: "0.5", outputPerMillionTokens: "8"}]}`)
	m.provider("spare", v1alpha1.AIDialectAnthropic, "region: eu-west-1")
}

// answer has the account name answer every request for a completion with a.
func (m *meteredNode) answer(name string, a mockai.Answer) {
	m.t.Helper()
	if err := m.mocks[name].SetAnswer(mockai.Generate, a); err != nil {
		m.t.Fatal(err)
	}
}

// attempted returns an attempt of a usage record as the access log has it: at the account
// name, as settled, with its counts and, where the account has prices, its cost.
func attempted(name, settled, counts, cost string) string {
	out := fmt.Sprintf(`{"candidate":%q,"provider":%[1]q,"model":"%[1]s-model","settlement":%q%s`, name, settled, member(counts))
	if out = strings.Replace(out, ", ", ",", 1); cost != "" {
		out += `,"currency":"USD","pricing_version":"7","cost":"` + cost + `"`
	}
	return out + "}"
}

// sortedLines returns the lines of text, sorted, without what indents them.
func sortedLines(text string) []string {
	var out []string
	for line := range strings.Lines(text) {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	slices.Sort(out)
	return out
}

// wantLines compares what a request has left behind with want.
func wantLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n  %s\nwant:\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// underway is a request of TestEndsOfModelCalls, which its test case brings to its end.
type underway struct {
	n *meteredNode
	s *snapshot.Snapshot
	c *liveClient
	// gates hold the answers of the providers.
	gates [2]*mockai.Gate
	leave context.CancelFunc
}

// after waits until an answer has come to the gate i, has d go by and opens it.
func (u *underway) after(i int, d time.Duration) {
	u.n.t.Helper()
	if err := u.gates[i].Wait(u.n.t.Context(), 1); err != nil {
		u.n.t.Fatal(err)
	}
	u.n.clk.Advance(d)
	u.gates[i].Open()
}

// heard waits until the client has got "Hello".
func (u *underway) heard() {
	u.n.t.Helper()
	for got := ""; !strings.Contains(got, "Hello"); {
		got += u.c.next()
	}
}

// holdAt returns the Hold of an answer at the gate.
func holdAt(p mockai.Position, gate *mockai.Gate) mockai.Hold { return mockai.Hold{At: p, Gate: gate} }

// TestEndsOfModelCalls: whatever ends a request to an AI Route, its usage record in the
// access log is whole, the metrics of the AI gateway move by what it says and no other one
// does, and the spans of its attempts, in that of the request, have the same counts and,
// under captureContent, the prompt and what the client got.
func TestEndsOfModelCalls(t *testing.T) {
	const (
		acme  = "upstream in server: candidate=acme operation.name=chat provider.name=openai provider=acme request.model=acme-model "
		spare = "upstream in server: candidate=spare operation.name=chat provider.name=anthropic provider=spare request.model=spare-model "
		// asks is the text of a prompt that nobody has answered.
		asks = `asks "Say hello." says ""`
	)
	broken := &mockai.Fault{At: mockai.BeforeUsage(), Kind: mockai.Cut}
	for _, tt := range []struct {
		name string
		// candidates are acme and spare unless it says otherwise, and each of them only
		// where when holds. gateway, model, upstream and route are further fields of these
		// resources, policies those of the Route, and docs the resources that it needs
		// beside them.
		candidates                      []string
		when                            string
		gateway, model, upstream, route string
		policies, docs                  []string
		// more are further members of the body of the request, and header its fields.
		more   string
		header []string
		// answers are those of the two accounts, whose gates its end opens. again says
		// that acme gives this answer only once, and "Again." behind it.
		answers func(g [2]*mockai.Gate) (acme, spare mockai.Answer)
		again   bool
		end     func(u *underway)
		status  int
		code    string
		// usage is the member ai of the access record, moved are the metrics and spans the
		// spans.
		usage, moved string
		spans        []string
	}{
		{
			name:     "an answer to a Consumer behind a Token Budget",
			policies: []string{"keys", "budget"},
			docs: []string{
				document("Policy", "keys", "{type: auth.api-key, config: {header: x-api-key}}"),
				// The hash is that of the key "k".
				document("Consumer", "ann", `{tier: gold, credentials: {apiKeys: [{name: one, hash: "sha256:8254c329a92850f6d539dd376f4816ee2764517da5e0235514af433164480d7a"}]}}`),
				document("Policy", "budget", "{type: ai.token-budget, config: {limits: [{tokens: 10000, window: 1h}]}}"),
			},
			header: []string{"X-Api-Key", "k"},
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text, acme.Usage = []string{"Hello."}, &ai.Usage{Input: 70, CacheRead: 10, Output: 30, Reasoning: 12}
				acme.Holds = []mockai.Hold{holdAt(mockai.BeforeHeaders(), g[0])}
				return acme, spare
			},
			end:    func(u *underway) { u.after(0, 20*time.Millisecond) },
			status: http.StatusOK,
			usage:  `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", `"input":70,"cache_read":10,"output":30,"reasoning":12`, "0.000385") + `]}]`,
			moved: `
				budget_decisions_total budget/reserved 1
				cost_total chat/chat/acme/acme-model/gold/USD 0.000385
				estimate_error_ratio acme/acme-model 1x 0.0375
				request_duration_seconds chat/acme/acme-model 1x 0.02
				settlements_total acme/acme-model 1
				tokens_total chat/chat/acme/acme-model/cache_read 10
				tokens_total chat/chat/acme/acme-model/input 70
				tokens_total chat/chat/acme/acme-model/output 30
				tokens_total chat/chat/acme/acme-model/reasoning 12`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				acme + "response.finish_reasons=[stop] usage.cache_read.input_tokens=10 usage.input_tokens=80 usage.output_tokens=30 usage.reasoning.output_tokens=12 " +
					`asks "Say hello." says "Hello."`,
			},
		},
		{
			name: "a stream",
			more: `"stream":true`,
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text = []string{"Hello", " there", ", Ann"}
				acme.Holds = []mockai.Hold{holdAt(mockai.BeforeHeaders(), g[0]), holdAt(mockai.AfterPiece(1), g[1])}
				return acme, spare
			},
			end: func(u *underway) {
				u.after(0, 20*time.Millisecond)
				u.heard()
				u.after(1, 30*time.Millisecond)
			},
			status: http.StatusOK,
			usage:  `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", `"input":2,"output":3`, "0.000028") + `]}]`,
			moved: `
				cost_total chat/chat/acme/acme-model//USD 2.8e-05
				request_duration_seconds chat/acme/acme-model 1x 0.05
				settlements_total acme/acme-model 1
				time_per_output_chunk_seconds chat/acme/acme-model 3x 0.03
				time_to_first_token_seconds chat/acme/acme-model 1x 0.02
				tokens_total chat/chat/acme/acme-model/input 2
				tokens_total chat/chat/acme/acme-model/output 3`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				acme + `request.stream=true response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=3 asks "Say hello." says "Hello there, Ann"`,
			},
		},
		{
			name: "a stream that the client leaves",
			more: `"stream":true`,
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text, acme.Holds = []string{"Hello", " there"}, []mockai.Hold{holdAt(mockai.AfterPiece(1), g[0])}
				return acme, spare
			},
			end: func(u *underway) {
				u.heard()
				u.n.clk.Advance(time.Second)
				u.leave()
			},
			status: http.StatusOK,
			usage:  `[{"aimodel":"chat","attempts":[` + attempted("acme", "disconnect", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 1
				time_per_output_chunk_seconds chat/acme/acme-model 1x 0
				time_to_first_token_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/disconnect 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				acme + `request.stream=true response.finish_reasons=[error] asks "Say hello." says "Hello"`,
			},
		},
		{
			name:       "a stream that the provider breaks off, which has counted the prompt",
			candidates: []string{"spare"},
			more:       `"stream":true`,
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				spare.Text, spare.Fault = []string{"Hello", " there"}, broken
				return acme, spare
			},
			status: http.StatusOK, code: "RZ-AI-009",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("spare", "interrupted", `"input":2,"output":1`, "") + `]}]`,
			moved: `
				request_duration_seconds chat/spare/spare-model 1x 0
				time_per_output_chunk_seconds chat/spare/spare-model 1x 0
				time_to_first_token_seconds chat/spare/spare-model 1x 0
				tokens_total chat/chat/spare/spare-model/input 2
				tokens_total chat/chat/spare/spare-model/output 1
				unpriced_requests_total chat/spare/spare-model 1
				usage_missing_total spare/spare-model/interrupted 1`,
			spans: []string{
				"server: candidates=[chat/spare] request.model=chat",
				spare + `request.stream=true response.finish_reasons=[error] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "Hello there"`,
			},
		},
		{
			name: "a stream over the output that it may have",
			more: `"stream":true`,
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text = append([]string{"hello"}, slices.Repeat([]string{" hello"}, 60)...)
				acme.Holds = []mockai.Hold{holdAt(mockai.AfterPiece(50), g[0])}
				return acme, spare
			},
			status: http.StatusOK, code: "RZ-AI-008",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "interrupted", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 0
				time_per_output_chunk_seconds chat/acme/acme-model 45x 0
				time_to_first_token_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/interrupted 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				acme + `request.stream=true response.finish_reasons=[error] asks "Say hello." says "` + strings.TrimPrefix(strings.Repeat(" hello", 45), " ") + `"`,
			},
		},
		{
			name: "a stream at the deadline of a Drain",
			more: `"stream":true`,
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text, acme.Holds = []string{"Hello", " there"}, []mockai.Hold{holdAt(mockai.AfterPiece(1), g[0])}
				return acme, spare
			},
			end: func(u *underway) {
				u.heard()
				u.n.ended(u.n.t.Context())
			},
			status: http.StatusOK, code: codeDrain,
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "interrupted", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 0
				time_per_output_chunk_seconds chat/acme/acme-model 1x 0
				time_to_first_token_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/interrupted 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				acme + `request.stream=true response.finish_reasons=[error] asks "Say hello." says "Hello"`,
			},
		},
		{
			name:  "a stream at the timeout of the Route",
			route: "timeout: 9m",
			more:  `"stream":true`,
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text, acme.Holds = []string{"Hello", " there"}, []mockai.Hold{holdAt(mockai.AfterPiece(1), g[0])}
				return acme, spare
			},
			end: func(u *underway) {
				u.heard()
				u.n.clk.Advance(9 * time.Minute)
			},
			status: http.StatusOK, code: "RZ-AI-009",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "interrupted", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 540
				time_per_output_chunk_seconds chat/acme/acme-model 1x 0
				time_to_first_token_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/interrupted 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				acme + `request.stream=true response.finish_reasons=[error] asks "Say hello." says "Hello"`,
			},
		},
		{
			name:     "the timeout of the Route before any answer",
			route:    "timeout: 9m",
			upstream: "retries: {attempts: 0}",
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Holds = []mockai.Hold{holdAt(mockai.BeforeHeaders(), g[0])}
				return acme, spare
			},
			end: func(u *underway) {
				if u.gates[0].Wait(u.n.t.Context(), 1) == nil {
					u.n.clk.Advance(9 * time.Minute)
				}
			},
			status: http.StatusGatewayTimeout, code: "RZ-UP-003",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "interrupted", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 540
				usage_missing_total acme/acme-model/interrupted 1`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", acme + asks},
		},
		{
			name: "a client that leaves before any answer",
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Holds = []mockai.Hold{holdAt(mockai.BeforeHeaders(), g[0])}
				return acme, spare
			},
			end: func(u *underway) {
				if u.gates[0].Wait(u.n.t.Context(), 1) == nil {
					u.leave()
				}
			},
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "disconnect", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/disconnect 1`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", acme + asks},
		},
		{
			name:     "a candidate that is too slow",
			upstream: "retries: {perTryTimeout: 5s}",
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Holds, spare.Text = []mockai.Hold{holdAt(mockai.BeforeHeaders(), g[0])}, []string{"Hi", "."}
				return acme, spare
			},
			end: func(u *underway) {
				if u.gates[0].Wait(u.n.t.Context(), 1) == nil {
					u.n.clk.Advance(5 * time.Second)
				}
			},
			status: http.StatusOK,
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "abandoned", "", "0") + "," +
				attempted("spare", "reported", `"input":2,"output":2`, "") + `]}]`,
			moved: `
				abandoned_attempts_total acme/acme-model 1
				fallbacks_total chat/acme/spare/pre_content 1
				request_duration_seconds chat/acme/acme-model 1x 5
				request_duration_seconds chat/spare/spare-model 1x 0
				settlements_total spare/spare-model 1
				tokens_total chat/chat/spare/spare-model/input 2
				tokens_total chat/chat/spare/spare-model/output 2
				unpriced_requests_total chat/spare/spare-model 1
				usage_missing_total acme/acme-model/abandoned 1`,
			spans: []string{
				"server: candidates=[chat/acme chat/spare] request.model=chat",
				strings.TrimSuffix(acme, " "),
				spare + `response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=2 asks "Say hello." says "Hi."`,
			},
		},
		{
			name:     "candidates that fail",
			upstream: "retries: {attempts: 0}",
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Failure, spare.Failure = mockai.Overloaded, mockai.RateLimited
				return acme, spare
			},
			status: http.StatusBadGateway, code: "RZ-AI-005",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "failed", "", "0") + "," + attempted("spare", "failed", "", "") + `]}]`,
			moved: `
				failed_attempts_total acme/acme-model/server_error 1
				failed_attempts_total spare/spare-model/rate_limit 1
				fallbacks_total chat/acme/spare/server_error 1
				request_duration_seconds chat/acme/acme-model 1x 0
				request_duration_seconds chat/spare/spare-model 1x 0`,
			spans: []string{"server: candidates=[chat/acme chat/spare] request.model=chat", strings.TrimSuffix(acme, " "), spare + asks},
		},
		{
			name:       "a candidate that cannot express the request",
			candidates: []string{"spare", "acme"},
			more:       `"seed":7`,
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text = []string{"Hello."}
				return acme, spare
			},
			status: http.StatusOK,
			usage:  `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", `"input":2,"output":1`, "0.000012") + `]}]`,
			moved: `
				cost_total chat/chat/acme/acme-model//USD 1.2e-05
				request_duration_seconds chat/acme/acme-model 1x 0
				settlements_total acme/acme-model 1
				tokens_total chat/chat/acme/acme-model/input 2
				tokens_total chat/chat/acme/acme-model/output 1
				unfit_candidates_total chat/spare/spare-model 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				"upstream in server",
				acme + `response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "Hello."`,
			},
		},
		{
			name:       "no candidate that can express the request",
			candidates: []string{"spare"},
			more:       `"seed":7`,
			status:     http.StatusBadRequest, code: "RZ-AI-002",
			usage: `[{"aimodel":"chat"}]`,
			moved: `unfit_candidates_total chat/spare/spare-model 1`,
			spans: []string{"server: request.model=chat", "upstream in server"},
		},
		{
			name: "a request that the provider refuses",
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Failure = mockai.Invalid
				return acme, spare
			},
			status: http.StatusBadRequest, code: "RZ-AI-011",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "failed", "", "0") + `]}]`,
			moved: `
				failed_attempts_total acme/acme-model/invalid_request 1
				request_duration_seconds chat/acme/acme-model 1x 0`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", acme + asks},
		},
		{
			name:    "an answer over maxResponseBodyBytes",
			gateway: ", limits: {maxResponseBodyBytes: 64}",
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text = []string{strings.Repeat("hello ", 20)}
				return acme, spare
			},
			status: http.StatusBadGateway, code: "RZ-AI-013",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "oversized", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/oversized 1`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", acme + `response.finish_reasons=[error] ` + asks},
		},
		{
			name:     "another try at the same candidate",
			upstream: `retries: {attempts: 1, retryOn: "response.status == 503"}`,
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Failure = mockai.Overloaded
				return acme, spare
			},
			again:  true,
			status: http.StatusOK,
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "failed", "", "0") + "," +
				attempted("acme", "reported", `"input":2,"output":1`, "0.000012") + `]}]`,
			moved: `
				cost_total chat/chat/acme/acme-model//USD 1.2e-05
				failed_attempts_total acme/acme-model/server_error 1
				request_duration_seconds chat/acme/acme-model 2x 0
				settlements_total acme/acme-model 1
				tokens_total chat/chat/acme/acme-model/input 2
				tokens_total chat/chat/acme/acme-model/output 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				strings.TrimSuffix(acme, " "),
				acme + `response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "Again."`,
			},
		},
		{
			name: "an answer without its usage",
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text, acme.UsageAt = []string{"Hello."}, mockai.UsageNever
				return acme, spare
			},
			status: http.StatusOK,
			usage:  `[{"aimodel":"chat","attempts":[` + attempted("acme", "none_reported", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/none_reported 1`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", acme + `response.finish_reasons=[stop] asks "Say hello." says "Hello."`},
		},
		{
			name:     "a prompt that a guardrail blocks",
			policies: []string{"guard"},
			docs:     []string{document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: words, denyList: [say hello]}]}}")},
			status:   http.StatusBadRequest, code: "RZ-AI-010",
			usage: `[{"aimodel":"chat","guardrails":[{"policy":"guard","phase":"onRequestBody","action":"block","detectors":["words"]}]}]`,
			moved: `guardrail_decisions_total guard/onRequestBody/block 1`,
			spans: []string{"server: request.model=chat"},
		},
		{
			name:     "an answer that a guardrail blocks",
			policies: []string{"guard"},
			docs:     []string{document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: words, denyList: [secret]}]}}")},
			answers: func([2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text = []string{"The secret is out."}
				return acme, spare
			},
			status: http.StatusBadRequest, code: "RZ-AI-010",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", `"input":2,"output":1`, "0.000012") +
				`],"guardrails":[{"policy":"guard","phase":"onResponse","action":"block","detectors":["words"]}]}]`,
			moved: `
				cost_total chat/chat/acme/acme-model//USD 1.2e-05
				guardrail_decisions_total guard/onResponse/block 1
				request_duration_seconds chat/acme/acme-model 1x 0
				settlements_total acme/acme-model 1
				tokens_total chat/chat/acme/acme-model/input 2
				tokens_total chat/chat/acme/acme-model/output 1`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", acme + `response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 ` + asks},
		},
		{
			name:     "a stream that a guardrail ends",
			policies: []string{"guard"},
			docs:     []string{document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: words, denyList: [secret]}]}}")},
			more:     `"stream":true`,
			answers: func(g [2]*mockai.Gate) (acme, spare mockai.Answer) {
				acme.Text, acme.Holds = []string{"The ", "secret", " is out."}, []mockai.Hold{holdAt(mockai.AfterPiece(2), g[0])}
				return acme, spare
			},
			status: http.StatusOK, code: "RZ-AI-010",
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "interrupted", "", "0") +
				`],"guardrails":[{"policy":"guard","phase":"onChunk","action":"block","detectors":["words"]}]}]`,
			moved: `
				guardrail_decisions_total guard/onChunk/block 1
				request_duration_seconds chat/acme/acme-model 1x 0
				time_per_output_chunk_seconds chat/acme/acme-model 2x 0
				time_to_first_token_seconds chat/acme/acme-model 1x 0
				usage_missing_total acme/acme-model/interrupted 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				acme + `request.stream=true response.finish_reasons=[error] asks "Say hello." says "The "`,
			},
		},
		{
			name:     "a Token Budget without room",
			policies: []string{"budget"},
			docs:     []string{document("Policy", "budget", "{type: ai.token-budget, config: {limits: [{tokens: 10, window: 1h}]}}")},
			status:   http.StatusTooManyRequests, code: "RZ-AI-006",
			usage: `[{"aimodel":"chat"}]`,
			moved: `budget_decisions_total budget/denied 1`,
			spans: []string{"server: request.model=chat"},
		},
		{
			name:   "no candidate that may be asked",
			when:   `, when: "'x-tier' in request.headers"`,
			status: http.StatusServiceUnavailable, code: "RZ-AI-004",
			usage: `[{"aimodel":"chat"}]`,
			spans: []string{"server: request.model=chat"},
		},
		{
			name:   "a body that the decoder refuses",
			more:   `"n":2`,
			status: http.StatusBadRequest, code: "RZ-AI-002",
			usage: `[]`,
			spans: []string{"server"},
		},
		{
			name:   "a Node outside allowedRegions",
			model:  "allowedRegions: [eu-west-1]",
			status: http.StatusForbidden, code: "RZ-AI-015",
			usage: `[]`,
			spans: []string{"server"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, "us-east-1")
			n.gateway += tt.gateway
			n.accounts()
			u := &underway{n: n, gates: [2]*mockai.Gate{mockai.NewGate(), mockai.NewGate()}}
			if tt.answers != nil {
				first, second := tt.answers(u.gates)
				if tt.again {
					if err := n.mocks["acme"].Enqueue(mockai.Generate, first); err != nil {
						t.Fatal(err)
					}
					first = mockai.Answer{Text: []string{"Again."}}
				}
				n.answer("acme", first)
				n.answer("spare", second)
			}
			candidates := tt.candidates
			if candidates == nil {
				candidates = []string{"acme", "spare"}
			}
			model := strings.ReplaceAll(aiModel("chat", "captureContent: true, limits: {maxOutputTokens: 40}"+member(tt.model), candidates...), "-model}", "-model"+tt.when+"}")
			u.s = n.serve(append(tt.docs, model, aiUpstream(v1alpha1.AISurfaceOpenAI, tt.upstream, "chat"), aiRoute(tt.route, tt.policies...))...)
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			u.leave = leave
			u.c = n.liveDo(n.chatRequest(asking("chat", tt.more), tt.header...).WithContext(ctx))
			if tt.end != nil {
				tt.end(u)
			}
			got, _ := u.c.ends()
			if rec := n.record(); rec.Status != tt.status || rec.Code != tt.code {
				t.Errorf("the request ends with %d %q: %s, want %d %q", rec.Status, rec.Code, got, tt.status, tt.code)
			}
			if spoken, spans := answeredWith(got), n.tracer.Spans("upstream"); len(spans) > 0 {
				if _, _, output, _ := spans[len(spans)-1].Texts(); spokenIn(t, output) != spoken {
					t.Errorf("the span has the answer %q, and the client got %q", spokenIn(t, output), spoken)
				}
			}
			if got := n.logged(); got != tt.usage {
				t.Errorf("the access log has the usage records\n  %s\nwant\n  %s", got, tt.usage)
			}
			wantLines(t, "the metrics that have moved", n.moved(), sortedLines(tt.moved))
			wantLines(t, "the spans", n.traced(), tt.spans)
		})
	}
}

// TestTelemetryOfSteps: each step of a composition that calls a model has a usage record
// with its name and spans of its own, all in that of the request, whose virtual models
// stand on the server span only when they are one. The metrics count for the Route of the
// composition.
func TestTelemetryOfSteps(t *testing.T) {
	const path = "/v1/chat/completions"
	attempt := func(name, provider string) string {
		return "upstream in server: candidate=" + name + " operation.name=chat provider.name=" + provider + " provider=" + name + " request.model=" + name + "-model"
	}
	// Both answer, whether one after the other or at once.
	usageOfBoth := `[{"step":"first","aimodel":"quick","attempts":[` + attempted("acme", "failed", "", "0") + "," + attempted("spare", "reported", `"input":2,"output":1`, "") + `]},` +
		`{"step":"second","aimodel":"deep","attempts":[` + attempted("spare", "reported", `"input":2,"output":1`, "") + `]}]`
	const movedByBoth = `
		failed_attempts_total acme/acme-model/rate_limit 1
		fallbacks_total quick/acme/spare/rate_limit 1
		request_duration_seconds deep/spare/spare-model 1x 0
		request_duration_seconds quick/acme/acme-model 1x 0
		request_duration_seconds quick/spare/spare-model 1x 0
		settlements_total spare/spare-model 2
		tokens_total digest/deep/spare/spare-model/input 2
		tokens_total digest/deep/spare/spare-model/output 1
		tokens_total digest/quick/spare/spare-model/input 2
		tokens_total digest/quick/spare/spare-model/output 1
		unpriced_requests_total deep/spare/spare-model 1
		unpriced_requests_total quick/spare/spare-model 1`
	spansOfBoth := []string{
		"server: candidates=[quick/acme quick/spare deep/spare]",
		attempt("acme", "openai"),
		attempt("spare", "anthropic") + ` response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "From spare."`,
		attempt("spare", "anthropic") + ` response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "From spare."`,
	}
	for _, tt := range []struct {
		name  string
		mode  string
		steps []string
		// spare is the answer of the account that quick asks behind acme, and deep alone.
		spare        mockai.Answer
		status       int
		code         string
		usage, moved string
		spans        []string
	}{
		{
			name: "two models one after the other, of whom nobody reads the first", mode: "sequential",
			steps:  []string{modelStep("first", "quick", path, ""), modelStep("second", "deep", path, "")},
			spare:  mockai.Answer{Text: []string{"From spare."}},
			status: http.StatusOK,
			usage:  usageOfBoth, moved: movedByBoth, spans: spansOfBoth,
		},
		{
			name: "two models at once", mode: "aggregate",
			steps:  []string{modelStep("first", "quick", path, "group: first"), modelStep("second", "deep", path, "group: second")},
			spare:  mockai.Answer{Text: []string{"From spare."}},
			status: http.StatusOK,
			usage:  usageOfBoth, moved: movedByBoth, spans: spansOfBoth,
		},
		{
			name: "a step whose model has no answer, behind which no other one runs", mode: "sequential",
			steps:  []string{modelStep("first", "quick", path, ""), modelStep("second", "deep", path, "")},
			spare:  mockai.Answer{Text: []string{"From", " spare."}, Fault: &mockai.Fault{At: mockai.BeforeUsage(), Kind: mockai.Cut}},
			status: http.StatusBadGateway, code: "RZ-AI-005",
			usage: `[{"step":"first","aimodel":"quick","attempts":[` + attempted("acme", "failed", "", "0") + "," + attempted("spare", "interrupted", "", "") + `]}]`,
			moved: `
				failed_attempts_total acme/acme-model/rate_limit 1
				fallbacks_total quick/acme/spare/rate_limit 1
				request_duration_seconds quick/acme/acme-model 1x 0
				request_duration_seconds quick/spare/spare-model 1x 0
				unpriced_requests_total quick/spare/spare-model 1
				usage_missing_total spare/spare-model/interrupted 1`,
			spans: []string{
				"server: candidates=[quick/acme quick/spare] request.model=quick",
				attempt("acme", "openai"),
				attempt("spare", "anthropic") + ` response.finish_reasons=[error] asks "Say hello." says ""`,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, "")
			n.accounts()
			n.answer("acme", mockai.Answer{Failure: mockai.RateLimited})
			n.answer("spare", tt.spare)
			const model = "captureContent: true, limits: {maxOutputTokens: 40}"
			n.serve(
				aiModel("quick", model, "acme", "spare"), aiUpstreamNamed("quick", v1alpha1.AISurfaceOpenAI, "policies: [{name: ask-quick}]", "quick"), choosing("ask-quick", "quick"),
				aiModel("deep", model, "spare"), aiUpstreamNamed("deep", v1alpha1.AISurfaceOpenAI, "policies: [{name: ask-deep}]", "deep"), choosing("ask-deep", "deep"),
				stepRoute("POST", tt.mode, "", tt.steps...),
			)
			res := n.do(n.chatRequest(prompt))
			if rec := n.record(); res.Code != tt.status || rec.Code != tt.code {
				t.Errorf("%d %q: %s, want %d %q", res.Code, rec.Code, res.Body, tt.status, tt.code)
			}
			if got := n.logged(); got != tt.usage {
				t.Errorf("the access log has the usage records\n  %s\nwant\n  %s", got, tt.usage)
			}
			wantLines(t, "the metrics that have moved", n.moved(), sortedLines(tt.moved))
			spans := n.traced()
			if tt.mode == "aggregate" {
				// Its steps begin in any order.
				slices.Sort(spans)
				slices.Sort(tt.spans)
			}
			wantLines(t, "the spans", spans, tt.spans)
		})
	}
}

// TestTextBehindGuardrails: under captureContent the span of an attempt has the prompt
// that the provider has got and the answer that the client has got, as a guardrail has
// left both, in every API and streamed or not. What the guardrail has blocked or cut out is
// on no span, and nothing else that tells of the request has any of its text
// (docs/architecture/10-observability.md "Content capture").
func TestTextBehindGuardrails(t *testing.T) {
	const (
		found = "sk-live-4242"
		asked = "Is " + found + " from Zanzibar?"
		clean = "Who is from Zanzibar?"
	)
	pieces := []string{"She is from Timbuktu, sk-", "live-42", "42 is not."}
	for _, surface := range []struct {
		name    string
		surface v1alpha1.AISurface
		dialect v1alpha1.AIDialect
		path    string
	}{
		{"façade", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectOpenAI, "/v1/chat/completions"},
		{"façade of another API", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectAnthropic, "/v1/chat/completions"},
		{"façade, Responses", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectOpenAI, "/v1/responses"},
		{"façade of another API, Responses", v1alpha1.AISurfaceOpenAI, v1alpha1.AIDialectAnthropic, "/v1/responses"},
		{"native API", v1alpha1.AISurfaceNative, v1alpha1.AIDialectAnthropic, "/v1/messages"},
	} {
		for _, tt := range []struct {
			name string
			// action and streaming are those of the guardrail, which looks for the text found.
			action, streaming string
			stream            bool
			prompt, code      string
			// asks and says are what the span has.
			asks, says string
		}{
			{"a document with a redaction", "redact", "incremental", false, asked, "", "Is █ from Zanzibar?", "She is from Timbuktu, █ is not."},
			{"a stream with a redaction", "redact", "incremental", true, asked, "", "Is █ from Zanzibar?", "She is from Timbuktu, █ is not."},
			{"a stream that is held, with a redaction", "redact", "buffer", true, asked, "", "Is █ from Zanzibar?", "She is from Timbuktu, █ is not."},
			{"a blocked prompt", "block", "incremental", false, asked, "RZ-AI-010", "", ""},
			{"a blocked document", "block", "incremental", false, clean, "RZ-AI-010", clean, ""},
			{"a stream that is blocked on its way", "block", "incremental", true, clean, "RZ-AI-010", clean, "She is from Timbuktu, "},
			{"a stream that is held, and blocked", "block", "buffer", true, clean, "RZ-AI-010", clean, ""},
			{"a document with a flag", "flag", "incremental", false, asked, "", asked, strings.Join(pieces, "")},
			{"a stream with a flag", "flag", "incremental", true, asked, "", asked, strings.Join(pieces, "")},
		} {
			t.Run(surface.name+", "+tt.name, func(t *testing.T) {
				n := newMeteredNode(t, "")
				acme := n.provider("acme", surface.dialect, "")
				n.answer("acme", mockai.Answer{Text: pieces})
				n.serve(aiModel("chat", "captureContent: true, limits: {maxOutputTokens: 40}", "acme"), aiUpstream(surface.surface, "", "chat"), aiRoute("", "guard"),
					document("Policy", "guard", `{type: ai.guardrail, config: {action: `+tt.action+`, streaming: `+tt.streaming+`, detectors: [{name: keys, pattern: "sk-live-[0-9]{4}"}]}}`))
				tapped := subscribe(t, n.kit)
				body := `{"model":"chat","max_tokens":40,"stream":%v,"messages":[{"role":"user","content":%q}]}`
				if surface.path == "/v1/responses" {
					body = `{"model":"chat","stream":%v,"input":%q}`
				}
				r := n.chatRequest(fmt.Sprintf(body, tt.stream, tt.prompt), "Anthropic-Version", "2023-06-01")
				r.URL.Path = surface.path
				res := n.do(r)
				rec := n.record()
				if rec.Code != tt.code {
					t.Errorf("the request ends with %q: %d %s, want %q", rec.Code, res.Code, res.Body, tt.code)
				}
				if got := answeredWith(res.Body.String()); got != tt.says {
					t.Errorf("the client has got %q, want %q", got, tt.says)
				}
				got := ""
				for _, c := range acme.Calls() {
					got += string(c.Body)
				}
				if tt.asks == "" && got != "" || !strings.Contains(got, tt.asks) || strings.Contains(got, found) != strings.Contains(tt.asks, found) {
					t.Errorf("the provider has got %s, want the prompt %q", got, tt.asks)
				}
				told := fmt.Sprintf("%+v\n%q\n", rec, n.moved())
				for _, s := range n.tracer.Spans("") {
					asks, says := "", ""
					if s.Kind == "upstream" {
						asks, says = tt.asks, tt.says
					}
					if system, input, output, _ := s.Texts(); system != "" || spokenIn(t, input) != asks || spokenIn(t, output) != says {
						t.Errorf("the %s span has the text %q %q %q, want the prompt %q and the answer %q", s.Kind, system, input, output, asks, says)
					}
					told += fmt.Sprintf("%q %q %s %s\n", s.Attributes(), s.Events, s.Code, s.Error)
				}
				<-tapped.lines
				told += tapped.String()
				for _, text := range []string{"sk-live", "Zanzibar", "Timbuktu"} {
					if strings.Contains(told, text) || n.logs.has(text) {
						t.Errorf("%q is in what else tells of the request: %s", text, told)
					}
				}
			})
		}
	}
}

// TestIncompleteCaptures: under captureContent the Node counts each model call whose span
// lacks text, by the reason: a text that is longer than an attribute may be, or no room for
// it in the budget (docs/architecture/10-observability.md "Content capture").
func TestIncompleteCaptures(t *testing.T) {
	const capture = "captureContent: true, "
	long := strings.Repeat("Say it all. ", 4<<10)
	for _, tt := range []struct {
		name, model, prompt string
		// full says that other spans hold all the text that the budget has room for.
		full bool
		want []string
	}{
		{"a text that fits", capture, "Say hello.", false, nil},
		{"a long text", capture, long, false, []string{"incomplete_captures_total size_limit 1"}},
		{"no room", capture, long, true, []string{"incomplete_captures_total buffer_budget 1"}},
		{"no room for a text that nobody wants", "", long, true, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, "")
			n.accounts()
			n.serve(aiModel("chat", tt.model+"limits: {maxOutputTokens: 40}", "acme"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "chat"), aiRoute(""))
			if share := n.budget.Effective() / 16; tt.full {
				if err := n.budget.ReserveCapture(share, 0); err != nil {
					t.Fatal(err)
				}
				defer n.budget.ReleaseCapture(share, 0)
			}
			if res := n.do(n.chatRequest(fmt.Sprintf(`{"model":"chat","messages":[{"role":"user","content":%q}]}`, tt.prompt))); res.Code != http.StatusOK {
				t.Fatalf("%d %s", res.Code, res.Body)
			}
			got := slices.DeleteFunc(n.moved(), func(line string) bool { return !strings.HasPrefix(line, "incomplete_captures_total") })
			wantLines(t, "the calls whose span lacks text", got, tt.want)
		})
	}
}

// TestTapOfModelCalls: the /tap event of a request that called a model provider has, beside
// the sizes of its bodies, the input tokens that the providers reported for it, those of the
// Prompt Cache included, and the output tokens, reasoning included. The event of any other
// request has no such counts (docs/architecture/03-data-plane.md "Admin endpoints").
func TestTapOfModelCalls(t *testing.T) {
	const llm = v1alpha1.AISurfaceOpenAI
	used := mockai.Answer{Text: []string{"Hello."}, Usage: &ai.Usage{Input: 70, CacheRead: 10, Output: 30, Reasoning: 12}}
	for _, tt := range []struct {
		name string
		docs []string
		// body is that of the request, asking the model chat unless it is given.
		body string
		// acme is the answer of the first account, used unless it is given.
		acme          *mockai.Answer
		status        int
		called        bool
		input, output int64
	}{
		{name: "an answer", status: http.StatusOK, called: true, input: 80, output: 30},
		{name: "a stream", body: asking("chat", `"stream":true`), status: http.StatusOK, called: true, input: 80, output: 30},
		{name: "an answer of the second candidate", acme: &mockai.Answer{Failure: mockai.Overloaded}, status: http.StatusOK, called: true, input: 7, output: 5},
		{name: "an answer without usage", acme: &mockai.Answer{UsageAt: mockai.UsageNever}, status: http.StatusOK, called: true},
		{
			name: "two steps", docs: []string{stepRoute("POST", "aggregate", "", modelStep("a", "llm", "/v1/chat/completions", "group: a"), modelStep("b", "llm", "/v1/chat/completions", "group: b"))},
			status: http.StatusOK, called: true, input: 160, output: 60,
		},
		{name: "a model that the Upstream does not have", body: asking("other", ""), status: http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, "")
			n.accounts()
			if tt.acme == nil {
				tt.acme = &used
			}
			n.answer("acme", *tt.acme)
			n.answer("spare", mockai.Answer{Usage: &ai.Usage{Input: 7, Output: 5}})
			if tt.docs == nil {
				tt.docs = []string{aiRoute("")}
			}
			if tt.body == "" {
				tt.body = asking("chat", "")
			}
			n.serve(append(tt.docs, aiModel("chat", "limits: {maxOutputTokens: 40}", "acme", "spare"), aiUpstream(llm, "", "chat"))...)
			tapped := subscribe(t, n.kit)
			res := n.do(n.chatRequest(tt.body))
			if res.Code != tt.status {
				t.Fatalf("%d %s, want %d", res.Code, res.Body, tt.status)
			}
			size := int64(res.Body.Len())
			<-tapped.lines
			var got adminapi.TapEvent
			if err := json.Unmarshal([]byte(tapped.String()), &got); err != nil {
				t.Fatal(err)
			}
			if got.RequestBytes != int64(len(tt.body)) || got.ResponseBytes != size {
				t.Errorf("the event has %d and %d bytes, want %d and %d", got.RequestBytes, got.ResponseBytes, len(tt.body), size)
			}
			switch {
			case (got.InputTokens != nil) != tt.called || (got.OutputTokens != nil) != tt.called:
				t.Errorf("the event %s counts tokens, want: %t", tapped, tt.called)
			case tt.called && (*got.InputTokens != tt.input || *got.OutputTokens != tt.output):
				t.Errorf("the event has %d input and %d output tokens, want %d and %d", *got.InputTokens, *got.OutputTokens, tt.input, tt.output)
			}
		})
	}
}

// TestToolThatAsksAModel: a tool of an MCP Server whose Route asks a model is an internal
// request, whose Node is held to the allowedRegions of the model as for any request. On
// one elsewhere, or without a Region, no provider hears of it, and the caller reads the
// refusal in the result of the tool (docs/architecture/06-ai-llm-gateway.md "Data
// residency routing" and "MCP Server"). Its usage is in the access record of its own, and
// its spans are in one of its own, which is a child of that of the call.
func TestToolThatAsksAModel(t *testing.T) {
	const (
		ran    = "mcp_messages_total tools/tools/call/2025-06-18 1\n mcp_tool_duration_seconds tools/ask 1x 0\n"
		failed = ran + "mcp_tool_errors_total tools/ask 1"
		tool   = "filter in server: operation.name=execute_tool tool.name=ask"
	)
	for _, tt := range []struct {
		name, region string
		// text is in the result of the tool.
		text, code   string
		usage, moved string
		spans        []string
	}{
		{
			name: "a Region of the list", region: "eu-west-1", text: "Hello from the mock",
			usage: `[{"step":"ask","aimodel":"bound","attempts":[` + attempted("acme", "reported", `"input":2,"output":4`, "0.000036") + `]}]`,
			moved: ran + `
				cost_total digest/bound/acme/acme-model//USD 3.6e-05
				request_duration_seconds bound/acme/acme-model 1x 0
				settlements_total acme/acme-model 1
				tokens_total digest/bound/acme/acme-model/input 2
				tokens_total digest/bound/acme/acme-model/output 4`,
			spans: []string{
				"server", tool, "server in filter: candidates=[bound/acme] request.model=bound",
				"upstream in server: candidate=acme operation.name=chat provider.name=openai provider=acme request.model=acme-model " +
					`response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=4 asks "Say hello." says "Hello from the mock"`,
			},
		},
		{name: "another Region", region: "us-east-1", text: "HTTP 403 Forbidden\n\n{", code: "RZ-AI-015", usage: "[]", moved: failed, spans: []string{"server", tool, "server in filter"}},
		{name: "no Region", text: "HTTP 403 Forbidden\n\n{", code: "RZ-AI-015", usage: "[]", moved: failed, spans: []string{"server", tool, "server in filter"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, tt.region)
			n.accounts()
			n.serve(
				aiModel("bound", "captureContent: true, allowedRegions: [eu-west-1]", "acme"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "bound"),
				document("Route", "digest", `{match: {hosts: [tools.example], path: {exact: /ask}, methods: [POST]}, composition: {mode: sequential, steps: [`+modelStep("ask", "llm", "/v1/chat/completions", "")+`]}}`),
				document("Route", "mcp", "{match: {path: {exact: /mcp}}, policies: [{name: tools}]}"),
				document("Policy", "tools", "{type: ai.mcp, config: {serverName: models, tools: [{name: ask, route: digest, description: Asks a model., inputSchema: {type: object}}]}}"),
			)
			r := n.chatRequest(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask","arguments":`+asking("bound", "")+`}}`, "Mcp-Protocol-Version", "2025-06-18")
			r.URL.Path = "/mcp"
			res := n.do(r)
			var answer struct {
				Result struct {
					Content []struct{ Text string }
					IsError bool
				}
			}
			if err := json.Unmarshal(res.Body.Bytes(), &answer); err != nil || len(answer.Result.Content) != 1 {
				t.Fatalf("%d %s, want the result of the tool", res.Code, res.Body)
			}
			if got := answer.Result; got.IsError != (tt.code != "") || !strings.Contains(got.Content[0].Text, tt.text) || !strings.Contains(got.Content[0].Text, tt.code) {
				t.Errorf("the tool has the result %+v, want one with %q %s", got, tt.text, tt.code)
			}
			if calls := n.mocks["acme"].Calls(); tt.code != "" && len(calls) != 0 {
				t.Errorf("the provider has got %+v from this Region", calls)
			}
			records := map[string]string{}
			for _, rec := range n.alog.Records() {
				records[rec.Route] = rec.Code + " " + string(usage.Append(nil, rec.AI))
			}
			if want := map[string]string{"mcp": " []", "digest": tt.code + " " + tt.usage}; !maps.Equal(records, want) {
				t.Errorf("the access log has the codes and usage records %q, want %q", records, want)
			}
			wantLines(t, "the metrics that have moved", n.moved(), sortedLines(tt.moved))
			wantLines(t, "the spans", n.traced(), tt.spans)
			if s := n.tracer.Spans("server"); len(s) != 2 || s[1].Parent != s[0].ID {
				t.Errorf("the span of the internal request is no child of that of the call")
			}
		})
	}
}

// TestTelemetryOfModeration: a call that a guardrail makes of a provider account has a
// usage record of its own, which names no AIModel, and moves the metrics of the Route
// with an empty aimodel. It is no attempt, so it has no span, and its text is in none. A
// streamed answer makes no such call: the guardrail has one decision skip about it,
// whichever candidate gives it, and none about a stream that the client got nothing of.
func TestTelemetryOfModeration(t *testing.T) {
	const (
		asked    = `{"attempts":[{"provider":"side","model":"omni","settlement":"reported"}]}`
		skipped  = `"guardrails":[{"policy":"guard","phase":"onChunk","action":"skip","detectors":["omni"]}]`
		attempt  = "upstream in server: candidate=acme operation.name=chat provider.name=openai provider=acme request.model=acme-model "
		second   = "upstream in server: candidate=spare operation.name=chat provider.name=anthropic provider=spare request.model=spare-model "
		answered = "cost_total chat/chat/acme/acme-model//USD 1.2e-05\n request_duration_seconds chat/acme/acme-model 1x 0\n settlements_total acme/acme-model 1\n" +
			"tokens_total chat/chat/acme/acme-model/input 2\n tokens_total chat/chat/acme/acme-model/output 1\n"
	)
	for _, tt := range []struct {
		name string
		// more are further members of the body of the request, and fault is how the answer
		// of the first candidate breaks.
		more         string
		fault        *mockai.Fault
		side         mockai.Answer
		flag         string
		status       int
		code         string
		usage, moved string
		spans        []string
	}{
		{
			name: "nothing to object to", status: http.StatusOK,
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", `"input":2,"output":1`, "0.000012") + `]},` + asked + "," + asked + "]",
			moved: answered + `
				request_duration_seconds /side/omni 2x 0
				settlements_total side/omni 2
				unpriced_requests_total /side/omni 2`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", attempt + `response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "Hello."`},
		},
		{
			name: "a prompt that the provider flags", flag: "Say hello", status: http.StatusBadRequest, code: "RZ-AI-010",
			usage: `[{"aimodel":"chat","guardrails":[{"policy":"guard","phase":"onRequestBody","action":"block","detectors":["omni"]}]},` + asked + "]",
			moved: `
				guardrail_decisions_total guard/onRequestBody/block 1
				request_duration_seconds /side/omni 1x 0
				settlements_total side/omni 1
				unpriced_requests_total /side/omni 1`,
			spans: []string{"server: request.model=chat"},
		},
		{
			name: "a call that fails", side: mockai.Answer{Failure: mockai.Broken}, status: http.StatusServiceUnavailable, code: "RZ-AI-014",
			usage: `[{"aimodel":"chat"},{"attempts":[{"provider":"side","model":"omni","settlement":"failed"}]}]`,
			moved: `
				failed_attempts_total side/omni/server_error 1
				request_duration_seconds /side/omni 1x 0`,
			spans: []string{"server: request.model=chat"},
		},
		{
			name: "a stream", more: `"stream":true`, status: http.StatusOK,
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", `"input":2,"output":1`, "0.000012") + `],` + skipped + `},` + asked + "]",
			moved: answered + `
				guardrail_decisions_total guard/onChunk/skip 1
				request_duration_seconds /side/omni 1x 0
				settlements_total side/omni 1
				time_per_output_chunk_seconds chat/acme/acme-model 1x 0
				time_to_first_token_seconds chat/acme/acme-model 1x 0
				unpriced_requests_total /side/omni 1`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				attempt + `request.stream=true response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "Hello."`,
			},
		},
		{
			name: "a stream behind one that breaks off without content", more: `"stream":true`,
			fault: &mockai.Fault{At: mockai.BeforeContent(), Kind: mockai.Cut}, status: http.StatusOK,
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "interrupted", "", "0") + "," + attempted("spare", "reported", `"input":2,"output":1`, "") +
				`],` + skipped + `},` + asked + "]",
			moved: `
				fallbacks_total chat/acme/spare/pre_content 1
				guardrail_decisions_total guard/onChunk/skip 1
				request_duration_seconds /side/omni 1x 0
				request_duration_seconds chat/acme/acme-model 1x 0
				request_duration_seconds chat/spare/spare-model 1x 0
				settlements_total side/omni 1
				settlements_total spare/spare-model 1
				time_to_first_token_seconds chat/spare/spare-model 1x 0
				tokens_total chat/chat/spare/spare-model/input 2
				tokens_total chat/chat/spare/spare-model/output 1
				unpriced_requests_total /side/omni 1
				unpriced_requests_total chat/spare/spare-model 1
				usage_missing_total acme/acme-model/interrupted 1`,
			spans: []string{
				"server: candidates=[chat/acme chat/spare] request.model=chat",
				attempt + `request.stream=true response.finish_reasons=[error]`,
				second + `request.stream=true response.finish_reasons=[stop] usage.input_tokens=2 usage.output_tokens=1 asks "Say hello." says "Hello."`,
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, "")
			n.accounts()
			n.answer("acme", mockai.Answer{Text: []string{"Hello."}, Fault: tt.fault})
			n.answer("spare", mockai.Answer{Text: []string{"Hello."}})
			side := n.provider("side", v1alpha1.AIDialectOpenAI, "")
			if err := side.SetAnswer(mockai.Moderate, tt.side); err != nil {
				t.Fatal(err)
			}
			if tt.flag != "" {
				if err := side.Flag(tt.flag, "violence"); err != nil {
					t.Fatal(err)
				}
			}
			n.serve(aiModel("chat", "captureContent: true, limits: {maxOutputTokens: 40}", "acme", "spare"), aiUpstream(v1alpha1.AISurfaceOpenAI, "", "chat"), aiRoute("", "guard"),
				document("Policy", "guard", "{type: ai.guardrail, config: {detectors: [{name: omni, moderation: {provider: side, model: omni}}]}}"))
			res := n.do(n.chatRequest(asking("chat", tt.more)))
			if rec := n.record(); res.Code != tt.status || rec.Code != tt.code {
				t.Errorf("%d %q: %s, want %d %q", res.Code, rec.Code, res.Body, tt.status, tt.code)
			}
			if got := n.logged(); got != tt.usage {
				t.Errorf("the access log has the usage records\n  %s\nwant\n  %s", got, tt.usage)
			}
			wantLines(t, "the metrics that have moved", n.moved(), sortedLines(tt.moved))
			wantLines(t, "the spans", n.traced(), tt.spans)
		})
	}
}

// TestTelemetryOfOtherOperations: embeddings have a price and tokens like a completion,
// but no reason to stop and no text on their span. A list of models that a provider gives
// costs nothing, and its span has the names of the Bundle alone, for the conventions know
// no such operation. A list that the Node gives itself is no call.
func TestTelemetryOfOtherOperations(t *testing.T) {
	for _, tt := range []struct {
		name         string
		surface      v1alpha1.AISurface
		request      func(ctx context.Context) *http.Request
		usage, moved string
		spans        []string
	}{
		{
			name: "embeddings", surface: v1alpha1.AISurfaceOpenAI,
			request: func(ctx context.Context) *http.Request {
				r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"chat","input":"Say hello."}`))
				r.Header.Set("Content-Type", "application/json")
				return r
			},
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", `"input":2`, "0.000004") + `]}]`,
			moved: `
				cost_total chat/chat/acme/acme-model//USD 4e-06
				request_duration_seconds chat/acme/acme-model 1x 0
				settlements_total acme/acme-model 1
				tokens_total chat/chat/acme/acme-model/input 2`,
			spans: []string{
				"server: candidates=[chat/acme] request.model=chat",
				"upstream in server: candidate=acme operation.name=embeddings provider.name=openai provider=acme request.model=acme-model usage.input_tokens=2",
			},
		},
		{
			name: "the models of the provider", surface: v1alpha1.AISurfaceNative,
			request: func(ctx context.Context) *http.Request {
				return httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/models", http.NoBody)
			},
			usage: `[{"aimodel":"chat","attempts":[` + attempted("acme", "reported", "", "0") + `]}]`,
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 0
				settlements_total acme/acme-model 1`,
			spans: []string{"server: candidates=[chat/acme] request.model=chat", "upstream in server: candidate=acme provider=acme"},
		},
		{
			name: "the models of the Upstream", surface: v1alpha1.AISurfaceOpenAI,
			request: func(ctx context.Context) *http.Request {
				return httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/models", http.NoBody)
			},
			usage: "[]",
			spans: []string{"server"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, "")
			n.accounts()
			n.serve(aiModel("chat", "captureContent: true", "acme"), aiUpstream(tt.surface, "", "chat"), aiRoute(""))
			if res := n.do(tt.request(t.Context())); res.Code != http.StatusOK {
				t.Errorf("%d %s, want an answer", res.Code, res.Body)
			}
			if got := n.logged(); got != tt.usage {
				t.Errorf("the access log has the usage records\n  %s\nwant\n  %s", got, tt.usage)
			}
			wantLines(t, "the metrics that have moved", n.moved(), sortedLines(tt.moved))
			wantLines(t, "the spans", n.traced(), tt.spans)
		})
	}
}

// TestTelemetryOfRevalidation: what the Response Cache asks of a model again is no request
// of a client. The metrics count its attempts, for no Consumer, as the provider wants to be
// paid for them, and the access log has no record of it
// (docs/architecture/10-observability.md "Usage in the access log").
func TestTelemetryOfRevalidation(t *testing.T) {
	const reported = `
		cost_total digest/chat/acme/acme-model//USD 0.000404
		request_duration_seconds chat/acme/acme-model 1x 0
		settlements_total acme/acme-model 1
		tokens_total digest/chat/acme/acme-model/input 2
		tokens_total digest/chat/acme/acme-model/output 50`
	for _, tt := range []struct {
		name, route, upstream string
		answer                mockai.Answer
		// read reads the response, whose end the worker does not always wait for.
		read  func(r io.Reader) error
		fails bool
		moved string
	}{
		{
			name: "a composition", route: "digest", answer: mockai.Answer{Text: []string{"Hello."}, Usage: &ai.Usage{Input: 2, Output: 50}},
			read:  func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err },
			moved: reported,
		},
		{
			name: "a composition whose answer nobody reads", route: "digest", answer: mockai.Answer{Text: []string{"Hello."}, Usage: &ai.Usage{Input: 2, Output: 50}},
			read:  func(io.Reader) error { return nil },
			moved: reported,
		},
		{
			name: "a composition whose model has no answer", route: "digest", answer: mockai.Answer{Failure: mockai.Broken}, fails: true,
			moved: `
				failed_attempts_total acme/acme-model/server_error 1
				request_duration_seconds chat/acme/acme-model 1x 0`,
		},
		{
			name: "the models of the provider of an AI Route", route: "chat", upstream: "theirs",
			read: func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err },
			moved: `
				request_duration_seconds chat/acme/acme-model 1x 0
				settlements_total acme/acme-model 1`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newMeteredNode(t, "")
			n.accounts()
			n.answer("acme", tt.answer)
			n.serve(aiModel("chat", "", "acme"),
				aiUpstreamNamed("ours", v1alpha1.AISurfaceOpenAI, "retries: {attempts: 0}, policies: [{name: ask-chat}]", "chat"), choosing("ask-chat", "chat"),
				aiUpstreamNamed("theirs", v1alpha1.AISurfaceNative, "", "chat"),
				document("Route", "chat", "{match: {path: {prefix: /v1/}, methods: [GET]}, upstreams: [{name: theirs}]}"),
				stepRoute("POST", "sequential", "", modelStep("ask", "ours", "/v1/chat/completions", "")),
			)
			p, err := replay.New(replay.Deps{
				Snapshots: n.holder, Units: n.units, Tracer: n.tracer, Clock: n.clk,
				Exchanges: exchange.NewPool(exchange.Deps{Budget: n.budget, Decoder: n.tools.cel}),
				Executor:  executor.New(executor.Deps{Clock: n.clk, Tracer: n.tracer}),
			})
			if err != nil {
				t.Fatal(err)
			}
			request := n.chatRequest(prompt)
			if tt.upstream != "" {
				request = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", http.NoBody)
			}
			resp, _, err := p.Replay(t.Context(), tt.route, tt.upstream, "", request)
			if tt.fails != (err != nil) {
				t.Fatalf("Replay = %v, want an error %t", err, tt.fails)
			}
			if err == nil {
				if err := tt.read(resp.Body); err != nil || resp.StatusCode != http.StatusOK {
					t.Errorf("the replay has got %d (%v)", resp.StatusCode, err)
				}
				_ = resp.Body.Close()
			}
			wantLines(t, "the metrics that have moved", n.moved(), sortedLines(tt.moved))
			if got := n.alog.Records(); len(got) != 0 {
				t.Errorf("the access log has the records %+v, want none", got)
			}
		})
	}
}
