// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package protocol

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/testkit/promtext"
	"github.com/ravindu-rev/ruralz/internal/testkit/topology"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// sessionEndDoc is the document of how a session ends.
const sessionEndDoc = "docs/architecture/07-multi-protocol.md#session-end"

// sessionEnd is the case of one row of the table of
// docs/architecture/07-multi-protocol.md "Session end"; row is the row's first
// cell without code spans.
type sessionEnd struct {
	row string
	// marked says that the row takes a Policy that reads the messages.
	marked bool
	// run checks the row with the sessions that open begins.
	run func(t *testing.T, open func() *session)
}

// sessionEnds returns the case of each row that needs no timer of the Node.
func sessionEnds() []sessionEnd {
	return []sessionEnd{
		{row: "A close frame of the client", run: caseClientCloses},
		{row: "A close frame of the Upstream", run: caseUpstreamCloses},
		{row: "A client that breaks the protocol", run: caseClientBreaks},
		{row: "A client that vanishes", run: caseClientVanishes},
		{row: "An Upstream that breaks the protocol", run: caseUpstreamBreaks},
		{row: "An Upstream that vanishes", run: caseUpstreamVanishes},
		{row: "A message over limits.maxChunkBytes that a Policy reads", marked: true, run: caseMessageOverCap},
		{row: "A Policy that fails under failureMode: closed", marked: true, run: casePolicyFails},
		{row: "A Policy that ends the session", marked: true, run: casePolicyEnds},
	}
}

// otherSessionEnds names the test of each row that sessionEnds has no case of.
func otherSessionEnds() map[string]string {
	return map[string]string{
		"A client that takes nothing for writeTimeout":    "TestWebSocketStall",
		"An Upstream that takes nothing for writeTimeout": "TestWebSocketStall",
		"A retired snapshot or a Drain":                   "TestWebSocketRetired and TestWebSocketDrain",
		"The Route timeout":                               "TestWebSocketTimeout",
		// A session that is told to go is over websocket.CloseTimeout later,
		// long before either, and no request makes a built Node fail.
		"The end of the grace period or the Drain deadline": "TestWebSocketEndedByTheNode of internal/gateway/handler",
		"An internal fault": "TestWebSocketFault of internal/gateway/handler",
	}
}

// TestWebSocketEndsCovered holds sessionEnds and otherSessionEnds to the table of
// docs/architecture/07-multi-protocol.md "Session end", so that a row added to it
// fails the suite until it has a case.
func TestWebSocketEndsCovered(t *testing.T) {
	t.Parallel()
	// Tests run in the package directory, test/conformance/protocol.
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "07-multi-protocol.md"))
	if err != nil {
		t.Fatal(err)
	}
	cases := slices.Collect(maps.Keys(otherSessionEnds()))
	for _, c := range sessionEnds() {
		cases = append(cases, c.row)
	}
	rows := tableRows(t, string(doc), "### Session end")
	slices.Sort(cases)
	slices.Sort(rows)
	if !slices.Equal(rows, cases) {
		t.Errorf("the cases are %q, want the rows of %s: %q", cases, sessionEndDoc, rows)
	}
}

// TestWebSocketEnds checks the rows of docs/architecture/07-multi-protocol.md
// "Session end" that need no timer of the Node, against one Node whose clock
// stands still: on both client protocols, to an Upstream in cleartext and to one
// over TLS, with and without a Policy that reads the messages.
func TestWebSocketEnds(t *testing.T) {
	t.Parallel()
	g := startSessions(t, 0)
	run := func(name string, marked bool, f func(t *testing.T, open func() *session)) {
		t.Run(name, func(t *testing.T) {
			t.Logf("rule: %s, %s", sessionEndDoc, name)
			for _, route := range []string{"copied/ws", "copied/wss", "marked/ws", "marked/wss"} {
				if marked && !strings.HasPrefix(route, "marked/") {
					continue
				}
				for _, p := range h1Protos() {
					t.Run(p.String()+"-to-"+route, func(t *testing.T) {
						f(t, func() *session { return g.open(t, p, "/"+route+"/"+bSession, nil, nil) })
					})
				}
			}
		})
	}
	for _, c := range sessionEnds() {
		run(c.row, c.marked, c.run)
	}
	run("Close frames of both peers at once", false, caseBothClose)
	wantNoPins(t, g.gateway)
}

