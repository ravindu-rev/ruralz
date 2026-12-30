// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"encoding/json"
	"errors"
	"net"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// notEnvelope is the reason of the close frame for an Upstream that sends what is no
// envelope, followed by what is wrong with it.
const notEnvelope = "not an envelope of ruralz.mux.v1"

// TestSharedConnectionFails checks what ends a shared connection, and with it every
// session on it: each client gets 1011, recorded with RZ-UP-009, and none moves to
// another connection; the Upstream learns what it did wrong; and the next session
// opens a connection of its own (docs/architecture/07-multi-protocol.md
// "Multiplexing").
func TestSharedConnectionFails(t *testing.T) {
	const least = 32 * kib
	limit := 224 * kib
	broken := func(why string) Close { return Close{Code: CodeProtocol, Reason: why} }
	for _, tt := range []struct {
		name string
		// post is what the Upstream sends, unless do says what happens.
		post string
		do   func(l *lobby, u line, g *guest)
		// upstream is the close frame that it gets, nothing for one that is gone.
		upstream Close
	}{
		{name: "the Upstream vanishes", do: func(_ *lobby, u line, _ *guest) { u.Leave() }},
		{
			name: "the Upstream closes the connection", do: func(_ *lobby, u line, _ *guest) { u.bye(CodeGoingAway, "restart") },
			upstream: Close{Code: CodeGoingAway, Reason: "restart"},
		},
		{
			name: "the Upstream takes nothing in time",
			do: func(l *lobby, u line, g *guest) {
				l.waitEnvelopes(0, 0)
				g.Send(fin|text, "a")
				l.waitWrite(l.conn().conn)
				l.clk.Advance(30 * time.Second)
				u.wantText(g, "a")
			},
			upstream: Close{Code: CodeGoingAway},
		},
		{
			name: "a frame that is none", do: func(_ *lobby, u line, _ *guest) { u.Write([]byte{fin | 0x20 | text, 0}) },
			upstream: broken(""),
		},
		{
			name: "a text that is none", do: func(_ *lobby, u line, _ *guest) { u.Send(fin|text, `{"type":"mess`+"\xff") },
			upstream: Close{Code: CodeInvalidData},
		},
		{
			name: "a binary frame",
			do: func(_ *lobby, u line, g *guest) {
				u.Send(fin|binry, message(g.id, "a", false))
			},
			upstream: broken("an envelope in a binary frame"),
		},
		{name: "a session that the Upstream opens", post: `{"type":"open","session":"a"}`, upstream: broken("only the gateway opens sessions")},
		{
			name: "a session that the Upstream opens as the Node does", post: `{"type":"open","session":"a","route":"b","consumer":null,"claims":{},"path":"/"}`,
			upstream: broken(notEnvelope),
		},
		{name: "no JSON", post: "hello", upstream: broken(notEnvelope)},
		{name: "duplicate members", post: `{"type":"message","session":"a","data":"b","data":"c"}`, upstream: broken(notEnvelope)},
		{name: "a member twice under two spellings", post: `{"type":"message","session":"a","data":"b","d\u0061ta":"c"}`, upstream: broken(notEnvelope)},
		{name: "a type nobody knows", post: `{"type":"ping","session":"a"}`, upstream: broken(notEnvelope + ": an unknown type")},
		{name: "no session", post: `{"type":"message","data":"a"}`, upstream: broken(notEnvelope + ": a member is missing")},
		{name: "a member too many", post: `{"type":"message","session":"a","data":"b","extra":1}`, upstream: broken(notEnvelope + ": a member that its type does not have")},
		{name: "a member of another kind", post: `{"type":"message","session":"a","data":1}`, upstream: broken(notEnvelope + ": a member with a value of another kind")},
		{name: "invalid base64", post: `{"type":"message","session":"a","data":"AP/","binary":true}`, upstream: broken(notEnvelope + ": binary data that is not base64")},
		{
			name: "invalid base64 for a session there is",
			do: func(_ *lobby, u line, g *guest) {
				u.mux.Post(`{"type":"message","session":"` + g.id + `","data":"AP/!","binary":true}`)
			},
			upstream: broken(notEnvelope + ": binary data that is not base64"),
		},
		{
			name: "invalid base64 for a session that has no room for it",
			do: func(_ *lobby, u line, g *guest) {
				u.mux.Post(`{"type":"message","session":"` + g.id + `","data":"` + strings.Repeat("A", 48*kib) + `!!!!","binary":true}`)
			},
			upstream: broken(notEnvelope + ": binary data that is not base64"),
		},
		{
			name: "an envelope over the read limit without a session",
			do: func(_ *lobby, u line, _ *guest) {
				u.mux.Post(`{"type":"message","data":"` + strings.Repeat("a", limit) + `"}`)
			},
			upstream: broken(notEnvelope + ": a member is missing"),
		},
		{
			name: "an envelope over the read limit with two sessions",
			do: func(_ *lobby, u line, g *guest) {
				u.mux.Post(`{"type":"message","session":"` + g.id + `","data":"` + strings.Repeat("a", limit) + `","session":"b"}`)
			},
			upstream: broken(notEnvelope),
		},
		{
			name: "an envelope over the read limit that is no message",
			do: func(_ *lobby, u line, g *guest) {
				u.mux.Post(`{"type":"close","session":"` + g.id + `","code":1000,` + strings.Repeat(" ", limit) + `"reason":""}`)
			},
			upstream: broken(notEnvelope + ": over the read limit, and no message of a session"),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLobby(t, capped(least))
			u, g := l.first()
			other := l.enter(u)
			if tt.do != nil {
				tt.do(l, u, g)
			} else {
				u.mux.Post(tt.post)
			}
			for _, g := range []*guest{g, other} {
				g.wantGoodbye(Close{Code: CodeInternal})
				g.wantOver(CodeInternal, codeUpstream)
			}
			u.wantGoodbye(tt.upstream)
			l.waitConns(0)
			u, g = l.first()
			u.wantWorks(g)
			if n := l.dials.Load(); n != 2 {
				t.Errorf("%d connections were opened, want 2", n)
			}
		})
	}
}

