// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// until has the sign-in of every device expire after d.
func (r *rig) until(d time.Duration) {
	r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
		return mqtt.Answer{Key: c.ClientID, Will: true, Until: r.clk.Now().Add(d)}
	}
}

// revocation is a credential that is good until somebody revokes it.
type revocation struct{ revoked atomic.Bool }

// revocable has the devices signed in by a credential that can be revoked.
func (r *rig) revocable() *revocation {
	c := new(revocation)
	r.check = func() packet.ReasonCode {
		if c.revoked.Load() {
			return packet.NotAuthorized
		}
		return packet.Success
	}
	return c
}

// lateClock is a clock whose timers for one time are an hour late.
type lateClock struct {
	*clocktest.Fake
	late time.Time
}

func (c lateClock) AfterFuncAt(t time.Time, f func()) clock.Timer {
	if t.Equal(c.late) {
		t = t.Add(time.Hour)
	}
	return c.Fake.AfterFuncAt(t, f)
}

// TestRevoked: nothing is done any more for a device whose credential was revoked. The next packet of
// it ends the connection, whichever it is, and a message among them counts as not taken. What runs
// already goes on.
func TestRevoked(t *testing.T) {
	filters := packet.Subscriptions()
	filters.Add("a", 0)
	tests := []struct {
		name string
		p    packet.Packet
		note string
	}{
		{"a message with QoS 0", message(0, "t", "x"), "dropped"},
		{"a message with QoS 1", message(2, "t", "x"), "refused"},
		{"a PINGREQ", &packet.Pingreq{}, ""},
		{"a SUBSCRIBE", &packet.Subscribe{ID: 1, Filters: filters}, ""},
		{"a PUBREL", &packet.Ack{Of: packet.TypePubrel, ID: 1}, ""},
	}
	for _, tt := range tests {
		for _, v := range both() {
			bubble(t, tt.name+"/"+v.String(), func(t *testing.T, r *rig) {
				credential := r.revocable()
				end := r.slow("slow")
				d := r.open(v)
				d.send(message(1, "slow", "x"))
				synctest.Wait()
				credential.revoked.Store(true)
				// An idle connection notices nothing, which is how revocation is designed.
				r.pass(time.Minute)
				d.want()
				r.said("d: slow x")
				r.asked = nil
				d.send(tt.p)
				if v == v5 {
					d.left(disconnect(packet.NotAuthorized, ""))
				} else {
					d.left()
				}
				if tt.note != "" {
					r.said("message " + v.String() + ": " + tt.note + ", Not authorized")
				}
				if len(r.asked) != 0 {
					t.Errorf("%d bytes were asked for", r.asked)
				}
				end("slow", mqtt.Result{})
				r.said("message "+v.String()+": accepted, Success", "d ends: denied, Not authorized", "closed "+v.String()+": denied, Not authorized")
			})
		}
	}
	// Who says goodbye is not asked whether it may.
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		credential := r.revocable()
		d := r.open(v)
		credential.revoked.Store(true)
		d.send(&packet.Disconnect{})
		d.left()
		r.said("d ends: disconnected, Success", "closed "+v.String()+": disconnected, Success")
	})
}

// late says how a sign-in stops to hold while a message is on its way, for a table.
type late struct {
	name string
	// end has it stop, and the time pass by which the connection notices.
	end func(r *rig, c *revocation)
	// cause and code are how the connection ends over it, and waits says that it does so once the
	// messages that run have their answers.
	cause string
	code  packet.ReasonCode
	waits bool
}

// lates returns the two ways in which it does. Both take the sign-in of the rig.
func lates() []late {
	return []late{
		{"revoked", func(r *rig, c *revocation) { c.revoked.Store(true); r.pass(time.Second) }, "denied", packet.NotAuthorized, false},
		{"expired", func(r *rig, _ *revocation) { r.pass(start().Add(time.Minute).Sub(r.clk.Now())) }, "shutdown", packet.MaximumConnectTime, true},
	}
}

// eachLate runs f for both ways, both versions and each QoS, as a subtest. The sign-in expires after
// a minute.
func eachLate(t *testing.T, f func(t *testing.T, r *rig, v packet.Version, q packet.QoS, l late, c *revocation)) {
	t.Helper()
	for _, l := range lates() {
		for _, v := range both() {
			for _, q := range []packet.QoS{packet.AtMostOnce, packet.AtLeastOnce} {
				bubble(t, fmt.Sprintf("%s/%s/QoS %d", l.name, v, q), func(t *testing.T, r *rig) {
					r.until(time.Minute)
					f(t, r, v, q, l, r.revocable())
				})
			}
		}
	}
}

