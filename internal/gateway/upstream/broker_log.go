// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
)

// The messages of the process log about message brokers. They alone hold what a
// broker said (docs/architecture/07-multi-protocol.md "Publishing from HTTP").
const (
	msgBrokerConnected    = "message broker connected"
	msgBrokerNotConnected = "message broker not connected"
	// These are of the client that is opened beside the one that takes the
	// messages, once a secret has a new value.
	msgBrokerRenewed    = "message broker connected with new secrets"
	msgBrokerNotRenewed = "message broker not connected with new secrets: the connection with the old ones stays"
	msgBrokerRotation   = "message broker client not opened with new certificates"
	msgBrokerRefuses    = "message broker refused messages"
	msgBrokerNotDialed  = "connection to a message broker not opened"
	msgBrokerPanic      = "message broker client panic recovered"
)

// sayState logs that a client of the named Upstream has a connection, or none any
// more and why. beside is set for one that does not take the messages yet.
func (m *Manager) sayState(upstream string, s messaging.State, beside bool) {
	switch {
	case s.Connected && beside:
		m.log.Info(msgBrokerRenewed, catalog.KeyUpstream, upstream)
	case s.Connected:
		m.log.Info(msgBrokerConnected, catalog.KeyUpstream, upstream)
	case s.Err != nil && beside:
		m.log.Warn(msgBrokerNotRenewed, attrsOf(upstream, s.Err)...)
	case s.Err != nil:
		m.log.Warn(msgBrokerNotConnected, attrsOf(upstream, s.Err)...)
	}
}

// attrsOf returns the attributes of a line about e.
func attrsOf(upstream string, e *messaging.Error) []any {
	return append([]any{slog.String(catalog.KeyUpstream, upstream)}, e.LogAttrs()...)
}

// refusals log what is refused on the way to the brokers of one Upstream: the messages
// that they refuse, each reason by itself, and the connections that the Node does not
// open since credentials would go over them in cleartext.
type refusals = logsink.Repeats[refusalKind, *messaging.Error]

// refusalKind is what one line of the log tells of: messages that brokers refuse for
// one reason, or connections that the Node does not open.
type refusalKind struct {
	kind   resilience.Kind
	reason messaging.Reason
}

// newRefusals returns the refusals of the named Upstream.
func newRefusals(m *Manager, name string) *refusals {
	return logsink.NewRepeats(m.clk, func(k refusalKind, e *messaging.Error, n int) {
		attrs := append(attrsOf(name, e), slog.Int(catalog.KeyCount, n))
		if k.kind == resilience.KindConnect {
			m.log.Warn(msgBrokerNotDialed, attrs...)
			return
		}
		m.log.Warn(msgBrokerRefuses, attrs...)
	}, m.faults.Fail)
}

// refused counts a message, or a connection, that was refused with e.
func (b *broker) refused(e *messaging.Error) {
	b.refusals.Add(refusalKind{kind: e.Kind, reason: e.Reason}, e)
}

// panics log what the clients that publish to one Upstream panic with, by the type of the
// value, as refusals do: a client can panic at every message.
type panics = logsink.Repeats[string, goroutine.Fault]

// newPanics returns the panics of the named Upstream. A line has the stack of the last one,
// and not the value, since that could hold a part of a message
// (docs/architecture/03-data-plane.md "Faults").
func newPanics(m *Manager, name string) *panics {
	return logsink.NewRepeats(m.clk, func(_ string, f goroutine.Fault, n int) {
		m.log.Error(msgBrokerPanic, append(append([]any{catalog.KeyUpstream, name}, faultlog.Attrs(f)...), catalog.KeyCount, n)...)
	}, m.faults.Fail)
}

// panicked counts a panic of a client of the Upstream, whatever becomes of its connection.
func (b *broker) panicked(f goroutine.Fault) { b.panics.Add(f.Type(), f) }
