// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// settleWait bounds how long a request waits for its handler while the
// Server finds out whether it has content (target): a client ends the stream
// of a request without content in the packet of its header section, so only
// reordering, loss, or content that comes late, makes a request wait at all.
const settleWait = 200 * time.Millisecond

// dropWait bounds how long the end of an exchange waits for the rest of the
// request that already came (target), which is there unless it has a gap.
const dropWait = time.Millisecond

// protoHTTP3 is a request's Proto. quic-go puts the :protocol of an
// extended CONNECT there.
const protoHTTP3 = "HTTP/3.0"

// exchange is one request and its response on one stream.
type exchange struct {
	clk clock.Clock
	// str and qs are nil once the exchange ended.
	str *http3.Stream
	qs  *quic.Stream
	// unread is the connection's, which has a record of the stream until the
	// exchange ends.
	unread *unread
	r      *http.Request // the handler's
	w      *writer
	// body is what the handler reads; r.Body holds it unless the request
	// proved to have no content.
	body *body
	// sendsFirst is set for a client that shows no response before its whole
	// request is out.
	sendsFirst bool
	// cancel ends the request's context.
	cancel context.CancelFunc
}

// newExchange takes the stream of w and r over from quic-go, whose server
// leaves a stream taken over to its new owner: end or reset closes it.
func newExchange(clk clock.Clock, u *unread, w http.ResponseWriter, r *http.Request) *exchange {
	str := w.(http3.HTTPStreamer).HTTPStream()
	x := &exchange{clk: clk, str: str, qs: str.QUICStream(), unread: u, sendsFirst: sendsFirst(r.Header)}
	u.take(str.StreamID())
	ctx, cancel := context.WithCancel(r.Context())
	x.cancel = cancel
	// quic-go writes the trailer section it received to the Trailer field of
	// r, its own request; the handler's keeps the announced one, whose
	// values body.finish fills in.
	x.r = r.WithContext(ctx)
	x.r.Proto = protoHTTP3
	x.body = &body{x: x, src: r.Body, from: r, announced: r.Trailer, left: r.ContentLength}
	x.r.Body = x.body
	x.w = newWriter(x, w, r.Method == http.MethodHead)
	if expect := x.r.Header["Expect"]; len(expect) > 0 {
		// As net/http on HTTP/2: any other expectation is ignored.
		x.w.owesContinue.Store(hasToken(expect, "100-continue"))
		delete(x.r.Header, "Expect")
	}
	return x
}

