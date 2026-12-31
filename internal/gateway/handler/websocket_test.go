// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package handler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/handler/handlertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/retire"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/problem"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Tests for docs/architecture/07-multi-protocol.md "WebSocket" of what a direct
// session is to the request it began with: what refuses it, its Phases, its place
// in the share, its end by the Node, and its records. What passes within a session
// is tested in package websocket, and those that share their connections to the
// Upstream are in multiplexed_test.go.

const (
	// chatWrites is the writeTimeout of the Upstream of a chat.
	chatWrites = 10 * time.Second
	// chatMessage is limits.maxChunkBytes, which bounds its messages.
	chatMessage = 1 << 20
)

// opened is the connection a leg of a test opened to an Upstream.
type opened struct {
	net.Conn
	closes atomic.Int32
	// faulty has a read of it panic.
	faulty atomic.Bool
}

// Read implements net.Conn.
func (o *opened) Read(p []byte) (int, error) {
	n, err := o.Conn.Read(p)
	if o.faulty.Load() {
		panic("a fault in the session")
	}
	return n, err
}

// Close implements snapshot.Switched.
func (o *opened) Close() error {
	o.closes.Add(1)
	return o.Conn.Close()
}

// Interrupt implements snapshot.Switched.
func (o *opened) Interrupt() { _ = o.Conn.Close() }

// Window implements snapshot.Switched.
func (*opened) Window() int { return 0 }

// chat is a kit that serves sessions with an Upstream named chat, as the Forwarder
// of its Route.
type chat struct {
	*kit
	snap *snapshot.Snapshot
	// multiplex has the sessions share their connections, which server has.
	multiplex bool
	server    *websocket.Server
	// sessions counts those on shared connections.
	sessions atomic.Int64
	// answer replaces what the Upstream answers a leg with.
	answer func() (*snapshot.UpstreamResponse, error)
	// header is that of the Upstream's 101.
	header http.Header
	// wire opens the two ends of a connection to the Upstream, whose own goes
	// to upstreams.
	wire      func() (near, far net.Conn)
	upstreams chan net.Conn

	mu sync.Mutex
	// seen are the header sections the legs got, and conns the connections
	// they opened.
	seen  []http.Header
	conns []*opened
}

// Identity implements snapshot.SharedEndpoint.
func (*chat) Identity() string { return "10.0.0.1:80" }

// Enter implements snapshot.SharedEndpoint.
func (c *chat) Enter() { c.sessions.Add(1) }

// Leave implements snapshot.SharedEndpoint.
func (c *chat) Leave() { c.sessions.Add(-1) }

// Forward implements snapshot.Forwarder.
func (c *chat) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	if o.Shares != nil {
		if err := o.Shares.Admit(ctx, "chat", c); err != nil {
			return nil, err
		}
		place, d, err := o.Shares.Join(ctx, "chat", c)
		if d != nil {
			place, err = c.open(ctx, d)
		}
		if err != nil {
			return nil, err
		}
		return &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Header: http.Header{}, Body: place, Upstream: "chat", Live: true}, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seen = append(c.seen, o.X.Message().Header().Clone())
	if c.answer != nil {
		return c.answer()
	}
	near, far := c.wire()
	conn := &opened{Conn: near}
	c.conns = append(c.conns, conn)
	c.upstreams <- far
	return &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Header: c.header.Clone(), Body: conn, Upstream: "chat"}, nil
}

// open is the leg that opens a shared connection.
func (c *chat) open(ctx context.Context, d snapshot.SharedDial) (io.ReadCloser, error) {
	out, err := d.Outbound(ctx)
	if err != nil {
		d.Fail(err)
		return nil, err
	}
	res, err := c.Forward(ctx, out)
	if err != nil {
		d.Fail(err)
		return nil, err
	}
	return d.Open(ctx, res.Body.(snapshot.Switched))
}

