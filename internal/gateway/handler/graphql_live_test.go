// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Subscriptions over Server-Sent Events as a Node serves them
// (docs/architecture/07-multi-protocol.md "Subscriptions"): each is a request of its own,
// whose response has the results as events.

// eventOf returns the event that has a result, and lastEvent is the one behind them all.
func eventOf(result string) string { return "event: next\ndata: " + result + "\n\n" }

const lastEvent = "event: complete\ndata:\n\n"

// What the clients of an operation accept: eventsOnly has nothing but an event stream, and
// eventsToo a result beside it.
const (
	eventsOnly = "text/event-stream"
	eventsToo  = "application/json;q=0.9, text/event-stream"
)

// follow has a client ask for the subscription document, with the header fields given as
// name and value.
func (n *served) follow(target, document string, fields ...string) *liveClient {
	n.t.Helper()
	return n.liveDo(n.request(http.MethodPost, target, operation(document, ""), append([]string{"Content-Type", "application/json", "Accept", "text/event-stream"}, fields...)...))
}

// streaming has the services answer each request for events with an event stream.
func (n *served) streaming() {
	answer := n.ups.answer
	n.ups.answer = func(s sent) reply {
		if s.header.Get("Accept") == "text/event-stream" && s.header.Get("Upgrade") == "" {
			return n.ups.streams(s)
		}
		return answer(s)
	}
}

// provider is the service of a subscription that it has taken, over either transport.
type provider struct {
	// asked is the request that has opened it, and document what that asks for.
	asked    sent
	document string
	// gives sends an event, completes ends the subscription and breaks its transport, left
	// waits for the word that nobody waits for events any more, and ends for the end of the
	// transport without one. idle returns once the client has all the events, for a clock
	// that jumps.
	gives                               func(result string)
	completes, breaks, left, ends, idle func()
}

// provider returns the service of the next subscription, which takes it.
func (n *served) provider() provider {
	n.t.Helper()
	select {
	case s := <-n.ups.sockets:
		return provider{
			asked: s.asked, document: s.takes(n.t),
			gives:     s.gives,
			completes: s.completes,
			breaks:    s.Leave,
			left:      s.left,
			ends:      s.WantEnd,
			idle:      s.idle,
		}
	case e := <-n.ups.feeds:
		return provider{
			asked: e.asked, document: e.asked.body,
			gives:     func(result string) { e.sends(eventOf(result)) },
			completes: func() { e.sends(lastEvent) },
			breaks:    func() { _ = e.Close() },
			left:      func() { n.gone(e) },
			ends:      func() { n.gone(e) },
			idle:      func() { e.sends(":\n\n") },
		}
	case <-time.After(wspeer.Watchdog):
		n.t.Fatal("no service got a subscription")
		return provider{}
	}
}

// gone waits until the Node has given up the request that e answers.
func (n *served) gone(e *flow) {
	n.t.Helper()
	select {
	case <-e.asked.gone:
	case <-time.After(wspeer.Watchdog):
		n.t.Fatal("the service still has the request")
	}
}

// wantEvents checks that the client c has got body, the whole of an event stream with so
// many results, and the access record of that, which it returns.
func (n *served) wantEvents(c *liveClient, events int64, body string) emit.AccessRecord {
	n.t.Helper()
	if got, aborted := c.ends(); aborted || got != body {
		n.t.Errorf("aborted %t, the client got\n%q, want\n%q", aborted, got, body)
	}
	return n.wantStream("", events, int64(len(body)))
}

// wantFailed checks that the client c has got body, of an event stream with one result, and
// an error event with code behind it, and the access record of that.
func (n *served) wantFailed(c *liveClient, body, code string) {
	n.t.Helper()
	got, aborted := c.ends()
	before, d := errorEvent(n.t, got)
	if aborted || before != body || d.Code != code || len(d.RequestID) != 32 {
		n.t.Errorf("aborted %t, the client got\n%q and the problem %+v, want\n%q and %s", aborted, before, d, body, code)
	}
	n.wantStream(code, 1, int64(len(got)))
}

