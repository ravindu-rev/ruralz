// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"encoding/binary"
	"iter"
	"math"
)

// PropertyID identifies a property of MQTT 5.0 (table 2-4).
type PropertyID uint8

// The properties of MQTT 5.0.
const (
	PayloadFormatIndicator          PropertyID = 0x01
	MessageExpiryInterval           PropertyID = 0x02
	ContentType                     PropertyID = 0x03
	ResponseTopic                   PropertyID = 0x08
	CorrelationData                 PropertyID = 0x09
	SubscriptionIdentifier          PropertyID = 0x0B
	SessionExpiryInterval           PropertyID = 0x11
	AssignedClientIdentifier        PropertyID = 0x12
	ServerKeepAlive                 PropertyID = 0x13
	AuthenticationMethod            PropertyID = 0x15
	AuthenticationData              PropertyID = 0x16
	RequestProblemInformation       PropertyID = 0x17
	WillDelayInterval               PropertyID = 0x18
	RequestResponseInformation      PropertyID = 0x19
	ResponseInformation             PropertyID = 0x1A
	ServerReference                 PropertyID = 0x1C
	ReasonString                    PropertyID = 0x1F
	ReceiveMaximum                  PropertyID = 0x21
	TopicAliasMaximum               PropertyID = 0x22
	TopicAlias                      PropertyID = 0x23
	MaximumQoS                      PropertyID = 0x24
	RetainAvailable                 PropertyID = 0x25
	UserProperty                    PropertyID = 0x26
	MaximumPacketSize               PropertyID = 0x27
	WildcardSubscriptionAvailable   PropertyID = 0x28
	SubscriptionIdentifierAvailable PropertyID = 0x29
	SharedSubscriptionAvailable     PropertyID = 0x2A
)

// kind is the data type of a property.
type kind uint8

const (
	kindByte kind = iota + 1
	kindTwoByte
	kindFourByte
	kindVarint
	kindText
	kindBinary
	kindPair
)

// number reports whether values of the kind are numbers.
func (k kind) number() bool { return k <= kindVarint }

// place is a set of packets, a bit for each Type. The bit of the type that there is
// none of stands for the Will Message of a CONNECT, whose properties are its own.
type place uint16

// inWill is the place of the properties of a Will Message.
const inWill place = 1

// in returns the place that has the packets of the types ts.
func in(ts ...Type) place {
	var p place
	for _, t := range ts {
		p |= 1 << t
	}
	return p
}

// rule is what the standard says of a property.
type rule struct {
	name string
	kind kind
	// in is where the property may be, and by which side may send it there: 0 is
	// whoever sends the packet.
	in place
	by Side
	// flag is a number that is 0 or 1, and positive one that is not 0.
	flag, positive bool
}

// rule returns the rule of id, and the zero rule for a property there is none of.
func (id PropertyID) rule() rule {
	switch id {
	case PayloadFormatIndicator:
		return rule{name: "Payload Format Indicator", kind: kindByte, in: inWill | in(TypePublish), flag: true}
	case MessageExpiryInterval:
		return rule{name: "Message Expiry Interval", kind: kindFourByte, in: inWill | in(TypePublish)}
	case ContentType:
		return rule{name: "Content Type", kind: kindText, in: inWill | in(TypePublish)}
	case ResponseTopic:
		return rule{name: "Response Topic", kind: kindText, in: inWill | in(TypePublish)}
	case CorrelationData:
		return rule{name: "Correlation Data", kind: kindBinary, in: inWill | in(TypePublish)}
	case SubscriptionIdentifier:
		return rule{name: "Subscription Identifier", kind: kindVarint, in: in(TypePublish, TypeSubscribe), positive: true}
	case SessionExpiryInterval:
		return rule{name: "Session Expiry Interval", kind: kindFourByte, in: in(TypeConnect, TypeConnack, TypeDisconnect)}
	case AssignedClientIdentifier:
		return rule{name: "Assigned Client Identifier", kind: kindText, in: in(TypeConnack)}
	case ServerKeepAlive:
		return rule{name: "Server Keep Alive", kind: kindTwoByte, in: in(TypeConnack)}
	case AuthenticationMethod:
		return rule{name: "Authentication Method", kind: kindText, in: in(TypeConnect, TypeConnack, TypeAuth)}
	case AuthenticationData:
		return rule{name: "Authentication Data", kind: kindBinary, in: in(TypeConnect, TypeConnack, TypeAuth)}
	case RequestProblemInformation:
		return rule{name: "Request Problem Information", kind: kindByte, in: in(TypeConnect), flag: true}
	case WillDelayInterval:
		return rule{name: "Will Delay Interval", kind: kindFourByte, in: inWill}
	case RequestResponseInformation:
		return rule{name: "Request Response Information", kind: kindByte, in: in(TypeConnect), flag: true}
	case ResponseInformation:
		return rule{name: "Response Information", kind: kindText, in: in(TypeConnack)}
	case ServerReference:
		return rule{name: "Server Reference", kind: kindText, in: in(TypeConnack, TypeDisconnect), by: Server}
	case ReasonString:
		return rule{name: "Reason String", kind: kindText, in: in(TypeConnack, TypePuback, TypePubrec, TypePubrel, TypePubcomp, TypeSuback, TypeUnsuback, TypeDisconnect, TypeAuth)}
	case ReceiveMaximum:
		return rule{name: "Receive Maximum", kind: kindTwoByte, in: in(TypeConnect, TypeConnack), positive: true}
	case TopicAliasMaximum:
		return rule{name: "Topic Alias Maximum", kind: kindTwoByte, in: in(TypeConnect, TypeConnack)}
	case TopicAlias:
		return rule{name: "Topic Alias", kind: kindTwoByte, in: in(TypePublish), positive: true}
	case MaximumQoS:
		return rule{name: "Maximum QoS", kind: kindByte, in: in(TypeConnack), flag: true}
	case RetainAvailable:
		return rule{name: "Retain Available", kind: kindByte, in: in(TypeConnack), flag: true}
	case UserProperty:
		return rule{name: "User Property", kind: kindPair, in: inWill | in(TypeConnect, TypeConnack, TypePublish, TypePuback, TypePubrec, TypePubrel, TypePubcomp, TypeSubscribe, TypeSuback, TypeUnsubscribe, TypeUnsuback, TypeDisconnect, TypeAuth)}
	case MaximumPacketSize:
		return rule{name: "Maximum Packet Size", kind: kindFourByte, in: in(TypeConnect, TypeConnack), positive: true}
	case WildcardSubscriptionAvailable:
		return rule{name: "Wildcard Subscription Available", kind: kindByte, in: in(TypeConnack), flag: true}
	case SubscriptionIdentifierAvailable:
		return rule{name: "Subscription Identifier Available", kind: kindByte, in: in(TypeConnack), flag: true}
	case SharedSubscriptionAvailable:
		return rule{name: "Shared Subscription Available", kind: kindByte, in: in(TypeConnack), flag: true}
	default:
		return rule{}
	}
}

