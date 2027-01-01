// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"time"

	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// assumedStreams is how many requests share a connection until one of
	// them shows that the server allows fewer. RFC 9114 section 6.1 asks a
	// server to allow at least 100.
	assumedStreams = 100
	// limitMemory is how long the pool remembers that a server allowed fewer.
	limitMemory = time.Minute
	// streamWait is how long a request waits at a server's stream limit
	// before it takes another connection.
	streamWait = 5 * time.Millisecond
	// uploadGrace is how long after a response a server may take to refuse
	// the rest of a request it does not read.
	uploadGrace = time.Second
	// maxTries is how often a request is sent, the first time included, when
	// new connections close before they give it a stream or the server rejects
	// it unprocessed.
	maxTries = 3
)

// Options are the settings of a Pool; every field but Fault is required.
type Options struct {
	Clock clock.Clock
	// Dial opens a connection. Its context carries the values of the request
	// that asked for the connection, not its cancellation: it ends when the
	// pool is closed and nobody waits for the connection any more.
	Dial func(ctx context.Context) (*Conn, error)
	// Track is called for each connection the pool opened. What it returns
	// is what httptrace reports to the requests on the connection, and is
	// closed once the connection ended.
	Track func(c net.Conn) net.Conn
	// IdleTimeout closes a connection this long after its last request.
	IdleTimeout time.Duration
	// Fault hears of a panic on a goroutine of a connection, which ends that
	// connection alone: the requests on it fail as when the network does, and those
	// that wait for one that opens as when nobody takes it
	// (docs/architecture/03-data-plane.md "Goroutines"). nil hears nothing.
	Fault func(goroutine.Fault)
}

// errFault is why a connection did not open when the Node itself failed.
var errFault = errors.New("a fault of the Node")

// Pool sends requests to one Endpoint over the QUIC connections it opens,
// shares and closes: an http.RoundTripper, safe for concurrent use.
//
// Requests share the oldest connection that has room, and a connection is
// opened only when none has. A server's stream limit opens another connection,
// as in net/http's HTTP/2, but quic-go tells nobody the limit, so the pool
// learns it: a request that got no stream within [streamWait] was not sent,
// takes another connection, and leaves the number of streams its connection
// did reach as the limit for a while. A request alone on its connection waits
// for the server instead, which gives a new stream only after it took note of
// the end of an old one.
type Pool struct {
	clk   clock.Clock
	open  func(ctx context.Context) (*Conn, error)
	track func(c net.Conn) net.Conn
	idle  time.Duration
	fault func(goroutine.Fault)
	// probe holds httptrace's context key, so an exchange can answer it.
	probe context.Context

	mu sync.Mutex
	// members are the connections that take requests, oldest first.
	members []*member
	dials   []*dialing
	// waiters are the requests without a connection, in order. No member has
	// room for one of them.
	waiters []*waiter
	// limit is the server's stream limit as learned, valid until limitEnd.
	limit    int
	limitEnd time.Time
}

// member is one connection of a pool. The pool's mutex guards all but conn
// and tracked.
type member struct {
	conn    *Conn
	tracked net.Conn
	// placed counts the requests that hold a place on the connection, until
	// their response and their body ended, and running those of them whose
	// response has not: without one the connection is idle.
	placed, running int
	// streams counts the requests that got a stream, and most is the most
	// there were at once.
	streams, most int
	// full is set while the server gives no further stream: from the moment
	// a request moved away until one that got a stream gives it back.
	full bool
	// leaving is set once the connection takes no request any more; it
	// closes when the last response ended.
	leaving bool
	// rest is the idle timer, and restEnd when it is due.
	rest    clock.Timer
	restEnd time.Time
}

// dialing is a connection being opened.
type dialing struct {
	cancel context.CancelFunc
	// planned counts the waiters that count on the connection.
	planned int
}

// waiter is a request without a connection.
type waiter struct {
	// not are the connections that it does not take.
	not []*member
	// got receives its grant, once.
	got  chan grant
	dial *dialing
}

