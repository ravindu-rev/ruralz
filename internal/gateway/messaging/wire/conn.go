// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package wire is what the clients of NATS and MQTT have in common
// (docs/architecture/07-multi-protocol.md "Connections to brokers"): a
// connection that a client library and the messages of the Node write to side
// by side, the way through the addresses of a cluster, a publisher that sends
// each message over the connection that is there, and a consumer that lets Work
// do the messages that a connection brings.
//
// A message does not go out through the library of its broker. The libraries
// copy a message before they write it, keep no order of its headers or start
// goroutines for it, and while the broker reads slowly, no context ends their
// writing. A Conn sends a message by reference and takes it back when its
// context ends before its turn.
//
// A client works on goroutines that no request has: its own, and those on which
// its library calls it. A panic of the client there ends the connection that it
// is about, as an error does, and the client connects again.
package wire

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

const (
	// turn is how much goes out before the next messages are chosen (target).
	// What has its turn cannot be taken back.
	turn = 256 << 10
	// joined is the buffer that joins small messages to one write.
	joined = 32 << 10
	// piece is the most that one write has, so that a large message is seen to
	// get on.
	piece = 64 << 10
	// unread is how much of what a library writes may wait for the broker to read
	// (target). A library writes little, mostly the answers to a broker's pings.
	unread = 64 << 10
)

// ErrClosed is the cause of a connection that ended with Close.
var ErrClosed = errors.New("the connection is closed")

var (
	errLeft   = errors.New("the broker closed the connection")
	errUnread = errors.New("the broker asks and reads no answer")
)

// Conn is a connection to a broker, TLS included. It is the net.Conn of a
// client library, and Send lets messages go out between what the library writes.
// One goroutine writes, so that neither waits for a broker that reads slowly.
//
// A library that writes a packet in several parts holds the lock of the Conn
// meanwhile; each other write is whole by itself.
type Conn struct {
	// set is told of a panic (messaging.Connection.OnRecover).
	set   *messaging.Connection
	conn  net.Conn
	in    *bufio.Reader
	check func(p []byte) error
	// heard and moved count what came in and went out. reads is odd while the
	// library is in Read, and another number in each Read.
	heard, moved, reads atomic.Uint64

	// whole is held while a packet is written in parts.
	whole sync.Mutex

	mu    sync.Mutex
	queue []*Frame
	// owed is how much of the queue the library wrote.
	owed int
	err  error
	// more wakes the writer, done is closed when the connection ends, and wrote
	// when its writer has returned.
	more        chan struct{}
	done, wrote chan struct{}
}

// Frame is one piece of what goes out.
type Frame struct {
	parts [][]byte
	free  func()
	// going says that it has its turn; the lock of the Conn guards it.
	going bool
	sent  chan struct{}
}

// Sent is closed once all of the frame is written to the connection.
func (f *Frame) Sent() <-chan struct{} { return f.sent }

// New returns a Conn over conn, a connection of a client with the settings set. The
// library reads what comes from in, and check, unless it is nil, gets each piece of it
// first: an error of it ends the connection, before the library holds more than it
// should. Whoever calls New ends the connection and waits for it with Wait.
func New(set *messaging.Connection, conn net.Conn, in io.Reader, check func(p []byte) error) *Conn {
	c := &Conn{
		set: set, conn: conn, in: bufio.NewReader(in), check: check,
		more: make(chan struct{}, 1), done: make(chan struct{}), wrote: make(chan struct{}),
	}
	go c.write()
	return c
}

// Read implements net.Conn for the one goroutine of the library that reads.
func (c *Conn) Read(p []byte) (int, error) {
	c.reads.Add(1)
	defer c.reads.Add(1)
	n := 0
	err := c.set.Try(func() error {
		got, err := c.in.Read(p)
		if got > 0 {
			c.heard.Add(1)
		}
		if got > 0 && c.check != nil {
			if err := c.check(p[:got]); err != nil {
				return err
			}
		}
		n = got
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: %w", errLeft, err)
		}
		return err
	})
	if err != nil {
		c.Fail(err)
		return n, c.Err()
	}
	return n, nil
}

// Write implements net.Conn for the library. It never waits for the broker.
func (c *Conn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, c.Err()
	}
	f := &Frame{parts: [][]byte{bytes.Clone(p)}, sent: make(chan struct{})}
	f.free = func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.owed -= len(p)
	}
	c.mu.Lock()
	full := c.owed > unread
	c.mu.Unlock()
	if full {
		c.Fail(errUnread)
	}
	if !c.add(f, len(p)) {
		return 0, c.Err()
	}
	return len(p), nil
}

// Lock keeps what the next writes write together, until Unlock.
func (c *Conn) Lock() { c.whole.Lock() }

// Unlock ends what Lock began.
func (c *Conn) Unlock() { c.whole.Unlock() }

// Send lets parts go out in one piece after what waits already. It calls free
// once, when the connection reads them no longer: once they are written, taken
// back, or cannot go out any more. free does not block.
func (c *Conn) Send(free func(), parts ...[]byte) *Frame {
	f := &Frame{parts: parts, free: free, sent: make(chan struct{})}
	c.whole.Lock()
	queued := c.add(f, 0)
	c.whole.Unlock()
	if !queued {
		free()
	}
	return f
}

