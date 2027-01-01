// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// A source that closes ends its subscription, waits for its messages, confirms
// those that are done, in their order, and leaves once the broker has shown that it
// has the last PUBACK.
func TestCloseOfAConsumer(t *testing.T) {
	t.Parallel()
	r, b, p, s := reads(t, 4)
	b.send("1", "2", "3")
	items := sorted(t, r, 3)
	b.loosely("loose")
	loose := r.Next(t)
	closed := r.Closing(t.Context())
	b.hears(t, "UNSUBSCRIBE "+shared)
	for _, i := range append(items, loose) {
		wiretest.Soon(t, i.Stop, "a Stop of the message "+string(i.Value))
	}
	p.later(sent(100, 1, "too late"))
	p.later(sent(0, 0, "too late as well"))
	items[2].End(true)
	loose.End(false)
	items[1].End(false)
	b.quiet(t, "while Work has the first message")
	select {
	case <-closed:
		t.Error("Close does not wait for Work")
	default:
	}
	items[0].End(true)
	b.hears(t, "PUBACK 1", "PUBACK 3", "PINGREQ", "DISCONNECT 0x00")
	wiretest.Soon(t, closed, "an end of Close")
	r.None(t, "after Close")
	if n := s.Clock.Pending(); n != 0 {
		t.Errorf("%d timers stay", n)
	}
	s.Clock.Advance(time.Hour)
	if n := len(s.Asked()); n != 1 {
		t.Errorf("the consumer connected %d times", n)
	}
	if all := r.States(); len(all) != 1 {
		t.Errorf("the consumer told %v, want nothing of its own end", all)
	}
}

// Without a message there is nothing to wait for but the last PUBACK, if there was
// one.
func TestCloseOfAnIdleConsumer(t *testing.T) {
	t.Parallel()
	r, b, p, _ := reads(t, 1)
	b.send("1")
	r.Next(t).End(true)
	b.hears(t, "PUBACK 1")
	b.setSilent()
	closed := r.Closing(t.Context())
	b.hears(t, "PINGREQ", "UNSUBSCRIBE "+shared)
	b.quiet(t, "before the broker has shown that it has the PUBACK")
	p.later(&packets.Pingresp{})
	b.hears(t, "DISCONNECT 0x00")
	wiretest.Soon(t, closed, "an end of Close")

	r, b, _, _ = reads(t, 1)
	closed = r.Closing(t.Context())
	b.hears(t, "DISCONNECT 0x00")
	wiretest.Soon(t, closed, "an end of Close")
}

// Close waits for a broker as long as the contract says, whatever it is that the
// broker does not do.
func TestCloseIsBounded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// script plays the broker after its CONNACK, or all of it. It says with ready
		// that the consumer can close.
		script func(p *peer, ready func())
		signs  bool
	}{
		"no CONNACK": {func(p *peer, ready func()) {
			ready()
			_, _ = io.Copy(io.Discard, p.from)
		}, false},
		"no answer to the last ping": {func(p *peer, ready func()) {
			subscribed(p)
			p.say(sent(1, 1, "1"))
			ready()
			_, _ = io.Copy(io.Discard, p.from)
		}, true},
		"nothing read": {func(p *peer, ready func()) {
			subscribed(p)
			p.say(sent(1, 1, "1"))
			ready()
			_, _ = p.from.Peek(1)
			time.Sleep(time.Millisecond)
			ready()
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := wiretest.NewStage(t)
			ready := make(chan struct{}, 2)
			s.Play("a:1", func(conn net.Conn) {
				p := newPeer(conn)
				p.next()
				if tc.signs {
					p.say(&packets.Connack{Properties: &packets.Properties{}})
				}
				tc.script(p, func() { ready <- struct{}{} })
				<-t.Context().Done()
			})
			r := ingresstest.Read(t, bench(s, newBroker(), "a:1"))
			wiretest.Soon(t, ready, "a connection")
			if tc.signs {
				r.Next(t).End(true)
			}
			closed := r.Closing(t.Context())
			wiretest.Armed(t, s.Clock, ingress.LeaveTime)
			select {
			case <-closed:
				t.Error("Close returned before the broker had its time")
			case <-time.After(5 * time.Millisecond):
			}
			s.Clock.Advance(ingress.LeaveTime)
			wiretest.Soon(t, closed, "an end of Close")
			if n := s.Clock.Pending(); n != 0 {
				t.Errorf("%d timers stay", n)
			}
		})
	}
}

