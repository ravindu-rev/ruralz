// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/wspeer"
)

// line is the Upstream at the far end of a shared connection, which a test plays as
// it plays the clients of the Route.
type line struct {
	peer
	mux wspeer.Mux
}

// newLine returns the Upstream at the far end conn of a shared connection.
func newLine(t *testing.T, conn net.Conn) line {
	t.Helper()
	p := newPeer(t, conn, false)
	return line{p, wspeer.Mux{Peer: p.Peer}}
}

// wantText reads the envelope of a text message of g.
func (u line) wantText(g *guest, data string) {
	g.l.t.Helper()
	u.mux.WantText(g.id, data)
}

// wantBye reads the envelope that ends the session of g with c.
func (u line) wantBye(g *guest, c Close) {
	g.l.t.Helper()
	u.mux.WantClosed(g.id, int(c.Code), c.Reason)
}

// say sends the text data to g.
func (u line) say(g *guest, data string) {
	g.l.t.Helper()
	u.mux.Say(g.id, data)
}

// sayBytes sends the binary message data to g.
func (u line) sayBytes(g *guest, data []byte) {
	g.l.t.Helper()
	u.mux.SayBytes(g.id, data)
}

// hangUp ends the session of g with code, a JSON number, and reason.
func (u line) hangUp(g *guest, code, reason string) {
	g.l.t.Helper()
	u.mux.Post(`{"type":"close","session":"` + g.id + `","code":` + code + `,"reason":"` + reason + `"}`)
}

// wantWorks has a message go each way between the Upstream and g, the next one
// that either of them gets.
func (u line) wantWorks(g *guest) {
	g.l.t.Helper()
	g.Send(fin|text, "still here?")
	u.wantText(g, "still here?")
	u.say(g, "still here")
	g.Want(fin|text, "still here")
}

// ledger is a buffer budget that notes the most of it that was reserved at once.
type ledger struct {
	*body.Budget
	mu   sync.Mutex
	most int64
	// released, unless it is nil, looks on before bytes go back.
	released func()
}

// newLedger returns a budget of total bytes.
func newLedger(total int64) *ledger { return &ledger{Budget: body.NewBudget(total, nil)} }

// note looks at what is reserved.
func (b *ledger) note() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.most = max(b.most, b.Used())
}

// peak returns the most that was reserved at once.
func (b *ledger) peak() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.most
}

// ReserveStream implements stream.Budget.
func (b *ledger) ReserveStream(n int64, s emit.Stripe) error {
	defer b.note()
	return b.Budget.ReserveStream(n, s)
}

// AwaitStream implements stream.Budget.
func (b *ledger) AwaitStream(ctx context.Context, least, most int64, s emit.Stripe) (int64, error) {
	defer b.note()
	return b.Budget.AwaitStream(ctx, least, most, s)
}

// ReleaseStream implements stream.Budget.
func (b *ledger) ReleaseStream(n int64, s emit.Stripe) {
	if b.released != nil {
		b.released()
	}
	b.Budget.ReleaseStream(n, s)
}

// BesideStream implements stream.Budget.
func (b *ledger) BesideStream(n int64, s emit.Stripe, move func()) {
	b.Budget.BesideStream(n, s, func() {
		b.note()
		move()
	})
}

// desk is an Endpoint that counts the sessions on it.
type desk struct{ sessions atomic.Int64 }

// Identity implements snapshot.SharedEndpoint.
func (*desk) Identity() string { return "10.0.0.1:80" }

// Enter implements snapshot.SharedEndpoint.
func (d *desk) Enter() { d.sessions.Add(1) }

// Leave implements snapshot.SharedEndpoint.
func (d *desk) Leave() { d.sessions.Add(-1) }

// lobbyOptions are what a lobby begins with.
type lobbyOptions struct {
	Settings
	// maxChunk is limits.maxChunkBytes.
	maxChunk int64
	// total is the budget of the sessions, and wire that of the connections.
	total, wire int64
	// window is that of the Upstream's hop.
	window int
	// upstream changes the Node's end of a connection to the Upstream.
	upstream func(net.Conn) net.Conn
	// dial, unless it is nil, is what a leg does before it opens a connection. The
	// dial fails with why when it says so.
	dial func() (why error, fails bool)
}

