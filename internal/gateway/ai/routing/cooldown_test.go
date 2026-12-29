// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"cmp"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// asks sends a request that every dialect can express, and checks which candidates get
// it.
func (n *node) asks(t *testing.T, want string) {
	t.Helper()
	if got := n.send(t, modelcalltest.Request{Body: chat, Output: ptr(int64(100))}, nil).asked(); got != want {
		t.Errorf("after %s the candidates %q get the request, want %q", n.clk.Now().Sub(start()), got, want)
	}
}

// TestCooldown is how long a candidate is left alone after a rate limit or a spend cap:
// for as long as its provider asks, however that says so, and otherwise for
// circuitBreaker.openDuration of the Upstream.
func TestCooldown(t *testing.T) {
	const openDuration = 30 * time.Second
	in := func(d time.Duration, layout string) string { return start().Add(d).Format(layout) }
	limited := func(body string, fields ...string) answer { return status(http.StatusTooManyRequests, body, fields...) }
	claude := `{"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your organization's rate limit."}}`
	claudeSpent := `{"type":"error","error":{"type":"rate_limit_error","error_code":"enforced_spend_limit_reached","message":"You have reached your API usage limits."}}`
	google := func(details string) string {
		return `{"error":{"code":429,"message":"Resource has been exhausted.","status":"RESOURCE_EXHAUSTED","details":[` + details + `]}}`
	}
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		fails   answer
		want    time.Duration
	}{
		{"openai: retry-after-ms before retry-after", openai, limited("", "Retry-After-Ms", "1500", "Retry-After", "2"), 1500 * time.Millisecond},
		{"openai: retry-after in seconds", openai, limited("", "Retry-After", "20"), 20 * time.Second},
		{"openai: retry-after as a date", openai, limited("", "Retry-After", in(2*time.Minute, http.TimeFormat)), 2 * time.Minute},
		{"openai: a date that has passed", openai, limited("", "Retry-After", in(-time.Minute, http.TimeFormat)), 0},
		{"openai: a retry-after of 0", openai, limited("", "Retry-After", "0"), 0},
		{"openai: a retry-after that is no time", openai, limited("", "Retry-After", "soon"), openDuration},
		{"openai: when its limits are full again", openai, limited("", "X-Ratelimit-Remaining-Requests", "0", "X-Ratelimit-Reset-Requests", "6m0s"), openDuration},
		{"openai: a spend cap", openai, limited(problem("insufficient_quota", "insufficient_quota", "You exceeded your current quota")), openDuration},
		{"openai: a spend cap with a time", openai, limited(problem("insufficient_quota", "insufficient_quota", "You exceeded your current quota"), "Retry-After", "3600"), time.Hour},
		{"anthropic: retry-after", anthropic, limited(claude, "Retry-After", "7", "Anthropic-Ratelimit-Requests-Remaining", "0", "Anthropic-Ratelimit-Requests-Reset", in(time.Minute, time.RFC3339)), 7 * time.Second},
		{
			"anthropic: the reset of the limit that is used up", anthropic,
			limited(claude, "Anthropic-Ratelimit-Requests-Remaining", "0", "Anthropic-Ratelimit-Requests-Reset", in(40*time.Second, time.RFC3339),
				"Anthropic-Ratelimit-Tokens-Remaining", "5000", "Anthropic-Ratelimit-Tokens-Reset", in(5*time.Minute, time.RFC3339)),
			40 * time.Second,
		},
		{
			"anthropic: the last reset of two limits that are used up", anthropic,
			limited(claude, "Anthropic-Ratelimit-Input-Tokens-Remaining", "0", "Anthropic-Ratelimit-Input-Tokens-Reset", in(90*time.Second, time.RFC3339),
				"Anthropic-Ratelimit-Output-Tokens-Remaining", "0", "Anthropic-Ratelimit-Output-Tokens-Reset", in(40*time.Second, time.RFC3339)),
			90 * time.Second,
		},
		{
			"anthropic: no limit that is used up", anthropic,
			limited(claude, "Anthropic-Ratelimit-Tokens-Remaining", "5000", "Anthropic-Ratelimit-Tokens-Reset", in(5*time.Minute, time.RFC3339)),
			openDuration,
		},
		{
			"anthropic: a spend cap, whatever its rate limits say", anthropic,
			limited(claudeSpent, "Anthropic-Ratelimit-Requests-Remaining", "0", "Anthropic-Ratelimit-Requests-Reset", in(time.Second, time.RFC3339)),
			openDuration,
		},
		{"anthropic: a billing error", anthropic, status(http.StatusPaymentRequired, `{"type":"error","error":{"type":"billing_error","message":"There is an issue with your billing."}}`), openDuration},
		{"gemini: the retryDelay", gemini, limited(google(`{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"34.5s"}`)), 34500 * time.Millisecond},
		{"gemini: no retryDelay", gemini, limited(google(`{"@type":"type.googleapis.com/google.rpc.QuotaFailure"}`)), openDuration},
		{"bedrock: a throttlingException", bedrock, limited(`{"message":"Too many requests"}`, "X-Amzn-Errortype", "ThrottlingException"), openDuration},
		{"mistral: retry-after", mistral, limited(`{"message":"Requests rate limit exceeded"}`, "Retry-After", "3"), 3 * time.Second},
		{"mistral: nothing", mistral, limited(`{"message":"Requests rate limit exceeded"}`), openDuration},
		{"ollama: nothing", ollama, limited(`{"error":"too many requests"}`), openDuration},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, candidate{name: "a", dialect: c.dialect}, candidate{name: "b"}))
			n.answers["a"] = []answer{c.fails, lost(dialect.FailureCredential)}
			n.asks(t, "a b")
			if c.want > 0 {
				n.asks(t, "b")
				n.clk.Advance(c.want - 1)
				n.asks(t, "b")
				n.clk.Advance(1)
			}
			n.asks(t, "a b")
		})
	}
}

