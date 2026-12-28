// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package wspeer

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// TestFramesOfTheRFC checks the frames against the examples of RFC 6455 section
// 5.7, whose masking key is another.
func TestFramesOfTheRFC(t *testing.T) {
	for _, tt := range []struct {
		name  string
		bytes string
		want  Frame
	}{
		{"an unmasked text", "\x81\x05Hello", Frame{First: Fin | Text, Payload: []byte("Hello")}},
		{"a masked text", "\x81\x85\x37\xfa\x21\x3d\x7f\x9f\x4d\x51\x58", Frame{First: Fin | Text, Masked: true, Key: [4]byte{0x37, 0xfa, 0x21, 0x3d}, Payload: []byte("Hello")}},
		{"a first fragment", "\x01\x03Hel", Frame{First: Text, Payload: []byte("Hel")}},
		{"a last fragment", "\x80\x02lo", Frame{First: Fin | Continuation, Payload: []byte("lo")}},
		{"a ping", "\x89\x05Hello", Frame{First: Fin | Ping, Payload: []byte("Hello")}},
		{"a masked pong", "\x8a\x85\x37\xfa\x21\x3d\x7f\x9f\x4d\x51\x58", Frame{First: Fin | Pong, Masked: true, Key: [4]byte{0x37, 0xfa, 0x21, 0x3d}, Payload: []byte("Hello")}},
		{"256 bytes", "\x82\x7e\x01\x00" + strings.Repeat("a", 256), Frame{First: Fin | Binary, Payload: bytes.Repeat([]byte("a"), 256)}},
		{"64 KiB", "\x82\x7f\x00\x00\x00\x00\x00\x01\x00\x00" + strings.Repeat("a", 65536), Frame{First: Fin | Binary, Payload: bytes.Repeat([]byte("a"), 65536)}},
	} {
		got, err := Decode(strings.NewReader(tt.bytes))
		if err != nil || got.First != tt.want.First || got.Masked != tt.want.Masked || got.Key != tt.want.Key || !bytes.Equal(got.Payload, tt.want.Payload) {
			t.Errorf("%s is read as %v, %v, want %v", tt.name, got, err, tt.want)
		}
		if !tt.want.Masked {
			if b := Encode(tt.want.First, tt.want.Payload, false); string(b) != tt.bytes {
				t.Errorf("%s is written as %d other bytes", tt.name, len(b))
			}
			continue
		}
		back, err := Decode(bytes.NewReader(Encode(tt.want.First, tt.want.Payload, true)))
		if err != nil || !back.Masked || back.Key != Key() || !bytes.Equal(back.Payload, tt.want.Payload) {
			t.Errorf("%s comes back as %v, %v", tt.name, back, err)
		}
	}
}

// TestDecodeRefuses checks what is no frame of a Node: a length in more bytes than
// it needs, and a connection that ends inside a frame.
func TestDecodeRefuses(t *testing.T) {
	for _, bits := range []int{16, 64} {
		if f, err := Decode(bytes.NewReader(EncodeLength(Fin|Text, []byte("a"), false, bits))); err == nil {
			t.Errorf("a length of 1 in %d bits is read as %v", bits, f)
		}
	}
	whole := EncodeLength(Fin|Text, bytes.Repeat([]byte("a"), 70_000), true, 64)
	for _, cut := range []int{0, 1, 5, 12, 20, len(whole) - 1} {
		_, err := Decode(bytes.NewReader(whole[:cut]))
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("a frame cut at %d = %v", cut, err)
		}
	}
}

// TestSessionOfTwoPeers opens a session over a real connection and has the two
// ends say everything there is.
func TestSessionOfTwoPeers(t *testing.T) {
	served := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		defer close(served)
		if r.Host != "chat.example" || r.Header.Get("X-Test") != "1" {
			t.Errorf("the handshake is for %q with %v", r.Host, r.Header)
		}
		s := Upgrade(t, w, r, http.Header{"Sec-Websocket-Protocol": {"b"}})
		s.Want(Fin|Ping, "p")
		s.Send(Fin|Pong, "p")
		op, payload, sizes := s.Message()
		s.Send(Fin|op, string(payload))
		if op != Text || len(sizes) != 2 {
			t.Errorf("the message came with opcode %#x in frames of %v", op, sizes)
		}
		s.WantGoodbye(4001, "done")
	}))
	defer srv.Close()
	dial := func() net.Conn {
		t.Helper()
		var d net.Dialer
		conn, err := d.DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		return conn
	}
	c, res := Open(t, dial(), "/chat", http.Header{"Host": {"chat.example"}, "X-Test": {"1"}, "Sec-Websocket-Protocol": {"a, b"}})
	_ = res.Body.Close()
	if c == nil || res.Header.Get("Sec-WebSocket-Protocol") != "b" {
		t.Fatalf("the handshake is answered with %d %v", res.StatusCode, res.Header)
	}
	c.Send(Fin|Ping, "p")
	c.Want(Fin|Pong, "p")
	c.Send(Text, "a ")
	c.Send(Fin|Continuation, "message")
	c.Want(Fin|Text, "a message")
	c.Bye(4001, "done")
	c.WantClose(4001, "")
	c.WantEnd()
	<-served

	c, res = Open(t, dial(), "/tea", nil)
	_ = res.Body.Close()
	if c != nil || res.StatusCode != http.StatusTeapot {
		t.Errorf("a refused handshake = %v, %d", c, res.StatusCode)
	}
}

