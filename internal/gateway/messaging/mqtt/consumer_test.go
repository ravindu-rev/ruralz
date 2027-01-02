// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package mqtt

import (
	"bytes"
	"context"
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
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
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

// rests lets the time go on until the consumer of with has sent n pings, and nothing
// else. Then the clock stands still.
func (b *broker) rests(t *testing.T, r *ingresstest.Reader, with *ingresstest.Bench, n int) {
	t.Helper()
	with.Still = false
	r.Pass(t, "pinging", func() bool {
		for {
			select {
			case got := <-b.said:
				if got != "PINGREQ" {
					t.Fatalf("the consumer sends %q while it has nothing to say", got)
				}
				n--
			default:
				return n <= 0
			}
		}
	})
	with.Still = true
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

// streamed is a message of which nobody holds all.
type streamed struct{ io.Reader }

// WriteTo implements io.WriterTo.
func (s streamed) WriteTo(w io.Writer) (int64, error) { return io.Copy(w, s.Reader) }

// slowly is a message whose second half the broker sends once the test has closed rest.
// begun is closed when the client reads the first half, which it does in the turn of the
// message alone.
type slowly struct {
	from        io.Reader
	half        int64
	begun, rest chan struct{}
	over        <-chan struct{}
}

// slow returns the message from, which has size bytes, as one that comes slowly.
func slow(t *testing.T, from io.Reader, size int) *slowly {
	return &slowly{from: from, half: int64(size / 2), begun: make(chan struct{}), rest: make(chan struct{}), over: t.Context().Done()}
}

// WriteTo implements io.WriterTo.
func (s *slowly) WriteTo(w io.Writer) (int64, error) {
	_, _ = io.CopyN(w, s.from, s.half)
	_, _ = io.CopyN(w, s.from, 1) // The client has the first half once it reads on.
	close(s.begun)
	select {
	case <-s.rest:
	case <-s.over:
	}
	return io.Copy(w, s.from)
}

// A consumer of MQTT keeps the rules of every consumer, whatever its broker does with
// the messages of one that is gone.
func TestConsumer(t *testing.T) {
	t.Parallel()
	for name, loses := range map[string]bool{"a broker that gives them to others": false, "a broker that loses them": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ingresstest.Run(t, func(t *testing.T) *ingresstest.Bench {
				b := newBroker()
				b.loses = loses
				with := bench(play(t, b), b, "a:1")
				with.Loses = loses
				// The tests let the clock go on while the client connects.
				with.Still, with.Subscription.ConnectTimeout = false, time.Hour
				return with
			})
		})
	}
}

// The CONNECT says how many messages the Node takes at a time, but not how large they
// may be. Each topic has a SUBSCRIBE of its own, since some brokers take few of them in
// one.
func TestWhatAConsumerAsksFor(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// A message has all that its publisher gave it, whatever its QoS, and nothing that
// MQTT does not have.
func TestAMessageArrivesWhole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// Some brokers pass on what no publisher may send. Such a message comes to Work as it is,
// and the connection stays, or whoever sends one could end it again and again.
func TestAMessageThatNobodyMaySend(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, p, _ := reads(t, 1)
		for name, properties := range oddities() {
			p.write(packetWith(properties, name)...)
			i := r.Next(t)
			if string(i.Value) != name || i.Topic != "a" {
				t.Errorf("Work gets %q of %q, want %q", i.Value, i.Topic, name)
			}
			i.End(true)
			b.hears(t, "PUBACK of nothing: 7")
		}
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want that it stays connected", all)
		}
	})
}

// A PUBACK goes out once Work is done, but not before those of the messages that
// came earlier, as the protocol has it. A message that waits so keeps its place at
// the broker.
func TestTheOrderOfPUBACKs(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// A message of QoS 0 takes a place in Work like any other, and the Receive Maximum
// does not count it. One of QoS 1 that finds none waits.
func TestMessagesOfBothQoSShareWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// Nothing bounds how many messages of QoS 0 a broker sends. The Node reads the next
// one only once Work has room for it, so a burst waits at the broker. The pings go on,
// which keep the connection there, though their answers wait behind the burst.
func TestABurstOfQoS0(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
		// The answer to the SUBSCRIBE, and two messages in Work.
		const most = 3
		r.Pass(t, "through with the messages that Work has", func() bool { return p.gone.Load() == most })
		b.rests(t, r, with, 3)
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
		b.quiet(t, "about messages of QoS 0")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want that it stays connected", all)
		}
	})
}

