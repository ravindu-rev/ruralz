// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// This file goes through the normative statements of MQTT 5.0 and of MQTT 3.1.1, which Appendix B of
// either lists: those that a server has to keep which takes messages and sends none, each with a
// check, and the others with the reason why they have no part here. The numbers are those of the
// standards without "MQTT-", and the words are ours.

// check checks that the server keeps a statement, on connections of version v.
type check func(r *rig, v packet.Version)

// statement is a rule that the server keeps.
type statement struct {
	// v5 and v311 are the numbers that it has in MQTT 5.0 and in 3.1.1, separated by spaces, "" where
	// a version does not have it.
	v5, v311 string
	rule     string
	check    check
	// but says where the server does something else than the standard has it, as
	// docs/architecture/07-multi-protocol.md "Embedded MQTT broker mode" says. The check has that too.
	but string
}

// statements returns the statements that the server keeps.
func statements() []statement {
	const malformed, violated = packet.MalformedPacket, packet.ProtocolError
	willQoS := all(
		turnsAway(malformed, 0x1e, "<d>{}<gone><bye>"),
		turnsAway(packet.QoSNotSupported, 0x16, "<d>{}<gone><bye>"),
		func(r *rig, v packet.Version) {
			for _, flags := range []byte{0x06, 0x0e} {
				d := r.dial(v)
				d.raw(hello(v, flags, "<d>{}<gone><bye>"))
				d.welcome()
			}
		},
	)
	faults := all(breaks(malformed, "\x00", "\x82\x00\x01{}<a>"), breaks(violated, "\xd0", "\x40\x00\x01"))
	return []statement{
		// Data types and the fixed header.
		{
			"1.5.4-1", "1.5.3-1", "a text is well-formed UTF-8",
			breaks(malformed, "\x30<a\xff>{}", "\x30<\xed\xa0\x80>{}", "\x30<\xc0\xaf>{}"), "",
		},
		{
			"1.5.4-2 4.7.3-2", "1.5.3-2 4.7.3-2", "a text has no null character",
			breaks(malformed, "\x30<a\x00b>{}", "\x82\x00\x01{}<\x00>\x00", "\xa2\x00\x01{}<\x00>"), "",
		},
		{
			"1.5.4-3 4.7.3-4", "1.5.3-3 4.7.3-4", "a topic stays as the device wrote it",
			topics("\ufeffa", "a\ufeffb", "e\u0301", "\u00e9", "a//b", "A b/", "$SYS/a"), "",
		},
		{"4.7.3-3", "4.7.3-3", "a topic has up to 65535 bytes", topics(strings.Repeat("a", math.MaxUint16)), ""},
		{"1.5.5-1", "", "a length has no more bytes than it needs", breaks(malformed, "\x30<t>\x80\x00"), ""},
		{
			"1.5.7-1", "", "the name and the value of a User Property are texts",
			breaks(malformed, "\x30<t>{\x26<\xff><>}", "\x30<t>{\x26<><\x00>}"), "",
		},
		{
			"2.1.3-1 3.6.1-1 3.8.1-1 3.10.1-1 3.14.1-1 3.15.1-1", "2.2.2-1 2.2.2-2 3.6.1-1 3.8.1-1 3.10.1-1 3.14.1-1",
			"a reserved flag is as it has to be",
			breaks(malformed, "\xc1", "\x60\x00\x01", "\x80\x00\x01{}<a>\x00", "\xa0\x00\x01{}<a>", "\xe1", "\xf1"), "",
		},
		{"2.2.1-2", "2.3.1-5", "a message with QoS 0 has no packet identifier", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.raw(form(v, "\x30<t>{}\x00\x07"))
			r.said("d: t \x00\x07", "message "+v.String()+": accepted, Success")
		}, ""},
		{"2.2.1-3", "2.3.1-1 2.3.1-2", "a packet identifier is not 0, and not in use", all(
			breaks(violated, "\x32<t>\x00\x00{}", "\x82\x00\x00{}<a>\x00", "\xa2\x00\x00{}<a>"),
			func(r *rig, v packet.Version) {
				end := r.slow("t")
				d := r.open(v)
				d.send(message(1, "t", ""), message(1, "u", ""))
				synctest.Wait()
				end("t", mqtt.Result{})
				if v == v5 {
					d.want(puback(1, packet.Success, ""), puback(1, packet.PacketIdentifierInUse, ""))
				} else {
					d.left()
				}
			},
		), ""},
		{"", "2.3.1-3", "a message that comes again has its packet identifier", func(r *rig, v packet.Version) {
			end := r.slow("t")
			d := r.open(v)
			again := message(1, "t", "")
			again.Dup = true
			d.send(message(1, "t", ""), again)
			r.said("d: t ")
			end("t", mqtt.Result{})
			d.want(puback(1, packet.Success, ""))
		}, ""},
		{"2.2.1-5 2.2.1-6 3.8.4-2 3.10.4-5", "2.3.1-6 2.3.1-7 3.8.4-2 3.10.4-4", "an answer has the packet identifier of what it answers", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.send(message(0x1234, "t", ""))
			d.want(puback(0x1234, packet.Success, ""))
			d.send(&packet.Ack{Of: packet.TypePubrel, ID: 0x1235})
			d.want(pubcomp(v, 0x1235))
			d.send(&packet.Subscribe{ID: 0x1236, Filters: filters("a")})
			d.want(suback(v, 0x1236, packet.ImplementationSpecificError))
			d.send(&packet.Unsubscribe{ID: 0x1237, Filters: unfilters("a")})
			d.want(unsuback(v, 0x1237, 1))
		}, ""},
		{"2.2.2-1", "", "a packet without properties says that their length is 0", all(
			breaks(malformed, "\x30<t>"),
			func(r *rig, v packet.Version) {
				d := r.open(v)
				d.send(&packet.Unsubscribe{ID: 5, Filters: unfilters("a")})
				synctest.Wait()
				if got, _ := d.conn.take(); got != "\xb0\x04\x00\x05\x00\x11" {
					r.t.Errorf("the UNSUBACK is %q", got)
				}
			},
		), ""},

		// CONNECT.
		{"3.1.0-1", "3.1.0-1", "the first packet is a CONNECT", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.raw(form(v, "\x30<t>{}"))
			d.left()
			r.said("failed unknown: violated, Protocol Error")
		}, ""},
		{"3.1.0-2", "3.1.0-2", "there is one CONNECT", breaks(violated, "\x10<MQTT>\x04\x02\x00\x0a<d>"), ""},
		{"3.1.2-1", "3.1.2-1", "the protocol is MQTT", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.raw(form(v, "\x10<HTTP>\x05\x02\x00\x0a{}<d>"))
			d.left()
			r.said("failed unknown: violated, Unsupported Protocol Version")
		}, ""},
		{"3.1.2-2", "3.1.2-2", "a version that there is not is refused", func(r *rig, v packet.Version) {
			level := map[packet.Version]string{v5: "\x06", v311: "\x03"}[v]
			d := r.dial(v)
			d.raw(form(v, "\x10<MQTT>"+level+"\x02\x00\x0a{}<d>"))
			d.refused(packet.UnsupportedProtocolVersion)
		}, ""},
		{"3.1.2-3", "3.1.2-3", "the reserved flag of a CONNECT is 0", turnsAway(malformed, 0x03, "<d>"), ""},
		{"3.1.2-4", "3.1.2-6 3.2.2-1", "a clean start begins a new session", starts(true), ""},
		{"3.1.2-6 3.1.4-4 3.2.2-2 3.2.2-3 4.1.0-2", "3.1.4-3 3.2.2-2 3.2.2-3", "a device hears that there was no session", starts(false), ""},
		{
			"", "3.1.2-4", "a device that wants to go on with a session", starts(false),
			"nothing of a session is kept for the next connection, whose CONNACK says so",
		},
		{"3.1.2-7 3.1.2-8 3.1.2-14", "3.1.2-8 3.1.2-16", "the Will Message runs when a device is gone", all(
			func(r *rig, v packet.Version) {
				d := r.open(v, willed)
				d.conn.lose()
				r.said("d, will: gone bye", "message "+v.String()+": accepted, Success", "d ends: lost, Unspecified error", "closed "+v.String()+": lost, Unspecified error")
			},
			func(r *rig, v packet.Version) {
				d := r.open(v, willed)
				r.conn.Drain(packet.AdministrativeAction)
				d.ends(packet.AdministrativeAction)
				r.said("message "+v.String()+": dropped, Administrative action", "d ends: shutdown, Administrative action", "closed "+v.String()+": shutdown, Administrative action")
			},
		), "it is dropped when the Node ended the connection"},
		{"3.1.2-9", "3.1.2-9", "a Will Message is there where its flag is", turnsAway(malformed, 0x06, "<d>", "<d>{}<gone>"), ""},
		{"3.1.2-10 3.14.4-3", "3.1.2-10 3.14.4-3", "a DISCONNECT takes the Will Message back", func(r *rig, v packet.Version) {
			d := r.open(v, willed)
			d.send(&packet.Disconnect{})
			d.left()
			r.said("d ends: disconnected, Success", "closed "+v.String()+": disconnected, Success")
		}, ""},
		{"", "3.1.2-12", "a device without a Will Message leaves none", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.conn.lose()
			r.said("d ends: lost, Unspecified error", "closed "+v.String()+": lost, Unspecified error")
		}, ""},
		{"3.1.2-11 3.1.2-13", "3.1.2-11 3.1.2-13 3.1.2-15", "there is no QoS and no retain flag of no Will Message", all(
			turnsAway(violated, 0x0a, "<d>"), turnsAway(violated, 0x22, "<d>"),
		), ""},
		{"3.1.2-12 3.2.2-12", "", "a Will Message has QoS 0 or 1", willQoS, ""},
		{"", "3.1.2-14", "a Will Message has QoS 0 or 1", willQoS, "it may have QoS 2 too, for which the connection closes"},
		{"3.1.2-15 3.2.2-13", "", "a Will Message that is to be retained is refused", turnsAway(packet.RetainNotSupported, 0x26, "<d>{}<gone><bye>"), ""},
		{"", "3.1.2-17", "a Will Message that is to be retained", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.raw(hello(v, 0x26, "<d>{}<gone><bye>"))
			d.welcome()
			d.conn.lose()
			if got := r.noted(); !slices.Contains(got, "d, will: gone bye") {
				r.t.Errorf("the server told its caller %q", got)
			}
		}, "it runs as any other: nothing is retained, which 3.1.1 has no way to say"},
		{
			"3.1.2-16 3.1.2-17 3.1.2-18 3.1.2-19", "3.1.2-18 3.1.2-19 3.1.2-20 3.1.2-21", "a name and a password are there where their flags are",
			all(turnsAway(malformed, 0x02, "<d><user>"), turnsAway(malformed, 0x82, "<d>", "<d><user><pass>"), turnsAway(malformed, 0xc2, "<d><user>")), "",
		},
		{"", "3.1.2-22", "a password has a name", turnsAway(violated, 0x42, "<d><pass>"), ""},
		{"3.1.2-22 3.2.2-22", "3.1.2-24", "a device that is silent for one and a half times its keep alive is gone", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.send(connect(v, func(c *packet.Connect) { c.KeepAlive = 10 }))
			if ack := d.welcome(); ack.Properties.Has(packet.ServerKeepAlive) {
				r.t.Errorf("the server has another keep alive: %s", show(ack))
			}
			r.pass(15*time.Second - 1)
			d.stays()
			r.pass(15*time.Second - 1)
			d.want()
			r.pass(1)
			d.ends(packet.KeepAliveTimeout)
		}, ""},
		{"3.1.2-24 3.2.2-19 3.4.2-2 3.9.2-1 3.14.2-3", "", "no packet is larger than the device takes, which has no reason then", func(r *rig, v packet.Version) {
			// The CONNACK of a connection has as many bytes.
			small := func(c *packet.Connect) { c.Properties = properties(number(packet.MaximumPacketSize, 31)) }
			reason := strings.Repeat("r", 31)
			r.publish = func(context.Context, *mqtt.Message) mqtt.Result {
				return mqtt.Result{Code: packet.NotAuthorized, Reason: reason}
			}
			d := r.open(v, small)
			d.send(message(1, "t", ""), &packet.Subscribe{ID: 2, Filters: filters("a")})
			d.wantToo(puback(1, packet.NotAuthorized, ""), &packet.Suback{ID: 2, Codes: make83(1)})
			d.raw(form(v, "\x30<#>{}"))
			d.left(disconnect(packet.ProtocolError, ""))
			r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer {
				return mqtt.Answer{Code: packet.NotAuthorized, Reason: reason}
			}
			d = r.dial(v)
			d.send(connect(v, small))
			d.left(connack(packet.NotAuthorized, ""))
		}, ""},
		{"3.1.2-28 4.12.0-6", "", "a CONNACK has no Response Information and no Authentication Method", func(r *rig, v packet.Version) {
			for asked := range uint32(2) {
				d := r.dial(v)
				d.send(connect(v, func(c *packet.Connect) { c.Properties = properties(number(packet.RequestResponseInformation, asked)) }))
				if ack := d.welcome(); ack.Properties.Has(packet.ResponseInformation) || ack.Properties.Has(packet.AuthenticationMethod) {
					r.t.Errorf("the CONNACK is %s", show(ack))
				}
			}
		}, ""},
		{"3.1.2-29", "", "a device that wants no reasons has them with a CONNACK or a DISCONNECT alone", func(r *rig, v packet.Version) {
			r.publish = func(context.Context, *mqtt.Message) mqtt.Result {
				return mqtt.Result{Code: packet.NotAuthorized, Reason: "RZ-AUTH-010"}
			}
			d := r.open(v, func(c *packet.Connect) { c.Properties = properties(number(packet.RequestProblemInformation, 0)) })
			d.send(message(1, "t", ""), &packet.Subscribe{ID: 2, Filters: filters("a")})
			d.wantToo(puback(1, packet.NotAuthorized, ""), &packet.Suback{ID: 2, Codes: make83(1)})
			d.raw(form(v, "\x31<t>{}"))
			d.left(disconnect(packet.RetainNotSupported, "PUBLISH: is to be retained"))
		}, ""},
		{"3.1.3-1 3.1.3-3", "3.1.3-1 3.1.3-3", "the fields of a CONNECT have their order, and the Client Identifier is the first", all(
			turnsAway(malformed, 0x02, ""),
			func(r *rig, v packet.Version) {
				var got mqtt.Connect
				r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer { got = *c; return mqtt.Answer{} }
				d := r.dial(v)
				d.raw(hello(v, 0xce, "<d>{}<gone><bye><user><pass>"))
				d.welcome()
				if got.ClientID != "d" || got.Will == nil || got.Will.Topic != "gone" || string(got.Will.Payload) != "bye" || got.UserName != "user" || got.Password != "pass" {
					r.t.Errorf("the Handler gets %+v", got)
				}
			},
		), ""},
		{"3.1.3-2 3.1.4-3", "3.1.3-2 3.1.4-2", "a device that connects again ends its earlier connection", func(r *rig, v packet.Version) {
			first, other := r.open(v), r.open(v, named("other"))
			second := r.open(v)
			first.ends(packet.SessionTakenOver)
			second.stays()
			other.stays()
		}, ""},
		{"3.1.3-4 3.1.3-11 3.1.3-12", "3.1.3-4 3.1.3-10 3.1.3-11", "the Client Identifier, the topic of a Will Message and a name are texts", all(
			turnsAway(malformed, 0x02, "<\xff>"), turnsAway(malformed, 0x06, "<d>{}<\xff><bye>"), turnsAway(malformed, 0x82, "<d><\xff>"),
		), ""},
		{"3.1.3-5", "3.1.3-5", "a Client Identifier may have 1 to 23 letters and digits", func(r *rig, v packet.Version) {
			for _, id := range []string{"0", "0123456789abcdefghijklm", "nopqrstuvwxyzABCDEFGHIJ", "KLMNOPQRSTUVWXYZ"} {
				r.open(v, named(id))
			}
		}, ""},
		{"3.1.3-6 3.1.3-7 3.2.2-16", "3.1.3-6", "a device without a Client Identifier gets one of its own", func(r *rig, v packet.Version) {
			var made []string
			r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
				made = append(made, c.ClientID)
				return mqtt.Answer{Key: c.ClientID}
			}
			for i := range 2 {
				d := r.dial(v)
				d.raw(hello(v, 0x02, "<>"))
				ack := d.welcome()
				if id, told := ack.Properties.Text(packet.AssignedClientIdentifier); told != (v == v5) || told && id != made[i] {
					r.t.Errorf("the device that is %q hears that it is %q", made[i], id)
				}
				defer d.stays()
			}
			if made[0] == "" || made[0] == made[1] {
				r.t.Errorf("the devices are %q", made)
			}
		}, ""},
		{"", "3.1.3-7 3.1.3-8", "a device without a Client Identifier has a clean start", turnsAway(packet.ClientIdentifierNotValid, 0x00, "<>"), ""},
		{"3.1.3-8", "3.1.3-9", "a Client Identifier that may not be is refused", rejects(packet.ClientIdentifierNotValid), ""},
		{"3.1.3-10 3.3.2-4 3.3.2-15 3.3.2-16 3.3.2-17 3.3.2-18 3.3.2-20", "", "the properties of a message stay as the device wrote them", func(r *rig, v packet.Version) {
			user := func(name, value string) func(*packet.Properties) {
				return func(p *packet.Properties) { p.AddUser(name, value) }
			}
			wrote := properties(
				user("b", "1"), number(packet.PayloadFormatIndicator, 1), text(packet.ResponseTopic, "answers"), user("a", "2"),
				text(packet.CorrelationData, "\x00\xff"), text(packet.ContentType, "text/plain"), user("b", "3"),
			)
			got := 0
			r.publish = func(_ context.Context, m *mqtt.Message) mqtt.Result {
				if got++; m.Properties != wrote {
					r.t.Errorf("the Session gets %+v, want %+v", m.Properties, wrote)
				}
				return mqtt.Result{}
			}
			d := r.open(v, willed, func(c *packet.Connect) { c.Will.Properties = wrote })
			d.send(&packet.Publish{Topic: "t", Properties: wrote})
			synctest.Wait()
			d.conn.lose()
			if synctest.Wait(); got != 2 {
				r.t.Errorf("%d messages came, want the message and the Will Message", got)
			}
		}, ""},
		{"3.1.4-1", "3.1.4-1", "a CONNECT that is none closes the connection", turnsAway(malformed, 0x02, "<d>more", "<d"), ""},
		{"3.1.4-2 3.2.2-6 3.2.2-7 3.14.0-1", "3.2.2-4 3.2.2-5", "a device that may not connect hears so, and nothing else", rejects(packet.NotAuthorized), ""},
		{"3.1.4-5 3.2.0-1 3.2.0-2", "3.1.4-4 3.2.0-1", "a device that may connect hears so first, and once", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.send(connect(v), &packet.Pingreq{})
			d.welcome()
			d.want(&packet.Pingresp{})
			d.stays()
		}, ""},
		{"3.1.4-6", "3.1.4-5", "nothing behind a CONNECT that is refused is taken", func(r *rig, v packet.Version) {
			r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { return mqtt.Answer{Code: packet.NotAuthorized} }
			d := r.dial(v)
			d.send(connect(v), message(1, "t", ""))
			d.refused(packet.NotAuthorized)
			r.said("connect d", "failed "+v.String()+": denied, Not authorized")
		}, ""},

		// CONNACK.
		{"3.2.2-1", "", "the reserved flags of a CONNACK are 0", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.send(connect(v))
			synctest.Wait()
			if got, _ := d.conn.take(); len(got) < 4 || got[0] != 0x20 || got[2] != 0 {
				r.t.Errorf("the CONNACK is %q", got)
			}
		}, ""},
		{"", "3.2.2-6", "a device that is refused for what no return code says hears nothing", rejects(packet.ImplementationSpecificError), ""},
		{"3.2.2-8 3.4.2-1 3.14.2-1", "", "a packet has a reason code of its own", func(r *rig, v packet.Version) {
			r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { return mqtt.Answer{Code: packet.ServerShuttingDown} }
			d := r.dial(v)
			d.send(connect(v))
			d.refused(packet.UnspecifiedError)
			r.answer = nil
			r.publish = func(context.Context, *mqtt.Message) mqtt.Result { return mqtt.Result{Code: packet.ServerBusy} }
			d = r.open(v)
			d.send(message(1, "t", ""))
			d.want(puback(1, packet.UnspecifiedError, ""))
			r.conn.Drain(packet.BadUserNameOrPassword)
			d.ends(packet.UnspecifiedError)
		}, ""},
		{"3.2.2-9", "", "the CONNACK says that there is no QoS 2", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.send(connect(v))
			if n, ok := d.welcome().Properties.Number(packet.MaximumQoS); !ok || n != 1 {
				r.t.Errorf("the Maximum QoS is %d, %v", n, ok)
			}
		}, ""},
		{"3.2.2-11", "", "there is no message with QoS 2", breaks(packet.QoSNotSupported, "\x34<t>\x00\x01{}"), ""},
		{"3.2.2-14", "", "there is no message that is to be retained", breaks(packet.RetainNotSupported, "\x31<t>{}", "\x33<t>\x00\x01{}"), ""},
		{"3.2.2-15", "", "there is no packet above the Maximum Packet Size", func(r *rig, v packet.Version) {
			r.lim.MaxPayloadBytes, r.lim.MaxHeaderBytes = 100, 100
			d := r.open(v)
			d.raw(form(v, "\x30<t>{}"+strings.Repeat("x", 193)))
			r.said("message 5.0: dropped, Implementation specific error")
			breaks(packet.PacketTooLarge, "\x30<t>{}"+strings.Repeat("x", 194))(r, v)
		}, ""},
		{
			"3.2.2-17 3.2.2-18 3.3.2-8 3.3.2-9", "", "there is no topic alias",
			breaks(packet.TopicAliasInvalid, "\x30<t>{\x23\x00\x00}", "\x30<t>{\x23\x00\x01}", "\x30<>{\x23\x00\x01}"), "",
		},

		// PUBLISH and its answers.
		{"3.3.1-2 4.3.1-1", "3.3.1-2 4.3.1-1", "a message with QoS 0 does not come again", breaks(violated, "\x38<t>{}"), ""},
		{"3.3.1-4", "3.3.1-4", "there is no QoS 3", breaks(malformed, "\x36<t>\x00\x01{}"), ""},
		{"", "3.3.1-5 3.3.1-10", "a message that is to be retained", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.raw(form(v, "\x31<t>hi") + form(v, "\x33<t>\x00\x01"))
			d.want(puback(1, packet.Success, ""))
			r.saidToo("d: t hi", "d: t ", "message 3.1.1: accepted, Success", "message 3.1.1: accepted, Success")
		}, "it runs as any other: nothing is retained, which 3.1.1 has no way to say"},
		{"3.3.2-1", "3.3.2-1", "a message has a topic, which is a text", breaks(malformed, "\x30", "\x30\x00\x04t{}", "\x30<\xff>{}"), ""},
		{"3.3.2-2 4.7.0-1", "3.3.2-2 4.7.1-1", "a topic has no wildcard", breaks(violated, "\x30<a/+/b>{}", "\x30<a/#>{}"), ""},
		{"3.3.2-13 3.3.2-14 3.3.2-19", "", "the Response Topic is a topic, and the Content Type a text", all(
			breaks(malformed, "\x30<t>{\x08<\xff>}", "\x30<t>{\x03<\xff>}"), breaks(violated, "\x30<t>{\x08<a/#>}"),
		), ""},
		{"3.3.4-1 4.3.2-4 4.3.2-5", "4.3.2-2", "a message with QoS 1 has a PUBACK, and is a new one after that", func(r *rig, v packet.Version) {
			d := r.open(v)
			again := message(1, "u", "")
			again.Dup = true
			for _, p := range []*packet.Publish{message(1, "t", ""), again, message(0, "v", "")} {
				if d.send(p); p.ID != 0 {
					d.want(puback(1, packet.Success, ""))
				}
				r.said("d: "+p.Topic+" ", "message "+v.String()+": accepted, Success")
			}
			d.want()
		}, ""},
		{"", "3.3.4-1 4.3.3-2", "a message with QoS 2", func(r *rig, v packet.Version) {
			breaks(packet.QoSNotSupported, "\x34<t>\x00\x01")(r, v)
			d := r.open(v)
			d.send(&packet.Ack{Of: packet.TypePubrel, ID: 7})
			d.want(pubcomp(v, 7))
		}, "the connection closes over it, as 3.1.1 has no other answer: a PUBREL alone has its PUBCOMP"},
		{"3.3.4-6", "", "a device sends no Subscription Identifier", breaks(violated, "\x30<t>{\x0b\x01}"), ""},
		{"3.3.4-7", "", "a device sends no more messages than the Receive Maximum", func(r *rig, v packet.Version) {
			r.lim.ReceiveMaximum = 1
			end := r.slow("t")
			d := r.open(v)
			d.send(message(1, "t", ""), message(2, "u", ""))
			d.ends(packet.ReceiveMaximumExceeded)
			end("t", mqtt.Result{})
			r.said("d: t ", "message 5.0: accepted, Success", "d ends: violated, Receive Maximum exceeded", "closed 5.0: violated, Receive Maximum exceeded")
		}, ""},
		{"", "3.3.5-2", "a message that is not allowed has the PUBACK of any other", func(r *rig, v packet.Version) {
			r.publish = func(context.Context, *mqtt.Message) mqtt.Result { return mqtt.Result{Code: packet.NotAuthorized} }
			d := r.open(v)
			d.send(message(1, "t", ""))
			d.want(puback(1, packet.Success, ""))
			r.said("d: t ", "message 3.1.1: dropped, Not authorized")
		}, ""},
		{"3.7.2-1 4.3.3-11", "", "a PUBREL has its PUBCOMP", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.send(&packet.Ack{Of: packet.TypePubrel, ID: 7})
			d.want(pubcomp(v, 7))
		}, ""},

		// SUBSCRIBE, UNSUBSCRIBE and PINGREQ.
		{"3.8.3-1 3.10.3-1", "3.8.3-1 3.10.3-1", "a topic filter is a text", breaks(malformed, "\x82\x00\x01{}<\xff>\x00", "\xa2\x00\x01{}<\xff>"), ""},
		{"3.8.3-2 3.10.3-2", "3.8.3-3 3.10.3-2", "there is a topic filter at least", breaks(violated, "\x82\x00\x01{}", "\xa2\x00\x01{}"), ""},
		{"3.8.3-4", "", "a Shared Subscription has no No Local option", breaks(violated, "\x82\x00\x01{}<$share/g/a>\x04"), ""},
		{"3.8.3-5", "", "a reserved subscription option is 0", breaks(malformed, "\x82\x00\x01{}<a>\x40"), ""},
		{"", "3.8.3-4", "a reserved bit of a subscription is 0, and its QoS 0, 1 or 2", breaks(malformed, "\x82\x00\x01<a>\x40", "\x82\x00\x01<a>\x03"), ""},
		{
			"3.2.2-10 3.8.4-1 3.8.4-5 3.8.4-6 3.8.4-7 3.9.3-1 3.9.3-2", "3.8.3-2 3.8.4-1 3.8.4-4 3.8.4-5 3.9.3-1 3.9.3-2",
			"a SUBSCRIBE has one SUBACK, which refuses each filter in its place",
			func(r *rig, v packet.Version) {
				d := r.open(v)
				d.raw(form(v, "\x82\x00\x05{}<a>\x00<#>\x01<$share/g/a>\x02"))
				d.want(suback(v, 5, packet.ImplementationSpecificError, packet.WildcardSubscriptionsNotSupported, packet.SharedSubscriptionsNotSupported))
				d.stays()
			}, "",
		},
		{"3.10.4-4 3.10.4-6 3.11.3-1 3.11.3-2", "3.10.4-5 3.10.4-6", "an UNSUBSCRIBE has one UNSUBACK, though there is no subscription", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.send(&packet.Unsubscribe{ID: 5, Filters: unfilters("a", "#", "b")})
			d.want(unsuback(v, 5, 3))
			d.stays()
		}, ""},
		{"3.12.4-1", "3.12.4-1", "a PINGREQ has its PINGRESP", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.send(&packet.Pingreq{}, &packet.Pingreq{})
			d.want(&packet.Pingresp{}, &packet.Pingresp{})
		}, ""},

		// DISCONNECT, AUTH and how the server behaves.
		{"3.14.2-2", "", "a DISCONNECT of the server has no Session Expiry Interval", func(r *rig, v packet.Version) {
			d := r.open(v, func(c *packet.Connect) { c.Properties = properties(number(packet.SessionExpiryInterval, 60)) })
			r.conn.Drain(packet.ServerShuttingDown)
			d.left(disconnect(packet.ServerShuttingDown, ""))
		}, ""},
		{"3.14.4-1 3.14.4-2 4.13.2-1", "", "the server sends nothing behind its DISCONNECT, and closes", func(r *rig, v packet.Version) {
			end := r.slow("t")
			d := r.open(v)
			d.send(message(1, "t", ""))
			d.raw(form(v, "\x31<t>{}"))
			d.want(disconnect(packet.RetainNotSupported, "PUBLISH: is to be retained"))
			end("t", mqtt.Result{})
			d.left()
		}, ""},
		{"", "3.14.4-1 3.14.4-2", "nothing behind a DISCONNECT of the device is taken", func(r *rig, v packet.Version) {
			d := r.open(v)
			d.send(&packet.Disconnect{}, message(1, "t", ""))
			d.left()
			r.said("d ends: disconnected, Success", "closed 3.1.1: disconnected, Success")
		}, ""},
		{"4.1.0-1", "4.1.0-1 4.1.0-2", "what is in hand stays as long as the connection is open", func(r *rig, v packet.Version) {
			end := r.slow("t")
			d := r.open(v)
			d.send(message(1, "t", ""))
			for range 60 {
				r.pass(time.Minute)
				d.stays()
			}
			end("t", mqtt.Result{})
			d.want(puback(1, packet.Success, ""))
		}, ""},
		{"4.2.0-1", "7.0.0-2 7.1.1-1", "a stream of bytes is all that a device needs", func(r *rig, v packet.Version) {
			d := r.dial(v)
			for _, b := range []byte(hello(v, 0x02, "<d>") + form(v, "\x32<t>\x00\x01{}hi")) {
				d.raw(string([]byte{b}))
				synctest.Wait()
			}
			d.welcome()
			d.want(puback(1, packet.Success, ""))
		}, ""},
		{"4.6.0-2", "4.6.0-2", "the PUBACKs have the order of the messages", func(r *rig, v packet.Version) {
			end := r.slow("t", "u")
			d := r.open(v)
			d.send(message(1, "t", ""), message(2, "u", ""))
			end("u", mqtt.Result{})
			d.want()
			end("t", mqtt.Result{})
			d.want(puback(1, packet.Success, ""), puback(2, packet.Success, ""))
		}, ""},
		{"4.7.1-1 4.7.1-2", "4.7.1-2 4.7.1-3", "a wildcard of a topic filter has a level of its own, and # the last one", breaks(
			violated, "\x82\x00\x01{}<a/b#>\x00", "\x82\x00\x01{}<a/#/b>\x00", "\x82\x00\x01{}<a+>\x00", "\xa2\x00\x01{}<#/>",
		), ""},
		{"4.7.3-1", "4.7.3-1", "a topic and a topic filter have a character at least", breaks(violated, "\x30<>{}", "\x82\x00\x01{}<>\x00", "\xa2\x00\x01{}<>"), ""},
		{"4.8.2-1 4.8.2-2", "", "the filter of a Shared Subscription has a name and a filter", breaks(
			violated, "\x82\x00\x01{}<$share/>\x00", "\x82\x00\x01{}<$share//a>\x00", "\x82\x00\x01{}<$share/g>\x00", "\x82\x00\x01{}<$share/g+/a>\x00",
		), ""},
		{"4.9.0-3", "", "a device that may send no more messages has its other answers", func(r *rig, v packet.Version) {
			r.lim.ReceiveMaximum = 1
			end := r.slow("t")
			d := r.open(v)
			d.send(message(1, "t", ""))
			d.stays()
			d.send(&packet.Subscribe{ID: 2, Filters: filters("a")}, &packet.Unsubscribe{ID: 3, Filters: unfilters("a")})
			d.want(suback(v, 2, packet.ImplementationSpecificError), unsuback(v, 3, 1))
			end("t", mqtt.Result{})
			d.want(puback(1, packet.Success, ""))
		}, ""},
		{"4.12.0-1", "", "an Authentication Method is refused", func(r *rig, v packet.Version) {
			d := r.dial(v)
			d.raw(form(v, "\x10<MQTT>\x05\x02\x00\x0a{\x15<SCRAM-SHA-256>}<d>"))
			d.refused(packet.BadAuthenticationMethod)
		}, ""},
		{"4.12.0-7 4.12.1-1", "", "there is no AUTH", breaks(violated, "\xf0\x18{\x15<M>}", "\xf0\x19{\x15<M>}"), ""},
		{
			"4.13.1-1", "", "a fault closes the connection", faults,
			"a SUBSCRIBE for what the CONNACK excludes is refused in its SUBACK, and the connection stays",
		},
		{"", "4.8.0-1", "a fault closes the connection", faults, ""},
		{"", "4.8.0-2", "a message that has to come again closes the connection", func(r *rig, v packet.Version) {
			r.publish = func(context.Context, *mqtt.Message) mqtt.Result { return mqtt.Result{Code: packet.QuotaExceeded} }
			d := r.open(v)
			d.send(message(0, "t", ""))
			d.stays()
			d.send(message(1, "t", ""))
			d.left()
		}, "one with QoS 0 is dropped, and the connection stays: the device does not send it again"},
	}
}

