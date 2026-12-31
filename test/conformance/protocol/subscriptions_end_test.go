// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/ravindu-rev/ruralz/internal/gateway/handler"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/testkit/otlpsink"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// Documents of how operations and their sessions end.
const (
	operationEndDoc  = "docs/architecture/07-multi-protocol.md#end-of-an-operation"
	operationsEndDoc = "docs/architecture/07-multi-protocol.md#end-of-a-session-of-operations"
)

const (
	// ackWait is how long a service has to acknowledge the connection of a subscription.
	ackWait = 5 * time.Second
	// eventWrites is how long the client of a session of operations may take nothing.
	eventWrites = 30 * time.Second
	// requestTime is the timeout of a Route that names none.
	requestTime = 15 * time.Second
)

// scene is a client that asks a Node for a subscription, and the way to its service.
type scene struct {
	n *broadcast
	p proto
	// speaks is the subprotocol of its session, "" for a client of Server-Sent Events.
	speaks string
	way    way
}

// scenes returns one with each kind of client and each kind of way.
func (n *broadcast) scenes() []scene {
	var all []scene
	for _, w := range []way{firstWay(), {events: true, over: upH1}} {
		for _, p := range h1Protos() {
			for _, speaks := range []string{modernProtocol, legacyProtocol} {
				all = append(all, scene{n: n, p: p, speaks: speaks, way: w})
			}
		}
		for _, p := range servedProtos() {
			all = append(all, scene{n: n, p: p, way: w})
		}
	}
	return all
}

// String names the scene.
func (s scene) String() string {
	speaks := s.speaks
	if speaks == "" {
		speaks = "sse"
	}
	return s.p.String() + "-" + speaks + "-" + s.way.String()
}

// life is a subscription whose events a client gets until something ends it.
type life struct {
	t testing.TB
	// g is its client on a session, whose operation "a" it is, and c the one of
	// Server-Sent Events.
	g *guest
	c *subscriber
	// news is its service, and beside that of another subscription on the session, "b",
	// where one case may have two.
	news, beside *publisher
	// got counts its results.
	got int
}

// asks has the client ask for the subscription on the Route /<place>/graphql.
func (s scene) asks(t testing.TB, place string) *life {
	t.Helper()
	l := &life{t: t}
	target, body := "/"+place+"/"+bGraphQL, asksNews(newsText, "tea")
	if s.speaks == "" {
		l.c = s.n.follow(t, s.p, posted(target, body))
		return l
	}
	l.g = s.n.meet(t, s.p, s.speaks, target, nil)
	l.g.begins("a", body)
	return l
}

// live is asks for a subscription that its service has taken, and of which an event has
// passed.
func (s scene) live(t testing.TB, place string) *life {
	t.Helper()
	l := s.asks(t, place)
	l.news = l.services().take(s.way)
	switch {
	case l.c != nil:
		l.c.opens()
	case !s.way.events:
		l.g.begins("b", asksNews(newsText, "coffee"))
		l.beside = l.services().take(s.way)
	default:
	}
	l.works()
	return l
}

// services returns those that the subscriptions of the client reach.
func (l *life) services() *services {
	if l.c != nil {
		return l.c.services
	}
	return l.g.services
}

// lasts has the peers of the subscription wait as long as their test does.
func (l *life) lasts() *life {
	for _, p := range []*publisher{l.news, l.beside} {
		if p != nil && p.peer != nil {
			lasting(p.peer)
		}
	}
	if l.g != nil {
		lasting(l.g.client)
	}
	return l
}

// works has an event pass for each subscription.
func (l *life) works() {
	l.t.Helper()
	l.got++
	result := newsOf("event " + strconv.Itoa(l.got))
	l.news.gives(result)
	if l.c != nil {
		l.c.gets(result)
		return
	}
	l.g.gets("a", result)
	l.worksBeside()
}

// worksBeside has an event pass for the other subscription of the session.
func (l *life) worksBeside() {
	l.t.Helper()
	if l.beside != nil {
		l.beside.gives(newsOf("beside"))
		l.g.gets("b", newsOf("beside"))
	}
}

// released waits until every service knows that nobody waits for its events any more.
func (l *life) released() {
	l.t.Helper()
	l.news.released()
	if l.beside != nil {
		l.beside.released()
	}
}

// completes checks that the client hears that the subscription is over, whose service has
// had its goodbye.
func (l *life) completes() {
	l.t.Helper()
	if l.c != nil {
		l.c.completes(l.got)
		return
	}
	l.g.completes("a")
	l.goesOn()
}

// fails is completes for a subscription that ends with the code.
func (l *life) fails(code string) {
	l.t.Helper()
	if l.c != nil {
		l.c.fails(code, l.got)
		return
	}
	l.g.denied("a", code)
	l.goesOn()
}

// refused checks that the client gets the code for a subscription that no service has
// taken, over HTTP as a problem document with the status.
func (l *life) refused(status int, code string) {
	l.t.Helper()
	if l.c != nil {
		wantProblem(l.t, l.c.instead(status, code), status, code)
		return
	}
	l.g.denied("a", code)
	l.goesOn()
}

// goesOn checks that the session does without the subscription, and ends it.
func (l *life) goesOn() {
	l.t.Helper()
	l.worksBeside()
	if l.beside != nil {
		l.g.drops("b")
		l.beside.released()
	}
	l.g.leaves()
}

// leaves has the client go.
func (l *life) leaves() {
	l.t.Helper()
	if l.c != nil {
		l.c.leave()
		l.released()
		l.c.recorded(l.got)
		return
	}
	l.g.client.Bye(1000, "")
	l.released()
	l.g.ends(1000, "", "")
}

