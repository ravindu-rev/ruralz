// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package tokenbudget

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// headerRetryAfter is the Retry-After field of every 429.
const headerRetryAfter = "Retry-After"

// The decisions about a request, in the order of the result label of
// ruralz_ai_budget_decisions_total (docs/architecture/10-observability.md "AI
// metrics"): the budgets cover R, one does not, the Consumer has no such quota,
// and what failureMode made of a request without an answer.
const (
	decisionReserved = iota
	decisionDenied
	decisionNoQuota
	decisionFailClosed
	decisionFailOpen
	numDecisions
)

// Filter is a compiled ai.token-budget Policy: a Consumptive admission Filter
// whose reservation the executor batches, and which settles it in onLog. It is
// immutable after Build and safe for concurrent use; what it knows of a request
// is a pooled reqState in the PolicyState slot.
type Filter struct {
	// quota is config.consumerQuota, or limits are the budgets of
	// config.limits. Without config.key, digest is that of the empty string.
	quota  string
	limits []budget
	key    expr.Program
	digest statestore.Digest
	// open is failureMode open.
	open    bool
	store   statestore.Store
	enqueue statestore.Enqueuer
	timeout time.Duration
	// decisions count by decision; a nil one counts nothing.
	decisions [numDecisions]emit.Counter
	pool      sync.Pool
}

var (
	_ filter.Consumptive = (*Filter)(nil)
	_ filter.Withdrawer  = (*Filter)(nil)
	_ filter.Finisher    = (*Filter)(nil)
)

// reqState is what a request holds of the Policy from Prepare to Finish.
type reqState struct {
	// budgets are those the request reserves in, own the one of a Consumer
	// quota, and reserve what the State Store is asked for each.
	budgets []budget
	own     [1]budget
	reserve [statestore.MaxBudgetLimits]statestore.BudgetLimit
	// call is the call that Prepare has filled, until Complete or Undo.
	call *statestore.Call
	// held is the reservation to settle in onLog.
	held statestore.Budget
	// charge is the request's record of the Consumer quota. follower is set
	// where an earlier Policy has charged it, and counted once this one has
	// counted the decision it took from there.
	charge            *filter.Charge
	follower, counted bool
}

// state returns the reqState of the request, a pooled one on the first call of
// the Policy.
func (flt *Filter) state(x filter.Exchange) *reqState {
	if st := peek(x); st != nil {
		return st
	}
	st, _ := flt.pool.Get().(*reqState)
	if st == nil {
		st = new(reqState)
	}
	*x.PolicyState() = st
	return st
}

// peek returns the reqState of the request, nil for one the Policy has not
// decided about.
func peek(x filter.Exchange) *reqState {
	st, _ := (*x.PolicyState()).(*reqState)
	return st
}

// Handle decides in onRequestBody and settles in onLog. The executor batches
// onRequestBody through Prepare and Complete instead; Handle takes the same
// steps with a round trip of its own, for a caller without batching. In onChunk
// there is nothing to do.
func (flt *Filter) Handle(ctx context.Context, p phase.Phase, x filter.Exchange) filter.Result {
	switch p {
	case phase.OnRequestBody:
		call := &statestore.Call{Batch: -1}
		if r, done := flt.Prepare(ctx, x, call); done {
			return r
		}
		if budget := x.StateBudget(); flt.store != nil && budget != nil {
			flt.store.Consume(ctx, budget, []*statestore.Call{call})
		}
		return flt.Complete(ctx, x, call)
	case phase.OnLog:
		flt.settle(x)
		return filter.Next()
	default:
		return filter.Next()
	}
}

// Prepare finds the budgets of the request and R (Consumptive), and fills call
// with the one reservation in all of them. A request without the Consumer quota
// is denied 403 RZ-AI-007. One whose counters or R cannot be told applies
// failureMode (RZ-AI-014 under closed). A Consumer quota that an earlier Policy
// of the request reserved in takes that Policy's decision without a call. A request
// for the model list costs nothing, so it passes without a call and a decision.
func (flt *Filter) Prepare(_ context.Context, x filter.Exchange, call *statestore.Call) (filter.Result, bool) {
	if modelcall.Of(x).ListsModels() {
		return filter.Next(), true
	}
	st := flt.state(x)
	*st = reqState{}
	digest, err := flt.plan(x.Vars(), st)
	if errors.Is(err, errNoQuota) {
		flt.count(x, decisionNoQuota)
		return filter.Deny(errcode.Status(CodeNoQuota), CodeNoQuota, nil), true
	}
	if err == nil {
		err = st.ask(modelcall.Of(x))
	}
	if err != nil {
		flt.count(x, flt.failure())
		return filter.Undecided(CodeUndecided, err), true
	}
	if flt.quota != "" {
		c := st.own[0].counter
		rec, first := x.Charge(filter.Counter{Quota: c.Quota, Window: c.Window, Month: c.Month, Key: digest})
		st.charge, st.follower = rec, !first
		if !first {
			// A denial by the Policy that reserves ends the request, so its
			// follower only ever admits. It counts the decision once known.
			flt.follow(x, st)
			return filter.Next(), true
		}
	}
	*call = statestore.Call{Kind: statestore.OpBudget, Timeout: flt.timeout, Batch: -1, Budget: statestore.Budget{
		Digest: digest, Limits: st.reserve[:len(st.budgets)],
	}}
	_, _ = rand.Read(call.Budget.ID[:]) // It never fails.
	st.call = call
	return filter.Result{}, false
}

