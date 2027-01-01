// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt_test

import (
	"context"
	"maps"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/mqtt/packet"
)

// numbers returns the properties of p that are numbers.
func numbers(p packet.Properties) map[packet.PropertyID]uint32 {
	got := make(map[packet.PropertyID]uint32)
	for id := range packet.PropertyID(64) {
		if n, ok := p.Number(id); ok {
			got[id] = n
		}
	}
	return got
}

// TestConnack: a device with MQTT 5.0 hears everything that it has to keep to, and one with 3.1.1
// that no session of it was kept.
func TestConnack(t *testing.T) {
	rules := map[packet.PropertyID]uint32{
		packet.MaximumQoS: 1, packet.RetainAvailable: 0, packet.SessionExpiryInterval: 0,
		packet.WildcardSubscriptionAvailable: 0, packet.SubscriptionIdentifierAvailable: 0,
		packet.SharedSubscriptionAvailable: 0, packet.TopicAliasMaximum: 0,
		packet.ReceiveMaximum: 4, packet.MaximumPacketSize: 1<<20 + 4<<10,
	}
	tests := []struct {
		name string
		lim  mqtt.Limits
		with func(*packet.Connect)
		more map[packet.PropertyID]uint32
	}{
		{"a keep alive that it may have", mqtt.Limits{}, func(*packet.Connect) {}, nil},
		{"the longest keep alive", mqtt.Limits{}, func(c *packet.Connect) { c.KeepAlive = 1800 }, nil},
		{"a longer one", mqtt.Limits{}, func(c *packet.Connect) { c.KeepAlive = 1801 }, map[packet.PropertyID]uint32{packet.ServerKeepAlive: 1800}},
		{"none", mqtt.Limits{}, func(c *packet.Connect) { c.KeepAlive = 0 }, map[packet.PropertyID]uint32{packet.ServerKeepAlive: 1800}},
		{"a session that is to stay", mqtt.Limits{}, func(c *packet.Connect) {
			c.CleanStart, c.Properties = false, properties(number(packet.SessionExpiryInterval, 3600))
		}, nil},
		{
			"limits below what the protocol can say",
			mqtt.Limits{MaxHeaderBytes: 100},
			func(*packet.Connect) {},
			map[packet.PropertyID]uint32{packet.ReceiveMaximum: 1, packet.MaximumPacketSize: 100, packet.ServerKeepAlive: 1},
		},
		{
			"limits above it",
			mqtt.Limits{ReceiveMaximum: 1 << 20, MaxKeepAlive: 24 * time.Hour, MaxPayloadBytes: 1 << 40, MaxHeaderBytes: 1 << 30},
			func(c *packet.Connect) { c.KeepAlive = 0 },
			map[packet.PropertyID]uint32{packet.ReceiveMaximum: 65535, packet.MaximumPacketSize: 268435460, packet.ServerKeepAlive: 65535},
		},
	}
	for _, tt := range tests {
		bubble(t, tt.name, func(t *testing.T, r *rig) {
			if tt.lim != (mqtt.Limits{}) {
				r.lim = tt.lim
			}
			d := r.dial(v5)
			d.send(connect(v5, tt.with))
			ack, ok := d.next().(*packet.Connack)
			if !ok || ack.Code != packet.Success || ack.SessionPresent || ack.Properties.Has(packet.AssignedClientIdentifier) {
				t.Fatalf("the CONNACK is %s", show(ack))
			}
			want := maps.Clone(rules)
			maps.Copy(want, tt.more)
			if got := numbers(ack.Properties); !maps.Equal(got, want) {
				t.Errorf("the CONNACK says %v, want %v", got, want)
			}
			d.want()
		})
	}
	for name, with := range map[string]func(*packet.Connect){
		"3.1.1":                                 func(*packet.Connect) {},
		"3.1.1, a session that is to stay":      func(c *packet.Connect) { c.CleanStart = false },
		"3.1.1, without a keep alive":           func(c *packet.Connect) { c.KeepAlive = 0 },
		"3.1.1, without a client identifier":    named(""),
		"3.1.1, with a name and a password":     func(c *packet.Connect) { c.HasUserName, c.HasPassword = true, true },
		"3.1.1, with a Will that is to be kept": func(c *packet.Connect) { c.Will = &packet.Will{Topic: "w", Retain: true} },
	} {
		bubble(t, name, func(t *testing.T, r *rig) {
			d := r.dial(v311)
			d.send(connect(v311, with))
			synctest.Wait()
			if got, _ := d.conn.take(); got != "\x20\x02\x00\x00" {
				t.Errorf("the CONNACK is %q", got)
			}
		})
	}
}

