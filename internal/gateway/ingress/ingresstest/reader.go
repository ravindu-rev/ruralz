// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package ingresstest

import (
	"context"
	"slices"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// Reader is an open consumer whose Work does what the test says. The tests of Run
// read with it, and so can those of one protocol and those with a real broker.
type Reader = reader

// Item is a message that Work has until the test calls End.
type Item = item

// Read opens the consumer of b, which is closed at the end of the test. Of b it
// needs Open, Subscription and Clock.
func Read(t *testing.T, b *Bench) *Reader {
	t.Helper()
	return open(t, b)
}

// Pass waits until ok; what says in words what the consumer should be.
func (r *reader) Pass(t *testing.T, what string, ok func() bool) {
	t.Helper()
	r.pass(t, what, ok)
}

// State waits until the consumer is in a state for which ok holds, and returns
// it.
func (r *reader) State(t *testing.T, what string, ok func(s messaging.State) bool) messaging.State {
	t.Helper()
	return r.state(t, what, ok)
}

// States returns all that the consumer has told of its state.
func (r *reader) States() []messaging.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.states)
}

// Connected waits until the consumer takes messages.
func (r *reader) Connected(t *testing.T) {
	t.Helper()
	r.connected(t)
}

// Away waits until the consumer takes none, and returns why.
func (r *reader) Away(t *testing.T) *messaging.Error {
	t.Helper()
	return r.state(t, "away", func(s messaging.State) bool { return s.Err != nil }).Err
}

// Next returns the next message that Work gets.
func (r *reader) Next(t *testing.T) *Item {
	t.Helper()
	return r.next(t)
}

// Some returns the next n messages that Work gets.
func (r *reader) Some(t *testing.T, n int) []*Item {
	t.Helper()
	return r.some(t, n)
}

// None fails the test if Work gets another message.
func (r *reader) None(t *testing.T, when string) {
	t.Helper()
	r.none(t, when)
}

// Closing closes the consumer beside the test. The channel is closed once Close
// has returned.
func (r *reader) Closing(ctx context.Context) <-chan struct{} { return r.closing(ctx) }

// End makes Work return.
func (i *item) End(done bool) { i.end(done) }

// Stopped reports whether the consumer wants the message back.
func (i *item) Stopped() bool { return i.stopped() }

// Cut is closed when the consumer waits for Work no longer.
func (i *item) Cut() <-chan struct{} { return i.ctx.Done() }

// Values returns the values of the messages in order.
func Values(items []*Item) []string { return values(items) }
