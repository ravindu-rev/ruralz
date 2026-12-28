// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transform

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// largeBody returns a JSON body of some 940 KB in the transform form: 8,000 items, a
// string of 300,000 bytes and one of 50,000 line feeds.
func largeBody() string {
	var b strings.Builder
	b.WriteString(`{"items":[`)
	for i := range 8000 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"sku":"` + strconv.Itoa(1_000_000+i) + `","secret":"` + strings.Repeat("x", 35) + `"}`)
	}
	b.WriteString(`],"long":"` + strings.Repeat("v", 300_000) + `","feeds":"` + strings.Repeat(`\n`, 50_000) + `"}`)
	return b.String()
}

// memoryCase is a config that rewrites the body of largeBody.
type memoryCase struct {
	name string
	cfg  *v1alpha1.TransformRequestConfig
	// most is how many bytes may be reserved at the same time for each byte of the
	// body, the rewritten body included and the one before it not.
	most float64
}

// memoryCases covers each way in which a transform rewrites a body.
func memoryCases() []memoryCase {
	built := func(src, contentType string) *v1alpha1.TransformRequestConfig {
		return &v1alpha1.TransformRequestConfig{Body: src, ContentType: ptr(contentType)}
	}
	all := removes("feeds")
	all.ArrayOps = []v1alpha1.ArrayOp{arrayOp("move", "items.*.sku", "skus"), arrayOp("append", "long", "all"), arrayOp("delete", "items.0", "")}
	all.Set = []v1alpha1.TransformRequestSet{reqSet("body", "copy", "request.body.items")}
	all.Replace = []v1alpha1.Replace{literally("items.*.secret", "x", "y"), pattern("", "v+", "w")}
	return []memoryCase{
		// The normalized body and the edited one.
		{"remove", removes("items.*.secret"), 2.1},
		{"delete", ops(arrayOp("delete", "items.0", "")), 2.1},
		// Beside them what is captured, while its text grows.
		{"move a value", ops(arrayOp("move", "long", "a.b")), 2.5},
		{"move many values", ops(arrayOp("move", "items.*.sku", "skus")), 2.4},
		{"append", ops(arrayOp("append", "items.*.sku", "skus")), 2.4},
		// The value and a body that is longer by it.
		{"set a decoded value", sets("copy", "request.body.items"), 3.2},
		{"set a short value in every item", sets("items.*.x", `"0123456789"`), 3.6},
		{"replace literal text", replaces(literally("items.*.secret", "x", "y")), 2.1},
		{"replace escaped text", replaces(literally("feeds", "\n", "\t")), 2.1},
		// The regexp package builds the string in an array of its own first.
		{"replace a pattern", replaces(pattern("long", "^(v)(v+)$", "$2-$1")), 3.6},
		{"replace a raw pattern", replaces(pattern("", `"secret":"[^"]*"`, `"secret":"***"`)), 3},
		{"replace raw literal text", replaces(literally("", "v", "ww")), 1.4},
		{"replace every byte of a raw run", replaces(pattern("", "v", "<$0>")), 3.8},
		{"build a map", built(`{"wrapped": request.body}`, "application/json"), 1.4},
		{"build a text", built("request.body.long", "text/plain"), 0.7},
		// The raw pattern comes last, over a body that is half as long again.
		{"everything", all, 5.8},
	}
}

// memoryExchange returns the Exchange of a request with the body, whose budget is
// charged with what the Filter reserves and what the message holds.
func memoryExchange(tb testing.TB, body string) (*filtertest.Exchange, *message) {
	tb.Helper()
	x, m := onRequest(tb, jsonHeader(), body, "")
	m.Budget = &x.Budget
	return x, m
}

// buildLimited compiles cfg with a request body limit.
func buildLimited(tb testing.TB, cfg *v1alpha1.TransformRequestConfig, limit int) *Filter {
	tb.Helper()
	env := buildEnv(tb, cfg, phase.ScopeRoute)
	env.Limits.MaxRequestBodyBytes = int64(limit)
	f, err := Build(context.Background(), env, RequestSpec(cfg))
	if err != nil {
		tb.Fatalf("Build: %v", err)
	}
	return f
}

