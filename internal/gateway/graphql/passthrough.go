// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Ruled is the Filter of a validation.graphql Policy, whose rules say how a
// request is answered that has no operation to check.
type Ruled interface {
	filter.Filter
	// Rules are what the Policy asks of an operation.
	Rules() gql.Rules
}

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
	forward   snapshot.Forwarder
	policies  []policy
	documents gql.Documents
	store     gql.Store
}

var (
	_ snapshot.Decoder   = (*PassThrough)(nil)
	_ snapshot.Forwarder = (*PassThrough)(nil)
	_ snapshot.Cacheable = (*PassThrough)(nil)
)

// policy is one validation.graphql Policy of the Route.
type policy struct {
	rules gql.Rules
	when  expr.Program
	open  bool
}

// applies reports whether the Policy runs on the request with the variables vars,
// as the executor will decide it for an operation: a when that fails is one that
// holds, unless the Policy is open.
func (p *policy) applies(vars *expr.Vars) bool {
	if p.when == nil {
		return true
	}
	holds, err := p.when.EvalBool(vars)
	if err != nil {
		return !p.open
	}
	return holds
}

// NewPassThrough returns the PassThrough of a Route. Its error is a Policy whose
// Filter is none of validation.graphql's, a fault of the caller.
func NewPassThrough(c Config) (*PassThrough, error) {
	p := &PassThrough{forward: c.Forward, store: c.Store}
	var known gql.AnyOf
	if c.Store != nil {
		known = append(known, c.Store)
	}
	for _, of := range c.Policies {
		if of.Filter == nil {
			continue
		}
		f, ok := of.Filter.(Ruled)
		if !ok {
			return nil, fmt.Errorf("graphql: the Filter of Policy %q is a %T, which has no rules for operations", of.Name, of.Filter)
		}
		rules := f.Rules()
		if rules.Trusted != nil {
			known = append(known, rules.Trusted)
		}
		p.policies = append(p.policies, policy{rules: rules, when: of.When, open: of.FailureMode == v1alpha1.FailureModeOpen})
	}
	p.documents = known
	return p, nil
}

// request is what a PassThrough holds of one request. Filters get it from
// filter.Exchange.Protocol as the gql.Checker that it is, and no other word of
// the operation: the variables stood in the body that the client sent, whose
// memory another request may have by then.
type request struct {
	admission *gql.Admission
	// get is set for a GET, whose normalized request the Policies read as a body
	// all the same.
	get bool
	// query is the query string that the request was read with.
	query string
	// sent is the digest of the normalized request that Decode made the body of a
	// POST.
	sent [sha256.Size]byte
	// contentType is the Content-Type of a GET, and written what stands there for
	// the Policies.
	contentType, written []string
}

var _ gql.Checker = (*request)(nil)

// Check implements gql.Checker.
func (r *request) Check(rules gql.Rules) error { return r.admission.Check(rules) }

// Decode implements snapshot.Decoder: it reads the operation of the request and
// puts the normalized request in the place of its body, for a GET too, which is
// what the onRequestBody Policies read. A request without one operation that runs
// here is refused in the words of GraphQL. That is a subscription as well, whose
// results a response cannot hold.
//
// The rules of the Policies are for those to check, in their place among the
// others. Only a Route without any has the defaults checked here, and a request
// whose document nobody knows is answered here, since there is nothing to check.
func (p *PassThrough) Decode(ctx context.Context, x filter.Exchange) (any, *filter.Response) {
	r, err := p.read(ctx, x)
	if err != nil {
		return nil, Refusal(x.Message().Header()["Accept"], err)
	}
	return r, nil
}

// read is Decode with the error that refuses the request.
func (p *PassThrough) read(ctx context.Context, x filter.Exchange) (_ *request, err error) {
	m := x.Message()
	h := m.Header()
	b, err := m.Body(ctx)
	if err != nil {
		return nil, err
	}
	r := &request{get: x.Method() == http.MethodGet, query: m.RawQuery()}
	client, err := gql.Read(x.Method(), h, r.query, b, x)
	if err != nil {
		return nil, err
	}
	if r.admission, err = gql.Admit(ctx, client, p.documents); err != nil {
		return nil, p.unknown(x, err)
	}
	defer func() {
		if err != nil {
			r.admission.Free()
		}
	}()
	o := r.admission.Operation()
	if err := o.CheckSingle(); err != nil {
		return nil, err
	}
	if len(p.policies) == 0 {
		if err := r.Check(gql.DefaultRules()); err != nil {
			return nil, err
		}
	}
	normalized, held, err := o.Body(x)
	if err != nil {
		return nil, err
	}
	if r.get {
		r.contentType, r.written = h["Content-Type"], []string{gql.MediaTypeJSON}
		h["Content-Type"] = r.written
	} else {
		// The variables and the extensions of a POST are parts of the body that goes.
		o.Detach()
		r.sent = sha256.Sum256(normalized)
	}
	if err := m.SetReservedBody(ctx, normalized, held); err != nil {
		x.Release(held)
		return nil, err
	}
	return r, nil
}

