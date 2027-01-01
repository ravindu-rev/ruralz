// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package nats

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/nats"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
	"github.com/ravindu-rev/ruralz/internal/testkit/brokerimage"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// storing is the configuration of a server that has streams.
const storing = "jetstream { store_dir: \"/data\" }\n"

// What the user of a Node publishes to for a source that reads orders.> from the
// stream ORDERS with the durable consumer of a name (docs/architecture/07-multi-protocol.md
// "Signing in to brokers"). The Node creates the consumer with the last one, or with
// severally when the source has several subjects.
const (
	asks      = "$JS.API.CONSUMER.INFO.ORDERS.%s"
	pulls     = "$JS.API.CONSUMER.MSG.NEXT.ORDERS.%s"
	confirms  = "$JS.ACK.ORDERS.%s.>"
	severally = "$JS.API.CONSUMER.CREATE.ORDERS.%s"
	creates   = "$JS.API.CONSUMER.CREATE.ORDERS.%s.orders.>"
)

// user returns a user with the password p for the configuration of a server, who
// may publish to the subjects for the durable consumer and subscribe to hears.
func user(name, consumer, hears string, subjects ...string) string {
	quoted := make([]string, len(subjects))
	for i, s := range subjects {
		quoted[i] = fmt.Sprintf("%q", fmt.Sprintf(s, consumer))
	}
	return fmt.Sprintf("{ user: %q, password: \"p\", permissions: { publish: [ %s ], subscribe: %s } }\n", name, strings.Join(quoted, ", "), hears)
}

// source returns a source that reads the stream ORDERS of s from its first message
// with the durable consumer billing.
func (s *server) source(t *testing.T) *ingresstest.Bench {
	t.Helper()
	return sourceOf(s.producer(t).Connection)
}

func sourceOf(way messaging.Connection) *ingresstest.Bench {
	return &ingresstest.Bench{
		Kind: ingresstest.JetStream,
		Open: nats.OpenConsumer,
		Subscription: ingress.Subscription{
			Connection: way, Topics: []string{"orders.>"}, Group: "billing", Stream: "ORDERS",
			Start: v1alpha1.EventStartEarliest, MaxInFlight: 1, MaxValueBytes: 1 << 20, MaxHeaderBytes: 64 << 10,
		},
	}
}

// reads returns a source with most messages in Work at a time, once it takes them.
func reads(t *testing.T, with *ingresstest.Bench, most int) *ingresstest.Reader {
	t.Helper()
	with.Subscription.MaxInFlight = most
	r := ingresstest.Read(t, with)
	r.Connected(t)
	return r
}

// kept reports an error unless the source told nothing but that it takes messages.
func kept(t *testing.T, r *ingresstest.Reader) {
	t.Helper()
	if all := r.States(); len(all) != 1 {
		t.Errorf("the source told %v, want that it stays connected", all)
	}
}

// done ends the messages, and returns their values in order.
func done(items []*ingresstest.Item) []string {
	for _, i := range items {
		i.End(true)
	}
	return ingresstest.Values(items)
}

// refused waits until the source has no use for its server, for the reason want,
// whose text has part.
func refused(t *testing.T, r *ingresstest.Reader, want messaging.Reason, part string) {
	t.Helper()
	if got := r.Away(t); !wiretest.Refused(got, want) || !strings.Contains(got.Error(), part) {
		t.Errorf("state = %v, want %v with %q", got, want, part)
	}
}

// orders is the stream that the sources read.
func orders() jetstream.StreamConfig {
	return jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}}
}

// publish stores a message for each value, as another program does.
func publish(t *testing.T, js jetstream.JetStream, subject string, values ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wiretest.Patience)
	defer cancel()
	for _, v := range values {
		if _, err := js.Publish(ctx, subject, []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
}

// create makes a durable consumer of ORDERS, as its operator does.
func create(t *testing.T, js jetstream.JetStream, c jetstream.ConsumerConfig) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wiretest.Patience)
	defer cancel()
	if _, err := js.CreateConsumer(ctx, "ORDERS", c); err != nil {
		t.Fatal(err)
	}
}

// consumer returns what the server says of a durable consumer of ORDERS.
func consumer(t *testing.T, js jetstream.JetStream, name string) *jetstream.ConsumerInfo {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wiretest.Patience)
	defer cancel()
	return ask(ctx, t, func(ctx context.Context) (*jetstream.ConsumerInfo, error) {
		c, err := js.Consumer(ctx, "ORDERS", name)
		if err != nil {
			return nil, err
		}
		return c.CachedInfo(), nil
	})
}