// closeCodes returns the codes a close frame may carry, at the ends of the ranges
// RFC 6455 section 7.4 leaves to others, and wspeer.NoStatus for a frame without
// one.
func closeCodes() []int {
	return []int{1000, 1001, 1002, 1003, 1007, 1008, 1009, 1010, 1011, 1012, 1013, 1014, 3000, 3999, 4000, 4999, wspeer.NoStatus}
}

// closeReason returns a reason to go with code, none without one.
func closeReason(code int) string {
	if code == wspeer.NoStatus {
		return ""
	}
	return "because of " + strconv.Itoa(code)
}

// caseClientCloses checks that the close frame of a client goes on to the
// Upstream, with its code and reason, and is echoed.
func caseClientCloses(_ *testing.T, open func() *session) {
	for _, code := range closeCodes() {
		s, reason := open(), closeReason(code)
		s.client.Bye(code, reason)
		s.upstream.WantGoodbye(code, reason)
		s.client.WantClose(code, reason)
		s.client.WantEnd()
		s.wantRecord(code, "")
	}
}

// caseUpstreamCloses is caseClientCloses for the Upstream. The connection of the
// client ends once it answered, before the Upstream ends its own.
func caseUpstreamCloses(_ *testing.T, open func() *session) {
	for _, code := range closeCodes() {
		s, reason := open(), closeReason(code)
		s.upstream.Bye(code, reason)
		s.client.WantGoodbye(code, reason)
		s.client.WantEnd()
		s.upstream.WantGoodbye(code, reason)
		s.wantRecord(code, "")
	}
}

// caseBothClose checks two peers that close at the same moment, each with a code
// of its own: the session ends with one of the two, which both get.
func caseBothClose(t *testing.T, open func() *session) {
	for range 10 {
		s := open()
		s.client.Bye(4001, "")
		s.upstream.Bye(4002, "")
		f := s.client.Next()
		code, _ := wspeer.ReadClose(f.Payload)
		if f.First != wspeer.Fin|wspeer.Close || code != 4001 && code != 4002 {
			t.Fatalf("the client gets the frame %v, want a close frame with one of the two codes", f)
		}
		s.client.WantEnd()
		s.upstream.WantGoodbye(code, "")
		s.wantRecord(code, "")
	}
}

// violation is a frame no peer may send, and the close code that answers it.
type violation struct {
	first   byte
	payload string
	// other has the frame masked as the other peer has to mask its frames.
	other bool
	code  int
}

// violations returns one of each kind (RFC 6455 sections 5.1, 5.2, 5.4, 5.5, 7.4
// and 8.1; RFC 7692 section 6), on a hop without compression.
func violations() []violation {
	all := []violation{
		{first: wspeer.Fin | wspeer.Text, payload: "masked the wrong way", other: true, code: 1002},
		{first: wspeer.Fin | 0x3, code: 1002},
		{first: wspeer.Fin | 0xb, code: 1002},
		{first: wspeer.Fin | 0x20 | wspeer.Text, code: 1002},
		{first: wspeer.Fin | wspeer.Compressed | wspeer.Text, payload: deflatedHello, code: 1002},
		{first: wspeer.Fin | wspeer.Continuation, payload: "of no message", code: 1002},
		{first: wspeer.Ping, payload: "fragmented", code: 1002},
		{first: wspeer.Fin | wspeer.Ping, payload: strings.Repeat("a", 126), code: 1002},
		{first: wspeer.Fin | wspeer.Text, payload: "not \xff UTF-8", code: 1007},
		{first: wspeer.Fin | wspeer.Text, payload: "cut in \xe4\xb8", code: 1007},
		{first: wspeer.Fin | wspeer.Close, payload: "\x03", code: 1002},
		{first: wspeer.Fin | wspeer.Close, payload: string(wspeer.ClosePayload(1000, "\xff")), code: 1007},
	}
	for _, code := range []int{0, 999, 1004, 1005, 1006, 1015, 1016, 2999, 5000, 0xffff} {
		all = append(all, violation{first: wspeer.Fin | wspeer.Close, payload: string(wspeer.ClosePayload(code, "")), code: 1002})
	}
	return all
}

