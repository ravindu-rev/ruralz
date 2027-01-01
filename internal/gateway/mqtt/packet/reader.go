// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"errors"
	"io"
	"strings"
)

const (
	// bufferSize is what a Reader takes from its connection at once, and all that a
	// connection holds to be read which nobody sends on.
	bufferSize = 4 << 10
	// maxEmptyReads is how many reads in a row may bring nothing.
	maxEmptyReads = 100
)

// Limits bound what a Reader takes.
type Limits struct {
	// Packet is the most bytes of a packet, its fixed header included: the Maximum Packet
	// Size that the reading side has told the other. A CONNECT comes before that, so Head
	// alone bounds it.
	Packet int
	// Head is the most bytes that a Reader holds of a packet of its own accord: those of a
	// packet other than a PUBLISH, and the topic and the properties of a PUBLISH.
	Head int
}

// Reader reads the packets that one side of a connection sends, for one goroutine. An
// error, of the connection or an *Error for a packet that the side may not send, ends it:
// every later call returns the same. Only one that ReadPayload returns does not.
type Reader struct {
	src  io.Reader
	from Side
	lim  Limits
	// v is the version of the connection, 0 before the CONNECT.
	v Version

	// buf holds what was read of the connection and not taken yet, from r to w.
	buf  []byte
	r, w int
	// begun says that a byte of the packet in hand was taken, and unread how much of the
	// payload of a PUBLISH was not.
	begun  bool
	unread int
	err    error
}

// NewReader returns a Reader of what from sends on src.
func NewReader(src io.Reader, from Side, l Limits) *Reader {
	return &Reader{src: src, from: from, lim: l, buf: make([]byte, bufferSize)}
}

// Version returns the version of the connection. After a CONNECT that Connect returned an
// error for, it is the version that an answer can have: the one that the CONNECT names,
// 3.1.1 for one before that and 5.0 for one after, and 0 when it does not say.
func (r *Reader) Version() Version { return r.v }

// SetVersion sets the version of a connection whose CONNECT the Reader does not read, as a
// client does that reads what its server sends.
func (r *Reader) SetVersion(v Version) { r.v = v }

// Begun reports whether the Reader is in the middle of a packet, so that whatever it reads
// from the connection is the rest of one, and not the start of the next.
func (r *Reader) Begun() bool { return r.begun }

// Unread returns how many bytes of the payload of the PUBLISH that Next returned last are
// still to be read.
func (r *Reader) Unread() int { return r.unread }

// Connect reads the first packet of a client, which is a CONNECT (MQTT-3.1.0-1).
func (r *Reader) Connect() (*Connect, error) {
	if r.err != nil {
		return nil, r.err
	}
	c, err := r.connect()
	if err != nil {
		return nil, r.fail(err)
	}
	r.begun = false
	return c, nil
}

// Next reads the next packet. What is unread of the payload of the PUBLISH before it is
// dropped, through the fixed buffer of the Reader. The error is io.EOF when the connection
// ends between two packets. A *Publish comes without its payload.
func (r *Reader) Next() (Packet, error) {
	if r.err != nil {
		return nil, r.err
	}
	for r.unread > 0 {
		b, err := r.some(r.unread)
		if err != nil {
			return nil, r.fail(err)
		}
		r.unread -= len(b)
	}
	r.begun = false
	p, err := r.next()
	if err != nil {
		return nil, r.fail(err)
	}
	r.begun = r.unread > 0
	return p, nil
}

// ReadPayload reads the next len(b) bytes of the payload of the PUBLISH that Next returned
// last, which are no more than Unread returns. Whoever interrupts a read of the connection can
// go on behind its error: Unread returns what did not come yet.
func (r *Reader) ReadPayload(b []byte) error {
	if r.err != nil {
		return r.err
	}
	if len(b) > r.unread {
		return io.ErrUnexpectedEOF
	}
	n := copy(b, r.buf[r.r:r.w])
	r.r += n
	m, err := io.ReadFull(r.src, b[n:])
	r.unread -= n + m
	r.begun = r.unread > 0
	return cut(err)
}

// fail makes err what every later call returns, and returns it.
func (r *Reader) fail(err error) error {
	r.err = err
	return err
}

