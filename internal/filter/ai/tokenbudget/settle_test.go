// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tokenbudget

import (
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/price"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// reported is the end of an attempt whose provider reported the usage, and lost
// that of one which ended before it did, for the reason.
func reported(input, output int64) modelcall.End {
	return modelcall.End{Settlement: usage.SettlementReported, Usage: ai.Usage{Input: input, Output: output}}
}

func lost(why usage.Settlement, partial ai.Usage) modelcall.End {
	return modelcall.End{Settlement: why, Usage: partial}
}

// hourly is the counter of the Policy budget in the unit, per hour.
func hourly(unit string) statestore.BudgetCounter {
	return statestore.BudgetCounter{Policy: "budget", Unit: unit, Window: time.Hour}
}

// TestSettlement is the table of docs/architecture/06-ai-llm-gateway.md
// "Settlement": what a request that reserved 1500 tokens and 10500 millionths of
// a USD is charged in both, over all of its attempts.
func TestSettlement(t *testing.T) {
	const primary, backup = 0, 1
	type attempt struct {
		at  int
		end modelcall.End
	}
	cost, err := price.ParseCost("0.0042500001")
	if err != nil {
		t.Fatal(err)
	}
	stored := modelcall.Hit{Usage: ai.Usage{Input: 900, Output: 200}, Currency: "USD", Cost: cost}
	charged := stored
	charged.Charge = true
	tests := []struct {
		name           string
		attempts       []attempt
		hit            *modelcall.Hit
		tokens, micros int64
	}{
		{"the final usage", []attempt{{primary, reported(900, 200)}}, nil, 1100, 4250},
		{"the final usage, cached input included", []attempt{{backup, modelcall.End{
			Settlement: usage.SettlementReported, Usage: ai.Usage{Input: 100, CacheRead: 500, CacheWrite: 300, Output: 200},
		}}}, nil, 1100, 5700},
		{"a usage above R", []attempt{{backup, reported(2000, 500)}}, nil, 2500, 13_500},
		{"a cost that ends in half a millionth, rounded up once for all attempts", []attempt{{primary, reported(1, 0)}, {primary, reported(1, 0)}, {primary, reported(1, 0)}}, nil, 3, 8},
		{"a client that left before the first event", []attempt{{primary, lost(usage.SettlementDisconnect, ai.Usage{})}}, nil, askTokens, askMicros},
		{"a client that left in the middle, its partial usage below R", []attempt{{primary, lost(usage.SettlementDisconnect, ai.Usage{Input: 900, Output: 3})}}, nil, askTokens, askMicros},
		{"a client that left in the middle, its partial usage above R", []attempt{{backup, lost(usage.SettlementDisconnect, ai.Usage{Input: 2000, Output: 400})}}, nil, 2400, 12_000},
		{"a stream that ended early: over its cap, in a Drain or at the provider", []attempt{{primary, lost(usage.SettlementInterrupted, ai.Usage{})}}, nil, askTokens, askMicros},
		{"a whole answer without a usage", []attempt{{primary, lost(usage.SettlementNoneReported, ai.Usage{})}}, nil, askTokens, askMicros},
		{"an answer too large to hold", []attempt{{primary, lost(usage.SettlementOversized, ai.Usage{})}}, nil, askTokens, askMicros},
		{"an error status, or a provider that was never reached", []attempt{{primary, modelcall.End{Settlement: usage.SettlementFailed}}}, nil, 0, 0},
		{"a fallback after an error status", []attempt{{primary, modelcall.End{Settlement: usage.SettlementFailed}}, {backup, reported(900, 200)}}, nil, 1100, 5700},
		{"a fallback that canceled the attempt before it", []attempt{{primary, lost(usage.SettlementAbandoned, ai.Usage{})}, {backup, reported(900, 200)}}, nil, askTokens + 1100, askMicros + 5700},
		{"a retry after a reset, and a fallback after that", []attempt{
			{primary, lost(usage.SettlementInterrupted, ai.Usage{})}, {primary, lost(usage.SettlementInterrupted, ai.Usage{})}, {backup, reported(900, 200)},
		}, nil, 2*askTokens + 1100, 2*askMicros + 5700},
		{"an attempt that nobody has ended", []attempt{{primary, modelcall.End{}}}, nil, askTokens, askMicros},
		{"no attempt: a later Policy refused the request, or no candidate took it", nil, nil, 0, 0},
		{"a hit of the Semantic Cache", nil, &stored, 0, 0},
		{"a hit of the Semantic Cache under chargeHits", nil, &charged, 1100, 4251},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			f := fx.build(t, "budget", closed, limits(tokens(100_000, time.Hour), amount("1", time.Hour)))
			x := asks(t, nil)
			r, _ := fx.admit(t, f, x)
			admitted(t, r)
			for _, a := range tt.attempts {
				modelcalltest.Attempted(x.Call, x.Call.Candidates()[a.at], a.end)
			}
			if tt.hit != nil {
				x.Call.Cached(usage.CacheHit, tt.hit)
			}
			trips := fx.store.roundTrips()
			end(t, f, x)
			if n := fx.queue.waiting(); n != 1 || fx.store.roundTrips() != trips {
				t.Fatalf("onLog queued %d settlements and made %d round trips, want one settlement and no round trip", n, fx.store.roundTrips()-trips)
			}
			if applied := fx.flush(t); applied != 1 {
				t.Errorf("%d reservations settled, want 1", applied)
			}
			if got := fx.used(t, hourly("tokens"), ""); got != tt.tokens {
				t.Errorf("charged %d tokens, want %d", got, tt.tokens)
			}
			if got := fx.used(t, hourly("USD"), ""); got != tt.micros {
				t.Errorf("charged %d millionths of a USD, want %d", got, tt.micros)
			}
		})
	}
}