// finished waits until the durable consumer has heard of every message that it is
// done.
func finished(t *testing.T, r *ingresstest.Reader, js jetstream.JetStream, name string) {
	t.Helper()
	r.Pass(t, "through with all messages", func() bool {
		i := consumer(t, js, name)
		return i.NumPending == 0 && i.NumAckPending == 0
	})
}

// TestConsume: what another program publishes comes to Work as the stream has it,
// and the durable consumer that the Node creates hears once it is done.
func TestConsume(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing, nil)
		js := streams(t, s.admin(t.Context(), t))
		st := stream(t, js, orders())
		r := reads(t, s.source(t), 1)
		has := consumer(t, js, "billing").Config
		has.Metadata = nil // A server says there which version the consumer needs.
		if want := (jetstream.ConsumerConfig{
			Name: "billing", Durable: "billing", FilterSubject: "orders.>", DeliverPolicy: jetstream.DeliverAllPolicy, ReplayPolicy: jetstream.ReplayInstantPolicy,
			AckPolicy: jetstream.AckExplicitPolicy, AckWait: 30 * time.Second, MaxDeliver: -1, MaxAckPending: -1, MaxWaiting: 16 << 10,
		}); !reflect.DeepEqual(has, want) {
			t.Errorf("the consumer is %+v, want %+v", has, want)
		}

		m := natsgo.NewMsg("orders.created")
		m.Data = []byte("{\"n\":1}\r\n\x00")
		m.Header = natsgo.Header{"x-b": {"2", ""}, "x-a": {"é"}, "content-type": {"application/json"}}
		if _, err := js.PublishMsg(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		stored, err := st.GetMsg(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		i := r.Next(t)
		if i.Topic != m.Subject || !bytes.Equal(i.Value, m.Data) || i.Key != nil || i.ContentType != "" || i.Position != "ORDERS/1" || !i.Time.Equal(stored.Time) {
			t.Errorf("Work gets %+v, want %q of %v as ORDERS/1", *i.Message, m.Data, stored.Time)
		}
		if want := []messaging.Header{{Name: "content-type", Value: "application/json"}, {Name: "x-a", Value: "é"}, {Name: "x-b", Value: "2"}, {Name: "x-b", Value: ""}}; !slices.Equal(i.Headers, want) {
			t.Errorf("Work gets the headers %q, want %q", i.Headers, want)
		}
		if got := consumer(t, js, "billing").NumAckPending; got != 1 {
			t.Errorf("%d messages are left to confirm while Work has one", got)
		}
		i.End(true)
		publish(t, js, "orders.empty", "")
		if i = r.Next(t); i.Topic != "orders.empty" || i.Value == nil || len(i.Value) != 0 || len(i.Headers) != 0 || i.Position != "ORDERS/2" {
			t.Errorf("Work gets %+v, want a value of no bytes", *i.Message)
		}
		i.End(true)
		finished(t, r, js, "billing")
		kept(t, r)
	})
}

// TestAConsumerOfTheOperator: a durable consumer that is there already is used as it
// is, with the limits that its operator gave it, or not at all.
func TestAConsumerOfTheOperator(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing, nil)
		js := streams(t, s.admin(t.Context(), t))
		stream(t, js, orders())
		create(t, js, jetstream.ConsumerConfig{
			Durable: "billing", Description: "of the operator", FilterSubject: "orders.>", AckPolicy: jetstream.AckExplicitPolicy, AckWait: time.Hour,
			MaxAckPending: 3, MaxRequestBatch: 2, MaxRequestExpires: 5 * time.Second, MaxRequestMaxBytes: 1 << 20,
		})
		create(t, js, jetstream.ConsumerConfig{Durable: "few", FilterSubject: "orders.>", AckPolicy: jetstream.AckExplicitPolicy, MaxDeliver: 2})
		was := consumer(t, js, "billing").Config

		publish(t, js, "orders.created", "1", "2", "3", "4", "5", "6")
		with := s.source(t)
		with.Subscription.Start = v1alpha1.EventStartLatest // It decides for a consumer that the Node creates.
		r := reads(t, with, 10)
		first := r.Some(t, 3)
		r.None(t, "beyond those that the consumer may have without an acknowledgment")
		if got := append(done(first), done(r.Some(t, 3))...); !slices.Equal(got, []string{"1", "2", "3", "4", "5", "6"}) {
			t.Errorf("Work gets %q, want all messages in their order", got)
		}
		finished(t, r, js, "billing")
		kept(t, r)

		few := s.source(t)
		few.Subscription.Group = "few"
		refused(t, ingresstest.Read(t, few), messaging.ReasonConsumer, "max_deliver 2")
		if is := consumer(t, js, "billing").Config; !reflect.DeepEqual(is, was) {
			t.Errorf("the consumer is %+v, and was %+v", is, was)
		}
	})
}

