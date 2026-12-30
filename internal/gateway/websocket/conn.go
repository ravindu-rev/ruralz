// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"context"
	"errors"
	"io"
	"net"

	coder "github.com/coder/websocket"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// errFraming is what the library gets that writes to a hop: the frames of a
// hop are its writer's.
var errFraming = errors.New("websocket: the library writes no frames")

// Conn is one hop of a session: the connection to its client
// (Engine.Accept) or the one to its Upstream (Engine.Dial), as the messages
// that come and go on it. One goroutine at a time reads, and any may write.
// Session.Run ends every Conn; one that no session has is ended with Dismiss.
type Conn struct {
	e *Engine
	// upstream says that the peer is an Upstream: a server, which closes the
	// connection first (RFC 6455 section 7.1.1).
	upstream bool
	in       wire
	out      writer
	// lib puts the messages of the frames together that in hands on.
	lib *coder.Conn
	// subprotocol is what the 101 to a client has selected, "" for none.
	subprotocol string

	// cut ends the connection at once, with whatever is read or written on
	// it, and shut in good order.
	cut  func()
	shut func()

	// msg is the message Next returned last, and raw its payload as it came.
	msg Message
	raw io.Reader
}

// newConn returns a hop whose write bound is window long. Its wire, library
// and connection are the caller's to set.
func (e *Engine) newConn(s Settings) *Conn {
	c := &Conn{e: e}
	c.in.pong, c.in.gate = c.out.answer, newGate()
	c.out.e, c.out.turn, c.out.sent = e, make(chan struct{}, 1), make(chan struct{})
	c.out.bound.clk, c.out.bound.window, c.out.bound.stalled = e.clk, s.WriteTimeout, func() {}
	return c
}

// Subprotocol returns the subprotocol that the hop to a client has: the one of its
// 101, "" for none.
func (c *Conn) Subprotocol() string { return c.subprotocol }

// Message is a message of a peer, whose payload Read returns, decompressed.
type Message struct {
	// Text says that the message is UTF-8 text, which Read holds it to, and
	// not binary.
	Text bool

	c   *Conn
	src io.Reader
	// zip says that the message is compressed. flate then decompresses it, from
	// the first Read to its end.
	zip   bool
	flate *inflater
	check textCheck
	// end is what Read returns once the message is over.
	end error
}

// Next waits for the peer's next message and returns it, valid until the call
// after that. What is unread of the message before it is dropped. Meanwhile
// the hop answers pings and takes the peer's close frame. The error says how
// the hop ended, for ClientEnd or UpstreamEnd, and none of them follows ctx:
// only the peer and the end of the session end a Next.
func (c *Conn) Next(ctx context.Context) (*Message, error) {
	m := &c.msg
	if m.end == nil && c.raw != nil {
		_, m.end = io.Copy(io.Discard, c.raw)
	}
	m.release()
	c.in.done()
	if m.end != nil && !errors.Is(m.end, io.EOF) {
		return nil, m.end
	}
	typ, r, err := c.lib.Reader(context.WithoutCancel(ctx))
	if err != nil {
		c.in.done()
		*m = Message{end: err}
		return nil, err
	}
	*m, c.raw = Message{Text: typ == coder.MessageText, c: c, src: r, zip: c.in.compressed.Load()}, r
	return m, nil
}

// Hold reads the message whole into h and returns its bytes, valid until h.Done. It
// waits for memory, and fails, as h.Read does. What it takes to decompress the message
// is reserved too for as long as that lasts.
func (m *Message) Hold(ctx context.Context, h *stream.Half) ([]byte, error) {
	done, err := m.reserve(ctx, h)
	if err != nil {
		return nil, err
	}
	defer done()
	return h.Read(ctx, m, -1)
}

// reserve has h reserve what it takes to read the message beside its bytes, which is
// nothing but for a compressed one, and waits for it as h.Work does. done ends the use
// of the message, and gives that back.
func (m *Message) reserve(ctx context.Context, h *stream.Half) (done func(), err error) {
	if !m.zip {
		return func() {}, nil
	}
	if err := h.Work(ctx, inflating); err != nil {
		return nil, err
	}
	return func() {
		if m.end == nil {
			m.end = errClosing
		}
		m.release()
		h.Free(inflating)
	}, nil
}