// wantAgain checks that the client c has got body, of an event stream with so many results,
// and is told to subscribe again, and the access record of that.
func (n *served) wantAgain(c *liveClient, events int64, body string) {
	n.t.Helper()
	got, aborted := c.ends()
	if before, _ := retryHint(n.t, got); aborted || before != body {
		n.t.Errorf("aborted %t, the client got\n%q, want\n%q and the hint", aborted, got, body)
	}
	n.wantStream("", events, int64(len(got)))
}

// wantStream checks the access record of the last request, a subscription over Server-Sent
// Events that ended with code, and returns it.
func (n *served) wantStream(code string, events, size int64) emit.AccessRecord {
	n.t.Helper()
	rec := n.last()
	if rec.Protocol != protoLabel(emit.ProtoSSE) || rec.Status != http.StatusOK || rec.Code != code || !rec.Messages || rec.MessagesIn != 0 || rec.MessagesOut != events || rec.ResponseBytes != size {
		n.t.Errorf("record = %+v, want an event stream of %d results in %d bytes that ended with %q", rec, events, size, code)
	}
	return rec
}

// transports are the two ways to a service of a subscription, by the spec lines of its
// Upstream.
func transports() map[string]string { return map[string]string{"websocket": "", "sse": overEvents} }

// TestSubscriptionEvents follows a subscription over Server-Sent Events, for each way to
// serve it, each way to its service and each form of the request: the service gets the
// operation once, the response begins as soon as that has it, with a header section of the
// Node, and each event goes out at once.
func TestSubscriptionEvents(t *testing.T) {
	for way, of := range ways() {
		for transport, lines := range transports() {
			for _, method := range []string{http.MethodPost, http.MethodGet} {
				t.Run(way+" over "+transport+" for a "+method, func(t *testing.T) {
					n := of.open(t, attachments{upstream: lines})
					defer n.resting()()
					n.streaming()
					m := handlertest.NewListener()
					n.active.Listeners[0].Metrics = m.M
					fields := []string{"Accept", "text/event-stream", "Authorization", "Bearer p1", "X-Tenant", "acme"}
					r := n.request(http.MethodPost, of.path+"?debug=1", operation(lent, `,"operationName":null`), append(fields, "Content-Type", "application/json")...)
					if method == http.MethodGet {
						r = n.request(http.MethodGet, of.path+"?debug=1&query="+url.QueryEscape(lent), "", fields...)
					}
					c := n.liveDo(r)
					p := n.provider()
					c.began()
					want := http.Header{"Content-Type": {"text/event-stream"}, "Cache-Control": {"no-store"}, "Vary": {"Accept"}, "Date": c.hdr["Date"]}
					if !maps.EqualFunc(c.hdr, want, slices.Equal[[]string]) {
						t.Errorf("the response has the header %v, want %v", c.hdr, want)
					}
					if h := p.asked.header; h.Get("Authorization") != "Bearer p1" || h.Get("X-Tenant") != "acme" || !strings.Contains(p.document, "lent") {
						t.Errorf("the service got %s with the header %v", p.document, h)
					}
					if websocket := p.asked.header.Get("Upgrade") != ""; websocket != (transport == "websocket") || !websocket && p.asked.method != http.MethodPost {
						t.Errorf("the service got a %s with the header %v, want a subscription over %s", p.asked.method, p.asked.header, transport)
					}
					for range 2 {
						p.gives(lentText)
						if got := c.next(); got != eventOf(lentText) {
							t.Errorf("the client gets %q at once, want the event", got)
						}
					}
					n.clk.Advance(3 * time.Second)
					p.completes()
					rec := n.wantEvents(c, 2, eventOf(lentText)+eventOf(lentText)+lastEvent)
					if rec.Method != method || rec.Upstream == "" || !strings.HasPrefix(rec.Endpoint, rec.Upstream+".example") || rec.Attempts != 1 || rec.Duration != 3*time.Second {
						t.Errorf("record = %+v, want a response of 3 s, with its leg", rec)
					}
					if v := m.Sessions[emit.ProtoSSE].Values(); !slices.Equal(v, []uint64{uint64(3 * time.Second)}) {
						t.Errorf("durations = %v, want one event stream of 3 s", v)
					}
					if got, want := m.Requests.Events(), (handlertest.ListenerRequest{Protocol: emit.ProtoSSE, Status: http.StatusOK, Origin: emit.OriginUpstream}); len(got) != 1 || got[0] != want {
						t.Errorf("counted %+v, want %+v", got, want)
					}
					if got := n.ups.take(); len(got) != 1 {
						t.Errorf("the services got %d requests, want one", len(got))
					}
				})
			}
		}
	}
}

