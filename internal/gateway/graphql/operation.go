// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Ruled is the Filter of a validation.graphql Policy, whose rules say how a
// request is answered that has no operation to check.
type Ruled interface {
	filter.Filter
	// Rules are what the Policy asks of an operation.
	Rules() gql.Rules
}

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

// policiesOf returns the Policies of, all of the type validation.graphql. One without
// a Filter, whose Build failed, is passed over. The error is a Policy whose Filter is
// none of validation.graphql's, a fault of the caller.
func policiesOf(of []*snapshot.Policy) ([]policy, error) {
	policies := make([]policy, 0, len(of))
	for _, p := range of {
		if p.Filter == nil {
			continue
		}
		f, ok := p.Filter.(Ruled)
		if !ok {
			return nil, fmt.Errorf("graphql: the Filter of Policy %q is a %T, which has no rules for operations", p.Name, p.Filter)
		}
		policies = append(policies, policy{rules: f.Rules(), when: p.When, open: p.FailureMode == v1alpha1.FailureModeOpen})
	}
	return policies, nil
}

// applying returns the rules of the policies that apply to the request with the
// variables vars.
func applying(policies []policy, vars *expr.Vars) []gql.Rules {
	var rules []gql.Rules
	for i := range policies {
		if policies[i].applies(vars) {
			rules = append(rules, policies[i].rules)
		}
	}
	return rules
}

// reader is the Decoder of a Route on which clients send operations: it reads and
// checks each. It is immutable and safe for concurrent use.
type reader struct {
	policies  []policy
	documents gql.Documents
	// store has the documents that clients of the Node have registered, nil for
	// a Node that registers none.
	store gql.Store
	// on is the supergraph of the Route, whose schema the operations are checked
	// by; nil where they go to an Upstream that has one.
	on *Supergraph
	// feeds has what the subscriptions take, and the log of all operations.
	feeds feeds
}

// newReader returns the reader of a Route with these validation.graphql Policies.
func newReader(of []*snapshot.Policy, store gql.Store, on *Supergraph, f feeds) (reader, error) {
	policies, err := policiesOf(of)
	if err != nil {
		return reader{}, err
	}
	var known gql.AnyOf
	if store != nil {
		known = append(known, store)
	}
	for i := range policies {
		if t := policies[i].rules.Trusted; t != nil {
			known = append(known, t)
		}
	}
	return reader{policies: policies, documents: known, store: store, on: on, feeds: f}, nil
}

// maxSpanName is how many bytes of the name of an operation a span shows, the most that a
// string attribute holds.
const maxSpanName = 256

// described is what the server span of a request says of the operation that its client
// sent, whatever a Policy makes of that, and for an operation of a session the span of
// each request to an Upstream. It is all that is left of a request which was refused once
// its operation was read.
type described struct {
	typ  syntax.OperationType
	name string
}

var _ snapshot.Described = described{}

// describe returns what a span says of the operation o. The name is a copy, since that of
// o is a part of the text of its whole document.
func describe(o *gql.Operation) described {
	name := o.Name()
	return described{typ: o.Type(), name: strings.Clone(name[:min(len(name), maxSpanName)])}
}

// Describe implements snapshot.Described. An anonymous operation has a type alone.
func (d described) Describe(s emit.Span) {
	s.SetAttr(catalog.AttrGraphQLOperationType, slog.StringValue(string(d.typ)))
	if d.name != "" {
		s.SetAttr(catalog.AttrGraphQLOperationName, slog.StringValue(d.name))
	}
}

// silence returns how long the client of the request x may hear nothing of its subscription.
func (p *reader) silence(x filter.Exchange) time.Duration {
	return gql.SessionBy(applying(p.policies, x.Vars())...).KeepAlive
}

