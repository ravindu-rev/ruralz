// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/internal/mqtt/packet"
)

// closed is what a server hears once the device has closed the connection.
const closed = "closed"

// server is the other end of a connection, as a test plays it. It does nothing of its own accord.
type server struct {
	t    *testing.T
	v    packet.Version
	clk  *clocktest.Fake
	conn net.Conn
	in   *packet.Reader
	// cut ends the context of the exchange.
	cut context.CancelCauseFunc
}

// next returns the next packet of the device, and nil once the connection has ended.
func (s *server) next() packet.Packet {
	s.t.Helper()
	var p packet.Packet
	var err error
	if s.in == nil {
		s.in = packet.NewReader(s.conn, packet.Client, packet.Limits{Packet: packet.MaxSize, Head: packet.MaxSize})
		var c *packet.Connect
		if c, err = s.in.Connect(); err == nil {
			p = c
		}
	} else {
		p, err = s.in.Next()
	}
	if _, broken := errors.AsType[*packet.Error](err); broken {
		s.t.Errorf("the device sent what no server takes: %v", err)
	}
	if err != nil {
		return nil
	}
	return p
}

// hears checks what the device sends next, in a few words each.
func (s *server) hears(want ...string) {
	s.t.Helper()
	for _, w := range want {
		got := closed
		switch p := s.next().(type) {
		case nil:
		case *packet.Connect:
			got = fmt.Sprintf("CONNECT %s as %s", p.Version, p.ClientID)
		case *packet.Publish:
			b := make([]byte, s.in.Unread())
			if err := s.in.ReadPayload(b); err != nil {
				s.t.Errorf("the payload: %v", err)
			}
			got = fmt.Sprintf("PUBLISH %d to %s: %s", p.ID, p.Topic, b)
		case *packet.Disconnect:
			got = fmt.Sprintf("DISCONNECT %d", p.Code)
		default:
			got = p.Type().String()
		}
		if got != w {
			s.t.Errorf("the server hears %q, want %q", got, w)
		}
	}
}

// says sends packets to the device.
func (s *server) says(ps ...packet.Packet) {
	s.t.Helper()
	var b []byte
	for _, p := range ps {
		var err error
		if b, err = p.Append(b, s.v); err != nil {
			s.t.Errorf("a %s that no server sends: %v", p.Type(), err)
		}
	}
	s.raw(string(b))
}

// raw sends bytes that need not be a packet.
func (s *server) raw(b string) { _, _ = io.WriteString(s.conn, b) }

// letsIn takes the CONNECT and accepts it.
func (s *server) letsIn() {
	s.t.Helper()
	s.hears(hello(s.v))
	s.says(&packet.Connack{})
}

// takes lets the device in and takes its message.
func (s *server) takes() {
	s.t.Helper()
	s.letsIn()
	s.hears(message)
}

// hello is the CONNECT of the device, and message its message, as hears has them.
func hello(v packet.Version) string { return fmt.Sprintf("CONNECT %s as sensor-7", v) }

const message = "PUBLISH 1 to sensors/kitchen: 21.5"

// because returns the properties of a packet with a Reason String.
func because(reason string) (p packet.Properties) {
	p.SetText(packet.ReasonString, reason)
	return p
}

// device is what the device of a test sends.
func device(v packet.Version, qos packet.QoS) (*packet.Connect, *packet.Publish) {
	return &packet.Connect{Version: v, ClientID: "sensor-7"}, &packet.Publish{QoS: qos, Topic: "sensors/kitchen", Payload: []byte("21.5")}
}

// versions are the versions of MQTT that a device speaks.
func versions() []packet.Version { return []packet.Version{packet.V5, packet.V311} }

