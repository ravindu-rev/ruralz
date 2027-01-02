// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device_test

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/device"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/mqtt/client"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
)

// A conversation is one answer of docs/architecture/07-multi-protocol.md "MQTT listeners" as the device of a
// case of ruralz test run has it.
type conversation struct {
	name string
	// set has the Node give the answer, and meanwhile runs between the CONNACK and the message. Either may be nil.
	set       func(r *rig)
	meanwhile func(r *rig, v packet.Version)
	// change changes what the device sends, nil for nothing.
	change   func(c *packet.Connect, p *packet.Publish)
	v5, v311 client.Answer
}

// The answers that a device of 3.1.1 has in place of most others: none at all, before or after it is let in.
func closedAtOnce() client.Answer { return client.Answer{} }
func closedLater() client.Answer  { return client.Answer{Accepted: true} }

// connack, puback and disconnect are the packets that are an answer.
func connack(c packet.ReasonCode, reason string) client.Answer {
	return client.Answer{Packet: packet.TypeConnack, Code: c, Reason: reason}
}

func puback(c packet.ReasonCode, reason string) client.Answer {
	return client.Answer{Accepted: true, Packet: packet.TypePuback, Code: c, Reason: reason}
}

func disconnect(c packet.ReasonCode, reason string) client.Answer {
	return client.Answer{Accepted: true, Packet: packet.TypeDisconnect, Code: c, Reason: reason}
}

// verdict has the Gate say status and code of every device.
func verdict(status int, code string) func(r *rig) {
	return func(r *rig) {
		r.gate = func(context.Context, *device.Applicant) device.Verdict {
			return device.Verdict{Status: status, Code: code}
		}
	}
}

// ending has every message end so.
func ending(e ingress.Ending) func(r *rig) {
	return func(r *rig) {
		r.runner.Answer(func(context.Context, *ingress.Arrival) ingress.Ending { return e })
	}
}

// small has the Node take packets of a few bytes alone.
func small(r *rig) {
	r.plan.limits.MaxRequestBodyBytes, r.plan.limits.MaxRequestHeaderBytes = 64, 256
	r.publish()
}

// later has the next snapshot be another one.
func later(to func(p *plan)) func(r *rig, v packet.Version) {
	return func(r *rig, _ packet.Version) { r.reload(to) }
}

// conversations returns a conversation for each answer that a listener has for the device of a case.
func conversations() []conversation {
	return []conversation{
		// The sign-in.
		{"401", verdict(401, "RZ-AUTH-001"), nil, nil, connack(0x86, "RZ-AUTH-001"), connack(4, "")},
		{"403", verdict(403, "RZ-AUTH-010"), nil, nil, connack(0x87, "RZ-AUTH-010"), connack(5, "")},
		{"429", verdict(429, "RZ-AUTH-007"), nil, nil, connack(0x97, "RZ-AUTH-007"), connack(3, "")},
		{"503", verdict(503, "RZ-RT-005"), nil, nil, connack(0x88, "RZ-RT-005"), connack(3, "")},
		{"a fault at the sign-in", func(r *rig) {
			r.gate = func(context.Context, *device.Applicant) device.Verdict { panic(errors.New("secret-1")) }
		}, nil, nil, connack(0x80, ""), closedAtOnce()},
		{"a CONNECT that is too large", small, nil, func(c *packet.Connect, _ *packet.Publish) {
			c.Password = strings.Repeat("x", 300)
		}, connack(0x95, "CONNECT: has more bytes than it may have"), closedAtOnce()},

		// The answer to a message.
		{"200", ending(ingress.Ending{Status: 200}), nil, nil, puback(0, ""), puback(0, "")},
		{"403 of a Policy", ending(ingress.Ending{Status: 403, Code: "RZ-AUTH-010"}), nil, nil, puback(0x87, "RZ-AUTH-010"), puback(0, "")},
		{"no Route", ending(ingress.Ending{Status: 404, Code: "RZ-RT-001"}), nil, nil, puback(0x90, "RZ-RT-001"), puback(0, "")},
		{"404 of the Upstream", ending(ingress.Ending{Status: 404}), nil, nil, puback(0x83, ""), puback(0, "")},
		{"429 of a Policy", ending(ingress.Ending{Status: 429, Code: "RZ-RL-001"}), nil, nil, puback(0x97, "RZ-RL-001"), closedLater()},
		{"502", ending(ingress.Ending{Status: 502, Code: "RZ-UP-001"}), nil, nil, puback(0x80, "RZ-UP-001"), closedLater()},

		// The end of the connection in its place.
		{"a fault over the device", nil, func(r *rig, _ packet.Version) {
			r.plan.listener(first, func(m *snapshot.ListenerMQTT) { m.Keeper = broken{} })
			r.publish()
		}, nil, disconnect(0x80, ""), closedLater()},
		{"a revoked credential", nil, later(policy(filter.Revoked)), nil, disconnect(0x87, ""), closedLater()},
		{"a Drain", nil, func(r *rig, _ packet.Version) {
			r.srv.Drain()
			r.streams.Drain(0)
		}, nil, disconnect(0x8B, ""), closedLater()},
		{"another device with the same name", nil, func(r *rig, v packet.Version) {
			r.dial(v, second).SignIn(devicetest.As("sensor", ""), devicetest.Named("sensor-7"))
		}, nil, disconnect(0x8E, ""), closedLater()},
		{"a message that is too large", small, nil, func(_ *packet.Connect, p *packet.Publish) {
			p.Payload = []byte(strings.Repeat("x", 1000))
		}, disconnect(0x95, "PUBLISH: has more bytes than it may have"), closedLater()},
		{"another port of the listener", nil, later(func(p *plan) {
			p.listener(first, func(m *snapshot.ListenerMQTT) { m.Digest = digest("another port") })
		}), nil, disconnect(0x98, ""), closedLater()},
		{"a credential that expired", nil, later(policy(filter.Expired)), nil, disconnect(0xA0, ""), closedLater()},
	}
}

