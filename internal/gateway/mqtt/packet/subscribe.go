// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import "iter"

// The bits of the Subscription Options.
const (
	optionQoS          = 3
	optionNoLocal      = 1 << 2
	optionRetainedAs   = 1 << 3
	shiftRetainOption  = 4
	optionRetain       = 3 << shiftRetainOption
	optionReserved     = 3 << 6
	optionReservedV311 = 0xff &^ optionQoS
)

// Options are the Subscription Options of a Topic Filter. Those of 3.1.1 have a QoS alone.
type Options uint8

// NewOptions returns the options of a subscription for messages of qos at most.
func NewOptions(qos QoS) Options { return Options(qos) & optionQoS }

// QoS returns the highest QoS in which the client takes messages.
func (o Options) QoS() QoS { return QoS(o & optionQoS) }

// problem says what is wrong with the options of filter in version v, with the code for it.
func (o Options) problem(filter string, v Version) (ReasonCode, string) {
	switch {
	case v == V5 && o&optionReserved != 0, v == V311 && o&optionReservedV311 != 0:
		return MalformedPacket, "a reserved subscription option is set"
	case o.QoS() > ExactlyOnce && v == V311:
		return MalformedPacket, "the QoS of a subscription is 3"
	case o.QoS() > ExactlyOnce:
		return ProtocolError, "the QoS of a subscription is 3"
	case o&optionRetain == optionRetain:
		return ProtocolError, "the retain handling of a subscription is 3"
	case o&optionNoLocal != 0 && v == V5 && Shared(filter):
		return ProtocolError, "a shared subscription has the no local option"
	default:
		return 0, ""
	}
}

// Filters are the Topic Filters of a SUBSCRIBE, with the options of each, or of an
// UNSUBSCRIBE, whose options are 0. They are kept as the packet encodes them, so that they
// take no more memory than its bytes did.
type Filters struct {
	enc string
	n   int
	// options says that each filter has its options behind it.
	options bool
	// bad says that a filter was added that is too long for any packet.
	bad bool
}

// Subscriptions returns the filters of a SUBSCRIBE, to which Add adds.
func Subscriptions() Filters { return Filters{options: true} }

// Add adds a filter behind those that f has. o is left out of those of an UNSUBSCRIBE.
// Whether the filter is one is for Append of the packet to say.
func (f *Filters) Add(filter string, o Options) {
	if len(filter) > maxText {
		f.bad = true
		return
	}
	b := appendText([]byte(f.enc), filter)
	if f.options {
		b = append(b, byte(o))
	}
	f.enc, f.n = string(b), f.n+1
}

// Len returns the number of filters.
func (f *Filters) Len() int { return f.n }

// All returns the filters and their options in their order.
func (f *Filters) All() iter.Seq2[string, Options] {
	return func(yield func(string, Options) bool) {
		for d := (decoder{s: f.enc}); d.s != ""; {
			if filter, o := d.filter(f.options); !yield(filter, o) {
				return
			}
		}
	}
}

// filter takes the next filter off d, whose text is not checked, with its options where the
// packet has some.
func (d *decoder) filter(options bool) (string, Options) {
	filter := d.binary("a topic filter")
	if options {
		return filter, Options(d.byte("the subscription options"))
	}
	return filter, 0
}

// filters reads what d has left as filters: at least one (MQTT-3.8.3-2, MQTT-3.10.3-2, in
// 3.1.1 MQTT-3.8.3-3).
func (d *decoder) filters(options bool, v Version) Filters {
	f := Filters{enc: d.s, options: options}
	if d.err == nil && d.s == "" {
		d.protocol("has no topic filter")
	}
	for d.err == nil && d.s != "" {
		filter, o := d.filter(options)
		if d.err != nil {
			break
		}
		f.n++
		if problem := textProblem(filter); problem != "" {
			d.malformed("a topic filter " + problem)
		} else if code, problem := o.problem(filter, v); problem != "" {
			d.fail(code, problem)
		} else if problem := filterProblem(filter, v); problem != "" {
			d.protocol("a topic filter " + problem)
		}
	}
	if d.err != nil {
		return Filters{}
	}
	return f
}

// filters appends f, whose filters are those of a SUBSCRIBE if options is set.
func (e *encoder) filters(f Filters, options bool) {
	d := decoder{t: e.t, s: f.enc}
	switch {
	case f.bad:
		e.fail(&Error{Code: PacketTooLarge, Type: e.t, Problem: "a topic filter has more than 65535 bytes"})
	case f.options != options:
		e.protocol("has the topic filters of another packet")
	default:
		if d.filters(options, e.v); d.err != nil {
			e.fail(d.err)
		}
	}
	e.b = append(e.b, f.enc...)
}

