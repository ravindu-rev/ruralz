// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/drain"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// Documents of how a session that shares its connection ends, and how the
// connection does.
const (
	memberEndDoc = "docs/architecture/07-multi-protocol.md#end-of-a-multiplexed-session"
	lineEndDoc   = "docs/architecture/07-multi-protocol.md#end-of-a-shared-connection"
)

// lost is the RZ code of a session whose connection to the Upstream is.
const lost = "RZ-UP-009"

// ending is how a session that shares its connection ends.
type ending struct {
	// client is the code of the close frame that the client gets, wspeer.None for a
	// connection that ends without one.
	client int
	// code and reason are what the close envelope has.
	code   int
	reason string
	// status and rz are what is recorded.
	status int
	rz     string
}

// alike returns the end of a session that everybody hears of with code, the Upstream
// with the RZ code rz for a reason.
func alike(code int, rz string) ending {
	return ending{client: code, code: code, reason: rz, status: code, rz: rz}
}

// wantOver reads the end of the session on both hops, checks it and the access
// record, and returns that.
func (s *member) wantOver(want ending) map[string]any {
	s.t.Helper()
	s.client.WantGoodbye(want.client, "")
	s.on.WantClosed(s.open.Session, want.code, want.reason)
	return s.wantRecord(want.status, want.rz)
}

// wantAllOver is wantOver for all sessions on l that end at once, whose envelopes come
// in any order.
func (l *line) wantAllOver(want ending, all ...*member) {
	l.t.Helper()
	var got, ids []string
	for _, s := range all {
		s.client.WantGoodbye(want.client, "")
		s.client.WantEnd()
		s.wantRecord(want.status, want.rz)
		ids = append(ids, s.open.Session)
	}
	for range all {
		e := l.Envelope()
		if e.Type != wspeer.CloseEnvelope || e.Code != want.code || e.Reason != want.reason {
			l.t.Errorf("the Upstream gets %s with %d %q, want the end of a session with %d %q", e.Type, e.Code, e.Reason, want.code, want.reason)
		}
		got = append(got, e.Session)
	}
	slices.Sort(got)
	slices.Sort(ids)
	if !slices.Equal(got, ids) {
		l.t.Errorf("the Upstream hears of the end of %q, want %q", got, ids)
	}
}

// wantLost checks that the sessions all ended with their connection.
func wantLost(all ...*member) {
	for _, s := range all {
		s.t.Helper()
		s.client.WantGoodbye(1011, "")
		s.client.WantEnd()
		s.wantRecord(1011, lost)
	}
}

// memberEnd is the case of one row of the table of
// docs/architecture/07-multi-protocol.md "End of a multiplexed session"; row is the
// row's first cell without code spans.
type memberEnd struct {
	row string
	// marked says that the row takes a Policy that reads the messages.
	marked bool
	// run checks the row with sessions that join a connection, on which another one
	// goes on.
	run func(t *testing.T, join func() *member)
}

// memberEnds returns the case of each row that needs no timer of the Node.
func memberEnds() []memberEnd {
	return []memberEnd{
		{row: "A close frame of the client", run: caseMemberCloses},
		{row: "A client that breaks the protocol", run: caseMemberBreaks},
		{row: "A client that vanishes", run: caseMemberVanishes},
		{row: "A close envelope of the Upstream", run: caseMemberHungUp},
		{row: "A message over limits.maxChunkBytes, or an envelope over the read limit", run: caseMemberOverCap},
		{row: "A Policy that fails under failureMode: closed", marked: true, run: caseMemberPolicyFails},
		{row: "A Policy that ends the session", marked: true, run: caseMemberPolicyEnds},
	}
}

// otherMemberEnds names the test of each row that memberEnds has no case of.
func otherMemberEnds() map[string]string {
	return map[string]string{
		"More messages than the client's queue takes":                "TestMultiplexer, a slow client beside a fast one",
		"An Upstream message that the buffer budget has no room for": "TestMultiplexerBudget",
		"A client that takes nothing for writeTimeout":               "TestMultiplexerStall",
		"A retired snapshot or a Drain":                              "TestMultiplexerRetired and TestMultiplexerDrain",
		"The Route timeout":                                          "TestMultiplexerTimeout",
		"The end of the shared connection":                           "The cases of lineEnds",
		// A session that is told to go is over websocket.CloseTimeout later, long
		// before either, and no request makes a built Node fail.
		"The end of the grace period or the Drain deadline": "TestMultiplexedEndedByTheNode of internal/gateway/handler",
		"An internal fault": "TestMultiplexedFault of internal/gateway/handler",
	}
}

