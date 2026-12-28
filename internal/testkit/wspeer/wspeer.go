// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package wspeer is a WebSocket peer for tests: a client or a server at one end
// of a connection, which frames, masks and reads with code of its own, so that a
// mistake of the code under test, or of the library that builds on, does not hide
// in the test (docs/engineering/03-testing-and-quality-strategy.md "Protocol
// conformance"). A Peer does what the test tells it to and nothing else: outside
// of Echo it answers no ping and no close frame by itself, and it sends whatever
// bytes it is given, those that break the protocol included. A Mux is a server whose
// messages are the envelopes of ruralz.mux.v1, in which the sessions of many clients
// come to it on one connection.
//
// A Peer that waits for what does not come fails its test after Watchdog of real
// time. Nothing else depends on time.
package wspeer

import (
	"bufio"
	"crypto/sha1" //nolint:gosec // G505: RFC 6455 section 4.2.2 fixes the hash.
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"
)

// Watchdog bounds what a Peer waits for.
const Watchdog = 30 * time.Second

// UpgradeKey is the Sec-WebSocket-Key of a Peer's handshake, and AcceptKey what
// answers it (RFC 6455 section 1.3).
const (
	UpgradeKey = "dGhlIHNhbXBsZSBub25jZQ=="
	AcceptKey  = "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
)

// Peer is one end of a connection past its opening handshake. One goroutine at a
// time sends and one reads.
type Peer struct {
	tb   testing.TB
	conn net.Conn
	br   *bufio.Reader
	// client says that the Peer masks what it sends and gets nothing masked; it
	// is the other way round for a server.
	client bool
	// said is set once the Peer sent a close frame of its own.
	said bool
	// fed is closed once what Feed got last is written, nil before it got
	// anything.
	fed chan struct{}
	// dog ends the waits of the Peer (watch).
	dog *time.Timer
}

// NewClient returns the client at the end conn of a connection.
func NewClient(tb testing.TB, conn net.Conn) *Peer {
	tb.Helper()
	return newPeer(tb, conn, bufio.NewReader(conn), true, watch(tb, conn))
}

// NewServer returns the server at the end conn of a connection.
func NewServer(tb testing.TB, conn net.Conn) *Peer {
	tb.Helper()
	return newPeer(tb, conn, bufio.NewReader(conn), false, watch(tb, conn))
}

// newPeer returns the Peer at the end conn, whose bytes br reads and which dog watches.
func newPeer(tb testing.TB, conn net.Conn, br *bufio.Reader, client bool, dog *time.Timer) *Peer {
	tb.Helper()
	tb.Cleanup(func() { _ = conn.Close() })
	return &Peer{tb: tb, conn: conn, br: br, client: client, dog: dog}
}

// watch returns the timer that fails what waits on conn once Watchdog is over, with
// os.ErrDeadlineExceeded, and which the end of the test stops. A deadline of conn alone
// would outlive the test: net.Pipe takes none back once one of its ends is closed, so
// its timer goes off within some later test, and what it holds goes from the heap there,
// whatever that one measures.
func watch(tb testing.TB, conn net.Conn) *time.Timer {
	dog := time.AfterFunc(Watchdog, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	tb.Cleanup(func() { dog.Stop() })
	return dog
}

// Open sends an opening handshake for target on conn, with the fields of header
// beside those of the protocol, which header may replace, and returns the answer.
// With a 101 the client comes with it; without one it is nil, and the caller
// reads and closes the answer's body.
func Open(tb testing.TB, conn net.Conn, target string, header http.Header) (*Peer, *http.Response) {
	tb.Helper()
	dog := watch(tb, conn)
	h := http.Header{
		"Connection": {"Upgrade"}, "Upgrade": {"websocket"},
		"Sec-Websocket-Key": {UpgradeKey}, "Sec-Websocket-Version": {"13"},
	}
	host := "api.example"
	for name, v := range header {
		if name == "Host" {
			host = v[0]
			continue
		}
		h[name] = v
	}
	b := []byte("GET " + target + " HTTP/1.1\r\nHost: " + host + "\r\n")
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		for _, v := range h[name] {
			b = append(b, name+": "+v+"\r\n"...)
		}
	}
	if _, err := conn.Write(append(b, "\r\n"...)); err != nil {
		tb.Fatalf("the client sends its handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		tb.Fatalf("the client reads the answer to its handshake: %v", err)
	}
	if res.StatusCode != http.StatusSwitchingProtocols {
		return nil, res
	}
	if got := res.Header.Get("Sec-WebSocket-Accept"); got != AcceptKey {
		tb.Errorf("Sec-WebSocket-Accept = %q, want %q", got, AcceptKey)
	}
	dog.Reset(Watchdog)
	return newPeer(tb, conn, br, true, dog), res
}

// Upgrade answers the opening handshake r with a 101 that has the fields of
// header beside those of the protocol, which header may replace, and returns the
// server on the connection it takes over.
func Upgrade(tb testing.TB, w http.ResponseWriter, r *http.Request, header http.Header) *Peer {
	tb.Helper()
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		tb.Fatalf("the server takes the connection over: %v", err)
	}
	h := http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}, "Sec-Websocket-Accept": {Accept(r.Header.Get("Sec-WebSocket-Key"))}}
	for name, v := range header {
		h[name] = v
	}
	_, _ = io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\n")
	_ = h.Write(brw)
	_, _ = io.WriteString(brw, "\r\n")
	if err := brw.Flush(); err != nil {
		tb.Errorf("the server answers the handshake: %v", err)
	}
	return newPeer(tb, conn, brw.Reader, false, watch(tb, conn))
}