// add queues f, of which the library wrote owed bytes, unless the connection has
// ended.
func (c *Conn) add(f *Frame, owed int) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return false
	}
	c.queue = append(c.queue, f)
	c.owed += owed
	select {
	case c.more <- struct{}{}:
	default:
	}
	return true
}

// Withdraw takes f back and reports whether nothing of it went out.
func (c *Conn) Withdraw(f *Frame) bool {
	c.mu.Lock()
	i := slices.Index(c.queue, f)
	if i >= 0 {
		c.queue = slices.Delete(c.queue, i, i+1)
	}
	going := f.going
	c.mu.Unlock()
	if i >= 0 {
		f.free()
	}
	return !going
}

// Flush returns once all that was written before it has gone out, and with the
// cause when the connection or ctx ends first.
func (c *Conn) Flush(ctx context.Context) error {
	f := c.Send(func() {})
	select {
	case <-f.sent:
		return nil
	case <-c.done:
		return c.Err()
	case <-ctx.Done():
		c.Withdraw(f)
		return context.Cause(ctx)
	}
}

// Done is closed when the connection has ended.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err returns why the connection has ended, and nil before.
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Close implements net.Conn. It says farewell where TLS has one; what still
// waits to go out does not.
func (c *Conn) Close() error {
	if !c.end(ErrClosed) {
		return nil
	}
	return c.set.Try(c.conn.Close)
}

// Fail ends the connection at once because of cause. Err returns the first
// cause. What recovers a panic calls Fail, which lets no other one out.
func (c *Conn) Fail(cause error) {
	first := c.end(cause)
	// The farewell of TLS could wait for a broker that reads nothing.
	if s, ok := c.conn.(interface{ NetConn() net.Conn }); ok {
		_ = c.set.Try(func() error { return s.NetConn().Close() })
	}
	if first {
		_ = c.set.Try(c.conn.Close)
	}
}

// end says why the connection has ended and reports whether that is news.
func (c *Conn) end(cause error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return false
	}
	c.err = cause
	close(c.done)
	return true
}

// Wait returns once the writer has returned, and so each frame is free, which is
// soon after the connection has ended.
func (c *Conn) Wait() { <-c.wrote }

// LocalAddr implements net.Conn.
func (c *Conn) LocalAddr() net.Addr { return c.conn.LocalAddr() }

// RemoteAddr implements net.Conn.
func (c *Conn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

// SetDeadline implements net.Conn and does nothing: a library takes its
// deadlines from the time of day, while the client bounds each exchange on the
// clock of its Connection and ends the connection then.
func (c *Conn) SetDeadline(time.Time) error { return nil }

// SetReadDeadline is as SetDeadline.
func (c *Conn) SetReadDeadline(time.Time) error { return nil }

// SetWriteDeadline is as SetDeadline.
func (c *Conn) SetWriteDeadline(time.Time) error { return nil }

// write writes frames until the connection ends, and frees them all.
func (c *Conn) write() {
	defer close(c.wrote)
	defer goroutine.Catch(c.broke)
	out := bufio.NewWriterSize(&meter{conn: c.conn, moved: &c.moved}, joined)
	for frames := c.next(); frames != nil; frames = c.next() {
		err := c.set.Try(func() error { return put(out, frames) })
		if err != nil {
			c.Fail(err)
		}
		for _, f := range frames {
			if err == nil {
				close(f.sent)
			}
			c.Guard(f.free)
		}
	}
	c.mu.Lock()
	rest := c.queue
	c.queue = nil
	c.mu.Unlock()
	for _, f := range rest {
		c.Guard(f.free)
	}
}

// Guard calls f, which is about this connection and runs on a goroutine without a
// request. A panic in f ends the connection (docs/architecture/03-data-plane.md
// "Goroutines").
func (c *Conn) Guard(f func()) {
	defer goroutine.Catch(c.broke)
	f()
}

// broke ends the connection because of a panic.
func (c *Conn) broke(f goroutine.Fault) { c.Fail(c.set.Panicked(f)) }

// put writes frames.
func put(out *bufio.Writer, frames []*Frame) error {
	for _, f := range frames {
		for _, p := range f.parts {
			_, _ = out.Write(p) // Flush returns the first error.
		}
	}
	return out.Flush()
}

// next waits for frames and returns those of the next turn, and none once the
// connection has ended.
func (c *Conn) next() []*Frame {
	for {
		c.mu.Lock()
		if c.err != nil {
			c.mu.Unlock()
			return nil
		}
		n, size := 0, 0
		for ; n < len(c.queue) && size < turn; n++ {
			c.queue[n].going = true
			for _, p := range c.queue[n].parts {
				size += len(p)
			}
		}
		if n > 0 {
			frames := slices.Clone(c.queue[:n])
			c.queue = slices.Delete(c.queue, 0, n)
			c.mu.Unlock()
			return frames
		}
		c.mu.Unlock()
		select {
		case <-c.more:
		case <-c.done:
		}
	}
}

// meter counts what is written, piece by piece.
type meter struct {
	conn  net.Conn
	moved *atomic.Uint64
}

func (m *meter) Write(p []byte) (int, error) {
	written := 0
	for q := range slices.Chunk(p, piece) {
		n, err := m.conn.Write(q)
		written += n
		if err != nil {
			return written, err
		}
		m.moved.Add(1)
	}
	return written, nil
}