// TestAssignedClientIdentifier: a device without a Client Identifier gets one that no other has, which
// the Handler knows it by.
func TestAssignedClientIdentifier(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		got := make(map[string]bool)
		r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
			if got[c.ClientID] || len(c.ClientID) != 26 || !c.Assigned {
				t.Errorf("the client identifier is %q, made by the server: %v", c.ClientID, c.Assigned)
			}
			got[c.ClientID] = true
			return mqtt.Answer{Key: c.ClientID}
		}
		for range 3 {
			d := r.dial(v)
			d.send(connect(v, named("")))
			ack, ok := d.next().(*packet.Connack)
			if !ok || ack.Code != packet.Success {
				t.Fatalf("the CONNECT got %s", show(ack))
			}
			if id, told := ack.Properties.Text(packet.AssignedClientIdentifier); told != (v == v5) || told && !got[id] {
				t.Errorf("the device is told that it is %q", id)
			}
		}
		if len(got) != 3 {
			t.Errorf("three devices got %d client identifiers", len(got))
		}
	})
}

// TestHandlerGets: the Handler hears everything that a CONNECT says, where it comes from, and which
// keep alive the device has.
func TestHandlerGets(t *testing.T) {
	full := func(v packet.Version) *packet.Connect {
		c := connect(v, func(c *packet.Connect) {
			c.CleanStart, c.KeepAlive = false, 7200
			c.HasUserName, c.UserName, c.HasPassword, c.Password = true, "user", true, "pass\x00word"
			c.Will = &packet.Will{Topic: "gone", Payload: []byte("bye"), QoS: packet.AtLeastOnce}
		})
		if v == v5 {
			c.Properties.AddUser("fleet", "a")
			c.Properties.AddUser("fleet", "b")
			c.Will.Properties.SetText(packet.ContentType, "text/plain")
		} else {
			c.Will.Retain = true
		}
		return c
	}
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		sent, got := full(v), (*mqtt.Connect)(nil)
		r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
			got = c
			return mqtt.Answer{}
		}
		r.open(v, func(c *packet.Connect) { *c = *sent })
		if got.Conn == nil {
			t.Error("the Handler does not get the connection")
		}
		want := &mqtt.Connect{
			Version: v, ClientID: "d", HasUserName: true, UserName: "user", HasPassword: true, Password: "pass\x00word",
			KeepAlive: 30 * time.Minute, Will: full(v).Will, Properties: sent.Properties,
			Peer: netip.MustParseAddrPort("198.51.100.9:50123"), Conn: got.Conn,
		}
		want.Will.Retain = false
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the Handler gets %+v, want %+v", got, want)
		}
	})
	bubble(t, "nothing but a password", func(t *testing.T, r *rig) {
		r.answer = func(_ context.Context, c *mqtt.Connect) mqtt.Answer {
			if c.HasUserName || !c.HasPassword || c.Password != "token" || c.Will != nil || !c.CleanStart || c.KeepAlive != time.Minute || c.TLS != nil {
				t.Errorf("the Handler gets %+v", c)
			}
			return mqtt.Answer{}
		}
		r.open(v5, func(c *packet.Connect) { c.HasPassword, c.Password = true, "token" })
	})
}

// TestHandlerRefuses: a device that the Handler refuses is told why in its own version, and nothing
// that it sends behind its CONNECT is looked at.
func TestHandlerRefuses(t *testing.T) {
	tests := []struct {
		name string
		code packet.ReasonCode
		// told is the code of the CONNACK with MQTT 5.0, and returned that with 3.1.1, 0 for a
		// connection that closes without one.
		told, returned packet.ReasonCode
	}{
		{"no valid credential", packet.BadUserNameOrPassword, 0x86, 4},
		{"not allowed", packet.NotAuthorized, 0x87, 5},
		{"too many", packet.QuotaExceeded, 0x97, 3},
		{"nobody can say", packet.ServerUnavailable, 0x88, 3},
		{"banned", packet.Banned, 0x8a, 5},
		{"its client identifier", packet.ClientIdentifierNotValid, 0x85, 2},
		{"another error", packet.ImplementationSpecificError, 0x83, 0},
		{"a code that no CONNACK has", packet.ServerShuttingDown, 0x80, 0},
		{"no code", packet.Success, 0x80, 0},
	}
	for _, tt := range tests {
		for _, v := range both() {
			bubble(t, tt.name+"/"+v.String(), func(_ *testing.T, r *rig) {
				r.srv = mqtt.New(mqtt.Config{Clock: r.clk, Handler: refuses{tt.code}, Hooks: mqtt.Hooks{
					Failed: func(v packet.Version, e mqtt.End) { r.note("failed " + v.String() + ": " + e.Cause.String()); r.end() },
				}})
				d := r.dial(v)
				d.send(connect(v), message(1, "t", "late"), &packet.Pingreq{})
				switch {
				case v == v5:
					d.left(connack(tt.told, "RZ-AUTH-002"))
				case tt.returned != 0:
					d.left(connack(tt.returned, ""))
				default:
					d.left()
				}
				r.said("failed " + v.String() + ": denied")
			})
		}
	}
}

