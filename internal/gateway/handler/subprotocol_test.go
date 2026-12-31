// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// Tests for docs/architecture/07-multi-protocol.md "Shared connections" of the
// subprotocol that the Node selects for the client of a session that shares its
// connection to the Upstream, with the Filters of the release.

// speaking returns the spec of a websocket Upstream whose sessions share their connection
// to each Endpoint, before its Endpoints, and for which the Node speaks subprotocols.
func speaking(subprotocols string) string {
	return "  protocol: websocket\n  websocket:\n    mode: multiplex\n    subprotocols: [" + subprotocols + "]\n  endpoints:\n"
}

// wantSpoken checks that the session of g began, with a 101 that selects the subprotocol
// want, "" for none, and on which the response Phases ran once.
func wantSpoken(t *testing.T, g *guest, want string) {
	t.Helper()
	h := g.w.Header()
	var lines []string
	if want != "" {
		lines = []string{want}
	}
	if g.w.Code != http.StatusSwitchingProtocols || !slices.Equal(h["Sec-Websocket-Protocol"], lines) || !slices.Equal(h["X-Served"], []string{"once"}) {
		t.Errorf("the handshake is answered with %d %v, want a 101 with the subprotocol %q that the response Phases ran on once", g.w.Code, h, want)
	}
}

// TestSubprotocolOfASharedConnection covers which subprotocol a client gets: the first
// one it offers that the Upstream's list has, byte for byte, or none. The response Phases
// see that one, and a Policy has the last word. The Upstream learns of the one that the
// client has in the end. It is the same for the page of another origin, on whose 101 they
// run before there is a place on the connection.
func TestSubprotocolOfASharedConnection(t *testing.T) {
	const field = "Sec-WebSocket-Protocol"
	for _, tt := range []struct {
		name, offers string
		rules        []ruled
		want         string
		// seen is what a Policy of the response finds in the field.
		seen string
	}{
		{name: "the first one that the list has", offers: "chat.v9, chat.v1, chat.v2", want: "chat.v1", seen: "chat.v1"},
		{name: "none that the list has", offers: "chat.v9"},
		{name: "one in another case", offers: "CHAT.V1"},
		{name: "no offer"},
		{
			name: "a Policy sets another one", offers: "chat.v1, chat.v9", want: "chat.v9", seen: "chat.v1",
			rules: []ruled{fieldRule("sets", `{response: {set: [{name: `+field+`, value: chat.v9}]}}`)},
		},
		{
			name: "a Policy sets one where the list has none", offers: "chat.v8, chat.v9", want: "chat.v9",
			rules: []ruled{fieldRule("sets", `{response: {set: [{name: `+field+`, value: chat.v9}]}}`)},
		},
		{
			name: "a Policy sets one that nobody offered", offers: "chat.v1", seen: "chat.v1",
			rules: []ruled{fieldRule("sets", `{response: {set: [{name: `+field+`, value: chat.v9}]}}`)},
		},
		{
			name: "a Policy takes it away", offers: "chat.v1", seen: "chat.v1",
			rules: []ruled{fieldRule("drops", `{response: {remove: [`+field+`]}}`)},
		},
	} {
		for _, origin := range []string{"", shopPage} {
			name := tt.name
			if origin != "" {
				name += ", for the page of another origin"
			}
			t.Run(name, func(t *testing.T) {
				// onResponse runs the last Policy first, so this one sees what the Node chose.
				rules := append(slices.Clone(tt.rules),
					corsRule(`{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`, ""),
					fieldRule("sees", `{response: {set: [{name: X-Seen, valueExpression: "'sec-websocket-protocol' in response.headers ? response.headers['sec-websocket-protocol'] : ''"}]}}`),
					fieldRule("served", `{response: {add: [{name: X-Served, value: once}]}}`))
				var names, docs []string
				for _, r := range rules {
					names, docs = append(names, r.name), append(docs, r.doc)
				}
				n := talks{docs: append(docs,
					resource("Upstream", "chat", speaking("chat.v2, chat.v1")+"    - address: \"chat.example:9000\"\n"),
					resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: chat\n"+attached(names...)),
				)}.open(t)
				var fields []string
				if origin != "" {
					fields = []string{"Origin", origin}
				}
				g := n.join("/chat", tt.offers, fields...)
				s := n.socket()
				u := wspeer.Mux{Peer: s.Peer}
				open := u.WantOpen()
				u.WantSubprotocol(open, tt.want)
				works(g.Peer, u, open.Session)
				g.leaves()
				u.WantClosed(open.Session, 1000, "")
				s.Leave()
				wantSpoken(t, g, tt.want)
				if got := g.w.Header()["X-Seen"]; !slices.Equal(got, []string{tt.seen}) {
					t.Errorf("a Policy of the response saw the subprotocol %q, want %q", got, tt.seen)
				}
				if got := s.asked.header[http.CanonicalHeaderKey(field)]; !slices.Equal(got, []string{"ruralz.mux.v1"}) {
					t.Errorf("the handshake of the connection offers %q, want that of the envelopes alone", got)
				}
			})
		}
	}
}

