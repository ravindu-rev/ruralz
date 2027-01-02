// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package testrun

import (
	"context"
	"crypto/sha1" //nolint:gosec // G505: RFC 6455 section 4.2.2 fixes the hash of a handshake
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// session is one session as the server of a test sees it.
type session struct{ *websocket.Conn }

// send sends a text message.
func (s session) send(ctx context.Context, text string) {
	_ = s.Write(ctx, websocket.MessageText, []byte(text))
}

// echo sends every message back until the session ends, and returns the code
// that ended it.
func (s session) echo(ctx context.Context) websocket.StatusCode {
	for {
		kind, data, err := s.Read(ctx)
		if err != nil {
			return websocket.CloseStatus(err)
		}
		if err := s.Write(ctx, kind, data); err != nil {
			return -1
		}
	}
}

// serveSessions opens a session for every request and has serve speak in it,
// by the path of the request, and returns the server's URL.
func serveSessions(t *testing.T, o *websocket.AcceptOptions, serve func(ctx context.Context, s session, path string)) string {
	t.Helper()
	ctx := t.Context()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, o)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		serve(ctx, session{c}, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// sessionCase returns a case file with a websocket case of path with steps,
// and with expect unless it is empty.
func sessionCase(path, steps, expect string) string {
	one := "{name: c, protocol: websocket, request: {path: " + path + "}"
	if steps != "" {
		one += ", steps: " + steps
	}
	if expect != "" {
		one += ", expect: " + expect
	}
	return caseFileOf(one + "}")
}

// TestSessions checks the steps of a websocket case and the code that ends
// it, against sessions that each path speaks in its own way.
func TestSessions(t *testing.T) {
	base := serveSessions(t, nil, func(ctx context.Context, s session, path string) {
		switch path {
		case "/order":
			s.send(ctx, `{"id":"42","total":10.50}`)
			s.echo(ctx)
		case "/binary":
			_ = s.Write(ctx, websocket.MessageBinary, []byte{0, 1, 0xff})
			s.echo(ctx)
		case "/refuses":
			_, _, _ = s.Read(ctx)
			_ = s.Close(websocket.StatusPolicyViolation, "no \"x\"")
		case "/ends":
			s.send(ctx, "bye")
			s.send(ctx, "and again")
			_ = s.Close(websocket.StatusGoingAway, "")
		case "/without-code":
			_ = s.Close(websocket.StatusNoStatusRcvd, "")
		case "/drops":
			s.send(ctx, "bye")
		default:
			s.echo(ctx)
		}
	})
	for _, tc := range []struct {
		name, content string
		want          []string
	}{
		{"no step", sessionCase("/echo", "", ""), nil},
		{"text", sessionCase("/echo", `[{send: {text: "a\n<b>"}}, {expect: {text: "a\n<b>"}}, {send: {text: ""}}, {expect: {text: ""}}]`, ""), nil},
		{"json", sessionCase("/order", "[{expect: {json: {total: 10.5}}}, {send: {json: {q: a<b&c, n: 1.50, l: [null]}}}, {expect: {text: '{\"l\":[null],\"n\":1.50,\"q\":\"a<b&c\"}'}}]", ""), nil},
		{"binary", sessionCase("/binary", "[{expect: {base64: AAH/}}, {send: {base64: /w==}}, {expect: {base64: /w==}}]", ""), nil},
		{"messages that no step awaits", sessionCase("/echo", "[{send: {text: a}}, {send: {text: b}}, {expect: {text: a}}]", ""), nil},

		{"another text", sessionCase("/echo", "[{send: {text: a}}, {expect: {text: b}}]", ""), []string{`steps[1].text is "a", want "b"`}},
		{"the first step that fails ends the case", sessionCase("/echo", "[{send: {text: a}}, {expect: {text: b}}, {expect: {text: never}}]", "{closeCode: 1000}"), []string{`steps[1].text is "a", want "b"`}},
		{"other json", sessionCase("/order", `[{expect: {json: {id: "43", total: 10.5, state: open}}}]`, ""), []string{`steps[0].json.id is "42", want "43"`, "steps[0].json.state missing"}},
		{"no json", sessionCase("/echo", "[{send: {text: a}}, {expect: {json: a}}]", ""), []string{"steps[1] is not one JSON value"}},
		{"other bytes", sessionCase("/binary", "[{expect: {base64: AAE=}}]", ""), []string{`steps[0].base64 is "AAH/", want "AAE="`}},
		{"text for a binary message", sessionCase("/order", "[{expect: {base64: AAE=}}]", ""), []string{"steps[0] is a text message, want a binary one"}},
		{"binary for a text message", sessionCase("/binary", "[{expect: {text: a}}]", ""), []string{"steps[0] is a binary message, want a text one"}},
		{"binary for a json message", sessionCase("/binary", "[{expect: {json: a}}]", ""), []string{"steps[0] is a binary message, want a text one"}},

		{"the expected code", sessionCase("/refuses", "[{send: {text: x}}]", "{closeCode: 1008}"), nil},
		{"another code", sessionCase("/refuses", "[{send: {text: x}}]", "{closeCode: 1000}"), []string{`the target closed the session with 1008 "no \"x\"", want 1000`}},
		{"a code after messages that no step awaits", sessionCase("/ends", "[{expect: {text: bye}}]", "{closeCode: 1001}"), nil},
		{"another code without a reason", sessionCase("/ends", "", "{closeCode: 4000}"), []string{"the target closed the session with 1001, want 4000"}},
		{"a close without a code", sessionCase("/without-code", "", "{closeCode: 1005}"), nil},
		{"no code for an expected one", sessionCase("/without-code", "", "{closeCode: 1000}"), []string{"the target closed the session without a code, want 1000"}},
		{"a connection that ends", sessionCase("/drops", "[{expect: {text: bye}}]", "{closeCode: 1006}"), nil},
		{"a connection that ends for an expected code", sessionCase("/drops", "", "{closeCode: 1000}"), []string{"the target ended the connection without closing the session, want 1000"}},
		{"a code for a connection that ends", sessionCase("/ends", "", "{closeCode: 1006}"), []string{"the target closed the session with 1001, want 1006"}},

		{"a close before a message", sessionCase("/ends", "[{expect: {text: bye}}, {expect: {text: and again}}, {expect: {text: more}}]", ""), []string{"steps[2]: the target closed the session with 1001 before a message came"}},
		{"a close without a code before a message", sessionCase("/without-code", "[{expect: {text: a}}]", ""), []string{"steps[0]: the target closed the session without a code before a message came"}},
		{"a connection that ends before a message", sessionCase("/drops", "[{expect: {text: bye}}, {expect: {text: a}}]", ""), []string{"steps[1]: the target ended the connection without closing the session before a message came"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, failures(t, targetAt(t, base, still()), t.TempDir(), tc.content), tc.want...)
		})
	}
}

// TestTheCaseClosesTheSession checks that a case closes the session it is
// done with, with 1000, when it passed and when a step failed.
func TestTheCaseClosesTheSession(t *testing.T) {
	ended := make(chan websocket.StatusCode, 1)
	base := serveSessions(t, nil, func(ctx context.Context, s session, _ string) { ended <- s.echo(ctx) })
	for name, tc := range map[string]struct {
		content string
		want    []string
	}{
		"no step":            {sessionCase("/", "", ""), nil},
		"a case that passed": {sessionCase("/", "[{send: {text: a}}, {expect: {text: a}}]", ""), nil},
		"a case that failed": {sessionCase("/", "[{send: {text: a}}, {expect: {text: b}}]", "{closeCode: 1000}"), []string{`steps[1].text is "a", want "b"`}},
		"an unwanted session": {
			sessionCase("/", "", "{status: 401}"), []string{"status 101, want 401"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			check(t, failures(t, targetAt(t, base, still()), t.TempDir(), tc.content), tc.want...)
			if code := <-ended; code != websocket.StatusNormalClosure {
				t.Errorf("the case closed the session with %d, want 1000", code)
			}
		})
	}
}

// TestHandshakes checks what the handshake of a websocket case offers, and the
// comparison of the status and the headers of its answer.
func TestHandshakes(t *testing.T) {
	var got http.Header
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, host = r.Header, r.Host
		switch r.URL.Path {
		case "/refused":
			w.Header().Set("Www-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
		case "/moved":
			http.Redirect(w, r, "/chat", http.StatusFound)
		case "/plain":
		case "/forged":
			// The answer to another handshake.
			w.Header().Set("Connection", "Upgrade")
			w.Header().Set("Upgrade", "websocket")
			w.Header().Set("Sec-Websocket-Accept", "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=")
			w.WriteHeader(http.StatusSwitchingProtocols)
		default:
			w.Header().Set("X-Room", r.URL.Query().Get("room"))
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"chat.v1"}})
			if err == nil {
				_ = c.Close(websocket.StatusNormalClosure, "")
			}
		}
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	write(t, dir, "token", "Bearer s3cr3t\n")
	one := func(request, expect string) string {
		return caseFileOf("{name: c, protocol: websocket, request: {" + request + "}, expect: " + expect + "}")
	}
	for _, tc := range []struct {
		name, content string
		want          []string
	}{
		{"a chosen subprotocol", one("path: '/chat?room=1', subprotocols: [chat.v2, chat.v1]", "{status: 101, headers: {sec-websocket-protocol: chat.v1, X-Room: '1'}}"), nil},
		{"no chosen subprotocol", one("path: /chat, subprotocols: [chat.v3]", "{headers: {sec-websocket-protocol: chat.v3}}"), []string{`header sec-websocket-protocol missing, want "chat.v3"`}},
		{"another header", one("path: '/chat?room=2'", "{headers: {x-room: '1'}}"), []string{`header x-room is "2", want "1"`}},
		{"an expected refusal", one("path: /refused", "{status: 401, headers: {www-authenticate: Bearer}}"), nil},
		{"a refusal", one("path: /refused", "{closeCode: 1000}"), []string{"status 401, want 101"}},
		{"a refusal with another header", one("path: /refused", "{status: 401, headers: {www-authenticate: Basic}}"), []string{`header www-authenticate is "Bearer", want "Basic"`}},
		{"a redirect, which nothing follows", one("path: /moved", "{status: 101}"), []string{"status 302, want 101"}},
		{"no WebSocket", one("path: /plain", "{status: 101}"), []string{"status 200, want 101"}},
		{"a session for an expected refusal", one("path: /chat", "{status: 401}"), []string{"status 101, want 401"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check(t, failures(t, targetAt(t, srv.URL, still()), dir, tc.content), tc.want...)
		})
	}
	t.Run("an answer to another handshake", func(t *testing.T) {
		fails := failures(t, targetAt(t, srv.URL, still()), dir, one("path: /forged", "{status: 101}"))
		if len(fails) != 1 || !strings.HasPrefix(fails[0], "the WebSocket handshake failed: ") || !strings.Contains(fails[0], "Sec-WebSocket-Accept") {
			t.Errorf("failures %q, want one that names Sec-WebSocket-Accept", fails)
		}
	})
	check(t, failures(t, targetAt(t, srv.URL, still()), dir,
		one("path: /chat, subprotocols: [chat.v2, chat.v1], headers: {host: chat.shop.example, X-Tenant: a, authorization: {file: token}, origin: 'https://chat.shop.example'}", "{status: 101}")))
	if host != "chat.shop.example" || got.Get("X-Tenant") != "a" || got.Get("Authorization") != "Bearer s3cr3t" || got.Get("Origin") != "https://chat.shop.example" ||
		got.Get("Sec-Websocket-Protocol") != "chat.v2,chat.v1" || got.Get("Sec-Websocket-Version") != "13" || got.Values("Sec-Websocket-Extensions") != nil {
		t.Errorf("handshake to %s with %v", host, got)
	}
}

