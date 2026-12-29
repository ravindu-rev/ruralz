// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/planner"
)

// checked is what the operation of a request is on a supergraph. The checks of the
// Policies go by it (gql.Schema), and what the request becomes is taken from its
// budget, whose memory is the request's.
type checked struct {
	on     *Supergraph
	budget *gql.Budget
	// of is the operation that was read last, and valid what it is by the schema, nil
	// where refusal says that it is not valid there.
	of      *gql.Operation
	valid   *planner.Operation
	refusal error
}

var _ gql.Schema = (*checked)(nil)

// checker returns the checked of one request, which holds what it takes in m.
func (s *Supergraph) checker(m gql.Memory) *checked {
	return &checked{on: s, budget: gql.NewBudget(gql.BudgetBytes(s.limits.MaxRequestBodyBytes), m)}
}

// read reads the operation o, and the values of its variables, by the schema that
// clients see. That they do not fit it is for Check to say, once o has passed what
// is asked of it without a schema: who sends a document that a Route does not trust
// learns nothing of the supergraph. The error is that of the memory.
func (c *checked) read(o *gql.Operation) error {
	c.free()
	valid, err := c.on.planner.Validate(o, o.Variables(), c.budget)
	if err == nil {
		c.of, c.valid = o, valid
		return nil
	}
	c.budget.Free()
	if e := (*gql.Error)(nil); !errors.As(err, &e) {
		return err
	}
	c.of, c.refusal = o, err
	return nil
}

// plan returns how the operation runs that has passed the last Check. What was read
// of it goes, and the budget holds what the run takes until free.
func (c *checked) plan(ctx context.Context) (*planner.Call, error) {
	valid := c.valid
	c.of, c.valid = nil, nil
	return valid.Plan(ctx)
}

// free forgets what the operation is on the supergraph and gives its memory back: the
// request knows c until its response has gone out.
func (c *checked) free() {
	c.of, c.valid, c.refusal = nil, nil, nil
	c.budget.Free()
}

// Check implements gql.Schema.
func (c *checked) Check(o *gql.Operation, l gql.Limits) error {
	if o != c.of {
		// A Policy has changed the request since.
		if err := c.read(o); err != nil {
			return err
		}
	}
	if c.refusal != nil {
		return c.refusal
	}
	return c.valid.Check(l)
}

// FederatedConfig is what a Federated is made of.
type FederatedConfig struct {
	// On is the supergraph of the Route.
	On *Supergraph
	// Policies and Store are those of a Config.
	Policies []*snapshot.Policy
	Store    gql.Store
}

// Federated serves the requests of a Route with a supergraph: as its Decoder it reads
// and checks the operation of each, and as its Forwarder it runs what the Policies
// have left of it across the subgraphs, and answers with one result. It is immutable
// and safe for concurrent use.
type Federated struct{ reader }

var (
	_ snapshot.Decoder   = (*Federated)(nil)
	_ snapshot.Composer  = (*Federated)(nil)
	_ snapshot.Cacheable = (*Federated)(nil)
)

// NewFederated returns the Federated of a Route. Its error is a Policy whose Filter
// is none of validation.graphql's, a fault of the caller.
func NewFederated(c FederatedConfig) (*Federated, error) {
	r, err := newReader(c.Policies, c.Store, c.On, c.On.feeds)
	if err != nil {
		return nil, err
	}
	return &Federated{r}, nil
}

// Composes implements snapshot.Composer.
func (*Federated) Composes() bool { return true }

// Recheck implements snapshot.Cacheable. The answer of the Route is made anew by a run
// of its Forwarder, which gets the operation from here in the place of Decode.
func (f *Federated) Recheck(_ context.Context, x filter.Exchange) (any, error) {
	r, err := f.readmit(x)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// Forward implements snapshot.Forwarder: it ends the checks of the operation, plans
// it unless the Node has a plan, and runs that. An operation that cannot run, or has
// no result, is answered in the words of GraphQL.
func (f *Federated) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	u, err := f.run(ctx, o)
	if err != nil {
		if u, err = inWords(o, err); err != nil {
			return nil, err
		}
	}
	u.Composed = true
	return u, nil
}