// lineEnd is the case of one row of the table of
// docs/architecture/07-multi-protocol.md "End of a shared connection"; row is the
// row's first cell without code spans.
type lineEnd struct {
	row string
	// run checks the row with connections that connect opens, each with two sessions.
	run func(t *testing.T, connect connecting)
}

// connecting opens a connection with two sessions on it, for the test t.
type connecting func(t testing.TB) (l *line, one, two *member)

// lineEnds returns the case of each row that needs no timer of the Node.
func lineEnds() []lineEnd {
	return []lineEnd{
		{row: "A close frame of the Upstream", run: caseLineCloses},
		{row: "An Upstream that vanishes", run: caseLineVanishes},
		{row: "An Upstream that breaks the protocol of WebSocket or of the envelopes", run: caseLineBreaks},
	}
}

// otherLineEnds names the test of each row that lineEnds has no case of.
func otherLineEnds() map[string]string {
	return map[string]string{
		"60 s (target) without a session":                          "TestMultiplexerIdle",
		"The end of its snapshot, whose sessions are over by then": "TestMultiplexerRetired and TestMultiplexerDrain",
		"An Upstream that takes nothing for writeTimeout":          "TestMultiplexerStall",
		"An internal fault":                                        "TestMultiplexedFault of internal/gateway/handler",
	}
}

// TestMultiplexerEndsCovered holds the cases above to the two tables of
// docs/architecture/07-multi-protocol.md, so that a row added to one fails the suite
// until it has a case.
func TestMultiplexerEndsCovered(t *testing.T) {
	t.Parallel()
	// Tests run in the package directory, test/conformance/protocol.
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "07-multi-protocol.md"))
	if err != nil {
		t.Fatal(err)
	}
	members := slices.Collect(maps.Keys(otherMemberEnds()))
	for _, c := range memberEnds() {
		members = append(members, c.row)
	}
	lines := slices.Collect(maps.Keys(otherLineEnds()))
	for _, c := range lineEnds() {
		lines = append(lines, c.row)
	}
	for _, tt := range []struct {
		doc, heading string
		cases        []string
	}{
		{memberEndDoc, "#### End of a multiplexed session", members},
		{lineEndDoc, "#### End of a shared connection", lines},
	} {
		rows := tableRows(t, string(doc), tt.heading)
		slices.Sort(rows)
		slices.Sort(tt.cases)
		if !slices.Equal(rows, tt.cases) {
			t.Errorf("the cases are %q, want the rows of %s: %q", tt.cases, tt.doc, rows)
		}
	}
}

// TestMultiplexerEnds checks the rows of both tables that need no timer of the Node,
// against one Node whose clock stands still: on both client protocols, to an Upstream
// in cleartext and to one over TLS, with and without a Policy that reads the messages.
// The end of a session leaves the others on its connection, and that of a connection
// none: the next session opens another one.
func TestMultiplexerEnds(t *testing.T) {
	t.Parallel()
	g := startMultiplexer(t, 0, "")
	each := func(t *testing.T, marked bool, f func(t *testing.T, p proto, route string)) {
		for _, route := range []string{"ws", "wss", "marked-ws", "marked-wss"} {
			if marked && !strings.HasPrefix(route, "marked-") {
				continue
			}
			for _, p := range h1Protos() {
				t.Run(p.String()+"-to-"+route, func(t *testing.T) { f(t, p, route) })
			}
		}
	}
	for _, c := range memberEnds() {
		t.Run(c.row, func(t *testing.T) {
			t.Logf("rule: %s, %s", memberEndDoc, c.row)
			each(t, c.marked, func(t *testing.T, p proto, route string) {
				l, other := g.connect(t, theOther(p), route, nil)
				c.run(t, func() *member { return l.join(p, nil) })
				other.works()
			})
		})
	}
	for _, c := range lineEnds() {
		t.Run(c.row, func(t *testing.T) {
			t.Logf("rule: %s, %s", lineEndDoc, c.row)
			each(t, false, func(t *testing.T, p proto, route string) {
				c.run(t, func(t testing.TB) (*line, *member, *member) {
					l, one := g.connect(t, p, route, nil)
					return l, one, l.join(theOther(p), nil)
				})
			})
		})
	}
	wantNoPins(t, g.gateway)
}

// caseMemberCloses checks that the close frame of a client is echoed, and that its
// code and reason go on to the Upstream.
func caseMemberCloses(_ *testing.T, join func() *member) {
	for _, code := range closeCodes() {
		s, reason := join(), closeReason(code)
		s.client.Bye(code, reason)
		s.client.WantClose(code, reason)
		s.client.WantEnd()
		s.on.WantClosed(s.open.Session, code, reason)
		s.wantRecord(code, "")
	}
}