// accept writes the answer of a session that c opens, by hand.
func accept(t *testing.T, w http.ResponseWriter, r *http.Request) net.Conn {
	c, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return nil
	}
	sum := sha1.Sum([]byte(r.Header.Get("Sec-Websocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec // G401: RFC 6455 section 4.2.2 fixes the hash
	_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: "+
		base64.StdEncoding.EncodeToString(sum[:])+"\r\n\r\n")
	return c
}

// TestSessionsThatBreakTheProtocol checks what a case says of a target whose
// frames are not those of RFC 6455.
func TestSessionsThatBreakTheProtocol(t *testing.T) {
	for name, tc := range map[string]struct{ frames, want string }{
		"reserved bits":        {"\xc1\x01a", "steps[0]: the session failed before a message came: received header with unexpected rsv bits set"},
		"an unknown opcode":    {"\x83\x01a", "steps[0]: the session failed before a message came: received unknown opcode"},
		"a code of no session": {"\x88\x02\x03\xee", "steps[0]: the session failed before a message came: failed to handle control frame opClose: received invalid close payload"},
		"a cut frame":          {"\x81\x05a", "steps[0]: the target ended the connection without closing the session before a message came"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c := accept(t, w, r); c != nil {
					_, _ = io.WriteString(c, tc.frames)
					if name != "a cut frame" {
						// The case ends the session.
						_, _ = io.Copy(io.Discard, c)
					}
					_ = c.Close()
				}
			}))
			t.Cleanup(srv.Close)
			// The case leaves at once, without the close frame that such a
			// target never sends.
			got := failures(t, targetAt(t, srv.URL, still()), t.TempDir(), sessionCase("/", "[{expect: {text: a}}]", ""))
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
				t.Errorf("failures %q, want the one %q", got, tc.want)
			}
		})
	}
}

