// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package listener

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/admission"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener/h3"
	"github.com/ravindu-rev/ruralz/internal/gateway/reuseport"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
)

const (
	// retryHandshakes is the number of QUIC handshakes under way on the Node
	// from which a new client first proves its address (target): a client that
	// forges addresses takes the connection slots of at most that many.
	retryHandshakes = 64
	// quicReceiveBuffer is the UDP receive buffer quic-go asks the kernel
	// for; a smaller one drops the datagrams of a burst.
	quicReceiveBuffer = 7 << 20
	// quicGoodbye bounds the wait for the last connections of a socket to
	// tell their clients that they closed.
	quicGoodbye = time.Second
)

// Why a QUIC connection is refused before its handshake.
var (
	errQUICLeaving = errors.New("listener: HTTP/3 takes no more connections")
	errQUICCeiling = errors.New("listener: too few connection slots are free for a QUIC connection")
)

// quicEndpoint is the HTTP/3 side of an https listener that sets http3: one
// UDP socket per host of the Set, on the port of the listener's TCP sockets,
// and the HTTP/3 shards that serve its connections
// (docs/architecture/03-data-plane.md "Listeners and protocols"). It shares
// the listener's TLS state and metrics. Turning http3 off or on changes the
// quicEndpoint alone, never the TCP sockets.
//
// It ends in one of two ways. While its socket still gets the datagrams of
// its connections, it refuses new ones, sends GOAWAY, and closes the socket
// once the last connection ended. Once the kernel gives the datagrams to
// another socket of the port, no client reaches it any more: it sends GOAWAY
// too, and what is left after the Linger is closed.
type quicEndpoint struct {
	ep    *endpoint
	socks []*quicSocket // one per host of the Set, in its order
	// tls configures every handshake. It holds the keys of the session
	// tickets, so one lasts as long as the sockets.
	tls *tls.Config

	// group is the shards that take new connections.
	group atomic.Pointer[shardGroup]
	// refusing is set once the endpoint takes no more connections.
	refusing atomic.Bool
	// conns counts the connections from admission to their end.
	conns sync.WaitGroup
	// quit is closed as the sockets begin to close.
	quit chan struct{}

	// The fields below are guarded by Set.mu.

	// live is the number of its shards that have not stopped.
	live int
	// leaving is set once the sockets are to close when no shard is left.
	leaving bool
	// steered is set once another socket of the Set has the port, and handed
	// while the socket of a handover successor has it.
	steered, handed bool
	started, closed bool
}

// quicSocket is one UDP socket of a quicEndpoint and its accept loop.
type quicSocket struct {
	q    *quicEndpoint
	host string
	// conn is the bound socket: nil in a handover successor until Commit,
	// fixed once the endpoint started.
	conn *net.UDPConn

	// refused remembers the clients just refused, newest last. Only admit
	// touches it, on the one goroutine that takes the socket's connections.
	refused []refusal

	mu sync.Mutex
	// h3 takes the socket's connections; relisten replaces it.
	h3                *h3.Endpoint
	suspended, closed bool
}

// refusal is a client address refused at the ceiling.
type refusal struct {
	client string
	at     time.Time
}

const (
	// maxRefusals and refusalAge bound what a socket remembers of the clients
	// it refused.
	maxRefusals = 64
	refusalAge  = time.Second
)

// groupKey returns the key of the socket's reuseport group, one of
// Set.udpGroups.
func (u *quicSocket) groupKey() groupKey { return groupKey{host: u.host, port: u.q.ep.bound} }

// newQUICLocked binds the UDP sockets of an HTTP/3 side for ep, whose TCP
// sockets hold its port. The caller holds s.mu, as for every function here
// whose name ends in Locked.
func (s *Set) newQUICLocked(ctx context.Context, ep *endpoint) (*quicEndpoint, error) {
	q := &quicEndpoint{
		ep:   ep,
		tls:  tlsconf.QUICServer(tlsconf.ServerOptions{State: ep.handshakeState}),
		quit: make(chan struct{}),
	}
	for _, host := range s.hosts {
		u := &quicSocket{q: q, host: host}
		q.socks = append(q.socks, u)
		if err := s.bindQUICLocked(ctx, u); err != nil {
			s.closeQUICLocked(q)
			return nil, fmt.Errorf("HTTP/3: %w", err)
		}
		if !s.steer && reuseport.Steering() {
			// A UDP socket joins its group as it binds, and until the holder
			// accepts the handover its own sockets still come and go there. So a
			// successor only learns here whether it may bind, and binds for good
			// in Commit, when the group holds the holder's socket alone.
			s.unbindQUICLocked(u)
		}
	}
	return q, nil
}

