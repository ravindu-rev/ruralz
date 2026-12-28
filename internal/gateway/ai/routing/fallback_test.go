// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package routing

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/eventstream"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// problem returns the body of an error of OpenAI
// (https://developers.openai.com/api/docs/guides/error-codes).
func problem(kind, code, message string) string {
	return fmt.Sprintf(`{"error":{"message":%q,"type":%q,"param":null,"code":%q}}`, message, kind, code)
}

// refused is an answer of OpenAI that its content filter has emptied, and refusedStream
// the same as a stream.
const (
	refused = `{"id":"c1","object":"chat.completion","created":1,"model":"gpt","choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"content_filter"}],` +
		`"usage":{"prompt_tokens":9,"completion_tokens":0,"total_tokens":9}}`
	refusedStream = `{"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt","choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`
)

// TestTriggerMatrix is the fallback trigger matrix of
// docs/architecture/06-ai-llm-gateway.md "Provider Fallback", row by row: whether the
// same candidate gets the request again, whether the next one does, whether the
// candidate cools, and what the client gets where no other candidate is left.
func TestTriggerMatrix(t *testing.T) {
	const again, next, stop = "a a b", "a b", "a"
	rows := []struct {
		name  string
		class dialect.FailureClass
		// fails is what candidate a makes of every attempt; b answers well.
		fails    answer
		onPolicy bool
		asked    string
		// alone is what the client gets of a without b.
		alone string
		cools bool
	}{
		{name: "connect, TLS or reset before headers", class: dialect.FailureConnect, fails: lost(dialect.FailureConnect), asked: again, alone: "502 RZ-AI-005"},
		{
			name: "provider rate limit", class: dialect.FailureRateLimit,
			fails: status(http.StatusTooManyRequests, problem("requests", "rate_limit_exceeded", "Rate limit reached for requests")),
			asked: next, alone: "503 RZ-AI-005", cools: true,
		},
		{
			name: "provider rate limit, as an event before content", class: dialect.FailureRateLimit,
			fails: events(chatOpens, problem("requests", "rate_limit_exceeded", "Rate limit reached for requests")),
			asked: next, alone: "503 RZ-AI-005", cools: true,
		},
		{
			name: "provider spend cap", class: dialect.FailureSpendCap,
			fails: status(http.StatusTooManyRequests, problem("insufficient_quota", "insufficient_quota", "You exceeded your current quota")),
			asked: next, alone: "502 RZ-AI-005", cools: true,
		},
		{
			name: "provider server error", class: dialect.FailureServer,
			fails: status(http.StatusInternalServerError, problem("server_error", "server_error", "The server had an error")),
			asked: again, alone: "502 RZ-AI-005",
		},
		{name: "timeout before content", class: dialect.FailurePreContent, fails: lost(dialect.FailurePreContent), asked: next, alone: "502 RZ-AI-005"},
		{name: "stream error before content", class: dialect.FailurePreContent, fails: events(chatOpens, chatBreaks), asked: next, alone: "502 RZ-AI-005"},
		{
			name: "provider credential failure", class: dialect.FailureCredential,
			fails: status(http.StatusUnauthorized, problem("invalid_request_error", "invalid_api_key", "Incorrect API key provided")),
			asked: next, alone: "502 RZ-AI-005",
		},
		{name: "a credential that the Node cannot obtain", class: dialect.FailureCredential, fails: lost(dialect.FailureCredential), asked: next, alone: "502 RZ-AI-005"},
		{
			name: "context window exceeded", class: dialect.FailureContextWindow,
			fails: status(http.StatusBadRequest, problem("invalid_request_error", "context_length_exceeded", "Your input exceeds the context window")),
			asked: next, alone: "400 RZ-AI-011",
		},
		{
			name: "unknown model", class: dialect.FailureUnknownModel,
			fails: status(http.StatusNotFound, problem("invalid_request_error", "model_not_found", "The model does not exist")),
			asked: next, alone: "502 RZ-AI-005",
		},
		{
			name: "invalid request", class: dialect.FailureInvalid,
			fails: status(http.StatusBadRequest, problem("invalid_request_error", "", "Unknown parameter")),
			asked: stop, alone: "400 RZ-AI-011",
		},
		{
			name: "another 404", class: dialect.FailureInvalid,
			fails: status(http.StatusNotFound, problem("invalid_request_error", "", "Invalid URL")),
			asked: stop, alone: "400 RZ-AI-011",
		},
		{
			name: "content-policy refusal, as an error", class: dialect.FailureContentPolicy,
			fails: status(http.StatusBadRequest, problem("invalid_request_error", "content_filter", "The prompt was filtered")),
			asked: stop, alone: "400 RZ-AI-012",
		},
		{
			name: "content-policy refusal, as an error, with contentPolicyFallback", class: dialect.FailureContentPolicy, onPolicy: true,
			fails: status(http.StatusBadRequest, problem("invalid_request_error", "content_filter", "The prompt was filtered")),
			asked: next, alone: "400 RZ-AI-012",
		},
		{name: "content-policy refusal, as an answer", class: dialect.FailureContentPolicy, fails: answer{body: refused, header: header()}, asked: stop, alone: "a refuses"},
		{
			name: "content-policy refusal, as an answer, with contentPolicyFallback", class: dialect.FailureContentPolicy, onPolicy: true,
			fails: answer{body: refused, header: header()}, asked: next, alone: "a refuses",
		},
		{name: "a Policy that asks for another attempt", fails: lost(0), asked: again, alone: "502 RZ-AI-005"},
	}
	seen := map[dialect.FailureClass]bool{}
	for _, c := range rows {
		seen[c.class] = true
		t.Run(c.name, func(t *testing.T) {
			spec := v1alpha1.AIModelSpec{Strategy: fallback, ContentPolicyFallback: &c.onPolicy}
			body := chat
			if c.fails.header.Get("Content-Type") == "text/event-stream" {
				body = chatStream
			}
			for _, names := range [][]string{{"a", "b"}, {"a"}} {
				asked, client := c.asked, "b"
				if c.asked == stop {
					client = c.alone
				}
				if len(names) == 1 {
					asked, client = strings.TrimSuffix(asked, " b"), c.alone
				}
				n := newNode(aimodel(t, spec, named(names...)...))
				n.retries = 1
				n.answers["a"] = []answer{c.fails}
				out := n.ask(t, body)
				out.check(t, asked, client)

				var told []string
				tries := strings.Count(asked, "a")
				for i := range tries {
					told = append(told, fmt.Sprintf("failed %d at a: %s", i+1, c.class))
				}
				if strings.Contains(asked, "b") {
					told = append(told, fmt.Sprintf("fallback from a to b: %s", c.class))
				}
				if !slices.Equal(out.told, told) {
					t.Errorf("heard %q, want %q", out.told, told)
				}

				first, _, _ := strings.Cut(n.ask(t, body).asked(), " ")
				if cooled := first != "a"; cooled != c.cools {
					t.Errorf("the next request asks %q first, so a cools: %v, want %v", first, cooled, c.cools)
				}
			}
		})
	}
	for class := dialect.FailureClass(1); class.String() != "unknown"; class++ {
		if !seen[class] {
			t.Errorf("no row has the class %s", class)
		}
	}
}

