// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestStepsReserveFirst: what a composition builds from the bodies of its steps, the
// values that later steps read, those it merges, the array of a target with "*" and
// the merged body, is reserved before it is built, so the heap never holds more than
// the budget gave out. Where there is no room the step, or the merge, fails with
// RZ-RT-004 and took no more than there was, and whatever ends the request leaves
// nothing behind.
func TestStepsReserveFirst(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what allocations take")
	}
	const (
		mib = 1 << 20
		// beside is what a request has beside what is reserved for its bodies.
		beside = 8 << 10
	)
	objects := `[` + strings.Repeat(`{"a":1},`, 32<<10) + `{"a":1}]`
	nested := `[` + strings.Repeat(`{"a":{}},`, 32<<10) + `{"a":{}}]`
	long := `{"text":"` + strings.Repeat("x", mib) + `"}`
	all := stepTo("first", "first", "/f")
	all.Group, all.Collection = "all", ptr(true)
	targeted := all
	targeted.Target = "*.a"
	later := stepTo("later", "later", "/l")
	later.When = "steps.first.body != null"
	tests := []struct {
		name  string
		mode  v1alpha1.CompositionMode
		steps []v1alpha1.CompositionStep
		// text is the body of the first step.
		text string
		// least is the least that is reserved at the peak, for each byte of text.
		least float64
		// tight are totals of the budget that are too small.
		tight []int64
		// broken is the code of the request when the text ends in an error.
		broken string
	}{
		{
			name: "a merged step", mode: v1alpha1.CompositionModeAggregate, steps: []v1alpha1.CompositionStep{all},
			text: objects, least: 15, tight: []int64{mib, 2 * mib, 4 * mib}, broken: CodeStepFailed,
		},
		{
			name: "a target of many", mode: v1alpha1.CompositionModeAggregate, steps: []v1alpha1.CompositionStep{targeted},
			text: nested, least: 15, tight: []int64{mib, 4 * mib, 5 * mib}, broken: CodeStepFailed,
		},
		{
			name: "a merged body", mode: v1alpha1.CompositionModeAggregate, steps: []v1alpha1.CompositionStep{stepTo("first", "first", "/f")},
			text: long, least: 2, tight: []int64{2*mib + mib/2}, broken: CodeStepFailed,
		},
		{
			// A body that is not JSON reads as null.
			name: "a body that a later step reads", mode: v1alpha1.CompositionModeSequential, steps: []v1alpha1.CompositionStep{stepTo("first", "first", "/f"), later},
			text: objects, least: 47, tight: []int64{mib, 4 * mib, 8 * mib},
		},
	}
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, tt := range tests {
		// run forwards one request and returns the most that it reserved.
		run := func(t *testing.T, total int64, text, code string) (peak int64) {
			t.Helper()
			g := &allocs.Gauge[emit.Stripe]{}
			f := newFixture(t, "first", "later")
			f.limits.MaxResponseBodyBytes = 4 * mib
			f.budget = body.NewBudget(total, g)
			f.e = New(Deps{Clock: f.clk, Budget: f.budget, Units: f.units, Decoder: celtest.Compiler(t)})
			f.leg("first").fn = answer(func() *snapshot.UpstreamResponse { return jsonResp(200, text) })
			comp := f.compile(composition(tt.mode, tt.steps...))
			g.Watch()
			resp, err := f.forward(comp)
			if codeOf(err) != code || (err == nil) != (code == "") {
				t.Errorf("Forward = %v, want code %q", err, code)
			}
			if g.Heap.Over > beside {
				t.Errorf("the heap was %d bytes above what was reserved", g.Heap.Over)
			}
			peak = g.Peak
			if peak > total*3/4 {
				t.Errorf("reserved %d bytes, more than the %d there were", peak, total*3/4)
			}
			g.Heap = nil
			runtime.KeepAlive(text)
			if resp != nil && resp.Body != nil {
				read(t, resp)
			}
			if f.budget.Used() != 0 || g.Reserved != 0 {
				t.Errorf("%d bytes left reserved", f.budget.Used())
			}
			return peak
		}
		t.Run(tt.name, func(t *testing.T) {
			if peak := float64(run(t, 64*mib, tt.text, "")) / float64(len(tt.text)); peak < tt.least {
				t.Errorf("reserved %.1f bytes at most for each of the body, want %.1f or more", peak, tt.least)
			}
		})
		t.Run(tt.name+", an error in the last byte", func(t *testing.T) {
			run(t, 64*mib, tt.text[:len(tt.text)-1]+"x", tt.broken)
		})
		for _, total := range tt.tight {
			t.Run(tt.name+", no room", func(t *testing.T) { run(t, total, tt.text, CodeBudget) })
		}
	}
}

