// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"maps"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

// Config is what a PassThrough is made of.
type Config struct {
	// Route is the Route's metadata.name.
	Route string
	// Forward sends the request that an operation became to one of the Route's
	// Upstreams.
	Forward Sender
	// Policies are the validation.graphql Policies of the Route's chain. One
	// without a Filter, whose Build failed, is passed over.
	Policies []*snapshot.Policy
	// Store has the documents that clients of the Node have registered; nil
	// registers none.
	Store gql.Store
	// Engine is that of the Node, nil for one that serves no GraphQL, and Sockets has
	// the connections that the subscriptions take to an Upstream.
	Engine  *Engine
	Sockets *websocket.Engine
	// Limits are the snapshot's effective limits.
	Limits snapshot.Limits
}

// PassThrough serves the requests of a Route that hands the operations of its
// clients to a graphql Upstream, whole and one by one: as its Decoder it reads
// and checks each, and as its Forwarder it sends what the Policies have left of
// it. It is immutable and safe for concurrent use.
type PassThrough struct {
	reader
	forward Sender
}

var (
	_ snapshot.Decoder   = (*PassThrough)(nil)
	_ snapshot.Forwarder = (*PassThrough)(nil)
	_ snapshot.Cacheable = (*PassThrough)(nil)
)

// NewPassThrough returns the PassThrough of a Route. Its error is a Policy whose
// Filter is none of validation.graphql's, a fault of the caller.
func NewPassThrough(c Config) (*PassThrough, error) {
	r, err := newReader(c.Policies, c.Store, nil, feedsOf(c.Engine, c.Route, c.Sockets, &c.Limits))
	if err != nil {
		return nil, err
	}
	return &PassThrough{reader: r, forward: c.Forward}, nil
}

// Recheck implements snapshot.Cacheable. The kept request goes on the leg of an
// Upstream as it is, but for the Accept field of a client that took events alone
// (inJSON), so nothing of it is left once its operation has passed.
func (p *PassThrough) Recheck(_ context.Context, x filter.Exchange) (any, error) {
	r, err := p.readmit(x)
	if err != nil {
		return nil, err
	}
	r.free()
	if h := x.Message().Header(); gql.OnlyEvents(h["Accept"]) {
		h["Accept"] = []string{accepted}
	}
	return nil, nil
}

// Forward implements snapshot.Forwarder: it ends the checks of the operation and
// sends the request, a GET as a GET and a POST as a POST, but for a subscription, which
// the Node opens itself. What goes to the Upstream is the normalized request as the
// Policies have left it, read once more where they changed it, and beside it the
// parameters that they wrote into the query string. Whatever else the client sent there
// stays behind. The request of a client that takes events alone asks for JSON (inJSON).
func (p *PassThrough) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	u, err := p.run(ctx, o)
	if err != nil {
		return inWords(o, err)
	}
	return u, nil
}

// run has the operation of the request of o run, and returns the response or why there is
// none.
func (p *PassThrough) run(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	r, err := decoded(o)
	switch {
	case err != nil:
		return nil, err
	case r.live:
		return p.feeds.respond(ctx, p.silence(o.X), func(ctx context.Context, t taker) { p.subscribe(ctx, o, t) })
	}
	if err := p.settle(ctx, o); err != nil {
		return nil, err
	}
	return p.forward.ForwardTo(ctx, inJSON(o), upstream.Target{})
}

// inJSON returns o with a request for a result in JSON, in no content coding, where the
// client takes events alone: a service may have none for a query or a mutation, and the
// Node reads the result to put it into one (InEvents).
func inJSON(o *snapshot.Outbound) *snapshot.Outbound {
	h := o.X.Header()
	if !gql.OnlyEvents(h["Accept"]) {
		return o
	}
	h = maps.Clone(h)
	h["Accept"] = []string{accepted}
	own := *o
	own.X, own.Readable = &outgoing{Exchange: o.X, header: h}, true
	return &own
}

// answer has one of the Route's Upstreams answer the query or the mutation that the
// request of o has on a session, for t.
func (p *PassThrough) answer(ctx context.Context, o *snapshot.Outbound, t *operation) {
	if err := p.settle(ctx, o); err != nil {
		t.refused(ctx, err)
		return
	}
	u, err := p.forward.ForwardTo(ctx, o, upstream.Target{})
	if err == nil {
		err = t.answered(ctx, u)
	}
	t.over(ctx, err)
}

// settle ends the checks and makes the request what its leg sends, a subscription too. Of
// what goes out, the Upstream may get a query twice, whatever its method.
func (p *PassThrough) settle(ctx context.Context, o *snapshot.Outbound) error {
	x := o.X
	r, err := decoded(o)
	if err != nil {
		return err
	}
	if err := r.admission.Settle(ctx, p.store); err != nil {
		return err
	}
	beside, err := r.beside(o)
	if err != nil {
		return err
	}
	b, err := x.Message().Body(ctx)
	if err != nil {
		return err
	}
	if r.get && !r.live {
		of, err := r.reread(b, x)
		if err != nil {
			return err
		}
		defer of.Free()
		o.Idempotency = idempotencyOf(of.Type())
		return r.toQuery(ctx, x, of, beside)
	}
	typ, err := r.sendBody(ctx, x, b, beside)
	o.Idempotency = idempotencyOf(typ)
	return err
}

// idempotencyOf returns whether a service may get an operation of the type typ twice, one
// after the other or at the same time: a query alone.
func idempotencyOf(typ syntax.OperationType) snapshot.Idempotency {
	return snapshot.IdempotentIf(typ == syntax.Query)
}

// sendBody makes a POST of the normalized request b, with beside as its query
// string, and returns the type of its operation. b goes as it is unless a Policy changed
// it.
func (r *request) sendBody(ctx context.Context, x filter.Exchange, b []byte, beside string) (syntax.OperationType, error) {
	m := x.Message()
	if !r.get {
		if err := gql.CheckPost(m.Header(), m.RawQuery()); err != nil {
			return "", err
		}
	}
	typ := r.typ
	if r.changed(b) {
		var err error
		if typ, err = r.rewrite(ctx, x, b); err != nil {
			return "", err
		}
	}
	m.SetRawQuery(beside)
	return typ, nil
}

// rewrite puts the normalized form of the request b, which a Policy wrote, in its
// place, and returns the type of the operation there.
func (r *request) rewrite(ctx context.Context, x filter.Exchange, b []byte) (syntax.OperationType, error) {
	o, err := r.reread(b, x)
	if err != nil {
		return "", err
	}
	normalized, held, err := o.Body(x)
	typ := o.Type()
	// Nobody has a part of b any more once that goes.
	o.Free()
	if err != nil {
		return "", err
	}
	if err := x.Message().SetReservedBody(ctx, normalized, held); err != nil {
		x.Release(held)
		return "", err
	}
	return typ, nil
}
