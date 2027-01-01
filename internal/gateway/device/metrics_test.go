// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package device_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/device/devicetest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// TestDisconnects covers docs/architecture/10-observability.md "Ruralz Gateway metrics",
// ruralz_mqtt_disconnects_total: how each connection of a signed-in device that ended is counted. The reasons
// of a snapshot, of another connection of the device and of a Drain have their own tests.
func TestDisconnects(t *testing.T) {
	for _, tt := range []struct {
		name string
		ends func(r *rig, d *devicetest.Device)
		want int
		only packet.Version
	}{
		{"a DISCONNECT", func(_ *rig, d *devicetest.Device) { d.Leave() }, emit.DisconnectByDevice, 0},
		{"a DISCONNECT with the Will Message", func(_ *rig, d *devicetest.Device) { d.Send(&packet.Disconnect{Code: packet.DisconnectWithWill}) }, emit.DisconnectByDevice, v5},
		{"no word", func(_ *rig, d *devicetest.Device) { d.Vanish() }, emit.DisconnectLost, 0},
		{"a silent device", func(r *rig, _ *devicetest.Device) { r.pass(90 * time.Second) }, emit.DisconnectLost, 0},
		{"a packet that stops halfway", func(r *rig, d *devicetest.Device) {
			d.Raw("\x32\x10")
			r.pass(10 * time.Second)
		}, emit.DisconnectLost, 0},
		{"a packet that is not allowed", func(_ *rig, d *devicetest.Device) { d.Raw("\x00\x00") }, emit.DisconnectInvalid, 0},
		{"an answer that is larger than the device takes", func(_ *rig, d *devicetest.Device) {
			s := &packet.Subscribe{ID: 1, Filters: packet.Subscriptions()}
			for range 90 {
				s.Filters.Add("t", packet.NewOptions(packet.AtMostOnce))
			}
			d.Send(s)
		}, emit.DisconnectInvalid, v5},
		{"a revoked credential, and a Drain before", func(r *rig, d *devicetest.Device) {
			end := r.hold()
			d.Publish(1, "slow", "")
			synctest.Wait()
			r.streams.Drain(0)
			r.keeper.says.Store(uint32(filter.Revoked))
			d.Send(&packet.Pingreq{})
			synctest.Wait()
			end(ingress.Ending{Status: http.StatusOK})
		}, emit.DisconnectRevoked, 0},
		{"a message that has to come again", func(_ *rig, d *devicetest.Device) { d.Publish(1, "fails", "") }, emit.DisconnectResend, v311},
		{"a message that has to come again, and a Drain before", func(r *rig, d *devicetest.Device) {
			end := r.hold()
			d.Publish(1, "slow", "")
			synctest.Wait()
			r.streams.Drain(0)
			end(ingress.Ending{Status: http.StatusServiceUnavailable})
		}, emit.DisconnectShutdown, v311},
		{"the end of the context", func(r *rig, _ *devicetest.Device) { r.cut() }, emit.DisconnectShutdown, 0},
	} {
		each(t, tt.name, func(t *testing.T, r *rig, v packet.Version) {
			if tt.only != 0 && v != tt.only {
				t.Skip("the other version has no such end")
			}
			r.runner.Answer(func(context.Context, *ingress.Arrival) ingress.Ending {
				return ingress.Ending{Status: http.StatusServiceUnavailable}
			})
			d := r.open(v, func(c *packet.Connect) {
				if v == v5 {
					c.Properties.SetNumber(packet.MaximumPacketSize, 80)
				}
			})
			version := map[packet.Version]int{v5: emit.MQTT5, v311: emit.MQTT311}[v]
			if n := r.counts.Connections[version].Value(); n != 1 {
				t.Errorf("%d devices are connected, want 1", n)
			}
			tt.ends(r, d)
			r.counted(tt.want)
			if n := r.counts.Connects[version][emit.ConnectAccepted].Value(); n != 1 {
				t.Errorf("%d devices were accepted, want 1", n)
			}
		})
	}
}

