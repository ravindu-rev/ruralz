// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// opened reports whether nobody has closed c.
func opened(c <-chan struct{}) bool {
	select {
	case <-c:
		return false
	default:
		return true
	}
}

// A source that closes ends its subscription, and works off all that its broker has for
// it. It confirms that in order, and leaves once the broker has shown that it has the
// last PUBACK and nothing more to send.
func TestCloseOfAConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, _, s := reads(t, 3)
		b.send("1", "2", "3", "4", "5")
		items := sorted(t, r, 3)
		closed := r.Closing(t.Context())
		b.hears(t, "UNSUBSCRIBE "+shared)
		items[2].End(true)
		items[1].End(true)
		b.quiet(t, "while Work has the first message")
		items[0].End(true)
		// Nobody knows yet that the broker has more.
		b.hears(t, "PUBACK 1", "PUBACK 2", "PUBACK 3", "PINGREQ")
		items = append(items, sorted(t, r, 2)...)
		b.quiet(t, "while Work has messages")
		for _, i := range items {
			if i.Stopped() {
				t.Errorf("the consumer wants %q back, which nobody else gets", i.Value)
			}
		}
		if !opened(closed) {
			t.Error("Close does not wait for Work")
		}
		items[4].End(true)
		items[3].End(true)
		b.hears(t, "PUBACK 4", "PUBACK 5", "PINGREQ", "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
		r.None(t, "after Close")
		if n := s.Clock.Pending(); n != 0 {
			t.Errorf("%d timers stay", n)
		}
		s.Clock.Pass(time.Hour)
		if n := len(s.Asked()); n != 1 {
			t.Errorf("the consumer connected %d times", n)
		}
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want nothing of its own end", all)
		}
	})
}

// Messages of QoS 0 wait in the connection, where nothing bounds how many there are.
// They are worked off too, and have no PUBACK.
func TestCloseDuringABurstOfQoS0(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, _, _ := reads(t, 1)
		b.loosely("1", "2", "3", "4")
		closed := r.Closing(t.Context())
		b.hears(t, "UNSUBSCRIBE "+shared)
		for _, want := range []string{"1", "2", "3", "4"} {
			i := r.Next(t)
			b.quiet(t, "while messages wait")
			if string(i.Value) != want || i.Stopped() || !opened(closed) {
				t.Errorf("Work gets %q, which the consumer wants back: %v, want %q", i.Value, i.Stopped(), want)
			}
			i.End(true)
		}
		b.hears(t, "PINGREQ", "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
	})
}

// A message may take many attempts. The source waits for it and for what comes after it
// for as long as Close lets it, and keeps its connection meanwhile.
func TestCloseDuringManyAttempts(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		with := bench(play(t, b), b, "a:1")
		r := ingresstest.Read(t, with)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		b.send("1", "2")
		i := r.Next(t)
		closed := r.Closing(t.Context())
		b.hears(t, "UNSUBSCRIBE "+shared)
		b.rests(t, r, with, 4)
		if i.Stopped() || !opened(closed) {
			t.Error("the consumer does not wait for a message that takes long")
		}
		i.End(true)
		b.hears(t, "PUBACK 1", "PINGREQ")
		r.Next(t).End(true)
		b.hears(t, "PUBACK 2", "PINGREQ", "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want nothing of its own end", all)
		}
	})
}

// A large message that waits in the connection, and what came after it, is worked off in
// its turn.
func TestCloseWithLargeMessages(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		r := ingresstest.Read(t, strict(play(t, b), b, 4))
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		large := strings.Repeat("x", 70<<10)
		b.send("1"+large, "2"+large, "3")
		first := r.Next(t)
		closed := r.Closing(t.Context())
		b.hears(t, "UNSUBSCRIBE "+shared)
		r.None(t, "beside the first large message")
		first.End(true)
		b.hears(t, "PUBACK 1"+large[:19])
		for _, i := range sorted(t, r, 2) {
			if i.Stopped() {
				t.Errorf("the consumer wants %.20q back", i.Value)
			}
			i.End(true)
		}
		b.hears(t, "PUBACK 2"+large[:19], "PUBACK 3", "PINGREQ", "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
	})
}