// caseMemberBreaks checks a client that breaks the protocol: it gets the code that
// says how, and so does the Upstream.
func caseMemberBreaks(_ *testing.T, join func() *member) {
	for _, v := range violations() {
		s := join()
		v.commit(s.client)
		s.wantOver(alike(v.code, ""))
	}
}

// caseMemberVanishes checks a client whose connection ends without a close frame,
// between two messages and within one.
func caseMemberVanishes(_ *testing.T, join func() *member) {
	for _, begun := range []bool{false, true} {
		s := join()
		if begun {
			s.client.Send(wspeer.Text, "")
		}
		s.client.Leave()
		s.on.WantClosed(s.open.Session, 1006, "")
		s.wantRecord(1006, "")
	}
}

// caseMemberHungUp checks an Upstream that ends a session, behind a message that the
// client still gets: its code and reason are the client's, as much of the reason as a
// close frame has room for; 1005 is a close frame without a code; and what no close
// frame may carry is 1011.
func caseMemberHungUp(_ *testing.T, join func() *member) {
	type hangUp struct {
		code   int
		reason string
		// to and why are what the client gets.
		to  int
		why string
	}
	var all []hangUp
	for _, code := range closeCodes() {
		all = append(all, hangUp{code: code, reason: closeReason(code), to: code, why: closeReason(code)})
	}
	for _, code := range []int{-1, 0, 999, 1004, 1006, 1015, 1016, 2999, 5000, 1 << 40} {
		all = append(all, hangUp{code: code, reason: "no code", to: 1011})
	}
	all = append(all,
		hangUp{code: 1005, reason: "no reason either", to: wspeer.NoStatus},
		hangUp{code: 1000, reason: strings.Repeat("a", 123), to: 1000, why: strings.Repeat("a", 123)},
		hangUp{code: 1000, reason: "a" + strings.Repeat("\u20ac", 50), to: 1000, why: "a" + strings.Repeat("\u20ac", 40)},
	)
	for _, h := range all {
		s := join()
		s.on.Say(s.open.Session, "last")
		s.on.HangUp(s.open.Session, h.code, h.reason)
		s.gets("last")
		s.client.WantGoodbye(h.to, h.why)
		s.client.WantEnd()
		s.wantRecord(h.to, "")
	}
}

// caseMemberOverCap checks a message over limits.maxChunkBytes in each direction,
// which is one with or without a Policy that reads it: a client's in one frame and in
// two, and an Upstream's behind one that the client still gets, of text, of bytes, and
// in an envelope over the read limit, whose session stands behind its data.
func caseMemberOverCap(_ *testing.T, join func() *member) {
	over := strings.Repeat("a", messageLimit+1)
	for _, first := range []int{messageLimit + 1, messageLimit} {
		s := join()
		if first > messageLimit {
			s.client.Send(wspeer.Fin|wspeer.Binary, over)
		} else {
			s.client.Send(wspeer.Binary, over[:first])
			s.client.Send(wspeer.Fin|wspeer.Continuation, over[first:])
		}
		s.wantOver(alike(1009, "RZ-RT-013"))
	}
	for _, say := range []func(s *member){
		func(s *member) { s.on.Say(s.open.Session, over) },
		func(s *member) { s.on.SayBytes(s.open.Session, []byte(over)) },
		func(s *member) {
			s.on.Post(`{"type":"message","data":"` + strings.Repeat("a", envelopeLimit) + `","session":"` + s.open.Session + `"}`)
		},
	} {
		s := join()
		s.on.Say(s.open.Session, "last")
		say(s)
		s.gets("last")
		s.wantOver(alike(1009, "RZ-RT-013"))
	}
}

// caseMemberPolicyFails checks a Plugin that traps on a message in each direction,
// under failureMode closed. caseSharedMarked has the same under open.
func caseMemberPolicyFails(_ *testing.T, join func() *member) {
	for _, ofClient := range []bool{true, false} {
		s := join()
		s.works()
		if ofClient {
			s.client.Send(wspeer.Fin|wspeer.Text, "trap")
		} else {
			s.on.Say(s.open.Session, "trap")
		}
		s.wantOver(alike(1011, "RZ-PLG-001"))
	}
}

// caseMemberPolicyEnds checks a Plugin that ends the session behind a message in each
// direction, which still arrives.
func caseMemberPolicyEnds(_ *testing.T, join func() *member) {
	for _, pass := range []func(*member, string){(*member).says, (*member).hears} {
		s := join()
		pass(s, "please stop")
		s.wantOver(alike(1000, ""))
	}
}