// legs returns what the legs so far got, and the connections they opened.
func (c *chat) legs() ([]http.Header, []*opened) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.seen), slices.Clone(c.conns)
}

// newChat publishes a Route whose sessions last an hour at most, over pipes,
// which hold nothing.
func newChat(t *testing.T, mod func(*chat), ps ...*snapshot.Policy) *chat {
	t.Helper()
	c := &chat{
		kit:       newKit(t, func(o *kitOptions) { o.start = beyondDeadlines(); o.units = 400 }),
		header:    http.Header{"Upgrade": {"websocket"}, "Connection": {"Upgrade"}},
		wire:      net.Pipe,
		upstreams: make(chan net.Conn, 200),
	}
	if mod != nil {
		mod(c)
	}
	c.server = websocket.NewEngine(c.clk).NewServer(websocket.Config{
		Route: "r", Forward: c, Upstreams: map[string]websocket.Settings{"chat": {WriteTimeout: chatWrites, Multiplex: c.multiplex}},
		MaxMessage: chatMessage, Logger: slog.New(c.logs),
	})
	// It runs once the test closed the far end of every connection.
	t.Cleanup(func() { _ = c.server.Close() })
	c.snap = c.publish(handlertest.Spec{Routes: []handlertest.Route{{
		Name: "r", Protocol: v1alpha1.UpstreamProtocolWebSocket, Upgrade: c.server, Policies: ps, StreamTimeout: time.Hour,
	}}})
	return c
}

// serve serves the chat over real sockets, to its clients and to its Upstream,
// and returns its address.
func (c *chat) serve() string {
	c.t.Helper()
	srv := httptest.NewServer(c.h)
	c.t.Cleanup(srv.Close)
	var lc net.ListenConfig
	ln, err := lc.Listen(c.t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = ln.Close() })
	c.wire = func() (near, far net.Conn) {
		var d net.Dialer
		near, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
		if err != nil {
			panic(err)
		}
		if far, err = ln.Accept(); err != nil {
			panic(err)
		}
		return near, far
	}
	return srv.Listener.Addr().String()
}

// dial sends the opening handshake of a client with the header fields given to
// addr, and returns the answer, with the client when a session begins.
func dial(t *testing.T, addr string, header http.Header) (*wspeer.Peer, *http.Response) {
	t.Helper()
	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return wspeer.Open(t, conn, "/chat?room=7", header)
}

// begin begins a session whose client and Upstream the test plays, over pipes.
func (c *chat) begin() (client, upstream *wspeer.Peer, over <-chan struct{}) {
	c.t.Helper()
	client, over = c.arrive(newPipeWriter())
	return client, wspeer.NewServer(c.t, <-c.upstreams), over
}

// arrive has a client at the far end of w ask for a session. over is closed once the
// handler is through with the request.
func (c *chat) arrive(w *pipeWriter) (client *wspeer.Peer, over <-chan struct{}) {
	c.t.Helper()
	r := httptest.NewRequestWithContext(c.t.Context(), http.MethodGet, "http://api.example/chat", nil)
	for name, v := range map[string]string{
		"Connection": "Upgrade", "Upgrade": "websocket", "Sec-Websocket-Key": wspeer.UpgradeKey, "Sec-Websocket-Version": "13",
	} {
		r.Header[name] = []string{v}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if v := recover(); v != nil && v != http.ErrAbortHandler { //nolint:errorlint // the handler panics with this very value
				panic(v)
			}
		}()
		c.h.ServeHTTP(w, r)
	}()
	c.t.Cleanup(func() {
		ends := []net.Conn{w.conn, w.peer}
		_, conns := c.legs()
		for _, conn := range conns {
			ends = append(ends, conn.Conn)
		}
		for _, conn := range ends {
			_ = conn.Close()
		}
		<-done
	})
	return wspeer.NewClient(c.t, w.peer), done
}

