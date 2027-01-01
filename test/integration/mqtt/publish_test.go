// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package mqtt

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/mqtt"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// open opens a client with p and waits until it is connected.
func open(t *testing.T, p messaging.Producer) (messaging.Publisher, *wiretest.States) {
	t.Helper()
	c, st := wiretest.Open(t, mqtt.Open, p)
	st.Connected(t)
	return c, st
}

// stayed reports an error unless the client told nothing but that it is
// connected.
func stayed(t *testing.T, st *wiretest.States) {
	t.Helper()
	if all := st.All(); len(all) != 1 {
		t.Errorf("the client told %v, want that it stays connected", all)
	}
}

// TestPublish: what a Node publishes arrives as it was sent, whatever it waits
// for, and a retained message is there for whoever comes later.
func TestPublish(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, "listener 1883\nallow_anonymous true\n", nil, "1883")
		m := &messaging.Message{
			Value: []byte("{\"n\":1}\x00"), ID: "id-1",
			Headers: []messaging.Header{{Name: "x-b", Value: "2"}, {Name: "Content-Type", Value: "application/json"}, {Name: "x-a", Value: "1"}, {Name: "x-b", Value: "3"}},
		}
		// What the broker keeps comes to a new reader with the Retain flag.
		check := func(t *testing.T, got *paho.Publish, qos byte, kept bool) {
			t.Helper()
			if got.Topic != m.Topic || !bytes.Equal(got.Payload, m.Value) || got.QoS != qos || got.Retain != kept || got.Properties.ContentType != "application/json" {
				t.Errorf("there came %+v with %q", got, got.Payload)
			}
			if want := (paho.UserProperties{{Key: "x-b", Value: "2"}, {Key: "x-a", Value: "1"}, {Key: "x-b", Value: "3"}, {Key: "ruralz-message-id", Value: "id-1"}}); !slices.Equal(got.Properties.User, want) {
				t.Errorf("there came the user properties %v, want %v", got.Properties.User, want)
			}
		}
		for _, tc := range []struct {
			name string
			acks v1alpha1.MessagingAcks
			qos  byte
		}{
			{"with acks all", v1alpha1.MessagingAcksAll, 1},
			{"with acks none", v1alpha1.MessagingAcksNone, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// A topic of its own, where no message is retained yet.
				m.Topic = "orders/" + string(tc.acks)
				for _, retain := range []bool{false, true} {
					arrives := b.listen(t, m.Topic)
					p := b.producer(t, "1883")
					p.Acks, p.Retain = tc.acks, retain
					c, st := open(t, p)
					if err := wiretest.Publish(t, c, m); err != nil {
						t.Fatalf("Publish = %v", err)
					}
					check(t, wiretest.Soon(t, arrives, "the message"), tc.qos, retain)
					stayed(t, st)
				}
				check(t, wiretest.Soon(t, b.listen(t, m.Topic), "the retained message"), tc.qos, true)
			})
		}
	})
}

