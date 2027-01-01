// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// change is what a later snapshot has that ends the connection of a device of the Consumer "sensor" on the
// first listener.
type change struct {
	name string
	to   func(p *plan)
	// hears is what the device hears in the end, and counts the reason in the metrics.
	hears  string
	counts int
}

// policy returns what has the Policy of the first listener say s of every credential.
func policy(s filter.Standing) func(p *plan) {
	return func(p *plan) { p.listener(first, func(m *snapshot.ListenerMQTT) { m.Keeper = saying(s) }) }
}

// changes are the rows of docs/architecture/07-multi-protocol.md "MQTT listeners", the life of a connection.
func changes() []change {
	return []change{
		{"the credential is revoked", policy(filter.Revoked), "DISCONNECT 0x87", emit.DisconnectRevoked},
		{"a rotation took the credential away", policy(filter.Withdrawn), "DISCONNECT 0x87", emit.DisconnectWithdrawn},
		{"the credential expired", policy(filter.Expired), "DISCONNECT 0xA0", emit.DisconnectExpired},
		{"the credential has another Consumer", policy(filter.Rebound), "DISCONNECT 0x98", emit.DisconnectSuperseded},
		{"the listener is gone", func(p *plan) { delete(p.on, first) }, "DISCONNECT 0x98", emit.DisconnectSuperseded},
		{"the listener is for HTTP", func(p *plan) { p.on[first] = nil }, "DISCONNECT 0x98", emit.DisconnectSuperseded},
		{"the listener changed", func(p *plan) {
			p.listener(first, func(m *snapshot.ListenerMQTT) { m.Digest = digest("another port") })
		}, "DISCONNECT 0x98", emit.DisconnectSuperseded},
		{"the Consumer changed", func(p *plan) { p.consumers["sensor"] = digest("another tier") }, "DISCONNECT 0x98", emit.DisconnectSuperseded},
		{"the Consumer is gone", func(p *plan) { delete(p.consumers, "sensor") }, "DISCONNECT 0x98", emit.DisconnectSuperseded},
	}
}

// counted checks that one connection ended for the reason.
func (r *rig) counted(reason int) {
	r.t.Helper()
	r.served.Wait()
	for i, c := range r.counts.Disconnects {
		var want int64
		if i == reason {
			want = 1
		}
		if got := c.Value(); got != want {
			r.t.Errorf("%d connections ended for the reason %d, want %d", got, i, want)
		}
	}
}

// TestLifeOfAConnection: a snapshot by which the sign-in does not hold ends the connection right after it
// became current, though its device says nothing, and no other connection.
func TestLifeOfAConnection(t *testing.T) {
	for _, c := range changes() {
		each(t, c.name, func(_ *testing.T, r *rig, v packet.Version) {
			d, other := r.open(v), r.dial(v, second)
			r.enter(other, devicetest.As("probe", ""))
			r.reload(c.to)
			r.hears(d, c.hears, devicetest.Closed)
			other.Goes()
			other.Vanish()
			r.served.Wait()
			if n := r.counts.Disconnects[c.counts].Value(); n != 1 {
				r.t.Errorf("the end of the connection is counted %d times at its reason", n)
			}
		})
	}
}

// broken is the Filter of a Policy that has a fault.
type broken struct{}

func (broken) Keeps(*filter.Grant, time.Time) filter.Standing { panic(errors.New("secret-1")) }

