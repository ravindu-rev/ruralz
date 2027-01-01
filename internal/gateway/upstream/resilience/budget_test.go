// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package resilience

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
)

// defaultBudget is the budget of an Upstream that sets none.
func defaultBudget() *BudgetConfig {
	c := DefaultRetryConfig().Budget
	return &c
}

// TestRetryBudgetLimit is max(min, floor(percent × originals)).
func TestRetryBudgetLimit(t *testing.T) {
	tests := []struct {
		name string
		cfg  BudgetConfig
		want map[int]int
	}{
		{"defaults", *defaultBudget(), map[int]int{
			0: 3, 1: 3, 14: 3, 15: 3, 19: 3, 20: 4, 24: 4, 25: 5, 99: 19, 100: 20, 1001: 200, 1 << 40: (1 << 40) / 5,
		}},
		{"min alone", BudgetConfig{Min: 7}, map[int]int{0: 7, 1: 7, 100000: 7}},
		{"percent alone", BudgetConfig{Percent: 10}, map[int]int{0: 0, 9: 0, 10: 1, 19: 1, 250: 25}},
		{"every leg", BudgetConfig{Percent: 100}, map[int]int{0: 0, 1: 1, 99: 99, math.MaxUint32: math.MaxUint32}},
		{"nothing", BudgetConfig{}, map[int]int{0: 0, 1: 0, 100000: 0}},
	}
	for _, tt := range tests {
		for originals, want := range tt.want {
			if got := tt.cfg.Limit(originals); got != want {
				t.Errorf("%s: Limit(%d) = %d, want %d", tt.name, originals, got, want)
			}
		}
	}
}

// TestRetryBudget admits retries up to the limit and releases them
// at leg end.
func TestRetryBudget(t *testing.T) {
	cfg := defaultBudget()
	var b RetryBudget
	for range 15 {
		b.BeginLeg()
	}
	for i := range 3 {
		if !b.TryRetry(cfg) {
			t.Fatalf("retry %d refused within max(3, 20%% of 15)", i+1)
		}
	}
	if b.TryRetry(cfg) {
		t.Fatal("a 4th retry was admitted with 15 originals")
	}
	for range 5 {
		b.BeginLeg()
	}
	if !b.TryRetry(cfg) {
		t.Fatal("a 4th retry was refused with 20 originals")
	}
	if b.TryRetry(cfg) {
		t.Fatal("a 5th retry was admitted with 20 originals")
	}
	if o, r := b.InFlight(); o != 20 || r != 4 {
		t.Fatalf("InFlight() = %d, %d", o, r)
	}
	b.EndLeg(1)
	b.EndLeg(0)
	if o, r := b.InFlight(); o != 18 || r != 3 {
		t.Fatalf("after two leg ends: %d, %d", o, r)
	}
	b.EndLeg(2) // a leg that made two retries releases both
	if o, r := b.InFlight(); o != 17 || r != 1 {
		t.Fatalf("after a two-retry leg ended: %d, %d", o, r)
	}
	// Unpaired ends never go below zero.
	b.EndLeg(-1)
	for range 40 {
		b.EndLeg(5)
	}
	if o, r := b.InFlight(); o != 0 || r != 0 {
		t.Fatalf("after draining: %d, %d", o, r)
	}
}

// TestRetryBudgetReturnRetry: a unit that is given back is free for the next retry,
// its leg stays in flight, and no return takes the count below zero.
func TestRetryBudgetReturnRetry(t *testing.T) {
	cfg := &BudgetConfig{Min: 1}
	var b RetryBudget
	b.BeginLeg()
	if !b.TryRetry(cfg) || b.TryRetry(cfg) {
		t.Fatal("a budget of one unit gave none or two")
	}
	b.ReturnRetry()
	if o, r := b.InFlight(); o != 1 || r != 0 {
		t.Fatalf("after the return: %d legs, %d retries, want 1 and 0", o, r)
	}
	if !b.TryRetry(cfg) {
		t.Fatal("the unit given back is not free")
	}
	b.ReturnRetry()
	b.ReturnRetry()
	if o, r := b.InFlight(); o != 1 || r != 0 {
		t.Fatalf("after one return too many: %d legs, %d retries, want 1 and 0", o, r)
	}
}

// TestRetryBudgetNewLimit: a Hot Reload's limit holds from the next retry on and
// counts the retries that are in flight already, which it never takes back.
func TestRetryBudgetNewLimit(t *testing.T) {
	var b RetryBudget
	for range 10 {
		b.BeginLeg()
	}
	wide, narrow := &BudgetConfig{Percent: 50}, &BudgetConfig{Percent: 20, Min: 1}
	for i := range 5 {
		if !b.TryRetry(wide) {
			t.Fatalf("retry %d refused within 50%% of 10", i+1)
		}
	}
	if b.TryRetry(narrow) {
		t.Error("the narrower limit admitted a 6th retry beside the 5 in flight")
	}
	if _, r := b.InFlight(); r != 5 {
		t.Errorf("%d retries in flight, want the 5 that the wider limit admitted", r)
	}
	b.EndLeg(4)
	if !b.TryRetry(&BudgetConfig{Min: 2}) {
		t.Error("the narrower limit refused a retry it has room for")
	}
}

