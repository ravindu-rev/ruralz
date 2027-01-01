// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// created is the topic that the consumers of the tests read, and shared how a
// broker sees it.
const (
	created = "orders/created"
	shared  = "$share/orders/" + created
)

// bench returns a consumer of created at b, which is at the first of the addresses
// of s. The test moves the clock.
func bench(s *wiretest.Stage, b *broker, address ...string) *ingresstest.Bench {
	way := s.Producer(address...).Connection
	way.Rand = wiretest.Fixed(1) // It begins at the first address, and each pause is the shortest one.
	return &ingresstest.Bench{
		Kind: ingresstest.MQTT,
		Open: OpenConsumer,
		Subscription: ingress.Subscription{
			Connection: way, Topics: []string{created}, Group: "orders", MaxInFlight: 1, MaxValueBytes: 1 << 20, MaxHeaderBytes: 64 << 10,
		},
		Clock:        s.Clock,
		Still:        true,
		Topic:        created,
		ContentType:  true,
		Publish:      func(_ int, m *ingress.Message) { b.publish(m, 1) },
		Unconfirmed:  b.unconfirmed,
		Taking:       b.taking,
		Stop:         func() { s.Play("a:1", nil); s.Leave() },
		Start:        func() { s.Play("a:1", b.serve) },
		RefuseSignIn: b.setRefuse,
	}
}

// reads returns a consumer that has most messages in Work at a time and reads from
// b, its broker and the one connection.
func reads(t *testing.T, most int) (*ingresstest.Reader, *broker, *peer, *wiretest.Stage) {
	t.Helper()
	b := newBroker()
	s := play(t, b)
	with := bench(s, b, "a:1")
	with.Subscription.MaxInFlight = most
	r := ingresstest.Read(t, with)
	r.Connected(t)
	b.hears(t, "SUBSCRIBE "+shared)
	return r, b, wiretest.Soon(t, b.peers, "a connection"), s
}

// send publishes a message with each value and QoS 1.
func (b *broker) send(values ...string) {
	for _, v := range values {
		b.publish(&ingress.Message{Topic: created, Value: []byte(v)}, 1)
	}
}

// loosely publishes a message with each value and QoS 0.
func (b *broker) loosely(values ...string) {
	for _, v := range values {
		b.publish(&ingress.Message{Topic: created, Value: []byte(v)}, 0)
	}
}

// hears waits for what the consumer sends next.
func (b *broker) hears(t *testing.T, words ...string) {
	t.Helper()
	for _, want := range words {
		if got := wiretest.Soon(t, b.said, want); got != want {
			t.Fatalf("the consumer sends %q, want %q", got, want)
		}
	}
}

// quiet fails the test if the consumer sends something.
func (b *broker) quiet(t *testing.T, when string) {
	t.Helper()
	select {
	case got := <-b.said:
		t.Fatalf("the consumer sends %q %s", got, when)
	case <-time.After(20 * time.Millisecond):
	}
}

// sorted returns the next n messages that Work gets, in the order of their values.
func sorted(t *testing.T, r *ingresstest.Reader, n int) []*ingresstest.Item {
	t.Helper()
	items := r.Some(t, n)
	slices.SortFunc(items, func(a, b *ingresstest.Item) int { return bytes.Compare(a.Value, b.Value) })
	return items
}

// sent returns a message as a broker sends it.
func sent(id uint16, qos byte, value string) *packets.Publish {
	return &packets.Publish{Topic: created, PacketID: id, QoS: qos, Payload: []byte(value), Properties: &packets.Properties{}}
}

// A consumer of MQTT keeps the rules of every consumer.
func TestConsumer(t *testing.T) {
	t.Parallel()
	ingresstest.Run(t, func(t *testing.T) *ingresstest.Bench {
		b := newBroker()
		with := bench(play(t, b), b, "a:1")
		// The tests let the clock go on while the client connects.
		with.Still, with.Subscription.ConnectTimeout = false, time.Hour
		return with
	})
}

