// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// capped has the messages of a lobby have maxChunk bytes at most.
func capped(maxChunk int64) func(*lobbyOptions) {
	return func(o *lobbyOptions) { o.maxChunk = maxChunk }
}

// through has p see the messages of a session.
func through(p policies) func(*visit) { return func(v *visit) { v.policies = p } }

// TestMultiplexedSessionEnds checks how a session on a shared connection ends for
// each reason there is that is not of the connection: what its client is told, what
// the Upstream learns in a close envelope, and what is recorded
// (docs/architecture/07-multi-protocol.md "Multiplexing"). Another session on the
// connection goes on, and nothing more comes for the one that ended.
func TestMultiplexedSessionEnds(t *testing.T) {
	const least = 32 * kib
	away, again, internal := Close{Code: CodeGoingAway}, Close{Code: CodeTryAgain}, Close{Code: CodeInternal}
	none := Close{}
	for _, tt := range []struct {
		name string
		mods []func(*lobbyOptions)
		// policies subscribe to the messages of the session.
		policies policies
		// do is what happens, up to the close frame.
		do func(l *lobby, u line, g *guest)
		// client is the close frame that the client gets, nothing for a connection
		// that just ends, and upstream what the close envelope says, nothing for an
		// Upstream that gets none.
		client, upstream Close
		status           Code
		code             string
	}{
		{
			name:   "the client closes",
			do:     func(_ *lobby, _ line, g *guest) { g.bye(4001, "done") },
			client: Close{Code: 4001, Reason: "done"}, upstream: Close{Code: 4001, Reason: "done"}, status: 4001,
		},
		{
			name:   "the client closes without a code",
			do:     func(_ *lobby, _ line, g *guest) { g.bye(CodeNoStatus, "") },
			client: Close{Code: CodeNoStatus}, upstream: Close{Code: CodeNoStatus}, status: CodeNoStatus,
		},
		{
			name:   "the client vanishes",
			do:     func(_ *lobby, _ line, g *guest) { g.Leave() },
			client: none, upstream: Close{Code: CodeLost}, status: CodeLost,
		},
		{
			name:   "the client breaks the protocol",
			do:     func(_ *lobby, _ line, g *guest) { g.Write([]byte{fin | 0x20 | text, 0x80, 1, 2, 3, 4}) },
			client: Close{Code: CodeProtocol}, upstream: Close{Code: CodeProtocol}, status: CodeProtocol,
		},
		{
			name:   "the client sends a text that is none",
			do:     func(_ *lobby, _ line, g *guest) { g.Send(fin|text, "\xff") },
			client: Close{Code: CodeInvalidData}, upstream: Close{Code: CodeInvalidData}, status: CodeInvalidData,
		},
		{
			name:   "the Upstream closes",
			do:     func(_ *lobby, u line, g *guest) { u.hangUp(g, "4002", "done") },
			client: Close{Code: 4002, Reason: "done"}, upstream: none, status: 4002,
		},
		{
			name:   "the Upstream closes without a code",
			do:     func(_ *lobby, u line, g *guest) { u.hangUp(g, "1005", "") },
			client: Close{Code: CodeNoStatus}, upstream: none, status: CodeNoStatus,
		},
		{
			name:   "the Upstream closes as if the connection were lost",
			do:     func(_ *lobby, u line, g *guest) { u.hangUp(g, "1006", "gone") },
			client: internal, upstream: none, status: CodeInternal,
		},
		{
			name:   "the Upstream closes as if TLS had failed",
			do:     func(_ *lobby, u line, g *guest) { u.hangUp(g, "1015", "gone") },
			client: internal, upstream: none, status: CodeInternal,
		},
		{
			name:   "the Upstream closes with what is no code",
			do:     func(_ *lobby, u line, g *guest) { u.hangUp(g, "12.5", "gone") },
			client: internal, upstream: none, status: CodeInternal,
		},
		{
			name: "the Upstream closes behind a message while the client still sends",
			do: func(l *lobby, u line, g *guest) {
				u.say(g, "last")
				p := g.place()
				l.waitWrite(p.session.client)
				u.hangUp(g, "4002", "done")
				await(l.t, p.gone, "end of what goes to the Upstream")
				g.Send(fin|text, "late")
				g.Want(fin|text, "last")
			},
			client: Close{Code: 4002, Reason: "done"}, upstream: none, status: 4002,
		},
		{
			name: "a message of the client over the cap",
			mods: []func(*lobbyOptions){capped(least)},
			do: func(_ *lobby, _ line, g *guest) {
				g.Feed(g.Encode(fin|text, strings.Repeat("a", least+1)))
			},
			client: Close{Code: CodeTooLarge}, upstream: Close{Code: CodeTooLarge, Reason: "RZ-RT-013"}, status: CodeTooLarge, code: "RZ-RT-013",
		},
		{
			name:   "a message of the Upstream over the cap",
			mods:   []func(*lobbyOptions){capped(least)},
			do:     func(_ *lobby, u line, g *guest) { u.say(g, strings.Repeat("a", least+1)) },
			client: Close{Code: CodeTooLarge}, upstream: Close{Code: CodeTooLarge, Reason: "RZ-RT-013"}, status: CodeTooLarge, code: "RZ-RT-013",
		},
		{
			name: "more messages than the client's queue holds",
			mods: []func(*lobbyOptions){capped(least)},
			do: func(l *lobby, u line, g *guest) {
				u.say(g, strings.Repeat("a", 20*kib))
				p := g.place()
				l.waitWrite(p.session.client)
				u.say(g, strings.Repeat("b", 20*kib))
				u.say(g, strings.Repeat("c", 20*kib))
				await(l.t, p.gone, "end of the session")
				g.Want(fin|text, strings.Repeat("a", 20*kib))
			},
			client: again, upstream: Close{Code: CodeTryAgain, Reason: "RZ-RT-013"}, status: CodeTryAgain, code: "RZ-RT-013",
		},
		{
			name: "a message that the budget has no bytes for",
			mods: []func(*lobbyOptions){func(o *lobbyOptions) { o.total = 64 * kib }},
			do:   func(_ *lobby, u line, g *guest) { u.say(g, strings.Repeat("a", 40*kib)) },

			client: again, upstream: Close{Code: CodeTryAgain, Reason: "RZ-RT-035"}, status: CodeTryAgain, code: "RZ-RT-035",
		},
		{
			name: "an envelope that the budget has no bytes for",
			mods: []func(*lobbyOptions){func(o *lobbyOptions) { o.wire = 32 * kib }},
			do:   func(_ *lobby, u line, g *guest) { u.say(g, strings.Repeat("a", 40*kib)) },

			client: again, upstream: Close{Code: CodeTryAgain, Reason: "RZ-RT-035"}, status: CodeTryAgain, code: "RZ-RT-035",
		},
		{
			name: "the client takes nothing in time",
			do: func(l *lobby, u line, g *guest) {
				l.waitEnvelopes(0, 0)
				u.say(g, "a")
				l.waitWrite(g.down())
				l.clk.Advance(30 * time.Second)
				g.Want(fin|text, "a")
			},
			client: again, upstream: Close{Code: CodeTryAgain, Reason: "RZ-RT-035"}, status: CodeTryAgain, code: "RZ-RT-035",
		},
		{
			name:     "a Policy fails closed on a message of the client",
			policies: failing("RZ-PLG-001"),
			do:       func(_ *lobby, _ line, g *guest) { g.Send(fin|text, "a") },
			client:   internal, upstream: Close{Code: CodeInternal, Reason: "RZ-PLG-001"}, status: CodeInternal, code: "RZ-PLG-001",
		},
		{
			name:     "a Policy fails closed on a message of the Upstream",
			policies: failing("RZ-PLG-001"),
			do:       func(_ *lobby, u line, g *guest) { u.say(g, "a") },
			client:   internal, upstream: Close{Code: CodeInternal, Reason: "RZ-PLG-001"}, status: CodeInternal, code: "RZ-PLG-001",
		},
		{
			name:     "a Policy ends the session",
			policies: func(c filter.Chunk) error { c.End(""); return nil },
			do: func(_ *lobby, u line, g *guest) {
				g.Send(fin|text, "last")
				u.wantText(g, "last")
			},
			client: Close{Code: CodeNormal}, upstream: Close{Code: CodeNormal}, status: CodeNormal,
		},
		{
			name:     "a Policy ends the session with a code",
			policies: func(c filter.Chunk) error { c.End("RZ-RL-001"); return nil },
			do: func(_ *lobby, u line, g *guest) {
				u.say(g, "last")
				g.Want(fin|text, "last")
			},
			client: internal, upstream: Close{Code: CodeInternal, Reason: "RZ-RL-001"}, status: CodeInternal, code: "RZ-RL-001",
		},
		{
			name:     "a Policy makes of a text what is none",
			policies: func(c filter.Chunk) error { return c.Replace([]byte("\xff")) },
			do:       func(_ *lobby, _ line, g *guest) { g.Send(fin|text, "a") },
			client:   internal, upstream: Close{Code: CodeInternal, Reason: codeResult}, status: CodeInternal, code: codeResult,
		},
		{
			name:   "a retired snapshot",
			do:     func(_ *lobby, _ line, g *guest) { g.away <- "RZ-RT-014" },
			client: away, upstream: Close{Code: CodeGoingAway, Reason: "RZ-RT-014"}, status: CodeGoingAway,
		},
		{
			name:   "a Drain",
			do:     func(_ *lobby, _ line, g *guest) { g.away <- "RZ-RT-016" },
			client: away, upstream: Close{Code: CodeGoingAway, Reason: "RZ-RT-016"}, status: CodeGoingAway,
		},
		{
			name:   "the Route's deadline",
			do:     func(_ *lobby, _ line, g *guest) { g.cancel(context.DeadlineExceeded) },
			client: away, upstream: away, status: CodeGoingAway,
		},
		{
			name:   "the client left the request",
			do:     func(_ *lobby, _ line, g *guest) { g.cancel(context.Canceled) },
			client: none, upstream: Close{Code: CodeLost}, status: CodeLost,
		},
		{
			name:   "a hard end",
			do:     func(_ *lobby, _ line, g *guest) { g.end("RZ-RT-014"); g.cancel(errors.New("ended")) },
			client: none, upstream: Close{Code: CodeLost, Reason: "RZ-RT-014"}, status: CodeLost, code: "RZ-RT-014",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLobby(t, tt.mods...)
			u, other := l.first()
			g := l.enter(u, through(tt.policies))
			tt.do(l, u, g)
			g.wantGoodbye(tt.client)
			if tt.upstream != none {
				u.wantBye(g, tt.upstream)
			}
			g.wantOver(tt.status, tt.code)
			u.wantWorks(other)
		})
	}
}

