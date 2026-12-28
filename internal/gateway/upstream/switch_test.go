// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests of the legs to a websocket Upstream
// (docs/architecture/07-multi-protocol.md "Session lifecycle"): each attempt
// is an opening handshake of its own, and a valid 101 hands the connection to
// the leg's caller (snapshot.Switched).

// chatUpstream returns a websocket Upstream named chat.
func chatUpstream(addrs ...string) *v1alpha1.Upstream {
	u := newUpstream("chat", addrs...)
	u.Spec.Protocol = v1alpha1.UpstreamProtocolWebSocket
	return u
}

// compressed turns on the permessage-deflate of u.
func compressed(u *v1alpha1.Upstream) *v1alpha1.Upstream {
	u.Spec.WebSocket = &v1alpha1.UpstreamWebSocket{Compression: ptr(true)}
	return u
}

// switching is a handler that answers each handshake as RFC 6455 has a server
// do, once edit changed the answer (nil changes nothing), and hands the
// connection to serve; nil closes it when the peer does.
func switching(edit func(h http.Header), serve func(c io.ReadWriteCloser)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h[handshake.FieldConnection] = []string{handshake.Upgrade}
		h[handshake.FieldUpgrade] = []string{handshake.Token}
		h[handshake.FieldAccept] = []string{handshake.Accept(r.Header.Get(handshake.FieldKey))}
		if edit != nil {
			edit(h)
		}
		w.WriteHeader(http.StatusSwitchingProtocols)
		c, brw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		conn := &peerConn{Reader: brw.Reader, Writer: c, Closer: c}
		if serve == nil {
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		serve(conn)
	}
}

// peerConn is the Endpoint's end of a switched connection.
type peerConn struct {
	*bufio.Reader
	io.Writer
	io.Closer
}

func (c *peerConn) Read(p []byte) (int, error)  { return c.Reader.Read(p) }
func (c *peerConn) Write(p []byte) (int, error) { return c.Writer.Write(p) }

// echo returns every byte.
func echo(c io.ReadWriteCloser) { _, _ = io.Copy(c, struct{ io.Reader }{c}) }

// inOrder starts two loopback Upstreams, the first of which gets a leg's first
// attempt.
func inOrder(t *testing.T, first, second http.HandlerFunc) (a, b *server) {
	t.Helper()
	srvs, slots := orderedServers(t, 2)
	slots[0].Store(&first)
	slots[1].Store(&second)
	return srvs[0], srvs[1]
}

// upgrading returns the exchange of a client's handshake that offers the
// subprotocols chat.v1 and chat.v2 and an extension.
func upgrading(path string) filter.Exchange {
	x := exchange(http.MethodGet, path)
	x.Hdr[handshake.FieldConnection] = []string{"keep-alive, Upgrade"}
	x.Hdr[handshake.FieldUpgrade] = []string{"websocket"}
	x.Hdr[handshake.FieldVersion] = []string{"13"}
	x.Hdr[handshake.FieldKey] = []string{"dGhlIHNhbXBsZSBub25jZQ=="}
	x.Hdr[handshake.FieldProtocol] = []string{"chat.v1, chat.v2"}
	x.Hdr[handshake.FieldExtensions] = []string{"permessage-deflate; client_max_window_bits, x-webkit-deflate-frame"}
	return x
}