// The CONNECT says how many messages the Node takes at a time, but not how large they
// may be. Each topic has a SUBSCRIBE of its own, since some brokers take few of them in
// one.
func TestWhatAConsumerAsksFor(t *testing.T) {
	t.Parallel()
	b := newBroker()
	with := bench(play(t, b), b, "a:1")
	with.Subscription.Topics, with.Subscription.MaxInFlight = []string{"orders/#", "a/+/c", "orders/#"}, 7
	with.Subscription.SignIn.Basic = wiretest.Basic("reader", "s3cret")
	r := ingresstest.Read(t, with)
	r.Connected(t)
	in := <-b.connects
	if !in.CleanStart || in.WillFlag || in.KeepAlive != 30 || in.Username != "reader" || string(in.Password) != "s3cret" || !strings.HasPrefix(in.ClientID, "ruralz-"+wiretest.Node+"-") {
		t.Errorf("the consumer says %v", in)
	}
	want := packets.Properties{ReceiveMaximum: new(uint16(7))}
	if got := in.Properties; got.String() != want.String() {
		t.Errorf("the consumer has the properties\n%v, want\n%v", got, &want)
	}
	first, second := wiretest.Soon(t, b.subscribes, "a SUBSCRIBE"), wiretest.Soon(t, b.subscribes, "another SUBSCRIBE")
	for i, want := range []string{"$share/orders/a/+/c", "$share/orders/orders/#"} {
		got := []*packets.Subscribe{first, second}[i]
		options := packets.SubOptions{Topic: want, QoS: 1, RetainHandling: packets.RetainDoNotSend}
		if !slices.Equal(got.Subscriptions, []packets.SubOptions{options}) || got.PacketID == 0 {
			t.Errorf("the consumer subscribes with %v, want %v", got, options)
		}
	}
	if first.PacketID == second.PacketID {
		t.Errorf("both SUBSCRIBEs have the Packet ID %d", first.PacketID)
	}
	b.hears(t, "SUBSCRIBE $share/orders/a/+/c", "SUBSCRIBE $share/orders/orders/#")
	b.quiet(t, "once it has subscribed")
}

// A message has all that its publisher gave it, whatever its QoS, and nothing that
// MQTT does not have.
func TestAMessageArrivesWhole(t *testing.T) {
	t.Parallel()
	r, b, _, _ := reads(t, 1)
	for qos := range byte(2) {
		want := ingress.Message{
			Topic: created, Value: []byte("{}\x00\xff"), ContentType: "application/json",
			Headers: []messaging.Header{{Name: "x-b", Value: "2"}, {Name: "X-A", Value: ""}, {Name: "x-b", Value: "é"}},
		}
		b.publish(&want, qos)
		i := r.Next(t)
		if got := i.Message; got.Topic != want.Topic || !bytes.Equal(got.Value, want.Value) || got.ContentType != want.ContentType || !slices.Equal(got.Headers, want.Headers) {
			t.Errorf("QoS %d: Work gets %+v, want %+v", qos, *got, want)
		}
		if !i.Time.IsZero() || i.Position != "" || i.Key != nil {
			t.Errorf("QoS %d: Work gets %+v, want no time, position and key", qos, *i.Message)
		}
		i.End(true)

		b.publish(&ingress.Message{Topic: created}, qos)
		i = r.Next(t)
		if i.Value == nil || len(i.Value) > 0 || len(i.Headers) > 0 || i.ContentType != "" {
			t.Errorf("QoS %d: Work gets %+v, want a value of no bytes", qos, *i.Message)
		}
		i.End(true)
	}
	b.hears(t, "PUBACK {}\x00\xff", "PUBACK ")
	b.quiet(t, "for messages of QoS 0")
}

