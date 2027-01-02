// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package upstream

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// errNoTopic is a leg to an Upstream that takes no messages, which validation keeps
// every Route from.
var errNoTopic = errors.New("upstream: the Upstream has no topic to publish to")

// publication is one leg to a broker Upstream: the request as one message, sent in
// one attempt or several (docs/architecture/07-multi-protocol.md "Publishing from
// HTTP"), or a dead letter. It belongs to the goroutine of the leg.
type publication struct {
	u *Upstream
	o *snapshot.Outbound
	// letter is the dead letter, and nil for a request. o then has none of a client and
	// no Policies.
	letter *snapshot.Letter
	leg    resilience.Leg
	// hooks run the Policies of the Upstream, nil before the first attempt and where
	// there are none, and view is the leg as they see it.
	hooks snapshot.LegRun
	view  *filter.Leg
	// msg is the message of every attempt, nil before the first one has a place for it.
	msg *outgoing
	// How the last attempt that ran ended: with the answer, or with kind and why.
	answer *http.Response
	kind   resilience.Kind
	why    error
	detail string
	// failed is the verdict of failureWhen on it, and final a refusal for good.
	failed, final bool
	// left is set when the client left, or the leg was called off, meanwhile.
	left bool
}

// publish is Leg for a broker Upstream. Every attempt sends the same message. Those of
// a kafka Upstream are one, since its client repeats by itself.
//
// The answer is 202 without content once the broker has confirmed the message. A
// message that finds no place among those that wait for their confirmation is
// RZ-UP-012, a value over messaging.maxValueBytes RZ-RT-003, one that
// limits.maxBufferedBytes has no room for RZ-RT-004 and an expression without a usable
// result RZ-RT-015, each before any attempt.
//
// The leg waits for the client of the broker on its own goroutine, and no longer than
// until its deadline. The client may still have the message then, which goes on without
// it: only the place and the memory of the message wait for that.
func (u *Upstream) publish(ctx context.Context, o *snapshot.Outbound) (*snapshot.UpstreamResponse, error) {
	return (&publication{u: u, o: o}).run(ctx)
}

// run runs the leg.
func (p *publication) run(ctx context.Context) (*snapshot.UpstreamResponse, error) {
	u := p.u
	if u.link == nil {
		return nil, &LegError{Upstream: u.name, Err: errcode.Wrap(codeFault, errNoTopic)}
	}
	if g := p.leg.Begin(u.rt.res, &u.res, p.o.Deadline, 1); g != resilience.GateNone {
		return nil, &LegError{Upstream: u.name, Err: g.Err()}
	}
	defer p.close(ctx)
	for {
		a, g := p.leg.StartAttempt()
		if g != resilience.GateNone {
			break
		}
		if p.leg.Expired() {
			p.leg.AbandonAttempt(resilience.GateNone)
			break
		}
		next, resp, err := p.attempt(ctx, &a)
		if next == stepDone {
			return resp, err
		}
		if next == stepStop {
			break
		}
	}
	return p.end()
}

// close gives back what the leg holds, whatever ended it.
func (p *publication) close(ctx context.Context) {
	p.leg.End(resilience.LegNotCounted)
	if p.msg != nil {
		p.msg.leave()
	}
	if p.hooks != nil {
		p.hooks.End(ctx)
	}
}

