// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Limit bounds the time of the requests that next serves: that of a body,
// which an operation of next reads as a Body, and over HTTP/2 that of an
// answer whose client takes none of it, on which its stream is reset. Over
// HTTP/1.1 the Listener of the port ends such an answer, with the connection.
func Limit(clk clock.Clock, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a := &answer{ResponseWriter: w, ctl: http.NewResponseController(w), stream: r.ProtoMajor >= 2}
		a.write = watch{clk: clk, limit: StallTime, late: func() { _ = a.ctl.SetWriteDeadline(past()) }}
		if a.body = newBody(clk, a.ctl, r); a.body != nil {
			r = r.WithContext(r.Context())
			r.Body = a.body
		} else if r.Body != http.NoBody {
			r = r.WithContext(r.Context())
			r.Body = http.NoBody
		}
		// Also for a handler that panics to abort its answer.
		defer a.body.end()
		next.ServeHTTP(a, r)
		a.finish()
	})
}

// Unread is Limit for a next that reads no body. It reads past one before
// next runs. A body of more than MaxUnread bytes, or one that is not there
// after BodyTime, closes the connection without an answer, and next does not
// run. Over HTTP/2 the body is dropped, and next runs at once.
func Unread(clk clock.Clock, next http.Handler) http.Handler {
	return Limit(clk, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if BodyOf(r).Discard() != nil {
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(w, r)
	}))
}

// answer is the response writer of a request that Limit serves.
type answer struct {
	http.ResponseWriter
	ctl  *http.ResponseController
	body *Body
	// stream is true over HTTP/2, and write times what waits for the client
	// there.
	stream bool
	write  watch
	// held is true while net/http may hold a part of the answer.
	held bool
}

// Unwrap returns net/http's own writer, for http.ResponseController.
func (a *answer) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// WriteHeader sends the status, before which the body is settled. An
// informational one is no answer yet.
func (a *answer) WriteHeader(code int) {
	if code >= http.StatusOK {
		a.body.settle(a.Header())
	}
	a.ResponseWriter.WriteHeader(code)
}

// Write writes p, over HTTP/2 in pieces, each of which has StallTime.
func (a *answer) Write(p []byte) (int, error) {
	a.body.settle(a.Header())
	if !a.stream {
		return a.ResponseWriter.Write(p)
	}
	a.held = true
	written := 0
	for {
		a.write.begin()
		n, err := a.ResponseWriter.Write(p[written:min(written+pieceBytes, len(p))])
		a.write.done()
		written += n
		if err != nil || written == len(p) {
			return written, err
		}
	}
}

// Flush sends what net/http holds of the answer.
func (a *answer) Flush() { _ = a.FlushError() }

// FlushError is Flush with its error.
func (a *answer) FlushError() error {
	a.body.settle(a.Header())
	if !a.stream {
		return a.ctl.Flush()
	}
	a.write.begin()
	defer a.write.done()
	a.held = false
	return a.ctl.Flush()
}

// finish sends the rest of the answer once the handler returned. Over HTTP/2
// net/http would do so where no limit reaches it.
func (a *answer) finish() {
	a.body.settle(a.Header())
	if a.stream && a.held {
		_ = a.FlushError()
	}
}