// TestSettlementWindow: the windows that reserved are the ones settled, also when
// they have closed before onLog, and the ones open by then hold nothing of it.
func TestSettlementWindow(t *testing.T) {
	month := statestore.BudgetCounter{Policy: "budget", Unit: "tokens", Month: true}
	for _, tt := range []struct {
		name     string
		reserved time.Time
		after    time.Duration
		// now is what the month that is open at the end holds.
		now int64
	}{
		{"the hour has closed", start(), 41 * time.Minute, 2000},
		{"the hour and the month have closed", time.Date(2026, 10, 31, 23, 50, 0, 0, time.UTC), 30 * time.Minute, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.clk.Advance(tt.reserved.Sub(start()))
			f := fx.build(t, "budget", closed, limits(tokens(100_000, time.Hour), monthly(tokens(100_000, 0))))
			x := asks(t, nil)
			r, _ := fx.admit(t, f, x)
			admitted(t, r)
			fx.clk.Advance(tt.after)
			modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], reported(1600, 400))
			end(t, f, x)
			if applied := fx.flush(t); applied != 1 {
				t.Errorf("%d reservations settled, want 1", applied)
			}
			for _, c := range []statestore.BudgetCounter{hourly("tokens"), month} {
				if got := fx.usedAt(t, c, "", tt.reserved); got != 2000 {
					t.Errorf("the window of %+v that reserved holds %d, want 2000", c, got)
				}
			}
			if got := fx.used(t, hourly("tokens"), ""); got != 0 {
				t.Errorf("the hour that is open now holds %d, want 0", got)
			}
			if got := fx.used(t, month, ""); got != tt.now {
				t.Errorf("the month that is open now holds %d, want %d", got, tt.now)
			}
		})
	}
}

// TestSettlesOnce: onLog settles a reservation once however often it runs, a
// settlement that arrives twice changes nothing, and one that the queue dropped
// leaves R charged.
func TestSettlesOnce(t *testing.T) {
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(100_000, time.Hour)))
	x := asks(t, nil)
	r, _ := fx.admit(t, f, x)
	admitted(t, r)
	modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], reported(900, 200))
	f.Handle(t.Context(), phase.OnLog, x)
	end(t, f, x)
	if n := fx.queue.waiting(); n != 1 {
		t.Fatalf("%d settlements after two onLog, want 1", n)
	}
	again := fx.queue.writes[0]
	if applied := fx.flush(t); applied != 1 {
		t.Errorf("%d reservations settled, want 1", applied)
	}
	fx.queue.writes = append(fx.queue.writes, again)
	if applied := fx.flush(t); applied != 0 {
		t.Error("the settlement applied a second time")
	}
	if got := fx.used(t, hourly("tokens"), ""); got != 1100 {
		t.Errorf("the counter holds %d after the settlement came twice, want 1100", got)
	}

	fx.queue.full = true
	x = asks(t, nil)
	r, _ = fx.admit(t, f, x)
	admitted(t, r)
	end(t, f, x)
	if got := fx.used(t, hourly("tokens"), ""); got != 1100+askTokens {
		t.Errorf("the counter holds %d after a settlement was dropped, want R on top of 1100", got)
	}
}

// TestOvershot: a settlement takes a window past its budget, which then denies
// every R above 0 until it closes.
func TestOvershot(t *testing.T) {
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(askTokens, time.Hour)))
	x := asks(t, nil)
	r, _ := fx.admit(t, f, x)
	admitted(t, r)
	modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], reported(1200, askOutput))
	end(t, f, x)
	fx.flush(t)
	if got := fx.used(t, hourly("tokens"), ""); got != 1700 {
		t.Fatalf("the counter holds %d, want 1700", got)
	}
	r, _ = fx.admit(t, f, asks(t, nil))
	if got := answer(r); got != "429 RZ-AI-006 after 2400" {
		t.Errorf("on the overshot budget: %s, want it denied until the window closes", got)
	}
	fx.clk.Advance(40 * time.Minute)
	r, _ = fx.admit(t, f, asks(t, nil))
	admitted(t, r)
}