// switchedOf returns the connection of the leg's 101.
func switchedOf(t *testing.T, r *snapshot.UpstreamResponse, err error) snapshot.Switched {
	t.Helper()
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	c, ok := r.Body.(snapshot.Switched)
	if !ok || r.Status != http.StatusSwitchingProtocols {
		t.Fatalf("Leg = %d with a %T, want a 101 with its connection", r.Status, r.Body)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// roundTrip checks that c echoes a message of its own.
func roundTrip(t *testing.T, c io.ReadWriter) {
	t.Helper()
	const msg = "over the switched connection"
	if _, err := io.WriteString(c, msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	b := make([]byte, len(msg))
	if _, err := io.ReadFull(c, b); err != nil || string(b) != msg {
		t.Fatalf("read %q, %v; want the echo", b, err)
	}
}

// TestHandshakeOfAnAttempt checks what an attempt to a websocket Upstream
// asks for: a handshake of this hop, whatever the client's said, with a key of
// its own and the extension of the Upstream's own settings alone, the client's
// subprotocols, no content, and every other field as on any leg.
func TestHandshakeOfAnAttempt(t *testing.T) {
	for name, tc := range map[string]struct {
		u     func(addrs ...string) *v1alpha1.Upstream
		offer []string
	}{
		"without compression": {u: chatUpstream},
		"with compression":    {u: func(addrs ...string) *v1alpha1.Upstream { return compressed(chatUpstream(addrs...)) }, offer: []string{handshake.Offer}},
	} {
		t.Run(name, func(t *testing.T) {
			var bodies atomic.Value
			srv := bodyServer(t, &bodies, switching(nil, echo))
			f := newFixture(t)
			s := f.compile(nil, Config{Upstream: tc.u(srv.addr)})
			o := outbound(upgrading("/chat?room=1"), nil)
			o.Body = gatedBody(t, "a body nobody defines")
			r, err := f.upstream(s, "chat").Leg(t.Context(), o, Target{})
			roundTrip(t, switchedOf(t, r, err))
			got := srv.last()
			for field, want := range map[string][]string{
				handshake.FieldConnection: {"Upgrade"},
				handshake.FieldUpgrade:    {"websocket"},
				handshake.FieldVersion:    {"13"},
				handshake.FieldProtocol:   {"chat.v1, chat.v2"},
				handshake.FieldExtensions: tc.offer,
				"Traceparent":             {injected},
				"X-Forwarded-For":         {"203.0.113.7"},
			} {
				if v := got.Header[field]; !slices.Equal(v, want) {
					t.Errorf("%s = %q, want %q", field, v, want)
				}
			}
			if key := got.Header.Get(handshake.FieldKey); !handshake.ValidKey(key) || key == "dGhlIHNhbXBsZSBub25jZQ==" {
				t.Errorf("key = %q, want one of the attempt's own", key)
			}
			if b, _ := bodies.Load().(string); got.Method != http.MethodGet || got.ContentLength != 0 || b != "" {
				t.Errorf("%s with %d bytes of content (%q), want a GET without any", got.Method, got.ContentLength, b)
			}
			if h := r.Header; h[handshake.FieldAccept] != nil || h[handshake.FieldUpgrade] != nil || h[handshake.FieldConnection] != nil {
				t.Errorf("the 101 kept the fields of its hop: %v", h)
			}
		})
	}
}

// TestHandshakeIsNotAPolicysToChange checks that onUpstreamRequest and the
// signing hook see the handshake the attempt sends, and that no Policy can
// break it: whatever one does to the handshake's own fields, the Endpoint gets
// them as they were, while the subprotocols and every other field are what the
// Policy made of them.
func TestHandshakeIsNotAPolicysToChange(t *testing.T) {
	srv := newServer(t, switching(nil, echo))
	f := newFixture(t)
	s := f.compile(nil, Config{Upstream: chatUpstream(srv.addr)})
	for name, replace := range map[string]bool{"edited in place": false, "replaced request": true} {
		t.Run(name, func(t *testing.T) {
			var seen, signed string
			h := &hooks{
				onRequest: func(leg *filter.Leg) *filter.Response {
					r := leg.Request
					seen = r.Header.Get(handshake.FieldKey)
					if replace {
						r = r.Clone(r.Context())
						leg.Request = r
					}
					r.Header.Del("Upgrade")
					r.Header.Del("Connection")
					r.Header.Set("Sec-WebSocket-Key", "none")
					r.Header.Set("Sec-WebSocket-Version", "8")
					r.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate")
					r.Header.Set("Sec-WebSocket-Protocol", "chat.v2")
					r.Header.Set("X-Policy", "yes")
					return nil
				},
				onSign: func(leg *filter.Leg) *filter.Response {
					signed = leg.Request.Header.Get(handshake.FieldKey)
					return nil
				},
			}
			r, err := f.upstream(s, "chat").Leg(t.Context(), outbound(upgrading("/chat"), h), Target{})
			roundTrip(t, switchedOf(t, r, err))
			got := srv.last().Header
			key := got.Get(handshake.FieldKey)
			if !handshake.ValidKey(key) || seen != key || signed != key {
				t.Errorf("the Endpoint got the key %q, onUpstreamRequest saw %q and the signer %q; want one valid key", key, seen, signed)
			}
			if got.Get("Upgrade") != "websocket" || got.Get("Connection") != "Upgrade" || got.Get(handshake.FieldVersion) != "13" || got[handshake.FieldExtensions] != nil {
				t.Errorf("the Endpoint got the handshake %v", got)
			}
			if got.Get(handshake.FieldProtocol) != "chat.v2" || got.Get("X-Policy") != "yes" {
				t.Errorf("the Endpoint got %v, want the Policy's subprotocol and field", got)
			}
		})
	}
}

// TestSwitchedLeg checks the leg of a valid 101: its Body carries the bytes
// of both directions and says what compression the handshake agreed on, no
// body Phase runs, since a connection is no body, and the attempt, with its
// bulkhead slot, its in-flight count, its connection and its span, lasts until
// the connection is closed and ends once.
func TestSwitchedLeg(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer string
		window int
	}{
		{name: "without compression"},
		{name: "compression", answer: "permessage-deflate; server_no_context_takeover; client_no_context_takeover", window: 15},
		{name: "a smaller window", answer: "permessage-deflate; server_no_context_takeover; client_max_window_bits=9", window: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ended := make(chan struct{})
			srv := newServer(t, switching(func(h http.Header) {
				h[handshake.FieldProtocol] = []string{"chat.v2"}
				h["Set-Cookie"] = []string{"a=1", "b=2"}
				if tc.answer != "" {
					h[handshake.FieldExtensions] = []string{tc.answer}
				}
			}, func(c io.ReadWriteCloser) {
				defer close(ended)
				echo(c)
			}))
			f := newFixture(t)
			met := newMetrics()
			s := f.compile(nil, Config{Upstream: compressed(chatUpstream(srv.addr)), Metrics: met.m})
			up := f.upstream(s, "chat")
			h := &hooks{}
			r, err := up.Leg(t.Context(), outbound(upgrading("/chat"), h), Target{})
			c := switchedOf(t, r, err)
			roundTrip(t, c)
			if c.Window() != tc.window {
				t.Errorf("Window = %d, want %d", c.Window(), tc.window)
			}
			if r.Header.Get(handshake.FieldProtocol) != "chat.v2" || len(r.Header["Set-Cookie"]) != 2 || r.Header[handshake.FieldExtensions] != nil {
				t.Errorf("header = %v, want the Endpoint's without its extensions", r.Header)
			}
			if r.Leg != nil || r.Endpoint != srv.addr || r.Upstream != "chat" || r.Attempts != 1 {
				t.Errorf("response = %+v", r)
			}
			if want := []string{`begin chat ""`, "request 1 " + srv.addr, "headers 1 101", "end"}; !slices.Equal(h.list(), want) {
				t.Errorf("leg Phases = %q, want %q", h.list(), want)
			}
			held := func() [4]int64 {
				return [4]int64{int64(up.rt.res.Bulkhead().InFlight()), met.pool[emit.PoolActive].get(), met.duration.n.Load(), int64(len(f.tracer.list()))}
			}
			if got := held(); got != [4]int64{1, 1, 0, 0} {
				t.Errorf("slots, active connections, durations and spans of an open session = %v, want 1 1 0 0", got)
			}
			for range 2 {
				_ = c.Close()
			}
			<-ended
			if got := held(); got != [4]int64{0, 0, 1, 1} {
				t.Errorf("slots, active connections, durations and spans of a closed session = %v, want 0 0 1 1", got)
			}
			if n := met.pool[emit.PoolIdle].get(); n != 0 {
				t.Errorf("%d idle connections, want none: a session's is not used again", n)
			}
			if sp := f.tracer.list()[0]; sp.status != http.StatusSwitchingProtocols || sp.errType != "" {
				t.Errorf("span = %+v, want the 101", sp)
			}
		})
	}
}

// TestSwitchedConnectionOutlivesItsPool checks that a session keeps its
// connection when the pool of its attempt is retired, because its Endpoint or
// TLS setting left, and that the pool closes for good with the session.
func TestSwitchedConnectionOutlivesItsPool(t *testing.T) {
	srv := newServer(t, switching(nil, echo))
	f := newFixture(t)
	met := newMetrics()
	up := f.upstream(f.compile(nil, Config{Upstream: chatUpstream(srv.addr), Metrics: met.m}), "chat")
	r, err := up.Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
	c := switchedOf(t, r, err)
	st, ok := up.rt.lookup(srv.addr)
	if !ok {
		t.Fatal("no Endpoint state")
	}
	p := up.rt.poolFor(st, up.tls)
	p.done()
	p.retire()
	roundTrip(t, c)
	if active, idle := met.connections(); active != 1 || idle != 0 {
		t.Errorf("%d connections active and %d idle in a retired pool with a session, want 1 and 0", active, idle)
	}
	_ = c.Close()
	if active, idle := met.connections(); active != 0 || idle != 0 {
		t.Errorf("%d connections active and %d idle after the session, want none", active, idle)
	}
	if p.take() {
		t.Error("the retired pool takes another attempt after its last one")
	}
}

// TestSwitchedLegWaitsForItsMessages checks that a leg whose Policies
// subscribe to the messages goes on as the response's Leg, and that closing
// the connection does not end it: a Policy may be at a message then. Its end
// ends the attempt's span, the parent of the onChunk spans.
func TestSwitchedLegWaitsForItsMessages(t *testing.T) {
	srv := newServer(t, switching(nil, echo))
	f := newFixture(t)
	s := f.compile(nil, Config{Upstream: chatUpstream(srv.addr)})
	h := &hooks{keep: true}
	r, err := f.upstream(s, "chat").Leg(t.Context(), outbound(upgrading("/chat"), h), Target{})
	c := switchedOf(t, r, err)
	if r.Leg == nil || !slices.Contains(h.list(), "keep 1 101 under 1") {
		t.Fatalf("the leg did not go on: %q", h.list())
	}
	_ = c.Close()
	if r.Leg.Ended() || len(f.tracer.list()) != 0 {
		t.Error("closing the connection ended the leg under its Policies")
	}
	r.Leg.End(t.Context())
	if evs, spans := h.list(), f.tracer.list(); evs[len(evs)-1] != "end" || len(spans) != 1 || spans[0].status != http.StatusSwitchingProtocols {
		t.Errorf("leg calls %q, ended spans %+v", evs, spans)
	}
}

// TestSwitchedInterrupt checks that Interrupt ends a read and a write that
// wait for an Endpoint which sends and reads nothing, over cleartext and under
// a TLS session, whose goodbye the same Endpoint would hold up.
func TestSwitchedInterrupt(t *testing.T) {
	for _, secure := range []bool{false, true} {
		t.Run(map[bool]string{false: "cleartext", true: "tls"}[secure], func(t *testing.T) {
			release := make(chan struct{})
			defer close(release)
			h := switching(nil, func(io.ReadWriteCloser) { <-release })
			f := newFixture(t)
			u := chatUpstream()
			var secrets secretStore
			var srv *server
			if secure {
				srv = newTLSServer(t, h)
				u.Spec.TLS = &v1alpha1.UpstreamTLS{CACertificate: &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: caRef().Name}}}
				secrets = caStore(srv.Server)
			} else {
				srv = newServer(t, h)
			}
			u.Spec.Endpoints = []v1alpha1.Endpoint{{Address: srv.addr}}
			s := f.compile(secrets, Config{Upstream: u})
			r, err := f.upstream(s, "chat").Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
			c := switchedOf(t, r, err)
			read, wrote := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := c.Read(make([]byte, 16))
				read <- err
			}()
			var sent atomic.Int64
			go func() {
				b := make([]byte, 4<<10)
				for {
					n, err := c.Write(b)
					sent.Add(int64(n))
					if err != nil {
						wrote <- err
						return
					}
				}
			}()
			// The write fills the buffers of both kernels and then waits.
			waitFor(t, "a write that waits", func() bool {
				n := sent.Load()
				time.Sleep(20 * time.Millisecond)
				return n > 0 && n == sent.Load()
			})
			c.Interrupt()
			for what, ch := range map[string]chan error{"read": read, "write": wrote} {
				select {
				case err := <-ch:
					if err == nil || errors.Is(err, io.EOF) {
						t.Errorf("the %s ended with %v, want the cut", what, err)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("the %s goes on", what)
				}
			}
			_ = c.Close()
			c.Interrupt() // nothing to cut any more
		})
	}
}

