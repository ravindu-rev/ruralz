// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// TestMessage: the Session gets everything that a PUBLISH says, as the device wrote it. 3.1.1 has no
// way to refuse the retain flag, so it is ignored there.
func TestMessage(t *testing.T) {
	said := properties(
		number(packet.PayloadFormatIndicator, 1), func(p *packet.Properties) { p.AddUser("b", "1") },
		number(packet.MessageExpiryInterval, 60), text(packet.ContentType, "text/plain"),
		func(p *packet.Properties) { p.AddUser("a", "2") }, text(packet.ResponseTopic, "answers/7"),
		text(packet.CorrelationData, "\x00\xff"), func(p *packet.Properties) { p.AddUser("b", "3") },
	)
	large := bytes.Repeat([]byte("0123456789abcde\n"), 7<<10)
	tests := []struct {
		name string
		v    packet.Version
		sent packet.Publish
		want mqtt.Message
	}{
		{"QoS 0", v5, packet.Publish{Topic: "a/b", Payload: []byte("hi")}, mqtt.Message{Topic: "a/b", Payload: []byte("hi")}},
		{"QoS 1", v5, packet.Publish{Topic: "a/b", QoS: 1, ID: 65535, Payload: []byte("hi")}, mqtt.Message{Topic: "a/b", QoS: 1, Payload: []byte("hi")}},
		{"sent again", v5, packet.Publish{Topic: "a", QoS: 1, ID: 1, Dup: true, Payload: []byte{0}}, mqtt.Message{Topic: "a", QoS: 1, Dup: true, Payload: []byte{0}}},
		{"with properties", v5, packet.Publish{Topic: "a", Properties: said, Payload: []byte("hi")}, mqtt.Message{Topic: "a", Properties: said, Payload: []byte("hi")}},
		{"without a payload", v5, packet.Publish{Topic: "a"}, mqtt.Message{Topic: "a", Payload: []byte{}}},
		{"large", v5, packet.Publish{Topic: "a", Payload: large}, mqtt.Message{Topic: "a", Payload: large}},
		{"QoS 0", v311, packet.Publish{Topic: "a b/ü", Payload: []byte("hi")}, mqtt.Message{Topic: "a b/ü", Payload: []byte("hi")}},
		{"retained", v311, packet.Publish{Topic: "a", QoS: 1, ID: 1, Retain: true, Payload: []byte("hi")}, mqtt.Message{Topic: "a", QoS: 1, Payload: []byte("hi")}},
	}
	for _, tt := range tests {
		bubble(t, tt.name+"/"+tt.v.String(), func(t *testing.T, r *rig) {
			var got mqtt.Message
			r.publish = func(_ context.Context, m *mqtt.Message) mqtt.Result { got = *m; return mqtt.Result{} }
			d := r.open(tt.v)
			d.send(&tt.sent)
			if tt.sent.ID != 0 {
				d.want(puback(tt.sent.ID, packet.Success, ""))
			} else {
				d.want()
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("the Session gets %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestPuback: the result of a message is the reason code of its PUBACK with MQTT 5.0. With 3.1.1 the
// device goes on without a message that would fail each time, and has to send any other one again.
func TestPuback(t *testing.T) {
	tests := []struct {
		name string
		res  mqtt.Result
		told packet.ReasonCode
		// outcome is what the hook hears with MQTT 5.0, and old what it hears with 3.1.1. again says
		// that the connection of 3.1.1 closes.
		outcome, old string
		again        bool
	}{
		{"taken", mqtt.Result{}, 0x00, "accepted", "accepted", false},
		{"taken by nobody", mqtt.Result{Code: packet.NoMatchingSubscribers}, 0x10, "accepted", "accepted", false},
		{"not allowed", mqtt.Result{Code: packet.NotAuthorized, Reason: "RZ-AUTH-010"}, 0x87, "refused", "dropped", false},
		{"no such topic", mqtt.Result{Code: packet.TopicNameInvalid, Reason: "RZ-RT-001"}, 0x90, "refused", "dropped", false},
		{"not as it has to be", mqtt.Result{Code: packet.PayloadFormatInvalid, Reason: "RZ-RT-028"}, 0x99, "refused", "dropped", false},
		{"another refusal", mqtt.Result{Code: packet.ImplementationSpecificError, Reason: "RZ-RT-009"}, 0x83, "refused", "dropped", false},
		{"too many", mqtt.Result{Code: packet.QuotaExceeded, Reason: "RZ-RT-005"}, 0x97, "refused", "refused", true},
		{"an error", mqtt.Result{Code: packet.UnspecifiedError, Reason: "RZ-UP-001"}, 0x80, "refused", "refused", true},
		{"a code that no PUBACK has", mqtt.Result{Code: packet.ServerBusy}, 0x80, "refused", "refused", true},
	}
	for _, tt := range tests {
		for _, v := range both() {
			bubble(t, tt.name+"/"+v.String(), func(t *testing.T, r *rig) {
				r.publish = func(_ context.Context, m *mqtt.Message) mqtt.Result {
					if m.Topic == "t" {
						return tt.res
					}
					return mqtt.Result{}
				}
				end := r.slow("slow")
				d := r.open(v)
				outcome := tt.outcome
				if v == v311 {
					outcome = tt.old
				}
				d.send(message(3, "slow", ""), message(4, "t", ""), message(5, "u", ""))
				d.want()
				end("slow", mqtt.Result{})
				switch {
				case v == v5:
					d.want(puback(3, 0, ""), puback(4, tt.told, tt.res.Reason), puback(5, 0, ""))
				case tt.again:
					// The answers before it leave, and none behind it.
					d.left(puback(3, 0, ""))
				default:
					d.want(puback(3, 0, ""), puback(4, 0, ""), puback(5, 0, ""))
				}
				notes := r.noted()
				if want := "message " + v.String() + ": " + outcome + ", " + tt.told.String(); !slices.Contains(notes, want) {
					t.Errorf("the server told its caller %q, want %q among it", notes, want)
				}
				if v == v311 && tt.again && !slices.Contains(notes, "closed 3.1.1: denied, "+tt.told.String()) {
					t.Errorf("the connection ended as in %q", notes)
				}
			})
		}
	}
	// Nobody tells a device of a message with QoS 0.
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.publish = func(context.Context, *mqtt.Message) mqtt.Result { return mqtt.Result{Code: packet.QuotaExceeded} }
		d := r.open(v)
		d.send(message(0, "t", "x"))
		d.want()
		r.said("d: t x", "message "+v.String()+": dropped, Quota exceeded")
		d.stays()
	})
}

// TestProblemInformation: a device that wants no reasons gets none with the answers to its packets.
// The CONNACK and the DISCONNECT may have one all the same (MQTT-3.1.2-29).
func TestProblemInformation(t *testing.T) {
	for _, wanted := range []uint32{0, 1} {
		alone(t, func(_ *testing.T, r *rig) {
			r.publish = func(context.Context, *mqtt.Message) mqtt.Result {
				return mqtt.Result{Code: packet.NotAuthorized, Reason: "RZ-AUTH-010"}
			}
			d := r.open(v5, func(c *packet.Connect) { c.Properties = properties(number(packet.RequestProblemInformation, wanted)) })
			d.send(message(1, "t", ""))
			if wanted == 0 {
				d.want(puback(1, packet.NotAuthorized, ""))
			} else {
				d.want(puback(1, packet.NotAuthorized, "RZ-AUTH-010"))
			}
			d.send(&packet.Publish{Topic: "t", Retain: true})
			d.left(disconnect(packet.RetainNotSupported, "PUBLISH: is to be retained"))
		})
	}
}

// TestPubackOrder: messages run side by side, and their PUBACKs leave in the order in which they came
// (MQTT-4.6.0-2), however long the first one takes. The connection is read all the while.
func TestPubackOrder(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		end := r.slow("1", "2", "3")
		d := r.open(v)
		d.send(message(11, "1", ""), message(22, "2", ""), message(0, "2b", ""), message(33, "3", ""), &packet.Pingreq{})
		d.want(&packet.Pingresp{})
		end("3", mqtt.Result{})
		end("2", mqtt.Result{})
		d.want()
		d.stays()
		r.pass(time.Minute)
		d.stays()
		end("1", mqtt.Result{})
		d.want(puback(11, 0, ""), puback(22, 0, ""), puback(33, 0, ""))
	})
}

// TestReceiveMaximum: no more messages run than the receive maximum, and no more wait for their PUBACK.
// A device with MQTT 5.0 was told so, and one that sends another with QoS 1 all the same loses its
// connection (MQTT-3.3.4-9). Any other message waits on the network.
func TestReceiveMaximum(t *testing.T) {
	four := []string{"1", "2", "3", "4"}
	fill := func(d *device) {
		var id uint16
		for _, topic := range four {
			id++
			d.send(message(id, topic, ""))
		}
	}
	bubble(t, "QoS 1/5.0", func(_ *testing.T, r *rig) {
		r.slow(four...)
		d := r.open(v5)
		fill(d)
		d.stays()
		d.send(message(5, "5", "one too many"))
		d.left(disconnect(packet.ReceiveMaximumExceeded, "PUBLISH: is one more than may be on their way"))
		r.cancel()
	})
	// A message that is done counts until its PUBACK has left.
	bubble(t, "done and not answered/5.0", func(_ *testing.T, r *rig) {
		r.slow("1")
		d := r.open(v5)
		fill(d)
		d.send(message(5, "5", "one too many"))
		d.left(disconnect(packet.ReceiveMaximumExceeded, "PUBLISH: is one more than may be on their way"))
		r.cancel()
	})
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		end := r.slow(four...)
		d := r.open(v)
		fill(d)
		fifth := message(0, "5", "waits")
		if v == v311 {
			fifth = message(5, "5", "waits")
		}
		r.noted()
		d.send(fifth, &packet.Pingreq{})
		d.want()
		if r.said(); r.held != 4*16 {
			t.Errorf("%d bytes are held while a message waits", r.held)
		}
		end("1", mqtt.Result{})
		if v == v311 {
			// The PUBACK of 5 waits for those before it.
			d.want(puback(1, 0, ""), &packet.Pingresp{})
		} else if got := []packet.Type{d.next().Type(), d.next().Type()}; !slices.Contains(got, packet.TypePuback) || !slices.Contains(got, packet.TypePingresp) {
			t.Errorf("the device gets %v", got)
		}
		r.saidToo("message "+v.String()+": accepted, Success", "d: 5 waits", "message "+v.String()+": accepted, Success")
		end("2", mqtt.Result{})
		end("3", mqtt.Result{})
		end("4", mqtt.Result{})
		acks := []packet.Packet{puback(2, 0, ""), puback(3, 0, ""), puback(4, 0, "")}
		if v == v311 {
			acks = append(acks, puback(5, 0, ""))
		}
		d.want(acks...)
		// Every place is free again.
		for i := range uint16(20) {
			d.send(message(i+1, "6", ""))
			d.want(puback(i+1, 0, ""))
		}
	})
	// A device that has the PUBACK may send the next message at once.
	bubble(t, "one at a time", func(_ *testing.T, r *rig) {
		r.lim.ReceiveMaximum = 1
		d := r.open(v5)
		for i := range uint16(20) {
			d.send(message(i+1, "t", ""))
			d.want(puback(i+1, 0, ""))
		}
	})
}