// TestNodesOfOneGroup: the Nodes with one group share the messages of the stream,
// also those that came before the first of them, and each other group gets all.
func TestNodesOfOneGroup(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing, nil)
		js := streams(t, s.admin(t.Context(), t))
		stream(t, js, orders())
		all := []string{"0", "1", "2", "3", "4", "5", "6", "7"}
		publish(t, js, "orders.created", all...)

		// They begin at once, and all use the durable consumer that one of them creates.
		with := s.source(t)
		with.Subscription.MaxInFlight = 2
		nodes := make([]*ingresstest.Reader, 4)
		for n := range nodes {
			nodes[n] = ingresstest.Read(t, with)
		}
		var items []*ingresstest.Item
		for _, r := range nodes {
			items = append(items, r.Some(t, 2)...)
		}
		if got := done(items); !slices.Equal(got, all) {
			t.Errorf("the Nodes of one group get %q, want each message once", got)
		}

		other, late := s.source(t), s.source(t)
		other.Subscription.Group = "shipping"
		late.Subscription.Group, late.Subscription.Start = "audit", v1alpha1.EventStartLatest
		shipping, audit := reads(t, other, 10), reads(t, late, 10)
		if got := done(shipping.Some(t, 8)); !slices.Equal(got, all) {
			t.Errorf("another group gets %q, want all messages", got)
		}
		audit.None(t, "that came before its consumer")
		publish(t, js, "orders.created", "8")
		for _, r := range []*ingresstest.Reader{shipping, audit} {
			if got := done(r.Some(t, 1)); got[0] != "8" {
				t.Errorf("another group gets %q, want the next message", got)
			}
			kept(t, r)
		}
		for _, r := range nodes {
			r.Connected(t)
			kept(t, r)
		}
	})
}

// TestALeavingNode: what a source that closes is not done with goes to another Node
// at once, and what it did is done.
func TestALeavingNode(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing, nil)
		js := streams(t, s.admin(t.Context(), t))
		stream(t, js, orders())
		// The server waits so long that no message comes again by itself.
		create(t, js, jetstream.ConsumerConfig{Durable: "billing", FilterSubject: "orders.>", AckPolicy: jetstream.AckExplicitPolicy, AckWait: time.Hour})
		publish(t, js, "orders.created", "1", "2", "3", "4")
		one := reads(t, s.source(t), 4)
		items := one.Some(t, 4)
		two := reads(t, s.source(t), 4)
		two.None(t, "that the other Node has")
		closed := one.Closing(t.Context())
		for _, i := range items {
			i.End(string(i.Value) == "1")
		}
		wiretest.Soon(t, closed, "the end of Close")
		if got := done(two.Some(t, 3)); !slices.Equal(got, []string{"2", "3", "4"}) {
			t.Errorf("the other Node gets %q, want what the first one was not done with", got)
		}
		finished(t, two, js, "billing")
		kept(t, one)
		kept(t, two)
	})
}

// TestAMessageThatTakesLong: Work may have a message for longer than the server
// waits for an acknowledgment, since the Node renews it.
func TestAMessageThatTakesLong(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing, nil)
		js := streams(t, s.admin(t.Context(), t))
		stream(t, js, orders())
		create(t, js, jetstream.ConsumerConfig{Durable: "billing", FilterSubject: "orders.>", AckPolicy: jetstream.AckExplicitPolicy, AckWait: 5 * time.Second})
		publish(t, js, "orders.created", "long")
		one := reads(t, s.source(t), 1)
		long := one.Next(t)
		// Another program takes the next message, and dies. Once that one comes again,
		// the first one would have come as well.
		publish(t, js, "orders.created", "forgotten")
		c, err := js.Consumer(t.Context(), "ORDERS", "billing")
		if err != nil {
			t.Fatal(err)
		}
		if m, err := c.Next(jetstream.FetchMaxWait(wiretest.Patience)); err != nil || string(m.Data()) != "forgotten" {
			t.Fatalf("the other program gets %v, %v", m, err)
		}
		two := reads(t, s.source(t), 2)
		if got := done(two.Some(t, 1)); got[0] != "forgotten" {
			t.Errorf("another Node gets %q, want what nobody renews", got)
		}
		two.None(t, "that the first Node has")
		if long.Stopped() {
			t.Error("the source wants a message back that it renews")
		}
		long.End(true)
		finished(t, one, js, "billing")
		kept(t, one)
		kept(t, two)
	})
}

