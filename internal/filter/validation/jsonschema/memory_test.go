// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonschema

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// TestHandleReservesFirst: a body is decoded into memory that is reserved before
// it is taken, at the size that its values really have, so the heap never holds more
// than the budget gave out. Where there is no room, the decode ends there with
// filter.ErrBudget (503 RZ-RT-004 through the executor) and took no more than there
// was. Whatever ends validation, nothing stays reserved
// (docs/architecture/02-configuration-model.md "Body buffering and limits").
func TestHandleReservesFirst(t *testing.T) {
	requireMeter(t)
	const (
		mib = 1 << 20
		// beside is what Handle holds beside what it reserves.
		beside = 4 << 10
	)
	flat := "{" + joined(48<<10, func(i int) string { return fmt.Sprintf(`"%d":1`, i) }) + "}"
	objects := denseArray(48<<10, `{"a":1}`, 0)
	digits := denseArray(192<<10, `1`, 0)
	tests := []struct {
		name, schema, body string
		// raw is limits.maxRequestBodyBytes, and room what the budget has.
		raw, room int64
		// want is why Handle cannot decide, and detail that of a refusal.
		want   error
		detail string
		// least is the least that is reserved at the peak, for each byte of the body.
		least float64
	}{
		{name: "a flat object", schema: `{"type":"object"}`, body: flat, raw: 4 * mib, least: 9},
		{name: "one-member objects", schema: `{"type":"array"}`, body: objects, raw: 4 * mib, least: 46},
		{name: "digits", schema: `{"type":"array"}`, body: digits, raw: 4 * mib, least: 20},
		{name: "a flat object, no room", schema: `{"type":"object"}`, body: flat, raw: 4 * mib, room: 2 * mib, want: filter.ErrBudget},
		{name: "one-member objects, no room", schema: `{"type":"array"}`, body: objects, raw: 4 * mib, room: 8 * mib, want: filter.ErrBudget},
		{name: "digits, no room", schema: `{"type":"array"}`, body: digits, raw: 4 * mib, room: 4 * mib, want: filter.ErrBudget},
		{name: "no room for the pass", schema: `{"type":"array"}`, body: `[{"a":1}]`, raw: 4 * mib, room: 16 << 10, want: filter.ErrBudget},
		{name: "a refused body", schema: `{"type":"array","maxItems":1}`, body: objects, raw: 4 * mib, detail: DetailMismatch + " at /maxItems", least: 46},
		{name: "over the decoded limit", schema: `{"type":"array"}`, body: digits, raw: mib / 2, want: filter.ErrTooLarge},
		{name: "over the working-set limit", schema: `{"type":"array","items":` + oneOfConsts(8) + `}`, body: digits, raw: 4 * mib, want: errWorkingSetTooLarge, least: 20},
		{name: "an error in the last byte", schema: `{"type":"array"}`, body: objects[:len(objects)-1] + "}", raw: 4 * mib, detail: DetailInvalid, least: 46},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := buildFilter(t, tt.schema, tt.raw)
			x, _ := exchange("application/json", []byte(tt.body))
			x.Budget.Limit, x.Budget.Heap = tt.room, allocs.Watch()
			r := f.Handle(t.Context(), phase.OnRequestBody, x)
			over := x.Budget.Heap.Over
			x.Budget.Heap = nil
			runtime.KeepAlive(x)
			switch {
			case tt.want != nil:
				if r.Outcome != filter.CannotDecide || !errors.Is(r.Err, tt.want) {
					t.Errorf("Handle = %+v, want %v", r, tt.want)
				}
			case tt.detail != "":
				if got := detailOf(t, r); got != tt.detail {
					t.Errorf("detail = %q, want %q", got, tt.detail)
				}
			case r.Outcome != filter.Continue:
				t.Errorf("Handle = %+v, want Continue", r)
			}
			t.Logf("%d bytes reserved at most, %.1f for each of the body; the heap %d above", x.Budget.Peak, float64(x.Budget.Peak)/float64(len(tt.body)), over)
			if over > beside {
				t.Errorf("the heap was %d bytes above what was reserved", over)
			}
			if float64(x.Budget.Peak) < tt.least*float64(len(tt.body)) {
				t.Errorf("reserved %d bytes at most, want %.0f for each of the %d of the body", x.Budget.Peak, tt.least, len(tt.body))
			}
			if x.Budget.Reserved != 0 {
				t.Errorf("%d bytes left reserved", x.Budget.Reserved)
			}
		})
	}
	t.Run("a canceled request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		x, _ := exchange("application/json", []byte(objects))
		if r := buildFilter(t, `true`, 4*mib).Handle(ctx, phase.OnRequestBody, x); !errors.Is(r.Err, context.Canceled) || x.Budget.Reserved != 0 {
			t.Errorf("Handle = %+v, %d bytes left reserved", r, x.Budget.Reserved)
		}
	})
}

// TestHandleManyAtOnce: requests that come at once and need more memory together
// than there is get their answer one way or the other, never take more than there
// is, and leave the budget whole for the next.
func TestHandleManyAtOnce(t *testing.T) {
	f := buildFilter(t, `{"type":"array"}`, 1<<20)
	x, _ := exchange("application/json", []byte(denseArray(4<<10, `{"a":1}`, 0)))
	// One body takes some 1.5 MiB while it is validated.
	x.Budget.Limit = 6 << 20
	results := make(chan filter.Result)
	ctx := t.Context()
	const requests = 16
	for range requests {
		go func() { results <- f.Handle(ctx, phase.OnRequestBody, x) }()
	}
	for range requests {
		if r := <-results; r.Outcome != filter.Continue && !errors.Is(r.Err, filter.ErrBudget) {
			t.Errorf("Handle = %+v, want Continue or ErrBudget", r)
		}
	}
	if x.Budget.Reserved != 0 || x.Budget.Peak > x.Budget.Limit {
		t.Errorf("%d bytes left reserved, %d at most", x.Budget.Reserved, x.Budget.Peak)
	}
	if r := f.Handle(t.Context(), phase.OnRequestBody, x); r.Outcome != filter.Continue {
		t.Errorf("Handle afterwards = %+v, want Continue", r)
	}
}
