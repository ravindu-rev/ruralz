// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"
)

// typeOf returns the type that the tables of the standard call name.
func typeOf(t *testing.T, name string) Type {
	t.Helper()
	for typ := TypeConnect; typ <= TypeAuth; typ++ {
		if typ.String() == name {
			return typ
		}
	}
	t.Fatalf("there is no packet %q", name)
	return 0
}

// where reads the column of a table that names packets, separated by spaces. A packet has a
// slash and "client" or "server" behind it when only that end sends it with the thing that the
// row is about. The Will Message of a CONNECT is "Will".
func where(t *testing.T, column string) map[Type]Side {
	t.Helper()
	places := make(map[Type]Side)
	for name := range strings.FieldsSeq(column) {
		name, side, one := strings.Cut(name, "/")
		by := both
		switch {
		case one && side == Client.String():
			by = Client
		case one && side == Server.String():
			by = Server
		case one:
			t.Fatalf("there is no side %q", side)
		}
		if name == "Will" {
			places[willPlace] = by
		} else {
			typ := typeOf(t, name)
			places[typ] = by & typ.senders(V5)
		}
	}
	return places
}

// willPlace stands for the Will Message of a CONNECT among the types of packets.
const willPlace Type = 0

// TestReasonCodes checks every value of a reason code in every packet against table 2-6 of the
// standard: its name, who may send it (MQTT-3.2.2-8, MQTT-3.4.2-1, MQTT-3.5.2-1, MQTT-3.6.2-1,
// MQTT-3.7.2-1, MQTT-3.9.3-2, MQTT-3.11.3-2, MQTT-3.14.2-1, MQTT-3.15.2-1), and that a Reader and
// Append agree. Which end sends one is from the table of each packet. That of DISCONNECT does not
// have 0x8C, which table 2-6 gives it.
func TestReasonCodes(t *testing.T) {
	rows := []struct {
		code    ReasonCode
		name    string
		packets string
	}{
		{0x00, "Success", "CONNACK PUBACK PUBREC PUBREL PUBCOMP SUBACK UNSUBACK DISCONNECT AUTH/server"},
		{0x01, "Granted QoS 1", "SUBACK"},
		{0x02, "Granted QoS 2", "SUBACK"},
		{0x04, "Disconnect with Will Message", "DISCONNECT/client"},
		{0x10, "No matching subscribers", "PUBACK/server PUBREC/server"},
		{0x11, "No subscription existed", "UNSUBACK"},
		{0x18, "Continue authentication", "AUTH"},
		{0x19, "Re-authenticate", "AUTH/client"},
		{0x80, "Unspecified error", "CONNACK PUBACK PUBREC SUBACK UNSUBACK DISCONNECT"},
		{0x81, "Malformed Packet", "CONNACK DISCONNECT"},
		{0x82, "Protocol Error", "CONNACK DISCONNECT"},
		{0x83, "Implementation specific error", "CONNACK PUBACK PUBREC SUBACK UNSUBACK DISCONNECT"},
		{0x84, "Unsupported Protocol Version", "CONNACK"},
		{0x85, "Client Identifier not valid", "CONNACK"},
		{0x86, "Bad User Name or Password", "CONNACK"},
		{0x87, "Not authorized", "CONNACK PUBACK PUBREC SUBACK UNSUBACK DISCONNECT/server"},
		{0x88, "Server unavailable", "CONNACK"},
		{0x89, "Server busy", "CONNACK DISCONNECT/server"},
		{0x8A, "Banned", "CONNACK"},
		{0x8B, "Server shutting down", "DISCONNECT/server"},
		{0x8C, "Bad authentication method", "CONNACK"},
		{0x8D, "Keep Alive timeout", "DISCONNECT/server"},
		{0x8E, "Session taken over", "DISCONNECT/server"},
		{0x8F, "Topic Filter invalid", "SUBACK UNSUBACK DISCONNECT/server"},
		{0x90, "Topic Name invalid", "CONNACK PUBACK PUBREC DISCONNECT"},
		{0x91, "Packet Identifier in use", "PUBACK PUBREC SUBACK UNSUBACK"},
		{0x92, "Packet Identifier not found", "PUBREL PUBCOMP"},
		{0x93, "Receive Maximum exceeded", "DISCONNECT"},
		{0x94, "Topic Alias invalid", "DISCONNECT"},
		{0x95, "Packet too large", "CONNACK DISCONNECT"},
		{0x96, "Message rate too high", "DISCONNECT"},
		{0x97, "Quota exceeded", "CONNACK PUBACK PUBREC SUBACK DISCONNECT"},
		{0x98, "Administrative action", "DISCONNECT"},
		{0x99, "Payload format invalid", "CONNACK PUBACK PUBREC DISCONNECT"},
		{0x9A, "Retain not supported", "CONNACK DISCONNECT/server"},
		{0x9B, "QoS not supported", "CONNACK DISCONNECT/server"},
		{0x9C, "Use another server", "CONNACK DISCONNECT/server"},
		{0x9D, "Server moved", "CONNACK DISCONNECT/server"},
		{0x9E, "Shared Subscriptions not supported", "SUBACK DISCONNECT/server"},
		{0x9F, "Connection rate exceeded", "CONNACK DISCONNECT/server"},
		{0xA0, "Maximum connect time", "DISCONNECT/server"},
		{0xA1, "Subscription Identifiers not supported", "SUBACK DISCONNECT/server"},
		{0xA2, "Wildcard Subscriptions not supported", "SUBACK DISCONNECT/server"},
	}
	method := text(AuthenticationMethod, "M")
	packets := map[Type]struct {
		// before and after are the bytes around the reason code.
		first         byte
		before, after string
		of            func(c ReasonCode) Packet
	}{
		TypeConnack:    {0x20, "00", "00", func(c ReasonCode) Packet { return &Connack{Code: c} }},
		TypePuback:     {0x40, "0001", "", func(c ReasonCode) Packet { return &Ack{Of: TypePuback, ID: 1, Code: c} }},
		TypePubrec:     {0x50, "0001", "", func(c ReasonCode) Packet { return &Ack{Of: TypePubrec, ID: 1, Code: c} }},
		TypePubrel:     {0x62, "0001", "", func(c ReasonCode) Packet { return &Ack{Of: TypePubrel, ID: 1, Code: c} }},
		TypePubcomp:    {0x70, "0001", "", func(c ReasonCode) Packet { return &Ack{Of: TypePubcomp, ID: 1, Code: c} }},
		TypeSuback:     {0x90, "0001 00", "", func(c ReasonCode) Packet { return &Suback{ID: 1, Codes: []ReasonCode{c}} }},
		TypeUnsuback:   {0xb0, "0001 00", "", func(c ReasonCode) Packet { return &Unsuback{ID: 1, Codes: []ReasonCode{c}} }},
		TypeDisconnect: {0xe0, "", "", func(c ReasonCode) Packet { return &Disconnect{Code: c} }},
		TypeAuth:       {0xf0, "", "04 15 0001 4d", func(c ReasonCode) Packet { return &Auth{Code: c, Properties: method} }},
	}
	names := make(map[ReasonCode]string)
	senders := make(map[ReasonCode]map[Type]Side)
	for _, row := range rows {
		names[row.code], senders[row.code] = row.name, where(t, row.packets)
	}
	for c := range 1 << 8 {
		code := ReasonCode(c & 0xff)
		name := "unknown reason"
		if n, ok := names[code]; ok {
			name = n
		}
		if got := code.String(); got != name {
			t.Errorf("%#02x is %q, want %q", c, got, name)
		}
		if got := code.Failed(); got != (c >= 0x80) {
			t.Errorf("%#02x is a failure: %v", c, got)
		}
		for typ := TypeConnect; typ <= TypeAuth; typ++ {
			by := senders[code][typ]
			p, has := packets[typ]
			for _, side := range []Side{Client, Server} {
				want := by&side != 0
				if got := code.Allowed(typ, side); got != want {
					t.Errorf("a %s of a %s may have %#02x: %v, want %v", typ, side, c, got, want)
				}
				if !has || typ.senders(V5)&side == 0 {
					continue
				}
				b := sized(p.first, raw(t, p.before), []byte{byte(code)}, raw(t, p.after))
				got, err := readOne(b, V5, side, roomy())
				if !want {
					wantCode(t, err, ProtocolError)
				} else if err != nil {
					t.Errorf("a %s of a %s with %#02x: %v", typ, side, c, err)
				} else if again, err := got.Append(nil, V5); err != nil || !bytes.HasPrefix(b, again[:1]) {
					t.Errorf("a %s with %#02x that was read cannot be written: %v", typ, c, err)
				}
			}
			if !has {
				continue
			}
			if _, err := p.of(code).Append(nil, V5); (err == nil) != (by != 0) {
				t.Errorf("Append of a %s with %#02x: %v, want it to be valid: %v", typ, c, err, by != 0)
			}
		}
	}
}