// A PUBACK goes out once Work is done, but not before those of the messages that
// came earlier, as the protocol has it. A message that waits so keeps its place at
// the broker.
func TestTheOrderOfPUBACKs(t *testing.T) {
	t.Parallel()
	r, b, _, _ := reads(t, 3)
	b.send("1", "2", "3", "4", "5", "6")
	items := sorted(t, r, 3)
	items[2].End(true)
	items[1].End(true)
	b.quiet(t, "while Work has the first message")
	r.None(t, "while the broker waits for the first PUBACK")
	items[0].End(true)
	b.hears(t, "PUBACK 1", "PUBACK 2", "PUBACK 3")
	items = sorted(t, r, 3)
	if got := ingresstest.Values(items); !slices.Equal(got, []string{"4", "5", "6"}) {
		t.Errorf("Work gets %q after the PUBACKs, want the next messages", got)
	}
	items[0].End(true)
	b.hears(t, "PUBACK 4")
	items[2].End(true)
	b.quiet(t, "while Work has the one before")
	items[1].End(true)
	b.hears(t, "PUBACK 5", "PUBACK 6")
}

// A message of QoS 0 takes a place in Work like any other, and the Receive Maximum
// does not count it. One of QoS 1 that finds none waits.
func TestMessagesOfBothQoSShareWork(t *testing.T) {
	t.Parallel()
	r, b, _, _ := reads(t, 2)
	b.loosely("loose")
	loose := r.Next(t)
	b.send("1", "2")
	first := r.Next(t)
	r.None(t, "beyond the messages that it asked for")
	loose.End(true)
	second := r.Next(t)
	if string(first.Value) != "1" || string(second.Value) != "2" {
		t.Errorf("Work gets %q and %q, want the messages in their order", first.Value, second.Value)
	}
	b.quiet(t, "while Work has the messages of QoS 1")
	second.End(true)
	first.End(true)
	b.hears(t, "PUBACK 1", "PUBACK 2")
}

// Nothing bounds how many messages of QoS 0 a broker sends. The Node reads on only
// once Work has room for the one that it has read, so a burst waits at the broker.
// The pings go on, which keep the connection there, though their answers wait
// behind the burst.
func TestABurstOfQoS0(t *testing.T) {
	t.Parallel()
	b := newBroker()
	with := bench(play(t, b), b, "a:1")
	with.Subscription.MaxInFlight = 2
	r := ingresstest.Read(t, with)
	r.Connected(t)
	p := wiretest.Soon(t, b.peers, "a connection")
	b.hears(t, "SUBSCRIBE "+shared)
	const many = 50
	large := strings.Repeat("x", 8<<10) // More than the connection reads at once.
	for n := range many {
		b.loosely(fmt.Sprintf("%02d %s", n, large))
	}
	working := sorted(t, r, 2)
	// The answer to the SUBSCRIBE, two messages in Work, and one that waits.
	const most = 4
	r.Pass(t, "through with the message that waits", func() bool { return p.gone.Load() == most })
	pings := 0
	with.Still = false
	r.Pass(t, "pinging", func() bool {
		for {
			select {
			case <-b.pings:
				pings++
			default:
				return pings >= 3
			}
		}
	})
	with.Still = true
	r.None(t, "beyond those that it asked for")
	if gone := p.gone.Load(); gone != most {
		t.Errorf("the Node has read %d packets while Work has 2 messages, want %d", gone, most)
	}
	for n := range many {
		i := working[0]
		if got, _, _ := strings.Cut(string(i.Value), " "); got != fmt.Sprintf("%02d", n) {
			t.Fatalf("message %d is %q", n, got)
		}
		working = working[1:]
		if i.End(true); n+2 < many {
			working = append(working, r.Next(t))
		}
	}
	b.hears(t, slices.Repeat([]string{"PINGREQ"}, pings)...)
	b.quiet(t, "about messages of QoS 0")
	if all := r.States(); len(all) != 1 {
		t.Errorf("the consumer told %v, want that it stays connected", all)
	}
}

