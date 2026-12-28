// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// caller is a leg that asked for a place, and what it got once it has.
type caller struct {
	place io.ReadCloser
	dial  snapshot.SharedDial
	err   error
	// back is set once the leg has its answer.
	back bool
}

// counter is a share in the bubble of a test that plays its legs.
type counter struct {
	t *testing.T
	*share
	wire *ledger
}

// newCounter returns a share without a connection. The test closes it.
func newCounter(t *testing.T) *counter {
	e := NewEngine(clocktest.New(epoch()))
	return &counter{t: t, wire: newLedger(1 << 20), share: e.newShare(map[string]Settings{"chat": pipeSettings()}, 32*kib, slog.New(slog.DiscardHandler))}
}

// ask has a leg ask for a place on the connection to ep, and returns it once every
// leg has its answer or waits for one.
func (c *counter) ask(ctx context.Context, ep *desk) *caller {
	got := &caller{}
	v := &visit{l: &lobby{t: c.t, wire: c.wire, o: lobbyOptions{maxChunk: c.maxMessage}}}
	go func() {
		got.place, got.dial, got.err = joiner{share: c.share, call: v}.Join(ctx, "chat", ep)
		got.back = true
	}()
	synctest.Wait()
	return got
}

// open has the leg that dials open the connection, and returns the Upstream's end of
// it once every leg has its answer or waits for one.
func (c *counter) open(got *caller, change func(net.Conn) snapshot.Switched) line {
	c.t.Helper()
	if _, err := got.dial.Outbound(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
	near, far := net.Pipe()
	u := newLine(c.t, far)
	got.place, got.err = got.dial.Open(c.t.Context(), change(near))
	synctest.Wait()
	return u
}

// plain is the connection that a leg opens over a pipe.
func plain(c net.Conn) snapshot.Switched { return &pipeSwitch{Conn: c} }

// finish ends the share, whose connections have the Upstream's ends u, and checks that
// it holds nothing any more.
func (c *counter) finish(lines ...line) {
	c.t.Helper()
	over := make(chan struct{})
	go func() {
		defer close(over)
		_ = c.Close()
	}()
	for _, u := range lines {
		u.wantGoodbye(Close{Code: CodeGoingAway})
	}
	<-over
	if n := c.wire.Used(); n != 0 || len(c.links) != 0 {
		c.t.Errorf("%d bytes and %d links are left once the share is over", n, len(c.links))
	}
}

// TestSessionsWaitForOneDial checks that the first session on an Endpoint opens the
// connection, that those that come meanwhile wait for the same one, and that a later
// one finds it.
func TestSessionsWaitForOneDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ep := newCounter(t), &desk{}
		first := c.ask(t.Context(), ep)
		if first.dial == nil || first.place != nil || first.err != nil {
			t.Fatalf("the first leg got %+v, want the dial", first)
		}
		legs := []*caller{first}
		for range 3 {
			legs = append(legs, c.ask(t.Context(), ep))
		}
		for i, leg := range legs[1:] {
			if leg.back {
				t.Fatalf("leg %d got %+v while the first one dials", i+1, leg)
			}
		}
		u := c.open(first, plain)
		legs = append(legs, c.ask(t.Context(), ep))
		seated, _ := first.place.(*seat)
		for i, leg := range legs {
			if p, ok := leg.place.(*seat); !ok || p.c != seated.c || leg.err != nil || i > 0 && leg.dial != nil {
				t.Errorf("leg %d got %+v, want a place on the one connection", i, leg)
			}
		}
		if n := ep.sessions.Load(); n != 5 {
			t.Errorf("the Endpoint has %d sessions, want 5", n)
		}
		for _, leg := range legs {
			_ = leg.place.Close()
			_ = leg.place.Close()
		}
		if n := ep.sessions.Load(); n != 0 {
			t.Errorf("the Endpoint has %d sessions once all of them left", n)
		}
		c.finish(u)
	})
}

// TestEndpointsHaveConnectionsOfTheirOwn checks that sessions share a connection on
// their Endpoint alone.
func TestEndpointsHaveConnectionsOfTheirOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newCounter(t)
		a, b := c.ask(t.Context(), &desk{}), c.ask(t.Context(), &desk{})
		if a.dial == nil || b.dial == nil {
			t.Fatalf("the legs to two Endpoints got %+v and %+v, want a dial each", a, b)
		}
		u, v := c.open(a, plain), c.open(b, plain)
		_ = a.place.Close()
		_ = b.place.Close()
		c.finish(u, v)
	})
}

