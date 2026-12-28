// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"crypto/tls"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// TestCheck checks which requests are an opening handshake, and what answers
// each that is not: RZ-RT-017 for a request no client of the protocol sends, and
// RZ-RT-030 with the version there is for one that speaks another.
func TestCheck(t *testing.T) {
	set := func(name string, v ...string) func(*http.Request) {
		return func(r *http.Request) {
			if delete(r.Header, name); len(v) > 0 {
				r.Header[name] = v
			}
		}
	}
	for _, tt := range []struct {
		name string
		mod  func(*http.Request)
		code string
	}{
		{"a handshake", func(*http.Request) {}, ""},
		{"tokens in other cases, among others", func(r *http.Request) {
			r.Header["Connection"] = []string{"keep-alive, uPGRADE"}
			r.Header["Upgrade"] = []string{"h2c", "WebSocket"}
		}, ""},
		{"a browser's fields", func(r *http.Request) {
			r.Header["Origin"] = []string{"https://app.example"}
			r.Header["Sec-Websocket-Extensions"] = []string{"permessage-deflate; client_max_window_bits, x-other"}
			r.Header["Sec-Websocket-Protocol"] = []string{"a, b"}
		}, ""},
		{"a key with space around it", set("Sec-Websocket-Key", " "+wspeer.UpgradeKey+" "), ""},
		{"POST", func(r *http.Request) { r.Method = http.MethodPost }, codeHandshake},
		{"HEAD", func(r *http.Request) { r.Method = http.MethodHead }, codeHandshake},
		{"content", func(r *http.Request) { r.ContentLength = 3 }, codeHandshake},
		{"content of no declared length", func(r *http.Request) { r.ContentLength = -1 }, codeHandshake},
		{"no Connection", set("Connection"), codeHandshake},
		{"a Connection without the option", set("Connection", "keep-alive"), codeHandshake},
		{"no Upgrade", set("Upgrade"), codeHandshake},
		{"another protocol", set("Upgrade", "h2c"), codeHandshake},
		{"no key", set("Sec-Websocket-Key"), codeHandshake},
		{"an empty key", set("Sec-Websocket-Key", ""), codeHandshake},
		{"a short key", set("Sec-Websocket-Key", "c2hvcnQ="), codeHandshake},
		{"a key that is not base64", set("Sec-Websocket-Key", "dGhlIHNhbXBsZSBub25jZ!=="), codeHandshake},
		{"two keys", set("Sec-Websocket-Key", wspeer.UpgradeKey, wspeer.UpgradeKey), codeHandshake},
		{"no version", set("Sec-Websocket-Version"), codeVersion},
		{"an older version", set("Sec-Websocket-Version", "8"), codeVersion},
		{"a list of versions", set("Sec-Websocket-Version", "13, 8"), codeVersion},
		{"the version twice", set("Sec-Websocket-Version", "13", "13"), codeVersion},
		{"an older version without a key", func(r *http.Request) {
			delete(r.Header, "Sec-Websocket-Key")
			r.Header["Sec-Websocket-Version"] = []string{"0"}
		}, codeVersion},
	} {
		r := opening(t)
		tt.mod(r)
		gen := Check(&call{}, r)
		if gen == nil {
			if tt.code != "" {
				t.Errorf("%s passes, want %s", tt.name, tt.code)
			}
			continue
		}
		status, header := http.StatusBadRequest, http.Header(nil)
		if tt.code == codeVersion {
			status = http.StatusUpgradeRequired
			header = http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Version": {"13"}}
		}
		if gen.Code != tt.code || gen.Status != status || !maps.EqualFunc(gen.Header, header, slices.Equal) {
			t.Errorf("%s = %d %s with %v, want %d %s with %v", tt.name, gen.Status, gen.Code, gen.Header, status, tt.code, header)
		}
	}
}