// bindQUICLocked binds u's UDP socket, after a probe bind in the lock holder
// when the Set has no UDP socket on that host and port, and records it in its
// reuseport group.
func (s *Set) bindQUICLocked(ctx context.Context, u *quicSocket) error {
	key := u.groupKey()
	if s.steer && s.udpGroups[key] == nil {
		if err := reuseport.ProbeUDP(ctx, key.String()); err != nil {
			return fmt.Errorf("probe bind: %w", err)
		}
	}
	conn, err := reuseport.ListenUDP(ctx, key.String())
	if err != nil {
		return err
	}
	u.conn = conn
	g := s.udpGroups[key]
	if g == nil {
		g = new(reuseport.Group)
		s.udpGroups[key] = g
	}
	g.Add(conn)
	return nil
}

// unbindQUICLocked closes u's UDP socket and takes it from its reuseport
// group, where the kernel moves the last socket into its place.
func (s *Set) unbindQUICLocked(u *quicSocket) {
	if u.conn == nil {
		return
	}
	_ = u.conn.Close()
	key := u.groupKey()
	if g := s.udpGroups[key]; g != nil {
		g.Remove(u.conn)
		if g.Len() == 0 {
			delete(s.udpGroups, key)
		}
	}
	u.conn = nil
}

// startQUICLocked serves HTTP/3 on q's sockets and steers their port to them.
// Other sockets of the Set on the port, those of a replaced listener or of
// one whose connections still finish, get no datagram any more. On error q is
// closed.
func (s *Set) startQUICLocked(q *quicEndpoint) error {
	q.group.Store(s.newQUICGroupLocked(q))
	for _, u := range q.socks {
		if u.conn == nil {
			if err := s.bindQUICLocked(context.Background(), u); err != nil {
				s.closeQUICLocked(q)
				return fmt.Errorf("HTTP/3: %w", err)
			}
		}
		if err := u.listen(); err != nil {
			s.closeQUICLocked(q)
			return fmt.Errorf("HTTP/3: %w", err)
		}
	}
	q.started = true
	name := q.ep.key.Name
	port := q.ep.port()
	if s.steer {
		s.pinQUICLocked(q)
	}
	for o := range s.quics {
		if o.ep.port() == port {
			s.steerAwayLocked(o)
		}
	}
	s.quics[q] = struct{}{}
	small := quicReceiveBuffer
	for _, u := range q.socks {
		if n, err := reuseport.ReceiveBuffer(u.conn); err == nil {
			small = min(small, n)
		}
		s.running.Go(u.acceptLoop)
	}
	s.log.Info("HTTP/3 listener serving", catalog.KeyListener, name)
	if small < quicReceiveBuffer {
		s.log.Warn("the UDP receive buffer is smaller than HTTP/3 asks for, so bursts lose packets; raise net.core.rmem_max",
			catalog.KeyListener, name, catalog.KeyBytes, small, catalog.KeyBound, quicReceiveBuffer)
	}
	return nil
}

// newQUICGroupLocked returns Shards new HTTP/3 shards of q.
func (s *Set) newQUICGroupLocked(q *quicEndpoint) *shardGroup {
	g := &shardGroup{}
	for i := range g.shards {
		sv := &server{
			ep:    q.ep,
			shard: i,
			quic:  q,
			h3: h3.NewServer(h3.Options{
				Handler:           s.opts.Handler,
				ReadHeaderTimeout: ReadHeaderTimeout,
				IdleTimeout:       IdleTimeout,
				MaxHeaderBytes:    MaxHeaderBytes,
				Clock:             s.clk,
				ErrorLog:          s.errH,
				Fault:             s.running.Fail,
			}),
			done: make(chan struct{}),
		}
		g.shards[i] = sv
		s.servers[sv] = struct{}{}
	}
	q.live += Shards
	return g
}

// pinQUICLocked steers the reuseport group of each of q's sockets to it.
func (s *Set) pinQUICLocked(q *quicEndpoint) {
	if err := s.pinQUIC(q); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		s.log.Warn("HTTP/3 listener steering failed", catalog.KeyListener, q.ep.key.Name, catalog.KeyError, err.Error())
	}
}