// TestPacketIdentifier: a message whose packet identifier belongs to one before it, whose PUBACK has
// not left, is not taken: MQTT 5.0 has an answer for it, and in 3.1.1 it is the same message again or
// a fault. Once the PUBACK has left the identifier is that of a new message, with DUP or without
// (MQTT-4.3.2-5).
func TestPacketIdentifier(t *testing.T) {
	again := func(id uint16, topic string) *packet.Publish {
		p := message(id, topic, "again")
		p.Dup = true
		return p
	}
	for _, dup := range []bool{false, true} {
		bubble(t, "5.0", func(_ *testing.T, r *rig) {
			end := r.slow("t")
			d := r.open(v5)
			p := again(1, "t")
			p.Dup = dup
			d.send(message(1, "t", "first"))
			d.want()
			r.said("d: t first")
			d.send(p, message(2, "u", "other"))
			d.want()
			r.said("message 5.0: refused, Packet Identifier in use", "d: u other", "message 5.0: accepted, Success")
			end("t", mqtt.Result{})
			d.want(puback(1, 0, ""), puback(1, packet.PacketIdentifierInUse, ""), puback(2, 0, ""))
		})
	}
	bubble(t, "3.1.1, sent again", func(_ *testing.T, r *rig) {
		end := r.slow("t")
		d := r.open(v311)
		d.send(message(1, "t", "first"), again(1, "t"))
		d.stays()
		r.said("d: t first")
		end("t", mqtt.Result{})
		d.want(puback(1, 0, ""))
	})
	bubble(t, "3.1.1, another message", func(_ *testing.T, r *rig) {
		r.slow("t")
		d := r.open(v311)
		d.send(message(1, "t", "first"), message(1, "u", "other"))
		d.left()
		r.said("d: t first")
		r.cancel()
		r.said("message 3.1.1: refused, Unspecified error", "d ends: violated, Protocol Error", "closed 3.1.1: violated, Protocol Error")
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		d.send(message(1, "t", "first"))
		d.want(puback(1, 0, ""))
		d.send(again(1, "t"))
		d.want(puback(1, 0, ""))
		r.said("d: t first", "message "+v.String()+": accepted, Success", "d: t again", "message "+v.String()+": accepted, Success")
	})
}