// instead returns the response in the place of an event stream, and checks that its
// access record has the status and the code of a request that was refused. One with status
// 200 is an event stream too, with the error of GraphQL alone.
func (s *subscriber) instead(status int, code string) *response {
	s.t.Helper()
	ctx, protocol := s.ctx(), "graphql"
	if status == http.StatusOK {
		protocol = "sse"
	}
	s.begun(ctx)
	body := s.rest(ctx)
	if rec := s.g.record(s.t, s.trace); rec["status"] != float64(status) || rec["code"] != code || rec["protocol"] != protocol {
		s.t.Errorf("access record %v, want that of a subscription which was refused with %d %s", rec, status, code)
	}
	return &response{Status: s.status, Header: s.header, Body: []byte(body)}
}

// operationEnd is the case of one row of the table of
// docs/architecture/07-multi-protocol.md "End of an operation"; row is the row's first
// cell without code spans.
type operationEnd struct {
	row string
	// sockets says that the row is one of a service on a connection alone.
	sockets bool
	run     func(t *testing.T, s scene)
}

// operationEnds returns the case of each row that needs no timer of the Node but the one
// it is about.
func operationEnds() []operationEnd {
	return []operationEnd{
		{row: "Its service completes it", run: caseServiceCompletes},
		{row: "Its service ends it with an error message", sockets: true, run: caseServiceErrs},
		{row: "The client lets go of it or goes", run: caseClientLetsGo},
		{row: "A service that nobody reaches", run: caseServiceUnreached},
		{row: "A service that does not acknowledge the connection within 5 s (target)", sockets: true, run: caseServiceSilent},
		{row: "A service that drops the connection, or ends it before the operation is over", run: caseServiceGone},
		{row: "A service that breaks the protocol of the operation", sockets: true, run: caseServiceBreaks},
		{row: "An event that is no GraphQL result", run: caseEventSpoiled},
	}
}

// otherOperationEnds names the test of each row that operationEnds has no case of.
func otherOperationEnds() map[string]string {
	return map[string]string{
		"A check, a Policy or a bound that refuses it":  "TestSubscriptions",
		"An event over limits.maxChunkBytes":            "TestSubscriptions",
		"A Policy that fails under failureMode: closed": "TestSubscriptions",
		"A Policy that ends the stream":                 "TestSubscriptions",
		"A client that takes nothing for 30 s (target)": "TestSubscriptionStall",
		"A retired snapshot or a Drain":                 "TestSubscriptionRetired and TestSubscriptionDrain",
		"The Route timeout":                             "TestSubscriptionTimeout",
		// What the Node sends a service is so little that a built one is never at a write
		// for long, no request spends the whole of its buffer budget, and none makes it
		// fail. A goodbye is over long before a grace period or a Drain is.
		"A service that takes nothing for 30 s (target)":    "TestSubscribeServiceTakesNothing of internal/gateway/graphql",
		"A result that the buffer budget has no room for":   "TestSubscribeWithoutRoom of internal/gateway/graphql",
		"The end of the grace period or the Drain deadline": "TestSessionEndedByTheNode and TestSubscriptionGoesAway of internal/gateway/handler",
		"An internal fault": "TestLiveFault of internal/gateway/graphql and TestSessionFault of internal/gateway/handler",
	}
}

// operationsEnd is the case of one row of the table of
// docs/architecture/07-multi-protocol.md "End of a session of operations".
type operationsEnd struct {
	row string
	// run checks the row with the sessions that open begins, each with a subscription.
	run func(t *testing.T, open func() *life)
}

// operationsEnds returns the case of each row that needs no timer of the Node.
func operationsEnds() []operationsEnd {
	return []operationsEnd{
		{row: "A close frame of the client", run: caseGuestCloses},
		{row: "A client that breaks the protocol of WebSocket", run: caseGuestBreaks},
		{row: "A client that vanishes", run: caseGuestVanishes},
		{row: "A message of the client over limits.maxChunkBytes", run: caseGuestOverCap},
	}
}

// otherOperationsEnds names the test of each row that operationsEnds has no case of.
func otherOperationsEnds() map[string]string {
	return map[string]string{
		"connection_terminate":                              "TestSubscriptions",
		"A [mistake of the client](#mistakes-of-a-client)":  "TestSubscriptions",
		"A client that takes nothing for 30 s (target)":     "TestSubscriptionStall",
		"A retired snapshot or a Drain":                     "TestSubscriptionRetired and TestSubscriptionDrain",
		"The Route timeout":                                 "TestSubscriptionTimeout",
		"The end of the grace period or the Drain deadline": "TestSessionEndedByTheNode of internal/gateway/handler",
		"An internal fault, that of one operation included": "TestSessionFault of internal/gateway/handler",
	}
}

// guestMistakes names the case of TestSubscriptions for each row of the table of
// docs/architecture/07-multi-protocol.md "Mistakes of a client": what a protocol says to
// one stands in the case of that.
func guestMistakes() map[string]string {
	const both = "the messages of graphql-transport-ws and the messages of graphql-ws"
	return map[string]string{
		"It offers no protocol that the Node speaks":             "the messages of graphql-transport-ws",
		"It says no connection_init in time":                     "the messages of graphql-transport-ws",
		"It says connection_init again":                          both,
		"It begins an operation before the connection_ack":       both,
		"It begins an operation with the id of one that goes on": both,
		"It says something else that the protocol does not know": both,
	}
}

// TestSubscriptionEndsCovered holds the cases of how operations and their sessions end to
// the tables of docs/architecture/07-multi-protocol.md, so that a row added to one fails
// the suite until it has a case.
func TestSubscriptionEndsCovered(t *testing.T) {
	t.Parallel()
	// Tests run in the package directory, test/conformance/protocol.
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "07-multi-protocol.md"))
	if err != nil {
		t.Fatal(err)
	}
	ends := slices.Collect(maps.Keys(otherOperationEnds()))
	for _, c := range operationEnds() {
		ends = append(ends, c.row)
	}
	sessions := slices.Collect(maps.Keys(otherOperationsEnds()))
	for _, c := range operationsEnds() {
		sessions = append(sessions, c.row)
	}
	for heading, cases := range map[string][]string{
		"### End of an operation":            ends,
		"### End of a session of operations": sessions,
		"#### Mistakes of a client":          slices.Collect(maps.Keys(guestMistakes())),
	} {
		rows := tableRows(t, string(doc), heading)
		slices.Sort(cases)
		slices.Sort(rows)
		if !slices.Equal(rows, cases) {
			t.Errorf("the cases are %q, want the rows of %q: %q", cases, heading, rows)
		}
	}
}