// Without a message the source asks the broker once whether there is one.
func TestCloseOfAnIdleConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, p, _ := reads(t, 1)
		b.setSilent()
		closed := r.Closing(t.Context())
		b.hears(t, "UNSUBSCRIBE "+shared, "PINGREQ")
		b.quiet(t, "before the broker has answered")
		if !opened(closed) {
			t.Error("Close does not wait for the answer of the broker")
		}
		p.later(&packets.Pingresp{})
		b.hears(t, "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
	})
}

// What comes before the answer to the ping is not the last message for certain, so the
// source asks once more.
func TestAMessageBeforeTheLastAnswer(t *testing.T) {
	t.Parallel()
	for name, id := range map[string]uint16{"QoS 1": 7, "QoS 0": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r, b, p, _ := reads(t, 1)
				b.setSilent()
				closed := r.Closing(t.Context())
				b.hears(t, "UNSUBSCRIBE "+shared, "PINGREQ")
				p.later(sent(id, byte(min(id, 1)), "late"))
				i := r.Next(t)
				p.later(&packets.Pingresp{})
				b.quiet(t, "while Work has a message")
				i.End(true)
				if id > 0 {
					b.hears(t, "PUBACK of nothing: 7")
				}
				b.hears(t, "PINGREQ")
				b.quiet(t, "before the broker has answered")
				if !opened(closed) {
					t.Error("Close does not wait for the second answer")
				}
				p.later(&packets.Pingresp{})
				b.hears(t, "DISCONNECT 0x00")
				wiretest.Soon(t, closed, "an end of Close")
			})
		})
	}
}

// The answer to a ping of before says nothing of what came later.
func TestTheAnswerToAnOlderPing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, p, s := reads(t, 1)
		b.setSilent()
		wiretest.Due(t, s.Clock, wire.Silence)
		b.hears(t, "PINGREQ")
		closed := r.Closing(t.Context())
		b.hears(t, "UNSUBSCRIBE "+shared, "PINGREQ")
		p.later(&packets.Pingresp{})
		b.quiet(t, "after the answer to the first ping")
		if !opened(closed) {
			t.Error("Close takes the answer to an older ping")
		}
		p.later(&packets.Pingresp{})
		b.hears(t, "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
	})
}

// The broker is asked one thing at a time: a source that closes while it subscribes ends
// the subscription once it has it, and does what came before that.
func TestCloseWhileTheBrokerAnswers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		answer := make(chan *packets.Suback, 1)
		b.suback = func(_ *packets.Subscribe, out *packets.Suback) bool { answer <- out; return false }
		r := ingresstest.Read(t, bench(play(t, b), b, "a:1"))
		p := wiretest.Soon(t, b.peers, "a connection")
		b.hears(t, "SUBSCRIBE "+shared)
		closed := r.Closing(t.Context())
		p.later(sent(7, 1, "early"))
		i := r.Next(t)
		b.quiet(t, "before the broker has answered the SUBSCRIBE")
		p.later(<-answer)
		b.hears(t, "UNSUBSCRIBE "+shared)
		if i.Stopped() {
			t.Error("the consumer wants the message back")
		}
		i.End(true)
		b.hears(t, "PUBACK of nothing: 7", "PINGREQ", "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
	})
}

// Once its time is over, a source that closes wants back what Work has, takes nothing
// more, and leaves with the PUBACKs of what is done.
func TestCloseThatRunsOutOfTime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, p, _ := reads(t, 3)
		b.send("1", "2", "3")
		items := sorted(t, r, 3)
		ctx, cancel := context.WithCancel(t.Context())
		closed := r.Closing(ctx)
		b.hears(t, "UNSUBSCRIBE "+shared)
		items[0].End(true)
		b.hears(t, "PUBACK 1")
		p.later(sent(100, 1, "4"))
		items = append(items[1:], r.Next(t))
		p.later(sent(0, 0, "waits"))
		cancel()
		for _, i := range items {
			wiretest.Soon(t, i.Stop, "a Stop of the message "+string(i.Value))
			wiretest.Soon(t, i.Cut(), "an end of Work")
		}
		items[2].End(true)
		items[1].End(false)
		b.quiet(t, "while Work has an older message")
		items[0].End(true)
		b.hears(t, "PUBACK 2", "PUBACK of nothing: 100", "PINGREQ", "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
		r.None(t, "after the end of its time")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want nothing of its own end", all)
		}
	})
}