// TestUnwantedPublish: what the CONNACK said that there is not ends the connection of a device that
// asks for it all the same. The message is none of those that count.
func TestUnwantedPublish(t *testing.T) {
	tests := []struct {
		name   string
		v      packet.Version
		p      packet.Publish
		code   packet.ReasonCode
		reason string
	}{
		{"QoS 2", v5, packet.Publish{Topic: "t", QoS: 2, ID: 1, Payload: []byte("x")}, 0x9b, "PUBLISH: has QoS 2"},
		{"QoS 2", v311, packet.Publish{Topic: "t", QoS: 2, ID: 1, Payload: []byte("x")}, 0x9b, ""},
		{"retained", v5, packet.Publish{Topic: "t", Retain: true}, 0x9a, "PUBLISH: is to be retained"},
		{"a topic alias", v5, packet.Publish{Topic: "t", Properties: properties(number(packet.TopicAlias, 1))}, 0x94, "PUBLISH: has a topic alias"},
		{"a topic alias alone", v5, packet.Publish{Properties: properties(number(packet.TopicAlias, 1))}, 0x94, "PUBLISH: has a topic alias"},
	}
	for _, tt := range tests {
		bubble(t, tt.name+"/"+tt.v.String(), func(_ *testing.T, r *rig) {
			d := r.open(tt.v)
			d.send(&tt.p, message(0, "t", "behind it"))
			if tt.v == v5 {
				d.left(disconnect(tt.code, tt.reason))
			} else {
				d.left()
			}
			r.said("d ends: violated, "+tt.code.String(), "closed "+tt.v.String()+": violated, "+tt.code.String())
		})
	}
}