// commit has the peer from send v.
func (v violation) commit(from *wspeer.Peer) {
	from.Write(wspeer.Encode(v.first, []byte(v.payload), from.Client() != v.other))
	if v.first&wspeer.Opcode == wspeer.Close {
		from.Said()
	}
}

// caseClientBreaks checks a client that breaks the protocol: it gets the code
// that says how, and the Upstream learns that the Node goes away.
func caseClientBreaks(_ *testing.T, open func() *session) {
	for _, v := range violations() {
		s := open()
		v.commit(s.client)
		s.wantEnd(end{client: v.code, upstream: 1001, status: v.code})
	}
}

// caseUpstreamBreaks checks an Upstream that breaks the protocol: it gets the
// code that says how, and the client that of a failure behind the Node.
func caseUpstreamBreaks(_ *testing.T, open func() *session) {
	for _, v := range violations() {
		s := open()
		v.commit(s.upstream)
		s.wantEnd(end{client: 1011, upstream: v.code, status: 1011, code: "RZ-UP-009"})
	}
}

// caseClientVanishes checks a client whose connection ends without a close frame,
// between two messages and within one.
func caseClientVanishes(_ *testing.T, open func() *session) {
	for _, begun := range []bool{false, true} {
		s := open()
		if begun {
			s.client.Send(wspeer.Text, "")
		}
		s.client.Leave()
		s.upstream.WantGoodbye(1001, "")
		s.wantRecord(1006, "")
	}
}

// caseUpstreamVanishes is caseClientVanishes for the Upstream.
func caseUpstreamVanishes(_ *testing.T, open func() *session) {
	for _, begun := range []bool{false, true} {
		s := open()
		if begun {
			s.upstream.Send(wspeer.Text, "")
		}
		s.upstream.Leave()
		s.client.WantGoodbye(1011, "")
		s.client.WantEnd()
		s.wantRecord(1011, "RZ-UP-009")
	}
}

// caseMessageOverCap checks a message over limits.maxChunkBytes in each
// direction, in one frame and in two, on a Route whose Plugin reads the messages.
// caseMessages passes larger ones where none does.
func caseMessageOverCap(_ *testing.T, open func() *session) {
	for _, way := range []int{0, 1} {
		for _, first := range []int{messageLimit + 1, messageLimit} {
			s := open()
			from := s.ways()[way][0]
			if whole := first > messageLimit; whole {
				from.Send(wspeer.Fin|wspeer.Binary, strings.Repeat("a", first))
			} else {
				from.Send(wspeer.Binary, strings.Repeat("a", first))
				from.Send(wspeer.Fin|wspeer.Continuation, "a")
			}
			s.wantEnd(both(1009, "RZ-RT-013"))
		}
	}
}

// casePolicyFails checks a Plugin that traps on a message in each direction,
// under failureMode closed. caseMarked has the same under open.
func casePolicyFails(_ *testing.T, open func() *session) {
	for _, way := range []int{0, 1} {
		s := open()
		s.works()
		s.ways()[way][0].Send(wspeer.Fin|wspeer.Text, "trap")
		s.wantEnd(both(1011, "RZ-PLG-001"))
	}
}

// casePolicyEnds checks a Plugin that ends the session behind a message in each
// direction, which its peer still gets.
func casePolicyEnds(_ *testing.T, open func() *session) {
	const last = "please stop"
	for way, want := range []string{fromClient(last), fromUpstream(last)} {
		s := open()
		s.passes(s.ways()[way][0], s.ways()[way][1], last, want)
		s.wantEnd(both(1000, ""))
	}
}

// accessLogDoc is the document of which requests a Node logs.
const accessLogDoc = "docs/architecture/10-observability.md#access-logs"