// TestSessionsRunBothWays checks that a case answers pings while it waits, and
// reads what the target sends while it sends itself: a target that writes much
// before it reads anything, and the case, would else wait for each other.
func TestSessionsRunBothWays(t *testing.T) {
	const n = 200
	part := strings.Repeat("x", 1<<16)
	base := serveSessions(t, nil, func(ctx context.Context, s session, path string) {
		if path == "/ping" {
			ctx := s.CloseRead(ctx)
			if s.Ping(ctx) == nil {
				s.send(ctx, "ponged")
			}
			<-ctx.Done()
			return
		}
		for range n {
			s.send(ctx, part)
		}
		s.SetReadLimit(-1)
		s.echo(ctx)
	})
	check(t, failures(t, targetAt(t, base, still()), t.TempDir(), sessionCase("/ping", "[{expect: {text: ponged}}]", "")))
	steps := "[{send: {text: '" + strings.Repeat("y", 8<<20) + "'}}" + strings.Repeat(", {expect: {text: "+part+"}}", n) + "]"
	check(t, failures(t, targetAt(t, base, still()), t.TempDir(), sessionCase("/much", steps, "")))
}

// TestSessionsAreBounded checks that a case takes no message larger than its
// bound, and holds no more of those that no step has awaited yet.
func TestSessionsAreBounded(t *testing.T) {
	base := serveSessions(t, nil, func(ctx context.Context, s session, path string) {
		s.send(ctx, strings.Repeat("x", len(path)-1))
		s.echo(ctx)
	})
	const bound = 8
	tg := targetAt(t, base, still())
	tg.held = bound
	check(t, failures(t, tg, t.TempDir(), sessionCase("/12345678", "[{expect: {text: xxxxxxxx}}]", "")))
	check(t, failures(t, tg, t.TempDir(), sessionCase("/123456789", "[{expect: {text: xxxxxxxx}}]", "")), "steps[0] is larger than 8 bytes")
	check(t, failures(t, tg, t.TempDir(), sessionCase("/123456789", "", "{closeCode: 1000}")), "a message larger than 8 bytes came before the target closed it")
}