// served waits until the handler is through with every request.
func (c *chat) served() {
	c.t.Helper()
	waitUntil(c.t, "the end of every request", func() bool { return c.units.InUse() == 0 && pins(c.snap) == 0 })
}

// wantIdle fails when the Node still holds something for a session that is over.
func (c *chat) wantIdle() {
	c.t.Helper()
	c.served()
	if places, bytes, timers := c.units.LongLived(), c.budget.Used(), c.clk.Pending(); places != 0 || bytes != 0 || timers != 0 {
		c.t.Errorf("the Node holds %d places in the share, %d bytes and %d timers, want nothing", places, bytes, timers)
	}
}

// wantRecord waits for the only access record and checks the session in it.
func (c *chat) wantRecord(status int, code string, in, out int64) emit.AccessRecord {
	c.t.Helper()
	c.served()
	rec := c.record()
	if rec.Protocol != protoWebSocket || rec.Status != status || rec.Code != code || !rec.Messages || rec.MessagesIn != in || rec.MessagesOut != out || !rec.GatewayDurationSkipped {
		c.t.Errorf("record = %+v, want a websocket session that ended with %d %q after %d messages in and %d out", rec, status, code, in, out)
	}
	return rec
}

// TestWebSocketSession checks a session from its handshake to its records: what
// the leg gets of the request, the 101 with what the Upstream and the response
// Phases put in it, messages both ways, and a goodbye whose code is recorded.
func TestWebSocketSession(t *testing.T) {
	c := newChat(t, func(c *chat) {
		c.header["Sec-Websocket-Protocol"], c.header["X-Up"] = []string{"chat.v2"}, []string{"1"}
	},
		handlertest.Policy("p", phase.ClassCustom, v1alpha1.PolicyTypePlugin, respHeader(), phase.OnRequestHeaders, phase.OnResponse))
	tap := subscribe(t, c.kit)
	client, res := dial(t, c.serve(), http.Header{"Origin": {"https://app.example"}, "Sec-Websocket-Protocol": {"chat.v1, chat.v2"}})
	_ = res.Body.Close()
	upstream := wspeer.NewServer(t, <-c.upstreams)
	for name, want := range map[string]string{
		"Sec-Websocket-Protocol": "chat.v2", "X-Up": "1", "X-Resp": "1", "Upgrade": "websocket", "Connection": "Upgrade",
		"Content-Length": "", "Transfer-Encoding": "", "Sec-Websocket-Extensions": "",
	} {
		if got := res.Header.Get(name); got != want {
			t.Errorf("the 101 has %s %q, want %q", name, got, want)
		}
	}
	if res.Header.Get("Date") == "" {
		t.Error("the 101 has no Date")
	}
	seen, conns := c.legs()
	if h := seen[0]; h.Get("Origin") != "https://app.example" || h.Get("X-Resp") != "1" || h.Get("Sec-Websocket-Protocol") != "chat.v1, chat.v2" {
		t.Errorf("the leg gets the header %v, want that of the client with what the Phases made of it", h)
	}
	if n := c.units.LongLived(); n != 1 {
		t.Errorf("%d sessions in the share, want 1", n)
	}
	client.Send(wspeer.Fin|wspeer.Text, "one")
	upstream.Want(wspeer.Fin|wspeer.Text, "one")
	client.Send(wspeer.Fin|wspeer.Binary, "two")
	upstream.Want(wspeer.Fin|wspeer.Binary, "two")
	upstream.Send(wspeer.Fin|wspeer.Text, "an answer")
	client.Want(wspeer.Fin|wspeer.Text, "an answer")
	c.clk.Advance(3 * time.Second)
	client.Bye(4001, "done")
	client.WantClose(4001, "done")
	upstream.WantGoodbye(4001, "done")
	client.WantEnd()

	// A header takes 2 bytes, 4 more with the key of a client, and a close code 2.
	const in, out = 2*(6+3) + 6 + 2 + 4, 2 + 9 + 2 + 2 + 4
	rec := c.wantRecord(4001, "", 2, 1)
	if rec.RequestBytes != in || rec.ResponseBytes != out || rec.Duration != 3*time.Second || rec.Upstream != "chat" {
		t.Errorf("record = %+v, want 3 s with chat, %d bytes in and %d out", rec, in, out)
	}
	lh, rh := c.plan.ListenerHandles(handlertest.ListenerName), c.plan.RouteHandles("r")
	if v := lh.Sessions[emit.ProtoWebSocket].Values(); !slices.Equal(v, []uint64{uint64(3 * time.Second)}) || len(rh.Duration.Values()) != 0 || len(lh.Gateway.Values()) != 0 {
		t.Errorf("durations = %v of sessions, %v of requests and %v of the Node, want one session of 3 s", v, rh.Duration.Values(), lh.Gateway.Values())
	}
	if s := rh.Requests.Statuses(); !slices.Equal(s, []int{http.StatusSwitchingProtocols}) {
		t.Errorf("requests = %v, want one 101", s)
	}
	<-tap.lines
	if line := tap.String(); !strings.Contains(line, `"messagesIn":2`) || !strings.Contains(line, `"messagesOut":1`) || !strings.Contains(line, `"status":4001`) {
		t.Errorf("tap line %s, want the session's end and its messages", line)
	}
	if conns[0].closes.Load() == 0 {
		t.Error("the connection to the Upstream was not closed")
	}
	c.wantIdle()
}

