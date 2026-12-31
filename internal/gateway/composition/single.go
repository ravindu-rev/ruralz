// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Single describes a Composition of one leg whose request somebody else words and
// whose answer somebody else reads, as the fixed operation of a GraphQL Route
// (docs/architecture/07-multi-protocol.md "Fixed operations"). The leg runs,
// fails and answers as the one step of a composition that merges does.
type Single struct {
	// Route is the Route's metadata.name, for errors and logs.
	Route string
	// Leg sends the request to one of the Route's Upstreams. Its error fails the
	// request with its code, RZ-RT-015 without one.
	Leg Leg
	// Method and Path are those of the request, which has no query.
	Method, Path string
	// Read returns the answer in the body of a 2xx response that is JSON by its
	// Content-Type, and reserves what it takes beside that in b first. The error of b
	// fails the request with RZ-RT-004, and any other with RZ-RT-015.
	Read func(body []byte, b jsonval.Budget) (Answer, error)
	// NoStore is set for an answer that must not be given to another request, as that
	// of a mutation: it goes out with Cache-Control: no-store and no other field on
	// caching, whatever the response to the leg says.
	NoStore bool
	// Limits are the snapshot's effective limits.
	Limits snapshot.Limits
}

// Answer is what the client of a Single gets.
type Answer struct {
	// Value is the JSON text of the response body: a part of the body that was
	// read, or a text of its own, for which Held bytes stay reserved.
	Value []byte
	Held  int64
	// Partial says that something the client asked for is missing, of which the
	// response tells in ruralz-partial: true.
	Partial bool
}

// Single returns the Composition of s.
func (e *Engine) Single(s Single) *Composition {
	limit := s.Limits.MaxResponseBodyBytes
	return &Composition{
		e: e, route: s.Route, read: s.Read, noStore: s.NoStore, maxResponse: limit,
		steps: []step{{leg: s.Leg, method: s.Method, path: s.Path, hasQuery: true, maxBody: limit, merges: true}},
	}
}

// single runs the one leg and answers with what was read of its response, under
// the header fields of a merged one.
func (r *run) single(ctx context.Context) (*snapshot.UpstreamResponse, error) {
	r.exec(ctx, 0)
	res := &r.res[0]
	if res.failed {
		return r.failure(0)
	}
	held := &heldBody{data: res.answer.Value}
	held.acct.Bind(r.c.e.budget, body.Gate, r.o.Stripe)
	if own := res.answer.Held; own > 0 {
		// The body that was read is of no more use.
		if err := res.acct.Move(own, &held.acct); err != nil {
			return nil, r.composite(errcode.Wrap(CodeBudget, err))
		}
	} else {
		held.buf, res.buf, res.data = res.buf, nil, nil
	}
	r.partial = res.answer.Partial
	steps := []int{0}
	if r.c.noStore {
		steps = nil // a response that is made of no step is no-store (SetCaching)
	}
	return r.response(steps, held), nil
}
