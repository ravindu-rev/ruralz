// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package pluginhost

import (
	"context"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// pwFilter is a compiled plugin Policy whose Plugin is a filter of the proxy-wasm
// ABI, at one attachment: its Policy binding and the pool that its calls run in. It
// runs the callbacks of a filter in the Phases that spec.phases lists
// (docs/architecture/05-wasm-plugin-system.md "proxy-wasm adapter", Phases and
// callbacks).
type pwFilter struct {
	pool *pool
	b    *binding
	// phases are the Phases of spec.phases.
	phases phase.Set
}

var (
	_ filter.Filter   = (*pwFilter)(nil)
	_ filter.Finisher = (*pwFilter)(nil)
	_ filter.Closer   = (*pwFilter)(nil)
)

// requestPhases are the Phases in which the filter of a Gateway or Route Policy sees a
// request before its response.
func requestPhases() phase.Set { return phase.Of(phase.OnRequestHeaders, phase.OnRequestBody) }

// Handle implements filter.Filter: one callback of the filter. An attempt of an
// upstream leg is a request of its own to it.
func (f *pwFilter) Handle(ctx context.Context, ph phase.Phase, x filter.Exchange) filter.Result {
	slot := x.PolicyState()
	req, _ := (*slot).(*pwRequest)
	if req == nil || ph == phase.OnUpstreamRequest {
		if req != nil && req.pc != nil {
			f.pool.pwEnd(ctx, req.pc)
		}
		req = &pwRequest{}
		*slot = req
	}
	if req.out {
		return filter.Next()
	}
	cb, err := f.callback(ctx, ph, x, req)
	switch {
	case err != nil:
		return filter.Undecided("", err)
	case cb.skip:
		return filter.Next()
	}
	r := f.pool.pwInvoke(ctx, f.b, x, ph, req, cb)
	switch {
	case r.code != "":
		return filter.Undecided(r.code, pluginError{r.err})
	case r.resp == nil:
		return filter.Next()
	default:
		return filter.Reply(r.resp)
	}
}

// pwCallback is what a callback of a Phase is told, and what its pause means.
type pwCallback struct {
	// skip is set when the filter has no part in the Phase.
	skip bool
	// size are the bytes of the body, which is there as a whole.
	size int
	// last tells a headers callback that the message has no body.
	last bool
	// holds tells that a pause holds the message here. It does not in a headers
	// callback that the callback for the body follows: that decides.
	holds bool
}

// callback returns what the callback of Phase ph is told for the message of x. A
// message without a body has no callback for it. The body is read here, before the
// request has the instance, which others may need meanwhile; what keeps the Node from
// reading it is the failure of that, and not one of the filter.
func (f *pwFilter) callback(ctx context.Context, ph phase.Phase, x filter.Exchange, req *pwRequest) (pwCallback, error) {
	switch ph {
	case phase.OnRequestHeaders:
		last := x.Received().ContentLength == 0
		return pwCallback{last: last, holds: last || !f.phases.Has(phase.OnRequestBody)}, nil
	case phase.OnRequestBody:
		if x.Received().ContentLength == 0 {
			return pwCallback{skip: true}, nil
		}
		return bodyCallback(ctx, x)
	case phase.OnUpstreamRequest:
		leg := x.Leg()
		// No Phase has the body of an attempt's request.
		return pwCallback{last: leg != nil && leg.Request != nil && leg.Request.ContentLength == 0, holds: true}, nil
	case phase.OnUpstreamResponseHeaders:
		leg := x.Leg()
		if leg == nil || leg.Response == nil {
			return pwCallback{skip: true}, nil // The attempt got no response.
		}
		req.over = bodiless(x, leg.Response)
		return pwCallback{last: req.over, holds: req.over || !f.phases.Has(phase.OnUpstreamResponseBody)}, nil
	case phase.OnUpstreamResponseBody:
		if leg := x.Leg(); req.over || !f.phases.Has(phase.OnUpstreamResponseHeaders) && leg != nil && leg.Response != nil && bodiless(x, leg.Response) {
			return pwCallback{skip: true}, nil
		}
		return bodyCallback(ctx, x)
	case phase.OnResponse:
		if req.pc == nil && f.phases&requestPhases() != 0 {
			// The request ended before the filter saw it, so its response is none of an
			// Upstream that the filter let it go to.
			return pwCallback{skip: true}, nil
		}
		m := x.Message()
		return pwCallback{last: bodilessStatus(x, m.Status()) || m.Header().Get("Content-Length") == "0", holds: true}, nil
	default:
		return pwCallback{}, nil
	}
}

// bodyCallback returns what the callback for the body of x's message is told.
func bodyCallback(ctx context.Context, x filter.Exchange) (pwCallback, error) {
	b, err := x.Message().Body(ctx)
	return pwCallback{size: len(b), holds: true}, err
}

// bodiless reports whether the response r to the request of x has no body.
func bodiless(x filter.Exchange, r *http.Response) bool {
	return r.ContentLength == 0 || r.Body == nil || r.Body == http.NoBody || bodilessStatus(x, r.StatusCode)
}

// bodilessStatus reports whether a response of a status to the request of x never has
// a body.
func bodilessStatus(x filter.Exchange, status int) bool {
	return x.Method() == http.MethodHead || status == http.StatusNoContent || status == http.StatusNotModified ||
		status >= 100 && status < 200
}

// Finish implements filter.Finisher: the filter forgets the request, and at Upstream
// scope the last attempt of the leg.
func (f *pwFilter) Finish(ctx context.Context, x filter.Exchange) {
	slot := x.PolicyState()
	req, _ := (*slot).(*pwRequest)
	*slot = nil
	if req != nil && req.pc != nil {
		f.pool.pwEnd(ctx, req.pc)
	}
}

// Close implements filter.Closer, as Filter.Close does.
func (f *pwFilter) Close() error {
	f.pool.e.releasePool(context.Background(), f.pool, f.b)
	return nil
}
