// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package guardrail

import (
	"context"
	"errors"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// request decides about a request, in onRequestBody: first about the input that
// no detector reads, then about its texts
// (docs/architecture/06-ai-llm-gateway.md "Uninspected input").
func (flt *Filter) request(ctx context.Context, x filter.Exchange) filter.Result {
	call := modelcall.Of(x).One()
	if call == nil {
		return flt.undecided(ctx, errNoCall)
	}
	// refuse answers the client with what err says about its request.
	refuse := func(err error) filter.Result {
		if resp, ok := call.Refuse(err); ok {
			return filter.Reply(resp)
		}
		return flt.undecided(ctx, err)
	}
	r, err := call.Request(ctx, x)
	if err != nil {
		return refuse(err)
	}
	var v verdict
	for u := range r.Uninspected() {
		if slices.Contains(flt.allow, u.Class) {
			continue
		}
		v.classes = append(v.classes, string(u.Class))
		if flt.action != v1alpha1.GuardrailActionFlag {
			flt.conclude(ctx, x, call, phase.OnRequestBody, &v, false)
			return refuse(u.Refusal())
		}
	}
	field, err := flt.inspect(ctx, phase.OnRequestBody, x, r.Texts(), &v)
	flt.conclude(ctx, x, call, phase.OnRequestBody, &v, err == nil)
	refusal := (*dialect.Refusal)(nil)
	switch {
	case flt.blocks(&v):
		return refuse(errcode.Wrap(CodeBlocked, dialect.Refuse(field, "holds text that a guardrail refuses")))
	case errors.As(err, &refusal):
		return refuse(err)
	case err != nil:
		return flt.undecided(ctx, err)
	case v.failed != nil:
		return flt.undecided(ctx, v.failed)
	default:
		return filter.Next()
	}
}
