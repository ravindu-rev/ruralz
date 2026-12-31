// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/quic-go/qlogwriter"
)

// The HTTP/3 rows of docs/architecture/03-data-plane.md "Bounded resources"
// that have no HTTP/1.1 or HTTP/2 counterpart, all target values.
const (
	// MaxStreams is the number of requests a connection carries at once:
	// quic-go's MaxIncomingStreams, and the handlers a connection runs.
	MaxStreams = 32
	// MaxUniStreams is quic-go's MaxIncomingUniStreams: the client's control
	// stream and its two QPACK streams.
	MaxUniStreams = 3
	// MaxConnWindow is the unread request data per connection. QUIC flow
	// control counts every stream byte, HEADERS frames included.
	MaxConnWindow = 1 << 20
	// MaxStreamWindow is the unread request data per stream, a quarter of
	// the connection's, the ratio of the HTTP/2 windows, so one request
	// whose body nobody reads leaves room for the others.
	MaxStreamWindow = 256 << 10
	// MaxUnreadMemory is the memory that the unread request data of a
	// connection may take, which is more than the data itself. A connection
	// past it is closed with H3_EXCESSIVE_LOAD.
	MaxUnreadMemory = 4 << 20
)

// receiveBufferWarning is the environment variable that turns off quic-go's
// warning about a small UDP receive buffer.
const receiveBufferWarning = "QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING"

var (
	// errConfig reports an unusable Config.
	errConfig = errors.New("h3: invalid configuration")
	// ErrSocket ends Accept when the socket failed.
	ErrSocket = errors.New("h3: the UDP socket failed")
)

// Config are the settings of an Endpoint.
type Config struct {
	// TLS configures every handshake: TLS 1.3 with ALPN h3
	// (tlsconf.QUICServer); required.
	TLS *tls.Config
	// Admit is asked about each new connection before its handshake starts;
	// required. An error refuses the connection, before any stream, with
	// CONNECTION_REFUSED, so its client goes to TCP at once. Otherwise the
	// returned context, derived from ctx, is what the TLS handshake and every
	// request of the connection derive theirs from; ctx is done once the
	// connection ended or its handshake failed, with the reason as its
	// cause, which HandshakeFailed reads. Admit runs on the goroutine that
	// takes every new connection of the socket, so it must not block. remote
	// may be forged until the handshake is complete.
	Admit func(ctx context.Context, remote net.Addr) (context.Context, error)
	// Retry reports whether a new client first has to prove that it receives
	// packets at its address, which costs it one round trip (RFC 9000 section
	// 8.1.2); nil means never. Admit sees the connection only after the
	// proof. It must not block.
	Retry func() bool
	// HandshakeTimeout ends a handshake that is not complete, or half of it
	// a handshake whose client is silent; required.
	HandshakeTimeout time.Duration
	// IdleTimeout ends a connection on which no packet arrives; required.
	IdleTimeout time.Duration
}

// Endpoint takes the QUIC connections of one UDP socket.
type Endpoint struct {
	tr   *quic.Transport
	tls  *tls.Config
	quic *quic.Config

	mu sync.Mutex
	// ln takes the connections; Resume replaces it.
	ln *quic.Listener
	// resumed is closed at the end of a suspension; nil while the Endpoint
	// takes connections.
	resumed chan struct{}
	closed  bool
}

// Listen starts taking QUIC connections from pc. The socket stays the
// caller's, who closes it after the Endpoint; nothing else may read it
// meanwhile.
func Listen(pc net.PacketConn, cfg Config) (*Endpoint, error) {
	switch {
	case pc == nil:
		return nil, fmt.Errorf("%w: a socket is required", errConfig)
	case cfg.TLS == nil:
		return nil, fmt.Errorf("%w: TLS is required", errConfig)
	case cfg.Admit == nil:
		return nil, fmt.Errorf("%w: Admit is required", errConfig)
	case cfg.HandshakeTimeout <= 0, cfg.IdleTimeout <= 0:
		return nil, fmt.Errorf("%w: the timeouts are required", errConfig)
	}
	if err := silenceBufferWarning(); err != nil {
		return nil, err
	}
	tr := &quic.Transport{
		Conn: pc,
		ConnContext: func(ctx context.Context, info *quic.ClientInfo) (context.Context, error) {
			ctx, err := cfg.Admit(ctx, info.RemoteAddr)
			if err != nil {
				return nil, err
			}
			return withUnread(ctx), nil
		},
	}
	if cfg.Retry != nil {
		tr.VerifySourceAddress = func(net.Addr) bool { return cfg.Retry() }
	}
	e := &Endpoint{tr: tr, tls: cfg.TLS, quic: &quic.Config{
		// quic-go ends a handshake after this much silence, or after twice as
		// long in all.
		HandshakeIdleTimeout:           cfg.HandshakeTimeout / 2,
		MaxIdleTimeout:                 cfg.IdleTimeout,
		InitialStreamReceiveWindow:     MaxStreamWindow,
		MaxStreamReceiveWindow:         MaxStreamWindow,
		InitialConnectionReceiveWindow: MaxConnWindow,
		MaxConnectionReceiveWindow:     MaxConnWindow,
		MaxIncomingStreams:             MaxStreams,
		MaxIncomingUniStreams:          MaxUniStreams,
		Allow0RTT:                      false,
		EnableDatagrams:                false,
		Tracer: func(ctx context.Context, _ bool, _ quic.ConnectionID) qlogwriter.Trace {
			return unreadOf(ctx)
		},
	}}
	var err error
	if e.ln, err = tr.Listen(e.tls, e.quic); err != nil {
		_ = tr.Close()
		return nil, fmt.Errorf("h3: listen: %w", err)
	}
	return e, nil
}

