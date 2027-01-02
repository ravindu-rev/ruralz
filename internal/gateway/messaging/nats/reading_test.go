// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// orders is a server with the stream ORDERS, which has the subjects orders.>, and
// the way of the Node to it.
type orders struct {
	*server.Server
	t     *testing.T
	nc    *nats.Conn
	js    jetstream.JetStream
	clk   *clocktest.Fake
	door  *door
	guard *guard
}

func newOrders(t *testing.T) *orders {
	t.Helper()
	return ordersOf(t, &server.Options{})
}

// ordersOf is newOrders with the options of the server. One that has users lets
// the client that signs in with option do everything.
func ordersOf(t *testing.T, with *server.Options, option ...nats.Option) *orders {
	t.Helper()
	with.JetStream, with.JetStreamMaxMemory, with.JetStreamMaxStore = true, 64<<20, 64<<20
	g := &guard{}
	if len(with.Users) == 0 {
		with.CustomClientAuthentication = g
	}
	s := run(t, with)
	nc, err := nats.Connect("", append(option, nats.InProcessServer(s))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	o := &orders{Server: s, t: t, nc: nc, js: js, clk: clocktest.New(wiretest.Epoch()), door: doorTo(s), guard: g}
	o.hide(false)
	return o
}

// hide takes the stream away or creates it.
func (o *orders) hide(hidden bool) {
	o.t.Helper()
	if !hidden {
		stream(o.t, o.js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}})
		return
	}
	if err := o.js.DeleteStream(o.t.Context(), "ORDERS"); err != nil {
		o.t.Fatal(err)
	}
}

// publish stores a message in the stream.
func (o *orders) publish(m *ingress.Message) {
	o.t.Helper()
	out := nats.NewMsg(m.Topic)
	out.Data = m.Value
	for _, h := range m.Headers {
		out.Header[h.Name] = append(out.Header[h.Name], h.Value)
	}
	if _, err := o.js.PublishMsg(o.t.Context(), out); err != nil {
		o.t.Fatal(err)
	}
}

// info returns what the server says of the durable consumer, and nil when there
// is none.
func (o *orders) info() *jetstream.ConsumerInfo {
	o.t.Helper()
	c, err := o.js.Consumer(o.t.Context(), "ORDERS", "billing")
	switch {
	case errors.Is(err, jetstream.ErrConsumerNotFound), errors.Is(err, jetstream.ErrStreamNotFound):
		return nil
	case err != nil:
		o.t.Fatal(err)
	}
	return c.CachedInfo()
}

// unconfirmed returns how many messages the durable consumer has not heard of.
func (o *orders) unconfirmed() int {
	i := o.info()
	if i == nil {
		return -1
	}
	return int(i.NumPending) + i.NumAckPending //nolint:gosec // G115: a few messages.
}

// bench returns the consumer of the Node, which reads the whole stream.
func (o *orders) bench() *ingresstest.Bench {
	return &ingresstest.Bench{
		Kind:         ingresstest.JetStream,
		Open:         OpenConsumer,
		Subscription: subscription(o.clk, o.door, addressOf(o.Server)),
		Clock:        o.clk,
		Topic:        "orders.created",
		Publish:      func(_ int, m *ingress.Message) { o.publish(m) },
		Unconfirmed:  o.unconfirmed,
		Stop:         func() { o.door.set(true) },
		Start:        func() { o.door.set(false) },
		RefuseSignIn: o.guard.refuse.Store,
		Hide:         o.hide,
		Hidden:       messaging.ReasonUnknownStream,
	}
}

// subscription returns what reads the whole stream ORDERS from its first message
// for the group billing, over d from address.
func subscription(clk *clocktest.Fake, d *door, address ...string) ingress.Subscription {
	c := producer(d, clk, address...).Connection
	return ingress.Subscription{
		Connection: c, Topics: []string{"orders.>"}, Group: "billing", Stream: "ORDERS",
		Start: v1alpha1.EventStartEarliest, MaxInFlight: 1, MaxValueBytes: 1 << 20, MaxHeaderBytes: 64 << 10,
	}
}

// A consumer of NATS keeps the rules of every consumer.
func TestConsumer(t *testing.T) {
	ingresstest.Run(t, func(t *testing.T) *ingresstest.Bench { return newOrders(t).bench() })
}

