// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tokenbudget

import (
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall/modelcalltest"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/cel/celtest"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/filter/filtertest"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// quota is a config that names the Consumer quota.
func quota(name string) *v1alpha1.AITokenBudgetConfig {
	return &v1alpha1.AITokenBudgetConfig{ConsumerQuota: name}
}

// keyed is a config of limits whose counters the key tells apart.
func keyed(key string, l ...v1alpha1.TokenBudgetLimit) *v1alpha1.AITokenBudgetConfig {
	return &v1alpha1.AITokenBudgetConfig{Key: key, Limits: l}
}

// TestReserves: every form of the config asks the State Store once for R in its
// own unit, in the counters that the configuration names, whose keys hold the
// Consumer's name or the value of config.key.
func TestReserves(t *testing.T) {
	const month = 0
	ofQuota := func(window time.Duration) statestore.BudgetCounter {
		return statestore.BudgetCounter{Quota: "daily", Window: window, Month: window == month}
	}
	ofPolicy := func(unit string, window time.Duration) statestore.BudgetCounter {
		return statestore.BudgetCounter{Policy: "budget", Unit: unit, Window: window, Month: window == month}
	}
	tests := []struct {
		name string
		cfg  *v1alpha1.AITokenBudgetConfig
		c    *expr.Consumer
		key  string
		want []statestore.BudgetLimit
	}{
		{
			"a Consumer quota in tokens per window", quota("daily"), consumer(named("daily", tokens(100_000, 24*time.Hour))), "acme",
			[]statestore.BudgetLimit{{BudgetCounter: ofQuota(24 * time.Hour), Limit: 100_000, Amount: askTokens}},
		},
		{
			"a Consumer quota in tokens per month", quota("daily"), consumer(named("daily", monthly(tokens(100_000, 0)))), "acme",
			[]statestore.BudgetLimit{{BudgetCounter: ofQuota(month), Limit: 100_000, Amount: askTokens}},
		},
		{
			"a Consumer quota in a currency per window", quota("daily"), consumer(named("daily", amount("12.50", time.Hour))), "acme",
			[]statestore.BudgetLimit{{BudgetCounter: ofQuota(time.Hour), Limit: 12_500_000, Amount: askMicros}},
		},
		{
			"a Consumer quota in a currency per month", quota("daily"), consumer(named("daily", monthly(amount("12.50", 0)))), "acme",
			[]statestore.BudgetLimit{{BudgetCounter: ofQuota(month), Limit: 12_500_000, Amount: askMicros}},
		},
		{
			"limits without a key, for requests with and without a Consumer", limits(tokens(100_000, time.Hour)), nil, "",
			[]statestore.BudgetLimit{{BudgetCounter: ofPolicy("tokens", time.Hour), Limit: 100_000, Amount: askTokens}},
		},
		{
			"limits in both units, over windows and months, per key", keyed(
				`consumer.labels["team"] + "/" + ai.model`,
				tokens(100_000, time.Hour), amount("1", time.Hour), monthly(tokens(900_000, 0)), monthly(amount("9", 0))),
			consumer(), "red/chat",
			[]statestore.BudgetLimit{
				{BudgetCounter: ofPolicy("tokens", time.Hour), Limit: 100_000, Amount: askTokens},
				{BudgetCounter: ofPolicy("USD", time.Hour), Limit: 1_000_000, Amount: askMicros},
				{BudgetCounter: ofPolicy("tokens", month), Limit: 900_000, Amount: askTokens},
				{BudgetCounter: ofPolicy("USD", month), Limit: 9_000_000, Amount: askMicros},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			f := fx.build(t, "budget", closed, tt.cfg)
			x := asks(t, tt.c)
			var call statestore.Call
			if r, done := f.Prepare(t.Context(), x, &call); done {
				t.Fatalf("Prepare = %s, want a call", answer(r))
			}
			b := call.Budget
			if call.Kind != statestore.OpBudget || call.Timeout != stateTimeout || b.ID.IsZero() || b.Digest != statestore.DigestOf(tt.key) {
				t.Errorf("call = %+v, want a reservation with an ID, for the key %q", call, tt.key)
			}
			if !slices.Equal(b.Limits, tt.want) {
				t.Errorf("limits = %+v, want %+v", b.Limits, tt.want)
			}
			r, _ := fx.admit(t, f, asks(t, tt.c))
			admitted(t, r)
			for _, l := range tt.want {
				if got := fx.used(t, l.BudgetCounter, tt.key); got != l.Amount {
					t.Errorf("counter %+v holds %d, want R = %d", l.BudgetCounter, got, l.Amount)
				}
			}
			if got := decided(f); !maps.Equal(got, map[string]uint64{"reserved": 1}) {
				t.Errorf("decisions = %v, want one reserved", got)
			}
			if n := fx.store.roundTrips(); n != 1 {
				t.Errorf("%d round trips, want 1", n)
			}
		})
	}
}

// TestReservationID: each call has an ID of 128 random bits, so that no
// settlement meets the reservation of another request.
func TestReservationID(t *testing.T) {
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(1<<40, time.Hour)))
	seen := map[statestore.ReservationID]bool{}
	var ones, zeros statestore.ReservationID
	for range 256 {
		var call statestore.Call
		x := asks(t, nil)
		f.Prepare(t.Context(), x, &call)
		id := call.Budget.ID
		if seen[id] {
			t.Fatalf("ID %x came twice", id)
		}
		seen[id] = true
		for i, b := range id {
			ones[i] |= b
			zeros[i] |= ^b
		}
	}
	for i := range ones {
		if ones[i] != 0xff || zeros[i] != 0xff {
			t.Errorf("byte %d of the IDs has bits that never change: %08b ever set, %08b ever clear", i, ones[i], zeros[i])
		}
	}
}

