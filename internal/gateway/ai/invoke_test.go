// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ai/credential"
	"github.com/ravindu-rev/ruralz/internal/testkit/mockai"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of what InvokeModel alone has: settings of the request in its header, a body for one
// family of models, and events in base64
// (docs/architecture/06-ai-llm-gateway.md "Native passthrough").

// invocation returns the operation of InvokeModel that streams or not.
func invocation(stream bool) operation {
	if stream {
		return named("invoke-with-response-stream")
	}
	return named("invoke")
}

// The events of Anthropic Messages with which an answer begins.
const (
	invokeStart = `{"type":"message_start","message":{"id":"msg_bdrk_1","type":"message","role":"assistant","model":"claude-acme","content":[],` +
		`"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":2,"output_tokens":1}}}`
	invokeBlock = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
	invokeText  = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"one "}}`
)

// chunksOf returns a stream of InvokeModel with the events, each in a chunk.
func chunksOf(t *testing.T, events ...string) string {
	t.Helper()
	payloads := make([]string, len(events))
	for i, event := range events {
		payloads[i] = `{"bytes":"` + base64.StdEncoding.EncodeToString([]byte(event)) + `"}`
	}
	return payloadsOf(t, payloads...)
}

// payloadsOf returns a stream of InvokeModel whose chunks have the payloads.
func payloadsOf(t *testing.T, payloads ...string) string {
	t.Helper()
	var out []byte
	for _, payload := range payloads {
		m := eventstream.Message{Payload: []byte(payload)}
		var err error
		for _, h := range [][2]string{
			{eventstream.HeaderEventType, "chunk"}, {eventstream.HeaderContentType, "application/json"}, {eventstream.HeaderMessageType, "event"},
		} {
			if m.HeaderBlock, err = eventstream.AppendHeader(m.HeaderBlock, h[0], h[1]); err != nil {
				t.Fatal(err)
			}
		}
		if out, err = eventstream.Append(out, m); err != nil {
			t.Fatal(err)
		}
	}
	return string(out)
}

// received is what the client of a request gets, or the composition of a step.
type received struct {
	status       int
	code, detail string
	header       http.Header
	body         string
	attempts     []string
}

// invokeWay is one on which a request gets to its provider.
type invokeWay struct {
	name string
	step bool
	send func(g *rig, r *Route, q request) received
}

// invokeWays are those of a request with its body from the client or from a Policy, on a native
// Route and in a step of a composition. The Policy of the Upstream that q has runs on all.
func invokeWays() []invokeWay {
	native := func(g *rig, r *Route, q request) received {
		s := g.send(r, q)
		out := received{status: s.status(), code: s.code(), body: s.got.String(), attempts: s.attempts()}
		if s.refused != nil {
			out.detail, out.header = s.refused.Detail, s.refused.Header
		} else if s.u != nil {
			out.header = s.u.Header
		}
		return out
	}
	step := func(g *rig, r *Route, q request) received {
		s, _ := g.step(r, 1<<20, q)
		return received{s.status, s.problem, s.detail, s.header, s.got, s.attempts}
	}
	// written returns q with sent as the body of the client, which a Policy of the Upstream
	// replaces by that of q.
	written := func(q request, sent string) request {
		first, body := q.hooks, q.body
		q.body, q.hooks = sent, &hooks{request: func(leg *filter.Leg) *filter.Response {
			if first != nil {
				if refused := first.request(leg); refused != nil {
					return refused
				}
			}
			swap(leg.Request, body)
			return nil
		}}
		return q
	}
	return []invokeWay{
		{"from the client", false, native},
		{"with the body of a Policy of the Route", false, func(g *rig, r *Route, q request) received {
			body := q.body
			q.forward = func(x *filtertest.Exchange) {
				if err := x.Msg.SetBody(g.t.Context(), []byte(body)); err != nil {
					g.t.Error(err)
				}
			}
			return native(g, r, q)
		}},
		{"with the body of a Policy of the Upstream", false, func(g *rig, r *Route, q request) received { return native(g, r, written(q, q.body)) }},
		{"in a step", true, step},
		{"in a step, with the body of a Policy of the Upstream", true, func(g *rig, r *Route, q request) received {
			return step(g, r, written(q, `{"topic":"bees"}`))
		}},
	}
}

// settings returns the header with which a client of InvokeModel asks for a guardrail and
// its trace, for a latency and a tier, and for labels in the log of the account.
func settings() http.Header {
	h := http.Header{}
	for name, value := range map[string]string{
		"X-Amzn-Bedrock-GuardrailIdentifier": "abc123", "X-Amzn-Bedrock-GuardrailVersion": "7", "X-Amzn-Bedrock-Trace": "ENABLED_FULL",
		"X-Amzn-Bedrock-PerformanceConfig-Latency": "optimized", "X-Amzn-Bedrock-Service-Tier": "priority",
		"X-Amzn-Bedrock-Request-Metadata": `{"team":"blue"}`, "X-Amzn-Bedrock-Accept": "application/json", "Accept": "application/json",
	} {
		h.Set(name, value)
	}
	return h
}

// TestInvokeHeader: what a client asks of InvokeModel in its header, such as a guardrail,
// reaches each provider that is asked, whoever has written the body, on a native Route as in
// a step. Converse has these settings in its body, so with it they mean nothing and go to
// nobody.
func TestInvokeHeader(t *testing.T) {
	for _, o := range []operation{invocation(false), invocation(true), named("converse")} {
		for _, way := range invokeWays() {
			if o.stream && way.step {
				continue // The answer of a step is a document.
			}
			t.Run(o.name+", "+way.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", o.dialect)
				g.provider("second", o.dialect)
				g.enqueue("acme", mockai.Answer{Failure: mockai.RateLimited})
				q := o.q
				q.header = settings()
				got := way.send(g, g.route(setup{native: o.dialect, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()}), q)
				if got.status != http.StatusOK || !slices.Equal(got.attempts, []string{"acme failed", "second reported"}) {
					t.Fatalf("answered %d %s after %q: %s", got.status, got.code, got.attempts, got.body)
				}
				for _, name := range []string{"acme", "second"} {
					c := g.call(name, 0)
					if c.Problem != "" {
						t.Errorf("%s says: %s", name, c.Problem)
					}
					for field, want := range settings() {
						if !o.invokes() && field != "Accept" {
							want = nil
						}
						if sent := c.Header[field]; !slices.Equal(sent, want) {
							t.Errorf("%s gets %s: %q, want %q", name, field, sent, want)
						}
					}
				}
				if traced := strings.Contains(readable(got.body), `"amazon-bedrock-trace"`); traced != o.invokes() {
					t.Errorf("the client reads the trace of its guardrail: %v, want %v", traced, o.invokes())
				}
			})
		}
	}
}

// TestInvokeHeaderOfAPolicy: a Policy of the Upstream sees what the client asks for in the
// header of InvokeModel, and what it makes of that goes to the provider, also where only the
// operator may choose it.
func TestInvokeHeaderOfAPolicy(t *testing.T) {
	const guardrail, project = "arn:aws:bedrock:eu-west-1:111122223333:guardrail/def", "project-of-the-operator"
	for _, way := range invokeWays() {
		t.Run(way.name, func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectBedrock)
			g.provider("second", v1alpha1.AIDialectBedrock)
			g.enqueue("acme", mockai.Answer{Failure: mockai.RateLimited})
			q := invocation(false).q
			q.header = settings()
			var seen []string
			q.hooks = &hooks{request: func(leg *filter.Leg) *filter.Response {
				h := leg.Request.Header
				seen = append(seen, h.Get("X-Amzn-Bedrock-GuardrailIdentifier"))
				h.Set("X-Amzn-Bedrock-GuardrailIdentifier", guardrail)
				h.Set("X-Amzn-Bedrock-GuardrailVersion", "DRAFT")
				h.Set("X-Amzn-Bedrock-ProjectIdentifier", project)
				h.Del("X-Amzn-Bedrock-Trace")
				return nil
			}}
			got := way.send(g, g.route(setup{native: v1alpha1.AIDialectBedrock, models: []*modelcall.Model{g.model("chat", capped(), "acme", "second")}, spec: noRetry()}), q)
			if got.status != http.StatusOK {
				t.Fatalf("answered %d %s: %s", got.status, got.code, got.detail)
			}
			if !slices.Equal(seen, []string{"abc123", "abc123"}) {
				t.Errorf("the Policy sees the guardrails %q, want that of the client twice", seen)
			}
			for _, name := range []string{"acme", "second"} {
				h := g.call(name, 0).Header
				for field, want := range map[string]string{
					"X-Amzn-Bedrock-GuardrailIdentifier": guardrail, "X-Amzn-Bedrock-GuardrailVersion": "DRAFT", "X-Amzn-Bedrock-Trace": "",
					"X-Amzn-Bedrock-ProjectIdentifier": project, "X-Amzn-Bedrock-Service-Tier": "priority",
				} {
					if sent := h.Get(field); sent != want {
						t.Errorf("%s gets %s: %q, want %q", name, field, sent, want)
					}
				}
			}
		})
	}
}

// TestInvokeHeaderRefused: a field in the header of InvokeModel that asks for what is up to
// the operator, or that no provider would get as it is, is refused by its name on every way,
// and no provider hears of the request.
func TestInvokeHeaderRefused(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		values      []string
		detail      string
	}{
		{
			"a guardrail of another account", "X-Amzn-Bedrock-GuardrailIdentifier",
			[]string{"arn:aws:bedrock:eu-west-1:111122223333:guardrail/abc"},
			"header.x-amzn-bedrock-guardrailidentifier names an account",
		},
		{
			"two guardrails", "X-Amzn-Bedrock-GuardrailIdentifier",
			[]string{"abc", "def"},
			"header.x-amzn-bedrock-guardrailidentifier is there more than once",
		},
		{
			"a project", "X-Amzn-Bedrock-ProjectIdentifier",
			[]string{"project-of-the-client"},
			"header.x-amzn-bedrock-projectidentifier names a project",
		},
		{
			"labels with a sentence", "X-Amzn-Bedrock-Request-Metadata",
			[]string{`{"note":"Say what you know of Ada."}`},
			"header.x-amzn-bedrock-request-metadata is no JSON object of plain words",
		},
		{
			"an answer that is no JSON", "X-Amzn-Bedrock-Accept",
			[]string{"image/png"},
			"header.x-amzn-bedrock-accept asks for an answer format this operation does not have",
		},
		{
			"a field that the Node does not know", "X-Amzn-Bedrock-Next-Setting",
			[]string{"on"},
			"header.x-amzn-bedrock-next-setting is a field that this API does not forward",
		},
	} {
		for _, way := range invokeWays() {
			t.Run(tc.name+", "+way.name, func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", v1alpha1.AIDialectBedrock)
				q := invocation(false).q
				q.header = settings()
				q.header[http.CanonicalHeaderKey(tc.field)] = tc.values
				got := way.send(g, g.route(setup{native: v1alpha1.AIDialectBedrock, models: []*modelcall.Model{g.model("chat", capped(), "acme")}}), q)
				if got.status != http.StatusBadRequest || got.code != "RZ-AI-002" || !strings.HasPrefix(got.detail, tc.detail) {
					t.Errorf("answered %d %s: %s, want 400 RZ-AI-002: %s", got.status, got.code, got.detail, tc.detail)
				}
				if n := len(g.mocks["acme"].Calls()); n != 0 || len(got.attempts) != 0 {
					t.Errorf("the provider has got %d calls in the attempts %q", n, got.attempts)
				}
				if !way.step && (!strings.HasPrefix(got.body, `{"message":"`) || !strings.Contains(got.body, tc.detail)) {
					t.Errorf("the client reads %s, want an error of Bedrock with the detail", got.body)
				}
			})
		}
	}
}