// strict returns a consumer with most messages in Work at a time, of which one is large
// whose packet has more than 66 KiB.
func strict(s *wiretest.Stage, b *broker, most int) *ingresstest.Bench {
	with := bench(s, b, "a:1")
	with.Subscription.MaxInFlight, with.Subscription.MaxValueBytes, with.Subscription.MaxHeaderBytes = most, 1<<10, 1<<10
	return with
}

// Work has one message at a time that is larger than a request may be. The next one
// waits in the connection, and what the broker sent after it.
func TestLargeMessagesComeOneAtATime(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		r := ingresstest.Read(t, strict(play(t, b), b, 4))
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		overhead, _ := sent(1, 1, "").WriteTo(io.Discard)
		fits := strings.Repeat("f", 66<<10-int(overhead)-3) // The length of the packet has two bytes more.
		const begin = "fffffffffffffffffff"
		b.send("1"+fits, "2"+fits, "3x"+fits, "4x"+fits)
		items := sorted(t, r, 3)
		for n, i := range items {
			if want := fmt.Sprint(n + 1); string(i.Value[:1]) != want {
				t.Errorf("Work gets %.20q, want message %s", i.Value, want)
			}
		}
		r.None(t, "beside a message that is larger than a request may be")
		items[0].End(true)
		items[1].End(true)
		b.hears(t, "PUBACK 1"+begin, "PUBACK 2"+begin)
		b.send("5")
		r.None(t, "before the large message is done")
		items[2].End(true)
		b.hears(t, "PUBACK 3x"+begin[1:])
		items = sorted(t, r, 2)
		if string(items[0].Value) != "4x"+fits || string(items[1].Value) != "5" {
			t.Errorf("Work gets %.20q and %.20q, want the second large message and the one after it", items[0].Value, items[1].Value)
		}
		items[0].End(true)
		items[1].End(true)
		b.hears(t, "PUBACK 4x"+begin[1:], "PUBACK 5")
	})
}

// A source can pause at a large message while the next one waits in the connection, and
// behind it the answer to the UNSUBSCRIBE. However long that takes, nobody takes the
// connection for a dead one.
func TestAPauseAtALargeMessage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		with := strict(play(t, b), b, 4)
		r := ingresstest.Read(t, with)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		large := strings.Repeat("x", 70<<10)
		b.send("1"+large, "2"+large, "3")
		poison := r.Next(t)
		poison.Pause(true)
		b.hears(t, "UNSUBSCRIBE "+shared)
		b.rests(t, r, with, 4)
		r.None(t, "while the source is paused")
		if poison.Stopped() {
			t.Error("the consumer wants the message back that it is paused at")
		}
		poison.Pause(false)
		b.quiet(t, "before it has read the answer of the broker")
		poison.End(true)
		b.hears(t, "PUBACK 1"+large[:19], "SUBSCRIBE "+shared)
		for _, i := range sorted(t, r, 2) {
			i.End(true)
		}
		b.hears(t, "PUBACK 2"+large[:19], "PUBACK 3")
		b.send("next")
		r.Next(t).End(true)
		b.hears(t, "PUBACK next")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want nothing of a pause", all)
		}
	})
}

// A large message that Work has keeps its place over the end of its connection, and one
// that never came whole has none.
func TestALargeMessageOfAnotherConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		s := play(t, b)
		r := ingresstest.Read(t, strict(s, b, 4))
		r.Connected(t)
		p := wiretest.Soon(t, b.peers, "a connection")
		large := strings.Repeat("x", 70<<10)
		b.send("1" + large)
		first := r.Next(t)
		_ = p.conn.Close()
		_ = r.Away(t)
		wiretest.Due(t, s.Clock, 250*time.Millisecond)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared, "SUBSCRIBE "+shared)
		b.send("2", "3"+large)
		second := r.Next(t)
		if string(second.Value) != "2" {
			t.Errorf("Work gets %.20q, want the small message", second.Value)
		}
		r.None(t, "beside a large message, of whatever connection")
		if !first.Stopped() {
			t.Error("the consumer does not want the message back whose connection has ended")
		}
		first.End(true)
		r.Next(t).End(true)
		second.End(true)
		b.hears(t, "PUBACK 2", "PUBACK 3"+large[:19])

		p = wiretest.Soon(t, b.peers, "another connection")
		var half bytes.Buffer
		_, _ = sent(100, 1, large).WriteTo(&half)
		p.write(half.Next(half.Len() / 2)...)
		_ = p.conn.Close()
		_ = r.Away(t)
		wiretest.Due(t, s.Clock, 500*time.Millisecond)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		b.send("4" + large)
		r.Next(t).End(true)
		b.hears(t, "PUBACK 4"+large[:19])
	})
}