// TestRetryBudgetAmplification: from 15 originals in flight the
// retries in flight stay within 20% of them, so amplification is at most
// 1.2×.
func TestRetryBudgetAmplification(t *testing.T) {
	cfg := defaultBudget()
	for originals := 15; originals <= 2000; originals++ {
		var b RetryBudget
		for range originals {
			b.BeginLeg()
		}
		retries := 0
		for b.TryRetry(cfg) {
			retries++
		}
		if float64(originals+retries) > 1.2*float64(originals) {
			t.Fatalf("%d originals admitted %d retries: amplification over 1.2", originals, retries)
		}
		if retries != cfg.Limit(originals) {
			t.Fatalf("%d originals admitted %d retries, want %d", originals, retries, cfg.Limit(originals))
		}
	}
}

// TestRetryBudgetConcurrent races legs through the budget: with n legs in
// flight, at most the limit of retries is admitted, and every count returns
// to zero.
func TestRetryBudgetConcurrent(t *testing.T) {
	const legs = 64
	cfg := defaultBudget()
	var (
		b       RetryBudget
		admit   atomic.Int64
		started sync.WaitGroup
		tried   sync.WaitGroup
		done    sync.WaitGroup
	)
	started.Add(legs)
	tried.Add(legs)
	done.Add(legs)
	gate := make(chan struct{})
	for range legs {
		go func() {
			defer done.Done()
			b.BeginLeg()
			started.Done()
			<-gate
			ok := b.TryRetry(cfg)
			if ok {
				admit.Add(1)
			}
			tried.Done()
			tried.Wait()
			n := 0
			if ok {
				n = 1
			}
			b.EndLeg(n)
		}()
	}
	started.Wait()
	close(gate)
	done.Wait()
	if got, limit := admit.Load(), int64(cfg.Limit(legs)); got != limit {
		t.Fatalf("admitted %d retries, want exactly the limit %d", got, limit)
	}
	if o, r := b.InFlight(); o != 0 || r != 0 {
		t.Fatalf("InFlight() = %d, %d after every leg ended", o, r)
	}
}

// FuzzRetryBudget checks that random legs never exceed the limit of a budget
// when a retry is admitted, and that the budget's counts equal a model's after
// every operation. The model counts every retry a leg makes, from its admission to
// the leg's end, so a leg may hold several, and gives one back that was never sent.
func FuzzRetryBudget(f *testing.F) {
	f.Add([]byte{0, 0, 0, 1, 1, 1, 1, 3, 4}, uint8(20), uint8(3))
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 1, 1, 2, 2, 2, 1}, uint8(20), uint8(3))
	f.Add([]byte{4, 4, 1, 0, 1, 2, 1, 1, 2, 2, 3, 2}, uint8(100), uint8(0))
	f.Add([]byte{0, 1, 5, 1, 1, 5, 5, 3}, uint8(0), uint8(1))
	f.Fuzz(func(t *testing.T, ops []byte, percent, least uint8) {
		cfg := &BudgetConfig{Percent: int(percent) % 101, Min: int(least)}
		var (
			b    RetryBudget
			live []int // retries each leg in flight holds
			rets int
		)
		for i, op := range ops {
			switch op % 6 {
			case 0: // a leg begins
				b.BeginLeg()
				live = append(live, 0)
			case 1, 2: // the oldest (1) or newest (2) leg wants one more retry
				if len(live) == 0 {
					continue
				}
				j := 0
				if op%6 == 2 {
					j = len(live) - 1
				}
				ok := b.TryRetry(cfg)
				if want := rets+1 <= cfg.Limit(len(live)); ok != want {
					t.Fatalf("op %d: TryRetry = %v with %d legs and %d retries", i, ok, len(live), rets)
				}
				if ok {
					live[j]++
					rets++
					// The limit holds when a retry is admitted; legs ending
					// later may leave more retries than the share of the rest.
					if rets > cfg.Limit(len(live)) {
						t.Fatalf("op %d: %d retries in flight over the limit of %d legs", i, rets, len(live))
					}
				}
			case 5: // the newest leg never sent its last retry
				if len(live) == 0 || live[len(live)-1] == 0 {
					continue
				}
				b.ReturnRetry()
				live[len(live)-1]--
				rets--
			default: // a leg ends (op 3: the oldest, op 4: the newest)
				if len(live) == 0 {
					continue
				}
				j := 0
				if op%6 == 4 {
					j = len(live) - 1
				}
				b.EndLeg(live[j])
				rets -= live[j]
				live = append(live[:j], live[j+1:]...)
			}
			if o, r := b.InFlight(); o != len(live) || r != rets {
				t.Fatalf("op %d: InFlight() = %d, %d; model %d, %d", i, o, r, len(live), rets)
			}
		}
	})
}