// TestDialThatFails checks a dial that ends without a connection: whoever waited for it
// gets the reason, and the next leg dials again.
func TestDialThatFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ep := newCounter(t), &desk{}
		first, second := c.ask(t.Context(), ep), c.ask(t.Context(), ep)
		third := c.ask(t.Context(), ep)
		refused := errors.New("refused")
		first.dial.Fail(refused)
		synctest.Wait()
		for i, leg := range []*caller{second, third} {
			if !leg.back || !errors.Is(leg.err, refused) || leg.dial != nil || leg.place != nil {
				t.Errorf("leg %d that waited got %+v, want the reason", i, leg)
			}
		}
		next := c.ask(t.Context(), ep)
		if next.dial == nil {
			t.Fatalf("the next leg got %+v, want a dial", next)
		}
		// One that has its input when it fails gives that back.
		if _, err := next.dial.Outbound(t.Context()); err != nil {
			t.Fatal(err)
		}
		next.dial.Fail(refused)
		c.finish()
	})
}

// TestDialGivenUp checks a leg that gives its dial up for a reason of its own: one of
// those that wait dials in its place, and the others go on waiting.
func TestDialGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ep := newCounter(t), &desk{}
		first := c.ask(t.Context(), ep)
		legs := []*caller{c.ask(t.Context(), ep), c.ask(t.Context(), ep), c.ask(t.Context(), ep)}
		first.dial.Fail(nil)
		synctest.Wait()
		var dials *caller
		for _, leg := range legs {
			switch {
			case leg.back && leg.dial != nil && dials == nil:
				dials = leg
			case leg.back:
				t.Errorf("a leg got %+v, want one of them to dial and the others to wait", leg)
			}
		}
		if dials == nil {
			t.Fatal("nobody dials in the place of the leg that gave up")
		}
		u := c.open(dials, plain)
		for _, leg := range legs {
			if leg.place == nil || leg.err != nil {
				t.Fatalf("a leg got %+v, want a place on the connection", leg)
			}
			_ = leg.place.Close()
		}
		c.finish(u)
	})
}

// TestWaiterGoesAway checks a leg whose client leaves, or whose deadline comes, while
// it waits for the dial of another one: it waits no longer, and nobody else notices.
func TestWaiterGoesAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ep := newCounter(t), &desk{}
		first := c.ask(t.Context(), ep)
		ctx, cancel := context.WithCancelCause(t.Context())
		second, third := c.ask(ctx, ep), c.ask(t.Context(), ep)
		gone := errors.New("the client is gone")
		cancel(gone)
		synctest.Wait()
		if !second.back || !errors.Is(second.err, gone) || third.back {
			t.Errorf("the leg that went away got %+v, and the one that waits %+v", second, third)
		}
		u := c.open(first, plain)
		if third.place == nil {
			t.Fatalf("the leg that waited got %+v, want a place", third)
		}
		_ = first.place.Close()
		_ = third.place.Close()
		c.finish(u)
	})
}

// broken is a connection whose use panics.
type broken struct{ *pipeSwitch }

// Window implements snapshot.Switched.
func (broken) Window() int { panic("boom") }

// TestFaultOfADial checks a fault as the connection becomes a shared one: it goes on to
// the leg that dialed, the connection does not stay open, and one of those that wait
// dials in its place.
func TestFaultOfADial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ep := newCounter(t), &desk{}
		first, second := c.ask(t.Context(), ep), c.ask(t.Context(), ep)
		var sw *pipeSwitch
		func() {
			defer func() {
				if v := recover(); v != "boom" {
					t.Errorf("the dial panics with %v, want its fault", v)
				}
			}()
			c.open(first, func(conn net.Conn) snapshot.Switched {
				sw = &pipeSwitch{Conn: conn}
				return broken{sw}
			})
		}()
		synctest.Wait()
		if n := sw.closes.Load(); n != 1 {
			t.Errorf("the connection was closed %d times, want once", n)
		}
		if second.dial == nil {
			t.Fatalf("the leg that waited got %+v, want the dial", second)
		}
		u := c.open(second, plain)
		_ = second.place.Close()
		c.finish(u)
	})
}