// grant is a place on a connection, or why there is none.
type grant struct {
	m *member
	// reused reports a connection that gave a request a stream before, and
	// alone that it carries no other request.
	reused, alone bool
	err           error
}

// NewPool returns a Pool without a connection.
func NewPool(o Options) *Pool {
	if o.Fault == nil {
		o.Fault = func(goroutine.Fault) {}
	}
	return &Pool{
		clk: o.Clock, open: o.Dial, track: o.Track, idle: o.IdleTimeout, fault: o.Fault,
		probe: httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{}),
	}
}

// RoundTrip implements http.RoundTripper. It sends the request again only when
// the server did not process it, and then on another connection: the
// connection ended or was closing before the request got a stream, or the
// server rejected the request (H3_REQUEST_REJECTED) and its body can be read
// again. Any other failure is the caller's to judge. A panic on a goroutine of
// the request goes on here. The body of the request must allow a Close beside a
// Read, and the body of the response must be closed.
func (p *Pool) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	body := req.Body
	if body == http.NoBody {
		body = nil
	}
	// not are the connections on which the request was sent for nothing.
	var not []*member
	for {
		g, err := p.place(ctx, not)
		if err != nil {
			closeBody(body)
			return nil, err
		}
		x := newExchange(p, g, req, body)
		resp, err := x.roundTrip() //nolint:contextcheck // the exchange holds the request, whose context this is.
		if err == nil {
			return resp, nil
		}
		again := false
		fault, panicked := errors.AsType[goroutine.Fault](err)
		switch {
		case ctx.Err() != nil, panicked:
		case isHandshake(err) && (x.got() || !g.reused):
			// The server refuses the request's own connection, as it would the
			// next one. A refusal that a request finds on a connection that
			// others have used came to them, maybe before the request did.
		case x.state.Load() == moved, !x.got() && g.reused:
			// Every such failure takes a connection, or the place on it, away
			// from the pool; the next one is another.
			again = true
		case !x.got(), isRejected(err) && (body == nil || req.GetBody != nil):
			not = append(not, g.m)
			again = len(not) < maxTries
		}
		switch {
		case !x.wrote && !again:
			closeBody(body)
		case x.wrote && again && body != nil:
			body, err = req.GetBody()
			again = err == nil
		}
		if panicked {
			fault.Raise()
		}
		if !again {
			return nil, err
		}
	}
}

// closeBody closes the body of a request that was not sent.
func closeBody(body io.Closer) {
	if body != nil {
		_ = body.Close()
	}
}

// isHandshake reports that the server refused the connection's handshake after
// the fact, so another connection opened at that time would end the same way.
func isHandshake(err error) bool {
	_, ok := errors.AsType[*HandshakeError](err)
	return ok
}

// isRejected reports that the server did not process the request (RFC 9114
// section 4.1.1).
func isRejected(err error) bool {
	e, ok := errors.AsType[*http3.Error](err)
	return ok && e.Remote && e.ErrorCode == http3.ErrCodeRequestRejected
}

// CloseIdleConnections closes the connections without a request and gives up
// the ones being opened that nobody waits for.
func (p *Pool) CloseIdleConnections() {
	for _, m := range p.dropIdle() {
		_ = m.conn.Close()
	}
}

// dropIdle takes the connections without a request out of the pool, and gives
// up the ones being opened that nobody waits for.
func (p *Pool) dropIdle() (idle []*member) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range slices.Clone(p.members) {
		if m.running == 0 {
			p.dropLocked(m)
			idle = append(idle, m)
		}
	}
	p.dials = slices.DeleteFunc(p.dials, func(d *dialing) bool {
		if d.planned == 0 {
			d.cancel()
		}
		return d.planned == 0
	})
	return idle
}

// place returns a place for one more request on a connection that is none of
// not, waiting for one to have room or to open.
func (p *Pool) place(ctx context.Context, not []*member) (grant, error) {
	if ctx.Err() != nil {
		return grant{}, context.Cause(ctx)
	}
	g, w := p.ask(ctx, not)
	if w == nil {
		return g, nil
	}
	select {
	case g := <-w.got:
		return g, g.err
	case <-ctx.Done():
		p.unplace(w)
		return grant{}, context.Cause(ctx)
	}
}

