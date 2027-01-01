// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// The CONNECT asks for MQTT 5 and a session that nothing outlives.
func TestConnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		connected(t, play(t, b).Producer("a:1"))
		in := <-b.connects
		if in.ProtocolName != "MQTT" || in.ProtocolVersion != 5 || !in.CleanStart || in.WillFlag || in.KeepAlive != 30 || in.UsernameFlag || in.PasswordFlag {
			t.Errorf("the client says %v", in)
		}
		want := packets.Properties{ReceiveMaximum: new(uint16(1)), MaximumPacketSize: new(uint32(65536))}
		if got := in.Properties; got.String() != want.String() {
			t.Errorf("the client has the properties\n%v, want\n%v", got, &want)
		}
	})
}

// Two connections of a Node never have the same Client ID, since a broker ends
// the older one then.
func TestClientIDs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		s := play(t, b)
		_, st := connected(t, s.Producer("a:1"))
		connected(t, s.Producer("a:1"))
		wiretest.Soon(t, b.peers, "a connection").end(packets.DisconnectAdministrativeAction, packets.Properties{})
		_ = st.Away(t)
		st.Connected(t)
		seen := map[string]bool{}
		for range 3 {
			id := (<-b.connects).ClientID
			random, ok := strings.CutPrefix(id, "ruralz-"+wiretest.Node+"-")
			if !ok || len(random) != randomPart || strings.Trim(random, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" || seen[id] {
				t.Errorf("the Client ID is %q", id)
			}
			seen[id] = true
		}
	})
}

// The client signs in with the user name and the password as they are, and stays
// away for a while from a broker that refuses them.
func TestSignIn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		b.connack = func(in *packets.Connect, out *packets.Connack) {
			if !in.UsernameFlag || !in.PasswordFlag || in.Username != "ruralz é" || string(in.Password) != "p'a s\x00" {
				out.ReasonCode, out.Properties.ReasonString = packets.ConnackBadUsernameOrPassword, "who are you"
			}
		}
		s := play(t, b)
		s.Play("b:1", b.serve)
		p := s.Producer("a:1", "b:1")
		p.SignIn.Basic = wiretest.Basic("ruralz é", "p'a s\x00")
		c, _ := connected(t, p)
		c.Close(t.Context())

		before := len(s.Asked())
		p.SignIn.Basic = wiretest.Basic("ruralz é", "wrong")
		p.Rand = wiretest.Fixed(0)
		_, st := open(t, p)
		if got := st.Away(t); !wiretest.Refused(got, messaging.ReasonSignIn) || !strings.Contains(got.Error(), "who are you") || strings.Contains(got.Error(), "wrong") {
			t.Errorf("state = %v, want a refused sign-in", got)
		}
		for _, pause := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			wiretest.Due(t, s.Clock, pause)
		}
		wiretest.Armed(t, s.Clock, 8*time.Second)
		if n := len(s.Asked()) - before; n != 4 {
			t.Errorf("the client went to %d brokers in 4 tries after a refused sign-in, want one each", n)
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want once that it is refused", all)
		}
	})
}

// Why a broker takes no connection is what the log says, and what the messages
// that wait for one fail with.
func TestReasonsOfACONNACK(t *testing.T) {
	t.Parallel()
	signIn, busy, quota := messaging.ReasonSignIn, messaging.ReasonBusy, messaging.ReasonQuota
	for code, want := range map[byte]messaging.Reason{
		packets.ConnackMalformedPacket: signIn, packets.ConnackProtocolError: signIn, packets.ConnackUnsupportedProtocolVersion: signIn,
		packets.ConnackInvalidClientID: signIn, packets.ConnackBadUsernameOrPassword: signIn, packets.ConnackNotAuthorized: signIn,
		packets.ConnackBanned: signIn, packets.ConnackBadAuthenticationMethod: signIn, packets.ConnackPacketTooLarge: signIn,

		packets.ConnackUnspecifiedError: busy, packets.ConnackImplementationSpecificError: busy, packets.ConnackServerUnavailable: busy,
		packets.ConnackServerBusy: busy, packets.ConnackUseAnotherServer: busy, packets.ConnackServerMoved: busy, 0xFE: busy,

		packets.ConnackQuotaExceeded: quota, packets.ConnackConnectionRateExceeded: quota,
	} {
		t.Run(fmt.Sprintf("0x%02X", code), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.connack = func(_ *packets.Connect, out *packets.Connack) {
					out.ReasonCode, out.Properties.ReasonString = code, "because"
				}
				_, st := open(t, play(t, b).Producer("a:1"))
				if got := st.Away(t); !wiretest.Refused(got, want) || !strings.Contains(got.Error(), fmt.Sprintf("0x%02X", code)) || !strings.Contains(got.Error(), `"because"`) {
					t.Errorf("state = %v, want %q", got, want)
				}
			})
		})
	}
}

