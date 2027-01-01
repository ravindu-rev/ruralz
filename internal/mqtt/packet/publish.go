// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

// The bits of the first byte of a PUBLISH below its type.
const (
	flagRetain = 1 << 0
	shiftQoS   = 1
	maskQoS    = 3 << shiftQoS
	flagDup    = 1 << 3
)

// Publish is a message on its way to the other end.
type Publish struct {
	// Dup says that the packet may have been sent before.
	Dup    bool
	QoS    QoS
	Retain bool
	// Topic is the name of the topic. It is empty in a packet that has a topic alias
	// instead.
	Topic string
	// ID is the Packet Identifier, 0 for a message with QoS 0, which has none.
	ID         uint16
	Properties Properties
	// Payload is the message itself. That of a packet that Reader.Next returns is nil:
	// Reader.ReadPayload reads it, once there is memory for it.
	Payload []byte
}

// Type implements Packet.
func (*Publish) Type() Type { return TypePublish }

// begin returns the PUBLISH whose first byte has flags, without its other fields.
func (d *decoder) begin(flags byte) *Publish {
	p := &Publish{Dup: flags&flagDup != 0, QoS: QoS(flags & maskQoS >> shiftQoS), Retain: flags&flagRetain != 0}
	switch {
	case p.QoS > ExactlyOnce:
		d.malformed("the QoS is 3")
	case p.Dup && p.QoS == AtMostOnce:
		d.protocol("has the DUP flag with QoS 0")
	}
	return p
}

// Append implements Packet.
func (p *Publish) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypePublish, v)
	flags := byte(min(p.QoS, 3)) << shiftQoS
	if p.Dup {
		flags |= flagDup
	}
	if p.Retain {
		flags |= flagRetain
	}
	d := decoder{t: TypePublish}
	if d.begin(flags); d.err != nil {
		e.fail(d.err)
	}
	e.topicName(p.Topic, "the topic", v == V5 && p.Properties.Has(TopicAlias))
	if p.QoS > AtMostOnce {
		e.id(p.ID)
	}
	// Either end sends messages. What only a server says in one is a Reader's to refuse.
	e.properties(p.Properties, in(TypePublish), Server)
	return e.seal(flags, p.Payload)
}

// Ack is an answer to a PUBLISH, or the next step of one with QoS 2.
type Ack struct {
	// Of is the type of the packet: TypePuback, TypePubrec, TypePubrel or TypePubcomp.
	Of Type
	// ID is the Packet Identifier of the PUBLISH.
	ID uint16
	// Code is the result, Success in 3.1.1.
	Code       ReasonCode
	Properties Properties
}

// Type implements Packet.
func (a *Ack) Type() Type { return a.Of }

// ack reads a PUBACK, PUBREC, PUBREL or PUBCOMP that by sent. A result of 0x00 and an empty
// list of properties may be missing.
func (d *decoder) ack(v Version, by Side) *Ack {
	a := &Ack{Of: d.t, ID: d.id()}
	if v == V311 || d.s == "" {
		return a
	}
	a.Code = ReasonCode(d.byte("the reason code"))
	if d.err == nil && !a.Code.Allowed(d.t, by) {
		d.protocol("has a reason code of other packets")
	}
	if d.s != "" {
		a.Properties = d.properties(in(d.t), by)
	}
	return a
}

// Append implements Packet.
func (a *Ack) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, a.Of, v)
	switch a.Of {
	case TypePuback, TypePubrec, TypePubrel, TypePubcomp:
	default:
		e.protocol("is no answer to a PUBLISH")
	}
	if v == V5 && !a.Code.Allowed(a.Of, both) {
		e.protocol("has a reason code of other packets")
	}
	e.id(a.ID)
	if a.Code != Success || a.Properties != (Properties{}) {
		e.outcome(a.Code, a.Properties, in(a.Of), Server)
	}
	return e.seal(0, nil)
}

// outcome appends a reason code and the properties p behind it, which are left out when there
// are none.
func (e *encoder) outcome(c ReasonCode, p Properties, where place, by Side) {
	if e.v != V5 {
		return
	}
	e.byte(byte(c))
	if p != (Properties{}) {
		e.properties(p, where, by)
	}
}
