// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/ai/tokenbudget"
	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// tbBroken are parts that break a rule of Token Budgets, each nil for the real one.
type tbBroken struct {
	// consume and settle take the place of those of the State Store.
	consume func(ctx context.Context, d statestore.Driver, calls []*statestore.Call) int
	settle  func(ctx context.Context, d statestore.Driver, w *statestore.Write)
	// enqueue takes the place of the post-commit queue, which is next.
	enqueue func(next func(statestore.WriteClass, *statestore.Write) bool, class statestore.WriteClass, w *statestore.Write) bool
	// prepare and complete take the place of those of every Filter.
	prepare  func(ctx context.Context, f *tokenbudget.Filter, x filter.Exchange, call *statestore.Call) (filter.Result, bool)
	complete func(ctx context.Context, f *tokenbudget.Filter, x filter.Exchange, call *statestore.Call) filter.Result
}

// tbBrokenStore is the State Store with what breaks a rule there.
type tbBrokenStore struct {
	statestore.Driver
	tbBroken
}

// Consume implements statestore.Store.
func (b tbBrokenStore) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	if b.consume == nil {
		return b.Driver.Consume(ctx, rb, calls)
	}
	return b.consume(ctx, b.Driver, calls)
}

// Write implements statestore.Store.
func (b tbBrokenStore) Write(ctx context.Context, batch []*statestore.Write) {
	if b.settle == nil {
		b.Driver.Write(ctx, batch)
		return
	}
	for _, w := range batch {
		b.settle(ctx, b.Driver, w)
	}
}

// tbBrokenFilter is an ai.token-budget Filter with what breaks a rule there.
type tbBrokenFilter struct {
	*tokenbudget.Filter
	tbBroken
}

// Prepare implements filter.Consumptive.
func (b tbBrokenFilter) Prepare(ctx context.Context, x filter.Exchange, call *statestore.Call) (filter.Result, bool) {
	if b.prepare == nil {
		return b.Filter.Prepare(ctx, x, call)
	}
	return b.prepare(ctx, b.Filter, x, call)
}

// Complete implements filter.Consumptive.
func (b tbBrokenFilter) Complete(ctx context.Context, x filter.Exchange, call *statestore.Call) filter.Result {
	if b.complete == nil {
		return b.Filter.Complete(ctx, x, call)
	}
	return b.complete(ctx, b.Filter, x, call)
}

// tbForgetful is an Exchange that has forgotten which counters its request has
// charged.
type tbForgetful struct{ filter.Exchange }

// Charge implements filter.Exchange.
func (tbForgetful) Charge(c filter.Counter) (rec *filter.Charge, first bool) {
	return &filter.Charge{Counter: c}, true
}