// TestLostConnectionDeliversWhatCame checks that the messages that came for a client
// before the connection was lost still get to it, before it learns of that.
func TestLostConnectionDeliversWhatCame(t *testing.T) {
	l := newLobby(t)
	u, g := l.first()
	for _, msg := range []string{"one", "two", "three"} {
		u.say(g, msg)
	}
	u.Leave()
	l.waitConns(0)
	for _, msg := range []string{"one", "two", "three"} {
		g.Want(fin|text, msg)
	}
	g.wantGoodbye(Close{Code: CodeInternal})
	g.wantOver(CodeInternal, codeUpstream)
	if g.out != 3 {
		t.Errorf("%d messages went to the client, want 3", g.out)
	}
}

// TestSharedConnectionLostWithManySessions checks a connection that is lost with a
// hundred sessions on it, in every state that there is: each client learns of it, none
// moves to another connection, and nothing stays behind.
func TestSharedConnectionLostWithManySessions(t *testing.T) {
	l := newLobby(t)
	u, g := l.first()
	guests := []*guest{g}
	for len(guests) < 95 {
		guests = append(guests, l.enter(u))
	}
	// Messages wait for ten of the clients.
	waiting := guests[:10]
	for _, g := range waiting {
		u.say(g, "one")
		u.say(g, "two")
	}
	l.waitHeard(u)
	// The Upstream takes nothing any more: messages of ten others wait for it, and so
	// do the open envelopes of five new sessions.
	l.waitEnvelopes(0, 0)
	for i, g := range guests[10:20] {
		g.Send(fin|text, "lost")
		l.waitEnvelopes(i+1, i)
	}
	for i := range 5 {
		guests = append(guests, l.arrive())
		l.waitEnvelopes(11+i, 10+i)
	}
	u.Leave()
	for i, g := range guests {
		if i < len(waiting) {
			g.Want(fin|text, "one")
			g.Want(fin|text, "two")
		}
		g.wantGoodbye(Close{Code: CodeInternal})
		g.wantOver(CodeInternal, codeUpstream)
	}
	l.waitConns(0)
	if n, m, k := l.dials.Load(), l.budget.Used(), l.wire.Used(); n != 1 || m != 0 || k != 0 {
		t.Errorf("%d connections were opened, and %d and %d bytes stay reserved, want 1, 0 and 0", n, m, k)
	}
}