// A message with more than 64 MiB comes to nobody. The Node reads past it, says so once,
// and tells the broker after the PUBACKs of the messages before it. The source goes on.
func TestAMessageThatNobodyGets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		type drop struct {
			topic string
			size  int64
		}
		dropped := make(chan drop, 8)
		b := newBroker()
		with := strict(play(t, b), b, 2)
		with.Subscription.Dropped = func(topic string, size int64) { dropped <- drop{topic, size} }
		r := ingresstest.Read(t, with)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		empty, _ := sent(1, 1, "").WriteTo(io.Discard)
		value := make([]byte, ingress.MaxMessageBytes+20)
		copy(value, "who reads that, says")
		size := empty + int64(len(value)) + 3 // The length of the packet has three bytes more.

		b.send("1")
		b.publish(&ingress.Message{Topic: created, Value: value}, 1)
		b.send("2")
		first := r.Next(t)
		if got, want := wiretest.Soon(t, dropped, "a dropped message"), (drop{created, size}); got != want {
			t.Errorf("the consumer dropped %+v, want %+v", got, want)
		}
		b.quiet(t, "while Work has the message before")
		r.None(t, "while both places at the broker are taken")
		first.End(true)
		b.hears(t, "PUBACK 1", "PUBACK 0x97 who reads that, says")
		r.Next(t).End(true)
		b.hears(t, "PUBACK 2")

		// One of QoS 0 has no Packet ID, and no PUBACK.
		b.publish(&ingress.Message{Topic: created, Value: value}, 0)
		b.loosely("3")
		i := r.Next(t)
		if string(i.Value) != "3" {
			t.Errorf("Work gets %.20q, want the message after the one that nobody gets", i.Value)
		}
		i.End(true)
		if got, want := wiretest.Soon(t, dropped, "a dropped message"), (drop{created, size - 2}); got != want {
			t.Errorf("the consumer dropped %+v, want %+v", got, want)
		}
		b.quiet(t, "about messages of QoS 0")
		if len(dropped) > 0 {
			t.Errorf("the consumer dropped %+v as well", <-dropped)
		}
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want that it stays connected", all)
		}
	})
}

// A message comes whole whose packet has 64 MiB. With one byte more it does not, and
// then it matters to nobody where Dropped is nil.
func TestTheLargestMessageOfAll(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, _, _ := reads(t, 1)
		empty, _ := sent(1, 1, "").WriteTo(io.Discard)
		value := make([]byte, ingress.MaxMessageBytes)
		copy(value, "as large as it gets.")
		fits := ingress.MaxMessageBytes - int(empty) - 3 // The length of the packet has three bytes more.
		for _, qos := range []byte{1, 0} {
			b.publish(&ingress.Message{Topic: created, Value: value[:fits]}, qos)
			i := r.Next(t)
			if len(i.Value) != fits || !bytes.Equal(i.Value, value[:fits]) {
				t.Errorf("QoS %d: Work gets %d bytes, want all %d", qos, len(i.Value), fits)
			}
			i.End(true)
			b.publish(&ingress.Message{Topic: created, Value: value[:fits+1]}, qos)
			b.send("next")
			if i = r.Next(t); string(i.Value) != "next" {
				t.Errorf("QoS %d: Work gets %d bytes, want the next message", qos, len(i.Value))
			}
			i.End(true)
			fits += 2 // One of QoS 0 has no Packet ID.
		}
		b.hears(t, "PUBACK as large as it gets.", "PUBACK 0x97 as large as it gets.", "PUBACK next", "PUBACK next")
	})
}

