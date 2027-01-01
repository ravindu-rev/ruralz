// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// willed gives a CONNECT a Will Message.
func willed(c *packet.Connect) {
	c.Will = &packet.Will{Topic: "gone", Payload: []byte("bye"), QoS: packet.AtLeastOnce}
}

// TestWill: the Will Message tells that a device is gone. So it runs when the device or its network
// ended the connection, if what signed the device in holds at that moment. When the Node ended it
// the message is dropped, and counted: the device is refused, or there and about to connect again.
// A normal DISCONNECT takes it back (MQTT-3.1.2-10, MQTT-3.14.4-3).
func TestWill(t *testing.T) {
	const runs, back = packet.Success, packet.ReasonCode(1)
	disconnects := func(c packet.ReasonCode) func(*rig, *device) {
		return func(_ *rig, d *device) { d.send(&packet.Disconnect{Code: c}) }
	}
	lost := func(_ *rig, d *device) { _ = d.conn.CloseWrite() }
	// slowly runs a message while f does something, and until the time of it has passed.
	slowly := func(f func(r *rig, d *device)) func(*rig, *device) {
		return func(r *rig, d *device) {
			end := r.slow("slow")
			d.send(message(0, "slow", ""))
			synctest.Wait()
			f(r, d)
			synctest.Wait()
			end("slow", mqtt.Result{})
		}
	}
	slow := []string{"d: slow ", "message %: accepted, Success"}
	tests := []struct {
		name string
		only packet.Version
		end  func(r *rig, d *device)
		// will is runs, back, or the reason code with which it is dropped.
		will packet.ReasonCode
		// how the connection ended.
		cause string
		code  packet.ReasonCode
		// more are the notes of the other messages, with the version for %.
		more []string
	}{
		{"DISCONNECT", 0, disconnects(0), back, "disconnected", 0, nil},
		{"DISCONNECT that asks for it", v5, disconnects(packet.DisconnectWithWill), runs, "disconnected", 4, nil},
		{"DISCONNECT over an error", v5, disconnects(packet.UnspecifiedError), runs, "disconnected", 0x80, nil},
		{"the connection ends", 0, lost, runs, "lost", 0x80, nil},
		{"the connection is reset", 0, func(_ *rig, d *device) { d.conn.lose() }, runs, "lost", 0x80, nil},
		{"the keep alive passes", 0, func(r *rig, _ *device) { r.pass(90 * time.Second) }, runs, "keep alive", 0x8d, nil},
		{"a packet stops halfway", 0, func(r *rig, d *device) { d.raw("\x30"); r.pass(10 * time.Second) }, runs, "stalled", 0x80, nil},
		{"the device reads nothing", 0, func(r *rig, d *device) { d.conn.full(); d.send(&packet.Pingreq{}); r.pass(30 * time.Second) }, runs, "unread", 0x80, nil},

		{"a packet that is not allowed", 0, func(_ *rig, d *device) { d.send(connect(d.v)) }, packet.ProtocolError, "violated", 0x82, nil},
		{"the credential is revoked", 0, func(r *rig, d *device) { r.revocable().revoked.Store(true); d.send(&packet.Pingreq{}) }, packet.NotAuthorized, "denied", 0x87, nil},
		{"the sign-in expires", 0, func(r *rig, _ *device) { r.pass(time.Minute) }, packet.MaximumConnectTime, "shutdown", 0xa0, nil},
		{"the Consumer is changed", 0, func(r *rig, _ *device) { r.conn.Drain(packet.AdministrativeAction) }, packet.AdministrativeAction, "shutdown", 0x98, nil},
		{"the Node drains", 0, func(r *rig, _ *device) { r.shutdown(r.t.Context()) }, packet.ServerShuttingDown, "shutdown", 0x8b, nil},
		{"Serve is canceled", 0, func(r *rig, _ *device) { r.cancel() }, packet.UnspecifiedError, "canceled", 0x80, nil},
		{"a fault", 0, func(r *rig, d *device) { r.line.breaks("Read"); d.send(&packet.Pingreq{}) }, packet.UnspecifiedError, "faulted", 0x80, []string{"panicked: in Read"}},
		{"a message has to come again", v311, func(r *rig, d *device) {
			r.publish = func(context.Context, *mqtt.Message) mqtt.Result { return mqtt.Result{Code: packet.QuotaExceeded} }
			d.send(message(1, "t", ""))
		}, packet.QuotaExceeded, "denied", 0x97, []string{"d: t ", "message %: refused, Quota exceeded"}},

		// The connection is lost, and by the time that the Will Message could run it may not.
		{"lost after the credential was revoked", 0, func(r *rig, d *device) { r.revocable().revoked.Store(true); lost(r, d) }, packet.NotAuthorized, "lost", 0x80, nil},
		{"lost during a Drain", 0, slowly(func(r *rig, d *device) {
			r.conn.Drain(packet.AdministrativeAction)
			lost(r, d)
		}), packet.AdministrativeAction, "lost", 0x80, slow},
		{"DISCONNECT that asks for it during a Drain", v5, slowly(func(r *rig, d *device) {
			r.conn.Drain(packet.ServerShuttingDown)
			d.send(&packet.Disconnect{Code: packet.DisconnectWithWill})
		}), packet.ServerShuttingDown, "disconnected", 4, slow},
		{"lost, and the sign-in expires before the messages have run", 0, slowly(func(r *rig, d *device) {
			lost(r, d)
			r.pass(time.Minute)
		}), packet.MaximumConnectTime, "lost", 0x80, slow},
	}
	for _, tt := range tests {
		for _, v := range both() {
			if tt.only != 0 && tt.only != v {
				continue
			}
			bubble(t, tt.name+"/"+v.String(), func(_ *testing.T, r *rig) {
				if tt.code == packet.MaximumConnectTime || tt.will == packet.MaximumConnectTime {
					r.until(time.Minute)
				}
				d := r.open(v, willed)
				tt.end(r, d)
				synctest.Wait()
				_ = d.conn.Close()
				var want []string
				switch tt.will {
				case runs:
					want = append(want, "d, will: gone bye", "message "+v.String()+": accepted, Success")
				case back:
				default:
					want = append(want, "message "+v.String()+": dropped, "+tt.will.String())
				}
				for _, note := range tt.more {
					want = append(want, strings.ReplaceAll(note, "%", v.String()))
				}
				how := tt.cause + ", " + tt.code.String()
				r.saidToo(append(want, "d ends: "+how, "closed "+v.String()+": "+how)...)
			})
		}
	}
}

