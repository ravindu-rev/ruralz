// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// TestKeepAlive: a device that is silent for one and a half times its keep alive is gone
// (MQTT-3.1.2-22, in 3.1.1 MQTT-3.1.2-24). One that asked for more than it may have, or for none,
// is held to the most. Every packet begins the time anew.
func TestKeepAlive(t *testing.T) {
	for asked, silent := range map[uint16]time.Duration{
		1: 1500 * time.Millisecond, 60: 90 * time.Second, 1800: 45 * time.Minute, 1801: 45 * time.Minute, 65535: 45 * time.Minute, 0: 45 * time.Minute,
	} {
		each(t, func(_ *testing.T, r *rig, v packet.Version) {
			d := r.open(v, func(c *packet.Connect) { c.KeepAlive = asked })
			r.pass(silent - 1)
			d.stays()
			r.pass(silent - 1)
			d.send(message(0, "t", "x"))
			r.pass(silent - 1)
			d.want()
			r.said("d: t x", "message "+v.String()+": accepted, Success")
			r.pass(1)
			if v == v5 {
				d.left(disconnect(packet.KeepAliveTimeout, ""))
			} else {
				d.left()
			}
			r.said("d ends: keep alive, Keep Alive timeout", "closed "+v.String()+": keep alive, Keep Alive timeout")
		})
	}
}

// TestKeepAliveWhileHeldBack: a device is not silent while the server itself does not read it, since as
// many messages run as may.
func TestKeepAliveWhileHeldBack(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.lim.ReceiveMaximum = 1
		end := r.slow("slow")
		d := r.open(v)
		d.send(message(0, "slow", ""), message(0, "t", ""), &packet.Pingreq{})
		r.pass(time.Hour)
		d.want()
		end("slow", mqtt.Result{})
		d.want(&packet.Pingresp{})
		r.pass(90*time.Second - 1)
		d.stays()
	})
}

// TestStalledPacket: a packet that has begun goes on within the time in which the body of a request has
// to, or the connection ends. Nothing of the message is left, and nobody counts it.
func TestStalledPacket(t *testing.T) {
	for name, sent := range map[string]string{
		"its first byte":    "\x30",
		"half of its head":  "\x32\x7f\x00\x05ab",
		"half of a payload": "\x32\x7f\x00\x01t\x00\x01abc",
		"another packet":    "\x82\x7f\x00\x01",
	} {
		for _, v := range both() {
			bubble(t, name+"/"+v.String(), func(t *testing.T, r *rig) {
				d := r.open(v)
				if v == v5 && name == "half of a payload" {
					sent = "\x32\x7f\x00\x01t\x00\x01\x00abc"
				}
				d.raw(sent)
				r.pass(10*time.Second - 1)
				d.want()
				if name == "half of a payload" && r.held == 0 {
					t.Error("no memory is held for the message")
				}
				r.pass(1)
				if v == v5 {
					d.left(disconnect(packet.UnspecifiedError, "the rest of a packet did not come in time"))
				} else {
					d.left()
				}
				r.said("d ends: stalled, Unspecified error", "closed "+v.String()+": stalled, Unspecified error")
			})
		}
	}
	// Each byte begins the time anew.
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		b, err := message(1, "t", "").Append(nil, v)
		if err != nil {
			r.t.Fatal(err)
		}
		d.raw(string(b[:2]))
		r.pass(10*time.Second - 1)
		d.raw(string(b[2:4]))
		r.pass(10*time.Second - 1)
		d.raw(string(b[4:]))
		d.want(puback(1, 0, ""))
	})
}

