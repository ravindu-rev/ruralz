// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// Tests for docs/architecture/07-multi-protocol.md "Embedded MQTT broker mode". A name such as
// MQTT-1.5.4-1 is a normative statement of MQTT 5.0, and one behind "3.1.1" one of that
// version.

const kib = 1 << 10

// roomy are limits that no packet of a test meets.
func roomy() Limits { return Limits{Packet: MaxSize, Head: MaxSize} }

// raw returns the bytes that parts say: each is a list of hex digits, where spaces mean
// nothing, or text behind a quotation mark.
func raw(t testing.TB, parts ...string) []byte {
	t.Helper()
	var b []byte
	for _, p := range parts {
		if s, ok := strings.CutPrefix(p, `"`); ok {
			b = append(b, s...)
			continue
		}
		h, err := hex.DecodeString(strings.ReplaceAll(p, " ", ""))
		if err != nil {
			t.Fatalf("%q: %v", p, err)
		}
		b = append(b, h...)
	}
	return b
}

// sized returns a packet whose first byte is first and whose other bytes are body, behind
// their number.
func sized(first byte, body ...[]byte) []byte {
	all := slices.Concat(body...)
	return append(appendVarint([]byte{first}, len(all)), all...)
}

// readOne reads the only packet of b, a PUBLISH with its payload.
func readOne(b []byte, v Version, from Side, l Limits) (Packet, error) {
	r := NewReader(bytes.NewReader(b), from, l)
	var p Packet
	var err error
	if from == Client && len(b) > 0 && Type(b[0]>>4) == TypeConnect && v == 0 {
		var c *Connect
		if c, err = r.Connect(); err == nil {
			p = c
		}
	} else {
		r.SetVersion(v)
		p, err = r.Next()
	}
	if err != nil {
		return nil, err
	}
	if m, ok := p.(*Publish); ok {
		m.Payload = make([]byte, r.Unread())
		if err := r.ReadPayload(m.Payload); err != nil {
			return nil, err
		}
	}
	if _, err := r.Next(); !errors.Is(err, io.EOF) {
		return nil, errors.New("something follows the packet")
	}
	return p, nil
}

// wantCode fails when err is not an *Error with the code c.
func wantCode(t *testing.T, err error, c ReasonCode) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != c {
		t.Errorf("the error is %v, want one with the reason %#x %v", err, uint8(c), c)
	}
}

// with returns the properties that set makes.
func with(set func(p *Properties)) Properties {
	var p Properties
	set(&p)
	return p
}

// number returns properties with the property id alone.
func number(id PropertyID, n uint32) Properties {
	return with(func(p *Properties) { p.SetNumber(id, n) })
}

// text returns properties with the property id alone.
func text(id PropertyID, s string) Properties {
	return with(func(p *Properties) { p.SetText(id, s) })
}

// subscriptions returns the filters of a SUBSCRIBE, each with the options o.
func subscriptions(o Options, filters ...string) Filters {
	f := Subscriptions()
	for _, s := range filters {
		f.Add(s, o)
	}
	return f
}

// unsubscriptions returns the filters of an UNSUBSCRIBE.
func unsubscriptions(filters ...string) Filters {
	var f Filters
	for _, s := range filters {
		f.Add(s, 0)
	}
	return f
}

// golden is a packet with the bytes that encode it.
type golden struct {
	name  string
	v     Version
	from  Side
	p     Packet
	bytes []string
}