// apart is the statements that have no part here, for one reason.
type apart struct{ v5, v311, why string }

// others returns the statements that have no part here.
func others() []apart {
	return []apart{
		{
			"3.1.2-20 3.1.2-21 3.1.2-30 3.2.2-4 3.2.2-5 3.2.2-21 3.3.1-1 3.3.4-8 4.3.2-1 4.3.2-2 4.3.2-3 4.4.0-2 4.5.0-2 4.6.0-1 4.6.0-3 4.6.0-4 4.9.0-1 4.9.0-2 4.12.0-3",
			"3.1.2-23 3.3.1-1 4.3.2-1 4.5.0-2 4.6.0-1 4.6.0-3 4.6.0-4 7.1.2-1",
			"it is for the device to keep, and the server cannot see whether it does",
		},
		{
			"2.2.1-4 3.1.2-25 3.1.2-26 3.1.2-27 3.3.1-3 3.3.1-9 3.3.1-10 3.3.1-11 3.3.1-12 3.3.1-13 3.3.2-3 3.3.2-5 3.3.2-6 3.3.2-10 3.3.2-11 " +
				"3.3.4-2 3.3.4-3 3.3.4-4 3.3.4-5 3.3.4-9 3.3.4-10 3.8.3-3 3.8.4-3 3.8.4-4 3.8.4-8 3.10.4-1 3.10.4-2 3.10.4-3 4.5.0-1 4.6.0-5 4.6.0-6 " +
				"4.7.2-1 4.8.2-3 4.8.2-4 4.8.2-5 4.8.2-6",
			"2.3.1-4 3.1.2-5 3.3.1-3 3.3.1-6 3.3.1-8 3.3.1-9 3.3.2-3 3.3.5-1 3.8.4-3 3.8.4-6 3.10.4-1 3.10.4-2 3.10.4-3 4.5.0-1 4.6.0-5 4.6.0-6 4.7.2-1",
			"there are no subscriptions, and the server sends no message",
		},
		{"3.1.2-5 3.1.2-23 3.1.3-9 4.4.0-1", "4.4.0-1", "no session outlives its connection, which a CONNACK of 5.0 says"},
		{"3.3.1-5 3.3.1-6 3.3.1-7 3.3.1-8", "3.1.2-7 3.3.1-7 3.3.1-11 3.3.1-12", "nothing is retained, so there is nothing to replace or to remove"},
		{"3.3.2-7 3.3.2-12", "", "there is no topic alias, which a CONNACK says"},
		{
			"3.5.2-1 3.5.2-2 3.5.2-3 3.6.2-1 3.6.2-2 3.6.2-3 4.3.3-1 4.3.3-2 4.3.3-3 4.3.3-4 4.3.3-5 4.3.3-6 4.3.3-7 4.3.3-8 4.3.3-9 4.3.3-10 4.3.3-12 4.3.3-13",
			"4.3.3-1", "there is no QoS 2, so the server sends no PUBREC and no PUBREL",
		},
		{"3.2.2-20 3.4.2-3 3.7.2-2 3.7.2-3 3.9.2-2 3.11.2-1 3.11.2-2 3.14.2-4", "", "the server sends the packet without that property, whatever its size"},
		{"3.15.2-1 3.15.2-2 3.15.2-3 4.12.0-2 4.12.0-4 4.12.0-5 4.12.1-2", "", "the server sends no AUTH: a CONNECT with an Authentication Method is refused"},
		{"6.0.0-1 6.0.0-2 6.0.0-3 6.0.0-4", "6.0.0-1 6.0.0-2 6.0.0-3 6.0.0-4", "a listener has TCP and TLS, and no WebSocket"},
		{"", "7.0.0-1", "the server connects to no other server"},
	}
}

