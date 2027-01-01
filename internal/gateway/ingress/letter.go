// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingress

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Letters publishes the poison messages of event sources as dead letters
// (docs/architecture/07-multi-protocol.md "How a message ends"). It is safe for
// concurrent use.
type Letters interface {
	// Send publishes a poison message to the Upstream onPoison.upstream of its source
	// and returns once that has confirmed it, or has not. It takes the snapshot that is
	// current when it begins, runs no Policy and needs no in-flight unit.
	//
	// The caller has the bytes of the message reserved in the buffer budget, and Hold
	// of the Letter keeps them so. A letter whose ctx ends is cut off.
	Send(ctx context.Context, l *Letter) LetterEnding
}

// Letter is a poison message of an event source.
type Letter struct {
	// Arrival is its last attempt, so Attempt says how many it had. That is none for a
	// message that was poison before its first one.
	*Arrival
	// Ending is how that one went, or why there was none.
	Ending Ending
	// Hold keeps the bytes of the message reserved until release is called, once. The
	// client of the broker that gets the letter may still read them when Send has
	// returned.
	Hold func() (release func())
	// Take, where it is set, takes the letter in the place of a broker: its Upstream makes
	// the message that it would publish and sends nothing. The letter is through then.
	Take func(t *Taken)
}

// Taken is a dead letter that goes to no broker.
type Taken struct {
	// Upstream is the one that the letter is for, and Protocol that of its brokers.
	Upstream string
	Protocol v1alpha1.UpstreamProtocol
	// Message is what its client would get. Nobody changes it, at any time.
	Message *messaging.Message
}

// LetterEnding is how it went to publish a Letter.
type LetterEnding struct {
	Result LetterResult
	// Upstream is the one that the letter was for, and Err why that does not have it:
	// nil for LetterSent and LetterSuperseded. It is for the log of the process, since it
	// may hold words of a broker.
	Upstream string
	Err      error
	// Kind is the error kind of the last attempt to publish the letter, KindNone where
	// none failed, and Detail says in words of the Node what the broker refused it for or
	// which setting of the Upstream it could not be made by, "" for everything else.
	// Neither holds a word of a broker or anything that the message has.
	Kind   resilience.Kind
	Detail string
}

// LetterResult is what becomes of a Letter.
type LetterResult uint8

// Results of a letter.
const (
	// LetterSent is a letter that its Upstream has confirmed, or that Take has.
	LetterSent LetterResult = iota + 1
	// LetterHeld is one that the Upstream cannot take for now, or that nobody gave an
	// answer for. The same letter may succeed later.
	LetterHeld
	// LetterRefused is one that cannot succeed as it is: its broker refused it for good,
	// or an expression of the Upstream failed.
	LetterRefused
	// LetterSuperseded is one that was not sent, since the snapshot does not have the
	// source as the arrival fits it, or has something else for its poison messages.
	LetterSuperseded
)