// ask returns a place on a connection that has room, or the waiter that waits
// for one.
func (p *Pool) ask(ctx context.Context, not []*member) (grant, *waiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m := p.roomLocked(not); m != nil {
		return p.takeLocked(m), nil
	}
	w := &waiter{not: not, got: make(chan grant, 1)}
	p.planLocked(ctx, w)
	p.waiters = append(p.waiters, w)
	return grant{}, w
}

// unplace takes back what a waiter that left was given or promised.
func (p *Pool) unplace(w *waiter) {
	p.mu.Lock()
	i := slices.Index(p.waiters, w)
	if i >= 0 {
		p.unwaitLocked(i)
	}
	p.mu.Unlock()
	if i < 0 {
		// The grant came in the same moment.
		if g := <-w.got; g.err == nil {
			p.settle(&exchange{p: p, m: g.m}, true, true)
		}
	}
}

// limitLocked returns how many requests share a connection.
func (p *Pool) limitLocked() int {
	if p.limit > 0 && p.clk.Now().Before(p.limitEnd) {
		return p.limit
	}
	p.limit = 0
	return assumedStreams
}

// roomLocked returns the oldest connection that has room and is none of not, or
// nil. One that ended in this moment fails the request before it is sent.
func (p *Pool) roomLocked(not []*member) *member {
	limit := p.limitLocked()
	for _, m := range p.members {
		if !m.full && m.placed < limit && !slices.Contains(not, m) {
			return m
		}
	}
	return nil
}

// takeLocked gives a request a place on m.
func (p *Pool) takeLocked(m *member) grant {
	if m.rest != nil {
		m.rest.Stop()
	}
	g := grant{m: m, reused: m.most > 0, alone: m.placed == 0}
	m.placed++
	m.running++
	return g
}

// planLocked makes w count on a connection being opened, a new one when the
// others are spoken for.
func (p *Pool) planLocked(ctx context.Context, w *waiter) {
	limit := p.limitLocked()
	for _, d := range p.dials {
		if d.planned < limit {
			d.planned++
			w.dial = d
			return
		}
	}
	dctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	w.dial = &dialing{cancel: cancel, planned: 1}
	p.dials = append(p.dials, w.dial)
	go p.run(dctx, w.dial)
}

// unwaitLocked takes the waiter at i off the list.
func (p *Pool) unwaitLocked(i int) *waiter {
	w := p.waiters[i]
	p.waiters = slices.Delete(p.waiters, i, i+1)
	w.dial.planned--
	return w
}

// serveLocked gives the waiters the places there are.
func (p *Pool) serveLocked() {
	for i := 0; i < len(p.waiters) && p.roomLocked(nil) != nil; {
		m := p.roomLocked(p.waiters[i].not)
		if m == nil {
			// The room is on connections that this one does not take.
			i++
			continue
		}
		p.unwaitLocked(i).got <- p.takeLocked(m)
	}
}

// run opens the connection of d and stays with it until it ended, which a panic
// ends too.
func (p *Pool) run(ctx context.Context, d *dialing) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		p.fault(f)
		p.refuse(d, &net.OpError{Op: "dial", Net: "udp", Err: errFault})
	})
	defer d.cancel()
	c, err := p.open(ctx)
	if err != nil {
		p.refuse(d, err)
		return
	}
	d.cancel()
	m := &member{conn: c}
	defer p.end(m)
	if p.join(ctx, d, m) {
		<-c.ended()
	}
}

// refuse gives up d, a connection that did not open because of err, and tells
// the requests that count on it, of which there are none once it was open.
func (p *Pool) refuse(d *dialing, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dials = slices.DeleteFunc(p.dials, func(o *dialing) bool { return o == d })
	for i := 0; i < len(p.waiters); {
		if p.waiters[i].dial != d {
			i++
			continue
		}
		p.unwaitLocked(i).got <- grant{err: err}
	}
}

