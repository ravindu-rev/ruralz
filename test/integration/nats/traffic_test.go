// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package nats

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/internal/statestore/statestoretest/redisserver"
)

// traffic is the messages that another program publishes one after the other, and those
// that came to Work.
type traffic struct {
	mu   sync.Mutex
	sent int
	came map[string]bool
}

// missing returns how many messages have not come to Work yet.
func (f *traffic) missing() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent - len(f.came)
}

// publish sends messages until stop is closed.
func (f *traffic) publish(ctx context.Context, t *testing.T, js jetstream.JetStream, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		f.mu.Lock()
		f.sent++
		value := strconv.Itoa(f.sent)
		f.mu.Unlock()
		for {
			try, cancel := context.WithTimeout(ctx, 2*time.Second)
			_, err := js.Publish(try, "orders.created", []byte(value), jetstream.WithMsgID(t.Name()+value))
			cancel()
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				t.Errorf("Publish = %v", err)
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
}

// source opens one at the server with this name, and returns it once it takes messages. It
// works on each of them for as long as takes says.
func (f *traffic) source(t *testing.T, c *cluster, server string, most int, takes time.Duration) ingress.Consumer {
	t.Helper()
	way := wiretest.Producer(clock.Real(), c.Dial, server+".test:4222").Connection
	way.TLS, way.SignIn.Basic = c.trust.Client(true), wiretest.Basic("reader", "p")
	b := sourceOf(way)
	s := b.Subscription
	s.MaxInFlight = most
	up, once := make(chan struct{}), sync.Once{}
	s.OnState = func(st messaging.State) {
		if st.Connected {
			once.Do(func() { close(up) })
		}
	}
	s.Work = func(_ context.Context, d *ingress.Delivery) bool {
		time.Sleep(takes)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.came[string(d.Value)] = true
		return true
	}
	r, err := b.Open(s)
	if err != nil {
		t.Fatal(err)
	}
	wiretest.Soon(t, up, "a source that takes messages")
	return r
}

// TestSourcesThatCloseUnderTraffic: a source that closes while messages come works off or
// gives back each one that the durable consumer gives out for its last request. The leader
// of the consumer is another server than that of the source, which drops what comes for a
// source that does not listen any more. The consumer waits an hour for an acknowledgment, so
// such a message would be missing at the end.
func TestSourcesThatCloseUnderTraffic(t *testing.T) {
	redisserver.NeedContainers(t)
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), startTimeout)
	defer cancel()
	c := startCluster(t)
	inSync(ctx, t, c.orders(ctx, t, "n2"))
	js := c.streams(ctx, t, "n2")
	for _, tc := range []struct {
		name string
		// most is how many messages a source has in Work, closes how many sources close one
		// after the other, limit how many messages the durable consumer gives out without
		// an acknowledgment, and takes how long Work has each.
		most, closes, limit int
		takes               time.Duration
	}{
		{"one message at a time", 1, 40, -1, 0},
		{"twenty messages at a time", 20, 40, -1, 0},
		{"a thousand messages at a time", 1000, 15, -1, 0},
		{"a consumer at its limit", 10, 40, 10, 20 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			durable := ask(ctx, t, func(ctx context.Context) (jetstream.Consumer, error) {
				return js.CreateOrUpdateConsumer(ctx, "ORDERS", jetstream.ConsumerConfig{
					Durable: "billing", FilterSubject: "orders.>", AckPolicy: jetstream.AckExplicitPolicy, AckWait: time.Hour, MaxAckPending: tc.limit,
				})
			})
			away := "n1"
			if ask(ctx, t, durable.Info).Cluster.Leader == away {
				away = "n3"
			}
			f := &traffic{came: map[string]bool{}}
			if tc.limit > 0 {
				// Another Node has its part of what the consumer gives out.
				beside := f.source(t, c, away, tc.most, tc.takes)
				defer beside.Close(ctx)
			}
			stop, pub := make(chan struct{}), c.streams(ctx, t, away)
			var publishing sync.WaitGroup
			publishing.Go(func() { f.publish(ctx, t, pub, stop) })
			for range tc.closes {
				r := f.source(t, c, away, tc.most, tc.takes)
				time.Sleep(20 * time.Millisecond)
				r.Close(ctx)
			}
			close(stop)
			publishing.Wait()
			last := f.source(t, c, away, tc.most, tc.takes)
			defer last.Close(ctx)
			for deadline := time.Now().Add(wiretest.Patience); f.missing() > 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("%d of %d messages are missing, want each one while sources close", f.missing(), f.sent)
				}
			}
			t.Logf("%d messages came while %d sources closed", f.sent, tc.closes)
		})
	}
}