// sections5 and sections311 say how many statements each section of a standard has. Two numbers of 3.1.1
// are misprinted in it: what it calls 3.1.2.7 and 3-8.3-4 is 3.1.2-7 and 3.8.3-4 here. 5.0 has no
// 2.2.1-1.
const (
	sections5 = "1.5.4:3 1.5.5:1 1.5.7:1 2.1.3:1 2.2.1:6 2.2.2:1 3.1.0:2 3.1.2:30 3.1.3:12 3.1.4:6 3.2.0:2 3.2.2:22 3.3.1:13 3.3.2:20 3.3.4:10 " +
		"3.4.2:3 3.5.2:3 3.6.1:1 3.6.2:3 3.7.2:3 3.8.1:1 3.8.3:5 3.8.4:8 3.9.2:2 3.9.3:2 3.10.1:1 3.10.3:2 3.10.4:6 3.11.2:2 3.11.3:2 3.12.4:1 " +
		"3.14.0:1 3.14.1:1 3.14.2:4 3.14.4:3 3.15.1:1 3.15.2:3 4.1.0:2 4.2.0:1 4.3.1:1 4.3.2:5 4.3.3:13 4.4.0:2 4.5.0:2 4.6.0:6 4.7.0:1 4.7.1:2 " +
		"4.7.2:1 4.7.3:4 4.8.2:6 4.9.0:3 4.12.0:7 4.12.1:2 4.13.1:1 4.13.2:1 6.0.0:4"
	sections311 = "1.5.3:3 2.2.2:2 2.3.1:7 3.1.0:2 3.1.2:24 3.1.3:11 3.1.4:5 3.2.0:1 3.2.2:6 3.3.1:12 3.3.2:3 3.3.4:1 3.3.5:2 3.6.1:1 3.8.1:1 3.8.3:4 " +
		"3.8.4:6 3.9.3:2 3.10.1:1 3.10.3:2 3.10.4:6 3.12.4:1 3.14.1:1 3.14.4:3 4.1.0:2 4.3.1:1 4.3.2:2 4.3.3:2 4.4.0:1 4.5.0:2 4.6.0:6 4.7.1:3 " +
		"4.7.2:1 4.7.3:4 4.8.0:2 6.0.0:4 7.0.0:2 7.1.1:1 7.1.2:1"
)