// TestSubscriptionEnds checks the rows of docs/architecture/07-multi-protocol.md "End of
// an operation" that operationEnds has, against one Node: for a client of each session
// protocol and of Server-Sent Events, whose service has a connection or an event stream.
// On a session another subscription goes on.
func TestSubscriptionEnds(t *testing.T) {
	t.Parallel()
	n := startBroadcast(t)
	for _, c := range operationEnds() {
		t.Run(c.row, func(t *testing.T) {
			t.Logf("rule: %s, row %q", operationEndDoc, c.row)
			for _, s := range n.scenes() {
				if !c.sockets || !s.way.events {
					t.Run(s.String(), func(t *testing.T) { c.run(t, s) })
				}
			}
		})
	}
	n.wantNothingHeld(t)
}

// caseServiceCompletes checks a service that has no more events.
func caseServiceCompletes(t *testing.T, s scene) {
	l := s.live(t, s.way.String())
	l.news.completes()
	l.completes()
}

// caseServiceErrs checks a service that ends the subscription with errors, which the
// client gets as they are, in the form that its protocol has for them.
func caseServiceErrs(t *testing.T, s scene) {
	const list = `[{"message":"no more news","path":["news"],"extensions":{"code":"GONE"}}]`
	l := s.live(t, s.way.String())
	l.news.says(said("error", "1", list))
	l.news.peer.WantGoodbye(1000, "")
	switch {
	case l.c != nil:
		l.c.gets(`{"errors":` + list + `}`)
		l.got++
	case s.speaks == legacyProtocol:
		l.g.gets("a", `{"errors":`+list+`}`)
	default:
		l.g.hears(said("error", "a", list))
		l.goesOn()
		return
	}
	l.completes()
}

// caseClientLetsGo checks a client that lets go of the subscription, on a session, or of
// the response with its events.
func caseClientLetsGo(t *testing.T, s scene) {
	l := s.live(t, s.way.String())
	if l.c != nil {
		l.leaves()
		return
	}
	l.g.drops("a")
	l.news.released()
	l.goesOn()
}

// caseServiceUnreached checks a service that nobody answers for.
func caseServiceUnreached(t *testing.T, s scene) {
	s.asks(t, "nobody").refused(http.StatusBadGateway, "RZ-UP-001")
}

// caseServiceSilent checks a service that takes the connection and does not acknowledge
// it.
func caseServiceSilent(t *testing.T, s scene) {
	needsTestClock(t)
	l := s.asks(t, s.way.String())
	service := l.services().reached(s.way)
	if err := s.n.top.Advance(guard(t, exchangeGuard), ackWait); err != nil {
		t.Fatal(err)
	}
	service.peer.WantGoodbye(4504, "Connection acknowledgement timeout")
	l.refused(http.StatusGatewayTimeout, "RZ-UP-003")
}

// caseServiceGone checks a service whose connection or event stream ends while the
// subscription goes on: cut off, in good order, or with a frame that no peer may send. One
// that goes before it has the subscription is a failed leg.
func caseServiceGone(t *testing.T, s scene) {
	ends := []func(*publisher){(*publisher).breaks}
	if s.way.events {
		ends = append(ends, func(p *publisher) { p.does(piece{end: true}) })
	}
	closes := func(code int) func(*publisher) {
		return func(p *publisher) {
			p.peer.Bye(code, closeReason(code))
			p.peer.WantGoodbye(code, closeReason(code))
		}
	}
	if !s.way.events {
		for _, code := range []int{1000, 1011, 4400, wspeer.NoStatus} {
			ends = append(ends, closes(code))
		}
		for _, v := range violations() {
			ends = append(ends, func(p *publisher) {
				v.commit(p.peer)
				p.peer.WantGoodbye(v.code, "")
			})
		}
	}
	for _, end := range ends {
		l := s.live(t, s.way.String())
		end(l.news)
		l.fails("RZ-UP-009")
	}
	if s.way.events {
		return
	}
	for _, end := range []func(*publisher){(*publisher).breaks, closes(4403)} {
		l := s.asks(t, s.way.String())
		end(l.services().reached(s.way))
		l.refused(http.StatusBadGateway, "RZ-UP-004")
	}
}

// caseServiceBreaks checks a service that says what its protocol does not allow, which it
// gets to know in the close frame. The client learns that it was the service, and not what
// it said.
func caseServiceBreaks(t *testing.T, s scene) {
	const text = wspeer.Fin | wspeer.Text
	for _, c := range []struct {
		first        byte
		says, reason string
	}{
		{text, "hello", "the message is not strict JSON"},
		{text, `["next"]`, "the message is no JSON object"},
		{wspeer.Fin | wspeer.Binary, said("next", "1", newsOf("in bytes")), "the message is binary"},
		{text, said("connection_ack", "", ""), "a service sends no message of this type"},
		{text, said("data", "1", newsOf("of graphql-ws")), "a service sends no message of this type"},
		{text, said("next", "2", newsOf("for another one")), "the message is for an operation that nobody asked for"},
		{text, said("complete", "", ""), "the message is for an operation that nobody asked for"},
		{text, said("error", "1", `{"message":"no list"}`), "the payload of the error message is no list of errors"},
		{text, said("ping", "", "1"), "the payload of the message is no object"},
	} {
		l := s.live(t, s.way.String())
		l.news.peer.Send(c.first, c.says)
		l.news.peer.WantGoodbye(4004, c.reason)
		l.fails("RZ-RT-015")
	}
	l := s.asks(t, s.way.String())
	service := l.services().reached(s.way)
	service.says(said("next", "1", newsOf("too early")))
	service.peer.WantGoodbye(4004, "the first message is no connection_ack")
	if l.c != nil {
		wantErrorEvents(t, l.c.instead(http.StatusOK, "RZ-RT-015"), "RZ-RT-015")
		return
	}
	l.g.denied("a", "RZ-RT-015")
	l.goesOn()
}

