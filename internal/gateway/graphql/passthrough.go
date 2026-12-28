// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
)

// Config is what a PassThrough is made of.
type Config struct {
	// Forward sends the request that an operation became to one of the Route's
	// Upstreams.
	Forward snapshot.Forwarder
	// Policies are the validation.graphql Policies of the Route's chain. One
	// without a Filter, whose Build failed, is passed over.
	Policies []*snapshot.Policy
	// Store has the documents that clients of the Node have registered; nil
	// registers none.
	Store gql.Store
}

// PassThrough serves the requests of a Route that hands the operations of its
// clients to a graphql Upstream, whole and one by one: as its Decoder it reads
// and checks each, and as its Forwarder it sends what the Policies have left of
// it. It is immutable and safe for concurrent use.
type PassThrough struct {
	reader
	forward snapshot.Forwarder
}

var (
	_ snapshot.Decoder   = (*PassThrough)(nil)
	_ snapshot.Forwarder = (*PassThrough)(nil)
	_ snapshot.Cacheable = (*PassThrough)(nil)
)

// NewPassThrough returns the PassThrough of a Route. Its error is a Policy whose
// Filter is none of validation.graphql's, a fault of the caller.
func NewPassThrough(c Config) (*PassThrough, error) {
	r, err := newReader(c.Policies, c.Store, nil)
	if err != nil {
		return nil, err
	}
	return &PassThrough{reader: r, forward: c.Forward}, nil
}

// Recheck implements snapshot.Cacheable. The kept request goes on the leg of an
// Upstream as it is, so nothing of it is left once its operation has passed.
func (p *PassThrough) Recheck(_ context.Context, x filter.Exchange) (any, error) {
	r, err := p.readmit(x)
	if err != nil {
		return nil, err
	}
	r.free()
	return nil, nil
}

// Forward implements snapshot.Forwarder: it ends the checks of the operation and
// sends the request, a GET as a GET and a POST as a POST. What goes to the
// Upstream is the normalized request as the Policies have left it, read once more
// where they changed it, and beside it the parameters that they wrote into the
// query string. Whatever else the client sent there stays behind.
func (p *PassThrough) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	if err := p.settle(ctx, o); err != nil {
		refused := Refusal(o.X.Header()["Accept"], err)
		return &snapshot.UpstreamResponse{Status: refused.Status, Generated: refused}, nil
	}
	return p.forward.Forward(ctx, o)
}

// settle ends the checks and makes the request what its leg sends.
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
	if r.get {
		of, err := r.reread(b, x)
		if err != nil {
			return err
		}
		defer of.Free()
		return r.toQuery(ctx, x, of, beside)
	}
	return r.sendBody(ctx, x, b, beside)
}

// sendBody makes a POST of the normalized request b, with beside as its query
// string. b goes as it is unless a Policy changed it.
func (r *request) sendBody(ctx context.Context, x filter.Exchange, b []byte, beside string) error {
	m := x.Message()
	if err := gql.CheckPost(m.Header(), m.RawQuery()); err != nil {
		return err
	}
	if r.changed(b) {
		if err := r.rewrite(ctx, x, b); err != nil {
			return err
		}
	}
	m.SetRawQuery(beside)
	return nil
}

// rewrite puts the normalized form of the request b, which a Policy wrote, in its
// place.
func (r *request) rewrite(ctx context.Context, x filter.Exchange, b []byte) error {
	o, err := r.reread(b, x)
	if err != nil {
		return err
	}
	normalized, held, err := o.Body(x)
	// Nobody has a part of b any more once that goes.
	o.Free()
	if err != nil {
		return err
	}
	if err := x.Message().SetReservedBody(ctx, normalized, held); err != nil {
		x.Release(held)
		return err
	}
	return nil
}