// A message that is on its way when the time of a closing source is over does not come to
// Work any more, though it had its turn. It has no PUBACK, and nothing waits for it.
func TestCloseThatRunsOutOfTimeInAMessage(t *testing.T) {
	t.Parallel()
	for name, size := range map[string]uint32{"an ordinary one": 10 << 10, "a large one": 70 << 10} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				r := ingresstest.Read(t, strict(play(t, b), b, 2))
				r.Connected(t)
				b.send("1")
				i := r.Next(t)
				m := slow(t, oneOf(1, size), int(size))
				wiretest.Soon(t, b.peers, "a connection").later(m)
				wiretest.Soon(t, m.begun, "a turn of the message")
				ctx, cancel := context.WithCancel(t.Context())
				closed := r.Closing(ctx)
				b.hears(t, "SUBSCRIBE "+shared, "UNSUBSCRIBE "+shared)
				cancel()
				wiretest.Soon(t, i.Cut(), "an end of Work")
				close(m.rest)
				r.None(t, "after the end of its time")
				b.quiet(t, "while Work has the message before")
				i.End(true)
				b.hears(t, "PUBACK 1", "PINGREQ", "DISCONNECT 0x00")
				wiretest.Soon(t, closed, "an end of Close")
			})
		})
	}
}

// A source that is paused when it closes may be so for hours. It gives back what it has
// and what waits, and so does one that pauses later.
func TestCloseOfAPausedConsumer(t *testing.T) {
	t.Parallel()
	for name, paused := range map[string]bool{"paused before": true, "paused meanwhile": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r, b, _, _ := reads(t, 2)
				b.send("1", "2", "3")
				items := sorted(t, r, 2)
				if paused {
					items[0].Pause(true)
					b.hears(t, "UNSUBSCRIBE "+shared)
				}
				closed := r.Closing(t.Context())
				if !paused {
					b.hears(t, "UNSUBSCRIBE "+shared)
					b.quiet(t, "while Work has messages")
					if items[0].Stopped() {
						t.Error("the consumer wants a message back before it is paused at it")
					}
					items[0].Pause(true)
				}
				wiretest.Soon(t, items[0].Stop, "a Stop of the message that the source is paused at")
				wiretest.Soon(t, items[1].Stop, "a Stop of the other message")
				items[0].Pause(false)
				items[1].End(true)
				items[0].End(false)
				b.hears(t, "PUBACK 2", "PINGREQ", "DISCONNECT 0x00")
				wiretest.Soon(t, closed, "an end of Close")
				r.None(t, "of a source that was paused as it closed")
			})
		})
	}
}

// A message that Work gives back while the source closes says that it would give back the
// next ones too, whatever the QoS, and so does a fault.
func TestCloseAfterAMessageThatIsGivenBack(t *testing.T) {
	t.Parallel()
	for name, qos := range map[string]byte{"QoS 1": 1, "QoS 0": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r, b, _, _ := reads(t, 2)
				b.publish(&ingress.Message{Topic: created, Value: []byte("1")}, qos)
				b.send("2", "3", "4")
				items := sorted(t, r, 2)
				closed := r.Closing(t.Context())
				b.hears(t, "UNSUBSCRIBE "+shared)
				items[0].End(false)
				wiretest.Soon(t, items[1].Stop, "a Stop of the other message")
				items[1].End(true)
				b.hears(t, "PUBACK 2", "PINGREQ", "DISCONNECT 0x00")
				wiretest.Soon(t, closed, "an end of Close")
				r.None(t, "after one that was given back")
			})
		})
	}
}