// usedBody is the connection of a session, which calls use before each read.
type usedBody struct {
	io.ReadWriteCloser
	use func()
}

func (b usedBody) Read(p []byte) (int, error) {
	b.use()
	return b.ReadWriteCloser.Read(p)
}

// TestSessionFault: a panic while the messages of a session are read goes on in the
// case, whose step waits for one, and the session ends at the target.
func TestSessionFault(t *testing.T) {
	ended := make(chan websocket.StatusCode, 1)
	base := serveSessions(t, nil, func(ctx context.Context, s session, _ string) { ended <- s.echo(ctx) })
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	tg := targetAt(t, base, still()).through(roundTripper(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		if err == nil {
			resp.Body = usedBody{ReadWriteCloser: resp.Body.(io.ReadWriteCloser), use: goroutinetest.PanicIn("(*inbox).fill(")}
		}
		return resp, err
	}))
	goroutinetest.Check(t, goroutinetest.Run(t, "the case", func() {
		failures(t, tg, t.TempDir(), sessionCase("/", "[{expect: {text: a}}]", ""))
	})())
	<-ended
}

// TestInbox checks that an inbox holds the messages in their order and at most
// its room of them, one alone aside, that empty messages count too, and that
// what waits for it ends with its context.
func TestInbox(t *testing.T) {
	ctx := t.Context()
	in := newInbox(3 * messageCost)
	msg := func(n int) message { return message{data: make([]byte, n)} }
	put := make(chan error)
	if err := errors.Join(in.put(ctx, msg(0)), in.put(ctx, msg(1))); err != nil {
		t.Fatal(err)
	}
	// They count 64 and 65 bytes of 192: 64 more do not fit until the first
	// one goes.
	go func() { put <- in.put(ctx, msg(0)) }()
	if got, err := in.take(ctx); err != nil || len(got.data) != 0 {
		t.Fatalf("take = %d bytes, %v, want the first message", len(got.data), err)
	}
	if err := <-put; err != nil {
		t.Fatal(err)
	}
	if in.size != 2*messageCost+1 {
		t.Errorf("the inbox counts %d bytes, want %d", in.size, 2*messageCost+1)
	}
	canceled, cancel := context.WithCancelCause(ctx)
	cancel(errTimeout)
	if err := in.put(canceled, msg(messageCost)); !errors.Is(err, errTimeout) {
		t.Errorf("put into a full inbox = %v, want the cause of its context", err)
	}
	if err := in.wait(canceled); !errors.Is(err, errTimeout) || len(in.queue) != 0 {
		t.Errorf("wait = %v with %d messages left, want the cause of its context and none", err, len(in.queue))
	}
	// One message alone may take more than the room.
	if err := in.put(ctx, msg(10*messageCost)); err != nil {
		t.Fatal(err)
	}
	in.end = io.EOF
	if got, err := in.take(ctx); err != nil || len(got.data) != 10*messageCost {
		t.Errorf("take = %d bytes, %v, want the message that came before the end", len(got.data), err)
	}
	if _, err := in.take(ctx); !errors.Is(err, io.EOF) {
		t.Errorf("take after the end = %v, want io.EOF", err)
	}
}

