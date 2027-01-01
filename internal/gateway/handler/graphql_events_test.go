// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// What becomes of an operation of a session whose service or whose Policies fail it
// (docs/architecture/07-multi-protocol.md "Subscriptions"): the client hears why, for the
// id of the operation alone, and everything else on the session goes on.

const (
	// smallChunks lets an event have no more than smallChunk bytes.
	smallChunks = "  limits:\n    maxChunkBytes: 32Ki\n"
	smallChunk  = 32 << 10
	// overEvents has the subscriptions of an Upstream come as event streams.
	overEvents = "  graphql:\n    subscriptions: sse\n"
)

// What the client of the operation a hears of a service that fails it.
var (
	tooLarge = denied("a", "RZ-RT-013", "Streamed chunk too large")
	dropped  = denied("a", "RZ-UP-009", "Bad Gateway")
	noResult = denied("a", "RZ-RT-015", "the answer to the operation is no GraphQL result: it has neither data nor errors")
	noJSON   = denied("a", "RZ-RT-015", "the answer to the operation is not strict JSON")
	noAnswer = denied("a", "RZ-UP-011", "the service answered with an error status and no result")
	unopened = denied("a", "RZ-UP-007", "Bad Gateway")
)

// beside checks that a session goes on after an operation of it, with the id a, has come
// to its end: a subscription that was there before gets its events, and the id is free
// for another operation, whose answer is mine. done waits for the end first.
func (n *served) beside(t *testing.T, g *guest, others *socket) (done func()) {
	t.Helper()
	bytes, units, places := n.budget.Used(), n.units.InUse(), n.units.LongLived()
	return func() {
		t.Helper()
		waitUntil(t, "the end of the operation", func() bool {
			return n.units.InUse() == units && n.units.LongLived() == places && n.budget.Used() == bytes
		})
		others.gives(news)
		g.hears(gets("w", news))
		n.ups.answer = answered
		g.tells(begins("a", "{you{id}}"))
		g.hears(gets("a", mine), ended("a"))
		others.completes()
		g.hears(ended("w"))
		g.leaves()
		g.wantRecord(1000, "")
	}
}

// resultOf returns a result that is as many bytes long.
func resultOf(size int) string {
	const head, tail = `{"data":{"text":"`, `"}}`
	return head + strings.Repeat("x", size-len(head)-len(tail)) + tail
}

// TestSessionSubscriptionEnds covers how a subscription ends whose service has it over a
// WebSocket, but does not complete it: with errors of its own, which the client gets as
// they are, or with an error of the Node's about what is wrong with the events or with
// the service, which gets the goodbye that answers that.
func TestSessionSubscriptionEnds(t *testing.T) {
	const strange = "the service does not keep to the protocol of the subscription"
	// The cap is that of the message, which has more than the result.
	largest := smallChunk + 1 - len(gets("1", "0"))
	for _, tt := range []struct {
		name string
		// does is what the service does once it has the operation.
		does func(*socket)
		// hears is what the client of the subscription a gets.
		hears []string
	}{
		{"errors of the service", func(s *socket) {
			s.gives(news)
			s.Send(inText, messageOf("error", "1", `[{"message":"no news","path":["news"]},{"message":"at all"}]`))
			s.WantGoodbye(1000, "")
		}, []string{gets("a", news), messageOf("error", "a", `[{"message":"no news","path":["news"]},{"message":"at all"}]`)}},
		{"events with errors", func(s *socket) {
			s.gives(`{"errors":[{"message":"a storm"}],"data":null}`)
			s.gives(`{"data":{"news":null},"errors":[{"message":"no news"}],"extensions":{"at":7}}`)
			s.completes()
		}, []string{gets("a", `{"errors":[{"message":"a storm"}],"data":null}`), gets("a", `{"data":{"news":null},"errors":[{"message":"no news"}],"extensions":{"at":7}}`), ended("a")}},
		{"an event of the size of the cap", func(s *socket) {
			s.gives(resultOf(largest))
			s.completes()
		}, []string{gets("a", resultOf(largest)), ended("a")}},
		{"an event over the cap", func(s *socket) {
			s.Feed(s.Encode(inText, gets("1", resultOf(largest+1))))
			s.WantGoodbye(1009, "")
		}, []string{tooLarge}},
		{"an event that is no result", func(s *socket) {
			s.gives(news)
			s.gives(`{"news":"rain"}`)
			s.left()
		}, []string{gets("a", news), noResult}},
		{"an event that is a text", func(s *socket) {
			s.gives(`"rain"`)
			s.left()
		}, []string{noResult}},
		{"a message of another protocol", func(s *socket) {
			s.Send(inText, messageOf("data", "1", news))
			s.WantGoodbye(4004, "a service sends no message of this type")
		}, []string{denied("a", "RZ-RT-015", strange)}},
		{"an event for another operation", func(s *socket) {
			s.Send(inText, gets("2", news))
			s.WantGoodbye(4004, "the message is for an operation that nobody asked for")
		}, []string{denied("a", "RZ-RT-015", strange)}},
		{"errors that are no list", func(s *socket) {
			s.Send(inText, messageOf("error", "1", `{"message":"no news"}`))
			s.WantGoodbye(4004, "the payload of the error message is no list of errors")
		}, []string{denied("a", "RZ-RT-015", strange)}},
		{"a goodbye before the end", func(s *socket) {
			s.gives(news)
			s.Bye(1000, "")
			s.WantGoodbye(1000, "")
		}, []string{gets("a", news), dropped}},
		{"a goodbye with a code of the service", func(s *socket) {
			s.Bye(4500, "a secret of the service")
			s.WantGoodbye(4500, "a secret of the service")
		}, []string{dropped}},
		{"a connection that breaks", func(s *socket) {
			s.gives(news)
			s.Leave()
		}, []string{gets("a", news), dropped}},
		{"frames that nobody may send", func(s *socket) {
			s.Send(0x80|0x3, "")
			s.WantGoodbye(1002, "")
		}, []string{dropped}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := talks{edge: smallChunks}.open(t)
			defer n.resting()()
			g := n.meet()
			others := g.subscribed("w")[0]
			done := n.beside(t, g, others)
			s := g.subscribed("a")[0]
			played := make(chan struct{})
			go func() { defer close(played); tt.does(s) }()
			g.hears(tt.hears...)
			<-played
			done()
		})
	}
}

