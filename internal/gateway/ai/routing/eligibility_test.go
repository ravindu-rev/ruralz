// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// down answers every attempt at the candidates with a server that is down, so that a
// request asks each one that it may.
func (n *node) down(candidates ...string) {
	for _, c := range candidates {
		n.answers[c] = []answer{status(http.StatusServiceUnavailable, "")}
	}
}

// TestEligible is which candidates a request may go to: those whose condition is true
// for it.
func TestEligible(t *testing.T) {
	const none = "503 RZ-AI-004"
	for _, c := range []struct {
		name string
		// when are the conditions of the candidates a, b and c.
		when   [3]string
		region string
		of     modelcalltest.Request
		with   func(*expr.Vars)
		// asked are the candidates that get an attempt, all of which fail.
		asked, client string
		// skipped are those whose condition has failed.
		skipped []string
	}{
		{name: "no condition", asked: "a b c"},
		{name: "a condition that is false", when: [3]string{"ai.stream"}, asked: "b c"},
		{name: "a condition that is true", when: [3]string{"", "!ai.stream", ""}, asked: "a b c"},
		{name: "no condition that is true", when: [3]string{"ai.stream", "ai.stream", "ai.stream"}, client: none},
		{name: "a stream", when: [3]string{"ai.stream", "!ai.stream", ""}, of: modelcalltest.Request{Body: chatStream}, asked: "a c"},
		{name: "the model", when: [3]string{`ai.model == "chat"`, `ai.model == "gpt"`, ""}, asked: "a c"},
		{
			name: "the estimated input", when: [3]string{"ai.estimatedInputTokens < 1000", "ai.estimatedInputTokens >= 1000", ""},
			of: modelcalltest.Request{Input: 5000}, asked: "b c",
		},
		{
			name: "the output cap", when: [3]string{"ai.maxOutputTokens > 4096", "ai.maxOutputTokens <= 4096", ""},
			of: modelcalltest.Request{Output: ptr(int64(4096))}, asked: "b c",
		},
		{name: "an output cap that nobody sets", when: [3]string{"ai.maxOutputTokens == 0", "ai.maxOutputTokens > 0", ""}, asked: "a c"},
		{name: "the Region of the Node", when: [3]string{`region == "eu"`, `region == "us"`, ""}, region: "us", asked: "b c"},
		{name: "a Region that is not set", when: [3]string{`region == "eu"`, `region != "eu"`, `region == ""`}, asked: "b c"},
		{name: "a Region that is not set, and one candidate for each", when: [3]string{`region == "eu"`, `region == "us"`, `region == "ap"`}, client: none},
		{
			name: "a header field", when: [3]string{`request.headers["x-tier"] == "gold"`, `request.headers["x-tier"] == "free"`, ""},
			with: func(v *expr.Vars) { v.Request = &expr.Request{Header: http.Header{"X-Tier": {"gold"}}} }, asked: "a c",
		},
		{
			name: "the Consumer", when: [3]string{`consumer != null && consumer.tier == "gold"`, "consumer == null", ""},
			with: func(v *expr.Vars) { v.Consumer = celtest.Consumer(expr.Consumer{Name: "acme", Tier: "gold"}) }, asked: "a c",
		},
		{name: "no Consumer", when: [3]string{`consumer != null && consumer.tier == "gold"`, "consumer == null", ""}, asked: "b c"},
		{
			name: "the Route", when: [3]string{`route.name == "chat"`, `"beta" in route.labels`, ""},
			with: func(v *expr.Vars) { v.Route = celtest.Route("chat", map[string]string{"team": "core"}) }, asked: "a c",
		},
		{
			name: "a condition that fails", when: [3]string{"", `request.headers["x-tier"] == "gold"`, ""},
			with: func(v *expr.Vars) { v.Request = &expr.Request{Header: http.Header{}} }, asked: "a c", skipped: []string{"b"},
		},
		{
			name: "conditions that all fail",
			when: [3]string{`request.headers["x-tier"] == "gold"`, `request.headers["x-tier"] == "free"`, `request.headers["x-tier"] == ""`},
			with: func(v *expr.Vars) { v.Request = &expr.Request{Header: http.Header{}} }, client: none, skipped: []string{"a", "b", "c"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback},
				candidate{name: "a", when: c.when[0]}, candidate{name: "b", when: c.when[1]}, candidate{name: "c", when: c.when[2]}))
			n.region = c.region
			n.down("a", "b", "c")
			if c.of.Body == "" {
				c.of.Body = chat
			}
			if c.client == "" {
				c.client = "502 RZ-AI-005"
			}
			out := n.send(t, c.of, c.with)
			out.check(t, c.asked, c.client)
			var skipped []string
			for _, line := range out.told {
				if name, ok := strings.CutPrefix(line, "skipped "); ok {
					name, reason, _ := strings.Cut(name, ": ")
					if skipped = append(skipped, name); !strings.Contains(reason, "no_such_key") {
						t.Errorf("%s was skipped for %q, want a field that is not there", name, reason)
					}
				}
			}
			if !slices.Equal(skipped, c.skipped) {
				t.Errorf("heard that %q were skipped, want %q", skipped, c.skipped)
			}
		})
	}
}

