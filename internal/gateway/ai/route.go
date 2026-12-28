// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"errors"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/dialect/isolation"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// Route serves the requests of a Route whose rule names an ai Upstream: it decodes
// them, makes the model calls, and answers in the API of the client. Any number of
// requests use it at once.
type Route struct {
	env *Env
	up  *Upstream
	o   Options
}

var (
	_ snapshot.Decoder      = (*Route)(nil)
	_ snapshot.LegForwarder = (*Route)(nil)
	_ snapshot.Problems     = (*Route)(nil)
	_ snapshot.Replayer     = (*Route)(nil)
	_ snapshot.Streamed     = (*modelcall.Calls)(nil)
)

// NewRoute returns the Route that calls up for a Route with the Policies of o.
func NewRoute(env *Env, up *Upstream, o Options) *Route { return &Route{env: env, up: up, o: o} }

// Upstream implements snapshot.LegForwarder.
func (r *Route) Upstream() string { return r.up.Name }

// errUndecoded reports a request that reaches the Forwarder without its Decoder.
var errUndecoded = errors.New("ai: the request was not decoded")

// Forward implements snapshot.Forwarder.
func (r *Route) Forward(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	call := modelcall.Of(o.X).One()
	if call == nil {
		return nil, errUndecoded
	}
	if call.Model() == nil {
		return modelList(r.env, r.up), nil
	}
	n := &run{env: r.env, up: r.up, o: r.o, call: call, principal: principal(o.X), vars: o.X.Vars()}
	if err := n.prompt(ctx, o); err != nil {
		g := refusal(call, err)
		return &snapshot.UpstreamResponse{Status: g.Status, Generated: g, Upstream: r.up.Name}, nil
	}
	n.begin(ctx, o)
	returned := false
	defer func() {
		if !returned {
			n.fault(ctx)
		}
	}()
	u, err := n.forward(ctx)
	returned = true
	return u, err
}

// prompt takes the request of the call as the Policies of the Route have left it.
func (r *run) prompt(ctx context.Context, o *snapshot.Outbound) error {
	request, err := r.call.Request(ctx, o.X)
	if err != nil {
		return err
	}
	m := o.X.Message()
	r.request = request.Decoded
	r.msg = message{
		method: o.X.Method(), path: path(o.X), query: m.RawQuery(), header: withhold(o.X.Header(), o.Withheld), body: r.request.Body,
	}
	return r.identify(o.X)
}

// identify finds what the provider calls the stored state that the request names, and
// makes the keys that go with the request. memory is where the memory of the request is
// reserved, for that of the names goes back with it.
func (r *run) identify(memory modelcall.Budget) (err error) {
	if r.request.Facade {
		if r.id, err = answerID(r.env.Random); err != nil {
			return err
		}
	}
	if !r.o.Isolated {
		return nil
	}
	if err = memory.Reserve(jsonval.ListSize[string](len(r.request.StoredIDs))); err != nil {
		return err
	}
	if _, r.ids, err = r.env.Keeper.Resolve(r.principal, providers(r.call.Candidates()), r.request); err != nil {
		return err
	}
	switch {
	case r.request.Operation != dialect.OpGenerate:
	case r.principal == "":
		r.key, err = isolation.RandomCacheKey(r.env.Random)
	default:
		r.key = isolation.CacheKey(r.principal, r.request.PromptCacheKey)
	}
	return err
}

// modelList answers a request of the façade of up for the model list, which names the
// only models that a client can use (docs/architecture/06-ai-llm-gateway.md
// "OpenAI-compatible façade").
func modelList(env *Env, up *Upstream) *snapshot.UpstreamResponse {
	names := make([]string, len(up.Models))
	for i, m := range up.Models {
		names[i] = m.Name
	}
	g := &filter.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}}
	var err error
	if g.Body, err = dialect.AppendModels(nil, names, env.Created); err != nil {
		g = &filter.Response{Status: http.StatusInternalServerError, Code: codeFault}
	}
	return &snapshot.UpstreamResponse{Status: g.Status, Generated: g, Upstream: up.Name}
}

// Problem implements snapshot.Problems. A request that nobody has decoded yet has an
// API all the same, which its path says.
func (r *Route) Problem(x filter.Exchange, p problem.Problem) (extra http.Header, body []byte) {
	if calls := modelcall.Of(x); calls != nil {
		return calls.Problem(p)
	}
	e, _ := r.up.Endpoint(x.Method(), x.Path())
	return e.Problem(p, "")
}

// Streams implements snapshot.Replayer.
func (*Route) Streams(x filter.Exchange, h http.Header) bool {
	_, framing := framingOf(x, h)
	return framing != dialect.FramingNone
}

// Replay implements snapshot.Replayer.
func (r *Route) Replay(x filter.Exchange, h http.Header, body []byte) stream.Source {
	format, framing := framingOf(x, h)
	return giving(r.env.Clock, format, framing, bytes.NewReader(body), r.env.Limits)
}

// framingOf returns the format of the answer to x, and how one with the header h
// splits into frames: into none where it is one document, or where nobody knows the
// request.
func framingOf(x filter.Exchange, h http.Header) (f dialect.Format, framing dialect.Framing) {
	if call := modelcall.Of(x).One(); call != nil {
		if f, ok := call.Format(); ok {
			return f, f.Framing(h.Get("Content-Type"))
		}
	}
	return f, dialect.FramingNone
}