// TestInvalid101IsAFailedAttempt checks that a 101 which does not answer the
// attempt's handshake is no response: the attempt fails as a protocol error,
// of kind reset, its connection closes, and the leg goes on to another
// Endpoint as after any connection reset.
func TestInvalid101IsAFailedAttempt(t *testing.T) {
	for name, edit := range map[string]func(h http.Header){
		"no Upgrade field":            func(h http.Header) { delete(h, handshake.FieldUpgrade) },
		"another protocol":            func(h http.Header) { h[handshake.FieldUpgrade] = []string{"h2c"} },
		"no Connection field":         func(h http.Header) { delete(h, handshake.FieldConnection) },
		"no accept value":             func(h http.Header) { delete(h, handshake.FieldAccept) },
		"another key's accept value":  func(h http.Header) { h[handshake.FieldAccept] = []string{handshake.Accept(handshake.NewKey())} },
		"a subprotocol nobody wants":  func(h http.Header) { h[handshake.FieldProtocol] = []string{"chat.v3"} },
		"an extension nobody offered": func(h http.Header) { h[handshake.FieldExtensions] = []string{"permessage-deflate"} },
	} {
		t.Run(name, func(t *testing.T) {
			closed := make(chan struct{})
			bad, good := inOrder(t, switching(edit, func(c io.ReadWriteCloser) {
				defer close(closed)
				_, _ = io.Copy(io.Discard, c)
			}), switching(nil, echo))
			f := newFixture(t)
			met := newMetrics()
			s := f.compile(nil, Config{Upstream: chatUpstream(bad.addr, good.addr), Metrics: met.m})
			h := &hooks{}
			r, err := f.upstream(s, "chat").Leg(t.Context(), outbound(upgrading("/chat"), h), Target{})
			roundTrip(t, switchedOf(t, r, err))
			signaled(t, "the end of the refused connection", closed)
			if got := met.attempts.list(); !slices.Equal(got, []string{"reset", "101"}) || r.Endpoint != good.addr {
				t.Errorf("attempts = %q ending at %s, want a reset, then the other Endpoint", got, r.Endpoint)
			}
			if !slices.Contains(h.list(), "headers 1 error reset") {
				t.Errorf("leg Phases = %q, want onUpstreamResponseHeaders with the error kind", h.list())
			}
			if a, b := bad.last().Header.Get(handshake.FieldKey), good.last().Header.Get(handshake.FieldKey); a == b {
				t.Errorf("both attempts sent the key %q, want one each", a)
			}
		})
	}
	t.Run("on the last attempt", func(t *testing.T) {
		bad := newServer(t, switching(func(h http.Header) { delete(h, handshake.FieldAccept) }, nil))
		f := newFixture(t)
		u := chatUpstream(bad.addr)
		u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
		s := f.compile(nil, Config{Upstream: u})
		_, err := f.upstream(s, "chat").Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
		var le *LegError
		if !errors.As(err, &le) || le.Kind != resilience.KindReset || codeOf(err) != "RZ-UP-004" {
			t.Errorf("Leg = %v, want RZ-UP-004 of kind reset", err)
		}
	})
}

