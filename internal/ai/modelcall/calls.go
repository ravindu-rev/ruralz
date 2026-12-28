// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package modelcall

import (
	"context"
	"crypto/sha256"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// Limits are the limits of the Gateway that bound the memory of a call
// (docs/architecture/06-ai-llm-gateway.md "Memory of AI traffic"), in bytes.
type Limits struct {
	// RequestBody, ResponseBody and Chunk are limits.maxRequestBodyBytes,
	// limits.maxResponseBodyBytes and limits.maxChunkBytes.
	RequestBody, ResponseBody, Chunk int64
}

// Options are what all calls of one request share.
type Options struct {
	Limits Limits
	// Budgeted reports an ai.token-budget Policy in the effective chain of the
	// Route, whether or not its when lets it run.
	Budgeted bool
	// Composition reports a Route whose calls are steps of a composition, where
	// no request belongs to the whole Route.
	Composition bool
	// Accounts makes the calls beside the attempts. nil makes none.
	Accounts Accounts
	// Rewritten reports a Policy that may change the body of an answer in onResponse
	// or in onChunk and is none of Guards. It runs again on an answer of the Semantic
	// Cache, so what that keeps is the answer without it (Call.Copy).
	Rewritten bool
	// Guards is the digest of the Policies that inspect what the model reads and
	// writes: those of the type ai.guardrail and the plugin Policies of class
	// validation. The Semantic Cache keeps the answers apart that different ones have
	// let through.
	Guards [sha256.Size]byte
}

// Calls are the model calls of one request: what filter.Exchange.Protocol
// returns on an AI Route from the first onRequestBody Policy on.
type Calls struct {
	options Options
	calls   []*Call
	// beside are the records of the embedding and the moderation calls.
	beside []usage.Record
	// currencies are those in which a Token Budget has reserved.
	currencies []string
}

// New returns the Calls of a request, which has none yet.
func New(o Options) *Calls { return &Calls{options: o} }

// Of returns the model calls of the request that x is, and nil on a Route that
// makes none and in onRequestHeaders.
func Of(x filter.Exchange) *Calls {
	c, _ := x.Protocol().(*Calls)
	return c
}

// Add adds the call that a request makes of u. step is the name of the step of a
// composition that makes it, and "" for the ai Upstream of the Route itself.
func (c *Calls) Add(step string, u *Upstream) *Call {
	call := &Call{calls: c, step: step, upstream: u}
	c.calls = append(c.calls, call)
	return call
}

// One returns the call of a Route with an ai Upstream. It is nil on a Route with
// a composition, whose steps make calls that no Policy of the Route but
// ai.token-budget sees (docs/architecture/06-ai-llm-gateway.md "Several models
// in one Route"), and on a nil c.
func (c *Calls) One() *Call {
	if c == nil || c.options.Composition || len(c.calls) == 0 {
		return nil
	}
	return c.calls[0]
}

// LetGo drops what the calls keep of the body of the request, or with response of
// that of the answer, and gives back to b what is reserved for it. The data plane
// calls it before another body takes the place of that one (snapshot.Keeper): then
// nothing of the old one stays in memory until somebody asks for the new.
func (c *Calls) LetGo(b expr.Budget, response bool) {
	o := c.One()
	switch {
	case o == nil:
	case response:
		o.dropAnswer(b)
	default:
		o.dropRequest(b)
	}
}

// All returns every call, those of the steps in the order of the composition.
func (c *Calls) All() []*Call { return c.calls }

// Step returns the call of the step with the name, and nil without one.
func (c *Calls) Step(name string) *Call {
	i := slices.IndexFunc(c.calls, func(o *Call) bool { return o.step == name })
	if i < 0 {
		return nil
	}
	return c.calls[i]
}

// Limits returns the limits of the Gateway that hold for the calls.
func (c *Calls) Limits() Limits { return c.options.Limits }

// Budgeted reports an ai.token-budget Policy on the Route.
func (c *Calls) Budgeted() bool { return c.options.Budgeted }

// Rewritten and Guards return those of the Options.
func (c *Calls) Rewritten() bool { return c.options.Rewritten }

// Guards returns the digest of the Policies that inspect the calls.
func (c *Calls) Guards() [sha256.Size]byte { return c.options.Guards }

// Streamed reports a request that asks for a stream, which counts toward the
// share of long-lived operations.
func (c *Calls) Streamed() bool {
	o := c.One()
	return o != nil && o.Streamed()
}

// ListsModels reports a request that asks for nothing but the list of models, which
// uses no tokens and costs nothing: each of its calls does, or is a step of a
// composition that can call no model.
func (c *Calls) ListsModels() bool {
	return c != nil && len(c.calls) > 0 && !slices.ContainsFunc(c.calls, func(o *Call) bool { return !o.listsModels() })
}

// Tokens returns R, what a Token Budget in tokens reserves for the whole
// request: E and C of every call
// (docs/architecture/06-ai-llm-gateway.md "Token Budget"). It is never more than
// a budget holds, 2^53 - 1.
func (c *Calls) Tokens() int64 {
	sum := int64(0)
	for _, o := range c.calls {
		sum = min(sum+o.share.Tokens(), jsonval.MaxSafeInteger)
	}
	return sum
}

// Cost returns R in the currency, for a Token Budget that holds money: for each
// call that of its dearest candidate
// (docs/architecture/06-ai-llm-gateway.md "Shared and currency budgets"). It is
// false where a candidate has no price in the currency, which validation refuses
// (RZ-CFG-056): the budget cannot decide then.
func (c *Calls) Cost(currency string) (price.Cost, bool) {
	var sum price.Cost
	for _, o := range c.calls {
		cost, ok := o.share.Cost(currency)
		if !ok {
			return price.Cost{}, false
		}
		sum = sum.Add(cost)
	}
	return sum, true
}

// Reserved records that a Token Budget holds a reservation for the request in
// the currency, so that the Semantic Cache knows in which one a stored
// completion needs a cost (Currencies).
func (c *Calls) Reserved(currency string) {
	if !slices.Contains(c.currencies, currency) {
		c.currencies = append(c.currencies, currency)
	}
}

// Currencies returns the currencies of Reserved.
func (c *Calls) Currencies() []string { return c.currencies }

// Charge returns what the request has used of a Token Budget in tokens, once its
// attempts have ended, in onLog: the sum over them, each charged against the
// share of its own call, and for a stored completion under chargeHits its usage
// (docs/architecture/06-ai-llm-gateway.md "Settlement").
func (c *Calls) Charge() int64 {
	sum := int64(0)
	for _, o := range c.calls {
		reserved := o.share.Tokens()
		for _, a := range o.attempts {
			sum = min(sum+a.outcome().Charge(reserved, a.Usage.Tokens()), jsonval.MaxSafeInteger)
		}
		if o.hit != nil && o.hit.Charge {
			sum = min(sum+o.hit.Usage.Tokens(), jsonval.MaxSafeInteger)
		}
	}
	return sum
}

// ChargeCost is Charge for a Token Budget in the currency. An attempt whose usage
// has no cost in the currency is charged what was reserved, as one that lost its
// usage: nothing says what it cost.
func (c *Calls) ChargeCost(currency string) price.Cost {
	var sum price.Cost
	for _, o := range c.calls {
		reserved, _ := o.share.Cost(currency)
		for _, a := range o.attempts {
			outcome, used := a.outcome(), a.Cost
			if a.Currency != currency {
				used = price.Cost{}
				if a.Usage != (ai.Usage{}) {
					outcome = ai.OutcomeUsageLost
				}
			}
			sum = sum.Add(price.Charge(outcome, reserved, used))
		}
		if h := o.hit; h != nil && h.Charge && h.Currency == currency {
			sum = sum.Add(h.Cost)
		}
	}
	return sum
}

// Records returns the usage records of the request, once its attempts have
// ended, in onLog or after it: one for each call that has named a model, and one
// for each embedding and moderation call.
func (c *Calls) Records() []usage.Record {
	records := make([]usage.Record, 0, len(c.calls)+len(c.beside))
	for _, o := range c.calls {
		if o.model != nil {
			records = append(records, o.Record())
		}
	}
	return append(records, c.beside...)
}

// Moderate asks the provider account that m names whether it would flag the
// texts, and leaves a usage record of the call. An error says that there is no
// answer: it has the code RZ-AI-014, but for filter.ErrBudget, which every
// Policy returns as it is, and the end of ctx.
func (c *Calls) Moderate(ctx context.Context, x filter.Exchange, m Moderation) (flagged bool, err error) {
	if c.options.Accounts == nil {
		return false, errNoAccounts
	}
	flagged, attempt, err := c.options.Accounts.Moderate(ctx, x, m)
	c.note(attempt, m.Settled)
	return flagged, err
}

// Embed asks the provider account that e names for the vectors of the texts, one
// for each in their order, and leaves a usage record of the call. Its errors are
// those of Moderate, and match ErrTooLong where the provider refuses a text as too
// long.
func (c *Calls) Embed(ctx context.Context, x filter.Exchange, e Embedding) (vectors [][]float32, err error) {
	if c.options.Accounts == nil {
		return nil, errNoAccounts
	}
	vectors, attempt, err := c.options.Accounts.Embed(ctx, x, e)
	c.note(attempt, e.Settled)
	return vectors, err
}

// note keeps the record of a call beside the attempts, if one was sent, and tells
// the Policy that has made it.
func (c *Calls) note(a *usage.Attempt, settled func(*usage.Attempt)) {
	if a == nil {
		return
	}
	c.beside = append(c.beside, usage.Record{Attempts: []usage.Attempt{*a}})
	if settled != nil {
		settled(a)
	}
}

// Problem returns the body with which the Node itself answers the request, and
// the header fields that go with it: the problem document p in the shape in which
// the API of the client has its errors
// (docs/architecture/06-ai-llm-gateway.md "Error answers"), or as it is on a Route
// with a composition, whose client speaks no such API. The media type is
// problem.ContentType either way.
func (c *Calls) Problem(p problem.Problem) (extra http.Header, body []byte) {
	if o := c.One(); o != nil {
		return o.endpoint.Problem(p, o.refused)
	}
	return nil, problem.Append(nil, p)
}
