// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/sasl/plain"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging/messagingtest"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestContract runs the tests that every client of a broker passes.
func TestContract(t *testing.T) {
	messagingtest.Run(t, func(t *testing.T) *messagingtest.Bench {
		const user, password = "ruralz", "a password"
		net := newNetwork()
		c := newCluster(t, net, 1, kfake.SeedTopics(3, "orders"), kfake.EnableSASL(), kfake.Superuser("PLAIN", user, password))
		clk := clocktest.New(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))
		read := newReader(t, net, []string{"orders"}, kgo.SASL(plain.Auth{User: user, Pass: password}.AsMechanism()))
		var refusal *kfake.FaultHandle
		return &messagingtest.Bench{
			Open: Open,
			Producer: messaging.Producer{
				Connection: messaging.Connection{
					Addresses:        []string{brokerAt(0)},
					Dial:             net.dial,
					ConnectTimeout:   time.Minute,
					HandshakeTimeout: time.Minute,
					SignIn: messaging.SignIn{Basic: &messaging.Basic{
						Username: user, Password: secret.NewValue([]byte(password)), Mechanism: v1alpha1.MessagingMechanismPlain,
					}},
					Node:  "node-1",
					Clock: clk,
				},
				Acks:          v1alpha1.MessagingAcksAll,
				MaxValueBytes: 1 << 20,
				Compression:   v1alpha1.MessagingCompressionNone,
				Partitioner:   v1alpha1.MessagingPartitionerKeyHash,
				Repeats:       3,
			},
			Clock:   clk,
			Topic:   "orders",
			Keys:    true,
			Repeats: true,
			Received: func() []messaging.Message {
				var all []messaging.Message
				for _, x := range read.records() {
					all = append(all, messageOf(x))
				}
				return all
			},
			Stop: func() { net.cut("", true) },
			Start: func() {
				net.cut("", false)
				// The client connects again at a pace by its clock, for which most of
				// these tests do not care.
				ended := make(chan struct{})
				go func() {
					defer close(ended)
					for t.Context().Err() == nil {
						time.Sleep(time.Millisecond)
						clk.Advance(10 * time.Millisecond)
					}
				}()
				t.Cleanup(func() { <-ended })
			},
			Mute: net.hush,
			RefuseSignIn: func(refuse bool) {
				if !refuse {
					refusal.Remove()
					return
				}
				refusal = c.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.SASLAuthenticate}, TopLevel: true, Err: kerr.SaslAuthenticationFailed, Count: -1})
			},
		}
	})
}