// strict returns a consumer with most messages in Work at a time whose packets have
// 66 KiB at most.
func strict(s *wiretest.Stage, b *broker, most int) *ingresstest.Bench {
	with := bench(s, b, "a:1")
	with.Subscription.MaxInFlight, with.Subscription.MaxValueBytes, with.Subscription.MaxHeaderBytes = most, 1<<10, 1<<10
	return with
}

// A message that is too large for the Node comes to nobody. The Node reads past it and
// says so to the broker, after the PUBACKs of the messages before it. The source goes on
// after any number of them, also with a broker that never gives a place back which
// such a message had before it was dropped.
func TestAMessageThatIsTooLarge(t *testing.T) {
	t.Parallel()
	b := newBroker()
	r := ingresstest.Read(t, strict(play(t, b), b, 2))
	r.Connected(t)
	b.hears(t, "SUBSCRIBE "+shared)
	overhead, _ := sent(1, 1, "").WriteTo(io.Discard)
	fits := strings.Repeat("f", 66<<10-int(overhead)-2) // The length of the packet has two bytes more.
	large := fits + "x"
	const begin = "ffffffffffffffffffff"

	b.send("1", large, "2")
	first := r.Next(t)
	b.quiet(t, "while Work has the message before")
	r.None(t, "while both places at the broker are taken")
	first.End(true)
	b.hears(t, "PUBACK 1", "PUBACK 0x97 "+begin)
	r.Next(t).End(true)
	b.hears(t, "PUBACK 2")

	b.send(large, large, large, large, large, fits)
	b.hears(t, slices.Repeat([]string{"PUBACK 0x97 " + begin}, 5)...)
	i := r.Next(t)
	if string(i.Value) != fits {
		t.Errorf("Work gets %d bytes, want the message of %d, which fits", len(i.Value), len(fits))
	}
	i.End(true)
	b.hears(t, "PUBACK "+begin)

	b.loosely(large+"xx", "3") // One of QoS 0 has no Packet ID.
	if i = r.Next(t); string(i.Value) != "3" {
		t.Errorf("Work gets %.20q, want the message after the large one", i.Value)
	}
	i.End(true)
	b.quiet(t, "about messages of QoS 0")
	if all := r.States(); len(all) != 1 {
		t.Errorf("the consumer told %v, want that it stays connected", all)
	}
}

// A large message that comes while the source is paused, and has no subscription any
// more, waits for the PUBACKs before its own like any other.
func TestALargeMessageDuringAPause(t *testing.T) {
	t.Parallel()
	b := newBroker()
	r := ingresstest.Read(t, strict(play(t, b), b, 4))
	r.Connected(t)
	p := wiretest.Soon(t, b.peers, "a connection")
	b.hears(t, "SUBSCRIBE "+shared)
	large := strings.Repeat("x", 70<<10)
	b.send("poison")
	poison := r.Next(t)
	poison.Pause(true)
	b.hears(t, "UNSUBSCRIBE "+shared)
	p.later(sent(100, 1, large))
	p.later(sent(101, 1, "waits"))
	p.later(sent(102, 1, large))
	b.quiet(t, "while the source is paused at an older message")
	r.None(t, "while the source is paused")
	poison.End(true)
	b.hears(t, "PUBACK poison", "PUBACK 0x97 of nothing: 100", "SUBSCRIBE "+shared)
	r.Next(t).End(true)
	b.hears(t, "PUBACK of nothing: 101", "PUBACK 0x97 of nothing: 102")

	// Of a source that is paused at a message of QoS 0 the broker hears at once.
	b.loosely("loose")
	loose := r.Next(t)
	loose.Pause(true)
	b.hears(t, "UNSUBSCRIBE "+shared)
	p.later(sent(103, 1, large))
	b.hears(t, "PUBACK 0x97 of nothing: 103")
	loose.Pause(false)
	b.hears(t, "SUBSCRIBE "+shared)
	loose.End(true)
}