// TestReturnCodes finds the return code of 3.1.1 for each reason with which a CONNACK of 5.0
// refuses a connection, or that there is none (MQTT-3.2.2-6 of 3.1.1).
func TestReturnCodes(t *testing.T) {
	want := map[ReasonCode]ReasonCode{
		Success:                    0,
		UnsupportedProtocolVersion: 1,
		ClientIdentifierNotValid:   2,
		ServerUnavailable:          3,
		ServerBusy:                 3,
		QuotaExceeded:              3,
		UseAnotherServer:           3,
		ServerMoved:                3,
		ConnectionRateExceeded:     3,
		BadUserNameOrPassword:      4,
		NotAuthorized:              5,
		Banned:                     5,
		BadAuthenticationMethod:    5,
	}
	for c := range 1 << 8 {
		code := ReasonCode(c & 0xff)
		got, ok := code.ReturnCode()
		if w, has := want[code]; ok != has || got != w {
			t.Errorf("the return code of %#02x %v is %d, %v, want %d, %v", c, code, got, ok, w, has)
		}
		if ok && !code.Allowed(TypeConnack, Server) {
			t.Errorf("%#02x is no reason of a CONNACK and has a return code", c)
		}
		if _, err := (&Connack{Code: got}).Append(nil, V311); ok && err != nil {
			t.Errorf("a CONNACK of 3.1.1 with %d: %v", got, err)
		}
	}
}

