// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package wire

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// ErrUnsent is the error for a message of which nothing went out before its
// connection took no more.
var ErrUnsent = errors.New("the message did not go out")

// errSlow is the cause of an exchange that ran past Connection.ConnectTimeout.
var errSlow = errors.New("the broker did not answer in time")

// Deliver sends the parts of a message, which hold keeps until they are written,
// and waits for answer, or without one until they are written. It returns what
// answer says, the cause of ctx or an error of kind reset when the connection
// ends. Before the message had its turn the one is messaging.Unsent, and the other
// ErrUnsent. taken says that the broker may have the message.
func (c *Conn) Deliver(ctx context.Context, hold *Hold, answer <-chan error, parts ...[]byte) (taken bool, err error) {
	hold.Add()
	f := c.Send(hold.Done, parts...)
	written := f.sent
	if answer != nil {
		written = nil
	}
	select {
	case err := <-answer:
		return !c.Withdraw(f), err
	case <-written:
		return true, nil
	case <-ctx.Done():
	case <-c.done:
	}
	taken = !c.Withdraw(f)
	select {
	// What came before the end counts.
	case err := <-answer:
		return taken, err
	case <-written:
		return true, nil
	default:
	}
	switch {
	case ctx.Err() != nil && !taken:
		return false, messaging.Unsent(context.Cause(ctx))
	case ctx.Err() != nil:
		return true, context.Cause(ctx)
	case !taken:
		return false, ErrUnsent
	}
	return true, Broken(c.Err())
}

// Broken is the error for a message that was under way on a connection that
// ended with cause.
func Broken(cause error) *messaging.Error {
	return &messaging.Error{Kind: resilience.KindReset, Err: cause}
}

// Exchange runs f, which speaks over a connection on which the client is not
// signed in yet. When ctx ends or Connection.ConnectTimeout has passed, it calls
// cut, which has to end the connection and so f. The error is the cause of ctx,
// or an *messaging.Error: the one that f returned, or else one of kind connect,
// also for a panic in f.
func Exchange(ctx context.Context, c *messaging.Connection, cut func(cause error), f func() error) error {
	bounded, free := Within(ctx, c.Clock, c.ConnectTimeout, errSlow)
	defer free()
	stop := context.AfterFunc(bounded, func() { cut(context.Cause(bounded)) })
	err := c.Try(f)
	if stop() && err == nil {
		return nil
	}
	switch {
	case ctx.Err() != nil:
		return context.Cause(ctx)
	case bounded.Err() != nil:
		err = context.Cause(bounded)
	}
	return messaging.Failed(ctx, err, resilience.StageDial)
}
