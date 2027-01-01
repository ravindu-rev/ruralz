// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// TestShutdown: every device hears why its connection ends once the messages that run have ended and
// their answers have left. What it sends in the meantime is not taken, but for what needs no
// message.
func TestShutdown(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		end := r.slow("slow")
		idle, busy := r.open(v, named("idle")), r.open(v, named("busy"))
		busy.send(message(1, "slow", ""), message(2, "t", ""))
		r.noted()
		done := r.shutdown(t.Context())
		over := func(d *device, acks ...packet.Packet) {
			if v == v5 {
				acks = append(acks, disconnect(packet.ServerShuttingDown, ""))
			}
			d.left(acks...)
		}
		over(idle)
		r.said("idle ends: shutdown, Server shutting down", "closed "+v.String()+": shutdown, Server shutting down")
		r.asked = nil
		busy.send(message(3, "t", "late"), message(0, "t", "late"))
		busy.stays()
		r.said("message "+v.String()+": refused, Server shutting down", "message "+v.String()+": dropped, Server shutting down")
		if len(r.asked) != 0 {
			t.Errorf("%d bytes were asked for", r.asked)
		}
		r.pass(time.Minute)
		end("slow", mqtt.Result{})
		over(busy, puback(1, 0, ""), puback(2, 0, ""))
		r.said("message "+v.String()+": accepted, Success", "busy ends: shutdown, Server shutting down", "closed "+v.String()+": shutdown, Server shutting down")
		if err := done(); err != nil {
			t.Errorf("Shutdown returns %v", err)
		}
		// There is nothing left to wait for, whatever the code is then.
		if err := r.srv.Shutdown(t.Context(), packet.ServerMoved); err != nil {
			t.Errorf("a second Shutdown returns %v", err)
		}
	})
}

// TestServerDrain: every connection of a Server ends as by Conn.Drain, and one that comes later before
// its CONNECT is read. Nobody waits for either.
func TestServerDrain(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		end := r.slow("slow")
		idle, busy := r.open(v, named("idle")), r.open(v, named("busy"))
		busy.send(message(1, "slow", ""))
		synctest.Wait()
		r.srv.Drain(packet.ServerShuttingDown)
		over := func(d *device, acks ...packet.Packet) {
			if v == v5 {
				acks = append(acks, disconnect(packet.ServerShuttingDown, ""))
			}
			d.left(acks...)
		}
		over(idle)
		busy.stays()
		r.dial(v).dropped()
		end("slow", mqtt.Result{})
		over(busy, puback(1, 0, ""))
	})
}

// TestShutdownTime: messages that still run when the time for a Shutdown is over are canceled, and
// answered with what their Session makes of that. Shutdown does not wait for it.
func TestShutdownTime(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		canceled := make(chan struct{})
		r.publish = func(ctx context.Context, _ *mqtt.Message) mqtt.Result {
			<-ctx.Done()
			<-canceled
			return mqtt.Result{Code: packet.UnspecifiedError, Reason: "RZ-RT-007"}
		}
		d := r.open(v)
		d.send(message(1, "t", ""))
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		done := r.shutdown(ctx)
		r.pass(time.Minute)
		d.want()
		cancel()
		if err := done(); !errors.Is(err, context.Canceled) {
			t.Errorf("Shutdown returns %v", err)
		}
		r.said("d: t ")
		close(canceled)
		if v == v5 {
			d.left(puback(1, packet.UnspecifiedError, "RZ-RT-007"), disconnect(packet.ServerShuttingDown, ""))
		} else {
			d.left()
		}
	})
}

// TestDrain: one connection ends alone, in the same way.
func TestDrain(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		end := r.slow("slow")
		other := r.open(v, named("other"))
		d := r.open(v)
		conn := r.conn
		d.send(message(1, "slow", ""))
		synctest.Wait()
		conn.Drain(packet.AdministrativeAction)
		// The first reason is the one that counts.
		conn.Drain(packet.ServerShuttingDown)
		d.stays()
		end("slow", mqtt.Result{})
		if v == v5 {
			d.left(puback(1, 0, ""), disconnect(packet.AdministrativeAction, ""))
		} else {
			d.left(puback(1, 0, ""))
		}
		other.stays()
	})
	// A code that no DISCONNECT has becomes one that it can have.
	alone(t, func(_ *testing.T, r *rig) {
		d := r.open(v5)
		r.conn.Drain(packet.BadUserNameOrPassword)
		d.left(disconnect(packet.UnspecifiedError, ""))
	})
}

// TestTakenOver: a device has one connection at a time on a Node. A later one of the same Key ends the
// earlier one before it is told that it is connected (MQTT-3.1.4-3, in 3.1.1 MQTT-3.1.4-2).
func TestTakenOver(t *testing.T) {
	over := func(d *device) {
		d.r.t.Helper()
		if d.v == v5 {
			d.left(disconnect(packet.SessionTakenOver, ""))
		} else {
			d.left()
		}
	}
	const taken = "taken over, Session taken over"
	for _, v := range both() {
		for _, later := range both() {
			bubble(t, v.String()+" by "+later.String(), func(_ *testing.T, r *rig) {
				end := r.slow("slow")
				old := r.open(v)
				old.send(message(1, "slow", ""))
				synctest.Wait()
				// What the earlier one still runs does not hold up the device.
				d := r.open(later)
				over(old)
				end("slow", mqtt.Result{})
				r.said("message "+v.String()+": accepted, Success", "d ends: "+taken, "closed "+v.String()+": "+taken)
				d.stays()
				// The one that left does not take the later one with it.
				again := r.open(later)
				over(d)
				again.stays()
			})
		}
	}
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		// Two identities with one client identifier are two devices, and one without a Key is known
		// to nobody.
		keys := []string{"a", "b", "", ""}
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer {
			key := keys[0]
			keys = keys[1:]
			return mqtt.Answer{Key: key}
		}
		for _, d := range []*device{r.open(v), r.open(v), r.open(v), r.open(v)} {
			d.stays()
		}
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		// A connection that the Handler refuses ends no other.
		d := r.open(v)
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer {
			return mqtt.Answer{Key: "d", Code: packet.NotAuthorized}
		}
		refused := r.dial(v)
		refused.send(connect(v))
		if v == v5 {
			refused.left(connack(packet.NotAuthorized, ""))
		} else {
			refused.left(connack(packet.RefusedNotAuthorized, ""))
		}
		d.stays()
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		// The Servers of several listeners share what they know.
		shared := mqtt.NewSessions()
		r.srv = r.server(r.clk, shared)
		old := r.open(v)
		r.srv = r.server(r.clk, shared)
		d := r.open(v)
		over(old)
		d.stays()
	})
}