// silenceBufferWarning keeps quic-go from writing to the standard logger,
// past the Node's log format, when the kernel grants a socket less receive
// buffer than quic-go asks for. The listener reports a small buffer itself.
func silenceBufferWarning() error {
	if _, set := os.LookupEnv(receiveBufferWarning); set {
		return nil
	}
	if err := os.Setenv(receiveBufferWarning, "true"); err != nil {
		return fmt.Errorf("h3: %w", err)
	}
	return nil
}

// Accept returns the next connection whose handshake is complete, waiting
// through a suspension. After Close it returns net.ErrClosed; [ErrSocket]
// means that the socket failed and the Endpoint with it, its connections
// included, and that a new Endpoint may take its place on the same socket.
// Once it returned either, Admit is not called again.
func (e *Endpoint) Accept() (*Conn, error) {
	for {
		e.mu.Lock()
		ln := e.ln
		e.mu.Unlock()
		qc, err := ln.Accept(context.Background())
		if err == nil {
			return &Conn{qc: qc, unread: unreadOf(qc.Context())}, nil
		}
		e.mu.Lock()
		closed, resumed, same := e.closed, e.resumed, e.ln == ln
		e.mu.Unlock()
		switch {
		case closed:
			return nil, net.ErrClosed
		case resumed != nil:
			<-resumed
		case same:
			// The text alone: quic-go's error is net.ErrClosed too.
			return nil, fmt.Errorf("%w: %s", ErrSocket, err.Error())
		}
	}
}

// Suspend stops taking connections while the open ones go on: the step for a
// socket whose datagrams go to another socket from now on. A handshake under
// way, which could not complete any more, is refused, so its client goes to
// TCP at once; what a new client sends is dropped without an answer, so the
// client sends again and reaches the other socket. When it returns, every
// handshake under way ended. Suspending again does nothing.
func (e *Endpoint) Suspend() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.resumed != nil {
		return
	}
	e.resumed = make(chan struct{})
	_ = e.ln.Close()
}

// Resume takes connections again after Suspend, else it does nothing. Accept
// reports a socket that failed meanwhile.
func (e *Endpoint) Resume() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.resumed == nil {
		return
	}
	if ln, err := e.tr.Listen(e.tls, e.quic); err == nil {
		e.ln = ln
	}
	close(e.resumed)
	e.resumed = nil
}

// Close stops taking connections: handshakes under way are refused, and a
// connection still open ends without a word to its client, so the caller
// closes the connections first. It returns once quic-go has let go of the
// socket.
func (e *Endpoint) Close() error {
	e.mu.Lock()
	e.closed = true
	if e.resumed != nil {
		close(e.resumed)
		e.resumed = nil
	}
	ln := e.ln
	e.mu.Unlock()
	return errors.Join(ln.Close(), e.tr.Close())
}

// HandshakeFailed reports whether cause, which ended the context of a
// connection, is a failed handshake: not this process's own refusal, by
// Suspend, Close or the failure of the socket, nor the close of an open
// connection.
func HandshakeFailed(cause error) bool {
	if te, ok := errors.AsType[*quic.TransportError](cause); ok {
		return te.Remote || te.ErrorCode != quic.ConnectionRefused
	}
	if _, closed := errors.AsType[*quic.ApplicationError](cause); closed {
		return false
	}
	return !errors.Is(cause, quic.ErrTransportClosed)
}

// Conn is one QUIC connection whose handshake is complete.
type Conn struct {
	qc     *quic.Conn
	unread *unread
}

// Context returns the connection's context, derived from the one Admit
// returned.
func (c *Conn) Context() context.Context { return c.qc.Context() }

// RemoteAddr returns the client's address: after a client moved to another
// one (RFC 9000 section 9), the new address once the client proved that it
// receives packets there.
func (c *Conn) RemoteAddr() net.Addr { return c.qc.RemoteAddr() }

// LocalAddr returns the address of the connection's socket.
func (c *Conn) LocalAddr() net.Addr { return c.qc.LocalAddr() }

// Close closes the connection with H3_NO_ERROR, unless it already ended.
func (c *Conn) Close() { closeConn(c.qc, "") }

// closeConn closes qc with H3_NO_ERROR and returns once it ended; it does
// nothing to a connection that already did.
func closeConn(qc *quic.Conn, reason string) {
	_ = qc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), reason)
}
