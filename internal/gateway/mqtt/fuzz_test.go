// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// heard is what comes of the bytes that a device sends.
type heard struct {
	// v is the version of the answers, and most the largest of them that the device takes.
	v    packet.Version
	most int
	// sent is what the device hears, without the properties, and notes is what the server tells its
	// caller.
	sent  []packet.Packet
	notes []string
}

// refer serves a device that sends b, the simple way: one packet after the other, each with all of its
// bytes at hand. The Handler knows the device as id.
func refer(b []byte, l mqtt.Limits, id string) (h heard) {
	in := packet.NewReader(bytes.NewReader(b), packet.Client, packet.Limits{Packet: int(l.MaxPayloadBytes) + l.MaxHeaderBytes, Head: l.MaxHeaderBytes})
	note := func(format string, args ...any) { h.notes = append(h.notes, fmt.Sprintf(format, args...)) }
	say := func(p packet.Packet) { h.sent = append(h.sent, p) }
	connect, err := in.Connect()
	h.v, h.most = in.Version(), packet.MaxSize
	// refused ends a connection before it is open.
	refused := func(cause string, code packet.ReasonCode) heard {
		note("failed %s: %s, %s", h.v, cause, code)
		told, ok := code, true
		if h.v == v311 {
			told, ok = code.ReturnCode()
		}
		if ok && h.v != 0 && cause != "lost" {
			say(&packet.Connack{Code: told})
		}
		return h
	}
	var fault *packet.Error
	switch {
	case errors.As(err, &fault):
		return refused("violated", fault.Code)
	case err != nil:
		return refused("lost", packet.UnspecifiedError)
	}
	if n, ok := connect.Properties.Number(packet.MaximumPacketSize); ok {
		h.most = int(min(n, packet.MaxSize) & math.MaxInt32)
	}
	will := connect.Will
	switch {
	case connect.Properties.Has(packet.AuthenticationMethod):
		return refused("denied", packet.BadAuthenticationMethod)
	case will != nil && will.QoS == packet.ExactlyOnce:
		return refused("denied", packet.QoSNotSupported)
	case will != nil && will.Retain && h.v == v5:
		return refused("denied", packet.RetainNotSupported)
	case connect.ClientID == "" && !connect.CleanStart && h.v == v311:
		return refused("denied", packet.ClientIdentifierNotValid)
	}
	if connect.ClientID != "" {
		id = connect.ClientID
	}
	note("connect %s", id)
	note("opened %s", h.v)
	say(&packet.Connack{})
	// over ends the connection. runs says that the Will Message does.
	over := func(cause string, code packet.ReasonCode, runs bool) heard {
		switch {
		case will == nil || cause == "disconnected" && !runs:
		case runs:
			note("%s, will: %s %s", id, will.Topic, will.Payload)
			note("message %s: accepted, Success", h.v)
		default:
			note("message %s: dropped, %s", h.v, code)
		}
		note("%s ends: %s, %s", id, cause, code)
		note("closed %s: %s, %s", h.v, cause, code)
		if h.v == v5 && cause == "violated" {
			say(&packet.Disconnect{Code: code})
		}
		return h
	}
	broke := func(err error) heard {
		if errors.As(err, &fault) {
			return over("violated", fault.Code, false)
		}
		return over("lost", packet.UnspecifiedError, true)
	}
	for {
		p, err := in.Next()
		if err != nil {
			return broke(err)
		}
		switch p := p.(type) {
		case *packet.Publish:
			switch {
			case p.QoS == packet.ExactlyOnce:
				return over("violated", packet.QoSNotSupported, false)
			case p.Retain && h.v == v5:
				return over("violated", packet.RetainNotSupported, false)
			case p.Properties.Has(packet.TopicAlias):
				return over("violated", packet.TopicAliasInvalid, false)
			}
			ack := puback(p.ID, packet.Success, "")
			if int64(in.Unread()) > l.MaxPayloadBytes {
				if h.v == v5 && p.ID != 0 {
					ack.Code = packet.ImplementationSpecificError
					note("message 5.0: refused, Implementation specific error")
				} else {
					note("message %s: dropped, Implementation specific error", h.v)
				}
			} else {
				payload := make([]byte, in.Unread())
				if err := in.ReadPayload(payload); err != nil {
					return broke(err)
				}
				note("%s: %s %s", id, p.Topic, payload)
				note("message %s: accepted, Success", h.v)
			}
			if p.ID != 0 {
				say(ack)
			}
		case *packet.Pingreq:
			say(&packet.Pingresp{})
		case *packet.Subscribe:
			var codes []packet.ReasonCode
			for filter := range p.Filters.All() {
				code := packet.ImplementationSpecificError
				switch {
				case h.v == v311:
					code = packet.UnspecifiedError
				case p.Properties.Has(packet.SubscriptionIdentifier):
					code = packet.SubscriptionIdentifiersNotSupported
				case strings.HasPrefix(filter, "$share/"):
					code = packet.SharedSubscriptionsNotSupported
				case strings.ContainsAny(filter, "#+"):
					code = packet.WildcardSubscriptionsNotSupported
				}
				codes = append(codes, code)
			}
			note("subscribe %s: %s", h.v, codes[0])
			say(&packet.Suback{ID: p.ID, Codes: codes})
		case *packet.Unsubscribe:
			say(unsuback(h.v, p.ID, p.Filters.Len()))
		case *packet.Disconnect:
			kept, _ := connect.Properties.Number(packet.SessionExpiryInterval)
			if n, _ := p.Properties.Number(packet.SessionExpiryInterval); n != 0 && kept == 0 {
				return over("violated", packet.ProtocolError, false)
			}
			return over("disconnected", p.Code, p.Code != packet.Success)
		case *packet.Ack:
			if p.Of != packet.TypePubrel {
				return over("violated", packet.ProtocolError, false)
			}
			say(pubcomp(h.v, p.ID))
		default:
			return over("violated", packet.ProtocolError, false)
		}
	}
}

