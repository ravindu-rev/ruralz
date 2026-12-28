// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/statestore"
)

// tbBroken is a State Store that breaks a rule of Token Budgets.
type tbBroken struct {
	statestore.Driver
	// consume and settle take the place of the driver's, when not nil.
	consume func(ctx context.Context, d statestore.Driver, calls []*statestore.Call) int
	settle  func(ctx context.Context, d statestore.Driver, w *statestore.Write)
}

// Consume implements statestore.Store.
func (b *tbBroken) Consume(ctx context.Context, rb *statestore.RequestBudget, calls []*statestore.Call) int {
	if b.consume == nil {
		return b.Driver.Consume(ctx, rb, calls)
	}
	return b.consume(ctx, b.Driver, calls)
}

// Write implements statestore.Store.
func (b *tbBroken) Write(ctx context.Context, batch []*statestore.Write) {
	if b.settle == nil {
		b.Driver.Write(ctx, batch)
		return
	}
	for _, w := range batch {
		b.settle(ctx, b.Driver, w)
	}
}

// TestTokenBudgetCatches proves that the property is worth its name: on a
// State Store that breaks one rule of Token Budgets, some seed fails, for
// the reason the rule gives.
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
							reserved[c.Budget.ID] = c.Budget.Limits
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
	} {
		t.Run(tt.name, func(t *testing.T) {
			var said []string
			for _, s := range tbSeeds() {
				got := judge(t, func(v testing.TB) {
					runTokenBudgets(v, s, func(d statestore.Driver) statestore.Driver {
						b := tt.broken
						b.Driver = d
						return &b
					})
				})
				if strings.Contains(got, tt.want) {
					return
				}
				said = append(said, got)
			}
			t.Errorf("no seed failed with %q, but with %q", tt.want, said)
		})
	}
}