// TestSubscriptionPhases covers which Phases run for a subscription over Server-Sent Events
// (docs/architecture/07-multi-protocol.md "Filter Chain applicability per protocol"): those
// of a request up to the response, on whose header section onResponse runs once, then
// onChunk for each event, and onLog at the end.
func TestSubscriptionPhases(t *testing.T) {
	seen := &notes{}
	n := talks{
		route: attached("client"), upstream: attached("leg", "whole"),
		docs: []string{
			pluginPolicy("client", "onRequestHeaders, onRequestBody, onRoute, onResponse, onChunk, onLog", ""),
			pluginPolicy("leg", "onUpstreamRequest, onUpstreamResponseHeaders, onChunk", ""),
			pluginPolicy("whole", "onUpstreamResponseBody", "  failureMode: open\n"),
		},
		replace: plugins{"client": seen.noting("client"), "leg": seen.noting("leg"), "whole": seen.noting("whole")}.as(),
	}.open(t)
	defer n.resting()()
	c := n.follow("/graphql", watch)
	p := n.provider()
	c.began()
	seen.want(t, "up to the response", "client onRequestHeaders POST application/json", "client onRequestBody POST application/json "+operation(watch, ""), "client onRoute",
		"leg onUpstreamRequest GET websocket", "leg onUpstreamResponseHeaders 101", "client onResponse 200")
	for range 2 {
		p.gives(news)
		c.next()
		seen.want(t, "of an event", "leg onChunk "+news, "client onChunk "+news)
	}
	p.completes()
	n.wantEvents(c, 2, eventOf(news)+eventOf(news)+lastEvent)
	seen.want(t, "at the end", "client onLog 200")
}

// TestSubscriptionResponsePolicies covers the Policies of the response of a subscription:
// they see and change its header section, as that of any response, and what the client gets
// is what they leave.
func TestSubscriptionResponsePolicies(t *testing.T) {
	n := talks{route: attached("fields", "shop"), docs: []string{
		policy("fields", v1alpha1.PolicyTypeHeaders, `{response: {set: [{name: X-Served-By, value: ruralz}]}}`, ""),
		policy("shop", v1alpha1.PolicyTypeCORS, `{allowOrigins: ["https://shop.example"], allowMethods: [POST]}`, ""),
	}}.open(t)
	defer n.resting()()
	c := n.follow("/graphql", watch, "Origin", "https://shop.example")
	p := n.provider()
	c.began()
	if h := c.hdr; h.Get("X-Served-By") != "ruralz" || h.Get("Access-Control-Allow-Origin") != "https://shop.example" || h.Get("Content-Type") != "text/event-stream" {
		t.Errorf("the response has the header %v, want what the Policies made of it", h)
	}
	p.completes()
	n.wantEvents(c, 0, lastEvent)
}

