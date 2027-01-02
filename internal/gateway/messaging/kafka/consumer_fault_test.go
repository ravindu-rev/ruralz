// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestPanicAtARecord checks a panic with a part of a record, once as the client reads the
// record from its broker and once in Work: the record comes again, the group gets behind
// it, and so do the others of the partition. The client tells of the panic once, and
// nothing that it says has the value.
func TestPanicAtARecord(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ready func(n *node)
	}{
		{"as it comes", func(n *node) { messagingtest.Spoil(&n.set.Connection) }},
		{"in Work", func(n *node) {
			next, panicked := n.set.Work, false
			n.set.Work = func(ctx context.Context, d *ingress.Delivery) bool {
				if string(d.Value) == goroutinetest.Value && !panicked {
					panicked = true
					goroutinetest.Panic()
				}
				return next(ctx, d)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.falls = true
				r.put("orders", 0, "before", goroutinetest.Value, "after")
				n := r.node()
				tc.ready(n)
				n.open()
				n.connected()
				if got, want := texts(n.has(3)), []string{"before", goroutinetest.Value, "after"}; !slices.Equal(got, want) {
					t.Errorf("Work is done with %q, want %q", got, want)
				}
				r.through("orders")
				if all := n.told(); len(all) != 1 || !all[0].Connected {
					t.Errorf("the states are %+v, want that the Node is connected, once", all)
				}
				n.panics.Once(t, n.told(), n.logged())
			})
		})
	}
}

// TestPanicAtTheEndOfAConnection checks a panic of the consumer on the goroutine of a
// connection that ends: the consumer begins anew and goes on where the group is.
func TestPanicAtTheEndOfAConnection(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.falls = true
		r.put("orders", 0, "before")
		n := r.join(func(s *ingress.Subscription) {
			s.Clock = goroutinetest.OnUse(clock.Real(), goroutinetest.PanicIn("(*consumer).lost("))
		})
		n.connected()
		n.has(1)
		r.through("orders")
		n.net.drop("")
		n.fallen()
		r.put("orders", 0, "after")
		if got, want := texts(n.has(2)), []string{"before", "after"}; !slices.Equal(got, want) {
			t.Errorf("Work is done with %q, want %q", got, want)
		}
		r.through("orders")
		n.panics.Once(t, n.told(), n.logged())
	})
}

// TestConsumerRunFault checks a panic of the goroutine that runs the others of a consumer
// and has them begin anew after a panic of theirs: it goes to OnFault, once and with its own
// stack, and Close returns.
func TestConsumerRunFault(t *testing.T) {
	t.Parallel()
	faults := make(chan goroutine.Fault, 2)
	clk := clocktest.New(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))
	c, err := OpenConsumer(ingress.Subscription{
		Topics: []string{"orders"}, Group: group, Start: v1alpha1.EventStartEarliest, MaxFetchBytes: 1 << 20,
		Work: func(context.Context, *ingress.Delivery) bool { return true },
		Connection: messaging.Connection{
			Addresses:      []string{brokerAt(0)},
			Dial:           func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("connection refused") },
			ConnectTimeout: time.Minute, HandshakeTimeout: time.Minute, Node: "node-1",
			Clock: goroutinetest.OnUse(clk, goroutinetest.PanicIn("(*consumer).run(")), Rand: rand.NewPCG(1, 2),
			OnFault: func(f goroutine.Fault) { faults <- f },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	goroutinetest.Within(t, "the consumer", func() {
		f := <-faults
		goroutinetest.Check(t, &f)
		c.Close(t.Context())
	})
	if len(faults) != 0 {
		t.Error("OnFault heard of a second panic")
	}
}
