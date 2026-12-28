// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package cedar

import (
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// onBody returns an exchange of the request of vars with the body.
func onBody(tb testing.TB, body string) *filtertest.Exchange {
	tb.Helper()
	v := vars(tb)
	v.Request.Body = celtest.JSON(tb, body)
	return &filtertest.Exchange{VarsV: v, Msg: &filtertest.Message{}}
}

// TestBodyIsReservedFirst runs a Policy that reads the body with budgets of every size
// up to what the value of Cedar takes. Where the budget is too small, the call ends with
// the SPI sentinel, 503 RZ-RT-004 through the executor, and counts no decision, before
// it converts anything; else it decides. Nothing stays reserved
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
func TestBodyIsReservedFirst(t *testing.T) {
	measureHeap(t)
	body := `{"amount":250,"lines":` + list(4000, `{"sku":"a-#"}`) + `}`
	need := valueSize(decoded(t, body))
	rec := &decisions{}
	f := build(t, `permit(principal, action, resource) when { context.request.body != {} };`, nil, bodyOnly, rec)
	for _, limit := range []int64{1, need / 2, need - 1} {
		x := onBody(t, body)
		x.Budget.Limit = limit
		var res filter.Result
		took := allocs.Bytes(func() { res = f.Handle(t.Context(), f.decide, x) })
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
	x := onBody(t, body)
	x.Budget.Limit = need
	if res := f.Handle(t.Context(), f.decide, x); res.Outcome != filter.Continue || rec.allows != 1 {
		t.Errorf("with all %d bytes: %+v, want an allow", need, res)
	}
	if x.Budget.Peak != need || x.Budget.Reserved != 0 {
		t.Errorf("%d bytes were reserved, want %d; %d stay", x.Budget.Peak, need, x.Budget.Reserved)
	}
}

// TestOnlyWhatIsReadIsReserved decides over a large body of which the policies name two
// members, and ask whether a third is there, and checks that only these are reserved.
func TestOnlyWhatIsReadIsReserved(t *testing.T) {
	lines := list(4000, `{"sku":"a-#"}`)
	x := onBody(t, `{"amount":250,"lines":`+lines+`,"notes":`+lines+`,"tags":["a","b"]}`)
	f := build(t, `permit(principal, action, resource) when { context.request.body.amount == 250 && context.request.body.tags.contains("a") && context.request.body has lines };`, nil, bodyOnly, nil)
	if res := handleOn(t, f, x); res.Outcome != filter.Continue {
		t.Errorf("%+v, want an allow", res)
	}
	if want := valueSize(decoded(t, `{"amount":250,"lines":[],"tags":["a","b"]}`)); x.Budget.Peak != want || x.Budget.Reserved != 0 {
		t.Errorf("%d bytes were reserved, want %d; %d stay", x.Budget.Peak, want, x.Budget.Reserved)
	}
}

// TestBodyIsGivenBack ends a call in every way there is and checks that what was
// reserved for the body is given back each time, and that a request without a JSON
// body reserves nothing.
func TestBodyIsGivenBack(t *testing.T) {
	const reads = `permit(principal, action, resource) when { decimal(context.request.body.amount).lessThan(decimal("1000.0")) };`
	for name, tt := range map[string]struct {
		body    string
		outcome filter.Outcome
	}{
		"allow":             {`{"amount":"250.0"}`, filter.Continue},
		"deny":              {`{"amount":"2500.0"}`, filter.Respond},
		"error of a policy": {`{"amount":"much.0"}`, filter.CannotDecide},
	} {
		x := onBody(t, tt.body)
		if res := handleOn(t, build(t, reads, nil, bodyOnly, nil), x); res.Outcome != tt.outcome {
			t.Errorf("%s: %+v, want outcome %v", name, res, tt.outcome)
		}
		if x.Budget.Peak == 0 || x.Budget.Reserved != 0 {
			t.Errorf("%s: %d bytes were reserved for the body, %d stay", name, x.Budget.Peak, x.Budget.Reserved)
		}
	}
	x := onBody(t, "null")
	x.Budget.Exhausted = true
	if res := handleOn(t, build(t, `permit(principal, action, resource) unless { context.request has body };`, nil, bodyOnly, nil), x); res.Outcome != filter.Continue || x.Budget.Calls != 0 {
		t.Errorf("a request without a body: %+v after %d reservations, want an allow without one", res, x.Budget.Calls)
	}
}

// handleOn runs f on x in its decision Phase.
func handleOn(t *testing.T, f *Filter, x *filtertest.Exchange) filter.Result {
	t.Helper()
	return f.Handle(t.Context(), f.decide, x)
}

// TestQuotedTextIsReserved gives Policies whose rules parse a text of the body as an
// address or as a decimal one that is neither, among them a number that no decimal has
// room for, which Cedar has as a text. The error of cedar-go quotes the text, so that
// takes memory too: it is reserved with the value, and a budget without room for it
// refuses the call. However many policies would err, one of them does, and the others do
// not run.
func TestQuotedTextIsReserved(t *testing.T) {
	measureHeap(t)
	const n = 1 << 18
	digits := "1." + strings.Repeat("0", n) + "e1"
	values := map[string][2]string{"a long number": {digits, digits}}
	for kind, text := range texts(n) {
		values[kind] = [2]string{`"` + strings.NewReplacer(`"`, `\"`, "\x01", `\u0001`).Replace(text) + `.x"`, text + ".x"}
	}
	for kind, v := range values {
		body, text := `{"a":`+v[0]+`}`, v[1]
		for call, policy := range map[string]string{
			"decimal": `permit(principal, action, resource) when { decimal(context.request.body.a).lessThan(decimal("1.0")) };`,
			"ip":      `permit(principal, action, resource) when { ip(context.request.body.a).isIpv4() };`,
		} {
			f := build(t, strings.Repeat(policy, 20), nil, bodyOnly, nil)
			value := valueSize(decoded(t, body))
			need := value + quotedText(text)
			x := onBody(t, body)
			x.Budget.Limit = need - 1
			if res := handleOn(t, f, x); !errors.Is(res.Err, filter.ErrBudget) || x.Budget.Reserved != 0 {
				t.Errorf("%s of %s: %+v without room for the error, %d stay reserved", call, kind, res, x.Budget.Reserved)
			}
			x.Budget.Limit = need
			var res filter.Result
			// Two thirds of what one error takes in all is garbage before the rest is made.
			if took := allocs.Bytes(func() { res = handleOn(t, f, x) }); int64(took) > 7*need/2+64<<10 { //nolint:gosec // G115: a few megabytes.
				t.Errorf("%s of %s: allocated %d bytes, reserved %d for the value and %d for the error", call, kind, took, value, need-value)
			}
			var ee *evalError
			if res.Outcome != filter.CannotDecide || !errors.As(res.Err, &ee) || ee.ErrorType() != errTypePolicy {
				t.Errorf("%s of %s: %+v, want a policy that errs", call, kind, res)
			}
			if x.Budget.Peak != need || x.Budget.Reserved != 0 {
				t.Errorf("%s of %s: %d bytes were reserved, want %d; %d stay", call, kind, x.Budget.Peak, need, x.Budget.Reserved)
			}
		}
	}
}

// TestDecidesAsCedarDoes checks that the policies, of which those that parse a text of
// the body run one by one, over the part of the request that they read, decide as
// cedar.Authorize does over all of them and all of it: one that errs decides nothing, a
// forbid denies, a permit allows, and none of them denies.
func TestDecidesAsCedarDoes(t *testing.T) {
	kinds := []string{
		`permit(principal, action, resource);`,
		`permit(principal, action, resource) when { principal.tier == "silver" };`,
		`forbid(principal, action, resource);`,
		`forbid(principal, action, resource) when { principal.tier == "silver" };`,
		`permit(principal, action, resource) when { principal.absent == "x" };`,
		`permit(principal, action, resource) when { decimal(context.request.body.low).lessThan(decimal("1.0")) };`,
		`permit(principal, action, resource) when { decimal(context.request.body.high).lessThan(decimal("1.0")) };`,
		`forbid(principal, action, resource) when { ip(context.request.body.home).isLoopback() };`,
		`forbid(principal, action, resource) when { ip(context.request.body.away).isLoopback() };`,
		`forbid(principal, action, resource) when { ip(context.request.body.low).isLoopback() };`,
		`permit(principal, action, resource) when { context.request.body has lines && context.request.body.lines.contains({"sku": "a"}) };`,
		`permit(principal, action, resource) when { context.request.body.numbers.containsAny([decimal("1.5"), 7]) };`,
		`permit(principal, action, resource) when { context.request.body.lines == [] };`,
		`permit(principal, action, resource) when { context.request.body.lines.sku == "a" };`,
		`forbid(principal, action, resource) when { context.request.body has deep.a.c };`,
		`forbid(principal, action, resource) when { context.request.body.deep.a.b == 2 || context.request.body.deep.d.isEmpty() };`,
		`forbid(principal, action, resource) unless { context.source has ip && context.source.ip.isIpv4() && context.request.headers has "x-tenant" };`,
		`forbid(principal, action, resource) unless { context has auth && context.auth has claims && context.auth.claims has sub };`,
		`forbid(principal, action, resource) when { (if context.request.body has deep then context.request.body.deep else context.request).a.b == 2 };`,
		`forbid(principal, action, resource) when { context == {} || context.request.body == {"low": "0.5"} };`,
	}
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: policy sets of a test from a fixed seed.
	outcomes := map[filter.Outcome]int{}
	for i := range 300 {
		set := make([]string, 1+r.IntN(5))
		for j := range set {
			set[j] = kinds[r.IntN(len(kinds))]
		}
		if i == 0 {
			set = nil
		}
		text := strings.Join(set, "\n")
		rec := &decisions{}
		f := build(t, "// "+strconv.Itoa(i)+"\n"+text, nil, bodyOnly, rec)
		v := vars(t)
		v.Request.Body = celtest.JSON(t, `{"low":"0.5","high":"1.5","home":"127.0.0.1","away":"192.0.2.1","lines":[{"sku":"b"},{"sku":"a"}],
			"numbers":[7,7.5],"deep":{"a":{"b":`+strconv.Itoa(1+r.IntN(2))+`},"d":[1]}}`)
		if r.IntN(2) == 0 {
			v.Auth.Claims = celtest.JSON(t, `{"sub":"u1"}`)
		}
		in, err := expr.BaseJSON(v, true)
		if err != nil {
			t.Fatal(err)
		}
		req, ents, err := request(v, in, in, f.prog.Entities, nil)
		if err != nil {
			t.Fatal(err)
		}
		decision, d := cedar.Authorize(f.prog.Policies, ents, req)
		want := filter.Respond
		switch {
		case len(d.Errors) > 0:
			want = filter.CannotDecide
		case decision == cedar.Allow:
			want = filter.Continue
		}
		if res := handle(t, f, v); res.Outcome != want {
			t.Errorf("%s: %+v, want outcome %v", text, res, want)
		}
		outcomes[want]++
	}
	if len(outcomes) != 3 {
		t.Errorf("outcomes %v, want each of them", outcomes)
	}
}
