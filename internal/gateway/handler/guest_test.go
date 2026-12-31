// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"maps"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// The clients and the Upstreams of WebSocket sessions on a Node that serves a Bundle
// (served), played by the test over pipes, which hold nothing.

// inText is the first byte of a message in one frame of text.
const inText = wspeer.Fin | wspeer.Text

// resting returns what checks that the Node holds no more than now, once it is through
// with every request.
func (n *served) resting() (check func()) {
	n.t.Helper()
	units, places, bytes, timers := n.units.InUse(), n.units.LongLived(), n.budget.Used(), n.clk.Pending()
	return func() {
		n.t.Helper()
		if n.t.Failed() {
			return
		}
		waitUntil(n.t, "the end of every request", func() bool { return n.units.InUse() == units && pins(n.active) == 0 })
		if p, b := n.units.LongLived(), n.budget.Used(); p != places || b != bytes {
			n.t.Errorf("the Node holds %d places in the share and %d bytes, want the %d and %d from before", p, b, places, bytes)
		}
		// What the Node does all the time sets its timers anew a moment after they fired.
		waitUntil(n.t, "the timers from before alone", func() bool { return n.clk.Pending() == timers })
	}
}

// tally is the client's end of a connection, which counts what passes.
type tally struct {
	net.Conn
	in, out atomic.Int64
}

// Read implements net.Conn.
func (w *tally) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	w.out.Add(int64(n))
	return n, err
}

// Write implements net.Conn.
func (w *tally) Write(p []byte) (int, error) {
	n, err := w.Conn.Write(p)
	w.in.Add(int64(n))
	return n, err
}

// guest is the client of a session, whose part the test plays.
type guest struct {
	*wspeer.Peer
	n *served
	// w has the answer to its handshake, and over is closed once the Node is through with
	// the session.
	w    *pipeWriter
	over <-chan struct{}
	wire *tally
	// told and heard count its messages, and those of the Node.
	told, heard int64
}

// join has a client ask for a session on target with the subprotocols that it offers, ""
// for none, and with the header fields given as name and value.
func (n *served) join(target, offers string, fields ...string) *guest {
	n.t.Helper()
	return n.arrive(target, offers, func(h http.Header) {
		for i := 0; i+1 < len(fields); i += 2 {
			h.Add(fields[i], fields[i+1])
		}
	})
}

// arrive is join with a handshake that change changes, unless it is nil.
func (n *served) arrive(target, offers string, change func(http.Header)) *guest {
	n.t.Helper()
	r := n.request(http.MethodGet, target, "")
	maps.Copy(r.Header, http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {wspeer.UpgradeKey}})
	if offers != "" {
		r.Header["Sec-Websocket-Protocol"] = []string{offers}
	}
	if change != nil {
		change(r.Header)
	}
	w, over := newPipeWriter(), make(chan struct{})
	go func() {
		defer close(over)
		defer func() {
			if v := recover(); v != nil && v != http.ErrAbortHandler { //nolint:errorlint // the handler panics with this very value
				panic(v)
			}
		}()
		n.h.ServeHTTP(w, r)
	}()
	n.t.Cleanup(func() {
		_ = w.conn.Close()
		_ = w.peer.Close()
		<-over
	})
	end := &tally{Conn: w.peer}
	return &guest{Peer: wspeer.NewClient(n.t, end), n: n, w: w, over: over, wire: end}
}

// tells sends messages.
func (g *guest) tells(messages ...string) {
	g.n.t.Helper()
	for _, m := range messages {
		g.Send(inText, m)
		g.told++
	}
}

// hands sends a message in two fragments. The Node reads the second one only once it has the
// message in hand, and a session that is told to go away waits for what is in hand.
func (g *guest) hands(message string) {
	g.n.t.Helper()
	g.Send(wspeer.Text, message[:1])
	g.Send(wspeer.Fin|wspeer.Continuation, message[1:])
	g.told++
}

// hears checks the next messages of the Node.
func (g *guest) hears(messages ...string) {
	g.n.t.Helper()
	for _, m := range messages {
		if op, text, _ := g.Message(); op != wspeer.Text || string(text) != m {
			g.n.t.Fatalf("the client hears %#x %s, want %s", op, text, m)
		}
		g.heard++
	}
}

// ends reads the close frame with which the Node ends the session, and waits for its end.
func (g *guest) ends(code int, reason string) {
	g.n.t.Helper()
	g.WantGoodbye(code, reason)
	<-g.over
}

// leaves ends the session in good order.
func (g *guest) leaves() {
	g.n.t.Helper()
	g.Bye(1000, "")
	g.ends(1000, "")
}

// socket returns the next connection that a leg has opened at an Upstream.
func (n *served) socket() *socket {
	n.t.Helper()
	select {
	case s := <-n.ups.sockets:
		return s
	case <-time.After(wspeer.Watchdog):
		n.t.Fatal("no leg has opened a connection")
		return nil
	}
}