// Nothing holds a source for longer that closes than the time that a broker has for an
// answer, and after the end of its context than the contract says.
func TestCloseIsBounded(t *testing.T) {
	t.Parallel()
	const answer = 5 * time.Second // The ConnectTimeout of bench.
	for name, tc := range map[string]struct {
		// script plays the broker while the source closes, up to where it does nothing but
		// read, unless it is deaf. Before that it has sent a CONNACK, if it signs, and a
		// message that Work has done.
		script      func(p *peer)
		signs, deaf bool
		// late says that the context of Close has ended, and passes what has to pass
		// before Close returns.
		late   bool
		passes []time.Duration
		// why is what the source tells last; nil where it tells nothing.
		why error
	}{
		"no CONNACK":                   {func(*peer) {}, false, false, false, []time.Duration{ingress.LeaveTime}, nil},
		"no answer to the UNSUBSCRIBE": {func(p *peer) { p.next() }, true, false, false, []time.Duration{answer}, errNoAnswer},
		"no answer to the last ping":   {func(p *peer) { unsubscribed(p); p.next() }, true, false, false, []time.Duration{answer}, errNoAnswer},
		"nothing read":                 {func(*peer) {}, true, true, false, []time.Duration{answer, answer}, errNoAnswer},
		"nothing read of the farewell": {func(p *peer) { unsubscribed(p); p.next(); p.say(&packets.Pingresp{}) }, true, true, false, []time.Duration{ingress.LeaveTime}, nil},
		"no answer, and no time left":  {func(p *peer) { p.next() }, true, false, true, []time.Duration{ingress.LeaveTime}, nil},
		"nothing read, no time left":   {func(*peer) {}, true, true, true, []time.Duration{ingress.LeaveTime}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s := wiretest.NewStage(t)
				begun, played := make(chan struct{}), make(chan struct{})
				s.Play("a:1", func(conn net.Conn) {
					p := newPeer(conn)
					p.next()
					if tc.signs {
						p.say(&packets.Connack{Properties: &packets.Properties{}})
						subscribed(p)
						p.say(sent(1, 1, "1"))
						p.next() // The PUBACK.
					}
					close(begun)
					tc.script(p)
					if close(played); !tc.deaf {
						_, _ = io.Copy(io.Discard, p.from)
					}
					<-t.Context().Done()
				})
				r := ingresstest.Read(t, bench(s, newBroker(), "a:1"))
				if tc.signs {
					r.Next(t).End(true)
				}
				wiretest.Soon(t, begun, "a connection")
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.late {
					cancel()
				}
				closed := r.Closing(ctx)
				wiretest.Soon(t, played, "a broker that does nothing any more")
				for _, d := range tc.passes {
					wiretest.Armed(t, s.Clock, d)
					s.Clock.Pass(d - 1)
					time.Sleep(5 * time.Millisecond)
					if !opened(closed) {
						t.Errorf("Close returned before the broker had its %v", d)
					}
					s.Clock.Pass(1)
				}
				wiretest.Soon(t, closed, "an end of Close")
				all := r.States()
				if last := all[max(len(all)-1, 0):]; tc.why == nil && len(all) > 1 || tc.why != nil && (len(all) != 2 || !errors.Is(last[0].Err, tc.why)) {
					t.Errorf("the consumer told %v, want %v at the end", all, tc.why)
				}
				if n := s.Clock.Pending(); n != 0 {
					t.Errorf("%d timers stay", n)
				}
			})
		})
	}
}

// subscribed answers the SUBSCRIBE of a client.
func subscribed(p *peer) {
	if in, ok := p.next().(*packets.Subscribe); ok {
		p.say(&packets.Suback{PacketID: in.PacketID, Reasons: []byte{packets.SubackGrantedQoS1}, Properties: &packets.Properties{}})
	}
}

// unsubscribed answers the UNSUBSCRIBE of a client.
func unsubscribed(p *peer) {
	if in, ok := p.next().(*packets.Unsubscribe); ok {
		p.say(&packets.Unsuback{PacketID: in.PacketID, Reasons: []byte{packets.UnsubackSuccess}, Properties: &packets.Properties{}})
	}
}