// accepted runs Accept for the handshake r and the reply of the Upstream and
// returns the hop with the request.
func accepted(t *testing.T, r *http.Request, reply snapshot.Reply, s Settings, mods ...func(*call)) (*Conn, bool, *call, peer) {
	t.Helper()
	near, far := net.Pipe()
	t.Cleanup(func() { _ = near.Close() })
	c := &call{w: &hijack{header: http.Header{}, conn: near}}
	for _, m := range mods {
		m(c)
	}
	conn, ok := NewEngine(nil).Accept(c, r, reply, s)
	return conn, ok, c, newPeer(t, far, true)
}

// TestAcceptAnswers checks the 101 a client gets: the fields of the protocol are
// the Node's own, the subprotocol is what the Upstream chose of the client's, the
// extensions are the hop's, and everything else is what the response Phases left.
func TestAcceptAnswers(t *testing.T) {
	const deflate = "permessage-deflate; server_no_context_takeover; client_no_context_takeover"
	for _, tt := range []struct {
		name        string
		offer       []string
		reply       []string
		compression bool
		// protocol and extensions are what the client gets, "" for no field.
		protocol, extensions string
	}{
		{name: "nothing"},
		{name: "a subprotocol", offer: []string{"Sec-WebSocket-Protocol", "a, b"}, reply: []string{"Sec-WebSocket-Protocol", "b"}, protocol: "b"},
		{name: "the Upstream chose none", offer: []string{"Sec-WebSocket-Protocol", "a"}},
		{name: "a Policy set one nobody offered", offer: []string{"Sec-WebSocket-Protocol", "a"}, reply: []string{"Sec-WebSocket-Protocol", "c"}},
		{name: "a Policy set two", offer: []string{"Sec-WebSocket-Protocol", "a, b"}, reply: []string{"Sec-WebSocket-Protocol", "a", "Sec-WebSocket-Protocol", "b"}},
		{name: "an empty one", offer: []string{"Sec-WebSocket-Protocol", "a"}, reply: []string{"Sec-WebSocket-Protocol", ""}},
		{name: "compression", offer: []string{"Sec-WebSocket-Extensions", "permessage-deflate"}, compression: true, extensions: deflate},
		{name: "compression with a window", offer: []string{"Sec-WebSocket-Extensions", "permessage-deflate; server_max_window_bits=10"}, compression: true, extensions: deflate + "; server_max_window_bits=10"},
		{name: "compression among others", offer: []string{"Sec-WebSocket-Extensions", "x-other, permessage-deflate"}, compression: true, extensions: deflate},
		{name: "compression the Upstream's settings lack", offer: []string{"Sec-WebSocket-Extensions", "permessage-deflate"}},
		{name: "compression the client does not offer", compression: true},
		{name: "another extension", offer: []string{"Sec-WebSocket-Extensions", "x-other"}, compression: true},
		{name: "what the Upstream agreed on", reply: []string{"Sec-WebSocket-Extensions", "permessage-deflate"}, compression: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reply := switched(append([]string{"X-Policy", "1", "Content-Length", "0", "Transfer-Encoding", "chunked", "Trailer", "X", "Sec-WebSocket-Accept", "the Upstream's"}, tt.reply...)...)
			conn, ok, c, _ := accepted(t, opening(t, tt.offer...), reply, Settings{Compression: tt.compression})
			if !ok || conn == nil {
				t.Fatal("no hop")
			}
			want := http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Accept": {wspeer.AcceptKey}, "X-Policy": {"1"}}
			if tt.protocol != "" {
				want["Sec-Websocket-Protocol"] = []string{tt.protocol}
			}
			if tt.extensions != "" {
				want["Sec-Websocket-Extensions"] = []string{tt.extensions}
			}
			if c.w.status != http.StatusSwitchingProtocols || !maps.EqualFunc(c.w.header, want, slices.Equal) {
				t.Errorf("the client gets %d %v, want 101 %v", c.w.status, c.w.header, want)
			}
			if c.protocol != emit.ProtoWebSocket || c.aborted {
				t.Errorf("counted as %d, aborted %t, want a WebSocket session", c.protocol, c.aborted)
			}
			if got := conn.Subprotocol(); got != tt.protocol {
				t.Errorf("the hop has the subprotocol %q, want %q, which the client was told", got, tt.protocol)
			}
			if zips := tt.extensions != ""; conn.in.deflate != zips || conn.out.window > 0 != zips {
				t.Errorf("the hop decompresses: %t, and compresses in %d bits, want it only with an extension", conn.in.deflate, conn.out.window)
			}
		})
	}
}

