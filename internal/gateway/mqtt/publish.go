// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// What a device is told of a message that the server itself refuses, as a request that fails for the
// same reason is told (docs/architecture/03-data-plane.md "Error response format").
const (
	codeTooLarge = "RZ-RT-003"
	codeNoMemory = "RZ-RT-004"
)

// errNotTaken says that the connection takes no more messages.
var errNotTaken = errors.New("the connection takes no more messages")

// delivery is a message on its way to the Session and, with QoS 1, the answer to it on its way back.
type delivery struct {
	msg Message
	// free gives back the memory of msg.
	free func()
	id   uint16
	// owns says that id belongs to this message, and not to one before it whose answer has not left.
	owns bool
	// res is what came of the message, once done is set.
	res  Result
	done bool
	// next is the next message with QoS 1 that came.
	next *delivery
}

// publish takes a PUBLISH, whose payload is still to be read, and has its message run. While as many
// run as may at once, it waits: what the device sends meanwhile stays on the network. Both take as
// long as the device likes, so whether it may go on is asked while they last, and once more when
// the whole message is there.
func (c *Conn) publish(ctx context.Context, p *packet.Publish) {
	if code, problem := c.unwanted(p); code != packet.Success {
		c.violate(code, p.Type(), problem)
		return
	}
	if c.leaving(p) {
		return
	}
	defer c.looked()
	d := &delivery{id: p.ID, owns: true}
	if p.QoS == packet.AtLeastOnce && !c.expect(p, d) {
		return
	}
	if int64(c.in.Unread()) > c.lim.MaxPayloadBytes {
		// The device kept to the Maximum Packet Size, which has room for the largest head too.
		d.res = Result{Code: packet.ImplementationSpecificError, Reason: codeTooLarge}
		c.fail(p, d)
		return
	}
	if !c.wait(c.places) {
		c.leaving(p)
		return
	}
	payload, free, err := c.receive(p)
	switch {
	case err != nil:
		<-c.places
		if !c.leaving(p) {
			c.broke(err)
		}
		return
	case free == nil:
		<-c.places
		d.res = Result{Code: packet.QuotaExceeded, Reason: codeNoMemory}
		c.fail(p, d)
		return
	}
	d.msg = Message{Topic: p.Topic, Payload: payload, QoS: p.QoS, Dup: p.Dup, Properties: p.Properties}
	d.free = free
	if !c.holds() || !c.enter(d, true) {
		c.guard(free)
		<-c.places
		c.leaving(p)
		return
	}
	c.running.Go(func() {
		defer c.contain()
		c.run(ctx, d)
	})
}

// unwanted returns the reason code with which the connection ends over a PUBLISH that asks for what
// the server does not have, and Success for one that does not.
func (c *Conn) unwanted(p *packet.Publish) (code packet.ReasonCode, problem string) {
	switch {
	case p.QoS > packet.AtLeastOnce:
		// The CONNACK said so (MQTT-3.2.2-11).
		return packet.QoSNotSupported, "has QoS 2"
	case p.Retain && c.version == packet.V5:
		// So did it here (MQTT-3.2.2-14).
		return packet.RetainNotSupported, "is to be retained"
	case p.Properties.Has(packet.TopicAlias):
		// The CONNACK has a Topic Alias Maximum of 0 (MQTT-3.3.2-9).
		return packet.TopicAliasInvalid, "has a topic alias"
	default:
		return packet.Success, ""
	}
}

// leaving reports whether the connection takes no more messages, since it ends, or is to end once
// those that run have. Then p is not answered, so the device sends it again when it is back, or it
// is lost with QoS 0. Nobody tells of one that was on its way when the connection was lost, or that
// stopped halfway: it did not come.
func (c *Conn) leaving(p *packet.Publish) bool {
	c.mu.Lock()
	leaving, e := c.ended || c.draining, End{Cause: Shutdown, Code: c.why}
	if c.ended {
		e = c.how
	}
	c.mu.Unlock()
	switch {
	case !leaving, e.Cause == Lost, e.Cause == Stalled:
	case p.QoS == packet.AtMostOnce:
		c.tell(Dropped, e.Code)
	default:
		c.tell(Refused, e.Code)
	}
	return leaving
}

