// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"context"
	"errors"
	"math"
	"net"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/experimental"
	"google.golang.org/grpc/mem"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// maxTries is how often a call is sent, the first time included, when the
	// connections it is given close before the server takes notice of it.
	maxTries = 3
	// streamWindow is how many bytes of its messages a server may send ahead of
	// what was read of a stream, the least grpc-go takes. A message that is
	// larger is let in whole once the messages before it were read and it has its
	// memory (conn.let).
	streamWindow = 64 << 10
	// connWindow is the same for all streams of a connection together. grpc-go
	// opens it as the bytes arrive, so no slow stream holds up another.
	connWindow = 1 << 20
	// never is a time that grpc-go does not reach with a timer of its own, all
	// of whose timers the pool replaces.
	never = 100 * 365 * 24 * time.Hour
)

// Reasons why a connection that opened serves no call.
var (
	errSilent    = errors.New("the server sent no SETTINGS frame in time")
	errNoPreface = errors.New("the server does not speak HTTP/2 or closed the connection")
	errOneDial   = errors.New("transport: the pool opens the connections")
	errFault     = errors.New("a fault of the Node")
)

// Options are the settings of a Pool; every field is required, except that a
// false Secure means a cleartext connection.
type Options struct {
	Clock clock.Clock
	// Dial opens a connection to the Endpoint, its TLS handshake included when
	// it is Secure. Its context carries the values of the request that asked
	// for the connection, not its cancellation: it ends when the pool is closed
	// and nobody waits for the connection any more. httptrace reports what it
	// returns to the requests on the connection.
	Dial   func(ctx context.Context) (net.Conn, error)
	Secure bool
	// PrefaceTimeout bounds the wait for the server's first HTTP/2 frame on a
	// connection that opened. Until it came no call is sent.
	PrefaceTimeout time.Duration
	// IdleTimeout closes a connection this long after its last call.
	IdleTimeout time.Duration
	// MaxHeaderBytes caps the header and the trailer of a response.
	MaxHeaderBytes uint32
	// Fault hears of a panic on a goroutine of a connection, which ends that connection
	// alone: the calls on it fail as when the network does, and those that wait for one
	// that opens as when nobody takes it
	// (docs/architecture/03-data-plane.md "Goroutines"). nil hears nothing.
	Fault func(goroutine.Fault)
}

// Pool sends calls to one Endpoint over the connections it opens, shares and
// closes: an http.RoundTripper, safe for concurrent use.
//
// Calls share the oldest connection with a place left, one for each stream its
// server allows at once, and another connection is opened only when none has
// one.
type Pool struct {
	o Options
	// buffers is the memory of the messages, and inflaters holds the gzip readers that
	// nobody uses.
	buffers   mem.BufferPool
	inflaters sync.Pool

	mu sync.Mutex
	// members are the connections that take calls, oldest first.
	members []*member
	dials   []*dialing
	// waiters are the calls without a connection, in order. No member has a
	// place for one of them.
	waiters []*waiter
}

// member is one connection of a pool. The pool's mutex guards placed, used,
// leaving, rest and restEnd.
type member struct {
	c  *conn
	cc *grpc.ClientConn
	// opening is held by the call that opens a stream: one at a time, for the number
	// of the stream (conn.join).
	opening chan struct{}
	// quit ends the connection.
	quit context.CancelFunc
	// placed counts the calls on the connection, and used is set once it had
	// one.
	placed int
	used   bool
	// leaving is set once the connection takes no call any more; it closes when
	// the last one ended.
	leaving bool
	// rest is the idle timer, and restEnd when it is due.
	rest    clock.Timer
	restEnd time.Time
}

// limit returns how many calls the connection carries at once. A server that
// allows no stream for now gets one all the same, which grpc-go holds back until
// the server allows it: another connection would not get more.
func (m *member) limit() int {
	return int(max(min(m.c.frames.limit.Load(), math.MaxInt32), 1))
}

// dialing is a connection being opened.
type dialing struct {
	cancel context.CancelFunc
	// planned counts the waiters that count on the connection.
	planned int
}

// waiter is a call without a connection.
type waiter struct {
	// not are the connections that it does not take.
	not []*member
	// got receives its grant, once.
	got  chan grant
	dial *dialing
}

