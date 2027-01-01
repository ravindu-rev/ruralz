// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package portlimit

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
)

// Errors of a body.
var (
	// ErrLate is a body that did not arrive in its time.
	ErrLate = fmt.Errorf("portlimit: the request body did not arrive in time: %w", os.ErrDeadlineExceeded)
	// ErrLong is a body longer than what is read past when nothing reads it.
	ErrLong = fmt.Errorf("portlimit: the request has a body of more than %d bytes that nothing reads", MaxUnread)
)

// Body is the body of a request that Limit serves, with the time it has to
// arrive: BodyTime, or what Within gives it. The time is over with the body,
// so it ends no answer, and never the watch that net/http keeps, once it has
// the whole body, for a client that goes away.
//
// Over HTTP/1.1 what an operation leaves of its body lies ahead of the next
// request of the connection. net/http reads past it before an answer goes out
// and again after it, without a limit on the time, so the body is read past
// here before that: up to MaxUnread bytes of it, for BodyTime at most. With
// one that is longer, later, or never asked for although its client waits to
// be asked (Expect: 100-continue), the connection closes after the answer.
// Over HTTP/2 a body belongs to its stream, which ends with the answer, and
// holds up nothing else of the connection.
//
// A nil Body is that of a request without one.
type Body struct {
	src   io.ReadCloser
	clk   clock.Clock
	ctl   *http.ResponseController
	begun time.Time
	// stream is true over HTTP/2.
	stream bool
	// waits is true for a client that sends the body only once it is asked
	// for it.
	waits bool

	mu    sync.Mutex
	timer clock.Timer
	due   time.Time
	// left is what has not arrived of a body whose length the header gives,
	// negative for any other.
	left int64
	// asked is true once something read the body, and closed once the
	// operation is done with it.
	asked, closed bool
	// late is true once the time passed, long once more was there than is read
	// past, settled once the answer may go out, and over once the body arrived
	// or broke off, or its request ended.
	late, long, settled, over bool
}

// newBody returns the body of r with its time limit, nil for a request
// without a body. The length tells: over HTTP/2 net/http gives such a request
// a body too, and a client may declare a length of zero and never end its
// stream.
func newBody(clk clock.Clock, ctl *http.ResponseController, r *http.Request) *Body {
	if r.Body == nil || r.ContentLength == 0 {
		return nil
	}
	now := clk.Now()
	b := &Body{
		src: r.Body, clk: clk, ctl: ctl, begun: now, due: now.Add(BodyTime), left: r.ContentLength,
		// net/http itself answers every other Expect.
		stream: r.ProtoMajor >= 2, waits: r.Header.Get("Expect") != "",
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.timer = clk.AfterFunc(BodyTime, b.expire)
	return b
}

// BodyOf returns the body of a request that Limit serves, nil for one
// without a body.
func BodyOf(r *http.Request) *Body {
	b, _ := r.Body.(*Body)
	return b
}

// Within gives the body d to arrive instead, from the end of the request's
// header.
func (b *Body) Within(d time.Duration) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.over && !b.late {
		b.due = b.begun.Add(d)
		b.timer.ResetAt(b.due)
	}
}

// Late reports whether the body did not arrive in its time.
func (b *Body) Late() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.late
}

// Read reads the body. It fails with ErrLate once the time passed.
func (b *Body) Read(p []byte) (int, error) {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return 0, http.ErrBodyReadAfterClose
	}
	return b.read(p)
}

// read reads what arrives, for the operation or past it.
func (b *Body) read(p []byte) (int, error) {
	b.mu.Lock()
	b.asked = true
	b.mu.Unlock()
	n, err := b.src.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left > 0 {
		b.left -= int64(n)
	}
	switch {
	case err == nil:
		return n, nil
	case b.late:
		return n, ErrLate
	}
	b.endLocked()
	return n, err
}

// Close ends the operation's use of the body. What is left of it over
// HTTP/1.1 is read past before the answer, not here, where the operation may
// still have work to do.
func (b *Body) Close() error {
	b.mu.Lock()
	b.closed = true
	if b.stream {
		b.endLocked()
	}
	b.mu.Unlock()
	if b.stream {
		return b.src.Close()
	}
	return nil
}

// Discard reads past the body for an operation that reads none. It does so
// before the operation runs, so that net/http watches the client from the
// start of an answer that may take long. It returns ErrLate or ErrLong for a
// body that is not over by then. Over HTTP/2, where the client is watched
// either way, it closes the body.
func (b *Body) Discard() error {
	if b == nil {
		return nil
	}
	if b.stream {
		return b.Close()
	}
	b.mu.Lock()
	long := b.left > MaxUnread
	b.mu.Unlock()
	if long {
		return ErrLong
	}
	return b.skip()
}

// skip reads past the body, and returns nil once it is over. It is no use to
// call it again after ErrLong.
func (b *Body) skip() error {
	_, err := io.CopyN(io.Discard, readerFunc(b.read), MaxUnread+1)
	switch {
	case err == nil:
		b.mu.Lock()
		defer b.mu.Unlock()
		b.long = true
		return ErrLong
	case errors.Is(err, io.EOF):
		return nil
	}
	return err
}

// settle runs before the first byte of the answer goes out, whose header h
// is. Over HTTP/1.1 it reads past what the operation left of the body, or has
// the connection close after the answer.
func (b *Body) settle(h http.Header) {
	if b == nil || b.stream {
		return
	}
	left, read := b.rest()
	if !left || read && b.skip() == nil {
		return
	}
	// With it net/http leaves the rest of the body alone until the answer is
	// out.
	h.Set("Connection", "close")
}

// rest reports, once, whether something is left of the body, and whether that
// is to be read past, for which it gives it BodyTime at most.
func (b *Body) rest() (left, read bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.over || b.settled {
		return false, false
	}
	b.settled = true
	read = !b.late && !b.long && b.left <= MaxUnread && (b.asked || !b.waits)
	if due := b.clk.Now().Add(BodyTime); read && due.Before(b.due) {
		b.due = due
		b.timer.ResetAt(due)
	}
	return true, read
}

// end leaves the connection, or the stream, to net/http as the request ends.
// net/http waits for the rest of a body that is not over yet, so over
// HTTP/1.1 every read of the connection fails from here on, on which net/http
// closes it.
func (b *Body) end() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.over && !b.stream {
		b.failReads()
	}
	b.endLocked()
}

// endLocked ends the time of the body; the caller holds b.mu.
func (b *Body) endLocked() {
	b.over = true
	b.timer.Stop()
}

// expire ends the body once its time passed, unless it got more meanwhile.
// An answer that is under way has nothing to do with it.
func (b *Body) expire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.over && !b.clk.Now().Before(b.due) {
		b.late = true
		b.failReads()
	}
}

// failReads fails the read that waits for the client, and every later one;
// the caller holds b.mu. A response writer without deadlines leaves it to its
// connection.
func (b *Body) failReads() { _ = b.ctl.SetReadDeadline(past()) }

// readerFunc is a function as an io.Reader.
type readerFunc func(p []byte) (int, error)

// Read implements io.Reader.
func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
