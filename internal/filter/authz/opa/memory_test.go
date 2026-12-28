// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// withBody returns the request of vars with the body.
func withBody(tb testing.TB, body string) *expr.Vars {
	tb.Helper()
	v := vars(tb)
	v.Request.Body = celtest.JSON(tb, body)
	return v
}

// TestBodyIsReservedFirst runs a Policy that reads the body with budgets of every size
// up to what the value of OPA takes. Where the budget is too small, the call ends with
// the SPI sentinel, 503 RZ-RT-004 through the executor, and counts no decision, before
// it converts anything; else it decides. Nothing stays reserved
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
func TestBodyIsReservedFirst(t *testing.T) {
	measureHeap(t)
	body := `{"amount":250,"lines":` + list(4000, `{"sku":"a-1"}`) + `}`
	v := withBody(t, body)
	need := inputSize(decoded(t, body))
	rec := &decisions{}
	f := build(t, Factory{}, env(t, "package ruralz\nallow if input.request.body.amount < 1000", nil, bodyOnly, rec))
	for _, limit := range []int64{1, need / 2, need - 1} {
		x := exchange(v, nil)
		x.Budget.Limit = limit
		var res filter.Result
		took := allocs.Bytes(func() { res = f.Handle(t.Context(), phase.OnRequestBody, x) })
		if res.Outcome != filter.CannotDecide || !errors.Is(res.Err, filter.ErrBudget) || res.Code != "" {
			t.Errorf("with %d of %d bytes: %+v, want filter.ErrBudget", limit, need, res)
		}
		if took > 64<<10 || x.Budget.Reserved != 0 {
			t.Errorf("with %d of %d bytes the call allocated %d and left %d reserved", limit, need, took, x.Budget.Reserved)
		}
	}
	if rec.allows != 0 || len(rec.denies) != 0 {
		t.Errorf("decisions %+v, want none", rec)
	}
	x := exchange(v, nil)
	x.Budget.Limit = need
	if res := f.Handle(t.Context(), phase.OnRequestBody, x); res.Outcome != filter.Continue || rec.allows != 1 {
		t.Errorf("with all %d bytes: %+v, want an allow", need, res)
	}
	if x.Budget.Peak != need || x.Budget.Reserved != 0 {
		t.Errorf("%d bytes were reserved, want %d; %d stay", x.Budget.Peak, need, x.Budget.Reserved)
	}
}

// TestLongNumberIsReserved gives a Policy that reads the body a number of many digits.
// OPA copies them to check and to hash the number, so that is reserved with the value:
// a budget without room for it refuses the call, and what the conversion takes in all is
// no more than what was reserved. Nothing stays reserved.
func TestLongNumberIsReserved(t *testing.T) {
	measureHeap(t)
	const digits = 1 << 18
	f := build(t, Factory{}, env(t, "package ruralz\nallow if input.request.body.ok", nil, bodyOnly, &decisions{}))
	for name, number := range map[string]string{
		"integer": strings.Repeat("7", digits), "negative": "-" + strings.Repeat("7", digits), "with a fraction": strings.Repeat("7", digits) + ".5",
	} {
		body := `{"ok":true,"numbers":[{"n":` + number + `}]}`
		v := withBody(t, body)
		need := inputSize(decoded(t, body))
		x := exchange(v, nil)
		x.Budget.Limit = digits
		if res := f.Handle(t.Context(), phase.OnRequestBody, x); !errors.Is(res.Err, filter.ErrBudget) || x.Budget.Reserved != 0 {
			t.Errorf("%s: %+v without room for a copy of the digits, %d stay reserved", name, res, x.Budget.Reserved)
		}
		x.Budget.Limit = need
		var res filter.Result
		took := allocs.Bytes(func() { res = f.Handle(t.Context(), phase.OnRequestBody, x) })
		if res.Outcome != filter.Continue || int64(took) > x.Budget.Peak+64<<10 { //nolint:gosec // G115: a few megabytes.
			t.Errorf("%s: %+v, allocated %d bytes, %d were reserved", name, res, took, x.Budget.Peak)
		}
		if x.Budget.Peak != need || x.Budget.Reserved != 0 {
			t.Errorf("%s: %d bytes were reserved, want %d; %d stay", name, x.Budget.Peak, need, x.Budget.Reserved)
		}
	}
}