// hasToken reports whether a list-valued field holds token, compared without
// regard to case.
func hasToken(values []string, token string) bool {
	for _, v := range values {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// settle finds out whether a request has content where its header section
// does not tell. An HTTP/2 HEADERS frame says whether it ends the stream; in
// HTTP/3 the end is a fact of the QUIC stream, which quic-go does not pass
// on, so every request without Content-Length would have to be sent on as
// one of unknown length: chunked over HTTP/1.1, never tried again and never
// cached. settle waits for the end of the stream, or for what follows the
// header section, for at most settleWait where a request with content is
// unusual: under the methods that define none and with a Content-Length of
// 0. Under any other method it looks without waiting. A request it could not
// settle keeps its unknown length.
//
// An error means that the client reset the stream, or sent content past a
// Content-Length of 0, for which quic-go reset it: no handler sees such a
// request.
func (x *exchange) settle() error {
	switch {
	case x.r.Method == http.MethodConnect, x.r.ContentLength > 0, x.w.owesContinue.Load():
		return nil
	case x.r.ContentLength < 0 && !contentUnusual(x.r.Method) && !x.received():
		return nil
	}
	defer func() { _ = x.qs.SetReadDeadline(time.Time{}) }()
	_ = x.qs.SetReadDeadline(x.clk.Now().Add(settleWait))
	var b [1]byte
	_, err := x.qs.Peek(b[:])
	if err == nil {
		if x.r.ContentLength < 0 {
			return nil
		}
		// Content, a trailer section or a frame of a type unknown to
		// quic-go: only the last two may follow a Content-Length of 0.
		_, err = x.body.Read(b[:])
	} else if errors.Is(err, io.EOF) {
		// quic-go learns of the end by reading it.
		_, err = x.body.Read(b[:])
	}
	switch {
	case errors.Is(err, io.EOF):
	case errors.Is(err, os.ErrDeadlineExceeded) && x.r.ContentLength == 0:
	case errors.Is(err, os.ErrDeadlineExceeded):
		return nil
	default:
		return err
	}
	x.r.ContentLength = 0
	x.r.Body = http.NoBody
	return nil
}

// contentUnusual reports the methods whose requests have no content as a
// rule: those of RFC 9110 that define no meaning for it.
func contentUnusual(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodDelete, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

// received reports whether the end of the request already arrived, though
// not necessarily everything before it: the client sent it all.
func (x *exchange) received() bool {
	var known atomic.Bool
	x.qs.SetReceiveFinalSizeCallback(func(int64) { known.Store(true) })
	if known.Load() {
		return true
	}
	x.qs.SetReceiveFinalSizeCallback(nil)
	return false
}

// end ends the exchange once the handler is done: a handler that completed
// has its response completed, and the client is told that what is left of
// the request is not needed; any other end resets the stream.
func (x *exchange) end(completed bool) {
	defer x.cancel()
	x.body.stop()
	switch {
	case !x.w.finish(completed):
		x.reset(x.abortCode())
	case !x.takeRest():
		x.reset(http3.ErrCodeRequestCanceled)
	default:
		x.stopReading(http3.ErrCodeNoError)
		_ = x.str.Close()
	}
	x.letGo()
}

// takeRest reads and drops the rest of the request of a client that sends it
// all before it shows the response, unless it already did. It has as long as
// the handler had to read it, so no time where no deadline was set. It returns
// false when the client was not done by then, which would now wait for ever: a
// reset ends its wait.
func (x *exchange) takeRest() bool {
	until := x.body.deadline()
	if !x.sendsFirst || until.IsZero() || x.received() {
		return true
	}
	x.cancel() // The handler returned, so what still runs for it ends.
	_ = x.qs.SetReadDeadline(until)
	_, err := io.Copy(io.Discard, rest{x})
	return !errors.Is(err, os.ErrDeadlineExceeded)
}

// rest reads what is left of the request, frames and all.
type rest struct{ x *exchange }

// Read implements io.Reader.
func (r rest) Read(p []byte) (int, error) {
	n, err := r.x.qs.Read(p)
	r.x.unread.advance(r.x.qs.StreamID(), int64(n))
	return n, err
}

// letGo drops the stream, which nothing uses any more. Something may still
// have the request, such as a dial to an Upstream that net/http completes for
// later ones, and must not hold the memory of a connection that ended.
func (x *exchange) letGo() {
	x.str, x.qs, x.w.hw = nil, nil, nil
	x.body.src, x.body.from = nil, nil
}

// reset resets both directions of the stream with code.
func (x *exchange) reset(code http3.ErrCode) {
	x.cancel()
	x.stopReading(code)
	x.str.CancelWrite(quic.StreamErrorCode(code))
}

// stopReading tells the client with code that what is left of the request is
// not needed. It first reads and drops what already came, which would stay in
// memory until the client has the whole response.
func (x *exchange) stopReading(code http3.ErrCode) {
	id := x.qs.StreamID()
	if n := x.unread.left(id); n > 0 {
		_ = x.qs.SetReadDeadline(x.clk.Now().Add(dropWait))
		_, _ = io.CopyN(io.Discard, rest{x}, n)
	}
	x.str.CancelRead(quic.StreamErrorCode(code))
	x.unread.give(id)
}

// abortCode returns the code of a stream reset for an aborted request.
func (x *exchange) abortCode() http3.ErrCode {
	if x.body.malformed.Load() {
		return http3.ErrCodeMessageError
	}
	return http3.ErrCodeInternalError
}

// body is the request body a handler reads. Read may run on another
// goroutine than the handler's, and Close and setDeadline beside it.
type body struct {
	x   *exchange
	src io.Reader
	// from is quic-go's request, in whose Trailer it leaves the trailer
	// section at the end of the content; announced is the map the handler
	// holds, with a nil value for each name of the Trailer field.
	from      *http.Request
	announced http.Header
	// malformed is set once the content proved shorter than its
	// Content-Length.
	malformed atomic.Bool

	// gate orders Close with setDeadline, so a deadline set late never makes
	// a Read wait that Close ended; closed is set under it.
	gate   sync.Mutex
	closed atomic.Bool
	// until is the last deadline set that had not passed yet. One that had
	// only ends a Read.
	until time.Time

	mu   sync.Mutex // held by the one Read at a time
	left int64      // content to come by the Content-Length, negative without one
	err  error      // what ended the content
}

// Read implements io.Reader. The first Read of a request that expects 100
// Continue sends it.
//
// The Read that takes in the last of a declared length returns once the
// stream proved to end there, and returns nothing when it does not: content
// past its Content-Length makes a request malformed, which an intermediary
// must not forward (RFC 9114 section 4.1.2), and an Upstream that got every
// declared byte would take the request for whole. A client must end the
// stream after its request whatever the server does (RFC 9114 section 4.1),
// so the wait keeps no response back.
func (b *body) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.closed.Load():
		return 0, http.ErrBodyReadAfterClose
	case b.err != nil:
		return 0, b.err
	case len(p) == 0:
		return 0, nil
	}
	b.x.w.sendContinue()
	for {
		n, err := b.src.Read(p)
		if n > 0 {
			b.x.unread.advance(b.x.qs.StreamID(), int64(n))
		}
		if b.left -= int64(n); n > 0 && b.left == 0 {
			for err == nil {
				_, err = b.src.Read(nil)
			}
			if !errors.Is(err, io.EOF) {
				n = 0
			}
		}
		if err != nil {
			b.err = b.finish(err)
		}
		// quic-go returns neither data nor an error as it takes in the
		// trailer section.
		if n > 0 || err != nil {
			return n, b.err
		}
	}
}

// finish takes in the end of the content, err, and returns what the handler
// gets for it. It gives the announced trailer fields their values, as
// net/http does on HTTP/2, which drops a field no Trailer field announced.
func (b *body) finish(err error) error {
	switch {
	case errors.Is(err, io.EOF):
		for k := range b.announced {
			if vs, ok := b.from.Trailer[k]; ok {
				b.announced[k] = vs
			}
		}
	case errors.Is(err, io.ErrUnexpectedEOF):
		b.malformed.Store(true)
	case b.closed.Load():
		return http.ErrBodyReadAfterClose
	case errors.Is(err, os.ErrDeadlineExceeded):
	default:
		// The client reset its half of the stream or is gone: it takes no
		// answer to a request it did not finish. net/http ends the context
		// of an HTTP/2 request the same way.
		b.x.cancel()
	}
	return err
}

// Close implements io.Closer: no later Read returns content, and one under
// way ends. The client learns at the end of the exchange that the rest of
// its content is not needed.
func (b *body) Close() error {
	b.gate.Lock()
	defer b.gate.Unlock()
	if !b.closed.Swap(true) {
		_ = b.x.str.SetReadDeadline(time.Unix(1, 0)) // long past
	}
	return nil
}

// setDeadline sets the deadline of Read, unless the body is closed.
func (b *body) setDeadline(t time.Time) error {
	b.gate.Lock()
	defer b.gate.Unlock()
	if t.IsZero() || t.After(b.x.clk.Now()) {
		b.until = t
	}
	if b.closed.Load() {
		return nil
	}
	return b.x.str.SetReadDeadline(t)
}

// deadline returns until when the content may be read, zero without a bound.
func (b *body) deadline() time.Time {
	b.gate.Lock()
	defer b.gate.Unlock()
	return b.until
}

// stop closes the body and waits for a Read under way, so nothing touches
// the handler's buffers once the exchange ended.
func (b *body) stop() {
	_ = b.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
}
