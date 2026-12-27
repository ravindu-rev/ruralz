// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jwtsign

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// largeBody returns a JSON body of some 840 KB: 2,000 items with claims each, claims
// with a string of 300,000 bytes, and a string of as many.
func largeBody() string {
	var b strings.Builder
	b.WriteString(`{"items":[`)
	for i := range 2000 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"n":` + strconv.Itoa(i) + `,"t":{"sub":"` + strings.Repeat("s", 60) + `","\u0065xp":` + expIn(time.Hour) + `}}`)
	}
	long := strings.Repeat("v", 300_000)
	b.WriteString(`],"claims":{"data":"` + long + `","exp":` + expIn(time.Hour) + `},"long":"` + long + `"}`)
	return b.String()
}

// memoryExchange returns the Exchange of a response with the body, whose budget is
// charged with what the Filter reserves and what the message holds.
func memoryExchange(tb testing.TB, body string) (*filtertest.Exchange, *message) {
	tb.Helper()
	x, m := onResponse(tb, http.StatusOK, jsonHeader(), body)
	m.Budget = &x.Budget
	return x, m
}

// memoryConfigs returns a config of each mode for largeBody, by name, with how many
// bytes may be reserved at the same time for each byte of the body, the rewritten
// body included and the one before it not.
func memoryConfigs() map[string]struct {
	cfg  *v1alpha1.AuthJWTSignConfig
	most float64
} {
	return map[string]struct {
		cfg  *v1alpha1.AuthJWTSignConfig
		most float64
	}{
		// The normalized body and the next one, which grows while it is written.
		"many paths": {pathsConfig(v1alpha1.JWTSignAlgorithmEdDSA, "", "items.*.t", "claims"), 4.5},
		// The claims and their token, and then the token and the body with it.
		"claims": {claimsConfig(v1alpha1.JWTSignAlgorithmES256, `{"data": response.body.items, "exp": auth.claims.exp}`, "a.b"), 3},
	}
}

// TestHandleReservesFirst runs both modes with a budget that compares what it gave
// out with the heap: every copy of the body, the claims and the token are reserved
// before they are made, and at the end the message holds its body alone
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
func TestHandleReservesFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	st := newStore(pkcs8(t, keys(t).ed))
	es := newStore(sec1(t, keys(t).p256))
	body := largeBody()
	for name, tc := range memoryConfigs() {
		keys := st
		if tc.cfg.Algorithm == v1alpha1.JWTSignAlgorithmES256 {
			keys = es
		}
		f := build(t, tc.cfg, keys)
		f.limit = 4 << 20
		// Signing once makes what the crypto packages keep.
		x, _ := memoryExchange(t, body)
		_ = f.Handle(t.Context(), phase.OnResponse, x)
		x, m := memoryExchange(t, body)
		x.Budget.Heap = allocs.Watch()
		wantNext(t, name, f.Handle(t.Context(), phase.OnResponse, x))
		x.Budget.Heap.Compare(x.Budget.Reserved)
		t.Logf("%s: at most %.2f bytes reserved for each of the body, %.2f for the new one, the heap %d above", name, float64(x.Budget.Peak)/float64(len(body)), float64(len(m.Raw))/float64(len(body)), x.Budget.Heap.Over)
		if over := x.Budget.Heap.Over; over > 32<<10 {
			t.Errorf("%s: the heap was %d bytes above what was reserved", name, over)
		}
		x.Budget.Heap = nil
		if most := tc.most * float64(len(body)); float64(x.Budget.Peak) > most {
			t.Errorf("%s: at most %d bytes were reserved, want no more than %.0f for a body of %d", name, x.Budget.Peak, most, len(body))
		}
		if held := x.Budget.Reserved; held < int64(cap(m.Raw)) || held > int64(len(m.Raw))*4/3+16<<10 {
			t.Errorf("%s: %d bytes stay reserved for a body of %d", name, held, len(m.Raw))
		}
		if err := m.SetBody(t.Context(), nil); err != nil || x.Budget.Reserved != 0 {
			t.Errorf("%s: %d bytes stay reserved without a body, %v", name, x.Budget.Reserved, err)
		}
	}
}

// TestHandleNoRoom refuses each reservation of both modes in turn, with all that come
// after it. The call ends with the SPI sentinel, 503 RZ-RT-004 through the executor,
// the message is as it was, and nothing stays reserved. Only the last one of a call
// may be refused: it is for a copy out of an array that the new body leaves mostly
// empty, which the message takes as it is.
func TestHandleNoRoom(t *testing.T) {
	st := newStore(pkcs8(t, keys(t).ed))
	body := largeBody()
	for name, tc := range memoryConfigs() {
		tc.cfg.Algorithm = v1alpha1.JWTSignAlgorithmEdDSA
		f := build(t, tc.cfg, st)
		f.limit = 4 << 20
		for after := 0; ; after++ {
			x, m := memoryExchange(t, body)
			x.Budget.After, x.Budget.Exhausted = after, after == 0
			res := f.Handle(t.Context(), phase.OnResponse, x)
			if after > 0 && x.Budget.Calls <= after {
				wantNext(t, name, res)
				break
			}
			if x.Budget.Calls == after+1 && res.Outcome == filter.Continue && x.Budget.Reserved >= int64(cap(m.Raw)) {
				continue
			}
			if res.Outcome != filter.CannotDecide || res.Code != "" || res.Err != filter.ErrBudget { //nolint:errorlint // the sentinel itself
				t.Fatalf("%s with %d reservations: Handle = %+v, want filter.ErrBudget", name, after, res)
			}
			if string(m.Raw) != body || x.Budget.Reserved != 0 {
				t.Fatalf("%s with %d reservations: %d bytes stay reserved", name, after, x.Budget.Reserved)
			}
		}
	}
}

// TestHandleFailuresHoldNothing checks that a call that fails after it took memory
// gives all of it back, and never took more than the budget had.
func TestHandleFailuresHoldNothing(t *testing.T) {
	st := newStore(pkcs8(t, keys(t).ed))
	paths := pathsConfig(v1alpha1.JWTSignAlgorithmEdDSA, "", "items.*.t", "claims", "long")
	claims := func(src string) *v1alpha1.AuthJWTSignConfig {
		return claimsConfig(v1alpha1.JWTSignAlgorithmEdDSA, src, "token")
	}
	body := largeBody()
	for _, tc := range []struct {
		name  string
		cfg   *v1alpha1.AuthJWTSignConfig
		body  string
		limit int64
		spoil func(m *message)
		kind  string
		err   error
	}{
		{name: "an error in the last byte", cfg: paths, body: body[:len(body)-1] + "]", kind: errTypeNullBody},
		{name: "a path error at the end", cfg: paths, body: body, kind: errTypePath},
		{name: "over the output cap", cfg: claims(`{"data": response.body.long, "exp": auth.claims.exp}`), body: body, limit: int64(len(body)) + 1000, kind: errTypeOutputCap},
		{name: "a token over the output cap", cfg: claims(`{"a": response.body, "b": response.body, "exp": auth.claims.exp}`), body: body, limit: int64(len(body)) + 1000, kind: errTypeOutputCap},
		{name: "claims without exp", cfg: claims(`{"data": response.body}`), body: body, kind: errTypeInvalidValue},
		{name: "claims that are no object", cfg: claims(`response.body.items`), body: body, kind: errTypeResultType},
		{name: "a value without a JSON form", cfg: claims(`{"data": response.body, "z": double("NaN"), "exp": auth.claims.exp}`), body: body, kind: errTypeResultType},
		{name: "a canceled request", cfg: paths, body: body, spoil: func(m *message) { m.bodyErr = context.Canceled }, kind: errTypeInternal, err: context.Canceled},
		{name: "a message that takes no body", cfg: claims(`{"exp": auth.claims.exp}`), body: body, spoil: func(m *message) { m.setBodyErr = filter.ErrTooLarge }, err: filter.ErrTooLarge},
	} {
		f := build(t, tc.cfg, st)
		if f.limit = 4 << 20; tc.limit > 0 {
			f.limit = tc.limit
		}
		x, m := memoryExchange(t, body)
		m.Raw = []byte(tc.body)
		if tc.spoil != nil {
			tc.spoil(m)
		}
		x.Budget.Limit = 6 << 20
		res := f.Handle(t.Context(), phase.OnResponse, x)
		if res.Outcome != filter.CannotDecide || errorType(res) != tc.kind || tc.err != nil && !errors.Is(res.Err, tc.err) {
			t.Errorf("%s: Handle = %+v (error type %q)", tc.name, res, errorType(res))
		}
		if x.Budget.Reserved != 0 || x.Budget.Peak > x.Budget.Limit || string(m.Raw) != tc.body {
			t.Errorf("%s: %d bytes stay reserved, %d were at most", tc.name, x.Budget.Reserved, x.Budget.Peak)
		}
	}
}

// TestTokenTooLong covers a token that alone is over the output cap: it is output_cap
// only where config.target has a place for it, as nothing is written anywhere else.
func TestTokenTooLong(t *testing.T) {
	st := newStore(pkcs8(t, keys(t).ed))
	const in = `{"list":[],"text":"x","items":[{}]}`
	for target, kind := range map[string]string{
		"list.*.t":  "",
		"text.t":    errTypePath,
		"t":         errTypeOutputCap,
		"items.*.t": errTypeOutputCap,
	} {
		f := build(t, claimsConfig(v1alpha1.JWTSignAlgorithmEdDSA, `{"exp": auth.claims.exp}`, target), st)
		f.limit = 100
		x, m := onResponse(t, http.StatusOK, jsonHeader(), in)
		res := f.Handle(t.Context(), phase.OnResponse, x)
		if kind == "" {
			wantNext(t, target, res)
		} else {
			wantUndecided(t, target, res, kind)
		}
		if string(m.Raw) != in || m.setBodies != 0 {
			t.Errorf("%s: body %s", target, m.Raw)
		}
	}
}

// TestCheckExpLongNumber checks an exp with a text that no NumericDate needs, which
// the check reads without a copy of it.
func TestCheckExpLongNumber(t *testing.T) {
	digits := strings.Repeat("0", 1<<20)
	f := &scratch{}
	for exp, want := range map[string]error{"1." + digits: nil, "1" + digits + "e-1048576": nil, "1" + digits: errNoExp} {
		claims := []byte(`{"exp":` + exp + `}`)
		var err error
		if took := allocs.Least(3, func() { err = checkExp(&f.sc, claims, start()) }); took > 4<<10 {
			t.Errorf("the check of an exp of %d digits takes %d bytes", len(exp), took)
		}
		if !errors.Is(err, want) {
			t.Errorf("checkExp of %d digits = %v, want %v", len(exp), err, want)
		}
	}
}