// TestWebSocketAccessLog checks an accessLog.when that selects failures, on the sessions
// of one Node. response.status is that of the answer to the handshake, and response.code
// says how the session ended behind its 101: a session that its Upstream or a Policy fails
// has an access record, as a handshake has that gets an error, and one that ends with a
// close frame, or whose client breaks the protocol or vanishes, has none.
func TestWebSocketAccessLog(t *testing.T) {
	t.Parallel()
	t.Logf("rule: %s", accessLogDoc)
	g := newSessions(t, 0)
	const limits = "  limits:\n"
	all := g.bundle
	g.bundle = func(note string) []byte {
		when := "  telemetry:\n    accessLog:\n      when: 'response.status >= 400 || response.code != \"\"'\n"
		return bytes.Replace(all(note), []byte(limits), []byte(when+limits), 1)
	}
	g.start(t)

	// logged and silent are the traces of the sessions with a record and of those without.
	var logged, silent []string
	for _, p := range h1Protos() {
		open := func(route string, traces *[]string) *session {
			s := g.open(t, p, "/"+route+"/"+bSession, nil, nil)
			*traces = append(*traces, s.trace)
			return s
		}
		for _, route := range []string{"copied/ws", "marked/wss"} {
			s := open(route, &silent)
			s.works()
			s.client.Bye(4001, "done")
			s.upstream.WantGoodbye(4001, "done")
			s.client.WantClose(4001, "done")
			s.client.WantEnd()

			s = open(route, &silent)
			violations()[0].commit(s.client)
			s.client.WantGoodbye(1002, "")
			s.upstream.WantGoodbye(1001, "")

			s = open(route, &silent)
			s.client.Leave()
			s.upstream.WantGoodbye(1001, "")

			caseUpstreamVanishes(t, func() *session { return open(route, &logged) })
		}
		casePolicyFails(t, func() *session { return open("marked/ws", &logged) })

		s := g.newSession(t)
		res := s.ask(p, "/copied/nobody/"+bSession, nil)
		_ = res.Body.Close()
		if rec := g.record(t, s.trace); res.StatusCode != http.StatusBadGateway || rec["status"] != float64(http.StatusBadGateway) || rec["code"] != "RZ-UP-001" {
			t.Errorf("a handshake that no Upstream answers gets %d with the access record %v, want 502 RZ-UP-001 for both", res.StatusCode, rec)
		}
		logged = append(logged, s.trace)
	}

	// A Node that has stopped has written every record that it will write.
	var code int
	ctx := guard(t, deadlineWait)
	if err := advancing(ctx, g.top, func() (err error) {
		code, err = g.node.Stop(ctx)
		return err
	}); err != nil || code != 0 {
		t.Fatalf("the Node exited %d (%v), want 0", code, err)
	}
	out, _ := g.node.Process().Output()
	for _, trace := range silent {
		if bytes.Contains(out, []byte(`"msg":"access","trace_id":"`+trace+`"`)) {
			t.Errorf("trace %s of a session without an error code has an access record", trace)
		}
	}
	if n := bytes.Count(out, []byte(`"msg":"access"`)); n != len(logged) {
		t.Errorf("the Node has written %d access records, want one for each of the %d failures", n, len(logged))
	}
}

// TestWebSocketTimeout checks that the Route timeout bounds a session, busy or
// not (docs/architecture/09-traffic-management-and-resilience.md "Timeouts"):
// both peers get 1001. It also checks what the Node measures of a session, which
// no other request of its Node gets in the way of: one request with a protocol of
// its own, which lasted as long as the session and has no gateway-added time
// (docs/architecture/10-observability.md "Metric catalog"). The timeout runs on
// the Node clock, which the test moves.
func TestWebSocketTimeout(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startSessions(t, 0)
	t.Logf("rule: %s, row %q", sessionEndDoc, "The Route timeout")
	ctx := guard(t, deadlineWait)
	var live []*session
	for _, p := range h1Protos() {
		s := g.open(t, p, "/brief/"+bSession, nil, nil)
		s.works()
		live = append(live, s)
	}
	if err := g.top.Advance(ctx, briefTimeout); err != nil {
		t.Fatal(err)
	}
	for _, s := range live {
		s.wantEnd(both(1001, ""))
	}

	sessionsOf := promtext.L("protocol", "websocket")
	var m promtext.Set
	for {
		m = g.metrics(ctx, t)
		if m.Sum("ruralz_http_session_duration_seconds_count", sessionsOf) == float64(len(live)) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the Node measures %v sessions, want %d", m.Sum("ruralz_http_session_duration_seconds_count", sessionsOf), len(live))
		case <-time.After(topology.PollInterval):
		}
	}
	for _, tt := range []struct {
		name   string
		labels promtext.Labels
		want   float64
	}{
		{"ruralz_http_session_duration_seconds_sum", sessionsOf, float64(len(live)) * briefTimeout.Seconds()},
		{"ruralz_http_listener_requests_total", promtext.L("protocol", "websocket", "status_class", "1xx", "origin", "upstream"), float64(len(live))},
		{"ruralz_http_listener_requests_total", nil, float64(len(live))},
		{"ruralz_http_requests_total", promtext.L("route", "brief", "status_class", "1xx"), float64(len(live))},
		{"ruralz_http_request_duration_seconds_count", nil, 0},
		{"ruralz_http_gateway_duration_seconds_count", nil, 0},
	} {
		if got := m.Sum(tt.name, tt.labels); got != tt.want {
			t.Errorf("%s%v = %v, want %v", tt.name, tt.labels, got, tt.want)
		}
	}
	for m.Sum("ruralz_http_active_requests", nil) != 0 {
		select {
		case <-ctx.Done():
			t.Fatal("ruralz_http_active_requests still counts a session that is over")
		case <-time.After(topology.PollInterval):
			m = g.metrics(ctx, t)
		}
	}
}

