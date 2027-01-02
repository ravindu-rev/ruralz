// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingresstest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

func memoryBench(kind Kind, loses bool) func(t *testing.T) *Bench {
	return func(t *testing.T) *Bench {
		b, clk := NewBroker(t, kind, 0), clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
		bench := &Bench{
			Kind: kind,
			Open: b.Open,
			Subscription: ingress.Subscription{
				Connection: messaging.Connection{ConnectTimeout: time.Second, HandshakeTimeout: time.Second, Clock: clk},
				Topics:     []string{"orders"}, Group: "ruralz-orders", Start: v1alpha1.EventStartEarliest,
			},
			Clock:       clk,
			Topic:       "orders",
			Publish:     func(p int, m *ingress.Message) { b.Publish(p, *m) },
			Unconfirmed: func() int { return len(b.Unconfirmed()) },
			Stop:        func() { b.Stop(nil) },
			Start:       b.Start,
			RefuseSignIn: func(refuse bool) {
				var cause error
				if refuse {
					cause = errors.New("bad credentials")
				}
				b.RefuseSignIn(cause)
			},
			Hide:  b.Hide,
			Loses: loses,
		}
		b.Lose(loses)
		switch kind {
		case Kafka:
			b.partitions = make([]partition, 2)
			bench.Hidden = messaging.ReasonUnknownTopic
		case JetStream:
			bench.Hidden = messaging.ReasonUnknownStream
		case MQTT:
			bench.Hide, bench.Taking, bench.ContentType = nil, b.Taking, true
		}
		return bench
	}
}

func TestBrokerInMemory(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind  Kind
		loses bool
	}{
		"kafka": {Kafka, false}, "jetstream": {JetStream, false}, "mqtt": {MQTT, false}, "mqtt that loses messages": {MQTT, true},
	} {
		t.Run(name, func(t *testing.T) { t.Parallel(); Run(t, memoryBench(tc.kind, tc.loses)) })
	}
}

// TestMove takes a partition away while Work has its message.
func TestMove(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := NewBroker(t, Kafka, 2)
		bench := memoryBench(Kafka, false)(t)
		bench.Open = b.Open
		bench.Publish = func(p int, m *ingress.Message) { b.Publish(p, *m) }
		bench.Unconfirmed = func() int { return len(b.Unconfirmed()) }
		r1, r2 := open(t, bench), open(t, bench)
		for p := range 2 {
			for n := range 2 {
				b.Publish(p, ingress.Message{Topic: "orders", Value: fmt.Appendf(nil, "%d/%d", p, n)})
			}
		}
		first, other := r1.next(t), r2.next(t)
		if first.Position != "orders/0/0" || other.Position != "orders/1/0" {
			t.Fatalf("the consumers have %q and %q", first.Position, other.Position)
		}
		b.Move(0)
		wait(t, first.Stop, "the consumer never heard that its partition goes away")
		r2.none(t, "before the other consumer returned it")
		// The attempt that was under way succeeded: the group goes on after it.
		first.end(true)
		if i := r2.next(t); i.Position != "orders/0/1" {
			t.Errorf("the partition went on at %q", i.Position)
		}
		if other.stopped() {
			t.Error("the other partition moved too")
		}
		b.Move(1)
		wait(t, other.Stop, "the consumer never heard that its partition goes away")
		other.end(false)
		if i := r1.next(t); i.Position != "orders/1/0" {
			t.Errorf("the partition went on at %q, want the message that was given back", i.Position)
		}
	})
}