// TestLimits: the client keeps the limits that a broker tells it, and has a
// reason for what the broker refuses.
func TestLimits(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, `
log_type all
max_inflight_messages 2
max_keepalive 10
max_packet_size 2000
message_size_limit 1000
allow_anonymous true
listener 1883
listener 1884
max_qos 0
`, nil, "1883", "1884")

		t.Run("messages under way", func(t *testing.T) {
			arrives := b.listen(t, "many/#")
			c, st := open(t, b.producer(t, "1883"))
			var all sync.WaitGroup
			for range 50 {
				all.Go(func() {
					if err := wiretest.Publish(t, c, &messaging.Message{Topic: "many/one"}); err != nil {
						t.Errorf("Publish = %v", err)
					}
				})
			}
			all.Wait()
			for range 50 {
				wiretest.Soon(t, arrives, "every message")
			}
			stayed(t, st)
		})

		t.Run("the size of a message", func(t *testing.T) {
			c, st := open(t, b.producer(t, "1883"))
			for size, fits := range map[int]bool{1000: true, 1001: false, 2000: false} {
				err := wiretest.Publish(t, c, &messaging.Message{Topic: "large", Value: bytes.Repeat([]byte("x"), size)})
				if fits && err != nil || !fits && !wiretest.Refused(err, messaging.ReasonTooLarge) {
					t.Errorf("Publish = %v of %d bytes, want that it fits: %v", err, size, fits)
				}
			}
			stayed(t, st)
		})

		t.Run("no QoS 1", func(t *testing.T) {
			p := b.producer(t, "1884")
			c, st := open(t, p)
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: "sure"}); !wiretest.Refused(err, messaging.ReasonUnsupported) {
				t.Errorf("Publish = %v, want that the broker has no such quality of service", err)
			}
			stayed(t, st)
			arrives := b.listen(t, "unsure")
			p.Acks = v1alpha1.MessagingAcksNone
			c, _ = open(t, p)
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: "unsure"}); err != nil {
				t.Errorf("Publish = %v with acks none", err)
			}
			wiretest.Soon(t, arrives, "the message")
		})

		// The broker ends the connection of a client that it has not heard of for
		// 15 seconds, and this one says something every 5.
		t.Run("Server Keep Alive", func(t *testing.T) {
			clk := clocktest.New(wiretest.Epoch())
			p := b.producer(t, "1883")
			// The clock goes on while the client connects, for as long as the broker takes.
			p.Clock, p.ConnectTimeout = clk, time.Hour
			c, st := open(t, p)
			before := strings.Count(said(t.Context(), t, b), "Received PINGREQ from ruralz-")
			for n := range 3 {
				wiretest.Due(t, clk, 5*time.Second)
				// A message that goes out after the ping is confirmed after its answer.
				b.logs(t, "Received PINGREQ from ruralz-", before+n+1)
				if err := wiretest.Publish(t, c, &messaging.Message{Topic: "quiet"}); err != nil {
					t.Fatalf("Publish = %v", err)
				}
			}
			stayed(t, st)
			if got := strings.Count(said(t.Context(), t, b), "Received PINGREQ from ruralz-") - before; got != 3 {
				t.Errorf("the broker got %d pings, want 3", got)
			}
		})
	})
}

// TestNoRetainedMessages: a broker without them takes the other messages.
func TestNoRetainedMessages(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, "listener 1883\nallow_anonymous true\nretain_available false\n", nil, "1883")
		for _, retain := range []bool{false, true} {
			p := b.producer(t, "1883")
			p.Retain = retain
			c, st := open(t, p)
			err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders/created"})
			if !retain && err != nil || retain && !wiretest.Refused(err, messaging.ReasonUnsupported) {
				t.Errorf("Publish = %v with retain: %v", err, retain)
			}
			stayed(t, st)
		}
	})
}

// TestClientsOfOneNode: a Node has a second client for an Upstream while a Hot
// Reload replaces the first, and neither takes the connection of the other.
func TestClientsOfOneNode(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		b := start(t, image, "listener 1883\nallow_anonymous true\n", nil, "1883")
		first, one := open(t, b.producer(t, "1883"))
		second, other := open(t, b.producer(t, "1883"))
		for range 3 {
			for _, c := range []messaging.Publisher{first, second} {
				if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders/created"}); err != nil {
					t.Errorf("Publish = %v", err)
				}
			}
		}
		stayed(t, one)
		stayed(t, other)
	})
}

// TestABrokerThatLeaves: the client goes to the other broker of the Upstream, and
// back once that one leaves too.
func TestABrokerThatLeaves(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		brokers := map[string]*broker{}
		for _, name := range []string{"b1", "b2"} {
			brokers[name] = start(t, image, "listener 1883\nallow_anonymous true\n", nil, "1883")
		}
		way := &wiretest.Names{Where: func(ctx context.Context, name string) (string, error) {
			return brokers[name].PortEndpoint(ctx, "1883/tcp", "")
		}}
		c, st := open(t, wiretest.Producer(clock.Real(), way.Dial, "b1.test:1883", "b2.test:1883"))
		for range 2 {
			gone := way.Last()
			if err := brokers[gone].Stop(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			for until := time.Now().Add(wiretest.Patience); ; {
				err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders/created"})
				if err == nil {
					break
				}
				if time.Now().After(until) {
					t.Fatalf("Publish = %v, long after %s is gone", err, gone)
				}
			}
			if way.Last() == gone {
				t.Errorf("the client is at %s, which is gone", gone)
			}
			st.Connected(t)
			if err := brokers[gone].Start(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	})
}
