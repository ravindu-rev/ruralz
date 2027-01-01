// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/transport"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/balance"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/health"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/gateway/websocket/handshake"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// codeRequestTooLarge is 413: the streamed client body passed
// limits.maxRequestBodyBytes while an attempt sent it.
const codeRequestTooLarge = "RZ-RT-003"

// Leg errors without an Upstream cause.
var (
	// errRouteTimeout is the cause of RZ-RT-007: the Route deadline passed
	// before the leg's first attempt.
	errRouteTimeout = errors.New("upstream: Route timeout expired before any attempt")
	// errNoExchange reports a leg called without an Outbound exchange.
	errNoExchange = errors.New("upstream: leg without an Outbound exchange")
)

// ErrClientBody is the uncoded error of a leg whose attempt ended because
// reading the client body failed while it was sent: the client's fault,
// no Upstream failure, so the leg carries no RZ code and the request
// aborts.
var ErrClientBody = errors.New("upstream: reading the client body failed while an attempt sent it")

// Target is what one leg sends besides the client request: the
// composition step it serves and, for a step, its method and path.
type Target struct {
	// Step is the composition step name; "" for plain upstreams.
	Step string
	// Method replaces the client request method when set (a step's
	// method).
	Method string
	// Path replaces the client's normalized path and query when set (a
	// step's path or pathExpression result), sent as is: it holds no query
	// (a "?" in it is escaped); RawQuery is then the query sent.
	Path string
	// RawQuery is the query sent with Path.
	RawQuery string
	// MaxBodyBytes is a step's maxBodyBytes, the cap of the leg's response
	// body when a body Phase reads it whole (filter.Leg.MaxBodyBytes); 0
	// means limits.maxResponseBodyBytes.
	MaxBodyBytes int64
	// Caller makes the calls of the leg; nil forwards the client's request.
	Caller Caller
	// Subscription is set for the POST that opens a GraphQL subscription, whose
	// answer is a stream of events and passes no onUpstreamResponseBody: a Policy
	// that would read its body there cannot decide, before the leg sends anything
	// (snapshot.LegRun.Bodiless). At an Upstream whose graphql.subscriptions is
	// websocket, each attempt opens a connection for it in the place of that
	// request, for whose first message the body is left: the answer is the 101 of a
	// websocket Upstream then.
	Subscription bool
	// Attempts is how many attempts earlier legs of the request made, when
	// its attempts count over several legs: those of an ai Upstream's
	// candidates.
	Attempts int
}

// LegError is the error of a leg that ended without a response. It wraps
// the *errcode.Error carrying the leg's code (errcode.CodeOf finds it), or
// ErrClientBody without a code when the client body broke, or
// ErrUnanswered, and names the Upstream, the last Endpoint tried, the
// attempts and the last error kind for the access log and the span.
type LegError struct {
	// Upstream is the Upstream's name.
	Upstream string
	// Endpoint is the identity of the last Endpoint an attempt reached; ""
	// when none did.
	Endpoint string
	// Attempts is the attempts that ran.
	Attempts int
	// Kind is the last attempt's error kind (KindNone for a gate).
	Kind resilience.Kind
	// Err is the coded error.
	Err error
	// Detail says to the client why its request could not be made for this Upstream
	// (snapshot.Explained), "" for every other error.
	Detail string
	// Final says that the message broker of the Upstream refused the message for
	// good, so that no later attempt can succeed (messaging.Error.Final); false
	// unless the code is RZ-UP-013.
	Final bool
}

// Error returns "upstream <name>: <coded error>".
func (e *LegError) Error() string { return "upstream " + e.Upstream + ": " + e.Err.Error() }

// Unwrap returns the coded error.
func (e *LegError) Unwrap() error { return e.Err }

// step is what the attempt loop does after one attempt.
type step uint8

const (
	// stepStop ends the leg with the last attempt's outcome.
	stepStop step = iota
	// stepRetry sleeps the backoff and starts the next attempt.
	stepRetry
	// stepDone returns the result the attempt produced.
	stepDone
)

// Leg runs one upstream leg to u: the attempt loop of
// docs/architecture/09-traffic-management-and-resilience.md "Timeouts,
// deadlines, retries and hedging" and docs/architecture/03-data-plane.md
// "Upstream layer". It runs on the caller's goroutine and starts none, but for
// the hedge of its first attempt once that is due (hedger).
//
// A Route deadline already past is RZ-RT-007; an empty Endpoint set
// RZ-UP-008 and an open breaker RZ-UP-005, before any attempt. Each
// attempt takes a bulkhead slot (waiting in the pending queue within its
// attempt context; a full queue is RZ-UP-006), picks an Endpoint
// (ring-hash by hashKey, avoiding the Endpoints this leg tried), runs
// onUpstreamRequest and the transport-time signing hook
// (snapshot.LegRun.Sign) and sends the request on the Endpoint's pool: to a
// websocket Upstream, and for a subscription at a graphql one that takes them
// so, the opening handshake of a connection of its own, whose
// valid 101 is a response like any other but for its Body
// (snapshot.Switched), or, in multiplex mode, nothing where another leg opened a
// connection that has a place for the session (legState.join). After
// the attempt, failureWhen feeds passive ejection, then
// onUpstreamResponseHeaders (with the response, or without one and the
// attempt's error kind) and retryOn (or a Filter's retry) decide on a
// retry under the replay rule, the attempts, the deadlines, the breaker,
// Retry-After and the retry budget. The final response runs
// onUpstreamResponseBody (within t.MaxBodyBytes), unless it is that of a
// subscription, and is returned
// unchanged; its Body releases the bulkhead slot when closed or read to
// the end. A leg without a response returns a *LegError with the code of
// the selection rule (504 RZ-UP-003, 502 RZ-UP-007, RZ-UP-001, RZ-UP-002
// or RZ-UP-004). A leg whose Policies subscribe to onChunk goes on as the
// response's Leg until the stream ends. Each attempt is one
// ruralz.upstream.<name> span and one
// ruralz_upstream_attempts_total count; its round trip and the reads of
// the leg's response body are excluded from gateway-added time through
// o.Excluder.
//
// A leg with a Caller sends the Caller's requests instead, and has it judge
// the responses: retryOn is asked only where the Caller allows a retry, the
// response of an attempt that another one follows is dropped at once, and one
// that is no answer ends the leg with ErrUnanswered.
//
// A leg whose request is transcoded (o.Transcoded) sends the request that comes
// of it, and what it returns is made the client's afterwards, whether it came
// from the Upstream or from a Policy of the leg. A request that cannot be made
// for this Upstream ends the leg before any attempt.
//
// A leg to a broker Upstream sends the request as one message (publish), and takes
// nothing of t.
func (u *Upstream) Leg(ctx context.Context, o *snapshot.Outbound, t Target) (*snapshot.UpstreamResponse, error) {
	if o == nil || o.X == nil {
		return nil, errNoExchange
	}
	m := u.rt.m
	if !o.Deadline.IsZero() && !m.clk.Now().Before(o.Deadline) {
		return nil, &LegError{Upstream: u.name, Kind: resilience.KindTimeout, Err: errcode.Wrap(resilience.CodeRouteTimeout, errRouteTimeout)}
	}
	if u.broker != nil {
		return u.publish(ctx, o)
	}
	ls := m.getLeg()
	defer m.putLeg(ls)
	if err := ls.init(ctx, u, o, t); err != nil {
		le := &LegError{Upstream: u.name, Err: err}
		if e, ok := errors.AsType[snapshot.Explained](err); ok {
			le.Detail = e.Detail()
		}
		return nil, le
	}
	resp, err := ls.run(ctx)
	if err != nil || o.Transcoded == nil {
		return resp, err
	}
	return o.Transcoded.Response(ctx, resp), nil
}