// readings is a condition that counts how often it is read.
type readings struct {
	expr.Program
	count int
}

// EvalBool implements expr.Program.
func (p *readings) EvalBool(v *expr.Vars) (bool, error) {
	p.count++
	return p.Program.EvalBool(v)
}

// TestConditionsAreReadOnce: a request reads each condition once, however many
// attempts it makes, so that a candidate cannot come or go while it runs.
func TestConditionsAreReadOnce(t *testing.T) {
	m := aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, candidate{name: "a", when: "!ai.stream"}, candidate{name: "b", when: "ai.stream"}, candidate{name: "c", when: "!ai.stream"})
	conditions := make([]*readings, len(m.Candidates))
	for i, c := range m.Candidates {
		conditions[i] = &readings{Program: c.When}
		c.When = conditions[i]
	}
	n := newNode(m)
	n.retries = 1
	n.down("a", "b", "c")
	n.ask(t, chat).check(t, "a a c c", "502 RZ-AI-005")
	for i, p := range conditions {
		if p.count != 1 {
			t.Errorf("the condition of %s was read %d times, want once", m.Candidates[i].Name, p.count)
		}
	}
}

// TestNobodyIsTold: a Query without a Report and without breakers routes as any other.
func TestNobodyIsTold(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback},
		candidate{name: "a", when: `request.headers["x-tier"] == "gold"`}, candidate{name: "b"}, candidate{name: "c"}))
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{n.model}})
	x.Vars().Request = &expr.Request{Header: http.Header{}}
	routing := n.router.Route(modelcall.Query{Call: x.Call, Vars: x.Vars()})
	for _, want := range []string{"b", "c"} {
		c := routing.Next()
		if c == nil || c.Name != want {
			t.Fatalf("Next() = %v, want %s", c, want)
		}
		a := x.Call.Begin(c, n.clk.Now())
		a.End(n.clk.Now(), modelcall.End{Failure: &modelcall.Failure{Class: dialect.FailureCredential}})
		if v := routing.Failed(a); v != modelcall.Fallback {
			t.Errorf("Failed(%s) = %s, want fallback", c.Name, v)
		}
	}
	if c := routing.Next(); c != nil {
		t.Errorf("Next() = %s behind the last candidate", c.Name)
	}
}

// TestStoredState: a request that names stored state may use the candidates of the one
// account that holds it, whatever else the AIModel has.
func TestStoredState(t *testing.T) {
	m := aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback},
		candidate{name: "a", provider: "one"}, candidate{name: "b", provider: "two"}, candidate{name: "c", provider: "two", model: "large"})
	n := newNode(m)
	n.answers["a"] = []answer{status(http.StatusServiceUnavailable, "")}
	n.answers["b"] = []answer{status(http.StatusTooManyRequests, "")}
	n.answers["c"] = []answer{status(http.StatusServiceUnavailable, "")}

	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{m}})
	r, err := x.Call.Request(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	in := dialect.Input{Method: x.MethodV, Path: x.PathV, Header: x.Hdr, Body: []byte(chat)}
	x.Call.Decode(modelcall.Decoded{In: in, Request: r.Decoded, Model: m, Candidates: m.Candidates[1:]})
	n.forward(t, x).check(t, "b c", "502 RZ-AI-005")
	// The rate limit has cooled b, and no other candidate.
	n.ask(t, chat).check(t, "a c", "502 RZ-AI-005")
}