// TestHandleReservesFirst runs every kind of rewrite with a budget that compares
// what it gave out with the heap: every copy of a body, with what is captured, built
// and replaced beside it, is reserved before it is made, at the size it has, and at
// the end the message holds its body alone
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
func TestHandleReservesFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	body := largeBody()
	for _, tc := range memoryCases() {
		f := buildLimited(t, tc.cfg, 4<<20)
		x, m := memoryExchange(t, body)
		x.Budget.Heap = allocs.Watch()
		wantNext(t, tc.name, f.Handle(t.Context(), phase.OnRequestBody, x))
		x.Budget.Heap.Measure(x.Budget.Reserved)
		if over := x.Budget.Heap.Over; over > 8<<10 {
			t.Errorf("%s: the heap was %d bytes above what was reserved", tc.name, over)
		}
		t.Logf("%s: at most %.2f bytes reserved for each of the body, %.2f for the new one, the heap %d above", tc.name, float64(x.Budget.Peak)/float64(len(body)), float64(len(m.Raw))/float64(len(body)), x.Budget.Heap.Over)
		if most := tc.most * float64(len(body)); float64(x.Budget.Peak) > most {
			t.Errorf("%s: at most %d bytes were reserved, want no more than %.0f for a body of %d", tc.name, x.Budget.Peak, most, len(body))
		}
		x.Budget.Heap = nil
		if held := x.Budget.Reserved; held < int64(cap(m.Raw)) || held > int64(len(m.Raw))*4/3+16<<10 {
			t.Errorf("%s: %d bytes stay reserved for a body of %d", tc.name, held, len(m.Raw))
		}
		if err := m.SetBody(t.Context(), nil); err != nil || x.Budget.Reserved != 0 {
			t.Errorf("%s: %d bytes stay reserved without a body, %v", tc.name, x.Budget.Reserved, err)
		}
	}
}

// TestHandleNoRoom refuses each reservation of every kind of rewrite in turn, with
// all that come after it. The call ends with the SPI sentinel, 503 RZ-RT-004 through
// the executor, which no failureMode opens, the message is as it was, and nothing
// stays reserved. Only the last one of a call may be refused: it is for a copy out of
// an array that the new body leaves mostly empty, which the message takes as it is.
func TestHandleNoRoom(t *testing.T) {
	body := largeBody()
	for _, tc := range memoryCases() {
		tc.cfg.Set = append(tc.cfg.Set, reqSet("header", "x-a", `"1"`))
		f := buildLimited(t, tc.cfg, 4<<20)
		for after := 0; ; after++ {
			x, m := memoryExchange(t, body)
			x.Budget.After, x.Budget.Exhausted = after, after == 0
			res := f.Handle(t.Context(), phase.OnRequestBody, x)
			if after > 0 && x.Budget.Calls <= after {
				wantNext(t, tc.name, res)
				break
			}
			if x.Budget.Calls == after+1 && res.Outcome == filter.Continue && x.Budget.Reserved >= int64(cap(m.Raw)) {
				continue
			}
			if res.Outcome != filter.CannotDecide || res.Code != "" || res.Err != filter.ErrBudget { //nolint:errorlint // the sentinel itself
				t.Fatalf("%s with %d reservations: Handle = %+v, want filter.ErrBudget", tc.name, after, res)
			}
			if string(m.Raw) != body || m.Hdr.Get("X-A") != "" || x.Budget.Reserved != 0 {
				t.Fatalf("%s with %d reservations: %d bytes stay reserved, the header is %v", tc.name, after, x.Budget.Reserved, m.Hdr)
			}
		}
	}
}