// TestMemoryBeforeBytes: the memory for a message is asked for before its payload is read, in steps
// that grow with what came, and its topic and its properties count. It is given back when the
// message has run, whether or not its PUBACK can leave.
func TestMemoryBeforeBytes(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		end := r.slow("slow", "t")
		d := r.open(v)
		p := message(2, "t", strings.Repeat("x", 200<<10))
		if v == v5 {
			p.Properties = properties(text(packet.ContentType, strings.Repeat("c", 1000)))
		}
		b, err := p.Append(nil, v)
		if err != nil {
			t.Fatal(err)
		}
		head := len(b) - len(p.Payload)
		// 16 bytes for the topic, and 1,003 of properties in an allocation of 1,024.
		fields := int64(16)
		if v == v5 {
			fields += 1024
		}
		d.send(message(1, "slow", ""))
		synctest.Wait()
		r.asked = nil
		d.raw(string(b[:head]))
		synctest.Wait()
		if want := []int64{fields + 32<<10}; !slices.Equal(r.asked, want) {
			t.Errorf("for a payload of which nothing came %d bytes were asked for, want %d", r.asked, want)
		}
		d.raw(string(b[head : head+32<<10]))
		synctest.Wait()
		if want := []int64{fields + 32<<10, fields + 64<<10}; !slices.Equal(r.asked, want) {
			t.Errorf("for a payload of which 32 KiB came %d bytes were asked for, want %d", r.asked, want)
		}
		d.raw(string(b[head+32<<10:]))
		synctest.Wait()
		if want := []int64{fields + 32<<10, fields + 64<<10, fields + 128<<10, fields + 204800}; !slices.Equal(r.asked, want) {
			t.Errorf("for the whole payload %d bytes were asked for, want %d", r.asked, want)
		}
		if want := 16 + fields + 204800; r.held != want {
			t.Errorf("%d bytes are held while the message runs, want %d", r.held, want)
		}
		end("t", mqtt.Result{})
		d.want()
		if r.held != 16 {
			t.Errorf("%d bytes are held once the message has run", r.held)
		}
		end("slow", mqtt.Result{})
		d.want(puback(1, 0, ""), puback(2, 0, ""))
	})
}