// TestSessionSubscriptionUnopened covers a subscription that its service does not take:
// the client gets the errors with which the service has answered in the place of the
// connection, or one of the Node's about why there is none.
func TestSessionSubscriptionUnopened(t *testing.T) {
	refused := func(status int, body string) func(*served, sent) reply {
		return func(*served, sent) reply {
			return reply{status: status, header: http.Header{"Content-Type": {"application/json"}}, body: body}
		}
	}
	opens := func(n *served, s sent) reply { return n.ups.opens(s) }
	for _, tt := range []struct {
		name string
		// answer answers the handshake, and does what the service does on a connection.
		answer func(*served, sent) reply
		does   func(*testing.T, *served, *socket)
		hears  string
	}{
		{"errors in the place of the connection", refused(http.StatusForbidden, `{"errors":[{"message":"not for you"}]}`), nil, messageOf("error", "a", `[{"message":"not for you"}]`)},
		{"an answer without a result", refused(http.StatusServiceUnavailable, "<html>"), nil, noAnswer},
		{"an answer that opens nothing", refused(http.StatusOK, mine), nil, unopened},
		{"no connection", func(*served, sent) reply {
			return reply{err: &net.OpError{Op: "dial", Err: errors.New("refused")}}
		}, nil, unopened},
		{"another subprotocol", func(n *served, s sent) reply {
			s.header.Set("Sec-Websocket-Protocol", legacy)
			return n.ups.opens(s)
		}, nil, unopened},
		{"a goodbye in the place of the acknowledgment", opens, func(_ *testing.T, _ *served, s *socket) {
			s.Want(inText, sayInit)
			s.Bye(4403, "Forbidden")
			s.WantGoodbye(4403, "Forbidden")
		}, denied("a", "RZ-UP-004", "Bad Gateway")},
		{"no acknowledgment for 5 seconds", opens, func(t *testing.T, n *served, s *socket) {
			s.Want(inText, sayInit)
			due := n.clk.Now().Add(5 * time.Second)
			if err := n.clk.BlockUntilDue(t.Context(), due); err != nil {
				t.Fatal(err)
			}
			n.clk.Advance(5 * time.Second)
			s.WantClose(4504, "Connection acknowledgement timeout")
		}, denied("a", "RZ-UP-003", "Gateway Timeout")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := talks{}.open(t)
			defer n.resting()()
			g := n.meet()
			others := g.subscribed("w")[0]
			done := n.beside(t, g, others)
			n.ups.answer = func(s sent) reply { return tt.answer(n, s) }
			g.tells(begins("a", watch))
			if tt.does != nil {
				tt.does(t, n, n.socket())
			}
			g.hears(tt.hears)
			done()
		})
	}
}