// lobby is a Route whose sessions share a connection to the Endpoint, with the
// Server of the Node and what a test plays: the clients, the Upstream, and the
// Upstream layer, whose legs open connections over pipes that hold nothing.
type lobby struct {
	t      *testing.T
	o      lobbyOptions
	clk    *clocktest.Fake
	e      *Engine
	server *Server
	// budget has the bytes of the sessions, and wire those of the connections.
	budget, wire *ledger
	// ep is the Endpoint that balancing picks.
	ep *desk
	// lines gets the Upstream's end of each connection, and dials counts them.
	lines chan line
	dials atomic.Int32
	// guests are the requests of the sessions.
	guests sync.WaitGroup
	// log is what the Node logged.
	log bytes.Buffer
}

// newLobby returns a lobby that is empty.
func newLobby(t *testing.T, mods ...func(*lobbyOptions)) *lobby {
	t.Helper()
	l := &lobby{
		t: t, clk: clocktest.New(epoch()), ep: &desk{}, lines: make(chan line, 16),
		o: lobbyOptions{Settings: pipeSettings(), maxChunk: 1 << 20, total: 64 << 20, wire: 64 << 20},
	}
	l.o.Multiplex = true
	for _, m := range mods {
		m(&l.o)
	}
	l.budget, l.wire = newLedger(l.o.total), newLedger(l.o.wire)
	l.e = NewEngine(l.clk)
	l.server = l.e.NewServer(Config{
		Route: "chat-route", Forward: l, Upstreams: map[string]Settings{"chat": l.o.Settings},
		MaxMessage: l.o.maxChunk, Logger: slog.New(slog.NewTextHandler(&l.log, nil)),
	})
	t.Cleanup(func() {
		// The far ends of what a test left are closed by now, which ends it.
		over := make(chan struct{})
		go func() {
			defer close(over)
			l.guests.Wait()
			_ = l.server.Close()
		}()
		await(t, over, "end of the sessions and their connections once the test is over")
		if n, m := l.budget.Used(), l.wire.Used(); n != 0 || m != 0 {
			t.Errorf("%d bytes of the sessions and %d of the connections stay reserved", n, m)
		}
		if n := l.ep.sessions.Load(); n != 0 {
			t.Errorf("the Endpoint has %d sessions left", n)
		}
		if n := l.clk.Pending(); n != 0 {
			t.Errorf("%d timers are left behind", n)
		}
	})
	return l
}

// Forward implements snapshot.Forwarder.
func (l *lobby) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	if err := o.Shares.Admit(ctx, "chat", l.ep); err != nil {
		return nil, err
	}
	place, d, err := o.Shares.Join(ctx, "chat", l.ep)
	if d != nil {
		place, err = l.open(ctx, d)
	}
	if err != nil {
		return nil, err
	}
	return &snapshot.UpstreamResponse{Status: http.StatusSwitchingProtocols, Header: http.Header{}, Body: place, Upstream: "chat", Live: true}, nil
}

// open is the attempt of a leg that opens the connection.
func (l *lobby) open(ctx context.Context, d snapshot.SharedDial) (io.ReadCloser, error) {
	l.dials.Add(1)
	if l.o.dial != nil {
		if why, fails := l.o.dial(); fails {
			d.Fail(why)
			return nil, why
		}
	}
	if _, err := d.Outbound(ctx); err != nil {
		d.Fail(err)
		return nil, err
	}
	near, far := net.Pipe()
	l.lines <- newLine(l.t, far)
	if l.o.upstream != nil {
		near = l.o.upstream(near)
	}
	return d.Open(ctx, &pipeSwitch{Conn: near, window: l.o.window})
}

// line returns the Upstream's end of the connection that a leg opened.
func (l *lobby) line() line {
	l.t.Helper()
	return await(l.t, l.lines, "connection to the Upstream")
}

// waitConns waits until n connections run.
func (l *lobby) waitConns(n int) {
	l.t.Helper()
	s := l.server.share
	waitFor(l.t, "begin or end of a connection", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.conns) == n
	})
}

// conn returns the one connection there is.
func (l *lobby) conn() *shared {
	l.t.Helper()
	l.waitConns(1)
	s := l.server.share
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		return c
	}
	l.t.Fatal("the connection is gone")
	return nil
}