// pinQUIC is pinQUICLocked returning its error.
func (s *Set) pinQUIC(q *quicEndpoint) error {
	var errs []error
	for _, u := range q.socks {
		errs = append(errs, s.udpGroups[u.groupKey()].Pin(u.conn))
	}
	return errors.Join(errs...)
}

// leaveQUICLocked ends q's service while its connections still reach it: new
// connections are refused, so their clients go to TCP at once, each open one
// gets GOAWAY, and the sockets close once the last ended.
func (s *Set) leaveQUICLocked(ctx context.Context, q *quicEndpoint) {
	q.refusing.Store(true)
	q.leaving = true
	s.shutdownGroupLocked(ctx, q.group.Load())
	s.settleQUICLocked(q)
}

// steerAwayLocked ends the service of a q whose port another socket of the Set
// took: its connections get GOAWAY and are closed at the Linger's end.
func (s *Set) steerAwayLocked(q *quicEndpoint) {
	if q.steered || q.closed {
		return
	}
	q.steered = true
	for _, u := range q.socks {
		u.suspend()
	}
	s.leaveQUICLocked(context.Background(), q)
	if q.closed {
		return
	}
	t := s.clk.NewTimer(Linger)
	s.running.Go(func() {
		defer t.Stop()
		select {
		case <-t.C():
		case <-q.quit:
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cutQUICLocked(q)
	})
}

// handQUICLocked ends the connections of a q whose port goes to a handover
// successor: they get GOAWAY, and new shards wait for new connections in case
// the successor is lost.
func (s *Set) handQUICLocked(q *quicEndpoint) {
	q.handed = true
	for _, u := range q.socks {
		u.suspend()
	}
	prev := q.group.Swap(s.newQUICGroupLocked(q))
	s.shutdownGroupLocked(context.Background(), prev)
}

// takeBackQUICLocked serves again on the port a lost successor had.
func (s *Set) takeBackQUICLocked(q *quicEndpoint) {
	if !q.handed {
		return
	}
	q.handed = false
	for _, u := range q.socks {
		u.resume()
	}
}

// settleQUICLocked closes the sockets of a leaving q without a shard left.
func (s *Set) settleQUICLocked(q *quicEndpoint) {
	if q.leaving && q.live == 0 {
		s.closeQUICLocked(q)
	}
}

// cutQUICLocked closes q's connections, without waiting for their handlers,
// and its sockets.
func (s *Set) cutQUICLocked(q *quicEndpoint) {
	q.refusing.Store(true)
	for sv := range s.servers {
		if sv.quic != q {
			continue
		}
		s.shutdownLocked(context.Background(), sv)
		if sv.cancel != nil {
			sv.cancel()
		}
		_ = sv.h3.Close()
	}
	s.closeQUICLocked(q)
}

// closeQUICLocked closes q's sockets, once, and pins their port again when
// other sockets of the Set keep it. Its shards have stopped or never served,
// so every connection has ended but those whose handshake is under way or has
// just ended, which no shard takes: they are refused or closed in a moment,
// and quicGoodbye bounds the wait for that.
func (s *Set) closeQUICLocked(q *quicEndpoint) {
	if q.closed {
		return
	}
	q.closed = true
	q.refusing.Store(true)
	close(q.quit)
	for sv := range s.servers {
		if sv.quic == q && !sv.shutting {
			delete(s.servers, sv)
		}
	}
	for _, u := range q.socks {
		u.suspend()
	}
	var over goroutine.Group
	over.Go(q.conns.Wait)
	t := s.clk.NewTimer(quicGoodbye)
	defer t.Stop()
	select {
	case <-over.Done():
	case <-t.C():
	}
	for _, u := range q.socks {
		u.close()
	}
	over.Wait()
	for _, u := range q.socks {
		s.unbindQUICLocked(u)
	}
	delete(s.quics, q)
	s.unlingeredLocked()
	if s.steer {
		if ep := s.ports[q.ep.port()]; ep != nil && ep.quic != nil && ep.quic != q && ep.quic.started {
			s.pinQUICLocked(ep.quic)
		}
	}
	if q.started {
		s.log.Info("HTTP/3 listener stopped", catalog.KeyListener, q.ep.key.Name)
	}
}

// listen starts taking connections from the socket.
func (u *quicSocket) listen() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.listenLocked()
}