// run runs the operation of the request of o, and returns the response with its result or
// its events, or why there is none.
func (f *Federated) run(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	if r, err := decoded(o); err == nil && r.live {
		return f.feeds.respond(ctx, f.silence(o.X), func(ctx context.Context, t taker) { f.subscribe(ctx, o, t) })
	}
	u, err := f.resolve(ctx, o)
	f.feeds.refused(ctx, err)
	return u, err
}

// resolve is run for a query or a mutation.
func (f *Federated) resolve(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	graph, call, err := f.ready(ctx, o)
	if err != nil {
		return nil, err
	}
	// Nothing of the operation is in use once the result is there, and a client may
	// take that slowly.
	defer graph.free()
	u, err := f.on.resolve(ctx, o, call)
	if err != nil {
		return nil, err
	}
	u.Header["Content-Type"] = []string{gql.ResultMediaType(o.X.Header()["Accept"])}
	u.Header["Vary"] = varyOn(u.Header["Vary"], "Accept")
	return u, nil
}

// answer runs the query or the mutation that the request of o has on a session, on the
// supergraph of the Route for t.
func (f *Federated) answer(ctx context.Context, o *snapshot.Outbound, t *operation) {
	graph, call, err := f.ready(ctx, o)
	if err != nil {
		t.refused(ctx, err)
		return
	}
	defer graph.free()
	f.on.answer(ctx, o, call, t)
}

// ready ends the checks of the request of o and returns the call that it runs, with what
// its operation is on the supergraph, which the caller frees once the call is over. Its
// error says that the time of the request is over, whatever that has ended.
func (f *Federated) ready(ctx context.Context, o *snapshot.Outbound) (_ *checked, call *planner.Call, err error) {
	r, err := decoded(o)
	if err != nil {
		return nil, nil, err
	}
	if r.graph == nil {
		return nil, nil, errNotDecoded
	}
	defer func() {
		if call == nil {
			// Behind a fault too, or its plan would stay taken for all others.
			r.graph.free()
		}
	}()
	if call, err = f.settle(ctx, o, r); err != nil {
		if ctx.Err() != nil {
			err = expired(false)
		}
		return nil, nil, err
	}
	return r.graph, call, nil
}

// settle ends the checks of the request r of o and returns what it runs: the
// operation as the Policies have left it, read and checked once more where they
// changed it. A document registers once there is a plan for the operation.
//
// Nothing of the query string goes to a subgraph, whatever a Policy made of it, so one
// that changed a part of the request there is refused as on a pass-through Route. That
// of a GET becomes the normalized request, which the Response Cache keeps to ask for
// the same again.
func (f *Federated) settle(ctx context.Context, o *snapshot.Outbound, r *request) (*planner.Call, error) {
	if err := r.admission.CheckDefaults(); err != nil {
		return nil, err
	}
	x, of, beside := o.X, r.admission.Operation(), ""
	if !r.saved {
		var err error
		if beside, err = r.beside(o); err != nil {
			return nil, err
		}
		b, err := x.Message().Body(ctx)
		if err != nil {
			return nil, err
		}
		if r.changed(b) {
			if of, err = r.reread(b, x); err != nil {
				return nil, err
			}
			defer of.Free()
		}
	}
	call, err := r.graph.plan(ctx)
	if err != nil {
		return nil, err
	}
	if r.get && !r.live {
		if err := r.toQuery(ctx, x, of, beside); err != nil {
			return nil, err
		}
	}
	r.admission.Register(ctx, f.store)
	return call, nil
}

// varyOn returns the values lines of a Vary field with the field name beside them,
// unless they have it or say that no other request gets the response.
func varyOn(lines []string, name string) []string {
	for _, line := range lines {
		for part := range strings.SplitSeq(line, ",") {
			if part = strings.TrimSpace(part); part == "*" || strings.EqualFold(part, name) {
				return lines
			}
		}
	}
	return append(slices.Clip(lines), name)
}