// String returns the name that MQTT 5.0 gives the property.
func (id PropertyID) String() string {
	if r := id.rule(); r.name != "" {
		return r.name
	}
	return "unknown property"
}

// Properties are the properties of a packet of MQTT 5.0, or of the Will Message of a
// CONNECT. The zero value has none. They are kept as the packet encodes them, so
// however many there are they take no more memory than its bytes did, and a copy shares
// that. Equal Properties have the same ones in the same order.
//
// The Set and Add methods, for whoever makes a packet, do not check what they are
// given. Append of the packet does.
type Properties struct {
	// enc is the encoded properties, without their length.
	enc string
	// set has the bit 1<<id of every property id that enc has.
	set uint64
	// bad says that a value was given that its property cannot have.
	bad bool
}

// Size returns how many bytes of memory the properties take, those of a packet that is read.
func (p *Properties) Size() int { return len(p.enc) }

// Has reports whether p has the property id.
func (p *Properties) Has(id PropertyID) bool { return id < 64 && p.set&(1<<id) != 0 }

// Number returns the value of the property id, whose value is a number, and whether p has
// it. Of Subscription Identifiers it returns the first.
func (p *Properties) Number(id PropertyID) (n uint32, ok bool) {
	v, ok := p.first(id)
	return v.n, ok && id.rule().kind.number()
}

// Text returns the value of the property id, a string or binary data, and whether p has
// it.
func (p *Properties) Text(id PropertyID) (s string, ok bool) {
	v, ok := p.first(id)
	if k := id.rule().kind; k != kindText && k != kindBinary {
		return "", false
	}
	return v.s, ok
}

// User returns the names and the values of the User Properties, in their order. A name
// may come more than once.
func (p *Properties) User() iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		for v := range p.all(UserProperty) {
			if !yield(v.s, v.t) {
				return
			}
		}
	}
}

// SubscriptionIdentifiers returns the Subscription Identifiers in their order. A PUBLISH
// that a server sends may have several.
func (p *Properties) SubscriptionIdentifiers() iter.Seq[uint32] {
	return func(yield func(uint32) bool) {
		for v := range p.all(SubscriptionIdentifier) {
			if !yield(v.n) {
				return
			}
		}
	}
}

// first returns the first value of the property id.
func (p *Properties) first(id PropertyID) (value, bool) {
	for v := range p.all(id) {
		return v, true
	}
	return value{}, false
}

// all returns the values of the property id in their order.
func (p *Properties) all(id PropertyID) iter.Seq[value] {
	return func(yield func(value) bool) {
		if !p.Has(id) {
			return
		}
		for d := (decoder{s: p.enc}); d.s != ""; {
			if at, _, v := d.property(); at == id && !yield(v) {
				return
			}
		}
	}
}