// goldens returns each packet of each version. The bytes are written out from the figures of
// the standards.
func goldens() []golden {
	return []golden{
		{
			"CONNECT 3.1.1, the least of it", V311, Client,
			&Connect{Version: V311, CleanStart: true, ClientID: "a"},
			[]string{"10 0d 0004", `"MQTT`, "04 02 0000 0001", `"a`},
		},
		{
			"CONNECT 3.1.1, all of it", V311, Client,
			&Connect{
				Version: V311, KeepAlive: 10, ClientID: "dev", HasUserName: true, UserName: "u", HasPassword: true, Password: "\x00\xff",
				Will: &Will{QoS: AtLeastOnce, Retain: true, Topic: "w/t", Payload: []byte("gone")},
			},
			[]string{"10 21 0004", `"MQTT`, "04 ec 000a 0003", `"dev`, "0003", `"w/t`, "0004", `"gone`, "0001", `"u`, "0002 00ff"},
		},
		{
			"CONNECT 5.0, the least of it", V5, Client,
			&Connect{Version: V5, ClientID: ""},
			[]string{"10 0d 0004", `"MQTT`, "05 00 0000 00 0000"},
		},
		{
			"CONNECT 5.0, all of it", V5, Client,
			&Connect{
				Version: V5, CleanStart: true, KeepAlive: 65535, ClientID: "dev", HasUserName: true, HasPassword: true, Password: "p",
				Properties: with(func(p *Properties) {
					p.SetNumber(SessionExpiryInterval, 10)
					p.SetText(AuthenticationMethod, "M")
					p.SetText(AuthenticationData, "\x00")
					p.SetNumber(RequestProblemInformation, 0)
					p.SetNumber(RequestResponseInformation, 1)
					p.SetNumber(ReceiveMaximum, 20)
					p.SetNumber(TopicAliasMaximum, 0)
					p.AddUser("k", "v")
					p.SetNumber(MaximumPacketSize, 256)
				}),
				Will: &Will{
					QoS: ExactlyOnce, Topic: "t", Payload: []byte{}, Properties: with(func(p *Properties) {
						p.SetNumber(WillDelayInterval, 1)
						p.SetNumber(PayloadFormatIndicator, 1)
						p.SetNumber(MessageExpiryInterval, 2)
						p.SetText(ContentType, "c")
						p.SetText(ResponseTopic, "r")
						p.SetText(CorrelationData, "d")
						p.AddUser("", "")
					}),
				},
			},
			[]string{
				"10 5b 0004", `"MQTT`, "05 d6 ffff",
				"23 11 0000000a 15 0001", `"M`, "16 0001 00 17 00 19 01 21 0014 22 0000 26 0001", `"k`, "0001", `"v`, "27 00000100",
				"0003", `"dev`,
				"1d 18 00000001 01 01 02 00000002 03 0001", `"c`, "08 0001", `"r`, "09 0001", `"d`, "26 0000 0000",
				"0001", `"t`, "0000", "0000", "0001", `"p`,
			},
		},
		{"CONNACK 3.1.1", V311, Server, &Connack{SessionPresent: true}, []string{"20 02 01 00"}},
		{"CONNACK 3.1.1 that refuses", V311, Server, &Connack{Code: RefusedNotAuthorized}, []string{"20 02 00 05"}},
		{"CONNACK 5.0", V5, Server, &Connack{}, []string{"20 03 00 00 00"}},
		{
			"CONNACK 5.0, all of it", V5, Server,
			&Connack{Code: Success, Properties: with(func(p *Properties) {
				p.SetNumber(SessionExpiryInterval, 0)
				p.SetNumber(ReceiveMaximum, 16)
				p.SetNumber(MaximumQoS, 1)
				p.SetNumber(RetainAvailable, 0)
				p.SetNumber(MaximumPacketSize, 1<<20)
				p.SetText(AssignedClientIdentifier, "id")
				p.SetNumber(TopicAliasMaximum, 0)
				p.SetText(ReasonString, "ok")
				p.AddUser("a", "b")
				p.SetNumber(WildcardSubscriptionAvailable, 0)
				p.SetNumber(SubscriptionIdentifierAvailable, 0)
				p.SetNumber(SharedSubscriptionAvailable, 0)
				p.SetNumber(ServerKeepAlive, 60)
				p.SetText(ResponseInformation, "ri")
				p.SetText(ServerReference, "sr")
				p.SetText(AuthenticationMethod, "M")
				p.SetText(AuthenticationData, "\xff")
			})},
			[]string{
				"20 43 00 00 40 11 00000000 21 0010 24 01 25 00 27 00100000 12 0002", `"id`, "22 0000 1f 0002", `"ok`,
				"26 0001", `"a`, "0001", `"b`, "28 00 29 00 2a 00 13 003c 1a 0002", `"ri`, "1c 0002", `"sr`, "15 0001", `"M`, "16 0001 ff",
			},
		},
		{"PUBLISH QoS 0", V311, Client, &Publish{Topic: "a/b", Payload: []byte{}}, []string{"30 05 0003", `"a/b`}},
		{
			"PUBLISH QoS 1", V311, Client,
			&Publish{Dup: true, QoS: AtLeastOnce, Retain: true, Topic: "a/b", ID: 10, Payload: []byte("hi")},
			[]string{"3b 09 0003", `"a/b`, "000a", `"hi`},
		},
		{
			"PUBLISH QoS 2", V5, Server,
			&Publish{QoS: ExactlyOnce, Topic: "a/b", ID: 0xffff, Payload: []byte("x")},
			[]string{"34 09 0003", `"a/b`, "ffff 00", `"x`},
		},
		{
			"PUBLISH 5.0 with properties", V5, Client,
			&Publish{
				Topic: "a", Payload: []byte("x"), Properties: with(func(p *Properties) {
					p.SetNumber(PayloadFormatIndicator, 1)
					p.SetNumber(MessageExpiryInterval, 0xffffffff)
					p.SetNumber(TopicAlias, 3)
					p.SetText(ResponseTopic, "r")
					p.SetText(CorrelationData, "\x00\x01")
					p.AddUser("k", "1")
					p.AddUser("k", "2")
					p.SetText(ContentType, "")
				}),
			},
			[]string{
				"30 29 0001", `"a`, "24 01 01 02 ffffffff 23 0003 08 0001", `"r`, "09 0002 0001",
				"26 0001", `"k`, "0001", `"1`, "26 0001", `"k`, "0001", `"2`, "03 0000", `"x`,
			},
		},
		{
			"PUBLISH 5.0 with a topic alias alone", V5, Client,
			&Publish{Topic: "", Payload: []byte{}, Properties: number(TopicAlias, 0xffff)},
			[]string{"30 06 0000 03 23 ffff"},
		},
		{
			"PUBLISH 5.0 of two subscriptions", V5, Server,
			&Publish{Topic: "a", Payload: []byte{}, Properties: with(func(p *Properties) {
				p.SetNumber(SubscriptionIdentifier, 1)
				p.SetNumber(SubscriptionIdentifier, maxVarint)
			})},
			[]string{"30 0b 0001", `"a`, "07 0b 01 0b ffffff7f"},
		},
		{"PUBACK 3.1.1", V311, Client, &Ack{Of: TypePuback, ID: 1}, []string{"40 02 0001"}},
		{"PUBACK 5.0 of success", V5, Server, &Ack{Of: TypePuback, ID: 1}, []string{"40 02 0001"}},
		{"PUBACK 5.0 of failure", V5, Server, &Ack{Of: TypePuback, ID: 1, Code: QuotaExceeded}, []string{"40 03 0001 97"}},
		{
			"PUBACK 5.0 with a reason", V5, Server,
			&Ack{Of: TypePuback, ID: 1, Code: NotAuthorized, Properties: text(ReasonString, "no")},
			[]string{"40 09 0001 87 05 1f 0002", `"no`},
		},
		{
			"PUBACK 5.0 of success with a property", V5, Client,
			&Ack{Of: TypePuback, ID: 1, Properties: with(func(p *Properties) { p.AddUser("a", "b") })},
			[]string{"40 0b 0001 00 07 26 0001", `"a`, "0001", `"b`},
		},
		{"PUBREC", V5, Server, &Ack{Of: TypePubrec, ID: 2, Code: NoMatchingSubscribers}, []string{"50 03 0002 10"}},
		{"PUBREL", V5, Client, &Ack{Of: TypePubrel, ID: 2, Code: PacketIdentifierNotFound}, []string{"62 03 0002 92"}},
		{"PUBREL 3.1.1", V311, Client, &Ack{Of: TypePubrel, ID: 2}, []string{"62 02 0002"}},
		{"PUBCOMP", V5, Server, &Ack{Of: TypePubcomp, ID: 2}, []string{"70 02 0002"}},
		{
			"SUBSCRIBE 3.1.1", V311, Client,
			&Subscribe{ID: 10, Filters: subscriptions(1, "a/b", "c/d")},
			[]string{"82 0e 000a 0003", `"a/b`, "01 0003", `"c/d`, "01"},
		},
		{
			"SUBSCRIBE 5.0", V5, Client,
			&Subscribe{
				ID: 10, Filters: subscriptions(0b101101, "a/#", "+"), Properties: with(func(p *Properties) {
					p.SetNumber(SubscriptionIdentifier, 200)
					p.AddUser("a", "b")
				}),
			},
			[]string{"82 17 000a 0a 0b c801 26 0001", `"a`, "0001", `"b`, "0003", `"a/#`, "2d 0001", `"+`, "2d"},
		},
		{"SUBACK 3.1.1", V311, Server, &Suback{ID: 10, Codes: []ReasonCode{Success, GrantedQoS2, UnspecifiedError}}, []string{"90 05 000a 00 02 80"}},
		{
			"SUBACK 5.0", V5, Server,
			&Suback{ID: 10, Codes: []ReasonCode{WildcardSubscriptionsNotSupported}, Properties: text(ReasonString, "")},
			[]string{"90 07 000a 03 1f 0000 a2"},
		},
		{"UNSUBSCRIBE 3.1.1", V311, Client, &Unsubscribe{ID: 1, Filters: unsubscriptions("a", "b")}, []string{"a2 08 0001 0001", `"a`, "0001", `"b`}},
		{
			"UNSUBSCRIBE 5.0", V5, Client,
			&Unsubscribe{ID: 1, Filters: unsubscriptions("$share/g/a"), Properties: with(func(p *Properties) { p.AddUser("", "") })},
			[]string{"a2 14 0001 05 26 0000 0000 000a", `"$share/g/a`},
		},
		{"UNSUBACK 3.1.1", V311, Server, &Unsuback{ID: 1}, []string{"b0 02 0001"}},
		{"UNSUBACK 5.0", V5, Server, &Unsuback{ID: 1, Codes: []ReasonCode{Success, NoSubscriptionExisted}}, []string{"b0 05 0001 00 00 11"}},
		{"PINGREQ", V311, Client, &Pingreq{}, []string{"c0 00"}},
		{"PINGRESP", V5, Server, &Pingresp{}, []string{"d0 00"}},
		{"DISCONNECT 3.1.1", V311, Client, &Disconnect{}, []string{"e0 00"}},
		{"DISCONNECT 5.0", V5, Client, &Disconnect{}, []string{"e0 00"}},
		{"DISCONNECT 5.0 with the will", V5, Client, &Disconnect{Code: DisconnectWithWill}, []string{"e0 01 04"}},
		{
			"DISCONNECT 5.0 of a client with a property", V5, Client,
			&Disconnect{Properties: number(SessionExpiryInterval, 1)},
			[]string{"e0 07 00 05 11 00000001"},
		},
		{
			"DISCONNECT 5.0 of a server", V5, Server,
			&Disconnect{Code: ServerMoved, Properties: with(func(p *Properties) {
				p.SetText(ServerReference, "h")
				p.SetText(ReasonString, "r")
			})},
			[]string{"e0 0a 9d 08 1c 0001", `"h`, "1f 0001", `"r`},
		},
		{"AUTH of success", V5, Server, &Auth{}, []string{"f0 00"}},
		{
			"AUTH", V5, Client,
			&Auth{Code: Reauthenticate, Properties: with(func(p *Properties) {
				p.SetText(AuthenticationMethod, "M")
				p.SetText(AuthenticationData, "\x00")
			})},
			[]string{"f0 0a 19 08 15 0001", `"M`, "16 0001 00"},
		},
	}
}