// grant is a place on a connection, or why there is none.
type grant struct {
	m      *member
	reused bool
	err    error
}

// NewPool returns a Pool without a connection.
func NewPool(o Options) *Pool {
	if o.Fault == nil {
		o.Fault = func(goroutine.Fault) {}
	}
	return &Pool{o: o, buffers: buffers()}
}

// CloseIdleConnections closes the connections without a call and gives up the
// ones being opened that nobody waits for.
func (p *Pool) CloseIdleConnections() {
	for _, m := range p.dropIdle() {
		m.quit()
	}
}

// dropIdle takes the connections without a call out of the pool, and gives up the
// ones being opened that nobody waits for.
func (p *Pool) dropIdle() (idle []*member) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, m := range slices.Clone(p.members) {
		if m.placed == 0 {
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

// place returns a place for one more call on a connection that is none of not,
// waiting for one to have room or to open.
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

// ask returns a place on a connection that has room, or the waiter that waits for one.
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
			p.settle(g.m)
		}
	}
}

// roomLocked returns the oldest connection with a place left that is none of
// not, or nil.
func (p *Pool) roomLocked(not []*member) *member {
	for _, m := range p.members {
		if m.placed < m.limit() && !slices.Contains(not, m) {
			return m
		}
	}
	return nil
}

// takeLocked gives a call a place on m.
func (p *Pool) takeLocked(m *member) grant {
	if m.rest != nil {
		m.rest.Stop()
	}
	g := grant{m: m, reused: m.used}
	m.placed++
	m.used = true
	return g
}

// planLocked makes w count on a connection being opened, a new one when the
// others are spoken for.
func (p *Pool) planLocked(ctx context.Context, w *waiter) {
	for _, d := range p.dials {
		if d.planned < assumedStreams {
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

// serve gives the waiters the places there are.
func (p *Pool) serve() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.serveLocked()
}

// serveLocked is serve for a caller that holds the mutex.
func (p *Pool) serveLocked() {
	for i := 0; i < len(p.waiters) && p.roomLocked(nil) != nil; {
		m := p.roomLocked(p.waiters[i].not)
		if m == nil {
			// The places are on connections that this one does not take.
			i++
			continue
		}
		p.unwaitLocked(i).got <- p.takeLocked(m)
	}
}

// run opens the connection of d and stays with it until it ended, which a panic ends
// too.
func (p *Pool) run(ctx context.Context, d *dialing) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		p.o.Fault(f)
		p.refuse(d, &net.OpError{Op: "dial", Net: "tcp", Err: errFault})
	})
	defer d.cancel()
	m, err := p.connect(ctx)
	if err != nil {
		p.refuse(d, err)
		return
	}
	d.cancel()
	stay, quit := context.WithCancel(context.WithoutCancel(ctx))
	m.quit = quit
	defer func() {
		quit()
		p.leave(m)
		m.close()
	}()
	if !p.join(ctx, d, m) {
		return
	}
	// The connection leaves the pool when the server says that it closes it, or
	// closes it. What grpc-go keeps for it goes only once the calls on it are
	// over: they may still read what the server had sent them by then.
	m.cc.WaitForStateChange(stay, connectivity.Ready)
	p.leave(m)
	<-stay.Done()
}

// refuse gives up d, a connection that did not open because of err, and tells the calls
// that count on it, of which there are none once it was open.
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

// join has m, the connection that d opened, take calls, those that wait first. It
// reports false when CloseIdleConnections gave the connection up meanwhile.
func (p *Pool) join(ctx context.Context, d *dialing, m *member) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.Index(p.dials, d)
	if i < 0 {
		return false
	}
	p.dials = slices.Delete(p.dials, i, i+1)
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

// close ends the connection, on which no call is left, and what grpc-go keeps for it.
func (m *member) close() {
	_ = m.cc.Close()
	_ = m.c.Close()
	m.c.waits.Wait()
}