// TestWillOfNobody: a Will Message that the Handler did not ask for, or whose connection was never
// open, runs nowhere, and nobody counts it.
func TestWillOfNobody(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { return mqtt.Answer{} }
		d := r.open(v, willed)
		if r.held != 0 {
			r.t.Errorf("%d bytes are held for it", r.held)
		}
		_ = d.conn.CloseWrite()
		d.left()
		r.said("d ends: lost, Unspecified error", "closed "+v.String()+": lost, Unspecified error")
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		decided := make(chan struct{})
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { <-decided; return mqtt.Answer{Will: true} }
		d := r.dial(v)
		d.send(connect(v, willed))
		synctest.Wait()
		d.conn.lose()
		close(decided)
		r.said("connect d", "d ends: lost, Unspecified error", "failed "+v.String()+": lost, Unspecified error")
	})
}

// TestWillMessage: the Session gets the Will Message as a message of the device with everything that
// the CONNECT said of it, behind all others. It is never retained.
func TestWillMessage(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		will := packet.Will{Topic: "gone/d", Payload: []byte{0, 0xff}, QoS: packet.AtLeastOnce, Retain: v == v311}
		if v == v5 {
			will.Properties = properties(number(packet.WillDelayInterval, 5), text(packet.ContentType, "x/y"), func(p *packet.Properties) { p.AddUser("a", "b") })
		}
		var got *mqtt.Message
		r.publish = func(_ context.Context, m *mqtt.Message) mqtt.Result {
			if m.Will {
				kept := *m
				got = &kept
			}
			return mqtt.Result{Code: packet.NotAuthorized, Reason: "RZ-AUTH-010"}
		}
		end := r.slow("slow")
		d := r.open(v, func(c *packet.Connect) { c.Will = &will })
		d.send(message(0, "slow", ""))
		_ = d.conn.CloseWrite()
		r.pass(time.Hour)
		if r.said("d: slow "); got != nil {
			t.Error("the Will Message runs beside another one")
		}
		end("slow", mqtt.Result{})
		d.left()
		want := &mqtt.Message{Topic: "gone/d", Payload: []byte{0, 0xff}, QoS: packet.AtLeastOnce, Properties: will.Properties, Will: true}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the Session gets %+v, want %+v", got, want)
		}
		// What came of it is for the hook alone.
		r.said("message "+v.String()+": accepted, Success", "d, will: gone/d \x00\xff", "message "+v.String()+": dropped, Not authorized",
			"d ends: lost, Unspecified error", "closed "+v.String()+": lost, Unspecified error")
	})
}

// TestWillMemory: the memory of the Will Message is asked for before the device is connected, and
// held until the connection has ended. A device whose Will Message has no room is refused.
func TestWillMemory(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		d := r.open(v, willed)
		if r.held != 32 {
			t.Errorf("%d bytes are held for a topic of 4 and a payload of 3", r.held)
		}
		d.send(message(0, "t", "x"))
		d.stays()
		if r.held != 32 {
			t.Errorf("%d bytes are held for the Will Message alone", r.held)
		}
		// The one that is left has 31.
		r.room = 63
		refused := r.dial(v)
		refused.send(connect(v, willed, named("e")))
		if v == v5 {
			refused.left(connack(packet.QuotaExceeded, "RZ-RT-004"))
		} else {
			refused.left(connack(packet.RefusedUnavailable, ""))
		}
		d.send(&packet.Disconnect{})
		d.left()
		if r.held != 0 {
			t.Errorf("%d bytes are held behind the connection", r.held)
		}
	})
}

// TestWillTakenOver: when a device connects again before the Node noticed that its connection is lost,
// the Will Message of that one runs before the device hears that it is connected (MQTT-3.1.4-3). So
// it does not follow what the device says next.
func TestWillTakenOver(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		end := r.slow("gone")
		old := r.open(v, willed)
		d := r.dial(v)
		d.send(connect(v), message(0, "t", "back"))
		d.want()
		r.said("connect d", "d, will: gone bye")
		end("gone", mqtt.Result{})
		if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
			t.Errorf("the CONNECT got %s", show(ack))
		}
		notes := r.noted()
		if slices.Index(notes, "d: t back") < slices.Index(notes, "message "+v.String()+": accepted, Success") {
			t.Errorf("the server told its caller %q", notes)
		}
		if v == v5 {
			old.left(disconnect(packet.SessionTakenOver, ""))
		} else {
			old.left()
		}
		d.stays()
	})
}