// A durable consumer that is deleted while the source reads is created anew by
// start: from the earliest message everything comes again, and from the latest
// one what nobody had read is not read.
func TestAConsumerThatIsDeleted(t *testing.T) {
	for name, tc := range map[string]struct {
		start v1alpha1.EventStart
		want  []string
	}{
		"from the earliest message": {v1alpha1.EventStartEarliest, []string{"1", "2", "3", "4"}},
		"from the latest message":   {v1alpha1.EventStartLatest, []string{"4"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				o := newOrders(t)
				b := o.bench()
				b.Subscription.Start, b.Subscription.MaxInFlight = tc.start, 2
				r := ingresstest.Read(t, b)
				r.Connected(t)
				o.send("1")
				r.Next(t).End(true)
				r.Pass(t, "done with the first message", func() bool { return o.unconfirmed() == 0 })
				o.send("2", "3")
				items := r.Some(t, 2)
				born := o.info().Created
				o.delete()
				r.Pass(t, "through with what the consumer gave it", func() bool { return items[0].Stopped() && items[1].Stopped() })
				r.Pass(t, "at a new consumer", func() bool { i := o.info(); return i != nil && !i.Created.Equal(born) })
				for _, i := range items {
					i.End(true) // Nobody is there any more who could hear of it.
				}
				o.send("4")
				var got []string
				for range tc.want {
					i := r.Next(t)
					got = append(got, string(i.Value))
					i.End(true)
				}
				slices.Sort(got)
				if !slices.Equal(got, tc.want) {
					t.Errorf("Work gets %v, want %v", got, tc.want)
				}
				r.Pass(t, "done", func() bool { return o.unconfirmed() == 0 })
				if all := r.States(); len(all) != 1 {
					t.Errorf("the source told %v, want that it is connected all the time", all)
				}
			})
		})
	}
}

// Messages over all bounds of the Node come whole, between others, and so do two
// headers with one name.
func TestLargeMessagesOfAServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := ordersOf(t, &server.Options{MaxPayload: 6 << 20})
		b := o.bench()
		b.Subscription.MaxInFlight, b.Subscription.MaxValueBytes, b.Subscription.MaxHeaderBytes = 3, 1<<10, 1<<10
		r := ingresstest.Read(t, b)
		r.Connected(t)
		sizes := []int{1, 20 << 10, 5 << 20, 0, 70 << 10, 2 << 20, 3}
		headers := []messaging.Header{{Name: "x-a", Value: "1"}, {Name: "x-a", Value: "2"}, {Name: "x-b", Value: ""}}
		for i, n := range sizes {
			o.publish(&ingress.Message{Topic: fmt.Sprintf("orders.%d", i), Value: bytes.Repeat([]byte{byte(i)}, n), Headers: headers})
		}
		left := map[string]int{}
		for i := range sizes {
			left[fmt.Sprintf("orders.%d", i)] = i
		}
		for range sizes {
			m := r.Next(t)
			i, ok := left[m.Topic]
			delete(left, m.Topic)
			want := bytes.Repeat([]byte{byte(i)}, sizes[i]) //nolint:gosec // G115: a handful.
			if !ok || !bytes.Equal(m.Value, want) || !slices.Equal(m.Headers, headers) {
				t.Errorf("Work gets %d bytes of %s with %v, want %d bytes with %v", len(m.Value), m.Topic, m.Headers, sizes[i], headers)
			}
			m.End(true)
		}
		r.Pass(t, "done", func() bool { return o.unconfirmed() == 0 })
	})
}

// A message whose headers the library cannot read comes without them, and the
// messages after it come as they are.
func TestHeadersThatNobodyCanRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOrders(t)
		r := ingresstest.Read(t, o.bench())
		r.Connected(t)
		w := listenAt(t, o.Server, "none", nil)
		for _, tc := range []struct {
			name, head string
			want       []messaging.Header
		}{
			{"a line without a colon", "NATS/1.0\r\nx-a: 1\r\nx-b\r\n\r\n", nil},
			{"another protocol", "MQTT/5.0\r\nx-a: 1\r\n\r\n", nil},
			{"no end", "NATS/1.0\r\nx-a: 1\r\n", nil},
			{"all that there can be", "NATS/1.0\r\nx-a: 1\r\n\r\n", []messaging.Header{{Name: "x-a", Value: "1"}}},
		} {
			w.send(t, fmt.Sprintf("HPUB orders.created %d %d\r\n%s%s\r\n", len(tc.head), len(tc.head)+len(tc.name), tc.head, tc.name))
			i := r.Next(t)
			if string(i.Value) != tc.name || !slices.Equal(i.Headers, tc.want) {
				t.Errorf("Work gets %q with %v, want %q with %v", i.Value, i.Headers, tc.name, tc.want)
			}
			i.End(true)
		}
		r.Pass(t, "done", func() bool { return o.unconfirmed() == 0 })
	})
}