// caseEventSpoiled checks events that are no result of GraphQL: what the client has got
// before stays all it gets.
func caseEventSpoiled(t *testing.T, s scene) {
	for _, event := range []string{"1", "[]", `{"news":"of nothing"}`, `{"data":"news"}`} {
		l := s.live(t, s.way.String())
		l.news.gives(event)
		l.news.released()
		l.fails("RZ-RT-015")
	}
}

// TestOperationSessionEnds checks the rows of docs/architecture/07-multi-protocol.md "End
// of a session of operations" that need no timer of the Node, against one Node, on both
// client protocols and in both subprotocols: the service of every operation on the session
// learns that nobody waits for it.
func TestOperationSessionEnds(t *testing.T) {
	t.Parallel()
	n := startBroadcast(t)
	for _, c := range operationsEnds() {
		t.Run(c.row, func(t *testing.T) {
			t.Logf("rule: %s, row %q", operationsEndDoc, c.row)
			for _, s := range n.scenes() {
				if s.speaks != "" {
					t.Run(s.String(), func(t *testing.T) {
						c.run(t, func() *life { return s.live(t, s.way.String()) })
					})
				}
			}
		})
	}
	n.wantNothingHeld(t)
}

// caseGuestCloses checks that the close frame of a client is echoed.
func caseGuestCloses(_ *testing.T, open func() *life) {
	for _, code := range closeCodes() {
		l, reason := open(), closeReason(code)
		l.g.client.Bye(code, reason)
		l.released()
		l.g.ends(code, reason, "")
	}
}

// caseGuestBreaks checks a client that sends a frame which no peer may send.
func caseGuestBreaks(_ *testing.T, open func() *life) {
	for _, v := range violations() {
		l := open()
		v.commit(l.g.client)
		l.released()
		l.g.ends(v.code, "", "")
	}
}

// caseGuestVanishes checks a client whose connection ends without a close frame, between
// two messages and within one.
func caseGuestVanishes(_ *testing.T, open func() *life) {
	for _, begun := range []bool{false, true} {
		l := open()
		if begun {
			l.g.client.Send(wspeer.Text, `{"type":`)
		}
		l.g.client.Leave()
		l.released()
		l.g.recorded(1006, "")
	}
}

// caseGuestOverCap checks how long a message of a client may be: one of
// limits.maxChunkBytes passes, and one with a byte more ends the session, in one frame and
// in two.
func caseGuestOverCap(_ *testing.T, open func() *life) {
	for _, whole := range []bool{true, false} {
		l := open()
		asks := func(length int) string {
			empty := said(l.g.word("subscribe", "start"), "c", operationBody("{me}#"))
			return said(l.g.word("subscribe", "start"), "c", operationBody("{me}#"+strings.Repeat("x", length-len(empty))))
		}
		l.g.tells(asks(messageLimit))
		l.g.gets("c", operationSeen{Query: "query{me}"}.result())
		l.g.completes("c")
		if over := asks(messageLimit + 1); whole {
			l.g.client.Send(wspeer.Fin|wspeer.Text, over)
		} else {
			l.g.client.Send(wspeer.Text, over[:messageLimit])
			l.g.client.Send(wspeer.Fin|wspeer.Continuation, over[messageLimit:])
		}
		l.released()
		l.g.ends(1009, "", "RZ-RT-013")
	}
}

// TestSubscriptionTimeout checks that the Route timeout bounds a session of operations and
// the subscriptions on it, and an event stream, and what the Node measures of each, which
// no other request of its Node gets in the way of: one request with a protocol of its own,
// which lasted that long, and the subscriptions of the sessions, which their end cancels
// (docs/architecture/10-observability.md "Metric catalog"). A query on a session has the time
// of a request, fails past it, and the session outlasts it. The timers run on the Node clock,
// which the test moves.
func TestSubscriptionTimeout(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	n := startQuiet(t)
	t.Logf("rule: %s, row %q", operationsEndDoc, "The Route timeout")
	ctx := guard(t, deadlineWait)
	var live []*life
	ended := map[string]float64{}
	routes := map[string]map[string]float64{}
	// begun has the subscriptions that the sessions on each Route have.
	begun := map[string]float64{}
	for _, s := range n.scenes() {
		l := s.live(t, "brief/"+s.way.String())
		live = append(live, l)
		protocol, class := "graphql", "1xx"
		if s.speaks == "" {
			protocol, class = "sse", "2xx"
		}
		ended[protocol]++
		route := "brief-" + s.way.String()
		if routes[route] == nil {
			routes[route] = map[string]float64{}
		}
		routes[route][class]++
		if l.g != nil {
			begun[route]++
		}
		if l.beside != nil {
			begun[route]++
		}
	}
	if err := n.top.Advance(ctx, briefTimeout); err != nil {
		t.Fatal(err)
	}
	for _, l := range live {
		l.released()
		if l.c != nil {
			l.c.fails("RZ-UP-009", l.got)
			continue
		}
		l.g.ends(1001, "", "")
	}
	for protocol, count := range ended {
		n.waitMetric(ctx, t, "ruralz_http_session_duration_seconds_count", promtext.L("protocol", protocol), count)
	}
	m := n.waitMetric(ctx, t, "ruralz_http_active_requests", nil, 0)
	// operated checks how many operations of the sessions on a Route came to a result, each of
	// which is of the type typ and took as long as each.
	operated := func(route, result, typ string, count float64, each time.Duration) {
		t.Helper()
		got := m.Sum("ruralz_graphql_session_operations_total", promtext.L("route", route, "result", result))
		took := m.Sum("ruralz_graphql_session_operation_duration_seconds_sum", promtext.L("route", route, "type", typ))
		if all := m.Sum("ruralz_graphql_session_operations_total", promtext.L("route", route)); got != count || all != count || took != count*each.Seconds() {
			t.Errorf("the Route %s counts %v of %v operations as %s, and each %s took %v s of all, want %v of %v", route, got, all, result, typ, took, count, each)
		}
	}
	for protocol, count := range ended {
		class := map[string]string{"graphql": "1xx", "sse": "2xx"}[protocol]
		if got, want := m.Sum("ruralz_http_session_duration_seconds_sum", promtext.L("protocol", protocol)), count*briefTimeout.Seconds(); got != want {
			t.Errorf("the requests with the protocol %s took %v s, want %v", protocol, got, want)
		}
		if got := m.Sum("ruralz_http_listener_requests_total", promtext.L("protocol", protocol, "status_class", class)); got != count {
			t.Errorf("the listeners count %v requests with the protocol %s and the status class %s, want %v", got, protocol, class, count)
		}
	}
	for route, classes := range routes {
		for class, count := range classes {
			if got := m.Sum("ruralz_http_requests_total", promtext.L("route", route, "status_class", class)); got != count {
				t.Errorf("the Route %s counts %v requests with the status class %s, want %v", route, got, class, count)
			}
		}
		operated(route, "canceled", "subscription", begun[route], briefTimeout)
	}
	if got := m.Sum("ruralz_http_request_duration_seconds_count", nil); got != 0 {
		t.Errorf("the Node measures %v requests that are neither a session nor an event stream", got)
	}

	for _, speaks := range []string{modernProtocol, legacyProtocol} {
		g := n.meet(t, h1, speaks, "/held/"+bHold, nil)
		g.begins("a", operationBody("{me}"))
		if _, err := n.origin.waitRequests(ctx, g.id, 1); err != nil {
			t.Fatal(err)
		}
		if err := n.top.Advance(ctx, requestTime); err != nil {
			t.Fatal(err)
		}
		g.denied("a", "RZ-UP-003")
		if err := n.origin.waitHeld(ctx, g.id, 0); err != nil {
			t.Errorf("the service still works on a query whose time is over: %v", err)
		}
		g.leaves()
	}
	m = n.metrics(ctx, t)
	operated("held", "failed", "query", 2, requestTime)
}

