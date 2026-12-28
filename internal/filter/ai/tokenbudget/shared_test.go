// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tokenbudget

import (
	"maps"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestSharedQuota: a request charges a Consumer quota once, whichever of its
// Policies names it: a later one takes the decision of the Policy that reserves,
// counts it as its own, makes no call and settles nothing.
func TestSharedQuota(t *testing.T) {
	daily := statestore.BudgetCounter{Quota: "daily", Window: 24 * time.Hour}
	eur := amount("1", 24*time.Hour)
	eur.Currency = "EUR"
	tests := []struct {
		name string
		// quota is what the Consumer has under the name, and names what the
		// Policies first and second name.
		quota  v1alpha1.TokenBudgetLimit
		names  [2]string
		modes  [2]v1alpha1.FailureMode
		fail   bool
		want   [2]string
		counts [2]string
		trips  int
		// settled is how many settlements the request leaves, and holds what the
		// counter is charged for the 1100 tokens that it used.
		settled int
		holds   int64
	}{
		{
			"the first reserves", tokens(100_000, 24*time.Hour),
			[2]string{"daily", "daily"},
			[2]v1alpha1.FailureMode{closed, closed},
			false,
			[2]string{"admitted", "admitted"},
			[2]string{"reserved", "reserved"},
			1, 1, 1100,
		},
		{
			"the first is denied", tokens(1, 24*time.Hour),
			[2]string{"daily", "daily"},
			[2]v1alpha1.FailureMode{closed, closed},
			false,
			[2]string{"429 RZ-AI-006 after 49200", "undone"},
			[2]string{"denied", "denied"},
			1, 0, 0,
		},
		{
			"the first fails open, the second is closed", tokens(100_000, 24*time.Hour),
			[2]string{"daily", "daily"},
			[2]v1alpha1.FailureMode{open, closed},
			true,
			[2]string{"undecided RZ-STS-002", "admitted"},
			[2]string{"fail_open", "fail_open"},
			1, 0, 0,
		},
		{
			"the first cannot tell R, so the second asks itself", eur,
			[2]string{"daily", "daily"},
			[2]v1alpha1.FailureMode{open, closed},
			false,
			[2]string{"undecided RZ-AI-014", "undecided RZ-AI-014"},
			[2]string{"fail_open", "fail_closed"},
			0, 0, 0,
		},
		{
			"two quotas of one Consumer", tokens(100_000, 24*time.Hour),
			[2]string{"daily", "weekly"},
			[2]v1alpha1.FailureMode{closed, closed},
			false,
			[2]string{"admitted", "admitted"},
			[2]string{"reserved", "reserved"},
			2, 2, 1100,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			if tt.fail {
				fx.store.refuse(statestore.ErrFailed)
			}
			x := asks(t, consumer("acme", named("daily", tt.quota), named("weekly", tokens(100_000, 7*24*time.Hour))))
			var fs [2]*Filter
			var xs [2]filter.Exchange
			for i, name := range []string{"first", "second"} {
				fs[i], xs[i] = fx.build(t, name, tt.modes[i], quota(tt.names[i])), of(x, name)
			}
			for i, got := range fx.batch(t, fs[:], xs[:]) {
				if got != tt.want[i] {
					t.Errorf("Policy %d: %s, want %s", i, got, tt.want[i])
				}
			}
			if n := fx.store.roundTrips(); n != tt.trips {
				t.Errorf("%d calls, want %d", n, tt.trips)
			}
			modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], reported(900, 200))
			for i := range fs {
				end(t, fs[i], xs[i])
				if got := decided(fs[i]); !maps.Equal(got, map[string]uint64{tt.counts[i]: 1}) {
					t.Errorf("decisions of Policy %d = %v, want one %s", i, got, tt.counts[i])
				}
			}
			if n := fx.queue.waiting(); n != tt.settled {
				t.Errorf("%d settlements, want %d", n, tt.settled)
			}
			fx.flush(t)
			if got := fx.used(t, daily, "acme"); got != tt.holds {
				t.Errorf("the quota is charged %d, want %d", got, tt.holds)
			}
		})
	}
}

// batch runs onRequestBody of the Policies as a batch of the executor does, each
// call in a round trip of its own: every Prepare, then the calls and their
// Complete up to the first that ends the request, and Undo for the rest.
func (fx *fixture) batch(tb testing.TB, fs []*Filter, xs []filter.Exchange) []string {
	tb.Helper()
	calls, answers := make([]statestore.Call, len(fs)), make([]string, len(fs))
	for i, f := range fs {
		if r, done := f.Prepare(tb.Context(), xs[i], &calls[i]); done {
			answers[i] = answer(r)
		}
	}
	rb := statestore.NewRequestBudget(time.Second, 0)
	for i, f := range fs {
		if answers[i] != "" {
			continue
		}
		fx.store.Consume(tb.Context(), &rb, []*statestore.Call{&calls[i]})
		r := f.Complete(tb.Context(), xs[i], &calls[i])
		answers[i] = answer(r)
		if r.Outcome == filter.Respond {
			for j := i + 1; j < len(fs); j++ {
				fs[j].Undo(xs[j])
				answers[j] = "undone"
			}
			break
		}
	}
	return answers
}

