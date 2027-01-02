// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package executor

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// verdict is what a Phase does after one Filter call.
type verdict uint8

const (
	// next runs the next Policy of the Phase.
	next verdict = iota
	// respond ends the Phase with a response: a short-circuit in a request
	// Phase (the leg's response in onUpstreamRequest).
	respond
	// replace replaces the response in a response Phase before commit: with the
	// answer of the Policy, or after its closed failure.
	replace
	// retry asks the Upstream layer to retry the attempt
	// (onUpstreamResponseHeaders only).
	retry
)

// cursor is the executor's view of one RequestState: the client state of a
// Run or the leg state of a legRun. It belongs to the goroutine that owns
// the state.
type cursor struct {
	e      *Executor
	rs     snapshot.RequestState
	x      filter.Exchange
	stripe emit.Stripe
	// step is set on a composition step's leg (filter.ErrTooLarge mapping).
	step bool
	// track records admitted Policies in ran (legs: Finish order at End).
	track bool
	// failed lists Policies that failed open: skipped for every remaining
	// Phase of the request (the leg for a leg state).
	failed []*snapshot.Policy
	ran    []*snapshot.Policy
}

// bind points c at rs.
func (c *cursor) bind(e *Executor, rs snapshot.RequestState) {
	c.e, c.rs, c.x = e, rs, rs.Exchange()
	c.stripe = c.x.Stripe()
}

// reset drops every reference so a pooled cursor retains nothing.
func (c *cursor) reset() {
	clear(c.failed)
	clear(c.ran)
	c.failed, c.ran = c.failed[:0], c.ran[:0]
	c.e, c.rs, c.x = nil, nil, nil
	c.stripe, c.step, c.track = 0, false, false
}

// isFailed reports whether p failed open earlier in this state.
func (c *cursor) isFailed(p *snapshot.Policy) bool {
	for _, f := range c.failed {
		if f == p {
			return true
		}
	}
	return false
}

// admit reports whether p runs now. On p's first encounter in this state
// it evaluates spec.when once and records the decision with SetWhen: false
// skips p for the whole request (leg), a runtime error applies p's
// failureMode (whenFailed), and a Policy without when is recorded as
// running. A Policy that failed open never runs again. whenErr is the
// error.type of a spec.when runtime error that p runs after (under
// closed), for the span of the call that follows; "" otherwise.
func (c *cursor) admit(ctx context.Context, p *snapshot.Policy, ph phase.Phase) (run bool, whenErr string) {
	if len(c.failed) > 0 && c.isFailed(p) {
		return false, ""
	}
	decided, skip := c.rs.When(p)
	if decided {
		return !skip, ""
	}
	if p.When != nil {
		c.rs.Enter(p, ph, nil)
		if ph == phase.OnUpstreamResponseBody && p.When.Refs().ResponseBody {
			// Vars shows only a body that was read; ctx bounds the reading of it.
			if _, _ = c.x.Message().Body(ctx); c.rs.Unread() != "" {
				// The leg ends here (legRun.unread), with nothing for p to
				// decide on, so p neither ran nor failed.
				return false, ""
			}
		}
		ok, err := c.e.evalWhen(ctx, p, ph, c.x.Vars())
		if err != nil {
			skip, whenErr = c.whenFailed(ctx, p, ph, err)
		} else {
			skip = !ok
		}
	}
	c.rs.SetWhen(p, skip)
	if skip {
		return false, ""
	}
	if c.track {
		c.ran = append(c.ran, p)
	}
	return true, whenErr
}

// whenFailed applies p's failureMode to err, a runtime error of p's
// spec.when evaluated on its first encounter in ph (Policy.spec.when
// row): closed runs p, open skips it for the request (leg). Either way it
// is a failure of p in ph, the Phase p is first reached in: RecordFailure
// feeds the access record's failure_modes and
// ruralz_filter_failures_total{mode} counts the applied mode. Under closed
// the span of p's call carries the returned error.type and the applied
// mode; under open, where no call follows, a span of its own records the
// skip. An auth-class Policy is closed only (modeOf), so an erroring when
// never counts as skipped for Security rule 1. Under closed, a
// cannot-decide from the same call is a second failure of p in ph,
// recorded and counted again, so failure_modes can name p twice.
func (c *cursor) whenFailed(ctx context.Context, p *snapshot.Policy, ph phase.Phase, err error) (skip bool, errType string) {
	mode := modeOf(p)
	errType = errorType(err)
	c.rs.RecordFailure(p, ph, modeValue(mode))
	if m := p.Metrics; m != nil && m.Failures[ph][mode] != nil {
		m.Failures[ph][mode].Add(c.stripe, 1)
	}
	c.e.logUndecided(ctx, p, ph, errType, err)
	if mode == emit.ModeClosed {
		return false, errType
	}
	_, span := c.e.startSpan(ctx, p, ph)
	endSpan(span, emit.OutcomeSkipped, string(v1alpha1.FailureModeOpen), 0, "", errType)
	return true, ""
}

