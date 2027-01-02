// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// answers lets the broker answer each SUBSCRIBE of filter with code, and the others
// as it does.
func answers(filter string, code byte) func(*packets.Subscribe, *packets.Suback) bool {
	return func(in *packets.Subscribe, out *packets.Suback) bool {
		if in.Subscriptions[0].Topic == filter {
			out.Reasons[0], out.Properties.ReasonString = code, "because"
		}
		return true
	}
}

// Why a broker refuses a subscription is what the log says. The source asks again
// at the pace of a refused sign-in, on another connection.
func TestReasonsOfASUBACK(t *testing.T) {
	t.Parallel()
	for code, want := range map[byte]messaging.Reason{
		packets.SubackGrantedQoS1: messaging.ReasonNone, packets.SubackGrantedQoS2: messaging.ReasonNone,

		packets.SubackNotauthorized: messaging.ReasonNotReadable, packets.SubackTopicFilterinvalid: messaging.ReasonNotReadable,
		packets.SubackWildcardsubscriptionsnotsupported: messaging.ReasonNotReadable,

		packets.SubackGrantedQoS0: messaging.ReasonNoSharing, packets.SubackSharedSubscriptionnotsupported: messaging.ReasonNoSharing,

		packets.SubackQuotaexceeded: messaging.ReasonQuota,

		packets.SubackUnspecifiederror: messaging.ReasonBusy, packets.SubackImplementationspecificerror: messaging.ReasonBusy,
		packets.SubackPacketIdentifierinuse: messaging.ReasonBusy, packets.SubackSubscriptionIdentifiersnotsupported: messaging.ReasonBusy,
		0xFE: messaging.ReasonBusy,
	} {
		t.Run(fmt.Sprintf("0x%02X", code), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.suback = answers(shared, code)
				s := play(t, b)
				r := ingresstest.Read(t, bench(s, b, "a:1"))
				b.hears(t, "SUBSCRIBE "+shared)
				if want == messaging.ReasonNone {
					r.Connected(t)
					b.quiet(t, "once it has subscribed")
					return
				}
				got := r.Away(t)
				if !wiretest.Refused(got, want) || !strings.Contains(got.Error(), `"`+shared+`"`) {
					t.Errorf("state = %v, want %q about the subscription", got, want)
				}
				if code >= firstError && (!strings.Contains(got.Error(), fmt.Sprintf("0x%02X", code)) || !strings.Contains(got.Error(), `"because"`)) {
					t.Errorf("state = %v, want what the broker said", got)
				}
				leaves := []string{"DISCONNECT 0x00"}
				if code < firstError {
					// The broker has it for a subscription, and may have sent something.
					leaves = []string{"UNSUBSCRIBE " + shared, "PINGREQ", "DISCONNECT 0x00"}
				}
				b.hears(t, leaves...)
				for _, pause := range []time.Duration{time.Second, 2 * time.Second, 4 * time.Second} {
					wiretest.Due(t, s.Clock, pause)
					b.hears(t, "SUBSCRIBE "+shared)
					b.hears(t, leaves...)
				}
				if all := r.States(); len(all) != 1 {
					t.Errorf("the consumer told %v, want once that it is refused", all)
				}
			})
		})
	}
}

// The next broker may not refuse what this one does.
func TestARefusedSourceAsksTheNextBroker(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, b := newBroker(), newBroker()
		a.suback = answers(shared, packets.SubackNotauthorized)
		s := play(t, a)
		s.Play("b:1", b.serve)
		r := ingresstest.Read(t, bench(s, a, "a:1", "b:1"))
		_ = r.Away(t)
		a.hears(t, "SUBSCRIBE "+shared, "DISCONNECT 0x00")
		wiretest.Due(t, s.Clock, time.Second)
		r.State(t, "connected", func(st messaging.State) bool { return st.Connected })
		b.hears(t, "SUBSCRIBE "+shared)
		b.send("1")
		r.Next(t).End(true)
		b.hears(t, "PUBACK 1")
		if all := r.States(); len(all) != 2 {
			t.Errorf("the consumer told %v, want that it was refused and that it is connected", all)
		}
	})
}