// TestDenies: a budget that does not cover R denies the request with 429
// RZ-AI-006 and a Retry-After at the end of its window, rounded up to a second:
// of the one that closes last where several do not cover it. Nothing is
// reserved, and nothing is left to settle.
func TestDenies(t *testing.T) {
	const (
		toHour  = "2400"    // 10:20 to 11:00
		toMonth = "1258800" // 17 October, 10:20, to 1 November
	)
	tests := []struct {
		name string
		cfg  *v1alpha1.AITokenBudgetConfig
		c    *expr.Consumer
		want string
	}{
		{"one token short", limits(tokens(askTokens-1, time.Hour)), nil, "429 RZ-AI-006 after " + toHour},
		{"a millionth short", limits(amount("0.010499", time.Hour)), nil, "429 RZ-AI-006 after " + toHour},
		{"a month", limits(monthly(tokens(1, 0))), nil, "429 RZ-AI-006 after " + toMonth},
		{"a Consumer quota", quota("daily"), consumer(named("daily", tokens(1, time.Hour))), "429 RZ-AI-006 after " + toHour},
		{"a Consumer quota of nothing", quota("daily"), consumer(named("daily", tokens(0, time.Hour))), "429 RZ-AI-006 after " + toHour},
		{"the second of two limits", limits(tokens(askTokens, 24*time.Hour), amount("0.01", time.Hour)), nil, "429 RZ-AI-006 after " + toHour},
		{"both limits, the later window first", limits(monthly(tokens(1, 0)), tokens(1, time.Hour)), nil, "429 RZ-AI-006 after " + toMonth},
		{"both limits, the later window last", limits(tokens(1, time.Hour), monthly(amount("0.01", 0))), nil, "429 RZ-AI-006 after " + toMonth},
	}
	for _, tt := range tests {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			t.Run(tt.name+", "+string(mode), func(t *testing.T) {
				fx := newFixture(t)
				f := fx.build(t, "budget", mode, tt.cfg)
				x := asks(t, tt.c)
				r, call := fx.admit(t, f, x)
				if got := answer(r); got != tt.want {
					t.Errorf("answer = %s, want %s", got, tt.want)
				}
				asked := slices.Clone(call.Budget.Limits)
				end(t, f, x)
				if n := fx.queue.waiting(); n != 0 {
					t.Errorf("%d settlements of a request that reserved nothing", n)
				}
				for _, l := range asked {
					if got := fx.used(t, l.BudgetCounter, map[bool]string{true: "acme"}[tt.c != nil]); got != 0 {
						t.Errorf("counter %+v holds %d, want 0", l.BudgetCounter, got)
					}
				}
				if got := decided(f); !maps.Equal(got, map[string]uint64{"denied": 1}) {
					t.Errorf("decisions = %v, want one denied", got)
				}
			})
		}
	}
}

