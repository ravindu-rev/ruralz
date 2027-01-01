// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package nats

import (
	"testing"

	"github.com/nats-io/nats-server/v2/server"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
)

// A client of NATS keeps the rules of every client of a broker.
func TestPublisher(t *testing.T) {
	t.Parallel()
	messagingtest.Run(t, func(t *testing.T) *messagingtest.Bench {
		g := &guard{}
		s := run(t, &server.Options{CustomClientAuthentication: g})
		w := listenAt(t, addressOf(s), "orders.>", stored)
		d, clk := &door{}, clocktest.New(wiretest.Epoch())
		return &messagingtest.Bench{
			Open:         Open,
			Producer:     producer(d, clk, addressOf(s)),
			Clock:        clk,
			Topic:        "orders.created",
			Received:     w.messages,
			Stop:         func() { d.set(true) },
			Start:        func() { d.set(false) },
			Mute:         w.setMute,
			RefuseSignIn: g.refuse.Store,
		}
	})
}