// A source runs with all its topics or not at all, since its state has no words
// for a part of them. It ends the subscriptions that it has, and works off what came of
// them before it ends the connection, since the broker may give that to nobody else.
func TestOneRefusedTopicOfTwo(t *testing.T) {
	t.Parallel()
	const first, second = "$share/orders/a", "$share/orders/b"
	for _, tc := range []struct {
		name string
		code byte
		want messaging.Reason
		// early says that Work has a message when the answer comes, and ends what the
		// source ends then.
		early bool
		ends  []string
	}{
		{"refused", packets.SubackNotauthorized, messaging.ReasonNotReadable, false, []string{"UNSUBSCRIBE " + first}},
		{"refused, with a message", packets.SubackNotauthorized, messaging.ReasonNotReadable, true, []string{"UNSUBSCRIBE " + first}},
		{"with QoS 0", packets.SubackGrantedQoS0, messaging.ReasonNoSharing, false, []string{"UNSUBSCRIBE " + first, "UNSUBSCRIBE " + second}},
		{"with QoS 0 and a message", packets.SubackGrantedQoS0, messaging.ReasonNoSharing, true, []string{"UNSUBSCRIBE " + first, "UNSUBSCRIBE " + second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				late := make(chan *packets.Suback, 1)
				b.suback = func(in *packets.Subscribe, out *packets.Suback) bool {
					if in.Subscriptions[0].Topic == second {
						out.Reasons[0] = tc.code
						late <- out
						return false
					}
					return true
				}
				with := bench(play(t, b), b, "a:1")
				with.Subscription.Topics, with.Subscription.MaxInFlight = []string{"b", "a"}, 2
				r := ingresstest.Read(t, with)
				b.hears(t, "SUBSCRIBE "+first, "SUBSCRIBE "+second)
				p := wiretest.Soon(t, b.peers, "a connection")
				var i *ingresstest.Item
				if tc.early {
					b.publish(&ingress.Message{Topic: "a", Value: []byte("1")}, 1)
					i = r.Next(t)
				}
				p.later(<-late)
				if got := r.Away(t); !wiretest.Refused(got, tc.want) || !strings.Contains(got.Error(), second) || strings.Contains(got.Error(), first) {
					t.Errorf("state = %v, want the refused topic", got)
				}
				b.hears(t, tc.ends...)
				if tc.early {
					// What Work has is confirmed before the connection ends.
					b.quiet(t, "while Work has the message")
					i.End(true)
					b.hears(t, "PUBACK 1")
				}
				b.hears(t, "PINGREQ", "DISCONNECT 0x00")
			})
		})
	}
}