// TestRetryAfter: the seconds to the end of the window are rounded up, and never
// below one.
func TestRetryAfter(t *testing.T) {
	for _, tt := range []struct {
		name string
		left time.Duration
		want string
	}{
		{"whole seconds", 7 * time.Second, "7"},
		{"a part of a second", 6*time.Second + time.Millisecond, "7"},
		{"less than a second", 3 * time.Millisecond, "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.clk.Advance(40*time.Minute - tt.left)
			r, _ := fx.admit(t, fx.build(t, "budget", closed, limits(tokens(1, time.Hour))), asks(t, nil))
			if got, want := answer(r), "429 RZ-AI-006 after "+tt.want; got != want {
				t.Errorf("answer = %s, want %s", got, want)
			}
		})
	}
	// A reply that names the very end of the window says to come back in a second.
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(1, time.Hour)))
	x := asks(t, nil)
	var call statestore.Call
	f.Prepare(t.Context(), x, &call)
	call.Done, call.Budget.Allowed, call.Budget.RetryAfter = true, false, 0
	if got := answer(f.Complete(t.Context(), x, &call)); got != "429 RZ-AI-006 after 1" {
		t.Errorf("a window that has just closed: answer = %s, want to come back after 1", got)
	}
}

// TestNoQuota: a request without a Consumer, or of one without a quota of the
// name in tokens or a currency, is denied 403 RZ-AI-007 whatever failureMode
// says, without a call.
func TestNoQuota(t *testing.T) {
	requests := v1alpha1.Quota{Name: "daily", Unit: v1alpha1.QuotaUnitRequests, Limit: ptr[int64](100), Window: ptr(v1alpha1.Duration(time.Hour))}
	bare := consumer()
	bare.QuotaByName = nil
	for _, tt := range []struct {
		name string
		c    *expr.Consumer
	}{
		{"no Consumer", nil},
		{"a Consumer without quotas", bare},
		{"a Consumer with other quotas", consumer(named("weekly", tokens(100, time.Hour)))},
		{"a quota in requests", consumer(requests)},
	} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			t.Run(tt.name+", "+string(mode), func(t *testing.T) {
				fx := newFixture(t)
				f := fx.build(t, "budget", mode, quota("daily"))
				x := asks(t, tt.c)
				r, call := fx.admit(t, f, x)
				if got := answer(r); got != "403 RZ-AI-007" || call != nil {
					t.Errorf("answer = %s with the call %+v, want 403 RZ-AI-007 without one", got, call)
				}
				end(t, f, x)
				if got := decided(f); !maps.Equal(got, map[string]uint64{"no_quota": 1}) {
					t.Errorf("decisions = %v, want one no_quota", got)
				}
			})
		}
	}
	t.Run("a request without variables", func(t *testing.T) {
		fx := newFixture(t)
		x := asks(t, nil)
		if r, _ := fx.admit(t, fx.build(t, "budget", closed, quota("daily")), noVars{x}); answer(r) != "403 RZ-AI-007" {
			t.Errorf("answer = %s, want 403 RZ-AI-007", answer(r))
		}
	})
}

// noVars is an Exchange without an activation.
type noVars struct{ filter.Exchange }

func (noVars) Vars() *expr.Vars { return nil }