// TestFaultOverOneDevice: a fault as the Node looks whether the sign-in of one device holds ends the connection of
// that device, in docs/architecture/03-data-plane.md "Goroutines". The others go on, and are looked at as
// before.
func TestFaultOverOneDevice(t *testing.T) {
	breaks := func(p *plan) { p.listener(first, func(m *snapshot.ListenerMQTT) { m.Keeper = broken{} }) }
	each(t, "as another snapshot becomes current", func(t *testing.T, r *rig, v packet.Version) {
		end := r.hold()
		d, other := r.open(v), r.dial(v, second)
		r.enter(other, devicetest.As("probe", ""))
		d.Publish(1, "slow", "")
		synctest.Wait()
		r.reload(breaks)
		r.faulty()
		end(ingress.Ending{Status: http.StatusOK})
		r.hears(d, "PUBACK 1 0x00", "DISCONNECT 0x80", devicetest.Closed)
		other.Goes()
		r.reload(func(p *plan) { p.consumers["probe"] = digest("another tier") })
		r.hears(other, "DISCONNECT 0x98", devicetest.Closed)
		r.served.Wait()
		for reason, n := range map[int]int64{emit.DisconnectFault: 1, emit.DisconnectSuperseded: 1} {
			if got := r.counts.Disconnects[reason].Value(); got != n {
				t.Errorf("%d connections ended for the reason %d, want %d", got, reason, n)
			}
		}
	})
	each(t, "with a packet of the device", func(_ *testing.T, r *rig, v packet.Version) {
		d := r.open(v)
		breaks(&r.plan)
		r.publish()
		d.Send(&packet.Pingreq{})
		r.hears(d, "DISCONNECT 0x80", devicetest.Closed)
		r.counted(emit.DisconnectFault)
		r.faulty()
	})
}

// carried is the Filter of a Policy that waits for another goroutine, which has a fault.
type carried struct{}

func (carried) Keeps(*filter.Grant, time.Time) filter.Standing {
	goroutinetest.Caught(goroutinetest.Panic).Raise()
	return filter.Kept
}

// TestFaultOfAnotherGoroutine: the log has the type and the place of a fault as they were where it happened, also
// when a message, or the look at a sign-in, had to wait for that goroutine.
func TestFaultOfAnotherGoroutine(t *testing.T) {
	logged := func(r *rig) {
		r.t.Helper()
		s := r.logs.take()
		if !strings.Contains(s, "panic_type=string") || !strings.Contains(s, goroutinetest.Place) {
			r.t.Errorf("the log has %q, want the type and the place of the fault", s)
		}
	}
	alone(t, func(_ *testing.T, r *rig) {
		r.runner.Answer(func(context.Context, *ingress.Arrival) ingress.Ending {
			goroutinetest.Caught(goroutinetest.Panic).Raise()
			return ingress.Ending{}
		})
		d := r.open(v5)
		d.Publish(1, "t", "")
		r.hears(d, "PUBACK 1 0x80")
		logged(r)
		r.reload(func(p *plan) { p.listener(first, func(m *snapshot.ListenerMQTT) { m.Keeper = carried{} }) })
		r.hears(d, "DISCONNECT 0x80", devicetest.Closed)
		logged(r)
	})
}

// TestLifeAtTheNextPacket: the device need not wait for somebody to look at all connections. Its next packet does
// so too, and a message that it brings does not run.
func TestLifeAtTheNextPacket(t *testing.T) {
	for _, c := range changes() {
		each(t, c.name, func(_ *testing.T, r *rig, v packet.Version) {
			d := r.open(v)
			c.to(&r.plan)
			r.publish()
			d.Publish(1, "late", "")
			r.hears(d, c.hears, devicetest.Closed)
			r.counted(c.counts)
			if got := r.topics(); len(got) > 0 {
				r.t.Errorf("messages ran: %q", got)
			}
			if n := r.counts.Messages[emit.IngressRefused].Value(); n != 1 {
				r.t.Errorf("the message is counted %d times as refused", n)
			}
		})
	}
}

