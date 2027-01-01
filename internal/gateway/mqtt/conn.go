// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"math"
	"net"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// The times that a device has, on the Node clock. They are those of an HTTP client to which the
// same happens (docs/architecture/03-data-plane.md "Bounded resources").
const (
	// connectTime is for everything up to the end of the CONNECT, the TLS handshake included, as
	// ReadHeaderTimeout is.
	connectTime = 10 * time.Second
	// stallTime is how long the rest of a packet may bring nothing, as that of a body may.
	stallTime = 10 * time.Second
	// pieceTime is how long each pieceSize bytes of a packet may take, so that one that only just
	// goes on ends too: as long as one write of a stream.
	pieceTime = 30 * time.Second
	pieceSize = 32 << 10
	// lookTime is how often the Session is asked whether the device may go on while a message of it
	// waits, which holds memory of the Node. Nothing of HTTP is like that.
	lookTime = time.Second
	// writeTime is for one write, as for one of a stream.
	writeTime = 30 * time.Second
	// goodbyeTime is for all that the network still has to do once a connection ends, the last
	// packet included, as for the goodbye of a WebSocket session.
	goodbyeTime = 5 * time.Second
)

// Conn is the connection of one device, for whoever has to end it alone.
//
// One goroutine reads it, the one that called Serve, and every message runs in one of its own.
// Whoever has an answer writes it, one at a time: that is who holds the turn. The time limits come from
// the goroutines of the clock. A panic on any of them ends this connection, and no other
// (docs/architecture/03-data-plane.md "Goroutines").
type Conn struct {
	s *Server
	// conn is the connection as Serve got it, session its TLS session, nil without one, and base
	// what is below that.
	conn, base net.Conn
	session    *tls.Conn
	lim        Limits
	in         *packet.Reader
	// cancel ends the context of the messages.
	cancel context.CancelFunc

	// reads and writes are the limits of what the connection waits for, bye that of its end, and
	// until the time of Answer.Until. looks asks the Session while a message waits, which looking
	// says for the goroutine of Serve.
	reads, writes, bye, until, looks limit
	looking                          bool
	// patience is how long the device may be silent between two packets. Before the CONNECT, whose
	// limit is one for all of it, it is 0.
	patience time.Duration
	// piece is how many bytes are left of the piece of a packet that is being read, and by when they
	// have to be there.
	piece int
	by    time.Time

	// places has an element for each message that runs, and window one for each with QoS 1 that the
	// device waits to hear of.
	places, window chan struct{}

	// turn has an element while somebody writes, who has out and torn then. torn says that a write did
	// not come to its end, so nothing may follow it.
	turn chan struct{}
	out  []byte
	torn bool

	// What the CONNECT and its answer said. Only the goroutine of Serve writes it, before the first
	// message runs.
	version packet.Version
	// most is the size of the largest packet that the device takes, and quiet says that it wants no
	// reasons with the answers to its packets.
	most  int
	quiet bool
	// stays says that the CONNECT asked for a session that outlives the connection.
	stays bool
	// taker takes the messages, nil while the connection is not accepted. expires is Answer.Until.
	taker   Session
	expires time.Time
	// will is the Will Message that taker takes at the end, and freeWill gives back its memory.
	will     *packet.Will
	freeWill func()
	key      sessionKey
	keyed    bool
	// before is the earlier connection of the Key while c waits for it to be gone. It is read by
	// others once c is gone.
	before *Conn

	running sync.WaitGroup
	// stop is closed when the connection begins to end, drains when it takes no more messages before
	// that, gone when a later one of its Key may begin, and done when Serve returns.
	stop, drains, gone, done chan struct{}

	mu sync.Mutex
	// open says that the device was told so.
	open bool
	// ended is set when the connection begins to end, and how says why.
	ended bool
	how   End
	// draining is set when the connection is to end once its messages have, with the code why.
	draining bool
	why      packet.ReasonCode
	// receiving says that the payload of a message is read, which a Drain interrupts.
	receiving bool
	// busy counts the messages that run. first is the oldest message whose answer has not left,
	// last the newest, and used has the packet identifiers of all of them.
	busy        int
	first, last *delivery
	used        map[uint16]struct{}
	// abort ends the context of the Handler while that decides.
	abort context.CancelFunc
}