// TestUndecided: a request whose counters or R cannot be told leaves the decision
// to failureMode, with RZ-AI-014 and the error.type of the span. Nothing is sent.
func TestUndecided(t *testing.T) {
	hour := tokens(100_000, time.Hour)
	eur := amount("1", time.Hour)
	eur.Currency = "EUR"
	bad := func(edit func(*v1alpha1.Quota)) *expr.Consumer {
		q := named("daily", hour)
		edit(&q)
		return consumer(q)
	}
	tests := []struct {
		name, kind string
		cfg        *v1alpha1.AITokenBudgetConfig
		c          *expr.Consumer
		edit       func(*modelcalltest.Exchange)
	}{
		{"a key of a Consumer that is null", errTypeCEL, keyed("consumer.name", hour), nil, nil},
		{"a key of a label that is not there", errTypeCEL, keyed(`consumer.labels["region"]`, hour), consumer(), nil},
		{"a key that is a number after all", errTypeResultType, keyed(`auth.claims["org"]`, hour), consumer(), func(x *modelcalltest.Exchange) {
			x.VarsV.Auth = &expr.Auth{Method: "jwt", Claims: celtest.JSON(t, `{"org": 7}`)}
		}},
		{"a candidate without a price in the currency", errTypeInvalidValue, limits(hour, eur), nil, nil},
		{"a request that makes no model call", errTypeInvalidValue, limits(hour), nil, func(x *modelcalltest.Exchange) { x.ProtocolV = nil }},
		{"a Consumer quota without a limit", errTypeInvalidValue, quota("daily"), bad(func(q *v1alpha1.Quota) { q.Limit = nil }), nil},
		{"a Consumer quota with a limit below zero", errTypeInvalidValue, quota("daily"), bad(func(q *v1alpha1.Quota) { q.Limit = ptr[int64](-1) }), nil},
		{"a Consumer quota with an amount that is none", errTypeInvalidValue, quota("daily"), bad(func(q *v1alpha1.Quota) {
			q.Unit, q.Limit, q.Amount, q.Currency = v1alpha1.QuotaUnitCurrency, nil, ptr(v1alpha1.Decimal("a lot")), "USD"
		}), nil},
		{"a Consumer quota without a window", errTypeInvalidValue, quota("daily"), bad(func(q *v1alpha1.Quota) { q.Window = nil }), nil},
		{"a Consumer quota with a window of nothing", errTypeInvalidValue, quota("daily"), bad(func(q *v1alpha1.Quota) { q.Window = ptr(v1alpha1.Duration(0)) }), nil},
	}
	for _, tt := range tests {
		for mode, label := range map[v1alpha1.FailureMode]string{closed: "fail_closed", open: "fail_open"} {
			t.Run(tt.name+", "+string(mode), func(t *testing.T) {
				fx := newFixture(t)
				f := fx.build(t, "budget", mode, tt.cfg)
				x := asks(t, tt.c)
				if tt.edit != nil {
					tt.edit(x)
				}
				r, call := fx.admit(t, f, x)
				if answer(r) != "undecided RZ-AI-014" || call != nil {
					t.Fatalf("answer = %s with the call %+v, want undecided RZ-AI-014 without one", answer(r), call)
				}
				if e, ok := r.Err.(interface{ ErrorType() string }); !ok || e.ErrorType() != tt.kind || r.Err.Error() == "" {
					t.Errorf("error = %v, want one of the type %s", r.Err, tt.kind)
				}
				end(t, f, x)
				if n := fx.queue.waiting(); n != 0 {
					t.Errorf("%d settlements of a request that asked for nothing", n)
				}
				if got := decided(f); !maps.Equal(got, map[string]uint64{label: 1}) {
					t.Errorf("decisions = %v, want one %s", got, label)
				}
			})
		}
	}
}