// A source that goes on after a pause may find that the broker refuses it from then
// on. What Work has still is confirmed on its connection, on which the source asks
// again meanwhile.
func TestARefusalWhileWorkHasAMessage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		refuse := make(chan byte, 8)
		b.suback = func(_ *packets.Subscribe, out *packets.Suback) bool {
			out.Reasons[0] = <-refuse
			return true
		}
		s := play(t, b)
		with := bench(s, b, "a:1")
		with.Subscription.MaxInFlight = 3
		r := ingresstest.Read(t, with)
		refuse <- packets.SubackGrantedQoS1
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		b.send("1", "2")
		items := sorted(t, r, 2)
		items[1].Pause(true)
		b.hears(t, "UNSUBSCRIBE "+shared)
		items[1].Pause(false)
		refuse <- packets.SubackNotauthorized
		b.hears(t, "SUBSCRIBE "+shared)
		if got := r.Away(t); !wiretest.Refused(got, messaging.ReasonNotReadable) {
			t.Errorf("state = %v, want that the broker refuses the topic", got)
		}
		refuse <- packets.SubackQuotaexceeded
		wiretest.Due(t, s.Clock, time.Second)
		b.hears(t, "SUBSCRIBE "+shared)
		r.State(t, "refused for another reason", func(st messaging.State) bool {
			return st.Err != nil && st.Err.Reason == messaging.ReasonQuota
		})
		refuse <- packets.SubackGrantedQoS1
		wiretest.Due(t, s.Clock, 2*time.Second)
		b.hears(t, "SUBSCRIBE "+shared)
		r.Connected(t)
		items[0].End(true)
		b.hears(t, "PUBACK 1")
		b.send("3")
		third := r.Next(t)

		// Once Work has nothing more of the connection, it is over.
		items[1].Pause(true)
		b.hears(t, "UNSUBSCRIBE "+shared)
		items[1].Pause(false)
		refuse <- packets.SubackNotauthorized
		b.hears(t, "SUBSCRIBE "+shared)
		_ = r.Away(t)
		third.End(true)
		b.quiet(t, "while Work has the message before")
		items[1].End(true)
		b.hears(t, "PUBACK 2", "PUBACK 3", "PINGREQ", "DISCONNECT 0x00")
		if n := len(s.Asked()); n != 1 {
			t.Errorf("the consumer connected %d times while Work had messages", n)
		}
		refuse <- packets.SubackGrantedQoS1
		wiretest.Due(t, s.Clock, time.Second)
		r.Connected(t)
	})
}

// What a broker says that it does not have is not asked for, since it ends the
// connection of a client that does.
func TestWhatABrokerDoesNotHave(t *testing.T) {
	t.Parallel()
	no := new(byte(0))
	for _, tc := range []struct {
		name string
		says packets.Properties
		// topic is what the source reads; created where it is empty.
		topic string
		// want is the reason, ReasonNone for a broker that is fine, and text in the error.
		want messaging.Reason
		text string
	}{
		{"shared subscriptions", packets.Properties{SharedSubAvailable: no}, "", messaging.ReasonNoSharing, "no shared subscriptions"},
		{"QoS 1", packets.Properties{MaximumQOS: no}, "", messaging.ReasonNoSharing, "the Maximum QoS of the broker is 0"},
		{"QoS 2", packets.Properties{MaximumQOS: new(byte(1))}, "", messaging.ReasonNone, ""},
		{"wildcards, for a +", packets.Properties{WildcardSubAvailable: no}, "orders/+", messaging.ReasonNotReadable, "no subscriptions with + or #"},
		{"wildcards, for a #", packets.Properties{WildcardSubAvailable: no}, "#", messaging.ReasonNotReadable, "no subscriptions with + or #"},
		{"wildcards, for a topic without one", packets.Properties{WildcardSubAvailable: no}, "", messaging.ReasonNone, ""},
		{"room for the SUBSCRIBE", packets.Properties{MaximumPacketSize: new(uint32(35))}, "", messaging.ReasonNotReadable, `"` + shared + `" has 36 bytes`},
		{"room for more than the SUBSCRIBE", packets.Properties{MaximumPacketSize: new(uint32(36))}, "", messaging.ReasonNone, ""},
		{"subscription identifiers", packets.Properties{SubIDAvailable: no}, "", messaging.ReasonNone, ""},
		{"retained messages", packets.Properties{RetainAvailable: no}, "", messaging.ReasonNone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.connack = limit(func(p *packets.Properties) { *p = tc.says })
				s := play(t, b)
				with := bench(s, b, "a:1")
				if tc.topic != "" {
					with.Subscription.Topics = []string{tc.topic}
				}
				r := ingresstest.Read(t, with)
				if tc.want == messaging.ReasonNone {
					r.Connected(t)
					return
				}
				if got := r.Away(t); !wiretest.Refused(got, tc.want) || !strings.Contains(got.Error(), tc.text) {
					t.Errorf("state = %v, want %q with %q", got, tc.want, tc.text)
				}
				b.hears(t, "DISCONNECT 0x00")
				wiretest.Armed(t, s.Clock, time.Second)
			})
		})
	}
}