// TestNoMemory: a message that there is no memory for is read and dropped, through the small buffer
// that the connection has. With QoS 1 the device hears of it, in the words that its version has.
func TestNoMemory(t *testing.T) {
	// room is enough for the first step of a large payload alone, and for a small message.
	const room = 40 << 10
	for _, size := range []int{40 << 10, 100 << 10} {
		each(t, func(t *testing.T, r *rig, v packet.Version) {
			r.room = room
			d := r.open(v)
			large := strings.Repeat("x", size)
			d.send(message(0, "t", large), message(0, "t", "small"))
			d.stays()
			r.said("message "+v.String()+": dropped, Quota exceeded", "d: t small", "message "+v.String()+": accepted, Success")
			d.send(message(1, "t", large), message(2, "t", "behind it"))
			if v == v5 {
				d.want(puback(1, packet.QuotaExceeded, "RZ-RT-004"), puback(2, 0, ""))
				r.said("message 5.0: refused, Quota exceeded", "d: t behind it", "message 5.0: accepted, Success")
			} else {
				d.left()
				if got := r.noted(); got[0] != "message 3.1.1: refused, Quota exceeded" || got[len(got)-1] != "closed 3.1.1: denied, Quota exceeded" {
					t.Errorf("the server told its caller %q", got)
				}
			}
			if r.most > room {
				t.Errorf("%d bytes were held, of %d", r.most, room)
			}
		})
	}
	// The answers before it leave first, and that of 3.1.1 closes behind them.
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		end := r.slow("slow")
		r.room = room
		d := r.open(v)
		d.send(message(1, "slow", ""), message(2, "t", strings.Repeat("x", 50<<10)))
		d.stays()
		end("slow", mqtt.Result{})
		if v == v5 {
			d.want(puback(1, 0, ""), puback(2, packet.QuotaExceeded, "RZ-RT-004"))
		} else {
			d.left(puback(1, 0, ""))
		}
	})
}