// TestEnvelopeForNobody checks that the envelopes for a session that is over, or that
// never was, go nowhere and cost nobody anything: they were on their way when it ended.
func TestEnvelopeForNobody(t *testing.T) {
	const least = 32 * kib
	l := newLobby(t, capped(least))
	u, g := l.first()
	gone := l.enter(u)
	gone.leave(u)
	long := strings.Repeat("a", 224*kib)
	for _, id := range []string{gone.id, sessionID, "", "no ULID"} {
		u.mux.Post(message(id, "late", false))
		u.mux.Post(`{"type":"message","session":"` + id + `","data":"AP/+","binary":true}`)
		u.mux.Post(message(id, long[:least+1], false))
		u.mux.Post(message(id, long, false))
		u.mux.Post(message(id, long, true))
		u.mux.Post(`{"type":"close","session":"` + id + `","code":1000}`)
	}
	u.wantWorks(g)
	if n := l.budget.Used(); n != stream.Reservation {
		t.Errorf("%d bytes are reserved for one session", n)
	}
}

// TestSharedConnectionEndsWhenIdle checks that a connection stays while there is a
// session on it, and for a while longer, in which another one takes its place there.
func TestSharedConnectionEndsWhenIdle(t *testing.T) {
	l := newLobby(t)
	u, a := l.first()
	b := l.enter(u)
	a.leave(u)
	l.pass(2 * IdleTimeout)
	u.wantWorks(b)
	b.leave(u)
	l.pass(IdleTimeout - 1)
	c := l.enter(u)
	l.pass(IdleTimeout)
	u.wantWorks(c)
	c.leave(u)
	l.pass(IdleTimeout - 1)
	if n := l.dials.Load(); n != 1 {
		t.Errorf("%d connections were opened, want one", n)
	}
	l.pass(1)
	u.wantGoodbye(Close{Code: CodeNormal})
	l.waitConns(0)
	u, d := l.first()
	u.wantWorks(d)
}

// TestReaderWaitsForNoPong checks an Upstream that sends a ping and takes nothing: the
// messages behind the ping get to their clients all the same.
func TestReaderWaitsForNoPong(t *testing.T) {
	l := newLobby(t)
	u, g := l.first()
	l.waitEnvelopes(0, 0)
	u.Send(fin|ping, "one")
	l.waitWrite(l.conn().conn)
	u.say(g, "behind it")
	g.Want(fin|text, "behind it")
	u.Send(fin|ping, "two")
	u.say(g, "behind both")
	g.Want(fin|text, "behind both")
	u.Want(fin|pong, "one")
	u.Want(fin|pong, "two")
}

// TestSharedConnectionFault checks a fault of the connection itself, which is of no
// one request: each session ends with an internal error, the Node logs what happened,
// and the next session opens another connection.
func TestSharedConnectionFault(t *testing.T) {
	var conns atomic.Int32
	l := newLobby(t, func(o *lobbyOptions) {
		o.upstream = func(c net.Conn) net.Conn {
			if conns.Add(1) == 1 {
				return faulty{c}
			}
			return c
		}
	})
	u, g := l.first()
	other := l.enter(u)
	u.say(g, "a")
	for _, g := range []*guest{g, other} {
		g.wantGoodbye(Close{Code: CodeInternal})
		g.wantOver(CodeInternal, codeFault)
	}
	u.wantGoodbye(Close{Code: CodeInternal})
	l.waitConns(0)
	for _, want := range []string{"shared WebSocket connection panic recovered", "upstream=chat", "panic_type=string", "faulty"} {
		if !strings.Contains(l.log.String(), want) {
			t.Errorf("the Node logged %q, which lacks %q", l.log.String(), want)
		}
	}
	u, g = l.first()
	u.wantWorks(g)
}

// everyEscaped returns s as a JSON string in which every character is an escape
// sequence, or two.
func everyEscaped(s string) string {
	const digits = "0123456789abcdef"
	units := utf16.Encode([]rune(s))
	b := make([]byte, 0, 6*len(units)+2)
	b = append(b, '"')
	for _, u := range units {
		b = append(b, '\\', 'u', digits[u>>12], digits[u>>8&15], digits[u>>4&15], digits[u&15])
	}
	return string(append(b, '"'))
}

