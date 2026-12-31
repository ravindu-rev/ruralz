// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// errNoBody is why a Policy that reads a response body whole cannot decide on a
// GraphQL subscription.
var errNoBody = errors.New("executor: the events of a subscription are no response body")

// Admit has an operation that a session carries pass the rate limits and quotas
// of its Route, as a request does in onRequestHeaders: the Policies of that Phase
// that charge the State Store, in the round trips they would share there. What the
// others of the Phase decide holds for the session, its authentication before
// all, so none of them runs once more, and nobody asks again whether one that
// authenticates did. Admit returns the response that refuses the operation, nil to
// go on.
func (r *Run) Admit(ctx context.Context) *filter.Response {
	const ph = phase.OnRequestHeaders
	if r.chain == nil {
		return nil
	}
	list := r.chain.Client[ph]
	for i := 0; i < len(list); {
		j := i
		for j < len(list) && batched(list[j], ph) {
			j++
		}
		if j == i {
			i++
			continue
		}
		if resp := r.batch(ctx, ph, list[i:j]); resp != nil {
			return r.shortCircuit(resp)
		}
		i = j
	}
	return nil
}

// Settle is Log for an operation that a session carries. onLog runs once, when
// the session closes, so of the operation it sees no more than the Policies that
// charge the State Store must: a quota settles what the operation reserved. What
// follows onLog is as in Log. The caller calls it once, when the operation is
// over; later calls do nothing.
func (r *Run) Settle(ctx context.Context) {
	r.end(ctx, func(p *snapshot.Policy) bool { return p.Consumptive != nil })
}

// BeginSubscription implements snapshot.LegHooks. A spec.when has read the exchange as
// it is in onResponse, and the Forwarder goes on with the request.
func (r *Run) BeginSubscription(ctx context.Context) *filter.Response {
	if r.chain == nil {
		return nil
	}
	gen := r.bodiless(ctx, r.chain.Client[phase.OnResponse], phase.OnResponse)
	r.rs.Enter(nil, phase.OnRoute, nil)
	return gen
}

// bodiless has each Policy of list that reads a response body whole, and that its
// spec.when does not leave out, fail in ph, where it would read one, because the request
// opens a subscription. It returns the response of the first closed one: 502 RZ-RT-012,
// whatever the class of the Policy, since the fault is not its own. An open one misses no
// other Phase, since nothing keeps it from deciding in those.
//
// What a spec.when reads of the response is not there before a leg has run, and what
// comes then depends on the form of the answer that the client chose. So one that reads
// any of it leaves no subscription out.
func (c *cursor) bodiless(ctx context.Context, list []*snapshot.Policy, ph phase.Phase) *filter.Response {
	had := len(c.failed)
	defer func() { c.failed = c.failed[:had] }()
	for _, p := range list {
		if !p.ReadsResponse || c.isFailed(p) {
			continue
		}
		if p.When == nil || p.When.Refs().Vars&expr.VarResponse == 0 {
			if run, _ := c.admit(ctx, p, ph); !run {
				continue
			}
		}
		_, span := c.e.startSpan(ctx, p, ph)
		if v, gen := c.fail(ctx, p, ph, filter.Undecided(CodeResponseFailed, errNoBody), span, false); v == replace {
			return gen
		}
	}
	return nil
}

// Events implements snapshot.LegHooks.
func (r *Run) Events(leg *snapshot.LegStream, codec stream.Codec) (*stream.Stream, error) {
	s := r.subscribe(leg, nil, nil)
	if s == nil {
		return nil, nil
	}
	return r.rs.OpenStream(s, codec)
}