// ends returns the two ends of a connection that hold what is written until it is
// read, client first.
func ends(t *testing.T) (client, server net.Conn) {
	t.Helper()
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if client, err = new(net.Dialer).DialContext(t.Context(), "tcp", l.Addr().String()); err != nil {
		t.Fatal(err)
	}
	if server, err = l.Accept(); err != nil {
		t.Fatal(err)
	}
	return client, server
}

// TestWatchdog checks how long a Peer waits for what does not come: for Watchdog, or for
// as long as the test says.
func TestWatchdog(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  func(p *Peer)
		want time.Duration
	}{
		{"a Peer", func(*Peer) {}, Watchdog},
		{"one that waits longer", func(p *Peer) { p.Within(3 * Watchdog) }, 3 * Watchdog},
		{"one that echoes", func(p *Peer) {
			time.Sleep(Watchdog / 2)
			go func() { _ = p.Echo() }()
			synctest.Wait()
		}, Watchdog + Watchdog/2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				near, far := net.Pipe()
				defer func() { _ = far.Close() }()
				p, begin := NewClient(t, near), time.Now()
				tt.set(p)
				_, err := near.Read(make([]byte, 1))
				if took := time.Since(begin); !errors.Is(err, os.ErrDeadlineExceeded) || took != tt.want {
					t.Errorf("a read of nothing = %v after %v, want a timeout after %v", err, took, tt.want)
				}
			})
		})
	}
}

// TestPeerEndsWithItsTest checks that nothing is left of a Peer after its test, which
// would go from the heap in the middle of another one that measures it: the timer of its
// watchdog has stopped, whichever end of the connection was closed before.
func TestPeerEndsWithItsTest(t *testing.T) {
	const peers = 200
	left := allocs.Held(func() any {
		t.Run("the test of the Peers", func(t *testing.T) {
			for range peers / 2 {
				near, far := net.Pipe()
				NewClient(t, near)
				NewServer(t, far).Leave()
			}
		})
		return nil
	})
	if most := int64(peers * 64); left > most {
		t.Errorf("%d Peers leave %d bytes behind, want less than %d", peers, left, most)
	}
}

// TestFeedKeepsOrder checks that what a Peer is fed arrives in the order it got it,
// and what it sends next behind that.
func TestFeedKeepsOrder(t *testing.T) {
	conn, other := ends(t)
	client, server := NewClient(t, conn), NewServer(t, other)
	for i := range 100 {
		client.Feed(client.Encode(Fin|Text, strconv.Itoa(i)))
	}
	client.Send(Fin|Text, "100")
	for i := range 101 {
		server.Want(Fin|Text, strconv.Itoa(i))
	}
}

// TestEcho checks that either end of a connection sends back what the other says,
// frame by frame, until that one says goodbye.
func TestEcho(t *testing.T) {
	large := strings.Repeat("0123456789", 10_000)
	for _, echoes := range []string{"the client", "the server"} {
		conn, other := ends(t)
		p, echo := NewClient(t, conn), NewServer(t, other)
		if echoes == "the client" {
			p, echo = echo, p
		}
		done := make(chan error, 1)
		go func() { done <- echo.Echo() }()
		for _, f := range []struct {
			first   byte
			payload string
			back    byte
		}{
			{Fin | Text, "hello", Fin | Text},
			{Binary, "a", Binary},
			{Fin | Ping, "now?", Fin | Pong},
			{Continuation, "", Continuation},
			{Fin | Continuation, large[:200], Fin | Continuation},
			{Fin | Compressed | Text, large, Fin | Compressed | Text},
			{Fin | Close, "\x0f\xa1bye", Fin | Close},
		} {
			p.Send(f.first, f.payload)
			p.Want(f.back, f.payload)
		}
		if err := <-done; err != nil {
			t.Errorf("%s echoes: %v", echoes, err)
		}
	}
}

// TestEchoEnds checks what ends an echo before a goodbye does: a connection that
// ends, also inside a frame, and a frame that is masked the wrong way or has a
// length no Node writes.
func TestEchoEnds(t *testing.T) {
	for _, tt := range []struct {
		name  string
		bytes []byte
		want  error
	}{
		{"nothing", nil, io.EOF},
		{"half a frame", Encode(Fin|Text, []byte("hello"), true)[:8], io.ErrUnexpectedEOF},
		{"a frame that is not masked", Encode(Fin|Text, []byte("hello"), false), nil},
		{"a length in more bytes than it needs", EncodeLength(Fin|Text, []byte("hello"), true, 16), nil},
	} {
		conn, other := ends(t)
		p, echo := NewClient(t, conn), NewServer(t, other)
		p.Write(tt.bytes)
		p.Leave()
		if err := echo.Echo(); err == nil || tt.want != nil && !errors.Is(err, tt.want) {
			t.Errorf("%s and the end = %v, want %v", tt.name, err, tt.want)
		}
	}
}

// TestCloseFrames checks the payloads of close frames.
func TestCloseFrames(t *testing.T) {
	for _, tt := range []struct {
		code    int
		reason  string
		payload string
	}{{1000, "", "\x03\xe8"}, {4001, "bye", "\x0f\xa1bye"}, {NoStatus, "", "\x03\xed"}} {
		if got := ClosePayload(tt.code, tt.reason); string(got) != tt.payload {
			t.Errorf("the payload of %d %q = %q, want %q", tt.code, tt.reason, got, tt.payload)
		}
		if code, reason := ReadClose([]byte(tt.payload)); code != tt.code || reason != tt.reason {
			t.Errorf("%q says %d %q, want %d %q", tt.payload, code, reason, tt.code, tt.reason)
		}
	}
	if code, reason := ReadClose(nil); code != NoStatus || reason != "" {
		t.Errorf("an empty payload says %d %q, want 1005", code, reason)
	}
}
