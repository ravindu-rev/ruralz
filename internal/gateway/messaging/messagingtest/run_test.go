// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messagingtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

func memoryBench(keep bool) func(t *testing.T) *Bench {
	return func(*testing.T) *Bench {
		broker, clk := NewBroker(), clocktest.New(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
		broker.Keep(keep)
		return &Bench{
			Open: broker.Open,
			Producer: messaging.Producer{
				Connection: messaging.Connection{ConnectTimeout: time.Second, HandshakeTimeout: time.Second, Clock: clk},
				Acks:       v1alpha1.MessagingAcksAll,
			},
			Clock:    clk,
			Topic:    "orders",
			Keys:     true,
			Received: broker.Received,
			Stop:     func() { broker.Stop(nil) },
			Start:    broker.Start,
			Mute:     broker.Mute,
			RefuseSignIn: func(refuse bool) {
				var cause error
				if refuse {
					cause = errors.New("bad credentials")
				}
				broker.RefuseSignIn(cause)
			},
		}
	}
}

func TestBrokerInMemory(t *testing.T) {
	t.Parallel()
	t.Run("gives up at once", func(t *testing.T) { Run(t, memoryBench(false)) })
	t.Run("holds on to a message", func(t *testing.T) { Run(t, memoryBench(true)) })
}

func TestAnswersOfTheBrokerInMemory(t *testing.T) {
	t.Parallel()
	b := memoryBench(false)(t)
	broker := NewBroker()
	b.Open = broker.Open
	c := open(t, b)
	c.connected(t)
	broker.Answer(func(m *messaging.Message) error {
		if m.Topic == "secret" {
			return messaging.Refused(messaging.ReasonNotAllowed, errors.New("TOPIC_AUTHORIZATION_FAILED"))
		}
		return nil
	})
	m := b.message("1")
	m.Topic = "secret"
	if k, r := kindOf(c.publish(t.Context(), m).end(t)); k != resilience.KindRefused || r != messaging.ReasonNotAllowed {
		t.Errorf("a refused message ended with %v, %v", k, r)
	}
	p := c.publish(t.Context(), b.message("2"))
	if err := p.end(t); err != nil || p.receipt != (messaging.Receipt{Stored: true, Offset: 1}) {
		t.Errorf("Publish = %+v, %v; want offset 1", p.receipt, err)
	}
	if got := broker.Clients(); len(got) != 1 || got[0].Producer.Acks != v1alpha1.MessagingAcksAll {
		t.Errorf("Clients = %v, want the open one with what it was opened with", got)
	}
	c.Close(context.Background())
	if got := broker.Clients(); len(got) != 0 {
		t.Errorf("Clients = %v after Close", got)
	}
}