// A broker that sends more messages than the Node said that it takes breaks the
// protocol, and hears so.
func TestABrokerThatBreaksTheReceiveMaximum(t *testing.T) {
	t.Parallel()
	for name, last := range map[string]io.WriterTo{
		"a small message":            sent(3, 1, "3"),
		"a large message":            sent(3, 1, strings.Repeat("x", 70<<10)),
		"a message that nobody gets": streamed{oneOf(1, ingress.MaxMessageBytes+1)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				r := ingresstest.Read(t, strict(play(t, b), b, 2))
				r.Connected(t)
				p := wiretest.Soon(t, b.peers, "a connection")
				b.hears(t, "SUBSCRIBE "+shared)
				p.later(sent(1, 1, "1"))
				p.later(sent(2, 1, "2"))
				p.later(last)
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
		})
	}
}

// A source that pauses ends its subscription and keeps the connection, on which the
// message waits. What comes until the broker has answered goes on, and what comes
// later waits until the source goes on.
func TestAPauseWithOthersAtWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// The broker is asked one thing at a time: a source that pauses while it subscribes
// ends its subscription once it has one, and one that goes on meanwhile begins it
// again once it has none.
func TestAPauseWhileTheBrokerAnswers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// A message of QoS 0 is at the Node alone, so a source can be paused at it over the
// end of its connection. It counts as connected again once it is signed in, and
// subscribes when it goes on.
func TestAPauseOutlivesAConnection(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// A message of QoS 1 belongs to its connection. When that ends the broker may give
// it to another Node, so Work gets Stop, and nobody hears any more that it is done.
// Until Work has returned it, it keeps its place.
func TestAMessageWhoseConnectionEnds(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// Work may give a message back at any time. The broker takes it with the end of the
// connection alone, and with it the others that came on that. So the source wants these
// back, confirms what Work has done of them, and goes on with another connection.
func TestAMessageThatIsGivenBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, p, s := reads(t, 6)
		b.send("1", "2", "3")
		b.loosely("loose")
		items := sorted(t, r, 4)
		items[1].End(false)
		b.hears(t, "UNSUBSCRIBE "+shared)
		wiretest.Soon(t, items[0].Stop, "a Stop of the first message")
		wiretest.Soon(t, items[2].Stop, "a Stop of the third message")
		p.later(sent(100, 1, "late"))
		p.later(sent(0, 0, "late as well"))
		r.None(t, "of a connection that ends")
		items[2].End(true)
		b.quiet(t, "while Work has the first message")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v before its connection ended", all)
		}
		items[0].End(true)
		b.hears(t, "PUBACK 1", "PUBACK 3", "PINGREQ", "DISCONNECT 0x00")
		if got := r.Away(t); got.Kind != resilience.KindReset || !errors.Is(got, errGaveBack) {
			t.Errorf("state = %v, want that a message goes back", got)
		}
		loose := items[3]
		if loose.Stopped() {
			t.Error("the consumer wants a message back that no broker gives to another Node")
		}
		wiretest.Due(t, s.Clock, 250*time.Millisecond)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		loose.End(true)
		b.send("next")
		r.Next(t).End(true)
		b.hears(t, "PUBACK next")
	})
}