// A source that closes has nothing to wait for with a large message, and neither has
// one whose connection ends.
func TestALargeMessageAtTheEnd(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("x", 70<<10)
	b := newBroker()
	r := ingresstest.Read(t, strict(play(t, b), b, 3))
	r.Connected(t)
	b.hears(t, "SUBSCRIBE "+shared)
	b.send("1", large, "2")
	items := sorted(t, r, 2)
	closed := r.Closing(t.Context())
	b.hears(t, "UNSUBSCRIBE "+shared)
	items[1].End(false)
	items[0].End(true)
	b.hears(t, "PUBACK 1", "PUBACK 0x97 "+large[:20], "PINGREQ", "DISCONNECT 0x00")
	wiretest.Soon(t, closed, "an end of Close")

	b = newBroker()
	s := play(t, b)
	r = ingresstest.Read(t, strict(s, b, 3))
	r.Connected(t)
	b.send("1", large, "2")
	items = sorted(t, r, 2)
	_ = wiretest.Soon(t, b.peers, "a connection").conn.Close()
	_ = r.Away(t)
	for _, i := range items {
		r.Pass(t, "through with its messages", i.Stopped)
		i.End(true)
	}
	wiretest.Due(t, s.Clock, 250*time.Millisecond)
	r.Connected(t)
}

// A broker that sends more messages than the Node said that it takes breaks the
// protocol, and hears so.
func TestABrokerThatBreaksTheReceiveMaximum(t *testing.T) {
	t.Parallel()
	for name, last := range map[string]string{"a small message": "3", "a large message": strings.Repeat("x", 70<<10)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBroker()
			r := ingresstest.Read(t, strict(play(t, b), b, 2))
			r.Connected(t)
			p := wiretest.Soon(t, b.peers, "a connection")
			b.hears(t, "SUBSCRIBE "+shared)
			for i, value := range []string{"1", "2", last} {
				p.later(sent(uint16(i+1), 1, value))
			}
			if got := r.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), "more than 2 messages without a PUBACK") {
				t.Errorf("state = %v, want that the broker sent too many messages", got)
			}
			b.hears(t, "DISCONNECT 0x93")
			for _, i := range r.Some(t, 2) {
				if !i.Stopped() {
					t.Errorf("the consumer does not want %q back, whose connection has ended", i.Value)
				}
				i.End(false)
			}
		})
	}
}

// A source that pauses ends its subscription and keeps the connection, on which the
// message waits. What comes until the broker has answered goes on, and what comes
// later waits until the source goes on.
func TestAPauseWithOthersAtWork(t *testing.T) {
	t.Parallel()
	b := newBroker()
	id := make(chan uint16, 1)
	b.unsuback = func(in *packets.Unsubscribe, _ *packets.Unsuback) bool {
		id <- in.PacketID
		return false
	}
	with := bench(play(t, b), b, "a:1")
	with.Subscription.MaxInFlight = 5
	r := ingresstest.Read(t, with)
	r.Connected(t)
	p := wiretest.Soon(t, b.peers, "a connection")
	b.hears(t, "SUBSCRIBE "+shared)
	b.send("beside", "poison", "after poison")
	items := sorted(t, r, 3)
	later, beside, poison := items[0], items[1], items[2]
	poison.Pause(true)
	b.hears(t, "UNSUBSCRIBE "+shared)
	p.later(sent(1000, 1, "on its way"))
	late := r.Next(t)
	p.later(&packets.Unsuback{PacketID: <-id, Reasons: []byte{0}, Properties: &packets.Properties{}})
	p.later(sent(1001, 1, "too late"))
	p.later(sent(0, 0, "too late as well"))
	r.None(t, "while the source is paused")

	beside.End(true)
	b.hears(t, "PUBACK beside")
	later.End(true)
	late.End(true)
	b.quiet(t, "while it is paused at an older message")
	if poison.Stopped() {
		t.Error("the consumer wants the message back that it is paused at")
	}
	poison.Pause(false)
	b.hears(t, "SUBSCRIBE "+shared)
	waited := r.Some(t, 2)
	if got := ingresstest.Values(waited); !slices.Equal(got, []string{"too late", "too late as well"}) {
		t.Errorf("Work gets %q once the source goes on, want what came meanwhile", got)
	}
	poison.End(true)
	b.hears(t, "PUBACK poison", "PUBACK after poison", "PUBACK of nothing: 1000")
	for _, i := range waited {
		i.End(true)
	}
	b.hears(t, "PUBACK of nothing: 1001")
	b.send("next")
	r.Next(t).End(true)
	b.hears(t, "PUBACK next")
	if all := r.States(); len(all) != 1 {
		t.Errorf("the consumer told %v, want nothing of a pause", all)
	}
}