// TestPayloadLimit: a payload above its limit is read and dropped without any memory, and the
// device goes on without it: it would be too large each time.
func TestPayloadLimit(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		r.lim.MaxPayloadBytes = 1000
		d := r.open(v)
		d.send(message(1, "t", strings.Repeat("x", 1000)))
		d.want(puback(1, 0, ""))
		r.noted()
		r.asked = nil
		d.send(message(2, "t", strings.Repeat("x", 1001)), message(0, "t", strings.Repeat("x", 1001)))
		if v == v5 {
			d.want(puback(2, packet.ImplementationSpecificError, "RZ-RT-003"))
			r.said("message 5.0: refused, Implementation specific error", "message 5.0: dropped, Implementation specific error")
		} else {
			d.want(puback(2, 0, ""))
			r.said("message 3.1.1: dropped, Implementation specific error", "message 3.1.1: dropped, Implementation specific error")
		}
		if len(r.asked) != 0 {
			t.Errorf("%d bytes were asked for", r.asked)
		}
		d.stays()
	})
}

// TestPacketTooLarge: a packet above the Maximum Packet Size ends the connection, and nothing of it is
// read behind its length. So does one whose fields alone are above their limit.
func TestPacketTooLarge(t *testing.T) {
	const reason = ": has more bytes than it may have"
	tests := []struct {
		name string
		sent string
		of   string
	}{
		{"a PUBLISH", "\x30\xff\xff\xff\x7f", "PUBLISH"},
		{"a topic", "\x30\x80\x60\x20\x00", "PUBLISH"},
		{"a SUBSCRIBE", "\x82\xff\xff\xff\x7f", "SUBSCRIBE"},
		{"a PINGREQ", "\xc0\xff\xff\xff\x7f", "PINGREQ"},
	}
	for _, tt := range tests {
		for _, v := range both() {
			bubble(t, tt.name+"/"+v.String(), func(t *testing.T, r *rig) {
				d := r.open(v)
				r.asked = nil
				d.raw(tt.sent)
				if v == v5 {
					d.left(disconnect(packet.PacketTooLarge, tt.of+reason))
				} else {
					d.left()
				}
				r.said("d ends: violated, Packet too large", "closed "+v.String()+": violated, Packet too large")
				if len(r.asked) != 0 {
					t.Errorf("%d bytes were asked for", r.asked)
				}
			})
		}
	}
}

// TestSessionPanics: a Session that panics fails that one call, and the Node goes on. Without the answer of
// Check nobody knows whether the device may go on, so its connection ends.
func TestSessionPanics(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.publish = func(context.Context, *mqtt.Message) mqtt.Result { panic("in Publish") }
		d := r.open(v)
		d.send(message(0, "t", ""))
		d.stays()
		d.send(message(1, "t", ""))
		if v == v5 {
			d.want(puback(1, packet.UnspecifiedError, ""))
			d.stays()
			r.said("d: t ", "panicked: in Publish", "message 5.0: dropped, Unspecified error", "d: t ", "panicked: in Publish", "message 5.0: refused, Unspecified error")
			return
		}
		d.left()
		r.said("d: t ", "panicked: in Publish", "message 3.1.1: dropped, Unspecified error", "d: t ", "panicked: in Publish", "message 3.1.1: refused, Unspecified error",
			"d ends: denied, Unspecified error", "closed 3.1.1: denied, Unspecified error")
	})
	for name, s := range map[string]*brittle{
		"Check":   {check: func() packet.ReasonCode { panic("in Check") }},
		"Reserve": {reserve: func(int64) (func(), bool) { panic("in Reserve") }},
		"release": {reserve: func(int64) (func(), bool) { return func() { panic("in release") }, true }},
		"End":     {end: func(mqtt.End) { panic("in End") }},
	} {
		bubble(t, name, func(_ *testing.T, r *rig) {
			how := "canceled, Unspecified error"
			r.srv = mqtt.New(mqtt.Config{Clock: r.clk, Handler: s, Hooks: mqtt.Hooks{
				Closed:   func(_ packet.Version, e mqtt.End) { r.end(); r.note("closed: " + said(e)) },
				Panicked: func(value any, _ []byte) { r.note(value.(string)) },
			}})
			d := r.dial(v5)
			d.send(connect(v5))
			_ = d.next()
			d.send(message(1, "t", "x"))
			switch name {
			case "Check":
				how = faulted
				d.left(disconnect(packet.UnspecifiedError, ""))
			case "Reserve":
				d.want(puback(1, packet.QuotaExceeded, "RZ-RT-004"))
			default:
				d.want(puback(1, 0, ""))
			}
			r.cancel()
			r.said("in "+name, "closed: "+how)
		})
	}
}