// The next broker of a cluster may have what this one does not.
func TestOneBrokerWithoutSharing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a, b := newBroker(), newBroker()
		a.connack = limit(func(p *packets.Properties) { p.SharedSubAvailable = new(byte(0)) })
		s := play(t, a)
		s.Play("b:1", b.serve)
		r := ingresstest.Read(t, bench(s, b, "a:1", "b:1"))
		r.Connected(t)
		a.hears(t, "DISCONNECT 0x00")
		b.hears(t, "SUBSCRIBE "+shared)
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want nothing of the broker that it cannot use", all)
		}
	})
}

// A broker has to answer a SUBSCRIBE within the time that it has for a connection.
// Each message of it shows that it is at work, and the time during which the Node reads
// nothing does not count.
func TestNoAnswerToASUBSCRIBE(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		b.suback = func(*packets.Subscribe, *packets.Suback) bool { return false }
		s := play(t, b)
		r := ingresstest.Read(t, bench(s, b, "a:1"))
		p := wiretest.Soon(t, b.peers, "a connection")
		b.hears(t, "SUBSCRIBE "+shared)
		wiretest.Armed(t, s.Clock, 5*time.Second)
		s.Clock.Pass(4 * time.Second)
		p.later(sent(0, 0, "early"))
		i := r.Next(t)
		p.later(sent(0, 0, "waits"))
		wiretest.Armed(t, s.Clock, forever) // The client has come to the message.
		s.Clock.Pass(wire.Silence)
		b.hears(t, "PINGREQ")
		r.None(t, "while Work has a message")
		if all := r.States(); len(all) != 0 {
			t.Fatalf("the consumer told %v while it does not read", all)
		}
		i.End(true)
		i = r.Next(t)
		wiretest.Armed(t, s.Clock, 5*time.Second)
		s.Clock.Pass(time.Second)
		i.End(true)
		wiretest.Armed(t, s.Clock, 4*time.Second)
		s.Clock.Pass(4*time.Second - 1)
		b.quiet(t, "before the time of the broker is over")
		s.Clock.Pass(1)
		if got := r.Away(t); got.Kind != resilience.KindTimeout || !errors.Is(got, errNoAnswer) {
			t.Errorf("state = %v, want that the broker did not answer", got)
		}
		b.hears(t, "DISCONNECT 0x00")
		wiretest.Armed(t, s.Clock, 250*time.Millisecond)
	})
}

// A broker cannot answer while it sends a message. Where that takes long the client
// waits for as long as it gets on, whether it takes the message or reads past it.
func TestASlowMessageBeforeASUBACK(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		size  uint32
		taken bool
		want  string
	}{
		"a small one":           {60 << 10, true, "PUBACK of nothing: 7"},
		"a large one":           {70 << 10, true, "PUBACK of nothing: 7"},
		"one that nobody takes": {ingress.MaxMessageBytes + 1, false, "PUBACK 0x97 of nothing: 7"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				b.setSilent() // The answer to a ping has no place within a message.
				answer := make(chan *packets.Suback, 1)
				b.suback = func(_ *packets.Subscribe, out *packets.Suback) bool { answer <- out; return false }
				s := play(t, b)
				r := ingresstest.Read(t, strict(s, b, 1))
				p := wiretest.Soon(t, b.peers, "a connection")
				b.hears(t, "SUBSCRIBE "+shared)
				m := oneOf(1, tc.size)
				wiretest.Armed(t, s.Clock, 5*time.Second)
				// Not 5 seconds each, or a ping would be due with the last of them.
				for _, passes := range []time.Duration{6 * time.Second, 5 * time.Second, 5 * time.Second} {
					p.pour(io.LimitReader(m, 100))
					p.pour(io.LimitReader(m, 100)) // The client has the first hundred once it reads on.
					s.Clock.Jump(passes)
					wiretest.Armed(t, s.Clock, 5*time.Second) // It has seen that the message gets on.
				}
				if all := r.States(); len(all) != 0 {
					t.Errorf("the consumer told %v while the message gets on", all)
				}
				p.pour(m)
				p.say(<-answer)
				if tc.taken {
					r.Next(t).End(true)
				}
				r.State(t, "connected", func(st messaging.State) bool { return st.Connected })
				b.hears(t, "PINGREQ", tc.want)
				if all := r.States(); len(all) != 1 {
					t.Errorf("the consumer told %v, want that it is connected", all)
				}
			})
		})
	}
}