// TestSubscriptionRefused covers a subscription over Server-Sent Events that does not come to
// an event stream: the client gets the reason in the place of the response, in the words of
// GraphQL where it is one of the operation, and in a problem document else. A client that
// takes nothing but events gets these words in them, and nobody the status of the reason.
func TestSubscriptionRefused(t *testing.T) {
	// words are the reasons in the words of GraphQL.
	words := func(code, message string) string { return `{"errors":[` + errorOf(code, message) + `]}` }
	for _, tt := range []struct {
		name string
		talks
		document string
		// before readies the Node, and does is what the service does, nil for one that gets
		// nothing.
		before func(*served)
		does   func(*testing.T, *served)
		status int
		code   string
		// body is the response in the words of GraphQL.
		body string
	}{
		{name: "a document that does not parse", document: "subscription{", status: http.StatusBadRequest, code: "RZ-RT-033", body: `{"errors":[{"message":"expected a selection, found the end of the document","locations":[{"line":1,"column":14}],"extensions":{"code":"RZ-RT-033"}}]}`},
		{
			name: "a limit of operations", talks: talks{route: attached("flat"), docs: []string{operationRules("flat", `{maxAliases: 0}`, "")}}, document: "subscription{a:news{text}}",
			status: http.StatusBadRequest, code: "RZ-RT-033", body: `{"errors":[` + errorAt("the operation has 1 alias, over the limit of 0", 1) + `]}`,
		},
		{
			name: "a rate limit", talks: talks{route: attached("rare"), docs: []string{policy("rare", v1alpha1.PolicyTypeRateLimit, `{limits: [{requests: 1, window: 1h}], localOnly: true}`, "")}},
			before: func(n *served) { n.ask("/graphql", operation(me, "")) }, status: http.StatusTooManyRequests, code: "RZ-RL-001",
		},
		{name: "a full share", before: func(n *served) {
			for n.units.EnterLongLived(handlertest.DefaultLimits().MaxLongLivedPercent) {
				n.t.Cleanup(n.units.LeaveLongLived)
			}
		}, status: http.StatusServiceUnavailable, code: codeFull},
		{name: "no room for its events", does: func(_ *testing.T, n *served) {
			s := n.socket()
			s.Want(inText, sayInit)
			for {
				st, err := stream.Open(stream.Config{Budget: n.budget, MaxChunk: 1})
				if err != nil {
					break
				}
				defer st.Close()
			}
			s.Send(inText, sayAck)
			s.WantClose(1000, "")
		}, status: http.StatusServiceUnavailable, code: codeBudget},
		{name: "a service that nobody reaches", before: func(n *served) {
			n.ups.answer = func(sent) reply { return reply{err: errors.New("refused")} }
		}, does: func(*testing.T, *served) {}, status: http.StatusBadGateway, code: "RZ-UP-007"},
		{name: "a goodbye in the place of the acknowledgment", does: func(_ *testing.T, n *served) {
			s := n.socket()
			s.Want(inText, sayInit)
			s.Bye(4403, "Forbidden")
			s.WantClose(4403, "Forbidden")
		}, status: http.StatusBadGateway, code: "RZ-UP-004"},
		{name: "no acknowledgment for 5 seconds", does: func(t *testing.T, n *served) {
			s := n.socket()
			s.Want(inText, sayInit)
			if err := n.clk.BlockUntilDue(t.Context(), n.clk.Now().Add(5*time.Second)); err != nil {
				t.Fatal(err)
			}
			n.clk.Advance(5 * time.Second)
			s.WantClose(4504, "Connection acknowledgement timeout")
		}, status: http.StatusGatewayTimeout, code: "RZ-UP-003"},
		{name: "no acknowledgment for the timeout of the Route", talks: talks{route: "  timeout: 2s\n"}, does: func(_ *testing.T, n *served) {
			s := n.socket()
			s.Want(inText, sayInit)
			n.clk.Advance(2 * time.Second)
			s.WantClose(1000, "")
		}, status: http.StatusGatewayTimeout, code: "RZ-UP-003"},
		{name: "a message of another protocol", does: func(_ *testing.T, n *served) {
			s := n.socket()
			s.Want(inText, sayInit)
			s.Send(inText, sayPong)
			s.Send(inText, gets("1", news))
			s.WantClose(4004, "the first message is no connection_ack")
		}, status: http.StatusBadGateway, code: "RZ-RT-015", body: words("RZ-RT-015", "the service does not keep to the protocol of the subscription")},
		{name: "events that nobody can read", talks: talks{upstream: overEvents}, before: func(n *served) {
			n.ups.answer = func(sent) reply {
				return reply{status: http.StatusOK, header: http.Header{"Content-Type": {"text/event-stream"}, "Content-Encoding": {"gzip"}}, body: "\x1f\x8b"}
			}
		}, does: func(*testing.T, *served) {}, status: http.StatusBadGateway, code: "RZ-RT-015", body: words("RZ-RT-015", "the service answered with events that nobody can read")},
	} {
		for _, accept := range []string{eventsOnly, eventsToo} {
			t.Run(tt.name+" for "+accept, func(t *testing.T) {
				n := tt.open(t)
				if tt.before != nil {
					tt.before(n)
				}
				n.ups.take()
				defer n.resting()()
				document := tt.document
				if document == "" {
					document = watch
				}
				came := make(chan result)
				go func() {
					came <- n.do(n.request(http.MethodPost, "/graphql", operation(document, ""), "Content-Type", "application/json", "Accept", accept))
				}()
				if tt.does != nil {
					tt.does(t, n)
				}
				res := <-came
				status, protocol := tt.status, emit.ProtoGraphQL
				switch {
				case tt.body == "":
					wantProblem(t, res, tt.status, tt.code)
				case accept == eventsOnly:
					status, protocol = http.StatusOK, emit.ProtoSSE
					wantForm(t, res, status, eventsOnly, eventOf(tt.body)+lastEvent)
				default:
					wantForm(t, res, tt.status, "application/json", tt.body)
				}
				if rec := n.last(); rec.Protocol != protoLabel(protocol) || rec.Status != status || rec.Code != tt.code || (rec.Upstream != "") != (tt.does != nil) {
					t.Errorf("record = %+v, want a request of %s that ended with %d %s", rec, protoLabel(protocol), status, tt.code)
				}
				if got := n.ups.take(); tt.does == nil && len(got) != 0 {
					t.Errorf("the service got %+v", got)
				}
			})
		}
	}
}