// TestUnasked101IsAFailedAttempt checks that a 101 is no response of an http
// Upstream, whose requests ask for no upgrade, on a leg and on a mirror's
// copy: the attempt fails and its connection closes.
func TestUnasked101IsAFailedAttempt(t *testing.T) {
	closed := make(chan struct{}, 2)
	srv := newServer(t, switching(nil, func(c io.ReadWriteCloser) {
		_, _ = io.Copy(io.Discard, c)
		closed <- struct{}{}
	}))
	f := newFixture(t)
	met := newMetrics()
	u := newUpstream("orders", srv.addr)
	u.Spec.Retries = &v1alpha1.Retries{Attempts: ptr[int32](0)}
	s := f.compile(nil, Config{Upstream: u, Metrics: met.m})
	_, err := f.upstream(s, "orders").Leg(t.Context(), outbound(upgrading("/"), nil), Target{})
	if codeOf(err) != "RZ-UP-004" || !errors.Is(err, errUnasked) {
		t.Errorf("Leg = %v, want RZ-UP-004 for the unasked 101", err)
	}
	signaled(t, "the end of the leg's connection", closed)
	if h := srv.last().Header; h[handshake.FieldUpgrade] != nil || h[handshake.FieldConnection] != nil {
		t.Errorf("the attempt asked for an upgrade: %v", h)
	}
	err = s.Mirror(t.Context(), "orders", &snapshot.MirrorCopy{Request: mirrorRequest(http.MethodGet, ""), Deadline: epoch().Add(15 * time.Second)})
	if !errors.Is(err, errUnasked) {
		t.Errorf("Mirror = %v, want the unasked 101 refused", err)
	}
	signaled(t, "the end of the mirror's connection", closed)
	if got := met.attempts.list(); !slices.Equal(got, []string{"reset", "reset"}) {
		t.Errorf("attempts = %q, want two resets", got)
	}
}

