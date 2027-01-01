// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package testmessage

import (
	"sync"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/adminapi"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress/ingresstest"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestContract holds the consumers of a Desk to the rules of package ingress, as far as they
// apply to a consumer without a broker.
func TestContract(t *testing.T) {
	t.Parallel()
	for protocol, kind := range map[v1alpha1.UpstreamProtocol]ingresstest.Kind{
		v1alpha1.UpstreamProtocolKafka: ingresstest.Kafka,
		v1alpha1.UpstreamProtocolNATS:  ingresstest.JetStream,
		v1alpha1.UpstreamProtocolMQTT:  ingresstest.MQTT,
	} {
		t.Run(string(protocol), func(t *testing.T) {
			t.Parallel()
			ingresstest.Run(t, func(t *testing.T) *ingresstest.Bench { return byHand(t, protocol, kind) })
		})
	}
}

// byHand returns the bench of a Desk. A message for the partition 1 goes to a second topic.
func byHand(t *testing.T, protocol v1alpha1.UpstreamProtocol, kind ingresstest.Kind) *ingresstest.Bench {
	src := sourceOf(protocol)
	n := newNode(src)
	var followed sync.WaitGroup
	t.Cleanup(followed.Wait)
	return &ingresstest.Bench{
		Kind: kind, Hand: true, Open: n.desk.Open(protocol), Clock: n.clk, Topic: src.Topics[0],
		Subscription: ingress.Subscription{Connection: messaging.Connection{Clock: n.clk}, Source: src.Name, Topics: src.Topics},
		ContentType:  kind == ingresstest.MQTT,
		Publish: func(partition int, in *ingress.Message) {
			published := *in
			if partition > 0 {
				published.Topic = src.Topics[partition]
			}
			m := newMessage(src, &adminapi.TestMessage{})
			m.Message = &published
			n.desk.put(m)
			followed.Go(func() { n.desk.follow(t.Context(), m, func(*adminapi.TestOutcome) {}) })
		},
		Unconfirmed: func() int {
			n.desk.mu.Lock()
			defer n.desk.mu.Unlock()
			return len(n.desk.messages)
		},
	}
}