// wantForm checks that res has this status, this Content-Type and this body.
func wantForm(t *testing.T, res result, status int, contentType, body string) {
	t.Helper()
	if got := res.Header().Get("Content-Type"); res.Code != status || got != contentType || res.Body.String() != body {
		t.Errorf("answered %d %s\n%q, want %d %s\n%q", res.Code, got, res.Body, status, contentType, body)
	}
}

// TestSubscriptionAnsweredPlainly covers a service that answers a subscription with one
// response of its own, over either transport: that is the client's, as the answer to any
// other request, and the Policies that read the body of a response read this one. A client
// that takes nothing but events gets a result in them, whatever status it came with.
func TestSubscriptionAnsweredPlainly(t *testing.T) {
	const text = `{"errors":[{"message":"not before 2026-10-01"}]}`
	refusal := reply{status: http.StatusForbidden, header: http.Header{"Content-Type": {"application/graphql-response+json"}, "X-Reason": {"tenant"}}, body: text}
	for name, tt := range map[string]struct {
		talks
		answer reply
		want   string
	}{
		"in the place of a connection": {talks{}, refusal, text},
		"in the place of a stream":     {talks{upstream: overEvents}, refusal, text},
		"with one result":              {talks{upstream: overEvents}, jsonReply(news), news},
		"to a Policy of the Route": {talks{
			upstream: overEvents, route: attached("own"),
			docs: []string{policy("own", v1alpha1.PolicyTypeTransformResponse, `{replace: [{path: "errors.*.message", pattern: "2026.*", replacement: hidden}]}`, "  failureMode: open\n")},
		}, refusal, strings.ReplaceAll(text, "2026-10-01", "hidden")},
	} {
		t.Run(name, func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			n.ups.answer = func(sent) reply {
				a := tt.answer
				a.header = a.header.Clone()
				return a
			}
			for _, accept := range []string{eventsToo, eventsOnly} {
				res := n.ask("/graphql", operation(watch, ""), "Accept", accept)
				status, protocol, alone := tt.answer.status, emit.ProtoGraphQL, accept == eventsOnly
				if alone {
					status, protocol = http.StatusOK, emit.ProtoSSE
					wantForm(t, res, status, eventsOnly, eventOf(tt.want)+lastEvent)
				} else {
					wantForm(t, res, status, tt.answer.header.Get("Content-Type"), tt.want)
				}
				if got, want := res.Header().Get("X-Reason"), tt.answer.header.Get("X-Reason"); got != want {
					t.Errorf("X-Reason is %q for %s, want %q", got, accept, want)
				}
				if rec := n.last(); rec.Protocol != protoLabel(protocol) || rec.Status != status || rec.Code != "" || rec.Upstream != "shop" || rec.Messages != alone {
					t.Errorf("record = %+v, want the answer of the service for %s", rec, accept)
				}
			}
		})
	}
}