// TestLimitsOfASource: the source keeps to what Work can begin with, and a message
// that is larger than that comes alone.
func TestLimitsOfASource(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing+"max_payload: 6000000\n", nil)
		js := streams(t, s.admin(t.Context(), t))
		stream(t, js, orders())

		t.Run("the number of messages", func(t *testing.T) {
			r := reads(t, s.source(t), 3)
			var all, got []string
			for n := range 30 {
				all = append(all, fmt.Sprintf("%02d", n))
			}
			publish(t, js, "orders.created", all...)
			for range 10 {
				items := r.Some(t, 3)
				r.None(t, "beyond those that the source asked for")
				got = append(got, done(items)...)
			}
			if !slices.Equal(got, all) {
				t.Errorf("Work gets %q, want %q", got, all)
			}
			finished(t, r, js, "billing")
			kept(t, r)
		})

		t.Run("the size of a message", func(t *testing.T) {
			with := s.source(t)
			with.Subscription.Group, with.Subscription.Start = "small", v1alpha1.EventStartLatest
			with.Subscription.MaxValueBytes, with.Subscription.MaxHeaderBytes = 1<<10, 1<<10
			r := reads(t, with, 3)
			sizes := []int{1, 20 << 10, 5 << 20, 2, 70 << 10, 1 << 20, 3}
			for _, n := range sizes {
				publish(t, js, "orders.created", strings.Repeat("x", n))
			}
			var got []int
			for range sizes {
				i := r.Next(t)
				got = append(got, len(i.Value))
				i.End(true)
			}
			slices.Sort(got)
			if want := slices.Sorted(slices.Values(sizes)); !slices.Equal(got, want) {
				t.Errorf("Work gets messages of %d bytes, want %d", got, want)
			}
			finished(t, r, js, "small")
			kept(t, r)
		})

		// A stream takes 65,535 bytes of headers with a message, however large that may be.
		// Of these the Node reads the first ones, in the order of their names.
		t.Run("the headers of a message", func(t *testing.T) {
			with := s.source(t)
			with.Subscription.Group, with.Subscription.Start = "headers", v1alpha1.EventStartLatest
			r := reads(t, with, 1)
			const letters, last = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz", "zz"
			m := natsgo.NewMsg("orders.created")
			size := len("NATS/1.0\r\n") + len(last+": \r\n") + len("\r\n")
			var want []messaging.Header
			for n := range 10_000 {
				name, value := letters[n/200:n/200+1], letters[n%52:n%52+1]
				m.Header.Add(name, value)
				size += len(name + ": " + value + "\r\n")
				if n < ingress.MaxHeaders {
					want = append(want, messaging.Header{Name: name, Value: value})
				}
			}
			m.Header.Set(last, strings.Repeat("x", math.MaxUint16-size))
			if _, err := js.PublishMsg(t.Context(), m); err != nil {
				t.Fatal(err)
			}
			i := r.Next(t)
			if !slices.Equal(i.Headers, want) {
				t.Errorf("Work gets %d headers, want the first %d", len(i.Headers), len(want))
			}
			i.End(true)
			m.Header.Set(last, strings.Repeat("x", math.MaxUint16-size+1))
			var says *jetstream.APIError
			if _, err := js.PublishMsg(t.Context(), m); !errors.As(err, &says) || says.ErrorCode != 10097 {
				t.Errorf("the server says %v of one byte more, want the error 10097", err)
			}
			finished(t, r, js, "headers")
			kept(t, r)
		})
	})
}