// A broker that knows no MQTT 5 answers a CONNECT as its own version does.
func TestAnOlderVersion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := wiretest.NewStage(t)
		s.Play("a:1", func(conn net.Conn) {
			p := newPeer(conn)
			p.next()
			p.write(packets.CONNACK<<4, 2, 0, 1) // MQTT 3.1.1: unacceptable protocol version.
		})
		_, st := open(t, s.Producer("a:1"))
		if got := st.Away(t); !wiretest.Refused(got, messaging.ReasonSignIn) || !errors.Is(got, errOld) {
			t.Errorf("state = %v, want that the broker speaks an older version", got)
		}
	})
}

// What else a broker says in its CONNACK changes nothing for a client that
// publishes.
func TestWhatABrokerMaySay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		b.connack = limit(func(p *packets.Properties) {
			*p = packets.Properties{
				AssignedClientID: "another", AuthMethod: "SCRAM-SHA-256", AuthData: []byte("x"), TopicAliasMaximum: new(uint16(9)),
				SessionExpiryInterval: new(uint32(0)), ResponseInfo: "x", WildcardSubAvailable: new(byte(0)), SubIDAvailable: new(byte(0)),
				SharedSubAvailable: new(byte(0)), ReasonString: "welcome", User: []packets.User{{Key: "a", Value: "b"}},
			}
		})
		c, st := connected(t, play(t, b).Producer("a:1"))
		for range 2 {
			if err := wiretest.Publish(t, c, order("1")); err != nil {
				t.Errorf("Publish = %v", err)
			}
			if in := wiretest.Soon(t, b.publishes, "a message"); in.Topic != "orders/created" || in.Properties.TopicAlias != nil {
				t.Errorf("the broker got %v, want the topic in words", in)
			}
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it stays connected", all)
		}
	})
}

// What is no CONNACK of MQTT 5 is no connection.
func TestABrokenCONNACK(t *testing.T) {
	t.Parallel()
	const connack = packets.CONNACK << 4
	for name, says := range map[string][]byte{
		"another protocol":                   []byte("HTTP/1.1 400 Bad Request\r\n\r\n"),
		"a PUBACK":                           {packets.PUBACK << 4, 2, 0, 1},
		"an AUTH":                            {packets.AUTH << 4, 2, 0x18, 0},
		"no body":                            {connack, 0},
		"half a body":                        {connack, 1, 0},
		"a length without an end":            {connack, 0xFF, 0xFF, 0xFF, 0xFF, 1},
		"a large packet":                     {connack, 0xFE, 0xFF, 0x03},
		"flags":                              {connack | 1, 3, 0, 0, 0},
		"a property of another packet":       {connack, 5, 0, 0, 2, packets.PropTopicAlias, 0},
		"a session of somebody else":         {connack, 3, 1, 0, 0},
		"a Receive Maximum of zero":          {connack, 6, 0, 0, 3, packets.PropReceiveMaximum, 0, 0},
		"a Maximum Packet Size of zero":      {connack, 8, 0, 0, 5, packets.PropMaximumPacketSize, 0, 0, 0, 0},
		"a broker that ends the connection":  nil,
		"a broker that ends the one it made": {connack},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := wiretest.NewStage(t)
				s.Play("a:1", func(conn net.Conn) {
					p := newPeer(conn)
					p.next()
					p.write(says...)
					if len(says) > 1 {
						_, _ = io.Copy(io.Discard, conn) // The client ends it.
					}
				})
				_, st := open(t, s.Producer("a:1"))
				if got := st.Away(t); got.Kind != resilience.KindConnect {
					t.Errorf("state = %v, want an error of kind connect", got)
				}
			})
		})
	}
}

