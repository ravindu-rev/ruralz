// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import "encoding/binary"

// headerRoom is the most bytes of a fixed header: the first byte and a Remaining Length.
const headerRoom = 5

// appendText appends s, of at most maxText bytes, behind its length.
func appendText(b []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint16(b, uint16(len(s)&maxText)), s...)
}

// encoder makes a packet of type t for version v behind what b had. The first field that
// may not be as it is is told by err.
type encoder struct {
	t Type
	v Version
	b []byte
	// start is where the packet begins.
	start int
	err   *Error
}

// encode returns the encoder of a packet of type t behind b, which leaves room for its
// fixed header.
func encode(b []byte, t Type, v Version) encoder {
	e := encoder{t: t, v: v, b: append(b, make([]byte, headerRoom)...), start: len(b)}
	if v != V311 && v != V5 || v == V311 && t == TypeAuth {
		e.fail(&Error{Code: UnsupportedProtocolVersion, Type: t, Problem: "is not of this version"})
	}
	return e
}

// fail records what is wrong with the packet, unless something was before.
func (e *encoder) fail(err *Error) {
	if e.err == nil {
		e.err = err
	}
}

// protocol records that the packet says what the protocol does not allow.
func (e *encoder) protocol(problem string) {
	e.fail(&Error{Code: ProtocolError, Type: e.t, Problem: problem})
}

// byte appends a byte.
func (e *encoder) byte(b byte) { e.b = append(e.b, b) }

// uint16 appends a Two Byte Integer.
func (e *encoder) uint16(n uint16) { e.b = binary.BigEndian.AppendUint16(e.b, n) }

// id appends a Packet Identifier.
func (e *encoder) id(id uint16) {
	if id == 0 {
		e.protocol("the packet identifier is 0")
	}
	e.uint16(id)
}

// binary appends Binary Data, which is the field what.
func (e *encoder) binary(s, what string) {
	if len(s) > maxText {
		e.fail(&Error{Code: PacketTooLarge, Type: e.t, Problem: what + " has more than 65535 bytes"})
		return
	}
	e.b = appendText(e.b, s)
}

// text appends a UTF-8 Encoded String.
func (e *encoder) text(s, what string) {
	if problem := textProblem(s); problem != "" {
		e.fail(&Error{Code: MalformedPacket, Type: e.t, Problem: what + " " + problem})
	}
	e.binary(s, what)
}

// topicName appends the name of a topic, which may be empty if blank says so.
func (e *encoder) topicName(s, what string, blank bool) {
	if problem := topicProblem(s); problem != "" && (s != "" || !blank) {
		e.protocol(what + " " + problem)
	}
	e.text(s, what)
}

// properties appends p with its length, as those of the packet, or of its Will Message for
// inWill. The packet of a version without properties gets none.
func (e *encoder) properties(p Properties, where place, by Side) {
	if e.v != V5 {
		return
	}
	d := decoder{t: e.t}
	d.list(p.enc, where, by)
	switch {
	case d.err != nil:
		e.fail(d.err)
	case p.bad:
		e.protocol("has a property with a value that it cannot have")
	case len(p.enc) > maxVarint:
		e.fail(&Error{Code: PacketTooLarge, Type: e.t, Problem: "has more bytes than a packet can say"})
	default:
		e.b = append(appendVarint(e.b, len(p.enc)), p.enc...)
	}
}

// seal puts the fixed header, with the flags of a PUBLISH, in front of what the packet has,
// and body behind it. It returns what the encoder was given and the packet.
func (e *encoder) seal(flags byte, body []byte) ([]byte, error) {
	head := e.b[e.start+headerRoom:]
	n := len(head) + len(body)
	if e.err == nil && n > maxVarint {
		e.err = &Error{Code: PacketTooLarge, Type: e.t, Problem: "has more bytes than a packet can say"}
	}
	if e.err != nil {
		return e.b[:e.start], e.err
	}
	e.b = append(e.b[:e.start], byte(e.t)<<4|e.t.flags()|flags)
	return append(append(appendVarint(e.b, n), head...), body...), nil
}