// request is what the Node holds of one request with an operation. Filters get it
// from filter.Exchange.Protocol as the gql.Checker that it is, and no other word of
// the operation: the variables stood in the body that the client sent, whose memory
// another request may have by then.
type request struct {
	described
	admission *gql.Admission
	// graph is what the operation is on the supergraph of the Route, nil on a
	// Route without one.
	graph *checked
	// get is set for a GET, whose normalized request the Policies read as a body
	// all the same.
	get bool
	// live is set for a subscription, whose client takes a result for each event.
	live bool
	// saved is set for a request that the Response Cache has kept, which has gone
	// through all that a client's goes through, and has no body.
	saved bool
	// query is the query string that the request was read with.
	query string
	// sent is the digest of the normalized request that Decode made the body.
	sent [sha256.Size]byte
	// contentType is the Content-Type of a GET, and written what stands there for
	// the Policies.
	contentType, written []string
}

var (
	_ gql.Checker        = (*request)(nil)
	_ snapshot.Streamed  = (*request)(nil)
	_ snapshot.Described = (*request)(nil)
)

// Check implements gql.Checker.
func (r *request) Check(rules gql.Rules) error { return r.admission.Check(rules) }

// Streamed implements snapshot.Streamed: a subscription is a long-lived operation from
// before the onRequestBody Policies on.
func (r *request) Streamed() bool { return r.live }

// fits refuses the operation o, which a Policy or the client has put into the request,
// where the client does not take what it has for a result: a subscription where that is
// one, and anything else where that is an event stream or an operation of a session that
// was a subscription.
func (r *request) fits(o *gql.Operation) error {
	if !r.live {
		return o.CheckSingle()
	}
	if o.Type() != syntax.Subscription {
		return &gql.Error{Code: gql.CodeRefused, Message: "the operation is no subscription any more"}
	}
	return nil
}

// Decode implements snapshot.Decoder: it reads the operation of the request and
// puts the normalized request in the place of its body, for a GET too, which is
// what the onRequestBody Policies read. A request without one operation that runs
// here is refused in the words of GraphQL. That is a subscription as well, unless the
// client accepts an event stream: any other response cannot hold its results. A request
// that the Node makes itself gets one result alone.
//
// The rules of the Policies are for those to check, in their place among the
// others. Only a Route without any has the defaults checked here, and a request
// whose document nobody knows is answered here, since there is nothing to check.
//
// When it refuses a request whose operation it has read, it returns what the server span
// says of that too.
func (p *reader) Decode(ctx context.Context, x filter.Exchange) (any, *filter.Response) {
	accept := x.Message().Header()["Accept"]
	r, err := p.decode(ctx, x, gql.AcceptsEvents(accept) && !x.Received().Internal)
	if err == nil {
		return r, nil
	}
	p.feeds.refused(ctx, err)
	if r == nil {
		return nil, Refusal(accept, err)
	}
	return r.described, Refusal(accept, err)
}

// decode is Decode with the error that refuses the request, of which the log has nothing.
// events says that the client takes the results of a subscription. A request that comes
// with the error is one whose operation was read: nothing but its described is left of it.
func (p *reader) decode(ctx context.Context, x filter.Exchange, events bool) (r *request, err error) {
	m := x.Message()
	h := m.Header()
	b, err := m.Body(ctx)
	if err != nil {
		return nil, err
	}
	query := m.RawQuery()
	client, err := gql.Read(x.Method(), h, query, b, x)
	if err != nil {
		return nil, err
	}
	admission, err := gql.Admit(ctx, client, p.documents)
	if err != nil {
		return nil, p.unknown(x, err)
	}
	o := admission.Operation()
	r = &request{described: describe(o), admission: admission, get: x.Method() == http.MethodGet, query: query}
	defer func() {
		if err != nil {
			r.free()
		}
	}()
	r.live = events && o.Type() == syntax.Subscription
	if err := p.begin(r, x); err != nil {
		return r, err
	}
	if len(p.policies) == 0 {
		if err := r.Check(gql.DefaultRules()); err != nil {
			return r, err
		}
	}
	normalized, held, err := o.Body(x)
	if err != nil {
		return r, err
	}
	if !r.get {
		// The variables and the extensions of a POST are parts of the body that goes.
		o.Detach()
	}
	r.sent = sha256.Sum256(normalized)
	if r.get {
		r.contentType, r.written = h["Content-Type"], []string{gql.MediaTypeJSON}
		h["Content-Type"] = r.written
	}
	if err := m.SetReservedBody(ctx, normalized, held); err != nil {
		x.Release(held)
		return r, err
	}
	return r, nil
}