// What the user of a Node has to be allowed is no more than this, and the source
// names what is missing.
func TestPermissionsToConsume(t *testing.T) {
	const (
		info   = "$JS.API.CONSUMER.INFO.ORDERS.billing"
		next   = "$JS.API.CONSUMER.MSG.NEXT.ORDERS.billing"
		ack    = "$JS.ACK.ORDERS.billing.>"
		create = "$JS.API.CONSUMER.CREATE.ORDERS.billing"
	)
	one, two := []string{"orders.>"}, []string{"orders.created", "orders.paid"}
	for name, tc := range map[string]struct {
		publish []string
		deaf    bool
		// there says that the durable consumer exists, and topics are its subjects.
		there  bool
		topics []string
		want   messaging.Reason
		names  string
	}{
		"to read":                               {publish: []string{info, next, ack}, there: true, topics: one},
		"to create a consumer with one subject": {publish: []string{info, next, ack, create + ".orders.>"}, topics: one},
		"to create a consumer with several":     {publish: []string{info, next, ack, create}, topics: two},
		"but not to ask about the consumer": {
			publish: []string{next, ack}, there: true, topics: one, want: messaging.ReasonNotReadable, names: info,
		},
		"but not to ask for messages": {
			publish: []string{info, ack}, there: true, topics: one, want: messaging.ReasonNotReadable, names: next,
		},
		"but not to confirm": {
			publish: []string{info, next}, there: true, topics: one, want: messaging.ReasonNotReadable, names: "$JS.ACK.ORDERS.billing.",
		},
		"but not to create a consumer with one subject": {
			publish: []string{info, next, ack, create}, topics: one, want: messaging.ReasonNotReadable, names: create + ".orders.>",
		},
		"but not to create a consumer with several": {
			publish: []string{info, next, ack, create + ".>"}, topics: two, want: messaging.ReasonNotReadable, names: create,
		},
		"but not to hear what the server answers": {
			publish: []string{info, next, ack}, deaf: true, there: true, topics: one, want: messaging.ReasonSignIn, names: inboxes,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				allowed := &server.SubjectPermission{Allow: []string{inboxes + ">"}}
				if tc.deaf {
					allowed = &server.SubjectPermission{Deny: []string{">"}}
				}
				o := ordersOf(t, &server.Options{Users: []*server.User{
					{Username: "admin", Password: "a"},
					{Username: "node", Password: "n", Permissions: &server.Permissions{Publish: &server.SubjectPermission{Allow: tc.publish}, Subscribe: allowed}},
				}}, nats.UserInfo("admin", "a"))
				if tc.there {
					o.create(`{"filter_subject":"orders.>","ack_policy":"explicit","ack_wait":30000000000,"max_deliver":-1}`)
				}
				b := o.bench()
				b.Subscription.Topics, b.Subscription.SignIn.Basic = tc.topics, wiretest.Basic("node", "n")
				r := ingresstest.Read(t, b)
				if tc.want != messaging.ReasonNone {
					if why := r.Away(t); !wiretest.Refused(why, tc.want) || !strings.Contains(why.Error(), tc.names) {
						t.Errorf("state = %v, want %v that names %s", why, tc.want, tc.names)
					}
					return
				}
				r.Connected(t)
				o.send("1", "2")
				for range 2 {
					r.Next(t).End(true)
				}
				r.Pass(t, "done", func() bool { return o.unconfirmed() == 0 })
				wiretest.Soon(t, r.Closing(t.Context()), "the end of Close")
				if all := r.States(); len(all) != 1 {
					t.Errorf("the source told %v, want that it has all that it needs", all)
				}
			})
		})
	}
}