const (
	// floodMessage is the size of the messages of a flood, each of which goes on
	// in one frame.
	floodMessage = 16 << 10
	// floodLimit is far more than the buffers between two peers hold.
	floodLimit = 512 << 20
	// floodOver is the text message a flood ends with.
	floodOver = "over"
	// stallPause is how long a peer that takes nothing has to hold its flood up
	// to count as stalled. One that a slow machine holds up as long only costs
	// time: no check depends on it.
	stallPause = time.Second
	// stallWait is how long the end of a stalled session may take to arrive
	// before the clock moves again.
	stallWait = 10 * time.Second
)

// flood is a peer that sends one message again and again, as fast as its connection
// takes it.
type flood struct {
	from *wspeer.Peer
	// sent is how many went out whole.
	sent       atomic.Int64
	quit, done chan struct{}
}

// startFlood starts a flood of the peer from with messages of bytes, which floodOver ends.
func startFlood(t testing.TB, from *wspeer.Peer) *flood {
	t.Helper()
	return startFloodOf(t, from, from.Encode(wspeer.Fin|wspeer.Binary, strings.Repeat("a", floodMessage)), from.Encode(wspeer.Fin|wspeer.Text, floodOver))
}

// startFloodOf starts a flood of the peer from with the frame message, which is of about
// floodMessage bytes, and which the frame last ends.
func startFloodOf(t testing.TB, from *wspeer.Peer, message, last []byte) *flood {
	t.Helper()
	f := &flood{from: from, quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(f.done)
		for {
			select {
			case <-f.quit:
				_, _ = from.Conn().Write(last)
				return
			default:
			}
			if _, err := from.Conn().Write(message); err != nil {
				return
			}
			f.sent.Add(1)
		}
	}()
	t.Cleanup(func() {
		_ = from.Conn().Close()
		<-f.done
	})
	return f
}

// waitStalled waits until the Node takes nothing more of the flood.
func (f *flood) waitStalled(ctx context.Context, t testing.TB) {
	t.Helper()
	for before := int64(-1); ; {
		sent := f.sent.Load()
		if sent == before {
			return
		}
		if sent*floodMessage > floodLimit {
			t.Fatalf("the Node takes %d messages of %d bytes for a peer that reads none", sent, floodMessage)
		}
		before = sent
		select {
		case <-ctx.Done():
			t.Fatal("the Node goes on taking messages for a peer that reads none")
		case <-time.After(stallPause):
		}
	}
}

// drained has the peer to take messages of the flood until something else comes,
// and returns how many it got and that frame.
func (f *flood) drained(t testing.TB, to *wspeer.Peer) (n int, last wspeer.Frame) {
	t.Helper()
	for {
		last = to.Next()
		if last.First != wspeer.Fin|wspeer.Binary {
			return n, last
		}
		if len(last.Payload) != floodMessage {
			t.Fatalf("%v gets the frame %v, want the messages of %d bytes as they were sent", to, last, floodMessage)
		}
		n++
	}
}