// TestMultiplexedSessionPasses checks a session that goes on: the Upstream learns of
// it before it gets a message, in the envelopes of
// docs/architecture/07-multi-protocol.md "Envelope format"; text and bytes arrive
// each as what they are, whole however they came; and pings are answered on the hop
// that they came on.
func TestMultiplexedSessionPasses(t *testing.T) {
	l := newLobby(t)
	l.e.entropy = bytes.NewReader(make([]byte, 10))
	g := l.arrive()
	u := l.line()
	g.id = "01M8RQKQG00000000000000000"
	g.Send(text, "a ques")
	g.Send(fin|ping, "client")
	g.Want(fin|pong, "client")
	g.Send(fin|cont, "tion")
	u.Want(fin|text, `{"type":"open","session":"01M8RQKQG00000000000000000","route":"chat-route","consumer":null,"claims":{},"path":"/chat","subprotocol":null}`)
	u.Want(fin|text, `{"type":"message","session":"01M8RQKQG00000000000000000","data":"a question"}`)
	g.Send(fin|binry, "\x00\xff\xfe")
	u.Want(fin|text, `{"type":"message","session":"01M8RQKQG00000000000000000","data":"AP/+","binary":true}`)
	g.Send(fin|text, "")
	u.Want(fin|text, `{"type":"message","session":"01M8RQKQG00000000000000000","data":""}`)

	u.say(g, "an answer")
	g.Want(fin|text, "an answer")
	u.Send(fin|ping, "upstream")
	u.Want(fin|pong, "upstream")
	u.Send(fin|pong, "unasked")
	u.sayBytes(g, []byte("\xff\x00"))
	g.Want(fin|binry, "\xff\x00")
	u.say(g, "")
	g.Want(fin|text, "")
	u.sayBytes(g, nil)
	g.Want(fin|binry, "")
	g.bye(4001, "bye")
	g.wantGoodbye(Close{Code: 4001, Reason: "bye"})
	u.Want(fin|text, `{"type":"close","session":"01M8RQKQG00000000000000000","code":4001,"reason":"bye"}`)
	g.wantOver(4001, "")
	if g.in != 3 || g.out != 4 {
		t.Errorf("%d messages came from the client and %d went to it, want 3 and 4", g.in, g.out)
	}
}