// TestAggregate: a composition in mode aggregate reserves once what all of its
// steps may use, before any has a request, and is settled once on what they have
// used together. A step that sent nothing is charged nothing.
func TestAggregate(t *testing.T) {
	m := chat(t)
	calls := modelcalltest.Aggregate(map[string]modelcall.Share{
		"draft":  {Input: 1000, Output: 500, Candidates: m.Candidates},
		"review": {Input: 2000, Output: 100, Candidates: m.Candidates[:1]},
		"unused": {Input: 400, Output: 10, Candidates: m.Candidates[:1]},
	}, "draft", "review", "unused")
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(100_000, time.Hour), amount("1", time.Hour)))
	x := &filtertest.Exchange{ProtocolV: calls, VarsV: &expr.Vars{}}
	r, call := fx.admit(t, f, x)
	admitted(t, r)
	reservedTokens, reservedMicros := call.Budget.Limits[0].Amount, call.Budget.Limits[1].Amount
	if reservedTokens != 1500+2100+410 || reservedMicros != 10_500+6000+1100 {
		t.Errorf("reserved %d tokens and %d millionths, want 4010 and 17600: the sum over the steps", reservedTokens, reservedMicros)
	}
	if n := fx.store.roundTrips(); n != 1 {
		t.Errorf("%d round trips, want 1 for all steps", n)
	}
	draft, review := calls.Step("draft"), calls.Step("review")
	modelcalltest.Attempted(draft, m.Candidates[0], lost(usage.SettlementInterrupted, ai.Usage{}))
	modelcalltest.Attempted(draft, m.Candidates[1], reported(900, 200))
	modelcalltest.Attempted(review, m.Candidates[0], reported(1900, 50))
	end(t, f, x)
	if applied := fx.flush(t); applied != 1 {
		t.Errorf("%d reservations settled, want 1", applied)
	}
	if got := fx.used(t, hourly("tokens"), ""); got != 1500+1100+1950 {
		t.Errorf("charged %d tokens, want 4550", got)
	}
	if got := fx.used(t, hourly("USD"), ""); got != 10_500+5700+5250 {
		t.Errorf("charged %d millionths, want 21450", got)
	}
}

// TestReservedCurrencies: the calls of a request know in which currencies a
// budget holds a reservation, so that the Semantic Cache can price a stored
// completion. Tokens are none, and a request that reserved nothing has none.
func TestReservedCurrencies(t *testing.T) {
	for _, tt := range []struct {
		name string
		cfg  *v1alpha1.AITokenBudgetConfig
		fail bool
		want []string
	}{
		{"budgets in tokens and twice in a currency", limits(tokens(100_000, time.Hour), amount("1", time.Hour), monthly(amount("1", 0))), false, []string{"USD"}},
		{"a budget in tokens", limits(tokens(100_000, time.Hour)), false, nil},
		{"a budget that denies", limits(amount("0.000001", time.Hour)), false, nil},
		{"a State Store that fails", limits(amount("1", time.Hour)), true, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			if tt.fail {
				fx.store.refuse(statestore.ErrFailed)
			}
			x := asks(t, nil)
			fx.admit(t, fx.build(t, "budget", open, tt.cfg), x)
			if got := x.Calls.Currencies(); !slices.Equal(got, tt.want) {
				t.Errorf("currencies = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAllowedNotReserved: a budget that covers R in a script which a later one
// denies holds nothing, and has nothing to settle.
func TestAllowedNotReserved(t *testing.T) {
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(100_000, time.Hour), amount("1", time.Hour)))
	x := asks(t, nil)
	var call statestore.Call
	f.Prepare(t.Context(), x, &call)
	call.Done, call.Budget.Allowed, call.Budget.Denied = true, true, -1
	if r := f.Complete(t.Context(), x, &call); r.Outcome != filter.Continue {
		t.Errorf("answer = %s, want the Policy to let the later one deny", answer(r))
	}
	if got := x.Calls.Currencies(); len(got) != 0 {
		t.Errorf("currencies = %q, want none without a reservation", got)
	}
	end(t, f, x)
	if n := fx.queue.waiting(); n != 0 {
		t.Errorf("%d settlements of nothing", n)
	}
}

// TestWithdraw: a request that leaves no trace has no onLog, and gives its reservation
// back without it, once. One that the Policy did not decide about gives nothing.
func TestWithdraw(t *testing.T) {
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(100_000, time.Hour)))
	x := asks(t, nil)
	r, _ := fx.admit(t, f, x)
	admitted(t, r)
	if got := fx.used(t, hourly("tokens"), ""); got != askTokens {
		t.Fatalf("the window holds %d after the reservation, want %d", got, askTokens)
	}
	f.Withdraw(t.Context(), x)
	f.Withdraw(t.Context(), x)
	f.Finish(t.Context(), x)
	if applied := fx.flush(t); applied != 1 {
		t.Errorf("%d reservations settled, want 1", applied)
	}
	if got := fx.used(t, hourly("tokens"), ""); got != 0 {
		t.Errorf("the window holds %d in the end, want 0", got)
	}
	f.Withdraw(t.Context(), asks(t, nil))
	if got := fx.queue.waiting(); got != 0 {
		t.Errorf("%d settlements for a request without a reservation", got)
	}
}
