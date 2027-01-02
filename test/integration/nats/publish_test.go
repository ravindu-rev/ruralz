// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package nats

import (
	"bytes"
	"testing"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/nats"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/wire/wiretest"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestPublish: what a Node publishes is there as it was sent, and what a stream or
// the server does not take has the reason that the client of the Node gets.
func TestPublish(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, "jetstream { store_dir: \"/data\" }\nmax_payload: 2000\n", nil)
		nc := s.admin(t.Context(), t)
		js := streams(t, nc)
		orders := stream(t, js, jetstream.StreamConfig{Name: "ORDERS", Subjects: []string{"orders.>"}, MaxMsgSize: 1000})
		few := stream(t, js, jetstream.StreamConfig{Name: "FEW", Subjects: []string{"few"}, MaxMsgs: 1, Discard: jetstream.DiscardNew})

		client := func(t *testing.T, change func(p *messaging.Producer)) messaging.Publisher {
			p := s.producer(t)
			if change != nil {
				change(&p)
			}
			c, st := wiretest.Open(t, nats.Open, p)
			st.Connected(t)
			return c
		}
		c := client(t, nil)
		m := &messaging.Message{
			Topic: "orders.created", Value: []byte("{\"n\":1}\r\n\x00"), ID: "id-1",
			Headers: []messaging.Header{{Name: "content-type", Value: "application/json"}, {Name: "x-note", Value: "a: b"}},
		}

		t.Run("to a stream", func(t *testing.T) {
			c := client(t, func(p *messaging.Producer) { p.Stream = "ORDERS" })
			for range 2 { // The second one is a duplicate, which the stream has all the same.
				if err := wiretest.Publish(t, c, m); err != nil {
					t.Fatalf("Publish = %v", err)
				}
			}
			got, err := orders.GetLastMsgForSubject(t.Context(), m.Topic)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Data, m.Value) || got.Sequence != 1 {
				t.Errorf("the stream has %q as number %d, want %q as the only one", got.Data, got.Sequence, m.Value)
			}
			if h := got.Header; h.Get("content-type") != "application/json" || h.Get("x-note") != "a: b" || h.Get("Nats-Msg-Id") != "id-1" {
				t.Errorf("the stream has the headers %v", h)
			}
		})

		t.Run("with acks none", func(t *testing.T) {
			sub, err := nc.SubscribeSync("core.>")
			if err == nil {
				err = nc.Flush()
			}
			if err != nil {
				t.Fatal(err)
			}
			c := client(t, func(p *messaging.Producer) { p.Acks = v1alpha1.MessagingAcksNone })
			m := *m
			m.Topic = "core.created"
			if err := wiretest.Publish(t, c, &m); err != nil {
				t.Fatalf("Publish = %v", err)
			}
			got, err := sub.NextMsg(wiretest.Patience)
			if err != nil {
				t.Fatal(err)
			}
			if got.Subject != m.Topic || !bytes.Equal(got.Data, m.Value) || got.Header.Get("x-note") != "a: b" || got.Header.Get("Nats-Msg-Id") != "id-1" {
				t.Errorf("there came %q to %s with the headers %v", got.Data, got.Subject, got.Header)
			}
		})

		t.Run("that is refused", func(t *testing.T) {
			other := client(t, func(p *messaging.Producer) { p.Stream = "BILLING" })
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: "few"}); err != nil {
				t.Fatalf("Publish = %v of the one message that the stream has room for", err)
			}
			for _, tc := range []struct {
				name    string
				c       messaging.Publisher
				subject string
				size    int
				want    messaging.Reason
			}{
				{"a subject of no stream", c, "billing.created", 1, messaging.ReasonNoStream},
				{"a subject of another stream", other, "orders.created", 1, messaging.ReasonOtherStream},
				{"a stream that is full", c, "few", 1, messaging.ReasonQuota},
				{"larger than the stream takes", c, "orders.created", 1001, messaging.ReasonTooLarge},
				{"larger than the server takes", c, "orders.created", 2001, messaging.ReasonTooLarge},
			} {
				err := wiretest.Publish(t, tc.c, &messaging.Message{Topic: tc.subject, Value: bytes.Repeat([]byte("x"), tc.size)})
				if !wiretest.Refused(err, tc.want) {
					t.Errorf("%s: Publish = %v, want that %v", tc.name, err, tc.want)
				}
			}
			if err := few.Purge(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: "few"}); err != nil {
				t.Errorf("Publish = %v once the stream has room again", err)
			}
		})
	})
}

// TestPermissions: what the table of docs/architecture/07-multi-protocol.md
// "Signing in to brokers" gives the user of a Node is enough to publish, and is
// needed.
func TestPermissions(t *testing.T) {
	each(t, func(t *testing.T, image string) {
		s := start(t, image, `
jetstream { store_dir: "/data" }
authorization {
  users: [
    { user: "confirmed", password: "p", permissions: { publish: "orders.>", subscribe: "_INBOX.ruralz.>" } }
    { user: "unconfirmed", password: "p", permissions: { publish: "orders.>", subscribe: { deny: ">" } } }
    { user: "admin", password: "p" }
  ]
}
`, nil)
		nc := s.admin(t.Context(), t, asAdmin())
		orders := stream(t, streams(t, nc), jetstream.StreamConfig{Name: "ALL", Subjects: []string{"orders.>", "billing.>"}})
		as := func(user string, acks v1alpha1.MessagingAcks) (messaging.Publisher, *wiretest.States) {
			p := s.producer(t)
			p.SignIn.Basic, p.Acks = wiretest.Basic(user, "p"), acks
			return wiretest.Open(t, nats.Open, p)
		}

		c, st := as("confirmed", v1alpha1.MessagingAcksAll)
		st.Connected(t)
		for range 2 { // The refused message costs the next one nothing.
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders.created"}); err != nil {
				t.Errorf("Publish = %v with the permissions that a Node needs", err)
			}
			if err := wiretest.Publish(t, c, &messaging.Message{Topic: "billing.created"}); !wiretest.Refused(err, messaging.ReasonNotAllowed) {
				t.Errorf("Publish = %v to another subject, want that the Node may not", err)
			}
		}
		if all := st.All(); len(all) != 1 {
			t.Errorf("the client told %v, want that it stays connected", all)
		}

		// Without confirmations the subject is enough.
		c, st = as("unconfirmed", v1alpha1.MessagingAcksNone)
		st.Connected(t)
		if err := wiretest.Publish(t, c, &messaging.Message{Topic: "orders.unconfirmed"}); err != nil {
			t.Errorf("Publish = %v with acks none", err)
		}
		arrived(t, orders, 3)

		_, st = as("unconfirmed", v1alpha1.MessagingAcksAll)
		if err := st.Away(t); !wiretest.Refused(err, messaging.ReasonSignIn) {
			t.Errorf("state = %v of a Node that may not hear of its confirmations, want a refused sign-in", err)
		}
	})
}