// TestOpenComesFirst checks that the Upstream learns of a session before it gets the
// message that its client sent at once, also when the envelopes of others wait
// before it, and gets nothing of it behind its end.
func TestOpenComesFirst(t *testing.T) {
	l := newLobby(t)
	first := l.arrive()
	u := l.line()
	// The open envelope of the first session is on its way out, and the Upstream
	// takes nothing.
	l.waitEnvelopes(1, 0)
	guests := []*guest{first}
	for range 3 {
		g := l.arrive()
		g.Feed(append(g.Encode(fin|text, "at once"), g.Encode(fin|closes, string(wspeer.ClosePayload(4001, "")))...))
		g.Said()
		guests = append(guests, g)
	}
	first.id = u.mux.WantOpen().Session
	seen := map[string][]string{}
	for range 9 {
		e := u.mux.Envelope()
		seen[e.Session] = append(seen[e.Session], e.Type)
	}
	if len(seen) != 3 {
		t.Errorf("the Upstream learns of %d sessions, want 3 beside the first", len(seen))
	}
	for id, types := range seen {
		if got := strings.Join(types, ", "); got != "open, message, close" {
			t.Errorf("the envelopes of the session %s are %s", id, got)
		}
	}
	for _, g := range guests[1:] {
		g.wantGoodbye(Close{Code: 4001})
		g.wantOver(4001, "")
	}
	u.wantWorks(first)
}

