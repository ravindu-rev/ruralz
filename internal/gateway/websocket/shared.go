// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package websocket

import (
	"container/list"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// IdleTimeout is how long a shared connection waits for another session after its
// last one ended (target; docs/architecture/07-multi-protocol.md "Multiplexing").
const IdleTimeout = 60 * time.Second

// codeRetired is the end of what a retired snapshot has.
const codeRetired = "RZ-RT-014"

// shared is a connection to an Endpoint that the sessions of many clients share,
// each message of theirs in an envelope that names its session
// (docs/architecture/07-multi-protocol.md "Multiplexing"). Its loop is a Session of
// its own without a client, and that has two Tasks: read hands what comes to the
// sessions and waits for none of them, and write sends one envelope at a time, of
// the session whose turn it is.
type shared struct {
	e    *Engine
	conn *Conn
	loop *Session
	keep *keeper
	in   *intake
	// held is charged with what the connection holds on behalf of all sessions:
	// the envelope that is being read.
	held *stream.Stream
	// max is limits.maxChunkBytes, and limit the length of the longest envelope.
	max, limit int
	// upstream is the name of the Upstream, and ep the Endpoint.
	upstream string
	ep       snapshot.SharedEndpoint
	log      *slog.Logger
	// forget has the share find the connection no more.
	forget func()

	mu sync.Mutex
	// seats are the places whose sessions the Upstream may name, by their id, and
	// places counts those that are taken, from before their session begins until it
	// is over.
	seats  map[string]*seat
	places int
	// queue has the places with something to send, each once, in the order of their
	// turns. Each is in hand of the loop, which so ends in peace only once what
	// waits went out.
	queue list.List
	// failed is how the sessions end once the connection does, none while it has no
	// Status, and closed is set as soon as nobody gets a place any more.
	failed End
	closed bool
	// idle fires at the end of the wait for another session, and waits counts
	// these.
	idle  clock.Timer
	waits uint64
	// work has an element once there may be something new for write.
	work chan struct{}
}

// keeper is the Owner of a shared connection: the snapshot of the Route.
type keeper struct {
	away  chan string
	ended atomic.Bool
}

// GoingAway implements Owner.
func (k *keeper) GoingAway() <-chan string { return k.away }

// Ended implements Owner.
func (k *keeper) Ended() string {
	if k.ended.Load() {
		return codeRetired
	}
	return ""
}

// newShared returns the shared connection over conn to the Endpoint ep, for
// sessions whose messages have maxMessage bytes at most. It charges what it holds to
// held, which it closes at its end.
func (e *Engine) newShared(conn *Conn, held *stream.Stream, maxMessage int64, upstream string, ep snapshot.SharedEndpoint, log *slog.Logger) *shared {
	c := &shared{
		e: e, conn: conn, keep: &keeper{away: make(chan string, 1)}, in: e.newIntake(maxMessage, held), held: held,
		max: int(maxMessage), limit: envelopeLimit(maxMessage), upstream: upstream, ep: ep, log: log,
		forget: func() {}, seats: map[string]*seat{}, work: make(chan struct{}, 1),
	}
	c.loop = e.NewSession(nil, conn, c.keep)
	c.loop.decided = c.lose
	conn.in.pong = c.pong
	return c
}

// run runs the connection until it is over. ctx ends it at once when the keeper says
// so.
func (c *shared) run(ctx context.Context) {
	defer c.held.Close()
	defer func() {
		if f := recovered(recover()); f != nil {
			if in, ok := f.Value.(snapshot.Fault); ok {
				f = &in
			}
			c.log.LogAttrs(ctx, slog.LevelError, "shared WebSocket connection panic recovered",
				slog.String(catalog.KeyUpstream, c.upstream),
				slog.String(catalog.KeyPanicType, fmt.Sprintf("%T", f.Value)),
				slog.String(catalog.KeyStack, string(f.Stack)))
		}
	}()
	c.loop.Run(ctx, c.read, c.write)
}

// read is the Task that reads the envelopes of the Upstream.
func (c *shared) read(ctx context.Context) End {
	defer c.in.drop()
	for {
		m, err := c.conn.Next(ctx)
		if err != nil {
			return UpstreamEnd(err)
		}
		e, err := c.in.next(m)
		if err == nil {
			err = c.receive(e)
		}
		c.in.done()
		switch {
		case err == nil:
		case fromHop(err):
			return UpstreamEnd(err)
		default:
			return UpstreamEnd(&peerError{cause: peerBroke, close: violation(err), err: err})
		}
	}
}

// violation returns the close frame that answers an Upstream which broke the
// protocol of the envelopes with err. Its reason says how, in words that have
// nothing of what the Upstream sent.
func violation(err error) Close {
	c := Close{Code: CodeProtocol, Reason: "not an envelope of " + handshake.Multiplexed}
	for _, why := range []error{errMember, errAbsent, errValue, errKind, errBase64, errLimit} {
		if errors.Is(err, why) {
			c.Reason += ": " + why.Error()
			return c
		}
	}
	switch {
	case errors.Is(err, errOpen):
		c.Reason = "only the gateway opens sessions"
	case errors.Is(err, errBinary):
		c.Reason = "an envelope in a binary frame"
	}
	return c
}

// receive hands e to the session it names. One for a session that is over, or that
// never was, goes nowhere. The error is that of an Upstream whose data is not what it
// says.
func (c *shared) receive(e envelope) error {
	p := c.seat(e.session)
	switch {
	case p == nil:
		return e.data.check()
	case e.kind == kindClose:
		// What the client sends from here on has nowhere to go, and what came for
		// it before goes out.
		c.leaveOut(p)
		p.in.finish(End{Client: e.close, Upstream: e.close, Status: e.close.Code})
		return nil
	}
	now, err := p.in.put(e.data, e.lost)
	if now.Status != 0 {
		p.session.End(now)
	}
	return err
}

// seat returns the place of the session id, nil for one that is not there.
func (c *shared) seat(id []byte) *seat {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seats[string(id)]
}

// turn is an envelope on its way out.
type turn struct {
	p    *seat
	kind kind
	// data is a whole open envelope, or the payload of a message, of text or of
	// bytes.
	data []byte
	text bool
}

// write is the Task that sends the envelopes of the sessions, one for each at a
// time.
func (c *shared) write(ctx context.Context) End {
	for {
		t, ok := c.next(ctx)
		if !ok {
			return End{}
		}
		if err := c.send(ctx, &t); err != nil {
			return UpstreamEnd(err)
		}
	}
}

// next returns the envelope whose turn it is once there is one, and writes the pongs
// that the reader left meanwhile. ok is false once ctx ended.
func (c *shared) next(ctx context.Context) (t turn, ok bool) {
	for {
		c.conn.out.flush()
		if t, ok = c.take(); ok {
			return t, true
		}
		select {
		case <-c.work:
		case <-ctx.Done():
			return turn{}, false
		}
	}
}

// take takes the envelope whose turn it is off its place, which waits for another
// turn behind all others when it has more to send. ok is false when nobody waits.
func (c *shared) take() (t turn, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	first := c.queue.Front()
	if first == nil {
		return turn{}, false
	}
	p, _ := c.queue.Remove(first).(*seat)
	p.queued = nil
	t = turn{p: p, kind: kindClose}
	switch {
	case p.open != nil:
		t.kind, t.data = kindOpen, p.open
		p.open, p.known = nil, true
	case p.waits:
		t.kind, t.data, t.text = kindMessage, p.data, p.text
		p.data, p.waits = nil, false
	}
	// The session may be over before its envelope went out, and its bytes are
	// reserved for as long as somebody reads them.
	p.chunks.Lend(sizeOf(t.data))
	if p.waits && !c.line(p) {
		c.mute(p)
	}
	return t, true
}

// line has p wait for its turn, if it does not. It is false for a connection that
// ends, on which nobody gets one. The caller holds mu.
func (c *shared) line(p *seat) bool {
	if p.queued != nil {
		return true
	}
	if c.failed.Status != 0 || !c.loop.gate.enter() {
		return false
	}
	p.queued = c.queue.PushBack(p)
	c.wake()
	return true
}

// unline takes p out of the queue. The caller holds mu.
func (c *shared) unline(p *seat) {
	if p.queued != nil {
		c.queue.Remove(p.queued)
		p.queued = nil
		c.loop.gate.leave()
	}
}

// wake has write look again.
func (c *shared) wake() {
	select {
	case c.work <- struct{}{}:
	default:
	}
}

// pong has write answer a ping with the payload p. The reader does not do so
// itself: it would wait with every session for an Upstream that takes nothing.
func (c *shared) pong(p []byte) {
	c.conn.out.note(p)
	c.wake()
}

// send writes the envelope t and ends its turn, whatever happens: nothing refers to
// its memory any more when the bytes go back.
func (c *shared) send(ctx context.Context, t *turn) error {
	defer func() {
		n := sizeOf(t.data)
		t.data = nil
		t.p.sentOff(t.kind, n)
		c.loop.gate.leave()
	}()
	switch t.kind {
	case kindOpen:
		return c.conn.Write(ctx, true, t.data)
	case kindMessage:
		return c.message(ctx, t.p.id, t.text, t.data)
	default:
		b, err := appendClose(nil, t.p.id, t.p.bye)
		if err != nil {
			return err
		}
		return c.conn.Write(ctx, true, b)
	}
}

// message writes data, a message of text or of bytes, in an envelope of the session
// id, a piece at a time: nobody has the envelope whole.
func (c *shared) message(ctx context.Context, id string, text bool, data []byte) error {
	w := &c.conn.out
	if err := w.begin(ctx, true); err != nil {
		return err
	}
	defer w.finish()
	buf := c.e.buffer()
	defer c.e.buffers.Put(buf)
	b := appendMessage(buf.b[:headerSize], id)
	for {
		var err error
		if b, data, err = appendData(b, data, text, headerSize+pieceSize-messageEnd); err != nil {
			return err
		}
		last := len(data) == 0
		if last {
			b = appendMessageEnd(b, text)
		}
		if err = w.piece(b, last); err != nil || last {
			return err
		}
		b = buf.b[:headerSize]
	}
}

// overLimit reports whether data makes an envelope that is longer than the longest
// one. That has room for every message within the cap but where the cap is so large
// that the limit is that of the index of a text.
func (c *shared) overLimit(text bool, data []byte) bool {
	room := c.limit - limitSlack
	switch {
	case len(data) <= room/maxEscape:
		return false
	case text:
		return jsonval.EscapedLen(data) > room
	default:
		return base64.StdEncoding.EncodedLen(len(data)) > room
	}
}

// sit returns a place on the connection, and nil once that ends.
func (c *shared) sit() *seat {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.failed.Status != 0 {
		return nil
	}
	c.places++
	c.waits++
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
	c.ep.Enter()
	return &seat{c: c, sent: make(chan struct{}, 1), gone: make(chan struct{})}
}

// rise gives a place back. The connection ends after a while without one that is
// taken.
func (c *shared) rise() {
	c.ep.Leave()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.places--; c.places > 0 || c.closed || c.failed.Status != 0 {
		return
	}
	n := c.waits
	c.idle = c.e.clk.AfterFunc(IdleTimeout, func() { c.expire(n) })
}

// expire ends the connection, unless somebody took a place since the wait n for one
// began.
func (c *shared) expire(n uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n == c.waits && !c.closed {
		c.closed = true
		c.loop.End(Both(CodeNormal, ""))
	}
}

// retire asks the connection to end in peace, once what waits went out.
func (c *shared) retire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	select {
	case c.keep.away <- codeRetired:
	default:
	}
}

// lose ends every session on the connection, whose loop decided on e: none moves to
// another one. The client of each still gets the messages that came for it.
func (c *shared) lose(e End) {
	end := Both(CodeInternal, codeUpstream)
	if e.Code == codeFault {
		end.Code = codeFault
	}
	for _, p := range c.empty(end) {
		p.in.finish(end)
	}
	c.forget()
}

// empty takes every place off the connection, on which sessions end with end from
// here on, and returns those whose session began.
func (c *shared) empty(end End) []*seat {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.failed = end
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
	left := make([]*seat, 0, len(c.seats))
	for _, p := range c.seats {
		left = append(left, p)
	}
	for _, p := range left {
		c.mute(p)
	}
	// The close envelopes of sessions that were over before.
	for first := c.queue.Front(); first != nil; first = c.queue.Front() {
		p, _ := first.Value.(*seat)
		c.unline(p)
	}
	return left
}