// TestFailureAfterCommit: a stream that fails behind its first content ends there. No
// candidate gets the request then, and none cools.
func TestFailureAfterCommit(t *testing.T) {
	limit := problem("requests", "rate_limit_exceeded", "Rate limit reached for requests")
	cut := events(chatOpens, chatContent)
	cut.cut = true
	for _, c := range []struct {
		name  string
		fails answer
	}{
		{"a connection that is reset", cut},
		{"a stream error", events(chatOpens, chatContent, chatBreaks)},
		{"a rate limit in the stream", events(chatOpens, chatContent, limit)},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
			n.retries = 1
			n.answers["a"] = []answer{c.fails}
			for range 2 {
				out := n.ask(t, chatStream)
				out.check(t, "a", "a RZ-AI-009")
				if len(out.told) != 0 {
					t.Errorf("heard %q, want nothing", out.told)
				}
			}
		})
		t.Run(c.name+", with streaming: buffer", func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
			n.retries, n.buffered = 1, true
			n.answers["a"] = []answer{c.fails}
			out := n.ask(t, chatStream)
			out.check(t, "a b", "b")
			if a := out.call.Attempts()[0]; a.Settlement != usage.SettlementAbandoned || a.FirstContent.IsZero() {
				t.Errorf("the first attempt is settled as %q, and its first content came at %s", a.Settlement, a.FirstContent)
			}
		})
	}
}