// cut returns err for a packet that it cut short.
func cut(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// some returns the next bytes of the connection, n at most and one at least, which are
// valid until the next call.
func (r *Reader) some(n int) ([]byte, error) {
	for tries := 0; r.r == r.w; tries++ {
		if tries == maxEmptyReads {
			return nil, io.ErrNoProgress
		}
		k, err := r.src.Read(r.buf)
		if r.r, r.w = 0, k; k == 0 && err != nil {
			if r.begun {
				err = cut(err)
			}
			return nil, err
		}
	}
	b := r.buf[r.r:min(r.r+n, r.w)]
	r.r += len(b)
	return b, nil
}

// byte returns the next byte.
func (r *Reader) byte() (byte, error) {
	b, err := r.some(1)
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

// take returns the next n bytes. It asks for memory as they come, twice as much as is there at
// most, and not by n, which is what the packet says. What it returns takes no more than n.
func (r *Reader) take(n int) (string, error) {
	if n <= r.w-r.r {
		s := string(r.buf[r.r : r.r+n])
		r.r += n
		return s, nil
	}
	s := new(strings.Builder)
	for room := 0; s.Len() < n; {
		if s.Len() == room {
			room = min(n, max(2*room, bufferSize))
			larger := new(strings.Builder)
			larger.Grow(room)
			larger.WriteString(s.String())
			s = larger
		}
		b, err := r.some(room - s.Len())
		if err != nil {
			return "", err
		}
		s.Write(b)
	}
	return s.String(), nil
}

// varint reads a Variable Byte Integer, which is what of a packet of type t.
func (r *Reader) varint(t Type, what string) (i varint, err error) {
	for !i.done {
		b, err := r.byte()
		if err != nil {
			return varint{}, err
		}
		if problem := i.add(b); problem != "" {
			return varint{}, malformed(t, what+" "+problem)
		}
	}
	return i, nil
}

// malformed returns the error of a packet of type t that cannot be parsed.
func malformed(t Type, problem string) error {
	return &Error{Code: MalformedPacket, Type: t, Problem: problem}
}

// violation returns the error of a packet of type t that the protocol does not allow.
func violation(t Type, problem string) error {
	return &Error{Code: ProtocolError, Type: t, Problem: problem}
}

// tooLarge returns the error of a packet of type t with more bytes than a limit allows.
func tooLarge(t Type) error {
	return &Error{Code: PacketTooLarge, Type: t, Problem: "has more bytes than it may have"}
}

// first reads the first byte of a packet and returns its type and the bits below it, which
// are as the type has them (MQTT-2.1.3-1, in 3.1.1 MQTT-2.2.2-1 and MQTT-2.2.2-2).
func (r *Reader) first() (t Type, flags byte, err error) {
	b, err := r.byte()
	if err != nil {
		return 0, 0, err
	}
	r.begun = true
	t, flags = Type(b>>4), b&0x0f
	switch {
	case t == 0, t == TypeAuth && r.v == V311:
		return 0, 0, malformed(0, "there is no packet of this type")
	case t != TypePublish && flags != t.flags():
		return 0, 0, malformed(t, "a reserved flag of the fixed header is not as it has to be")
	}
	return t, flags, nil
}

// next reads the packet that follows a CONNECT.
func (r *Reader) next() (Packet, error) {
	t, flags, err := r.first()
	if err != nil {
		return nil, err
	}
	switch {
	case t.senders(r.v)&r.from == 0:
		return nil, violation(t, "comes from the wrong side")
	case t == TypeConnect:
		return nil, violation(t, "follows the first packet of its connection")
	}
	size, err := r.varint(t, "the remaining length")
	if err != nil {
		return nil, err
	}
	if size.v > r.lim.Packet-1-size.n {
		return nil, tooLarge(t)
	}
	if t == TypePublish {
		return r.publish(flags, size.v)
	}
	if size.v > r.lim.Head-1-size.n {
		return nil, tooLarge(t)
	}
	s, err := r.take(size.v)
	if err != nil {
		return nil, err
	}
	d := decoder{t: t, s: s}
	p := d.packet(r.v, r.from)
	if err := d.end(); err != nil {
		return nil, err
	}
	return p, nil
}

// packet reads the fields of a packet of the type of d that by sent, other than a CONNECT
// and a PUBLISH.
func (d *decoder) packet(v Version, by Side) Packet {
	switch d.t {
	case TypeConnack:
		return d.connack(v)
	case TypePuback, TypePubrec, TypePubrel, TypePubcomp:
		return d.ack(v, by)
	case TypeSubscribe:
		return d.subscribe(v)
	case TypeSuback:
		return d.suback(v)
	case TypeUnsubscribe:
		return d.unsubscribe(v)
	case TypeUnsuback:
		return d.unsuback(v)
	case TypePingreq:
		return &Pingreq{}
	case TypePingresp:
		return &Pingresp{}
	case TypeDisconnect:
		return d.disconnect(v, by)
	case TypeAuth:
		return d.auth(by)
	default:
		d.malformed("there is no packet of this type")
		return nil
	}
}

// connect reads the first packet of a connection. The version is read before the size is
// judged, so that a CONNECT that is too large has its answer.
func (r *Reader) connect() (*Connect, error) {
	t, _, err := r.first()
	if err != nil {
		return nil, err
	}
	if t != TypeConnect {
		return nil, violation(t, "comes before a CONNECT")
	}
	size, err := r.varint(t, "the remaining length")
	if err != nil {
		return nil, err
	}
	rest := size.v
	v, err := r.protocol(&rest)
	if err != nil {
		return nil, err
	}
	if size.v > r.lim.Head-1-size.n {
		return nil, tooLarge(t)
	}
	s, err := r.take(rest)
	if err != nil {
		return nil, err
	}
	d := decoder{t: t, s: s}
	c := d.connect(v)
	if err := d.end(); err != nil {
		return nil, err
	}
	return c, nil
}

// protocol reads the Protocol Name and the Protocol Level of a CONNECT, of which rest bytes
// follow, and takes them off rest. It sets the version of the connection.
func (r *Reader) protocol(rest *int) (Version, error) {
	const cutShort = "ends within the protocol name"
	if *rest < 2 {
		return 0, malformed(TypeConnect, cutShort)
	}
	head, err := r.take(2)
	if err != nil {
		return 0, err
	}
	n := int(head[0])<<8 | int(head[1])
	if n != len(protocolName) && n != len(oldProtocolName) {
		// Nobody knows what follows, nor in which words to answer (MQTT-3.1.2-1).
		return 0, unsupported("the protocol name is none of MQTT")
	}
	if *rest < 2+n+1 {
		return 0, malformed(TypeConnect, cutShort)
	}
	s, err := r.take(n + 1)
	if err != nil {
		return 0, err
	}
	*rest -= 2 + n + 1
	name, level := s[:n], Version(s[n])
	switch {
	case name == oldProtocolName, name == protocolName && level < V311:
		r.v = V311
	case name == protocolName && level > V5:
		r.v = V5
	case name == protocolName:
		r.v = level
		return level, nil
	default:
		return 0, unsupported("the protocol name is none of MQTT")
	}
	return 0, unsupported("the version of the protocol is neither 3.1.1 nor 5.0")
}

// unsupported returns the error of a CONNECT for another protocol or version.
func unsupported(problem string) error {
	return &Error{Code: UnsupportedProtocolVersion, Type: TypeConnect, Problem: problem}
}

// publish reads a PUBLISH of rest bytes up to its payload.
func (r *Reader) publish(flags byte, rest int) (*Publish, error) {
	d := decoder{t: TypePublish}
	p := d.begin(flags)
	if d.err != nil {
		return nil, d.err
	}
	h := head{r: r, rest: rest, room: r.lim.Head}
	topic := h.take(int(h.uint16()))
	if p.QoS > AtMostOnce {
		p.ID = h.uint16()
	}
	var properties string
	if r.v == V5 {
		properties = h.take(h.varint())
	}
	if h.err != nil {
		return nil, h.err
	}
	if p.QoS > AtMostOnce && p.ID == 0 {
		return nil, violation(TypePublish, "the packet identifier is 0")
	}
	p.Properties = d.list(properties, in(TypePublish), r.from)
	p.Topic = d.name(topic, "the topic", p.Properties.Has(TopicAlias))
	if d.err != nil {
		return nil, d.err
	}
	r.unread = h.rest
	return p, nil
}

// head takes the fields of a PUBLISH that come before its payload off the connection, one
// after the other. rest is how many bytes of the packet follow, and room how many of them
// the Reader may hold. The first error is kept, and all fields after it are empty.
type head struct {
	r          *Reader
	rest, room int
	err        error
}

// spend takes n bytes off what the packet and the Reader have, and reports whether there
// are as many.
func (h *head) spend(n int) bool {
	switch {
	case h.err != nil:
	case n > h.rest:
		h.err = malformed(TypePublish, "ends before its payload")
	case n > h.room:
		h.err = tooLarge(TypePublish)
	}
	h.rest, h.room = h.rest-n, h.room-n
	return h.err == nil
}

// take returns the next n bytes.
func (h *head) take(n int) (s string) {
	if h.spend(n) {
		s, h.err = h.r.take(n)
	}
	return s
}

// byte returns the next byte.
func (h *head) byte() (b byte) {
	if h.spend(1) {
		b, h.err = h.r.byte()
	}
	return b
}

// uint16 returns the next Two Byte Integer.
func (h *head) uint16() uint16 { return uint16(h.byte())<<8 | uint16(h.byte()) }

// varint returns the length of the properties.
func (h *head) varint() int {
	var i varint
	for !i.done {
		b := h.byte()
		if h.err != nil {
			return 0
		}
		if problem := i.add(b); problem != "" {
			h.err = malformed(TypePublish, "the length of the properties "+problem)
			return 0
		}
	}
	return i.v
}