// waitHeard waits until the Node dealt with all that the Upstream sent: the reader
// of the connection answers a ping once it is at the next frame.
func (l *lobby) waitHeard(u line) {
	l.t.Helper()
	u.Send(fin|ping, "")
	u.Want(fin|pong, "")
}

// waitEnvelopes waits until so many envelopes for the Upstream are in hand of the
// connection, of which some wait for their turns and one at most is on its way. An
// envelope of the Upstream counts too, but only once the reader found it: waitHeard
// waits for that one.
func (l *lobby) waitEnvelopes(inHand, waiting int) {
	l.t.Helper()
	c := l.conn()
	waitFor(l.t, "turn of an envelope", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.loop.gate.mu.Lock()
		defer c.loop.gate.mu.Unlock()
		return c.loop.gate.inHand == inHand && c.queue.Len() == waiting
	})
}

// writing reports whether the Node is at a write to the peer of c.
func writing(c *Conn) bool {
	b := &c.out.bound
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.since.IsZero()
}

// waitWrite waits until the Node is at a write to the peer of c.
func (l *lobby) waitWrite(c *Conn) {
	l.t.Helper()
	waitFor(l.t, "write in progress", func() bool { return writing(c) })
}

// pass has d pass on the clock of the Node, once the writes are over that a peer took
// already: on this clock they would else have taken all of that time.
func (l *lobby) pass(d time.Duration) {
	l.t.Helper()
	l.waitEnvelopes(0, 0)
	c := l.conn()
	waitFor(l.t, "end of the writes", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, p := range c.seats {
			if writing(p.session.client) {
				return false
			}
		}
		return !writing(c.conn)
	})
	l.clk.Advance(d)
}

// visit is the request of a session: a snapshot.Call whose Phases change nothing.
type visit struct {
	*call
	owner
	l *lobby
	r *http.Request
	x *filtertest.Exchange
	// policies subscribe to the messages of the session.
	policies policies
	// refused is what LongLived returns, and answer, unless it is nil, what the
	// response Phases leave of the 101.
	refused error
	answer  *snapshot.Reply
	// gone is a client that went away before the response Phases ran.
	gone bool
	// bare is a session in direct mode, whose messages no Policy subscribes to.
	bare   bool
	cancel context.CancelCauseFunc

	// What the Server said is read once it is done.

	// failed is the error that the client got its answer for, and answered says
	// that there was one. asked are the responses that the response Phases got.
	failed   error
	answered bool
	asked    []snapshot.UpstreamResponse
	// status and code are the record of the session, and in and out count its
	// messages.
	status  int
	code    string
	in, out int64
	fault   any
}

// Request implements snapshot.Call.
func (v *visit) Request(context.Context) *http.Request { return v.r }

// Phase implements snapshot.Call.
func (*visit) Phase(context.Context, phase.Phase) *filter.Response { return nil }

// LongLived implements snapshot.Call.
func (v *visit) LongLived(snapshot.LongLived) error { return v.refused }

// Outbound implements snapshot.Call.
func (*visit) Outbound() *snapshot.Outbound { return &snapshot.Outbound{} }

// Stream implements snapshot.Call.
func (v *visit) Stream(o snapshot.StreamConfig) (*stream.Stream, error) {
	switch {
	case v.bare && o.Scratch:
		return stream.Open(stream.Config{Budget: v.l.budget, MaxChunk: v.l.o.maxChunk, Scratch: true})
	case v.bare:
		return nil, nil
	case !o.Always:
		v.l.t.Error("the messages of a multiplexed session are held whole, whoever subscribes to them")
	}
	cfg := stream.Config{Budget: v.l.budget, MaxChunk: v.l.o.maxChunk}
	if v.policies != nil {
		cfg.Chain = v.policies
	}
	return stream.Open(cfg)
}

// Apart implements snapshot.Call.
func (v *visit) Apart(context.Context) (*snapshot.Apart, error) {
	held, err := stream.Open(stream.Config{Budget: v.l.wire, MaxChunk: v.l.o.maxChunk})
	if err != nil {
		return nil, err
	}
	return &snapshot.Apart{Out: &snapshot.Outbound{}, Held: held, Done: func() {}}, nil
}

// Respond implements snapshot.Call.
func (v *visit) Respond(_ context.Context, u *snapshot.UpstreamResponse) (snapshot.Reply, bool) {
	v.asked = append(v.asked, *u)
	switch {
	case v.gone:
		return snapshot.Reply{}, false
	case v.answer != nil:
		return *v.answer, true
	}
	return snapshot.Reply{Status: u.Status, Header: u.Header}, true
}