// TestTopicsOfASource: one durable consumer has several subjects since NATS 2.10. A
// subject that the stream does not have is refused by the servers before that, and
// brings nothing at the others until the stream has it.
func TestTopicsOfASource(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing, nil)
		js := streams(t, s.admin(t.Context(), t))
		stream(t, js, orders())
		with := func(group string, topics ...string) *ingresstest.Bench {
			b := s.source(t)
			b.Subscription.Group, b.Subscription.Topics = group, topics
			return b
		}
		several, strange := with("several", "orders.paid", "orders.created"), with("strange", "refunds.>")
		if image == brokerimage.OldestNATS {
			refused(t, ingresstest.Read(t, several), messaging.ReasonConsumer, "older than NATS 2.10")
			refused(t, ingresstest.Read(t, strange), messaging.ReasonUnknownTopic, "(10093)")
			return
		}
		r := reads(t, several, 10)
		for _, to := range []string{"orders.created", "orders.canceled", "orders.paid"} {
			publish(t, js, to, to)
		}
		if got := done(r.Some(t, 2)); !slices.Equal(got, []string{"orders.created", "orders.paid"}) {
			t.Errorf("Work gets %q, want the messages of both subjects", got)
		}
		r.None(t, "of another subject")
		finished(t, r, js, "several")
		kept(t, r)

		r = reads(t, strange, 1)
		more := orders()
		more.Subjects = append(more.Subjects, "refunds.>")
		if _, err := js.UpdateStream(t.Context(), more); err != nil {
			t.Fatal(err)
		}
		publish(t, js, "refunds.created", "refund")
		if got := done(r.Some(t, 1)); got[0] != "refund" {
			t.Errorf("Work gets %q once the stream has the subject", got)
		}
		kept(t, r)
	})
}

// TestAWorkQueue: a stream with the retention of a work queue gives up each message
// once Work is done with it. It takes one durable consumer for a subject, which has
// to read from the first message.
func TestAWorkQueue(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, storing, nil)
		js := streams(t, s.admin(t.Context(), t))
		queue := orders()
		queue.Retention = jetstream.WorkQueuePolicy
		st := stream(t, js, queue)
		publish(t, js, "orders.created", "1", "2", "3")

		latest := s.source(t)
		latest.Subscription.Start = v1alpha1.EventStartLatest
		r := ingresstest.Read(t, latest)
		refused(t, r, messaging.ReasonConsumer, "(10101)")
		wiretest.Soon(t, r.Closing(t.Context()), "the end of Close") // It would use the consumer of the others.

		one, two := reads(t, s.source(t), 1), reads(t, s.source(t), 2)
		items := append(one.Some(t, 1), two.Some(t, 2)...)
		if got := ingresstest.Values(items); !slices.Equal(got, []string{"1", "2", "3"}) {
			t.Errorf("the Nodes get %q, want each message once", got)
		}
		left := func(want uint64) {
			t.Helper()
			one.Pass(t, "done with a message that the stream gives up", func() bool { return info(t.Context(), t, st).State.Msgs == want })
		}
		items[0].End(true)
		left(2)
		for _, i := range items[1:] {
			i.End(true)
		}
		left(0)

		other := s.source(t)
		other.Subscription.Group = "shipping"
		refused(t, ingresstest.Read(t, other), messaging.ReasonConsumer, "the JetStream API says")
		kept(t, one)
		kept(t, two)
	})
}

