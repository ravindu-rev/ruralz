// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/goroutine/faultlog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// errLegOver is the answer to a hedge that asks for the request body after the end of
// its leg, when the memory of the body may be another request's.
var errLegOver = errors.New("upstream: the leg of the hedge is over")

// hedger starts the hedge of a leg's first attempt: a second attempt, on another
// Endpoint, for a first one that has had no answer for retries.hedgeDelay
// (docs/architecture/09-traffic-management-and-resilience.md "Hedging"). It is part of
// the pooled state of the leg, so a hedge that never comes due allocates nothing.
type hedger struct {
	// on says that the first attempt is out and may be hedged. Only the goroutine of
	// the leg uses it.
	on bool
	// timer runs onHedge once the hedge is due. It is made once, on the Manager's
	// clock.
	timer clock.Timer

	// mu guards the rest, which the timer's function reads.
	mu sync.Mutex
	// ctx is the context of the leg while a hedge can still start, and nil at every
	// other time. The function of a timer takes no argument, so it stands here for as
	// long as the first attempt waits for its answer.
	ctx context.Context
	due time.Time
	// first is the deadline of the first attempt, by which a hedge ends that one.
	first *resilience.Deadline
	// race is the one that onHedge has started.
	race *race
}

// hedgeable reports whether the attempt a, which sends req and whose call is gc at a
// grpc Upstream, is one to hedge: the first of its leg, with a request that the Upstream
// may get twice at the same time. The body is empty or whole in memory. What opens a
// connection, a stream of the client and the calls of a Caller are never hedged, nor is
// a background revalidation of the Response Cache, for which no client waits.
func (ls *legState) hedgeable(a *resilience.Attempt, gc *grpcCall, req *http.Request) bool {
	switch {
	case ls.u.res.Retry.HedgeDelay <= 0, a.Number != 1:
		return false
	case ls.t.Caller != nil, ls.ws != nil, ls.t.Subscription, gc != nil && gc.streamed, ls.o.Replay:
		return false
	case ls.body != nil && ls.body.ContentLength() != 0 && ls.body.Buffered() == nil:
		return false
	default:
		return ls.repeatable(req)
	}
}

// repeatable reports whether the Upstream may get req, as the Policies of its attempt
// left it, twice at the same time.
func (ls *legState) repeatable(req *http.Request) bool {
	switch ls.idempotency {
	case snapshot.Idempotent:
		return true
	case snapshot.NotIdempotent:
		return false
	case snapshot.IdempotentByMethod:
	}
	if ls.u.grpc {
		// Every call is a POST, whose path alone says what it is.
		return ls.u.repeatable != nil && ls.u.repeatable(req.URL.Path)
	}
	return resilience.RepeatableMethod(ls.method)
}

// hedgeLater has the first attempt, whose end is end, hedged when its Upstream's
// hedgeDelay has passed. The delay counts from the moment the attempt goes out, so the
// wait for a bulkhead slot hedges nothing.
func (ls *legState) hedgeLater(ctx context.Context, end *attemptEnd) {
	h := &ls.hedge
	if h.timer == nil {
		h.timer = ls.u.rt.m.clk.AfterFunc(time.Hour, ls.onHedge)
		h.timer.Stop()
	}
	due := end.start.Add(ls.u.res.Retry.HedgeDelay)
	h.on = true
	h.mu.Lock()
	h.ctx, h.due, h.first = ctx, due, end.dl
	h.mu.Unlock()
	h.timer.ResetAt(due)
}

// onHedge is the timer's function: it starts the race, on a goroutine of its own. It
// does nothing when the first attempt is being answered, when it runs late for another
// leg of the same state, or when the Upstream has one Endpoint alone. After a panic the
// first attempt goes on alone.
func (ls *legState) onHedge() {
	h := &ls.hedge
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx == nil || h.race != nil {
		return
	}
	defer goroutine.Catch(func(f goroutine.Fault) { ls.u.rt.m.hedgeBroke(h.ctx, ls.u.name, f) })
	if ls.u.rt.m.clk.Now().Before(h.due) || ls.u.bal.bal.Len() < 2 {
		return
	}
	r := newRace(ls, h.first)
	h.race = r
	r.m.hedges.add()
	go r.run(h.ctx)
}