// taken reads the results of the operation "a" that are on their way to the client, each of
// which is result, until something else comes, which it returns.
func (g *guest) taken(result string) (n int, op byte, last string) {
	g.t.Helper()
	want := said(g.word("next", "data"), "a", result)
	for {
		op, text, _ := g.client.Message()
		if op != wspeer.Text || string(text) != want {
			return n, op, string(text)
		}
		n++
		g.heard++
	}
}

// TestSubscriptionStall checks a client that stops reading while its service has one event
// after the other: the Node takes no more of these than it can keep. A client that comes
// back within the time of a write gets every event. One that does not loses its session,
// with 1013 behind what was on its way, or its event stream, and the service hears that
// nobody waits for it. The bound runs on the Node clock, which the test moves.
func TestSubscriptionStall(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	n := startQuiet(t)
	event := newsOf(strings.Repeat("x", floodMessage))
	flood := func(t *testing.T, from *publisher) *flood {
		frame := func(result string) []byte { return from.peer.Encode(wspeer.Fin|wspeer.Text, said("next", "1", result)) }
		return startFloodOf(t, from.peer, frame(event), frame(newsOf(floodOver)))
	}
	t.Run("a session", func(t *testing.T) {
		t.Logf("rule: %s, row %q", operationsEndDoc, "A client that takes nothing for 30 s (target)")
		eachProto(t, h1Protos(), func(t *testing.T, p proto) {
			for _, speaks := range []string{modernProtocol, legacyProtocol} {
				ctx := guard(t, deadlineWait)
				g := n.meet(t, p, speaks, "/sockets-h1/"+bGraphQL, nil)
				g.begins("a", asksNews(newsText, "tea"))
				news := g.services.take(firstWay())
				lasting(g.client, news.peer)

				f := flood(t, news)
				f.waitStalled(ctx, t)
				if err := n.top.Advance(ctx, eventWrites/2); err != nil {
					t.Fatal(err)
				}
				close(f.quit)
				got, _, last := g.taken(event)
				if want := said(g.word("next", "data"), "a", newsOf(floodOver)); last != want {
					t.Fatalf("the client gets %s, want the last event %s", brief([]byte(last)), want)
				}
				g.heard++
				if sent := f.sent.Load(); int64(got) != sent {
					t.Errorf("the client gets %d events of %d", got, sent)
				}

				f = flood(t, news)
				f.waitStalled(ctx, t)
				if gone, want := n.waitEnd(ctx, t, news.peer, eventWrites), said("complete", "1", ""); string(gone.Payload) != want {
					t.Errorf("the service gets %v, want %s", gone, want)
				}
				close(f.quit)
				news.peer.WantGoodbye(1000, "")
				got, op, last := g.taken(event)
				if code, _ := wspeer.ReadClose([]byte(last)); op != wspeer.Close || code != 1013 || got == 0 {
					t.Errorf("the client gets %s behind %d events, want a close frame with 1013 behind those on their way to it", brief([]byte(last)), got)
				}
				g.client.Bye(1013, "")
				g.recorded(1013, "")
			}
		})
	})
	t.Run("an event stream", func(t *testing.T) {
		t.Logf("rule: %s, row %q", operationEndDoc, "A client that takes nothing for 30 s (target)")
		eachProto(t, h2Protos(), func(t *testing.T, p proto) {
			ctx := guard(t, deadlineWait)
			c := n.dialH2(t, p, h2Options{Settings: []http2.Setting{{ID: http2.SettingInitialWindowSize, Val: 0}}})
			on, id := c.newStream(), n.origin.newCase()
			services := n.newServices(t, id)
			if err := c.send(ctx, p, on, posted("/sockets-h1/"+bGraphQL, asksNews(newsText, "tea"), [2]string{caseHeader, id})); err != nil {
				t.Fatal(err)
			}
			news := services.take(firstWay())
			lasting(news.peer)
			if ev, ok := c.waitEvent(ctx, func(e h2Event) bool { return e.StreamID == on }); !ok || ev.status() != http.StatusOK {
				t.Fatalf("the stream begins with %+v, want its header section", ev)
			}
			news.gives(newsOf("one"))
			if gone, want := n.waitEnd(ctx, t, news.peer, handler.WriteWindow), said("complete", "1", ""); string(gone.Payload) != want {
				t.Errorf("the service gets %v, want %s", gone, want)
			}
			news.peer.WantGoodbye(1000, "")
			if r := c.collect(ctx, on); !r.WasReset || len(r.Body) > 0 {
				t.Errorf("the stalled stream ends with %v, want RST_STREAM", r)
			}
		})
	})
}