// numbered returns the numbers of all statements of version v.
func numbered(t *testing.T, v packet.Version) map[string]bool {
	t.Helper()
	sections := map[packet.Version]string{v5: sections5, v311: sections311}[v]
	all := make(map[string]bool)
	for s := range strings.FieldsSeq(sections) {
		section, last, _ := strings.Cut(s, ":")
		var n int
		if _, err := fmt.Sscan(last, &n); err != nil {
			t.Fatal(err)
		}
		for i := range n {
			all[fmt.Sprintf("%s-%d", section, i+1)] = true
		}
	}
	if v == v5 {
		delete(all, "2.2.1-1")
	}
	return all
}

// TestStatements: the server keeps the normative statements of both standards, and each of them that is
// not checked is known to have no part here.
func TestStatements(t *testing.T) {
	for _, v := range both() {
		left := numbered(t, v)
		// once takes numbers off those that are left.
		once := func(numbers string) {
			for n := range strings.FieldsSeq(numbers) {
				if !left[n] {
					t.Errorf("%s has no statement %s, or it is here twice", v, n)
				}
				delete(left, n)
			}
		}
		for _, s := range others() {
			once(map[packet.Version]string{v5: s.v5, v311: s.v311}[v])
			if s.why == "" {
				t.Errorf("nobody knows why there is nothing of %s %s", s.v5, s.v311)
			}
		}
		for _, s := range statements() {
			numbers := map[packet.Version]string{v5: s.v5, v311: s.v311}[v]
			if numbers == "" {
				continue
			}
			once(numbers)
			bubble(t, v.String()+"/"+numbers+" "+s.rule, func(t *testing.T, r *rig) {
				if s.but != "" {
					t.Logf("not as the standard has it: %s", s.but)
				}
				s.check(r, v)
			})
		}
		if len(left) > 0 {
			t.Errorf("nothing is said of the statements %s of %s", slices.Sorted(maps.Keys(left)), v)
		}
	}
}