// caseLineCloses checks an Upstream that closes the connection: its code is echoed,
// and the clients on it get 1011, each behind the messages that came for it.
func caseLineCloses(t *testing.T, connect connecting) {
	for _, code := range closeCodes() {
		l, one, two := connect(t)
		reason := closeReason(code)
		l.Say(one.open.Session, "last")
		l.Bye(code, reason)
		one.gets("last")
		l.WantGoodbye(code, reason)
		wantLost(one, two)
	}
}

// caseLineVanishes checks an Upstream whose connection ends without a close frame,
// between two envelopes and within one.
func caseLineVanishes(t *testing.T, connect connecting) {
	for _, begun := range []bool{false, true} {
		l, one, two := connect(t)
		l.Say(two.open.Session, "last")
		if begun {
			l.Send(wspeer.Text, `{"type":"mess`)
		}
		l.Leave()
		two.gets("last")
		wantLost(one, two)
	}
}

// caseLineBreaks checks an Upstream that breaks the protocol, of WebSocket in every
// way there is and of the envelopes: it gets the code that says how, with the rule of
// the envelopes that it broke.
func caseLineBreaks(t *testing.T, connect connecting) {
	for _, v := range violations() {
		l, one, two := connect(t)
		v.commit(l.Peer)
		l.WantGoodbye(v.code, "")
		wantLost(one, two)
	}
	const none = "not an envelope of " + wspeer.Multiplexed
	for _, tt := range []struct {
		name string
		// post returns what the Upstream sends for the session id.
		post func(id string) string
		// bytes says that it does so as a binary message.
		bytes  bool
		reason string
	}{
		{name: "an envelope in bytes", post: func(id string) string { return `{"type":"message","session":"` + id + `","data":"a"}` }, bytes: true, reason: "an envelope in a binary frame"},
		{name: "no JSON", post: func(string) string { return "hello" }, reason: none},
		{name: "nothing", post: func(string) string { return "" }, reason: none},
		{name: "a session that it opens", post: func(string) string { return `{"type":"open","session":"01K5ZQ8M2V3T9B7C4D6E8F0G1H"}` }, reason: "only the gateway opens sessions"},
		{name: "a member twice", post: func(id string) string { return `{"type":"message","session":"` + id + `","data":"a","data":"b"}` }, reason: none},
		{name: "a member of its own", post: func(id string) string { return `{"type":"message","session":"` + id + `","data":"a","extra":1}` }, reason: none + ": a member that its type does not have"},
		{name: "no session", post: func(string) string { return `{"type":"message","data":"a"}` }, reason: none + ": a member is missing"},
		{name: "data that is no string", post: func(id string) string { return `{"type":"message","session":"` + id + `","data":1}` }, reason: none + ": a member with a value of another kind"},
		{name: "another type", post: func(id string) string { return `{"type":"ping","session":"` + id + `"}` }, reason: none + ": an unknown type"},
		{name: "data that is no base64", post: func(id string) string { return `{"type":"message","session":"` + id + `","data":"AP/!","binary":true}` }, reason: none + ": binary data that is not base64"},
		{name: "data for nobody that is no base64", post: func(string) string { return `{"type":"message","session":"nobody","data":"AP/!","binary":true}` }, reason: none + ": binary data that is not base64"},
		{name: "an envelope over the read limit that no session gets", post: func(id string) string {
			return `{"type":"close","session":"` + id + `","code":1000` + strings.Repeat(" ", envelopeLimit) + `}`
		}, reason: none + ": over the read limit, and no message of a session"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l, one, two := connect(t)
			first := byte(wspeer.Fin | wspeer.Text)
			if tt.bytes {
				first = wspeer.Fin | wspeer.Binary
			}
			l.Send(first, tt.post(one.open.Session))
			l.WantGoodbye(1002, tt.reason)
			wantLost(one, two)
		})
	}
}

// waitMetric waits until the metric name with labels has the value want, and returns
// what the Node measured then.
func (g *multiplexer) waitMetric(ctx context.Context, t testing.TB, name string, labels promtext.Labels, want float64) promtext.Set {
	t.Helper()
	for {
		m := g.metrics(ctx, t)
		if m.Sum(name, labels) == want {
			return m
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s%v = %v, want %v", name, labels, m.Sum(name, labels), want)
		case <-time.After(topology.PollInterval):
		}
	}
}