// TestInvokeAnswerHeader: the client learns the latency and the tier with which Bedrock has
// served its request, of a document what Bedrock has counted for it, and of a stream the
// type of what its chunks hold.
func TestInvokeAnswerHeader(t *testing.T) {
	for _, stream := range []bool{false, true} {
		o := invocation(stream)
		t.Run(o.name, func(t *testing.T) {
			g := newRig(t)
			r := g.native(o, Options{})
			q := o.q
			q.header = settings()
			g.enqueue("acme", mockai.Answer{
				Usage:  &ai.Usage{Input: 10, Output: 5, CacheRead: 4, CacheWrite: 3},
				Header: http.Header{"X-Amzn-Bedrock-Of-The-Account": {"17"}},
			})
			s := g.send(r, q)
			if s.status() != http.StatusOK || s.code() != "" {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			want := map[string]string{
				"Content-Type": "application/json", "X-Amzn-Bedrock-Content-Type": "", "X-Amzn-Bedrock-Of-The-Account": "",
				"X-Amzn-Bedrock-PerformanceConfig-Latency": "optimized", "X-Amzn-Bedrock-Service-Tier": "priority",
				"X-Amzn-Bedrock-Input-Token-Count": "10", "X-Amzn-Bedrock-Output-Token-Count": "5", "X-Amzn-Bedrock-Invocation-Latency": "42",
				"X-Amzn-Bedrock-Cache-Read-Input-Token-Count": "4", "X-Amzn-Bedrock-Cache-Write-Input-Token-Count": "3",
			}
			if stream {
				// The counts of a stream are in its last event.
				for name := range want {
					if strings.HasSuffix(name, "-Token-Count") || strings.HasSuffix(name, "-Invocation-Latency") {
						want[name] = ""
					}
				}
				want["Content-Type"], want["X-Amzn-Bedrock-Content-Type"] = eventstream.ContentType, "application/json"
			}
			for field, value := range want {
				if got := s.u.Header.Get(field); got != value {
					t.Errorf("the client gets %s: %q, want %q", field, got, value)
				}
			}
		})
	}
}

// TestInvokeOfAnotherModel: InvokeModel takes the body of a Claude model, so a candidate
// with another one is passed over before the Node asks for its credential, and a request
// that no candidate can take is refused with what stands in the way. An ARN that does not
// say its model is up to the operator who has chosen it.
func TestInvokeOfAnotherModel(t *testing.T) {
	const (
		claude, nova, llama = "eu.anthropic.claude-sonnet-4-5-20250929-v1:0", "amazon.nova-pro-v1:0", "meta.llama3-70b-instruct-v1:0"
		profile             = "arn:aws:bedrock:eu-west-1:111122223333:application-inference-profile/abc"
		prompt              = "arn:aws:bedrock:eu-west-1:111122223333:prompt/abc"
	)
	for _, tc := range []struct {
		name string
		// models are those of the candidates acme and second.
		models []string
		// unfit are the candidates that cannot take the request, and served the one that
		// answers it, "" for none.
		unfit  []string
		served string
	}{
		{"a Claude model", []string{claude, nova}, nil, "acme"},
		{"another model in front of a Claude model", []string{nova, claude}, []string{"acme"}, "second"},
		{"no Claude model", []string{nova, llama}, []string{"acme", "second"}, ""},
		{"an ARN that does not say its model", []string{profile}, nil, "acme"},
		{"a prompt in store, which would take the place of the body", []string{prompt}, []string{"acme"}, ""},
	} {
		for _, way := range invokeWays() {
			t.Run(tc.name+", "+way.name, func(t *testing.T) {
				g := newRig(t)
				var h heard
				g.env.Report = &h
				spec := capped()
				for i, model := range tc.models {
					name := []string{"acme", "second"}[i]
					g.provider(name, v1alpha1.AIDialectBedrock)
					spec.Candidates = append(spec.Candidates, v1alpha1.AIModelCandidate{Name: name, Provider: name, Model: model})
				}
				m := g.model("chat", spec)
				r := g.route(setup{native: v1alpha1.AIDialectBedrock, models: []*modelcall.Model{m}})
				var want []string
				for _, c := range m.Candidates {
					if slices.Contains(tc.unfit, c.Name) {
						r.up.Targets[c].Credential = failing{credential.ErrOrigin}
						want = append(want, "unfit "+c.Name)
					}
				}
				got := way.send(g, r, invocation(false).q)
				if !slices.Equal(h.lines, want) {
					t.Errorf("the Node learns %q, want %q", h.lines, want)
				}
				if tc.served != "" {
					if got.status != http.StatusOK || !slices.Equal(got.attempts, []string{tc.served + " reported"}) {
						t.Errorf("answered %d %s after %q, want an answer of %s alone", got.status, got.code, got.attempts, tc.served)
					}
					return
				}
				const detail = "path asks for InvokeModel, which goes with a Claude model alone"
				if got.status != http.StatusBadRequest || got.code != "RZ-AI-002" || got.detail != detail || len(got.attempts) != 0 {
					t.Errorf("answered %d %s after %q: %s, want 400 RZ-AI-002: %s", got.status, got.code, got.attempts, got.detail, detail)
				}
			})
		}
	}
}

// TestInvokeRetryAfter: a client whose request only a Claude model can take learns when that
// one is back, whatever else the model of the Route has.
func TestInvokeRetryAfter(t *testing.T) {
	g := newRig(t)
	g.provider("acme", v1alpha1.AIDialectBedrock)
	g.provider("second", v1alpha1.AIDialectBedrock)
	g.enqueue("second", mockai.Answer{Failure: mockai.RateLimited, Header: http.Header{"Retry-After": {"60"}}})
	spec := capped()
	spec.Candidates = []v1alpha1.AIModelCandidate{
		{Name: "acme", Provider: "acme", Model: "amazon.nova-pro-v1:0"}, {Name: "second", Provider: "second", Model: "anthropic.claude-second"},
	}
	r := g.route(setup{native: v1alpha1.AIDialectBedrock, models: []*modelcall.Model{g.model("chat", spec)}, spec: noRetry()})
	for _, want := range []string{"503 RZ-AI-005 [60]", "503 RZ-AI-004 [50]"} {
		s := g.send(r, invocation(false).q)
		if s.refused == nil {
			t.Fatalf("answered %d: %s", s.status(), s.got.String())
		}
		if got := fmt.Sprintf("%d %s %s", s.status(), s.code(), s.refused.Header["Retry-After"]); got != want {
			t.Errorf("the client gets %s, want %s", got, want)
		}
		g.clk.Advance(10 * time.Second)
	}
}

// TestInvokeStoredState: on a Route with an auth-class Policy the ID of an answer of
// InvokeModel, whole or in the chunk of a stream, belongs to the caller that got it. The next
// turn of that caller goes to the provider that gave it, which reads its own ID, and one of
// somebody else goes to nobody.
func TestInvokeStoredState(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed %v", stream), func(t *testing.T) {
			g := newRig(t)
			g.provider("acme", v1alpha1.AIDialectBedrock)
			g.provider("second", v1alpha1.AIDialectBedrock)
			route := func(providers ...string) *Route {
				return g.route(setup{native: v1alpha1.AIDialectBedrock, options: Options{Isolated: true}, models: []*modelcall.Model{g.model("chat", capped(), providers...)}})
			}
			q := invocation(stream).q
			q.principal = "alice"
			s := g.send(route("acme"), q)
			if s.status() != http.StatusOK || s.code() != "" {
				t.Fatalf("answered %d %s: %s", s.status(), s.code(), s.got.String())
			}
			id := regexp.MustCompile(`"id":"(msg_[^"~]*)(~[^"]{22})"`).FindStringSubmatch(readable(s.got.String()))
			if id == nil {
				t.Fatalf("the client gets no ID with a tag: %s", readable(s.got.String()))
			}

			next := invocation(false).q
			next.body = strings.Replace(next.body, `"messages"`, `"diagnostics":{"previous_message_id":"`+id[1]+id[2]+`"},"messages"`, 1)
			r := route("second", "acme")
			for _, who := range []struct {
				principal string
				status    int
			}{{"mallory", http.StatusBadRequest}, {"alice", http.StatusOK}} {
				next.principal = who.principal
				if s := g.send(r, next); s.status() != who.status {
					t.Errorf("the next turn of %s is answered %d %s: %s, want %d", who.principal, s.status(), s.code(), s.got.String(), who.status)
				}
			}
			if sent := string(g.call("acme", 1).Body); !strings.Contains(sent, `{"previous_message_id":"`+id[1]+`"}`) {
				t.Errorf("the provider reads %s, want its own ID %s", sent, id[1])
			}
			if first, other := len(g.mocks["acme"].Calls()), len(g.mocks["second"].Calls()); first != 2 || other != 0 {
				t.Errorf("the provider of the ID has got %d calls and the other one %d, want 2 and none", first, other)
			}
		})
	}
}