// TestCooldownOfTheUpstream: where the provider names no time, the candidate cools for
// as long as the circuit breaker of its Upstream stays open.
func TestCooldownOfTheUpstream(t *testing.T) {
	for _, class := range []dialect.FailureClass{dialect.FailureRateLimit, dialect.FailureSpendCap} {
		t.Run(class.String(), func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
			n.openDuration = 5 * time.Second
			n.publish(n.model)
			n.answers["a"] = []answer{lost(class), {}}
			n.asks(t, "a b")
			n.clk.Advance(n.openDuration - 1)
			n.asks(t, "b")
			n.clk.Advance(1)
			n.asks(t, "a")
		})
	}
}

// TestNoCooldownOfTheUpstream: an openDuration of 0 lets the next request try the
// candidate again, unless the provider names a time.
func TestNoCooldownOfTheUpstream(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
	n.openDuration = 0
	n.publish(n.model)
	n.answers["a"] = []answer{
		lost(dialect.FailureRateLimit), lost(dialect.FailureSpendCap), status(http.StatusTooManyRequests, "", "Retry-After", "2"), {},
	}
	n.asks(t, "a b")
	n.asks(t, "a b")
	n.asks(t, "a b")
	n.asks(t, "b")
	n.clk.Advance(2 * time.Second)
	n.asks(t, "a")
}

// TestCooldownStartsWithTheAnswer: what the provider asks for counts from its answer,
// not from the request.
func TestCooldownStartsWithTheAnswer(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
	slow := status(http.StatusTooManyRequests, "", "Retry-After", "20")
	slow.after = 50 * time.Second
	n.answers["a"] = []answer{slow, {}}
	n.asks(t, "a b")
	n.clk.Advance(20*time.Second - 1)
	n.asks(t, "b")
	n.clk.Advance(1)
	n.asks(t, "a")
}

// TestLongerCooldownWins: of two requests that were under way together, the one that is
// told to wait for less does not shorten what the other was told.
func TestLongerCooldownWins(t *testing.T) {
	short, long := status(http.StatusTooManyRequests, "", "Retry-After", "5"), status(http.StatusTooManyRequests, "", "Retry-After", "60")
	for _, c := range []struct {
		name string
		// first is what the request hears that is answered first.
		first, second answer
	}{
		{"the longer one first", long, short},
		{"the shorter one first", short, long},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
			second := c.second
			second.meanwhile = func() { n.asks(t, "a b") }
			n.answers["a"] = []answer{second, c.first, {}}
			n.asks(t, "a b")
			n.clk.Advance(time.Minute - 1)
			n.asks(t, "b")
			n.clk.Advance(1)
			n.asks(t, "a")
		})
	}
}

// TestCandidatesOfOneAccount: a provider limits each model for itself, so a candidate
// that cools leaves the others of its account alone.
func TestCandidatesOfOneAccount(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback},
		candidate{name: "large", provider: "one", model: "gpt-large"}, candidate{name: "small", provider: "one", model: "gpt-small"}, candidate{name: "other"}))
	n.answers["large"] = []answer{status(http.StatusTooManyRequests, "", "Retry-After", "60"), {}}
	n.asks(t, "large small")
	n.asks(t, "small")
	n.clk.Advance(time.Minute)
	n.asks(t, "large")
}