// TestSubscriptionShare checks that a session of operations, each subscription on it and
// each one over Server-Sent Events hold a unit of the share of the in-flight units that
// long-lived operations may hold. With every unit of it taken, a subscription on a session
// ends with RZ-RT-005 and a new session or event stream is 503, while a query on the
// session is served; the end of one makes room for another.
func TestSubscriptionShare(t *testing.T) {
	t.Parallel()
	n, env := newBroadcast(t)
	n.percent = 1
	n.begin(t, env...)
	t.Logf("rule: %s", boundedDoc)
	ctx := guard(t, holdWait)
	w := way{events: true, over: upH1}
	target, body := "/"+w.String()+"/"+bGraphQL, asksNews(newsText, "tea")
	g := n.meet(t, h1, modernProtocol, target, nil)
	g.begins("a", body)
	news := g.services.take(w)
	c, id := n.dialH2(t, h2c), n.origin.newCase()
	open := make([]uint32, longLivedUnits-2)
	for i := range open {
		open[i] = c.newStream()
		if err := c.send(ctx, h2c, open[i], posted(target, body, [2]string{caseHeader, id})); err != nil {
			t.Fatal(err)
		}
	}
	for i := range open {
		ev, ok := c.waitEvent(ctx, func(e h2Event) bool { return e.Type == http2.FrameHeaders || e.Type == http2.FrameRSTStream })
		if !ok || ev.status() != http.StatusOK {
			t.Fatalf("event stream %d of %d gets %+v, want 200", i+1, len(open), ev)
		}
	}
	g.begins("b", body)
	g.denied("b", "RZ-RT-005")
	g.begins("b", operationBody("{me}"))
	g.gets("b", operationSeen{Query: "query{me}"}.result())
	g.completes("b")
	news.gives(newsOf("one"))
	g.gets("a", newsOf("one"))
	eachProto(t, protos(), func(t *testing.T, p proto) {
		refused := n.origin.newCase()
		wantProblem(t, n.do(t, p, posted(target, body, [2]string{caseHeader, refused})), http.StatusServiceUnavailable, "RZ-RT-005")
		if p.isH1() {
			fields := append(handshakeFields(wspeer.UpgradeKey, "13"), [2]string{"Sec-WebSocket-Protocol", modernProtocol})
			wantProblem(t, n.do(t, p, request{Target: target, Header: withCase(refused, fields...)}), http.StatusServiceUnavailable, "RZ-RT-005")
		}
		if err := n.origin.waitHeld(guard(t, exchangeGuard), refused, 0); err != nil {
			t.Errorf("a service still has a subscription that was refused: %v", err)
		}
	})
	if err := c.writeFrames(func(fr *http2.Framer) error { return fr.WriteRSTStream(open[0], http2.ErrCodeCancel) }); err != nil {
		t.Fatal(err)
	}
	// A request gives its unit back before it lets go of its snapshot.
	for {
		if held := heldSnapshots(t, n.gateway); len(held) == 1 && held[0].Pins == longLivedUnits-2 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("the Node still has the request of an event stream whose client has gone")
		case <-time.After(topology.PollInterval):
		}
	}
	news.completes()
	g.completes("a")
	g.begins("b", body)
	g.services.take(w).completes()
	g.completes("b")
	g.leaves()
}

// TestSubscriptionDrain checks live subscriptions across a Drain
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// defaults"): they go on through the accept window, in which a session takes new
// operations too, and within the jitter window each session gets 1001 and each event
// stream ends with a retry hint, while every service hears that nobody waits for it. The
// Node exits 0. The Drain runs on the Node clock, which the test moves to the end of the
// jitter window at once and holds there.
func TestSubscriptionDrain(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	n := startQuiet(t)
	t.Logf("rule: %s, %s", operationsEndDoc, drainDoc)
	ctx := guard(t, deadlineWait)
	var live []*life
	for _, s := range n.scenes() {
		live = append(live, s.live(t, s.way.String()))
	}
	if err := n.node.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDraining(ctx, t, n.node)
	// Every client reads its stream as it arrives: one that comes late to an HTTP/3 stream
	// may find its connection closed.
	rests := map[*life]chan string{}
	for _, l := range live {
		l.works()
		if l.c != nil {
			ch := make(chan string, 1)
			rests[l] = ch
			go func() { ch <- l.c.rest(ctx) }()
			continue
		}
		l.g.begins("c", operationBody("{me}"))
		l.g.gets("c", operationSeen{Query: "query{me}"}.result())
		l.g.completes("c")
	}
	if err := n.top.Advance(ctx, shardsDown); err != nil {
		t.Fatal(err)
	}
	for _, l := range live {
		l.released()
	}
	for _, l := range live {
		if l.g != nil {
			l.g.ends(1001, "", "")
			continue
		}
		if got := <-rests[l]; !goodbyeHint.MatchString(got) || !errors.Is(l.c.end, io.EOF) {
			t.Errorf("%v: the stream ends with %q (%v), want a retry hint and the end of a whole response", l.c, got, l.c.end)
		}
		l.c.wantClosed(ctx)
		if rec := l.c.recorded(l.got); rec["code"] != nil {
			t.Errorf("access record %v, want one without a code", rec)
		}
	}
	code, err := n.node.Stop(guard(t, deadlineWait))
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("the Node exited %d after the Drain, want 0", code)
	}
}