// subscribed answers the SUBSCRIBE of a client.
func subscribed(p *peer) {
	if in, ok := p.next().(*packets.Subscribe); ok {
		p.say(&packets.Suback{PacketID: in.PacketID, Reasons: []byte{packets.SubackGrantedQoS1}, Properties: &packets.Properties{}})
	}
}

// A broker that shuts down ends the connection as it says so. The source is at the
// next broker without a pause, where its messages may come again.
func TestABrokerThatShutsDownUnderAConsumer(t *testing.T) {
	t.Parallel()
	a, b := newBroker(), newBroker()
	s := play(t, a)
	s.Play("b:1", b.serve)
	with := bench(s, a, "a:1", "b:1")
	with.Subscription.MaxInFlight = 2
	r := ingresstest.Read(t, with)
	r.Connected(t)
	a.send("1")
	i := r.Next(t)
	began := s.Clock.Now()
	wiretest.Soon(t, a.peers, "a connection").end(packets.DisconnectServerShuttingDown, packets.Properties{})
	b.hears(t, "SUBSCRIBE "+shared)
	r.Pass(t, "connected again", func() bool { all := r.States(); return len(all) > 1 && all[len(all)-1].Connected })
	r.Pass(t, "through with the message", i.Stopped)
	if !s.Clock.Now().Equal(began) {
		t.Error("the consumer paused before the next broker")
	}
	if all := r.States(); len(all) != 3 || all[1].Connected || !errors.Is(all[1].Err, errShutsDown) || !all[2].Connected {
		t.Errorf("the consumer told %v, want that the broker shuts down and that it is connected again", all)
	}
	b.send("2")
	second := r.Next(t)
	i.End(true)
	second.End(true)
	b.hears(t, "PUBACK 2")

	// Two that shut down one after the other do not keep the source running in
	// circles.
	wiretest.Soon(t, b.peers, "a connection").end(packets.DisconnectServerShuttingDown, packets.Properties{})
	wiretest.Due(t, s.Clock, 250*time.Millisecond)
	wiretest.Soon(t, a.peers, "a connection to the first broker")
}

// A source that closes goes to no other broker, where it has nothing to say.
func TestABrokerThatShutsDownUnderAClosingConsumer(t *testing.T) {
	t.Parallel()
	a, b := newBroker(), newBroker()
	s := play(t, a)
	s.Play("b:1", b.serve)
	r := ingresstest.Read(t, bench(s, a, "a:1", "b:1"))
	r.Connected(t)
	a.send("1")
	i := r.Next(t)
	closed := r.Closing(t.Context())
	a.hears(t, "SUBSCRIBE "+shared, "UNSUBSCRIBE "+shared)
	p := wiretest.Soon(t, a.peers, "a connection")
	p.end(packets.DisconnectServerShuttingDown, packets.Properties{})
	_ = r.Away(t)
	i.End(true)
	wiretest.Soon(t, closed, "an end of Close")
	if all := s.Asked(); len(all) != 1 {
		t.Errorf("the consumer went to %v", all)
	}
}

// The source follows no broker to another address. Who runs the Node reads in the
// log where that one is.
func TestAConsumerStaysWithItsAddresses(t *testing.T) {
	t.Parallel()
	for _, code := range []byte{packets.DisconnectUseAnotherServer, packets.DisconnectServerMoved} {
		t.Run(fmt.Sprintf("0x%02X", code), func(t *testing.T) {
			t.Parallel()
			r, b, p, s := reads(t, 1)
			p.end(code, packets.Properties{ServerReference: "other.example:1883"})
			if got := r.Away(t); !wiretest.Refused(got, messaging.ReasonBusy) || !strings.Contains(got.Error(), `"other.example:1883"`) {
				t.Errorf("state = %v, want that the broker names another one", got)
			}
			wiretest.Due(t, s.Clock, time.Second)
			b.hears(t, "SUBSCRIBE "+shared)
			for _, a := range s.Asked() {
				if a != "a:1" {
					t.Errorf("the consumer went to %s", a)
				}
			}
		})
	}
}