// legState is one leg's working state, pooled by the Manager so a leg
// allocates only what outlives it or what net/http keeps.
type legState struct {
	u    *Upstream
	o    *snapshot.Outbound
	t    Target
	base *expr.Vars
	// method, path, query, header and body are what every attempt sends, ws the
	// handshake that it begins with, nil for an ordinary request, and tls the entry
	// of its pools.
	method, path, query string
	header              http.Header
	body                snapshot.RequestBody
	ws                  *webSocket
	tls                 *tlsEntry
	// asked is the method by which retryOn and failureWhen judge the attempts:
	// the one they send, or the client's when its request is transcoded.
	asked string
	// idempotency says whether what the attempts send may be hedged.
	idempotency snapshot.Idempotency
	hooks       snapshot.LegRun
	// key is the ring-hash key; random is set when hashKey failed at run
	// time, so every attempt picks a weighted random Endpoint.
	key    uint64
	random bool
	tried  []string
	leg    resilience.Leg
	ha     health.Attempt
	view   attemptView
	// vars is the leg activation of retryOn and failureWhen; req stands in for a
	// client request view that is missing or has another method than the leg.
	vars expr.Vars
	req  expr.Request
	resp expr.Response
	errv expr.AttemptError
	upv  expr.Upstream
	// fleg is the leg as its Policies see it: own, or for a leg with a Caller,
	// whose Phases end after it, one that no later leg uses.
	fleg *filter.Leg
	own  filter.Leg
	// trace counts the connection an attempt gets (GotConn).
	trace   httptrace.ClientTrace
	conn    atomic.Pointer[trackedConn]
	getBody func() (io.ReadCloser, error)
	// timer is the attempt deadline timer every attempt of the legs this
	// state runs reuses; armed is the Deadline it fires (onDeadline).
	timer clock.Timer
	armed atomic.Pointer[resilience.Deadline]
	// hedge has the leg's first attempt hedged once that is due. race, in the
	// state of such a hedge, is the one that it runs with the first attempt.
	hedge hedger
	race  *race
	lastAttempt
	// waited is set when the attempt ended while it waited for its client
	// (grpcCall).
	waited bool
	// over is set when the client body passed its limit during an attempt.
	over bool
	// broken is set when reading the client body failed during an
	// attempt.
	broken bool
	// mirrored is set once the leg's first sent attempt was offered to the
	// Route's mirrors (snapshot.Outbound.Mirror).
	mirrored bool
	// dialing is what others learn of the attempt, while it is the dial of a
	// connection that they wait for too; nil for every other one.
	dialing *dialFailure
	delay   time.Duration
	// park holds a response the leg decided to retry, kept until the retry
	// attempt runs: when the retry cannot start, the leg returns it.
	park parked
}

// lastAttempt is how the last attempt that ran went.
type lastAttempt struct {
	endpoint  string
	kind      resilience.Kind
	failed    bool
	responded bool
	cause     error
	// canceled says that the client left, or whoever else wanted the leg, and the
	// Upstream had no part in the end of the attempt.
	canceled bool
}

// parked is a retried response waiting for the next attempt to run.
type parked struct {
	resp *http.Response
	end  attemptEnd
	fleg filter.Leg
}

// getLeg returns a pooled leg state.
func (m *Manager) getLeg() *legState {
	ls, _ := m.legs.Get().(*legState)
	if ls == nil {
		ls = &legState{}
		ls.trace.GotConn = ls.gotConn
		ls.getBody = ls.reopen
	}
	return ls
}

// putLeg returns ls to the pool. Its health.Attempt and resilience.Leg
// are idle by then, the latter unless a fault of the Node has ended the leg;
// the Attempt's stall timer is reused. A hedge that still runs has let go of ls
// (endRace).
func (m *Manager) putLeg(ls *legState) {
	ls.endRace()
	ls.leg.End(resilience.LegNotCounted)
	ls.u, ls.o, ls.base, ls.hooks, ls.race = nil, nil, nil, nil, nil
	ls.t = Target{}
	ls.method, ls.asked, ls.path, ls.query, ls.header, ls.body = "", "", "", "", nil, nil
	ls.ws, ls.tls, ls.idempotency = nil, nil, snapshot.IdempotentByMethod
	ls.key, ls.random = 0, false
	clear(ls.tried)
	ls.tried = ls.tried[:0]
	ls.view = attemptView{}
	ls.vars = expr.Vars{}
	ls.req = expr.Request{}
	ls.resp, ls.errv, ls.upv = expr.Response{}, expr.AttemptError{}, expr.Upstream{}
	ls.fleg, ls.own = nil, filter.Leg{}
	ls.conn.Store(nil)
	ls.armed.Store(nil)
	ls.lastAttempt = lastAttempt{}
	ls.waited, ls.over, ls.broken, ls.mirrored, ls.delay = false, false, false, false, 0
	ls.dialing = nil
	ls.park = parked{}
	m.legs.Put(ls)
}

// init starts a leg of u for o. The error is that of a request that cannot be
// transcoded for u.
func (ls *legState) init(ctx context.Context, u *Upstream, o *snapshot.Outbound, t Target) error {
	ls.u, ls.t, ls.ws, ls.tls = u, t, u.ws, u.tls
	if t.Subscription && u.sockets != nil {
		ls.ws, ls.tls = u.sockets, u.socketTLS
	}
	if ls.fleg = &ls.own; t.Caller != nil {
		ls.fleg = new(filter.Leg)
	}
	ls.base = o.X.Vars()
	ls.aim(o)
	if o.Transcoded == nil {
		return nil
	}
	sent, err := o.Transcoded.Request(ctx, o, u.name)
	if err != nil {
		return err
	}
	ls.method, ls.path, ls.query, ls.header, ls.body = sent.Method, sent.Path, sent.RawQuery, sent.Header, sent.Body
	ls.idempotency = sent.Idempotency
	return nil
}

// aim has the attempts from here on send what o says.
func (ls *legState) aim(o *snapshot.Outbound) {
	ls.o, ls.header, ls.body, ls.idempotency = o, o.X.Header(), o.Body, o.Idempotency
	ls.method, ls.query = ls.t.Method, ""
	if ls.method == "" {
		ls.method = o.X.Method()
	}
	if ls.dials() {
		ls.method = http.MethodGet
	}
	ls.asked = ls.method
	if ls.t.Path != "" {
		ls.path, ls.query = ls.t.Path, ls.t.RawQuery
		return
	}
	ls.path, ls.query = filter.Target(o.X)
}

// dials reports whether the attempts open a connection in the place of the
// request that o says, which is the first message there.
func (ls *legState) dials() bool { return ls.t.Subscription && ls.ws != nil }

// gotConn counts the attempt on the connection the transport gave it
// (httptrace.ClientTrace.GotConn), and records that the request reached an
// Upstream (snapshot.Outbound.Reach); a transport retry on another
// connection moves the count.
func (ls *legState) gotConn(info httptrace.GotConnInfo) {
	// A connection, connected and past TLS: the Upstream may serve the attempt.
	ls.o.Reach()
	c := trackedOf(info.Conn)
	if c == nil || !c.begin() {
		return
	}
	if old := ls.conn.Swap(c); old != nil {
		old.end()
	}
}

// reopen is the outgoing request's GetBody: a gated body reopens from the
// first byte, so net/http may resend it on a fresh connection, and that of a
// hedge as long as its leg lasts.
func (ls *legState) reopen() (io.ReadCloser, error) {
	if r := ls.race; r != nil {
		return r.lent.open(ls.body.Open)
	}
	return ls.body.Open()
}

// deadlineTimer returns the state's attempt deadline timer, stopped; it is
// made once, on the Manager's clock, so an attempt allocates no timer.
func (ls *legState) deadlineTimer() clock.Timer {
	if ls.timer == nil {
		ls.timer = ls.u.rt.m.clk.AfterFunc(time.Hour, ls.onDeadline)
		ls.timer.Stop()
	}
	return ls.timer
}

// onDeadline is the timer's function: it fires the Deadline armed last,
// which ignores a run before its own deadline (resilience.Deadline.Fire).
func (ls *legState) onDeadline() {
	if d := ls.armed.Load(); d != nil {
		d.Fire()
	}
}

// run is the attempt loop.
func (ls *legState) run(ctx context.Context) (*snapshot.UpstreamResponse, error) {
	u := ls.u
	shares := ls.ws.shares()
	var g resilience.Gate
	switch {
	case !shares:
		g = ls.leg.Begin(u.rt.res, &u.res, ls.o.Deadline, u.bal.bal.Len())
	case ls.o.Shares != nil:
		g = ls.leg.BeginShared(u.rt.res, &u.res, ls.o.Deadline, u.bal.bal.Len())
	default:
		return nil, &LegError{Upstream: u.name, Err: errcode.Wrap(codeFault, errNoShares)}
	}
	if g != resilience.GateNone {
		return nil, &LegError{Upstream: u.name, Err: g.Err()}
	}
	ls.hashKey()
loop:
	for {
		a, g := ls.leg.StartAttempt()
		if g != resilience.GateNone {
			break
		}
		if ls.leg.Expired() {
			ls.leg.AbandonAttempt(resilience.GateNone)
			break
		}
		next, resp, err := ls.attempt(ctx, &a, shares)
		switch next {
		case stepDone:
			return resp, err
		case stepRetry:
			if ls.sleep(ctx) != nil {
				break loop
			}
		case stepStop:
			if err != nil && ls.leg.Attempts() == 0 {
				// No attempt ran: the error is the leg's cause (RZ-UP-004).
				ls.cause = err
			}
			break loop
		}
	}
	return ls.end(ctx)
}