// TestWebSocketRefused checks what a client gets of an opening handshake no
// session follows, and that the Node holds nothing of it afterwards: neither its
// place in the share nor a connection to the Upstream.
func TestWebSocketRefused(t *testing.T) {
	refuse := handlertest.Policy("p", phase.ClassAdmission, v1alpha1.PolicyTypePlugin, filterFunc(func(context.Context, phase.Phase, filter.Exchange) filter.Result {
		return filter.Reply(&filter.Response{Status: http.StatusTooManyRequests, Code: "RZ-RL-001"})
	}), phase.OnRequestHeaders)
	instead := handlertest.Policy("p", phase.ClassCustom, v1alpha1.PolicyTypePlugin, filterFunc(func(_ context.Context, _ phase.Phase, x filter.Exchange) filter.Result {
		x.ReplaceResponse(&filter.Response{Status: http.StatusConflict, Body: []byte("another time")})
		return filter.Next()
	}), phase.OnResponse)
	for _, tt := range []struct {
		name   string
		header http.Header
		answer func() (*snapshot.UpstreamResponse, error)
		policy *snapshot.Policy
		// before runs once the Route is published.
		before func(*chat)
		status int
		// code is in a problem document, and body is the answer without one.
		code, body string
		fields     http.Header
		// legs is how many ran, each of which opened a connection when opens is
		// set.
		legs  int
		opens bool
	}{
		{name: "no key", header: http.Header{"Sec-Websocket-Key": nil}, status: http.StatusBadRequest, code: codeRejected},
		{
			name: "another version", header: http.Header{"Sec-Websocket-Version": {"8"}}, status: http.StatusUpgradeRequired, code: codeUpgradeRequired,
			fields: http.Header{"Sec-Websocket-Version": {"13"}, "Upgrade": {"websocket"}, "Connection": {"Upgrade"}},
		},
		{name: "a Policy refuses", policy: refuse, status: http.StatusTooManyRequests, code: "RZ-RL-001"},
		{name: "a full share", before: func(c *chat) {
			for c.units.EnterLongLived(handlertest.DefaultLimits().MaxLongLivedPercent) {
				c.t.Cleanup(c.units.LeaveLongLived)
			}
		}, status: http.StatusServiceUnavailable, code: codeFull},
		{name: "no Endpoint", answer: func() (*snapshot.UpstreamResponse, error) {
			return nil, errUpstream("RZ-UP-008")
		}, status: http.StatusServiceUnavailable, code: "RZ-UP-008", legs: 1},
		{name: "the Upstream refuses", answer: func() (*snapshot.UpstreamResponse, error) {
			return textResp(http.StatusForbidden, "members only"), nil
		}, status: http.StatusForbidden, body: "members only", legs: 1},
		{name: "a Policy answers in the place of the 101", policy: instead, status: http.StatusConflict, body: "another time", legs: 1, opens: true},
		{name: "no room for its messages", policy: pass(), before: func(c *chat) {
			for {
				s, err := stream.Open(stream.Config{Budget: c.budget, MaxChunk: 1})
				if err != nil {
					return
				}
				c.t.Cleanup(s.Close)
			}
		}, status: http.StatusServiceUnavailable, code: codeBudget, legs: 1, opens: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var ps []*snapshot.Policy
			if tt.policy != nil {
				ps = append(ps, tt.policy)
			}
			c := newChat(t, func(c *chat) { c.answer = tt.answer }, ps...)
			if tt.before != nil {
				tt.before(c)
			}
			places, held := c.units.LongLived(), c.budget.Used()
			client, res := dial(t, c.serve(), tt.header)
			if client != nil {
				t.Fatal("a session began")
			}
			body, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil || res.StatusCode != tt.status {
				t.Fatalf("the client gets %d %q, %v, want %d", res.StatusCode, body, err, tt.status)
			}
			if d, err := problem.Decode(body); tt.code != "" && (err != nil || d.Code != tt.code) || tt.code == "" && string(body) != tt.body {
				t.Errorf("the client gets %q, want code %q or body %q", body, tt.code, tt.body)
			}
			for name, want := range tt.fields {
				if got := res.Header[name]; !slices.Equal(got, want) {
					t.Errorf("the answer has %s %q, want %q", name, got, want)
				}
			}
			c.served()
			if rec := c.record(); rec.Status != tt.status || rec.Code != tt.code || rec.Protocol != protoHTTP1 || rec.Messages {
				t.Errorf("record = %+v, want an ordinary request that ended with %d %q", rec, tt.status, tt.code)
			}
			seen, conns := c.legs()
			if len(seen) != tt.legs || tt.opens != (len(conns) == 1) {
				t.Errorf("%d legs opened %d connections, want %d and one: %t", len(seen), len(conns), tt.legs, tt.opens)
			}
			if tt.opens {
				upstream := wspeer.NewServer(t, <-c.upstreams)
				upstream.WantClose(1001, "")
				upstream.WantEnd()
			}
			if got, bytes := c.units.LongLived(), c.budget.Used(); got != places || bytes != held {
				t.Errorf("%d places and %d bytes held, want the %d and %d from before", got, bytes, places, held)
			}
		})
	}
}

