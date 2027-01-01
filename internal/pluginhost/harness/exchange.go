// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package harness

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Request is one request a harness runs a Plugin's Phases on: the client
// request, the Consumer an earlier auth Filter bound, the response of the
// response Phases and the chunk of onChunk.
type Request struct {
	// Method, Scheme, Host, Path and RawQuery are the request line; Method
	// defaults to GET, Scheme to http, Host to example.test, Path to /.
	Method, Scheme, Host, Path, RawQuery string
	// Header is the request header; nil is none.
	Header http.Header
	// Body is the request body.
	Body []byte
	// Source is the client's address.
	Source netip.AddrPort
	// Route names the matched Route; "" defaults to "route".
	Route string
	// Consumer is the bound Consumer; nil for an anonymous request.
	Consumer *Consumer
	// Response is the response of the response Phases.
	Response Response
	// Chunk is the onChunk call's chunk; ChunkToClient its direction,
	// Upstream to client when true.
	Chunk         []byte
	ChunkToClient bool
}

// Consumer is the Consumer an auth Filter bound to a request.
type Consumer struct {
	Name, Tier string
	Tags       []string
	// Method is the auth method that bound it, such as api-key.
	Method string
	// Claims is the verified claims as a JSON object; nil for none.
	Claims []byte
}

// Response is a response of the response Phases.
type Response struct {
	// Status defaults to 200.
	Status int
	Header http.Header
	Body   []byte
}

// Exchange is one request of a Plugin: its Phase calls share the
// per-request state a Node keeps across them, such as the guest's
// context_set values. It implements filter.Exchange. It is not safe for
// concurrent use.
type Exchange struct {
	p       *Plugin
	req     Request
	header  http.Header
	reqMsg  *message
	respMsg *message
	cur     filter.Message
	leg     *filter.Leg
	ident   *filter.Identity
	route   *expr.Route
	state   any
	// legState takes the place of state in the Phases of the upstream leg for a filter of
	// the proxy-wasm ABI, to which an attempt is a request of its own; inLeg is set there.
	legState any
	inLeg    bool
	shared   filter.SharedSlot
	budget   statestore.RequestBudget
	// start is when the request came, in the time that the guest reads, and began is that
	// on the base of the Clock.
	start, began time.Time
	ph           phase.Phase
	chunk        chunk
	done         bool
}

// chunk is the chunk of a request's onChunk calls and what they did to it.
type chunk struct {
	data     []byte
	toClient bool
	replaced []byte
	ended    bool
}

var _ filter.Chunk = (*chunk)(nil)

func (c *chunk) Data() []byte {
	if c.replaced != nil {
		return c.replaced
	}
	return c.data
}
func (c *chunk) ToClient() bool { return c.toClient }
func (*chunk) Value() any       { return nil }
func (c *chunk) End(string)     { c.ended = true }
func (c *chunk) Replace(b []byte) error {
	c.replaced = append([]byte{}, b...)
	return nil
}

// message is a request or response body and header a Filter reads and
// replaces.
type message struct {
	header   http.Header
	body     []byte
	rawQuery string
	path     string
	status   int
	sent     bool
}

func (m *message) Header() http.Header                         { return m.header }
func (m *message) Body(context.Context) ([]byte, error)        { return m.body, nil }
func (m *message) Decoded(context.Context) (expr.Value, error) { return nil, nil }
func (m *message) RawQuery() string                            { return m.rawQuery }
func (m *message) SetRawQuery(q string)                        { m.rawQuery = q }
func (m *message) Path() string                                { return m.path }
func (m *message) SetPath(p string)                            { m.path = p }
func (m *message) Status() int                                 { return m.status }
func (m *message) Generated() bool                             { return m.sent }
func (m *message) SetBody(ctx context.Context, b []byte) error {
	return m.SetReservedBody(ctx, b, 0)
}

func (m *message) SetReservedBody(_ context.Context, b []byte, _ int64) error {
	m.body = append([]byte(nil), b...)
	return nil
}

func (m *message) EditQuery(edits ...httpfield.QueryEdit) {
	q := httpfield.ParseQuery(m.rawQuery)
	q.Edit(edits...)
	m.rawQuery = q.String()
}

var _ filter.Message = (*message)(nil)

