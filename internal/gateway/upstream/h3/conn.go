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
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// receiveBufferWarning is the environment variable that turns off quic-go's
// warning about a small UDP receive buffer.
const receiveBufferWarning = "QUIC_GO_DISABLE_RECEIVE_BUFFER_WARNING"

// quicHandshakeTimeout is quic-go's own bound of a handshake, in real time.
// The context of Dial and Config.HandshakeTimeout end every handshake long
// before, on the clock of the caller.
const quicHandshakeTimeout = time.Hour

var (
	// ErrHandshakeTimeout is the failure of a handshake that ran past
	// Config.HandshakeTimeout.
	ErrHandshakeTimeout = errors.New("h3: the QUIC handshake timed out")
	// ErrSilent is the failure of the requests on a connection that closed
	// because the server left a ping unanswered (Config.PingTimeout).
	ErrSilent = errors.New("h3: the server stopped answering")
	// errNoStream is what a Conn returns where a TCP connection would move
	// bytes.
	errNoStream = errors.New("h3: a QUIC connection carries streams, not bytes")
)

// HandshakeError is the failure of a handshake with a server that answered:
// the TLS handshake failed, its peer's certificate did not verify, or it ran
// out of time. A server refuses a client certificate only after the client
// completed the handshake, so requests fail with it too.
type HandshakeError struct{ Err error }

// Error implements error.
func (e *HandshakeError) Error() string { return "h3: QUIC handshake: " + e.Err.Error() }

// Unwrap returns the cause.
func (e *HandshakeError) Unwrap() error { return e.Err }

// Config are the settings of a connection; every field is required.
type Config struct {
	// Clock runs HandshakeTimeout.
	Clock clock.Clock
	// TLS configures the handshake; Dial sets the ALPN protocol.
	TLS *tls.Config
	// HandshakeTimeout ends a handshake that is not complete this long after
	// the server's first answer.
	HandshakeTimeout time.Duration
	// PingAfter is how long the server may be silent before it is pinged, and
	// PingTimeout how long it may leave that ping, or any other packet that
	// asks for an answer, unanswered before the connection closes. A
	// PingTimeout under twice PingAfter pings after half of PingTimeout.
	PingAfter, PingTimeout time.Duration
	// MaxResponseHeaderBytes caps the header section and the trailer section
	// of a response.
	MaxResponseHeaderBytes int
	// MaxAhead is how much of each response the server may send before
	// somebody reads it.
	MaxAhead uint64
}

// quic returns quic-go's settings. The server opens no request streams, no
// request goes out before the handshake is complete, and HTTP datagrams are
// off. The connection has room for what every response on it may have ahead, and
// for the server's own streams, so responses that nobody reads never hold up
// another one.
func (c *Config) quic() *quic.Config {
	all := (assumedStreams + 1) * c.MaxAhead
	return &quic.Config{
		HandshakeIdleTimeout:           quicHandshakeTimeout,
		KeepAlivePeriod:                c.PingAfter,
		MaxIdleTimeout:                 c.PingTimeout,
		MaxIncomingStreams:             -1,
		InitialStreamReceiveWindow:     c.MaxAhead,
		MaxStreamReceiveWindow:         c.MaxAhead,
		InitialConnectionReceiveWindow: all,
		MaxConnectionReceiveWindow:     all,
	}
}

// Conn is one QUIC connection to an Endpoint whose handshake is complete.
type Conn struct {
	qc   *quic.Conn
	h3   *http3.ClientConn
	tr   *quic.Transport
	sock net.Conn
}

// Conn stands in for a TCP connection where one is counted and named
// (httptrace.GotConnInfo).
var _ net.Conn = (*Conn)(nil)