// TestTextsAtTheCap checks that a text as long as limits.maxChunkBytes allows arrives
// whole in both directions, whatever characters it is made of and however the Upstream
// writes them, that its envelope is no longer than
// docs/architecture/07-multi-protocol.md "Envelope format" says, and that another
// session goes on.
func TestTextsAtTheCap(t *testing.T) {
	const (
		most = 1 << 20
		// bound is the longest envelope for that cap: six times as long, and 32 KiB.
		bound = 6176 * kib
		// moving is what is reserved while the text of one goes into the array for that
		// length: it, and the longest one that doubles from 4 KiB below it.
		moving = bound + 4096*kib
	)
	for _, tt := range []struct{ name, char string }{
		{"control characters", "\x01"},
		{"characters of three bytes", "\u4e2d"},
		{"characters of four bytes", "\U0001f600"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLobby(t)
			u, g := l.first()
			other := l.enter(u)
			msg := strings.Repeat(tt.char, most/len(tt.char))
			g.Feed(g.Encode(fin|text, msg))
			_, b, _ := u.Message()
			var e wspeer.Envelope
			if err := json.Unmarshal(b, &e); err != nil || e.Session != g.id || e.Data != msg {
				t.Fatalf("the Upstream got %d bytes of text, want %d, %v", len(e.Data), len(msg), err)
			}
			if len(b) > bound {
				t.Errorf("the envelope has %d bytes, more than the %d of the longest one", len(b), bound)
			}
			u.Feed(u.Encode(fin|text, `{"type":"message","session":"`+g.id+`","data":`+everyEscaped(msg)+`}`))
			if op, b, _ := g.Message(); op != text || string(b) != msg {
				t.Errorf("the client got a message of type %d with %d bytes, want the text", op, len(b))
			}
			u.wantWorks(other)
			if got := l.wire.peak(); got > moving {
				t.Errorf("%d KiB were reserved for the envelopes, more than the longest one takes", got/kib)
			}
		})
	}
}

// TestHalfOfACharacter checks a text that the Upstream cut between the two UTF-16 units
// of a character: its client gets U+FFFD for the half, as from a browser that sends such
// a text, and no session ends (docs/architecture/07-multi-protocol.md "Envelope
// format").
func TestHalfOfACharacter(t *testing.T) {
	l := newLobby(t)
	u, g := l.first()
	other := l.enter(u)
	u.mux.Post(`{"type":"message","session":"` + g.id + `","data":"Ann \ud83d"}`)
	g.Want(fin|text, "Ann \ufffd")
	u.wantWorks(g)
	u.wantWorks(other)
}

// TestEnvelopeOverTheLimit checks an envelope that is longer than any may be: the
// session that it names ends as with any other message that is too large, behind the
// messages that came before, wherever its name stands and however the envelope
// arrives; the others go on; and what is reserved is never more than the longest
// envelope takes, the array included that its text outgrows last.
func TestEnvelopeOverTheLimit(t *testing.T) {
	const (
		most   = 32 * kib
		bound  = 224 * kib
		moving = bound + 128*kib
	)
	for _, last := range []bool{false, true} {
		for name, size := range map[string]int{"in one frame": 1 << 20, "in many": 1000} {
			where := "session first, "
			if last {
				where = "session behind the data, "
			}
			t.Run(where+name, func(t *testing.T) {
				l := newLobby(t, capped(most))
				u, g := l.first()
				other := l.enter(u)
				u.say(g, "before")
				u.Feed(inPieces(message(g.id, strings.Repeat("a", bound), last), size))
				g.Want(fin|text, "before")
				g.wantGoodbye(Close{Code: CodeTooLarge})
				u.wantBye(g, Close{Code: CodeTooLarge, Reason: "RZ-RT-013"})
				g.wantOver(CodeTooLarge, "RZ-RT-013")
				u.wantWorks(other)
				if got := l.wire.peak(); got > moving {
					t.Errorf("%d KiB were reserved, more than the longest envelope takes", got/kib)
				}
			})
		}
	}
}