// stop keeps a hedge that is not out from going out, since the first attempt has come
// as far as p. It returns the race, nil when none has started.
func (h *hedger) stop(p uint32) *race {
	h.mu.Lock()
	h.ctx = nil
	r := h.race
	h.mu.Unlock()
	h.timer.Stop()
	if r != nil {
		r.progress.Store(p)
	}
	return r
}

// answering records that the header of the answer to the first attempt has come, while
// the attempt goes on: that of a unary call.
func (ls *legState) answering() {
	if h := &ls.hedge; h.on {
		h.stop(firstAnswers)
	}
}

// raced records that the round trip of the first attempt is over, and returns the race
// with its hedge, nil for an attempt that had none.
func (ls *legState) raced() *race {
	h := &ls.hedge
	if !h.on {
		return nil
	}
	h.on = false
	return h.stop(firstEnded)
}

// endRace ends the race of the leg's first attempt, if there was one. A hedge that
// still runs uses nothing of the leg afterwards.
func (ls *legState) endRace() {
	ls.raced() // a fault may have ended the leg in the round trip
	if r := ls.hedge.race; r != nil {
		ls.hedge.race = nil
		r.close()
	}
}

// How far the first attempt of a race has come.
const (
	// firstWaits: nothing of its answer is there.
	firstWaits uint32 = iota
	// firstAnswers: the header of its answer is there, and the rest is not.
	firstAnswers
	// firstEnded: its round trip is over.
	firstEnded
)

// The states of a hedge.
type hedgeState uint8

const (
	// hedgeUnsent is one that has not gone out, or never will.
	hedgeUnsent hedgeState = iota
	// hedgeSent is one whose round trip is under way, or being judged.
	hedgeSent
	// hedgeFailed is one that ended in an error or an answer worth a retry while the
	// first attempt still ran. It decides nothing.
	hedgeFailed
	// hedgeHanded is one whose end is the leg's, for the leg to take.
	hedgeHanded
	// hedgeBeaten is one that the leg has canceled.
	hedgeBeaten
)

// race is the first attempt of a leg together with its hedge. The leg's goroutine runs
// the first attempt, run the hedge, on a legState of its own that holds what the leg's
// does. Only the two round trips overlap: whoever does anything else for the leg, such
// as a Phase of its Policies, holds turn.
type race struct {
	m *Manager
	// upstream is the name of the Upstream.
	upstream string
	// first and hedge are the deadlines of the two attempts, by which one ends the
	// other. The one that cancels holds turn, and the other one takes it before it
	// uses its timer again.
	first, hedge *resilience.Deadline
	// progress is how far the first attempt has come: a hedge goes out only while that
	// waits for its answer.
	progress atomic.Uint32
	// ended is closed when the hedge has become hedgeHanded.
	ended chan struct{}
	// deadline is the leg's.
	deadline time.Time

	turn sync.Mutex
	// ls is the state of the leg, nil once that is over.
	ls    *legState
	state hedgeState
	// over says that the leg goes on without the hedge, and waits that the first
	// attempt has failed and the leg waits for the hedge.
	over, waits bool
	// won says that the answer of the hedge is the leg's, and taken that the leg has
	// what was handed over.
	won, taken bool
	// out is what the hedge came to, and last what the leg keeps of it.
	out  attemptOutcome
	last lastAttempt
	// gen is the response of a Policy in the place of the hedge's, for a leg whose
	// first attempt has ended.
	gen *filter.Response
	// fault is the panic that the leg waits for in the place of an outcome.
	fault *goroutine.Fault

	// The rest is the hedge's own: its timing and end, the Endpoint, whose health
	// follows it when tracked says so, and the leg as its Policies see it.
	hs       *legState
	attempt  resilience.Attempt
	end      attemptEnd
	endpoint string
	tracked  bool
	fleg     filter.Leg
	// outbound is the request as the hedge sends it: what the request lends to its
	// leg and a hedge may use after the leg is replaced by what the race owns.
	outbound snapshot.Outbound
	trace    emit.Decision
	reached  atomic.Bool
	lent     lent
}

