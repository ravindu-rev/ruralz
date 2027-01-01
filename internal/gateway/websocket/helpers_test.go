// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// Tests for docs/architecture/07-multi-protocol.md "WebSocket". The far ends of
// a session's hops are Peers of package wspeer, which frame and mask with code of
// their own, and compression is checked against compress/flate alone.

const (
	kib = 1 << 10
	// watchdog is the real time after which a test that waits for what does not
	// come fails. Nothing else depends on it.
	watchdog = wspeer.Watchdog
)

// First bytes of frames.
const (
	fin    = wspeer.Fin
	rsv1   = wspeer.Compressed
	cont   = wspeer.Continuation
	text   = wspeer.Text
	binry  = wspeer.Binary
	closes = wspeer.Close
	ping   = wspeer.Ping
	pong   = wspeer.Pong
)

// epoch is the start of the fake clock.
func epoch() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }

// frame is a frame a test reads or expects.
type frame = wspeer.Frame

// frames reads every frame of b.
func frames(t *testing.T, b []byte) []frame {
	t.Helper()
	r := bytes.NewReader(b)
	var out []frame
	for r.Len() > 0 {
		f, err := wspeer.Decode(r)
		if err != nil {
			t.Fatalf("frame %d of %x: %v", len(out), b, err)
		}
		out = append(out, f)
	}
	return out
}

// wantFrames fails when got is not the frames want, each written as its first
// byte and payload.
func wantFrames(t *testing.T, got []frame, want ...frame) {
	t.Helper()
	same := slices.EqualFunc(got, want, func(a, b frame) bool {
		return a.First == b.First && bytes.Equal(a.Payload, b.Payload)
	})
	if !same {
		t.Errorf("frames %v, want %v", got, want)
	}
}

// sent is a frame a test expects.
func sent(first byte, payload string) frame { return frame{First: first, Payload: []byte(payload)} }

// peer is the far end of a hop.
type peer struct{ *wspeer.Peer }

// newPeer returns the far end conn of a hop, a client or an Upstream.
func newPeer(t *testing.T, conn net.Conn, client bool) peer {
	t.Helper()
	if client {
		return peer{wspeer.NewClient(t, conn)}
	}
	return peer{wspeer.NewServer(t, conn)}
}

// bye sends the close frame that says code and reason.
func (p peer) bye(code Code, reason string) { p.Bye(int(code), reason) }

// wantAway reads the close frame of a Node that goes away, and does not answer it.
func (p peer) wantAway() { p.WantClose(int(CodeGoingAway), "") }

// wantGoodbye reads the close frame c and answers it as a peer does, the zero c
// being a connection that ends without one.
func (p peer) wantGoodbye(c Close) { p.WantGoodbye(int(c.Code), c.Reason) }

// await returns what comes on ch.
func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	timer := time.NewTimer(watchdog)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

// waitFor waits until cond holds, which goroutines the test started bring
// about.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(watchdog); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("no %s", what)
		}
		runtime.Gosched()
	}
}

// hijack is the response writer of a request whose connection a Server takes
// over.
type hijack struct {
	header http.Header
	status int
	body   strings.Builder
	conn   net.Conn
	// early is what the client sent behind its handshake.
	early string
	fail  error
}

// Header implements http.ResponseWriter.
func (h *hijack) Header() http.Header { return h.header }

// WriteHeader implements http.ResponseWriter.
func (h *hijack) WriteHeader(status int) { h.status = status }

// Write implements http.ResponseWriter.
func (h *hijack) Write(b []byte) (int, error) { return h.body.Write(b) }

// Hijack implements http.Hijacker.
func (h *hijack) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h.fail != nil {
		return nil, nil, h.fail
	}
	br := bufio.NewReader(io.MultiReader(strings.NewReader(h.early), h.conn))
	if h.early != "" {
		if _, err := br.Peek(len(h.early)); err != nil {
			return nil, nil, err
		}
	}
	return h.conn, bufio.NewReadWriter(br, bufio.NewWriter(h.conn)), nil
}

// call is the request of a session. What a test does not expect of its Server
// panics.
type call struct {
	snapshot.Call
	w *hijack
	// refuse is the code Commit reports, and exchange what it is refused with.
	refuse   string
	exchange filter.Exchange
	reply    snapshot.Reply
	protocol int
	aborted  bool
}

// Writer implements snapshot.Call.
func (c *call) Writer() http.ResponseWriter { return c.w }

// Exchange implements snapshot.Call.
func (c *call) Exchange() filter.Exchange { return c.exchange }

// Commit implements snapshot.Call.
func (c *call) Commit(r snapshot.Reply) string {
	c.reply = r
	if c.refuse == "" {
		for name, v := range r.Header {
			c.w.header[name] = slices.Clone(v)
		}
	}
	return c.refuse
}

// CountAs implements snapshot.Call.
func (c *call) CountAs(protocol int) { c.protocol = protocol }

// Abort implements snapshot.Call.
func (c *call) Abort() { c.aborted = true }

// Problem implements snapshot.Call.
func (c *call) Problem(code string) *filter.Response {
	d, _ := errcode.Lookup(code)
	return &filter.Response{Status: d.Status, Code: code}
}