// TestMultiplexerTimeout checks that the Route timeout bounds each session
// (docs/architecture/09-traffic-management-and-resilience.md "Timeouts"), and not the
// connection that they share. It also checks what the Node measures of both, which no
// other request of its Node gets in the way of: each session is a request that lasted
// as long as it did, and the Upstream had one attempt
// (docs/architecture/10-observability.md "Metric catalog"). The timeout runs on the
// Node clock, which the test moves.
func TestMultiplexerTimeout(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startMultiplexer(t, 0, "")
	t.Logf("rule: %s, row %q", memberEndDoc, "The Route timeout")
	ctx := guard(t, deadlineWait)
	l, one := g.connect(t, h1, "brief", nil)
	two := l.join(h1TLS, nil)
	one.works()
	two.works()
	if err := g.top.Advance(ctx, briefTimeout); err != nil {
		t.Fatal(err)
	}
	l.wantAllOver(alike(1001, ""), one, two)
	l.join(h1, nil).works()

	sessionsOf := promtext.L("protocol", "websocket")
	m := g.waitMetric(ctx, t, "ruralz_http_session_duration_seconds_count", sessionsOf, 2)
	for _, tt := range []struct {
		name   string
		labels promtext.Labels
		want   float64
	}{
		{"ruralz_http_session_duration_seconds_sum", sessionsOf, 2 * briefTimeout.Seconds()},
		{"ruralz_http_listener_requests_total", promtext.L("protocol", "websocket", "status_class", "1xx", "origin", "upstream"), 2},
		{"ruralz_http_requests_total", promtext.L("route", "shared-brief", "status_class", "1xx"), 2},
		{"ruralz_http_request_duration_seconds_count", nil, 0},
		{"ruralz_upstream_attempts_total", nil, 1},
		{"ruralz_upstream_attempts_total", promtext.L("upstream", "shared-ws", "status_class", "1xx"), 1},
	} {
		if got := m.Sum(tt.name, tt.labels); got != tt.want {
			t.Errorf("%s%v = %v, want %v", tt.name, tt.labels, got, tt.want)
		}
	}
	// The third session goes on, on the connection of the others.
	g.waitMetric(ctx, t, "ruralz_http_active_requests", nil, 1)
}

