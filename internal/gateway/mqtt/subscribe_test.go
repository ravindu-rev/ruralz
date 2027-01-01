// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// noSubscriptions is what a device hears that subscribes.
const noSubscriptions = "this server takes messages and sends none"

// filters returns the Topic Filters of a SUBSCRIBE, and unfilters those of an UNSUBSCRIBE.
func filters(names ...string) packet.Filters {
	f := packet.Subscriptions()
	for _, name := range names {
		f.Add(name, packet.NewOptions(packet.ExactlyOnce))
	}
	return f
}

func unfilters(names ...string) (f packet.Filters) {
	for _, name := range names {
		f.Add(name, 0)
	}
	return f
}

// TestSubscribe: nobody gets messages, so each filter of a SUBSCRIBE is refused with what MQTT 5.0
// has for it, and the connection stays: devices subscribe out of habit, and publish all the same.
func TestSubscribe(t *testing.T) {
	tests := []struct {
		name       string
		properties packet.Properties
		filters    []string
		codes      []packet.ReasonCode
	}{
		{"a topic", packet.Properties{}, []string{"a/b"}, []packet.ReasonCode{0x83}},
		{"wildcards", packet.Properties{}, []string{"a/+", "#", "a/#", "a", "$SYS/#"}, []packet.ReasonCode{0xa2, 0xa2, 0xa2, 0x83, 0xa2}},
		{"a shared subscription", packet.Properties{}, []string{"$share/g/a", "$share/g/#", "a"}, []packet.ReasonCode{0x9e, 0x9e, 0x83}},
		{"with an identifier", properties(number(packet.SubscriptionIdentifier, 1)), []string{"a", "#", "$share/g/a"}, []packet.ReasonCode{0xa1, 0xa1, 0xa1}},
	}
	for _, tt := range tests {
		bubble(t, tt.name+"/5.0", func(_ *testing.T, r *rig) {
			d := r.open(v5)
			d.send(&packet.Subscribe{ID: 9, Properties: tt.properties, Filters: filters(tt.filters...)})
			d.want(&packet.Suback{ID: 9, Properties: because(noSubscriptions), Codes: tt.codes})
			r.said("subscribe 5.0: " + tt.codes[0].String())
			d.send(message(9, "t", "x"))
			d.want(puback(9, 0, ""))
		})
		bubble(t, tt.name+"/3.1.1", func(_ *testing.T, r *rig) {
			d := r.open(v311)
			d.send(&packet.Subscribe{ID: 9, Filters: filters(tt.filters...)})
			codes := make([]packet.ReasonCode, len(tt.filters))
			for i := range codes {
				codes[i] = 0x80
			}
			d.want(&packet.Suback{ID: 9, Codes: codes})
			r.said("subscribe 3.1.1: Unspecified error")
			d.stays()
		})
	}
	bubble(t, "a device that wants no reasons", func(_ *testing.T, r *rig) {
		d := r.open(v5, func(c *packet.Connect) { c.Properties = properties(number(packet.RequestProblemInformation, 0)) })
		d.send(&packet.Subscribe{ID: 9, Filters: filters("a")})
		d.want(&packet.Suback{ID: 9, Codes: []packet.ReasonCode{0x83}})
	})
	// A SUBACK has a code for each filter, so a device can ask for one that it does not take itself
	// (MQTT-3.1.2-24).
	bubble(t, "an answer that the device does not take", func(_ *testing.T, r *rig) {
		d := r.open(v5, func(c *packet.Connect) { c.Properties = properties(number(packet.MaximumPacketSize, 60)) })
		many := make([]string, 60)
		for i := range many {
			many[i] = "a"
		}
		d.send(&packet.Subscribe{ID: 8, Filters: filters(many[:54]...)})
		d.want(&packet.Suback{ID: 8, Codes: make83(54)})
		d.send(&packet.Subscribe{ID: 9, Filters: filters(many...)})
		d.left(disconnect(packet.PacketTooLarge, ""))
		r.said("subscribe 5.0: Implementation specific error", "subscribe 5.0: Implementation specific error",
			"d ends: denied, Packet too large", "closed 5.0: denied, Packet too large")
	})
}

// make83 returns n codes of a filter that is refused.
func make83(n int) []packet.ReasonCode {
	codes := make([]packet.ReasonCode, n)
	for i := range codes {
		codes[i] = packet.ImplementationSpecificError
	}
	return codes
}

// TestUnsubscribe: there is no subscription to end, which is no fault (MQTT-3.10.4-5).
func TestUnsubscribe(t *testing.T) {
	bubble(t, "5.0", func(_ *testing.T, r *rig) {
		d := r.open(v5)
		d.send(&packet.Unsubscribe{ID: 5, Filters: unfilters("a", "#")})
		d.want(&packet.Unsuback{ID: 5, Codes: []packet.ReasonCode{0x11, 0x11}})
		d.stays()
	})
	bubble(t, "3.1.1", func(_ *testing.T, r *rig) {
		d := r.open(v311)
		d.send(&packet.Unsubscribe{ID: 5, Filters: unfilters("a", "#")})
		d.want(&packet.Unsuback{ID: 5})
		d.stays()
	})
}