// hashKey evaluates the ring-hash key once per leg; retries reuse it. A
// runtime error picks weighted random Endpoints for the whole leg and is
// counted in ruralz_upstream_cel_errors_total{field="hashKey"}.
func (ls *legState) hashKey() {
	u := ls.u
	if u.alg != balance.RingHash || u.hashKey == nil {
		return
	}
	k, err := u.hashKey.EvalString(ls.base)
	if err != nil {
		ls.random = true
		u.metrics.CELErrors[emit.CELHashKey].Add(ls.o.Stripe, 1)
		return
	}
	ls.key = balance.HashKey(k)
}

// sleep waits the retry delay on the clock.
func (ls *legState) sleep(ctx context.Context) error {
	if ls.delay <= 0 {
		return ctx.Err()
	}
	return ls.u.rt.m.clk.Sleep(ctx, ls.delay)
}

// attempt runs one attempt StartAttempt counted. A panic in there, for which the
// request handler answers, costs the Upstream neither the slot nor the connection
// of the attempt, nor the Endpoint its health, and leaves no span open: a Caller reads
// what a client and an Upstream have written.
func (ls *legState) attempt(ctx context.Context, a *resilience.Attempt, shares bool) (next step, resp *snapshot.UpstreamResponse, err error) {
	var end attemptEnd
	returned := false
	defer func() {
		if !returned {
			ls.broke(&end)
		}
	}()
	if shares {
		next, resp, err = ls.join(ctx, a, &end)
	} else {
		next, resp, err = ls.try(ctx, a, &end)
	}
	returned = true
	return next, resp, err
}

// broke ends the attempt that holds end after a panic. One in the round trip, or on a
// goroutine that served it, leaves the connection with the leg.
func (ls *legState) broke(end *attemptEnd) {
	if end.conn == nil {
		end.conn = ls.conn.Swap(nil)
	}
	ls.ha.Cancel()
	end.finish()
}

// try is the attempt whose end is end: the bulkhead slot, the Endpoint pick,
// onUpstreamRequest and the round trip.
func (ls *legState) try(ctx context.Context, a *resilience.Attempt, end *attemptEnd) (step, *snapshot.UpstreamResponse, error) {
	*end = ls.begin(ctx, a)
	if next, _ := ls.slot(ctx, a, end); next != stepDone {
		return next, nil, nil
	}
	ch, ep, ok := ls.choose()
	if !ok {
		end.finish()
		ls.leg.AbandonAttempt(resilience.GateNoEndpoint)
		return stepStop, nil, nil
	}
	return ls.send(ctx, a, end, ch, ep)
}

// begin returns what the attempt a holds, which is no more than its context and
// deadline at first: its record, the one allocation of an attempt besides its
// cancellation, is a child of the leg context whose Deadline is armed in place on
// the state's reused timer.
func (ls *legState) begin(ctx context.Context, a *resilience.Attempt) attemptEnd {
	u, m := ls.u, ls.u.rt.m
	cctx, cancel := context.WithCancelCause(ctx)
	rec := &attemptRecord{Context: cctx, probe: m.traceProbe}
	ls.armed.Store(&rec.dl)
	rec.dl.Init(cancel, m.clk, a.Deadline, a.Cause, ls.deadlineTimer())
	return attemptEnd{rt: u.rt, rec: rec, dl: &rec.dl, metrics: u.metrics, stripe: ls.o.Stripe, trace: ls.o.Trace, call: ls.t.Caller}
}

// slot takes the bulkhead slot of the attempt a, waiting for one within the
// attempt's context, and returns stepDone. Without one the attempt is over, and
// next is what the leg does then; full says that there was no room to wait either
// (503 RZ-UP-006), so the attempt did not run.
func (ls *legState) slot(ctx context.Context, a *resilience.Attempt, end *attemptEnd) (next step, full bool) {
	rec, b := end.rec, ls.u.rt.res.Bulkhead()
	err := b.Acquire(rec, &ls.u.res.Bulkhead) //nolint:contextcheck // rec is a context derived from ctx by begin.
	if errors.Is(err, resilience.ErrBulkheadFull) {
		end.finish()
		ls.leg.AbandonAttempt(resilience.GateBulkhead)
		return stepStop, true
	}
	// A slot granted at or after the attempt deadline, before the timer's
	// function ran (or with the cancellation), is a timeout before any
	// Endpoint as well: fire a due deadline (Fire ignores an early call)
	// and hand the slot on, so an attempt never reaches an Endpoint past
	// its deadline.
	if err == nil {
		if rec.dl.Fire(); rec.Err() == nil {
			end.slot = true
			return stepDone, false
		}
		b.Release()
		err = fmt.Errorf("resilience: waiting for a bulkhead slot: %w", context.Cause(rec)) //nolint:contextcheck // rec is a context derived from ctx by begin.
	}
	// The attempt context ended while the attempt waited for a slot: a
	// timeout before any Endpoint, or the client went away. No Phase runs on
	// one, so nothing answers in its place.
	next, _, _ = ls.onError(ctx, rec, a, err, end, false, "")
	return next, false
}

// send runs the attempt a, which has its slot, on the Endpoint ep that ch chose:
// onUpstreamRequest and the round trip.
func (ls *legState) send(ctx context.Context, a *resilience.Attempt, end *attemptEnd, ch balance.Choice, ep *epState) (step, *snapshot.UpstreamResponse, error) {
	rec, call, ask := end.rec, ls.t.Caller, ls.ws.open()
	sctx, req, gen, err := ls.prepare(ctx, a, end, ep, ask)
	switch {
	case err != nil:
		ls.leg.AbandonAttempt(resilience.GateNone)
		return stepStop, nil, err
	case gen != nil:
		ls.leg.AbandonAttempt(resilience.GateNone)
		return stepDone, ls.generated(ctx, gen, resilience.LegNotCounted), nil
	}
	if !ls.mirrored && ls.t.Step == "" && ls.o.Mirror != nil {
		// The Route's mirrors copy what the first attempt of its upstreams
		// leg sends, after the attempt's onUpstreamRequest Policies, never
		// a retry (docs/architecture/09-traffic-management-and-resilience.md
		// "Mirroring"); the sink never blocks on a mirror.
		ls.mirrored = true
		ls.o.Mirror.MirrorAttempt(req)
	}
	gc := end.gc
	if gc != nil {
		describeCall(end.span, req)
		if gc.streamed && ls.hooks != nil {
			// Its Policies see the client's messages from the first one on.
			ls.hooks.Join(ls.fleg, end.span)
		}
	}
	if call != nil {
		// What goes out holds a credential, so no later Phase gets to see it:
		// the leg keeps the request that the Policies made.
		rctx := req.Context()
		if req, err = call.Send(sctx, req); err != nil {
			closeBody(ls.fleg.Request)
			end.errType, _ = errcode.CodeOf(err)
			end.finish()
			ls.leg.AbandonAttempt(resilience.GateNone)
			return stepStop, nil, err
		}
		if req.Context() != rctx {
			req = req.WithContext(rctx) //nolint:contextcheck // rctx is a context derived from ctx by begin.
		}
	}
	tracked := ls.launch(a, end, ch, ep)
	if ls.hedgeable(a, gc, req) {
		ls.hedgeLater(ctx, end)
	}
	resp, err := ls.roundTrip(sctx, end, gc, tracked, req)
	resp, err = answered(rec, end.dl, ask, req, resp, err) //nolint:contextcheck,bodyclose // rec is a context derived from ctx by begin, and who gets resp below closes its body.
	if r := ls.raced(); r != nil {
		return ls.settle(ctx, sctx, r, a, resp, err, end, tracked, ep.identity)
	}
	if err != nil {
		return ls.onError(ctx, rec, a, err, end, tracked, ep.identity)
	}
	return ls.onResponse(ctx, sctx, a, resp, end, tracked, ep.identity)
}

// launch counts the attempt a, which goes to ep now, where it loads the Upstream
// until end ends, and reports whether the Endpoint's health follows it.
func (ls *legState) launch(a *resilience.Attempt, end *attemptEnd, ch balance.Choice, ep *epState) (tracked bool) {
	u, rt := ls.u, ls.u.rt
	if a.Number > 1 {
		u.metrics.Retries.Add(ls.o.Stripe, 1)
	}
	end.ep = ep
	ep.inflight.Add(1)
	end.pool = rt.poolFor(ep, ls.tls)
	end.start = rt.m.clk.Now()
	if j, ok := ls.view.health(ch.Index); ok {
		tracked = ls.view.hv.Begin(&ls.ha, j, end.start)
	}
	if end.gc != nil {
		end.gc.tracked = tracked
	}
	return tracked
}

