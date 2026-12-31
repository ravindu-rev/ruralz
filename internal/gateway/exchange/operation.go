// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"net/http"
	"time"
)

// BeginOperation starts x for r, an operation that came at the time at on the
// session that session is the request of (docs/architecture/07-multi-protocol.md
// "Subscriptions"). To Policies and CEL it is a request of its own, with the
// method, the header section and the body of r, on the Route of the session and
// from its client: whom the admission of the session authenticated holds for every
// operation, and so do the path and the query it left. What a Policy keeps of the
// session stays with that, and an operation makes no internal request.
func (x *Request) BeginOperation(session *Request, r *http.Request, at time.Time) {
	x.Begin(r, &Start{
		TraceID: session.traceID, Time: at, Listener: session.listener, Scheme: session.req.Scheme, Path: session.path,
		Source: session.src, TLS: session.tls, Stripe: session.stripe, Limits: session.limits, StateClock: session.stateClock,
	})
	x.authorized = session.authorized
	x.req.Path = session.req.Path
	x.req.SetRawQuery(session.req.RawQuery())
	x.written.Reset(session.written.String())
	x.SetRoute(session.route, append(x.params[:0], session.req.PathParams...))
	// It is the first identity of x, which nothing refuses.
	_ = x.setIdentity(session.ident)
}

// EndOperation adds to the record of x, the request of a session, what the
// Policies of op did, an operation of it whose legs have ended: the one access
// record of the session tells of them all. That op was rejected does not reject the
// session. The operations of a session may end at once.
func (x *Request) EndOperation(op *Request) {
	x.rec.mu.Lock()
	defer x.rec.mu.Unlock()
	x.rec.merge(&op.rec, false)
}
