// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package packet

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

// TestAppendRefuses: Append writes no packet that a Reader would refuse. It returns what it was
// given, with the reason that the Reader would have.
func TestAppendRefuses(t *testing.T) {
	const m, p = MalformedPacket, ProtocolError
	long := strings.Repeat("a", maxText+1)
	will := func(w Will) *Connect { return &Connect{Version: V5, Will: &w} }
	publish := func(properties Properties) *Publish { return &Publish{Topic: "t", Properties: properties} }
	tests := []struct {
		name string
		v    Version
		p    Packet
		code ReasonCode
	}{
		{"a version that is not known", 3, &Pingreq{}, UnsupportedProtocolVersion},
		{"a CONNECT of version 6", V5, &Connect{Version: 6}, UnsupportedProtocolVersion},
		{"a CONNECT of no version", V5, &Connect{}, UnsupportedProtocolVersion},
		{"AUTH in 3.1.1", V311, &Auth{}, UnsupportedProtocolVersion},

		{"a client identifier that is not UTF-8", V5, &Connect{Version: V5, ClientID: "\xff"}, m},
		{"a client identifier that is too long", V5, &Connect{Version: V5, ClientID: long}, PacketTooLarge},
		{"a user name with a null character", V5, &Connect{Version: V5, HasUserName: true, UserName: "\x00"}, m},
		{"a password that is too long", V5, &Connect{Version: V5, HasPassword: true, Password: long}, PacketTooLarge},
		{"a password without a user name in 3.1.1", V311, &Connect{Version: V311, HasPassword: true}, p},
		{"authentication data without a method", V5, &Connect{Version: V5, Properties: text(AuthenticationData, "")}, p},
		{"a will with QoS 3", V5, will(Will{QoS: 3, Topic: "t"}), m},
		{"a will without a topic", V5, will(Will{}), p},
		{"a will for a wildcard", V5, will(Will{Topic: "a/+"}), p},
		{"a will with a topic that is not UTF-8", V5, will(Will{Topic: "\xc0"}), m},
		{"a will with a payload that is too long", V5, will(Will{Topic: "t", Payload: []byte(long)}), PacketTooLarge},
		{"a will with the property of a CONNECT", V5, will(Will{Topic: "t", Properties: number(ReceiveMaximum, 1)}), m},

		{"a CONNACK that refuses with a session", V5, &Connack{SessionPresent: true, Code: NotAuthorized}, p},
		{"a CONNACK of 3.1.1 with a reason of 5.0", V311, &Connack{Code: NotAuthorized}, p},

		{"a PUBLISH without a topic", V5, &Publish{}, p},
		{"a PUBLISH of 3.1.1 with a topic alias", V311, &Publish{Properties: number(TopicAlias, 1)}, p},
		{"a PUBLISH for a wildcard", V311, &Publish{Topic: "#"}, p},
		{"a topic that is not UTF-8", V5, &Publish{Topic: "\xed\xa0\x80"}, m},
		{"a topic that is too long", V5, &Publish{Topic: long}, PacketTooLarge},
		{"QoS 3", V5, &Publish{Topic: "t", QoS: 3, ID: 1}, m},
		{"QoS 4", V5, &Publish{Topic: "t", QoS: 4, ID: 1}, m},
		{"the DUP flag with QoS 0", V5, &Publish{Topic: "t", Dup: true}, p},
		{"QoS 1 without a packet identifier", V5, &Publish{Topic: "t", QoS: AtLeastOnce}, p},
		{"MQTT-3.3.2-8 the topic alias 0", V5, publish(number(TopicAlias, 0)), TopicAliasInvalid},

		{"a property that is no text", V5, publish(text(PayloadFormatIndicator, "1")), p},
		{"a property that is no number", V5, publish(number(ContentType, 1)), p},
		{"a pair that is one text", V5, publish(text(UserProperty, "1")), p},
		{"a property that there is not", V5, publish(number(0x7f, 1)), p},
		{"a byte above 255", V5, publish(number(PayloadFormatIndicator, 257)), p},
		{"a two byte integer above 65535", V5, &Connect{Version: V5, Properties: number(ReceiveMaximum, 1<<16+1)}, p},
		{"a variable byte integer that is too large", V5, &Subscribe{ID: 1, Properties: number(SubscriptionIdentifier, maxVarint+2), Filters: subscriptions(0, "a")}, p},
		{"a text that is too long", V5, publish(text(ContentType, long)), p},
		{"a name that is too long", V5, publish(with(func(l *Properties) { l.AddUser(long, "") })), p},
		{"a value that is too long", V5, publish(with(func(l *Properties) { l.AddUser("", long) })), p},
		{"a text that is not UTF-8", V5, publish(text(ContentType, "\xff")), m},
		{"a name that is not UTF-8", V5, publish(with(func(l *Properties) { l.AddUser("\xff", "") })), m},
		{"a property twice", V5, publish(with(func(l *Properties) { l.SetText(ContentType, "a"); l.SetText(ContentType, "a") })), p},

		{"an answer that is none", V5, &Ack{Of: TypeConnect, ID: 1}, p},
		{"an answer without a packet identifier", V311, &Ack{Of: TypePuback}, p},
		{"a SUBSCRIBE without a packet identifier", V5, &Subscribe{Filters: subscriptions(0, "a")}, p},
		{"a SUBSCRIBE without a filter", V5, &Subscribe{ID: 1, Filters: Subscriptions()}, p},
		{"a SUBSCRIBE with the filters of an UNSUBSCRIBE", V311, &Subscribe{ID: 1, Filters: unsubscriptions("a")}, p},
		{"a filter with a wildcard in the wrong place", V5, &Subscribe{ID: 1, Filters: subscriptions(0, "a", "a#")}, p},
		{"a filter that is not UTF-8", V5, &Unsubscribe{ID: 1, Filters: unsubscriptions("\xff")}, m},
		{"a filter that is too long", V5, &Unsubscribe{ID: 1, Filters: unsubscriptions("a", long)}, PacketTooLarge},
		{"options that 3.1.1 does not have", V311, &Subscribe{ID: 1, Filters: subscriptions(optionNoLocal, "a")}, m},
		{"an UNSUBSCRIBE without a filter", V311, &Unsubscribe{ID: 1}, p},
		{"a SUBACK without a reason", V5, &Suback{ID: 1}, p},
		{"a SUBACK of 3.1.1 with a reason of 5.0", V311, &Suback{ID: 1, Codes: []ReasonCode{NotAuthorized}}, p},
		{"an UNSUBACK without a reason", V5, &Unsuback{ID: 1}, p},
		{"a DISCONNECT with two session expiry intervals", V5, &Disconnect{Properties: with(func(l *Properties) {
			l.SetNumber(SessionExpiryInterval, 1)
			l.SetNumber(SessionExpiryInterval, 1)
		})}, p},
		{"an AUTH without a method", V5, &Auth{Code: ContinueAuthentication}, p},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// There is room behind what is given, where nothing may be left that looks like a
			// packet to whoever sends the result.
			given := append(make([]byte, 0, 1<<10), "before"...)
			b, err := tt.p.Append(given, tt.v)
			wantCode(t, err, tt.code)
			if string(b) != "before" {
				t.Errorf("Append returned %d bytes, want those that it was given", len(b))
			}
		})
	}
}