// prepare makes the request of the attempt a to ep, with the handshake ask when it
// begins with one, and runs onUpstreamRequest and the signing hook on it. sctx is the
// context of the attempt's span. An attempt that does not go out is over: err says that
// its body cannot be opened, and gen is the response of a Policy in the place of the
// Upstream's.
func (ls *legState) prepare(ctx context.Context, a *resilience.Attempt, end *attemptEnd, ep *epState, ask *handshake.Request) (sctx context.Context, req *http.Request, gen *filter.Response, err error) {
	u, m, rec, call := ls.u, ls.u.rt.m, end.rec, ls.t.Caller
	var (
		body io.ReadCloser
		cl   int64
		span emit.Span
	)
	if call == nil {
		if body, cl, err = ls.openBody(); err != nil {
			// The body cannot be sent (a streamed body another reader took):
			// the attempt does not run.
			end.finish()
			return nil, nil, nil, fmt.Errorf("upstream: open the request body: %w", err)
		}
	}
	// This attempt runs: the response parked by the previous one is
	// discarded.
	ls.unpark()
	number := ls.t.Attempts + a.Number
	sctx, span = m.tracer.StartUpstream(rec, u.spanName, emit.UpstreamAttrs{Attempt: number, Endpoint: ep.identity, Step: ls.t.Step, Hedge: ls.race != nil})
	end.span = span
	if op := ls.o.Operation; op != nil {
		op.Describe(span)
	}
	rctx := ls.traced(sctx, rec)
	var gc *grpcCall
	if u.grpc {
		gc = ls.newCall(rec, a, body)
		end.gc = gc
		rctx = transport.With(rctx, &gc.Call)
	}
	if call != nil {
		req = call.Request(rctx, CallAttempt{Number: number, Span: span})
	} else {
		end.out = m.getOut()
		req = ls.newRequest(rctx, rec, end.out, ep, body, cl)
	}
	m.tracer.Inject(sctx, ls.o.Trace, req.Header)
	if ask != nil {
		ask.Write(req.Header)
	}
	*ls.fleg = filter.Leg{Upstream: u.name, Step: ls.t.Step, Attempt: number, Endpoint: ep.identity, Request: req, Body: ls.ownBody(), MaxBodyBytes: ls.t.MaxBodyBytes}
	if ls.hooks == nil {
		if call != nil {
			ls.hooks = call.Hooks(ctx)
		} else if ls.o.Hooks != nil {
			ls.hooks = ls.o.Hooks.BeginLeg(ctx, u.name, ls.t.Step)
			if ls.t.Subscription {
				gen = ls.hooks.Bodiless(sctx, ls.fleg)
			}
		}
	}
	if ls.hooks == nil {
		return sctx, req, nil, nil
	}
	if gen == nil {
		gen = ls.hooks.OnUpstreamRequest(sctx, ls.fleg)
	}
	if gen == nil {
		if r := ls.fleg.Request; r != nil && r != req {
			req = r
			if req.Context() != rctx {
				req = req.WithContext(rctx)
			}
		}
		if ask != nil {
			// What a Policy made of the handshake's own fields would only
			// fail the connection.
			ask.Write(req.Header)
		}
		// The transport-time signing hook (foundation pack section 8.12
		// rule 6) is the last step before the round trip: every signing
		// Policy signs the very request the transport sends, after every
		// onUpstreamRequest Filter of the attempt changed it, so nothing
		// changes it once signed.
		if gc != nil {
			transport.AsSent(req)
		}
		ls.fleg.Request = req
		gen = ls.hooks.Sign(sctx, ls.fleg)
	}
	if gen != nil {
		closeBody(req)
		end.status = gen.Status
		end.finish()
		return nil, nil, gen, nil
	}
	return sctx, req, nil, nil
}

// roundTrip sends req on the pool of the attempt end, whose call gc is when the
// Upstream is a grpc one, and has the leg's Caller read what it wants of the answer,
// once the Endpoint's health has its header when tracked says so. The round trip is
// Upstream I/O, out of gateway-added time.
func (ls *legState) roundTrip(ctx context.Context, end *attemptEnd, gc *grpcCall, tracked bool, req *http.Request) (*http.Response, error) {
	ex, clk := ls.o.Excluder, ls.u.rt.m.clk
	if ex != nil {
		ex.Enter(end.start)
	}
	resp, err := end.pool.send.RoundTrip(req)
	if ex != nil {
		ex.Leave(clk.Now())
	}
	end.conn = ls.conn.Swap(nil)
	if gc != nil {
		ls.waited = gc.end()
	}
	if ls.t.Caller == nil || err != nil {
		return resp, err
	}
	if tracked {
		ls.ha.Headers(clk.Now())
	}
	return ls.receive(ctx, req, resp)
}

// answered settles the round trip of an attempt whose context is actx, whose
// deadline is dl and which sent req, with the handshake ask when it asked for
// one. A response stops the attempt and leg deadlines, so a slow body is not
// cut (only the Route timeout bounds it). One that comes once actx has ended
// is no response, and the attempt fails with the reason actx ended: a server
// that sees its client leave ends the exchange its own way, net/http with an
// empty 200, and the transport may still read that while it closes the
// connection (docs/architecture/09-traffic-management-and-resilience.md
// "Deadlines"). Nor is a 101 that does not answer ask (switched), or an answer
// of success to the handshake of a subscription, such as the page that a service
// shows a browser: the request that it answers was never made.
func answered(actx context.Context, dl *resilience.Deadline, ask *handshake.Request, req *http.Request, resp *http.Response, err error) (*http.Response, error) {
	if err != nil {
		return nil, err
	}
	dl.Stop()
	if actx.Err() != nil {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("upstream: the attempt ended before its response: %w", context.Cause(actx))
	}
	switch {
	case resp.StatusCode == http.StatusSwitchingProtocols:
		if err := switched(ask, req, resp); err != nil {
			return nil, err
		}
	case resp.StatusCode/100 == 2 && ask != nil && ask.Protocol == handshake.GraphQL:
		_ = resp.Body.Close()
		return nil, errNoSocket
	default:
	}
	return resp, nil
}

// traced returns the request context of the attempt whose span context is
// sctx, with the attempt's ClientTrace hooks: GotConn, and, on a plain
// upstreams leg whose Outbound relays Early Hints, the Got1xxResponse that
// relays each 103 with the token the attempt takes now
// (attemptRecord.got1xx). The pooled hook set serves an attempt without
// the relay; the relay's hook set is rec's own. When the span added
// nothing to the attempt context and no ClientTrace is there already, the
// attempt context itself answers httptrace's key (attemptRecord.Value);
// otherwise httptrace.WithClientTrace composes the hooks into sctx, on a
// hook set of the attempt's own, since composing writes into it.
func (ls *legState) traced(sctx context.Context, rec *attemptRecord) context.Context {
	t := &ls.trace
	if h := ls.o.Hints; h != nil && ls.t.Step == "" {
		rec.hints, rec.token = h, h.HintsToken()
		rec.trace = httptrace.ClientTrace{GotConn: ls.trace.GotConn, Got1xxResponse: rec.got1xx}
		t = &rec.trace
	}
	if sctx == context.Context(rec) && httptrace.ContextClientTrace(rec.Context) == nil {
		rec.tr = t
		return rec
	}
	if t == &ls.trace {
		t = &httptrace.ClientTrace{GotConn: ls.gotConn}
	}
	return httptrace.WithClientTrace(sctx, t)
}

// got1xx relays a 103 Early Hints response the attempt received to the
// client before the final response (docs/architecture/03-data-plane.md
// "Upstream layer"); every other 1xx response stays on its hop. It runs on
// a transport goroutine, possibly after the attempt ended, which is why
// the relay checks the token it was given; it never fails the attempt.
func (r *attemptRecord) got1xx(code int, h textproto.MIMEHeader) error {
	if code == http.StatusEarlyHints {
		r.hints.RelayHints(r.token, http.Header(h))
	}
	return nil
}

// choose picks the attempt's Endpoint with the per-attempt view, which later
// attempts avoid; false when the set is empty (503 RZ-UP-008).
func (ls *legState) choose() (ch balance.Choice, ep *epState, ok bool) {
	u := ls.u
	set := u.bal.bal.Load()
	tab, _ := set.Payload().(*table)
	if tab == nil || set.Len() == 0 {
		return balance.Choice{}, nil, false
	}
	ls.view = attemptView{tab: tab, hv: u.rt.tracker.View(ls.now()), tried: ls.tried, maxConns: u.res.Bulkhead.MaxConnections, hedge: ls.race != nil}
	src := u.rt.m.rand
	var err error
	if ls.random {
		ch, err = set.SelectRandom(src, &ls.view)
	} else {
		ch, err = set.Select(ls.key, src, &ls.view)
	}
	if err != nil {
		return balance.Choice{}, nil, false
	}
	ep = tab.eps[ch.Index].st
	ls.tried = append(ls.tried, ep.identity)
	return ch, ep, true
}