// TestSubprotocolOfTheUpstreamThatServes checks a Route to two Upstreams with a list
// each, for the page of another origin: the first one has no room for a connection, so
// the session goes to the second one and gets a subprotocol of its list, or none. What a
// Policy has set stands on either.
func TestSubprotocolOfTheUpstreamThatServes(t *testing.T) {
	const pages = `{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`
	set := fieldRule("sets", `{response: {set: [{name: Sec-WebSocket-Protocol, value: chat.v9}]}}`)
	for _, tt := range []struct {
		name, offers string
		rules        []ruled
		want         string
	}{
		{name: "one of the second list", offers: "chat.v1, chat.v2", want: "chat.v2"},
		{name: "one of the first list alone", offers: "chat.v1"},
		{name: "one that a Policy sets", offers: "chat.v1, chat.v2, chat.v9", rules: []ruled{set}, want: "chat.v9"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rules := append(slices.Clone(tt.rules), corsRule(pages, ""), fieldRule("served", `{response: {add: [{name: X-Served, value: once}]}}`))
			var names, docs []string
			for _, r := range rules {
				names, docs = append(names, r.name), append(docs, r.doc)
			}
			n := talks{docs: append(docs,
				resource("Upstream", "first", speaking("chat.v1")+"    - address: \"first-1.example:9000\"\n    - address: \"first-2.example:9000\"\n  circuitBreaker:\n    maxConnections: 1\n    maxPendingRequests: 0\n"),
				resource("Upstream", "second", speaking("chat.v2")+"    - address: \"second.example:9000\"\n"),
				resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: first\n      weight: 1\n    - name: second\n      weight: 0\n"+attached(names...)),
			)}.open(t)
			other := n.join("/chat", "chat.v1")
			busy := wspeer.Mux{Peer: n.socket().Peer}
			otherID := busy.WantOpen().Session

			g := n.join("/chat", tt.offers, "Origin", shopPage)
			s := n.socket()
			if s.asked.host != "second.example:9000" {
				t.Fatalf("the session went to %s, want the second Upstream", s.asked.host)
			}
			u := wspeer.Mux{Peer: s.Peer}
			open := u.WantOpen()
			u.WantSubprotocol(open, tt.want)
			works(g.Peer, u, open.Session)
			g.leaves()
			u.WantClosed(open.Session, 1000, "")
			s.Leave()
			wantSpoken(t, g, tt.want)

			works(other.Peer, busy, otherID)
			other.leaves()
			busy.WantClosed(otherID, 1000, "")
			busy.Leave()
		})
	}
}

// TestSubprotocolTooLongForTheEnvelope checks a client that offers a subprotocol with
// which its open envelope would be longer than any may be. It gets 502 RZ-RT-013 in the
// place of its 101, and the response Phases ran once for it as well: on the 502, or for the
// page of another origin on the 101 that it would have got. The Upstream hears nothing of
// it, and the sessions on the connection go on.
func TestSubprotocolTooLongForTheEnvelope(t *testing.T) {
	for _, tt := range []struct {
		name   string
		fields []string
	}{
		{name: "a client"},
		{name: "the page of another origin", fields: []string{"Origin", shopPage}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// An envelope has at most six times limits.maxChunkBytes and 32 KiB.
			n := talks{edge: smallChunks + "    maxRequestHeaderBytes: 256Ki\n", docs: []string{
				corsRule(`{allowOrigins: ["https://shop.example"], allowMethods: [GET]}`, "").doc,
				fieldRule("served", `{response: {add: [{name: X-Served, value: once}]}}`).doc,
				resource("Upstream", "chat", speaking("chat.v1")+"    - address: \"chat.example:9000\"\n"),
				resource("Route", "chat", "  match:\n    path:\n      exact: /chat\n  upstreams:\n    - name: chat\n"+attached("origins", "served")),
			}}.open(t)
			other := n.join("/chat", "chat.v1")
			s := n.socket()
			u := wspeer.Mux{Peer: s.Peer}
			id := u.WantOpen().Session

			g := n.join("/chat", "chat.v1, "+strings.Repeat("s", 224<<10), tt.fields...)
			<-g.over
			wantProblem(t, result{ResponseRecorder: g.w.ResponseRecorder}, http.StatusBadGateway, "RZ-RT-013")
			if got := g.w.Header()["X-Served"]; !slices.Equal(got, []string{"once"}) {
				t.Errorf("the refusal has X-Served %q, want what the response Phases left, once", got)
			}

			works(other.Peer, u, id)
			other.leaves()
			u.WantClosed(id, 1000, "")
			s.Leave()
		})
	}
}
