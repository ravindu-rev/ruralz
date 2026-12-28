// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"errors"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
)

// answer decides about a whole answer, in onResponse, before any of it goes to the
// client: one that is no stream, a completion of the Semantic Cache, and a stream
// that the Node holds for the Policy.
func (flt *Filter) answer(ctx context.Context, x filter.Exchange) filter.Result {
	if m := x.Message(); m == nil || m.Generated() || m.Status() < http.StatusOK || m.Status() >= http.StatusMultipleChoices {
		// No model wrote it.
		return filter.Next()
	}
	call := modelcall.Of(x).One()
	if call == nil {
		return flt.undecided(ctx, errNoCall)
	}
	a, err := call.Answer(ctx, x)
	if status := (*modelcall.StatusError)(nil); errors.As(err, &status) {
		// It is too large to be held, whatever the Policy would have found.
		resp, _ := call.Refuse(err)
		x.ReplaceResponse(resp)
		return filter.Next()
	}
	if err != nil {
		return flt.undecided(ctx, unread(err))
	}
	if a == nil {
		return filter.Next()
	}
	var v verdict
	_, err = flt.inspect(ctx, phase.OnResponse, x, a.Texts(), &v)
	flt.conclude(ctx, x, call, phase.OnResponse, &v, err == nil)
	switch {
	case flt.blocks(&v):
		x.ReplaceResponse(&filter.Response{Status: http.StatusBadRequest, Code: CodeBlocked})
		return filter.Next()
	case err != nil:
		return flt.undecided(ctx, err)
	case v.failed != nil:
		return flt.undecided(ctx, v.failed)
	default:
		return filter.Next()
	}
}