// attemptOutcome is how an attempt of a race went, before anybody decides what follows.
type attemptOutcome struct {
	// resp is the answer; nil for an error, or when replace took its place.
	resp *http.Response
	// in is what Leg.Decide is asked with, retryOn included.
	in resilience.RetryInput
	// replace is the response of an onUpstreamResponseHeaders Phase that failed.
	replace *filter.Response
	// excused says that the Upstream had no part in the end of the attempt.
	excused bool
	// wins says that the attempt got an answer that nobody would have repeated: it is
	// the leg's, whatever the other attempt comes to.
	wins bool
}

// newRace returns the race of the first attempt of ls, which first ends, and a hedge.
// The mirrors copy the first attempt alone and the client gets the Early Hints of that
// one, so the hedge knows neither.
func newRace(ls *legState, first *resilience.Deadline) *race {
	r := &race{m: ls.u.rt.m, upstream: ls.u.name, first: first, ended: make(chan struct{}), deadline: ls.leg.Deadline(), ls: ls, outbound: *ls.o}
	o := &r.outbound
	o.Hooks, o.Hints, o.Mirror, o.Shares = nil, nil, nil, nil
	if o.Trace != nil {
		r.trace = *o.Trace
		o.Trace = &r.trace
	}
	r.lent.ex = o.Excluder
	// The hedge may outlast the request, which learns at the end of the race whether
	// it reached its Upstream (close).
	o.Excluder, o.Reached, o.Taken = &r.lent, &r.reached, nil
	return r
}

// run is the goroutine of the hedge, which the Manager waits for. ctx is the context of
// the leg.
func (r *race) run(ctx context.Context) {
	defer r.m.hedges.done()
	// A panic where broke gives back what the hedge had is one of the hedge alone.
	defer goroutine.Catch(func(f goroutine.Fault) { r.m.hedgeBroke(ctx, r.upstream, f) })
	r.hs = r.m.getLeg()
	defer r.m.putLeg(r.hs)
	defer goroutine.Catch(func(f goroutine.Fault) { r.broke(ctx, f) })
	sctx, req, ok := r.start(ctx)
	if !ok {
		return
	}
	hs, end := r.hs, &r.end
	resp, err := hs.roundTrip(sctx, end, end.gc, r.tracked, req)
	resp, err = answered(end.rec, r.hedge, nil, req, resp, err) //nolint:contextcheck // end.rec is a context derived from ctx by begin.
	switch r.judge(ctx, sctx, resp, err) {
	case hedgeBeaten:
		hs.lose(resp, end, r.tracked)
	case hedgeFailed:
		if r.out.resp != nil {
			hs.discard(r.out.resp, end, r.deadline)
		}
	case hedgeUnsent, hedgeSent, hedgeHanded:
		// The leg ends what was handed over.
	}
}

// start has the hedge go out, and returns its request with the context of its span. It
// goes to an Endpoint that the leg has not tried, and only while the first attempt
// waits for its answer, a bulkhead slot is free at once, and the attempts, the leg
// deadline, the breaker and the retry budget allow it. Otherwise ok is false, and the
// first attempt goes on alone.
func (r *race) start(ctx context.Context) (sctx context.Context, req *http.Request, ok bool) {
	r.turn.Lock()
	defer r.turn.Unlock()
	if r.over || r.progress.Load() != firstWaits {
		return nil, nil, false
	}
	ls, hs, end := r.ls, r.hs, &r.end
	r.enter()
	u := hs.u
	ch, ep, ok := hs.choose()
	if !ok || slices.Contains(ls.tried, ep.identity) || ch.Grade >= balance.Down && u.healthy() {
		return nil, nil, false
	}
	if !u.rt.res.Bulkhead().TryAcquire(&u.res.Bulkhead) {
		return nil, nil, false
	}
	end.rt, end.slot = u.rt, true
	a, reason := ls.leg.StartHedge()
	if reason != resilience.ReasonRetry {
		end.release()
		if reason == resilience.ReasonBudget {
			u.metrics.RetryBudgetExhausted.Add(hs.o.Stripe, 1)
		}
		return nil, nil, false
	}
	r.attempt = a
	*end = hs.begin(ctx, &r.attempt)
	end.slot, r.hedge = true, end.dl
	sctx, req, gen, err := hs.prepare(ctx, &r.attempt, end, ep, nil)
	switch {
	case err != nil:
		ls.leg.AbandonHedge()
		return nil, nil, false
	case gen != nil:
		// The Policy answers for the hedge and not for the request, unless the first
		// attempt has ended, and has failed (judgeFirst).
		ls.leg.AbandonHedge()
		if r.progress.Load() == firstEnded {
			r.gen = gen
		} else {
			ls.hooks.Drop()
		}
		return nil, nil, false
	case r.progress.Load() != firstWaits, !hs.repeatable(req):
		// The answer came while the Policies had the request of the hedge, or they made
		// another call of it.
		closeBody(req)
		end.finish()
		ls.leg.AbandonHedge()
		return nil, nil, false
	}
	if end.gc != nil {
		describeCall(end.span, req)
	}
	ls.tried = append(ls.tried, ep.identity)
	r.endpoint = ep.identity
	r.tracked = hs.launch(&r.attempt, end, ch, ep)
	r.state = hedgeSent
	return sctx, req, true
}