// TestConnects covers docs/architecture/10-observability.md "Ruralz Gateway metrics", ruralz_mqtt_connects_total:
// how a CONNECT is counted that nobody asked the Policy about, or whose device was gone. Those that the Policy
// refused have their own test.
func TestConnects(t *testing.T) {
	for _, tt := range []struct {
		name string
		does func(r *rig, d *devicetest.Device)
		// want is the result, and -1 where nothing is counted.
		want int
		only packet.Version
	}{
		{"an authentication method", func(_ *rig, d *devicetest.Device) {
			d.Connect(func(c *packet.Connect) { c.Properties.SetText(packet.AuthenticationMethod, "SCRAM-SHA-256") })
		}, emit.ConnectInvalid, v5},
		{"a Will Message with QoS 2", func(_ *rig, d *devicetest.Device) {
			d.Connect(func(c *packet.Connect) { c.Will = &packet.Will{Topic: "t", QoS: packet.ExactlyOnce} })
		}, emit.ConnectInvalid, 0},
		{"a retained Will Message", func(_ *rig, d *devicetest.Device) {
			d.Connect(func(c *packet.Connect) { c.Will = &packet.Will{Topic: "t", Retain: true} })
		}, emit.ConnectInvalid, v5},
		{"no Client Identifier and no clean session", func(_ *rig, d *devicetest.Device) {
			d.Connect(func(c *packet.Connect) { c.ClientID, c.CleanStart = "", false })
		}, emit.ConnectInvalid, v311},
		{"a flag that is none", func(_ *rig, d *devicetest.Device) {
			d.Raw("\x10\x0d\x00\x04MQTT" + string(rune(d.Version())) + "\x01\x00\x3c\x00\x01d")
		}, emit.ConnectInvalid, 0},
		{"a device that takes no CONNACK of that size", func(_ *rig, d *devicetest.Device) {
			d.Connect(func(c *packet.Connect) { c.Properties.SetNumber(packet.MaximumPacketSize, 8) })
		}, emit.ConnectInvalid, v5},
		{"another protocol", func(_ *rig, d *devicetest.Device) { d.Raw("GET / HTTP/1.1\r\n\r\n") }, -1, 0},
		{"nothing at all", func(r *rig, _ *devicetest.Device) { r.pass(10 * time.Second) }, -1, 0},
		{"gone before a word", func(_ *rig, d *devicetest.Device) { d.Vanish() }, -1, 0},
	} {
		each(t, tt.name, func(t *testing.T, r *rig, v packet.Version) {
			if tt.only != 0 && v != tt.only {
				t.Skip("the other version has no such CONNECT")
			}
			tt.does(r, r.dial(v, first))
			r.served.Wait()
			for i := range r.counts.Connects {
				for result, c := range r.counts.Connects[i] {
					var want int64
					if i == map[packet.Version]int{v5: emit.MQTT5, v311: emit.MQTT311}[v] && result == tt.want {
						want = 1
					}
					if got := c.Value(); got != want {
						t.Errorf("%d connections of the version %d have the result %d, want %d", got, i, result, want)
					}
				}
			}
		})
	}
}

// TestBrokenProtocol: what a device sends that it may not send is in the log at debug level for whoever writes its
// program, without what it sent. Nothing else that ends a connection is there.
func TestBrokenProtocol(t *testing.T) {
	alone(t, func(t *testing.T, r *rig) {
		r.open(v5).Vanish()
		r.served.Wait()
		if s := r.logs.take(); s != "" {
			t.Errorf("the log has %q of a device that is gone", s)
		}
		d := r.open(v5)
		d.Send(&packet.Publish{Topic: "secret-1", QoS: packet.ExactlyOnce, ID: 1, Payload: []byte("secret-2")})
		r.hears(d, "DISCONNECT 0x9B PUBLISH: has QoS 2", devicetest.Closed)
		r.served.Wait()
		s := r.logs.take()
		if strings.Count(s, "\n") != 1 || !strings.Contains(s, "level=DEBUG") || !strings.Contains(s, "listener="+first) || !strings.Contains(s, "has QoS 2") {
			t.Errorf("the log has %q, want one line with the listener and what is wrong", s)
		}
		if strings.Contains(s, "secret") {
			t.Errorf("the log has what the device sent: %s", s)
		}
	})
}