// TestMultiplexerIdle checks that a connection waits websocket.IdleTimeout for another
// session after its last one: one that comes in time shares it and has it wait anew,
// and one that comes later opens another. The wait runs on the Node clock, which the
// test moves.
func TestMultiplexerIdle(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startMultiplexer(t, 0, "")
	t.Logf("rule: %s, row %q", lineEndDoc, "60 s (target) without a session")
	ctx := guard(t, deadlineWait)
	pass := func(d time.Duration) {
		t.Helper()
		if err := g.top.Advance(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// The writes of the Upstream patient have longer than the clock jumps.
	l, s := g.connect(t, h1, "patient", nil)
	pass(websocket.IdleTimeout)
	s.works()
	for range 2 {
		s.client.Bye(1000, "")
		// The wait has begun once the session is recorded.
		s.wantOver(alike(1000, ""))
		pass(websocket.IdleTimeout - time.Millisecond)
		s = l.join(h1TLS, nil)
		s.works()
	}
	s.client.Bye(1000, "")
	s.wantOver(alike(1000, ""))
	pass(websocket.IdleTimeout)
	l.WantGoodbye(1000, "")
	if n := len(g.handshakes("patient", 0)); n != 1 {
		t.Errorf("the Upstream saw %d handshakes, want one for sessions that came in time", n)
	}
	_, s = g.connect(t, h1, "patient", nil)
	s.works()
}

// lasting has the peers wait for what is to come as long as their test does, past
// wspeer.Watchdog.
func lasting(peers ...*wspeer.Peer) {
	for _, p := range peers {
		p.Within(deadlineWait)
	}
}

// bigMessage is the length of a message that the buffers of the system do not hold on
// its way to a peer that reads nothing.
const bigMessage = 16 << 20

// stalled gives the Node time to be at a write that nobody takes, and to be through
// with every other. A slow machine that needs longer only costs time: no check
// depends on it.
func (g *multiplexer) stalled(ctx context.Context, t testing.TB, d time.Duration) {
	t.Helper()
	time.Sleep(stallPause)
	if err := g.top.Advance(ctx, d); err != nil {
		t.Fatal(err)
	}
}

// drained reads what is on its way to p up to a close frame, whose code it returns.
func drained(p *wspeer.Peer) int {
	for {
		if f := p.Next(); f.First == wspeer.Fin|wspeer.Close {
			code, _ := wspeer.ReadClose(f.Payload)
			return code
		}
	}
}

// TestMultiplexerStall checks a peer that takes nothing of a message for the
// writeTimeout of the Upstream (docs/architecture/07-multi-protocol.md "Sessions on a
// shared connection"). One that comes back before gets all of it, and the sessions go
// on. A client that does not loses its session, and nobody else anything; an Upstream
// that does not loses the connection with every session on it. The bound runs on the
// Node clock, which the test moves.
func TestMultiplexerStall(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startMultiplexer(t, 0, "    maxChunkBytes: 16Mi\n")
	for _, c := range []struct {
		doc, row string
		// back and gone are the cases of the peer that comes back and of the one that
		// does not. Each has a connection of its own: the system gives one that took a
		// long message more room for the next.
		back, gone func(t *testing.T, g *multiplexer, p proto)
	}{
		{memberEndDoc, "A client that takes nothing for writeTimeout", caseClientBack, caseClientGone},
		{lineEndDoc, "An Upstream that takes nothing for writeTimeout", caseUpstreamBack, caseUpstreamGone},
	} {
		t.Run(c.row, func(t *testing.T) {
			t.Logf("rule: %s, row %q", c.doc, c.row)
			eachProto(t, h1Protos(), func(t *testing.T, p proto) {
				t.Run("comes back", func(t *testing.T) { c.back(t, g, p) })
				t.Run("does not", func(t *testing.T) { c.gone(t, g, p) })
			})
		})
	}
}

// caseClientBack checks a client that takes a message after half of the writeTimeout.
func caseClientBack(t *testing.T, g *multiplexer, p proto) {
	big := strings.Repeat("a", bigMessage)
	l, fast := g.connect(t, theOther(p), "slow", nil)
	slow := l.join(p, nil)
	lasting(l.Peer, fast.client, slow.client)
	l.Say(slow.open.Session, big)
	fast.works()
	g.stalled(guard(t, deadlineWait), t, sessionWrites/2)
	slow.gets(big)
	slow.works()
	fast.works()
}

// caseClientGone checks a client that never takes a message whole.
func caseClientGone(t *testing.T, g *multiplexer, p proto) {
	ctx := guard(t, deadlineWait)
	l, fast := g.connect(t, theOther(p), "slow", nil)
	slow := l.join(p, nil)
	lasting(l.Peer, fast.client, slow.client)
	l.Say(slow.open.Session, strings.Repeat("a", bigMessage))
	fast.works()
	g.stalled(ctx, t, 0)
	end := g.waitEnd(ctx, t, l.Peer)
	var e wspeer.Envelope
	want := wspeer.Envelope{Type: wspeer.CloseEnvelope, Session: slow.open.Session, Code: 1013, Reason: "RZ-RT-035"}
	if err := json.Unmarshal(end.Payload, &e); err != nil || !reflect.DeepEqual(e, want) {
		t.Errorf("the Upstream gets %s (%v), want %+v", brief(end.Payload), err, want)
	}
	fast.works()
	if code := drained(slow.client); code != 1013 {
		t.Errorf("the slow client gets a close frame with %d behind what was on its way to it, want 1013", code)
	}
	slow.client.Bye(1013, "")
	slow.wantRecord(1013, "RZ-RT-035")
	fast.works()
}

// stall has the Upstream take the first frame of a long message of one and no more, so
// that one of two waits behind it, and returns that frame.
func (l *line) stall(one, two *member) wspeer.Frame {
	l.t.Helper()
	one.client.Feed(one.client.Encode(wspeer.Fin|wspeer.Text, strings.Repeat("a", bigMessage)))
	f := l.Next()
	if f.First != wspeer.Text {
		l.t.Fatalf("the Upstream gets the frame %v, want the first one of a long envelope", f)
	}
	two.client.Send(wspeer.Fin|wspeer.Text, "behind it")
	return f
}

// caseUpstreamBack checks an Upstream that takes an envelope after half of the
// writeTimeout.
func caseUpstreamBack(t *testing.T, g *multiplexer, p proto) {
	l, one := g.connect(t, p, "slow", nil)
	two := l.join(theOther(p), nil)
	lasting(l.Peer, one.client, two.client)
	f := l.stall(one, two)
	got := f.Payload
	g.stalled(guard(t, deadlineWait), t, sessionWrites/2)
	for f.First&wspeer.Fin == 0 {
		f = l.Next()
		got = append(got, f.Payload...)
	}
	var e wspeer.Envelope
	want := wspeer.Envelope{Type: wspeer.MessageEnvelope, Session: one.open.Session, Data: strings.Repeat("a", bigMessage)}
	if err := json.Unmarshal(got, &e); err != nil || !reflect.DeepEqual(e, want) {
		t.Errorf("the Upstream gets the envelope %s (%v), want the one with the message of %d bytes", brief(got), err, bigMessage)
	}
	l.WantText(two.open.Session, "behind it")
	one.works()
	two.works()
}

// caseUpstreamGone checks an Upstream that never takes an envelope whole. The next
// session opens another connection.
func caseUpstreamGone(t *testing.T, g *multiplexer, p proto) {
	ctx := guard(t, deadlineWait)
	l, one := g.connect(t, p, "slow", nil)
	two := l.join(theOther(p), nil)
	lasting(l.Peer, one.client, two.client)
	l.stall(one, two)
	g.stalled(ctx, t, 0)
	end := g.waitEnd(ctx, t, one.client)
	if code, _ := wspeer.ReadClose(end.Payload); end.First != wspeer.Fin|wspeer.Close || code != 1011 {
		t.Errorf("the client gets the frame %v, want a close frame with 1011", end)
	}
	one.client.Bye(1011, "")
	one.wantRecord(1011, lost)
	wantLost(two)
	if code := drained(l.Peer); code != 1001 {
		t.Errorf("the Upstream gets a close frame with %d behind what was on its way to it, want 1001", code)
	}
	l.Bye(1001, "")
	l.Leave()
	_, next := g.connect(t, p, "slow", nil)
	next.works()
}

// TestMultiplexerShare checks that each session holds a unit of the share of the
// in-flight units that long-lived operations may hold, and their connection none: with
// every unit taken by the sessions on one connection, the next is 503 RZ-RT-005 and the
// Upstream does not hear of it, and the end of one makes room for another.
func TestMultiplexerShare(t *testing.T) {
	t.Parallel()
	g := startMultiplexer(t, 1, "")
	t.Logf("rule: %s", boundedDoc)
	l, first := g.connect(t, h1, "ws", nil)
	lasting(l.Peer)
	live := []*member{first}
	for len(live) < longLivedUnits {
		live = append(live, l.join(h1, nil))
	}
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		r := g.do(t, p, request{Target: sharedTarget("ws"), Header: handshakeFields(wspeer.UpgradeKey, "13")})
		wantProblem(t, r, http.StatusServiceUnavailable, "RZ-RT-005")
	})
	last := live[len(live)-1]
	last.client.Bye(1000, "")
	last.wantOver(alike(1000, ""))
	// The unit is free once the Node is through with the request.
	for ctx := guard(t, exchangeGuard); ; {
		s := g.newSession(t)
		res := s.ask(h1TLS, sharedTarget("ws"), nil)
		if s.client != nil {
			// The Upstream heard of nobody meanwhile.
			l.member(s).works()
			break
		}
		_ = res.Body.Close()
		select {
		case <-ctx.Done():
			t.Fatalf("no session is let in after one ended: %d", res.StatusCode)
		case <-time.After(topology.PollInterval):
		}
	}
	if n := len(g.handshakes("ws", 0)); n != 1 {
		t.Errorf("the Upstream saw %d handshakes, want one", n)
	}
}