// TestPackets reads each packet from its bytes, and writes the same bytes for it.
func TestPackets(t *testing.T) {
	for _, tt := range goldens() {
		t.Run(tt.name, func(t *testing.T) {
			want := raw(t, tt.bytes...)
			got, err := tt.p.Append([]byte("before"), tt.v)
			if err != nil {
				t.Fatalf("Append: %v", err)
			}
			if got = bytes.TrimPrefix(got, []byte("before")); !bytes.Equal(got, want) {
				t.Errorf("Append\n%x, want\n%x", got, want)
			}
			v := tt.v
			if tt.p.Type() == TypeConnect {
				v = 0
			}
			p, err := readOne(want, v, tt.from, roomy())
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if !reflect.DeepEqual(p, tt.p) {
				t.Errorf("read\n%+v, want\n%+v", p, tt.p)
			}
		})
	}
}

// TestShortForms reads the forms in which a packet of 5.0 leaves out what it has nothing for,
// each of which means the same as the whole one.
func TestShortForms(t *testing.T) {
	tests := []struct {
		name  string
		from  Side
		bytes string
		p     Packet
	}{
		{"PUBACK without a reason", Server, "40 02 0001", &Ack{Of: TypePuback, ID: 1}},
		{"PUBACK without a property length", Server, "40 03 0001 10", &Ack{Of: TypePuback, ID: 1, Code: NoMatchingSubscribers}},
		{"PUBACK with an empty list", Server, "40 04 0001 00 00", &Ack{Of: TypePuback, ID: 1}},
		{"DISCONNECT without a property length", Client, "e0 01 00", &Disconnect{}},
		{"DISCONNECT with an empty list", Client, "e0 02 00 00", &Disconnect{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := readOne(raw(t, tt.bytes), V5, tt.from, roomy())
			if err != nil || !reflect.DeepEqual(p, tt.p) {
				t.Errorf("read %+v with %v, want %+v", p, err, tt.p)
			}
		})
	}
}

