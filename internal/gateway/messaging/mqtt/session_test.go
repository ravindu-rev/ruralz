// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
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
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// Why a broker ends a connection is what the log says. Nobody knows whether the
// broker has the messages that were under way.
func TestReasonsOfADISCONNECT(t *testing.T) {
	t.Parallel()
	reset := messaging.ReasonNone
	for code, want := range map[byte]messaging.Reason{
		packets.DisconnectNotAuthorized: messaging.ReasonSignIn,

		packets.DisconnectQuotaExceeded: messaging.ReasonQuota, packets.DisconnectMessageRateTooHigh: messaging.ReasonQuota,
		packets.DisconnectConnectionRateExceeded: messaging.ReasonQuota,

		packets.DisconnectServerBusy: messaging.ReasonBusy, packets.DisconnectUseAnotherServer: messaging.ReasonBusy,
		packets.DisconnectServerMoved: messaging.ReasonBusy,

		// A client that consumes gets these.
		packets.DisconnectTopicFilterInvalid: messaging.ReasonNotReadable, packets.DisconnectWildcardSubscriptionsNotSupported: messaging.ReasonNotReadable,
		packets.DisconnectSharedSubscriptionNotSupported: messaging.ReasonNoSharing, packets.DisconnectSubscriptionIdentifiersNotSupported: reset,

		packets.DisconnectNormalDisconnection: reset, packets.DisconnectUnspecifiedError: reset, packets.DisconnectMalformedPacket: reset,
		packets.DisconnectProtocolError: reset, packets.DisconnectImplementationSpecificError: reset, packets.DisconnectServerShuttingDown: reset,
		packets.DisconnectKeepAliveTimeout: reset, packets.DisconnectSessionTakenOver: reset, packets.DisconnectTopicNameInvalid: reset,
		packets.DisconnectReceiveMaximumExceeded: reset, packets.DisconnectTopicAliasInvalid: reset, packets.DisconnectPacketTooLarge: reset,
		packets.DisconnectAdministrativeAction: reset, packets.DisconnectPayloadFormatInvalid: reset,
		packets.DisconnectRetainNotSupported: reset, packets.DisconnectQoSNotSupported: reset,
		packets.DisconnectMaximumConnectTime: reset, 0xFE: reset,
	} {
		t.Run(fmt.Sprintf("0x%02X", code), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.mute = true
				c, st := connected(t, play(t, b).Producer("a:1"))
				waits := wiretest.Published(t, c, order("1"))
				wiretest.Soon(t, b.publishes, "a message")
				wiretest.Soon(t, b.peers, "a connection").end(code, packets.Properties{ReasonString: "because"})
				said := func(err error) bool {
					return strings.Contains(err.Error(), fmt.Sprintf("0x%02X", code)) && strings.Contains(err.Error(), `"because"`)
				}
				got := st.Away(t)
				if want == reset && got.Kind != resilience.KindReset || want != reset && !wiretest.Refused(got, want) || !said(got) {
					t.Errorf("state = %v, want %q with what the broker said", got, want)
				}
				if err := <-waits; !wiretest.Of(err, resilience.KindReset) || !said(err) {
					t.Errorf("Publish = %v, want a broken connection with what the broker said", err)
				}
			})
		})
	}
}

// A broker may leave out the reason code of a normal end, and the properties.
func TestADISCONNECTInShort(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		says []byte
		want string
	}{
		"without a reason code": {[]byte{disconnect, 0}, "0x00"},
		"without properties":    {[]byte{disconnect, 1, packets.DisconnectAdministrativeAction}, "0x98"},
		"with half a property":  {[]byte{disconnect, 3, 0x98, 1, packets.PropReasonString}, "a DISCONNECT that nobody can read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				_, st := connected(t, play(t, b).Producer("a:1"))
				wiretest.Soon(t, b.peers, "a connection").write(tc.says...)
				if got := st.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), tc.want) {
					t.Errorf("state = %v, want %s", got, tc.want)
				}
			})
		})
	}
}

// A broker that shuts down ends the connection as it says so. The client is at
// the next broker without a pause, and messages that come meanwhile get there.
func TestABrokerThatShutsDown(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, b := newBroker(), newBroker()
		a.mute = true
		s := play(t, a)
		s.Play("b:1", b.serve)
		p := s.Producer("a:1", "b:1")
		p.Rand = wiretest.Fixed(1) // It begins at a:1.
		c, st := connected(t, p)
		waits := wiretest.Published(t, c, order("1"))
		wiretest.Soon(t, a.publishes, "a message")
		began := s.Clock.Now()
		wiretest.Soon(t, a.peers, "a connection").end(packets.DisconnectServerShuttingDown, packets.Properties{})
		if err := <-waits; !wiretest.Of(err, resilience.KindReset) {
			t.Errorf("Publish = %v, want that nobody knows whether the broker has the message", err)
		}
		if err := wiretest.Publish(t, c, order("2")); err != nil {
			t.Errorf("Publish = %v while the client goes to the next broker", err)
		}
		wiretest.Soon(t, b.publishes, "a message at the next broker")
		if !s.Clock.Now().Equal(began) {
			t.Error("the client paused before the next broker")
		}
		if all := st.All(); len(all) != 3 || all[1].Connected || !errors.Is(all[1].Err, errShutsDown) || !all[2].Connected {
			t.Errorf("the client told %v, want that the broker shuts down and that it is connected again", all)
		}

		// Two that shut down one after the other do not keep the client running in
		// circles.
		wiretest.Soon(t, b.peers, "a connection").end(packets.DisconnectServerShuttingDown, packets.Properties{})
		wiretest.Due(t, s.Clock, 250*time.Millisecond)
		wiretest.Soon(t, a.peers, "a connection to the first broker")
	})
}