// The broker is asked one thing at a time: a source that pauses while it subscribes
// ends its subscription once it has one, and one that goes on meanwhile begins it
// again once it has none.
func TestAPauseWhileTheBrokerAnswers(t *testing.T) {
	t.Parallel()
	b := newBroker()
	asked := make(chan packets.Packet, 4)
	b.suback = func(_ *packets.Subscribe, out *packets.Suback) bool { asked <- out; return false }
	b.unsuback = func(_ *packets.Unsubscribe, out *packets.Unsuback) bool { asked <- out; return false }
	r := ingresstest.Read(t, bench(play(t, b), b, "a:1"))
	p := wiretest.Soon(t, b.peers, "a connection")
	b.hears(t, "SUBSCRIBE "+shared)
	// A broker may send messages before its SUBACK.
	p.later(sent(7, 1, "early"))
	i := r.Next(t)
	i.Pause(true)
	b.quiet(t, "before the broker has answered the SUBSCRIBE")
	p.later(<-asked)
	b.hears(t, "UNSUBSCRIBE "+shared)
	i.Pause(false)
	b.quiet(t, "before the broker has answered the UNSUBSCRIBE")
	p.later(<-asked)
	b.hears(t, "SUBSCRIBE "+shared)
	p.later(<-asked)
	i.End(true)
	b.hears(t, "PUBACK of nothing: 7")
	if all := r.States(); len(all) != 1 || !all[0].Connected {
		t.Errorf("the consumer told %v, want that it is connected", all)
	}
}

// A message of QoS 0 is at the Node alone, so a source can be paused at it over the
// end of its connection. It counts as connected again once it is signed in, and
// subscribes when it goes on.
func TestAPauseOutlivesAConnection(t *testing.T) {
	t.Parallel()
	r, b, p, s := reads(t, 2)
	b.loosely("loose")
	i := r.Next(t)
	i.Pause(true)
	b.hears(t, "UNSUBSCRIBE "+shared)
	_ = p.conn.Close()
	_ = r.Away(t)
	wiretest.Due(t, s.Clock, 250*time.Millisecond)
	wiretest.Soon(t, b.peers, "another connection")
	r.State(t, "connected", func(st messaging.State) bool { return st.Connected })
	b.quiet(t, "while it is paused")
	if i.Stopped() {
		t.Error("the consumer wants a message back that no broker gives to another Node")
	}
	i.Pause(false)
	b.hears(t, "SUBSCRIBE "+shared)
	i.End(true)
	b.send("next")
	r.Next(t).End(true)
	b.hears(t, "PUBACK next")
}

// A message of QoS 1 belongs to its connection. When that ends the broker may give
// it to another Node, so Work gets Stop, and nobody hears any more that it is done.
// Until Work has returned it, it keeps its place.
func TestAMessageWhoseConnectionEnds(t *testing.T) {
	t.Parallel()
	r, b, p, s := reads(t, 2)
	b.loosely("loose")
	loose := r.Next(t)
	b.send("1")
	first := r.Next(t)
	_ = p.conn.Close()
	_ = r.Away(t)
	r.Pass(t, "through with the message", first.Stopped)
	if loose.Stopped() {
		t.Error("the consumer wants a message back that no broker gives to another Node")
	}
	wiretest.Due(t, s.Clock, 250*time.Millisecond)
	r.Connected(t)
	b.hears(t, "SUBSCRIBE "+shared)
	b.send("2", "3")
	r.None(t, "while Work has the messages of before")
	first.End(true)
	second := r.Next(t)
	b.quiet(t, "about a message of another connection")
	loose.End(true)
	third := r.Next(t)
	second.End(true)
	third.End(true)
	b.hears(t, "PUBACK 2", "PUBACK 3")
}