// TestSubscriptionEventsEnd covers how an event stream may end that has begun: with the
// words of a complete one where the service completes the subscription or ends it with
// errors, which are the last result then, and else with an error event, which has the
// problem document of the reason.
func TestSubscriptionEventsEnd(t *testing.T) {
	for _, tt := range []struct {
		name, route string
		// does is what the service does once the client has an event.
		does func(*served, provider)
		// code is that of the error event, "" for a stream that is complete.
		code string
	}{
		{"complete", "", func(_ *served, p provider) { p.completes() }, ""},
		{"a service that breaks off", "", func(_ *served, p provider) { p.breaks() }, "RZ-UP-009"},
		{"an event that is no result", "", func(_ *served, p provider) { p.gives(`{"news":"rain"}`); p.left() }, "RZ-RT-015"},
		{"the timeout of the Route", "  timeout: 10s\n", func(n *served, p provider) { n.clk.Advance(10 * time.Second); p.left() }, "RZ-UP-009"},
		{"the timeout of a Route that names none", "", func(n *served, p provider) { n.clk.Advance(time.Hour); p.left() }, "RZ-UP-009"},
	} {
		for transport, lines := range transports() {
			t.Run(tt.name+" over "+transport, func(t *testing.T) {
				n := talks{route: tt.route, upstream: lines, quiet: true}.open(t)
				defer n.resting()()
				n.streaming()
				c := n.follow("/graphql", watch)
				p := n.provider()
				c.began()
				p.gives(news)
				c.next()
				tt.does(n, p)
				if tt.code != "" {
					n.wantFailed(c, eventOf(news), tt.code)
				} else {
					n.wantEvents(c, 1, eventOf(news)+lastEvent)
				}
			})
		}
	}
	t.Run("errors of the service", func(t *testing.T) {
		n := talks{}.open(t)
		defer n.resting()()
		c := n.follow("/graphql", watch)
		s := n.socket()
		s.takes(t)
		s.gives(news)
		s.Send(inText, messageOf("error", "1", `[{"message":"no news"},{"message":"at all"}]`))
		s.WantGoodbye(1000, "")
		n.wantEvents(c, 2, eventOf(news)+eventOf(`{"errors":[{"message":"no news"},{"message":"at all"}]}`)+lastEvent)
	})
	t.Run("an event over the cap", func(t *testing.T) {
		n := talks{edge: smallChunks}.open(t)
		defer n.resting()()
		largest := smallChunk + 1 - len(gets("1", "0"))
		c := n.follow("/graphql", watch)
		s := n.socket()
		s.takes(t)
		s.gives(resultOf(largest))
		s.Feed(s.Encode(inText, gets("1", resultOf(largest+1))))
		s.WantGoodbye(1009, "")
		n.wantFailed(c, eventOf(resultOf(largest)), "RZ-RT-013")
	})
}

// TestSubscriptionChunkPolicies covers what a Policy may do in onChunk to an event of a
// client over Server-Sent Events: as on a session, it sees the result alone and may put
// another one in its place, drop it, or end the stream.
func TestSubscriptionChunkPolicies(t *testing.T) {
	const changed, stop = "{\"data\":\n{\"masked\":true}}", "RZ-RL-003"
	replaces := func(text string) func(filter.Chunk) filter.Result {
		return func(c filter.Chunk) filter.Result {
			if err := c.Replace([]byte(text)); err != nil {
				return filter.Undecided("", err)
			}
			return filter.Next()
		}
	}
	ends := func(code string) func(filter.Chunk) filter.Result {
		return func(c filter.Chunk) filter.Result { c.End(code); return filter.Next() }
	}
	fails := func(filter.Chunk) filter.Result { return filter.Undecided("", errors.New("no decision")) }
	for _, tt := range []struct {
		name string
		talks
		// event is what the client gets of an event, over is set where the stream ends with
		// it, and code is that of the error event then.
		event string
		over  bool
		code  string
	}{
		{"that lets each pass", chunked("", func(filter.Chunk) filter.Result { return filter.Next() }), eventOf(news), false, ""},
		{"that changes it", chunked("", replaces(changed)), eventOf(`{"data": {"masked":true}}`), false, ""},
		{"that drops it", chunked("", replaces("")), "", false, ""},
		{"that ends the stream behind it", chunked("", ends("")), eventOf(news), true, ""},
		{"that ends the stream with a code", chunked("", ends(stop)), eventOf(news), true, stop},
		{"that makes something else of it", chunked("", replaces(`event: complete`)), "", true, "RZ-PLG-007"},
		{"that cannot decide", chunked("", fails), "", true, "RZ-PLG-001"},
		{"that cannot decide and fails open", chunked("  failureMode: open\n", fails), eventOf(news), false, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := tt.open(t)
			defer n.resting()()
			c := n.follow("/graphql", watch)
			p := n.provider()
			p.gives(news)
			switch {
			case !tt.over:
				p.gives(news)
				p.completes()
				n.wantEvents(c, 2, tt.event+tt.event+lastEvent)
			case tt.code == "":
				p.left()
				n.wantEvents(c, 1, tt.event+lastEvent)
			default:
				p.left()
				n.wantFailed(c, tt.event, tt.code)
			}
		})
	}
}