// propertyRow is a row of table 2-4 of the standard.
type propertyRow struct {
	id     PropertyID
	name   string
	kind   string
	places string
}

// propertyTable returns table 2-4. Which end sends a property is from the section of the packet:
// a Subscription Identifier in a PUBLISH (MQTT-3.3.4-6) and a Server Reference are the server's,
// and a Session Expiry Interval in a DISCONNECT the client's (MQTT-3.14.2-2).
func propertyTable() []propertyRow {
	return []propertyRow{
		{0x01, "Payload Format Indicator", "Byte", "PUBLISH Will"},
		{0x02, "Message Expiry Interval", "Four Byte Integer", "PUBLISH Will"},
		{0x03, "Content Type", "UTF-8 Encoded String", "PUBLISH Will"},
		{0x08, "Response Topic", "UTF-8 Encoded String", "PUBLISH Will"},
		{0x09, "Correlation Data", "Binary Data", "PUBLISH Will"},
		{0x0B, "Subscription Identifier", "Variable Byte Integer", "PUBLISH/server SUBSCRIBE"},
		{0x11, "Session Expiry Interval", "Four Byte Integer", "CONNECT CONNACK DISCONNECT/client"},
		{0x12, "Assigned Client Identifier", "UTF-8 Encoded String", "CONNACK"},
		{0x13, "Server Keep Alive", "Two Byte Integer", "CONNACK"},
		{0x15, "Authentication Method", "UTF-8 Encoded String", "CONNECT CONNACK AUTH"},
		{0x16, "Authentication Data", "Binary Data", "CONNECT CONNACK AUTH"},
		{0x17, "Request Problem Information", "Byte", "CONNECT"},
		{0x18, "Will Delay Interval", "Four Byte Integer", "Will"},
		{0x19, "Request Response Information", "Byte", "CONNECT"},
		{0x1A, "Response Information", "UTF-8 Encoded String", "CONNACK"},
		{0x1C, "Server Reference", "UTF-8 Encoded String", "CONNACK DISCONNECT/server"},
		{0x1F, "Reason String", "UTF-8 Encoded String", "CONNACK PUBACK PUBREC PUBREL PUBCOMP SUBACK UNSUBACK DISCONNECT AUTH"},
		{0x21, "Receive Maximum", "Two Byte Integer", "CONNECT CONNACK"},
		{0x22, "Topic Alias Maximum", "Two Byte Integer", "CONNECT CONNACK"},
		{0x23, "Topic Alias", "Two Byte Integer", "PUBLISH"},
		{0x24, "Maximum QoS", "Byte", "CONNACK"},
		{0x25, "Retain Available", "Byte", "CONNACK"},
		{0x26, "User Property", "UTF-8 String Pair", "CONNECT CONNACK PUBLISH Will PUBACK PUBREC PUBREL PUBCOMP SUBSCRIBE SUBACK UNSUBSCRIBE UNSUBACK DISCONNECT AUTH"},
		{0x27, "Maximum Packet Size", "Four Byte Integer", "CONNECT CONNACK"},
		{0x28, "Wildcard Subscription Available", "Byte", "CONNACK"},
		{0x29, "Subscription Identifier Available", "Byte", "CONNACK"},
		{0x2A, "Shared Subscription Available", "Byte", "CONNACK"},
	}
}