// attempt runs the attempt a: onUpstreamRequest, the message, which the first one
// makes, its publish and onUpstreamResponseHeaders. It sleeps the delay of the retry
// that it asks for. No Policy sees a dead letter, which has no request of its own and the
// trace context that the message came with.
func (p *publication) attempt(ctx context.Context, a *resilience.Attempt) (step, *snapshot.UpstreamResponse, error) {
	u, o, m := p.u, p.o, p.u.rt.m
	if p.msg == nil {
		if !u.rt.broker.enter() {
			p.leg.AbandonAttempt(resilience.GateUnconfirmed)
			return stepStop, nil, nil
		}
		p.msg = newOutgoing(u.rt.broker)
	}
	actx, dl := resilience.WithDeadline(ctx, m.clk, a.Deadline, a.Cause)
	defer dl.Cancel()
	sctx, span := m.tracer.StartUpstream(actx, u.spanName, emit.UpstreamAttrs{Attempt: a.Number, Messaging: string(u.broker.protocol)})
	errType := ""
	// The spans of the Policies are children of this one. It has no HTTP status, since
	// no broker gives one (docs/architecture/10-observability.md "Span model").
	defer func() { span.End(0, "", errType) }()

	p.view = &filter.Leg{Upstream: u.name, Attempt: a.Number}
	var carried []messaging.Header
	if p.letter == nil {
		p.view.Request, carried = p.request(sctx)
		// As a transport does with the body of each request, whoever put it there.
		defer func() { _ = p.view.Request.Body.Close() }()
		if gen := p.onRequest(ctx, sctx); gen != nil {
			p.leg.AbandonAttempt(resilience.GateNone)
			return stepDone, p.generated(gen, resilience.LegNotCounted), nil
		}
	}
	if !p.msg.ready {
		if err := p.write(); err != nil {
			errType, _ = errcode.CodeOf(err)
			p.leg.AbandonAttempt(resilience.GateNone)
			return stepDone, nil, err
		}
	}
	span.SetAttr(catalog.AttrMessagingDestination, slog.StringValue(p.msg.Topic))
	span.SetAttr(catalog.AttrMessagingMessageID, slog.StringValue(p.msg.ID))
	if a.Number > 1 {
		u.metrics.Retries.Add(o.Stripe, 1)
	}
	start := m.clk.Now()
	receipt, err := p.send(sctx, carried)
	refused := p.settle(actx, err)
	p.record(start)
	if p.answer == nil {
		errType = p.kind.String()
	}
	if p.left {
		return stepStop, nil, nil
	}
	if refused != nil {
		u.rt.broker.refused(refused)
	}
	if receipt.Stored {
		span.SetAttr(catalog.AttrMessagingPartition, slog.StringValue(strconv.Itoa(int(receipt.Partition))))
		span.SetAttr(catalog.AttrMessagingOffset, slog.Int64Value(receipt.Offset))
	}
	v := p.vars(a.Number)
	p.failed = u.failureWhen(v, o.Stripe)
	again := false
	if p.hooks != nil {
		p.view.Response = p.answer
		if p.answer == nil {
			p.view.ErrorKind = p.kind.String()
		}
		// The context of the attempt may have ended, and its Policies still run.
		retry, gen := p.hooks.OnUpstreamResponseHeaders(m.tracer.ContextWithSpan(ctx, span), p.view)
		if gen != nil {
			return stepDone, p.generated(gen, resilience.BrokerBreakerResult(p.failed, p.leg.Outcome(p.answer != nil, p.kind), p.final)), nil
		}
		if r := p.view.Response; p.answer != nil && r != nil {
			p.answer = r
		}
		again = retry
	}
	return p.next(ctx, v, again), nil, nil
}

// onRequest runs onUpstreamRequest on the request of the attempt and returns what a Policy
// answered in the place of the broker.
func (p *publication) onRequest(ctx, sctx context.Context) *filter.Response {
	if p.hooks == nil && p.o.Hooks != nil {
		p.hooks = p.o.Hooks.BeginLeg(ctx, p.u.name, "")
	}
	if p.hooks == nil {
		return nil
	}
	req := p.view.Request
	gen := p.hooks.OnUpstreamRequest(sctx, p.view)
	if p.view.Request == nil {
		p.view.Request = req
	}
	return gen
}

// send publishes the message with the trace context carried through the client that
// takes the messages now. The wait for the broker is Upstream I/O, out of
// gateway-added time.
func (p *publication) send(ctx context.Context, carried []messaging.Header) (messaging.Receipt, error) {
	m := p.msg.Message
	m.Headers = append(m.Headers[:len(m.Headers):len(m.Headers)], carried...)
	c := p.u.link.take()
	defer c.done()
	ex, clk := p.o.Excluder, p.u.rt.m.clk
	if ex != nil {
		ex.Enter(clk.Now())
	}
	receipt, err := c.pub.Publish(ctx, &m, p.msg.lend())
	if ex != nil {
		ex.Leave(clk.Now())
	}
	return receipt, err
}

// settle notes how the publish of an attempt ended whose context is actx, and returns
// the refusal of the broker, if that is what it was. Nothing that the broker said goes
// into the error of the leg. What a message came to whose client left, or whose leg was
// called off, counts as nothing.
func (p *publication) settle(actx context.Context, err error) *messaging.Error {
	p.answer, p.kind, p.why, p.detail, p.final = nil, resilience.KindNone, nil, "", false
	var e *messaging.Error
	if err != nil && !errors.As(err, &e) {
		// Publish gives back the cause of its context, and nothing else.
		p.kind, p.why = resilience.KindTimeout, context.Cause(actx)
	}
	if p.o.Reached != nil && messaging.Reached(err) {
		p.o.Reached.Store(true)
	}
	if p.o.Taken != nil && messaging.Taken(err) {
		p.o.Taken.Store(true)
	}
	if p.left = resilience.Canceled(actx); p.left {
		p.kind, p.why = resilience.KindTimeout, context.Cause(actx)
		return nil
	}
	if err == nil {
		p.answer = &http.Response{
			Status: "202 " + http.StatusText(http.StatusAccepted), StatusCode: http.StatusAccepted,
			Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{}, Body: http.NoBody, Request: p.view.Request,
		}
		return nil
	}
	if e == nil {
		return nil
	}
	if p.kind = e.Kind; p.kind != resilience.KindRefused {
		return nil
	}
	p.detail, p.final = e.Reason.String(), e.Final()
	p.why = errors.New(p.detail)
	return e
}