// refuses is a Handler that refuses every device.
type refuses struct{ code packet.ReasonCode }

func (h refuses) Connect(context.Context, *mqtt.Connect) mqtt.Answer {
	return mqtt.Answer{Code: h.code, Reason: "RZ-AUTH-002"}
}

// TestConnectRefused: a CONNECT that the protocol does not allow, or that asks for what there is not,
// never comes before the Handler. A device that speaks another protocol gets no answer at all.
func TestConnectRefused(t *testing.T) {
	raw := func(s string) func(*rig, *device) { return func(_ *rig, d *device) { d.raw(s) } }
	sends := func(with func(*packet.Connect)) func(*rig, *device) {
		return func(_ *rig, d *device) { d.send(connect(d.v, with)) }
	}
	tests := []struct {
		name string
		v    packet.Version
		send func(*rig, *device)
		// code is that of the CONNACK, 0 for none, and end what the hook is told.
		code   packet.ReasonCode
		reason string
		end    string
	}{
		{
			"an authentication method", v5, sends(func(c *packet.Connect) { c.Properties = properties(text(packet.AuthenticationMethod, "SCRAM-SHA-256")) }),
			0x8c, "there is no authentication beside that of the CONNECT", "failed 5.0: denied, Bad authentication method",
		},
		{
			"a Will with QoS 2", v5, sends(func(c *packet.Connect) { c.Will = &packet.Will{Topic: "w", QoS: packet.ExactlyOnce} }),
			0x9b, "there is no QoS 2", "failed 5.0: denied, QoS not supported",
		},
		{
			"a Will with QoS 2", v311, sends(func(c *packet.Connect) { c.Will = &packet.Will{Topic: "w", QoS: packet.ExactlyOnce} }),
			0, "", "failed 3.1.1: denied, QoS not supported",
		},
		{
			"a Will that is to be kept", v5, sends(func(c *packet.Connect) { c.Will = &packet.Will{Topic: "w", Retain: true} }),
			0x9a, "no message is retained", "failed 5.0: denied, Retain not supported",
		},
		{
			"a session to stay without a client identifier", v311, sends(func(c *packet.Connect) { c.ClientID, c.CleanStart = "", false }),
			2, "", "failed 3.1.1: denied, Client Identifier not valid",
		},
		{
			"a later version", 6, raw("\x10\x0d\x00\x04MQTT\x06\x02\x00\x3c\x00\x01d"),
			0x84, "CONNECT: the version of the protocol is neither 3.1.1 nor 5.0", "failed 5.0: violated, Unsupported Protocol Version",
		},
		{
			"version 3.1", v311, raw("\x10\x0f\x00\x06MQIsdp\x03\x02\x00\x3c\x00\x01d"),
			1, "", "failed 3.1.1: violated, Unsupported Protocol Version",
		},
		{
			"a reserved flag", v5, raw("\x10\x0e\x00\x04MQTT\x05\x03\x00\x3c\x00\x00\x01d"),
			0x81, "CONNECT: the reserved connect flag is set", "failed 5.0: violated, Malformed Packet",
		},
		{
			"a reserved flag", v311, raw("\x10\x0d\x00\x04MQTT\x04\x03\x00\x3c\x00\x01d"),
			0, "", "failed 3.1.1: violated, Malformed Packet",
		},
		{
			"more than it may have", v5, raw("\x10\xfe\x1f\x00\x04MQTT\x05"),
			0x95, "CONNECT: has more bytes than it may have", "failed 5.0: violated, Packet too large",
		},
		{"more than it may have", v311, raw("\x10\xfe\x1f\x00\x04MQTT\x04"), 0, "", "failed 3.1.1: violated, Packet too large"},
		{"another packet first", 0, raw("\xc0\x00"), 0, "", "failed unknown: violated, Protocol Error"},
		{"another protocol", 0, raw("GET / HTTP/1.1\r\n\r\n"), 0, "", "failed unknown: violated, Malformed Packet"},
		{"nothing", 0, func(_ *rig, d *device) { _ = d.conn.CloseWrite() }, 0, "", "failed unknown: lost, Unspecified error"},
		{"half of it", v5, func(_ *rig, d *device) { d.raw("\x10\x0e\x00\x04MQTT\x05"); _ = d.conn.CloseWrite() }, 0, "", "failed 5.0: lost, Unspecified error"},
	}
	for _, tt := range tests {
		bubble(t, tt.name+"/"+tt.v.String(), func(_ *testing.T, r *rig) {
			d := r.dial(tt.v)
			if tt.v == 6 {
				d.v = v5
			}
			tt.send(r, d)
			if tt.code == 0 {
				d.left()
			} else {
				d.left(connack(tt.code, tt.reason))
			}
			r.said(tt.end)
		})
	}
}