// TestSessionEnds checks what a step and an expected code say of a session
// that has ended, or that the time of the run ends.
func TestSessionEnds(t *testing.T) {
	policy := fmt.Errorf("failed to get reader: received close frame: %w", websocket.CloseError{Code: 1008, Reason: "s3cr3t policy"})
	send := sessionStep{send: true, message: content{as: "text", text: "a"}}
	await := sessionStep{message: content{as: "text", text: "a"}}
	late, cancel := context.WithCancelCause(t.Context())
	cancel(errTimeout)
	for _, tc := range []struct {
		name  string
		late  bool
		end   error
		steps []sessionStep
		code  int
		want  []string
	}{
		{"a message that never comes", true, nil, []sessionStep{await}, 0, []string{"steps[0]: no message within 30s"}},
		{"a close that never comes", true, nil, nil, 1000, []string{"the target did not close the session within 30s"}},
		{"a send after the time", true, net.ErrClosed, []sessionStep{send, await}, 0, []string{"steps[0]: the message was not sent within 30s"}},
		{"a close before a send", false, policy, []sessionStep{send}, 0, []string{`steps[0]: the target closed the session with 1008 "{file: key} policy" before the message was sent`}},
		{"a connection that ended before a send", false, &net.OpError{Op: "read", Err: errors.New("reset")}, []sessionStep{send}, 0, []string{"steps[0]: the target ended the connection without closing the session before the message was sent"}},
		{"the expected close over the last message", false, policy, []sessionStep{send}, 1008, nil},
		{"another close over the last message", false, policy, []sessionStep{send}, 1009, []string{`the target closed the session with 1008 "{file: key} policy", want 1009`}},
		{"the expected close before the last message", false, policy, []sessionStep{send, send}, 1008, []string{`steps[0]: the target closed the session with 1008 "{file: key} policy" before the message was sent`}},
		{"the expected close before a message", false, policy, []sessionStep{await}, 1008, []string{`steps[0]: the target closed the session with 1008 "{file: key} policy" before a message came`}},
		{"a session that fails", false, errors.New("failed to read: s3cr3t bits"), []sessionStep{await}, 0, []string{"steps[0]: the session failed before a message came: {file: key} bits"}},
		{"a session that fails for an expected code", false, errors.New("s3cr3t bits"), nil, 1006, []string{"the session failed before the target closed it: {file: key} bits"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &prepared{
				testCase: &testCase{steps: tc.steps, exp: expect{closeCode: tc.code}}, held: maxHeld,
				secrets: secrets(nil).with("x-key", "s3cr3t", &localFile{text: "key"}),
			}
			in := newInbox(p.held)
			in.end = tc.end
			ctx := t.Context() //nolint:contextcheck // late is the context of other cases.
			if tc.late {
				ctx = late
			}
			var got []string
			for i := range p.steps {
				if got = p.step(ctx, nil, in, i); got != nil {
					break
				}
			}
			if got == nil && tc.code != 0 {
				got = p.checkClose(ctx, in)
			}
			check(t, got, tc.want...)
		})
	}
}