// TestPermissionsOfASource: what docs/architecture/07-multi-protocol.md "Signing in
// to brokers" gives the user of a Node is enough to consume, and all of it is needed.
func TestPermissionsOfASource(t *testing.T) {
	const inbox = `"_INBOX.ruralz.>"`
	// Each user has a durable consumer of its name.
	users := map[string]struct {
		may   []string
		hears string
		// there says that the operator has created the consumer, and several that the
		// source has two subjects.
		there, several bool
		want           messaging.Reason
		names          string
	}{
		"reader":   {may: []string{asks, pulls, confirms}, there: true},
		"creator":  {may: []string{asks, pulls, confirms, creates}},
		"several":  {may: []string{asks, pulls, confirms, severally}, several: true},
		"blind":    {may: []string{pulls, confirms}, there: true, want: messaging.ReasonNotReadable, names: asks},
		"starving": {may: []string{asks, confirms}, there: true, want: messaging.ReasonNotReadable, names: pulls},
		"mute":     {may: []string{asks, pulls}, there: true, want: messaging.ReasonNotReadable, names: "$JS.ACK.ORDERS.%s."},
		"visitor":  {may: []string{asks, pulls, confirms}, want: messaging.ReasonNotReadable, names: creates},
		"deaf":     {may: []string{asks, pulls, confirms}, hears: `{ deny: ">" }`, there: true, want: messaging.ReasonSignIn, names: "_INBOX.ruralz."},
	}
	each(t, func(t *testing.T, image string) {
		known := "{ user: \"admin\", password: \"p\" }\n"
		for name, u := range users {
			known += user(name, name, cmp.Or(u.hears, inbox), u.may...)
		}
		s := start(t, image, storing+"authorization { users: [\n"+known+"] }\n", nil)
		js := streams(t, s.admin(t.Context(), t, asAdmin()))
		stream(t, js, orders())
		publish(t, js, "orders.created", "1")
		for name, u := range users {
			if u.several && image == brokerimage.OldestNATS {
				continue // It has no such consumer.
			}
			t.Run(name, func(t *testing.T) {
				if u.there {
					create(t, js, jetstream.ConsumerConfig{Durable: name, FilterSubject: "orders.>", AckPolicy: jetstream.AckExplicitPolicy})
				}
				with := s.source(t)
				with.Subscription.Group, with.Subscription.SignIn.Basic = name, wiretest.Basic(name, "p")
				if u.several {
					with.Subscription.Topics = []string{"orders.created", "orders.paid"}
				}
				r := ingresstest.Read(t, with)
				if u.want != messaging.ReasonNone {
					part := u.names
					if strings.Contains(part, "%s") {
						part = fmt.Sprintf(part, name)
					}
					refused(t, r, u.want, part)
					return
				}
				r.Connected(t)
				r.Next(t).End(true)
				finished(t, r, js, name)
				wiretest.Soon(t, r.Closing(t.Context()), "the end of Close")
				kept(t, r)
			})
		}
	})
}

// TestASourceInAClusterThatLosesAServer: a server that shuts down tells its clients,
// and one that dies does not. The source goes on at another one of the cluster, no
// message is lost, and one that Work has all the time is confirmed at the end.
func TestASourceInAClusterThatLosesAServer(t *testing.T) {
	redisserver.NeedContainers(t)
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	c := startCluster(t)
	inSync(ctx, t, c.orders(ctx, t, "n2"))

	way := wiretest.Producer(clock.Real(), c.Dial, "n1.test:4222").Connection
	way.TLS, way.SignIn.Basic = c.trust.Client(true), wiretest.Basic("reader", "p")
	r := reads(t, sourceOf(way), 2)
	sent, got := 0, map[string]bool{}
	// pass lets messages go through Work, one after the other, for as long as more
	// says. Another program publishes them at the server with a name.
	pass := func(at string, more func() bool) {
		t.Helper()
		js := c.streams(ctx, t, at)
		for more() {
			sent++
			value := fmt.Sprint(sent)
			ask(ctx, t, func(ctx context.Context) (*jetstream.PubAck, error) {
				return js.Publish(ctx, "orders.created", []byte(value), jetstream.WithMsgID(value))
			})
			for !got[value] {
				i := r.Next(t)
				got[string(i.Value)] = true
				i.End(true)
			}
		}
	}
	publish(t, c.streams(ctx, t, "n2"), "orders.created", "long")
	long := r.Next(t)

	// The first one leaves as its operator tells it to.
	if code, _, err := c.servers["n1"].Exec(ctx, []string{"/nats-server", "--signal", "ldm=1"}); code != 0 || err != nil {
		t.Fatalf("the signal to the server ends with %d, %v", code, err)
	}
	pass("n2", func() bool {
		state, err := c.servers["n1"].State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return state.Running
	})
	kept(t, r)
	if c.Last() == "n1" {
		t.Error("the source is at the server that left")
	}

	// It comes back, and the one that the source went to dies.
	if err := c.servers["n1"].Start(ctx); err != nil {
		t.Fatal(err)
	}
	inSync(ctx, t, c.orders(ctx, t, "n1"))
	dead, now := c.Last(), time.Duration(0)
	if err := c.servers[dead].Stop(ctx, &now); err != nil {
		t.Fatal(err)
	}
	pass("n1", func() bool { return len(r.States()) < 3 || !r.States()[len(r.States())-1].Connected })
	until := sent + 20
	pass("n1", func() bool { return sent < until })
	if c.Last() == dead {
		t.Errorf("the source is at %s, which is dead", dead)
	}
	if long.Stopped() {
		t.Error("the source wants the message back that Work has all the time")
	}
	long.End(true)
	finished(t, r, c.streams(ctx, t, "n1"), "billing")
}