// A broker that is gone without a word is found out, and one that answers stays.
func TestASilentBrokerOfAConsumer(t *testing.T) {
	t.Parallel()
	b := newBroker()
	with := bench(play(t, b), b, "a:1")
	with.Still = false
	r := ingresstest.Read(t, with)
	r.Connected(t)
	pings := func(want int) func() bool {
		n := 0
		return func() bool {
			for {
				select {
				case <-b.pings:
					n++
				default:
					return n >= want
				}
			}
		}
	}
	r.Pass(t, "pinging", pings(3))
	if all := r.States(); len(all) != 1 {
		t.Fatalf("the consumer told %v, want that it stays connected to a broker that answers", all)
	}
	b.setSilent()
	if got := r.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), "says nothing any more") {
		t.Errorf("state = %v, want that the broker is silent", got)
	}
}

// What a broker sends is bounded, and nothing but what a client gets that reads
// messages of QoS 1, whatever the library would take. Where the client can, it says
// so as it leaves.
func TestABrokerThatSendsAConsumerSomethingElse(t *testing.T) {
	t.Parallel()
	const message, suback, unsuback = packets.PUBLISH << 4, packets.SUBACK << 4, packets.UNSUBACK << 4
	for name, tc := range map[string]struct {
		says []byte
		want string
		// hears is the reason code that the broker gets; 0 where it gets none for
		// certain, since the connection ends at once.
		hears byte
	}{
		"a message of QoS 2":                 {[]byte{message | 4, 6, 0, 1, 'a', 0, 1, 0}, "out of place, which begins with 0x34", 0},
		"a large SUBACK":                     {[]byte{suback, 0x81, 0x80, 0x48}, "has 1179653 bytes, more than 1179648", 0},
		"a PUBACK":                           {[]byte{packets.PUBACK << 4, 2, 0, 1}, "out of place, which begins with 0x40", 0},
		"a SUBSCRIBE":                        {[]byte{packets.SUBSCRIBE<<4 | 2, 0}, "out of place, which begins with 0x82", 0},
		"a message without a Packet ID":      {[]byte{message | 2, 6, 0, 1, 'a', 0, 0, 0}, "without a Packet ID", packets.DisconnectProtocolError},
		"a large one without a Packet ID":    {append([]byte{message | 2, 0x81, 0x80, 0x48, 0, 1, 'a', 0, 0}, make([]byte, 1179644)...), "without a Packet ID", packets.DisconnectProtocolError},
		"a message that ends early":          {[]byte{message | 2, 3, 0, 1, 'a'}, "does not speak MQTT 5", 0},
		"a SUBACK that answers nothing":      {[]byte{suback, 4, 0xFF, 0xFF, 0, 1}, "a SUBACK that answers nothing", packets.DisconnectProtocolError},
		"a second SUBACK":                    {[]byte{suback, 4, 0, 1, 0, 1}, "a SUBACK that answers nothing", packets.DisconnectProtocolError},
		"an UNSUBACK that answers nothing":   {[]byte{unsuback, 4, 0, 2, 0, 0}, "an UNSUBACK that answers nothing", packets.DisconnectProtocolError},
		"an UNSUBACK that answers SUBSCRIBE": {[]byte{unsuback, 4, 0, 1, 0, 0}, "an UNSUBACK that answers nothing", packets.DisconnectProtocolError},
		"a topic alias":                      {[]byte{message, 7, 0, 1, 'a', 3, packets.PropTopicAlias, 0, 1}, "does not speak MQTT 5", 0},
		"a message without a topic":          {[]byte{message, 3, 0, 0, 0}, "does not speak MQTT 5", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, b, p, s := reads(t, 2)
			s.Play("a:1", nil)
			go p.write(tc.says...)
			if got := r.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), tc.want) {
				t.Errorf("state = %v, want a connection that ended for %q", got, tc.want)
			}
			if tc.hears != 0 {
				b.hears(t, fmt.Sprintf("DISCONNECT 0x%02X", tc.hears))
			}
			r.None(t, "of a broker that breaks the protocol")
		})
	}
}

// An answer that has more codes than the question had filters is none.
func TestASUBACKWithTwoCodes(t *testing.T) {
	t.Parallel()
	b := newBroker()
	b.suback = func(_ *packets.Subscribe, out *packets.Suback) bool {
		out.Reasons = []byte{1, 1}
		return true
	}
	r := ingresstest.Read(t, bench(play(t, b), b, "a:1"))
	if got := r.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), "a SUBACK that answers nothing") {
		t.Errorf("state = %v, want that nobody can read the answer", got)
	}
	b.hears(t, "SUBSCRIBE "+shared, "DISCONNECT 0x82")
}