// TestHandleFailuresHoldNothing checks that a call that fails after it took memory
// gives all of it back, and never took more than the budget had.
func TestHandleFailuresHoldNothing(t *testing.T) {
	body := largeBody()
	twice := sets("copy", "request.body")
	for _, tc := range []struct {
		name  string
		cfg   *v1alpha1.TransformRequestConfig
		body  string
		limit int
		spoil func(m *message)
		kind  string
		err   error
	}{
		{name: "an error in the last byte", cfg: removes("long"), body: body[:len(body)-1] + "]", kind: errTypeNullBody},
		{name: "two members of one name at the end", cfg: removes("long"), body: body[:len(body)-1] + `,"long":1}`, kind: errTypeNullBody},
		{name: "a path error at the end", cfg: ops(arrayOp("move", "items.*.sku", "long.x")), body: body, kind: errTypePath},
		{name: "over the output cap", cfg: twice, body: body, limit: len(body) + 1000, kind: errTypeOutputCap},
		{name: "a value over the output cap", cfg: sets("copy", "[request.body, request.body]"), body: body, limit: len(body) + 1000, kind: errTypeOutputCap},
		{name: "a raw text over the output cap", cfg: replaces(pattern("", "v", "<$0>")), body: body, limit: len(body) + 1000, kind: errTypeOutputCap},
		{name: "a built text that is not JSON", cfg: &v1alpha1.TransformRequestConfig{Body: "request.body.long"}, body: body, kind: errTypeInvalidValue},
		{name: "a value without a JSON form", cfg: sets("copy", `[request.body, double("NaN")]`), body: body, kind: errTypeResultType},
		{name: "a canceled request", cfg: twice, body: body, spoil: func(m *message) { m.bodyErr = context.Canceled }, err: context.Canceled},
		{name: "a message that takes no body", cfg: twice, body: body, spoil: func(m *message) { m.setBodyErr = filter.ErrTooLarge }, err: filter.ErrTooLarge},
	} {
		if tc.limit == 0 {
			tc.limit = 4 << 20
		}
		f := buildLimited(t, tc.cfg, tc.limit)
		x, m := memoryExchange(t, body)
		m.Raw = []byte(tc.body)
		if tc.spoil != nil {
			tc.spoil(m)
		}
		x.Budget.Limit = 6 << 20
		res := f.Handle(t.Context(), phase.OnRequestBody, x)
		if res.Outcome != filter.CannotDecide || errorType(res) != tc.kind || tc.err != nil && !errors.Is(res.Err, tc.err) {
			t.Errorf("%s: Handle = %+v (error type %q)", tc.name, res, errorType(res))
		}
		if x.Budget.Reserved != 0 || x.Budget.Peak > x.Budget.Limit || string(m.Raw) != tc.body {
			t.Errorf("%s: %d bytes stay reserved, %d were at most", tc.name, x.Budget.Reserved, x.Budget.Peak)
		}
	}
}

// TestSetTooLongValue covers a value that alone is over the output cap: it is
// output_cap only where the entry's path has a place for it, as nothing is written
// anywhere else.
func TestSetTooLongValue(t *testing.T) {
	const in = `{"list":[],"text":"x","items":[{}]}`
	value := `"` + strings.Repeat("0", 100) + `"`
	for path, kind := range map[string]string{
		"list.*.x":  "",
		"text.x":    errTypePath,
		"list.x":    errTypePath,
		"x":         errTypeOutputCap,
		"items.*.x": errTypeOutputCap,
	} {
		f := buildLimited(t, sets(path, value), 60)
		x, m := onRequest(t, jsonHeader(), in, "")
		res := f.Handle(t.Context(), phase.OnRequestBody, x)
		if kind == "" {
			wantNext(t, path, res)
		} else {
			wantUndecided(t, path, res, kind)
		}
		if string(m.Raw) != in || m.setBodies != 0 {
			t.Errorf("%s: body %s", path, m.Raw)
		}
	}
}

// TestResponseReservesFirst checks a response, on whose leg the step's own cap
// bounds what is reserved: a transform.response that builds a body past it ends
// there and holds nothing.
func TestResponseReservesFirst(t *testing.T) {
	body := largeBody()
	f := build(t, &v1alpha1.TransformResponseConfig{Body: `{"a": response.body, "b": response.body, "c": response.body}`}, phase.ScopeUpstream)
	h := jsonHeader()
	x, m := onResponse(t, http.StatusOK, h, body)
	m.Budget = &x.Budget
	x.LegV = &filter.Leg{MaxBodyBytes: int64(len(body)) + 1000}
	wantUndecided(t, "over the step's cap", f.Handle(t.Context(), phase.OnUpstreamResponseBody, x), errTypeOutputCap)
	if most := int64(len(body))*9/4 + 32<<10; x.Budget.Peak > most || x.Budget.Reserved != 0 {
		t.Errorf("at most %d bytes were reserved, want %d; %d stay", x.Budget.Peak, most, x.Budget.Reserved)
	}
}

// TestGrowing compares the bound of what the regexp package takes for a result with
// append itself, which that builds its results with: while append moves a slice, the
// old array and the new one are both there.
func TestGrowing(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // The seed is fixed, so that each run has the same sizes.
	source := make([]byte, 1<<20)
	closest := 0.0
	for range 3000 {
		size, piece := 1+r.IntN(1<<r.IntN(21)), 1+r.IntN(1<<r.IntN(16))
		var b []byte
		peak := 0
		for len(b) < size {
			before := cap(b)
			b = append(b, source[:min(piece, size-len(b))]...)
			if cap(b) != before {
				peak = max(peak, before+cap(b))
			}
		}
		if int64(peak) > growing(size) {
			t.Errorf("%d bytes in pieces of %d take %d, more than %d", size, piece, peak, growing(size))
		}
		if size > 1<<18 {
			closest = max(closest, float64(peak)/float64(growing(size)))
		}
	}
	if closest < 0.9 {
		t.Errorf("append takes %.2f of the bound at most", closest)
	}
}
