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
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/secret"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestConsumerContract runs the tests that every consumer passes.
func TestConsumerContract(t *testing.T) {
	ingresstest.Run(t, func(t *testing.T) *ingresstest.Bench {
		const user, password, group = "ruralz", "a password", "billing"
		net := newNetwork()
		c := newCluster(t, net, 2, kfake.SeedTopics(2, "orders"), kfake.EnableSASL(), kfake.Superuser("PLAIN", user, password))
		c.ControlKey(int16(kmsg.Fetch), func(req kmsg.Request) (kmsg.Response, error, bool) {
			// The cluster waits by the clock of the machine, and the consumer by the
			// other one.
			fetch := req.(*kmsg.FetchRequest)
			fetch.MaxWaitMillis = min(fetch.MaxWaitMillis, 5)
			return nil, nil, false
		})
		clk := clocktest.New(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC))
		signIn := kgo.SASL(plain.Auth{User: user, Pass: password}.AsMechanism())
		write, err := kgo.NewClient(kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(net.reach), kgo.DisableClientMetrics(),
			kgo.RecordPartitioner(kgo.ManualPartitioner()), signIn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(write.Close)
		var refusal *kfake.FaultHandle
		return &ingresstest.Bench{
			Kind: ingresstest.Kafka,
			Open: OpenConsumer,
			Subscription: ingress.Subscription{
				Connection: messaging.Connection{
					Addresses:        []string{brokerAt(0), brokerAt(1)},
					Dial:             net.dial,
					ConnectTimeout:   time.Minute,
					HandshakeTimeout: time.Minute,
					SignIn: messaging.SignIn{Basic: &messaging.Basic{
						Username: user, Password: secret.NewValue([]byte(password)), Mechanism: v1alpha1.MessagingMechanismPlain,
					}},
					Node:  "node-1",
					Clock: clk,
				},
				Topics:        []string{"orders"},
				Group:         group,
				Start:         v1alpha1.EventStartEarliest,
				MaxFetchBytes: 1 << 20,
			},
			Clock: clk,
			Topic: "orders",
			Publish: func(partition int, m *ingress.Message) {
				x := &kgo.Record{Topic: m.Topic, Partition: int32(partition), Key: m.Key, Value: m.Value} //nolint:gosec // G115: 0 or 1.
				for _, h := range m.Headers {
					x.Headers = append(x.Headers, kgo.RecordHeader{Key: h.Name, Value: []byte(h.Value)})
				}
				if err := write.ProduceSync(t.Context(), x).FirstErr(); err != nil {
					t.Fatal(err)
				}
			},
			Unconfirmed: func() int {
				n := 0
				info := c.GroupInfo(group)
				for _, p := range c.PartitionInfos("orders") {
					at := p.LogStartOffset
					if info != nil {
						at = max(at, info.Commits["orders"][p.Partition].Offset)
					}
					n += int(p.HighWatermark - at)
				}
				return n
			},
			Stop:  func() { net.cut("", true) },
			Start: func() { net.cut("", false) },
			RefuseSignIn: func(refuse bool) {
				if !refuse {
					refusal.Remove()
					return
				}
				refusal = c.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.SASLAuthenticate}, TopLevel: true, Err: kerr.SaslAuthenticationFailed, Count: -1})
			},
			Hide: func(hidden bool) {
				if hidden {
					err = c.DeleteTopic("orders")
				} else {
					err = c.CreateTopic("orders", 2, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
			},
			Hidden: messaging.ReasonUnknownTopic,
		}
	})
}
