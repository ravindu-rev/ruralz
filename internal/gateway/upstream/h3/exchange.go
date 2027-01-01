// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"

	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// The states of an exchange.
const (
	// waiting is an exchange without a stream.
	waiting int32 = iota
	// streaming is one with a stream.
	streaming
	// moved is one that gave up waiting for a stream.
	moved
)

// noHost is a Host quic-go refuses to send, before it writes a byte.
const noHost = "\x00"

var (
	// errMoved ends an exchange whose request takes another connection.
	errMoved = errors.New("h3: the server's stream limit is reached")
	// errClosed ends an exchange whose response body was closed early.
	errClosed = errors.New("h3: the response body was closed")
	// errOver ends the request body of an exchange whose response is over.
	errOver = errors.New("h3: the response ended before the request")
)

// exchange is one request on one connection.
//
// It is the context of the request quic-go sees: the values of the caller's
// context and a cancellation of its own, which the caller's ends too, until
// the response is over. quic-go resets both halves of a stream when the
// context of its request ends, which is the only way to reset them, and a
// context that ended together with the response would reset a request the
// server is still reading.
//
// It also answers for the hooks of httptrace, through which quic-go shows the
// two things the pool has to know: that the request got a stream, and that its
// header went out.
type exchange struct {
	context.Context
	cancel context.CancelCauseFunc
	// unwatch stops following the caller's context.
	unwatch func() bool

	p *Pool
	m *member
	// alone and reused are the grant's.
	alone, reused bool
	// caller is the request of the caller, and req the one quic-go sends.
	caller *http.Request
	req    http.Request
	trace  httptrace.ClientTrace
	// up is the request's body; nil without one.
	up *upload

	state atomic.Int32
	// wait moves the request away from a server that gives it no stream.
	wait clock.Timer
	// asked is set by quic-go's first question for the hooks, and wrote once
	// it wrote the request's header; both belong to the goroutine that runs
	// roundTrip until the body's goroutine starts.
	asked, wrote bool

	// The pool's mutex guards what the exchange still holds (Pool.settle).
	counted, answered, uploaded, returned bool
}

// newExchange prepares sending req, with body as its body, on the connection
// of g.
func newExchange(p *Pool, g grant, req *http.Request, body io.ReadCloser) *exchange {
	x := &exchange{p: p, m: g.m, alone: g.alone, reused: g.reused, caller: req}
	x.Context, x.cancel = context.WithCancelCause(context.WithoutCancel(req.Context()))
	if t := httptrace.ContextClientTrace(req.Context()); t != nil {
		x.trace = *t
	}
	wroteHeaders, wroteRequest := x.trace.WroteHeaders, x.trace.WroteRequest
	x.trace.WroteHeaders = func() {
		x.wrote = true
		if wroteHeaders != nil {
			wroteHeaders()
		}
	}
	x.trace.WroteRequest = func(info httptrace.WroteRequestInfo) {
		if info.Err != nil && !x.wrote {
			x.unsent(info.Err)
		}
		if wroteRequest != nil {
			wroteRequest(info)
		}
	}
	x.req = *req.WithContext(x) //nolint:contextcheck // x keeps the values of the request's own context.
	x.req.Body = nil
	if body != nil {
		x.up = &upload{x: x, rc: body}
		x.req.Body = x.up
	} else {
		x.uploaded = true
	}
	if m := req.Method; m == http3.MethodGet0RTT || m == http3.MethodHead0RTT {
		// quic-go takes these two for commands of its own, and would send GET
		// or HEAD in their place; once the request has a stream they are
		// methods like any other (began).
		x.req.Method = http.MethodGet
	}
	return x
}

// Value implements context.Context. It answers httptrace's key with the hooks
// of the exchange, and every other key through the caller's context.
func (x *exchange) Value(key any) any {
	if x.p.probe.Value(key) == nil {
		return x.Context.Value(key)
	}
	if !x.asked {
		x.asked = true
		x.began()
	}
	return &x.trace
}

// began runs when quic-go asks for the hooks for the first time: the request
// has a stream and nothing of it was written.
func (x *exchange) began() {
	if x.wait != nil {
		x.wait.Stop()
	}
	if !x.state.CompareAndSwap(waiting, streaming) {
		// The request moved away in the same moment. Ending its context is
		// not enough: quic-go acts on that on another goroutine, and could
		// send the header first.
		x.cancel(errMoved)
		x.req.Host = noHost
		return
	}
	x.req.Method = x.caller.Method
	x.p.began(x)
}

// got reports whether the request got a stream.
func (x *exchange) got() bool { return x.state.Load() == streaming }

// move ends the wait for a stream, on the timer's goroutine: a panic fails the
// request.
func (x *exchange) move() {
	defer goroutine.Catch(func(f goroutine.Fault) { x.cancel(f.Err()) })
	if x.state.CompareAndSwap(waiting, moved) {
		x.p.refused(x)
		x.cancel(errMoved)
	}
}