// A broker that shuts down ends the connection as it says so. The source is at the
// next broker without a pause, where its messages may come again.
func TestABrokerThatShutsDownUnderAConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// A source that closes goes to no other broker, where it has nothing to say, and wants
// back what the broker has of it that shuts down.
func TestABrokerThatShutsDownUnderAClosingConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, b := newBroker(), newBroker()
		s := play(t, a)
		s.Play("b:1", b.serve)
		r := ingresstest.Read(t, bench(s, a, "a:1", "b:1"))
		r.Connected(t)
		a.send("1", "2")
		i := r.Next(t)
		closed := r.Closing(t.Context())
		a.hears(t, "SUBSCRIBE "+shared, "UNSUBSCRIBE "+shared)
		if i.Stopped() {
			t.Error("the consumer wants the message back while its broker is there")
		}
		p := wiretest.Soon(t, a.peers, "a connection")
		p.end(packets.DisconnectServerShuttingDown, packets.Properties{})
		if got := r.Away(t); !errors.Is(got, errShutsDown) {
			t.Errorf("state = %v, want that the broker shuts down", got)
		}
		wiretest.Soon(t, i.Stop, "a Stop of the message")
		if !opened(closed) {
			t.Error("Close does not wait for Work")
		}
		i.End(true)
		wiretest.Soon(t, closed, "an end of Close")
		r.None(t, "of the broker that is gone")
		if all := s.Asked(); len(all) != 1 {
			t.Errorf("the consumer went to %v", all)
		}
	})
}

// The source follows no broker to another address. Who runs the Node reads in the
// log where that one is.
func TestAConsumerStaysWithItsAddresses(t *testing.T) {
	t.Parallel()
	for _, code := range []byte{packets.DisconnectUseAnotherServer, packets.DisconnectServerMoved} {
		t.Run(fmt.Sprintf("0x%02X", code), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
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
		})
	}
}

// A broker that is gone without a word is found out, and one that answers stays.
func TestASilentBrokerOfAConsumer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		with := bench(play(t, b), b, "a:1")
		with.Still = false
		r := ingresstest.Read(t, with)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		b.rests(t, r, with, 3)
		if all := r.States(); len(all) != 1 {
			t.Fatalf("the consumer told %v, want that it stays connected to a broker that answers", all)
		}
		b.setSilent()
		with.Still = false
		if got := r.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), "says nothing any more") {
			t.Errorf("state = %v, want that the broker is silent", got)
		}
	})
}

// What a broker sends is bounded, and nothing but what a client gets that reads
// messages of QoS 1, whatever the library would take. Where the client can, it says
// so as it leaves.
func TestABrokerThatSendsAConsumerSomethingElse(t *testing.T) {
	t.Parallel()
	const message, suback, unsuback = packets.PUBLISH << 4, packets.SUBACK << 4, packets.UNSUBACK << 4
	for name, tc := range map[string]struct {
		// says is the beginning of a packet, whose rest is zero.
		says []byte
		want string
		// hears is the reason code that the broker gets; 0 where it gets none for
		// certain, since the connection ends at once.
		hears byte
	}{
		"a message of QoS 2":                       {[]byte{message | 4, 6, 0, 1, 'a', 0, 1, 0}, "out of place, which begins with 0x34", 0},
		"a large SUBACK":                           {[]byte{suback, 0xFE, 0xFF, 0x03}, "has 65538 bytes, more than 65536", 0},
		"a PUBACK":                                 {[]byte{packets.PUBACK << 4, 2, 0, 1}, "out of place, which begins with 0x40", 0},
		"a SUBSCRIBE":                              {[]byte{packets.SUBSCRIBE<<4 | 2, 0}, "out of place, which begins with 0x82", 0},
		"a message without a Packet ID":            {[]byte{message | 2, 6, 0, 1, 'a', 0, 0, 0}, "without a Packet ID", packets.DisconnectProtocolError},
		"a large one without a Packet ID":          {[]byte{message | 2, 0x81, 0x80, 0x48, 0, 1, 'a', 0, 0}, "without a Packet ID", packets.DisconnectProtocolError},
		"a message that ends early":                {[]byte{message | 2, 3, 0, 1, 'a'}, "ends before its content", 0},
		"a SUBACK that answers nothing":            {[]byte{suback, 4, 0xFF, 0xFF, 0, 1}, "a SUBACK that answers nothing", packets.DisconnectProtocolError},
		"a second SUBACK":                          {[]byte{suback, 4, 0, 1, 0, 1}, "a SUBACK that answers nothing", packets.DisconnectProtocolError},
		"an UNSUBACK that answers nothing":         {[]byte{unsuback, 4, 0, 2, 0, 0}, "an UNSUBACK that answers nothing", packets.DisconnectProtocolError},
		"an UNSUBACK that answers SUBSCRIBE":       {[]byte{unsuback, 4, 0, 1, 0, 0}, "an UNSUBACK that answers nothing", packets.DisconnectProtocolError},
		"a topic alias":                            {[]byte{message, 7, 0, 1, 'a', 3, packets.PropTopicAlias, 0, 1}, "with a Topic Alias", packets.DisconnectTopicAliasInvalid},
		"a message without a topic":                {[]byte{message, 3, 0, 0, 0}, "without a topic", packets.DisconnectProtocolError},
		"a message with unknown properties":        {[]byte{message, 5, 0, 1, 'a', 1, 0x7F}, "does not speak MQTT 5", 0},
		"one without a Packet ID that nobody gets": {[]byte{message | 2, 0xFF, 0xFF, 0xFF, 0x1F, 0, 1, 'a', 0, 0}, "without a Packet ID", packets.DisconnectProtocolError},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r, b, p, s := reads(t, 2)
				s.Play("a:1", nil)
				go p.pour(filled(tc.says))
				if got := r.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), tc.want) {
					t.Errorf("state = %v, want a connection that ended for %q", got, tc.want)
				}
				if tc.hears != 0 {
					b.hears(t, fmt.Sprintf("DISCONNECT 0x%02X", tc.hears))
				}
				r.None(t, "of a broker that breaks the protocol")
			})
		})
	}
}

