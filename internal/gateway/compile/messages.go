// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package compile

import (
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// compileEventSources returns the event sources by name, with what the requests of their
// messages need to know of them
// (docs/architecture/07-multi-protocol.md "A message as a request").
func (b *build) compileEventSources() map[string]*snapshot.EventSource {
	out := make(map[string]*snapshot.EventSource, len(b.gw.Spec.EventSources))
	for i := range b.gw.Spec.EventSources {
		e := &b.gw.Spec.EventSources[i]
		out[e.Name] = &snapshot.EventSource{Name: e.Name, Protocol: b.brokersOf(e), Group: e.Group, Requests: b.plan.Listener(e.Name)}
	}
	return out
}

// brokersOf returns the protocol of the brokers of e, which is that of its Upstream.
// Validation has found the Upstream, and that it is one of a message broker.
func (b *build) brokersOf(e *v1alpha1.EventSource) v1alpha1.UpstreamProtocol {
	if u, ok := b.b.Upstream(e.Upstream); ok {
		return u.Spec.Protocol
	}
	return ""
}

// protocolLabel returns the index of the label protocol for the messages of brokers
// that speak p, and -1, which no Shape can have, for a protocol without messages.
func protocolLabel(p v1alpha1.UpstreamProtocol) int {
	switch p {
	case v1alpha1.UpstreamProtocolKafka:
		return emit.ProtoKafka
	case v1alpha1.UpstreamProtocolNATS:
		return emit.ProtoNATS
	case v1alpha1.UpstreamProtocolMQTT:
		return emit.ProtoMQTT
	default:
		return -1
	}
}