// TestMultiplexerBudget checks sessions on a Node whose buffer budget is all but spent
// (docs/architecture/03-data-plane.md "Streaming"): one that finds no room is 503
// RZ-RT-004, and a message that finds none, whether for the text of its envelope or for
// itself, ends the session it is for, whose room then serves the others.
func TestMultiplexerBudget(t *testing.T) {
	t.Parallel()
	// Nothing but sessions takes of the budget here, so they may have all of it.
	const reservations = 1 << 20 / stream.Reservation
	g := startMultiplexer(t, 0, "    maxChunkBytes: 64Ki\n    maxBufferedBytes: 1Mi\n")
	t.Logf("rule: %s, row %q", memberEndDoc, "An Upstream message that the buffer budget has no room for")
	// The connection has one of them, and each session.
	l, first := g.connect(t, h1, "ws", nil)
	live := []*member{first}
	for len(live) < reservations-1 {
		live = append(live, l.join(h1, nil))
	}
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		r := g.do(t, p, request{Target: sharedTarget("ws"), Header: handshakeFields(wspeer.UpgradeKey, "13")})
		wantProblem(t, r, http.StatusServiceUnavailable, "RZ-RT-004")
	})
	// This message takes another reservation twice, which is all that two sessions leave.
	// The text of its envelope outgrows the 32 KiB that the connection has, and fits in an
	// array of twice that. The message itself takes whole pages in the queue and a record
	// beside them: with a page less than two reservations the record has room, too.
	const page = 8 << 10
	long := strings.Repeat("a", 2*stream.Reservation-page)
	for _, s := range live[:2] {
		l.Say(s.open.Session, long)
		s.wantOver(alike(1013, "RZ-RT-035"))
	}
	live[2].hears(long)
	for _, s := range live[2:] {
		s.works()
	}
}