// TestAcceptKeepsWhatCameEarly checks the frames a client sends behind its
// handshake before it has the answer: they are the session's.
func TestAcceptKeepsWhatCameEarly(t *testing.T) {
	early := wspeer.Encode(fin|text, []byte("early"), true)
	for cut := range early {
		conn, ok, _, client := accepted(t, opening(t), switched(), pipeSettings(), func(c *call) { c.w.early = string(early[:cut]) })
		if !ok {
			t.Fatal("no hop")
		}
		client.Feed(early[cut:])
		m, err := conn.Next(t.Context())
		if err != nil {
			t.Fatalf("with %d bytes early: %v", cut, err)
		}
		if b, err := io.ReadAll(m); err != nil || string(b) != "early" || !m.Text {
			t.Errorf("with %d bytes early the message is %q, %v", cut, b, err)
		}
	}
}

// TestAcceptEndedFirst checks a request that ended before its 101: the client
// gets the code of why, as a problem document, and no connection is taken over.
func TestAcceptEndedFirst(t *testing.T) {
	for _, code := range []string{"RZ-RT-014", "RZ-RT-016"} {
		conn, ok, c, _ := accepted(t, opening(t), switched(), pipeSettings(), func(c *call) {
			c.refuse, c.exchange = code, &filtertest.Exchange{ID: "4bf92f3577b34da6a3ce929d0e0e4736"}
		})
		if ok || conn != nil || c.w.status != http.StatusServiceUnavailable {
			t.Fatalf("%s: Accept = %v, %t with status %d, want 503", code, conn, ok, c.w.status)
		}
		d, err := problem.Decode([]byte(c.w.body.String()))
		if err != nil || d.Code != code || d.RequestID != "4bf92f3577b34da6a3ce929d0e0e4736" {
			t.Errorf("%s: the client gets %+v, %v", code, d, err)
		}
	}
}

// TestAcceptWithoutConnection checks a connection that cannot be taken over: the
// request ends without a session.
func TestAcceptWithoutConnection(t *testing.T) {
	conn, ok, c, _ := accepted(t, opening(t), switched(), pipeSettings(), func(c *call) { c.w.fail = errors.New("gone") })
	if ok || conn != nil || !c.aborted {
		t.Errorf("Accept = %v, %t and aborted %t, want no hop and an aborted request", conn, ok, c.aborted)
	}
}

// wrapped is a connection a listener wraps.
type wrapped struct{ net.Conn }

// NetConn returns the connection below.
func (w wrapped) NetConn() net.Conn { return w.Conn }

// recorded is a connection that records how it was closed.
type recorded struct {
	net.Conn
	closed int
}

// Close implements net.Conn.
func (r *recorded) Close() error { r.closed++; return nil }

// TestCutterCutsBelowTLS checks what ends a connection at once: the connection
// itself, and below the TLS session of one that has it, whose goodbye would wait
// for a client that takes nothing.
func TestCutterCutsBelowTLS(t *testing.T) {
	plain := &recorded{}
	cutter(wrapped{plain})()
	if plain.closed != 1 {
		t.Errorf("a connection without TLS was closed %d times, want once", plain.closed)
	}
	below := &recorded{}
	cutter(wrapped{tls.Server(wrapped{below}, &tls.Config{MinVersion: tls.VersionTLS12})})()
	if below.closed != 1 {
		t.Errorf("the connection below a TLS session was closed %d times, want once", below.closed)
	}
}