// invoke runs p's Filter for ph and settles its Result; gen says the
// response a response Phase acts on is already generated, and whenErr is
// admit's mark for the call's span.
func (c *cursor) invoke(ctx context.Context, p *snapshot.Policy, ph phase.Phase, gen bool, whenErr string) (verdict, *filter.Response) {
	sctx, span := c.e.startSpan(ctx, p, ph)
	c.rs.Enter(p, ph, span)
	t0 := c.e.clock.Now()
	r := c.e.handle(sctx, p, ph, c.x)
	return c.settle(ctx, p, ph, r, span, c.e.clock.Since(t0), gen, whenErr)
}

// settle applies r, the Result of p's call in ph that took d: it records
// the Filter metrics on the request's stripe, feeds the access record and
// ends the call's span. whenErr, admit's mark, puts the spec.when error's
// error.type and the applied closed mode on a span the call itself does
// not fail.
func (c *cursor) settle(ctx context.Context, p *snapshot.Policy, ph phase.Phase, r filter.Result, span emit.Span, d time.Duration, gen bool, whenErr string) (verdict, *filter.Response) {
	m := p.Metrics
	if m != nil && m.Duration[ph] != nil {
		m.Duration[ph].Record(c.stripe, nanos(d))
	}
	wm := whenMode(whenErr)
	switch {
	case r.Outcome == filter.Continue:
		endSpan(span, emit.OutcomeContinue, wm, 0, "", whenErr)
		return next, nil
	case r.Outcome == filter.Respond && answers(ph) && r.Response != nil && validStatus(r.Response.Status):
		status := r.Response.Status
		c.rs.RecordShortCircuit(p, ph, status)
		if m != nil && m.ShortCircuits[ph] != nil {
			m.ShortCircuits[ph].Inc(c.stripe, status)
		}
		endSpan(span, emit.OutcomeRespond, wm, status, r.Response.Code, whenErr)
		if ph.CanShortCircuit() {
			return respond, r.Response
		}
		return replace, r.Response
	case r.Outcome == filter.Retry && ph == phase.OnUpstreamResponseHeaders:
		endSpan(span, emit.OutcomeContinue, wm, 0, "", whenErr)
		return retry, nil
	case r.Outcome != filter.CannotDecide:
		// Respond after commit or without a final status, Retry outside
		// onUpstreamResponseHeaders, an unknown outcome.
		r = filter.Undecided(r.Code, ErrInvalidResult)
	}
	return c.fail(ctx, p, ph, r, span, gen)
}