// encoded returns the property of the row with a value that it may have everywhere, and the
// same one as Properties.
func (row propertyRow) encoded(t *testing.T) ([]byte, Properties) {
	t.Helper()
	id := byte(row.id)
	switch row.kind {
	case "Byte":
		return []byte{id, 1}, number(row.id, 1)
	case "Two Byte Integer":
		return []byte{id, 0, 1}, number(row.id, 1)
	case "Four Byte Integer":
		return []byte{id, 0, 0, 0, 1}, number(row.id, 1)
	case "Variable Byte Integer":
		return []byte{id, 1}, number(row.id, 1)
	case "UTF-8 Encoded String", "Binary Data":
		return []byte{id, 0, 1, 'x'}, text(row.id, "x")
	case "UTF-8 String Pair":
		return []byte{id, 0, 1, 'x', 0, 1, 'y'}, with(func(p *Properties) { p.AddUser("x", "y") })
	default:
		t.Fatalf("there is no kind %q", row.kind)
		return nil, Properties{}
	}
}

// packetWith returns a packet of type typ that side sends, or a CONNECT with a will for
// willPlace, whose list of properties is list: its bytes, and a function that makes the same
// packet with other properties. What the packet has to have beside them is there.
func packetWith(t *testing.T, typ Type, side Side, list []byte) ([]byte, func(p Properties) Packet) {
	t.Helper()
	plain := func(l []byte) []byte { return append(appendVarint(nil, len(l)), l...) }
	method := []byte{byte(AuthenticationMethod), 0, 1, 'M'}
	if bytes.HasPrefix(list, method[:1]) {
		method = nil
	}
	id, a := []byte{0, 1}, field("a")
	switch typ {
	case willPlace:
		return sized(0x10, raw(t, "0004", `"MQTT`, "05 06 0000 00"), a, plain(list), field("t"), field("")),
			func(p Properties) Packet {
				return &Connect{Version: V5, CleanStart: true, ClientID: "a", Will: &Will{Topic: "t", Properties: p}}
			}
	case TypeConnect:
		if !bytes.HasPrefix(list, []byte{byte(AuthenticationData)}) {
			method = nil
		}
		return sized(0x10, raw(t, "0004", `"MQTT`, "05 02 0000"), plain(append(method, list...)), a),
			func(p Properties) Packet {
				return &Connect{Version: V5, CleanStart: true, ClientID: "a", Properties: p}
			}
	case TypeConnack:
		return sized(0x20, []byte{0, 0}, plain(list)), func(p Properties) Packet { return &Connack{Properties: p} }
	case TypePublish:
		return sized(0x30, a, plain(list)), func(p Properties) Packet { return &Publish{Topic: "a", Properties: p} }
	case TypePuback, TypePubrec, TypePubrel, TypePubcomp:
		return sized(byte(typ)<<4|typ.flags(), id, []byte{0}, plain(list)),
			func(p Properties) Packet { return &Ack{Of: typ, ID: 1, Properties: p} }
	case TypeSubscribe:
		return sized(0x82, id, plain(list), a, []byte{0}),
			func(p Properties) Packet { return &Subscribe{ID: 1, Properties: p, Filters: subscriptions(0, "a")} }
	case TypeSuback:
		return sized(0x90, id, plain(list), []byte{0}),
			func(p Properties) Packet { return &Suback{ID: 1, Properties: p, Codes: []ReasonCode{0}} }
	case TypeUnsubscribe:
		return sized(0xa2, id, plain(list), a),
			func(p Properties) Packet { return &Unsubscribe{ID: 1, Properties: p, Filters: unsubscriptions("a")} }
	case TypeUnsuback:
		return sized(0xb0, id, plain(list), []byte{0}),
			func(p Properties) Packet { return &Unsuback{ID: 1, Properties: p, Codes: []ReasonCode{0}} }
	case TypeDisconnect:
		return sized(0xe0, []byte{0}, plain(list)), func(p Properties) Packet { return &Disconnect{Properties: p} }
	case TypeAuth:
		return sized(0xf0, []byte{byte(ContinueAuthentication)}, plain(append(method, list...))),
			func(p Properties) Packet { return &Auth{Code: ContinueAuthentication, Properties: p} }
	default:
		t.Fatalf("a %s of a %s has no properties", typ, side)
		return nil, nil
	}
}