// TestAppendTooLarge: no packet says that it has more bytes than a Remaining Length can say.
func TestAppendTooLarge(t *testing.T) {
	// Nobody writes to the payload or reads it, so it takes no memory but its addresses.
	b, err := (&Publish{Topic: "t", Payload: make([]byte, maxVarint-2)}).Append(nil, V311)
	wantCode(t, err, PacketTooLarge)
	if len(b) != 0 {
		t.Errorf("Append returned %d bytes", len(b))
	}
}

// TestAppendLeavesOut: a packet of 3.1.1 has no field for what is new in 5.0, and goes without.
func TestAppendLeavesOut(t *testing.T) {
	list := with(func(p *Properties) { p.AddUser("a", "b") })
	tests := []struct {
		p    Packet
		want string
	}{
		{&Connack{Properties: list}, "20 02 00 00"},
		{&Publish{Topic: "a", Properties: list}, "30 03 0001 61"},
		{&Ack{Of: TypePuback, ID: 1, Code: QuotaExceeded, Properties: list}, "40 02 0001"},
		{&Subscribe{ID: 1, Properties: list, Filters: subscriptions(1, "a")}, "82 06 0001 0001 61 01"},
		{&Suback{ID: 1, Properties: list, Codes: []ReasonCode{UnspecifiedError}}, "90 03 0001 80"},
		{&Unsubscribe{ID: 1, Properties: list, Filters: unsubscriptions("a")}, "a2 05 0001 0001 61"},
		{&Unsuback{ID: 1, Properties: list, Codes: []ReasonCode{NoSubscriptionExisted}}, "b0 02 0001"},
		{&Disconnect{Code: DisconnectWithWill, Properties: list}, "e0 00"},
	}
	for _, tt := range tests {
		if b, err := tt.p.Append(nil, V311); err != nil || !bytes.Equal(b, raw(t, tt.want)) {
			t.Errorf("Append of a %s: %x, %v, want %s", tt.p.Type(), b, err, tt.want)
		}
	}
}