// listenLocked is listen for a caller that holds u.mu.
func (u *quicSocket) listenLocked() error {
	q := u.q
	s := q.ep.s
	local := u.conn.LocalAddr()
	e, err := h3.Listen(u.conn, h3.Config{
		TLS: q.tls,
		Admit: func(ctx context.Context, remote net.Addr) (context.Context, error) {
			return u.admit(ctx, remote, local)
		},
		Retry:            func() bool { return s.handshakes.Load() >= retryHandshakes },
		HandshakeTimeout: tlsconf.HandshakeTimeout,
		IdleTimeout:      IdleTimeout,
	})
	if err != nil {
		return err
	}
	u.h3 = e
	if u.suspended {
		e.Suspend()
	}
	return nil
}

// relisten takes connections again from a socket that failed; false means
// that the endpoint closed the socket meanwhile.
func (u *quicSocket) relisten() (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return false, nil
	}
	_ = u.h3.Close()
	return true, u.listenLocked()
}

// endpoint returns what takes the socket's connections now.
func (u *quicSocket) endpoint() *h3.Endpoint {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.h3
}

// suspend stops taking connections; when it returns no handshake is under
// way.
func (u *quicSocket) suspend() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.suspended = true
	if u.h3 != nil {
		u.h3.Suspend()
	}
}

// resume takes connections again.
func (u *quicSocket) resume() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.suspended = false
	u.h3.Resume()
}

// close stops reading the socket, which stays open.
func (u *quicSocket) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	if u.h3 != nil {
		_ = u.h3.Close()
	}
}

// acceptLoop takes the socket's connections until the endpoint closes it. A
// socket that fails is read again after the accept retry's wait; the
// connections it had are lost. Its goroutine is one of Set.running.
func (u *quicSocket) acceptLoop() {
	q := u.q
	s := q.ep.s
	name := q.ep.key.Name
	var delay time.Duration
	for {
		c, err := u.endpoint().Accept()
		if err == nil {
			delay = 0
			q.take(c)
			continue
		}
		if errors.Is(err, net.ErrClosed) {
			return
		}
		for err != nil {
			delay = nextAcceptRetry(delay)
			s.errLog.Warn("HTTP/3 accept error, retrying", catalog.KeyListener, name, catalog.KeyError, err.Error())
			if !q.wait(delay) {
				return
			}
			var serving bool
			if serving, err = u.relisten(); !serving {
				return
			}
		}
	}
}

// wait sleeps d on the Set's clock; false means the sockets closed first.
func (q *quicEndpoint) wait(d time.Duration) bool {
	t := q.ep.s.clk.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C():
		return true
	case <-q.quit:
		return false
	}
}

// admit decides about a new connection before its handshake (h3.Config): it
// takes the connection's slots, or refuses it when too few are free, and
// records it until it ends.
func (u *quicSocket) admit(ctx context.Context, remote, local net.Addr) (context.Context, error) {
	q := u.q
	s := q.ep.s
	if q.refusing.Load() {
		return nil, errQUICLeaving
	}
	m := q.ep.metrics.Load()
	stripe := s.stripe()
	if !s.opts.Conns.Take(admission.QUICSlots) {
		if u.firstRefusal(remote.String(), s.clk.Now()) {
			m.Conns[emit.ProtoHTTP3][emit.ConnRefused].Add(stripe, 1)
		}
		return nil, errQUICCeiling
	}
	// The group is read before the handshake reads the TLS state, which a
	// Hot Reload replaces first: a connection whose handshake asked for no
	// client certificate never reaches the shards that follow the change.
	qc := &quicConn{group: q.group.Load(), remote: remote, local: local}
	rec := newQUICConn(qc, q.ep.key.Name, m, stripe, s.clk.Now())
	s.handshakes.Add(1)
	q.conns.Add(1)
	context.AfterFunc(ctx, func() {
		defer q.conns.Done()
		defer goroutine.Catch(func(f goroutine.Fault) { s.quicPanicked(rec, f) })
		s.opts.Conns.Return(admission.QUICSlots)
		s.handshakeOver(qc)
		if h3.HandshakeFailed(context.Cause(ctx)) {
			rec.count(emit.ConnTLSFailure, emit.ProtoHTTP3)
		}
		rec.ended()
	})
	return tlsconf.WithClientCertRecorder(context.WithValue(ctx, connKey{}, rec), rec), nil
}

// firstRefusal reports whether client was not refused just before: a client's
// first flight takes several datagrams, and each asks for the connection
// again, which counts as one refused connection.
func (u *quicSocket) firstRefusal(client string, now time.Time) bool {
	u.refused = slices.DeleteFunc(u.refused, func(r refusal) bool { return now.Sub(r.at) >= refusalAge })
	if slices.ContainsFunc(u.refused, func(r refusal) bool { return r.client == client }) {
		return false
	}
	if len(u.refused) == maxRefusals {
		u.refused = slices.Delete(u.refused, 0, 1)
	}
	u.refused = append(u.refused, refusal{client: client, at: now})
	return true
}