// places returns every place where a packet of 5.0 has properties, and the ends that send it.
func places() map[Type]Side {
	all := map[Type]Side{willPlace: Client}
	for typ := TypeConnect; typ <= TypeAuth; typ++ {
		if typ != TypePingreq && typ != TypePingresp {
			all[typ] = typ.senders(V5)
		}
	}
	return all
}

// readWith reads the packet of packetWith.
func readWith(t *testing.T, typ Type, side Side, list []byte) (Packet, error) {
	t.Helper()
	b, _ := packetWith(t, typ, side, list)
	v := V5
	if typ == willPlace || typ == TypeConnect {
		v = 0
	}
	return readOne(b, v, side, roomy())
}

// propertiesOf returns the properties of a packet, or those of its will for willPlace.
func propertiesOf(t *testing.T, typ Type, p Packet) Properties {
	t.Helper()
	switch p := p.(type) {
	case *Connect:
		if typ == willPlace {
			return p.Will.Properties
		}
		return p.Properties
	case *Connack:
		return p.Properties
	case *Publish:
		return p.Properties
	case *Ack:
		return p.Properties
	case *Subscribe:
		return p.Properties
	case *Suback:
		return p.Properties
	case *Unsubscribe:
		return p.Properties
	case *Unsuback:
		return p.Properties
	case *Disconnect:
		return p.Properties
	case *Auth:
		return p.Properties
	default:
		t.Fatalf("a %T has no properties", p)
		return Properties{}
	}
}

// TestPropertyPlaces puts every identifier that a property could have into every packet, from
// each of its ends, and checks against table 2-4 which ones are taken. A property of other
// packets, or one that there is none of, makes a packet malformed (section 2.2.2.2), and one
// that the other end sends is a protocol error.
func TestPropertyPlaces(t *testing.T) {
	rows := make(map[PropertyID]propertyRow)
	for _, row := range propertyTable() {
		rows[row.id] = row
		if got := row.id.String(); got != row.name {
			t.Errorf("the property %#02x is %q, want %q", uint8(row.id), got, row.name)
		}
	}
	for typ, sides := range places() {
		for id := range PropertyID(0x80) {
			row, known := rows[id]
			if !known {
				if got := id.String(); got != "unknown property" {
					t.Errorf("the property %#02x is %q", uint8(id), got)
				}
				_, err := readWith(t, typ, sides&-sides, []byte{byte(id), 0, 0, 0, 0})
				wantCode(t, err, MalformedPacket)
				continue
			}
			by, has := where(t, row.places)[typ]
			b, p := row.encoded(t)
			for _, side := range []Side{Client, Server} {
				if sides&side == 0 {
					continue
				}
				got, err := readWith(t, typ, side, b)
				switch {
				case !has:
					wantCode(t, err, MalformedPacket)
				case by&side == 0:
					wantCode(t, err, ProtocolError)
				case err != nil:
					t.Errorf("a %s of a %s with a %s: %v", typ, side, row.name, err)
				default:
					list := propertiesOf(t, typ, got)
					if !list.Has(id) || !strings.HasSuffix(list.enc, string(b)) {
						t.Errorf("a %s has the properties %x, want %x", typ, list.enc, b)
					}
				}
			}
			_, build := packetWith(t, typ, sides, b)
			if id == AuthenticationData || typ == TypeAuth && id != AuthenticationMethod {
				// Neither is anything without a method.
				more := text(AuthenticationMethod, "M")
				more.enc, more.set = more.enc+p.enc, more.set|p.set
				if !has {
					more = p
				}
				p = more
			}
			if _, err := build(p).Append(nil, V5); (err == nil) != has {
				t.Errorf("Append of a %s with a %s: %v, want it to be valid: %v", typ, row.name, err, has)
			}
			if _, err := build(p).Append(nil, V311); (err == nil) != (typ != TypeAuth && (typ != willPlace && typ != TypeConnect || has)) {
				t.Errorf("Append of a %s of 3.1.1 with a %s: %v", typ, row.name, err)
			}
		}
		// An identifier of two bytes is none of the properties.
		_, err := readWith(t, typ, sides&-sides, []byte{0x81, 0x01, 0})
		wantCode(t, err, MalformedPacket)
	}
}