// TestRefusedHandshakeIsAnyResponse checks an Endpoint that answers a
// handshake with something else than 101: the leg returns it as every
// response, with its body Phase, and retries what retryOn says.
func TestRefusedHandshakeIsAnyResponse(t *testing.T) {
	busy, srv := inOrder(t, status(http.StatusServiceUnavailable, "busy"), func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "who are you")
	})
	f := newFixture(t)
	met := newMetrics()
	s := f.compile(nil, Config{Upstream: chatUpstream(busy.addr, srv.addr), Metrics: met.m})
	h := &hooks{}
	r, err := f.upstream(s, "chat").Leg(t.Context(), outbound(upgrading("/chat"), h), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if _, ok := r.Body.(snapshot.Switched); ok || r.Status != http.StatusUnauthorized || r.Header.Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("Leg = %d %v with a %T", r.Status, r.Header, r.Body)
	}
	if b := readAll(t, r); b != "who are you" || !slices.Contains(h.list(), "body 401") {
		t.Errorf("body %q, leg Phases %q", b, h.list())
	}
	if got := met.attempts.list(); !slices.Equal(got, []string{"503", "401"}) {
		t.Errorf("attempts = %q, want the 503 retried", got)
	}
}

// TestRetriedSwitchClosesItsConnection checks a 101 that retryOn has the leg
// give up: its connection is closed at once, with nothing read from it, and
// when the retry cannot start the leg returns it, connection and all.
func TestRetriedSwitchClosesItsConnection(t *testing.T) {
	again := celtest.Program(t, celtest.At(expr.PlaceRetryOn), `response != null && response.status == 101 && attempt == 1`)
	later := func(h http.Header) { h["Retry-After"] = []string{"1"} }
	t.Run("retried", func(t *testing.T) {
		closed := make(chan struct{})
		first, second := inOrder(t, switching(nil, func(c io.ReadWriteCloser) {
			defer close(closed)
			_, _ = io.WriteString(c, "a message nobody reads")
			_, _ = io.Copy(io.Discard, c)
		}), switching(nil, echo))
		f := newFixture(t)
		met := newMetrics()
		s := f.compile(nil, Config{Upstream: chatUpstream(first.addr, second.addr), RetryOn: again, Metrics: met.m})
		r, err := f.upstream(s, "chat").Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
		roundTrip(t, switchedOf(t, r, err))
		signaled(t, "the end of the first connection", closed)
		if r.Endpoint != second.addr || r.Attempts != 2 || met.pool[emit.PoolActive].get() != 1 {
			t.Errorf("Leg = %s after %d attempts with %d connections, want the second alone", r.Endpoint, r.Attempts, met.pool[emit.PoolActive].get())
		}
	})
	t.Run("returned", func(t *testing.T) {
		srv := newServer(t, switching(later, echo))
		f := newFixture(t)
		u := chatUpstream(srv.addr)
		u.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{MaxConnections: ptr[int32](1), MaxPendingRequests: ptr[int32](0)}
		s := f.compile(nil, Config{Upstream: u, RetryOn: again})
		up := f.upstream(s, "chat")
		ch := goLeg(t.Context(), up, outbound(upgrading("/chat"), nil))
		sleeping(t, f)
		// Another session takes the one slot during the retry delay.
		if err := up.rt.res.Bulkhead().Acquire(t.Context(), &up.res.Bulkhead); err != nil {
			t.Fatal(err)
		}
		defer up.rt.res.Bulkhead().Release()
		f.clk.Advance(time.Second)
		res := await(t, ch)
		roundTrip(t, switchedOf(t, res.r, res.err))
		if res.r.Attempts != 1 || srv.hits.Load() != 1 {
			t.Errorf("%d attempts, %d handshakes; want the first alone", res.r.Attempts, srv.hits.Load())
		}
	})
}