// connects returns a CONNECT of version v with flags, no properties, and fields behind it.
func connects(v Version, flags byte, fields ...[]byte) []byte {
	head := append([]byte("\x00\x04MQTT"), byte(v), flags, 0, 60)
	if v == V5 {
		head = append(head, 0)
	}
	return sized(0x10, append([][]byte{head}, fields...)...)
}

// field returns s behind its length.
func field(s string) []byte { return appendText(nil, s) }

// TestRefusedPackets: a packet that its side may not send is refused, with the reason that
// MQTT 5.0 has for it. 3.1.1 has the same rules, and closes the connection.
func TestRefusedPackets(t *testing.T) {
	const m, p = MalformedPacket, ProtocolError
	props := func(first byte, before, list string) []byte {
		b, l := raw(t, before), raw(t, list)
		return sized(first, b, appendVarint(nil, len(l)), l)
	}
	tests := []struct {
		name  string
		v     Version
		from  Side
		bytes []byte
		code  ReasonCode
	}{
		// Strings.
		{"MQTT-1.5.4-1 a topic that is not UTF-8", V5, Client, sized(0x30, field("a\xff"), raw(t, "00")), m},
		{"MQTT-1.5.4-1 a topic with half a surrogate pair", V5, Client, sized(0x30, field("\xed\xa0\x80"), raw(t, "00")), m},
		{"MQTT-1.5.4-1 a topic in an overlong form", V5, Client, sized(0x30, field("\xc0\xaf"), raw(t, "00")), m},
		{"MQTT-1.5.3-1 of 3.1.1, a topic that is not UTF-8", V311, Client, sized(0x30, field("\x80")), m},
		{"MQTT-1.5.4-2 a topic with a null character", V5, Client, sized(0x30, field("a\x00b"), raw(t, "00")), m},
		{"MQTT-1.5.3-2 of 3.1.1, a topic with a null character", V311, Client, sized(0x30, field("\x00")), m},
		{"MQTT-1.5.7-1 the name of a user property that is not UTF-8", V5, Client, props(0x30, "0001 61", "26 0001 ff 0000"), m},
		{"MQTT-1.5.7-1 the value of a user property with a null character", V5, Client, props(0x30, "0001 61", "26 0000 0001 00"), m},
		{"MQTT-3.3.2-13 a response topic that is not UTF-8", V5, Client, props(0x30, "0001 61", "08 0001 ff"), m},
		{"MQTT-3.3.2-19 a content type that is not UTF-8", V5, Client, props(0x30, "0001 61", "03 0001 ff"), m},

		// The fixed header.
		{"MQTT-1.5.5-1 a remaining length that is longer than it has to be", V311, Client, raw(t, "c0 80 00"), m},
		{"MQTT-1.5.5-1 a property length that is longer than it has to be", V5, Client, sized(0x30, field("a"), raw(t, "80 00")), m},
		{"MQTT-1.5.5-1 an identifier that is longer than it has to be", V5, Client, props(0x30, "0001 61", "81 00 01"), m},
		{"a remaining length of five bytes", V311, Client, raw(t, "c0 80 80 80 80 01"), m},
		{"a property length of five bytes", V5, Client, sized(0x30, field("a"), raw(t, "80 80 80 80 01")), m},
		{"MQTT-2.1.3-1 a packet of type 0", V5, Client, raw(t, "00 00"), m},
		{"MQTT-2.1.3-1 a flag of a PINGREQ", V5, Client, raw(t, "c1 00"), m},
		{"MQTT-2.2.2-2 of 3.1.1, a flag of a PINGREQ", V311, Client, raw(t, "c8 00"), m},
		{"MQTT-2.1.3-1 a flag of a PUBACK", V5, Client, raw(t, "42 02 0001"), m},
		{"MQTT-3.6.1-1 a PUBREL without its flag", V5, Client, raw(t, "60 02 0001"), m},
		{"MQTT-3.8.1-1 a SUBSCRIBE without its flag", V5, Client, sized(0x80, raw(t, "0001 00"), field("a"), []byte{0}), m},
		{"MQTT-3.10.1-1 an UNSUBSCRIBE without its flag", V311, Client, sized(0xa0, raw(t, "0001"), field("a")), m},
		{"MQTT-3.14.1-1 a flag of a DISCONNECT", V5, Client, raw(t, "e1 00"), m},
		{"MQTT-3.15.1-1 a flag of an AUTH", V5, Client, raw(t, "f1 00"), m},
		{"a PINGREQ with a body", V5, Client, raw(t, "c0 01 00"), m},
		{"AUTH in 3.1.1, which has none", V311, Client, raw(t, "f0 00"), m},

		// Who sends what.
		{"MQTT-3.1.0-2 a second CONNECT", V5, Client, connects(V5, 2, field("a")), p},
		{"MQTT-3.1.0-2 of 3.1.1, a second CONNECT", V311, Client, connects(V311, 2, field("a")), p},
		{"a CONNACK of a client", V5, Client, raw(t, "20 03 00 00 00"), p},
		{"a SUBACK of a client", V5, Client, raw(t, "90 04 0001 00 00"), p},
		{"an UNSUBACK of a client", V311, Client, raw(t, "b0 02 0001"), p},
		{"a PINGRESP of a client", V5, Client, raw(t, "d0 00"), p},
		{"a CONNECT of a server", V5, Server, connects(V5, 2, field("a")), p},
		{"a SUBSCRIBE of a server", V5, Server, sized(0x82, raw(t, "0001 00"), field("a"), []byte{0}), p},
		{"an UNSUBSCRIBE of a server", V5, Server, sized(0xa2, raw(t, "0001 00"), field("a")), p},
		{"a PINGREQ of a server", V311, Server, raw(t, "c0 00"), p},
		{"a DISCONNECT of a server in 3.1.1", V311, Server, raw(t, "e0 00"), p},

		// CONNECT.
		{"MQTT-3.1.2-3 the reserved flag of a CONNECT", 0, Client, connects(V5, 1, field("a")), m},
		{"MQTT-3.1.2-3 of 3.1.1, the reserved flag of a CONNECT", 0, Client, connects(V311, 3, field("a")), m},
		{"MQTT-3.1.2-9 a will without its fields", 0, Client, connects(V5, 4, field("a")), m},
		{"MQTT-3.1.2-9 a will without a payload", 0, Client, connects(V311, 4, field("a"), field("t")), m},
		{"MQTT-3.1.2-11 the QoS of no will", 0, Client, connects(V5, 1<<3, field("a")), p},
		{"MQTT-3.1.2-12 a will with QoS 3", 0, Client, connects(V5, 4|3<<3, field("a"), []byte{0}, field("t"), field("")), m},
		{"MQTT-3.1.2-13 the retain flag of no will", 0, Client, connects(V5, 1<<5, field("a")), p},
		{"MQTT-3.1.2-13 of 3.1.1, the QoS of no will", 0, Client, connects(V311, 2<<3, field("a")), p},
		{"MQTT-3.1.2-14 of 3.1.1, a will with QoS 3", 0, Client, connects(V311, 4|3<<3, field("a"), field("t"), field("")), m},
		{"MQTT-3.1.2-15 of 3.1.1, the retain flag of no will", 0, Client, connects(V311, 1<<5, field("a")), p},
		{"MQTT-3.1.2-16 a user name that no flag speaks of", 0, Client, connects(V5, 2, field("a"), field("u")), m},
		{"MQTT-3.1.2-17 no user name for its flag", 0, Client, connects(V5, 1<<7, field("a")), m},
		{"MQTT-3.1.2-18 a password that no flag speaks of", 0, Client, connects(V5, 1<<7, field("a"), field("u"), field("p")), m},
		{"MQTT-3.1.2-19 no password for its flag", 0, Client, connects(V5, 1<<6, field("a")), m},
		{"MQTT-3.1.2-22 of 3.1.1, a password without a user name", 0, Client, connects(V311, 1<<6, field("a"), field("p")), p},
		{"MQTT-3.1.3-3 no client identifier", 0, Client, connects(V5, 2), m},
		{"MQTT-3.1.3-4 a client identifier that is not UTF-8", 0, Client, connects(V5, 2, field("\xff")), m},
		{"MQTT-3.1.3-11 the topic of a will that is not UTF-8", 0, Client, connects(V5, 4, field("a"), []byte{0}, field("\xff"), field("")), m},
		{"MQTT-3.1.3-12 a user name that is not UTF-8", 0, Client, connects(V5, 1<<7, field("a"), field("\xff")), m},
		{"MQTT-4.7.0-1 the topic of a will with a wildcard", 0, Client, connects(V5, 4, field("a"), []byte{0}, field("a/#"), field("")), p},
		{"MQTT-4.7.3-1 a will without a topic", 0, Client, connects(V311, 4, field("a"), field(""), field("")), p},
		{"a CONNECT that ends within the protocol name", 0, Client, sized(0x10, raw(t, "0004 4d")), m},
		{"a CONNECT without a protocol level", 0, Client, sized(0x10, field("MQTT")), m},
		{"a CONNECT of one byte", 0, Client, sized(0x10, raw(t, "00")), m},
		{"a CONNECT that ends within the keep alive", 0, Client, sized(0x10, field("MQTT"), raw(t, "05 02 00")), m},
		{"MQTT-3.1.2-1 another protocol", 0, Client, sized(0x10, field("HTTP"), raw(t, "05 02 0000 00 0000")), UnsupportedProtocolVersion},
		{"MQTT-3.1.2-1 a protocol name of another length", 0, Client, sized(0x10, field("MQTTT"), raw(t, "05 02 0000 00 0000")), UnsupportedProtocolVersion},
		{"MQTT-3.1.2-2 version 6", 0, Client, sized(0x10, field("MQTT"), raw(t, "06 02 0000 00 0000")), UnsupportedProtocolVersion},
		{"MQTT-3.1.2-2 of 3.1.1, version 3.1", 0, Client, sized(0x10, field("MQIsdp"), raw(t, "03 02 0000 0001 61")), UnsupportedProtocolVersion},
		{"authentication data without a method", 0, Client, sized(0x10, field("MQTT"), raw(t, "05 02 0000 04 16 0001 00 0000")), p},

		// CONNACK.
		{"MQTT-3.2.2-1 a reserved flag of a CONNACK", V5, Server, raw(t, "20 03 02 00 00"), m},
		{"MQTT-3.2.2-6 a session for a connection that is refused", V5, Server, raw(t, "20 03 01 87 00"), p},
		{"MQTT-3.2.2-4 of 3.1.1, a session for a connection that is refused", V311, Server, raw(t, "20 02 01 05"), p},
		{"MQTT-3.2.2-8 a reason that no CONNACK has", V5, Server, raw(t, "20 03 00 8b 00"), p},
		{"a return code that 3.1.1 does not have", V311, Server, raw(t, "20 02 00 06"), p},

		// PUBLISH.
		{"MQTT-3.3.1-2 the DUP flag with QoS 0", V5, Client, sized(0x38, field("a"), raw(t, "00")), p},
		{"MQTT-3.3.1-2 of 3.1.1, the DUP flag with QoS 0", V311, Client, sized(0x38, field("a")), p},
		{"MQTT-3.3.1-4 QoS 3", V5, Client, sized(0x36, field("a"), raw(t, "0001 00")), m},
		{"MQTT-3.3.1-4 of 3.1.1, QoS 3", V311, Client, sized(0x36, field("a"), raw(t, "0001")), m},
		{"MQTT-2.2.1-3 the packet identifier 0", V5, Client, sized(0x32, field("a"), raw(t, "0000 00")), p},
		{"MQTT-2.3.1-1 of 3.1.1, the packet identifier 0", V311, Client, sized(0x32, field("a"), raw(t, "0000")), p},
		{"MQTT-3.3.2-1 no topic", V5, Client, raw(t, "30 00"), m},
		{"MQTT-3.3.2-1 a topic that is cut short", V5, Client, raw(t, "30 03 0004 61"), m},
		{"MQTT-3.3.2-2 a topic with a wildcard", V5, Client, sized(0x30, field("a/+/b"), raw(t, "00")), p},
		{"MQTT-3.3.2-2 of 3.1.1, a topic with a wildcard", V311, Client, sized(0x30, field("#")), p},
		{"MQTT-4.7.3-1 no topic and no alias", V5, Client, raw(t, "30 03 0000 00"), p},
		{"MQTT-4.7.3-1 of 3.1.1, an empty topic", V311, Client, raw(t, "30 02 0000"), p},
		{"MQTT-3.3.2-8 the topic alias 0", V5, Client, props(0x30, "0001 61", "23 0000"), TopicAliasInvalid},
		{"MQTT-3.3.2-14 a response topic with a wildcard", V5, Client, props(0x30, "0001 61", "08 0001 23"), p},
		{"MQTT-4.7.3-1 an empty response topic", V5, Client, props(0x30, "0001 61", "08 0000"), p},
		{"MQTT-3.3.4-6 a subscription identifier of a client", V5, Client, props(0x30, "0001 61", "0b 01"), p},
		{"a PUBLISH that ends within the packet identifier", V311, Client, sized(0x32, field("a"), raw(t, "00")), m},
		{"MQTT-2.2.2-1 a PUBLISH without a property length", V5, Client, sized(0x30, field("a")), m},
		{"properties that end behind the packet", V5, Client, sized(0x30, field("a"), raw(t, "03 01 01")), m},

		// The answers to a PUBLISH.
		{"a PUBACK without an identifier", V311, Client, raw(t, "40 00"), m},
		{"a PUBACK with half an identifier", V5, Client, raw(t, "40 01 01"), m},
		{"a PUBACK with the identifier 0", V5, Client, raw(t, "40 02 0000"), p},
		{"a PUBACK of 3.1.1 with a reason", V311, Client, raw(t, "40 03 0001 00"), m},
		{"MQTT-3.4.2-1 a reason that no PUBACK has", V5, Client, raw(t, "40 03 0001 92"), p},
		{"MQTT-3.4.2-1 a reason that a client does not have", V5, Client, raw(t, "40 03 0001 10"), p},
		{"MQTT-3.5.2-1 a reason that no PUBREC has", V5, Server, raw(t, "50 03 0001 01"), p},
		{"MQTT-3.6.2-1 a reason that no PUBREL has", V5, Client, raw(t, "62 03 0001 80"), p},
		{"MQTT-3.7.2-1 a reason that no PUBCOMP has", V5, Client, raw(t, "70 03 0001 80"), p},

		// SUBSCRIBE and UNSUBSCRIBE.
		{"the packet identifier 0 of a SUBSCRIBE", V5, Client, sized(0x82, raw(t, "0000 00"), field("a"), []byte{0}), p},
		{"MQTT-3.8.3-1 a filter that is not UTF-8", V5, Client, sized(0x82, raw(t, "0001 00"), field("\xff"), []byte{0}), m},
		{"MQTT-3.8.3-2 a SUBSCRIBE without a filter", V5, Client, sized(0x82, raw(t, "0001 00")), p},
		{"MQTT-3.8.3-3 of 3.1.1, a SUBSCRIBE without a filter", V311, Client, sized(0x82, raw(t, "0001")), p},
		{"a filter without options", V5, Client, sized(0x82, raw(t, "0001 00"), field("a")), m},
		{"MQTT-3.8.3-4 the no local option of a shared subscription", V5, Client, sized(0x82, raw(t, "0001 00"), field("$share/g/a"), []byte{4}), p},
		{"MQTT-3.8.3-5 a reserved subscription option", V5, Client, sized(0x82, raw(t, "0001 00"), field("a"), []byte{0x40}), m},
		{"MQTT-3-8.3-4 of 3.1.1, a reserved subscription option", V311, Client, sized(0x82, raw(t, "0001"), field("a"), []byte{4}), m},
		{"MQTT-3-8.3-4 of 3.1.1, a subscription with QoS 3", V311, Client, sized(0x82, raw(t, "0001"), field("a"), []byte{3}), m},
		{"a subscription with QoS 3", V5, Client, sized(0x82, raw(t, "0001 00"), field("a"), []byte{3}), p},
		{"a subscription with the retain handling 3", V5, Client, sized(0x82, raw(t, "0001 00"), field("a"), []byte{0x30}), p},
		{"the subscription identifier 0", V5, Client, sized(0x82, raw(t, "0001 02 0b 00"), field("a"), []byte{0}), p},
		{"two subscription identifiers of a SUBSCRIBE", V5, Client, sized(0x82, raw(t, "0001 04 0b 01 0b 02"), field("a"), []byte{0}), p},
		{"MQTT-3.10.3-1 a filter of an UNSUBSCRIBE that is not UTF-8", V5, Client, sized(0xa2, raw(t, "0001 00"), field("\xff")), m},
		{"MQTT-3.10.3-2 an UNSUBSCRIBE without a filter", V5, Client, sized(0xa2, raw(t, "0001 00")), p},
		{"MQTT-3.10.3-2 of 3.1.1, an UNSUBSCRIBE without a filter", V311, Client, sized(0xa2, raw(t, "0001")), p},
		{"MQTT-3.9.3-2 a reason that no SUBACK has", V5, Server, raw(t, "90 04 0001 00 10"), p},
		{"MQTT-3.9.3-2 of 3.1.1, a return code that no SUBACK has", V311, Server, raw(t, "90 03 0001 87"), p},
		{"a SUBACK without a reason", V311, Server, raw(t, "90 02 0001"), p},
		{"MQTT-3.11.3-2 a reason that no UNSUBACK has", V5, Server, raw(t, "b0 04 0001 00 01"), p},
		{"an UNSUBACK of 3.1.1 with a reason", V311, Server, raw(t, "b0 03 0001 00"), m},

		// DISCONNECT and AUTH.
		{"a DISCONNECT of 3.1.1 with a reason", V311, Client, raw(t, "e0 01 00"), m},
		{"MQTT-3.14.2-1 a reason that no DISCONNECT has", V5, Client, raw(t, "e0 01 01"), p},
		{"MQTT-3.14.2-1 a reason that a client does not have", V5, Client, raw(t, "e0 01 8b"), p},
		{"a DISCONNECT with the will of a server", V5, Server, raw(t, "e0 01 04"), p},
		{"MQTT-3.14.2-2 a session expiry interval of a server", V5, Server, raw(t, "e0 07 00 05 11 00000000"), p},
		{"a server reference of a client", V5, Client, raw(t, "e0 05 00 03 1c 0000"), p},
		{"MQTT-3.15.2-1 a reason that no AUTH has", V5, Client, raw(t, "f0 06 80 04 15 0001 4d"), p},
		{"MQTT-3.15.2-1 a success of a client", V5, Client, raw(t, "f0 00"), p},
		{"an AUTH without a method", V5, Client, raw(t, "f0 02 18 00"), p},
		{"an AUTH with a reason alone", V5, Client, raw(t, "f0 01 18"), p},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readOne(tt.bytes, tt.v, tt.from, roomy())
			wantCode(t, err, tt.code)
			// Nor does it matter in which pieces it comes.
			r := NewReader(iotest.OneByteReader(bytes.NewReader(tt.bytes)), tt.from, roomy())
			if tt.v == 0 {
				_, err = r.Connect()
			} else {
				r.SetVersion(tt.v)
				_, err = r.Next()
			}
			wantCode(t, err, tt.code)
		})
	}
}