// form returns the bytes of a packet that s says, as a device with version v sends it: "<a>" is the text a
// behind its length, "{a}" are the properties a behind theirs, which 3.1.1 does not have, and the
// length of all goes behind the first byte.
func form(v packet.Version, s string) string {
	s = regexp.MustCompile(`<[^<>]*>`).ReplaceAllStringFunc(s, func(m string) string {
		m = m[1 : len(m)-1]
		return string(binary.BigEndian.AppendUint16(nil, uint16(len(m)&math.MaxUint16))) + m
	})
	sized := func(m string) string { return string(binary.AppendUvarint(nil, uint64(len(m)))) + m }
	s = regexp.MustCompile(`\{[^{}]*\}`).ReplaceAllStringFunc(s, func(m string) string {
		if v != v5 {
			return ""
		}
		return sized(m[1 : len(m)-1])
	})
	return s[:1] + sized(s[1:])
}

// hello returns a CONNECT with the connect flags and the fields behind its properties, as form has
// them.
func hello(v packet.Version, flags byte, fields string) string {
	return form(v, "\x10<MQTT>"+string([]byte{byte(v), flags, 0, 10})+"{}"+fields)
}

// all runs the checks one after the other.
func all(checks ...check) check {
	return func(r *rig, v packet.Version) {
		for _, c := range checks {
			c(r, v)
		}
	}
}