// TestWebSocketUpstreamSpeaksHTTP1 checks that a websocket Upstream over TLS
// offers HTTP/1.1 alone, the version whose connections switch protocols
// (docs/architecture/07-multi-protocol.md "Upstream HTTP versions"), to an
// Endpoint that prefers HTTP/2, and that an http Upstream of the same name in
// the next Revision, on the same Endpoint, has a pool of its own.
func TestWebSocketUpstreamSpeaksHTTP1(t *testing.T) {
	srv := newTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			switching(nil, echo)(w, r)
			return
		}
		_, _ = io.WriteString(w, r.Proto) //nolint:gosec // G705: the answer of a test's server.
	})
	f := newFixture(t)
	tls := &v1alpha1.UpstreamTLS{CACertificate: &v1alpha1.SecretValue{SecretRef: v1alpha1.SecretRef{Provider: v1alpha1.SecretProviderFile, Name: caRef().Name}}}
	u := chatUpstream(srv.addr)
	u.Spec.TLS = tls
	a := f.compile(caStore(srv.Server), Config{Upstream: u})
	r, err := f.upstream(a, "chat").Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
	roundTrip(t, switchedOf(t, r, err))
	if got := srv.last(); got.ProtoMajor != 1 || got.TLS == nil {
		t.Errorf("handshake over %s, want HTTP/1.1 over TLS", got.Proto)
	}
	u = newUpstream("chat", srv.addr)
	u.Spec.TLS = tls
	b := f.compile(caStore(srv.Server), Config{Upstream: u})
	r, err = f.upstream(b, "chat").Leg(t.Context(), outbound(exchange(http.MethodGet, "/"), nil), Target{})
	if err != nil {
		t.Fatalf("Leg: %v", err)
	}
	if got := readAll(t, r); got != "HTTP/2.0" {
		t.Errorf("the http Upstream spoke %s, want HTTP/2.0", got)
	}
}