// newConn returns the connection that Serve serves.
func newConn(s *Server, conn net.Conn, l Limits, cancel context.CancelFunc) *Conn {
	l.ReceiveMaximum = min(max(l.ReceiveMaximum, 1), math.MaxUint16)
	l.MaxKeepAlive = min(max(l.MaxKeepAlive.Truncate(time.Second), time.Second), math.MaxUint16*time.Second)
	l.MaxPayloadBytes = min(max(l.MaxPayloadBytes, 0), packet.MaxSize)
	l.MaxHeaderBytes = min(max(l.MaxHeaderBytes, 1), packet.MaxSize)
	c := &Conn{
		s: s, conn: conn, base: conn, lim: l, cancel: cancel, most: packet.MaxSize,
		places: make(chan struct{}, l.ReceiveMaximum), window: make(chan struct{}, l.ReceiveMaximum),
		turn: make(chan struct{}, 1), used: make(map[uint16]struct{}),
		stop: make(chan struct{}), drains: make(chan struct{}), gone: make(chan struct{}), done: make(chan struct{}),
	}
	for in := conn; c.session == nil; {
		if t, ok := in.(*tls.Conn); ok {
			c.session, c.base = t, t.NetConn()
			break
		}
		w, ok := in.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		in = w.NetConn()
	}
	c.reads = limit{c: c, passed: c.end}
	c.writes = limit{c: c, passed: func(e End) { c.end(e); c.cut() }}
	c.bye = limit{c: c, passed: func(End) { c.cut() }}
	c.until = limit{c: c, passed: func(End) { c.Drain(packet.MaximumConnectTime) }}
	c.looks = limit{c: c, passed: func(End) { c.holds() }, every: lookTime}
	c.in = packet.NewReader(source{c}, packet.Client, packet.Limits{Packet: c.maxPacket(), Head: l.MaxHeaderBytes})
	return c
}

// maxPacket returns the size of the largest packet that the device may send.
func (c *Conn) maxPacket() int {
	return min(int(c.lim.MaxPayloadBytes)+c.lim.MaxHeaderBytes, packet.MaxSize)
}

// Drain ends this connection alone, as Server.Shutdown does with all, without waiting for that: no
// message is taken from now on, and once the answers to those that run have left, the device hears
// the reason code. One that waits, for its turn or for the rest of its payload, is not taken either
// and gives its memory back at once. Nor is the Will Message. It is for a device whose Consumer was
// changed, for example.
func (c *Conn) Drain(code packet.ReasonCode) {
	c.mu.Lock()
	if !c.draining {
		c.draining, c.why = true, code
		close(c.drains)
		if c.receiving && !c.ended {
			c.interrupt()
		}
	}
	c.mu.Unlock()
	c.settle()
}

// interrupt has the read that the connection waits in fail, and every later one. It is called under mu.
func (c *Conn) interrupt() { c.guard(func() { _ = c.conn.SetReadDeadline(time.Unix(1, 0)) }) }

// holds reports whether the device may go on by what signed it in, and has the connection end where
// it may not. The time of Answer.Until counts from the clock too, since its timer may be late.
func (c *Conn) holds() bool {
	if c.expired() {
		c.Drain(packet.MaximumConnectTime)
	}
	code := c.check()
	if code.Failed() {
		c.end(*denied(code, ""))
	}
	return !code.Failed()
}

// expired reports whether the time of Answer.Until has come.
func (c *Conn) expired() bool { return !c.expires.IsZero() && !c.s.clk.Now().Before(c.expires) }

// check asks the Session whether the device may go on. One that panics cannot say, which ends the
// connection.
func (c *Conn) check() packet.ReasonCode {
	code := packet.UnspecifiedError
	if !c.guard(func() { code = c.taker.Check() }) {
		c.fault()
	}
	return code
}

