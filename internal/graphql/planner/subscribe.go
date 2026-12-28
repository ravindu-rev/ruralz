// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package planner

import (
	"context"
	"errors"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

var (
	errNoSubscriptions = errors.New("the subgraph has no way for subscriptions")
	errEmpty           = errors.New("there is no error among them")
)

// Errors is the error of a subscription that the subgraph has ended with
// errors of its own. List is a JSON list of them: as the subgraph sent it where
// a Leg returns the error, and as the client gets it where Call.Subscribe does.
type Errors struct{ List []byte }

// Error returns that there are some. They are in the words of the subgraph.
func (*Errors) Error() string { return "the subgraph has ended the subscription with errors" }

// Subscribe runs a subscription. It opens one at the subgraph by the Leg, and
// calls next with a result for each event, as Resolve makes one for a query:
// the errors of the event come first in it, then those of what other subgraphs
// add. It takes the next event once next has returned. The slot of r is free by
// then, so a client that takes its results slowly holds back nobody but
// itself.
//
// The bytes of each result are taken from b, a graphql.NewEventBudget that is
// for them alone, and b is freed once next has returned. So it is when
// Subscribe returns, or panics, but for the list of an *Errors, for which the
// caller frees it.
//
// Subscribe returns once the subscription is over: with nil where the subgraph
// has completed it, with an *Errors where that has ended it with errors, and
// with any other error of the Leg as it is. Where the subscription was ended on
// this side, it is the error of ctx, the first of next, that of the Memory of
// b, or a *graphql.Error: of the code of b for a result with more bytes than b
// has, and of graphql.CodeResult for an event that is no GraphQL result or has
// data that the answers of others do not fit to.
func (c *Call) Subscribe(ctx context.Context, r *Resolver, b *graphql.Budget, next func(*Result) error) error {
	if c.opening == nil {
		return errNoSubscription
	}
	subscribe := c.planner.legs[c.opening.from.graph].Subscribe
	if subscribe == nil {
		return fmt.Errorf("subgraph %q: %w", c.nameOf(c.opening.from), errNoSubscriptions)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var over error
	err := subscribe(ctx, c.opening.request(c.variables), func(event []byte) error {
		if over == nil {
			over = c.event(ctx, r, event, b, next)
		}
		return over
	})
	if over != nil {
		return over
	}
	if last := (*Errors)(nil); errors.As(err, &last) {
		return c.last(last.List, b)
	}
	return err
}

// event calls next with the result for an event, the JSON object of a GraphQL
// result.
func (c *Call) event(ctx context.Context, r *Resolver, event []byte, b *graphql.Budget, next func(*Result) error) error {
	got, err := resultIn(event)
	if err != nil {
		return &graphql.Error{Code: graphql.CodeResult, Message: messageEvent, Cause: err}
	}
	made, err := c.result(ctx, r, &got, b)
	if err != nil {
		return err
	}
	defer b.Free()
	return next(made)
}

// last returns the *Errors for the client of a subscription that ends with the
// errors in list.
func (c *Call) last(list []byte, b *graphql.Budget) error {
	err := jsonval.Validate(list, reading())
	list = trimmed(list)
	switch {
	case err != nil:
	case !isList(list):
		err = errNoErrors
	case len(within(list)) == 0:
		err = errEmpty
	default:
	}
	if err != nil {
		return &graphql.Error{Code: graphql.CodeResult, Message: messageErrors, Cause: err}
	}
	h := newHeld(c, b)
	h.text("[")
	h.reported(list, c.opening.from)
	h.text("]")
	made, err := h.end()
	if err != nil {
		b.Free()
		return err
	}
	return &Errors{List: made.Text}
}