// Accept returns the Sec-WebSocket-Accept that answers key.
func Accept(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec // G401: RFC 6455 section 4.2.2 fixes the hash.
	return base64.StdEncoding.EncodeToString(h[:])
}

// String names the Peer in a failure.
func (p *Peer) String() string {
	if p.client {
		return "the client"
	}
	return "the server"
}

// Conn returns the Peer's end of the connection.
func (p *Peer) Conn() net.Conn { return p.conn }

// Client reports whether the Peer is a client.
func (p *Peer) Client() bool { return p.client }

// Within has the Peer wait for d from now on, in the place of Watchdog, for a test that
// takes longer.
func (p *Peer) Within(d time.Duration) { p.dog.Reset(d) }

// Leave ends the connection without a word.
func (p *Peer) Leave() { _ = p.conn.Close() }

// Encode returns a frame as the Peer sends it.
func (p *Peer) Encode(first byte, payload string) []byte {
	return Encode(first, []byte(payload), p.client)
}

// Write writes b as it is, behind what Feed got before.
func (p *Peer) Write(b []byte) {
	p.tb.Helper()
	if p.fed != nil {
		<-p.fed
	}
	if _, err := p.conn.Write(b); err != nil {
		p.tb.Errorf("%s writes: %v", p, err)
	}
}

// Feed has b written while the test goes on, as much of it as the other end
// reads. Whatever the Peer sends next comes behind it.
func (p *Peer) Feed(b []byte) {
	p.tb.Helper()
	before, done := p.fed, make(chan struct{})
	p.fed = done
	go func() {
		defer close(done)
		if before != nil {
			<-before
		}
		_, _ = p.conn.Write(b)
	}()
	p.tb.Cleanup(func() {
		_ = p.conn.Close()
		<-done
	})
}

// Send sends a frame.
func (p *Peer) Send(first byte, payload string) {
	p.tb.Helper()
	p.Write(p.Encode(first, payload))
}

// Read reads the next frame.
func (p *Peer) Read() (Frame, error) { return Decode(p.br) }

// Next reads the next frame, which has to come.
func (p *Peer) Next() Frame {
	p.tb.Helper()
	f, err := p.Read()
	if err != nil {
		p.tb.Fatalf("%s reads a frame: %v", p, err)
	}
	if f.Masked == p.client {
		p.tb.Errorf("%s got the frame %v with masked %t", p, f, f.Masked)
	}
	return f
}

// Skip reads the next frame without holding its payload and returns its first
// byte and the length of that, for messages too large to hold.
func (p *Peer) Skip() (first byte, n int64) {
	p.tb.Helper()
	first, _, n, err := header(p.br)
	for left := n; err == nil && left > 0; {
		var k int
		k, err = p.br.Discard(int(min(left, 1<<30)))
		left -= int64(k)
	}
	if err != nil {
		p.tb.Fatalf("%s reads a frame: %v", p, err)
	}
	return first, n
}