// play runs Exchange against a server that plays script, in a bubble in which nothing but the two
// runs. Whatever Exchange leaves running ends the test.
func play(t *testing.T, connect *packet.Connect, publish *packet.Publish, script func(s *server)) (a Answer, err error) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		near, far := net.Pipe()
		ctx, cut := context.WithCancelCause(t.Context())
		defer cut(nil)
		s := &server{t: t, v: connect.Version, clk: clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)), conn: near, cut: cut}
		over := make(chan struct{})
		go func() {
			defer close(over)
			a, err = Exchange(ctx, s.clk, far, connect, publish)
		}()
		script(s)
		synctest.Wait()
		_ = near.Close()
		<-over
		if n := s.clk.Pending(); n != 0 {
			t.Errorf("%d timers are still set", n)
		}
	})
	return a, err
}

// TestExchange: what a device learns of each answer of a server, and what the two say to each other
// until the connection is over.
func TestExchange(t *testing.T) {
	const reason = "RZ-AUTH-001"
	for _, tt := range []struct {
		name string
		// only is the one version that has such an answer, 0 for both.
		only   packet.Version
		qos    packet.QoS
		script func(s *server)
		want   Answer
	}{
		{"a PUBACK", 0, packet.AtLeastOnce, func(s *server) {
			s.takes()
			s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
			s.hears("DISCONNECT 0")
		}, Answer{Accepted: true, Packet: packet.TypePuback}},
		{"a PUBACK with a reason", packet.V5, packet.AtLeastOnce, func(s *server) {
			s.takes()
			s.says(&packet.Ack{Of: packet.TypePuback, ID: 1, Code: packet.NotAuthorized, Properties: because(reason)})
			s.hears("DISCONNECT 0")
		}, Answer{Accepted: true, Packet: packet.TypePuback, Code: packet.NotAuthorized, Reason: reason}},
		{"a PUBACK behind a PINGRESP", 0, packet.AtLeastOnce, func(s *server) {
			s.takes()
			s.says(&packet.Pingresp{}, &packet.Ack{Of: packet.TypePuback, ID: 1})
			s.hears("DISCONNECT 0")
		}, Answer{Accepted: true, Packet: packet.TypePuback}},
		{"a PINGRESP behind a message of QoS 0", 0, packet.AtMostOnce, func(s *server) {
			s.letsIn()
			s.hears("PUBLISH 0 to sensors/kitchen: 21.5", "PINGREQ")
			s.says(&packet.Pingresp{})
			s.hears("DISCONNECT 0")
		}, Answer{Accepted: true, Packet: packet.TypePingresp}},
		{"a CONNACK that refuses", packet.V5, packet.AtLeastOnce, func(s *server) {
			s.hears(hello(s.v))
			s.says(&packet.Connack{Code: packet.BadUserNameOrPassword, Properties: because(reason)})
			s.hears(closed)
		}, Answer{Packet: packet.TypeConnack, Code: packet.BadUserNameOrPassword, Reason: reason}},
		{"a return code that refuses", packet.V311, packet.AtLeastOnce, func(s *server) {
			s.hears(hello(s.v))
			s.says(&packet.Connack{Code: packet.RefusedCredentials})
			s.hears(closed)
		}, Answer{Packet: packet.TypeConnack, Code: packet.RefusedCredentials}},
		{"a DISCONNECT", packet.V5, packet.AtLeastOnce, func(s *server) {
			s.takes()
			s.says(&packet.Disconnect{Code: packet.ServerShuttingDown, Properties: because("RZ-RT-016")})
			s.hears(closed)
		}, Answer{Accepted: true, Packet: packet.TypeDisconnect, Code: packet.ServerShuttingDown, Reason: "RZ-RT-016"}},
		{"a DISCONNECT behind a message of QoS 0", packet.V5, packet.AtMostOnce, func(s *server) {
			s.letsIn()
			s.hears("PUBLISH 0 to sensors/kitchen: 21.5", "PINGREQ")
			s.says(&packet.Disconnect{Code: packet.AdministrativeAction})
			s.hears(closed)
		}, Answer{Accepted: true, Packet: packet.TypeDisconnect, Code: packet.AdministrativeAction}},
		{"no CONNACK", 0, packet.AtLeastOnce, func(s *server) {
			s.hears(hello(s.v))
			_ = s.conn.Close()
		}, Answer{}},
		{"no PUBACK", 0, packet.AtLeastOnce, func(s *server) {
			s.takes()
			_ = s.conn.Close()
		}, Answer{Accepted: true}},
		{"no PINGRESP", 0, packet.AtMostOnce, func(s *server) {
			s.letsIn()
			_ = s.conn.Close()
		}, Answer{Accepted: true}},
	} {
		for _, v := range versions() {
			if tt.only != 0 && tt.only != v {
				continue
			}
			t.Run(tt.name+"/"+v.String(), func(t *testing.T) {
				connect, publish := device(v, tt.qos)
				got, err := play(t, connect, publish, tt.script)
				if err != nil || got != tt.want {
					t.Errorf("Exchange() = %+v, %v, want %+v", got, err, tt.want)
				}
			})
		}
	}
}