// breaks checks that a connection ends with code over each of the packets, which form has.
func breaks(code packet.ReasonCode, packets ...string) check {
	return func(r *rig, v packet.Version) {
		for _, p := range packets {
			d := r.open(v)
			d.raw(form(v, p))
			d.ends(code)
			r.said("d ends: violated, "+code.String(), "closed "+v.String()+": violated, "+code.String())
		}
	}
}

// turnsAway checks that a CONNECT with flags and each of the fields, as hello has them, is refused
// with code, and that the Handler does not hear of it.
func turnsAway(code packet.ReasonCode, flags byte, fields ...string) check {
	return func(r *rig, v packet.Version) {
		for _, f := range fields {
			d := r.dial(v)
			d.raw(hello(v, flags, f))
			d.refused(code)
			if got := r.noted(); len(got) != 1 || !strings.HasPrefix(got[0], "failed "+v.String()+": ") {
				r.t.Errorf("the server told its caller %q", got)
			}
		}
	}
}

// rejects checks that a device hears why the Handler refuses it, and that its connection closes.
func rejects(code packet.ReasonCode) check {
	return func(r *rig, v packet.Version) {
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { return mqtt.Answer{Code: code} }
		d := r.dial(v)
		d.send(connect(v))
		d.refused(code)
	}
}