// TestUnfit: a request that the dialect of a candidate cannot express goes to the next
// one, without an attempt, and is refused only where no candidate can take it. The Report
// hears once of each candidate whose turn has come for nothing, and of no other: not of
// one behind the candidate that answers, and not of one that only the time to come back
// depends on.
func TestUnfit(t *testing.T) {
	const seeded = `{"model":"chat","seed":7,"max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`
	for _, c := range []struct {
		name       string
		dialects   [3]v1alpha1.AIDialect
		attempts   *int32
		down, open []string
		asked      string
		client     string
		// unfit are the candidates that the Report hears of.
		unfit []string
	}{
		{name: "the first one", dialects: [3]v1alpha1.AIDialect{anthropic, openai, openai}, asked: "b", client: "b", unfit: []string{"a"}},
		{name: "the first two", dialects: [3]v1alpha1.AIDialect{anthropic, bedrock, openai}, asked: "c", client: "c", unfit: []string{"a", "b"}},
		{name: "none", dialects: [3]v1alpha1.AIDialect{anthropic, bedrock, anthropic}, client: "400 RZ-AI-002", unfit: []string{"a", "b", "c"}},
		{name: "one behind the candidate that answers", dialects: [3]v1alpha1.AIDialect{openai, anthropic, anthropic}, asked: "a", client: "a"},
		{name: "one between two that are down", dialects: [3]v1alpha1.AIDialect{openai, anthropic, openai}, down: []string{"a", "c"}, asked: "a c", client: "502 RZ-AI-005", unfit: []string{"b"}},
		{name: "one that is no attempt of limits.maxAttempts", dialects: [3]v1alpha1.AIDialect{anthropic, bedrock, openai}, attempts: ptr(int32(1)), asked: "c", client: "c", unfit: []string{"a", "b"}},
		{name: "all but one whose breaker is open", dialects: [3]v1alpha1.AIDialect{anthropic, openai, anthropic}, open: []string{"b"}, client: "503 RZ-AI-004", unfit: []string{"a", "c"}},
		{name: "one whose breaker is open too", dialects: [3]v1alpha1.AIDialect{anthropic, openai, anthropic}, open: []string{"a", "b"}, client: "503 RZ-AI-004", unfit: []string{"c"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback, Limits: &v1alpha1.AIModelLimits{MaxAttempts: c.attempts}},
				candidate{name: "a", dialect: c.dialects[0]}, candidate{name: "b", dialect: c.dialects[1]}, candidate{name: "c", dialect: c.dialects[2]}))
			n.down(c.down...)
			for _, name := range c.open {
				n.open[name] = true
			}
			out := n.ask(t, seeded)
			out.check(t, c.asked, c.client)
			var unfit, other []string
			for _, line := range out.told {
				if what, ok := strings.CutPrefix(line, "unfit "); ok {
					name, why, _ := strings.Cut(what, ": ")
					if unfit = append(unfit, name); !strings.Contains(why, "seed") {
						t.Errorf("%s was passed over for %q, want the seed", name, why)
					}
				} else {
					other = append(other, line)
				}
			}
			if !slices.Equal(unfit, c.unfit) {
				t.Errorf("heard that %q cannot express the request, want %q", unfit, c.unfit)
			}
			if len(c.down) == 0 && len(other) > 0 {
				t.Errorf("heard %q, want nothing else", other)
			}
		})
	}
}

// TestUnfitModel: InvokeModel goes with a Claude model alone, so a candidate that has
// another one is passed over like one whose dialect cannot express the request.
func TestUnfitModel(t *testing.T) {
	const (
		nova   = "amazon.nova-pro-v1:0"
		llama  = "arn:aws:bedrock:us-east-1:111122223333:inference-profile/us.meta.llama4-maverick-17b-instruct-v1:0"
		claude = "eu.anthropic.claude-sonnet-4-5-20250929-v1:0"
	)
	for _, c := range []struct {
		name, a, b    string
		asked, client string
		unfit         []string
	}{
		{"the first one", nova, claude, "b", "b", []string{"a"}},
		{"none", nova, llama, "", "400 RZ-AI-002", []string{"a", "b"}},
		{"one behind the candidate that answers", claude, llama, "a", "a", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback},
				candidate{name: "a", dialect: bedrock, model: c.a}, candidate{name: "b", dialect: bedrock, model: c.b}))
			out := n.send(t, modelcalltest.Request{
				Dialect: bedrock, Path: "/model/chat/invoke",
				Body: `{"anthropic_version":"bedrock-2023-05-31","max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`,
			}, nil)
			out.check(t, c.asked, c.client)
			var unfit []string
			for _, line := range out.told {
				name, why, _ := strings.Cut(strings.TrimPrefix(line, "unfit "), ": ")
				if unfit = append(unfit, name); !strings.Contains(why, "a Claude model alone") {
					t.Errorf("%s was passed over for %q, want its model", name, why)
				}
			}
			if !slices.Equal(unfit, c.unfit) {
				t.Errorf("heard that %q do not fit, want %q", unfit, c.unfit)
			}
		})
	}
}