// Complete applies the reply (Consumptive). A reservation is held for onLog.
// Budgets that do not cover R answer 429 RZ-AI-006 with Retry-After at the end
// of the window that the State Store names. A call that failed, timed out or was
// never sent applies failureMode, which answers 503 with its RZ-STS code under
// closed, and gives back what a script whose reply was lost has reserved.
func (flt *Filter) Complete(_ context.Context, x filter.Exchange, call *statestore.Call) filter.Result {
	st := flt.state(x)
	st.call = nil
	b := &call.Budget
	if call.Err != nil || !call.Done {
		err := call.Err
		if err == nil {
			err = statestore.ErrNotAttempted
		}
		flt.send(b.Release())
		flt.decide(x, st, flt.failure())
		return filter.Undecided(err.Code(), err)
	}
	if !b.Allowed {
		flt.decide(x, st, decisionDenied)
		wait := max((b.RetryAfter+time.Second-1)/time.Second, 1)
		return filter.Deny(http.StatusTooManyRequests, CodeExhausted,
			http.Header{headerRetryAfter: {strconv.FormatInt(int64(wait), 10)}})
	}
	flt.decide(x, st, decisionReserved)
	if b.Reserved {
		st.held = *b
		calls := modelcall.Of(x)
		for _, o := range st.budgets {
			if o.currency != "" {
				calls.Reserved(o.currency)
			}
		}
	}
	return filter.Next()
}

// Undo is the Consumptive step for a Policy that will not be completed, as an
// earlier one has ended the request. Its call was never sent and holds nothing,
// or went out in the script of the earlier one: when the reply of that was lost,
// what it may have reserved goes back.
func (flt *Filter) Undo(x filter.Exchange) {
	if st := peek(x); st != nil && st.call != nil {
		flt.send(st.call.Budget.Release())
		st.call = nil
	}
}

// settle moves the charge of the reservation from R to what the request has
// used, in the windows that reserved (docs/architecture/06-ai-llm-gateway.md
// "Settlement"), once.
func (flt *Filter) settle(x filter.Exchange) {
	st := peek(x)
	if st == nil || st.held.Offered.IsZero() {
		return
	}
	var used [statestore.MaxBudgetLimits]int64
	_ = st.each(&used, func(currency string) (int64, error) { return charged(modelcall.Of(x), currency), nil })
	flt.send(st.held.Settle(func(i int) int64 { return used[i] }))
	st.held = statestore.Budget{}
}

// send gives a settlement to the post-commit queue, nil being one of nothing.
// A queue that is full or closed drops it, which leaves R charged.
func (flt *Filter) send(s *statestore.Settlement) {
	if s != nil && flt.enqueue != nil {
		flt.enqueue.Enqueue(statestore.ClassSettle, &statestore.Write{Kind: statestore.OpSettle, Timeout: flt.timeout, Settle: s})
	}
}

// Withdraw settles the reservation of a request that leaves no trace, which has no
// onLog (filter.Withdrawer).
func (flt *Filter) Withdraw(_ context.Context, x filter.Exchange) { flt.settle(x) }

// Finish counts the decision that a follower took over, when the Policy it
// follows took it after Prepare, and gives the reqState back
// (filter.Finisher).
func (flt *Filter) Finish(_ context.Context, x filter.Exchange) {
	st := peek(x)
	if st == nil {
		return
	}
	if st.follower {
		flt.follow(x, st)
	}
	*x.PolicyState() = nil
	*st = reqState{}
	flt.pool.Put(st)
}

// plan finds the budgets that a request reserves in and the digest of the value
// their counters belong to: the name of its Consumer, or the value of config.key.
// It is errNoQuota for a Consumer without the quota.
func (flt *Filter) plan(v *expr.Vars, st *reqState) (statestore.Digest, error) {
	if flt.quota != "" {
		l, consumer, ok := quotaOf(v, flt.quota)
		if !ok {
			return statestore.Digest{}, errNoQuota
		}
		b, err := budgetOf(l)
		b.counter.Quota = flt.quota
		st.own[0] = b
		st.budgets = st.own[:]
		return statestore.DigestOf(consumer), err
	}
	st.budgets = flt.limits
	if flt.key == nil {
		return flt.digest, nil
	}
	value, err := flt.key.EvalString(v)
	if err != nil {
		return statestore.Digest{}, celError(err)
	}
	return statestore.DigestOf(value), nil
}