// A message may have had its turn, and be on its way still, when Work gives another one
// back. Then it goes back as well: Work does not get it, and nothing holds the connection
// but what Work has. One that nobody can get again comes to Work, and one that is larger
// than any message may be is confirmed as such.
func TestAMessageThatComesAfterOneWentBack(t *testing.T) {
	t.Parallel()
	const large = 70 << 10
	for name, tc := range map[string]struct {
		qos  byte
		size uint32
		// loose says that Work gets it, dropped that the consumer says that it read past
		// it, and hears what the broker gets for it.
		loose, dropped bool
		hears          []string
	}{
		"QoS 1":                     {qos: 1, size: 10 << 10},
		"QoS 1, a large one":        {qos: 1, size: large},
		"QoS 0":                     {size: 10 << 10, loose: true},
		"QoS 0, a large one":        {size: large, loose: true},
		"QoS 1, one over all sizes": {qos: 1, size: ingress.MaxMessageBytes + 1, dropped: true, hears: []string{"PUBACK 0x97 of nothing: 7"}},
		"QoS 0, one over all sizes": {size: ingress.MaxMessageBytes + 1, dropped: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				s := play(t, b)
				with := strict(s, b, 3)
				dropped := make(chan string, 8)
				with.Subscription.Dropped = func(topic string, _ int64) { dropped <- topic }
				r := ingresstest.Read(t, with)
				r.Connected(t)
				b.hears(t, "SUBSCRIBE "+shared)
				b.send("1", "2")
				items := sorted(t, r, 2)
				m := slow(t, oneOf(tc.qos, tc.size), int(tc.size))
				wiretest.Soon(t, b.peers, "a connection").later(m)
				wiretest.Soon(t, m.begun, "a turn of the message")

				items[0].End(false)
				b.hears(t, "UNSUBSCRIBE "+shared)
				wiretest.Soon(t, items[1].Stop, "a Stop of the other message")
				close(m.rest)
				var loose *ingresstest.Item
				if tc.loose {
					if loose = r.Next(t); loose.Topic != "a" {
						t.Errorf("Work gets %.20q, want the message that no broker gives to another Node", loose.Value)
					}
				}
				if tc.dropped {
					wiretest.Soon(t, dropped, "a message that the client has read past")
				}
				r.None(t, "after another message went back")
				b.quiet(t, "while Work has a message that came before")
				items[1].End(true)
				b.hears(t, append([]string{"PUBACK 2"}, tc.hears...)...)
				b.hears(t, "PINGREQ", "DISCONNECT 0x00")
				if got := r.Away(t); !errors.Is(got, errGaveBack) {
					t.Errorf("state = %v, want that a message goes back", got)
				}
				if len(dropped) > 0 {
					t.Errorf("the consumer dropped a message of %s", <-dropped)
				}
				if tc.loose {
					if loose.Stopped() {
						t.Error("the consumer wants a message back that no broker gives to another Node")
					}
					loose.End(true)
				}

				// The message has left its place to the next one of its size.
				wiretest.Due(t, s.Clock, 250*time.Millisecond)
				r.Connected(t)
				b.hears(t, "SUBSCRIBE "+shared)
				next := "next" + strings.Repeat("x", large)
				b.send(next)
				r.Next(t).End(true)
				b.hears(t, "PUBACK "+next[:20])
			})
		})
	}
}

// A message that is larger than a request may be, and that ends the connection since it
// breaks the protocol, leaves its place to the next one.
func TestALargeMessageThatBreaksTheProtocol(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("x", 70<<10)
	nowhere, aliased := sent(100, 1, large), sent(100, 1, large)
	nowhere.Topic, aliased.Properties.TopicAlias = "", new(uint16(1))
	for name, tc := range map[string]struct {
		m     *packets.Publish
		hears string
	}{
		"without a topic":     {nowhere, "DISCONNECT 0x82"},
		"without a Packet ID": {sent(0, 1, large), "DISCONNECT 0x82"},
		"with a Topic Alias":  {aliased, "DISCONNECT 0x94"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				s := play(t, b)
				r := ingresstest.Read(t, strict(s, b, 2))
				r.Connected(t)
				wiretest.Soon(t, b.peers, "a connection").later(tc.m)
				b.hears(t, "SUBSCRIBE "+shared, tc.hears)
				_ = r.Away(t)
				wiretest.Due(t, s.Clock, 250*time.Millisecond)
				r.Connected(t)
				b.send("1" + large)
				r.Next(t).End(true)
				b.hears(t, "SUBSCRIBE "+shared, "PUBACK 1"+large[:19])
			})
		})
	}
}

// A source that closes while a message goes back leaves with the same connection.
func TestCloseWhileAMessageGoesBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, _, s := reads(t, 2)
		b.send("1", "2")
		items := sorted(t, r, 2)
		items[0].End(false)
		b.hears(t, "UNSUBSCRIBE "+shared)
		wiretest.Soon(t, items[1].Stop, "a Stop of the other message")
		closed := r.Closing(t.Context())
		items[1].End(true)
		b.hears(t, "PUBACK 2", "PINGREQ", "DISCONNECT 0x00")
		wiretest.Soon(t, closed, "an end of Close")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want nothing of its own end", all)
		}
		if n := len(s.Asked()); n != 1 {
			t.Errorf("the consumer connected %d times", n)
		}
	})
}

// Nobody takes a message of QoS 0 back, so one that Work gives back is lost, and its
// connection has nothing to do with it.
func TestAMessageOfQoS0ThatIsGivenBack(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r, b, _, _ := reads(t, 2)
		b.loosely("loose")
		loose := r.Next(t)
		b.send("1")
		i := r.Next(t)
		loose.End(false)
		b.quiet(t, "about a message of QoS 0")
		if i.Stopped() {
			t.Error("the consumer wants the other message back")
		}
		i.End(true)
		b.hears(t, "PUBACK 1")
		b.send("2")
		r.Next(t).End(true)
		b.hears(t, "PUBACK 2")
		if all := r.States(); len(all) != 1 {
			t.Errorf("the consumer told %v, want that it stays connected", all)
		}
	})
}