// Want reads the next frame, which has the first byte and payload given.
func (p *Peer) Want(first byte, payload string) {
	p.tb.Helper()
	if f := p.Next(); f.First != first || string(f.Payload) != payload {
		p.tb.Errorf("%s got the frame %v, want %v", p, f, Frame{First: first, Payload: []byte(payload)})
	}
}

// Message reads the next message and returns its opcode, its payload and the
// sizes of its frames.
func (p *Peer) Message() (op byte, payload []byte, sizes []int) {
	p.tb.Helper()
	f := p.Next()
	op, payload, sizes = f.First&Opcode, f.Payload, []int{len(f.Payload)}
	for f.First&Fin == 0 {
		if f = p.Next(); f.First&^Fin != Continuation {
			p.tb.Fatalf("%s got the frame %v inside a message", p, f)
		}
		payload, sizes = append(payload, f.Payload...), append(sizes, len(f.Payload))
	}
	return op, payload, sizes
}

// Echo sends every frame back as it comes, a ping as a pong, and returns nil once
// it did so with the other end's close frame, or why it could not go on. It lasts
// as long as the other end sends something within Watchdog. Any goroutine may call
// it, and the caller ends the connection.
func (p *Peer) Echo() error {
	var key []byte
	if p.client {
		// A key of zeros leaves the payload as it is.
		key = make([]byte, 4)
	}
	for b := []byte(nil); ; {
		p.dog.Reset(Watchdog)
		first, theirs, n, err := header(p.br)
		if err != nil {
			return err
		}
		if (theirs != nil) == p.client {
			return fmt.Errorf("%s got a frame with masked %t", p, theirs != nil)
		}
		if first&Opcode == Ping {
			first += Pong - Ping
		}
		b = appendHeader(b[:0], first, key, int(n), shortest(int(n)))
		at := len(b)
		b = slices.Grow(b, int(n))[:at+int(n)]
		if _, err := io.ReadFull(p.br, b[at:]); err != nil {
			return fmt.Errorf("a frame cut in its payload: %w", err)
		}
		mask(b[at:], theirs)
		if _, err := p.conn.Write(b); err != nil {
			return err
		}
		if first&Opcode == Close {
			return nil
		}
	}
}

// Bye sends a close frame, NoStatus for one without a code.
func (p *Peer) Bye(code int, reason string) {
	p.tb.Helper()
	p.said = true
	payload := []byte{}
	if code != NoStatus {
		payload = ClosePayload(code, reason)
	}
	p.Write(Encode(Fin|Close, payload, p.client))
}

// Said has the Peer count as one that sent its close frame, for a test that
// writes that itself.
func (p *Peer) Said() { p.said = true }

// WantClose reads a close frame with the code and reason given, NoStatus for one
// without a code.
func (p *Peer) WantClose(code int, reason string) {
	p.tb.Helper()
	f := p.Next()
	if got, why := ReadClose(f.Payload); f.First != Fin|Close || got != code || why != reason || len(f.Payload) == 1 {
		p.tb.Errorf("%s got the frame %v, want a close with %d %q", p, f, code, reason)
	}
}

// WantGoodbye reads the close frame with code and reason and does what a peer
// does then: it answers with one, unless it sent its own before, and a server
// ends the connection. With None it reads the end of the connection.
func (p *Peer) WantGoodbye(code int, reason string) {
	p.tb.Helper()
	if code == None {
		p.WantEnd()
		return
	}
	p.WantClose(code, reason)
	if !p.said {
		p.Bye(code, "")
	}
	if !p.client {
		_ = p.conn.Close()
	}
}

// WantEnd reads the end of the connection, in whatever way it ends.
func (p *Peer) WantEnd() {
	p.tb.Helper()
	f, err := p.Read()
	switch {
	case err == nil:
		p.tb.Errorf("%s got the frame %v, want the end of the connection", p, f)
	case errors.Is(err, os.ErrDeadlineExceeded):
		p.tb.Errorf("%s waits for the end of its connection", p)
	}
}