// TestPropertyTwice: a packet has a property once at most, but for User Properties and the
// Subscription Identifiers of a PUBLISH, which keep their order (MQTT-3.1.3-10, MQTT-3.3.2-18).
func TestPropertyTwice(t *testing.T) {
	for _, row := range propertyTable() {
		b, _ := row.encoded(t)
		for typ, by := range where(t, row.places) {
			side := by & places()[typ]
			side &= -side
			got, err := readWith(t, typ, side, slices.Concat(b, b))
			if row.id != UserProperty && (row.id != SubscriptionIdentifier || typ != TypePublish) {
				wantCode(t, err, ProtocolError)
				continue
			}
			if err != nil {
				t.Errorf("a %s with two of %s: %v", typ, row.name, err)
				continue
			}
			list := propertiesOf(t, typ, got)
			n := 0
			for range list.User() {
				n++
			}
			for range list.SubscriptionIdentifiers() {
				n++
			}
			if n != 2 {
				t.Errorf("a %s has %d of %s, want 2", typ, n, row.name)
			}
		}
	}
}

// TestPropertyValues: a value that is cut short is none of its data type, so the packet is
// malformed. One that the property does not have is a protocol error, and a topic alias of 0 has
// a reason of its own (MQTT-3.3.2-8).
func TestPropertyValues(t *testing.T) {
	flags, positive := 0, 0
	for _, row := range propertyTable() {
		b, _ := row.encoded(t)
		for typ, by := range where(t, row.places) {
			side := by & places()[typ]
			side &= -side
			for n := 1; n < len(b); n++ {
				_, err := readWith(t, typ, side, b[:n])
				wantCode(t, err, MalformedPacket)
			}
			if row.kind == "Byte" {
				flags++
				for value, valid := range map[byte]bool{0: true, 1: true, 2: false, 0xff: false} {
					_, err := readWith(t, typ, side, []byte{byte(row.id), value})
					if valid && err != nil {
						t.Errorf("a %s with a %s of %d: %v", typ, row.name, value, err)
					} else if !valid {
						wantCode(t, err, ProtocolError)
					}
				}
			}
			if !strings.HasSuffix(row.kind, "Integer") {
				continue
			}
			zero := append([]byte{b[0]}, make([]byte, len(b)-1)...)
			_, err := readWith(t, typ, side, zero)
			switch row.id {
			case SubscriptionIdentifier, ReceiveMaximum, MaximumPacketSize:
				positive++
				wantCode(t, err, ProtocolError)
			case TopicAlias:
				positive++
				wantCode(t, err, TopicAliasInvalid)
			default:
				if err != nil {
					t.Errorf("a %s with a %s of 0: %v", typ, row.name, err)
				}
			}
		}
	}
	// The table has nine places for the eight properties that are 0 or 1, and seven for the
	// four that are not 0.
	if flags != 9 || positive != 7 {
		t.Errorf("%d places of flags and %d of positive numbers were tried", flags, positive)
	}
}