// wait takes a place of room, which is places or window, as soon as there is one. It reports false
// when the connection takes no more messages before that.
func (c *Conn) wait(room chan struct{}) bool {
	select {
	case room <- struct{}{}:
		return true
	default:
	}
	c.look()
	select {
	case room <- struct{}{}:
		return true
	case <-c.stop:
	case <-c.drains:
	}
	return false
}

// look has the Session asked every lookTime from now on whether the device may go on, until looked
// is called: a message waits.
func (c *Conn) look() {
	if !c.looking {
		c.looking = true
		c.looks.set(c.s.clk.Now().Add(lookTime), End{})
	}
}

// looked says that the message waits no more.
func (c *Conn) looked() {
	if c.looking {
		c.looking = false
		c.looks.clear()
	}
}

// expect finds room among the messages whose answer has not left for d, that of the PUBLISH p with QoS 1.
// It reports whether there is more to do with p.
func (c *Conn) expect(p *packet.Publish, d *delivery) bool {
	c.mu.Lock()
	_, used := c.used[p.ID]
	c.mu.Unlock()
	if used && c.version != packet.V5 {
		// 3.1.1 lets a device send a message again that it waits to hear of: the answer comes.
		// Any other message needs an identifier of its own (MQTT-2.3.1-2).
		if !p.Dup {
			c.violate(packet.ProtocolError, p.Type(), "has the packet identifier of a message before it")
		}
		return false
	}
	if c.version == packet.V5 {
		select {
		case c.window <- struct{}{}:
		default:
			// The CONNACK had the Receive Maximum (MQTT-3.3.4-7, MQTT-3.3.4-9).
			c.violate(packet.ReceiveMaximumExceeded, p.Type(), "is one more than may be on their way")
			return false
		}
	} else if !c.wait(c.window) {
		// Nothing tells a device of 3.1.1 how many it may send, so it waits for room.
		c.leaving(p)
		return false
	}
	if used {
		// MQTT-2.2.1-3.
		d.owns = false
		d.res = Result{Code: packet.PacketIdentifierInUse}
		c.fail(p, d)
		return false
	}
	return true
}

// receive reads the payload of p, into memory that the Session granted for the whole message. free
// gives that back, and is nil where there was no room. Memory is asked for as the bytes come,
// twice as much as before each time, so the length that a PUBLISH claims takes none from others.
func (c *Conn) receive(p *packet.Publish) (payload []byte, free func(), err error) {
	if !c.receives(true) {
		return nil, nil, errNotTaken
	}
	defer c.receives(false)
	// held gives back what was granted so far, unless the whole payload came: over a panic too.
	var held func()
	defer func() {
		if held != nil {
			c.guard(held)
		}
	}()
	head := size(len(p.Topic)) + size(p.Properties.Size())
	for {
		at := len(payload)
		n := min(at+c.in.Unread(), max(2*at, pieceSize))
		more, ok := c.reserve(head + size(n))
		if !ok {
			return nil, nil, nil
		}
		larger := make([]byte, n)
		copy(larger, payload)
		payload = larger
		if held != nil {
			c.guard(held)
		}
		held = more
		if err := c.in.ReadPayload(payload[at:]); err != nil {
			return nil, nil, err
		}
		if c.in.Unread() == 0 {
			free, held = held, nil
			return payload, free, nil
		}
	}
}

// receives says whether the payload of a message is read from now on, which a Drain interrupts. It
// reports false when the connection takes no more messages.
func (c *Conn) receives(on bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.receiving = on
	if c.draining && !c.ended {
		// What follows is read on, and dropped.
		_ = c.conn.SetReadDeadline(time.Time{})
	}
	return !c.draining && !c.ended
}

// size returns what n bytes take of the memory.
func size(n int) int64 { return jsonval.AllocSize(int64(n), false) }

// reserve asks the Session for n bytes. One that panics has none.
func (c *Conn) reserve(n int64) (free func(), ok bool) {
	c.guard(func() { free, ok = c.taker.Reserve(n) })
	if ok && free == nil {
		free = func() {}
	}
	return free, ok
}

// enter puts d behind the messages that came before it: runs says that the Session is to take it,
// and not that its answer is there. It reports whether the connection still takes messages.
func (c *Conn) enter(d *delivery, runs bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended || c.draining {
		return false
	}
	if runs {
		c.busy++
	}
	d.done = !runs
	if d.id == 0 {
		return true
	}
	if d.owns {
		c.used[d.id] = struct{}{}
	}
	if c.first == nil {
		c.first = d
	} else {
		c.last.next = d
	}
	c.last = d
	return true
}