// TestBlock has a partition stand still for a reason of its consumer.
func TestBlock(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := NewBroker(t, Kafka, 2)
		bench := memoryBench(Kafka, false)(t)
		bench.Open = b.Open
		bench.Unconfirmed = func() int { return len(b.Unconfirmed()) }
		r := open(t, bench)
		why, since := messaging.Refused(messaging.ReasonDamaged, errors.New("the checksum does not match")), time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)
		b.Publish(0, ingress.Message{Topic: "orders", Value: []byte("at work")})
		first := r.next(t)
		b.Block(0, why, since)
		b.Publish(0, ingress.Message{Topic: "orders", Value: []byte("waits")})
		b.Publish(1, ingress.Message{Topic: "orders", Value: []byte("beside")})
		if first.end(true); string(r.next(t).Value) != "beside" {
			t.Error("the other partition stands still")
		}
		r.none(t, "of a partition that stands still")
		want := ingress.Partition{Topic: "orders", Next: 1, End: 2, Stopped: why, Since: since, Offset: 1}
		if got := r.Partitions(); len(got) != 2 || got[0] != want || got[1].Stopped != nil {
			t.Errorf("Partitions = %+v, want %+v first, and another one that goes on", got, want)
		}
		b.Stop(nil)
		if got := r.Partitions(); len(got) != 2 || got[0].End != -1 || got[0].Next != 1 {
			t.Errorf("Partitions = %+v while the broker is away, want no end", got)
		}
		b.Start()
		b.Block(0, nil, time.Time{})
		if i := r.next(t); string(i.Value) != "waits" {
			t.Errorf("Work got %q once the partition goes on", i.Value)
		}
	})
}

// recorder is a testing.TB that keeps what a broker finds wrong.
type recorder struct {
	testing.TB
	mu   sync.Mutex
	said []string
}

func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.said = append(r.said, fmt.Sprintf(format, args...))
}

// TestGivenBackTooEarly: a Kafka takes no message back before Stop.
func TestGivenBackTooEarly(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for kind, want := range map[Kind]int{Kafka: 1, JetStream: 0} {
			rec := &recorder{TB: t}
			b := NewBroker(rec, kind, 1)
			tries := make(chan int, 2)
			n := 0
			c, err := b.Open(ingress.Subscription{MaxInFlight: 1, Work: func(context.Context, *ingress.Delivery) bool {
				n++
				tries <- n
				return n > 1
			}})
			if err != nil {
				t.Fatal(err)
			}
			b.Publish(0, ingress.Message{Topic: "orders"})
			for range 2 {
				<-tries
			}
			c.Close(t.Context())
			rec.mu.Lock()
			if len(rec.said) != want || want > 0 && !strings.Contains(rec.said[0], "before Stop") {
				t.Errorf("kind %d: the broker said %q", kind, rec.said)
			}
			rec.mu.Unlock()
			if got := b.Consumers(); len(got) != 0 {
				t.Errorf("Consumers = %v after Close", got)
			}
		}
	})
}

func TestBrokerStopsWithCause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := NewBroker(t, MQTT, 0)
		bench := memoryBench(MQTT, false)(t)
		bench.Open, bench.Taking = b.Open, b.Taking
		r := open(t, bench)
		r.connected(t)
		if got := b.Consumers(); len(got) != 1 || got[0].Subscription.Group != "ruralz-orders" {
			t.Errorf("Consumers = %v, want the open one with what it was opened with", got)
		}
		gone := errors.New("session taken over")
		b.Stop(gone)
		s := r.state(t, "away", func(s messaging.State) bool { return s.Err != nil })
		if s.Err.Kind != resilience.KindReset || !errors.Is(s.Err, gone) {
			t.Errorf("state = %v, want a reset with its cause", s.Err)
		}
	})
}

func TestRunner(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := NewRunner()
		a := &ingress.Arrival{Message: &ingress.Message{Topic: "orders"}, Listener: "orders", Attempt: 1}
		if end := r.Run(t.Context(), a); end.Result() != ingress.Succeeded {
			t.Errorf("Run = %+v, want a success", end)
		}
		began := make(chan struct{})
		r.Answer(func(ctx context.Context, a *ingress.Arrival) ingress.Ending {
			close(began)
			<-ctx.Done()
			return ingress.Ending{Status: http.StatusOK, Reached: a.Attempt == 2}
		})
		ctx, cancel := context.WithCancel(t.Context())
		ended := make(chan ingress.Ending)
		go func() { ended <- r.Run(ctx, &ingress.Arrival{Message: a.Message, Attempt: 2}) }()
		<-began
		cancel()
		if end := <-ended; end != (ingress.Ending{Reached: true}) {
			t.Errorf("Run = %+v for an attempt that was cut off", end)
		}
		if got := r.Await(t, 2); len(got) != 2 || got[1].Attempt != 2 || len(r.Arrivals()) != 2 {
			t.Errorf("Await = %+v", got)
		}
	})
}