// TestStoreFails: a State Store that cannot answer leaves the decision to
// failureMode, with the RZ-STS code of the failure. A call that did not run
// holds nothing, so nothing is released.
func TestStoreFails(t *testing.T) {
	for _, tt := range []struct {
		name, code string
		fault      func(*fixture)
	}{
		{"slow, before the call was sent", "RZ-STS-001", func(fx *fixture) { fx.store.refuse(statestore.ErrTimeout) }},
		{"full, or a replica: an error reply", "RZ-STS-002", func(fx *fixture) { fx.store.refuse(statestore.ErrFailed) }},
		{"gone, its breaker open", "RZ-STS-003", func(fx *fixture) { fx.store.refuse(statestore.ErrBreakerOpen) }},
		{"no time left for a call", "RZ-STS-004", func(fx *fixture) { fx.store.refuse(statestore.ErrNotAttempted) }},
		{"a deployment without the script", "RZ-STS-005", func(fx *fixture) { fx.store.refuse(statestore.ErrUnsupported) }},
		{"a call that nobody ran", "RZ-STS-004", func(fx *fixture) { fx.store.fault = func([]*statestore.Call, func()) {} }},
	} {
		for mode, label := range map[v1alpha1.FailureMode]string{closed: "fail_closed", open: "fail_open"} {
			t.Run(tt.name+", "+string(mode), func(t *testing.T) {
				fx := newFixture(t)
				tt.fault(fx)
				f := fx.build(t, "budget", mode, limits(tokens(100_000, time.Hour)))
				x := asks(t, nil)
				r, _ := fx.admit(t, f, x)
				if got, want := answer(r), "undecided "+tt.code; got != want {
					t.Errorf("answer = %s, want %s", got, want)
				}
				end(t, f, x)
				if n := fx.queue.waiting(); n != 0 {
					t.Errorf("%d releases of a reservation that was never asked for", n)
				}
				if got := decided(f); !maps.Equal(got, map[string]uint64{label: 1}) {
					t.Errorf("decisions = %v, want one %s", got, label)
				}
			})
		}
	}
}

// TestLostReply: a call whose reply never came may have reserved, so a release
// follows at once, whatever failureMode makes of the request, and without
// waiting for onLog, which a Policy that failed open does not get. It gives R
// back when the script ran, and changes nothing when it did not.
func TestLostReply(t *testing.T) {
	counter := statestore.BudgetCounter{Policy: "budget", Unit: "tokens", Window: time.Hour}
	for _, tt := range []struct {
		name string
		ran  bool
		held int64
	}{{"the script ran", true, askTokens}, {"the script did not run", false, 0}} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			t.Run(tt.name+", "+string(mode), func(t *testing.T) {
				fx := newFixture(t)
				fx.store.loseReply(tt.ran)
				f := fx.build(t, "budget", mode, limits(tokens(100_000, time.Hour)))
				x := asks(t, nil)
				r, _ := fx.admit(t, f, x)
				if got := answer(r); got != "undecided RZ-STS-001" {
					t.Errorf("answer = %s, want undecided RZ-STS-001", got)
				}
				if got := fx.used(t, counter, ""); got != tt.held {
					t.Fatalf("counter holds %d before the release, want %d", got, tt.held)
				}
				if n := fx.queue.waiting(); n != 1 {
					t.Fatalf("%d releases right after the call, want 1", n)
				}
				end(t, f, x)
				if n := fx.queue.waiting(); n != 1 {
					t.Errorf("%d releases after onLog, want still 1", n)
				}
				if applied := fx.flush(t); (applied == 1) != tt.ran {
					t.Errorf("the release found %d reservations, want one only where the script ran", applied)
				}
				if got := fx.used(t, counter, ""); got != 0 {
					t.Errorf("counter holds %d after the release, want 0", got)
				}
			})
		}
	}
}