// TestLifeWithMessagesAtWork: a message that runs as another snapshot becomes current has its answer before the
// device hears of the end, and one that comes behind it does not run.
func TestLifeWithMessagesAtWork(t *testing.T) {
	for _, c := range changes() {
		each(t, c.name, func(_ *testing.T, r *rig, v packet.Version) {
			end := r.hold()
			d := r.open(v)
			d.Publish(1, "slow", "")
			synctest.Wait()
			r.reload(c.to)
			if code := c.hears[len(c.hears)-4:]; code != "0x87" {
				// A packet that comes upon a credential which is none any more does not wait.
				d.Publish(2, "late", "")
				synctest.Wait()
			}
			end(ingress.Ending{Status: http.StatusOK})
			r.hears(d, "PUBACK 1 0x00", c.hears, devicetest.Closed)
			r.counted(c.counts)
			if got := r.topics(); len(got) != 1 {
				r.t.Errorf("the messages %q ran, want the first alone", got)
			}
		})
	}
}

// TestRevokedAtOnce: a packet that comes upon a credential which is none any more ends the connection without the
// answers that the device waits for. The request that runs goes on to its end.
func TestRevokedAtOnce(t *testing.T) {
	for name, s := range map[string]filter.Standing{"revoked": filter.Revoked, "withdrawn": filter.Withdrawn} {
		each(t, name, func(t *testing.T, r *rig, v packet.Version) {
			end := r.hold()
			d := r.open(v)
			d.Publish(1, "slow", "")
			synctest.Wait()
			r.keeper.says.Store(uint32(s))
			d.Send(&packet.Pingreq{})
			r.hears(d, "DISCONNECT 0x87", devicetest.Closed)
			end(ingress.Ending{Status: http.StatusOK})
			r.served.Wait()
			if n := r.counts.Messages[emit.IngressAccepted].Value(); n != 1 {
				t.Errorf("the request that ran is counted %d times as accepted", n)
			}
		})
	}
}

// TestFits: a message goes by the snapshot that its request has pinned. Where the sign-in does not hold by that
// one, it does not run, and its connection takes no more.
func TestFits(t *testing.T) {
	for _, c := range changes() {
		each(t, c.name, func(t *testing.T, r *rig, v packet.Version) {
			d, own := r.open(v), r.now.Load()
			c.to(&r.plan)
			later := r.make()
			r.runner.Answer(func(_ context.Context, a *ingress.Arrival) ingress.Ending {
				if !a.Fits(own) {
					t.Error("the message does not run on the snapshot of its sign-in")
				}
				if a.Topic != "late" {
					return ingress.Ending{Status: http.StatusOK}
				}
				if a.Fits(later) {
					t.Error("the message runs on the later snapshot")
				}
				return ingress.Ending{Superseded: true}
			})
			d.Publish(1, "before", "")
			r.hears(d, "PUBACK 1 0x00")
			d.Publish(2, "late", "")
			if v == v5 {
				r.hears(d, "PUBACK 2 0x80")
			}
			r.hears(d, c.hears, devicetest.Closed)
			r.counted(c.counts)
		})
	}
}

// TestOtherChanges: a Revision that changes something else ends no connection, whoever looks.
func TestOtherChanges(t *testing.T) {
	for name, to := range map[string]func(p *plan){
		"nothing":          func(*plan) {},
		"the limits":       func(p *plan) { p.limits.MaxRequestBodyBytes++ },
		"another listener": func(p *plan) { delete(p.on, second) },
		"another Consumer": func(p *plan) { p.consumers["probe"] = digest("another tier") },
		"limits of mqtt": func(p *plan) {
			p.listener(first, func(m *snapshot.ListenerMQTT) { m.MaxConnections, m.ReceiveMaximum = 1, 1 })
		},
		"a Filter that keeps": policy(filter.Kept),
	} {
		each(t, name, func(t *testing.T, r *rig, v packet.Version) {
			end := r.hold()
			d := r.open(v)
			d.Publish(1, "slow", "")
			synctest.Wait()
			r.reload(to)
			d.Goes()
			if !r.runner.Arrivals()[0].Fits(r.now.Load()) {
				t.Error("a message does not run on the later snapshot")
			}
			end(ingress.Ending{Status: http.StatusOK})
			r.hears(d, "PUBACK 1 0x00")
			d.Publish(2, "t", "")
			r.hears(d, "PUBACK 2 0x00")
		})
	}
}