// parts cuts b behind each packet, and each packet into parts of n bytes at most.
func parts(b []byte, n int) (all [][]byte) {
	for len(b) > 0 {
		size := len(b)
		if rest, k := binary.Uvarint(b[1:min(len(b), 5)]); k > 0 {
			size = min(size, 1+k+int(rest&math.MaxInt32))
		}
		all = slices.AppendSeq(all, slices.Chunk(b[:size], n))
		b = b[size:]
	}
	return all
}

// plain returns a packet as show does, without its properties.
func plain(p packet.Packet) string {
	bare := reflect.New(reflect.TypeOf(p).Elem())
	bare.Elem().Set(reflect.ValueOf(p).Elem())
	if list := bare.Elem().FieldByName("Properties"); list.IsValid() {
		list.SetZero()
	}
	return show(bare.Interface().(packet.Packet))
}

// FuzzConnection serves a device that sends whatever it likes. The Session gets the messages and the
// device the answers that a reference finds which has all the bytes at hand, however they are cut. No
// packet is larger than the device takes, no memory is asked for that the bytes do not call for, and
// nothing of the connection is left.
func FuzzConnection(f *testing.F) {
	for _, v := range both() {
		for _, behind := range []string{
			"", "\x30<t>{}hi", "\x32<t>\x00\x01{}hi", "\x3a<t>\x00\x01{\x01\x01\x26<a><b>}hi", "\x34<t>\x00\x01{}", "\x31<t>{}", "\x30<t>{\x23\x00\x01}",
			"\x36<t>\x00\x01{}", "\x62\x00\x07", "\x82\x00\x05{}<a>\x00<#>\x01<$share/g/a>\x02", "\x82\x00\x05{\x0b\x01}<a>\x00", "\xa2\x00\x05{}<a><#>",
			"\xc0", "\xe0", "\xe0\x04", "\xe0\x00{\x11\x00\x00\x00\x01}", "\xf0\x18{\x15<M>}", "\x40\x00\x01", "\x10<MQTT>\x05\x02\x00\x0a{}<d>", "\x00",
			"\x32<t>\x00\x01{}" + strings.Repeat("x", 120), "\x30<t>{}" + strings.Repeat("x", 400),
		} {
			packets := hello(v, 0x0e, "<d>{}<gone><bye>") + form(v, "\x30<t>{}first")
			if behind != "" {
				packets += form(v, behind)
			}
			f.Add([]byte(packets+"\xc0\x00"), uint8(255), false)
			f.Add([]byte(packets), uint8(2), true)
		}
		for _, first := range []string{
			hello(v, 0x02, "<>"), hello(v, 0x00, "<>"), hello(v, 0x03, "<d>"), hello(v, 0x16, "<d>{}<gone><bye>"), hello(v, 0x26, "<d>{}<gone><bye>"),
			hello(v, 0xc2, "<d><user><pass>"), hello(v, 0x42, "<d><pass>"), "\xc0\x00", "GET / HTTP/1.1\r\n\r\n",
			form(v, "\x10<MQTT>\x07\x02\x00\x0a{}<d>"), form(v, "\x10<MQIsdp>\x03\x02\x00\x0a<d>"),
		} {
			f.Add([]byte(first+form(v, "\x32<t>\x00\x01{}hi")), uint8(0), false)
		}
	}
	// Devices that take little, and more than any packet has, and one that says that it will send much.
	f.Add([]byte(form(v5, "\x10<MQTT>\x05\x02\x00\x0a{\x27\x00\x00\x00\x28\x17\x00\x11\x00\x00\x00\x01}<d>")+form(v5, "\x82\x00\x05{}"+strings.Repeat("<a>\x00", 40))), uint8(9), false)
	f.Add([]byte(form(v5, "\x10<MQTT>\x05\x02\x00\x0a{\x27\x80\x00\x00\x20}<>")+form(v5, "\x32<t>\x00\x01{}hi")), uint8(9), false)
	f.Add([]byte(hello(v311, 0x02, "<d>")+"\x30\x80\x80\x20\x00\x01t"), uint8(255), true)
	f.Fuzz(func(t *testing.T, b []byte, cut uint8, large bool) {
		if len(b) > 64<<10 {
			return
		}
		alone(t, func(t *testing.T, r *rig) {
			r.lim = mqtt.Limits{ReceiveMaximum: 4, MaxKeepAlive: time.Minute, MaxPayloadBytes: 100, MaxHeaderBytes: 200}
			if large {
				r.lim.MaxPayloadBytes = 1 << 20
			}
			d := r.dial(0)
			// hear takes what the server sent: a device that goes on behind the end of its connection loses
			// what it did not read.
			hear := func() {
				synctest.Wait()
				s, _ := d.conn.take()
				d.got += s
			}
			for _, part := range parts(b, int(cut)+1) {
				if _, err := d.conn.Write(part); err != nil {
					break
				}
				hear()
			}
			_ = d.conn.CloseWrite()
			hear()
			notes := r.noted()
			if r.served != 1 {
				t.Error("the connection goes on")
			}
			var id string
			if len(notes) > 0 {
				id, _ = strings.CutPrefix(notes[0], "connect ")
			}
			want := refer(b, r.lim, id)
			d.v = want.v
			if most := int64(2*len(b) + 40<<10); r.most > most {
				t.Errorf("%d bytes of memory were held for %d that came, want at most %d", r.most, len(b), most)
			}
			sent := 0
			for at := len(d.got); at > 0; at = len(d.got) {
				p := d.next()
				if size := at - len(d.got); size > want.most {
					t.Errorf("%s has %d bytes for a device that takes %d", show(p), size, want.most)
				}
				if sent++; want.most < 1000 {
					// Some answer is too large for the device, which ends the connection.
					continue
				}
				if sent > len(want.sent) || plain(p) != plain(want.sent[sent-1]) {
					t.Errorf("the answer %d is %s, want those of %d packets", sent, show(p), len(want.sent))
				}
			}
			if want.most < 1000 {
				return
			}
			if sent < len(want.sent) {
				t.Errorf("the device gets %d answers, want %s too", sent, show(want.sent[sent]))
			}
			if got, want := strings.Join(notes, "\n\t"), strings.Join(want.notes, "\n\t"); got != want {
				t.Errorf("the server told its caller\n\t%s\nwant\n\t%s", got, want)
			}
		})
	})
}