// topics checks that the Session gets each topic as the device wrote it.
func topics(names ...string) check {
	return func(r *rig, v packet.Version) {
		r.lim.MaxHeaderBytes = 1 << 17
		d := r.open(v)
		for _, name := range names {
			d.send(message(0, name, ""))
			if got := r.noted(); len(got) != 2 || got[0] != "d: "+name+" " {
				r.t.Errorf("the topic %.20q does not reach the Session as it is", name)
			}
		}
	}
}

// starts checks that a connection begins a new session, whether or not the device says that it wants
// one, and hears so. What its connection before had in hand is gone: a packet identifier is free.
func starts(clean bool) check {
	return func(r *rig, v packet.Version) {
		with := func(c *packet.Connect) { c.CleanStart = clean }
		end := r.slow("t")
		d := r.open(v, with)
		d.send(message(1, "t", ""))
		synctest.Wait()
		d.conn.lose()
		end("t", mqtt.Result{})
		d = r.dial(v)
		d.send(connect(v, with), message(1, "u", ""))
		if ack := d.welcome(); ack.SessionPresent {
			r.t.Errorf("there is a session: %s", show(ack))
		}
		d.want(puback(1, packet.Success, ""))
	}
}

// welcome checks that the server sent the CONNACK of a connection that is open, and returns it.
func (d *device) welcome() *packet.Connack {
	d.t.Helper()
	got := d.next()
	ack, ok := got.(*packet.Connack)
	if !ok || ack.Code != packet.Success {
		d.t.Fatalf("the CONNECT got %s", show(got))
	}
	return ack
}