// TestLifeWithoutAConsumer: what happens to Consumers is nothing to a device that has none.
func TestLifeWithoutAConsumer(t *testing.T) {
	alone(t, func(_ *testing.T, r *rig) {
		r.gate = r.identified()
		d := r.open(v5, devicetest.As("principal:jwt:i#7", ""))
		r.reload(func(p *plan) { clear(p.consumers) })
		d.Goes()
		r.reload(policy(filter.Rebound))
		r.hears(d, "DISCONNECT 0x98", devicetest.Closed)
	})
}

// TestRevisionDuringSignIn: a snapshot that becomes current while the Policy decides, and that every open
// connection was looked at for already, counts for the device that signs in.
func TestRevisionDuringSignIn(t *testing.T) {
	for _, c := range changes() {
		each(t, c.name, func(t *testing.T, r *rig, v packet.Version) {
			r.gate = func(_ context.Context, a *device.Applicant) device.Verdict {
				v := r.taken(a.UserName)
				c.to(&r.plan)
				r.publish()
				return v
			}
			d := r.dial(v, first)
			d.Connect(devicetest.As("sensor", ""))
			r.hears(d, map[packet.Version]string{v5: "CONNACK 0x88", v311: "CONNACK 0x03"}[v], devicetest.Closed)
			d.Vanish()
			r.served.Wait()
			if n := r.counts.Connects[map[packet.Version]int{v5: emit.MQTT5, v311: emit.MQTT311}[v]][emit.ConnectUnavailable].Value(); n != 1 {
				t.Errorf("the connection is counted %d times as unavailable", n)
			}
		})
	}
}

// TestUntil: the connection ends when the credential expires, with the answers to the messages at work, and a
// message that comes then does not run.
func TestUntil(t *testing.T) {
	each(t, "", func(t *testing.T, r *rig, v packet.Version) {
		r.gate = func(_ context.Context, a *device.Applicant) device.Verdict {
			v := r.taken(a.UserName)
			v.Grant.Until = start().Add(30 * time.Second)
			return v
		}
		end := r.hold()
		d := r.open(v)
		r.pass(30*time.Second - 1)
		d.Goes()
		d.Publish(1, "slow", "")
		r.pass(1)
		d.Publish(2, "late", "")
		synctest.Wait()
		end(ingress.Ending{Status: http.StatusOK})
		r.hears(d, "PUBACK 1 0x00", "DISCONNECT 0xA0", devicetest.Closed)
		r.counted(emit.DisconnectExpired)
		if got := r.topics(); len(got) != 1 {
			t.Errorf("the messages %q ran, want the first alone", got)
		}
	})
}

// TestNoSnapshot: a Node that has let go of its last snapshot has nothing by which a sign-in would not hold.
func TestNoSnapshot(t *testing.T) {
	alone(t, func(_ *testing.T, r *rig) {
		d := r.open(v5)
		r.now.Store(nil)
		r.srv.Revised()
		d.Goes()
	})
}

// TestRevisedDoesNotWait: an activation goes on whether or not somebody looks at the connections meanwhile, and
// whoever does then finds the snapshot of the last one.
func TestRevisedDoesNotWait(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		srv, err := device.New(device.Options{Gate: r.gate, Runner: r.runner, Snapshots: r, Budget: r.budget, Streams: r.streams, Clock: r.clk})
		if err != nil {
			t.Fatal(err)
		}
		r.srv, r.serve = srv, r.serveOn(srv)
		d := r.open(v5)
		for range 3 {
			srv.Revised()
		}
		policy(filter.Rebound)(&r.plan)
		r.publish()
		ctx, cancel := context.WithCancel(t.Context())
		ran := make(chan error, 1)
		go func() { ran <- srv.Run(ctx) }()
		r.hears(d, "DISCONNECT 0x98", devicetest.Closed)
		cancel()
		if err := <-ran; err != nil {
			t.Errorf("Run() = %v", err)
		}
	})
}