// A broker that is gone without a word is found out, and one that answers stays.
func TestASilentBroker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		s := play(t, b)
		c, st := connected(t, s.Producer("a:1"))
		for range 5 {
			wiretest.Due(t, s.Clock, wire.Silence)
			wiretest.Soon(t, b.pings, "a ping")
			wiretest.Armed(t, s.Clock, wire.Silence)
			if err := wiretest.Publish(t, c, order("0")); err != nil { // It comes after the answer.
				t.Errorf("Publish = %v", err)
			}
			wiretest.Soon(t, b.publishes, "a message")
		}
		if all := st.All(); len(all) != 1 {
			t.Fatalf("the client told %v, want that it stays connected to a broker that answers", all)
		}
		b.setMute(true)
		b.setSilent()
		waits := wiretest.Published(t, c, order("1"))
		wiretest.Soon(t, b.publishes, "a message")
		s.Play("a:1", nil)
		if got := st.Away(t); got.Kind != resilience.KindReset {
			t.Errorf("state = %v, want a broken connection", got)
		}
		if err := <-waits; !wiretest.Of(err, resilience.KindReset) {
			t.Errorf("Publish = %v, want that its connection broke", err)
		}
	})
}

// A broker says how often it has to hear of the client.
func TestServerKeepAlive(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		seconds uint16
		want    time.Duration
	}{
		{0, wire.Silence},
		{1, 500 * time.Millisecond},
		{10, 5 * time.Second},
		{30, 15 * time.Second},
		{65535, wire.Silence},
	} {
		t.Run(fmt.Sprintf("%d seconds", tc.seconds), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.connack = limit(func(p *packets.Properties) { p.ServerKeepAlive = &tc.seconds })
				s := play(t, b)
				c, _ := connected(t, s.Producer("a:1"))
				for range 2 {
					wiretest.Due(t, s.Clock, tc.want)
					wiretest.Soon(t, b.pings, "a ping")
					if err := wiretest.Publish(t, c, order("0")); err != nil { // It comes after the answer.
						t.Errorf("Publish = %v", err)
					}
				}
			})
		})
	}
}

// The log gets a line when something changes, and not at each try.
func TestStatesAreToldOnce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s := wiretest.NewStage(t)
		p := s.Producer("a:1", "b:1")
		p.Rand = wiretest.Fixed(0)
		_, st := open(t, p)
		pause := 250 * time.Millisecond
		for range 5 {
			wiretest.Due(t, s.Clock, pause)
			pause *= 2
		}
		wiretest.Armed(t, s.Clock, pause)
		b := newBroker()
		b.refuse = true
		s.Play("a:1", b.serve)
		s.Play("b:1", b.serve)
		wiretest.Due(t, s.Clock, pause)
		for _, pause := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
			wiretest.Due(t, s.Clock, pause)
		}
		wiretest.Armed(t, s.Clock, 8*time.Second)
		b.setRefuse(false)
		st.Connected(t)
		all := st.All()
		if len(all) != 3 || !wiretest.Of(all[0].Err, resilience.KindConnect) || !wiretest.Refused(all[1].Err, messaging.ReasonSignIn) || !all[2].Connected {
			t.Errorf("the client told %v, want each change once", all)
		}
	})
}

// A closed client has said farewell to its broker, tries nothing more and keeps
// no timer.
func TestClose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		s := play(t, b)
		c, st := connected(t, s.Producer("a:1"))
		if err := wiretest.Publish(t, c, order("1")); err != nil {
			t.Errorf("Publish = %v", err)
		}
		c.Close(t.Context())
		wiretest.Soon(t, b.disconnects, "a DISCONNECT")
		if n := s.Clock.Pending(); n != 0 {
			t.Errorf("%d timers stay", n)
		}
		s.Clock.Pass(time.Hour)
		if n := len(s.Asked()); n != 1 {
			t.Errorf("the client connected %d times", n)
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want nothing of its own end", all)
		}
	})
}