// fail answers the PUBLISH p, whose message d the Session never sees, in its turn.
func (c *Conn) fail(p *packet.Publish, d *delivery) {
	c.tell(c.became(p.QoS, d.res.Code), d.res.Code)
	if d.id != 0 && c.enter(d, false) {
		c.flush()
	}
}

// again reports whether a message that ended with code has to come again: it failed, and would not
// do so each time.
func again(code packet.ReasonCode) bool {
	switch code {
	case packet.NotAuthorized, packet.TopicNameInvalid, packet.PayloadFormatInvalid, packet.ImplementationSpecificError:
		return false
	default:
		return code.Failed()
	}
}

// became returns what became of a message with QoS q that ended with code.
func (c *Conn) became(q packet.QoS, code packet.ReasonCode) Outcome {
	switch {
	case !code.Failed():
		return Accepted
	case q == packet.AtMostOnce, c.version != packet.V5 && !again(code):
		return Dropped
	default:
		return Refused
	}
}

// tell has the hook hear what became of a message.
func (c *Conn) tell(o Outcome, code packet.ReasonCode) {
	if c.s.hooks.Message != nil {
		c.s.hooks.Message(c.version, o, code)
	}
}

// run has the Session take the message of d.
func (c *Conn) run(ctx context.Context, d *delivery) {
	q := d.msg.QoS
	res := c.hand(ctx, &d.msg)
	// The answer may have to wait for those before it. The message does not.
	d.msg = Message{}
	c.guard(d.free)
	<-c.places
	c.tell(c.became(q, res.Code), res.Code)
	c.mu.Lock()
	c.busy--
	d.res, d.done = res, true
	c.mu.Unlock()
	c.flush()
}

// hand gives m to the Session and returns what came of it, with a code that a PUBACK can have.
func (c *Conn) hand(ctx context.Context, m *Message) Result {
	res := Result{Code: packet.UnspecifiedError}
	c.guard(func() { res = c.taker.Publish(ctx, m) })
	res.Code = known(res.Code, packet.TypePuback)
	return res
}

// due reports whether the oldest message whose answer has not left is done.
func (c *Conn) due() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.ended && c.first != nil && c.first.done
}

// pop takes the oldest message whose answer has not left off the others if it is done, and returns
// nil if it is not. The device may use its place and its packet identifier again as soon as it has
// the answer, so they are free before that leaves.
func (c *Conn) pop() *delivery {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.first
	if c.ended || d == nil || !d.done {
		return nil
	}
	c.first = d.next
	if d.owns {
		delete(c.used, d.id)
	}
	<-c.window
	return d
}

// leftWill reports whether the Will Message is for the Session, now that the open connection has ended
// as e. It tells that a device is gone, so it runs where the device or its network ended the
// connection. A normal DISCONNECT takes it back (MQTT-3.1.2-10, MQTT-3.14.4-3). Where the Node ended
// the connection, or was about to, it is dropped as every message is that comes then: what signed the
// device in does not hold any more, or the device is there and connects again.
func (c *Conn) leftWill(e End) bool {
	if c.will == nil || e.Cause == Disconnected && e.Code == packet.Success {
		return false
	}
	c.mu.Lock()
	draining, why := c.draining, c.why
	c.mu.Unlock()
	switch {
	case draining:
		c.tell(Dropped, why)
		return false
	case !e.Cause.left():
		c.tell(Dropped, e.Code)
		return false
	default:
		return true
	}
}

// publishWill gives the Session the Will Message, as the last message of the device, which does not
// hear what becomes of it. By then the device may go on no more, as for any other message.
func (c *Conn) publishWill(ctx context.Context) {
	code := packet.MaximumConnectTime
	if !c.expired() {
		code = c.check()
	}
	if code.Failed() {
		c.tell(Dropped, code)
		return
	}
	res := c.hand(ctx, &Message{
		Topic: c.will.Topic, Payload: c.will.Payload, QoS: c.will.QoS, Properties: c.will.Properties, Will: true,
	})
	c.tell(c.became(packet.AtMostOnce, res.Code), res.Code)
}