// TestSwitchedLegCountsForTheBreaker checks that a session's leg counts for
// the breaker when its handshake ends, by its 101, and not at its own end.
func TestSwitchedLegCountsForTheBreaker(t *testing.T) {
	srv := newServer(t, switching(nil, echo))
	for name, tc := range map[string]struct {
		failureWhen string
		state       resilience.State
	}{
		"a success by default":    {`error != null`, resilience.StateClosed},
		"a failure if configured": {`response != null && response.status == 101`, resilience.StateOpen},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			u := chatUpstream(srv.addr)
			u.Spec.CircuitBreaker = &v1alpha1.CircuitBreaker{ConsecutiveFailures: ptr[int32](1)}
			s := f.compile(nil, Config{Upstream: u, FailureWhen: celtest.Program(t, celtest.At(expr.PlaceFailureWhen), tc.failureWhen)})
			up := f.upstream(s, "chat")
			for range resilience.BreakerMinimumLegs {
				r, err := up.Leg(t.Context(), outbound(upgrading("/chat"), nil), Target{})
				switchedOf(t, r, err)
			}
			if st := up.rt.res.Breaker().State(); st != tc.state {
				t.Errorf("breaker = %v with %d sessions open, want %v", st, resilience.BreakerMinimumLegs, tc.state)
			}
		})
	}
}
