// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Bounds on one stream (targets). Config.MaxStreams bounds how many are open.
const (
	// streamChunk bounds the bytes of one letter.
	streamChunk = 64 << 10
	// firstChunk is the room that a stream starts with for what its caller
	// writes at once. It doubles up to streamChunk while the caller fills it:
	// most requests are short, and thousands may be open.
	firstChunk = 4 << 10
	// streamWindow bounds the bytes of a stream that were sent and not read
	// yet, in each direction.
	streamWindow = 256 << 10
	// pingInterval is how often an open stream says that its process lives:
	// half of what the other side waits. A ping that the outbox has no room
	// for, as when thousands of streams send theirs at once, is tried again
	// after pingRetry.
	pingInterval = controlstore.SilenceLimit / 2
	pingRetry    = pingInterval / 20
)

// Why a stream broke.
var (
	errLetterLost = errors.New("a part of the connection was lost")
	errOverrun    = errors.New("the other replica sent more than it may")
	// errPanicked also is the answer to a status request whose serving
	// panicked.
	errPanicked = errors.New("the replica had an internal error, which its log tells of")
)

// stream is one connection to another replica, carried by letters. The caller
// holds one end of a pipe, and the office the other.
type stream struct {
	o  *office
	id string
	// peer is the process on the other side, and replica its replica.
	peer    string
	replica controlstore.ServerID
	// key is the place of the key-encryption key that seals its letters.
	key int
	// outer is the caller's end, and inner the office's.
	outer, inner net.Conn
	// sent counts the letters of this direction; only the writer uses it.
	sent uint64

	// grown wakes the sender when the other side reads, arrived the receiver
	// when bytes or the end came, opened is closed once the other side let
	// the stream in, and done once the stream is over.
	grown   chan struct{}
	arrived chan struct{}
	opened  chan struct{}
	done    chan struct{}

	mu sync.Mutex
	// window is how many bytes may still be sent.
	window int
	// in holds what came and was not read yet, and ended says that nothing
	// more will come.
	in    []byte
	ended bool
	// next is the count of the next letter of the other side, and heard when
	// its last one came.
	next  uint64
	heard time.Time
	// let says that the other side let the stream in.
	let bool
	// cause is why the stream broke, nil while it works and when it ended in
	// order.
	cause error
	over  bool

	silence, ping clock.Timer
}

// streamConn is the caller's end of a stream. A stream that broke never looks
// like one that ended: its reads and writes return why.
type streamConn struct {
	net.Conn
	c *stream
}

// Read reads what the other side sent.
func (s streamConn) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	return n, s.c.reason(err)
}

// Write sends p.
func (s streamConn) Write(p []byte) (int, error) {
	n, err := s.Conn.Write(p)
	return n, s.c.reason(err)
}

// reason returns why a call on the stream failed with err: what broke the
// stream, if that is so.
func (c *stream) reason(err error) error {
	if err == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cause != nil && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)) {
		return c.cause
	}
	return err
}

// newStream adds a stream to the process peer of a replica, unless too many are
// open. key is the place of the key that seals its letters, and next the count of
// the first letter to come.
func (o *office) newStream(replica controlstore.ServerID, peer string, key int, id string, next uint64) (*stream, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case o.closed:
		return nil, controlstore.ErrClosed
	case len(o.streams) >= o.s.cfg.MaxStreams:
		return nil, fmt.Errorf("%d connections between the replicas are open already", len(o.streams))
	case o.streams[id] != nil:
		return nil, errors.New("the connection is open already")
	}
	outer, inner := net.Pipe()
	c := &stream{
		o: o, id: id, peer: peer, replica: replica, key: key, outer: outer, inner: inner,
		grown: make(chan struct{}, 1), arrived: make(chan struct{}, 1), opened: make(chan struct{}), done: make(chan struct{}),
		window: streamWindow, next: next, heard: o.s.rclk.Now(),
	}
	c.watch()
	o.streams[id] = c
	return c, nil
}

// watch starts the timers of a new stream.
func (c *stream) watch() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.silence = c.o.s.rclk.AfterFunc(controlstore.SilenceLimit, func() { c.guarded(c.listen) })
	c.ping = c.o.s.rclk.AfterFunc(pingInterval, func() { c.guarded(c.sayAlive) })
}