// notTaken is the note of a message of QoS q that was not taken since the connection ends as l says.
func (l late) notTaken(v packet.Version, q packet.QoS) string {
	outcome := "dropped"
	if q == packet.AtLeastOnce {
		outcome = "refused"
	}
	return "message " + v.String() + ": " + outcome + ", " + l.code.String()
}

// over checks the last that a device hears, and the notes of the end of its connection.
func (l late) over(r *rig, d *device, acks ...packet.Packet) {
	r.t.Helper()
	if d.v == v5 {
		acks = append(acks, disconnect(l.code, ""))
	}
	d.left(acks...)
}

// ends are the notes of the end of a connection as l says.
func (l late) ends(v packet.Version) []string {
	how := ": " + l.cause + ", " + l.code.String()
	return []string{"d ends" + how, "closed " + v.String() + how}
}

// TestSignInEndsDuringPayload: a device whose sign-in stops to hold while the payload of a message is
// on its way does not keep the memory of it, however slowly it sends, and the message never runs.
func TestSignInEndsDuringPayload(t *testing.T) {
	eachLate(t, func(t *testing.T, r *rig, v packet.Version, q packet.QoS, l late, c *revocation) {
		end := r.slow("slow")
		d := r.open(v)
		d.send(message(1, "slow", "x"))
		r.pass(40 * time.Second)
		p := message(2*uint16(q), "t", strings.Repeat("x", 100<<10))
		b, err := p.Append(nil, v)
		if err != nil {
			t.Fatal(err)
		}
		d.raw(string(b[:60<<10]))
		r.said("d: slow x")
		if r.held < 60<<10 {
			t.Errorf("%d bytes are held of a message of which %d came", r.held, 60<<10)
		}
		// Bytes come all the while, and never the last one.
		for i := range 19 {
			d.raw(string(b[60<<10+i]))
			r.pass(time.Second)
		}
		r.said()
		l.end(r, c)
		r.said(l.notTaken(v, q))
		if r.held != 32 {
			t.Errorf("%d bytes are held, of which the message that runs has 32", r.held)
		}
		if l.waits {
			// The rest of the payload is read and dropped, and the device is served until the end.
			d.raw(string(b[60<<10+19:]))
			d.stays()
			r.said()
			end("slow", mqtt.Result{})
			l.over(r, d, puback(1, 0, ""))
			r.said(append([]string{"message " + v.String() + ": accepted, Success"}, l.ends(v)...)...)
			return
		}
		l.over(r, d)
		end("slow", mqtt.Result{})
		r.said(append([]string{"message " + v.String() + ": accepted, Success"}, l.ends(v)...)...)
	})
}

// TestSignInEndsBeforeTurn: a message that waits until fewer of them run waits no longer than the
// sign-in holds.
func TestSignInEndsBeforeTurn(t *testing.T) {
	eachLate(t, func(t *testing.T, r *rig, v packet.Version, q packet.QoS, l late, c *revocation) {
		if v == v5 && q == packet.AtLeastOnce {
			// It does not wait: the device was told the receive maximum.
			return
		}
		r.lim.ReceiveMaximum = 1
		end := r.slow("slow")
		d := r.open(v)
		d.send(message(1, "slow", "x"))
		r.said("d: slow x")
		r.asked = nil
		d.send(message(2*uint16(q), "t", "x"))
		r.pass(time.Second / 2)
		r.said()
		l.end(r, c)
		r.said(l.notTaken(v, q))
		if len(r.asked) != 0 {
			t.Errorf("%d bytes were asked for", r.asked)
		}
		if !l.waits {
			l.over(r, d)
		}
		end("slow", mqtt.Result{})
		if l.waits {
			l.over(r, d, puback(1, 0, ""))
		}
		r.said(append([]string{"message " + v.String() + ": accepted, Success"}, l.ends(v)...)...)
	})
}