// opening returns an opening handshake with the header fields given, name and
// value in turn.
func opening(t *testing.T, fields ...string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://node.example/chat", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	r.Header = http.Header{
		"Connection": {"Upgrade"}, "Upgrade": {"websocket"},
		"Sec-Websocket-Key": {wspeer.UpgradeKey}, "Sec-Websocket-Version": {"13"},
	}
	for field := range slices.Chunk(fields, 2) {
		r.Header.Add(field[0], field[1])
	}
	return r
}

// switched returns the reply of an Upstream that switched, with the header
// fields given.
func switched(fields ...string) snapshot.Reply {
	h := http.Header{}
	for i := 0; i < len(fields); i += 2 {
		h.Add(fields[i], fields[i+1])
	}
	return snapshot.Reply{Status: http.StatusSwitchingProtocols, Header: h}
}

// pipeSettings are those of a hop unless a test wants others.
func pipeSettings() Settings { return Settings{WriteTimeout: 30 * time.Second} }

// clientHop returns the hop to a client, over a pipe that holds nothing, and
// the client. With compression in s the client offers it.
func clientHop(t *testing.T, e *Engine, s Settings) (*Conn, peer) {
	t.Helper()
	near, far := net.Pipe()
	return clientHopOver(t, e, s, near), newPeer(t, far, true)
}

// clientHopOver is clientHop for the connection near.
func clientHopOver(t *testing.T, e *Engine, s Settings, near net.Conn) *Conn {
	t.Helper()
	c := &call{w: &hijack{header: http.Header{}, conn: near}}
	r := opening(t)
	if s.Compression {
		r = opening(t, "Sec-WebSocket-Extensions", "permessage-deflate")
	}
	conn, ok := e.Accept(c, r, switched(), s)
	if !ok || c.aborted || c.w.status != http.StatusSwitchingProtocols {
		t.Fatalf("Accept = %v, %t with status %d", conn, ok, c.w.status)
	}
	t.Cleanup(func() { _ = near.Close() })
	return conn
}

// pipeSwitch is a connection a leg opened, over a pipe.
type pipeSwitch struct {
	net.Conn
	window int
	closes atomic.Int32
}

// Close implements snapshot.Switched.
func (p *pipeSwitch) Close() error {
	p.closes.Add(1)
	return p.Conn.Close()
}

// Interrupt implements snapshot.Switched.
func (p *pipeSwitch) Interrupt() { _ = p.Conn.Close() }

// Window implements snapshot.Switched.
func (p *pipeSwitch) Window() int { return p.window }

// legs is a Forwarder that answers every leg with res and err.
type legs struct {
	res  *snapshot.UpstreamResponse
	err  error
	seen []*snapshot.Outbound
}

// Forward implements snapshot.Forwarder.
func (l *legs) Forward(_ context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	l.seen = append(l.seen, o)
	return l.res, l.err
}

// upstreamHop returns the hop to an Upstream, over a pipe that holds nothing,
// and the Upstream. Messages are compressed in a window of so many bits, 0 for
// a hop without compression.
func upstreamHop(t *testing.T, e *Engine, s Settings, window int) (*Conn, peer) {
	t.Helper()
	near, far := net.Pipe()
	return upstreamHopOver(t, e, s, window, near), newPeer(t, far, false)
}

// upstreamHopOver is upstreamHop for the connection near.
func upstreamHopOver(t *testing.T, e *Engine, s Settings, window int, near net.Conn) *Conn {
	t.Helper()
	sw := &pipeSwitch{Conn: near, window: window}
	f := &legs{res: &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Body: sw, Upstream: "chat"}}
	conn, res, err := e.Dial(t.Context(), f, &snapshot.Outbound{}, func(string) Settings { return s })
	if err != nil || conn == nil || res != f.res {
		t.Fatalf("Dial = %v, %v, %v", conn, res, err)
	}
	t.Cleanup(func() { _ = near.Close() })
	return conn
}

// owner is who may end a test's session from outside.
type owner struct {
	away chan string
	mu   sync.Mutex
	code string
}

// GoingAway implements Owner.
func (o *owner) GoingAway() <-chan string { return o.away }

// Ended implements Owner.
func (o *owner) Ended() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.code
}

// end has Ended return code.
func (o *owner) end(code string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.code = code
}

// budget is a buffer budget without an end.
type budget struct{}

// ReserveStream implements stream.Budget.
func (budget) ReserveStream(int64, emit.Stripe) error { return nil }

// AwaitStream implements stream.Budget.
func (budget) AwaitStream(_ context.Context, _, most int64, _ emit.Stripe) (int64, error) {
	return most, nil
}

// ReleaseStream implements stream.Budget.
func (budget) ReleaseStream(int64, emit.Stripe) {}

// BesideStream implements stream.Budget.
func (budget) BesideStream(_ int64, _ emit.Stripe, move func()) { move() }

// policies are the onChunk subscribers of a session as one function.
type policies func(c filter.Chunk) error

// Run implements stream.Chain.
func (p policies) Run(_ context.Context, c *stream.Chunk) error { return p(c) }