// A message that Work does not finish though nobody wants it back never gets a
// PUBACK. The connection ends, so that the broker can give it to another Node, and
// with it the other messages.
func TestAMessageThatIsNotDone(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fails func(r *ingresstest.Reader, i *ingresstest.Item)
		qos   byte
		want  string
	}{
		"given back":             {func(_ *ingresstest.Reader, i *ingresstest.Item) { i.End(false) }, 1, "gave a message back"},
		"a fault in Work":        {nil, 1, "a fault in Work"},
		"a fault in Work, QoS 0": {nil, 0, "a fault in Work"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newBroker()
			s := play(t, b)
			with := bench(s, b, "a:1")
			with.Subscription.MaxInFlight = 2
			var faulty atomic.Bool
			with.Open = func(sub ingress.Subscription) (ingress.Consumer, error) {
				work := sub.Work
				sub.Work = failing(work, &faulty)
				return OpenConsumer(sub)
			}
			r := ingresstest.Read(t, with)
			r.Connected(t)
			b.hears(t, "SUBSCRIBE "+shared)
			b.send("beside")
			beside := r.Next(t)
			if tc.fails == nil {
				faulty.Store(true)
				b.publish(&ingress.Message{Topic: created, Value: []byte("bad")}, tc.qos)
			} else {
				b.send("bad")
				tc.fails(r, r.Next(t))
			}
			if got := r.Away(t); got.Kind != resilience.KindReset || !strings.Contains(got.Error(), tc.want) {
				t.Errorf("state = %v, want %q", got, tc.want)
			}
			b.hears(t, "DISCONNECT 0x00")
			r.Pass(t, "through with the other message", beside.Stopped)
			beside.End(false)
			faulty.Store(false)
			wiretest.Due(t, s.Clock, 250*time.Millisecond)
			r.Connected(t)
			b.hears(t, "SUBSCRIBE "+shared)
			b.send("next")
			r.Next(t).End(true)
			b.hears(t, "PUBACK next")
		})
	}
}

// failing returns work with a fault in it while faulty.
func failing(work ingress.Work, faulty *atomic.Bool) ingress.Work {
	return func(ctx context.Context, d *ingress.Delivery) bool {
		if faulty.Load() {
			panic("a fault in Work")
		}
		return work(ctx, d)
	}
}

// What a session has not confirmed goes to another client of the group where the
// broker does as the protocol wants.
func TestAnotherNodeGetsWhatThisOneLoses(t *testing.T) {
	t.Parallel()
	b := newBroker()
	s := play(t, b)
	first := ingresstest.Read(t, bench(s, b, "a:1"))
	first.Connected(t)
	p := wiretest.Soon(t, b.peers, "a connection")
	b.send("1")
	i := first.Next(t)
	second := ingresstest.Read(t, bench(s, b, "a:1"))
	second.State(t, "connected", func(st messaging.State) bool { return st.Connected })
	wiretest.Soon(t, b.subscribes, "a SUBSCRIBE")
	wiretest.Soon(t, b.subscribes, "a second SUBSCRIBE")
	s.Play("a:1", nil)
	_ = p.conn.Close()
	again := second.Next(t)
	if string(again.Value) != "1" {
		t.Errorf("the other Node gets %q, want the message of the first one", again.Value)
	}
	first.Pass(t, "through with the message", i.Stopped)
	i.End(true)
	again.End(true)
	second.Pass(t, "done", func() bool { return b.unconfirmed() == 0 })
}