// TestSharedQuotaLater: a Policy that comes after the decision counts it at once,
// and one that follows a call which was never sent has nothing to count.
func TestSharedQuotaLater(t *testing.T) {
	fx := newFixture(t)
	c := consumer("acme", named("daily", tokens(100_000, 24*time.Hour)))
	first, second := fx.build(t, "first", closed, quota("daily")), fx.build(t, "second", closed, quota("daily"))
	x := asks(t, c)
	x1, x2 := of(x, "first"), of(x, "second")
	r, _ := fx.admit(t, first, x1)
	admitted(t, r)
	r, call := fx.admit(t, second, x2)
	admitted(t, r)
	if got := decided(second); call != nil || !maps.Equal(got, map[string]uint64{"reserved": 1}) {
		t.Errorf("after the decision: call %v, decisions %v, want none and one reserved", call, got)
	}
	end(t, first, x1)
	end(t, second, x2)
	if got := decided(second); !maps.Equal(got, map[string]uint64{"reserved": 1}) {
		t.Errorf("decisions after Finish = %v, want still one", got)
	}

	x = asks(t, c)
	x1, x2 = of(x, "first"), of(x, "second")
	var calls [2]statestore.Call
	first.Prepare(t.Context(), x1, &calls[0])
	second.Prepare(t.Context(), x2, &calls[1])
	first.Undo(x1)
	second.Undo(x2)
	end(t, first, x1)
	end(t, second, x2)
	for name, f := range map[string]*Filter{"first": first, "second": second} {
		if got := decided(f); !maps.Equal(got, map[string]uint64{"reserved": 1}) {
			t.Errorf("decisions of the %s after a call that was never sent = %v, want no new one", name, got)
		}
	}
}

// TestLimitsOfTwoPolicies: the counters of config.limits belong to their Policy,
// so two with the same key and limits count apart.
func TestLimitsOfTwoPolicies(t *testing.T) {
	fx := newFixture(t)
	x := asks(t, consumer("acme"))
	cfg := keyed("consumer.name", tokens(askTokens, time.Hour))
	fs := []*Filter{fx.build(t, "first", closed, cfg), fx.build(t, "second", closed, cfg)}
	for i, got := range fx.batch(t, fs, []filter.Exchange{of(x, "first"), of(x, "second")}) {
		if got != "admitted" {
			t.Errorf("Policy %d: %s, want it admitted", i, got)
		}
	}
	for _, name := range []string{"first", "second"} {
		if got := fx.used(t, statestore.BudgetCounter{Policy: name, Unit: "tokens", Window: time.Hour}, "acme"); got != askTokens {
			t.Errorf("the counter of %s holds %d, want R", name, got)
		}
	}
}

// TestGivesBack: after Finish neither the Filter nor its pool holds anything of
// the request, and it has left no goroutine.
func TestGivesBack(t *testing.T) {
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, quota("daily"))
	c := consumer("acme", named("daily", tokens(1<<40, 24*time.Hour)))
	goroutines := runtime.NumGoroutine()
	var (
		calls   []weak.Pointer[modelcall.Calls]
		charges []weak.Pointer[filter.Charge]
		sent    []weak.Pointer[statestore.Call]
	)
	var wg sync.WaitGroup
	wg.Go(func() { // On a stack of its own, which is gone when the memory is counted.
		for range 20 {
			x := asks(t, c)
			policy := of(x, "budget")
			_, call := fx.admit(t, f, policy)
			modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], reported(900, 200))
			calls = append(calls, weak.Make(x.Calls))
			charges = append(charges, weak.Make(x.Charged.List[0]))
			sent = append(sent, weak.Make(call))
			end(t, f, policy)
			if policy.State != nil {
				t.Error("Finish left the state in the slot of the Policy")
			}
		}
	})
	wg.Wait()
	// One collection: a second one would empty the pool.
	runtime.GC()
	for i := range calls {
		if calls[i].Value() != nil || charges[i].Value() != nil || sent[i].Value() != nil {
			t.Errorf("request %d: its calls (%v), its charge (%v) or its State Store call (%v) are still held",
				i, calls[i].Value() != nil, charges[i].Value() != nil, sent[i].Value() != nil)
		}
	}
	runtime.KeepAlive(f)
	if got := runtime.NumGoroutine(); got > goroutines {
		t.Errorf("%d goroutines after the requests, %d before", got, goroutines)
	}
	if applied := fx.flush(t); applied != 20 {
		t.Errorf("%d reservations settled, want 20", applied)
	}
}

// TestConcurrent: requests that share a Filter reserve what the budget covers
// and no more, and settle each their own.
func TestConcurrent(t *testing.T) {
	const requests, covered = 64, 40
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(covered*askTokens+askTokens-1, time.Hour)))
	xs := make([]*modelcalltest.Exchange, requests)
	for i := range xs {
		xs[i] = asks(t, nil)
	}
	results := make([]filter.Result, requests)
	var wg sync.WaitGroup
	for i, x := range xs {
		wg.Go(func() { results[i], _ = fx.admit(t, f, x) })
	}
	wg.Wait()
	admittedCount := 0
	for _, r := range results {
		switch got := answer(r); got {
		case "admitted":
			admittedCount++
		case "429 RZ-AI-006 after 2400":
		default:
			t.Errorf("answer = %s", got)
		}
	}
	if admittedCount != covered {
		t.Errorf("%d requests admitted, want the %d that the budget covers", admittedCount, covered)
	}
	for i, x := range xs {
		if results[i].Outcome == filter.Continue {
			modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], reported(int64(i), 1))
		}
		wg.Go(func() { end(t, f, x) })
	}
	wg.Wait()
	want := int64(0)
	for i, r := range results {
		if r.Outcome == filter.Continue {
			want += int64(i) + 1
		}
	}
	if applied := fx.flush(t); applied != covered {
		t.Errorf("%d reservations settled, want %d", applied, covered)
	}
	if got := fx.used(t, hourly("tokens"), ""); got != want {
		t.Errorf("the counter holds %d, want %d: what every request used", got, want)
	}
}