// TestConnectSize: a CONNECT is at most as large as the head of a request, names and passwords
// included, and one of exactly that size is read.
func TestConnectSize(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		b, err := connect(v, func(c *packet.Connect) { c.HasUserName, c.HasPassword = true, true }).Append(nil, v)
		if err != nil {
			t.Fatal(err)
		}
		// The Remaining Length takes another byte, and so does nothing else.
		room := 4<<10 - len(b) - 1
		r.open(v, func(c *packet.Connect) {
			c.HasUserName, c.HasPassword, c.Password = true, true, strings.Repeat("p", room)
		})
		d := r.dial(v)
		d.send(connect(v, func(c *packet.Connect) {
			c.HasUserName, c.HasPassword, c.Password = true, true, strings.Repeat("p", room+1)
		}))
		if v == v5 {
			d.left(connack(packet.PacketTooLarge, "CONNECT: has more bytes than it may have"))
		} else {
			d.dropped()
		}
		r.said("failed " + v.String() + ": violated, Packet too large")
	})
}

// TestConnectTime: a device has as long for its whole CONNECT as an HTTP client has for the head of
// a request, whether it says nothing or a byte now and then. It gets no answer after that.
func TestConnectTime(t *testing.T) {
	first, err := connect(v5).Append(nil, v5)
	if err != nil {
		t.Fatal(err)
	}
	for name, send := range map[string]func(r *rig, d *device){
		"says nothing": func(r *rig, _ *device) { r.pass(10*time.Second - 1) },
		"stops halfway": func(r *rig, d *device) {
			r.pass(5 * time.Second)
			d.raw(string(first[:9]))
			r.pass(5*time.Second - 1)
		},
		"a byte each second": func(r *rig, d *device) {
			for i := range 9 {
				d.raw(string(first[i]))
				r.pass(time.Second)
			}
			r.pass(time.Second - 1)
		},
	} {
		bubble(t, name, func(t *testing.T, r *rig) {
			d := r.dial(v5)
			send(r, d)
			d.want()
			r.said()
			r.pass(1)
			d.left()
			if got := r.noted(); len(got) != 1 || !strings.HasSuffix(got[0], ": stalled, Unspecified error") {
				t.Errorf("the server told its caller %q", got)
			}
		})
	}
	bubble(t, "comes at the last moment", func(t *testing.T, r *rig) {
		d := r.dial(v5)
		r.pass(10*time.Second - 1)
		d.send(connect(v5))
		if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
			t.Errorf("the CONNECT got %s", show(ack))
		}
		r.pass(time.Minute)
		d.stays()
	})
	// How long the Handler takes is for the Handler to say.
	bubble(t, "waits for the Handler", func(t *testing.T, r *rig) {
		decided := make(chan struct{})
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { <-decided; return mqtt.Answer{} }
		d := r.dial(v5)
		d.send(connect(v5))
		r.pass(time.Hour)
		d.want()
		close(decided)
		if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
			t.Errorf("the CONNECT got %s", show(ack))
		}
	})
}

// TestBehindConnect: what a device sends without waiting for the CONNACK is taken once it is
// connected, and not before.
func TestBehindConnect(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		decided := make(chan struct{})
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { <-decided; return mqtt.Answer{} }
		d := r.dial(v)
		d.send(connect(v), message(7, "t", "early"), &packet.Pingreq{})
		r.said("connect d")
		close(decided)
		if ack, ok := d.next().(*packet.Connack); !ok || ack.Code != packet.Success {
			t.Errorf("the first answer is %s", show(ack))
		}
		if got := r.noted(); len(got) != 3 || got[0] != "opened "+v.String() || got[1] != "d: t early" {
			t.Errorf("the server told its caller %q", got)
		}
		// The PUBACK and the PINGRESP have no order.
		answers := map[packet.Type]bool{d.next().Type(): true, d.next().Type(): true}
		if !answers[packet.TypePuback] || !answers[packet.TypePingresp] {
			t.Errorf("the device gets %v", answers)
		}
		d.want()
	})
}