// TestStepsWaitWithoutTheirHeaders: the header section of a step's response counts to the
// in-flight unit of the step, so once that has gone back, while others still run, there
// is no more of it than the merge reads.
func TestStepsWaitWithoutTheirHeaders(t *testing.T) {
	f := newFixture(t, "first", "later")
	var kept weak.Pointer[string]
	f.leg("first").fn = answer(func() *snapshot.UpstreamResponse {
		// Go reads the lines of all fields into one array.
		lines := []string{"max-age=60", strings.Repeat("h", 64<<10)}
		kept = weak.Make(&lines[0])
		resp := jsonResp(200, `{"a":1}`)
		resp.Header["Cache-Control"], resp.Header["X-Long"], resp.Trailer = lines[:1:1], lines[1:], http.Header{"X-Sum": lines[1:]}
		return resp
	})
	f.leg("later").fn = func(ctx context.Context, _ upstream.Target) (*snapshot.UpstreamResponse, error) {
		for f.units.InUse() > 1 && ctx.Err() == nil {
			runtime.Gosched()
		}
		runtime.GC()
		if kept.Value() != nil {
			t.Error("the header of a step is there after its unit went back")
		}
		resp := jsonResp(200, `{"b":2}`)
		resp.Header["Cache-Control"] = []string{"max-age=90"}
		return resp, nil
	}
	resp, err := f.forward(f.compile(composition(v1alpha1.CompositionModeAggregate, stepTo("first", "first", "/f"), stepTo("later", "later", "/l"))))
	if err != nil {
		t.Fatal(err)
	}
	if got, body := resp.Header.Get("Cache-Control"), read(t, resp); got != "max-age=60" || body != `{"a":1,"b":2}` {
		t.Errorf("the merged response is %s with Cache-Control %q", body, got)
	}
}

// TestStepsOfCanceledRequest: a request whose client left while a step's body came
// leaves nothing reserved.
func TestStepsOfCanceledRequest(t *testing.T) {
	for _, mode := range []v1alpha1.CompositionMode{v1alpha1.CompositionModeAggregate, v1alpha1.CompositionModeSequential} {
		f := newFixture(t, "first", "later")
		ctx, cancel := context.WithCancel(t.Context())
		f.leg("first").fn = func(context.Context, upstream.Target) (*snapshot.UpstreamResponse, error) {
			cancel()
			return jsonResp(200, `[{"a":1}]`), nil
		}
		first := stepTo("first", "first", "/f")
		first.Group, first.Collection = "all", ptr(true)
		steps := []v1alpha1.CompositionStep{first}
		if mode == v1alpha1.CompositionModeSequential {
			later := stepTo("later", "later", "/l")
			later.When = "steps.first.body != null"
			steps = append(steps, later)
		}
		resp, err := f.compile(composition(mode, steps...)).Forward(ctx, f.outbound(exchange("GET", "/v1", ""), ""))
		if err == nil {
			t.Errorf("%s: Forward of a canceled request gave status %d", mode, resp.Status)
			read(t, resp)
		}
		if f.budget.Used() != 0 {
			t.Errorf("%s: %d bytes left reserved", mode, f.budget.Used())
		}
	}
}

// TestResolveReservesItsArray: the array of a target's matches is reserved at the
// size that it has, once they are counted: a target that there is no room for, or one
// that does not fit the body, takes nothing.
func TestResolveReservesItsArray(t *testing.T) {
	refused := errors.New("no room")
	path, err := jsonval.ParseDotPath("*.a")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		text  string
		limit int64
		want  int
		err   error
	}{
		{"matches", `[{"a":1},{"b":0},{"a":2},{"a":3}]`, 1 << 10, 3, nil},
		{"none", `[{"b":0}]`, 1 << 10, 0, nil},
		{"no room", `[{"a":1},{"b":0},{"a":2},{"a":3}]`, 47, 0, refused},
		{"a scalar behind matches", `[{"a":1},{"a":2},3]`, 1 << 10, 0, errTargetPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree, _, err := jsonval.Decode([]byte(tt.text), jsonval.Options{})
			if err != nil {
				t.Fatal(err)
			}
			l := &allocs.Ledger{Limit: tt.limit, Refusal: refused}
			v, err := resolve(tree, path, l)
			if !errors.Is(err, tt.err) || (err == nil) != (tt.err == nil) {
				t.Fatalf("resolve = %v, want %v", err, tt.err)
			}
			if err != nil {
				if l.Reserved != 0 {
					t.Errorf("%d bytes left reserved", l.Reserved)
				}
				return
			}
			got, _ := v.([]any)
			if len(got) != tt.want || cap(got) != tt.want || l.Reserved != jsonval.ArraySize(int64(tt.want)) {
				t.Errorf("%d matches with room for %d in %d bytes, want %d in %d", len(got), cap(got), l.Reserved, tt.want, jsonval.ArraySize(int64(tt.want)))
			}
		})
	}
}