// TestTokenBudgetCatches proves that the property is worth its name: with a State
// Store, a post-commit queue or a Filter that breaks one rule of Token Budgets, some
// seed fails, for the reason the rule gives.
func TestTokenBudgetCatches(t *testing.T) {
	one := func(ctx context.Context, d statestore.Driver, w *statestore.Write) {
		d.Write(ctx, []*statestore.Write{w})
	}
	for _, tt := range []struct {
		name   string
		broken tbBroken
		want   string
	}{
		{
			name: "R is reserved past the budget",
			broken: tbBroken{consume: func(ctx context.Context, d statestore.Driver, calls []*statestore.Call) int {
				add := func(n int64) {
					for _, c := range calls {
						for i := range c.Budget.Limits {
							c.Budget.Limits[i].Limit += n
						}
					}
				}
				add(1000)
				defer add(-1000)
				return d.Consume(ctx, nil, calls)
			}},
			want: "want a denial by limit",
		},
		{
			name: "a budget is reserved though another of its script denies",
			broken: tbBroken{consume: func(ctx context.Context, d statestore.Driver, calls []*statestore.Call) int {
				n := tbScript(calls)
				for i := range n {
					if d.Consume(ctx, nil, calls[i:i+1]); !calls[i].Budget.Allowed {
						break
					}
				}
				return n
			}},
			want: "want allowed and reserved false",
		},
		{
			name: "a script leaves out budgets of its hash tag",
			broken: tbBroken{consume: func(ctx context.Context, d statestore.Driver, calls []*statestore.Call) int {
				return d.Consume(ctx, nil, calls[:1])
			}},
			want: "that share a hash tag",
		},
		{
			name: "a settlement is lost without a word",
			broken: tbBroken{settle: func(_ context.Context, _ statestore.Driver, w *statestore.Write) {
				w.Applied = true
			}},
			want: "the counter holds",
		},
		{
			name: "a settlement charges twice",
			broken: tbBroken{settle: func(ctx context.Context, d statestore.Driver, w *statestore.Write) {
				for i := range w.Settle.Charges {
					w.Settle.Charges[i].Amount *= 2
				}
				one(ctx, d, w)
			}},
			want: "the counter holds",
		},
		{
			name: "a settlement never charges more than R",
			broken: func() tbBroken {
				reserved := map[statestore.ReservationID][]statestore.BudgetLimit{}
				return tbBroken{
					consume: func(ctx context.Context, d statestore.Driver, calls []*statestore.Call) int {
						n := d.Consume(ctx, nil, calls)
						for _, c := range calls[:n] {
							reserved[c.Budget.ID] = slices.Clone(c.Budget.Limits)
						}
						return n
					},
					settle: func(ctx context.Context, d statestore.Driver, w *statestore.Write) {
						for i := range w.Settle.Charges {
							w.Settle.Charges[i].Amount = min(w.Settle.Charges[i].Amount, reserved[w.Settle.ID][i].Amount)
						}
						one(ctx, d, w)
					},
				}
			}(),
			want: "the counter holds",
		},
		{
			name: "a settlement charges the window it arrives in",
			broken: tbBroken{settle: func(ctx context.Context, d statestore.Driver, w *statestore.Write) {
				now := &statestore.Call{Kind: statestore.OpBudget, Timeout: w.Timeout, Budget: statestore.Budget{ID: w.Settle.ID, Digest: w.Settle.Digest}}
				now.Budget.ID[15]++
				for i := range w.Settle.Charges {
					c := &w.Settle.Charges[i]
					now.Budget.Limits = append(now.Budget.Limits, statestore.BudgetLimit{BudgetCounter: c.BudgetCounter, Limit: math.MaxInt64, Amount: c.Amount})
					c.Amount = 0
				}
				if one(ctx, d, w); w.Applied {
					d.Consume(ctx, nil, []*statestore.Call{now})
				}
			}},
			want: "the counter holds",
		},
		{
			name: "a request reserves less than R",
			broken: tbBroken{prepare: func(ctx context.Context, f *tokenbudget.Filter, x filter.Exchange, call *statestore.Call) (filter.Result, bool) {
				r, done := f.Prepare(ctx, x, call)
				for i := range call.Budget.Limits {
					call.Budget.Limits[i].Amount /= 2
				}
				return r, done
			}},
			want: ", want R, ",
		},
		{
			name: "two Policies charge one Consumer quota",
			broken: tbBroken{prepare: func(ctx context.Context, f *tokenbudget.Filter, x filter.Exchange, call *statestore.Call) (filter.Result, bool) {
				return f.Prepare(ctx, tbForgetful{x}, call)
			}},
			want: "it has left to ask for",
		},
		{
			name: "a request goes on though a budget does not cover it",
			broken: tbBroken{complete: func(ctx context.Context, f *tokenbudget.Filter, x filter.Exchange, call *statestore.Call) filter.Result {
				denied := call.Err == nil && !call.Budget.Allowed
				if r := f.Complete(ctx, x, call); !denied {
					return r
				}
				return filter.Next()
			}},
			want: "want {status:429 code:RZ-AI-006",
		},
		{
			name: "a call whose reply was lost is taken for one that never ran",
			broken: tbBroken{complete: func(ctx context.Context, f *tokenbudget.Filter, x filter.Exchange, call *statestore.Call) filter.Result {
				if call.Err != nil {
					call.Budget.Offered = time.Time{}
				}
				return f.Complete(ctx, x, call)
			}},
			want: "no release is on its way",
		},
		{
			name: "a reservation is given back whatever its request used",
			broken: tbBroken{enqueue: func(next func(statestore.WriteClass, *statestore.Write) bool, class statestore.WriteClass, w *statestore.Write) bool {
				for i := range w.Settle.Charges {
					w.Settle.Charges[i].Amount = 0
				}
				return next(class, w)
			}},
			want: " charges 0 in ",
		},
		{
			name: "a reservation is settled twice",
			broken: tbBroken{enqueue: func(next func(statestore.WriteClass, *statestore.Write) bool, class statestore.WriteClass, w *statestore.Write) bool {
				next(class, w)
				return next(class, w)
			}},
			want: "settles a reservation twice",
		},
		{
			name: "a reservation is never settled",
			broken: tbBroken{enqueue: func(func(statestore.WriteClass, *statestore.Write) bool, statestore.WriteClass, *statestore.Write) bool {
				return true
			}},
			want: "its reservation is not settled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var said []string
			for _, s := range tbSeeds() {
				got := judge(t, func(v testing.TB) { runTokenBudgets(v, s, tt.broken) })
				if strings.Contains(got, tt.want) {
					return
				}
				said = append(said, got)
			}
			t.Errorf("no seed failed with %q, but with %q", tt.want, said)
		})
	}
}