// guarded runs f, which is work of the stream alone: a panic of f breaks the
// stream, and goes no further.
func (c *stream) guarded(f func()) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		defer c.reset(errPanicked)
		c.o.s.log.Error("connection between replicas panicked", append([]any{catalog.KeyServerID, string(c.replica)}, faultlog.Attrs(f)...)...)
	})
	f()
}

// dial opens a stream to the leader and waits until that lets it in, or
// another process leads.
func (o *office) dial(ctx context.Context, leader leaseRow) (net.Conn, error) {
	c, err := o.newStream(leader.Holder, leader.Process, o.keyFor(leader), newID(), 1)
	if err != nil {
		return nil, err
	}
	if err := o.send(ctx, c.letter(letterOpen)); err != nil {
		c.fail(err)
		return nil, err
	}
	for {
		// The channels come first: a change after them is not missed.
		leadChanged, seenChanged := o.s.changes()
		if o.s.followed(leader) {
			c.reset(errFollowed)
			return nil, errFollowed
		}
		select {
		case <-c.opened:
			if !c.start() {
				return nil, controlstore.ErrClosed
			}
			return streamConn{Conn: c.outer, c: c}, nil
		case <-ctx.Done():
			c.reset(ctx.Err())
			return nil, ctx.Err()
		case <-c.done:
			return nil, c.reason(io.EOF)
		case <-leadChanged:
		case <-seenChanged:
		}
	}
}

// serveStream lets in a stream that a follower opened, and has the forward
// handler serve it, which authorizes each request on it as under raft.
func (o *office) serveStream(l opened) {
	refuse := func(err error) {
		o.trySend(outgoing{to: l.from, key: l.key, envelope: envelope{Type: letterReset, ID: l.ID, Seq: 1, Detail: err.Error()}})
	}
	if err := o.refuses(l.sender, ""); err != nil {
		refuse(err)
		return
	}
	c, err := o.newStream(l.sender, l.from, l.key, l.ID, l.Seq+1)
	if err != nil {
		refuse(err)
		return
	}
	o.spawn(func() {
		// A stream that broke by a panic is broken by the time this closes it, so
		// it does not look like one that ended.
		defer func() { _ = c.outer.Close() }()
		c.guarded(func() { o.serveOpen(c) })
	})
}

// serveOpen lets the stream c in, and serves it.
func (o *office) serveOpen(c *stream) {
	o.s.awaitElection(o.s.ctx)
	if o.s.cfg.ForwardHandler == nil || o.s.leadership() == nil {
		c.reset(errors.New("this replica does not lead"))
		return
	}
	if err := o.send(o.s.ctx, c.letter(letterAccept)); err != nil || !c.start() {
		c.fail(controlstore.ErrClosed)
		return
	}
	o.s.cfg.ForwardHandler(o.s.ctx, &controlstore.PeerConn{
		Conn: streamConn{Conn: c.outer, c: c}, Class: controlstore.ClassForward,
		Peer: controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: c.replica},
	})
}

// letter returns a letter of the stream.
func (c *stream) letter(kind string) outgoing {
	return outgoing{to: c.peer, key: c.key, envelope: envelope{Type: kind, ID: c.id}, stream: c}
}

// start runs the two directions of an open stream; false once the office
// shut.
func (c *stream) start() bool {
	return c.o.spawn(func() { c.guarded(c.sendLoop) }) && c.o.spawn(func() { c.guarded(c.receiveLoop) })
}

// sendLoop sends what the caller writes, as far as the other side reads it,
// and the end once the caller closes.
func (c *stream) sendLoop() {
	ctx, cancel := c.context()
	defer cancel()
	buf := make([]byte, firstChunk)
	for {
		n, err := c.inner.Read(buf)
		for p := buf[:n]; len(p) > 0; {
			m := c.spend(len(p))
			if m == 0 {
				return
			}
			l := c.letter(letterData)
			l.payload = append([]byte(nil), p[:m]...)
			if c.o.send(ctx, l) != nil {
				return
			}
			p = p[m:]
		}
		if errors.Is(err, io.EOF) {
			// The caller closed its end.
			_ = c.o.send(ctx, c.letter(letterClose))
			c.fail(nil)
		}
		if err != nil {
			return
		}
		if n == len(buf) && n < streamChunk {
			buf = make([]byte, 2*n)
		}
	}
}