// TestPace: every 32 KiB of a packet have the time that a write of a stream has, so that a device which
// only just goes on does not keep the memory of its message. One that is slow all the way and
// keeps to that is served.
func TestPace(t *testing.T) {
	const piece = 32 << 10
	tests := []struct {
		name string
		// every is the time between two parts of 4 KiB, of which a piece has eight.
		every time.Duration
		fast  bool
	}{
		{"fast enough", 3700 * time.Millisecond, true},
		{"too slow", 3800 * time.Millisecond, false},
	}
	for _, tt := range tests {
		for _, v := range both() {
			bubble(t, tt.name+"/"+v.String(), func(t *testing.T, r *rig) {
				d := r.open(v, func(c *packet.Connect) { c.KeepAlive = 1 })
				b, err := message(1, "t", strings.Repeat("x", 4*piece)).Append(nil, v)
				if err != nil {
					t.Fatal(err)
				}
				for i := 0; i < len(b) && r.ended == 0; i += piece / 8 {
					d.raw(string(b[i:min(i+piece/8, len(b))]))
					if i+piece/8 < len(b) {
						r.pass(tt.every)
					}
				}
				if tt.fast {
					d.want(puback(1, 0, ""))
					return
				}
				if v == v5 {
					d.left(disconnect(packet.UnspecifiedError, "the rest of a packet did not come in time"))
				} else {
					d.left()
				}
				r.said("d ends: stalled, Unspecified error", "closed "+v.String()+": stalled, Unspecified error")
			})
		}
	}
}

// TestUnread: a device that takes none of its answers has the server hold one write of them, and those to
// as many messages as may be on their way. Then nothing more of it is read, and its connection ends
// after the time that one write has.
func TestUnread(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		d.conn.full()
		// The device keeps to the receive maximum with MQTT 5.0. Its first PINGREQ waits for its answer.
		for i := range uint16(2000) {
			if v == v5 && i >= 4 {
				d.send(message(0, "t", "x"), &packet.Pingreq{})
				continue
			}
			d.send(message(i+1, "t", "x"))
		}
		ran := 0
		for _, note := range r.noted() {
			if strings.HasPrefix(note, "d: ") {
				ran++
			}
		}
		// A PUBACK of 3.1.1 has 4 bytes, and a write 4 KiB.
		most := 4<<10/4 + 4
		if v == v5 {
			most = 4 + 1
		}
		if ran > most {
			t.Errorf("%d messages ran of a device that takes no answers, want %d at most", ran, most)
		}
		if unread, _ := d.conn.other.waiting(); unread == 0 {
			t.Error("everything that the device sent is read")
		}
		if r.held != 0 {
			t.Errorf("%d bytes are held for messages that have run", r.held)
		}
		r.pass(30*time.Second - 1)
		r.said()
		r.pass(1)
		if got := r.noted(); got[len(got)-1] != "closed "+v.String()+": unread, Unspecified error" {
			t.Errorf("the connection ended as in %q", got)
		}
		if s, err := d.conn.take(); s != "" || err == nil {
			t.Errorf("the device gets %q and %v", s, err)
		}
	})
	// One that is only slow gets all of them.
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.unread = 64
		d := r.open(v)
		d.conn.full()
		d.send(message(1, "t", ""), message(2, "t", ""), message(3, "t", ""))
		r.pass(30*time.Second - 1)
		d.conn.roomier(64)
		d.want(puback(1, 0, ""), puback(2, 0, ""), puback(3, 0, ""))
		r.pass(time.Minute)
		d.stays()
	})
}

// TestGoodbyeTime: a device has five seconds for what the network still does when its connection ends,
// whether it takes nothing or does not close its side.
func TestGoodbyeTime(t *testing.T) {
	closes := func(r *rig) int {
		synctest.Wait()
		server := r.servers[0]
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.closes
	}
	for name, before := range map[string]func(*device){
		"does not close its side": func(*device) {},
		"takes nothing":           func(d *device) { d.conn.full() },
	} {
		for _, v := range both() {
			bubble(t, name+"/"+v.String(), func(t *testing.T, r *rig) {
				d := r.open(v)
				before(d)
				r.conn.Drain(packet.AdministrativeAction)
				r.pass(5*time.Second - 1)
				if closes(r) != 0 {
					t.Error("the connection is closed before the time is over")
				}
				r.pass(1)
				if closes(r) == 0 {
					t.Error("the connection is open after that")
				}
				r.said("d ends: shutdown, Administrative action", "closed "+v.String()+": shutdown, Administrative action")
			})
		}
	}
}