// TestUndo: a member of a batch that an earlier one has ended gives back what the
// script of the two may have reserved for it, and has nothing to give back when
// its own call was never sent. Its decision is not counted: it made none.
func TestUndo(t *testing.T) {
	counter := statestore.BudgetCounter{Policy: "budget", Unit: "tokens", Window: time.Hour}
	for _, tt := range []struct {
		name string
		send bool
		held int64
	}{{"the reply of the script was lost", true, askTokens}, {"the call was never sent", false, 0}} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.store.loseReply(true)
			f := fx.build(t, "budget", closed, limits(tokens(100_000, time.Hour)))
			x := asks(t, nil)
			var call statestore.Call
			if r, done := f.Prepare(t.Context(), x, &call); done {
				t.Fatalf("Prepare = %s, want a call", answer(r))
			}
			if tt.send {
				rb := statestore.NewRequestBudget(time.Second, 0)
				fx.store.Consume(t.Context(), &rb, []*statestore.Call{&call})
			}
			if got := fx.used(t, counter, ""); got != tt.held {
				t.Fatalf("counter holds %d, want %d", got, tt.held)
			}
			f.Undo(x)
			f.Undo(x)
			f.Finish(t.Context(), x)
			if got := fx.queue.waiting(); (got == 1) != tt.send || got > 1 {
				t.Errorf("%d releases, want one only where the script may have run", got)
			}
			fx.flush(t)
			if got := fx.used(t, counter, ""); got != 0 {
				t.Errorf("counter holds %d after Undo, want 0", got)
			}
			if got := decided(f); len(got) != 0 {
				t.Errorf("decisions = %v, want none", got)
			}
		})
	}
	// Undo before anything was decided has nothing to do.
	newFixture(t).build(t, "budget", closed, limits(tokens(1, time.Hour))).Undo(&filtertest.Exchange{})
}

// TestZero: an R of 0 is covered by every budget, one of nothing and one that a
// settlement has overshot included, and settles like any other.
func TestZero(t *testing.T) {
	free := func(t *testing.T) *modelcalltest.Exchange {
		p := modelcalltest.Provider(t, "local", modelcalltest.Priced(v1alpha1.AIDialectOllama, "m", "USD", "0", "0"))
		m := modelcalltest.Model(t, "chat", v1alpha1.AIModelSpec{Candidates: []v1alpha1.AIModelCandidate{{Name: "local", Provider: "local", Model: "m"}}}, []*modelcall.Provider{p})
		return modelcalltest.New(t, modelcalltest.Request{
			Body: `{"model":"chat","messages":[]}`, Models: []*modelcall.Model{m}, Input: askInput, Output: ptr[int64](askOutput),
		})
	}
	t.Run("prices of 0 on a budget that is overshot", func(t *testing.T) {
		fx := newFixture(t)
		f := fx.build(t, "budget", closed, limits(amount("0.0105", time.Hour)))
		x := asks(t, nil)
		r, _ := fx.admit(t, f, x)
		admitted(t, r)
		modelcalltest.Attempted(x.Call, x.Call.Candidates()[1], reported(3000, 1000))
		end(t, f, x)
		fx.flush(t)
		if r, _ := fx.admit(t, f, asks(t, nil)); answer(r) != "429 RZ-AI-006 after 2400" {
			t.Fatalf("a priced request on the overshot budget: answer = %s, want it denied", answer(r))
		}
		x = free(t)
		r, call := fx.admit(t, f, x)
		admitted(t, r)
		if call == nil || call.Budget.Limits[0].Amount != 0 || call.Budget.Limits[0].Used != 24_000 {
			t.Errorf("call = %+v, want one that reserves 0 on top of 24000", call)
		}
		modelcalltest.Attempted(x.Call, x.Call.Candidates()[0], reported(3000, 1000))
		end(t, f, x)
		if applied := fx.flush(t); applied != 1 {
			t.Errorf("%d reservations settled, want that of the free request", applied)
		}
	})
	t.Run("a completion without input and output on a quota of nothing", func(t *testing.T) {
		fx := newFixture(t)
		f := fx.build(t, "budget", closed, quota("daily"))
		x := modelcalltest.New(t, modelcalltest.Request{Body: `{"model":"chat","messages":[]}`, Models: []*modelcall.Model{chat(t)}, Output: ptr[int64](0)})
		x.VarsV.Consumer = consumer(named("daily", tokens(0, time.Hour)))
		r, call := fx.admit(t, f, x)
		admitted(t, r)
		if call == nil || call.Budget.Limits[0].Amount != 0 {
			t.Errorf("call = %+v, want one that reserves 0", call)
		}
	})
}