// Cacheable implements snapshot.Cacheable: the Response Cache is for a GET that
// names its document by the hash of a persisted query, with the document beside it
// or not. No other request comes back in the same words by the design of its
// client.
func (p *PassThrough) Cacheable(r *http.Request, m jsonval.Budget) bool {
	if r.Method != http.MethodGet {
		return false
	}
	client, err := gql.DecodeQuery(r.URL.RawQuery, m)
	if err != nil {
		return false
	}
	defer client.Free()
	return client.Hash != ""
}

// Recheck implements snapshot.Cacheable: it holds the operation in the query
// string, which passed the rules of the Route as they were, to those of today. A
// request that the Node sends by itself has no client for the when of a Policy to
// decide on, so every Policy checks it.
func (p *PassThrough) Recheck(_ context.Context, x filter.Exchange) error {
	m := x.Message()
	kept, err := gql.Read(x.Method(), m.Header(), m.RawQuery(), nil, x)
	if err != nil {
		return err
	}
	r := &request{}
	if r.admission, err = gql.Readmit(kept); err != nil {
		return err
	}
	defer r.admission.Free()
	if err := r.admission.Operation().CheckSingle(); err != nil {
		return err
	}
	if len(p.policies) == 0 {
		return r.Check(gql.DefaultRules())
	}
	for i := range p.policies {
		if err := r.Check(p.policies[i].rules); err != nil {
			return err
		}
	}
	return nil
}

// unknown returns the answer to a request that err keeps from its document: for
// one that nobody knows, what the Policies say that apply to the request, and err
// for any other.
func (p *PassThrough) unknown(x filter.Exchange, err error) error {
	var e *gql.Error
	if !errors.As(err, &e) || e.Code != gql.CodeQueryNotFound {
		return err
	}
	var rules []gql.Rules
	for i := range p.policies {
		if p.policies[i].applies(x.Vars()) {
			rules = append(rules, p.policies[i].rules)
		}
	}
	return gql.Unknown(rules...)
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

// errNotDecoded is a request that comes to Forward and not from Decode.
var errNotDecoded = errors.New("graphql: the request was not decoded")

// settle ends the checks and makes the request what its leg sends.
func (p *PassThrough) settle(ctx context.Context, o *snapshot.Outbound) error {
	x := o.X
	r, ok := x.Protocol().(*request)
	if !ok {
		return errNotDecoded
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
		return r.sendQuery(ctx, x, b, beside)
	}
	return r.sendBody(ctx, x, b, beside)
}

// beside returns the query string that goes on beside the request: the parameters
// that Policies wrote. Its memory stays reserved until the request is over. Its error is
// a Policy that changed a part of the request there, where nobody reads it any more, or
// a spent buffer budget.
func (r *request) beside(o *snapshot.Outbound) (string, error) {
	written := ""
	if o.Written != nil {
		if err := o.X.Reserve(jsonval.StringSize(int64(o.Written.Len()))); err != nil {
			return "", err
		}
		written = o.Written.String()
	}
	added, _, err := gql.AddedQuery(o.X.Message().RawQuery(), r.query, written, o.X)
	return added, err
}

// sendBody makes a POST of the normalized request b, with beside as its query
// string. b goes as it is unless a Policy changed it.
func (r *request) sendBody(ctx context.Context, x filter.Exchange, b []byte, beside string) error {
	m := x.Message()
	if err := gql.CheckPost(m.Header(), m.RawQuery()); err != nil {
		return err
	}
	if sha256.Sum256(b) != r.sent {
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

// sendQuery makes a GET of the normalized request b, whose query string has the
// parts of the request and then beside. The header fields that spoke of b go, and
// the Content-Type of the client comes back unless a Policy wrote one: a service
// may take a GET with none for a request that another site made a browser send.
func (r *request) sendQuery(ctx context.Context, x filter.Exchange, b []byte, beside string) error {
	o, err := r.reread(b, x)
	if err != nil {
		return err
	}
	defer o.Free()
	// The query string stays reserved until the request is over.
	q, _, err := o.QueryString(beside, x)
	if err != nil {
		return err
	}
	// o was read from the body, which goes.
	o.Detach()
	m := x.Message()
	m.SetRawQuery(q)
	if err := m.SetBody(ctx, nil); err != nil {
		return err
	}
	h := m.Header()
	delete(h, "Content-Length")
	if now := h["Content-Type"]; len(now) == 1 && &now[0] == &r.written[0] {
		if r.contentType == nil {
			delete(h, "Content-Type")
		} else {
			h["Content-Type"] = r.contentType
		}
	}
	return nil
}

// reread returns the operation of the normalized request b as the Policies have
// left it, held to all that the client's was held to, with memory from x until
// gql.Operation.Free.
func (r *request) reread(b []byte, x filter.Exchange) (*gql.Operation, error) {
	o, err := r.admission.Reread(b, x)
	if err != nil {
		return nil, err
	}
	if err := o.CheckSingle(); err != nil {
		o.Free()
		return nil, err
	}
	return o, nil
}