// Close implements stream.Chain.
func (policies) Close() {}

// rigOptions are what a test's session begins with.
type rigOptions struct {
	Settings
	// window is that of the Upstream's hop.
	window int
	// policies subscribe to the messages, which have maxChunk bytes at most, and
	// budget has their memory, that of a budget without an end unless it is set.
	policies policies
	maxChunk int64
	budget   stream.Budget
	// tasks run beside the two directions.
	tasks []Task
	// client and upstream change the Node's ends of the connections, and clock its
	// clock.
	client, upstream func(net.Conn) net.Conn
	clock            func(clock.Clock) clock.Clock
}

// rig is a direct session whose client and Upstream a test drives.
type rig struct {
	t                *testing.T
	clk              *clocktest.Fake
	e                *Engine
	owner            *owner
	up, down         *Conn
	client, upstream peer
	in, out          *relay
	session          *Session
	// cancel ends the request's context with a cause.
	cancel context.CancelCauseFunc
	// done gets how the session ended, and fault what it panicked with.
	done  chan End
	fault chan any
}

// newRig starts a session.
func newRig(t *testing.T, mods ...func(*rigOptions)) *rig {
	t.Helper()
	o := rigOptions{Settings: pipeSettings(), maxChunk: 1 << 20, budget: budget{}}
	for _, m := range mods {
		m(&o)
	}
	r := &rig{t: t, clk: clocktest.New(epoch()), owner: &owner{away: make(chan string, 1)}, done: make(chan End, 1), fault: make(chan any, 1)}
	r.e = NewEngine(r.clk)
	if o.clock != nil {
		r.e = NewEngine(o.clock(r.clk))
	}
	near, far := net.Pipe()
	if o.upstream != nil {
		near = o.upstream(near)
	}
	r.up, r.upstream = upstreamHopOver(t, r.e, o.Settings, o.window, near), newPeer(t, far, false)
	near, far = net.Pipe()
	if o.client != nil {
		near = o.client(near)
	}
	r.down, r.client = clientHopOver(t, r.e, o.Settings, near), newPeer(t, far, true)
	r.in, r.out = &relay{from: r.down, to: r.up}, &relay{from: r.up, to: r.down}
	cfg := stream.Config{Budget: o.budget, MaxChunk: o.maxChunk, Scratch: o.policies == nil}
	if o.policies != nil {
		cfg.Chain = o.policies
	}
	s, err := stream.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if in, out := s.Half(stream.ToUpstream), s.Half(stream.ToClient); s.Subscribed() {
		r.in.half, r.out.half = in, out
	} else {
		r.in.scratch, r.out.scratch = in, out
	}
	// The end of the test's own context would come before the hard end that
	// the cleanup below gives a session that is left.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(t.Context()))
	r.cancel = cancel
	t.Cleanup(func() { cancel(nil) })
	r.session = r.e.NewSession(r.down, r.up, r.owner)
	over := make(chan struct{})
	go func() {
		defer close(over)
		defer func() {
			if v := recover(); v != nil {
				r.fault <- v
			}
		}()
		r.done <- r.session.Run(ctx, append([]Task{r.in.run, r.out.run}, o.tasks...)...)
	}()
	t.Cleanup(func() {
		// A test that failed leaves a session behind, which ends hard.
		r.owner.end("RZ-RT-016")
		cancel(nil)
		await(t, over, "end of the session once its test is over")
		if n := r.clk.Pending(); n != 0 {
			t.Errorf("the session left %d timers behind", n)
		}
	})
	return r
}

// wantEnd waits for the end of the session and checks what is recorded.
func (r *rig) wantEnd(status Code, code string) {
	r.t.Helper()
	if e := await(r.t, r.done, "end of the session"); e.Status != status || e.Code != code {
		r.t.Errorf("the session ended with %d %q, want %d %q", e.Status, e.Code, status, code)
	}
}

// waitTimer waits until the session armed a timer due d after the epoch.
func (r *rig) waitTimer(d time.Duration) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.t.Context(), watchdog)
	defer cancel()
	if err := r.clk.BlockUntilDue(ctx, epoch().Add(d)); err != nil {
		r.t.Fatalf("no timer due %v after the start: %v", d, err)
	}
}

// deflated returns msg compressed as the payload of a message, without the
// four bytes permessage-deflate takes off.
func deflated(t *testing.T, msg []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := flate.NewWriter(&b, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(msg); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{0, 0, 0xff, 0xff})
}

// inflated returns what the payload p of a compressed message holds.
func inflated(t *testing.T, p []byte) []byte {
	t.Helper()
	r := flate.NewReader(io.MultiReader(bytes.NewReader(p), strings.NewReader("\x00\x00\xff\xff\x01\x00\x00\xff\xff")))
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("the payload %x does not decompress: %v", p, err)
	}
	return b
}

// noise returns n bytes nothing compresses, the same for every call with the
// same seed.
func noise(seed, n int) []byte {
	b := make([]byte, n)
	r := rand.NewChaCha8([32]byte{byte(seed)}) //nolint:gosec // G115: a small number.
	_, _ = r.Read(b)
	return b
}
