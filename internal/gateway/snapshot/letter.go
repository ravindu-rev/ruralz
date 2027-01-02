// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package snapshot

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// LetterLegs publishes the dead letters of the event sources of a snapshot; the
// Upstream layer implements it per snapshot.
type LetterLegs interface {
	// PublishLetter publishes l to the named Upstream of a message broker and returns
	// nil once that has confirmed it as its messaging.acks asks. It is one leg with the
	// retries, the circuit breaker and the limits of the Upstream, and without its
	// Policies. final says of an error that the same letter cannot get through later.
	PublishLetter(ctx context.Context, upstream string, l *Letter) (final bool, err error)
}

// Letter is a poison message of an event source on its way to the Upstream that takes
// the dead letters (docs/architecture/07-multi-protocol.md "How a message ends").
type Letter struct {
	// Message is the message as it came, with its ID and without a topic, on which the
	// Upstream decides. Where the Upstream has a key, a header or an ID of its own, that
	// goes out in the place of the one in Message. Nobody changes it.
	Message *messaging.Message
	// ContentType is the property of that name of MQTT 5, which goes out as the header
	// content-type before those of Message; empty for none.
	ContentType string
	// Read are the topics that the source of the message reads at a broker of the Upstream.
	// The letter goes to none of them: it would come back as a message.
	Read []string
	// Notes are the headers that say what became of the message, in the place of those
	// that an earlier dead letter has left in Message.
	Notes []messaging.Header
	// Vars is what the expressions of the Upstream read: the request of the message.
	Vars *expr.Vars
	// Hold keeps the bytes of Message reserved in the buffer budget until release is
	// called, since the client of a broker may still read them when the leg has ended.
	Hold func() (release func())
	// Take, where it is set, takes the letter in the place of a broker, as the message that
	// the client of one would get. Nobody changes that, at any time. Nothing is sent then, so
	// there is no attempt, no repeat and no breaker.
	Take func(protocol v1alpha1.UpstreamProtocol, m *messaging.Message)
	// Stripe is the metric stripe of the leg.
	Stripe emit.Stripe
}