// join has m, the connection that d opened, take requests, those that wait
// first. It reports false when CloseIdleConnections gave the connection up
// meanwhile.
func (p *Pool) join(ctx context.Context, d *dialing, m *member) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.dials, d)
	if i < 0 {
		return false
	}
	p.dials = slices.Delete(p.dials, i, i+1)
	m.tracked = p.track(m.conn)
	p.members = append(p.members, m)
	p.serveLocked()
	for _, w := range p.waiters {
		if w.dial == d {
			// Others came first on the new connection.
			p.planLocked(ctx, w)
		}
	}
	p.restLocked(m)
	return true
}

// end lets go of the connection of m, which takes no request any more.
func (p *Pool) end(m *member) {
	defer func() {
		if m.tracked != nil {
			_ = m.tracked.Close()
		}
	}()
	defer m.conn.release()
	defer func() { _ = m.conn.Close() }()
	p.drop(m)
}

// broke ends the connection of m after a panic on a goroutine that served it.
func (p *Pool) broke(m *member, f goroutine.Fault) {
	p.fault(f)
	_ = m.conn.Close()
}

// dropLocked takes m out of the pool: it gets no request any more.
func (p *Pool) dropLocked(m *member) {
	m.leaving = true
	if m.rest != nil {
		m.rest.Stop()
	}
	p.members = slices.DeleteFunc(p.members, func(o *member) bool { return o == m })
}

// drop takes m out of the pool, and reports whether its last response ended.
func (p *Pool) drop(m *member) (idle bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropLocked(m)
	return m.running == 0
}

// leave takes m out of the pool and closes it once its last response ended.
func (p *Pool) leave(m *member) {
	if p.drop(m) {
		_ = m.conn.Close()
	}
}

// restLocked starts the idle time of a connection without a request; it
// reports that the connection is to be closed instead.
func (p *Pool) restLocked(m *member) (shut bool) {
	if m.running > 0 || m.leaving {
		return m.running == 0
	}
	m.restEnd = p.clk.Now().Add(p.idle)
	if m.rest == nil {
		m.rest = p.clk.AfterFunc(p.idle, func() { p.expire(m) })
	} else {
		m.rest.Reset(p.idle)
	}
	return false
}

// expire closes a connection whose idle time is over.
func (p *Pool) expire(m *member) {
	defer goroutine.Catch(func(f goroutine.Fault) { p.broke(m, f) })
	if p.rested(m) {
		_ = m.conn.Close()
	}
}

// rested takes m out of the pool when its idle time is over, and reports whether
// it is.
func (p *Pool) rested(m *member) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m.running > 0 || m.leaving || p.clk.Now().Before(m.restEnd) {
		return false
	}
	p.dropLocked(m)
	return true
}

// began counts x's stream.
func (p *Pool) began(x *exchange) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := x.m
	x.counted = true
	m.streams++
	m.most = max(m.most, m.streams)
}

// refused records that the server gave x no stream while others hold theirs:
// what they reached is its limit.
func (p *Pool) refused(x *exchange) {
	p.mu.Lock()
	defer p.mu.Unlock()
	x.m.full = true
	p.limit = max(x.m.most, 1)
	p.limitEnd = p.clk.Now().Add(limitMemory)
}

// settle takes back what x holds of its connection: its response once that is
// over, and its place once its body is too.
func (p *Pool) settle(x *exchange, response, body bool) {
	if p.settled(x, response, body) {
		_ = x.m.conn.Close()
	}
}

// settled is settle but for the end of the connection: it reports that the
// connection is to be closed.
func (p *Pool) settled(x *exchange, response, body bool) (shut bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := x.m
	if response && !x.answered {
		x.answered = true
		m.running--
	}
	x.uploaded = x.uploaded || body
	if x.answered && x.uploaded && !x.returned {
		x.returned = true
		m.placed--
		if x.counted {
			m.streams--
		}
		if x.counted || m.placed == 0 {
			m.full = false
		}
		p.serveLocked()
	}
	return p.restLocked(m)
}