// openBody opens the request body for one attempt; a handshake has none.
func (ls *legState) openBody() (io.ReadCloser, int64, error) {
	b := ls.body
	if b == nil || ls.ws != nil {
		return http.NoBody, 0, nil
	}
	rc, err := b.Open()
	if err != nil {
		return nil, 0, err
	}
	if rc == http.NoBody {
		return rc, 0, nil
	}
	return rc, b.ContentLength(), nil
}

// ownBody returns the body of a request that the Node has worded itself
// (snapshot.Outbound.Own), and nil for the client's.
func (ls *legState) ownBody() []byte {
	switch b := ls.o.Body; {
	case !ls.o.Own:
		return nil
	case b == nil || ls.ws != nil || b.Buffered() == nil:
		return []byte{}
	default:
		return b.Buffered()
	}
}

// replayable reports whether another attempt can send the body.
func (ls *legState) replayable() bool { return ls.body == nil || ls.body.Replayable() }

// bodyOver reports whether an attempt ended because the client body passed
// limits.maxRequestBodyBytes while it was sent: the body reader's
// filter.ErrTooLarge, which a transport may return wrapped or replace, or
// the body's own record of it (body.Request.Exceeded).
func (ls *legState) bodyOver(err error) bool {
	if errors.Is(err, filter.ErrTooLarge) {
		return true
	}
	ex, ok := ls.body.(interface{ Exceeded() bool })
	return ok && ex.Exceeded()
}

// bodyBroken reports whether an attempt ended because reading the client
// body failed while it was sent (body.Request.Broken): its framing broke,
// it ended short of its declared length or its read deadline passed.
func (ls *legState) bodyBroken() bool {
	b, ok := ls.body.(interface{ Broken() bool })
	return ok && b.Broken()
}

// onError handles an attempt that ended without response headers: unless the
// Upstream had no part in that (blameless), judgeError and retryOn decide.
func (ls *legState) onError(ctx, actx context.Context, a *resilience.Attempt, err error, end *attemptEnd, tracked bool, endpoint string) (step, *snapshot.UpstreamResponse, error) {
	if ls.blameless(actx, err, end, tracked, endpoint) {
		return stepStop, nil, nil
	}
	v, in, replace := ls.judgeError(ctx, actx, a, err, end, tracked, endpoint)
	if replace != nil {
		return stepDone, ls.replaced(ctx, replace), nil
	}
	sent := endpoint != ""
	next := ls.next(in, v, sent)
	if call := ls.t.Caller; call != nil && sent {
		call.Done(next == stepRetry)
		end.endSpan()
	}
	return next, nil, nil
}

// blameless ends an attempt that the Upstream had no part in the end of, and reports
// whether it is one: nobody judges it, and no other one follows.
func (ls *legState) blameless(actx context.Context, err error, end *attemptEnd, tracked bool, endpoint string) bool {
	call := ls.t.Caller
	if call == nil && ls.bodyOver(err) {
		// The streamed client body passed limits.maxRequestBodyBytes while
		// the attempt sent it: the attempt ends without retry and counts as
		// no Upstream failure, in neither the breaker nor passive ejection;
		// the leg fails with 413 RZ-RT-003
		// (docs/architecture/03-data-plane.md "Streaming").
		if tracked {
			ls.ha.Cancel()
		}
		end.finish()
		ls.over, ls.cause, ls.endpoint = true, err, endpoint
		return true
	}
	if call == nil && ls.bodyBroken() {
		// Reading the client body failed while the attempt sent it: the
		// client's fault, so the attempt ends without retry (the body is
		// spent) and counts as no Upstream failure, in neither the
		// breaker nor passive ejection; the request aborts.
		if tracked {
			ls.ha.Cancel()
		}
		end.finish()
		ls.broken, ls.cause, ls.endpoint = true, err, endpoint
		return true
	}
	if resilience.Canceled(actx) || ls.waited && actx.Err() != nil {
		// The client went away or a sibling step canceled the leg, or the Route
		// deadline passed before the client of a streamed call gave the Upstream
		// anything to answer: no Upstream failure, so no failureWhen, ejection,
		// count or retry.
		kind, _ := classify(actx, err)
		end.errType = kind.String()
		if tracked {
			ls.ha.Cancel()
		}
		end.finish()
		ls.canceled, ls.cause, ls.kind = true, err, resilience.KindTimeout
		return true
	}
	return false
}

// judgeError ends an attempt that the Upstream gave no response headers, and has the
// Endpoint's health and the Phases of the leg judge it. An attempt that was sent (it
// has an Endpoint) runs onUpstreamResponseHeaders too, with no response and its error
// kind, on the leg's context (the attempt's has ended) under the attempt's span, which
// ends after the Phase: a Filter may ask for a retry, which retryOn then does not
// decide (Provider Fallback), or fail closed, which ends the leg with replace. v is
// what retryOn is asked over, and in the rest of what decides on a retry.
func (ls *legState) judgeError(ctx, actx context.Context, a *resilience.Attempt, err error, end *attemptEnd, tracked bool, endpoint string) (v *expr.Vars, in resilience.RetryInput, replace *filter.Response) {
	u, call := ls.u, ls.t.Caller
	kind, cause := classify(actx, err)
	end.errType = kind.String()
	v = ls.legVars(ls.t.Attempts+a.Number, nil, kind, endpoint)
	failed := ls.failureWhen(v)
	if tracked {
		ls.ha.End(ls.now(), health.Outcome{Failed: failed, Cause: cause, Passive: u.passive, Stripe: ls.o.Stripe})
	}
	u.metrics.Attempts.Inc(ls.o.Stripe, 0, int(kind))
	// Upstream-scoped Policies are children of their attempt's span
	// (docs/architecture/10-observability.md "Span model"), so the span of
	// a sent attempt stays open through its onUpstreamResponseHeaders, and
	// until a Caller is done with it, while the rest of the attempt ends now.
	sent := endpoint != ""
	headersPhase := sent && ls.hooks != nil
	if end.leave(); !headersPhase && (!sent || call == nil) {
		end.endSpan()
	}
	ls.endpoint, ls.kind, ls.failed, ls.responded, ls.cause = endpoint, kind, failed, false, err
	if sent && call != nil {
		call.Fail(kind, err)
	}
	in = resilience.RetryInput{Replayable: ls.replayable()}
	if headersPhase {
		ls.fleg.Response, ls.fleg.ErrorKind = nil, kind.String()
		in.FilterRetry, replace = ls.hooks.OnUpstreamResponseHeaders(u.rt.m.tracer.ContextWithSpan(ctx, end.span), ls.fleg)
		if call == nil || replace != nil {
			end.endSpan()
		}
	}
	return v, in, replace
}

// replaced ends the leg with the response of a failed onUpstreamResponseHeaders Phase
// (502 RZ-RT-012), which is final: no retry. The breaker counts the attempt all the same.
func (ls *legState) replaced(ctx context.Context, replace *filter.Response) *snapshot.UpstreamResponse {
	return ls.generated(ctx, replace, ls.breakerResult(ls.leg.Outcome(ls.responded, ls.kind)))
}

// next decides what follows an attempt whose activation is v. retryOn is not
// asked when a Policy asked for a retry, nor when the Caller of an attempt
// that was sent allows none.
func (ls *legState) next(in resilience.RetryInput, v *expr.Vars, sent bool) step {
	if c := ls.t.Caller; c != nil && sent && !c.Retry(in.FilterRetry) {
		return stepStop
	}
	if !in.FilterRetry {
		in.RetryOn = ls.retryOn(v)
	}
	return ls.decide(in)
}

// breakerResult returns how the leg, ending with o, counts for the
// breaker: a connect error counts only while most Endpoints are ejected
// (resilience.BreakerResult), so their count is read for it alone.
func (ls *legState) breakerResult(o resilience.Outcome) resilience.LegResult {
	ejected, total := 0, 0
	if !o.Responded && o.Kind == resilience.KindConnect && o.Attempts > 0 {
		healthy, n := ls.u.rt.tracker.Healthy(ls.now())
		ejected, total = n-healthy, n
	}
	return resilience.BreakerResult(ls.failed, o, ejected, total)
}

// onResponse handles an attempt that got response headers in time
// (answered).
func (ls *legState) onResponse(ctx, sctx context.Context, a *resilience.Attempt, resp *http.Response, end *attemptEnd, tracked bool, endpoint string) (step, *snapshot.UpstreamResponse, error) {
	v, in, replace := ls.judgeResponse(sctx, a, resp, end, tracked, endpoint)
	if replace != nil {
		return stepDone, ls.replaced(ctx, replace), nil
	}
	if ls.dialing != nil {
		return ls.onAnswer(ctx, resp, end, v, in)
	}
	next := ls.next(in, v, true)
	if call := ls.t.Caller; call != nil {
		if !call.Done(next == stepRetry) {
			end.finish()
			return next, nil, nil
		}
		return stepDone, ls.final(ctx, resp, end.hand()), nil
	}
	return ls.respond(ctx, resp, end, next)
}