// TestConnectionThatEndsIsReplaced checks that a session does not sit down on a
// connection that ends: it opens the next one, which the end of the first leaves alone.
func TestConnectionThatEndsIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, ep := newCounter(t), &desk{}
		first := c.ask(t.Context(), ep)
		u := c.open(first, plain)
		_ = first.place.Close()
		old := c.links[ep]
		// The connection is about to end, and nobody forgot it yet.
		old.conn.mu.Lock()
		old.conn.closed = true
		old.conn.mu.Unlock()
		second := c.ask(t.Context(), ep)
		if second.dial == nil {
			t.Fatalf("the leg got %+v, want a dial", second)
		}
		v := c.open(second, plain)
		c.forget(ep, old)
		third := c.ask(t.Context(), ep)
		if third.place == nil {
			t.Fatalf("the leg behind it got %+v, want a place on the second connection", third)
		}
		_ = second.place.Close()
		_ = third.place.Close()
		c.finish(u, v)
	})
}

// TestServerCloses checks the end of the connections of a Route once its snapshot is
// over: an Upstream gets what still waits for it and the close frame behind that, and
// one that takes nothing holds the Node, which may drain, for a second at most.
func TestServerCloses(t *testing.T) {
	for name, takes := range map[string]bool{"an Upstream that takes what comes": true, "one that takes nothing": false} {
		t.Run(name, func(t *testing.T) {
			l := newLobby(t)
			u, g := l.first()
			l.waitEnvelopes(0, 0)
			g.bye(4001, "")
			g.wantGoodbye(Close{Code: 4001})
			g.wantOver(4001, "")
			over := make(chan struct{})
			go func() {
				defer close(over)
				if err := l.server.Close(); err != nil {
					t.Errorf("Close = %v", err)
				}
			}()
			ctx, cancel := context.WithTimeout(t.Context(), watchdog)
			defer cancel()
			if err := l.clk.BlockUntilDue(ctx, epoch().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if takes {
				u.wantBye(g, Close{Code: 4001})
				u.wantGoodbye(Close{Code: CodeGoingAway})
			} else {
				l.clk.Advance(time.Second)
			}
			await(t, over, "end of the Server")
			u.WantEnd()
		})
	}
}

// TestRevisionsHaveConnectionsOfTheirOwn checks two snapshots that serve a Route at
// once: the sessions of each share a connection of their own to the Endpoint, and the
// end of the older one leaves the other alone.
func TestRevisionsHaveConnectionsOfTheirOwn(t *testing.T) {
	older, newer := newLobby(t), newLobby(t)
	newer.ep = older.ep
	u, a := older.first()
	v, b := newer.first()
	if n := older.ep.sessions.Load(); n != 2 {
		t.Errorf("the Endpoint has %d sessions, want 2", n)
	}
	a.away <- "RZ-RT-014"
	u.wantBye(a, Close{Code: CodeGoingAway, Reason: "RZ-RT-014"})
	a.wantGoodbye(Close{Code: CodeGoingAway})
	a.wantOver(CodeGoingAway, "")
	over := make(chan struct{})
	go func() {
		defer close(over)
		_ = older.server.Close()
	}()
	u.wantGoodbye(Close{Code: CodeGoingAway})
	await(t, over, "end of the older snapshot")
	v.wantWorks(b)
	c := newer.enter(v)
	v.wantWorks(c)
	c.leave(v)
	b.leave(v)
}

// TestHeldBytesOfAnIdleConnection checks that a connection holds one increment of the
// buffer budget of its own, from its dial until its end.
func TestHeldBytesOfAnIdleConnection(t *testing.T) {
	l := newLobby(t)
	u, g := l.first()
	if n := l.wire.Used(); n != stream.Reservation {
		t.Errorf("%d bytes are reserved for the connection, want one increment", n)
	}
	g.leave(u)
	if n, m := l.wire.Used(), l.budget.Used(); n != stream.Reservation || m != 0 {
		t.Errorf("%d bytes are reserved for the connection and %d for sessions, want one increment and none", n, m)
	}
	l.pass(IdleTimeout)
	u.wantGoodbye(Close{Code: CodeNormal})
	l.waitConns(0)
	if n := l.wire.Used(); n != 0 {
		t.Errorf("%d bytes are reserved once the connection is over", n)
	}
}
