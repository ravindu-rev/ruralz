// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// The clients and the Upstreams of WebSocket sessions on a Node that serves a Bundle
// (served), played by the test over pipes, which hold nothing.

// inText is the first byte of a message in one frame of text.
const inText = wspeer.Fin | wspeer.Text

// guest is the client of a session, whose part the test plays.
type guest struct {
	*wspeer.Peer
	n *served
	// w has the answer to its handshake, and over is closed once the Node is through with
	// the session.
	w    *pipeWriter
	over <-chan struct{}
}

// join has a client ask for a session on target with the header fields given as name
// and value.
func (n *served) join(target string, fields ...string) *guest {
	n.t.Helper()
	r := n.request(http.MethodGet, target, "")
	maps.Copy(r.Header, http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {wspeer.UpgradeKey}})
	for i := 0; i+1 < len(fields); i += 2 {
		r.Header.Add(fields[i], fields[i+1])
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
	return &guest{Peer: wspeer.NewClient(n.t, w.peer), n: n, w: w, over: over}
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

// opening returns a Node whose Upstreams open the connection of every handshake, with
// the Bundle docs.
func opening(t *testing.T, docs ...string) *served {
	t.Helper()
	var n *served
	n = newServed(t, nil, func(s sent) reply { return n.ups.opens(s) }, func(o *kitOptions) { o.start = beyondDeadlines() })
	n.apply(nil, docs...)
	return n
}