// judgeResponse has the Endpoint's health and the Phases of the leg judge the response
// resp of an attempt. v and in are as in judgeError; with replace, the response of a
// failed Phase, the attempt is over.
func (ls *legState) judgeResponse(sctx context.Context, a *resilience.Attempt, resp *http.Response, end *attemptEnd, tracked bool, endpoint string) (v *expr.Vars, in resilience.RetryInput, replace *filter.Response) {
	u := ls.u
	now := ls.now()
	if tracked {
		ls.ha.Headers(now)
	}
	// A Connection option names hop-by-hop fields of the whole response
	// (RFC 9110 section 7.6.1): the declared trailer fields it names go
	// with the header fields now, and the body drops the undeclared ones
	// net/http adds at its end (finalBody.Trailer).
	end.connOpts = resp.Header["Connection"]
	httpfield.StripHopByHop(resp.Header, httpfield.TowardClient)
	httpfield.StripNamed(resp.Trailer, end.connOpts)
	end.status = resp.StatusCode
	if u.grpc {
		// The status of a stream comes behind its messages (finalBody.Read).
		describeStatus(end.span, resp.Header)
		describeStatus(end.span, resp.Trailer)
	}
	v = ls.legVars(ls.t.Attempts+a.Number, resp, resilience.KindNone, endpoint)
	failed := ls.failureWhen(v)
	if tracked {
		ls.ha.End(now, health.Outcome{Failed: failed, Passive: u.passive, Stripe: ls.o.Stripe})
	}
	u.metrics.Attempts.Inc(ls.o.Stripe, resp.StatusCode, emit.ErrNone)
	ls.endpoint, ls.kind, ls.failed, ls.responded, ls.cause = endpoint, resilience.KindNone, failed, true, nil
	ls.fleg.Response = resp
	filterRetry := false
	if ls.hooks != nil {
		filterRetry, replace = ls.hooks.OnUpstreamResponseHeaders(sctx, ls.fleg)
	}
	if replace != nil {
		_ = resp.Body.Close()
		end.finish()
		end.recycle()
		return v, in, replace
	}
	return v, resilience.RetryInput{FilterRetry: filterRetry, Replayable: ls.replayable(), RetryAfter: resp.Header.Get("Retry-After")}, nil
}

// respond goes on with resp, the response of the attempt end, as next says: it is the
// leg's, or that of a retry which has not run yet.
func (ls *legState) respond(ctx context.Context, resp *http.Response, end *attemptEnd, next step) (step, *snapshot.UpstreamResponse, error) {
	if next == stepRetry {
		// The slot and the in-flight count go now; the body is drained
		// once the retry attempt runs, or returned if it cannot start.
		end.release()
		ls.park = parked{resp: resp, end: end.hand(), fleg: *ls.fleg}
		return stepRetry, nil, nil
	}
	return stepDone, ls.final(ctx, resp, end.hand()), nil
}

// decide applies the retry rule and counts a retry the budget refused.
func (ls *legState) decide(in resilience.RetryInput) step {
	if f := ls.dialing; f != nil {
		// Each of those who wait for the connection decides on the same, with a
		// retryOn of its own.
		f.in = in
	}
	dec := ls.leg.Decide(in)
	if dec.Reason == resilience.ReasonBudget {
		ls.u.metrics.RetryBudgetExhausted.Add(ls.o.Stripe, 1)
	}
	if !dec.Retry {
		return stepStop
	}
	ls.delay = dec.Delay
	return stepRetry
}

// final returns the leg's response: the breaker counts the leg, and answer
// does the rest. The body keeps the attempt open until it is closed or read
// to the end, or a panic says that nobody will.
func (ls *legState) final(ctx context.Context, resp *http.Response, end attemptEnd) *snapshot.UpstreamResponse {
	if b, ok := resp.Body.(*switchedBody); ok {
		return ls.hold(ctx, resp, b, end)
	}
	o := ls.leg.Outcome(true, resilience.KindNone)
	ls.leg.End(resilience.BreakerResult(ls.failed, o, 0, 0))
	rec := end.rec
	fb := &rec.body
	fb.rc, fb.resp, fb.end, fb.clk, fb.grpc = resp.Body, resp, end, ls.u.rt.m.clk, ls.u.grpc
	if ls.t.Caller == nil {
		// The Caller's response reads the Upstream's body through receive.
		fb.ex = ls.o.Excluder
	}
	fb.empty = !fb.grpc && !contentAllowed(rec.req.Method, resp.StatusCode)
	// A grpc Upstream's end of a stream is its own word: transport.Pool gives
	// io.EOF for nothing else.
	fb.sized = fb.empty || fb.grpc || resp.ContentLength >= 0 || resp.Body == http.NoBody
	resp.Body = fb
	returned := false
	defer func() {
		if !returned {
			fb.end.phase = false
			_ = fb.Close()
			fb.end.endSpan()
		}
	}()
	r := ls.answer(ctx, resp, fb, o.Attempts)
	returned = true
	return r
}

// answer makes the leg's response of resp, whose body is fb:
// onUpstreamResponseBody runs, and the leg's hooks end unless a Policy waits
// for the messages of the response (keep).
func (ls *legState) answer(ctx context.Context, resp *http.Response, fb *finalBody, attempts int) *snapshot.UpstreamResponse {
	u, rec := ls.u, fb.end.rec
	ls.fleg.Response = resp
	var replace *filter.Response
	if ls.hooks != nil && !ls.t.Subscription && ls.admitted(resp) {
		// The body Phase runs on the leg context, since reading the body to
		// its end finishes the attempt and cancels the attempt context,
		// under the attempt's span, which stays open until the Phase ends:
		// upstream-scoped Policies are children of their attempt's span
		// (docs/architecture/10-observability.md "Span model"). The body is
		// read on this goroutine only until the leg returns.
		fb.end.phase = true
		replace = ls.hooks.OnUpstreamResponseBody(u.rt.m.tracer.ContextWithSpan(ctx, fb.end.span), ls.fleg)
		if fb.end.phase = false; fb.done.Load() {
			fb.end.endSpan()
		}
	}
	if replace != nil {
		_ = fb.Close()
		ls.endHooks(ctx)
		rec.resp = snapshot.UpstreamResponse{Status: replace.Status, Generated: replace, Upstream: u.name, Endpoint: ls.endpoint, Attempts: attempts}
		return &rec.resp
	}
	r := ls.fleg.Response
	if r == nil {
		r = resp
	}
	var body io.ReadCloser = fb
	if r.Body != fb {
		// A body Phase replaced the body: closing the replacement also ends
		// the attempt, if the Phase did not.
		body = &joinedBody{ReadCloser: r.Body, attempt: fb}
	}
	kept := ls.keep(&fb.end, fb)
	if kept != nil {
		// Closing the body ends a leg that nobody else did.
		fb.endLeg = func() { kept.End(ctx) }
	}
	ls.endHooks(ctx)
	rec.resp = snapshot.UpstreamResponse{
		Status:   r.StatusCode,
		Header:   r.Header,
		Trailer:  r.Trailer,
		Body:     body,
		Leg:      kept,
		Upstream: u.name,
		Endpoint: ls.endpoint,
		Attempts: attempts,
	}
	return &rec.resp
}

// admitted reports whether the request takes in the response of a plain leg
// (Outbound.Admit). onUpstreamResponseBody does not run on one it does not.
func (ls *legState) admitted(resp *http.Response) bool {
	admit := ls.o.Admit
	return admit == nil || ls.t.Step != "" || admit(resp.StatusCode, resp.Header)
}

// keep hands the leg on when a Policy of it subscribes to onChunk, and
// returns nil when none does. Whoever reads the response's messages ends the
// leg, and with it the span of its last attempt, end: the onChunk spans are
// its children. fb is the body of the response, nil for a connection.
func (ls *legState) keep(end *attemptEnd, fb *finalBody) *snapshot.LegStream {
	if ls.hooks == nil || !ls.hooks.Keep(ls.fleg, end.span) {
		return nil
	}
	ended := *end
	end.span = nil
	kept := snapshot.NewLegStream(ls.hooks, func() {
		if fb != nil {
			fb.describe(ended.span)
		}
		ended.endSpan()
	})
	ls.hooks = nil
	return kept
}

// generated ends the leg with a leg Filter's response.
func (ls *legState) generated(ctx context.Context, gen *filter.Response, result resilience.LegResult) *snapshot.UpstreamResponse {
	attempts := ls.leg.Attempts()
	ls.leg.End(result)
	ls.endHooks(ctx)
	return &snapshot.UpstreamResponse{Status: gen.Status, Generated: gen, Upstream: ls.u.name, Endpoint: ls.endpoint, Attempts: attempts}
}