// TestTheTimeEndsASession checks that RequestTimeout ends a session whose
// target says nothing more.
func TestTheTimeEndsASession(t *testing.T) {
	arrived := make(chan struct{})
	base := serveSessions(t, nil, func(ctx context.Context, s session, _ string) {
		_, _, _ = s.Read(ctx)
		arrived <- struct{}{}
		_, _, _ = s.Read(ctx)
	})
	for name, content := range map[string]string{
		"a message that never comes": sessionCase("/", "[{send: {text: a}}, {expect: {text: b}}]", ""),
		"a close that never comes":   sessionCase("/", "[{send: {text: a}}]", "{closeCode: 1000}"),
	} {
		t.Run(name, func(t *testing.T) {
			clk := clocktest.New(epoch())
			advanced := make(chan struct{})
			go func() {
				defer close(advanced)
				<-arrived
				clk.Advance(RequestTimeout)
			}()
			// The time may end the step that sent the message, before the
			// client saw that it was sent.
			if got := failures(t, targetAt(t, base, clk), t.TempDir(), content); len(got) != 1 || !strings.HasSuffix(got[0], " within 30s") {
				t.Errorf("failures %q, want one of the time", got)
			}
			<-advanced
		})
	}
}

// TestRepeatedSessions checks that every run of a websocket case has a session
// of its own.
func TestRepeatedSessions(t *testing.T) {
	served := 0
	base := serveSessions(t, nil, func(ctx context.Context, s session, _ string) {
		// Cases run one after another, so no two sessions come together.
		served++
		s.send(ctx, fmt.Sprintf(`{"left": %d}`, max(0, 3-served)))
		s.echo(ctx)
	})
	got := failures(t, targetAt(t, base, still()), t.TempDir(), caseFileOf(
		"{name: c, protocol: websocket, repeat: 5, request: {path: /}, steps: [{expect: {json: {left: 2}}}]}"))
	check(t, got, "run 2 of 5: steps[0].json.left is 1, want 2")
	if served != 2 {
		t.Errorf("the case opened %d sessions, want 2", served)
	}
}

// TestSecretsStayOutOfSessions checks that no message of a session, and
// neither the header of its handshake, shows what a request header read from a
// file.
func TestSecretsStayOutOfSessions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Key")
		w.Header().Set("X-Echo", key)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx, s := r.Context(), session{c}
		switch r.URL.Path {
		case "/json":
			s.send(ctx, `{"key":"`+key+`","pin":`+key+`}`)
		case "/binary":
			_ = s.Write(ctx, websocket.MessageBinary, []byte("key "+key))
		case "/close":
			_ = c.Close(websocket.StatusPolicyViolation, "bad key "+key)
		default:
			s.send(ctx, "key "+key)
		}
		s.echo(ctx)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	write(t, dir, "key", "123456 \r\n")
	for path, tc := range map[string]struct {
		rest string
		want []string
	}{
		"/text":   {"steps: [{expect: {text: a}}], expect: {headers: {x-echo: b}}", []string{`header x-echo is "{file: key}", want "b"`, `steps[0].text is "key {file: key}", want "a"`}},
		"/json":   {"steps: [{expect: {json: {key: a, pin: 1}}}]", []string{`steps[0].json.key is "{file: key}", want "a"`, `steps[0].json.pin is "{file: key}", want 1`}},
		"/binary": {"steps: [{expect: {base64: AAE=}}]", []string{`steps[0].base64 is "` + base64.StdEncoding.EncodeToString([]byte("key {file: key}")) + `", want "AAE="`}},
		"/close":  {"expect: {closeCode: 1000}", []string{`the target closed the session with 1008 "bad key {file: key}", want 1000`}},
	} {
		t.Run(path, func(t *testing.T) {
			got := failures(t, targetAt(t, srv.URL, still()), dir, caseFileOf(
				"{name: c, protocol: websocket, request: {path: "+path+", headers: {x-key: {file: key}}}, "+tc.rest+"}"))
			if !slices.Equal(got, tc.want) {
				t.Errorf("failures\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}