// enter gives the state of the hedge what the attempts of the leg send, and to whom.
func (r *race) enter() {
	ls, hs := r.ls, r.hs
	hs.race, hs.fleg, hs.o = r, &r.fleg, &r.outbound
	hs.u, hs.t, hs.base, hs.tls = ls.u, ls.t, ls.base, ls.tls
	hs.method, hs.asked, hs.path, hs.query = ls.method, ls.asked, ls.path, ls.query
	hs.header, hs.body, hs.idempotency = ls.header, ls.body, ls.idempotency
	hs.hooks, hs.key, hs.random = ls.hooks, ls.key, ls.random
	hs.tried = append(hs.tried, ls.tried...)
}

// healthy reports whether an Endpoint of the Upstream is neither ejected nor unhealthy.
func (u *Upstream) healthy() bool {
	n, _ := u.rt.tracker.Healthy(u.rt.m.clk.Now())
	return n > 0
}

// judge judges the hedge, which ended with resp or err, and returns what has become of
// it. Its end is the leg's when it wins, or when the first attempt has failed before.
// It is no longer judged once the leg goes on without it.
func (r *race) judge(ctx, sctx context.Context, resp *http.Response, err error) hedgeState {
	r.turn.Lock()
	defer r.turn.Unlock()
	if r.over {
		return r.state
	}
	r.out = r.hs.weigh(ctx, sctx, &r.attempt, resp, err, &r.end, r.tracked, r.endpoint)
	if r.won = r.out.wins; !r.won && !r.waits {
		r.end.release()
		r.state = hedgeFailed
		return r.state
	}
	r.last = r.hs.lastAttempt
	r.hand()
	return r.state
}

// hand leaves the end of the hedge to the leg. The first attempt is over for that: its
// round trip, or what the leg still reads of an answer that it does not return.
func (r *race) hand() {
	defer close(r.ended)
	r.state = hedgeHanded
	r.first.Cancel()
}

// settle goes on with the leg after the round trip of its first attempt, for which r
// has a hedge. An answer that nobody would have repeated is the leg's, and the hedge is
// canceled. An attempt that failed decides nothing while the other one runs: the leg
// waits for the hedge then. Once both have failed, it goes on as after one attempt, with
// the later end as its result.
func (ls *legState) settle(ctx, sctx context.Context, r *race, a *resilience.Attempt, resp *http.Response, err error, end *attemptEnd, tracked bool, endpoint string) (step, *snapshot.UpstreamResponse, error) {
	out, v := r.judgeFirst(ctx, sctx, a, resp, err, end, tracked, endpoint)
	switch v {
	case firstCounts:
	case firstBeaten:
		ls.lose(resp, end, tracked)
		out = r.take(end)
	case firstFailed:
		if out.resp != nil {
			ls.discard(out.resp, end, r.deadline)
		}
		if r.gen != nil {
			return stepDone, ls.generated(ctx, r.gen, resilience.LegNotCounted), nil
		}
		<-r.ended
		out = r.take(end)
	}
	switch {
	case out.excused:
		return stepStop, nil, nil
	case out.replace != nil:
		return stepDone, ls.replaced(ctx, out.replace), nil
	}
	next := ls.decide(out.in)
	if out.resp == nil {
		return next, nil, nil
	}
	return ls.respond(ctx, out.resp, end, next)
}