// TestNoMessage: a device without a message says goodbye as soon as it is let in, and one that is not hears
// why.
func TestNoMessage(t *testing.T) {
	for _, v := range versions() {
		t.Run("let in/"+v.String(), func(t *testing.T) {
			connect, _ := device(v, 0)
			got, err := play(t, connect, nil, func(s *server) {
				s.letsIn()
				s.hears("DISCONNECT 0")
			})
			if want := (Answer{Accepted: true, Packet: packet.TypeConnack}); err != nil || got != want {
				t.Errorf("Exchange() = %+v, %v, want %+v", got, err, want)
			}
		})
		t.Run("refused/"+v.String(), func(t *testing.T) {
			connect, _ := device(v, 0)
			code := map[packet.Version]packet.ReasonCode{packet.V5: packet.NotAuthorized, packet.V311: packet.RefusedNotAuthorized}[v]
			got, err := play(t, connect, nil, func(s *server) {
				s.hears(hello(s.v))
				s.says(&packet.Connack{Code: code})
				s.hears(closed)
			})
			if want := (Answer{Packet: packet.TypeConnack, Code: code}); err != nil || got != want {
				t.Errorf("Exchange() = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

// TestWhatTheDeviceSends: the CONNECT and the message are those of the caller, with a session of its own, a keep
// alive, the size of a packet that the device takes and a Packet Identifier. What the caller has stays as it is.
func TestWhatTheDeviceSends(t *testing.T) {
	for _, v := range versions() {
		t.Run(v.String(), func(t *testing.T) {
			connect, publish := device(v, packet.AtLeastOnce)
			connect.HasUserName, connect.UserName, connect.HasPassword, connect.Password = true, "name-1", true, "secret-1"
			publish.Properties.SetText(packet.ContentType, "text/plain")
			publish.Properties.AddUser("unit", "celsius")
			hello, sent := *connect, *publish
			if _, err := play(t, connect, publish, func(s *server) {
				c, ok := s.next().(*packet.Connect)
				if !ok {
					t.Fatal("the device sends no CONNECT")
				}
				if !c.CleanStart || c.KeepAlive != 30 || c.ClientID != "sensor-7" || c.UserName != "name-1" || c.Password != "secret-1" || c.Will != nil {
					t.Errorf("the CONNECT is %+v", c)
				}
				if n, ok := c.Properties.Number(packet.MaximumPacketSize); ok != (v == packet.V5) || ok && n != 64<<10 {
					t.Errorf("the device takes packets of %d bytes (%t), want 64 KiB on 5.0", n, ok)
				}
				s.says(&packet.Connack{})
				p, ok := s.next().(*packet.Publish)
				if !ok {
					t.Fatal("the device sends no PUBLISH")
				}
				if p.ID != 1 || p.QoS != packet.AtLeastOnce || p.Retain || p.Dup || p.Topic != "sensors/kitchen" {
					t.Errorf("the PUBLISH is %+v", p)
				}
				var user []string
				for name, value := range p.Properties.User() {
					user = append(user, name+"="+value)
				}
				contentType, _ := p.Properties.Text(packet.ContentType)
				if v == packet.V5 && (contentType != "text/plain" || !slices.Equal(user, []string{"unit=celsius"})) {
					t.Errorf("the PUBLISH has the Content Type %q and the User Properties %q", contentType, user)
				}
				s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
				s.hears("DISCONNECT 0")
			}); err != nil {
				t.Errorf("Exchange() = %v", err)
			}
			if !reflect.DeepEqual(*connect, hello) || !reflect.DeepEqual(*publish, sent) {
				t.Errorf("Exchange() changed what it was given: %+v and %+v", connect, publish)
			}
		})
	}
}

// TestPings: a device that waits for its answer pings each second, so that no keep alive ends its connection.
func TestPings(t *testing.T) {
	for _, v := range versions() {
		t.Run(v.String(), func(t *testing.T) {
			connect, publish := device(v, packet.AtLeastOnce)
			got, err := play(t, connect, publish, func(s *server) {
				s.takes()
				for range 3 {
					synctest.Wait()
					s.clk.Advance(time.Second - 1)
					synctest.Wait()
					if n := s.clk.Pending(); n != 1 {
						t.Errorf("%d timers run before the second is over, want that of the ping", n)
					}
					s.clk.Advance(1)
					s.hears("PINGREQ")
					s.says(&packet.Pingresp{})
				}
				s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
				s.hears("DISCONNECT 0")
			})
			if want := (Answer{Accepted: true, Packet: packet.TypePuback}); err != nil || got != want {
				t.Errorf("Exchange() = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

// TestAnswerBeforeTheEnd: a server may answer a message before it has read all of it. The device hears that, though
// the server reads no more.
func TestAnswerBeforeTheEnd(t *testing.T) {
	for _, tt := range []struct {
		name   string
		answer packet.Packet
		want   Answer
	}{
		{"a DISCONNECT", &packet.Disconnect{Code: packet.PacketTooLarge}, Answer{Accepted: true, Packet: packet.TypeDisconnect, Code: packet.PacketTooLarge}},
		{"a PUBACK", &packet.Ack{Of: packet.TypePuback, ID: 1, Code: packet.QuotaExceeded}, Answer{Accepted: true, Packet: packet.TypePuback, Code: packet.QuotaExceeded}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			connect, publish := device(packet.V5, packet.AtLeastOnce)
			publish.Payload = []byte(strings.Repeat("x", 1<<20))
			got, err := play(t, connect, publish, func(s *server) {
				s.letsIn()
				if _, ok := s.next().(*packet.Publish); !ok {
					t.Error("the device sends no PUBLISH")
				}
				s.says(tt.answer)
				synctest.Wait()
				// The goodbye of a device whose message nobody takes has to wait no longer than this.
				s.clk.Advance(leaveTime)
			})
			if err != nil || got != tt.want {
				t.Errorf("Exchange() = %+v, %v, want %+v", got, err, tt.want)
			}
		})
	}
}

// lateConn is a connection on which the time of the exchange is up as the first byte comes.
type lateConn struct {
	net.Conn
	up  func()
	say io.Reader
}

func (c lateConn) Read(b []byte) (int, error) {
	c.up()
	return c.say.Read(b)
}

// TestLateAnswer: what a server says once the time of the exchange is up is no answer.
func TestLateAnswer(t *testing.T) {
	errUp := errors.New("the time is up")
	for _, v := range versions() {
		t.Run(v.String(), func(t *testing.T) {
			say, err := (&packet.Connack{}).Append(nil, v)
			if err != nil {
				t.Fatal(err)
			}
			near, far := net.Pipe()
			t.Cleanup(func() { _ = near.Close() })
			ctx, cut := context.WithCancelCause(t.Context())
			defer cut(nil)
			connect, _ := device(v, 0)
			got, err := Exchange(ctx, clocktest.New(time.Time{}), lateConn{Conn: far, up: func() { cut(errUp) }, say: strings.NewReader(string(say))}, connect, nil)
			if !errors.Is(err, errUp) || got != (Answer{}) {
				t.Errorf("Exchange() = %+v, %v, want the cause of its context", got, err)
			}
		})
	}
}

// TestNoAnswer: what a server may not send ends the exchange with an error that says what came. So does a
// connection that ends within a packet.
func TestNoAnswer(t *testing.T) {
	const tooLarge = "\x40\xff\xff\x7f" // the head of a PUBACK of 2 MiB
	for _, tt := range []struct {
		name string
		only packet.Version
		qos  packet.QoS
		// in says that the device is let in, and its message taken, before that comes.
		in   bool
		that func(s *server)
		want string
	}{
		{"a PINGRESP before the CONNACK", 0, 1, false, func(s *server) { s.says(&packet.Pingresp{}) }, "the server sent a packet that nothing asked for: PINGRESP"},
		{"a second CONNACK", 0, 1, true, func(s *server) { s.says(&packet.Connack{}) }, "the server sent a packet that nothing asked for: CONNACK"},
		{"a message", 0, 1, true, func(s *server) { s.says(&packet.Publish{Topic: "t"}) }, "the server sent a packet that nothing asked for: PUBLISH"},
		{"a SUBACK", 0, 1, true, func(s *server) { s.says(&packet.Suback{ID: 1, Codes: []packet.ReasonCode{0}}) }, "the server sent a packet that nothing asked for: SUBACK"},
		{"a PUBACK of another message", 0, 1, true, func(s *server) { s.says(&packet.Ack{Of: packet.TypePuback, ID: 2}) }, "the server sent a packet that nothing asked for: PUBACK"},
		{"a PUBREC", 0, 1, true, func(s *server) { s.says(&packet.Ack{Of: packet.TypePubrec, ID: 1}) }, "the server sent a packet that nothing asked for: PUBREC"},
		{"a PUBACK for QoS 0", 0, 0, true, func(s *server) { s.says(&packet.Ack{Of: packet.TypePuback, ID: 1}) }, "the server sent a packet that nothing asked for: PUBACK"},
		{"an AUTH", packet.V5, 1, true, func(s *server) { s.says(&packet.Auth{Code: packet.ContinueAuthentication, Properties: method()}) }, "the server sent a packet that nothing asked for: AUTH"},
		{"no packet at all", 0, 1, false, func(s *server) { s.raw("HTTP/1.1 400 Bad Request\r\n\r\n") }, "the server sent a packet that MQTT does not allow: "},
		{"a packet that only devices send", 0, 1, true, func(s *server) { s.raw("\xc0\x00") }, "the server sent a packet that MQTT does not allow: "},
		{"a DISCONNECT of 3.1.1", packet.V311, 1, true, func(s *server) { s.raw("\xe0\x00") }, "the server sent a packet that MQTT does not allow: "},
		{"a packet above 64 KiB", 0, 1, true, func(s *server) { s.raw(tooLarge) }, "the server sent a packet that MQTT does not allow: "},
		{"half a CONNACK", 0, 1, false, func(s *server) { s.raw("\x20\x03\x00"); _ = s.conn.Close() }, "the connection ended within a packet: "},
		{"half a PUBACK", 0, 1, true, func(s *server) { s.raw("\x40\x02\x00"); _ = s.conn.Close() }, "the connection ended within a packet: "},
	} {
		for _, v := range versions() {
			if tt.only != 0 && tt.only != v {
				continue
			}
			t.Run(tt.name+"/"+v.String(), func(t *testing.T) {
				connect, publish := device(v, tt.qos)
				got, err := play(t, connect, publish, func(s *server) {
					switch {
					case !tt.in:
						s.hears(hello(v))
					case tt.qos == 0:
						s.letsIn()
						s.hears("PUBLISH 0 to sensors/kitchen: 21.5", "PINGREQ")
					default:
						s.takes()
					}
					tt.that(s)
					s.hears(closed)
				})
				if err == nil || !strings.HasPrefix(err.Error(), tt.want) {
					t.Errorf("Exchange() = %+v, %v, want an error %q", got, err, tt.want)
				}
				if got != (Answer{Accepted: tt.in}) {
					t.Errorf("Exchange() = %+v with its error, want Accepted to be %t and nothing else", got, tt.in)
				}
			})
		}
	}
}

// method returns the properties of an AUTH.
func method() (p packet.Properties) {
	p.SetText(packet.AuthenticationMethod, "m")
	return p
}

// TestEndOfTheContext: the end of the context ends the exchange wherever it is, with the cause as its error.
func TestEndOfTheContext(t *testing.T) {
	late := errors.New("too late")
	for _, tt := range []struct {
		name   string
		script func(s *server)
	}{
		{"before the server reads", func(*server) {}},
		{"before the CONNACK", func(s *server) { s.hears(hello(s.v)) }},
		{"before the server reads the message", func(s *server) { s.letsIn() }},
		{"before the PUBACK", func(s *server) { s.takes() }},
	} {
		for _, v := range versions() {
			t.Run(tt.name+"/"+v.String(), func(t *testing.T) {
				connect, publish := device(v, packet.AtLeastOnce)
				got, err := play(t, connect, publish, func(s *server) {
					tt.script(s)
					synctest.Wait()
					s.cut(late)
					synctest.Wait()
				})
				if !errors.Is(err, late) || got.Packet != 0 {
					t.Errorf("Exchange() = %+v, %v, want the cause of the context", got, err)
				}
			})
		}
	}
}

// TestGoodbye: the device waits for the server to close the connection, for a second at most, and nothing that comes
// then changes the answer that it has.
func TestGoodbye(t *testing.T) {
	want := Answer{Accepted: true, Packet: packet.TypePuback}
	for _, v := range versions() {
		t.Run("the server closes/"+v.String(), func(t *testing.T) {
			connect, publish := device(v, packet.AtLeastOnce)
			got, err := play(t, connect, publish, func(s *server) {
				s.takes()
				s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
				s.hears("DISCONNECT 0")
				s.says(&packet.Pingresp{})
				synctest.Wait()
				if n := s.clk.Pending(); n != 1 {
					t.Errorf("%d timers run while the device waits for the end, want 1", n)
				}
			})
			if err != nil || got != want {
				t.Errorf("Exchange() = %+v, %v, want %+v", got, err, want)
			}
		})
		t.Run("the server does not/"+v.String(), func(t *testing.T) {
			connect, publish := device(v, packet.AtLeastOnce)
			got, err := play(t, connect, publish, func(s *server) {
				s.takes()
				s.says(&packet.Ack{Of: packet.TypePuback, ID: 1})
				s.hears("DISCONNECT 0")
				synctest.Wait()
				s.clk.Advance(time.Second)
				s.hears(closed)
			})
			if err != nil || got != want {
				t.Errorf("Exchange() = %+v, %v, want %+v", got, err, want)
			}
		})
	}
}

// TestTextsThatNoPacketHas: what no packet can have is an error, and nothing is sent.
func TestTextsThatNoPacketHas(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(c *packet.Connect, p *packet.Publish)
	}{
		{"a Client Identifier with a NUL", func(c *packet.Connect, _ *packet.Publish) { c.ClientID = "a\x00b" }},
		{"a topic with a wildcard", func(_ *packet.Connect, p *packet.Publish) { p.Topic = "sensors/#" }},
		{"a User Property above 65,535 bytes", func(_ *packet.Connect, p *packet.Publish) { p.Properties.AddUser("a", strings.Repeat("x", 1<<16)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			connect, publish := device(packet.V5, packet.AtLeastOnce)
			tt.change(connect, publish)
			got, err := play(t, connect, publish, func(s *server) {
				if p := s.next(); p != nil {
					t.Errorf("the device sends a %s", p.Type())
				}
			})
			if _, ok := errors.AsType[*packet.Error](err); !ok || got != (Answer{}) {
				t.Errorf("Exchange() = %+v, %v, want an error of the packet", got, err)
			}
		})
	}
}

// TestReset: a server that closes without reading all that came resets the connection, which is a close
// without a word as any other.
func TestReset(t *testing.T) {
	l, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			conn, err := l.Accept()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			in := packet.NewReader(conn, packet.Client, packet.Limits{Packet: packet.MaxSize, Head: packet.MaxSize})
			if _, err := in.Connect(); err != nil {
				return err
			}
			b, err := (&packet.Connack{}).Append(nil, packet.V311)
			if err != nil {
				return err
			}
			if _, err := conn.Write(b); err != nil {
				return err
			}
			if _, err := in.Next(); err != nil {
				return err
			}
			tcp, ok := conn.(*net.TCPConn)
			if !ok {
				return fmt.Errorf("the connection is a %T", conn)
			}
			return tcp.SetLinger(0)
		}()
	}()
	t.Cleanup(func() { _ = l.Close() })
	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	connect, publish := device(packet.V311, packet.AtLeastOnce)
	got, err := Exchange(t.Context(), clock.Real(), conn, connect, publish)
	if want := (Answer{Accepted: true}); err != nil || got != want {
		t.Errorf("Exchange() = %+v, %v, want %+v", got, err, want)
	}
	if err := <-served; err != nil {
		t.Errorf("the server: %v", err)
	}
}

// broken is a connection whose reads fail.
type broken struct {
	net.Conn
	err error
}

func (b broken) Read([]byte) (int, error) { return 0, b.err }

// TestFailedConnection: a connection that fails of another reason than its end is an error, and no answer.
func TestFailedConnection(t *testing.T) {
	failure := errors.New("remote error: tls: bad certificate")
	near, far := net.Pipe()
	defer func() { _ = near.Close() }()
	connect, publish := device(packet.V5, packet.AtLeastOnce)
	got, err := Exchange(t.Context(), clock.Real(), broken{Conn: far, err: failure}, connect, publish)
	if !errors.Is(err, failure) || got != (Answer{}) {
		t.Errorf("Exchange() = %+v, %v, want the failure of the connection", got, err)
	}
}

// used is a connection that calls use at each read and each write.
type used struct {
	net.Conn
	use func()
}

func (u used) Read(b []byte) (int, error)  { u.use(); return u.Conn.Read(b) }
func (u used) Write(b []byte) (int, error) { u.use(); return u.Conn.Write(b) }

// TestFault: a panic at any use of the connection goes on in Exchange, on whichever goroutine it was, and the
// connection is closed.
func TestFault(t *testing.T) {
	for _, v := range versions() {
		t.Run(v.String(), func(t *testing.T) {
			goroutinetest.EachUse(t, func(use func()) {
				near, far := net.Pipe()
				s := &server{t: t, v: v, conn: near}
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					s.serve()
				}()
				defer func() { <-ended }()
				connect, publish := device(v, packet.AtLeastOnce)
				got, err := Exchange(t.Context(), clocktest.New(time.Time{}), used{Conn: far, use: use}, connect, publish)
				if want := (Answer{Accepted: true, Packet: packet.TypePuback}); err != nil || got != want {
					t.Errorf("Exchange() = %+v, %v without a panic, want %+v", got, err, want)
				}
			})
		})
	}
}

// serve answers the device until its connection has ended.
func (s *server) serve() {
	defer func() { _ = s.conn.Close() }()
	for p := s.next(); p != nil; p = s.next() {
		switch p := p.(type) {
		case *packet.Connect:
			s.says(&packet.Connack{})
		case *packet.Publish:
			if s.in.ReadPayload(make([]byte, s.in.Unread())) != nil {
				return
			}
			s.says(&packet.Ack{Of: packet.TypePuback, ID: p.ID})
		case *packet.Disconnect:
			return
		}
	}
}