// context returns a context that ends with the stream.
func (c *stream) context() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(c.o.s.releasing)
	var watch goroutine.Group
	watch.Go(func() {
		select {
		case <-c.done:
			cancel()
		case <-ctx.Done():
		}
	})
	return ctx, func() {
		cancel()
		watch.Wait()
	}
}

// spend takes up to n bytes off the window, waiting for the first; 0 once the
// stream is over.
func (c *stream) spend(n int) int {
	for {
		c.mu.Lock()
		m := min(n, c.window)
		c.window -= m
		c.mu.Unlock()
		if m > 0 {
			return m
		}
		select {
		case <-c.grown:
		case <-c.done:
			return 0
		}
	}
}

// receiveLoop hands the caller what came, and tells the other side how much
// of it the caller read.
func (c *stream) receiveLoop() {
	ctx, cancel := c.context()
	defer cancel()
	read := 0
	for {
		c.mu.Lock()
		p, ended := c.in, c.ended
		c.in = nil
		c.mu.Unlock()
		if len(p) > 0 {
			if _, err := c.inner.Write(p); err != nil {
				return
			}
			if read += len(p); read >= streamWindow/2 {
				l := c.letter(letterCredit)
				l.Credit = read
				if c.o.send(ctx, l) != nil {
					return
				}
				read = 0
			}
			continue
		}
		if ended {
			c.fail(nil)
			return
		}
		select {
		case <-c.arrived:
		case <-c.done:
			return
		}
	}
}

// receive takes a letter of the other side.
func (c *stream) receive(e envelope, payload []byte) {
	switch broke := c.take(e, payload); {
	case broke == nil:
	case e.Type == letterReset:
		c.fail(broke)
	default:
		c.reset(broke)
	}
}

// take notes what a letter of the other side says, or returns why that breaks
// the stream.
func (c *stream) take(e envelope, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.over:
		return nil
	case e.Type == letterReset:
		return errors.New(e.Detail)
	case e.Seq != c.next:
		return errLetterLost
	case len(c.in)+len(payload) > streamWindow || e.Credit < 0 || c.window+e.Credit > streamWindow:
		return errOverrun
	}
	c.next++
	c.heard = c.o.s.rclk.Now()
	c.in = append(c.in, payload...)
	c.window += e.Credit
	if e.Type == letterAccept && !c.let {
		c.let = true
		close(c.opened)
	}
	c.ended = c.ended || e.Type == letterClose
	signal(c.grown)
	signal(c.arrived)
	return nil
}

// listen breaks the stream once the other side was silent for
// controlstore.SilenceLimit, and else waits for what is left of it.
func (c *stream) listen() {
	if c.patience() <= 0 {
		c.reset(controlstore.ErrSilent)
	}
}

// patience returns how long the other side may still be silent, and has listen
// called again after that.
func (c *stream) patience() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	left := controlstore.SilenceLimit - c.o.s.rclk.Since(c.heard)
	if !c.over && left > 0 {
		c.silence.Reset(left)
	}
	return left
}

// sayAlive tells the other side that this process lives, and again every
// pingInterval.
func (c *stream) sayAlive() {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.over:
	case c.o.trySend(c.letter(letterPing)):
		c.ping.Reset(pingInterval)
	default:
		c.ping.Reset(pingRetry)
	}
}

// reset breaks the stream, and tells the other side.
func (c *stream) reset(cause error) {
	if !c.end(cause) {
		return
	}
	l := c.letter(letterReset)
	l.Detail = cause.Error()
	c.o.trySend(l)
	c.unwatch()
}

// fail ends the stream, in order when cause is nil.
func (c *stream) fail(cause error) {
	if c.end(cause) {
		c.unwatch()
	}
}

// end has the stream be over, for who uses it here, and reports whether it was
// still open. Its timers are left.
func (c *stream) end(cause error) bool {
	c.mu.Lock()
	if c.over {
		c.mu.Unlock()
		return false
	}
	c.over, c.cause = true, cause
	close(c.done)
	c.mu.Unlock()
	_ = c.inner.Close()
	c.o.mu.Lock()
	delete(c.o.streams, c.id)
	c.o.mu.Unlock()
	return true
}

// unwatch stops the timers of a stream that is over, which nobody sets again. It
// comes last, as the clock is not the store's: both sides know by then.
func (c *stream) unwatch() {
	c.silence.Stop()
	c.ping.Stop()
}