// verdict is what becomes of the first attempt of a race.
type verdict uint8

const (
	// firstCounts: the leg goes on as after an attempt without a hedge.
	firstCounts verdict = iota
	// firstBeaten: the hedge has won.
	firstBeaten
	// firstFailed: the hedge is still out, or a Policy has answered in its place, and
	// the leg goes on with that.
	firstFailed
)

// judgeFirst judges the first attempt, which ended with resp or err, unless the hedge
// has won by now. It cancels the hedge when the leg goes on without it.
func (r *race) judgeFirst(ctx, sctx context.Context, a *resilience.Attempt, resp *http.Response, err error, end *attemptEnd, tracked bool, endpoint string) (attemptOutcome, verdict) {
	r.turn.Lock()
	defer r.turn.Unlock()
	if r.won {
		return attemptOutcome{}, firstBeaten
	}
	out := r.ls.weigh(ctx, sctx, a, resp, err, end, tracked, endpoint)
	if !out.wins && !out.excused && (r.state == hedgeSent || r.gen != nil) {
		end.release()
		r.waits = true
		return out, firstFailed
	}
	if r.gen != nil {
		r.gen = nil
		r.ls.hooks.Drop()
	}
	r.cancel()
	return out, firstCounts
}

// cancel has the leg go on without the hedge. What that loads the Upstream with goes
// back at once, its health does not count it, and its round trip ends with its context.
func (r *race) cancel() {
	r.over = true
	if r.state != hedgeSent {
		return
	}
	r.state = hedgeBeaten
	r.end.release()
	r.hs.ha.Cancel()
	r.hedge.Cancel()
	r.lent.takeBack(r.m.clk.Now())
}

// take makes the hedge the last attempt of the leg, whose end is end from then on.
func (r *race) take(end *attemptEnd) attemptOutcome {
	r.turn.Lock()
	defer r.turn.Unlock()
	if r.fault != nil {
		r.fault.Raise()
	}
	r.taken = true
	r.ls.lastAttempt, *r.ls.fleg = r.last, r.fleg
	*end = r.end.hand()
	return r.out
}

// weigh judges an attempt of a race as onError and onResponse judge one without a
// hedge, and leaves open what follows. Whoever calls it has the turn.
func (ls *legState) weigh(ctx, sctx context.Context, a *resilience.Attempt, resp *http.Response, err error, end *attemptEnd, tracked bool, endpoint string) attemptOutcome {
	var (
		out attemptOutcome
		v   *expr.Vars
	)
	if err != nil {
		if ls.blameless(end.rec, err, end, tracked, endpoint) { //nolint:contextcheck // end.rec is a context derived from ctx by begin.
			return attemptOutcome{excused: true}
		}
		v, out.in, out.replace = ls.judgeError(ctx, end.rec, a, err, end, tracked, endpoint)
	} else {
		v, out.in, out.replace = ls.judgeResponse(sctx, a, resp, end, tracked, endpoint)
	}
	if out.replace != nil {
		out.wins = err == nil
		return out
	}
	out.resp = resp
	if !out.in.FilterRetry {
		out.in.RetryOn = ls.retryOn(v)
	}
	out.wins = err == nil && !out.in.FilterRetry && !out.in.RetryOn
	return out
}

// lose ends the attempt that the other one of its race has beaten. Nobody judges it: its
// Endpoint's health and the error metrics do not count it, its span has no error, and an
// answer that it got all the same is closed without being read.
func (ls *legState) lose(resp *http.Response, end *attemptEnd, tracked bool) {
	if tracked {
		ls.ha.Cancel()
	}
	if resp == nil {
		end.finish()
		return
	}
	_ = resp.Body.Close()
	end.finish()
	end.recycle()
}