// TestSignInEndsWithLastByte: whether the device may go on is asked once more when the whole message is
// there, right before it runs. So a message that began while the sign-in held does not run when it
// held no more, also where the timer for the end of the sign-in is late.
func TestSignInEndsWithLastByte(t *testing.T) {
	eachLate(t, func(t *testing.T, r *rig, v packet.Version, q packet.QoS, l late, c *revocation) {
		r.srv = r.server(lateClock{r.clk, r.clk.Now().Add(time.Minute)}, nil)
		end := r.slow("slow")
		d := r.open(v)
		d.send(message(1, "slow", "x"))
		r.said("d: slow x")
		if l.waits {
			r.pass(time.Minute - time.Second/2)
			d.stays()
		}
		b, err := message(2*uint16(q), "t", "payload").Append(nil, v)
		if err != nil {
			t.Fatal(err)
		}
		d.raw(string(b[:len(b)-1]))
		r.pass(time.Second / 2)
		if !l.waits {
			c.revoked.Store(true)
		}
		if r.said(); r.held <= 32 {
			t.Errorf("%d bytes are held while the message is on its way", r.held)
		}
		d.raw(string(b[len(b)-1]))
		if r.said(l.notTaken(v, q)); r.held != 32 {
			t.Errorf("%d bytes are held, of which the message that runs has 32", r.held)
		}
		if !l.waits {
			l.over(r, d)
		}
		end("slow", mqtt.Result{})
		if l.waits {
			l.over(r, d, puback(1, 0, ""))
		}
		r.said(append([]string{"message " + v.String() + ": accepted, Success"}, l.ends(v)...)...)
	})
}

// TestExpired: a connection ends when the sign-in of its device expires, once the messages that run
// have their answers. What the device sends in the meantime is not taken.
func TestExpired(t *testing.T) {
	over := func(d *device, acks ...packet.Packet) { lates()[1].over(d.r, d, acks...) }
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.until(time.Minute)
		d := r.open(v)
		r.pass(time.Minute - 1)
		d.stays()
		r.pass(1)
		over(d)
		r.said("d ends: shutdown, Maximum connect time", "closed "+v.String()+": shutdown, Maximum connect time")
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.until(time.Minute)
		end := r.slow("slow")
		d := r.open(v)
		d.send(message(1, "slow", "x"))
		r.pass(time.Minute)
		r.said("d: slow x")
		d.send(message(2, "t", "x"), message(0, "t", "x"))
		r.said("message "+v.String()+": refused, Maximum connect time", "message "+v.String()+": dropped, Maximum connect time")
		d.stays()
		end("slow", mqtt.Result{})
		over(d, puback(1, 0, ""))
	})
	// A timer that is late changes nothing for the next packet.
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.srv = r.server(lateClock{r.clk, r.clk.Now().Add(time.Minute)}, nil)
		r.until(time.Minute)
		d := r.open(v)
		r.pass(time.Minute)
		d.want()
		d.send(message(2, "t", "x"))
		over(d)
		r.said("message "+v.String()+": refused, Maximum connect time", "d ends: shutdown, Maximum connect time", "closed "+v.String()+": shutdown, Maximum connect time")
	})
	// One that expired before the device heard of its connection ends it at once.
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.until(-time.Second)
		d := r.dial(v)
		d.send(connect(v))
		if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
			r.t.Errorf("the CONNECT got %s", show(ack))
		}
		over(d)
	})
}

// TestAskedWhileWaiting: the Session is asked every second while a message waits, and not at all while
// the connection is idle or a message runs.
func TestAskedWhileWaiting(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		asked := 0
		r.check = func() packet.ReasonCode { asked++; return packet.Success }
		looks := func(want int, when string) {
			t.Helper()
			synctest.Wait()
			if asked != want {
				t.Errorf("%s the Session was asked %d times, want %d", when, asked, want)
			}
			asked = 0
		}
		end := r.slow("slow")
		d := r.open(v5)
		r.pass(time.Minute)
		looks(0, "while the connection is idle")
		d.send(message(1, "slow", "x"))
		looks(2, "for a message that came whole")
		r.pass(time.Minute)
		looks(0, "while a message runs")
		end("slow", mqtt.Result{})
		b, err := message(2, "t", "payload").Append(nil, v5)
		if err != nil {
			t.Fatal(err)
		}
		d.raw(string(b[:len(b)-2]))
		looks(1, "at the start of a message")
		r.pass(time.Second - 1)
		looks(0, "within a second")
		r.pass(1)
		looks(1, "after a second")
		r.pass(3 * time.Second)
		looks(3, "in three more")
		d.raw(string(b[len(b)-2]))
		r.pass(4 * time.Second)
		looks(4, "in four more, with a byte among them")
		d.raw(string(b[len(b)-1]))
		looks(1, "at the end of the message")
		r.pass(time.Minute)
		looks(0, "behind it")
		d.want(puback(1, 0, ""), puback(2, 0, ""))
	})
}