// TestFilters reads the filters of a packet back, in their order.
func TestFilters(t *testing.T) {
	f := Subscriptions()
	f.Add("a/#", NewOptions(AtLeastOnce))
	f.Add("b", NewOptions(ExactlyOnce)|optionNoLocal)
	f.Add("a/#", NewOptions(AtMostOnce))
	type entry struct {
		filter string
		qos    QoS
	}
	var got []entry
	for filter, o := range f.All() {
		got = append(got, entry{filter, o.QoS()})
	}
	if want := []entry{{"a/#", 1}, {"b", 2}, {"a/#", 0}}; !slices.Equal(got, want) || f.Len() != 3 {
		t.Errorf("the %d filters are %v, want %v", f.Len(), got, want)
	}
	for range f.All() {
		break
	}
	var none Filters
	for filter := range none.All() {
		t.Errorf("there is a filter %q", filter)
	}
	if none.Len() != 0 {
		t.Errorf("no filters are %d", none.Len())
	}
}

// TestNames: the names of versions, sides and packets are those of the standards, and what has
// none says so.
func TestNames(t *testing.T) {
	var got []string
	for v := range Version(7) {
		got = append(got, v.String())
	}
	if want := []string{"unknown", "unknown", "unknown", "unknown", "3.1.1", "5.0", "unknown"}; !slices.Equal(got, want) {
		t.Errorf("the versions are %q", got)
	}
	if got := []string{Client.String(), Server.String(), Side(0).String()}; !slices.Equal(got, []string{"client", "server", "unknown"}) {
		t.Errorf("the sides are %q", got)
	}
	got = nil
	for typ := range Type(17) {
		got = append(got, typ.String())
	}
	want := []string{
		"unknown packet", "CONNECT", "CONNACK", "PUBLISH", "PUBACK", "PUBREC", "PUBREL", "PUBCOMP", "SUBSCRIBE", "SUBACK",
		"UNSUBSCRIBE", "UNSUBACK", "PINGREQ", "PINGRESP", "DISCONNECT", "AUTH", "unknown packet",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the packets are %q, want %q", got, want)
	}
	err := &Error{Code: PacketTooLarge, Type: TypePublish, Problem: "has more bytes than it may have"}
	if got, want := err.Error(), "mqtt: PUBLISH: has more bytes than it may have (Packet too large)"; got != want {
		t.Errorf("the error is %q, want %q", got, want)
	}
}