// The size of the largest message that a Node takes follows its limits.
func TestTheLargestMessage(t *testing.T) {
	t.Parallel()
	const mib = 1 << 20
	for _, tc := range []struct {
		value, headers int64
		want           int
	}{
		{0, 0, 64 << 10},
		{-1, -1, 64 << 10},
		{10 * mib, 1 * mib, 11*mib + 64<<10},
		{1 << 40, 1 << 40, 5 + 1<<28 - 1},
		{1<<63 - 1, 1<<63 - 1, 5 + 1<<28 - 1},
	} {
		if got := largest(&ingress.Subscription{MaxValueBytes: tc.value, MaxHeaderBytes: tc.headers}); got != tc.want {
			t.Errorf("largest(%d, %d) = %d, want %d", tc.value, tc.headers, got, tc.want)
		}
	}
}

// What no broker could take is an error of the configuration.
func TestOpenConsumerRefusesWhatNoBrokerCouldTake(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		change func(s *ingress.Subscription)
		// want is in the error; empty for none.
		want string
	}{
		{"as it is", func(*ingress.Subscription) {}, ""},
		{"no address", func(s *ingress.Subscription) { s.Addresses = nil }, "no address"},
		{"no topic", func(s *ingress.Subscription) { s.Topics = nil }, "no topic"},
		{"no message at a time", func(s *ingress.Subscription) { s.MaxInFlight = 0 }, "maxInFlight is 0"},
		{"more messages than MQTT can count", func(s *ingress.Subscription) { s.MaxInFlight = 1 << 20 }, ""},
		{"a long password", func(s *ingress.Subscription) { s.SignIn.Basic = wiretest.Basic("u", strings.Repeat("p", 65536)) }, "the password"},
		{"no group", func(s *ingress.Subscription) { s.Group = "" }, "it is empty"},
		{"a group with a slash", func(s *ingress.Subscription) { s.Group = "a/b" }, `"a/b"`},
		{"a group with a wildcard", func(s *ingress.Subscription) { s.Group = "a+" }, `"a+"`},
		{"a group with a line break", func(s *ingress.Subscription) { s.Group = "a\n" }, `"a\n"`},
		{"an empty topic", func(s *ingress.Subscription) { s.Topics = []string{""} }, `""`},
		{"all topics", func(s *ingress.Subscription) { s.Topics = []string{"#"} }, ""},
		{"wildcards", func(s *ingress.Subscription) { s.Topics = []string{"+/a/+/#", "/", "a//b"} }, ""},
		{"a # before the end", func(s *ingress.Subscription) { s.Topics = []string{"a/#/b"} }, "wildcard in the wrong place"},
		{"a + within a level", func(s *ingress.Subscription) { s.Topics = []string{"a/b+"} }, "wildcard in the wrong place"},
		{"a topic that is no UTF-8", func(s *ingress.Subscription) { s.Topics = []string{"a\xff"} }, "UTF-8"},
		{"a topic of a shared subscription", func(s *ingress.Subscription) { s.Topics = []string{"$share/other/a"} }, "already"},
		{"the longest topic", func(s *ingress.Subscription) { s.Topics = []string{strings.Repeat("t", 65535-len("$share/orders/"))} }, ""},
		{"a longer topic", func(s *ingress.Subscription) { s.Topics = []string{strings.Repeat("t", 65536-len("$share/orders/"))} }, "65535 bytes"},
		{"more topics than MQTT can count", func(s *ingress.Subscription) {
			for n := range 65536 {
				s.Topics = append(s.Topics, fmt.Sprint(n))
			}
		}, "65537 topics"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := wiretest.NewStage(t)
			sub := bench(s, newBroker(), "a:1").Subscription
			sub.Work = func(context.Context, *ingress.Delivery) bool { return true }
			tc.change(&sub)
			c, err := OpenConsumer(sub)
			if err == nil {
				closed := make(chan struct{})
				go func() { defer close(closed); c.Close(wiretest.Canceled()) }()
				wiretest.Soon(t, closed, "an end of Close")
			}
			if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("OpenConsumer = %v, want %q", err, tc.want)
			}
		})
	}
}
