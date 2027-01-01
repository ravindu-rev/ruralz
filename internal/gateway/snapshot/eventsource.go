// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package snapshot

import (
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// EventSource is one entry of Gateway.spec.eventSources as a snapshot has it, as far as
// the requests of its messages need it (docs/architecture/07-multi-protocol.md "Topic
// ingress").
type EventSource struct {
	// Name is also the value of the label listener for its messages.
	Name string
	// Protocol is the one of the source's Upstream: kafka, nats or mqtt.
	Protocol v1alpha1.UpstreamProtocol
	// Group is what the Nodes share its messages by.
	Group string
	// Requests are the handles for the requests of its messages, as a listener has them.
	Requests *emit.ListenerMetrics
}
