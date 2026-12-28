// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package estimate counts tokens on the Node, before a provider has said
// how many there are: the estimated input E of a request, which a Token
// Budget reserves, and the output of a stream, which the streaming guard
// watches (docs/architecture/06-ai-llm-gateway.md "Authoritative usage and
// estimates", "Streaming guard"). It counts as the o200k_base encoding does
// and scales the count by the tokenEstimate ratio of the provider. Nothing
// is ever billed by these counts.
package estimate

import "github.com/ravindu-rev/ruralz/internal/clock"

// Estimator counts tokens. Any number of requests use one at once.
type Estimator struct {
	clock      clock.Clock
	vocabulary *vocabulary
	classes    *classes
}

// New loads the encoding, which takes about 30 ms and 16 MB that stay in
// use, so a process loads it once, and only when it has tokens to count.
// The clock measures the CPU budget of each request.
func New(c clock.Clock) (*Estimator, error) {
	v, err := loadVocabulary()
	if err != nil {
		return nil, err
	}
	return &Estimator{clock: c, vocabulary: v, classes: newClasses()}, nil
}

// Count returns how many tokens of o200k_base all of text is, before any
// ratio: what ruralz ai calibrate divides a provider's own count by. A
// piece over 1 KiB counts as in an estimate, so the ratio fits it.
func (e *Estimator) Count(text []byte) int64 {
	c := newCounter(e.vocabulary, e.classes)
	c.write(text)
	c.flush()
	return One.tokens(c.units)
}

// Error refuses a request or ends a stream because of a count.
type Error struct{ code, message string }

func (e *Error) Error() string { return e.message }

// Code returns the registered error code that the client gets.
func (e *Error) Code() string { return e.code }

// Errors of Input and Guard.
var (
	// ErrInput refuses a request whose estimated input exceeds
	// limits.maxInputTokens.
	ErrInput = &Error{"RZ-AI-003", "the estimated input exceeds limits.maxInputTokens"}
	// ErrReference refuses a request that only refers to a part of its input
	// where a Token Budget has to reserve for it and no
	// limits.maxInputTokens bounds it.
	ErrReference = &Error{"RZ-AI-002", "a part by reference has no size to reserve for, and the model sets no limits.maxInputTokens"}
	// ErrOutput ends a stream whose output passed the cap C by more than the
	// tolerance of the streaming guard.
	ErrOutput = &Error{"RZ-AI-008", "the streamed output passed its cap by more than 10%"}
)