// TestNothingFollowsAnAnswer: once an attempt is about to be committed, the Routing has
// no other candidate for the request, whoever asks.
func TestNothingFollowsAnAnswer(t *testing.T) {
	n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
	x := modelcalltest.New(t, modelcalltest.Request{Body: chat, Models: []*modelcall.Model{n.model}})
	routing := n.router.Route(modelcall.Query{Call: x.Call, Vars: x.Vars()})
	a := x.Call.Begin(routing.Next(), n.clk.Now())
	routing.Served(a)
	a.End(n.clk.Now(), modelcall.End{Failure: &modelcall.Failure{Class: dialect.FailureServer}})
	if v := routing.Failed(a); v != modelcall.Fail {
		t.Errorf("Failed() = %s after Served, want fail", v)
	}
	if c := routing.Next(); c != nil {
		t.Errorf("Next() = %s after Served", c.Name)
	}
}

// TestMaxAttempts: limits.maxAttempts counts the attempts of a request over its
// candidates and their retries.
func TestMaxAttempts(t *testing.T) {
	for _, c := range []struct {
		name     string
		limit    *int32
		budgeted bool
		retries  int
		fails    answer
		asked    string
	}{
		{name: "not set", retries: 1, fails: status(http.StatusInternalServerError, ""), asked: "a a b b c c"},
		{name: "not set, without retries", fails: status(http.StatusInternalServerError, ""), asked: "a b c"},
		{name: "1", limit: ptr(int32(1)), retries: 1, fails: status(http.StatusInternalServerError, ""), asked: "a"},
		{name: "1, without anything to retry", limit: ptr(int32(1)), retries: 1, fails: status(http.StatusTooManyRequests, ""), asked: "a"},
		{name: "at the last retry of a candidate", limit: ptr(int32(2)), retries: 1, fails: status(http.StatusInternalServerError, ""), asked: "a a"},
		{name: "at the first attempt of the next candidate", limit: ptr(int32(3)), retries: 1, fails: status(http.StatusInternalServerError, ""), asked: "a a b"},
		{name: "in the middle of the retries", limit: ptr(int32(2)), retries: 5, fails: status(http.StatusInternalServerError, ""), asked: "a a"},
		{name: "more than there is", limit: ptr(int32(100)), retries: 1, fails: status(http.StatusInternalServerError, ""), asked: "a a b b c c"},
		{name: "2 beside a Token Budget where it is not set", budgeted: true, retries: 5, fails: status(http.StatusInternalServerError, ""), asked: "a a"},
		{name: "2 beside a Token Budget where it is not set, at two candidates", budgeted: true, retries: 5, fails: status(http.StatusUnauthorized, ""), asked: "a b"},
		{name: "set beside a Token Budget", limit: ptr(int32(3)), budgeted: true, fails: status(http.StatusInternalServerError, ""), asked: "a b c"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback, Limits: &v1alpha1.AIModelLimits{MaxAttempts: c.limit}}, named("a", "b", "c")...))
			n.budgeted, n.retries = c.budgeted, c.retries
			for _, name := range []string{"a", "b", "c"} {
				n.answers[name] = []answer{c.fails}
			}
			client := "502 RZ-AI-005"
			if c.fails.status == http.StatusTooManyRequests {
				client = "503 RZ-AI-005"
			}
			n.ask(t, chat).check(t, c.asked, client)
		})
	}
}

// TestRanOut: a request whose attempts have all failed ends with 502, with 503 where a
// rate limit was the reason of each, and with 400 where its prompt is too long for all.
func TestRanOut(t *testing.T) {
	limit, server := status(http.StatusTooManyRequests, ""), status(http.StatusBadGateway, "")
	spent := status(http.StatusTooManyRequests, problem("insufficient_quota", "insufficient_quota", "You exceeded your current quota"))
	long := status(http.StatusBadRequest, problem("invalid_request_error", "context_length_exceeded", "Your input exceeds the context window"))
	for _, c := range []struct {
		name   string
		a, b   answer
		client string
	}{
		{"rate limits", limit, limit, "503 RZ-AI-005"},
		{"a rate limit and a server that is down", limit, server, "502 RZ-AI-005"},
		{"a server that is down and a rate limit", server, limit, "502 RZ-AI-005"},
		{"a rate limit and a spend cap", limit, spent, "502 RZ-AI-005"},
		{"two that are down", server, server, "502 RZ-AI-005"},
		{"two prompts that are too long", long, long, "400 RZ-AI-011"},
		{"a prompt that is too long and a server that is down", long, server, "502 RZ-AI-005"},
		{"a rate limit and a prompt that is too long", limit, long, "502 RZ-AI-005"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
			n.answers["a"], n.answers["b"] = []answer{c.a}, []answer{c.b}
			n.ask(t, chat).check(t, "a b", c.client)
		})
	}
	t.Run("nothing but cooldowns", func(t *testing.T) {
		n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b")...))
		n.answers["a"], n.answers["b"] = []answer{limit}, []answer{limit}
		n.ask(t, chat).check(t, "a b", "503 RZ-AI-005")
		n.ask(t, chat).check(t, "", "503 RZ-AI-004")
	})
}