// A pause needs the answer of the broker as well, since nothing else says which
// messages are the last ones.
func TestNoAnswerToAnUNSUBSCRIBE(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		b.unsuback = func(*packets.Unsubscribe, *packets.Unsuback) bool { return false }
		s := play(t, b)
		with := bench(s, b, "a:1")
		with.Subscription.MaxInFlight = 2
		r := ingresstest.Read(t, with)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		b.send("1")
		i := r.Next(t)
		i.Pause(true)
		b.hears(t, "UNSUBSCRIBE "+shared)
		wiretest.Due(t, s.Clock, 5*time.Second)
		if got := r.Away(t); got.Kind != resilience.KindTimeout || !errors.Is(got, errNoAnswer) {
			t.Errorf("state = %v, want that the broker did not answer", got)
		}
		r.Pass(t, "through with the message", i.Stopped)
		i.End(false)
	})
}

// A broker that refuses to end a subscription changes nothing for the source: what
// comes waits, and the next SUBSCRIBE replaces the one before.
func TestARefusedUNSUBSCRIBE(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		b.unsuback = func(_ *packets.Unsubscribe, out *packets.Unsuback) bool {
			out.Reasons[0] = packets.UnsubackNotAuthorized
			return true
		}
		with := bench(play(t, b), b, "a:1")
		with.Subscription.MaxInFlight = 3
		r := ingresstest.Read(t, with)
		r.Connected(t)
		p := wiretest.Soon(t, b.peers, "a connection")
		b.hears(t, "SUBSCRIBE "+shared)
		b.send("1")
		i := r.Next(t)
		i.Pause(true)
		b.hears(t, "UNSUBSCRIBE "+shared)
		p.later(sent(100, 1, "2"))
		p.later(sent(0, 0, "3"))
		r.None(t, "while the source is paused")
		i.Pause(false)
		b.hears(t, "SUBSCRIBE "+shared)
		i.End(true)
		items := sorted(t, r, 2)
		if got := ingresstest.Values(items); !slices.Equal(got, []string{"2", "3"}) {
			t.Errorf("Work gets %q, want what came meanwhile", got)
		}
		items[0].End(true)
		items[1].End(true)
		b.hears(t, "PUBACK 1", "PUBACK of nothing: 100")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want that it stays connected", all)
		}
	})
}

// Filters that overlap bring a message once for each of them, as MQTT has it for
// shared subscriptions.
func TestTopicsThatOverlap(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		with := bench(play(t, b), b, "a:1")
		with.Subscription.Topics, with.Subscription.MaxInFlight = []string{"orders/#", created}, 2
		r := ingresstest.Read(t, with)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE $share/orders/orders/#", "SUBSCRIBE "+shared)
		b.publish(&ingress.Message{Topic: created, Value: []byte("1")}, 1)
		for _, i := range r.Some(t, 2) {
			if string(i.Value) != "1" {
				t.Errorf("Work gets %q", i.Value)
			}
			i.End(true)
		}
		b.hears(t, "PUBACK 1", "PUBACK 1")
	})
}