// TestModelList: a request for the model list passes every Token Budget of its Route, on
// either surface, without a call, without a decision and with nothing to settle, whatever
// the budget says to a completion.
func TestModelList(t *testing.T) {
	const spent = "429 RZ-AI-006 after 2400"
	hour := tokens(100_000, time.Hour)
	lists := []modelcalltest.Request{
		{Path: "/v1/models"},
		{Dialect: v1alpha1.AIDialectOpenAI, Path: "/v1/models"},
		{Dialect: v1alpha1.AIDialectAnthropic, Path: "/v1/models"},
		{Dialect: v1alpha1.AIDialectGemini, Path: "/v1beta/models"},
		{Dialect: v1alpha1.AIDialectMistral, Path: "/v1/models"},
		{Dialect: v1alpha1.AIDialectOllama, Path: "/api/tags"},
	}
	for _, tt := range []struct {
		name string
		cfg  *v1alpha1.AITokenBudgetConfig
		c    *expr.Consumer
		// down is a State Store that answers no call.
		down       bool
		completion string
	}{
		{"a budget with room", limits(hour), nil, false, "admitted"},
		{"a budget without room", limits(tokens(1, time.Hour)), nil, false, spent},
		{"a Consumer quota of nothing", quota("daily"), consumer(named("daily", tokens(0, time.Hour))), false, spent},
		{"a Consumer without the quota", quota("daily"), consumer(), false, "403 RZ-AI-007"},
		{"no Consumer", quota("daily"), nil, false, "403 RZ-AI-007"},
		{"a key that fails", keyed("consumer.name", hour), nil, false, "undecided RZ-AI-014"},
		{"a budget while the State Store is down", limits(hour), nil, true, "undecided RZ-STS-002"},
		{"a Consumer quota while the State Store is down", quota("daily"), consumer(named("daily", hour)), true, "undecided RZ-STS-002"},
	} {
		for _, mode := range []v1alpha1.FailureMode{closed, open} {
			t.Run(tt.name+", "+string(mode), func(t *testing.T) {
				fx := newFixture(t)
				if tt.down {
					fx.store.refuse(statestore.ErrFailed)
				}
				chain := []*Filter{fx.build(t, "first", mode, tt.cfg), fx.build(t, "second", mode, tt.cfg)}
				for _, list := range lists {
					list.Method = http.MethodGet
					x := modelcalltest.New(t, list)
					x.VarsV.Consumer = tt.c
					for i, f := range chain {
						seen := of(x, []string{"first", "second"}[i])
						if r, call := fx.admit(t, f, seen); answer(r) != "admitted" || call != nil {
							t.Errorf("the list of %q from Policy %d: %s with the call %+v, want it admitted without one", list.Dialect, i+1, answer(r), call)
						}
						f.Undo(seen)
						end(t, f, seen)
					}
				}
				for i, f := range chain {
					if got := decided(f); len(got) != 0 {
						t.Errorf("Policy %d has decided %v, want nothing", i+1, got)
					}
				}
				if trips, writes := fx.store.roundTrips(), fx.queue.waiting(); trips != 0 || writes != 0 {
					t.Errorf("%d round trips and %d settlements for lists, want none", trips, writes)
				}
				if r, _ := fx.admit(t, chain[0], asks(t, tt.c)); answer(r) != tt.completion {
					t.Errorf("a completion: %s, want %s", answer(r), tt.completion)
				}
			})
		}
	}
}