// quotaOf returns the Consumer's quota of the name as a limit, with the name of
// the Consumer. It is false without a Consumer, and for one that lacks the quota
// or holds it in requests.
func quotaOf(v *expr.Vars, name string) (l v1alpha1.TokenBudgetLimit, consumer string, ok bool) {
	if v == nil || v.Consumer == nil {
		return l, "", false
	}
	q, ok := v.Consumer.QuotaByName[name]
	l = v1alpha1.TokenBudgetLimit{Window: q.Window, Calendar: q.Calendar}
	switch {
	case !ok:
		return l, "", false
	case q.Unit == v1alpha1.QuotaUnitTokens:
		l.Tokens = q.Limit
	case q.Unit == v1alpha1.QuotaUnitCurrency:
		l.Amount, l.Currency = q.Amount, q.Currency
	default:
		return l, "", false
	}
	return l, v.Consumer.Name, true
}

// ask sets what the State Store is asked for each budget: R of the calls.
func (st *reqState) ask(calls *modelcall.Calls) error {
	if calls == nil {
		return errNoCall
	}
	var r [statestore.MaxBudgetLimits]int64
	if err := st.each(&r, func(currency string) (int64, error) { return reserved(calls, currency) }); err != nil {
		return err
	}
	for i, b := range st.budgets {
		st.reserve[i] = statestore.BudgetLimit{BudgetCounter: b.counter, Limit: b.limit, Amount: r[i]}
	}
	return nil
}

// each sets amounts to those of the budgets, asking of once for each currency
// they are in, "" being tokens.
func (st *reqState) each(amounts *[statestore.MaxBudgetLimits]int64, of func(currency string) (int64, error)) error {
	for i, b := range st.budgets {
		if j := slices.IndexFunc(st.budgets[:i], func(o budget) bool { return o.currency == b.currency }); j >= 0 {
			amounts[i] = amounts[j]
			continue
		}
		n, err := of(b.currency)
		if err != nil {
			return err
		}
		amounts[i] = n
	}
	return nil
}

// reserved returns R in tokens, or in millionths of the unit of a currency. It is
// an error where a candidate has no price in that.
func reserved(calls *modelcall.Calls, currency string) (int64, error) {
	if currency == "" {
		return calls.Tokens(), nil
	}
	cost, ok := calls.Cost(currency)
	if !ok {
		return 0, errNoPrice
	}
	return int64(cost.Micros()), nil
}

// charged returns what the calls have used in the end, in tokens or in
// millionths of the unit of a currency.
func charged(calls *modelcall.Calls, currency string) int64 {
	if currency == "" {
		return calls.Charge()
	}
	return int64(calls.ChargeCost(currency).Micros())
}

// failure returns the decision that failureMode takes for a request without an
// answer.
func (flt *Filter) failure() int {
	if flt.open {
		return decisionFailOpen
	}
	return decisionFailClosed
}

// decide counts the decision and records it for the Policies that follow this
// one.
func (flt *Filter) decide(x filter.Exchange, st *reqState, decision int) {
	if st.charge != nil {
		st.charge.Decided, st.charge.Result = true, decision
	}
	flt.count(x, decision)
}

// follow counts the decision of the Policy that st follows, once it is known.
func (flt *Filter) follow(x filter.Exchange, st *reqState) {
	if !st.counted && st.charge != nil && st.charge.Decided {
		st.counted = true
		flt.count(x, st.charge.Result)
	}
}

// count counts one decision: every one goes through here.
func (flt *Filter) count(x filter.Exchange, decision int) {
	if c := flt.decisions[decision]; c != nil {
		c.Add(x.Stripe(), 1)
	}
}

// Values of the span's error.type.
const (
	errTypeCEL          = "cel_error"
	errTypeResultType   = "result_type"
	errTypeInvalidValue = "invalid_value"
)

// reason is why the Policy cannot decide about a request, with the span's
// error.type. Its text holds no request data.
type reason struct {
	kind string
	err  error
}

// Error returns the text of the cause.
func (r *reason) Error() string { return r.err.Error() }

// Unwrap returns the cause.
func (r *reason) Unwrap() error { return r.err }

// ErrorType returns the span's error.type.
func (r *reason) ErrorType() string { return r.kind }

// celError returns the reason that a runtime error of config.key is.
func celError(err error) error {
	kind := errTypeCEL
	if e := (*expr.EvalError)(nil); errors.As(err, &e) && e.Kind == expr.KindResultType {
		kind = errTypeResultType
	}
	return &reason{kind: kind, err: err}
}

// errNoQuota is a request whose Consumer has no quota that the Policy counts.
var errNoQuota = errors.New("ai.token-budget: the Consumer has no such quota in tokens or a currency")

// Reasons that validation leaves no room for.
var (
	errNoLimit  error = &reason{errTypeInvalidValue, errors.New("the budget is neither a number of tokens nor an amount of a currency")}
	errNoWindow error = &reason{errTypeInvalidValue, errors.New("the budget has neither a window of at least 1ms nor a calendar month")}
	errNoPrice  error = &reason{errTypeInvalidValue, errors.New("a candidate has no price in the currency of the budget")}
	errNoCall   error = &reason{errTypeInvalidValue, errors.New("the request makes no model call")}
)