// TestLetsGoBeforeBytesGoBack checks that nothing refers to the envelopes of a session
// any more by the time that their bytes go back to the budget, while its connection
// goes on: those of a session that ended while they waited, and one that went out.
func TestLetsGoBeforeBytesGoBack(t *testing.T) {
	claims := func(v *visit) {
		v.x.Ident = &filter.Identity{Claims: jsonTree{map[string]any{"groups": strings.Repeat("g", 100*kib)}}}
	}
	for name, sent := range map[string]bool{"an envelope that went out": true, "one that never did": false} {
		t.Run(name, func(t *testing.T) {
			l := newLobby(t, func(o *lobbyOptions) { o.Claims = []string{"groups"} })
			first := l.arrive()
			u := l.line()
			l.waitEnvelopes(1, 0)
			g := l.arrive(claims)
			l.waitEnvelopes(2, 1)
			c := l.conn()
			c.mu.Lock()
			p, _ := c.queue.Front().Value.(*seat)
			open := weak.Make(&p.open[0])
			c.mu.Unlock()
			var releases atomic.Int32
			l.budget.released = func() {
				releases.Add(1)
				if runtime.GC(); open.Value() != nil {
					t.Error("bytes go back to the budget while something refers to the envelope")
				}
			}
			if held := l.budget.Used(); held < stream.Reservation+100*kib {
				t.Errorf("%d KiB are reserved for two sessions and an envelope of 100", held/kib)
			}
			if sent {
				first.id, g.id = u.mux.WantOpen().Session, u.mux.WantOpen().Session
				waitFor(t, "return of the bytes", func() bool { return l.budget.Used() == 2*stream.Reservation })
				u.wantWorks(g)
			} else {
				g.bye(CodeNormal, "")
				g.wantGoodbye(Close{Code: CodeNormal})
				g.wantOver(CodeNormal, "")
				first.id = u.mux.WantOpen().Session
			}
			if releases.Load() == 0 {
				t.Error("no bytes went back")
			}
			u.wantWorks(first)
		})
	}
}

// TestMessageOutlivesItsSession checks a session that ends while its message is on its
// way to an Upstream that takes nothing: the message goes out whole, its bytes stay
// reserved for as long as that takes, and the end of the session comes behind it.
func TestMessageOutlivesItsSession(t *testing.T) {
	l := newLobby(t)
	u, other := l.first()
	g := l.enter(u)
	l.waitEnvelopes(0, 0)
	msg := strings.Repeat("a", 100*kib)
	g.Send(fin|text, msg)
	l.waitEnvelopes(1, 0)
	g.end("RZ-RT-014")
	g.cancel(errors.New("the grace period is over"))
	g.wantOver(CodeLost, "RZ-RT-014")
	if got := l.budget.Used(); got < stream.Reservation+100*kib {
		t.Errorf("%d KiB are reserved while a message of 100 is on its way", got/kib)
	}
	u.wantText(g, msg)
	u.wantBye(g, Close{Code: CodeLost, Reason: "RZ-RT-014"})
	u.wantWorks(other)
	if got := l.budget.Used(); got != stream.Reservation {
		t.Errorf("%d KiB are reserved for the session that is left", got/kib)
	}
}

// TestMultiplexingLeavesNothing checks that the goroutines and the memory of the
// sessions of many clients and of their connections are back to where they began once
// both are over.
func TestMultiplexingLeavesNothing(t *testing.T) {
	round := func() {
		t.Run("round", func(t *testing.T) {
			l := newLobby(t)
			u, g := l.first()
			guests := []*guest{g}
			for range 30 {
				guests = append(guests, l.enter(u))
			}
			for _, g := range guests {
				u.wantWorks(g)
				g.leave(u)
			}
			l.pass(IdleTimeout)
			u.wantGoodbye(Close{Code: CodeNormal})
			l.waitConns(0)
		})
	}
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	round()
	goroutines, held := runtime.NumGoroutine(), heap()
	for range 10 {
		round()
	}
	waitFor(t, "end of the goroutines", func() bool { return runtime.NumGoroutine() <= goroutines })
	if now := heap(); now > held+1<<20 {
		t.Errorf("the heap grew from %d to %d KiB over 310 sessions", held/kib, now/kib)
	}
}