// begin readies the operation of r, a request of x, for the checks. It is one whose
// results the client can take, and on a Route with a supergraph it is read by the schema
// of that now, while the body with its variables is there.
func (p *reader) begin(r *request, x filter.Exchange) error {
	o := r.admission.Operation()
	if err := r.fits(o); err != nil {
		return err
	}
	if p.on == nil {
		return nil
	}
	r.graph = p.on.checker(x)
	r.admission.By(r.graph)
	return r.graph.read(o)
}

// readmit returns the request of x, which the Response Cache has kept as the
// Forwarder of the Route left it and which the Node is about to send again by itself,
// once it has passed the rules of today; it had passed those of its day. It has no
// client for the when of a Policy to decide on, so every Policy checks it. The memory
// that it takes of x is the caller's to give back (request.free).
func (p *reader) readmit(x filter.Exchange) (_ *request, err error) {
	m := x.Message()
	kept, err := gql.Read(x.Method(), m.Header(), m.RawQuery(), nil, x)
	if err != nil {
		return nil, err
	}
	r := &request{saved: true}
	if r.admission, err = gql.Readmit(kept); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			r.free()
		}
	}()
	if err := p.begin(r, x); err != nil {
		return nil, err
	}
	if len(p.policies) == 0 {
		if err := r.Check(gql.DefaultRules()); err != nil {
			return nil, err
		}
	}
	for i := range p.policies {
		if err := r.Check(p.policies[i].rules); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Cacheable implements snapshot.Cacheable: the Response Cache is for a GET that
// names its document by the hash of a persisted query, with the document beside it
// or not. No other request comes back in the same words by the design of its
// client.
func (*reader) Cacheable(r *http.Request, m jsonval.Budget) bool {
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

// unknown returns the answer to a request that err keeps from its document: for
// one that nobody knows, what the Policies say that apply to the request, and err
// for any other.
func (p *reader) unknown(x filter.Exchange, err error) error {
	var e *gql.Error
	if !errors.As(err, &e) || e.Code != gql.CodeQueryNotFound {
		return err
	}
	return gql.Unknown(applying(p.policies, x.Vars())...)
}

// free gives back what the request takes of the buffer budget beside its body.
func (r *request) free() {
	r.admission.Free()
	if r.graph != nil {
		r.graph.free()
	}
}

// errNotDecoded is a request that comes to a Forwarder and not from Decode.
var errNotDecoded = errors.New("graphql: the request was not decoded")

// decoded returns what Decode made of the request of o.
func decoded(o *snapshot.Outbound) (*request, error) {
	r, ok := o.X.Protocol().(*request)
	if !ok {
		return nil, errNotDecoded
	}
	return r, nil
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

// changed reports whether b, the body that the Policies have left, is another one
// than the normalized request that they were given.
func (r *request) changed(b []byte) bool { return sha256.Sum256(b) != r.sent }

// reread returns the operation of the normalized request b as the Policies have
// left it, held to all that the client's was held to, with memory from x until
// gql.Operation.Free.
func (r *request) reread(b []byte, x filter.Exchange) (*gql.Operation, error) {
	o, err := r.admission.Reread(b, x)
	if err != nil {
		return nil, err
	}
	if err := r.fits(o); err != nil {
		o.Free()
		return nil, err
	}
	return o, nil
}

// toQuery makes a GET of the request, whose query string has the parts of the
// operation o and then beside. The header fields that spoke of the body go, and
// the Content-Type of the client comes back unless a Policy wrote one: a service
// may take a GET with none for a request that another site made a browser send.
func (r *request) toQuery(ctx context.Context, x filter.Exchange, o *gql.Operation, beside string) error {
	// The query string stays reserved until the request is over.
	q, _, err := o.QueryString(beside, x)
	if err != nil {
		return err
	}
	// Where o was read from the body, that goes.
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
