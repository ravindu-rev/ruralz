// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// The wait before the Server closes a connection it sent GOAWAY on, once no
// request runs on it: long enough for the GOAWAY to reach the client, for a
// request already on its way to be refused rather than lost, and for the
// client to ask again for response data that got lost.
const (
	// minQuiet is net/http's wait after an HTTP/2 GOAWAY.
	minQuiet = 250 * time.Millisecond
	// quietProbes is the wait in probe timeouts of the connection (RFC 9002
	// section 6.2.1), after which QUIC has asked twice for a lost end.
	quietProbes = 3
	// maxAckDelay is the time a QUIC client may hold an acknowledgment back
	// (RFC 9000 section 18.2).
	maxAckDelay = 25 * time.Millisecond
	// readTime is how long after its last response a connection stays open at
	// the least. A client loses with a QUIC connection what it received and has
	// not read yet, as it does not on TCP. One that is done closes the
	// connection itself, so the wait seldom runs out.
	readTime = 5 * time.Second
)

// headerSpare is how far the header section ceiling stays below
// Options.MaxHeaderBytes. quic-go reads a section into a buffer that doubles
// until the section fits with bytes.MinRead bytes to spare, so one of 256 KiB
// would take 512 KiB, twice what docs/architecture/03-data-plane.md "Bounded
// resources" counts per stream.
const headerSpare = bytes.MinRead

// Options configure a Server. All but Clock and ErrorLog are required.
type Options struct {
	// Handler serves every request.
	Handler http.Handler
	// ReadHeaderTimeout resets a stream whose header section is not complete
	// that long after it opened.
	ReadHeaderTimeout time.Duration
	// IdleTimeout closes a connection that carries no request.
	IdleTimeout time.Duration
	// MaxHeaderBytes is the most memory the header section of a stream takes
	// as it is read, a power of two. A section within headerSpare bytes of it
	// or above gets a plain 431 before the handler.
	MaxHeaderBytes int
	// Clock times the close of connections after GOAWAY and the deadlines
	// this package sets on streams, so it must track wall time; nil means
	// clock.Real().
	Clock clock.Clock
	// ErrorLog receives the errors of the HTTP/3 server; nil discards them.
	ErrorLog slog.Handler
}

// Server is one server shard: it serves the connections it is given with one
// http.Handler. A Server is never changed once serving.
type Server struct {
	h   http.Handler
	clk clock.Clock
	log *slog.Logger
	srv *http3.Server

	mu sync.Mutex
	// conns are the connections quic-go serves for this Server.
	conns map[*quic.Conn]*served
	// leaving is set once Shutdown or Close began, closing once every
	// connection left is to be closed.
	leaving, closing bool
	// left is closed once the Server takes no more connections and every one
	// it had ended, its handlers included.
	left chan struct{}
}

// NewServer returns a Server. It holds nothing until it serves, so one that
// never does needs no Close.
func NewServer(o Options) *Server {
	s := &Server{
		h:     o.Handler,
		clk:   o.Clock,
		conns: make(map[*quic.Conn]*served),
		left:  make(chan struct{}),
	}
	if s.clk == nil {
		s.clk = clock.Real()
	}
	errLog := o.ErrorLog
	if errLog == nil {
		errLog = slog.DiscardHandler
	}
	s.log = slog.New(atLeastWarn{errLog})
	s.srv = &http3.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		MaxHeaderBytes:    o.MaxHeaderBytes - headerSpare,
		ReadHeaderTimeout: o.ReadHeaderTimeout,
		IdleTimeout:       o.IdleTimeout,
		ConnContext:       s.connContext,
		Logger:            s.log,
	}
	return s
}

// atLeastWarn passes on the records of quic-go that report a fault. Those
// below warning name each request's host and target, which the process log
// never holds.
type atLeastWarn struct{ slog.Handler }

// Enabled implements slog.Handler.
func (h atLeastWarn) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn && h.Handler.Enabled(ctx, l)
}

// WithAttrs implements slog.Handler.
func (h atLeastWarn) WithAttrs(as []slog.Attr) slog.Handler {
	return atLeastWarn{h.Handler.WithAttrs(as)}
}

// WithGroup implements slog.Handler.
func (h atLeastWarn) WithGroup(name string) slog.Handler {
	return atLeastWarn{h.Handler.WithGroup(name)}
}

// Serve serves c until the connection ended and every handler it ran
// returned. It returns false, with c untouched, when the Server takes no
// connections any more, so the caller can give c to another one.
func (s *Server) Serve(c *Conn) bool {
	_ = s.srv.ServeQUICConn(c.qc)
	if !s.forget(c.qc) {
		// quic-go refused the connection before connContext saw it, as a
		// server does that is shutting down.
		return false
	}
	// A client that allows fewer than three unidirectional streams, which RFC
	// 9114 section 6.2 forbids, leaves quic-go no control stream; quic-go
	// then returns without closing the connection.
	_ = c.qc.CloseWithError(quic.ApplicationErrorCode(http3.ErrCodeGeneralProtocolError), "")
	return true
}

// connContext is quic-go's ConnContext: it records a connection the server
// took and puts its record in the context its requests derive from.
func (s *Server) connContext(ctx context.Context, qc *quic.Conn) context.Context {
	c := &served{qc: qc, clk: s.clk, slots: make(chan struct{}, MaxStreams)}
	s.mu.Lock()
	s.conns[qc] = c
	leaving, closing := s.leaving, s.closing
	s.mu.Unlock()
	switch {
	case closing:
		closeConn(qc)
	case leaving:
		c.leave()
	}
	return context.WithValue(ctx, servedKey{}, c)
}