// between is the connection of a device. before runs as the device is about to send its message, which is the
// second time that it writes.
type between struct {
	net.Conn
	writes int
	before func()
}

func (b *between) Write(p []byte) (int, error) {
	if b.writes++; b.writes == 2 && b.before != nil {
		b.before()
	}
	return b.Conn.Write(p)
}

// exchange has the device of a case send its message to the first listener.
func (r *rig) exchange(v packet.Version, qos packet.QoS, of conversation) (client.Answer, error) {
	if of.set != nil {
		of.set(r)
	}
	connect := &packet.Connect{Version: v, ClientID: "sensor-7"}
	devicetest.As("sensor", "secret-1")(connect)
	publish := &packet.Publish{QoS: qos, Topic: "sensors/kitchen", Payload: []byte("21.5")}
	if of.change != nil {
		of.change(connect, publish)
	}
	conn := &between{Conn: r.plug(first)}
	if of.meanwhile != nil {
		conn.before = func() { of.meanwhile(r, v) }
	}
	return client.Exchange(r.t.Context(), r.clk, conn, connect, publish)
}

// TestTheDeviceOfACase: the device that ruralz test run has for its mqtt cases hears every answer of a listener as
// it is, and a message of QoS 0 is read once the listener has answered the PINGREQ behind it.
func TestTheDeviceOfACase(t *testing.T) {
	for _, tt := range conversations() {
		each(t, tt.name, func(t *testing.T, r *rig, v packet.Version) {
			want := map[packet.Version]client.Answer{v5: tt.v5, v311: tt.v311}[v]
			if got, err := r.exchange(v, packet.AtLeastOnce, tt); err != nil || got != want {
				t.Errorf("the device has the answer %+v, %v, want %+v", got, err, want)
			}
		})
		each(t, tt.name+", QoS 0", func(t *testing.T, r *rig, v packet.Version) {
			want := map[packet.Version]client.Answer{v5: tt.v5, v311: tt.v311}[v]
			if tt.v5.Packet == packet.TypePuback {
				want = client.Answer{Accepted: true, Packet: packet.TypePingresp}
			}
			if got, err := r.exchange(v, packet.AtMostOnce, tt); err != nil || got != want {
				t.Errorf("the device has the answer %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

// TestCodesOfTheDevice: the codes that a case can expect are those with which a listener answers its device, all of
// them and no others.
func TestCodesOfTheDevice(t *testing.T) {
	for _, v := range []packet.Version{v5, v311} {
		heard := map[packet.Type][]packet.ReasonCode{packet.TypeConnack: {packet.Success}}
		for _, c := range conversations() {
			a := map[packet.Version]client.Answer{v5: c.v5, v311: c.v311}[v]
			if !slices.Contains(heard[a.Packet], a.Code) {
				heard[a.Packet] = append(heard[a.Packet], a.Code)
			}
		}
		if v == v311 {
			// A PUBACK of 3.1.1 has no code.
			delete(heard, packet.TypePuback)
		}
		for what, codes := range map[packet.Type][]packet.ReasonCode{
			packet.TypeConnack: client.ConnectCodes(v), packet.TypePuback: client.MessageCodes(v), packet.TypeDisconnect: client.DisconnectCodes(v),
		} {
			slices.Sort(heard[what])
			if !slices.Equal(codes, heard[what]) {
				t.Errorf("a case of %s can expect a %s with %v, and a listener answers with %v", v, what, codes, heard[what])
			}
		}
	}
}