// TestLetThrough: MQTT-1.5.4-3 and what a string only should not have. What a client says
// reaches the caller as it is.
func TestLetThrough(t *testing.T) {
	for _, topic := range []string{"\ufeffa", "a\ufeff", "\x01\x1f\x7f\u0085", "\ufffe\uffff", "/", "//", " ", "$SYS/a", "a b/ÿ/€/𐍈"} {
		for _, v := range []Version{V311, V5} {
			b := sized(0x30, field(topic))
			if v == V5 {
				b = sized(0x30, field(topic), []byte{0})
			}
			p, err := readOne(b, v, Client, roomy())
			if err != nil {
				t.Errorf("%s: the topic %q: %v", v, topic, err)
			} else if got := p.(*Publish).Topic; got != topic {
				t.Errorf("%s: the topic is %q, want %q", v, got, topic)
			}
		}
	}
	longest := strings.Repeat("a", maxText)
	p, err := readOne(sized(0x30, field(longest)), V311, Client, roomy())
	if err != nil || p.(*Publish).Topic != longest {
		t.Errorf("MQTT-4.7.3-3: a topic of %d bytes: %v", len(longest), err)
	}
}

// TestTopicFilters checks where a filter may have a wildcard (MQTT-4.7.1-1, MQTT-4.7.1-2) and
// what a shared subscription looks like (MQTT-4.8.2-1, MQTT-4.8.2-2), with the examples of the
// standard.
func TestTopicFilters(t *testing.T) {
	tests := []struct {
		filter   string
		v311, v5 bool
	}{
		{"sport/tennis/player1/#", true, true},
		{"sport/#", true, true},
		{"#", true, true},
		{"sport/tennis/#", true, true},
		{"sport/tennis#", false, false},
		{"sport/tennis/#/ranking", false, false},
		{"#/", false, false},
		{"+", true, true},
		{"+/tennis/#", true, true},
		{"sport+", false, false},
		{"+sport", false, false},
		{"sport/+/player1", true, true},
		{"/+", true, true},
		{"++", false, false},
		{"+#", false, false},
		{"/", true, true},
		{"", false, false},
		{"$SYS/monitor/+", true, true},
		{"$share/consumer1/sport/tennis/+", true, true},
		{"$share/consumer1//finance", true, true},
		{"$share/c/#", true, true},
		// In 3.1.1 "$share" is a level like any other.
		{"$share", true, true},
		{"$share/", true, false},
		{"$share//a", true, false},
		{"$share/c", true, false},
		{"$share/c/", true, false},
		{"$share/+/a", true, false},
		{"$share/#", true, false},
		{"$share/c+/a", false, false},
		{"$share/c/a#", false, false},
	}
	for _, tt := range tests {
		for v, valid := range map[Version]bool{V311: tt.v311, V5: tt.v5} {
			for first, options := range map[byte][]byte{0x82: {0}, 0xa2: nil} {
				id := []byte{0, 1}
				if v == V5 {
					id = append(id, 0)
				}
				_, err := readOne(sized(first, id, field(tt.filter), options), v, Client, roomy())
				if (err == nil) != valid {
					t.Errorf("%s, %s: the filter %q: %v, want it to be valid: %v", v, Type(first>>4), tt.filter, err, valid)
				}
			}
		}
	}
}
