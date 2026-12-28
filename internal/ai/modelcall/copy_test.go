// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// longest is the longest document that the tests ask a Copy for.
const longest = 4 << 10

const (
	eventStream  = "text/event-stream"
	chatStreamed = `{"model":"chat","stream":true,"messages":[{"role":"user","content":"hello"}]}`
)

// chatEvents is a streamed answer of the façade, which says Hello.
func chatEvents() string {
	const head = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"chat","choices":[{"index":0,"delta":`
	return head + `{"role":"assistant","content":""},"finish_reason":null}]}` + "\n\n" +
		head + `{"content":"Hel"},"finish_reason":null}]}` + "\n\n" +
		head + `{"content":"lo"},"finish_reason":null}]}` + "\n\n" +
		head + `{},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
}

// answered takes x to an answer with the body, which the last attempt has used u for,
// and gives the client of the Copy the pieces of it.
func answered(t *testing.T, x *modelcalltest.Exchange, contentType, body string, u ai.Usage) *modelcall.Copy {
	t.Helper()
	x.Answer(contentType, body)
	modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], modelcall.End{Settlement: usage.SettlementReported, Usage: u, Stop: dialect.StopEnd})
	return x.Call.Copy(x, longest)
}

// received has the client get body in pieces of n bytes.
func received(x *modelcalltest.Exchange, body string, n int) {
	for len(body) > n {
		x.Calls.Sent(x, []byte(body[:n]), false)
		body = body[n:]
	}
	x.Calls.Sent(x, []byte(body), false)
}

// TestCopyIsTheDocument: whether the client got a stream or a document, and however
// its bytes were split, the Copy is the document of the API, with what the attempt has
// used where the stream did not say it.
func TestCopyIsTheDocument(t *testing.T) {
	const document = `{
		"id": "c1", "object": "chat.completion", "created": 1, "model": "chat",
		"choices": [{"index": 0, "message": {"role": "assistant", "content": "Hello"}, "finish_reason": "stop"}],
		"usage": {"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5}
	}`
	const said = `{"id":"c1","object":"chat.completion","created":1,"model":"chat",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5`
	for _, c := range []struct{ name, request, contentType, body, want string }{
		{"a document", chat, "application/json", document, said + `}}`},
		{
			"a stream", chatStreamed, eventStream, chatEvents(),
			said + `,"prompt_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"completion_tokens_details":{"reasoning_tokens":0}}}`,
		},
	} {
		for _, n := range []int{1, 7, 1 << 20} {
			x := modelcalltest.New(t, modelcalltest.Request{Body: c.request})
			before := x.Budget.Reserved
			kept := answered(t, x, c.contentType, c.body, ai.Usage{Input: 3, Output: 2})
			received(x, c.body, n)
			x.Calls.Sent(x, nil, true)
			doc, err := kept.Document(x)
			if err != nil {
				t.Fatalf("%s in pieces of %d bytes: %v", c.name, n, err)
			}
			if string(doc) != c.want {
				t.Errorf("%s in pieces of %d bytes makes\n%s\nwant\n%s", c.name, n, doc, c.want)
			}
			if x.Budget.Reserved < before+int64(len(doc)) {
				t.Errorf("%s: %d bytes are reserved beside the request for a document of %d", c.name, x.Budget.Reserved-before, len(doc))
			}
			if kept.Release(x); x.Budget.Reserved != before {
				t.Errorf("%s: %d bytes stay reserved after Release", c.name, x.Budget.Reserved-before)
			}
		}
	}
}

// TestCopyWithoutADocument: a Copy says why there is no document, and lets go of all
// that it has reserved as soon as it knows.
func TestCopyWithoutADocument(t *testing.T) {
	long := strings.Repeat("x", longest)
	tool := func(input string) string {
		return "event: message_start\n" + `data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"chat","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n" +
			"event: content_block_start\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t","name":"f","input":{}}}` + "\n\n" +
			"event: content_block_delta\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"` + input + `"}}` + "\n\n" +
			"event: content_block_stop\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n" +
			"event: message_delta\n" + `data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":2}}` + "\n\n" +
			"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	}
	messages := modelcalltest.Request{Dialect: v1alpha1.AIDialectAnthropic, Body: `{"model":"chat","max_tokens":9,"stream":true,"messages":[{"role":"user","content":"hi"}]}`}
	facade := modelcalltest.Request{Body: chatStreamed}
	malformed := dialect.ErrMalformed
	for _, c := range []struct {
		name    string
		request modelcalltest.Request
		body    string
		cut     bool
		room    int64
		want    error
	}{
		{name: "a client that left", request: facade, body: chatEvents(), cut: true, want: modelcall.ErrCut},
		{name: "a client that got nothing", request: facade, cut: true, want: modelcall.ErrCut},
		{name: "an answer over the limit", request: facade, body: strings.Replace(chatEvents(), "Hel", long, 1), want: jsonval.ErrTooLarge},
		{name: "an answer over the limit whose client left", request: facade, body: strings.Replace(chatEvents(), "Hel", long, 1), cut: true, want: jsonval.ErrTooLarge},
		{name: "no room in the buffer budget", request: facade, body: chatEvents(), room: 1, want: filter.ErrBudget},
		{name: "a stream that ends in the middle", request: facade, body: chatEvents()[:300], want: malformed},
		{name: "a stream that reports a failure", request: facade, body: `data: {"error":{"message":"overloaded"}}` + "\n\n", want: malformed},
		{name: "the input of a tool that is one brace", request: messages, body: tool(`{`), want: malformed},
		{name: "the input of a tool that is one bracket", request: messages, body: tool(`[`), want: malformed},
		{name: "the input of a tool that is a brace and a space", request: messages, body: tool(`{ `), want: malformed},
		{name: "the input of a tool with a string that has no end", request: messages, body: tool(`{\"a\":\"b`), want: malformed},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := modelcalltest.New(t, c.request)
			before := x.Budget.Reserved
			kept := answered(t, x, eventStream, c.body, ai.Usage{})
			if c.room > 0 {
				x.Budget.Limit = before + c.room
			}
			received(x, c.body, 1<<20)
			if !c.cut {
				x.Calls.Sent(x, nil, true)
			}
			doc, err := kept.Document(x)
			if doc != nil || !errors.Is(err, c.want) {
				t.Errorf("Document = %q, %v, want an error that matches %v", doc, err, c.want)
			}
			if x.Budget.Reserved != before {
				t.Errorf("%d bytes stay reserved", x.Budget.Reserved-before)
			}
		})
	}
}

// TestCopyNeedsAnAnswer: there is nothing to copy of a response that no model wrote.
func TestCopyNeedsAnAnswer(t *testing.T) {
	message := func(status int, generated bool) *filtertest.Message {
		return &filtertest.Message{Code: status, Gen: generated, Raw: []byte(`{}`)}
	}
	vectors := modelcalltest.Request{Path: "/v1/embeddings", Body: `{"model":"chat","input":"hi"}`}
	for _, c := range []struct {
		name    string
		request modelcalltest.Request
		message *filtertest.Message
	}{
		{"an error of the provider", modelcalltest.Request{Body: chat}, message(http.StatusTooManyRequests, false)},
		{"an answer of the Node", modelcalltest.Request{Body: chat}, message(http.StatusOK, true)},
		{"vectors", vectors, message(http.StatusOK, false)},
	} {
		x := modelcalltest.New(t, c.request)
		x.Msg = c.message
		if kept := x.Call.Copy(x, longest); kept != nil {
			t.Errorf("%s has a Copy", c.name)
		}
		// The Calls hear of every answer that a client gets.
		x.Calls.Sent(x, []byte(`{}`), true)
	}
}

// stoppedTee is a filter.Tee that has stopped for a reason, as that of a Node says.
type stoppedTee struct {
	filtertest.Tee
	reason int
}

// Skipped is the method of body.Tee.
func (s *stoppedTee) Skipped() (skipped bool, reason int) { return true, s.reason }

// teed is the Exchange of a request whose Route rewrites answers, with the tee of
// what the provider has sent.
type teed struct {
	*modelcalltest.Exchange
	tee filter.Tee
}

// TeeResponse implements filter.Exchange.
func (x *teed) TeeResponse(limit int64) filter.Tee {
	x.TeeLimit = limit
	return x.tee
}

// TestCopyOfTheProvidersAnswer: on a Route with a Policy that rewrites answers, the
// Copy is what the provider has sent, in the framing that this had, and not what the
// client gets.
func TestCopyOfTheProvidersAnswer(t *testing.T) {
	const doc = `{"id":"c1","object":"chat.completion","created":1,"model":"chat","choices":[{"index":0,"message":{"role":"assistant","content":"Hello"},"finish_reason":"stop"}]}`
	tooLong := http.Header{"Content-Type": {"application/json"}, "Content-Length": {"9999999"}}
	for _, c := range []struct {
		name   string
		header http.Header
		tee    filter.Tee
		// left says that the client has not got the rewritten answer to its end.
		left bool
		want string
		err  error
	}{
		{name: "a document", header: http.Header{"Content-Type": {"application/json"}}, tee: &filtertest.Tee{Body: []byte(doc), Complete: true}, want: doc},
		{name: "a stream", header: http.Header{"Content-Type": {eventStream}}, tee: &filtertest.Tee{Body: []byte(chatEvents()), Complete: true}, want: doc},
		{name: "a copy without an end", tee: &filtertest.Tee{Body: []byte(doc)}, err: modelcall.ErrCut},
		{name: "a whole copy whose client left", tee: &filtertest.Tee{Body: []byte(doc), Complete: true}, left: true, err: modelcall.ErrCut},
		{name: "a stream over the limit of the copy", tee: &stoppedTee{reason: emit.SkipSizeLimit}, err: jsonval.ErrTooLarge},
		{name: "a stream for which the budget has no room", tee: &stoppedTee{reason: emit.SkipBufferBudget}, err: filter.ErrBudget},
		{name: "a document whose length is over the limit", header: tooLong, err: jsonval.ErrTooLarge},
		{name: "a document for which the budget has no room", err: filter.ErrBudget},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := &teed{modelcalltest.New(t, modelcalltest.Request{Body: chatStreamed, Options: modelcall.Options{Rewritten: true}}), c.tee}
			before := x.Budget.Reserved
			x.LegStatusV, x.LegHeaderV = http.StatusOK, c.header
			x.Answer("text/plain", "rewritten")
			kept := x.Call.Copy(x, longest)
			x.Calls.Sent(x, []byte("rewritten"), !c.left)
			got, err := kept.Document(x)
			if string(got) != c.want || !errors.Is(err, c.err) {
				t.Errorf("Document = %s, %v, want %s and an error that matches %v", got, err, c.want, c.err)
			}
			if want := int64(64 * longest); x.TeeLimit != want {
				t.Errorf("the copy of the stream may have %d bytes, want %d", x.TeeLimit, want)
			}
			if kept.Release(x); x.Budget.Reserved != before {
				t.Errorf("%d bytes stay reserved", x.Budget.Reserved-before)
			}
		})
	}
}