// TestWhenToComeBack is how long a client without an answer is told to stay away: until
// the first of the candidates that could have taken its request is back, and nothing where
// anything but a limit has kept one of them from it.
func TestWhenToComeBack(t *testing.T) {
	const seeded = `{"model":"chat","seed":7,"max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`
	limited := func(seconds string) answer { return status(http.StatusTooManyRequests, "", "Retry-After", seconds) }
	silent, down := status(http.StatusTooManyRequests, ""), status(http.StatusServiceUnavailable, "")
	spent := status(http.StatusTooManyRequests, problem("insufficient_quota", "insufficient_quota", "You exceeded your current quota"))
	late := limited("20")
	late.after = 5 * time.Second
	// cool has every candidate with an answer in the script meet its limit at once.
	cool := func(t *testing.T, n *node) { n.asks(t, "a b") }
	for _, c := range []struct {
		name string
		// candidates are a and b where there are none.
		candidates []candidate
		limit      *int32
		// zero says that circuitBreaker.openDuration is 0s, and not 30 s.
		zero bool
		a, b []answer
		// before is what the Node has seen when the request comes.
		before func(*testing.T, *node)
		body   string
		asked  string
		client string
		// back is "" where the client is told nothing, and weighed are the candidates
		// whose dialect decides that.
		back    string
		weighed []string
	}{
		{name: "the one that is back first is the last", a: []answer{limited("60")}, b: []answer{limited("20")}, asked: "a b", client: "503 RZ-AI-005", back: "20s"},
		{name: "the one that is back first is the first", a: []answer{limited("20")}, b: []answer{limited("60")}, asked: "a b", client: "503 RZ-AI-005", back: "20s"},
		{name: "a rate limit and a spend cap", a: []answer{limited("60")}, b: []answer{spent}, asked: "a b", client: "502 RZ-AI-005", back: "30s"},
		{name: "a time that has passed while the next one worked", a: []answer{limited("1")}, b: []answer{late}, asked: "a b", client: "503 RZ-AI-005", back: "0s"},
		{name: "a time that is over at once", a: []answer{limited("0")}, b: []answer{limited("60")}, asked: "a b", client: "503 RZ-AI-005", back: "0s"},
		{name: "a limit without a time", a: []answer{limited("60")}, b: []answer{silent}, asked: "a b", client: "503 RZ-AI-005", back: "30s"},
		{name: "a limit without a time, with openDuration: 0s", zero: true, a: []answer{limited("60")}, b: []answer{silent}, asked: "a b", client: "503 RZ-AI-005"},
		{name: "times of the providers, with openDuration: 0s", zero: true, a: []answer{limited("60")}, b: []answer{limited("40")}, asked: "a b", client: "503 RZ-AI-005", back: "40s"},
		{name: "a server that is down behind a rate limit", a: []answer{limited("60")}, b: []answer{down}, asked: "a b", client: "502 RZ-AI-005"},
		{name: "a server that is down before a rate limit", a: []answer{down}, b: []answer{limited("60")}, asked: "a b", client: "502 RZ-AI-005"},
		{name: "a timeout", a: []answer{limited("60")}, b: []answer{lost(dialect.FailurePreContent)}, asked: "a b", client: "502 RZ-AI-005"},
		{name: "a refused credential", a: []answer{limited("60")}, b: []answer{lost(dialect.FailureCredential)}, asked: "a b", client: "502 RZ-AI-005"},
		{
			name: "a server that is down once, and at its limit then", candidates: []candidate{{name: "a"}}, a: []answer{down, limited("60")},
			before: func(_ *testing.T, n *node) { n.retries = 1 }, asked: "a a", client: "502 RZ-AI-005", back: "1m0s",
		},
		{
			name: "a server that is down, and at its limit for another request", candidates: []candidate{{name: "a"}},
			a: []answer{{status: http.StatusServiceUnavailable, header: header()}}, asked: "a", client: "502 RZ-AI-005",
			before: func(t *testing.T, n *node) {
				n.answers["a"][0].meanwhile = func() {
					n.answers["a"] = []answer{limited("60")}
					n.asks(t, "a")
				}
			},
		},
		{
			name: "all of them cool", a: []answer{limited("60")}, b: []answer{limited("20")}, client: "503 RZ-AI-004", back: "15s", weighed: []string{"b"},
			before: func(t *testing.T, n *node) {
				cool(t, n)
				n.clk.Advance(5 * time.Second)
			},
		},
		{
			name: "one of them is back", a: []answer{limited("60")}, b: []answer{limited("20")}, asked: "b", client: "503 RZ-AI-005", back: "20s",
			before: func(t *testing.T, n *node) {
				cool(t, n)
				n.clk.Advance(20 * time.Second)
			},
		},
		{
			name: "one that cools before one that meets its limit", a: []answer{limited("60")}, b: []answer{limited("20"), limited("300")}, asked: "b", client: "503 RZ-AI-005", back: "40s",
			weighed: []string{"a"},
			before: func(t *testing.T, n *node) {
				cool(t, n)
				n.clk.Advance(20 * time.Second)
			},
		},
		{
			name: "a breaker that is open", a: []answer{limited("60")}, asked: "a", client: "503 RZ-AI-005", weighed: []string{"b"},
			before: func(_ *testing.T, n *node) { n.open["b"] = true },
		},
		{
			name: "breakers that are all open", client: "503 RZ-AI-004", weighed: []string{"a"},
			before: func(_ *testing.T, n *node) { n.open["a"], n.open["b"] = true, true },
		},
		{
			name: "one that cools behind an open breaker", a: []answer{limited("60")}, b: []answer{limited("20")}, client: "503 RZ-AI-004", weighed: []string{"b"},
			before: func(t *testing.T, n *node) {
				cool(t, n)
				n.open["b"] = true
			},
		},
		{
			name: "a breaker that opens with the rate limit", a: []answer{limited("60")}, b: []answer{limited("20")}, asked: "a b", client: "503 RZ-AI-005",
			before: func(_ *testing.T, n *node) { n.answers["b"][0].meanwhile = func() { n.open["a"] = true } },
		},
		{name: "one whose condition is false", candidates: []candidate{{name: "a"}, {name: "b", when: "ai.stream"}}, a: []answer{limited("60")}, asked: "a", client: "503 RZ-AI-005", back: "1m0s"},
		{name: "conditions that are all false", candidates: []candidate{{name: "a", when: "ai.stream"}, {name: "b", when: "ai.stream"}}, client: "503 RZ-AI-004"},
		{name: "one that limits.maxAttempts keeps from the request", limit: ptr(int32(1)), a: []answer{limited("60")}, asked: "a", client: "503 RZ-AI-005", weighed: []string{"b"}},
		{
			name: "one that cools behind limits.maxAttempts", limit: ptr(int32(1)), candidates: named("b", "a"), a: []answer{limited("60")}, b: []answer{limited("20"), limited("300")},
			asked: "b", client: "503 RZ-AI-005", back: "40s", weighed: []string{"a"},
			before: func(t *testing.T, n *node) {
				n.asks(t, "b")
				n.asks(t, "a")
				n.clk.Advance(20 * time.Second)
			},
		},
		{
			name: "one whose dialect cannot express the request", candidates: []candidate{{name: "a", dialect: anthropic}, {name: "b"}}, b: []answer{limited("20")},
			body: seeded, asked: "b", client: "503 RZ-AI-005", back: "20s",
		},
		{
			name: "one that cools and whose dialect cannot express the request", candidates: []candidate{{name: "a", dialect: anthropic}, {name: "b"}},
			a: []answer{limited("20")}, b: []answer{limited("60")}, before: cool, body: seeded, client: "503 RZ-AI-004", back: "1m0s", weighed: []string{"a", "b"},
		},
		{
			name: "a breaker of one whose dialect cannot express the request", candidates: []candidate{{name: "a", dialect: anthropic}, {name: "b"}},
			a: []answer{limited("20")}, b: []answer{limited("60")}, body: seeded, client: "503 RZ-AI-004", back: "1m0s", weighed: []string{"a", "b"},
			before: func(t *testing.T, n *node) {
				cool(t, n)
				n.open["a"] = true
			},
		},
		{
			name: "none that cools and whose dialect can express the request", candidates: []candidate{{name: "a", dialect: anthropic}, {name: "b", dialect: bedrock}},
			a: []answer{limited("20")}, b: []answer{limited("60")}, before: cool, body: seeded, client: "503 RZ-AI-004", weighed: []string{"a", "b"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.candidates == nil {
				c.candidates = named("a", "b")
			}
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback, Limits: &v1alpha1.AIModelLimits{MaxAttempts: c.limit}}, c.candidates...))
			if c.zero {
				n.openDuration = 0
				n.publish(n.model)
			}
			n.answers["a"], n.answers["b"] = c.a, c.b
			if c.before != nil {
				c.before(t, n)
			}
			out := n.ask(t, cmp.Or(c.body, chat))
			out.check(t, c.asked, c.client)
			if out.back != c.back || !slices.Equal(out.weighed, c.weighed) {
				t.Errorf("told to come back in %q after a look at the dialects of %q, want %q and %q", out.back, out.weighed, c.back, c.weighed)
			}
		})
	}
}