// TestSubscriptionRetired checks subscriptions across Revisions
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Hot reload"): one goes on
// with the Revision it began on for as long as the Node keeps that; past retire.DefaultK
// retired Revisions the oldest closes, and with it its sessions and event streams, while
// the others go on.
func TestSubscriptionRetired(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	n := startBroadcast(t)
	t.Logf("rule: %s, row %q", operationsEndDoc, "A retired snapshot or a Drain")
	ctx := guard(t, deadlineWait)
	open := func() []*life {
		var began []*life
		for _, s := range n.scenes() {
			if s.p == h1 || s.speaks == "" {
				began = append(began, s.live(t, s.way.String()).lasts())
			}
		}
		return began
	}
	live := [][]*life{open()}
	for i := range retire.DefaultK + 1 {
		for _, of := range live {
			for _, l := range of {
				l.works()
			}
		}
		r, err := n.node.Reload(ctx, n.programs("reload-"+strconv.Itoa(i+1)))
		if err != nil {
			t.Fatal(err)
		}
		// The Node looks for a new Bundle once a second.
		if err := n.top.Advance(ctx, time.Second); err != nil {
			t.Fatal(err)
		}
		if err := n.node.WaitRevision(ctx, r.TestDigest); err != nil {
			t.Fatal(err)
		}
		live = append(live, open())
	}
	for _, l := range live[0] {
		l.released()
		if l.g != nil {
			l.g.ends(1001, "", "")
			continue
		}
		if got := l.c.rest(ctx); !goodbyeHint.MatchString(got) || !errors.Is(l.c.end, io.EOF) {
			t.Errorf("%v: the stream ends with %q (%v), want a retry hint and the end of a whole response", l.c, got, l.c.end)
		}
		l.c.recorded(l.got)
	}
	for _, of := range live[1:] {
		for _, l := range of {
			l.works()
			l.leaves()
		}
	}
}

// TestSessionOperationSpans checks what the spans of a session say of its operations, in both
// subprotocols, to a service with either way to the events and on a supergraph: the span of
// each request that an operation causes toward a service, for an event as well, has the type
// and the name of that operation, while others run beside it. The span of the session, which
// all of them are under, has neither.
func TestSessionOperationSpans(t *testing.T) {
	t.Parallel()
	n, env := newBroadcast(t)
	t.Logf("rule: %s", spansDoc)
	sink, err := n.top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	n.telemetry = fmt.Sprintf("  telemetry:\n    otlp: {endpoint: %q}\n    traceSampling: 1\n", sink.URL())
	n.begin(t, env...)
	const (
		lent  = "subscription Lent { lent { id book { title } borrower { name } } }"
		event = `{"data":{"lent":{"id":"l1","book":{"__typename":"Book","isbn":"1"},"borrower":{"__typename":"Person","id":"p2"}}}}`
		whole = `{"data":{"lent":{"id":"l1","book":{"title":"Notes"},"borrower":{"name":"Grace"}}}}`
	)
	type session struct {
		traced
		// attempts are the Upstream, the type and the name of each attempt, in the order of
		// the alphabet.
		attempts []string
	}
	var sessions []session
	for _, speaks := range []string{modernProtocol, legacyProtocol} {
		for _, w := range []way{firstWay(), {events: true, over: upH1}} {
			g := n.meet(t, h1, speaks, "/"+w.String()+"/"+bGraphQL, nil)
			g.begins("a", asksNews(newsText, "tea"))
			news := g.services.take(w)
			news.gives(newsOf("one"))
			g.gets("a", newsOf("one"))
			for _, seen := range []operationSeen{{Query: "query Me{me}", OperationName: "Me"}, {Query: "mutation Pay{pay}", OperationName: "Pay"}, {Query: "query{me}"}} {
				g.begins("b", operationBody(seen.Query))
				g.gets("b", seen.result())
				g.completes("b")
			}
			news.completes()
			g.completes("a")
			g.leaves()
			attempts := []string{w.String() + " mutation Pay", w.String() + " query", w.String() + " query Me", w.String() + " subscription News"}
			sessions = append(sessions, session{traced{name: speaks + " to " + w.String(), trace: g.trace}, attempts})

			g = n.meet(t, h1, speaks, "/graph/"+w.String(), nil)
			g.begins("a", operationBody(lent))
			news = g.services.take(w)
			for range 2 {
				news.gives(event)
				g.gets("a", whole)
				g.begins("b", operationBody(`query Rated { book(isbn: "1") { title rating } }`))
				g.gets("b", `{"data":{"book":{"title":"Notes","rating":4.5}}}`)
				g.completes("b")
			}
			news.completes()
			g.completes("a")
			g.leaves()
			attempts = []string{
				"books-h1 query Rated", "books-h1 query Rated", "books-h1 subscription Lent", "books-h1 subscription Lent",
				"loans-" + w.String() + " query Rated", "loans-" + w.String() + " query Rated", "loans-" + w.String() + " subscription Lent",
				"people-h1 subscription Lent", "people-h1 subscription Lent",
			}
			sessions = append(sessions, session{traced{name: speaks + " on a supergraph over " + w.String(), trace: g.trace}, attempts})
		}
	}
	ctx := guard(t, spanWait)
	for _, s := range sessions {
		server, attempts := waitTrace(ctx, t, n.top, sink, s.traced)
		if got := saidBy(server); got != "" {
			t.Errorf("%s: the span of the session says %q of an operation, want nothing", s.name, got)
		}
		var got []string
		for _, a := range attempts {
			got = append(got, strings.TrimPrefix(a.Name(), catalog.SpanUpstreamPrefix)+" "+saidBy(a))
		}
		if slices.Sort(got); !slices.Equal(got, s.attempts) {
			t.Errorf("%s: the spans of the attempts say\n%q, want\n%q", s.name, got, s.attempts)
		}
	}
}