// TestSessionOverBeforeItsOpen checks a session that ends while its open envelope
// waits: the Upstream never hears of it, and its bytes go back.
func TestSessionOverBeforeItsOpen(t *testing.T) {
	l := newLobby(t)
	first := l.arrive()
	u := l.line()
	l.waitEnvelopes(1, 0)
	g := l.arrive()
	l.waitEnvelopes(2, 1)
	g.bye(4001, "never mind")
	g.wantGoodbye(Close{Code: 4001, Reason: "never mind"})
	g.wantOver(4001, "")
	first.id = u.mux.WantOpen().Session
	u.wantWorks(first)
	if got := l.budget.Used(); got != stream.Reservation {
		t.Errorf("%d KiB are reserved for the one session that is left, want 32", got/kib)
	}
}

// TestSlowUpstreamPushesBack checks an Upstream that takes nothing: each session has
// one message that waits for its turn, and the Node reads no other one of its
// client. The turns go round, so that a client that sends much keeps no other one
// waiting.
func TestSlowUpstreamPushesBack(t *testing.T) {
	l := newLobby(t)
	u, a := l.first()
	guests := []*guest{a, l.enter(u), l.enter(u)}
	l.waitEnvelopes(0, 0)
	for i, g := range guests {
		g.Feed(append(g.Encode(fin|text, "first"), g.Encode(fin|text, "second")...))
		l.waitEnvelopes(i+1, i)
	}
	for _, g := range guests {
		if n := g.place().chunks.Half(stream.ToUpstream).Count(); n != 1 {
			t.Errorf("the Node read %d messages of a client while the first one waits", n)
		}
	}
	for _, g := range guests {
		u.wantText(g, "first")
	}
	left := map[string]bool{}
	for range guests {
		e := u.mux.Envelope()
		left[e.Session] = e.Data == "second"
	}
	for i, g := range guests {
		if !left[g.id] {
			t.Errorf("the second message of client %d is missing", i)
		}
	}
}