// TestWebSocketPhases checks the Phases of a session and their order: those of the
// request once, at the upgrade, with onRequestBody for a transform.request, onResponse
// on the 101, onChunk for each message in either direction, and onLog once the session
// is over.
func TestWebSocketPhases(t *testing.T) {
	var phases []string
	c := newChat(t, nil, handlertest.Policy("t", phase.ClassTransform, v1alpha1.PolicyTypeTransformRequest, phaseLog(&phases, "t"), phase.OnRequestBody),
		handlertest.Policy("p", phase.ClassCustom, v1alpha1.PolicyTypePlugin, phaseLog(&phases, "p"),
			phase.OnRequestHeaders, phase.OnRoute, phase.OnResponse, phase.OnChunk, phase.OnLog))
	client, upstream, over := c.begin()
	client.Send(wspeer.Text, "in two ")
	client.Send(wspeer.Fin|wspeer.Continuation, "parts")
	upstream.Want(wspeer.Fin|wspeer.Text, "in two parts")
	upstream.Send(wspeer.Fin|wspeer.Binary, "")
	client.Want(wspeer.Fin|wspeer.Binary, "")
	upstream.Bye(1000, "")
	client.WantGoodbye(1000, "")
	upstream.WantGoodbye(1000, "")
	<-over
	want := []string{"p onRequestHeaders", "t onRequestBody", "p onRoute", "p onResponse", "p onChunk", "p onChunk", "p onLog"}
	if !slices.Equal(phases, want) {
		t.Errorf("Phases ran = %v, want %v", phases, want)
	}
	c.wantRecord(1000, "", 1, 1)
	c.wantIdle()
}

