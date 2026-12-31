// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// Tests for docs/architecture/07-multi-protocol.md "Multiplexing" of what the
// sessions that share a connection are to their requests and their Node: their places
// in the share, their ends by the Node, and their records, while the connection is of
// no request.

// multiplexing has the sessions of a chat share their connections.
func multiplexing(c *chat) { c.multiplex = true }

// enter begins a session on the connection u.
func (c *chat) enter(u wspeer.Mux) (client *wspeer.Peer, id string, over <-chan struct{}) {
	c.t.Helper()
	client, over = c.arrive(newPipeWriter())
	return client, u.WantOpen().Session, over
}

// first is enter for the session that opens the connection, which comes with it.
func (c *chat) first() (u wspeer.Mux, client *wspeer.Peer, id string, over <-chan struct{}) {
	c.t.Helper()
	client, over = c.arrive(newPipeWriter())
	u = wspeer.Mux{Peer: wspeer.NewServer(c.t, <-c.upstreams)}
	return u, client, u.WantOpen().Session, over
}

// works has a message go each way in the session id of client on u, and returns once
// the Node is through with the writes.
func works(client *wspeer.Peer, u wspeer.Mux, id string) {
	u.Say(id, "from the Upstream")
	client.Want(wspeer.Fin|wspeer.Text, "from the Upstream")
	client.Send(wspeer.Fin|wspeer.Text, "from the client")
	u.WantText(id, "from the client")
	// The Node reads this only once the envelope before it went out, which a clock
	// that jumps would find too long.
	client.Send(wspeer.Fin|wspeer.Pong, "")
}

// close ends the connections that sessions shared, as the end of their snapshot does,
// and checks that the Node holds nothing any more.
func (c *chat) close(us ...wspeer.Mux) {
	c.t.Helper()
	c.served()
	closed := make(chan error, 1)
	go func() { closed <- c.server.Close() }()
	for _, u := range us {
		u.WantGoodbye(1001, "")
	}
	if err := <-closed; err != nil {
		c.t.Errorf("Close = %v", err)
	}
	if n := c.sessions.Load(); n != 0 {
		c.t.Errorf("the Endpoint has %d sessions, want none", n)
	}
	c.wantIdle()
}

// TestMultiplexedSessions checks two clients whose sessions share a connection: its
// handshake has nothing of the client that came first; each session holds one place in
// the share of the long-lived operations and the connection none; and each has a
// record of its own, which counts its own messages, once it is over.
func TestMultiplexedSessions(t *testing.T) {
	c := newChat(t, multiplexing)
	w := newPipeWriter()
	one, oneOver := c.arrive(w)
	u := wspeer.Mux{Peer: wspeer.NewServer(t, <-c.upstreams)}
	open := u.WantOpen()
	if open.Route != "r" || open.Consumer != nil || len(open.Claims) != 0 || open.Path != "/chat" || open.Subprotocol != nil {
		t.Errorf("the open envelope is %+v, want that of an unknown client of the Route r", open)
	}
	two, id, twoOver := c.enter(u)
	if id == open.Session {
		t.Errorf("two sessions have the id %s", id)
	}
	seen, conns := c.legs()
	if len(conns) != 1 {
		t.Fatalf("%d connections were opened, want one for both sessions", len(conns))
	}
	for _, name := range []string{"Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version"} {
		if v := seen[0].Get(name); v != "" {
			t.Errorf("the handshake of the connection has the client's %s %q", name, v)
		}
	}
	if n := c.units.LongLived(); n != 2 {
		t.Errorf("%d places in the share, want one for each session", n)
	}

	works(one, u, open.Session)
	works(two, u, id)
	c.clk.Advance(3 * time.Second)
	one.Bye(4001, "done")
	one.WantGoodbye(4001, "done")
	u.WantClosed(open.Session, 4001, "done")
	<-oneOver
	works(two, u, id)
	two.Bye(wspeer.NoStatus, "")
	two.WantGoodbye(wspeer.NoStatus, "")
	u.WantClosed(id, wspeer.NoStatus, "")
	<-twoOver
	c.close(u)

	recs := c.alog.Records()
	if len(recs) != 2 {
		t.Fatalf("%d sessions recorded, want 2", len(recs))
	}
	for i, want := range []struct {
		status   int
		messages int64
	}{{4001, 1}, {wspeer.NoStatus, 2}} {
		rec := recs[i]
		if rec.Protocol != protoWebSocket || rec.Status != want.status || rec.Code != "" || rec.MessagesIn != want.messages || rec.MessagesOut != want.messages ||
			rec.Duration != 3*time.Second || rec.Upstream != "chat" {
			t.Errorf("record %d = %+v, want a session of 3 s with chat that ended with %d after %d messages each way", i, rec, want.status, want.messages)
		}
	}
	lh, rh := c.plan.ListenerHandles(handlertest.ListenerName), c.plan.RouteHandles("r")
	if v := lh.Sessions[emit.ProtoWebSocket].Values(); !slices.Equal(v, []uint64{uint64(3 * time.Second), uint64(3 * time.Second)}) {
		t.Errorf("durations = %v of sessions, want two of 3 s", v)
	}
	if s := rh.Requests.Statuses(); !slices.Equal(s, []int{http.StatusSwitchingProtocols, http.StatusSwitchingProtocols}) {
		t.Errorf("requests = %v, want two 101", s)
	}
}