// waitEnd moves the Node clock by writes, the time that a write has, until the peer from
// gets a frame, and returns it: nothing tells the test when the write began that waits
// for the other peer.
func (g *gateway) waitEnd(ctx context.Context, t testing.TB, from *wspeer.Peer, writes time.Duration) wspeer.Frame {
	t.Helper()
	got := make(chan wspeer.Frame, 1)
	go func() {
		if f, err := from.Read(); err == nil {
			got <- f
		}
	}()
	for {
		if err := g.top.Advance(ctx, writes); err != nil {
			t.Fatal(err)
		}
		select {
		case f := <-got:
			return f
		case <-ctx.Done():
			t.Fatal("a peer that takes nothing keeps its session")
		case <-time.After(stallWait):
		}
	}
}

// TestWebSocketStall checks a peer that stops reading. Meanwhile the Node reads
// nothing more of the other one, whose writes then wait. A peer that comes back
// within the writeTimeout of the Upstream gets every message, and the session goes
// on. One that does not ends it (docs/architecture/07-multi-protocol.md
// "Backpressure and per-message Policies"): the client gets 1013 and the Upstream
// 1001, the stalled one behind the messages on their way to it. The bound runs on
// the Node clock, which the test moves.
func TestWebSocketStall(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startSessions(t, 0)
	for _, slow := range []string{"client", "Upstream"} {
		t.Run(slow, func(t *testing.T) {
			t.Logf("rule: %s, a slow %s", sessionEndDoc, slow)
			eachProto(t, h1Protos(), func(t *testing.T, p proto) {
				ctx := guard(t, deadlineWait)
				s := g.open(t, p, "/copied/slow/"+bSession, nil, nil)
				for _, c := range []*wspeer.Peer{s.client, s.upstream} {
					c.Within(deadlineWait)
				}
				from, to, code := s.upstream, s.client, ""
				if slow == "Upstream" {
					from, to, code = s.client, s.upstream, "RZ-UP-009"
				}
				said := map[bool]int{true: 1013, false: 1001}

				f := startFlood(t, from)
				f.waitStalled(ctx, t)
				if err := g.top.Advance(ctx, sessionWrites/2); err != nil {
					t.Fatal(err)
				}
				close(f.quit)
				first, last := f.drained(t, to)
				if last.First != wspeer.Fin|wspeer.Text || string(last.Payload) != floodOver {
					t.Fatalf("%v gets the frame %v, want the last message of the flood", to, last)
				}
				if sent := f.sent.Load(); int64(first) != sent {
					t.Errorf("%v gets %d messages of %d", to, first, sent)
				}
				s.works()

				f = startFlood(t, from)
				f.waitStalled(ctx, t)
				gone := g.waitEnd(ctx, t, from, sessionWrites)
				if got, _ := wspeer.ReadClose(gone.Payload); gone.First != wspeer.Fin|wspeer.Close || got != said[from.Client()] {
					t.Errorf("%v gets the frame %v, want a close frame with %d", from, gone, said[from.Client()])
				}
				close(f.quit)
				from.Bye(said[from.Client()], "")
				if !from.Client() {
					from.Leave()
				}
				second, gone := f.drained(t, to)
				if got, _ := wspeer.ReadClose(gone.Payload); gone.First != wspeer.Fin|wspeer.Close || got != said[to.Client()] {
					t.Errorf("%v gets the frame %v, want a close frame with %d", to, gone, said[to.Client()])
				}
				if second == 0 {
					t.Errorf("%v gets no message before its close frame, want those on their way to it", to)
				}
				to.Bye(said[to.Client()], "")
				if !to.Client() {
					to.Leave()
				}
				// What a flood ends with and one message of works come on top.
				in, out := 1, first+second+2
				if slow == "Upstream" {
					in, out = out, in
				}
				wantMessages(t, s.wantRecord(1013, code), in, out)
			})
		})
	}
}