// TestWebSocketPolicyFails checks a message whose Policy cannot decide, in either
// direction: closed, the session ends with 1011 and the code of the Policy; open,
// the message goes on as it came.
func TestWebSocketPolicyFails(t *testing.T) {
	fails := func() *snapshot.Policy {
		return onChunk(func(filter.Chunk) filter.Result { panic("no decision") })
	}
	for name, from := range map[string]func(client, upstream *wspeer.Peer) (from, to *wspeer.Peer){
		"client":   func(client, upstream *wspeer.Peer) (from, to *wspeer.Peer) { return client, upstream },
		"upstream": func(client, upstream *wspeer.Peer) (from, to *wspeer.Peer) { return upstream, client },
	} {
		t.Run(name+" closed", func(t *testing.T) {
			c := newChat(t, nil, fails())
			client, upstream, over := c.begin()
			sender, _ := from(client, upstream)
			sender.Send(wspeer.Fin|wspeer.Text, "a")
			client.WantGoodbye(1011, "")
			upstream.WantGoodbye(1011, "")
			<-over
			if rec := c.record(); rec.Status != 1011 || rec.Code == "" || rec.Code == codeFault {
				t.Errorf("record = %d %q, want 1011 with the code of a Policy that failed", rec.Status, rec.Code)
			}
			c.wantIdle()
		})
		t.Run(name+" open", func(t *testing.T) {
			c := newChat(t, nil, open(fails()))
			client, upstream, over := c.begin()
			sender, receiver := from(client, upstream)
			sender.Send(wspeer.Fin|wspeer.Text, "a")
			receiver.Want(wspeer.Fin|wspeer.Text, "a")
			client.Bye(1000, "")
			upstream.WantGoodbye(1000, "")
			client.WantGoodbye(1000, "")
			<-over
			if rec := c.record(); rec.Status != 1000 || rec.Code != "" {
				t.Errorf("record = %d %q, want 1000", rec.Status, rec.Code)
			}
		})
	}
}

// nodeEnd is an end of a session for a reason its Node has.
type nodeEnd struct {
	name string
	end  func(c *chat)
	// told is the close code both peers get.
	told, status int
	code         string
	// why is the RZ code that an Upstream gets for a reason, where the sessions of
	// many clients share the connection to it.
	why string
}

// nodeEnds returns every nodeEnd there is but a fault.
func nodeEnds() []nodeEnd {
	return []nodeEnd{
		{"its snapshot retires", func(c *chat) { goodbyes(c.kit, c.snap)[codeGrace]() }, 1001, 1001, "", codeGrace},
		{"its Node drains", func(c *chat) { goodbyes(c.kit, c.snap)[codeDrain]() }, 1001, 1001, "", codeDrain},
		{"the Route timeout", func(c *chat) { c.clk.Advance(time.Hour) }, 1001, 1001, "", ""},
		{"the end of the grace period", func(c *chat) {
			ctx, cancel := context.WithCancel(context.WithoutCancel(c.t.Context()))
			retired := make(chan error, 1)
			go func() { retired <- c.holder.Run(ctx) }()
			// A snapshot closes once so many that came after it retired, each
			// with a request of its own.
			for range retire.DefaultK {
				s, rec := c.publish(handlertest.Spec{}), &snapshot.PinnedRequest{}
				c.holder.Pin(0, rec)
				defer c.holder.Unpin(s, 0, rec)
			}
			c.publish(handlertest.Spec{})
			c.clk.Advance(retire.DefaultGrace)
			waitUntil(c.t, "the end of the session", func() bool { return pins(c.snap) == 0 })
			cancel()
			if err := <-retired; err != nil {
				c.t.Errorf("Run: %v", err)
			}
		}, wspeer.None, 1006, codeGrace, codeGrace},
		{"the Drain deadline", func(c *chat) { c.ended(c.t.Context()) }, wspeer.None, 1006, codeDrain, codeDrain},
	}
}