// handshakeOver counts qc's handshake as done, once.
func (s *Set) handshakeOver(qc *quicConn) {
	if qc.settled.CompareAndSwap(false, true) {
		s.handshakes.Add(-1)
	}
}

// take gives a connection whose handshake is complete to the shard whose turn
// it is, in the turn order of the Set (Set.turn). The goroutine that counts and
// serves it ends with the connection and its handlers. It is
// not one of Set.running: as with net/http's, Close ends the connection and
// leaves a handler that does not return behind.
func (q *quicEndpoint) take(c *h3.Conn) {
	s := q.ep.s
	rec := ConnFrom(c.Context())
	qc := rec.Conn.(*quicConn)
	qc.conn.Store(c)
	turn := s.turn.Add(1) - 1
	goroutine.Go(func() {
		defer func() {
			c.Close()
			qc.over()
		}()
		s.handshakeOver(qc)
		rec.metrics.TLSHandshake.Record(rec.stripe, uint64(max(s.clk.Since(rec.start), 0)))
		rec.count(emit.ConnAccepted, emit.ProtoHTTP3)
		qc.group.serve(c, turn)
	}, func(f goroutine.Fault) { s.quicPanicked(rec, f) })
}

// quicPanicked logs a panic in the work on the QUIC connection of rec, which
// ends that connection alone.
func (s *Set) quicPanicked(rec *Conn, f goroutine.Fault) {
	s.log.Error("HTTP/3 connection panicked", append([]any{catalog.KeyListener, rec.listener}, faultlog.Attrs(f)...)...)
}

// serve runs c on the shard at position first (modulo Shards) or, when that
// shard stopped taking connections, on the next one still taking them, until
// c ends. It returns at once when every shard of the group stopped first: the
// caller closes c.
func (g *shardGroup) serve(c *h3.Conn, first uint64) {
	for k := range uint64(Shards) {
		if g.shards[(first+k)%Shards].h3.Serve(c) {
			return
		}
	}
}

// quicConn is what the record of a QUIC connection holds in place of a TCP
// connection: its addresses and its close. It carries no bytes itself.
type quicConn struct {
	// group is the shards the connection goes to once its handshake is
	// complete.
	group *shardGroup
	// remote is the address the client's first packet named.
	remote, local net.Addr
	// conn is set once the handshake is complete, until the connection ended,
	// and last is the client's address then.
	conn atomic.Pointer[h3.Conn]
	last atomic.Pointer[net.Addr]
	// settled is set once the handshake ended, either way.
	settled atomic.Bool
}

// over lets go of the connection, which ended. Something may still have a
// request with the record, such as a dial to an Upstream that net/http completes
// for later ones, and must not hold the memory of the connection.
func (c *quicConn) over() {
	addr := c.RemoteAddr()
	c.last.Store(&addr)
	c.conn.Store(nil)
}

// RemoteAddr returns the client's address, following a client that moved.
func (c *quicConn) RemoteAddr() net.Addr {
	if qc := c.conn.Load(); qc != nil {
		return qc.RemoteAddr()
	}
	if last := c.last.Load(); last != nil {
		return *last
	}
	return c.remote
}

// LocalAddr returns the address of the connection's socket.
func (c *quicConn) LocalAddr() net.Addr { return c.local }

// Close closes the connection with H3_NO_ERROR.
func (c *quicConn) Close() error {
	if qc := c.conn.Load(); qc != nil {
		qc.Close()
	}
	return nil
}

// Read returns errors.ErrUnsupported: a QUIC connection has streams.
func (*quicConn) Read([]byte) (int, error) { return 0, errors.ErrUnsupported }

// Write returns errors.ErrUnsupported.
func (*quicConn) Write([]byte) (int, error) { return 0, errors.ErrUnsupported }

// SetDeadline returns errors.ErrUnsupported.
func (*quicConn) SetDeadline(time.Time) error { return errors.ErrUnsupported }

// SetReadDeadline returns errors.ErrUnsupported.
func (*quicConn) SetReadDeadline(time.Time) error { return errors.ErrUnsupported }

// SetWriteDeadline returns errors.ErrUnsupported.
func (*quicConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }
