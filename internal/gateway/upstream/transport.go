// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/listener"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/discovery"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/h3"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/sockbuf"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/tlsconf"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// IdleConnTimeout closes a pooled Upstream connection idle this long
// (docs/architecture/03-data-plane.md "Upstream layer").
const IdleConnTimeout = 90 * time.Second

// MaxResponseHeaderBytes caps an Upstream response's header block: the
// process header ceiling of client requests (listener.MaxHeaderBytes). A
// larger block fails the attempt as a protocol error, error kind reset.
const MaxResponseHeaderBytes = listener.MaxHeaderBytes

// maxAhead is how much of the body of a response an Upstream may send before the
// client of the request takes any of it (docs/architecture/03-data-plane.md
// "Bounded resources"). What came and nobody has read waits in net/http over
// HTTP/2 and in quic-go over HTTP/3, 4 and 6 MiB of each response by default, and
// over HTTP/1.1 in the kernel, up to 32 MiB of a connection.
const maxAhead = 256 << 10

// maxReadFrame is the longest frame that the Node takes from an HTTP/2 server. A
// connection holds a buffer as long as the longest one that came, but a response
// of 100 KiB from a server that sends long frames takes a third more time in
// frames of 16 KiB, the least that the protocol allows.
const maxReadFrame = 64 << 10

// ALPN protocols offered to TLS Upstreams: HTTP/2 by ALPN, else HTTP/1.1
// (ADR-0009, Upstream layer row).
const (
	alpnH2     = "h2"
	alpnHTTP11 = "http/1.1"
)

// errHandshakeTimeout is the cancel cause of a TLS handshake that ran past
// tls.handshakeTimeout.
var errHandshakeTimeout = errors.New("TLS handshake timeout")

// dialError marks a failure to connect to an Endpoint: error kind connect
// (a dial error or dial timeout, over HTTP/3 a server that stays silent or
// speaks no QUIC, the egress guard's refusal, an Endpoint without a resolved
// address).
type dialError struct{ err error }

func (e *dialError) Error() string { return "upstream dial: " + e.err.Error() }
func (e *dialError) Unwrap() error { return e.err }

// handshakeError marks a failure during the TLS handshake over TCP: error
// kind tls (a handshake or verification failure, or its
// tls.handshakeTimeout). The message keeps the "tls: " prefix crypto/tls
// errors carry. Its counterpart over QUIC is h3.HandshakeError.
type handshakeError struct{ err error }

func (e *handshakeError) Error() string { return "tls: upstream handshake: " + e.err.Error() }
func (e *handshakeError) Unwrap() error { return e.err }

// tlsEntry is one TLS setting of an Upstream runtime with its HTTP version
// and connection bounds, keyed by protocol, HTTP version, SNI, secret
// references and the bounds (settings.poolKey). It holds the client
// configuration that follows rotations and is carried across Hot Reloads
// that keep the key; the live snapshots referencing it count in refs.
type tlsEntry struct {
	key string
	// protocol is the Upstream's, and version the HTTP version of its pools'
	// connections.
	protocol v1alpha1.UpstreamProtocol
	version  v1alpha1.UpstreamHTTPVersion
	// cfg is nil for a cleartext Upstream.
	cfg *tlsconf.ClientConfig
	// http1 keeps the pools of a websocket Upstream to HTTP/1.1, the one
	// version whose connections switch protocols
	// (docs/architecture/07-multi-protocol.md "Upstream HTTP versions").
	http1 bool
	// shared marks the pools whose connections serve many WebSocket sessions each
	// (docs/architecture/07-multi-protocol.md "Multiplexing").
	shared bool
	// conn bounds the dials, TLS handshakes and pings of its pools.
	conn connBounds
	// maxConns is circuitBreaker.maxConnections when the entry was made:
	// the idle connection bound of its pools.
	maxConns int
	// refs is guarded by the runtime's mutex.
	refs int
}

// poolList is the immutable list of one Endpoint's pools, one per live TLS
// entry; it is replaced copy-on-write.
type poolList struct{ pools []*pool }

// find returns the pool of entry e.
func (l *poolList) find(e *tlsEntry) *pool {
	if l == nil {
		return nil
	}
	for _, p := range l.pools {
		if p.entry == e {
			return p
		}
	}
	return nil
}

// roundTripper sends requests over the connections of a pool.
type roundTripper interface {
	http.RoundTripper
	CloseIdleConnections()
}

// pool is the connection pool of one (TLS entry, Endpoint): an
// http.Transport, an h3.Pool with httpVersion http3, or a transport.Pool with
// protocol grpc, whose dialer reaches only that Endpoint, through the egress
// guard, within the entry's connectTimeout, with its TLS handshake within
// tls.handshakeTimeout.
type pool struct {
	rt    *runtime
	st    *epState
	entry *tlsEntry
	// dialAddr dials one address of the Endpoint (Manager.dialFunc).
	dialAddr discovery.DialFunc
	tr       roundTripper
	// send sends an attempt: tr's RoundTrip (a test may stand in for it).
	send http.RoundTripper
	// state counts the attempts that hold the pool, with poolRetired once
	// the Endpoint left the set or the TLS entry was released. A pool that
	// is retired and that no attempt holds is closed for good.
	state atomic.Uint64
	// mu guards conns, the open connections.
	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

// poolRetired is the retired bit of pool.state; the low bits count the
// attempts that hold the pool.
const poolRetired = uint64(1) << 63

// newPool builds the pool of entry e for Endpoint st, whose protocol and
// httpVersion decide what it speaks
// (docs/architecture/07-multi-protocol.md "Upstream HTTP versions" and "The leg
// to a grpc Upstream"). HTTP/2 and HTTP/3 connections ping after
// health.PingAfter of silence and close after the entry's healthCheck.pingTimeout
// unanswered, those of a grpc Upstream apart, and an Upstream's stream limit
// opens another connection; every attempt holds a bulkhead slot, so nothing
// queues unseen in the pool.
func newPool(rt *runtime, st *epState, e *tlsEntry) *pool {
	p := &pool{rt: rt, st: st, entry: e, dialAddr: rt.m.dialFunc(), conns: map[*trackedConn]struct{}{}}
	switch {
	case e.protocol == v1alpha1.UpstreamProtocolGRPC:
		p.tr = transport.NewPool(transport.Options{
			Clock:          rt.m.clk,
			Dial:           p.dialGRPC,
			Secure:         e.cfg != nil,
			PrefaceTimeout: e.conn.connect,
			IdleTimeout:    IdleConnTimeout,
			MaxHeaderBytes: MaxResponseHeaderBytes,
			Fault:          p.broke,
		})
	case e.version == v1alpha1.UpstreamHTTPVersionHTTP3:
		p.tr = h3.NewPool(h3.Options{
			Clock:       rt.m.clk,
			Dial:        p.dialQUIC,
			Track:       func(c net.Conn) net.Conn { return p.track(c) },
			IdleTimeout: IdleConnTimeout,
			Fault:       p.broke,
		})
	default:
		p.tr = p.transport()
	}
	if p.send = p.tr; rt.m.send != nil {
		p.send = rt.m.send
	}
	return p
}

// transport returns the http.Transport of a pool over TCP. With httpVersion
// auto, cleartext pools and those of a websocket Upstream speak HTTP/1.1, and
// other TLS pools offer h2 and http/1.1 by ALPN; h2c pools speak HTTP/2 alone,
// with prior knowledge, so an Endpoint that does not speak it fails the attempt
// and nothing falls back to HTTP/1.1.
func (p *pool) transport() *http.Transport {
	e := p.entry
	var protos http.Protocols
	tr := &http.Transport{
		DialContext:            p.opening(p.dial),
		DisableCompression:     true,
		MaxIdleConnsPerHost:    max(e.maxConns, 1),
		IdleConnTimeout:        IdleConnTimeout,
		MaxResponseHeaderBytes: MaxResponseHeaderBytes,
		Protocols:              &protos,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout:             health.PingAfter,
			PingTimeout:                 e.conn.ping,
			StrictMaxConcurrentRequests: false,
			MaxReceiveBufferPerStream:   maxAhead,
			MaxReadFrameSize:            maxReadFrame,
		},
	}
	switch {
	case e.version == v1alpha1.UpstreamHTTPVersionH2C:
		protos.SetUnencryptedHTTP2(true)
		tr.DialContext = p.opening(p.dialH2C)
	case e.cfg != nil:
		protos.SetHTTP1(true)
		protos.SetHTTP2(!e.http1)
		tr.DialTLSContext = p.opening(p.dialTLS)
	default:
		protos.SetHTTP1(true)
		tr.DialContext = p.opening(p.dialHTTP1)
	}
	return tr
}

// opening returns dial for net/http, which opens a connection on a goroutine of its
// own for whichever request comes first. A panic in there is a dial that failed, and
// the log has it (docs/architecture/03-data-plane.md "Goroutines").
func (p *pool) opening(dial discovery.DialFunc) discovery.DialFunc {
	return func(ctx context.Context, network, addr string) (c net.Conn, err error) {
		defer goroutine.Catch(func(f goroutine.Fault) {
			p.broke(f)
			c, err = nil, &dialError{err: errFault}
		})
		return dial(ctx, network, addr)
	}
}

// broke logs a panic on a goroutine of a connection, which ends that connection alone.
func (p *pool) broke(f goroutine.Fault) {
	p.rt.m.log.Error("Upstream connection panic recovered", append([]any{catalog.KeyUpstream, p.rt.name}, faultlog.Attrs(f)...)...)
}

// take holds the pool for an attempt, until done; false once the pool is
// closed.
func (p *pool) take() bool {
	for {
		s := p.state.Load()
		if s == poolRetired {
			return false
		}
		if p.state.CompareAndSwap(s, s+1) {
			return true
		}
	}
}

// done is called when an attempt that held the pool ended: a retired pool
// closes the connections that became idle, and all of them with its last
// attempt.
func (p *pool) done() {
	switch s := p.state.Add(^uint64(0)); {
	case s == poolRetired:
		p.close()
	case s&poolRetired != 0:
		p.tr.CloseIdleConnections()
	}
}

// retire marks the pool retired and closes its idle connections; in-flight
// attempts finish on their connections, which close with the last of them.
func (p *pool) retire() {
	if p.state.Or(poolRetired) == 0 {
		p.close()
		return
	}
	p.tr.CloseIdleConnections()
}

// close closes the connections of a retired pool that no attempt holds. What
// the transport does not count as idle yet is closed as well: net/http ends an
// HTTP/2 stream some time after the attempt that used it, and would keep the
// connection open until IdleConnTimeout.
func (p *pool) close() {
	p.tr.CloseIdleConnections()
	p.mu.Lock()
	conns := p.conns
	p.conns = nil
	p.mu.Unlock()
	for c := range conns {
		_ = c.Close()
	}
}

// dial connects to the Endpoint's cached addresses in answer order within
// one dial budget, the entry's connectTimeout (discovery.Dial), each
// through the egress guard. The transport dials with a context detached
// from the request's cancellation, so the budget alone bounds it.
func (p *pool) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	n := p.st.net.Load()
	if n == nil {
		return nil, &dialError{err: discovery.ErrNoAddresses}
	}
	c, err := discovery.Dial(ctx, p.rt.m.clk, p.dialAddr, network, n.addrs, p.entry.conn.connect)
	if err != nil {
		return nil, &dialError{err: err}
	}
	sockbuf.LimitUnsent(c)
	return p.track(c), nil
}

// dialHTTP1 dials like dial a server that speaks HTTP/1.1 in cleartext.
func (p *pool) dialHTTP1(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := p.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	p.limitUnread(c)
	return c, nil
}

// limitUnread bounds how far ahead of its client an Upstream comes on an HTTP/1.1
// connection. A connection for many responses or sessions keeps the kernel's own
// bound: the Node reads it at once, and all of them would share this one.
func (p *pool) limitUnread(c net.Conn) {
	if !p.entry.shared {
		sockbuf.LimitUnread(trackedOf(c).Conn, maxAhead)
	}
}

// dialH2C dials like dial a server that speaks HTTP/2 from its first byte on.
func (p *pool) dialH2C(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := p.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &shortFrames{Conn: c}, nil
}

// dialTLS dials like dial and runs the TLS handshake, in which it offers HTTP/2
// and HTTP/1.1.
func (p *pool) dialTLS(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := p.dialSecure(ctx, network, addr, alpnH2, alpnHTTP11)
	if err != nil {
		return nil, err
	}
	if c.ConnectionState().NegotiatedProtocol == alpnH2 {
		return newSecureFrames(c), nil
	}
	p.limitUnread(c)
	return c, nil
}

// errNoH2 is a TLS server of a grpc Upstream that did not agree on HTTP/2.
var errNoH2 = errors.New("the server did not negotiate HTTP/2")

// errFault is why a connection did not open when the Node itself failed.
var errFault = errors.New("a fault of the Node")

// dialGRPC opens a connection of a grpc Upstream: HTTP/2 with prior knowledge in
// cleartext, and over TLS the protocol the server must agree on in the
// handshake.
func (p *pool) dialGRPC(ctx context.Context) (net.Conn, error) {
	if p.entry.cfg == nil {
		return p.dial(ctx, "tcp", "")
	}
	c, err := p.dialSecure(ctx, "tcp", "", alpnH2)
	if err != nil {
		return nil, err
	}
	if c.ConnectionState().NegotiatedProtocol != alpnH2 {
		_ = c.Close()
		return nil, &handshakeError{err: errNoH2}
	}
	return c, nil
}