// unsent ends an exchange whose header quic-go could not send. quic-go goes on
// to wait for a response, which the server gives only if it was the server
// that stopped the header.
func (x *exchange) unsent(err error) {
	if _, ok := errors.AsType[*http3.Error](err); !ok {
		x.cancel(err)
	}
}

// fault returns why the exchange failed with err: what ended it, when that was
// not the server or the connection.
func (x *exchange) fault(err error) error {
	if x.Err() != nil {
		err = context.Cause(x.Context)
	}
	return fault(err)
}

// roundTrip sends the request and returns the head of its response.
func (x *exchange) roundTrip() (*http.Response, error) {
	if x.trace.GotConn != nil {
		x.trace.GotConn(httptrace.GotConnInfo{Conn: x.m.tracked, Reused: x.reused, WasIdle: x.reused && x.alone})
	}
	ctx := x.caller.Context()
	x.unwatch = context.AfterFunc(ctx, func() { x.cancel(context.Cause(ctx)) })
	if !x.alone {
		x.wait = x.p.clk.AfterFunc(streamWait, x.move)
	}
	resp, err := x.m.conn.h3.RoundTrip(&x.req)
	if x.wait != nil {
		x.wait.Stop()
	}
	if err == nil && x.Err() != nil {
		// The exchange ended before the response came, such as by a request
		// body that failed: the server answered the part that it had. That
		// answer does not count, and quic-go resets the stream by itself.
		err = x.Err()
	}
	if err != nil {
		err = x.fault(err)
		x.unwatch()
		if x.up != nil && x.wrote {
			x.up.stop()
		}
		if x.state.Load() == waiting && (ctx.Err() == nil || x.alone) {
			// The connection ended or is closing, or it had no stream for its
			// only request.
			x.p.leave(x.m)
		}
		// quic-go reset the stream, whatever the request's body still does.
		x.p.settle(x, true, true)
		return nil, err
	}
	if x.up != nil && !x.wrote {
		// The server answered before it took the whole header; quic-go sends
		// no body then, and leaves it to the caller.
		_ = x.up.Close()
	}
	resp.Request, resp.Body = x.caller, &download{x: x, rc: resp.Body}
	return resp, nil
}

// upload is the body of a request as quic-go reads it, on a goroutine of its
// own that outlives the response of a server that answers early.
type upload struct {
	x    *exchange
	rc   io.ReadCloser
	once sync.Once
	// over is set once the response is over: nothing more is sent.
	over atomic.Bool
	// done is set once quic-go is done with the body.
	done atomic.Bool
}

// Read implements io.Reader. A failure of the caller's body fails the request,
// which could never be complete.
func (u *upload) Read(b []byte) (int, error) {
	if u.over.Load() {
		return 0, errOver
	}
	n, err := u.rc.Read(b)
	switch {
	case errors.Is(err, io.EOF):
	case u.over.Load():
		return 0, errOver
	case err != nil:
		u.x.cancel(err)
	}
	return n, err
}

// Close implements io.Closer; quic-go calls it once it is done with the body.
func (u *upload) Close() error {
	u.done.Store(true)
	u.close()
	u.x.p.settle(u.x, false, true)
	return nil
}

// stop ends the body: the Read in progress and every later one fails, upon
// which quic-go resets the request's half of the stream.
func (u *upload) stop() {
	u.over.Store(true)
	u.close()
}

// close closes the caller's body, once.
func (u *upload) close() { u.once.Do(func() { _ = u.rc.Close() }) }

// download is the body of a response.
type download struct {
	x    *exchange
	rc   io.ReadCloser
	over atomic.Bool
}

// Read implements io.Reader.
func (d *download) Read(b []byte) (int, error) {
	n, err := d.rc.Read(b)
	if err == nil {
		return n, nil
	}
	if !errors.Is(err, io.EOF) {
		err = d.x.fault(err)
	}
	d.finish(false)
	return n, err
}

// Close implements io.Closer. Closing a response before its end cancels the
// rest of the exchange.
func (d *download) Close() error {
	d.finish(true)
	return nil
}

// finish ends the exchange once: closed tells a response closed before its end
// from one read to its end, or to its failure.
func (d *download) finish(closed bool) {
	if !d.over.CompareAndSwap(false, true) {
		return
	}
	x := d.x
	x.unwatch()
	uploading := x.up != nil && !x.up.done.Load()
	if closed {
		if uploading {
			// Only quic-go's watch on the context can reset the request's
			// half, and closing rc would end the watch.
			x.cancel(errClosed)
		} else {
			_ = d.rc.Close()
		}
	}
	if uploading {
		x.up.stop()
		if !closed {
			// What was read of the request may still wait for the server to
			// take it, and keeps its place until then.
			x.p.settle(x, true, false)
			x.p.clk.AfterFunc(uploadGrace, x.abandon)
			return
		}
	}
	x.p.settle(x, true, true)
}

// abandon gives up a connection on which a server neither takes nor refuses
// what was sent of a request it answered: quic-go has no way left to reset it.
func (x *exchange) abandon() {
	defer goroutine.Catch(func(f goroutine.Fault) { x.p.broke(x.m, f) })
	if !x.up.done.Load() {
		x.p.leave(x.m)
	}
}