// refused checks that the server refused the CONNECT with code, for which 3.1.1 has a return code or no
// CONNACK, and closed the connection.
func (d *device) refused(code packet.ReasonCode) {
	d.t.Helper()
	if d.v != v5 {
		var ok bool
		if code, ok = code.ReturnCode(); !ok {
			d.left()
			return
		}
	}
	if got, ok := d.next().(*packet.Connack); !ok || got.Code != code || got.SessionPresent {
		d.t.Errorf("the CONNECT got %s, want the code %d", show(got), code)
	}
	d.left()
}

// ends checks that the server ended the connection with a DISCONNECT that has the code, or with none for
// 3.1.1.
func (d *device) ends(code packet.ReasonCode) {
	d.t.Helper()
	if d.v == v5 {
		if got, ok := d.next().(*packet.Disconnect); !ok || got.Code != code {
			d.t.Errorf("the server sent %s, want a DISCONNECT with %s", show(got), code)
		}
	}
	d.left()
}

// wantToo checks that the server sent exactly the packets since the last look, in any order.
func (d *device) wantToo(ps ...packet.Packet) {
	d.t.Helper()
	shown := func(ps []packet.Packet) []string {
		all := make([]string, len(ps))
		for i, p := range ps {
			all[i] = show(p)
		}
		slices.Sort(all)
		return all
	}
	var got []packet.Packet
	for p := d.next(); p != nil; p = d.next() {
		got = append(got, p)
	}
	if !slices.Equal(shown(got), shown(ps)) {
		d.t.Errorf("the server sent, in some order, %q, want %q", shown(got), shown(ps))
	}
}

// pubcomp, suback and unsuback return the answers of the server for version v: that to the PUBREL id, that
// to the SUBSCRIBE id with the codes, and that to the UNSUBSCRIBE id with n filters.
func pubcomp(v packet.Version, id uint16) *packet.Ack {
	p := &packet.Ack{Of: packet.TypePubcomp, ID: id}
	if v == v5 {
		p.Code = packet.PacketIdentifierNotFound
	}
	return p
}

func suback(v packet.Version, id uint16, codes ...packet.ReasonCode) *packet.Suback {
	if v == v5 {
		return &packet.Suback{ID: id, Properties: because(noSubscriptions), Codes: codes}
	}
	for i := range codes {
		codes[i] = packet.UnspecifiedError
	}
	return &packet.Suback{ID: id, Codes: codes}
}

func unsuback(v packet.Version, id uint16, n int) *packet.Unsuback {
	p := &packet.Unsuback{ID: id}
	if v == v5 {
		p.Codes = slices.Repeat([]packet.ReasonCode{packet.NoSubscriptionExisted}, n)
	}
	return p
}