// TestProperties reads the values of properties back.
func TestProperties(t *testing.T) {
	list := with(func(p *Properties) {
		p.SetNumber(PayloadFormatIndicator, 1)
		p.SetNumber(TopicAlias, 0xfffe)
		p.SetNumber(MessageExpiryInterval, 0xfffffffe)
		p.AddUser("b", "1")
		p.SetNumber(SubscriptionIdentifier, 3)
		p.SetText(ContentType, "é")
		p.AddUser("a", "")
		p.SetText(CorrelationData, "\x00\xff")
		p.SetNumber(SubscriptionIdentifier, maxVarint)
		p.AddUser("b", "2")
	})
	for id, want := range map[PropertyID]uint32{PayloadFormatIndicator: 1, TopicAlias: 0xfffe, MessageExpiryInterval: 0xfffffffe, SubscriptionIdentifier: 3} {
		if n, ok := list.Number(id); !ok || n != want {
			t.Errorf("%s is %d, %v, want %d", id, n, ok, want)
		}
		if s, ok := list.Text(id); ok || s != "" {
			t.Errorf("%s is the text %q", id, s)
		}
	}
	for id, want := range map[PropertyID]string{ContentType: "é", CorrelationData: "\x00\xff"} {
		if s, ok := list.Text(id); !ok || s != want {
			t.Errorf("%s is %q, %v, want %q", id, s, ok, want)
		}
		if n, ok := list.Number(id); ok || n != 0 {
			t.Errorf("%s is the number %d", id, n)
		}
	}
	if _, ok := list.Text(UserProperty); ok {
		t.Error("a user property is one text")
	}
	for _, id := range []PropertyID{ResponseTopic, ReasonString, 0, 0x7f, 0xff} {
		_, isNumber := list.Number(id)
		_, isText := list.Text(id)
		if list.Has(id) || isNumber || isText {
			t.Errorf("there is a property %s %#x", id, uint8(id))
		}
	}
	var user []string
	for name, value := range list.User() {
		user = append(user, name+"="+value)
	}
	if want := []string{"b=1", "a=", "b=2"}; !slices.Equal(user, want) {
		t.Errorf("MQTT-3.3.2-18: the user properties are %q, want %q", user, want)
	}
	if ids := slices.Collect(list.SubscriptionIdentifiers()); !slices.Equal(ids, []uint32{3, maxVarint}) {
		t.Errorf("the subscription identifiers are %d", ids)
	}
	// Whoever has seen enough stops.
	for range list.User() {
		break
	}
	for range list.SubscriptionIdentifiers() {
		break
	}
	if list == (Properties{}) || list != with(func(p *Properties) { *p = list }) {
		t.Error("equal properties are not equal")
	}
	// Each has a byte for its identifier, and its value.
	if got, want := list.Size(), 2+3+5+(1+2+1+2+1)+2+(1+2+2)+(1+2+1+2)+(1+2+2)+5+(1+2+1+2+1); got != want {
		t.Errorf("the properties have %d bytes, want %d", got, want)
	}
}

// TestPropertyLength: the length that a packet says its properties have is that of all of them,
// and a packet without any says 0 (MQTT-2.2.2-1).
func TestPropertyLength(t *testing.T) {
	for typ, sides := range places() {
		side := sides & -sides
		_, build := packetWith(t, typ, side, nil)
		for _, n := range []int{0, 1, 23, 24, 200} {
			var p Properties
			if typ == TypeAuth {
				p.SetText(AuthenticationMethod, "M")
			}
			for range n {
				p.AddUser("n", "")
			}
			b, err := build(p).Append(nil, V5)
			if err != nil {
				t.Errorf("a %s with %d user properties: %v", typ, n, err)
				continue
			}
			list := binary.AppendUvarint(nil, uint64(len(p.enc)))
			if found := bytes.Contains(b, append(list, p.enc...)); !found && n > 0 {
				t.Errorf("a %s does not have its %d user properties behind their length %x", typ, n, list)
			}
			v := V5
			if typ == TypeConnect || typ == willPlace {
				v = 0
			}
			got, err := readOne(b, v, side, roomy())
			if err != nil {
				t.Errorf("a %s with %d user properties: %v", typ, n, err)
			} else if propertiesOf(t, typ, got) != p {
				t.Errorf("a %s with %d user properties reads back with others", typ, n)
			}
		}
	}
}