// TestSlowClientBesideAFastOne checks a client that takes nothing: the messages of
// every other session go on, however many there are, until its own do not fit in its
// queue any more, which ends its session alone.
func TestSlowClientBesideAFastOne(t *testing.T) {
	const most = 64 * kib
	l := newLobby(t, capped(most))
	u, slow := l.first()
	fast := l.enter(u)
	piece := strings.Repeat("s", 20*kib)
	u.say(slow, piece)
	l.waitWrite(slow.down())
	for range 3 {
		u.say(slow, piece)
		for range 50 {
			u.say(fast, "quick")
			fast.Want(fin|text, "quick")
		}
	}
	// Three of its messages wait behind the one on its way: that is all there is room for.
	p := slow.place()
	p.in.mu.Lock()
	size := p.in.size
	p.in.mu.Unlock()
	if want := 3 * (20*kib + messageCost); size != want {
		t.Errorf("%d bytes wait for the slow client, want %d", size, want)
	}
	u.say(slow, piece)
	u.wantBye(slow, Close{Code: CodeTryAgain, Reason: "RZ-RT-013"})
	u.wantWorks(fast)
	slow.Want(fin|text, piece)
	slow.wantGoodbye(Close{Code: CodeTryAgain})
	slow.wantOver(CodeTryAgain, "RZ-RT-013")
	u.wantWorks(fast)
}

// lateConn is the Node's end of a connection whose peer has what the Node wrote before
// the Node knows: a write whose data ends in "!" returns once returns is closed.
type lateConn struct {
	net.Conn
	returns chan struct{}
}

// Write implements net.Conn.
func (c *lateConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if bytes.HasSuffix(b, []byte("!")) {
		<-c.returns
	}
	return n, err
}

// TestClientThatHasItsMessageIsNotBehind checks a client that has all of a message, as
// long as one may be, while the Node's write of it did not return yet: the next one, as
// long again, is no message too many, but waits for that write and arrives.
func TestClientThatHasItsMessageIsNotBehind(t *testing.T) {
	const most = 32 * kib
	l := newLobby(t, capped(most))
	returns := make(chan struct{})
	release := sync.OnceFunc(func() { close(returns) })
	t.Cleanup(release)
	u, g := l.first(func(v *visit) { v.w.conn = &lateConn{Conn: v.w.conn, returns: returns} })
	long := strings.Repeat("a", most-1) + "!"
	u.say(g, long)
	g.Want(fin|text, long)
	u.say(g, long)
	l.waitHeard(u)
	release()
	g.Want(fin|text, long)
	u.wantWorks(g)
}

// TestQueueReservesWhatItHolds checks that the messages that wait for a client take
// increments of the budget for as long as they do.
func TestQueueReservesWhatItHolds(t *testing.T) {
	l := newLobby(t)
	u, g := l.first()
	msg := strings.Repeat("a", 28*kib)
	for _, want := range []int64{32, 64, 96, 128} {
		u.say(g, msg)
		l.waitHeard(u)
		if got := l.budget.Used(); got != want*kib {
			t.Errorf("%d KiB are reserved, want %d", got/kib, want)
		}
	}
	for range 4 {
		g.Want(fin|text, msg)
	}
	u.wantWorks(g)
	waitFor(t, "return of the bytes", func() bool { return l.budget.Used() == stream.Reservation })
}