// newExchange returns the Exchange of r on p.
func newExchange(p *Plugin, r Request) *Exchange {
	if r.Method == "" {
		r.Method = http.MethodGet
	}
	if r.Scheme == "" {
		r.Scheme = "http"
	}
	if r.Host == "" {
		r.Host = "example.test"
	}
	if r.Path == "" {
		r.Path = "/"
	}
	if r.Route == "" {
		r.Route = "route"
	}
	if r.Response.Status == 0 {
		r.Response.Status = http.StatusOK
	}
	header := http.Header{}
	maps.Copy(header, r.Header)
	respHeader := http.Header{}
	maps.Copy(respHeader, r.Response.Header)
	x := &Exchange{
		p: p, req: r, header: header,
		reqMsg:  &message{header: header, body: r.Body, rawQuery: r.RawQuery, path: r.Path},
		respMsg: &message{header: respHeader, body: r.Response.Body, status: r.Response.Status},
		route:   &expr.Route{Name: r.Route},
		budget:  statestore.NewRequestBudget(time.Minute, 0),
		start:   p.o.Clock.Now(),
		began:   p.o.Clock.base.Now(),
		chunk:   chunk{data: r.Chunk, toClient: r.ChunkToClient},
	}
	if c := r.Consumer; c != nil {
		x.ident = &filter.Identity{
			Method: c.Method, Consumer: &expr.Consumer{Name: c.Name, Tier: c.Tier, Tags: c.Tags},
			Principal: c.Name,
		}
		if len(c.Claims) > 0 {
			if v, _, err := p.cel.DecodeJSON(c.Claims, 0, nil); err == nil {
				x.ident.Claims = v
			}
		}
	}
	return x
}

// enter selects the message and leg of Phase ph, as the data plane does:
// the request until the upstream leg, the leg's request and response in
// its Phases, the client response from onResponse. The leg's messages declare the
// length of their bodies.
func (x *Exchange) enter(ph phase.Phase) {
	x.leg, x.ph = nil, ph
	switch ph {
	case phase.OnRequestHeaders, phase.OnRequestBody, phase.OnRoute:
		x.cur = x.reqMsg
	case phase.OnUpstreamRequest:
		x.cur = x.reqMsg
		x.leg = &filter.Leg{Upstream: "upstream", Attempt: 1, Request: x.legRequest()}
	case phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody:
		x.cur = x.respMsg
		x.leg = &filter.Leg{
			Upstream: "upstream", Attempt: 1, Request: x.legRequest(),
			Response: &http.Response{
				StatusCode: x.respMsg.status, Header: x.respMsg.header,
				ContentLength: int64(len(x.respMsg.body)), Body: io.NopCloser(bytes.NewReader(x.respMsg.body)),
			},
		}
	default:
		x.cur = x.respMsg
	}
	x.inLeg = x.leg != nil && x.p.o.Spec.ABI == v1alpha1.PluginABIProxyWasm
}

// legRequest is the outgoing request of the upstream leg: the client
// request as the Policies left it.
func (x *Exchange) legRequest() *http.Request {
	u := &url.URL{Scheme: x.req.Scheme, Host: x.req.Host, Path: x.reqMsg.path, RawQuery: x.reqMsg.rawQuery}
	return &http.Request{
		Method: x.req.Method, URL: u, Host: x.req.Host, Header: x.header,
		ContentLength: int64(len(x.reqMsg.body)), Body: io.NopCloser(bytes.NewReader(x.reqMsg.body)),
	}
}

// RequestID implements filter.Exchange: one fixed trace ID.
func (x *Exchange) RequestID() string { return "00000000000000000000000000000001" }

// Now implements filter.Exchange: the request's start on the harness Clock.
func (x *Exchange) Now() time.Time { return x.start }

// Listener implements filter.Exchange.
func (x *Exchange) Listener() string { return "http" }

// Route implements filter.Exchange: the Route the Request names.
func (x *Exchange) Route() *expr.Route { return x.route }

// Method implements filter.Exchange.
func (x *Exchange) Method() string { return x.req.Method }

// Scheme implements filter.Exchange.
func (x *Exchange) Scheme() string { return x.req.Scheme }

// Host implements filter.Exchange.
func (x *Exchange) Host() string { return x.req.Host }

// Path implements filter.Exchange.
func (x *Exchange) Path() string { return x.req.Path }

// Header implements filter.Exchange: the request header Policies change.
func (x *Exchange) Header() http.Header { return x.header }

// TLS implements filter.Exchange: a harness request arrives without TLS.
func (x *Exchange) TLS() *filter.ConnTLS { return nil }

// Message implements filter.Exchange: the message of the current Phase.
func (x *Exchange) Message() filter.Message { return x.cur }