// TestMultiplexedEndedByTheNode is TestWebSocketEndedByTheNode for a session that
// shares its connection: the client gets what it gets in direct mode, the Upstream a
// close envelope that says why, and the connection outlives the session.
func TestMultiplexedEndedByTheNode(t *testing.T) {
	for _, tt := range nodeEnds() {
		t.Run(tt.name, func(t *testing.T) {
			c := newChat(t, multiplexing)
			u, client, id, over := c.first()
			client.Send(wspeer.Fin|wspeer.Text, "a")
			u.WantText(id, "a")
			client.Send(wspeer.Fin|wspeer.Pong, "")
			tt.end(c)
			client.WantGoodbye(tt.told, "")
			u.WantClosed(id, tt.status, tt.why)
			<-over
			c.wantRecord(tt.status, tt.code, 1, 0)
			c.close(u)
		})
	}
}

// TestMultiplexedFault checks a panic on a goroutine of a session that shares its
// connection, and on one of the connection. The first ends that session alone and is
// a fault of its request. The second ends the connection and each session on it, and
// is one entry in the log, with the stack that it came from.
func TestMultiplexedFault(t *testing.T) {
	t.Run("of a session", func(t *testing.T) {
		c := newChat(t, multiplexing)
		u, other, otherID, _ := c.first()
		w := newPipeWriter()
		conn := &opened{Conn: w.conn}
		w.conn = conn
		client, over := c.arrive(w)
		id := u.WantOpen().Session
		conn.faulty.Store(true)
		client.Send(wspeer.Fin|wspeer.Text, "a")
		client.WantGoodbye(1011, "")
		u.WantClosed(id, 1011, codeFault)
		<-over
		if !c.logs.has("request handling panic recovered") || !c.logs.has("(*opened).Read") {
			t.Error("the fault was not logged with the stack of the session's goroutine")
		}
		if codes := c.node.Responses.Codes(); !slices.Equal(codes, []string{codeFault}) {
			t.Errorf("codes counted = %v, want RZ-RT-025", codes)
		}
		works(other, u, otherID)
		other.Bye(1000, "")
		other.WantGoodbye(1000, "")
		u.WantClosed(otherID, 1000, "")
		c.close(u)
	})
	t.Run("of the connection", func(t *testing.T) {
		c := newChat(t, multiplexing)
		u, one, id, oneOver := c.first()
		two, _, twoOver := c.enter(u)
		_, conns := c.legs()
		conns[0].faulty.Store(true)
		u.Say(id, "a")
		for _, client := range []*wspeer.Peer{one, two} {
			client.WantGoodbye(1011, "")
		}
		u.WantGoodbye(1011, "")
		<-oneOver
		<-twoOver
		c.close()
		if !c.logs.has("shared WebSocket connection panic recovered") || !c.logs.has("(*opened).Read") {
			t.Error("the fault was not logged with the stack of the connection's goroutine")
		}
		recs := c.alog.Records()
		if len(recs) != 2 || recs[0].Status != 1011 || recs[0].Code != codeFault || recs[1].Status != 1011 || recs[1].Code != codeFault {
			t.Errorf("records = %+v, want two sessions that ended with 1011 and RZ-RT-025", recs)
		}
	})
}

// TestMultiplexedLeavesNothing checks that a thousand sessions, fifty at a time on
// one connection and ended in every way there is, leave the Node with the goroutines
// and the memory it had before.
func TestMultiplexedLeavesNothing(t *testing.T) {
	const batches, atOnce = 20, 50
	// perSession has room for the records of the test's own telemetry and for its
	// pipes, whose deadlines still run, but not for the smallest buffer of a hop
	// beside them.
	const perSession = 4 << 10
	c := newChat(t, multiplexing)
	ways := []func(client *wspeer.Peer, u wspeer.Mux, id string){
		func(client *wspeer.Peer, u wspeer.Mux, id string) {
			client.Bye(1000, "")
			client.WantGoodbye(1000, "")
			u.WantClosed(id, 1000, "")
		},
		func(client *wspeer.Peer, u wspeer.Mux, id string) {
			u.HangUp(id, 1000, "")
			client.WantGoodbye(1000, "")
		},
		func(client *wspeer.Peer, u wspeer.Mux, id string) {
			client.Leave()
			u.WantClosed(id, 1006, "")
		},
	}
	// The peers of a batch are let go of at the end of its subtest, and the last few
	// sessions of each learn that the connection is lost.
	batch := func(t *testing.T) {
		outer := c.t
		c.t = t
		defer func() { c.t = outer }()
		u, first, id, _ := c.first()
		clients, ids := []*wspeer.Peer{first}, []string{id}
		for range atOnce - 1 {
			client, id, _ := c.enter(u)
			clients, ids = append(clients, client), append(ids, id)
		}
		const lost = 5
		for i, client := range clients {
			works(client, u, ids[i])
			if i < atOnce-lost {
				ways[i%len(ways)](client, u, ids[i])
			}
		}
		u.Leave()
		for _, client := range clients[atOnce-lost:] {
			client.WantGoodbye(1011, "")
		}
	}
	settled := func() (goroutines int, bytes int64) {
		c.served()
		c.mu.Lock()
		c.seen, c.conns = nil, nil
		c.mu.Unlock()
		return runtime.NumGoroutine(), heap()
	}
	t.Run("before", batch)
	goroutines, bytes := settled()
	for range batches {
		t.Run("batch", batch)
	}
	waitUntil(t, "the end of every goroutine", func() bool { return runtime.NumGoroutine() <= goroutines })
	if _, after := settled(); after-bytes > batches*atOnce*perSession {
		t.Errorf("the heap went from %d to %d bytes over %d sessions", bytes, after, batches*atOnce)
	}
	if n := len(c.alog.Records()); n != (batches+1)*atOnce {
		t.Errorf("%d sessions recorded, want %d", n, (batches+1)*atOnce)
	}
	c.close()
}