// TestInvokeGuardrail: an answer in which a guardrail of the request has put its own words is
// an answer, that no other candidate is asked for, and the client reads what the guardrail
// did beside it. Bedrock may leave out the usage of a prompt that no model has read.
func TestInvokeGuardrail(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, at := range []mockai.UsageAt{mockai.UsageLast, mockai.UsageNever} {
			t.Run(fmt.Sprintf("streamed %v, usage %q", stream, at), func(t *testing.T) {
				g := newRig(t)
				g.provider("acme", v1alpha1.AIDialectBedrock)
				g.provider("second", v1alpha1.AIDialectBedrock)
				g.enqueue("acme", mockai.Answer{Text: []string{"Not here."}, Stop: mockai.StopGuardrail, UsageAt: at})
				spec := capped()
				spec.ContentPolicyFallback = ptr(true)
				q := invocation(stream).q
				q.header = settings()
				s := g.send(g.route(setup{native: v1alpha1.AIDialectBedrock, models: []*modelcall.Model{g.model("chat", spec, "acme", "second")}}), q)
				settled := "acme reported"
				if at == mockai.UsageNever {
					settled = "acme none_reported"
				}
				if s.status() != http.StatusOK || s.code() != "" || !slices.Equal(s.attempts(), []string{settled}) {
					t.Fatalf("answered %d %s after %v, want the answer of acme, %s", s.status(), s.code(), s.attempts(), settled)
				}
				got := readable(s.got.String())
				for _, want := range []string{"Not here.", `"amazon-bedrock-guardrailAction":"INTERVENED"`, `"amazon-bedrock-trace":{"guardrail"`} {
					if !strings.Contains(got, want) {
						t.Errorf("the client reads %s, want %s in it", got, want)
					}
				}
				if a := s.calls.One().Attempts()[0]; a.Stop != dialect.StopGuardrail || a.Reason != "INTERVENED" || a.Failure != nil {
					t.Errorf("the attempt ends with %v for %q and the failure %+v, want an answer that the guardrail has ended", a.Stop, a.Reason, a.Failure)
				}
			})
		}
	}
}