// The number of goroutines of a consumer is the one that its documentation has, and
// none outlives it, whichever side ends the connection.
func TestGoroutinesOfAConsumer(t *testing.T) {
	t.Parallel()
	const idle = 4
	for name, tc := range map[string]struct {
		// waits says that the library reads nothing, since a message of QoS 0 waits.
		waits bool
		end   func(t *testing.T, p *peer, s *wiretest.Stage)
	}{
		"closed":             {},
		"closed, one waits":  {waits: true},
		"left by the broker": {end: func(_ *testing.T, p *peer, _ *wiretest.Stage) { _ = p.conn.Close() }},
		"left, one waits": {waits: true, end: func(t *testing.T, p *peer, s *wiretest.Stage) {
			_ = p.conn.Close()
			wiretest.Due(t, s.Clock, wire.Silence) // The next ping finds out.
		}},
		"ended by a breach": {end: func(_ *testing.T, p *peer, _ *wiretest.Stage) { p.write(packets.PUBACK<<4, 2, 0, 1) }},
		"told that the broker stops": {end: func(_ *testing.T, p *peer, _ *wiretest.Stage) {
			p.end(packets.DisconnectServerShuttingDown, packets.Properties{})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBroker()
			s := play(t, b)
			with := bench(s, b, "a:1")
			with.Subscription.MaxInFlight = 3
			var r *ingresstest.Reader
			wiretest.Labeled(t, func() { r = ingresstest.Read(t, with) })
			r.Connected(t)
			wiretest.Goroutines(t, idle)
			b.send("1", "2")
			b.loosely("3")
			items := r.Some(t, 3)
			if tc.waits {
				b.loosely("waits", "waits as well")
			}
			wiretest.Goroutines(t, idle+3) // One for each message that Work has.
			s.Play("a:1", nil)
			if tc.end != nil {
				tc.end(t, wiretest.Soon(t, b.peers, "a connection"), s)
				_ = r.Away(t)
				wiretest.Goroutines(t, 1+3) // It waits for the next try.
			}
			// Work gets what waits unless the source closes first.
			closed := r.Closing(t.Context())
			for _, i := range items {
				wiretest.Soon(t, i.Stop, "a Stop of the message "+string(i.Value))
				i.End(true)
			}
			wiretest.Soon(t, closed, "an end of Close")
			wiretest.Goroutines(t, 0)
		})
	}
}

// A panic in what the library calls ends the connection, which no request and no
// other goroutine of the Node feels.
func TestAFaultWhileTheLibraryReads(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		at   string
		says packets.Packet
	}{
		"hear":                    {"hear", sent(1, 1, "1")},
		"hear of a large message": {"hear", sent(1, 1, strings.Repeat("x", largestPacket))},
		"loose":                   {"loose", sent(0, 0, "1")},
		"passed":                  {"passed", sent(0, 0, "1")},
		"ponged":                  {"ponged", &packets.Pingresp{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBroker()
			s := play(t, b)
			l := newLine(s.Clock, time.Second)
			way := s.Producer("a:1").Connection
			d := dialer{Connection: &way, takes: forConsumer, receive: 1, largest: largestPacket}
			if err := d.open(t.Context(), "a:1", l, &faulty{newDesk(l, nil), tc.at}); err != nil {
				t.Fatal(err)
			}
			wiretest.Soon(t, b.peers, "a connection").later(tc.says)
			wiretest.Soon(t, l.wire.Done(), "an end of the connection")
			if why := l.Why(); why.Kind != resilience.KindReset || !strings.Contains(why.Error(), "a fault of the client") {
				t.Errorf("Why = %v, want the fault", why)
			}
			l.close(t.Context())
		})
	}
}

// faulty is a side with a fault in the method at.
type faulty struct {
	*desk
	at string
}

func (f *faulty) fails(at string) {
	if f.at == at {
		panic("a fault of the client")
	}
}

func (f *faulty) hear(packets.Packet) error { f.fails("hear"); return nil }
func (f *faulty) loose(*paho.Publish)       { f.fails("loose"); f.taken <- struct{}{} }
func (f *faulty) passed()                   { f.fails("passed"); f.desk.passed() }
func (f *faulty) ponged()                   { f.fails("ponged") }