// TestSubscriptionText checks that no signal of a Node holds a word of what the peers of a
// subscription say to each other, on a session and over Server-Sent Events: of the
// operation, its id and its variables, of what a client says of itself, of the events and
// the errors of a service, or of a message that either should not have sent. All of them
// are canaries here, as in TestOperationText. The type and the name of the operation are on
// the span of a request over Server-Sent Events, and for a session on those of its attempts.
func TestSubscriptionText(t *testing.T) {
	t.Parallel()
	n, env := newBroadcast(t)
	t.Logf("rules: %s, %s", signalsDoc, spansDoc)
	sink, err := n.top.StartOTLPSink(otlpsink.Config{})
	if err != nil {
		t.Fatal(err)
	}
	n.telemetry = fmt.Sprintf("  telemetry:\n    otlp: {endpoint: %q}\n    traceSampling: 1\n", sink.URL())
	n.begin(t, append(env, "RURALZ_LOG_LEVEL=debug")...)

	value := n.top.Canary()
	name := strings.ReplaceAll(value, "-", "_")
	n.top.Secret("a name in the operation", name)
	const (
		target = "/sockets-h1/" + bGraphQL
		// shown is what the spans say of an operation.
		shown = "subscription Shown"
	)
	document := shown + "($" + name + ":ID!){" + name + ":news(of:$" + name + ",by:" + quoted(value) + "){title}}#" + value
	members := []string{`"operationName":"Shown"`, `"variables":{` + quoted(name) + `:` + quoted(value) + `}`}
	whole, broken := operationBody(document, members...), operationBody("{"+name+"(by:"+quoted(value)+"]")
	event := `{"data":{` + quoted(name) + `:{"title":` + quoted(value) + `}}}`
	list := `[{"message":` + quoted(value) + `,"extensions":{"code":` + quoted(value) + `}}]`
	var requests []traced

	for _, speaks := range []string{modernProtocol, legacyProtocol} {
		// begin opens a session whose client says who it is, and whose attempts at a service
		// have spans that say legs.
		begin := func(target, legs string) *guest {
			g := n.arrive(t, h1, speaks, target, nil)
			g.tells(said("connection_init", "", `{`+quoted(name)+`:`+quoted(value)+`}`))
			g.hears(said("connection_ack", "", ""))
			requests = append(requests, traced{name: "a session of " + speaks, trace: g.trace, legs: legs})
			return g
		}
		g := begin(target, shown)
		g.begins(value, whole)
		news := g.services.take(firstWay())
		news.gives(event)
		g.gets(value, event)
		news.says(said("error", "1", list))
		news.peer.WantGoodbye(1000, "")
		if got := g.next(); !strings.Contains(got, list) {
			t.Errorf("the client gets %s, want the errors of its service", got)
		}
		if speaks == legacyProtocol {
			g.completes(value)
		}
		for says, reason := range map[string]string{
			value:                      "the message is not strict JSON",
			"[" + quoted(value) + "]":  "the message is no JSON object",
			said(value, "1", ""):       "a service sends no message of this type",
			said("next", value, event): "the message is for an operation that nobody asked for",
		} {
			g.begins(value, whole)
			news = g.services.take(firstWay())
			news.says(says)
			news.peer.WantClose(4004, reason)
			news.peer.Bye(4004, value)
			news.peer.Leave()
			g.denied(value, "RZ-RT-015")
		}
		g.begins(value, whole)
		news = g.services.take(firstWay())
		news.gives(quoted(value))
		news.released()
		g.denied(value, "RZ-RT-015")
		g.begins(value, whole)
		news = g.services.take(firstWay())
		news.peer.Bye(4000, value)
		news.peer.WantGoodbye(4000, value)
		g.denied(value, "RZ-UP-009")
		g.begins(value, broken)
		g.denied(value, "RZ-RT-033")
		g.client.Bye(4000, value)
		g.ends(4000, value, "")

		g = begin("/nobody/"+bGraphQL, shown)
		g.begins(value, whole)
		g.denied(value, "RZ-UP-001")
		g.leaves()

		for _, c := range []struct{ says, id, reason string }{
			{value, "", "the message is not strict JSON"},
			{"{" + quoted(value) + ":1," + quoted(value) + ":2}", "", "the message is not strict JSON"},
			{said(value, value, whole), value, "a client sends no message of this type"},
		} {
			g = begin(target, "")
			g.tells(c.says)
			if speaks == legacyProtocol {
				typ := "connection_error"
				if c.id != "" {
					typ = "error"
				}
				g.hears(said(typ, c.id, `{"message":`+quoted(c.reason)+`}`))
				g.leaves()
				continue
			}
			g.client.WantClose(4400, c.reason)
			g.client.Bye(4400, value)
			g.client.WantEnd()
			g.recorded(4400, "")
		}
	}
	const nobody = "/nobody/" + bGraphQL
	variables := `{` + quoted(name) + `:` + quoted(value) + `}`
	for _, c := range []struct {
		name string
		r    request
		code string
	}{
		{"a POST", posted(target, whole), ""},
		{"a GET", queried(target, document, "Shown", variables), ""},
		{"a POST to a service that nobody answers for", posted(nobody, whole), "RZ-UP-001"},
		{"a GET to one", queried(nobody, document, "Shown", variables), "RZ-UP-001"},
	} {
		s := n.follow(t, h1, c.r)
		requests = append(requests, traced{name: c.name, trace: s.trace, says: shown})
		if c.code != "" {
			wantProblem(t, s.instead(http.StatusBadGateway, c.code), http.StatusBadGateway, c.code)
			continue
		}
		news := s.services.take(firstWay())
		s.opens()
		news.gives(event)
		s.gets(event)
		news.says(said("error", "1", list))
		news.peer.WantGoodbye(1000, "")
		s.gets(`{"errors":` + list + `}`)
		s.completes(2)
	}
	wantOnSpans(t, n.top, sink, requests)
}