// close ends the race with its leg, and counts a hedge that went out.
func (r *race) close() {
	r.turn.Lock()
	defer r.turn.Unlock()
	r.cancel()
	ls := r.ls
	r.ls = nil
	switch {
	case r.state == hedgeUnsent:
		return
	case r.state == hedgeFailed:
		// The hedge may still read what is left of its answer.
		r.hedge.Cancel()
	case r.state == hedgeHanded && !r.taken:
		// A fault has ended the leg before it could take what the hedge came to.
		if r.out.resp != nil {
			_ = r.out.resp.Body.Close()
		}
		r.end.finish()
	}
	r.lent.takeBack(r.m.clk.Now())
	result := emit.HedgeLost
	if r.won {
		result = emit.HedgeWon
	}
	ls.u.metrics.Hedges[result].Add(ls.o.Stripe, 1)
	if r.reached.Load() {
		ls.o.Reach()
	}
}

// broke ends the hedge after the panic f, a fault of the Node. It is the request's
// fault when the leg waits for the hedge, which panics with it in turn. Otherwise the
// first attempt goes on, and the log has the fault. What the hedge held goes back last,
// since the leg waits for nothing of that.
func (r *race) broke(ctx context.Context, f goroutine.Fault) {
	r.turn.Lock()
	defer r.turn.Unlock()
	if r.state != hedgeHanded {
		defer r.end.finish()
		defer r.hs.ha.Cancel()
	}
	switch {
	case r.over:
	case r.state == hedgeUnsent:
		r.ls.leg.AbandonHedge()
	case r.state == hedgeSent && r.waits:
		r.fault = &f
		r.hand()
		return
	case r.state == hedgeSent:
		r.state = hedgeFailed
	}
	r.m.hedgeBroke(ctx, r.upstream, f)
}

// hedgeBroke logs the panic of a hedge that an Upstream's leg goes on without.
func (m *Manager) hedgeBroke(ctx context.Context, upstream string, f goroutine.Fault) {
	m.log.ErrorContext(ctx, "hedge panic recovered", append([]any{catalog.KeyUpstream, upstream}, faultlog.Attrs(f)...)...)
}

// headers records that the header of the answer to the hedge, a unary call, has come:
// its Endpoint is alive, unless the leg is over with it.
func (r *race) headers(tracked bool) {
	r.turn.Lock()
	defer r.turn.Unlock()
	if tracked && !r.over {
		r.hs.ha.Headers(r.hs.now())
	}
}

// lent is what a hedge has of the request while its leg runs: the clock of gateway-added
// time and the body. The leg takes it back at its end, which the hedge may outlast.
type lent struct {
	mu sync.Mutex
	// ex is the request's Excluder, nil for one without; in says that it waits for
	// Leave.
	ex       emit.Excluder
	in, back bool
}

var _ emit.Excluder = (*lent)(nil)

// Enter implements emit.Excluder.
func (l *lent) Enter(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ex != nil && !l.back {
		l.in = true
		l.ex.Enter(now)
	}
}

// Leave implements emit.Excluder.
func (l *lent) Leave(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leaveLocked(now)
}

func (l *lent) leaveLocked(now time.Time) {
	if l.in {
		l.in = false
		l.ex.Leave(now)
	}
}

// open opens the body with f while the leg runs.
func (l *lent) open(f func() (io.ReadCloser, error)) (io.ReadCloser, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.back {
		return nil, errLegOver
	}
	return f()
}

// takeBack ends the loan, at now.
func (l *lent) takeBack(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.leaveLocked(now)
	l.back = true
}

// hedgeCount counts the goroutines of the hedges, for whoever waits until there is none.
// A sync.WaitGroup must not go up from zero while somebody waits, as this may: a leg can
// start a hedge at any time.
type hedgeCount struct {
	mu   sync.Mutex
	n    int
	none sync.Cond
}

func (c *hedgeCount) add() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
}

func (c *hedgeCount) done() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n--; c.n == 0 {
		c.none.Broadcast()
	}
}

// wait returns once no hedge runs.
func (c *hedgeCount) wait() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.n > 0 {
		c.none.Wait()
	}
}