// Subscribe asks for the messages of some topics.
type Subscribe struct {
	ID         uint16
	Properties Properties
	Filters    Filters
}

// Type implements Packet.
func (*Subscribe) Type() Type { return TypeSubscribe }

// subscribe reads a SUBSCRIBE.
func (d *decoder) subscribe(v Version) *Subscribe {
	s := &Subscribe{ID: d.id()}
	if v == V5 {
		s.Properties = d.properties(in(TypeSubscribe), Client)
	}
	s.Filters = d.filters(true, v)
	return s
}

// Append implements Packet.
func (s *Subscribe) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypeSubscribe, v)
	e.id(s.ID)
	e.properties(s.Properties, in(TypeSubscribe), Client)
	e.filters(s.Filters, true)
	return e.seal(0, nil)
}

// Suback answers a SUBSCRIBE with a code for each of its filters, in their order. Those of
// 3.1.1 are Success, GrantedQoS1, GrantedQoS2 and UnspecifiedError.
type Suback struct {
	ID         uint16
	Properties Properties
	Codes      []ReasonCode
}

// Type implements Packet.
func (*Suback) Type() Type { return TypeSuback }

// codes reads what d has left as the codes of a SUBACK or an UNSUBACK, one at least.
func (d *decoder) codes(v Version) []ReasonCode {
	codes := make([]ReasonCode, len(d.s))
	for i := range codes {
		codes[i] = ReasonCode(d.s[i])
	}
	d.s = ""
	if problem := codesProblem(d.t, codes, v); problem != "" {
		d.protocol(problem)
	}
	return codes
}

// codesProblem says what is wrong with the codes of a packet of type t, "" for nothing.
func codesProblem(t Type, codes []ReasonCode, v Version) string {
	if len(codes) == 0 {
		return "has no reason code"
	}
	for _, c := range codes {
		if !c.Allowed(t, Server) || v == V311 && c > GrantedQoS2 && c != UnspecifiedError {
			return "has a reason code of other packets"
		}
	}
	return ""
}

// codes appends the codes of a SUBACK or an UNSUBACK.
func (e *encoder) codes(codes []ReasonCode) {
	if problem := codesProblem(e.t, codes, e.v); problem != "" {
		e.protocol(problem)
	}
	for _, c := range codes {
		e.byte(byte(c))
	}
}

// suback reads a SUBACK.
func (d *decoder) suback(v Version) *Suback {
	s := &Suback{ID: d.id()}
	if v == V5 {
		s.Properties = d.properties(in(TypeSuback), Server)
	}
	s.Codes = d.codes(v)
	return s
}

// Append implements Packet.
func (s *Suback) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypeSuback, v)
	e.id(s.ID)
	e.properties(s.Properties, in(TypeSuback), Server)
	e.codes(s.Codes)
	return e.seal(0, nil)
}

// Unsubscribe ends the subscriptions of some filters.
type Unsubscribe struct {
	ID         uint16
	Properties Properties
	Filters    Filters
}

// Type implements Packet.
func (*Unsubscribe) Type() Type { return TypeUnsubscribe }

// unsubscribe reads an UNSUBSCRIBE.
func (d *decoder) unsubscribe(v Version) *Unsubscribe {
	u := &Unsubscribe{ID: d.id()}
	if v == V5 {
		u.Properties = d.properties(in(TypeUnsubscribe), Client)
	}
	u.Filters = d.filters(false, v)
	return u
}

// Append implements Packet.
func (u *Unsubscribe) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypeUnsubscribe, v)
	e.id(u.ID)
	e.properties(u.Properties, in(TypeUnsubscribe), Client)
	e.filters(u.Filters, false)
	return e.seal(0, nil)
}

// Unsuback answers an UNSUBSCRIBE, in 5.0 with a code for each of its filters, in their
// order.
type Unsuback struct {
	ID         uint16
	Properties Properties
	Codes      []ReasonCode
}

// Type implements Packet.
func (*Unsuback) Type() Type { return TypeUnsuback }

// unsuback reads an UNSUBACK.
func (d *decoder) unsuback(v Version) *Unsuback {
	u := &Unsuback{ID: d.id()}
	if v == V5 {
		u.Properties = d.properties(in(TypeUnsuback), Server)
		u.Codes = d.codes(v)
	}
	return u
}

// Append implements Packet.
func (u *Unsuback) Append(b []byte, v Version) ([]byte, error) {
	e := encode(b, TypeUnsuback, v)
	e.id(u.ID)
	if v == V5 {
		e.properties(u.Properties, in(TypeUnsuback), Server)
		e.codes(u.Codes)
	}
	return e.seal(0, nil)
}