// Read implements io.Reader: it returns the message as it comes, and io.EOF at
// its end. A text message ends with an error at the first byte that is not
// UTF-8, and a compressed one that does not decompress with one too.
func (m *Message) Read(p []byte) (int, error) {
	if m.end != nil {
		return 0, m.end
	}
	if m.zip && m.flate == nil {
		m.flate = m.c.e.inflater(m.src)
		m.src = m.flate
	}
	n, err := m.src.Read(p)
	over := errors.Is(err, io.EOF)
	switch {
	case m.Text && (!m.check.add(p[:n]) || over && !m.check.whole()):
		n, err = 0, invalid(errText)
	case errors.Is(err, errDeflate):
		err = invalid(errDeflate)
	case over:
		err = io.EOF
	}
	if err != nil {
		m.end = err
		m.release()
	}
	return n, err
}

// invalid returns how the hop ends of a peer that sent a message which is not
// what it says.
func invalid(err error) error {
	return &peerError{cause: peerBroke, close: Close{Code: CodeInvalidData}, err: err}
}

// release lets go of what the message took to be read.
func (m *Message) release() {
	if f := m.flate; f != nil {
		m.flate, m.src = nil, nil
		f.reset(nil)
		m.c.e.inflaters.Put(f)
	}
}

// Write writes b, which it leaves as it is, as a message to the peer: of text,
// which the caller knows to be UTF-8, or of bytes. It returns once the
// connection took all of it, however long the peer takes to: the write bound
// ends the session of one that takes too long. ctx ends the wait for a message
// another goroutine writes.
func (c *Conn) Write(ctx context.Context, text bool, b []byte) error {
	return c.WriteParts(ctx, text, b)
}

// WriteParts is Write of a message that lies in parts, one behind the other,
// so that nobody has to hold it a second time in one piece.
func (c *Conn) WriteParts(ctx context.Context, text bool, parts ...[]byte) error {
	w := &c.out
	if err := w.begin(ctx, text); err != nil {
		return err
	}
	defer w.finish()
	buf := c.e.buffer()
	defer c.e.buffers.Put(buf)
	var part []byte
	for {
		n := headerSize
		for {
			for len(part) == 0 && len(parts) > 0 {
				part, parts = parts[0], parts[1:]
			}
			if len(part) == 0 || n == headerSize+pieceSize {
				break
			}
			k := copy(buf.b[n:headerSize+pieceSize], part)
			n, part = n+k, part[k:]
		}
		last := len(part) == 0
		if err := w.piece(buf.b[:n], last); err != nil || last {
			return err
		}
	}
}

// Traffic returns the bytes read from and written to the connection so far,
// those of the frames' headers included, and those of a frame that nobody took
// any more. Nothing may read the connection meanwhile, and that of an Upstream
// has no count once it was released.
func (c *Conn) Traffic() (read, written int64) {
	return c.in.bytes.Load() + int64(c.in.src.Buffered()), c.out.bytes.Load()
}

// goodbye closes the hop in the words of the protocol: the close frame that
// says say, behind the frame being written, then, unless it is hasty, the wait for
// the peer's, and the end of the connection, which an Upstream begins and the Node
// for a client (RFC 6455 section 7.1.1). A hop whose peer is gone, for which say is
// none, just ends. The caller bounds it with cut.
func (c *Conn) goodbye(say Close, hasty bool) {
	c.in.closing.Store(true)
	if say == (Close{}) {
		c.cut()
	} else {
		<-c.out.close(say)
		if !hasty {
			c.in.drain(c.upstream)
		}
	}
	c.shut()
}

// Dismiss ends a hop that never got a session, without a wait for its peer's
// answer: it tells the peer that the Node goes away and closes the connection,
// within CloseTimeout even when the peer takes nothing.
func (c *Conn) Dismiss() {
	defer c.e.clk.AfterFunc(CloseTimeout, c.cut).Stop()
	c.in.closing.Store(true)
	<-c.out.close(Close{Code: CodeGoingAway})
	c.shut()
	c.release()
}

// release gives back what the hop took from its Engine and its library. It
// follows the last use of the hop.
func (c *Conn) release() {
	c.out.bound.stop()
	c.msg.release()
	_ = c.lib.CloseNow()
	if c.upstream {
		c.e.giveBack(c.in.src)
		c.in.src = nil
	}
}

// feed is the connection as the library sees it: a wire to read frames from,
// and nothing to write to or to close.
type feed struct {
	net.Conn
	wire *wire
}

// Read implements net.Conn.
func (f *feed) Read(p []byte) (int, error) { return f.wire.Read(p) }

// Write implements net.Conn.
func (*feed) Write([]byte) (int, error) { return 0, errFraming }

// Close implements net.Conn.
func (*feed) Close() error { return nil }