// TestWebSocketShare checks that a session holds a unit of the share of the
// in-flight units that long-lived operations may hold, from its admission to its
// end: with every unit taken, the next session is 503 RZ-RT-005 before the
// Upstream is dialed, and the end of one makes room for another.
func TestWebSocketShare(t *testing.T) {
	t.Parallel()
	g := startSessions(t, 1)
	t.Logf("rule: %s", boundedDoc)
	const target = "/copied/ws/" + bSession
	live := make([]*session, longLivedUnits)
	for i := range live {
		live[i] = g.open(t, h1, target, nil, nil)
	}
	eachProto(t, h1Protos(), func(t *testing.T, p proto) {
		id := g.origin.newCase()
		r := g.do(t, p, request{Target: target, Header: withCase(id, handshakeFields(wspeer.UpgradeKey, "13")...)})
		wantProblem(t, r, http.StatusServiceUnavailable, "RZ-RT-005")
		if n := len(g.origin.requests(id)); n != 0 {
			t.Errorf("the Upstream saw %d handshakes of a refused session, want none", n)
		}
	})
	last := live[len(live)-1]
	last.client.Bye(1000, "")
	last.wantEnd(both(1000, ""))
	// The unit is free once the Node is through with the request.
	for ctx := guard(t, exchangeGuard); ; {
		s, res := g.begin(t, h1TLS, target, nil, nil)
		if s != nil {
			s.works()
			return
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		select {
		case <-ctx.Done():
			t.Fatalf("no session is let in after one ended: %d", res.StatusCode)
		case <-time.After(topology.PollInterval):
		}
	}
}

// TestWebSocketDrain checks live sessions across a Drain
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Drain timeline
// defaults"): they go on through the accept window, and within the jitter window
// both peers of each get 1001. A client that does not answer it keeps its
// connection for websocket.CloseTimeout and no longer. The Node exits 0. The Drain
// runs on the Node clock, which the test moves to the end of the jitter window at
// once and holds there, before the Drain deadline.
func TestWebSocketDrain(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startSessions(t, 0)
	t.Logf("rule: %s, %s", sessionEndDoc, drainDoc)
	ctx := guard(t, deadlineWait)
	var live []*session
	for _, p := range h1Protos() {
		for _, route := range []string{"copied/ws", "copied/wss", "marked/ws", "marked/wss"} {
			live = append(live, g.open(t, p, "/"+route+"/"+bSession, nil, nil))
		}
	}
	silent := g.open(t, h1, "/copied/ws/"+bSession, nil, nil)
	if err := g.node.Signal(ctx, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitDraining(ctx, t, g.node)
	for _, s := range live {
		s.works()
	}
	if err := g.top.Advance(ctx, shardsDown); err != nil {
		t.Fatal(err)
	}
	for _, s := range live {
		s.wantEnd(both(1001, ""))
		s.client.WantEnd()
	}
	silent.upstream.WantGoodbye(1001, "")
	silent.client.WantClose(1001, "")
	if err := g.top.Advance(ctx, websocket.CloseTimeout); err != nil {
		t.Fatal(err)
	}
	silent.client.WantEnd()
	silent.wantRecord(1001, "")
	code, err := g.node.Stop(guard(t, deadlineWait))
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 {
		t.Errorf("the Node exited %d after the Drain, want 0", code)
	}
}

// TestWebSocketRetired checks sessions across Revisions
// (docs/operations/02-zero-downtime-upgrades-and-hot-reload.md "Hot reload"): one
// goes on with the Revision it began on for as long as the Node keeps that; past
// retire.DefaultK retired Revisions the oldest closes, and both peers of its
// sessions get 1001, while the others go on.
func TestWebSocketRetired(t *testing.T) {
	t.Parallel()
	needsTestClock(t)
	g := startSessions(t, 0)
	t.Logf("rule: %s, row %q", sessionEndDoc, "A retired snapshot or a Drain")
	ctx := guard(t, deadlineWait)
	open := func() []*session {
		var began []*session
		for i, route := range []string{"copied/ws", "marked/wss"} {
			s := g.open(t, h1Protos()[i], "/"+route+"/"+bSession, nil, nil)
			for _, c := range []*wspeer.Peer{s.client, s.upstream} {
				c.Within(deadlineWait)
			}
			began = append(began, s)
		}
		return began
	}
	live := [][]*session{open()}
	for n := range retire.DefaultK + 1 {
		for _, of := range live {
			for _, s := range of {
				s.works()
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
	for _, s := range live[0] {
		s.wantEnd(both(1001, ""))
	}
	for _, of := range live[1:] {
		for _, s := range of {
			s.works()
			s.client.Bye(1000, "")
			s.wantEnd(both(1000, ""))
		}
	}
}