// TestHandlerPanics: a Handler that panics refuses the device, and the Node goes on.
func TestHandlerPanics(t *testing.T) {
	each(t, func(_ *testing.T, r *rig, v packet.Version) {
		r.answer = func(context.Context, *mqtt.Connect) mqtt.Answer { panic("no such Consumer") }
		d := r.dial(v)
		d.send(connect(v))
		if v == v5 {
			d.left(connack(packet.UnspecifiedError, ""))
		} else {
			d.left()
		}
		r.said("connect d", "panicked: no such Consumer", "failed "+v.String()+": denied, Unspecified error")
	})
}

// TestHandlerContext: the context of the Handler ends with the connection, and not before.
func TestHandlerContext(t *testing.T) {
	tests := []struct {
		name string
		end  func(r *rig, c *mqtt.Conn)
		code packet.ReasonCode
		want string
	}{
		{"the connection is drained", func(_ *rig, c *mqtt.Conn) { c.Drain(packet.AdministrativeAction) }, packet.ServerUnavailable, "shutdown, Administrative action"},
		{"the server shuts down", func(r *rig, _ *mqtt.Conn) { r.shutdown(r.t.Context()) }, packet.ServerUnavailable, "shutdown, Server shutting down"},
		{"Serve is canceled", func(r *rig, _ *mqtt.Conn) { r.cancel() }, 0, "canceled, Unspecified error"},
	}
	for _, tt := range tests {
		bubble(t, tt.name, func(_ *testing.T, r *rig) {
			var conn *mqtt.Conn
			r.answer = func(ctx context.Context, c *mqtt.Connect) mqtt.Answer {
				conn = c.Conn
				<-ctx.Done()
				return mqtt.Answer{}
			}
			d := r.dial(v5)
			d.send(connect(v5))
			r.pass(time.Hour)
			r.said("connect d")
			tt.end(r, conn)
			if tt.code == 0 {
				d.left()
			} else {
				d.left(connack(tt.code, ""))
			}
			// The Session that the Handler gave all the same hears of the end.
			r.said("d ends: "+tt.want, "failed 5.0: "+tt.want)
		})
	}
}

// TestNotAsked: a connection that ended while its CONNECT was on its way does not come before the
// Handler.
func TestNotAsked(t *testing.T) {
	each(t, func(t *testing.T, r *rig, v packet.Version) {
		if err := r.srv.Shutdown(t.Context(), packet.ServerShuttingDown); err != nil {
			t.Fatal(err)
		}
		d := r.dial(v)
		_, _ = d.conn.Write([]byte("\x10"))
		d.dropped()
		r.said("failed unknown: shutdown, Server shutting down")
	})
}

// TestSmallestAnswers: nobody gets a packet above the size that they can take. A Reason String is
// left out for that (MQTT-3.2.2-19), and a device that cannot take an answer without it cannot
// be served (MQTT-3.1.2-24).
func TestSmallestAnswers(t *testing.T) {
	bubble(t, "no room for the CONNACK", func(_ *testing.T, r *rig) {
		d := r.dial(v5)
		d.send(connect(v5, func(c *packet.Connect) { c.Properties = properties(number(packet.MaximumPacketSize, 20)) }))
		d.left(connack(packet.PacketTooLarge, ""))
		r.said("connect d", "d ends: denied, Packet too large", "failed 5.0: denied, Packet too large")
	})
	bubble(t, "no room for any", func(_ *testing.T, r *rig) {
		d := r.dial(v5)
		d.send(connect(v5, func(c *packet.Connect) { c.Properties = properties(number(packet.MaximumPacketSize, 4)) }))
		d.left()
	})
	bubble(t, "room for the code", func(_ *testing.T, r *rig) {
		r.srv = mqtt.New(mqtt.Config{Clock: r.clk, Handler: refuses{packet.NotAuthorized}, Hooks: mqtt.Hooks{Failed: func(packet.Version, mqtt.End) { r.end() }}})
		for size, reason := range map[uint32]string{18: "", 19: "RZ-AUTH-002"} {
			d := r.dial(v5)
			d.send(connect(v5, func(c *packet.Connect) { c.Properties = properties(number(packet.MaximumPacketSize, size)) }))
			d.left(connack(packet.NotAuthorized, reason))
		}
	})
}