// end finishes a leg whose loop stopped: a parked response is returned
// unchanged (its retry could not start); otherwise the leg fails with the
// code selection rule's code.
func (ls *legState) end(ctx context.Context) (*snapshot.UpstreamResponse, error) {
	if p := ls.park; p.resp != nil {
		ls.park = parked{}
		*ls.fleg = p.fleg
		return ls.final(ctx, p.resp, p.end), nil
	}
	u := ls.u
	if ls.over {
		attempts := ls.leg.Attempts()
		ls.leg.End(resilience.LegNotCounted)
		ls.endHooks(ctx)
		return nil, &LegError{Upstream: u.name, Endpoint: ls.endpoint, Attempts: attempts, Err: errcode.Wrap(codeRequestTooLarge, ls.cause)}
	}
	if ls.broken {
		attempts := ls.leg.Attempts()
		ls.leg.End(resilience.LegNotCounted)
		ls.endHooks(ctx)
		err := ErrClientBody
		if ls.cause != nil {
			err = fmt.Errorf("%w: %w", ErrClientBody, ls.cause)
		}
		return nil, &LegError{Upstream: u.name, Endpoint: ls.endpoint, Attempts: attempts, Err: err}
	}
	if ls.canceled {
		attempts := ls.leg.Attempts()
		ls.leg.End(resilience.LegNotCounted)
		ls.endHooks(ctx)
		err := resilience.Outcome{Kind: resilience.KindTimeout, Attempts: max(attempts, 1)}.Err(ls.cause)
		return nil, &LegError{Upstream: u.name, Endpoint: ls.endpoint, Attempts: attempts, Kind: resilience.KindTimeout, Err: err}
	}
	o := ls.leg.Outcome(ls.responded, ls.kind)
	ls.leg.End(ls.breakerResult(o))
	ls.endHooks(ctx)
	err := o.Err(ls.cause)
	if o.Responded {
		// Only a Caller leaves a response behind that the leg does not return.
		err = ErrUnanswered
	}
	return nil, &LegError{Upstream: u.name, Endpoint: ls.endpoint, Attempts: o.Attempts, Kind: o.Kind, Err: err}
}

// endHooks ends the leg's Phases once, unless they are a Caller's.
func (ls *legState) endHooks(ctx context.Context) {
	if ls.hooks != nil && ls.t.Caller == nil {
		ls.hooks.End(ctx)
	}
	ls.hooks = nil
}

// unpark discards the parked response.
func (ls *legState) unpark() {
	if p := &ls.park; p.resp != nil {
		ls.discard(p.resp, &p.end, ls.leg.Deadline())
		ls.park = parked{}
	}
}

// discard drains and closes resp, which nobody gets, and ends its attempt, end: up to
// resilience.RetryDrainBytes of its body, by the leg deadline, so an HTTP/1.1
// connection can be reused. That of a 101 cannot, and is closed at once.
func (ls *legState) discard(resp *http.Response, end *attemptEnd, deadline time.Time) {
	if _, ok := resp.Body.(*switchedBody); !ok {
		ls.drain(resp.Body, end.dl, deadline)
	}
	_ = resp.Body.Close()
	end.finish()
	end.recycle()
}

// drain reads what it may of body, the response body of the attempt that dl ends, by
// deadline.
func (ls *legState) drain(body io.Reader, dl *resilience.Deadline, deadline time.Time) {
	clk := ls.u.rt.m.clk
	var t clock.Timer
	if !deadline.IsZero() && dl != nil {
		t = clk.AfterFuncAt(deadline, dl.Cancel)
	}
	// The drain reads the Upstream: out of gateway-added time.
	ex := ls.o.Excluder
	if ex != nil {
		ex.Enter(clk.Now())
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, resilience.RetryDrainBytes))
	if ex != nil {
		ex.Leave(clk.Now())
	}
	if t != nil {
		t.Stop()
	}
}

// legVars returns the leg activation of retryOn and failureWhen: the
// client request (without body) with the method that the leg sends, the
// response or the error, the attempt and the upstream (name and Endpoint).
//
// The method is the leg's own, since both fields ask what may be sent again: a
// composition step, or the Node itself, may make a POST of a client's GET. A
// transcoded request is still the one that the client sent, in another protocol,
// so its method stays the client's
// (docs/architecture/09-traffic-management-and-resilience.md "Retries").
func (ls *legState) legVars(attempt int, resp *http.Response, kind resilience.Kind, endpoint string) *expr.Vars {
	v := &ls.vars
	if ls.base != nil {
		*v = *ls.base
	} else {
		*v = expr.Vars{}
	}
	if r := v.Request; r == nil || r.Method != ls.asked {
		ls.req = expr.Request{Method: ls.asked}
		if r != nil {
			ls.req.Scheme, ls.req.Host, ls.req.Path, ls.req.PathParams, ls.req.Header = r.Scheme, r.Host, r.Path, r.PathParams, r.Header
			ls.req.SetRawQuery(r.RawQuery())
		}
		v.Request = &ls.req
	}
	v.Response, v.Error = nil, nil
	if resp != nil {
		ls.resp = expr.Response{Status: resp.StatusCode, Header: resp.Header}
		v.Response = &ls.resp
	} else {
		ls.errv = expr.AttemptError{Kind: kind.String()}
		v.Error = &ls.errv
	}
	v.Attempt = attempt
	ls.upv = expr.Upstream{Name: ls.u.name, Endpoint: endpoint}
	v.Upstream = &ls.upv
	return v
}

// failureWhen evaluates circuitBreaker.failureWhen; a runtime error counts
// as a failure and in ruralz_upstream_cel_errors_total.
func (ls *legState) failureWhen(v *expr.Vars) bool {
	failed, err := resilience.EvalFailureWhen(ls.u.res.Breaker.FailureWhen, v)
	if err != nil {
		ls.u.metrics.CELErrors[emit.CELFailureWhen].Add(ls.o.Stripe, 1)
	}
	return failed
}

// retryOn evaluates retries.retryOn; a runtime error means no retry and
// counts in ruralz_upstream_cel_errors_total.
func (ls *legState) retryOn(v *expr.Vars) bool {
	ok, err := resilience.EvalRetryOn(ls.u.res.Retry.RetryOn, v)
	if err != nil {
		ls.u.metrics.CELErrors[emit.CELRetryOn].Add(ls.o.Stripe, 1)
	}
	return ok
}

// now reads the clock.
func (ls *legState) now() time.Time { return ls.u.rt.m.clk.Now() }

// closeBody closes the body of a request that was not sent.
func closeBody(r *http.Request) {
	if r.Body != nil {
		_ = r.Body.Close()
	}
}

// attemptRecord is the one allocation of an attempt besides its
// cancellation, everything of it that outlives the leg or that net/http
// may still read: the attempt context (it embeds the context.Context of
// context.WithCancelCause, so net/http's own contexts register with it
// directly), its Deadline, the outgoing request and its URL, and, when it
// is the leg's response, the body wrapper and the result. An attempt that
// relays Early Hints also keeps its hook set here, with the relay and the
// token it took, so a 1xx that arrives after the leg's pooled state was
// reused still names this attempt.
type attemptRecord struct {
	context.Context
	// tr is the hook set the context answers httptrace's key with; nil
	// answers through the embedded context.
	tr *httptrace.ClientTrace
	// probe tells httptrace's key from others (Manager.traceProbe).
	probe context.Context
	dl    resilience.Deadline
	req   http.Request
	url   url.URL
	body  finalBody
	resp  snapshot.UpstreamResponse
	trace httptrace.ClientTrace
	hints snapshot.EarlyHints
	token uint64
}

// Value answers httptrace's client trace key with the attempt's hook set,
// so the attempt needs no context.WithValue for it, and every other key
// through the embedded context: the cancellation keys reach the embedded
// cancel context, which net/http's contexts then register with.
func (r *attemptRecord) Value(key any) any {
	if r.tr != nil && r.probe.Value(key) != nil {
		return r.tr
	}
	return r.Context.Value(key)
}

// attemptEnd is what an attempt holds until it ends: the bulkhead slot,
// the Endpoint's in-flight count, the connection count, the span and the
// attempt context.
type attemptEnd struct {
	rt   *runtime
	rec  *attemptRecord
	ep   *epState
	pool *pool
	conn *trackedConn
	span emit.Span
	dl   *resilience.Deadline
	// out is the request's pooled header, returned by recycle once the
	// response body was closed.
	out     *outHeader
	metrics *emit.UpstreamMetrics
	// trace is the request's sampling decision: a sampled request's
	// duration carries an exemplar (trace ID, server span ID).
	trace   *emit.Decision
	stripe  emit.Stripe
	start   time.Time
	status  int
	errType string
	// call is the Caller of the leg, which ends the span itself.
	call Caller
	slot bool
	// phase says that a Phase runs under the span, which outlives the rest of
	// the attempt for that.
	phase bool
	// shared is set for a connection that many sessions share, which counts for
	// the balancer by those (epState.shared).
	shared bool
	// connOpts holds the response's Connection field values, read before the
	// header strip: they name hop-by-hop fields of its trailer section
	// too, which net/http completes only as the body ends.
	connOpts []string
	// gc is the call of an attempt to a grpc Upstream, whose goodbye takes over what
	// loads the Upstream (part).
	gc *grpcCall
}