// TestBodyIsGivenBack ends a call in every way there is and checks that what was
// reserved for the body is given back each time, and that a request without a JSON
// body reserves nothing.
func TestBodyIsGivenBack(t *testing.T) {
	const reads = "package ruralz\nallow if to_number(input.request.body.amount) < 1000"
	for name, tt := range map[string]struct {
		module, body string
		canceled     bool
		outcome      filter.Outcome
		kind         string
	}{
		"allow":               {reads, `{"amount":250}`, false, filter.Continue, ""},
		"deny":                {reads, `{"amount":2500}`, false, filter.Respond, ""},
		"error of a built-in": {reads, `{"amount":"much"}`, false, filter.CannotDecide, errTypeEval},
		"canceled request": {
			"package ruralz\nallow if {\n\tsome x in numbers.range(1, 100000)\n\tsome y in numbers.range(1, 100000)\n\tx + y < input.request.body.amount\n}",
			`{"amount":-1}`, true, filter.CannotDecide, errTypeDeadline,
		},
		"number that OPA refuses": {reads, `{"amount":1e999999999}`, false, filter.CannotDecide, errTypeInput},
	} {
		t.Run(name, func(t *testing.T) {
			f := build(t, Factory{}, env(t, tt.module, nil, bodyOnly, &decisions{}))
			x := exchange(withBody(t, tt.body), nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			res := f.Handle(ctx, phase.OnRequestBody, x)
			if res.Outcome != tt.outcome {
				t.Errorf("result %+v, want outcome %v", res, tt.outcome)
			}
			if ee, ok := errors.AsType[*evalError](res.Err); ok != (tt.kind != "") || ok && ee.ErrorType() != tt.kind {
				t.Errorf("error %v, want kind %q", res.Err, tt.kind)
			}
			if x.Budget.Peak == 0 || x.Budget.Reserved != 0 {
				t.Errorf("%d bytes were reserved for the body, %d stay", x.Budget.Peak, x.Budget.Reserved)
			}
		})
	}
	f := build(t, Factory{}, env(t, "package ruralz\nallow if input.request.body == null", nil, bodyOnly, nil))
	v := vars(t)
	v.Request.Body = nil
	x := exchange(v, nil)
	x.Budget.Exhausted = true
	if res := f.Handle(t.Context(), phase.OnRequestBody, x); res.Outcome != filter.Continue || x.Budget.Calls != 0 {
		t.Errorf("a request without a body: %+v after %d reservations, want an allow without one", res, x.Budget.Calls)
	}
}

// TestResultIsNotCopied checks that a rule whose value is the body itself, or a part
// of it, denies without a copy of that value.
func TestResultIsNotCopied(t *testing.T) {
	measureHeap(t)
	v := withBody(t, `{"approved":`+list(4000, `{"by":"x"}`)+`}`)
	took := func(module string) uint64 {
		rec := &decisions{}
		f := build(t, Factory{}, env(t, module, nil, bodyOnly, rec))
		n := allocs.Least(3, func() { _ = f.Handle(t.Context(), phase.OnRequestBody, exchange(v, nil)) })
		if rec.allows != 0 || len(slices.Compact(rec.denies)) != 1 || rec.denies[0] != CodeDenied {
			t.Errorf("%s: decisions %+v, want denials", strings.ReplaceAll(module, "\n", "; "), rec)
		}
		return n
	}
	same := took("package ruralz\nallow if input.request.body.approved == true")
	if got := took("package ruralz\nallow := input.request.body.approved"); got > same+64<<10 {
		t.Errorf("a rule whose value is a part of the body allocates %d bytes, one that compares it %d", got, same)
	}
}
