// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"errors"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// keptBytes is the largest buffer for writes that a connection keeps. Answers that are due together
// leave in one write, as many as it holds.
const keptBytes = 4 << 10

// builder returns a packet with the properties p, which are a Reason String or none.
type builder func(p packet.Properties) packet.Packet

// append appends the packet of build to b, with the reason as its Reason String. That is left out
// where it is no text that a packet can have, and where the device does not take so many bytes
// with it (MQTT-3.2.2-19, MQTT-3.4.2-2, MQTT-3.9.2-1, MQTT-3.11.2-1, MQTT-3.14.2-3). ok is false for
// a packet that the device does not take without it either, which nobody may send it
// (MQTT-3.1.2-24).
func (c *Conn) append(b []byte, reason string, build builder) (_ []byte, ok bool) {
	if reason != "" && c.version == packet.V5 {
		var p packet.Properties
		p.SetText(packet.ReasonString, reason)
		if more, err := build(p).Append(b, c.version); err == nil && len(more)-len(b) <= c.most {
			return more, true
		}
	}
	more, err := build(packet.Properties{}).Append(b, c.version)
	if err != nil || len(more)-len(b) > c.most {
		return b, false
	}
	return more, true
}

// write sends the packet of build, for whoever has the turn. It reports whether the packet has
// left. The connection ends where it has not.
func (c *Conn) write(reason string, build builder) bool {
	b, ok := c.append(c.out[:0], reason, build)
	if !ok {
		c.end(End{Cause: Denied, Code: packet.PacketTooLarge})
		return false
	}
	return c.send(b)
}

// send writes b, for whoever has the turn. Behind a write that did not come to its end it does nothing:
// the connection ends over that one.
func (c *Conn) send(b []byte) bool {
	if c.torn {
		return false
	}
	if cap(b) <= keptBytes {
		c.out = b[:0]
	} else {
		c.out = nil
	}
	c.writes.set(c.s.clk.Now().Add(writeTime), End{Cause: Unread, Code: packet.UnspecifiedError})
	c.torn = true
	_, err := c.conn.Write(b)
	c.torn = err != nil
	c.writes.clear()
	if err != nil {
		c.end(End{Cause: Lost, Code: packet.UnspecifiedError, Err: err})
		return false
	}
	return true
}

// turned calls f for whoever has the turn and gives the turn back. It does so over a panic too: the end
// of the connection waits for the turn.
func (c *Conn) turned(f func()) {
	defer func() { <-c.turn }()
	f()
}

// reply sends the answer to a packet, once whoever writes is done. It has the reader wait, so a
// device that does not take its answers has nothing more of it read.
func (c *Conn) reply(reason string, build builder) {
	select {
	case c.turn <- struct{}{}:
	case <-c.stop:
		return
	}
	c.turned(func() { c.write(c.wanted(reason), build) })
	c.flush()
}

// wanted returns the reason for an answer to a packet, "" for a device that wants none there
// (MQTT-3.1.2-29).
func (c *Conn) wanted(reason string) string {
	if c.quiet {
		return ""
	}
	return reason
}

// flush writes the answers to messages that are due, unless somebody writes: whoever has the turn does
// it then, as soon as the turn is back.
func (c *Conn) flush() {
	for c.due() {
		select {
		case c.turn <- struct{}{}:
			c.turned(c.answer)
		default:
			return
		}
	}
	c.settle()
}

// answer writes the answers to messages that are due, for whoever has the turn. One that the device
// has to send again ends a connection of 3.1.1, behind the answers before it.
func (c *Conn) answer() {
	b := c.out[:0]
	var last *End
	for last == nil && len(b) < keptBytes {
		d := c.pop()
		if d == nil {
			break
		}
		if c.version != packet.V5 && again(d.res.Code) {
			last = denied(d.res.Code, d.res.Reason)
			break
		}
		more, ok := c.append(b, c.wanted(d.res.Reason), func(p packet.Properties) packet.Packet {
			return &packet.Ack{Of: packet.TypePuback, ID: d.id, Code: d.res.Code, Properties: p}
		})
		if !ok {
			last = denied(packet.PacketTooLarge, "")
		}
		b = more
	}
	if (len(b) == 0 || c.send(b)) && last != nil {
		c.end(*last)
	}
}

// goodbye sends the last packet of a connection that ends as e, where there is one, and closes the
// side of it that sends. It reports whether the other side is still open. Without a last packet too
// the device gets the answers that were on their way to it, unless it had none before or is gone.
func (c *Conn) goodbye(open bool, e End) bool {
	switch e.Cause {
	case Disconnected, Lost, Unread, Canceled:
		return false
	default:
	}
	reason, build := c.farewell(open, e)
	if build == nil && !open {
		return false
	}
	// The turn is not given back: nothing follows the last packet.
	c.turn <- struct{}{}
	if c.torn || build != nil && !c.write(reason, build) {
		return false
	}
	if c.session != nil && c.session.CloseWrite() != nil {
		return false
	}
	half, ok := c.base.(interface{ CloseWrite() error })
	return ok && half.CloseWrite() == nil
}

// farewell returns what makes the packet with which the server ends a connection as e, and its
// reason. It returns nil where the protocol has none. Before the connection is open the packet is a
// CONNACK (MQTT-3.14.0-1).
func (c *Conn) farewell(open bool, e End) (reason string, build builder) {
	if !open {
		return c.refusal(e)
	}
	if c.version != packet.V5 {
		return "", nil
	}
	return reasonOf(e), func(p packet.Properties) packet.Packet {
		return &packet.Disconnect{Code: known(e.Code, packet.TypeDisconnect), Properties: p}
	}
}

// refusal returns what makes the CONNACK that refuses a connection which ends as e, and its reason.
// It returns nil for a device that did not say a version, and for one of 3.1.1 that has no return
// code for it (MQTT-3.2.2-6 of 3.1.1).
func (c *Conn) refusal(e End) (reason string, build builder) {
	code := e.Code
	switch e.Cause {
	case Stalled, TakenOver:
		return "", nil
	case Shutdown:
		// The code is one of a DISCONNECT, which a CONNACK does not have.
		code = packet.ServerUnavailable
	default:
	}
	switch c.version {
	case packet.V5:
		code = known(code, packet.TypeConnack)
	case packet.V311:
		returned, ok := code.ReturnCode()
		if !ok {
			return "", nil
		}
		code = returned
	default:
		return "", nil
	}
	return reasonOf(e), func(p packet.Properties) packet.Packet { return &packet.Connack{Code: code, Properties: p} }
}

// known returns code, or UnspecifiedError in place of one that a server does not send in packets of
// type t.
func known(code packet.ReasonCode, t packet.Type) packet.ReasonCode {
	if !code.Allowed(t, packet.Server) {
		return packet.UnspecifiedError
	}
	return code
}

// reasonError is a text for the device that says why its connection ends.
type reasonError string

func (e reasonError) Error() string { return string(e) }

// denied returns the end of a connection that the server does not go on with, for the reason code,
// with a text for the device.
func denied(code packet.ReasonCode, reason string) *End {
	e := &End{Cause: Denied, Code: code}
	if reason != "" {
		e.Err = reasonError(reason)
	}
	return e
}

// reasonOf returns what the device is told beside the reason code of an end.
func reasonOf(e End) string {
	var reason reasonError
	var problem *packet.Error
	switch {
	case errors.As(e.Err, &reason):
		return string(reason)
	case errors.As(e.Err, &problem):
		return problem.Type.String() + ": " + problem.Problem
	case e.Cause == Stalled:
		return "the rest of a packet did not come in time"
	default:
		return ""
	}
}
