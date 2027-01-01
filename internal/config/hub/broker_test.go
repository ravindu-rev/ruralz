// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"testing"

	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSharesBroker covers when two Upstreams lead to one broker: one address of each is the same,
// however it is written, and so is their protocol.
func TestSharesBroker(t *testing.T) {
	const kafka, nats = v1alpha1.UpstreamProtocolKafka, v1alpha1.UpstreamProtocolNATS
	of := func(p v1alpha1.UpstreamProtocol, addresses ...string) *v1alpha1.UpstreamSpec {
		s := &v1alpha1.UpstreamSpec{Protocol: p}
		for _, a := range addresses {
			s.Endpoints = append(s.Endpoints, v1alpha1.Endpoint{Address: a})
		}
		return s
	}
	for _, tc := range []struct {
		name string
		a, b *v1alpha1.UpstreamSpec
		want bool
	}{
		{"one address", of(kafka, "b1.example:9092"), of(kafka, "b1.example:9092"), true},
		{"one of several", of(kafka, "b1.example:9092", "b2.example:9092"), of(kafka, "b3.example:9092", "b2.example:9092"), true},
		{"a name in another letter case and with its dot", of(kafka, "B1.Example.:9092"), of(kafka, "b1.example:9092"), true},
		{"an IPv6 address in two forms", of(nats, "[2001:db8:0:0::1]:4222"), of(nats, "[2001:DB8::1]:4222"), true},
		{"another port", of(kafka, "b1.example:9092"), of(kafka, "b1.example:9093"), false},
		{"another host", of(kafka, "b1.example:9092"), of(kafka, "b2.example:9092"), false},
		{"another protocol", of(kafka, "b1.example:9092"), of(nats, "b1.example:9092"), false},
		{"no address", of(kafka), of(kafka), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, back := SharesBroker(tc.a, tc.b), SharesBroker(tc.b, tc.a); got != tc.want || back != tc.want {
				t.Errorf("SharesBroker = %t and the other way round %t, want %t", got, back, tc.want)
			}
		})
	}
}
