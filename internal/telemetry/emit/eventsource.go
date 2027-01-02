// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package emit

// EventSourceMetrics are the handles of an event source for what becomes of its
// messages (docs/architecture/07-multi-protocol.md "Limits of an event source"). Those of
// a listener record nothing.
type EventSourceMetrics struct {
	// Messages counts ruralz_ingress_messages_total by the Ingress* result: each
	// message once, by its end.
	Messages [NumIngressResults]Counter
	// Lag is ruralz_ingress_lag_messages, the messages that wait at the broker. Only a
	// source of Kafka or NATS has it.
	Lag OptionalGauge
	// Holds counts ruralz_ingress_holds_total, the messages that began to wait for
	// room, and Held is ruralz_ingress_held_messages, those that wait now.
	Holds Counter
	Held  Gauge
	// Paused is ruralz_ingress_paused_partitions.
	Paused Gauge
	// HoldExpiries counts ruralz_ingress_hold_expiries_total, the holds after which a
	// message went back to its stream. Only a source of NATS has those.
	HoldExpiries Counter
}

// NoopEventSource returns handles of an event source that record nothing.
func NoopEventSource() *EventSourceMetrics {
	m := &EventSourceMetrics{
		Lag: noopAIGauge{}, Holds: noopAICounter{}, Held: noopAIGauge{}, Paused: noopAIGauge{}, HoldExpiries: noopAICounter{},
	}
	for r := range m.Messages {
		m.Messages[r] = noopAICounter{}
	}
	return m
}