// connect opens a connection and waits until it takes calls.
func (p *Pool) connect(ctx context.Context) (*member, error) {
	raw, err := p.o.Dial(ctx)
	if err != nil {
		return nil, err
	}
	ready, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	c := newConn(raw, p.serve, func() { cancel(errNoPreface) }, p.o.Fault)
	cc, err := grpc.NewClient("passthrough:///endpoint", p.dialOptions(c)...)
	if err != nil {
		_ = c.Close()
		return nil, &PrefaceError{err: err}
	}
	m, open := &member{c: c, cc: cc, opening: make(chan struct{}, 1)}, false
	defer func() {
		if !open {
			m.close()
		}
	}()
	t := p.o.Clock.AfterFunc(p.o.PrefaceTimeout, func() { cancel(errSilent) })
	defer t.Stop()
	cc.Connect()
	for {
		s := cc.GetState()
		switch s {
		case connectivity.Ready:
			open = true
			return m, nil
		case connectivity.TransientFailure, connectivity.Shutdown:
			cancel(errNoPreface)
		case connectivity.Idle, connectivity.Connecting:
		}
		if !cc.WaitForStateChange(ready, s) {
			return nil, &PrefaceError{err: context.Cause(ready)}
		}
	}
}

// dialOptions are the settings of the grpc.ClientConn that uses c. Whatever
// grpc-go would decide by itself is off: the Upstream layer decides it. Which
// compression a server may use for its messages is named, because grpc-go
// otherwise offers every one that anything in the program registered.
func (p *Pool) dialOptions(c *conn) []grpc.DialOption {
	z := new(zips)
	return []grpc.DialOption{
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			if c.taken.Swap(true) {
				return nil, errOneDial
			}
			return c, nil
		}),
		grpc.WithTransportCredentials(secured{tls: p.o.Secure}),
		grpc.WithNoProxy(),
		grpc.WithDisableServiceConfig(),
		grpc.WithDisableRetry(),
		grpc.WithDisableHealthCheck(),
		grpc.WithIdleTimeout(0),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: backoff.DefaultConfig, MinConnectTimeout: never}),
		grpc.WithMaxHeaderListSize(p.o.MaxHeaderBytes),
		grpc.WithStaticStreamWindowSize(streamWindow),
		grpc.WithStaticConnWindowSize(connWindow),
		experimental.WithBufferPool(p.buffers),
		grpc.WithDecompressor(z), //nolint:staticcheck // The compressors of package encoding belong to the whole program, and cannot tell of which connection a message is.
		grpc.WithStatsHandler(events{}),
		grpc.WithPerRPCCredentials(once{}),
		grpc.WithDefaultCallOptions(
			grpc.ForceCodecV2(codec{z}),
			grpc.MaxCallSendMsgSize(math.MaxInt32),
			experimental.AcceptCompressors(gzip.Name),
		),
	}
}

// dropLocked takes m out of the pool: it gets no call any more.
func (p *Pool) dropLocked(m *member) {
	m.leaving = true
	if m.rest != nil {
		m.rest.Stop()
	}
	p.members = slices.DeleteFunc(p.members, func(o *member) bool { return o == m })
}

// leave takes m out of the pool and closes it once its last call ended.
func (p *Pool) leave(m *member) {
	if p.drop(m) {
		m.quit()
	}
}

// drop takes m out of the pool, and reports whether its last call ended.
func (p *Pool) drop(m *member) (idle bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dropLocked(m)
	return m.placed == 0
}

// settle takes back a call's place on m.
func (p *Pool) settle(m *member) {
	if p.settled(m) {
		m.quit()
	}
}

// settled is settle but for the end of the connection: it reports that the connection is
// to be closed.
func (p *Pool) settled(m *member) (over bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m.placed--
	p.serveLocked()
	p.restLocked(m)
	return m.leaving && m.placed == 0
}

// restLocked starts the idle time of a connection without a call.
func (p *Pool) restLocked(m *member) {
	if m.placed > 0 || m.leaving {
		return
	}
	m.restEnd = p.o.Clock.Now().Add(p.o.IdleTimeout)
	if m.rest == nil {
		m.rest = p.o.Clock.AfterFuncAt(m.restEnd, func() { p.expire(m) })
	} else {
		m.rest.ResetAt(m.restEnd)
	}
}

// expire closes a connection whose idle time is over.
func (p *Pool) expire(m *member) {
	defer goroutine.Catch(m.c.broke)
	if p.rested(m) {
		m.quit()
	}
}

// rested takes m out of the pool when its idle time is over, and reports whether it is.
func (p *Pool) rested(m *member) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if m.placed > 0 || m.leaving || p.o.Clock.Now().Before(m.restEnd) {
		return false
	}
	p.dropLocked(m)
	return true
}