// TestMultiplexerDrain checks sessions that share connections across a Drain
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// defaults"): they go on through the accept window, and within the jitter window each
// client gets 1001 and the Upstream a close envelope that says why. The connections
// say goodbye at the Drain deadline, when no session is left to come on them, and one
// whose Upstream does not answer is cut websocket.RetireTimeout later, so that the Node
// still exits 0. The Drain runs on the Node clock, which the test moves.
func TestMultiplexerDrain(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startMultiplexer(t, 0, "")
	t.Logf("rule: %s, %s", lineEndDoc, drainDoc)
	ctx := guard(t, deadlineWait)
	type table struct {
		l        *line
		one, two *member
	}
	var tables []table
	for _, route := range []string{"ws", "wss", "marked-ws", "marked-wss"} {
		l, one := g.connect(t, h1, route, nil)
		tables = append(tables, table{l, one, l.join(h1TLS, nil)})
	}
	if err := g.node.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDraining(ctx, t, g.node)
	for _, on := range tables {
		on.one.works()
		on.two.works()
	}
	if err := g.top.Advance(ctx, shardsDown); err != nil {
		t.Fatal(err)
	}
	for _, on := range tables {
		on.l.wantAllOver(ending{client: 1001, code: 1001, reason: "RZ-RT-016", status: 1001}, on.one, on.two)
	}
	if err := g.top.Advance(ctx, drain.AcceptWindow+drain.Deadline-shardsDown); err != nil {
		t.Fatal(err)
	}
	for _, on := range tables[1:] {
		on.l.WantGoodbye(1001, "")
	}
	silent := tables[0].l
	silent.WantClose(1001, "")
	if err := g.top.Advance(ctx, websocket.RetireTimeout); err != nil {
		t.Fatal(err)
	}
	silent.WantEnd()
	code, err := g.node.Stop(guard(t, deadlineWait))
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("the Node exited %d after the Drain, want 0", code)
	}
}

// TestMultiplexerRetired checks sessions that share connections across Revisions
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Hot reload"): each
// Revision has connections of its own, so a Route has two while the sessions of one go
// on beside those of the next; past retire.DefaultK retired Revisions the oldest
// closes, its clients get 1001 and its Upstreams a close envelope that says why, and
// then its connections say goodbye, while the others go on.
func TestMultiplexerRetired(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startMultiplexer(t, 0, "")
	t.Logf("rule: %s, row %q", memberEndDoc, "A retired snapshot or a Drain")
	ctx := guard(t, deadlineWait)
	routes := []string{"ws", "marked-wss"}
	type table struct {
		l        *line
		one, two *member
	}
	open := func() []table {
		var began []table
		for _, route := range routes {
			l, one := g.connect(t, h1, route, nil)
			two := l.join(h1TLS, nil)
			lasting(l.Peer, one.client, two.client)
			began = append(began, table{l, one, two})
		}
		return began
	}
	live := [][]table{open()}
	for n := range retire.DefaultK + 1 {
		for _, of := range live {
			for _, on := range of {
				on.one.works()
				on.two.works()
			}
		}
		r, err := g.node.Reload(ctx, g.bundle("reload-"+strconv.Itoa(n+1)))
		if err != nil {
			t.Fatal(err)
		}
		// The Node looks for a new Bundle once a second.
		if err := g.top.Advance(ctx, time.Second); err != nil {
			t.Fatal(err)
		}
		if err := g.node.WaitRevision(ctx, r.TestDigest); err != nil {
			t.Fatal(err)
		}
		live = append(live, open())
	}
	for _, on := range live[0] {
		on.l.wantAllOver(ending{client: 1001, code: 1001, reason: "RZ-RT-014", status: 1001}, on.one, on.two)
	}
	// A Revision is over once its last session is, on whatever Route.
	for _, on := range live[0] {
		on.l.WantGoodbye(1001, "")
	}
	for _, of := range live[1:] {
		for _, on := range of {
			on.one.client.Bye(1000, "")
			on.one.wantOver(alike(1000, ""))
			on.two.works()
		}
	}
	for _, route := range routes {
		if n := len(g.handshakes(route, 0)); n != len(live) {
			t.Errorf("the Upstream saw %d handshakes on the Route shared-%s, want one for each of %d Revisions", n, route, len(live))
		}
	}
}
