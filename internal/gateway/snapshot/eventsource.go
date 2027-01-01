// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package snapshot

import (
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// EventSource is one entry of Gateway.spec.eventSources as a snapshot has it, with the
// defaults of its fields (docs/architecture/07-multi-protocol.md "Topic ingress").
type EventSource struct {
	// Name is also the value of the label listener for its messages.
	Name string
	// Upstream names the Upstream that the source reads from, and Protocol is the one of
	// that: kafka, nats or mqtt.
	Upstream string
	Protocol v1alpha1.UpstreamProtocol
	// Topics are sorted, and none of them is there twice.
	Topics []string
	// Group is what the Nodes share its messages by.
	Group string
	// Stream is empty but for nats.
	Stream string
	// Start is empty for mqtt.
	Start v1alpha1.EventStart
	// MaxInFlight is zero for kafka, and MaxFetchBytes for the others.
	MaxInFlight   int
	MaxFetchBytes int64
	// Attempts is how often a message is tried before it is poison.
	Attempts int
	// OnPoison says what becomes of a poison message, and DeadLetters names the
	// Upstream that it is published to with dead-letter. Returns says that this leads to a
	// broker of the source, where a dead letter for one of Topics would come back.
	OnPoison    v1alpha1.EventPoisonAction
	DeadLetters string
	Returns     bool
	// Brokers leads to the brokers of the source's Upstream.
	Brokers BrokerWay
	// Requests are the handles for the requests of its messages, as a listener has them,
	// and Metrics those of the source itself.
	Requests *emit.ListenerMetrics
	Metrics  *emit.EventSourceMetrics
}

// BrokerWay is how the consumers of an event source get to the brokers of its Upstream
// and sign in there, as one snapshot has it: the addresses, tls, messaging.credentials
// and the timeouts of the Upstream, and the values of the secrets among them.
type BrokerWay interface {
	// Lease returns what one consumer connects with, which signs in with the values
	// that the secrets have now. It fails for a value that no broker could take.
	//
	// changed is called when a secret or a certificate has another value than the lease
	// was made with, as long as the lease belongs to this snapshot. It does not block.
	Lease(changed func()) (BrokerLease, error)
	// Keep reports whether a consumer with the lease l may go on under this snapshot: its
	// way is this one, and the secrets have the values that it signs in with. The lease
	// then belongs to this snapshot, also when the one that it came from is gone.
	// Lease and Keep are called for a snapshot that is pinned.
	Keep(l BrokerLease) bool
}

// BrokerLease is what a consumer has of a BrokerWay. Keep and Release are called one at a
// time for a lease, whatever its consumer does meanwhile.
type BrokerLease interface {
	// Connection returns how the consumer connects. It has no OnState and no OnRecover.
	Connection() messaging.Connection
	// Release gives the lease back, once the consumer has closed its connections.
	Release()
}
