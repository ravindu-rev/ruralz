// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// repeatable reports whether the Upstream may get req, as the Policies of its attempt
// left it, twice, one after the other or at the same time. Hedging and the default
// retryOn ask it of every request
// (docs/architecture/09-traffic-management-and-resilience.md "Retries" and "Hedging").
func (ls *legState) repeatable(req *http.Request) bool {
	switch ls.idempotency {
	case snapshot.Idempotent:
		return true
	case snapshot.NotIdempotent:
		return false
	case snapshot.IdempotentByMethod:
	}
	if ls.u.grpc {
		// Every call is a POST, whose path alone says what it is.
		return ls.u.repeatable != nil && ls.u.repeatable(req.URL.Path)
	}
	return resilience.RepeatableMethod(ls.method)
}

// retryOn evaluates retries.retryOn; a runtime error means no retry and counts in
// ruralz_upstream_cel_errors_total. Where the default says no by the method of the
// request, the attempt may still be one to repeat.
func (ls *legState) retryOn(v *expr.Vars) bool {
	p := ls.u.res.Retry.RetryOn
	ok, err := resilience.EvalRetryOn(p, v)
	if err != nil {
		ls.u.metrics.CELErrors[emit.CELRetryOn].Add(ls.o.Stripe, 1)
	}
	return ok || p == nil && ls.retryAsGet(v)
}

// retryAsGet is the part of the default retryOn that no expression can say, since none
// reads descriptors or the operation of a GraphQL request: the last attempt, which v
// describes, sent something that the Upstream may get twice although it was a POST, and
// is repeated after what a GET is repeated after. That is a GraphQL query, a unary call,
// or what such a call became at an http Upstream. Response headers that came before the
// end of a call change nothing about that, since the client has nothing of it by then.
func (ls *legState) retryAsGet(v *expr.Vars) bool {
	if ls.call != nil && ls.call.streamed {
		return false
	}
	status := 0
	if v.Response != nil {
		status = v.Response.Status
	}
	return resilience.DefaultRetryOn(http.MethodGet, ls.kind, status) && ls.repeatable(ls.fleg.Request)
}