// The client follows no broker to another address. Who runs the Node reads in
// the log where that one is.
func TestAnotherServer(t *testing.T) {
	t.Parallel()
	for _, code := range []byte{packets.ConnackUseAnotherServer, packets.ConnackServerMoved} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("0x%02X, signed in %v", code, late), func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					b := newBroker()
					if !late {
						b.connack = func(_ *packets.Connect, out *packets.Connack) {
							out.ReasonCode, out.Properties.ServerReference = code, "other.example:1883"
						}
					}
					s := play(t, b)
					_, st := open(t, s.Producer("a:1"))
					if late {
						wiretest.Soon(t, b.peers, "a connection").end(code, packets.Properties{ServerReference: "other.example:1883"})
					}
					got := st.Away(t)
					if !wiretest.Refused(got, messaging.ReasonBusy) || !strings.Contains(got.Error(), `"other.example:1883"`) {
						t.Errorf("state = %v, want that the broker names another one", got)
					}
					for range 3 {
						s.Clock.Pass(time.Minute)
					}
					for _, a := range s.Asked() {
						if a != "a:1" {
							t.Errorf("the client went to %s", a)
						}
					}
				})
			})
		}
	}
}

// A broker may fall silent at any point of the way to a connection.
func TestConnectingIsBounded(t *testing.T) {
	t.Parallel()
	tr := wiretest.NewTrust(t, "broker.example")
	for _, tc := range []struct {
		name    string
		secured bool
		says    []byte
		want    resilience.Kind
	}{
		{"in TLS", true, nil, resilience.KindTLS},
		{"before its CONNACK", false, nil, resilience.KindConnect},
		{"within its CONNACK", false, []byte{packets.CONNACK << 4, 3, 0}, resilience.KindConnect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := wiretest.NewStage(t)
				s.Play("broker.example:1", func(conn net.Conn) {
					go func() { _, _ = conn.Write(tc.says) }()
					_, _ = io.Copy(io.Discard, conn)
				})
				p := s.Producer("broker.example:1")
				if tc.secured {
					p.TLS = tr.Client(false)
				}
				_, st := open(t, p)
				wiretest.Armed(t, s.Clock, 5*time.Second)
				s.Clock.Pass(5*time.Second - 1)
				time.Sleep(5 * time.Millisecond)
				if all := st.All(); len(all) > 0 {
					t.Fatalf("state = %v too early", all)
				}
				s.Clock.Pass(1)
				if got := st.Away(t); got.Kind != tc.want {
					t.Errorf("state = %v, want an error of kind %v", got, tc.want)
				}
			})
		})
	}
}

// TLS begins with the first byte, with a client certificate where the Upstream
// has one.
func TestTLS(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, host string
		// mutual says that the broker asks for a certificate, and shows that the
		// client has one.
		mutual, shows bool
		want          []resilience.Kind
	}{
		{"with the certificate of the broker alone", "broker.example", false, false, nil},
		{"with a client certificate", "broker.example", true, true, nil},
		{"of another name", "other.example", false, false, []resilience.Kind{resilience.KindTLS}},
		// With TLS 1.3 a client learns only after its handshake that the broker does
		// not take its certificate.
		{"without the client certificate", "broker.example", true, false, []resilience.Kind{resilience.KindTLS, resilience.KindConnect}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s, b, tr := wiretest.NewStage(t), newBroker(), wiretest.NewTrust(t, "broker.example")
				s.PlayTLS(tc.host+":1", func(conn net.Conn) { b.serve(tls.Server(conn, tr.Server(tc.mutual))) })
				p := s.Producer(tc.host + ":1")
				p.TLS = tr.Client(tc.shows)
				p.SignIn.Basic = wiretest.Basic("u", "p")
				c, st := open(t, p)
				if tc.want != nil {
					if got := st.Away(t); got.Kind != tc.want[0] && got.Kind != tc.want[len(tc.want)-1] {
						t.Errorf("state = %v, want an error of kind %v", got, tc.want)
					}
					return
				}
				st.Connected(t)
				if err := wiretest.Publish(t, c, order("1")); err != nil {
					t.Errorf("Publish = %v", err)
				}
				if in := <-b.connects; in.Username != "u" || string(in.Password) != "p" {
					t.Errorf("the client says %v", in)
				}
				c.Close(t.Context())
				wiretest.Soon(t, b.disconnects, "a DISCONNECT")
			})
		})
	}
}

// An address of the Upstream that is none at all is no reason to stop.
func TestAnAddressWithoutAPort(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := wiretest.NewStage(t)
		_, st := open(t, s.Producer("broker.example"))
		if got := st.Away(t); got.Kind != resilience.KindConnect || len(s.Asked()) != 0 {
			t.Errorf("state = %v after %v", got, s.Asked())
		}
	})
}