// release returns the bulkhead slot and the Endpoint's in-flight count:
// the attempt no longer loads the Upstream.
func (e *attemptEnd) release() {
	if e.slot {
		e.rt.res.Bulkhead().Release()
		e.slot = false
	}
	if e.ep != nil {
		if e.shared {
			e.ep.shared.Add(-1)
			e.shared = false
		}
		e.ep.inflight.Add(-1)
		e.ep = nil
	}
}

// hand hands over what the attempt still holds, to an owner that ends it.
func (e *attemptEnd) hand() attemptEnd {
	held := *e
	*e = attemptEnd{}
	return held
}

// finish ends the attempt: what leave ends, and the span, unless a Phase runs
// under that.
func (e *attemptEnd) finish() {
	if e.leave(); !e.phase {
		e.endSpan()
	}
}

// part leaves the bulkhead slot, the Endpoint's in-flight count, the connection count
// and the pool to the goodbye of a grpc Upstream, if there is one. The transport is done
// with the call by now, so there will be none later.
func (e *attemptEnd) part() {
	if e.gc == nil {
		return
	}
	bye := e.gc.Goodbye()
	e.gc = nil
	if bye == nil {
		return
	}
	held := &attemptEnd{rt: e.rt, ep: e.ep, pool: e.pool, conn: e.conn, slot: e.slot, shared: e.shared}
	e.ep, e.pool, e.conn, e.slot, e.shared = nil, nil, nil, false, false
	bye.After(held.leave)
}

// leave ends all of the attempt but its span: release, the connection's count, the
// attempt context and the pool, and then the attempt duration (connect to last byte).
// The goodbye of the Upstream keeps what loads that (part).
func (e *attemptEnd) leave() {
	e.part()
	e.release()
	if e.conn != nil {
		e.conn.end()
		e.conn = nil
	}
	if e.dl != nil {
		e.dl.Cancel()
		e.dl = nil
	}
	if e.pool != nil {
		e.pool.done()
		e.pool = nil
	}
	if !e.start.IsZero() {
		now := e.rt.m.clk.Now()
		d := uint64(max(now.Sub(e.start), 0))
		if t := e.trace; t != nil && t.Sampled {
			e.metrics.AttemptDuration.RecordExemplar(e.stripe, d, emit.Exemplar{TraceID: t.TraceID, SpanID: t.ServerSpanID, Time: now})
		} else {
			e.metrics.AttemptDuration.Record(e.stripe, d)
		}
		e.start = time.Time{}
	}
}

// recycle returns the request's header to the pool once the caller closed
// the attempt's response body, after which net/http no longer reads the
// request (http.RoundTripper). An attempt without a response never calls
// it: a transport may still write the request then.
func (e *attemptEnd) recycle() {
	if e.out != nil {
		e.rt.m.putOut(e.out)
		e.out = nil
	}
}

// endSpan ends the attempt's span, unless it has ended: a leg Phase may keep it
// open past the rest of the attempt. That of a leg with a Caller goes to it.
func (e *attemptEnd) endSpan() {
	s := e.span
	e.span = nil
	switch {
	case s == nil:
	case e.call != nil:
		e.call.Ended(s, e.status, e.errType)
	default:
		s.End(e.status, "", e.errType)
	}
}

// contentAllowed reports whether a response with status to a request with
// method may have content (RFC 9110 section 6.4.1).
func contentAllowed(method string, status int) bool {
	return method != http.MethodHead && status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}

// finalBody is the body of the leg's response. The attempt ends when it is
// closed or read to its end (or fails), whichever is first: the bulkhead
// slot is held for the whole response, streaming included.
type finalBody struct {
	rc io.ReadCloser
	// resp is the leg's response, whose Trailer net/http completes as the
	// body ends.
	resp *http.Response
	end  attemptEnd
	// ex marks each read out of gateway-added time (Outbound.Excluder);
	// nil marks nothing.
	ex   emit.Excluder
	clk  clock.Clock
	done atomic.Bool
	// closed is set by the first Close, which recycles the request's
	// header.
	closed atomic.Bool
	// empty reports a response that cannot have content (contentAllowed).
	empty bool
	// sized reports a body whose end is known before it comes: one of a
	// declared length, or none.
	sized bool
	// cut is the error of a body that was cut off (cutOff).
	cut error
	// grpc reports a response of a grpc Upstream, and trailer holds its trailer
	// section once the body was read to its end: whoever ends the span then may
	// be another goroutine than the one that read.
	grpc    bool
	trailer atomic.Pointer[http.Header]
	// endLeg ends a leg that outlived its attempts (legState.keep); nil for
	// one that did not.
	endLeg func()
}

var _ stream.Interrupter = (*finalBody)(nil)

// Read reads the response body, as Upstream I/O; the first error (io.EOF
// included) ends the attempt. The end of a body that was cut off is an
// error, never io.EOF. A response that cannot have content ends at once:
// its Content-Length is that of the content another request would have got,
// which net/http's HTTP/2 client waits for in vain.
func (b *finalBody) Read(p []byte) (int, error) {
	if b.empty {
		b.finish()
		return 0, io.EOF
	}
	if b.ex != nil {
		b.ex.Enter(b.clk.Now())
	}
	n, err := b.rc.Read(p)
	if b.ex != nil {
		b.ex.Leave(b.clk.Now())
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			if cut := b.cutOff(); cut != nil {
				err = cut
			}
			// net/http has completed the trailer section: drop the
			// undeclared fields the response's Connection field names.
			httpfield.StripNamed(b.resp.Trailer, b.end.connOpts)
			b.trailer.Store(&b.resp.Trailer)
		}
		b.finish()
	}
	return n, err
}

// cutOff returns, at the body's end, why the body is not whole, nil for a
// whole one: the attempt's context had ended by then, because the Route
// deadline passed or the client left, and the response declared no length.
// A server that sees its client leave ends such a body as if it were
// complete, and the transport may still read that end while it closes the
// connection, so only the context tells the two apart
// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines").
func (b *finalBody) cutOff() error {
	// The end of the attempt ends its context too.
	if b.cut == nil && !b.sized && !b.done.Load() && b.end.rec.Err() != nil {
		b.cut = fmt.Errorf("upstream: the response body was cut off: %w", context.Cause(b.end.rec))
	}
	return b.cut
}

// Close closes the response body and ends the attempt; the first Close also
// ends a leg that waited for the body's messages, and then recycles the
// request's header, which neither net/http nor a Policy reads any more.
func (b *finalBody) Close() error {
	err := b.rc.Close()
	b.finish()
	if b.closed.CompareAndSwap(false, true) {
		if b.endLeg != nil {
			b.endLeg()
		}
		b.end.recycle()
	}
	return err
}

// Interrupt implements stream.Interrupter: the end of the attempt's context
// fails the read in progress and every later one.
func (b *finalBody) Interrupt() { b.end.rec.dl.Cancel() }

// finish ends the attempt once.
func (b *finalBody) finish() {
	if b.done.CompareAndSwap(false, true) {
		b.describe(b.end.span)
		b.end.finish()
	}
}

// describe gives s the status that a grpc Upstream ended its stream with.
func (b *finalBody) describe(s emit.Span) {
	if t := b.trailer.Load(); b.grpc && s != nil && t != nil {
		describeStatus(s, *t)
	}
}

// Trailer returns the trailer section of the leg's response as it stands:
// complete once the body was read to its end, fields the response did not
// declare included, since net/http adds those only then, without the
// fields the response's Connection field names. Read it on the goroutine
// that read the body.
func (b *finalBody) Trailer() http.Header {
	httpfield.StripNamed(b.resp.Trailer, b.end.connOpts)
	return b.resp.Trailer
}

// joinedBody is a body a body Phase put in place of the Upstream's; its
// Close also ends the attempt.
type joinedBody struct {
	io.ReadCloser
	attempt *finalBody
}

var _ stream.Interrupter = (*joinedBody)(nil)

// Close closes the replacement and ends the attempt.
func (b *joinedBody) Close() error {
	err := b.ReadCloser.Close()
	_ = b.attempt.Close()
	return err
}

// Interrupt implements stream.Interrupter for a replacement that reads the
// Upstream's body.
func (b *joinedBody) Interrupt() { b.attempt.Interrupt() }

// Trailer returns the trailer section of the Upstream's response
// (finalBody.Trailer).
func (b *joinedBody) Trailer() http.Header { return b.attempt.Trailer() }