// fail applies failureMode to a cannot decide in a Phase before commit or in
// onLog (subscriber.fail does so in onChunk): what kept a leg from reading its
// response body first, which is no failure of p and leaves nothing to pass on
// under either failureMode (snapshot.RequestState.Unread); then the SPI sentinels
// (ErrBudget is 503 RZ-RT-004, ErrTooLarge 413 RZ-RT-003, 502 RZ-UP-010 or
// 502 RZ-RT-015, and ErrStreamTimeout 504 RZ-RT-034, under either
// failureMode); onLog failures
// reach telemetry only; open skips p for the rest of the request; closed
// responds in a request Phase with the class status and the Filter's
// code or the class default, and replaces an Upstream response in a
// response Phase with 502 (the cache store is skipped instead). A
// closed-failure 401 of an auth-class Policy carries that Policy's own
// challenge. A response that is already generated is never replaced again.
func (c *cursor) fail(ctx context.Context, p *snapshot.Policy, ph phase.Phase, r filter.Result, span emit.Span, gen bool) (verdict, *filter.Response) {
	var (
		mode     = modeOf(p)
		status   int
		code     = r.Code
		sentinel bool
		act      = next
		header   http.Header
		unread   = c.rs.Unread()
	)
	switch {
	case unread != "":
		sentinel, status, code = true, statusOf(unread, http.StatusBadGateway), unread
	case r.Err == nil:
	case errors.Is(r.Err, filter.ErrBudget):
		sentinel, status, code = true, c.e.budgetStatus, CodeBudget
	case errors.Is(r.Err, filter.ErrTooLarge):
		sentinel = true
		status, code = c.e.tooLarge(ph, c.step)
	case errors.Is(r.Err, filter.ErrStreamTimeout):
		sentinel, status, code = true, c.e.streamTimeoutStatus, CodeStreamTimeout
	}
	if sentinel {
		mode = emit.ModeClosed
	}
	switch {
	case ph == phase.OnLog:
		// Telemetry only (FP 4, 8.10).
	case mode == emit.ModeOpen:
		c.failed = append(c.failed, p)
	case ph.CanShortCircuit():
		if !sentinel {
			rule := c.e.rule(p.Class)
			status = rule.reqStatus
			if code == "" {
				code = rule.reqCode
			}
			header = challenge(p, status)
		}
		act = respond
	default:
		// A response Phase before commit.
		if !sentinel {
			rule := c.e.rule(p.Class)
			if rule.respSkip {
				break
			}
			status = rule.respStatus
			if code == "" {
				code = rule.respCode
			}
		}
		if !gen {
			act = replace
		}
	}
	c.rs.RecordFailure(p, ph, modeValue(mode))
	if m := p.Metrics; m != nil && m.Failures[ph][mode] != nil {
		m.Failures[ph][mode].Add(c.stripe, 1)
	}
	errType := errorType(r.Err)
	c.e.logUndecided(ctx, p, ph, errType, r.Err)
	if act == next {
		endSpan(span, emit.OutcomeCannotDecide, string(modeValue(mode)), 0, r.Code, errType)
		return next, nil
	}
	endSpan(span, emit.OutcomeCannotDecide, string(modeValue(mode)), status, code, errType)
	return act, &filter.Response{Status: status, Code: code, Header: header}
}

// challenge returns the WWW-Authenticate header of a closed failure of p
// that responds with status in a request Phase (every 401 carries a
// challenge): p's own Challenger.Challenge, as auth.Decider.Deny adds it,
// when p is auth-class, status is 401 and the challenge is not empty
// (auth.mtls has none); nil otherwise. Security rule 1 (authRule) instead
// lists the challenge of every auth-class Policy.
func challenge(p *snapshot.Policy, status int) http.Header {
	if p.Class != phase.ClassAuth || status != http.StatusUnauthorized {
		return nil
	}
	ch, ok := p.Filter.(Challenger)
	if !ok {
		return nil
	}
	v := ch.Challenge()
	if v == "" {
		return nil
	}
	return http.Header{"Www-Authenticate": {v}}
}

// answers reports whether a Policy may answer in ph: in every Phase before
// commit (docs/architecture/03-data-plane.md "Short-circuit").
func answers(ph phase.Phase) bool { return ph <= phase.OnResponse }

// validStatus reports a final HTTP status a Filter may respond with.
func validStatus(s int) bool { return s >= 200 && s <= 599 }

// whenMode is the failureMode a span carries for admit's mark whenErr:
// closed, the mode under which p runs after a spec.when error, or "".
func whenMode(whenErr string) string {
	if whenErr == "" {
		return ""
	}
	return string(v1alpha1.FailureModeClosed)
}

// endSpan sets the outcome attributes (outcome and the applied
// failureMode; spans carry only the RZ code) and ends span.
func endSpan(span emit.Span, outcome, mode string, status int, code, errType string) {
	if span == nil {
		return
	}
	span.SetAttr(catalog.AttrOutcome, slog.StringValue(outcome))
	if mode != "" {
		span.SetAttr(catalog.AttrFailureMode, slog.StringValue(mode))
	}
	span.End(status, code, errType)
}

// finishRan calls Finish on every Policy of ps that ran in this state and
// implements filter.Finisher, in the order of ps.
func (c *cursor) finishRan(ctx context.Context, ps []*snapshot.Policy, skipUpstream bool) {
	for _, p := range ps {
		if skipUpstream && p.Scope == phase.ScopeUpstream {
			continue
		}
		f, ok := p.Filter.(filter.Finisher)
		if !ok {
			continue
		}
		if decided, skip := c.rs.When(p); !decided || skip {
			continue
		}
		c.rs.Enter(p, phase.OnLog, nil)
		c.e.finish(ctx, p, f, c.x)
	}
}