// TestSubscriptionGoesAway covers an event stream whose snapshot becomes closing or whose
// Node drains: the client is told to subscribe again, as nothing failed. An event that the
// Node has in hand goes out before, if the other subgraphs have their part of it within 5
// seconds, and no other one begins.
func TestSubscriptionGoesAway(t *testing.T) {
	const (
		document = "subscription{lent{id book{title}}}"
		event    = `{"data":{"lent":{"id":"l1","book":{"__typename":"Book","isbn":"1"}}}}`
		whole    = `{"data":{"lent":{"id":"l1","book":{"title":"Notes"}}}}`
	)
	for _, why := range []string{codeGrace, codeDrain} {
		for transport, lines := range transports() {
			t.Run("between two events for "+why+" over "+transport, func(t *testing.T) {
				n := talks{upstream: lines}.open(t)
				defer n.resting()()
				n.streaming()
				c := n.follow("/graphql", watch)
				p := n.provider()
				c.began()
				p.gives(news)
				c.next()
				goodbyes(n.kit, n.active)[why]()
				p.left()
				n.wantAgain(c, 1, eventOf(news))
			})
		}
		for name, late := range map[string]bool{"with an event in hand": false, "with an event that takes too long": true} {
			t.Run(name+" for "+why, func(t *testing.T) {
				l := newLibrary(t, nil, func(o *kitOptions) { o.start = beyondDeadlines() })
				l.serve(bundle{supergraph: version2})
				defer l.resting()()
				asked, goOn := make(chan struct{}), make(chan struct{})
				l.instead["books"] = func(s sent) reply {
					close(asked)
					select {
					case <-goOn:
						return l.answer(s)
					case <-s.gone:
						return reply{err: context.Canceled}
					}
				}
				c := l.follow("/library", document)
				p := l.provider()
				c.began()
				p.gives(event)
				<-asked
				goodbyes(l.kit, l.active)[why]()
				l.clk.Advance(5*time.Second - 1)
				if late {
					l.clk.Advance(1)
					p.left()
					l.wantAgain(c, 0, "")
					return
				}
				close(goOn)
				p.left()
				l.wantAgain(c, 1, eventOf(whole))
			})
		}
	}
}

// TestSubscriptionClientLeaves covers a client over Server-Sent Events that is gone, and one
// that takes nothing any more: the service of its subscription learns that nobody waits, and
// nothing failed.
func TestSubscriptionClientLeaves(t *testing.T) {
	for transport, lines := range transports() {
		t.Run("gone, over "+transport, func(t *testing.T) {
			n := talks{upstream: lines}.open(t)
			defer n.resting()()
			n.streaming()
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			c := n.liveDo(n.request(http.MethodPost, "/graphql", operation(watch, ""), "Content-Type", "application/json", "Accept", "text/event-stream").WithContext(ctx))
			p := n.provider()
			c.began()
			p.gives(news)
			c.next()
			leave()
			p.left()
			if got, _ := c.ends(); got != eventOf(news) {
				t.Errorf("the client got %q, want the event before it left", got)
			}
			n.wantStream("", 1, int64(len(eventOf(news))))
		})
		t.Run("stalled, over "+transport, func(t *testing.T) {
			n := talks{upstream: lines}.open(t)
			defer n.resting()()
			n.streaming()
			c := n.follow("/graphql", watch)
			p := n.provider()
			c.began()
			resume := c.stallFrom()
			defer resume()
			p.gives(news)
			<-c.stalled
			n.clk.Advance(WriteWindow)
			p.left()
			if got, _ := c.ends(); got != "" {
				t.Errorf("the client got %q, want nothing", got)
			}
			n.wantStream("", 1, 0)
		})
	}
}