// TestPubrel: a device that goes on with a message of QoS 2, which it sent to another server, hears that
// there is none, and can forget it (MQTT-4.3.3-11, in 3.1.1 MQTT-4.3.3-2).
func TestPubrel(t *testing.T) {
	for v, code := range map[packet.Version]packet.ReasonCode{v5: packet.PacketIdentifierNotFound, v311: 0} {
		bubble(t, v.String(), func(_ *testing.T, r *rig) {
			d := r.open(v)
			d.send(&packet.Ack{Of: packet.TypePubrel, ID: 77})
			d.want(&packet.Ack{Of: packet.TypePubcomp, ID: 77, Code: code})
			d.stays()
			r.said()
		})
	}
}

// TestNotAllowed: a packet that a device may not send, or that is none, ends the connection, and a
// device with MQTT 5.0 hears why (MQTT-4.13.1-1, in 3.1.1 MQTT-4.8.0-1).
func TestNotAllowed(t *testing.T) {
	const malformed, violated = packet.MalformedPacket, packet.ProtocolError
	tests := []struct {
		name   string
		only   packet.Version
		sent   string
		code   packet.ReasonCode
		reason string
	}{
		{"a second CONNECT", 0, "\x10\x0c\x00\x04MQTT\x04\x02\x00\x00\x00\x00", violated, "CONNECT: follows the first packet of its connection"},
		{"a CONNACK", 0, "\x20\x02\x00\x00", violated, "CONNACK: comes from the wrong side"},
		{"a SUBACK", 0, "\x90\x03\x00\x01\x00", violated, "SUBACK: comes from the wrong side"},
		{"an UNSUBACK", 0, "\xb0\x02\x00\x01", violated, "UNSUBACK: comes from the wrong side"},
		{"a PINGRESP", 0, "\xd0\x00", violated, "PINGRESP: comes from the wrong side"},
		{"a PUBACK", 0, "\x40\x02\x00\x01", violated, "PUBACK: answers a message that was not sent"},
		{"a PUBREC", 0, "\x50\x02\x00\x01", violated, "PUBREC: answers a message that was not sent"},
		{"a PUBCOMP", 0, "\x70\x02\x00\x01", violated, "PUBCOMP: answers a message that was not sent"},
		{"an AUTH", v5, "\xf0\x07\x18\x05\x15\x00\x02ab", violated, "AUTH: goes on with an authentication that did not begin"},
		{"an AUTH", v311, "\xf0\x00", malformed, ""},
		{"a packet of type 0", 0, "\x00\x00", malformed, "unknown packet: there is no packet of this type"},
		{"QoS 3", 0, "\x36\x05\x00\x01t\x00\x01", malformed, "PUBLISH: the QoS is 3"},
		{"a wildcard in a topic", 0, "\x30\x04\x00\x01#\x00", violated, "PUBLISH: the topic has a wildcard"},
		{"a topic that is no UTF-8", 0, "\x30\x04\x00\x01\xff\x00", malformed, "PUBLISH: the topic is not UTF-8"},
		{"a packet identifier of 0", 0, "\x32\x06\x00\x01t\x00\x00\x00", violated, "PUBLISH: the packet identifier is 0"},
		{"a length of five bytes", 0, "\x30\xff\xff\xff\xff\x01", malformed, "PUBLISH: the remaining length has more than four bytes"},
		{"a session that the CONNECT did not ask for", v5, "\xe0\x07\x00\x05\x11\x00\x00\x00\x01", violated, "DISCONNECT: asks for a session that the CONNECT did not ask for"},
	}
	for _, tt := range tests {
		for _, v := range both() {
			if tt.only != 0 && tt.only != v {
				continue
			}
			bubble(t, tt.name+"/"+v.String(), func(t *testing.T, r *rig) {
				d := r.open(v)
				d.raw(tt.sent)
				if v == v5 {
					got, ok := d.next().(*packet.Disconnect)
					if !ok || got.Code != tt.code {
						t.Fatalf("the device hears %s, want the code %s", show(got), tt.code)
					}
					if reason, _ := got.Properties.Text(packet.ReasonString); reason != tt.reason {
						t.Errorf("the device hears %q, want %q", reason, tt.reason)
					}
				}
				d.left()
				r.said("d ends: violated, "+tt.code.String(), "closed "+v.String()+": violated, "+tt.code.String())
			})
		}
	}
}

// TestDisconnect: a device that says goodbye has no answer, and its connection closes. It may ask for
// another end of its session if it asked for one when it connected (MQTT-3.14.2-2): none is kept.
func TestDisconnect(t *testing.T) {
	expiry := func(n uint32) packet.Properties { return properties(number(packet.SessionExpiryInterval, n)) }
	tests := []struct {
		name string
		at   packet.Properties
		p    packet.Disconnect
	}{
		{"plain", packet.Properties{}, packet.Disconnect{}},
		{"with a reason", packet.Properties{}, packet.Disconnect{Code: packet.AdministrativeAction, Properties: because("bye")}},
		{"with a session of 0", packet.Properties{}, packet.Disconnect{Properties: expiry(0)}},
		{"with a shorter session", expiry(60), packet.Disconnect{Properties: expiry(30)}},
	}
	for _, tt := range tests {
		bubble(t, tt.name, func(_ *testing.T, r *rig) {
			d := r.open(v5, func(c *packet.Connect) { c.Properties = tt.at })
			d.send(&tt.p)
			d.left()
			how := "disconnected, " + tt.p.Code.String()
			r.said("d ends: "+how, "closed 5.0: "+how)
		})
	}
}