// TestWebSocketEndedByTheNode checks how a session ends for the reasons its Node
// has: what both peers get, and what is recorded.
func TestWebSocketEndedByTheNode(t *testing.T) {
	for _, tt := range nodeEnds() {
		t.Run(tt.name, func(t *testing.T) {
			c := newChat(t, nil)
			client, upstream, over := c.begin()
			client.Send(wspeer.Fin|wspeer.Text, "a")
			upstream.Want(wspeer.Fin|wspeer.Text, "a")
			// Its reader takes this once the write before it is over, which a
			// clock that jumps would find too long.
			client.Send(wspeer.Fin|wspeer.Pong, "")
			tt.end(c)
			client.WantGoodbye(tt.told, "")
			upstream.WantGoodbye(tt.told, "")
			<-over
			c.wantRecord(tt.status, tt.code, 1, 0)
			c.wantIdle()
		})
	}
}

// TestWebSocketStalledClient checks a client that takes nothing for the
// writeTimeout of its Upstream: the session ends then, and the handler's own bound
// of a write, which fails it and with it the connection, leaves the client its time
// to take the message that is on its way and the close frame behind it.
func TestWebSocketStalledClient(t *testing.T) {
	c := newChat(t, nil)
	client, upstream, over := c.begin()
	upstream.Send(wspeer.Fin|wspeer.Text, "late")
	ends := beyondDeadlines().Add(chatWrites)
	if err := c.clk.BlockUntilDue(t.Context(), ends); err != nil {
		t.Fatal(err)
	}
	c.clk.Advance(chatWrites)
	upstream.WantGoodbye(1001, "")
	if err := c.clk.BlockUntilDue(t.Context(), ends.Add(websocket.CloseTimeout)); err != nil {
		t.Fatal(err)
	}
	c.clk.Advance(websocket.CloseTimeout - time.Second)
	client.Want(wspeer.Fin|wspeer.Text, "late")
	client.WantGoodbye(1013, "")
	<-over
	c.wantRecord(1013, "", 0, 1)
	c.wantIdle()
}

// TestWebSocketFault checks a panic on a goroutine of the session, where the
// handler does not see it: the peers are told, and it is logged with the stack it
// came from and counted, as any fault of a request.
func TestWebSocketFault(t *testing.T) {
	c := newChat(t, nil)
	client, upstream, over := c.begin()
	_, conns := c.legs()
	conns[0].faulty.Store(true)
	upstream.Send(wspeer.Fin|wspeer.Text, "a")
	client.WantGoodbye(1011, "")
	upstream.WantGoodbye(1011, "")
	<-over
	if !c.logs.has("request handling panic recovered") || !c.logs.has("(*opened).Read") {
		t.Error("the fault was not logged with the stack of the session's goroutine")
	}
	if codes := c.node.Responses.Codes(); !slices.Equal(codes, []string{codeFault}) {
		t.Errorf("codes counted = %v, want RZ-RT-025", codes)
	}
	c.wantIdle()
}

// heap returns the bytes of the objects that are in use.
func heap() int64 {
	runtime.GC()
	runtime.GC() // what a sync.Pool held goes with the second one
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // G115: no heap is that large.
}