// source is what a packet.Reader reads of a connection: each read within the time that there is for
// it.
type source struct{ c *Conn }

func (s source) Read(b []byte) (int, error) {
	c := s.c
	if c.patience > 0 {
		now := c.s.clk.Now()
		if c.in.Begun() {
			if c.piece <= 0 {
				c.piece, c.by = pieceSize, now.Add(pieceTime)
			}
			by := now.Add(stallTime)
			if c.by.Before(by) {
				by = c.by
			}
			c.reads.set(by, End{Cause: Stalled, Code: packet.UnspecifiedError})
			if c.receiving {
				c.look()
			}
		} else {
			c.piece = 0
			c.reads.set(now.Add(c.patience), End{Cause: KeepAlive, Code: packet.KeepAliveTimeout})
		}
		defer c.reads.clear()
	}
	n, err := c.conn.Read(b)
	c.piece -= n
	return n, err
}

// serve takes what the device sends until the connection ends.
func (c *Conn) serve(ctx context.Context) {
	defer c.contain()
	if c.connect(ctx) {
		c.read(ctx)
	}
}

// read takes the packets that follow the CONNECT, one after the other, until the connection ends.
func (c *Conn) read(ctx context.Context) {
	for c.goes() {
		c.piece = 0
		p, err := c.in.Next()
		if err != nil {
			c.broke(err)
			return
		}
		c.take(ctx, p)
	}
}

// take does what a packet asks for, if the device may go on.
func (c *Conn) take(ctx context.Context, p packet.Packet) {
	if p.Type() != packet.TypeDisconnect && !c.holds() {
		if p, ok := p.(*packet.Publish); ok {
			c.leaving(p)
		}
		return
	}
	switch p := p.(type) {
	case *packet.Publish:
		c.publish(ctx, p)
	case *packet.Pingreq:
		// MQTT-3.12.4-1.
		c.reply("", func(packet.Properties) packet.Packet { return &packet.Pingresp{} })
	case *packet.Subscribe:
		c.subscribe(p)
	case *packet.Unsubscribe:
		c.unsubscribe(p)
	case *packet.Disconnect:
		if n, _ := p.Properties.Number(packet.SessionExpiryInterval); n != 0 && !c.stays {
			// By the standard this is no DISCONNECT (section 3.14.2.2.2).
			c.violate(packet.ProtocolError, p.Type(), "asks for a session that the CONNECT did not ask for")
			return
		}
		c.end(End{Cause: Disconnected, Code: p.Code})
	case *packet.Ack:
		if p.Of != packet.TypePubrel {
			c.violate(packet.ProtocolError, p.Type(), "answers a message that was not sent")
			return
		}
		// The device goes on with a message of QoS 2 that it sent to another server. It has to hear
		// that there is none, or it asks again each time it connects (MQTT-4.3.3-11, in 3.1.1
		// MQTT-4.3.3-2).
		c.reply("", func(q packet.Properties) packet.Packet {
			return &packet.Ack{Of: packet.TypePubcomp, ID: p.ID, Code: packet.PacketIdentifierNotFound, Properties: q}
		})
	default:
		// An AUTH. The CONNECT named no method (MQTT-4.12.0-7).
		c.violate(packet.ProtocolError, p.Type(), "goes on with an authentication that did not begin")
	}
}

// goes reports whether the connection has not begun to end.
func (c *Conn) goes() bool {
	select {
	case <-c.stop:
		return false
	default:
		return true
	}
}

// end has the connection end as e, unless something else ended it before. Its goroutine does the
// rest, once the read that it waits in has failed. What the network does not let it do in
// goodbyeTime stays undone.
func (c *Conn) end(e End) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return
	}
	c.ended, c.how = true, e
	close(c.stop)
	c.interrupt()
	if c.abort != nil {
		c.abort()
	}
	c.bye.set(c.s.clk.Now().Add(goodbyeTime), End{})
}

// fault ends the connection over a panic.
func (c *Conn) fault() { c.end(End{Cause: Faulted, Code: packet.UnspecifiedError}) }