// An answer that has more codes than the question had filters is none.
func TestASUBACKWithTwoCodes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// The number of goroutines of a consumer is the one that its documentation has, and
// none outlives it, whichever side ends the connection.
func TestGoroutinesOfAConsumer(t *testing.T) {
	t.Parallel()
	const idle = 4
	for name, tc := range map[string]struct {
		// waits says that the library reads nothing, since Work has no room for the next
		// message of QoS 0.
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
			synctest.Test(t, func(t *testing.T) {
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
				closed := r.Closing(t.Context())
				for _, i := range items {
					i.End(true)
				}
				if tc.waits && tc.end == nil {
					for _, i := range r.Some(t, 2) {
						i.End(true)
					}
				}
				wiretest.Soon(t, closed, "an end of Close")
				wiretest.Goroutines(t, 0)
			})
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
		"await":  {"await", sent(1, 1, "1")},
		"arrive": {"arrive", sent(1, 1, "1")},
		"hear":   {"hear", &packets.Suback{PacketID: 1, Reasons: []byte{1}, Properties: &packets.Properties{}}},
		"ponged": {"ponged", &packets.Pingresp{}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				s := play(t, b)
				l := newLine(s.Clock, time.Second)
				way := s.Producer("a:1").Connection
				panics := messagingtest.Hear(&way)
				d := dialer{Connection: &way, takes: forConsumer, receive: 1, largest: largestPacket}
				if err := d.open(t.Context(), "a:1", l, &faulty{newDesk(l, nil), tc.at}); err != nil {
					t.Fatal(err)
				}
				wiretest.Soon(t, b.peers, "a connection").later(tc.says)
				wiretest.Soon(t, l.wire.Done(), "an end of the connection")
				why := l.Why()
				if why.Kind != resilience.KindReset {
					t.Errorf("Why = %v, want a reset", why)
				}
				goroutinetest.CheckError(t, why)
				l.close(t.Context())
				panics.Once(t, why)
			})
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
		goroutinetest.Panic()
	}
}

func (f *faulty) await(call) (bool, error)  { f.fails("await"); return true, nil }
func (f *faulty) arrive(*arrival) error     { f.fails("arrive"); return nil }
func (f *faulty) hear(packets.Packet) error { f.fails("hear"); return nil }
func (f *faulty) ponged()                   { f.fails("ponged") }