// TestWebSocketLeavesNothing checks that a thousand sessions, fifty at a time and
// ended in every way a peer has, leave the Node with the goroutines and the memory
// it had before.
func TestWebSocketLeavesNothing(t *testing.T) {
	const batches, atOnce = 20, 50
	// perSession is less than the smallest buffer of a hop. The numbers that the
	// kit's metrics keep of a session fit in it, and what the runtime keeps of the
	// goroutines of the busiest moment.
	const perSession = 1 << 10
	c := newChat(t, nil)
	addr := c.serve()
	ways := []func(client, upstream *wspeer.Peer){
		func(client, upstream *wspeer.Peer) {
			client.Bye(1000, "")
			upstream.WantGoodbye(1000, "")
			client.WantGoodbye(1000, "")
		},
		func(client, upstream *wspeer.Peer) {
			upstream.Bye(1000, "")
			client.WantGoodbye(1000, "")
			upstream.WantGoodbye(1000, "")
		},
		func(client, upstream *wspeer.Peer) {
			client.Leave()
			upstream.WantGoodbye(1001, "")
		},
		func(client, upstream *wspeer.Peer) {
			upstream.Leave()
			client.WantGoodbye(1011, "")
		},
	}
	// The peers of a batch are let go of at the end of its subtest.
	batch := func(t *testing.T) {
		var clients, upstreams []*wspeer.Peer
		for range atOnce {
			client, res := dial(t, addr, nil)
			_ = res.Body.Close()
			if client == nil {
				t.Fatalf("a session was refused with %d", res.StatusCode)
			}
			clients, upstreams = append(clients, client), append(upstreams, wspeer.NewServer(t, <-c.upstreams))
		}
		for i, client := range clients {
			client.Send(wspeer.Fin|wspeer.Text, "a")
			upstreams[i].Want(wspeer.Fin|wspeer.Text, "a")
			upstreams[i].Send(wspeer.Text, "b")
			client.Want(wspeer.Text, "b")
			ways[i%len(ways)](client, upstreams[i])
		}
	}
	// settled checks that so many sessions are recorded, and has the test let go of
	// what it keeps of them itself.
	settled := func(sessions int) (goroutines int, bytes int64) {
		c.served()
		if n := len(c.alog.Records()); n != sessions {
			t.Errorf("%d sessions recorded, want %d", n, sessions)
		}
		c.alog.Forget()
		c.tracer.Forget()
		c.mu.Lock()
		c.seen, c.conns = nil, nil
		c.mu.Unlock()
		return runtime.NumGoroutine(), heap()
	}
	t.Run("before", batch)
	goroutines, bytes := settled(atOnce)
	for range batches {
		t.Run("batch", batch)
	}
	waitUntil(t, "the end of every goroutine", func() bool { return runtime.NumGoroutine() <= goroutines })
	if _, after := settled(batches * atOnce); after-bytes > batches*atOnce*perSession {
		t.Errorf("the heap went from %d to %d bytes over %d sessions", bytes, after, batches*atOnce)
	}
	c.wantIdle()
}

// TestServerFault checks that a fault of a Server's own goroutine is
// told apart from the handler's abort: what net/http panics with to end a
// connection goes on as it is.
func TestServerFault(t *testing.T) {
	k := newKit(t)
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(context.Context, snapshot.Call) {
		panic(snapshot.Fault{Value: http.ErrAbortHandler})
	})}})
	if res := k.get("/"); !res.aborted {
		t.Errorf("response = %d, want the abort", res.Code)
	}
	if k.logs.has("request handling panic recovered") {
		t.Error("the abort was logged as a fault")
	}
	k.publish(handlertest.Spec{Routes: []handlertest.Route{callRoute(func(context.Context, snapshot.Call) {
		panic(snapshot.Fault{Value: errors.New("boom"), Stack: []byte("the stack it came from")})
	})}})
	wantProblem(t, k.get("/"), http.StatusInternalServerError, codeFault)
	if !k.logs.has("the stack it came from") {
		t.Error("the fault was logged with another stack than its own")
	}
}