// Neither the farewell nor a message keeps a client that closes at a broker that
// reads nothing.
func TestCloseWhileTheBrokerReadsNothing(t *testing.T) {
	t.Parallel()
	deaf := func(t *testing.T, begun chan<- struct{}) *wiretest.Stage {
		s := wiretest.NewStage(t)
		s.Play("a:1", func(conn net.Conn) {
			p := newPeer(conn)
			p.next()
			p.say(&packets.Connack{Properties: &packets.Properties{}})
			if begun != nil {
				_, _ = p.from.Peek(1)
				close(begun)
			}
			<-t.Context().Done()
		})
		return s
	}
	t.Run("the farewell", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			s := deaf(t, nil)
			c, _ := connected(t, s.Producer("a:1"))
			closed := make(chan struct{})
			go func() { defer close(closed); c.Close(t.Context()) }()
			wiretest.Armed(t, s.Clock, 5*time.Second)
			select {
			case <-closed:
				t.Error("the client does not wait until its farewell is out")
			default:
			}
			s.Clock.Pass(5 * time.Second)
			wiretest.Soon(t, closed, "an end of Close")
		})
	})
	t.Run("a message", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			begun := make(chan struct{})
			s := deaf(t, begun)
			c, _ := connected(t, s.Producer("a:1"))
			m := order("1")
			m.Value = bytes.Repeat([]byte("x"), 1<<20)
			released := make(chan struct{})
			ended := make(chan error, 1)
			go func() {
				_, err := c.Publish(t.Context(), m, func() { close(released) })
				ended <- err
			}()
			wiretest.Soon(t, begun, "a message")
			c.Close(wiretest.Canceled())
			select {
			case <-released:
			default:
				t.Error("Close returned before the message was released")
			}
			if err := <-ended; err == nil {
				t.Error("Publish succeeded without a confirmation")
			}
		})
	})
}

// The number of goroutines of a client is the one that its documentation has,
// and none outlives it, whichever side ends the connection.
func TestGoroutines(t *testing.T) {
	t.Parallel()
	const want = 4
	for name, end := range map[string]func(t *testing.T, b *broker, c messaging.Publisher){
		"closed":                  func(t *testing.T, _ *broker, c messaging.Publisher) { c.Close(t.Context()) },
		"left by the broker":      func(_ *testing.T, b *broker, _ messaging.Publisher) { _ = (<-b.peers).conn.Close() },
		"ended by a broken reply": func(_ *testing.T, b *broker, _ messaging.Publisher) { (<-b.peers).write(packets.PUBACK<<4, 1, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				s := play(t, b)
				var c messaging.Publisher
				var st *wiretest.States
				wiretest.Labeled(t, func() { c, st = open(t, s.Producer("a:1")) })
				st.Connected(t)
				if err := wiretest.Publish(t, c, order("1")); err != nil {
					t.Errorf("Publish = %v", err)
				}
				wiretest.Goroutines(t, want)
				s.Play("a:1", nil)
				if end(t, b, c); name != "closed" {
					_ = st.Away(t)
					wiretest.Goroutines(t, 1) // It waits for the next try.
					c.Close(t.Context())
				}
				wiretest.Goroutines(t, 0)
			})
		})
	}
}

// What a broker sends is bounded, and nothing but what a client that publishes
// gets, whatever the library would take.
func TestABrokerThatSendsSomethingElse(t *testing.T) {
	t.Parallel()
	const puback = packets.PUBACK << 4
	for name, tc := range map[string]struct {
		says []byte
		want string
	}{
		"a large packet":               {[]byte{puback, 0xFE, 0xFF, 0x03}, "has 65538 bytes, more than 65536"},
		"a length without an end":      {[]byte{puback, 0xFF, 0xFF, 0xFF, 0xFF, 1}, "no end"},
		"a message":                    {[]byte{packets.PUBLISH << 4, 4, 0, 1, 'a', 0}, "out of place, which begins with 0x30"},
		"another CONNACK":              {[]byte{packets.CONNACK << 4, 3, 0, 0, 0}, "out of place, which begins with 0x20"},
		"an AUTH":                      {[]byte{packets.AUTH << 4, 0}, "out of place, which begins with 0xF0"},
		"a PUBREC":                     {[]byte{packets.PUBREC << 4, 2, 0, 1}, "out of place, which begins with 0x50"},
		"flags":                        {[]byte{puback | 1, 2, 0, 1}, "out of place, which begins with 0x41"},
		"half a PUBACK":                {[]byte{puback, 1, 0}, "does not speak MQTT 5"},
		"a PUBACK with wrong contents": {[]byte{puback, 6, 0, 1, 0, 2, packets.PropTopicAlias, 0}, "does not speak MQTT 5: invalid Prop type"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := wiretest.NewStage(t)
				says, left := make(chan struct{}), make(chan struct{})
				s.Play("a:1", func(conn net.Conn) {
					defer close(left)
					p := newPeer(conn)
					p.next()
					p.say(&packets.Connack{Properties: &packets.Properties{}})
					<-says
					go p.write(tc.says...)
					_, _ = io.Copy(io.Discard, conn)
				})
				_, st := connected(t, s.Producer("a:1"))
				s.Play("a:1", nil)
				close(says)
				if got := st.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), tc.want) {
					t.Errorf("state = %v, want a connection that ended for %q", got, tc.want)
				}
				wiretest.Soon(t, left, "an end of the connection")
			})
		})
	}
}