// TestFaultOfAnotherGoroutine: the hook hears of a panic as it was where it happened, also when the Session had to
// wait for that goroutine and goes on with its panic.
func TestFaultOfAnotherGoroutine(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		r.publish = func(context.Context, *mqtt.Message) mqtt.Result {
			goroutinetest.Caught(goroutinetest.Panic).Raise()
			return mqtt.Result{}
		}
		d := r.open(v5)
		d.send(message(1, "t", ""))
		d.want(puback(1, packet.UnspecifiedError, ""))
		r.said("d: t ", "panicked: "+goroutinetest.Value, "message 5.0: refused, Unspecified error")
		goroutinetest.Check(t, r.fault)
	})
}

// brittle is a Handler and its one Session, whose functions may be nil.
type brittle struct {
	check   func() packet.ReasonCode
	reserve func(int64) (func(), bool)
	end     func(mqtt.End)
}

func (b *brittle) Connect(context.Context, *mqtt.Connect) mqtt.Answer {
	return mqtt.Answer{Session: b}
}

func (b *brittle) Check() packet.ReasonCode {
	if b.check != nil {
		return b.check()
	}
	return packet.Success
}

func (b *brittle) Reserve(n int64) (func(), bool) {
	if b.reserve != nil {
		return b.reserve(n)
	}
	return nil, true
}

func (b *brittle) Publish(context.Context, *mqtt.Message) mqtt.Result { return mqtt.Result{} }

func (b *brittle) End(e mqtt.End) {
	if b.end != nil {
		b.end(e)
	}
}

// TestDeviceLeaves: a message that runs goes on when its device leaves, and the Session hears of the
// end behind it.
func TestDeviceLeaves(t *testing.T) {
	tests := []struct {
		name  string
		leave func(d *device)
		end   string
	}{
		{"with a DISCONNECT", func(d *device) { d.send(&packet.Disconnect{}) }, "disconnected, Success"},
		{"without one", func(d *device) { _ = d.conn.CloseWrite() }, "lost, Unspecified error"},
	}
	for _, tt := range tests {
		for _, v := range both() {
			bubble(t, tt.name+"/"+v.String(), func(t *testing.T, r *rig) {
				var canceled func() error
				done := make(chan struct{})
				r.publish = func(ctx context.Context, _ *mqtt.Message) mqtt.Result {
					canceled = ctx.Err
					<-done
					return mqtt.Result{}
				}
				d := r.open(v)
				d.send(message(1, "t", "x"))
				tt.leave(d)
				d.left()
				r.pass(time.Hour)
				r.said("d: t x")
				if err := canceled(); err != nil {
					t.Errorf("the message that runs is canceled: %v", err)
				}
				close(done)
				r.said("message "+v.String()+": accepted, Success", "d ends: "+tt.end, "closed "+v.String()+": "+tt.end)
			})
		}
	}
}