// TestMessageNeedsRoomTwice checks what a message of the Upstream needs of the buffer
// budget: its connection room for the text of its envelope, in an array that doubles
// until that fits, and its session room for the message, which takes whole pages in the
// queue and a record beside them (docs/architecture/07-multi-protocol.md "End of a
// multiplexed session"). Where either is missing the session ends.
func TestMessageNeedsRoomTwice(t *testing.T) {
	for _, tt := range []struct {
		name string
		size int
		// line is all the room of the connection, and session that of the session.
		line, session int64
		fits          bool
	}{
		{"what both have anyway", 28 * kib, 32 * kib, 32 * kib, true},
		{"an increment more for either", 56 * kib, 64 * kib, 64 * kib, true},
		{"none more for the envelope", 56 * kib, 32 * kib, 64 * kib, false},
		{"none more for the message", 56 * kib, 64 * kib, 32 * kib, false},
		{"a page more than the session has room for", 56*kib + 1, 64 * kib, 64 * kib, false},
		{"room for that page", 56*kib + 1, 64 * kib, 96 * kib, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLobby(t, func(o *lobbyOptions) { o.wire, o.total = tt.line, tt.session })
			u, g := l.first()
			msg := strings.Repeat("a", tt.size)
			u.say(g, msg)
			if !tt.fits {
				g.wantGoodbye(Close{Code: CodeTryAgain})
				u.wantBye(g, Close{Code: CodeTryAgain, Reason: "RZ-RT-035"})
				g.wantOver(CodeTryAgain, "RZ-RT-035")
				return
			}
			if op, got, _ := g.Message(); op != text || string(got) != msg {
				t.Errorf("the client got a message of type %d with %d bytes, want the text", op, len(got))
			}
			u.wantWorks(g)
		})
	}
}

// TestGoingAwayWithMessagesThatWait checks a session that is asked to go away while
// messages wait both ways: they get where they go, the next ones do not begin, and
// only then its peers learn of the end.
func TestGoingAwayWithMessagesThatWait(t *testing.T) {
	l := newLobby(t)
	u, other := l.first()
	g := l.enter(u)
	u.say(g, "one")
	l.waitWrite(g.down())
	u.say(g, "two")
	l.waitHeard(u)
	l.waitEnvelopes(0, 0)
	other.Send(fin|text, "in the way")
	l.waitEnvelopes(1, 0)
	g.Send(fin|text, "last")
	l.waitEnvelopes(2, 1)
	g.away <- "RZ-RT-016"
	gate := g.place().session.gate
	waitFor(t, "shut gate", func() bool {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return gate.shut
	})
	u.say(g, "too late")
	u.say(other, "beside it")
	other.Want(fin|text, "beside it")
	g.Want(fin|text, "one")
	g.Want(fin|text, "two")
	u.wantText(other, "in the way")
	u.wantText(g, "last")
	u.wantBye(g, Close{Code: CodeGoingAway, Reason: "RZ-RT-016"})
	g.wantGoodbye(Close{Code: CodeGoingAway})
	g.wantOver(CodeGoingAway, "")
	if g.in != 1 || g.out != 2 {
		t.Errorf("%d messages came from the client and %d went to it, want 1 and 2", g.in, g.out)
	}
	u.wantWorks(other)
}

// TestEndDropsWhatWaitsFirst checks the order in which a session ends: the messages
// that wait for its client are gone before its Upstream can hear of the end, so that
// only the one on its way still gets there.
func TestEndDropsWhatWaitsFirst(t *testing.T) {
	l := newLobby(t)
	u, g := l.first()
	u.say(g, "on its way")
	l.waitWrite(g.down())
	u.say(g, "waits")
	l.waitHeard(u)
	p := g.place()
	// Nobody hears of an end while the test has the lock of the connection.
	p.c.mu.Lock()
	release := sync.OnceFunc(p.c.mu.Unlock)
	defer release()
	g.bye(CodeNormal, "")
	waitFor(t, "end of what waits", func() bool {
		p.in.mu.Lock()
		defer p.in.mu.Unlock()
		return p.in.shut && p.in.first == p.in.last
	})
	release()
	u.wantBye(g, Close{Code: CodeNormal})
	g.Want(fin|text, "on its way")
	g.wantGoodbye(Close{Code: CodeNormal})
	g.wantOver(CodeNormal, "")
}