// Leg implements filter.Exchange: the upstream leg in its Phases, else nil.
func (x *Exchange) Leg() *filter.Leg { return x.leg }

// Vars implements filter.Exchange: no variables but, in onLog, how long the request took.
func (x *Exchange) Vars() *expr.Vars {
	v := &expr.Vars{}
	if x.ph == phase.OnLog {
		v.Duration = x.p.o.Clock.base.Since(x.began)
	}
	return v
}

// Identity implements filter.Exchange: the Request's Consumer, if any.
func (x *Exchange) Identity() *filter.Identity { return x.ident }

// Reserve implements filter.Exchange: a harness keeps no buffer budget.
func (x *Exchange) Reserve(int64) error { return nil }

// Release implements filter.Exchange.
func (x *Exchange) Release(int64) {}

// TeeResponse implements filter.Exchange: no response tee.
func (x *Exchange) TeeResponse(int64) filter.Tee { return nil }

// ReplaceResponse implements filter.Exchange: a harness sends nothing.
func (x *Exchange) ReplaceResponse(*filter.Response) {}

// AddRateLimitField implements filter.Exchange.
func (x *Exchange) AddRateLimitField(filter.RateLimitField) {}

// SetCacheResult implements filter.Exchange.
func (x *Exchange) SetCacheResult(string) {}

// SetValidators implements filter.Exchange: a harness forwards nothing.
func (x *Exchange) SetValidators(string, string) {}

// AddUsage implements filter.Exchange.
func (x *Exchange) AddUsage(usage.Record) {}

// Annotate implements filter.Exchange: a harness keeps no access record.
func (x *Exchange) Annotate(string, slog.Value) {}

// PolicyState implements filter.Exchange.
func (x *Exchange) PolicyState() *any {
	if x.inLeg {
		return &x.legState
	}
	return &x.state
}

// SharedState implements filter.Exchange.
func (x *Exchange) SharedState() *filter.SharedSlot { return &x.shared }

// Protocol implements filter.Exchange: a harness request is not decoded.
func (x *Exchange) Protocol() any { return nil }

// Excluder implements filter.Exchange: a harness measures no request.
func (x *Exchange) Excluder() emit.Excluder { return emit.NoopExcluder() }

// Stripe implements filter.Exchange.
func (x *Exchange) Stripe() emit.Stripe { return 0 }

// RouteMetrics implements filter.Exchange: metrics no test reads.
func (x *Exchange) RouteMetrics() *emit.RouteMetrics {
	return &emit.RouteMetrics{Operations: emit.NoopSessionOperations(), AI: emit.NoopRouteAI()}
}

// StateBudget implements filter.Exchange: one minute for the request.
func (x *Exchange) StateBudget() *statestore.RequestBudget { return &x.budget }

// Received implements filter.Exchange.
func (x *Exchange) Received() filter.Received {
	return filter.Received{
		Authority: x.req.Host, RawQuery: x.req.RawQuery, ContentLength: int64(len(x.req.Body)), Version: "HTTP/1.1",
		Authorized: x.req.Header.Get("Authorization") != "",
	}
}

// Internal implements filter.Exchange: no host call makes a request of its own,
// and a harness has no Route to answer one.
func (x *Exchange) Internal(context.Context, *filter.InternalRequest) (*filter.InternalResponse, error) {
	return nil, filter.ErrNotAvailable
}

// Source implements filter.Exchange.
func (x *Exchange) Source() filter.Source {
	return filter.Source{IP: x.req.Source.Addr().Unmap(), Port: x.req.Source.Port(), Peer: x.req.Source}
}

// SetIdentity implements filter.Exchange.
func (x *Exchange) SetIdentity(id *filter.Identity) error {
	x.ident = id
	return nil
}

// LegResponse implements filter.Exchange.
func (x *Exchange) LegResponse() (int, http.Header) { return x.respMsg.status, x.respMsg.header }

// Charge implements filter.Exchange: a harness keeps no record.
func (x *Exchange) Charge(c filter.Counter) (*filter.Charge, bool) {
	return &filter.Charge{Counter: c}, true
}

// Final implements filter.Exchange.
func (x *Exchange) Final() filter.Final { return filter.Final{Status: x.respMsg.status} }

// Chunk implements filter.Exchange: the Request's chunk, in onChunk.
func (x *Exchange) Chunk() filter.Chunk {
	if x.ph != phase.OnChunk {
		return nil
	}
	return &x.chunk
}

var _ filter.Exchange = (*Exchange)(nil)
