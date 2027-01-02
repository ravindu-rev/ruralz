// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package messaging

import (
	"context"
	"errors"
	"log/slog"

	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/logsink"
)

var (
	// ErrClosed is the cause of an Error for a message that came to a closed
	// client.
	ErrClosed = errors.New("the client is closed")
	// errNoAnswer is the cause while the first try to connect is under way.
	errNoAnswer = errors.New("no broker has answered yet")
)

// Error is why a message was not published, or why a client has no connection.
type Error struct {
	// Kind is the error kind of the attempt: connect, tls, timeout, reset or
	// refused.
	Kind resilience.Kind
	// Reason is why the broker refuses; ReasonNone for the other kinds.
	Reason Reason
	// Kept says that the broker may have the message that it refuses all the same. A
	// leader of Kafka refuses one for too few replicas after it has stored it.
	Kept bool
	// Err is the cause. It may hold words of the broker, so it goes to the log of
	// the process and to nobody else.
	Err error
}

// Error implements error.
func (e *Error) Error() string {
	s := "broker: " + e.Kind.String()
	if e.Reason != ReasonNone {
		s += ": " + e.Reason.String()
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Unwrap returns the cause.
func (e *Error) Unwrap() error { return e.Err }

// LogAttrs returns the attributes of a line of the process log about e: the error kind,
// the reason where there is one, and the words of the cause as the log may have them
// (logsink.Words). Only that log has words of a broker.
func (e *Error) LogAttrs() []any {
	attrs := []any{slog.String(catalog.KeyErrorType, e.Kind.String())}
	if r := e.Reason.String(); r != "" {
		attrs = append(attrs, slog.String(catalog.KeyReason, r))
	}
	if e.Err != nil {
		attrs = append(attrs, slog.String(catalog.KeyError, logsink.Words(e.Err.Error())))
	}
	return attrs
}

// Final reports whether the same message cannot succeed later. Such an error is
// the answer of a broker that works: no attempt repeats it, and it is no failure
// for the circuit breaker.
func (e *Error) Final() bool { return e.Reason.final() }

// Refused returns the error for a message or a sign-in that a broker refused
// with cause.
func Refused(reason Reason, cause error) *Error {
	return &Error{Kind: resilience.KindRefused, Reason: reason, Err: cause}
}

// unsent is why the context of a publish ended whose message never went out.
type unsent struct{ cause error }

func (e *unsent) Error() string { return "the message has not gone out: " + e.cause.Error() }
func (e *unsent) Unwrap() error { return e.cause }

// Unsent returns cause, for which the context of a publish ended, as the error of a
// message that has not gone out and that will not: no broker has it.
func Unsent(cause error) error { return &unsent{cause} }

// Reached reports whether a broker may have the message whose publish ended with
// err, nil for one that was confirmed. Nobody has a message that found no
// connection, or none that was signed in, or that is Unsent.
func Reached(err error) bool {
	var (
		never *unsent
		known *Error
	)
	switch {
	case errors.As(err, &never):
		return false
	case errors.As(err, &known):
		return known.Kind != resilience.KindConnect && known.Kind != resilience.KindTLS && known.Reason != ReasonSignIn
	}
	return true
}

// Taken reports whether a broker may have the message whose publish ended with err, as
// Reached does, but not for one that the broker refused and keeps nothing of. Who sends
// a message again without an end has to know that.
func Taken(err error) bool {
	if known := (*Error)(nil); errors.As(err, &known) && known.Kind == resilience.KindRefused && !known.Kept {
		return false
	}
	return Reached(err)
}

// Failed returns the error for a message that failed with cause at stage: an
// error of Unsent, or an *Error, that cause holds already, the cause of ctx when
// ctx has ended, or an *Error with the kind that the cause says. It returns nil
// without a cause.
func Failed(ctx context.Context, cause error, stage resilience.Stage) error {
	var (
		never *unsent
		known *Error
	)
	switch {
	case cause == nil:
		return nil
	case errors.As(cause, &never):
		return never
	case errors.As(cause, &known):
		return known
	case ctx.Err() != nil:
		return context.Cause(ctx)
	}
	return &Error{Kind: resilience.ClassifyStage(ctx, cause, stage), Err: cause}
}

// Reason is why a broker refuses a message, a sign-in or a client that consumes.
// Its text is what the client of the Node may read.
type Reason uint8

// Reasons. Those before ReasonReplicas are for good: the same message cannot
// succeed later.
const (
	ReasonNone Reason = iota
	// ReasonUnknownTopic is a topic that the broker does not have.
	ReasonUnknownTopic
	// ReasonNoStream is a subject that no stream takes, and ReasonOtherStream
	// one that another stream takes than messaging.stream.
	ReasonNoStream
	ReasonOtherStream
	// ReasonNotAllowed is a topic that the Node may not publish to.
	ReasonNotAllowed
	// ReasonTooLarge is a message over a limit of the broker.
	ReasonTooLarge
	// ReasonUnsupported is a broker without what a message needs, such as its quality
	// of service, retained messages, its compression or record headers, or without
	// what a client needs that consumes.
	ReasonUnsupported
	// ReasonInvalid is a message that the broker takes for invalid.
	ReasonInvalid
	// ReasonReplicas is too few in-sync replicas.
	ReasonReplicas
	// ReasonQuota is a quota or a limit of what the broker stores.
	ReasonQuota
	// ReasonBusy is a broker that cannot take a message now, such as one that has no
	// leader for it, or give one.
	ReasonBusy
	// ReasonSignIn is a sign-in that the broker refuses.
	ReasonSignIn

	// The reasons of a client that consumes (internal/gateway/ingress), beside
	// ReasonUnknownTopic and ReasonSignIn. Whoever runs the broker can end each of
	// them, so the client tries again.

	// ReasonUnknownStream is a stream that the broker does not have.
	ReasonUnknownStream
	// ReasonNotReadable is a topic or a group that the Node may not read.
	ReasonNotReadable
	// ReasonConsumer is a durable consumer that the Node cannot use, and
	// ReasonNoSharing a broker without shared subscriptions at QoS 1.
	ReasonConsumer
	ReasonNoSharing
	// ReasonBatch is a batch of records that does not fit the memory of the
	// source, and ReasonDamaged one that is not what its producer sent.
	ReasonBatch
	ReasonDamaged
	numReasons
)

func (r Reason) final() bool { return r != ReasonNone && r < ReasonReplicas }

// String returns the reason in words that never vary. They name neither the
// topic nor anything that the broker said.
func (r Reason) String() string {
	switch r {
	case ReasonUnknownTopic:
		return "the broker has no such topic"
	case ReasonNoStream:
		return "no stream takes this subject"
	case ReasonOtherStream:
		return "another stream takes this subject"
	case ReasonNotAllowed:
		return "the Node may not publish to this topic"
	case ReasonTooLarge:
		return "the message is larger than the broker takes"
	case ReasonUnsupported:
		return "the broker does not support what this needs"
	case ReasonInvalid:
		return "the broker takes no such message"
	case ReasonReplicas:
		return "too few replicas are in sync"
	case ReasonQuota:
		return "a quota of the broker is used up"
	case ReasonBusy:
		return "the broker cannot do this now"
	case ReasonSignIn:
		return "the broker refused the sign-in of the Node"
	case ReasonUnknownStream:
		return "the broker has no such stream"
	case ReasonNotReadable:
		return "the Node may not read this topic or join this group"
	case ReasonConsumer:
		return "the broker has a consumer of this name that the Node cannot use"
	case ReasonNoSharing:
		return "the broker has no shared subscriptions with quality of service 1"
	case ReasonBatch:
		return "a batch of records does not fit maxFetchBytes"
	case ReasonDamaged:
		return "a batch of records is damaged"
	case ReasonNone, numReasons:
	}
	return ""
}