// TestTakenOverWait: a later connection waits for the Will Message of the earlier one, but no longer
// than a goodbye takes. One that ends while it waits is never open, and the next one waits in its
// place.
func TestTakenOverWait(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		end := r.slow("gone")
		r.open(v, willed)
		second := r.dial(v)
		second.send(connect(v))
		r.pass(5*time.Second - 1)
		second.want()
		r.said("connect d", "d, will: gone bye")
		third := r.dial(v)
		third.send(connect(v))
		second.left()
		r.saidToo("connect d", "d ends: taken over, Session taken over", "failed "+v.String()+": taken over, Session taken over")
		third.want()
		end("gone", mqtt.Result{})
		if ack, ok := third.next().(*packet.Connack); !ok || ack.Code != packet.Success {
			t.Errorf("the CONNECT got %s", show(ack))
		}
		third.stays()
	})
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.slow("gone")
		r.open(v, willed)
		d := r.dial(v)
		d.send(connect(v))
		synctest.Wait()
		r.conn.Drain(packet.ServerShuttingDown)
		if v == v5 {
			d.left(connack(packet.ServerUnavailable, ""))
		} else {
			d.left(connack(packet.RefusedUnavailable, ""))
		}
		r.cancel()
	})
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		r.slow("gone")
		r.open(v, willed)
		d := r.dial(v)
		d.send(connect(v))
		r.pass(5*time.Second - 1)
		d.want()
		r.pass(1)
		if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
			t.Errorf("the CONNECT got %s", show(ack))
		}
		r.cancel()
	})
}

// TestEndedWhileAsked: a connection that ended while the Handler decided takes the place of no other.
func TestEndedWhileAsked(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
			c.Conn.Drain(packet.AdministrativeAction)
			return mqtt.Answer{Key: "d", Will: true}
		}
		drained := r.dial(v)
		drained.send(connect(v, willed))
		if v == v5 {
			drained.left(connack(packet.ServerUnavailable, ""))
		} else {
			drained.left(connack(packet.RefusedUnavailable, ""))
		}
		r.said("connect d", "d ends: shutdown, Administrative action", "failed "+v.String()+": shutdown, Administrative action")
		d.stays()
	})
}

// TestCanceled: when the context of Serve ends, so does the connection, at once and without a word. The
// messages that run are canceled, and a device that waits for the answer to one sends it again.
func TestCanceled(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.publish = func(ctx context.Context, _ *mqtt.Message) mqtt.Result {
			<-ctx.Done()
			return mqtt.Result{Code: packet.UnspecifiedError}
		}
		d := r.open(v)
		d.send(message(1, "t", ""))
		d.stays()
		r.cancel()
		d.left()
		r.said("d: t ", "message "+v.String()+": refused, Unspecified error", "d ends: canceled, Unspecified error", "closed "+v.String()+": canceled, Unspecified error")
	})
}

// TestLastPacketArrives: what the device still sends when its connection ends does not cost it the last
// packets that it was sent, which a connection closed over unread bytes would lose.
func TestLastPacketArrives(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		d.send(message(1, "t", ""))
		synctest.Wait()
		d.raw("\x00\x00")
		for range 20 {
			d.send(message(2, "t", "behind what is not allowed"))
		}
		if v == v5 {
			d.left(puback(1, 0, ""), disconnect(packet.MalformedPacket, "unknown packet: there is no packet of this type"))
		} else {
			d.left(puback(1, 0, ""))
		}
	})
}

// TestWithoutHooks: nobody has to count anything.
func TestWithoutHooks(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.srv = mqtt.New(mqtt.Config{Clock: r.clk, Handler: r})
		r.publish = func(context.Context, *mqtt.Message) mqtt.Result { panic("nobody hears of it") }
		d := r.open(v, willed)
		d.send(message(0, "t", ""), &packet.Subscribe{ID: 1, Filters: filters("a")})
		synctest.Wait()
		_ = d.conn.CloseWrite()
		refused := r.dial(v)
		refused.raw("\x00")
		refused.left()
		synctest.Wait()
		r.mu.Lock()
		defer r.mu.Unlock()
		r.ended = r.served
	})
}

// TestWords: what an End and a Message are told as has a word for each value.
func TestWords(t *testing.T) {
	var causes, outcomes []string
	for c := range mqtt.Faulted + 2 {
		causes = append(causes, c.String())
	}
	for o := range mqtt.Dropped + 2 {
		outcomes = append(outcomes, o.String())
	}
	for _, words := range [][]string{causes, outcomes} {
		known := words[1 : len(words)-1]
		if words[0] != "unknown" || words[len(words)-1] != "unknown" || slices.Contains(known, "unknown") || len(slices.Compact(slices.Sorted(slices.Values(known)))) != len(known) {
			t.Errorf("the words are %q", words)
		}
	}
}