// TestLargest: a budget counts up to 2^53 - 1, exactly. R never asks for more, and
// a charge above it stays there.
func TestLargest(t *testing.T) {
	most := int64(statestore.MaxBudgetCount)
	counter := statestore.BudgetCounter{Policy: "budget", Unit: "tokens", Window: time.Hour}
	ask := func(t *testing.T, e, c int64) *modelcalltest.Exchange {
		return modelcalltest.New(t, modelcalltest.Request{
			Body: `{"model":"chat","messages":[]}`, Models: []*modelcall.Model{chat(t)}, Input: e, Output: &c,
		})
	}
	for _, tt := range []struct {
		name          string
		limit, before int64
		e, c          int64
		want          string
		used          int64
	}{
		{"all of it", most, 0, most - 1, 1, "admitted", most},
		{"more than there is", most, 0, most, most, "admitted", most},
		{"all of it, after one token", most, 1, most - 1, 1, "429 RZ-AI-006 after 2400", 1},
		{"all but one, after one token", most, 1, most - 2, 1, "admitted", most},
		{"one token less than all allowed", most - 1, 0, most - 1, 1, "429 RZ-AI-006 after 2400", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fx := newFixture(t)
			f := fx.build(t, "budget", closed, limits(tokens(tt.limit, time.Hour)))
			if tt.before > 0 {
				r, _ := fx.admit(t, f, ask(t, tt.before, 0))
				admitted(t, r)
			}
			r, _ := fx.admit(t, f, ask(t, tt.e, tt.c))
			if got := answer(r); got != tt.want {
				t.Errorf("answer = %s, want %s", got, tt.want)
			}
			if got := fx.used(t, counter, ""); got != tt.used {
				t.Errorf("counter holds %d, want %d", got, tt.used)
			}
		})
	}
	t.Run("a charge above it", func(t *testing.T) {
		fx := newFixture(t)
		f := fx.build(t, "budget", closed, limits(tokens(most, time.Hour), amount("9007199254.740991", time.Hour)))
		x := ask(t, most/2, 1)
		r, _ := fx.admit(t, f, x)
		admitted(t, r)
		for range 3 {
			modelcalltest.Attempted(x.Call, x.Call.Candidates()[1], modelcall.End{Settlement: usage.SettlementInterrupted})
		}
		end(t, f, x)
		fx.flush(t)
		for _, unit := range []string{"tokens", "USD"} {
			if got := fx.used(t, statestore.BudgetCounter{Policy: "budget", Unit: unit, Window: time.Hour}, ""); got != most {
				t.Errorf("the budget in %s holds %d, want %d", unit, got, most)
			}
		}
	})
}

// TestHandle: a caller without batching gets the same answers from Handle, which
// makes the round trip itself, and nothing from the Phases that decide nothing.
func TestHandle(t *testing.T) {
	budgeted := func(t *testing.T) *modelcalltest.Exchange {
		x := asks(t, nil)
		x.StateDeadline = ptr(statestore.NewRequestBudget(time.Second, 0))
		return x
	}
	fx := newFixture(t)
	f := fx.build(t, "budget", closed, limits(tokens(askTokens, time.Hour)))
	x := budgeted(t)
	if got := answer(f.Handle(t.Context(), phase.OnRequestBody, x)); got != "admitted" {
		t.Errorf("the first request: %s, want it admitted", got)
	}
	if got := answer(f.Handle(t.Context(), phase.OnRequestBody, budgeted(t))); got != "429 RZ-AI-006 after 2400" {
		t.Errorf("the second request: %s, want it denied", got)
	}
	if got := answer(f.Handle(t.Context(), phase.OnChunk, x)); got != "admitted" {
		t.Errorf("onChunk: %s, want nothing done", got)
	}
	trips := fx.store.roundTrips()
	end(t, f, x)
	if fx.flush(t) != 1 || fx.store.roundTrips() != trips {
		t.Error("onLog did not settle the reservation of Handle through the queue")
	}
	if got := answer(f.Handle(t.Context(), phase.OnRequestBody, asks(t, nil))); got != "undecided RZ-STS-004" {
		t.Errorf("a request without a State Store deadline: %s, want undecided RZ-STS-004", got)
	}
	if got := answer(fx.build(t, "budget", closed, quota("daily")).Handle(t.Context(), phase.OnRequestBody, budgeted(t))); got != "403 RZ-AI-007" {
		t.Errorf("a decision without a call: %s, want 403 RZ-AI-007", got)
	}
	env := fx.env("budget", closed, limits(tokens(1, time.Hour)))
	env.StateStore, env.Enqueuer = nil, nil
	bare, err := Factory{}.Build(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	x = budgeted(t)
	if got := answer(bare.Handle(t.Context(), phase.OnRequestBody, x)); got != "undecided RZ-STS-004" {
		t.Errorf("a Policy without a State Store: %s, want undecided RZ-STS-004", got)
	}
	end(t, bare.(*Filter), x)
}