// Fail implements snapshot.Call.
func (v *visit) Fail(_ context.Context, err error) (snapshot.Reply, bool) {
	v.failed = err
	return snapshot.Reply{}, true
}

// Answer implements snapshot.Call.
func (v *visit) Answer(context.Context) { v.answered = true }

// GoingAway implements snapshot.Call.
func (v *visit) GoingAway() <-chan string { return v.owner.GoingAway() }

// Ended implements snapshot.Call.
func (v *visit) Ended() string { return v.owner.Ended() }

// Messages implements snapshot.Call.
func (v *visit) Messages(in, out int64) { v.in, v.out = in, out }

// Count implements snapshot.Call.
func (*visit) Count(int64, int64) {}

// End implements snapshot.Call.
func (v *visit) End(status int, code string) { v.status, v.code = status, code }

// guest is a client of a lobby with the request of its session.
type guest struct {
	peer
	*visit
	// id names the session in its envelopes.
	id string
	// done is closed once the request is over.
	done chan struct{}
}

// arrive has a client open a session, of which nobody read an envelope yet.
func (l *lobby) arrive(mods ...func(*visit)) *guest {
	l.t.Helper()
	near, far := net.Pipe()
	r := opening(l.t)
	x := &filtertest.Exchange{PathV: "/chat", ReceivedV: filter.Received{Authority: r.Host}}
	v := &visit{
		call: &call{w: &hijack{header: http.Header{}, conn: near}, exchange: x}, l: l, r: r, x: x,
	}
	v.away = make(chan string, 1)
	for _, m := range mods {
		m(v)
	}
	// The end of the test's own context would come before the ends of the
	// connections.
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(l.t.Context()))
	v.cancel = cancel
	g := &guest{peer: newPeer(l.t, far, true), visit: v, done: make(chan struct{})}
	l.guests.Go(func() {
		defer close(g.done)
		defer cancel(nil)
		defer func() {
			v.fault = recover()
			_ = near.Close()
		}()
		l.server.Serve(ctx, v)
	})
	return g
}

// enter is arrive for a session on the connection u, whose open envelope is read.
func (l *lobby) enter(u line, mods ...func(*visit)) *guest {
	l.t.Helper()
	g := l.arrive(mods...)
	g.id = u.mux.WantOpen().Session
	return g
}

// first is enter for the session that opens the connection, which comes with it.
func (l *lobby) first(mods ...func(*visit)) (line, *guest) {
	l.t.Helper()
	g := l.arrive(mods...)
	u := l.line()
	g.id = u.mux.WantOpen().Session
	return u, g
}

// place returns where the session of g sits.
func (g *guest) place() *seat {
	g.l.t.Helper()
	p := g.l.conn().seat([]byte(g.id))
	if p == nil {
		g.l.t.Fatalf("the session %s has no place on the connection", g.id)
	}
	return p
}

// down returns the Node's hop to the client.
func (g *guest) down() *Conn {
	g.l.t.Helper()
	return g.place().session.client
}

// wantOver waits for the end of the request and checks what is recorded.
func (g *guest) wantOver(status Code, code string) {
	t := g.l.t
	t.Helper()
	await(t, g.done, "end of a session")
	if g.status != int(status) || g.code != code || g.fault != nil {
		t.Errorf("the session of a client is recorded with %d %q and the fault %v, want %d %q", g.status, g.code, g.fault, status, code)
	}
}

// leave has the client say goodbye, which the Upstream learns.
func (g *guest) leave(u line) {
	g.l.t.Helper()
	g.bye(CodeNormal, "")
	g.wantGoodbye(Close{Code: CodeNormal})
	u.wantBye(g, Close{Code: CodeNormal})
	g.wantOver(CodeNormal, "")
}

// inPieces returns the frames of an envelope that arrives n bytes at a time.
func inPieces(s string, n int) []byte {
	var b []byte
	first := byte(text)
	for len(s) > n {
		b = append(b, wspeer.Encode(first, []byte(s[:n]), false)...)
		s, first = s[n:], cont
	}
	return append(b, wspeer.Encode(first|fin, []byte(s), false)...)
}