// dialSecure dials like dial and runs the TLS handshake within the entry's
// tls.handshakeTimeout with the TLS entry's current configuration: rotated
// values reach new connections only. The server name is the SNI when set,
// else the Endpoint host (an IP literal verifies IP SANs and sends no
// SNI). protos are the protocols it offers.
func (p *pool) dialSecure(ctx context.Context, network, addr string, protos ...string) (*tls.Conn, error) {
	raw, err := p.dial(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	secured := false
	defer func() {
		if !secured {
			_ = raw.Close()
		}
	}()
	cfg := p.entry.cfg.ForHost(p.st.net.Load().host)
	cfg.NextProtos = protos
	if p.entry.http1 {
		cfg.NextProtos = []string{alpnHTTP11}
	}
	tc := tls.Client(raw, cfg)
	hctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t := p.rt.m.clk.AfterFunc(p.entry.conn.handshake, func() { cancel(errHandshakeTimeout) })
	err = tc.HandshakeContext(hctx)
	t.Stop()
	if err != nil {
		if errors.Is(context.Cause(hctx), errHandshakeTimeout) {
			err = fmt.Errorf("%w: %w", errHandshakeTimeout, err)
		}
		return nil, &handshakeError{err: err}
	}
	secured = true
	return tc, nil
}

// dialQUIC opens a QUIC connection to the Endpoint. It dials like dial, each
// address until a server there answers, within one connectTimeout; the
// handshake with that server then has the entry's tls.handshakeTimeout and is
// final, as the TLS handshake over TCP is: its failure tries no other address.
func (p *pool) dialQUIC(ctx context.Context) (*h3.Conn, error) {
	n := p.st.net.Load()
	if n == nil {
		return nil, &dialError{err: discovery.ErrNoAddresses}
	}
	cfg := h3.Config{
		Clock:                  p.rt.m.clk,
		TLS:                    p.entry.cfg.ForHost(n.host),
		HandshakeTimeout:       p.entry.conn.handshake,
		PingAfter:              health.PingAfter,
		PingTimeout:            p.entry.conn.ping,
		MaxResponseHeaderBytes: MaxResponseHeaderBytes,
		MaxAhead:               maxAhead,
	}
	var conn *h3.Conn
	var final error
	_, err := discovery.Dial(ctx, p.rt.m.clk, func(ctx context.Context, network, address string) (net.Conn, error) {
		sock, err := p.dialAddr(ctx, network, address)
		if err != nil {
			return nil, err
		}
		conn, err = h3.Dial(ctx, sock, cfg)
		if _, ok := errors.AsType[*h3.HandshakeError](err); ok {
			final = err
			return nil, nil
		}
		return conn, err
	}, "udp", n.addrs, p.entry.conn.connect)
	switch {
	case final != nil:
		return nil, final
	case err != nil:
		return nil, &dialError{err: err}
	}
	return conn, nil
}

// connClosed is the closed bit of trackedConn.state; the low bits count
// the attempts using the connection.
const connClosed = uint64(1) << 63

// trackedConn counts one Upstream connection in
// ruralz_upstream_pool_connections: idle while no attempt uses it, active
// while at least one does (HTTP/2 and HTTP/3 streams included).
type trackedConn struct {
	net.Conn
	pool  *pool
	state atomic.Uint64
}

// track wraps a new connection, counted idle until an attempt gets it. One
// whose dial outlived the pool is closed at once.
func (p *pool) track(c net.Conn) *trackedConn {
	tc := &trackedConn{Conn: c, pool: p}
	p.rt.poolAdd(emit.PoolIdle, 1)
	p.mu.Lock()
	closed := p.state.Load() == poolRetired
	if !closed {
		p.conns[tc] = struct{}{}
	}
	p.mu.Unlock()
	if closed {
		_ = tc.Close()
	}
	return tc
}

// begin counts an attempt on the connection; false when it is closed.
func (c *trackedConn) begin() bool {
	for {
		s := c.state.Load()
		if s&connClosed != 0 {
			return false
		}
		if c.state.CompareAndSwap(s, s+1) {
			if s == 0 {
				c.pool.rt.poolMove(emit.PoolIdle, emit.PoolActive)
			}
			return true
		}
	}
}

// end uncounts an attempt begun on the connection.
func (c *trackedConn) end() {
	for {
		s := c.state.Load()
		if s&^connClosed == 0 {
			return
		}
		if c.state.CompareAndSwap(s, s-1) {
			if s == 1 {
				c.pool.rt.poolMove(emit.PoolActive, emit.PoolIdle)
			}
			return
		}
	}
}

// Close closes the connection and uncounts it.
func (c *trackedConn) Close() error {
	err := c.Conn.Close()
	for {
		s := c.state.Load()
		if s&connClosed != 0 {
			return err
		}
		if c.state.CompareAndSwap(s, s|connClosed) {
			state := emit.PoolActive
			if s == 0 {
				state = emit.PoolIdle
			}
			c.pool.rt.poolAdd(state, -1)
			c.pool.mu.Lock()
			delete(c.pool.conns, c)
			c.pool.mu.Unlock()
			return err
		}
	}
}

// trackedOf returns the trackedConn under a connection the pool reports
// (httptrace.GotConnInfo.Conn): the connection itself for HTTP/1.1 in cleartext
// and for HTTP/3, the one under the *tls.Conn for TLS over TCP, and for HTTP/2
// the one under its frames.
func trackedOf(c net.Conn) *trackedConn {
	switch x := c.(type) {
	case *trackedConn:
		return x
	case *shortFrames:
		return trackedOf(x.Conn)
	case *secureFrames:
		return trackedOf(x.tls)
	case *tls.Conn:
		return trackedOf(x.NetConn())
	default:
		return nil
	}
}