// TestSessionEventStream covers subscriptions whose service has them over Server-Sent
// Events: each is a POST of its own, and the client of the session gets the same as from
// a service with WebSockets.
func TestSessionEventStream(t *testing.T) {
	const event, complete = "event: next\ndata: " + news + "\n\n", "event: complete\ndata:\n\n"
	for _, tt := range []struct {
		name string
		does func(*flow)
		// answer, unless it is nil, is what the service answers with instead.
		answer func(sent) reply
		hears  []string
	}{
		{"its events and its end", func(e *flow) { e.sends(": hello\n\n" + event + event + complete) }, nil, []string{gets("a", news), gets("a", news), ended("a")}},
		{"a stream that ends before", func(e *flow) { e.sends(event); _ = e.Close() }, nil, []string{gets("a", news), dropped}},
		{"a stream that breaks", func(e *flow) { e.sends(event); _ = e.CloseWithError(errors.New("reset")) }, nil, []string{gets("a", news), dropped}},
		{"an event over the cap", func(e *flow) { _, _ = e.Write([]byte("event: next\ndata: " + resultOf(smallChunk) + "\n\n")) }, nil, []string{tooLarge}},
		{"an event that is no result", func(e *flow) { e.sends("event: next\ndata: rain\n\n") }, nil, []string{noJSON}},
		{"a result in the place of the stream", nil, answered, []string{gets("a", mine), ended("a")}},
		{"errors in the place of the stream", nil, func(sent) reply { return jsonReply(`{"errors":[{"message":"not for you"}]}`) }, []string{messageOf("error", "a", `[{"message":"not for you"}]`)}},
		{"something else in its place", nil, func(sent) reply { return reply{status: http.StatusBadGateway, body: "<html>"} }, []string{noAnswer}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := talks{edge: smallChunks, upstream: overEvents}.open(t)
			defer n.resting()()
			streams := func(s sent) reply { return n.ups.streams(s) }
			n.ups.answer = streams
			g := n.meet()
			g.tells(begins("w", watch))
			others := <-n.ups.feeds
			others.sends(event)
			g.hears(gets("w", news))
			n.ups.take()
			bytes, units := n.budget.Used(), n.units.InUse()

			if tt.answer != nil {
				n.ups.answer = tt.answer
			}
			g.tells(begins("a", watch))
			played := make(chan struct{})
			go func() {
				defer close(played)
				if tt.does != nil {
					tt.does(<-n.ups.feeds)
				}
			}()
			g.hears(tt.hears...)
			<-played
			got := n.one()
			if got.method != http.MethodPost || got.uri != "/graphql" || got.body != operation(watch, "") || got.header.Get("Accept") != "text/event-stream" || got.header.Get("Upgrade") != "" {
				t.Errorf("the service got %s %s %v with %s, want the operation in a POST for an event stream", got.method, got.uri, got.header, got.body)
			}
			waitUntil(t, "the end of the operation", func() bool { return n.units.InUse() == units && n.budget.Used() == bytes })
			others.sends(event + complete)
			g.hears(gets("w", news), ended("w"))
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
	t.Run("a client that lets go", func(t *testing.T) {
		n := talks{upstream: overEvents}.open(t)
		defer n.resting()()
		n.ups.answer = n.ups.streams
		g := n.meet()
		g.tells(begins("a", watch))
		e := <-n.ups.feeds
		e.sends(event)
		g.hears(gets("a", news))
		g.tells(ended("a"))
		select {
		case <-e.asked.gone:
		case <-time.After(wspeer.Watchdog):
			t.Fatal("the service still has the request")
		}
		g.leaves()
		g.wantRecord(1000, "")
	})
}

// TestSessionAnswers covers the one result of a query or of a mutation, which comes out
// of the answer of its service: a result with data goes out as it is and the operation is
// complete, one with errors alone ends it as refused, and an answer that is no result is
// one of the Node's errors. The Upstream asks once.
func TestSessionAnswers(t *testing.T) {
	media := func(status int, typ, body string) reply {
		return reply{status: status, header: http.Header{"Content-Type": {typ}}, body: body}
	}
	for _, tt := range []struct {
		name   string
		answer reply
		hears  []string
	}{
		{"data", jsonReply(mine), []string{gets("a", mine), ended("a")}},
		{"data as another service writes it", jsonReply("\n{ \"data\" : { \"me\" : null } }\n"), []string{gets("a", "\n{ \"data\" : { \"me\" : null } }\n"), ended("a")}},
		{"data and errors", jsonReply(`{"errors":[{"message":"half"}],"data":{"me":null}}`), []string{gets("a", `{"errors":[{"message":"half"}],"data":{"me":null}}`), ended("a")}},
		{"data that is null", jsonReply(`{"errors":[{"message":"none"}],"data":null}`), []string{gets("a", `{"errors":[{"message":"none"}],"data":null}`), ended("a")}},
		{"errors alone", jsonReply(`{"errors":[{"message":"not for you"},{"message":"nor for me"}],"extensions":{"at":7}}`), []string{messageOf("error", "a", `[{"message":"not for you"},{"message":"nor for me"}]`)}},
		{"errors under an error status", media(http.StatusBadRequest, "application/graphql-response+json", `{"errors":[{"message":"not for you"}]}`), []string{messageOf("error", "a", `[{"message":"not for you"}]`)}},
		{"a result of the size of the cap", jsonReply(resultOf(smallChunk)), []string{gets("a", resultOf(smallChunk)), ended("a")}},
		{"a result over the cap", jsonReply(resultOf(smallChunk + 1)), []string{tooLarge}},
		{"another object", jsonReply(`{"ok":true}`), []string{noResult}},
		{"an empty list of errors", jsonReply(`{"errors":[]}`), []string{denied("a", "RZ-RT-015", "the service answered with no data and no errors")}},
		{"a member twice", jsonReply(`{"data":null,"data":{}}`), []string{noJSON}},
		{"no JSON", media(http.StatusOK, "text/html", "<html>"), []string{noJSON}},
		{"no body", reply{status: http.StatusNoContent}, []string{noJSON}},
		{"an error status", media(http.StatusInternalServerError, "text/plain", "boom"), []string{noAnswer}},
		{"an event stream", media(http.StatusOK, "text/event-stream", "event: next\ndata: "+mine+"\n\n"), []string{noJSON}},
		{"a connection that breaks", reply{err: errors.New("reset")}, []string{denied("a", "RZ-UP-004", "Bad Gateway")}},
	} {
		for _, document := range []string{me, "mutation{pay}"} {
			t.Run(tt.name+" for "+document, func(t *testing.T) {
				n := talks{edge: smallChunks, upstream: "  retries: {attempts: 0}\n"}.open(t)
				defer n.resting()()
				g := n.meet()
				others := g.subscribed("w")[0]
				done := n.beside(t, g, others)
				n.ups.answer = func(sent) reply { return tt.answer }
				g.tells(begins("a", document))
				g.hears(tt.hears...)
				done()
			})
		}
	}
}

// TestSessionOperationRetries covers what is sent again of the operations of a session
// (docs/architecture/09-traffic-management-and-resilience.md "Retries"), each of which has
// requests of its own whose first ends with a reset or a 503: a query comes again, and a
// mutation does not.
func TestSessionOperationRetries(t *testing.T) {
	const pay = "mutation{pay}"
	reset, busy := reply{err: errors.New("reset")}, reply{status: http.StatusServiceUnavailable}
	for _, tt := range []struct {
		name, document string
		first          reply
		sent           int
		hears          []string
	}{
		{"a query that a reset ended", me, reset, 2, []string{gets("a", mine), ended("a")}},
		{"a query with a 503", me, busy, 2, []string{gets("a", mine), ended("a")}},
		{"a mutation that a reset ended", pay, reset, 1, []string{denied("a", "RZ-UP-004", "Bad Gateway")}},
		{"a mutation with a 503", pay, busy, 1, []string{noAnswer}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			attempts := 0
			n := talks{answer: func(sent) reply {
				if attempts++; attempts == 1 {
					return tt.first
				}
				return jsonReply(mine)
			}}.open(t)
			defer n.resting()()
			g := n.meet()
			n.ups.take()
			g.tells(begins("a", tt.document))
			g.hears(tt.hears...)
			got := n.ups.take()
			if len(got) != tt.sent {
				t.Fatalf("the service got %d requests, want %d", len(got), tt.sent)
			}
			for _, s := range got {
				if s.method != http.MethodPost || s.body != got[0].body {
					t.Errorf("an attempt sent %s %s, want the POST of %s", s.method, s.body, got[0].body)
				}
			}
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}

// TestSessionOperationLog covers what the Node's log has at debug of the operations of a
// session, of which no access record tells: a line for each that failed, with the Route, the
// Upstream that it came to and what is behind the code that its client got. It has none for
// one that is complete, that its client lets go of or that its service ends with errors, and
// no word of a service.
func TestSessionOperationLog(t *testing.T) {
	const secret = "words of the service"
	lines := func(route string, want ...string) []string {
		for i := range want {
			want[i] = "DEBUG a GraphQL operation has failed resource_kind=Route resource_name=" + route + " " + want[i]
		}
		return want
	}
	check := func(n *served, want []string) {
		t.Helper()
		if got := n.logs.with("a GraphQL operation"); !slices.Equal(got, want) {
			t.Errorf("the log has\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		if n.logs.has(secret) {
			t.Error("the log has words of a service")
		}
	}

	n := talks{
		route: attached("own"), docs: []string{operationRules("own", `{maxSessionOperations: 2, maxAliases: 0}`, "")},
		answer: func(s sent) reply {
			switch {
			case strings.Contains(s.body, "gone"):
				return reply{err: errors.New("reset")}
			case strings.Contains(s.body, "page"):
				return reply{status: http.StatusInternalServerError, header: http.Header{"Content-Type": {"text/html"}}, body: secret}
			case strings.Contains(s.body, "none"):
				return jsonReply(`{"errors":[{"message":"` + secret + `"}]}`)
			default:
				return jsonReply(mine)
			}
		},
	}.open(t)
	g := n.meet()
	for _, tt := range []struct{ document, hears string }{
		{"{gone}", denied("a", "RZ-UP-007", "Bad Gateway")},
		{"{page}", denied("a", "RZ-UP-011", "the service answered with an error status and no result")},
		{"{none}", messageOf("error", "a", `[{"message":"`+secret+`"}]`)},
		{"{a:me{id}}", messageOf("error", "a", "["+errorAt("the operation has 1 alias, over the limit of 0", 1)+"]")},
	} {
		g.tells(begins("a", tt.document))
		g.hears(tt.hears)
	}
	g.tells(begins("a", me))
	g.hears(gets("a", mine), ended("a"))
	services := g.subscribed("s", "w")
	g.tells(begins("a", me))
	g.hears(messageOf("error", "a", "["+errorOf("RZ-RT-033", "the session has 2 operations, as many as it may have at once")+"]"))
	services[0].gives(news)
	g.hears(gets("s", news))
	services[0].Bye(4403, secret)
	g.hears(denied("s", "RZ-UP-009", "Bad Gateway"))
	services[0].WantGoodbye(4403, secret)
	g.tells(ended("w"))
	services[1].left()
	g.leaves()
	check(n, lines("graphql",
		"upstream=shop error=RZ-UP-007: upstream reset error: reset",
		"upstream=shop error=RZ-UP-011: the service answered with an error status and no result: "+
			"RZ-RT-015: the answer to the operation is not strict JSON",
		"error=RZ-RT-033: graphql: a Policy has refused the operation",
		"error=RZ-RT-033: the session has 2 operations, as many as it may have at once",
		"upstream=shop error=RZ-UP-009: the service closed the connection with the code 4403"))

	l := reads(t, "")
	r := l.reader()
	r.tells(begins("s", lentWhole))
	s := l.socket()
	s.takes(t)
	s.Bye(4403, secret)
	r.hears(denied("s", "RZ-UP-009", "Bad Gateway"))
	s.WantGoodbye(4403, secret)
	r.leaves()
	check(l.served, lines("library", "upstream=loans error=RZ-UP-009: the service closed the connection with the code 4403"))
}

// chunked returns the talks of a Node with the Policy own, which does what do says to
// each chunk of a session, with the spec lines extra.
func chunked(extra string, do func(filter.Chunk) filter.Result) talks {
	return talks{
		route: attached("own"), docs: []string{pluginPolicy("own", "onChunk", extra)},
		replace: plugins{"own": func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result { return do(x.Chunk()) }}.as(),
	}
}

// TestSessionChunkPolicies covers what a Policy may do in onChunk to a result: to the
// answer of a query, to an event, and to the errors with which a service has ended an
// operation, which it sees as the result that they are. It may change the result, drop
// it, and end the operation; where it cannot decide, its failureMode does; and what it
// makes of a result has to be one.
func TestSessionChunkPolicies(t *testing.T) {
	const changed, other, stop = `{"data":{"masked":true}}`, `[{"message":"masked"}]`, "RZ-RL-003"
	replaces := func(text string, then func(filter.Chunk)) func(filter.Chunk) filter.Result {
		return func(c filter.Chunk) filter.Result {
			if err := c.Replace([]byte(text)); err != nil {
				return filter.Undecided("", err)
			}
			if then != nil {
				then(c)
			}
			return filter.Next()
		}
	}
	ends := func(code string) func(filter.Chunk) { return func(c filter.Chunk) { c.End(code) } }
	fails := func(filter.Chunk) filter.Result { return filter.Undecided("", errors.New("no decision")) }
	for _, tt := range []struct {
		name string
		talks
		// result is what the client gets of a result, "" in the place of that itself, and
		// over is set where the operation is over with it. errors is what it gets of
		// errors alone, which are the end anyway.
		result []string
		over   bool
		errors []string
	}{
		{"that lets each pass", chunked("", func(filter.Chunk) filter.Result { return filter.Next() }), []string{""}, false, []string{""}},
		{"that changes it", chunked("", replaces(changed, nil)), []string{gets("a", changed)}, false, []string{gets("a", changed), ended("a")}},
		{"that has errors for it", chunked("", replaces(`{"errors":`+other+`}`, nil)), []string{gets("a", `{"errors":`+other+`}`)}, false, []string{messageOf("error", "a", other)}},
		{"that drops it", chunked("", replaces("", nil)), nil, false, []string{ended("a")}},
		{"that ends the operation behind it", chunked("", func(c filter.Chunk) filter.Result { c.End(""); return filter.Next() }), []string{"", ended("a")}, true, []string{""}},
		{"that ends the operation in its place", chunked("", replaces("", ends(""))), []string{ended("a")}, true, []string{ended("a")}},
		{"that ends the operation with a code", chunked("", func(c filter.Chunk) filter.Result { c.End(stop); return filter.Next() }), []string{"", denied("a", stop, "Too Many Requests")}, true, []string{""}},
		{"that ends it with a code in its place", chunked("", replaces("", ends(stop))), []string{denied("a", stop, "Too Many Requests")}, true, []string{denied("a", stop, "Too Many Requests")}},
		{"that makes something else of it", chunked("", replaces(`{"masked":true}`, nil)), []string{denied("a", "RZ-PLG-007", "Bad Gateway")}, true, []string{denied("a", "RZ-PLG-007", "Bad Gateway")}},
		{"that cannot decide", chunked("", fails), []string{denied("a", "RZ-PLG-001", "Bad Gateway")}, true, []string{denied("a", "RZ-PLG-001", "Bad Gateway")}},
		{"that cannot decide and fails open", chunked("  failureMode: open\n", fails), []string{""}, false, []string{""}},
	} {
		// hears has the client hear messages, with itself for the empty ones.
		hears := func(g *guest, itself string, messages []string) {
			t.Helper()
			for _, m := range messages {
				if m == "" {
					m = itself
				}
				g.hears(m)
			}
		}
		const none = `[{"message":"not for you"}]`
		t.Run(tt.name+", for a query", func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			g := n.meet()
			g.tells(begins("a", me))
			hears(g, gets("a", mine), tt.result)
			if !tt.over {
				g.hears(ended("a"))
			}
			n.ups.answer = func(sent) reply { return jsonReply(`{"errors":` + none + `}`) }
			g.tells(begins("a", me))
			hears(g, messageOf("error", "a", none), tt.errors)
			g.leaves()
			g.wantRecord(1000, "")
		})
		t.Run(tt.name+", for a subscription", func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			g := n.meet()
			s := g.subscribed("a")[0]
			s.gives(news)
			hears(g, gets("a", news), tt.result)
			if tt.over {
				s.left()
			} else {
				s.gives(news)
				hears(g, gets("a", news), tt.result)
				s.completes()
				g.hears(ended("a"))
			}
			s = g.subscribed("a")[0]
			s.Send(inText, messageOf("error", "1", none))
			s.WantGoodbye(1000, "")
			hears(g, messageOf("error", "a", none), tt.errors)
			g.leaves()
			g.wantRecord(1000, "")
		})
	}
}