// broke ends the connection after a read that failed with err.
func (c *Conn) broke(err error) {
	if e := (*packet.Error)(nil); errors.As(err, &e) {
		c.end(End{Cause: Violated, Code: e.Code, Err: err})
		return
	}
	c.end(End{Cause: Lost, Code: packet.UnspecifiedError, Err: err})
}

// violate ends the connection over a packet of type t that the device may not send on this
// connection, for the reason code. problem says what is wrong with it.
func (c *Conn) violate(code packet.ReasonCode, t packet.Type, problem string) {
	c.end(End{Cause: Violated, Code: code, Err: &packet.Error{Code: code, Type: t, Problem: problem}})
}

// settle ends a connection that is to go when it has nothing left to do. Whoever may have done the
// last of it calls settle, so one who still writes leaves it to no other.
func (c *Conn) settle() {
	c.mu.Lock()
	idle, code := c.draining && c.busy == 0 && c.first == nil && len(c.turn) == 0, c.why
	c.mu.Unlock()
	if idle {
		c.end(End{Cause: Shutdown, Code: code})
	}
}

// cut closes the network connection at once: below its TLS session, whose goodbye would wait for a
// device that takes nothing.
func (c *Conn) cut() { c.guard(func() { _ = c.base.Close() }) }

// shut closes the network connection with its TLS session.
func (c *Conn) shut() {
	if !c.guard(func() { _ = c.conn.Close() }) {
		c.cut()
	}
}

// close ends the connection, which goes no more. What is left of it happens in this order: the last
// packet to the device, the end of the messages that run, the Will Message, the Session. A panic ends
// one step of it alone, so that the others give back what the connection holds.
func (c *Conn) close(ctx context.Context) {
	c.reads.stop()
	c.until.stop()
	c.looks.stop()
	c.mu.Lock()
	open, e := c.open, c.how
	c.mu.Unlock()
	lingers, willed := false, false
	c.guard(func() { lingers = c.goodbye(open, e) })
	if !lingers {
		c.shut()
	}
	c.guard(func() { willed = open && c.leftWill(e) })
	if !willed {
		c.leave()
	}
	c.running.Wait()
	if willed {
		c.guard(func() { c.publishWill(ctx) })
		c.leave()
	}
	if c.freeWill != nil {
		c.guard(c.freeWill)
	}
	if c.taker != nil {
		c.guard(func() { c.taker.End(e) })
	}
	c.guard(func() {
		switch {
		case open && c.s.hooks.Closed != nil:
			c.s.hooks.Closed(c.version, e)
		case !open && c.s.hooks.Failed != nil:
			c.s.hooks.Failed(c.version, e)
		}
	})
	if lingers {
		// What the device still sends is read and dropped until it has closed its side too: the
		// system would answer bytes that nobody read with a reset, over which the device can lose
		// the last packet.
		c.guard(func() {
			_ = c.base.SetReadDeadline(time.Time{})
			_, _ = io.Copy(io.Discard, c.base)
		})
		c.shut()
	}
	c.writes.stop()
	c.bye.stop()
}

// leave lets a later connection of the same Key begin.
func (c *Conn) leave() {
	if c.keyed {
		c.s.sessions.leave(c.key, c)
	}
	close(c.gone)
}

// contain ends the connection over a panic. Every goroutine that serves it defers a call of it.
func (c *Conn) contain() {
	if v := recover(); v != nil {
		c.panicked(v)
		c.fault()
	}
}

// guard calls f, and reports whether it came to its end. A panic ends f alone.
func (c *Conn) guard(f func()) (ok bool) {
	defer func() {
		if v := recover(); v != nil {
			c.panicked(v)
		}
	}()
	f()
	return true
}

// panicked tells of a panic with the value v, for whoever recovered it: with the stack of the
// place, also where that was another goroutine which this one waited for.
func (c *Conn) panicked(v any) {
	// There is nobody to tell of a panic in the hook itself.
	defer func() { _ = recover() }()
	if c.s.hooks.Panicked != nil {
		f := goroutine.Recovered(v)
		c.s.hooks.Panicked(f.Value, f.Stack)
	}
}