// Dial opens a connection over sock, a UDP socket connected to one address of
// an Endpoint, which it closes with the connection or on an error.
//
// A QUIC handshake is dial and TLS handshake in one, so its two bounds meet at
// the server's first answer. Until then ctx bounds it, as it bounds a TCP
// dial, and its failure is a plain error: the address is not reachable, or
// what listens there refuses the connection or offers no QUIC version in
// common, and another address may do better. From then on
// Config.HandshakeTimeout alone bounds it, whatever becomes of ctx, and its
// failure is a [HandshakeError]. A panic on the goroutine of the handshake goes on
// here.
func Dial(ctx context.Context, sock net.Conn, cfg Config) (opened *Conn, err error) {
	if err := silenceBufferWarning(); err != nil {
		_ = sock.Close()
		return nil, err
	}
	s := newSocket(sock)
	c := &Conn{tr: &quic.Transport{Conn: s}, sock: sock}
	defer func() {
		if opened == nil {
			c.release()
		}
	}()
	tc := cfg.TLS.Clone()
	tc.NextProtos = []string{http3.NextProtoH3}
	hctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	defer cancel(nil)
	done := make(chan error, 1)
	go func() {
		done <- goroutine.Try(func() (err error) {
			c.qc, err = c.tr.Dial(hctx, sock.RemoteAddr(), tc, cfg.quic())
			return err
		})
	}()
	// handshake waits for the end of the handshake with a server that
	// answered.
	handshake := func() error {
		t := cfg.Clock.AfterFunc(cfg.HandshakeTimeout, func() { cancel(ErrHandshakeTimeout) })
		defer t.Stop()
		return handshakeError(<-done)
	}
	select {
	case <-s.answered():
		err = handshake()
	case err = <-done:
		if isDone(s.answered()) {
			err = handshakeError(err)
		}
	case <-ctx.Done():
		if isDone(s.answered()) {
			err = handshake()
			break
		}
		cancel(context.Cause(ctx))
		err = <-done
	}
	if f, ok := errors.AsType[goroutine.Fault](err); ok {
		f.Raise()
	}
	if err != nil {
		return nil, err
	}
	c.h3 = (&http3.Transport{DisableCompression: true, MaxResponseHeaderBytes: cfg.MaxResponseHeaderBytes}).NewClientConn(c.qc)
	return c, nil
}

// handshakeError marks err, the end of a handshake with a server that
// answered, unless the server refused the connection as such: it speaks no
// QUIC version of ours, or it takes no connection.
func handshakeError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*quic.VersionNegotiationError](err); ok {
		return err
	}
	if te, ok := errors.AsType[*quic.TransportError](err); ok && te.Remote && te.ErrorCode == quic.ConnectionRefused {
		return err
	}
	return &HandshakeError{Err: err}
}

// fault gives the failure of an open connection the type its callers tell
// apart.
func fault(err error) error {
	if te, ok := errors.AsType[*quic.TransportError](err); ok && te.ErrorCode.IsCryptoError() {
		return &HandshakeError{Err: err}
	}
	if _, ok := errors.AsType[*quic.IdleTimeoutError](err); ok {
		return fmt.Errorf("%w: %w", ErrSilent, err)
	}
	return err
}

// silenceBufferWarning keeps quic-go from writing to the standard logger,
// past the Node's log format, when the kernel grants a socket less buffer
// than quic-go asks for.
func silenceBufferWarning() error {
	if _, set := os.LookupEnv(receiveBufferWarning); set {
		return nil
	}
	if err := os.Setenv(receiveBufferWarning, "true"); err != nil {
		return fmt.Errorf("h3: %w", err)
	}
	return nil
}

// isDone reports whether ch is closed.
func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// ended is closed once the connection closed, whoever closed it.
func (c *Conn) ended() <-chan struct{} { return c.qc.Context().Done() }

// release lets go of the socket. A connection still open ends without a word
// to the server.
func (c *Conn) release() {
	_ = c.tr.Close()
	_ = c.sock.Close()
}

// Close closes the connection with H3_NO_ERROR, and with it every request on
// it; it returns once the connection ended.
func (c *Conn) Close() error {
	return c.qc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeNoError), "")
}

// LocalAddr implements net.Conn.
func (c *Conn) LocalAddr() net.Addr { return c.qc.LocalAddr() }

// RemoteAddr implements net.Conn.
func (c *Conn) RemoteAddr() net.Addr { return c.qc.RemoteAddr() }

// Read implements net.Conn; it always fails.
func (*Conn) Read([]byte) (int, error) { return 0, errNoStream }

// Write implements net.Conn; it always fails.
func (*Conn) Write([]byte) (int, error) { return 0, errNoStream }

// SetDeadline implements net.Conn; it always fails.
func (*Conn) SetDeadline(time.Time) error { return errNoStream }

// SetReadDeadline implements net.Conn; it always fails.
func (*Conn) SetReadDeadline(time.Time) error { return errNoStream }

// SetWriteDeadline implements net.Conn; it always fails.
func (*Conn) SetWriteDeadline(time.Time) error { return errNoStream }