// TestChargeOfAbandonedAttempts: every attempt is settled for itself, the one that
// Provider Fallback has abandoned at R or at the larger part that it has reported
// (docs/architecture/06-ai-llm-gateway.md "Settlement"). R is 150 tokens here, and the
// answer of b has used 15.
func TestChargeOfAbandonedAttempts(t *testing.T) {
	started := func(input int) answer {
		return events(fmt.Sprintf(`{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude","stop_reason":null,"stop_sequence":null,`+
			`"usage":{"input_tokens":%d,"output_tokens":1}}}`, input), `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
	}
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		body    string
		a       answer
		settled usage.Settlement
		charge  int64
	}{
		{name: "a timeout", body: chat, a: lost(dialect.FailurePreContent), settled: usage.SettlementAbandoned, charge: 150 + 15},
		{name: "a stream that has reported less than R", dialect: anthropic, body: chatStream, a: started(20), settled: usage.SettlementAbandoned, charge: 150 + 15},
		{name: "a stream that has reported more than R", dialect: anthropic, body: chatStream, a: started(400), settled: usage.SettlementAbandoned, charge: 401 + 15},
		{name: "an error status", body: chat, a: status(http.StatusTooManyRequests, ""), settled: usage.SettlementFailed, charge: 15},
		{name: "a connection that fails", body: chat, a: lost(dialect.FailureConnect), settled: usage.SettlementFailed, charge: 15},
		{name: "a refusal that is an answer", body: chat, a: answer{body: refused, header: header()}, settled: usage.SettlementReported, charge: 9 + 15},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback, ContentPolicyFallback: ptr(true)}, candidate{name: "a", dialect: c.dialect}, candidate{name: "b"}))
			n.budgeted = true
			n.answers["a"] = []answer{c.a}
			out := n.send(t, modelcalltest.Request{Body: c.body, Input: 100, Output: ptr(int64(50))}, nil)
			out.check(t, "a b", "b")
			if got := out.call.Attempts()[0].Settlement; got != c.settled {
				t.Errorf("the attempt at a is settled as %q, want %q", got, c.settled)
			}
			if got := out.calls.Charge(); got != c.charge {
				t.Errorf("Charge() = %d, want %d", got, c.charge)
			}
		})
	}
}

// TestClientLeaves: a client that goes away ends its request without a word against
// the candidate that was working on it.
func TestClientLeaves(t *testing.T) {
	leaves := answer{after: time.Second, leaves: true}
	for _, c := range []struct {
		name  string
		a, b  []answer
		asked string
		told  []string
		// next is what the request behind it asks.
		next string
	}{
		{name: "during the first attempt", a: []answer{leaves, {}}, asked: "a", next: "a"},
		{
			name: "during a retry", a: []answer{status(http.StatusInternalServerError, ""), leaves, {}},
			asked: "a a", told: []string{"failed 1 at a: server_error"}, next: "a",
		},
		{
			name: "during a fallback", a: []answer{status(http.StatusTooManyRequests, "")}, b: []answer{leaves, {}},
			asked: "a b", told: []string{"failed 1 at a: rate_limit", "fallback from a to b: rate_limit"}, next: "b",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback}, named("a", "b", "c")...))
			n.retries = 1
			n.answers["a"], n.answers["b"] = c.a, c.b
			out := n.send(t, modelcalltest.Request{Body: chat, Input: 100, Output: ptr(int64(50))}, nil)
			out.check(t, c.asked, "gone")
			if !slices.Equal(out.told, c.told) {
				t.Errorf("heard %q, want %q", out.told, c.told)
			}
			if got := out.calls.Charge(); got != 150 {
				t.Errorf("Charge() = %d, want R, 150, for the attempt that the client has left", got)
			}
			n.ask(t, chat).check(t, c.next, c.next)
		})
	}
}

// message returns a message of an AWS event stream.
func message(t *testing.T, event, payload string) string {
	t.Helper()
	var fields []byte
	for _, f := range [][2]string{{eventstream.HeaderMessageType, "event"}, {eventstream.HeaderEventType, event}, {eventstream.HeaderContentType, "application/json"}} {
		var err error
		if fields, err = eventstream.AppendHeader(fields, f[0], f[1]); err != nil {
			t.Fatal(err)
		}
	}
	m, err := eventstream.Append(nil, eventstream.Message{HeaderBlock: fields, Payload: []byte(payload)})
	if err != nil {
		t.Fatal(err)
	}
	return string(m)
}

// natives are requests to the APIs of the providers, whole or as a stream.
func natives(d v1alpha1.AIDialect, stream bool) modelcalltest.Request {
	r := modelcalltest.Request{Dialect: d, Stream: stream, Body: chat}
	switch d {
	case anthropic:
		r.Body = `{"model":"chat","max_tokens":100,"messages":[{"role":"user","content":"hello"}]}`
	case gemini:
		r.Body = `{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`
	case bedrock:
		r.Body = `{"messages":[{"role":"user","content":[{"text":"hello"}]}]}`
	case openai, mistral, ollama:
	}
	if stream && (d == openai || d == anthropic) {
		r.Body = strings.Replace(r.Body, "{", `{"stream":true,`, 1)
	}
	return r
}

// TestContentPolicyRefusals: an answer that a provider has emptied for its content
// policy goes to the client as it is, and with contentPolicyFallback to the next
// candidate first. One that a guardrail of the request itself has stopped is an answer
// like any other.
func TestContentPolicyRefusals(t *testing.T) {
	const (
		claudeOpens = `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"claude","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":412,"output_tokens":1}}}`
		claudeEnds  = `{"type":"message_stop"}`
	)
	jsonType, streamType := "application/json", "application/vnd.amazon.eventstream"
	for _, c := range []struct {
		name    string
		dialect v1alpha1.AIDialect
		stream  bool
		a, b    answer
		// guardrail is an answer that a guardrail has stopped.
		guardrail bool
	}{
		{
			name: "openai", dialect: openai,
			a: answer{body: refused}, b: answer{},
		},
		{
			name: "openai, streamed", dialect: openai, stream: true,
			a: events(chatOpens, refusedStream, chatDone), b: answer{},
		},
		{
			name: "anthropic", dialect: anthropic,
			a: answer{body: `{"id":"m1","type":"message","role":"assistant","model":"claude","content":[],"stop_reason":"refusal","stop_sequence":null,"usage":{"input_tokens":412,"output_tokens":0}}`},
			b: answer{},
		},
		{
			name: "anthropic, streamed", dialect: anthropic, stream: true,
			a: events(claudeOpens, `{"type":"message_delta","delta":{"stop_reason":"refusal","stop_sequence":null},"usage":{"output_tokens":0}}`, claudeEnds),
			b: events(claudeOpens, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello."}}`, `{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}`, claudeEnds),
		},
		{
			name: "gemini", dialect: gemini,
			a: answer{body: `{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"},"usageMetadata":{"promptTokenCount":12,"totalTokenCount":12}}`},
			b: answer{body: `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hello."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}`},
		},
		{
			name: "gemini, streamed", dialect: gemini, stream: true,
			a: events(`{"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":12,"totalTokenCount":12}}`),
			b: events(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Hello."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":5,"totalTokenCount":17}}`),
		},
		{
			name: "bedrock", dialect: bedrock,
			a: answer{body: `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"content_filtered","usage":{"inputTokens":33,"outputTokens":0,"totalTokens":33}}`},
			b: answer{body: `{"output":{"message":{"role":"assistant","content":[{"text":"Hello."}]}},"stopReason":"end_turn","usage":{"inputTokens":33,"outputTokens":5,"totalTokens":38}}`},
		},
		{
			name: "bedrock, streamed", dialect: bedrock, stream: true,
			a: answer{body: message(t, "messageStart", `{"role":"assistant"}`) + message(t, "messageStop", `{"stopReason":"content_filtered"}`) +
				message(t, "metadata", `{"usage":{"inputTokens":33,"outputTokens":0,"totalTokens":33}}`)},
			b: answer{body: message(t, "messageStart", `{"role":"assistant"}`) + message(t, "contentBlockDelta", `{"contentBlockIndex":0,"delta":{"text":"Hello."}}`) +
				message(t, "contentBlockStop", `{"contentBlockIndex":0}`) + message(t, "messageStop", `{"stopReason":"end_turn"}`) +
				message(t, "metadata", `{"usage":{"inputTokens":33,"outputTokens":5,"totalTokens":38}}`)},
		},
		{
			name: "a guardrail of bedrock", dialect: bedrock, guardrail: true,
			a: answer{body: `{"output":{"message":{"role":"assistant","content":[{"text":"I cannot help with that."}]}},"stopReason":"guardrail_intervened","usage":{"inputTokens":0,"outputTokens":0,"totalTokens":0}}`},
		},
		{
			name: "a guardrail of bedrock without a message", dialect: bedrock, guardrail: true,
			a: answer{body: `{"output":{"message":{"role":"assistant","content":[]}},"stopReason":"guardrail_intervened","usage":{"inputTokens":0,"outputTokens":0,"totalTokens":0}}`},
		},
		{
			name: "a guardrail of bedrock, streamed", dialect: bedrock, stream: true, guardrail: true,
			a: answer{body: message(t, "messageStart", `{"role":"assistant"}`) + message(t, "messageStop", `{"stopReason":"guardrail_intervened"}`) +
				message(t, "metadata", `{"usage":{"inputTokens":0,"outputTokens":0,"totalTokens":0}}`)},
		},
	} {
		for _, w := range []*answer{&c.a, &c.b} {
			if w.header == nil && w.body != "" {
				w.header = http.Header{"Content-Type": {jsonType}}
				if c.stream {
					w.header.Set("Content-Type", streamType)
				}
			}
		}
		for _, onPolicy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, contentPolicyFallback: %v", c.name, onPolicy), func(t *testing.T) {
				n := newNode(aimodel(t, v1alpha1.AIModelSpec{Strategy: fallback, ContentPolicyFallback: &onPolicy},
					candidate{name: "a", dialect: c.dialect}, candidate{name: "b", dialect: c.dialect}))
				n.answers["a"], n.answers["b"] = []answer{c.a}, []answer{c.b}
				out := n.send(t, natives(c.dialect, c.stream), nil)
				switch {
				case c.guardrail:
					out.check(t, "a", "a")
				case onPolicy:
					out.check(t, "a b", "b")
				default:
					out.check(t, "a", "a refuses")
				}
				if out.client != "b" && out.body != c.a.body {
					t.Errorf("the client got %q, want the answer as a gave it", out.body)
				}
			})
		}
	}
}

// TestRefusalInTheEnd: with contentPolicyFallback the client gets a refusal only where
// no other candidate has an answer, and then as its provider gave it.
func TestRefusalInTheEnd(t *testing.T) {
	asAnswer := answer{body: refused, header: header()}
	asError := status(http.StatusBadRequest, problem("invalid_request_error", "content_filter", "The prompt was filtered"))
	for _, c := range []struct {
		name          string
		a, b          answer
		limit         *int32
		asked, client string
	}{
		{name: "the next one is down", a: asAnswer, b: status(http.StatusBadGateway, ""), asked: "a b", client: "a refuses"},
		{name: "the next one is down, after an error", a: asError, b: status(http.StatusBadGateway, ""), asked: "a b", client: "400 RZ-AI-012"},
		{name: "the next one refuses it too", a: asError, b: asAnswer, asked: "a b", client: "b refuses"},
		{name: "the next one calls it invalid", a: asAnswer, b: status(http.StatusBadRequest, ""), asked: "a b", client: "400 RZ-AI-011"},
		{name: "limits.maxAttempts", a: asAnswer, limit: ptr(int32(1)), asked: "a", client: "a refuses"},
		{name: "the next one answers", a: asAnswer, asked: "a b", client: "b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(aimodel(t, v1alpha1.AIModelSpec{
				Strategy: fallback, ContentPolicyFallback: ptr(true), Limits: &v1alpha1.AIModelLimits{MaxAttempts: c.limit},
			}, named("a", "b")...))
			n.answers["a"], n.answers["b"] = []answer{c.a}, []answer{c.b}
			out := n.ask(t, chat)
			out.check(t, c.asked, c.client)
			if strings.HasSuffix(c.client, " refuses") && out.body != refused {
				t.Errorf("the client got %q, want the refusal as it came", out.body)
			}
		})
	}
}