// next decides on another attempt after one whose activation is v, and sleeps its
// delay. again says that a Policy asked for it, in the place of retryOn. Nothing
// repeats a message that the broker refused for good.
func (p *publication) next(ctx context.Context, v *expr.Vars, again bool) step {
	if p.final {
		return stepStop
	}
	in := resilience.RetryInput{FilterRetry: again, Replayable: true}
	if !again {
		in.RetryOn = p.retryOn(v)
	}
	dec := p.leg.Decide(in)
	if dec.Reason == resilience.ReasonBudget {
		p.u.metrics.RetryBudgetExhausted.Add(p.o.Stripe, 1)
	}
	if !dec.Retry || p.u.rt.m.clk.Sleep(ctx, dec.Delay) != nil {
		return stepStop
	}
	return stepRetry
}

// end is the result of a leg after its last attempt: the answer of that one, or the
// error with the code of the selection rule.
func (p *publication) end() (*snapshot.UpstreamResponse, error) {
	u := p.u
	if p.left {
		n := p.leg.Attempts()
		p.leg.End(resilience.LegNotCounted)
		err := resilience.Outcome{Kind: resilience.KindTimeout, Attempts: max(n, 1)}.Err(p.why)
		return nil, &LegError{Upstream: u.name, Attempts: n, Kind: resilience.KindTimeout, Err: err}
	}
	o := p.leg.Outcome(p.answer != nil, p.kind)
	p.leg.End(resilience.BrokerBreakerResult(p.failed, o, p.final))
	if r := p.answer; r != nil {
		return &snapshot.UpstreamResponse{Status: r.StatusCode, Header: r.Header, Body: http.NoBody, Upstream: u.name, Attempts: o.Attempts}, nil
	}
	le := &LegError{Upstream: u.name, Attempts: o.Attempts, Kind: o.Kind, Err: o.Err(p.why)}
	if resilience.SelectCode(o) == resilience.CodeRefused {
		le.Detail, le.Final = p.detail, p.final
	}
	return nil, le
}

// generated ends the leg with the answer of a Policy.
func (p *publication) generated(gen *filter.Response, result resilience.LegResult) *snapshot.UpstreamResponse {
	n := p.leg.Attempts()
	p.leg.End(result)
	return &snapshot.UpstreamResponse{Status: gen.Status, Generated: gen, Upstream: p.u.name, Attempts: n}
}

// record counts the attempt that settle noted, which began at start. One whose client
// left counts only in its duration.
func (p *publication) record(start time.Time) {
	u, o := p.u, p.o
	now := u.rt.m.clk.Now()
	d := uint64(max(now.Sub(start), 0))
	if t := o.Trace; t != nil && t.Sampled {
		u.metrics.AttemptDuration.RecordExemplar(o.Stripe, d, emit.Exemplar{TraceID: t.TraceID, SpanID: t.ServerSpanID, Time: now})
	} else {
		u.metrics.AttemptDuration.Record(o.Stripe, d)
	}
	switch {
	case p.left:
	case p.answer != nil:
		u.metrics.Attempts.Inc(o.Stripe, p.answer.StatusCode, emit.ErrNone)
	default:
		u.metrics.Attempts.Inc(o.Stripe, 0, int(p.kind))
	}
}

// base returns a copy of the variables of the request that the leg is for.
func (p *publication) base() *expr.Vars {
	v := &expr.Vars{}
	var b *expr.Vars
	if p.letter != nil {
		b = p.letter.Vars
	} else {
		b = p.o.X.Vars()
	}
	if b != nil {
		*v = *b
	}
	return v
}

// vars returns the activation of retryOn and failureWhen for the last attempt: the
// request of the client, response.status 202 or error.kind, the attempt and the
// Upstream, which has no Endpoint to name.
func (p *publication) vars(attempt int) *expr.Vars {
	v := p.base()
	v.Response, v.Error = nil, nil
	if r := p.answer; r != nil {
		v.Response = &expr.Response{Status: r.StatusCode, Header: r.Header}
	} else {
		v.Error = &expr.AttemptError{Kind: p.kind.String()}
	}
	v.Attempt = attempt
	v.Upstream = &expr.Upstream{Name: p.u.name}
	return v
}

// retryOn evaluates retries.retryOn. Without one, every kind of error is tried again
// that may pass (resilience.DefaultBrokerRetryOn). A runtime error means no retry and
// counts in ruralz_upstream_cel_errors_total.
func (p *publication) retryOn(v *expr.Vars) bool {
	on := p.u.res.Retry.RetryOn
	if on == nil {
		return resilience.DefaultBrokerRetryOn(p.kind)
	}
	ok, err := resilience.EvalRetryOn(on, v)
	if err != nil {
		p.u.metrics.CELErrors[emit.CELRetryOn].Add(p.o.Stripe, 1)
	}
	return ok
}