// forget drops the record of a connection that ended; false when the server
// never took it.
func (s *Server) forget(qc *quic.Conn) bool {
	s.mu.Lock()
	c, ok := s.conns[qc]
	delete(s.conns, qc)
	s.mu.Unlock()
	if ok {
		c.gone()
	}
	return ok
}

// Shutdown stops taking connections and lets those it has finish: each gets
// one GOAWAY, refuses later streams with H3_REQUEST_REJECTED, which a client
// may send again elsewhere, and closes once it runs no request. It returns
// when every connection ended and its handlers returned, or with ctx's error
// once ctx is done, after closing the connections that are left; it does not
// wait for the handlers of those.
func (s *Server) Shutdown(ctx context.Context) error {
	s.leave() //nolint:contextcheck // the context that leave hands to quic-go never ends, as it says there.
	select {
	case <-s.left:
		return nil
	case <-ctx.Done():
		s.closeConns()
		return ctx.Err()
	}
}

// Close stops taking connections and closes every one at once, without
// waiting for their handlers, as http.Server.Close does.
func (s *Server) Close() error {
	s.leave()
	s.closeConns()
	return nil
}

// leave starts the graceful shutdown, once.
func (s *Server) leave() {
	s.mu.Lock()
	if s.leaving {
		s.mu.Unlock()
		return
	}
	s.leaving = true
	conns := slices.Collect(maps.Values(s.conns))
	s.mu.Unlock()
	// quic-go's Shutdown sends the GOAWAYs and returns once the last handler
	// did. Its context never ends: at its end quic-go would close every
	// connection itself and wait for the handlers, however long they take.
	go func() {
		defer close(s.left)
		_ = s.srv.Shutdown(context.Background())
	}()
	for _, c := range conns {
		c.leave()
	}
}

// closeConns closes every connection the Server has or still takes.
func (s *Server) closeConns() {
	s.mu.Lock()
	s.closing = true
	conns := slices.Collect(maps.Values(s.conns))
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Go(func() { closeConn(c.qc) })
	}
	wg.Wait()
}

// served is one connection the Server serves.
type served struct {
	qc  *quic.Conn
	clk clock.Clock
	// slots holds one token per running handler.
	slots chan struct{}

	mu sync.Mutex
	// active counts the requests between begin and end, those waiting for a
	// slot included, and answered is when the last one ended.
	active   int
	answered time.Time
	// leaving is set once GOAWAY was sent; ended once the connection did.
	leaving, ended bool
	// quiet runs while the connection is leaving without a request; round
	// tells its latest timer from one that fired as a request began.
	quiet clock.Timer
	round int
}

// servedKey keys the served in a request's context.
type servedKey struct{}

// begin counts a request in.
func (c *served) begin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active++
	c.stopQuiet()
}

// end counts a request out.
func (c *served) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active--
	c.answered = c.clk.Now()
	c.rest()
}

// leave closes the connection as soon as it has been without a request for
// the quiet time.
func (c *served) leave() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.leaving = true
	c.rest()
}

// gone stops the timer of a connection that ended.
func (c *served) gone() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ended = true
	c.stopQuiet()
}

// rest starts the quiet time of a leaving connection without a request; the
// caller holds c.mu.
func (c *served) rest() {
	if !c.leaving || c.ended || c.active > 0 || c.quiet != nil {
		return
	}
	round := c.round
	c.quiet = c.clk.AfterFunc(c.quietTime(), func() {
		c.mu.Lock()
		still := c.round == round
		c.mu.Unlock()
		if still {
			closeConn(c.qc)
		}
	})
}

// stopQuiet ends the quiet time, if one runs; the caller holds c.mu.
func (c *served) stopQuiet() {
	c.round++
	if c.quiet != nil {
		c.quiet.Stop()
		c.quiet = nil
	}
}

// quietTime returns quietProbes probe timeouts of the connection, at least
// minQuiet and at least what is left of the readTime of its last response; the
// caller holds c.mu.
func (c *served) quietTime() time.Duration {
	st := c.qc.ConnectionStats()
	quiet := max(minQuiet, quietProbes*(st.SmoothedRTT+max(4*st.MeanDeviation, time.Millisecond)+maxAckDelay))
	if c.answered.IsZero() {
		return quiet
	}
	return max(quiet, readTime-c.clk.Now().Sub(c.answered))
}

// serveHTTP is quic-go's handler: it takes the stream over from quic-go and
// runs the Server's handler on it, in one of the connection's slots.
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	c := r.Context().Value(servedKey{}).(*served)
	x := newExchange(s.clk, w, r)
	c.begin()
	defer c.end()
	select {
	case c.slots <- struct{}{}:
	case <-r.Context().Done():
		x.reset(http3.ErrCodeRequestCanceled)
		return
	}
	defer func() { <-c.slots }()
	if err := x.settle(); err != nil || r.Context().Err() != nil {
		x.reset(x.abortCode())
		return
	}
	s.run(x)
}

// run runs the handler and ends the exchange: a handler that returned
// completes the response, one that panicked resets the stream. A panic other
// than http.ErrAbortHandler is logged with its stack, as net/http logs it.
func (s *Server) run(x *exchange) {
	completed := false
	defer func() {
		if v := recover(); v != nil && v != http.ErrAbortHandler { //nolint:errorlint // net/http compares the panic value too
			s.log.Error("HTTP/3 handler panicked", catalog.KeyError, fmt.Sprint(v), catalog.KeyStack, string(debug.Stack()))
		}
		x.end(completed)
	}()
	s.h.ServeHTTP(x.w, x.r)
	completed = true
}