// A fault in Work is none of the message, which never gets a PUBACK. The connection ends
// at once, so that the broker can give it to another Node, and with it the other
// messages. The source tells of the fault once, and nobody gets its value, which may be a
// part of the message.
func TestAFaultInWork(t *testing.T) {
	t.Parallel()
	for name, qos := range map[string]byte{"QoS 1": 1, "QoS 0": 0} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				b := newBroker()
				s := play(t, b)
				with := bench(s, b, "a:1")
				with.Subscription.MaxInFlight = 2
				panics := messagingtest.Hear(&with.Subscription.Connection)
				with.Open = func(sub ingress.Subscription) (ingress.Consumer, error) {
					work := sub.Work
					sub.Work = func(ctx context.Context, d *ingress.Delivery) bool {
						if string(d.Value) == goroutinetest.Value {
							goroutinetest.Panic()
						}
						return work(ctx, d)
					}
					return OpenConsumer(sub)
				}
				r := ingresstest.Read(t, with)
				r.Connected(t)
				b.hears(t, "SUBSCRIBE "+shared)
				b.send("beside")
				beside := r.Next(t)
				b.publish(&ingress.Message{Topic: created, Value: []byte(goroutinetest.Value)}, qos)
				away := r.Away(t)
				if away.Kind != resilience.KindReset {
					t.Errorf("state = %v, want a reset", away)
				}
				goroutinetest.CheckError(t, away)
				b.hears(t, "DISCONNECT 0x00")
				r.Pass(t, "through with the other message", beside.Stopped)
				beside.End(false)
				wiretest.Due(t, s.Clock, 250*time.Millisecond)
				r.Connected(t)
				b.hears(t, "SUBSCRIBE "+shared)
				b.send("next")
				r.Next(t).End(true)
				b.hears(t, "PUBACK next")
				panics.Once(t, r.States())
			})
		})
	}
}

// A fault in what reads the connection, at a message, ends that connection alone. The
// source tells of it as of one in Work.
func TestAFaultAsAMessageComes(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newBroker()
		s := play(t, b)
		with := bench(s, b, "a:1")
		panics := messagingtest.Hear(&with.Subscription.Connection)
		messagingtest.Spoil(&with.Subscription.Connection)
		r := ingresstest.Read(t, with)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		b.send(goroutinetest.Value)
		away := r.Away(t)
		if away.Kind != resilience.KindReset {
			t.Errorf("state = %v, want a reset", away)
		}
		goroutinetest.CheckError(t, away)
		wiretest.Due(t, s.Clock, 250*time.Millisecond)
		r.Connected(t)
		b.hears(t, "SUBSCRIBE "+shared)
		b.send("next")
		r.Next(t).End(true)
		b.hears(t, "PUBACK next")
		panics.Once(t, r.States())
	})
}

// What a session has not confirmed goes to another client of the group where the
// broker does as the protocol wants.
func TestAnotherNodeGetsWhatThisOneLoses(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
	})
}

// The size of the largest message that a request takes follows the limits of the Node, up
// to the one of any message.
func TestTheLargestMessageOfARequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const mib = 1 << 20
		for _, tc := range []struct {
			value, headers int64
			want           int
		}{
			{0, 0, 64 << 10},
			{-1, -1, 64 << 10},
			{10 * mib, 1 * mib, 11*mib + 64<<10},
			{63*mib + 448<<10, 512 << 10, 64 * mib},
			{64 * mib, 0, 64 * mib},
			{0, 64 * mib, 64 * mib},
			{1 << 40, 1 << 40, 64 * mib},
			{1<<63 - 1, 1<<63 - 1, 64 * mib},
		} {
			if got := largest(&ingress.Subscription{MaxValueBytes: tc.value, MaxHeaderBytes: tc.headers}); got != tc.want {
				t.Errorf("largest(%d, %d) = %d, want %d", tc.value, tc.headers, got, tc.want)
			}
		}
	})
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
			synctest.Test(t, func(t *testing.T) {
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
		})
	}
}