// SetNumber adds the property id with the value n. A packet has a property once at most,
// but for Subscription Identifiers.
func (p *Properties) SetNumber(id PropertyID, n uint32) {
	b := p.begin(id)
	switch id.rule().kind {
	case kindByte:
		p.bad = p.bad || n > math.MaxUint8
		b = append(b, byte(n&math.MaxUint8))
	case kindTwoByte:
		p.bad = p.bad || n > math.MaxUint16
		b = binary.BigEndian.AppendUint16(b, uint16(n&math.MaxUint16))
	case kindFourByte:
		b = binary.BigEndian.AppendUint32(b, n)
	case kindVarint:
		p.bad = p.bad || n > maxVarint
		b = appendVarint(b, int(n&maxVarint))
	default:
		p.bad = true
		return
	}
	p.add(id, b)
}

// SetText adds the property id with the value s, a string or binary data. A packet has a
// property once at most.
func (p *Properties) SetText(id PropertyID, s string) {
	if k := id.rule().kind; k != kindText && k != kindBinary || len(s) > maxText {
		p.bad = true
		return
	}
	p.add(id, appendText(p.begin(id), s))
}

// AddUser adds a User Property behind those that p has.
func (p *Properties) AddUser(name, value string) {
	if len(name) > maxText || len(value) > maxText {
		p.bad = true
		return
	}
	p.add(UserProperty, appendText(appendText(p.begin(UserProperty), name), value))
}

// begin returns what p has with the identifier of another property behind it.
func (p *Properties) begin(id PropertyID) []byte {
	b := make([]byte, 0, len(p.enc)+16)
	return append(append(b, p.enc...), byte(id))
}

// add makes b, which has a property id behind what p had, the properties of p.
func (p *Properties) add(id PropertyID, b []byte) {
	p.enc, p.set = string(b), p.set|1<<id
}

// value is the value of a property: the number n, the string or binary data s, or the pair
// of the strings s and t.
type value struct {
	n    uint32
	s, t string
}

// property takes the next property off d and returns its identifier, its rule and its
// value, whose strings are not checked.
func (d *decoder) property() (id PropertyID, r rule, v value) {
	n := d.varint("the identifier of a property")
	if d.err != nil {
		return 0, rule{}, value{}
	}
	// One of more bytes is none of the properties, all of which have a small one.
	if n <= 0x7f {
		id = PropertyID(n & 0x7f)
		r = id.rule()
	}
	const what = "the value of a property"
	switch r.kind {
	case kindByte:
		v.n = uint32(d.byte(what))
	case kindTwoByte:
		v.n = uint32(d.uint16(what))
	case kindFourByte:
		v.n = d.uint32(what)
	case kindVarint:
		v.n = uint32(d.varint(what) & maxVarint)
	case kindText, kindBinary:
		v.s = d.binary(what)
	case kindPair:
		v.s, v.t = d.binary(what), d.binary(what)
	default:
		d.malformed("has an unknown property")
	}
	return id, r, v
}

// properties takes the length of the properties of a packet off d, and then those. The
// packet is of type t, or inWill is set for those of its Will Message, and by sent it.
func (d *decoder) properties(where place, by Side) Properties {
	n := d.varint("the length of the properties")
	return d.list(d.take(n, "the properties"), where, by)
}

// list returns the properties that enc encodes, without their length, once it checked them
// (section 2.2.2.2). One that its packet does not have, or that is cut short, makes the
// packet malformed. One that comes twice, or whose value is not one of those that it may
// have, is a protocol error.
func (d *decoder) list(enc string, where place, by Side) Properties {
	if d.err != nil || enc == "" {
		return Properties{}
	}
	p := Properties{enc: enc}
	for l := (decoder{t: d.t, s: enc}); l.s != ""; {
		id, r, v := l.property()
		if l.err == nil {
			l.check(id, r, v, where, by)
			switch {
			case !p.Has(id) || id == UserProperty:
			case id == SubscriptionIdentifier && where == in(TypePublish):
			default:
				l.protocol("has the property " + r.name + " twice")
			}
			p.set |= 1 << id
		}
		if l.err != nil {
			d.err, d.s = l.err, ""
			return Properties{}
		}
	}
	return p
}

// check checks one property of a packet.
func (d *decoder) check(id PropertyID, r rule, v value, where place, by Side) {
	switch {
	case r.in&where == 0:
		d.malformed("has the property " + r.name + ", which is of other packets")
	case r.by != 0 && by != r.by,
		id == SessionExpiryInterval && where == in(TypeDisconnect) && by != Client,
		id == SubscriptionIdentifier && where == in(TypePublish) && by != Server:
		d.protocol("has the property " + r.name + ", which its sender does not send")
	case id == TopicAlias && v.n == 0:
		d.fail(TopicAliasInvalid, "has the topic alias 0")
	case r.positive && v.n == 0:
		d.protocol("has the property " + r.name + " with the value 0")
	case r.flag && v.n > 1:
		d.protocol("has the property " + r.name + " with a value other than 0 and 1")
	}
	if r.kind != kindText && r.kind != kindPair {
		return
	}
	for _, s := range []string{v.s, v.t} {
		if problem := textProblem(s); problem != "" {
			d.malformed("the property " + r.name + " " + problem)
		}
	}
	if id == ResponseTopic {
		if problem := topicProblem(v.s); problem != "" {
			d.protocol("the property " + r.name + " " + problem)
		}
	}
}