// TestOnChunkInsideTheEnvelope checks that a Policy sees and changes what is in an
// envelope and not the envelope, in both directions, and that the messages of a
// session it is not of pass it by.
func TestOnChunkInsideTheEnvelope(t *testing.T) {
	l := newLobby(t)
	u, other := l.first()
	var toUpstream, toClient []string
	g := l.enter(u, through(func(c filter.Chunk) error {
		seen := &toUpstream
		if c.ToClient() {
			seen = &toClient
		}
		*seen = append(*seen, string(c.Data()))
		return c.Replace(bytes.ToUpper(c.Data()))
	}))
	g.Send(fin|text, "a \"question\"\n")
	u.wantText(g, "A \"QUESTION\"\n")
	g.Send(fin|binry, "bytes")
	if e := u.mux.Envelope(); !e.Binary || e.Data != "QllURVM=" {
		t.Errorf("the Upstream got %+v, want BYTES in base64", e)
	}
	u.mux.Post(`{"data":"\u0061n answer","session":"` + g.id + `","type":"message"}`)
	g.Want(fin|text, "AN ANSWER")
	u.sayBytes(g, []byte("raw"))
	g.Want(fin|binry, "RAW")
	u.wantWorks(other)
	g.leave(u)
	if got := strings.Join(toUpstream, "|"); got != "a \"question\"\n|bytes" {
		t.Errorf("the Policy saw %q go to the Upstream", got)
	}
	if got := strings.Join(toClient, "|"); got != "an answer|raw" {
		t.Errorf("the Policy saw %q go to the client", got)
	}
}

// TestPolicyMakesAnEnvelopeTooLong checks a text that a Policy left within the cap:
// it goes out whatever it is made of, since the longest envelope has room for it.
func TestPolicyMakesAnEnvelopeTooLong(t *testing.T) {
	const most = 32 * kib
	l := newLobby(t, capped(most))
	control := strings.Repeat("\x01", most)
	u, g := l.first(through(func(c filter.Chunk) error { return c.Replace([]byte(control)) }))
	g.Send(fin|text, "a")
	u.wantText(g, control)
	g.leave(u)
}

// TestMultiplexedSessionFault checks a Policy that panics: the client and the
// Upstream learn of an internal error, the panic goes on to the request, and the
// other sessions do not notice.
func TestMultiplexedSessionFault(t *testing.T) {
	l := newLobby(t)
	u, other := l.first()
	g := l.enter(u, through(func(filter.Chunk) error { panic("boom") }))
	u.say(g, "a")
	g.wantGoodbye(Close{Code: CodeInternal})
	u.wantBye(g, Close{Code: CodeInternal, Reason: "RZ-RT-025"})
	await(t, g.done, "end of the session")
	if f, ok := g.fault.(snapshot.Fault); !ok || f.Value != "boom" || !bytes.Contains(f.Stack, []byte("deliver")) {
		t.Errorf("the request panics with %+v, want the fault of the Policy", g.fault)
	}
	u.wantWorks(other)
}

// TestMultiplexedHopsCompress checks that a client that agreed on compression gets
// its messages compressed, and an Upstream that did its envelopes, whole ones.
func TestMultiplexedHopsCompress(t *testing.T) {
	l := newLobby(t, func(o *lobbyOptions) { o.Compression, o.window = true, 15 })
	msg := strings.Repeat("compressible ", 100)
	g := l.arrive(func(v *visit) {
		v.r.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate")
	})
	u := l.line()
	g.id = u.mux.WantOpen().Session
	g.Write(g.Encode(fin|rsv1|text, string(deflated(t, []byte(msg)))))
	f := u.Next()
	if want := `{"type":"message","session":"` + g.id + `","data":"` + msg + `"}`; f.First != fin|rsv1|text || string(inflated(t, f.Payload)) != want {
		t.Errorf("the Upstream got %v, want the envelope of the message compressed", f)
	}
	u.Write(u.Encode(fin|rsv1|text, string(deflated(t, []byte(`{"type":"message","session":"`+g.id+`","data":"`+msg+`"}`)))))
	if f = g.Next(); f.First != fin|rsv1|text || string(inflated(t, f.Payload)) != msg {
		t.Errorf("the client got %v, want the message compressed", f)
	}
}
