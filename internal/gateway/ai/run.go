// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/telemetry/genai"
)

// message is a request as the client and the Policies of the Route have made it,
// or the template of a step.
type message struct {
	// path is escaped, and query raw.
	method, path, query string
	header              http.Header
	body                []byte
}

// run is one model call on its way to an answer: it goes from candidate to
// candidate as the routing says (docs/architecture/06-ai-llm-gateway.md "Provider
// Fallback"), and is the upstream.Caller of the leg to each. It belongs to the
// goroutine of the request, and to that of the stream afterwards.
type run struct {
	env  *Env
	up   *Upstream
	o    Options
	call *modelcall.Call
	// step is the step of a composition that makes the call, most the largest answer
	// that it may have, and draft its request before it had a candidate.
	step  string
	most  int64
	draft *draft
	// vars are what the conditions of the candidates read.
	vars *expr.Vars
	// out is the Outbound of every leg: that of the request with the deadline of
	// the call and without a body, which each attempt brings itself. route is the
	// deadline of the Route, and whole says that an attempt of the request has
	// reached an Upstream.
	out   snapshot.Outbound
	route time.Time
	whole *atomic.Bool

	// off reports that the client has left, or that nobody waits for this call.
	off func() bool

	// msg is the request, request what the decoder has made of it, known what the
	// providers call what that names, principal who asks, and key the prompt_cache_key
	// for those providers that take one. id is that of an answer whose provider gives
	// none.
	msg       message
	request   *dialect.Request
	known     known
	principal string
	key, id   string

	// memory holds what the call takes until its answer is over.
	memory  body.Account
	routing modelcall.Routing
	// hooks are the Phases of the leg, which all candidates share.
	hooks snapshot.LegRun

	// to is the candidate that is asked and target how it is called. made is the
	// call for it, of the request madeOf with the guardrail that its header names, payload
	// its body, and paid what the account holds for the bytes of that which are not those
	// of the request, and for its echo.
	to        *modelcall.Candidate
	target    *Target
	made      *dialect.Call
	madeOf    *dialect.Request
	guardrail dialect.Guardrail
	payload   *payload
	paid      int64
	// own is the request that a Policy of the Upstream has put in the place of the
	// client's for one attempt.
	own *own

	// attempt is the last attempt, and span its span. shown is the header that the
	// Policies of the Upstream got, asked the request as they left it, and reached
	// says that the provider may have it. costs says that no usage tells all that the
	// request may cost, and listed that it asks for the model list, which costs
	// nothing.
	attempt       *modelcall.Attempt
	span          emit.Span
	shown         http.Header
	asked         *http.Request
	reached       atomic.Bool
	costs, listed bool
	// answer is what the provider has answered, response the head of it, and failure
	// says why nobody gets it, with the verdict of the routing.
	answer   answer
	response *http.Response
	failure  *modelcall.Failure
	verdict  modelcall.Verdict
	// broken says that the answer has failed while the Node or a Policy of the
	// Upstream read it, so nothing that came of it goes to the client.
	broken bool
	// held says that the stream of the last candidate is read to its end before the
	// client gets any of it, so that the time for the response header no longer
	// matters.
	held bool
	// cut says that the Node, and not its provider, has ended the last attempt.
	cut bool
	// next is the candidate that is asked next.
	next *modelcall.Candidate

	// buffer is an answer that the Node has read whole, as long as it has no owner.
	buffer *body.Buffer
	// open is the response that the Forwarder has not returned yet.
	open *snapshot.UpstreamResponse

	// refused is the answer of the last candidate that has declined for its content
	// policy, or the failure where it said so with an error status. The client gets
	// it where no other candidate answers, and taken says that it does.
	refused *refused
	taken   bool
	// fatal ends the call whatever candidates are left.
	fatal *filter.Response
	// endpoint is the last Endpoint that an attempt went to.
	endpoint string

	watch
}

// refused is an attempt that the content policy of its provider has ended.
type refused struct {
	attempt  *modelcall.Attempt
	response *http.Response
	answer   answer
	asked    *http.Request
	span     emit.Span
	endpoint string
	// text records for the span, whose attempt may be the one that answers.
	text *genai.Recorder
	// held is the response with a stream that said so behind its first event, when the
	// Node had it whole: its Phases are over.
	held *snapshot.UpstreamResponse
}

// close lets go of the answer.
func (p *refused) close() {
	if p.held != nil {
		_ = p.held.Body.Close()
	}
	if p.answer != nil {
		_ = p.answer.Close()
	}
}

// begin prepares r for the legs of the request o, which ends with ctx.
func (r *run) begin(ctx context.Context, o *snapshot.Outbound) {
	r.off = func() bool { return resilience.Canceled(ctx) }
	r.out, r.route, r.whole = *o, o.Deadline, o.Reached
	r.out.Body, r.out.Trailer, r.out.Hints, r.out.Mirror, r.out.Reached = nil, nil, nil, nil, &r.reached
	if t := r.up.Timeout; t > 0 {
		// The timeout of the Upstream bounds the leg to the final response header
		// (docs/architecture/09-traffic-management-and-resilience.md "Deadlines"),
		// and all candidates are one leg of the request.
		r.out.Deadline = resilience.Earliest(o.Deadline, r.env.Clock.Now().Add(t))
	}
	r.memory.Bind(r.env.Budget, body.Gate, o.Stripe)
	r.tier = tierOf(o.X)
}

// forward asks one candidate after the other.
func (r *run) forward(ctx context.Context) (*snapshot.UpstreamResponse, error) {
	r.routing = r.up.Routers[r.call.Model()].Route(modelcall.Query{
		Call: r.call, Vars: r.vars, Report: r.env.Report,
		Open: func(c *modelcall.Candidate) bool { return r.up.Targets[c].Runtime.Open() },
	})
	for r.follow() {
		c := r.next
		r.next = nil
		if u, err := r.ask(ctx, c); u != nil || err != nil {
			return u, err
		}
	}
	return r.none(ctx)
}

// follow reports whether there is a candidate to ask next, which is next then.
func (r *run) follow() bool {
	if r.next == nil {
		r.next = r.routing.Next()
	}
	return r.next != nil
}

// ask makes the attempts at c, and returns nil and nil when the next candidate may
// be asked.
func (r *run) ask(ctx context.Context, c *modelcall.Candidate) (*snapshot.UpstreamResponse, error) {
	r.drop()
	r.to, r.target, r.failure, r.held = c, r.up.Targets[c], nil, false
	u, err := r.target.Runtime.Leg(ctx, &r.out, upstream.Target{
		Step: r.step, Method: r.msg.method, Path: r.msg.path, RawQuery: r.msg.query, MaxBodyBytes: r.most,
		Caller: r, Attempts: len(r.call.Attempts()),
	})
	if r.whole != nil && r.reached.Load() {
		r.whole.Store(true)
	}
	var leg *upstream.LegError
	switch {
	case u != nil:
		r.endpoint = u.Endpoint
	case errors.As(err, &leg) && leg.Endpoint != "":
		r.endpoint = leg.Endpoint
	}
	if p := r.refused; p != nil && p.attempt == r.attempt {
		p.endpoint = r.endpoint
	}
	switch {
	case u == nil:
	case r.broken, ctx.Err() != nil:
		// Whatever a Policy says of an answer that it could not read, there is none, nor
		// is there one once the request has ended.
		r.held = r.held || u.Generated != nil && u.Generated.Code == codeHeld
		r.discard(ctx, u)
		u = nil
	case u.Generated == nil:
		if u = r.give(ctx, u); u != nil {
			r.served()
			return u, nil
		}
	default:
	}
	switch {
	case u != nil:
		// A Policy of the Upstream answers in the place of any provider.
		r.leave(ctx)
		u.Attempts = len(r.call.Attempts())
		return u, nil
	case ctx.Err() != nil:
		return nil, r.ended(ctx)
	case r.fatal != nil:
		return r.answered(ctx, r.fatal), nil
	case r.late():
		return nil, r.ended(ctx)
	case r.failure != nil && r.verdict == modelcall.Fail:
		return r.none(ctx)
	default:
		return nil, nil
	}
}

// late reports whether the time for the response header is over.
func (r *run) late() bool {
	return !r.out.Deadline.IsZero() && !r.env.Clock.Now().Before(r.out.Deadline)
}

// ended returns the error of a call that its deadline or the end of the request has
// ended (docs/architecture/09-traffic-management-and-resilience.md "Deadlines").
func (r *run) ended(ctx context.Context) error {
	r.leave(ctx)
	over := !r.route.IsZero() && !r.env.Clock.Now().Before(r.route)
	code := codeTimeout
	switch {
	case over && len(r.call.Attempts()) == 0:
		code = codeNoAttempt
	case over && r.held:
		code = codeHeld
	}
	err := context.Cause(ctx)
	if err == nil {
		err = context.DeadlineExceeded
	}
	return &upstream.LegError{
		Upstream: r.up.Name, Endpoint: r.endpoint, Attempts: len(r.call.Attempts()), Kind: resilience.KindTimeout,
		Err: errcode.Wrap(code, err),
	}
}

// answered returns the response with which the Node itself answers.
func (r *run) answered(ctx context.Context, g *filter.Response) *snapshot.UpstreamResponse {
	r.leave(ctx)
	return &snapshot.UpstreamResponse{
		Status: g.Status, Generated: g, Upstream: r.up.Name, Endpoint: r.endpoint, Attempts: len(r.call.Attempts()),
	}
}

// none returns the response where no candidate gives an answer: what the Node itself
// has ended the last attempt for, a refusal for the content policy as its provider
// gave it, or why the call has none, and when to come back where that is known.
func (r *run) none(ctx context.Context) (*snapshot.UpstreamResponse, error) {
	var last *modelcall.Failure
	if attempts := r.call.Attempts(); len(attempts) > 0 {
		last = attempts[len(attempts)-1].Failure
	}
	if g := ownEnd(last); g != nil {
		return r.answered(ctx, g), nil
	}
	declined := r.call.PolicyRefusal()
	if p := r.refused; p != nil && p.answer != nil && p.attempt == declined {
		return r.take(ctx, p)
	}
	g := refusal(r.call, r.call.Exhausted())
	switch g.Code {
	case codeInvalid:
		g.Detail = "the provider refuses the request" + said(last)
		if last.Class == dialect.FailureContextWindow {
			g.Detail = "the prompt is too long: " + g.Detail
		}
	case codePolicy:
		g.Detail = "the content policy of the provider refuses the request" + said(declined.Failure)
	case codeNone, codeExhausted:
		if d, known := r.routing.Cooldown(r.fits); known {
			g.Header = http.Header{"Retry-After": {seconds(d)}}
		}
	}
	return r.answered(ctx, g), nil
}

// seconds returns d as a Retry-After has it: in whole seconds, rounded up and at least 1.
func seconds(d time.Duration) string {
	return strconv.FormatInt(max(1, int64((d+time.Second-1)/time.Second)), 10)
}

// ownEnd returns the response to a request whose last attempt the Node itself has
// ended, and nil where f says something else.
func ownEnd(f *modelcall.Failure) *filter.Response {
	if f == nil {
		return nil
	}
	code, coded := errcode.CodeOf(f.Err)
	if !coded || f.Class != dialect.FailureInvalid && code != codeFrame {
		return nil
	}
	status := errcode.Status(code)
	if status == 0 {
		status = http.StatusBadGateway
	}
	return &filter.Response{Status: status, Code: code}
}

// said returns what a client learns of an error of a provider: its status and the
// word for it. The message may quote the prompt, or name the account.
func said(f *modelcall.Failure) string {
	s := fmt.Sprintf(" with status %d", f.Status)
	if f.Code != "" {
		s += " (" + f.Code + ")"
	}
	return s
}

// give returns the response u with the answer of the last attempt as the client
// gets it, held to its end where a Policy reads it whole, and nil when it has failed
// by then.
func (r *run) give(ctx context.Context, u *snapshot.UpstreamResponse) *snapshot.UpstreamResponse {
	if r.open = u; u.Leg != nil {
		r.hooks = nil
	}
	s, streamed := r.answer.(*events)
	// Whatever reads the body of the response reads the answer, unless an
	// onUpstreamResponseBody Policy has read that whole: the client gets what the
	// Policy has left of it then, and the attempt is over.
	read := u.Body != r.response.Body
	switch {
	case !streamed:
	case r.o.HoldStreams, read:
		if g := r.out.Gates; g != nil && !read {
			g.GatesStream(u.Header)
		}
		if u = r.hold(ctx, u, s, read); u == nil {
			return nil
		}
	default:
		u.Source, s.body = s, u.Body
	}
	r.forget()
	r.hand(ctx, u)
	if d, ok := r.answer.(*document); ok && !read {
		// The provider is done, however long the client takes to read this.
		d.past(u.Body)
	}
	if r.step != "" && u.Sent != nil {
		u.Body, u.Sent = &overheard{ReadCloser: u.Body, sent: u.Sent}, nil
	}
	return u
}

// hand gives u, the response with the answer of the last attempt, to the request
// handler: whoever reads the answer ends the call.
func (r *run) hand(ctx context.Context, u *snapshot.UpstreamResponse) {
	if r.payload != nil && r.payload.idle() {
		// The provider has read the request, or does not want the rest of it.
		r.drop()
	}
	u.Attempts = len(r.call.Attempts())
	s, _ := u.Source.(*events)
	r.call.Passes(s != nil && s.shown != nil)
	if u.Leg == nil {
		// Whoever reads the answer ends the leg, and with it the attempt, before the
		// onLog Policies ask what that has used.
		u.Leg = snapshot.NewLegStream(r.hooks, nil)
	}
	leg := u.Leg
	leg.Before(func() {
		r.settle()
		r.count()
	})
	r.overhear(u)
	r.hooks = nil
	r.answer.commit(func(error) { r.settle() }, func() {
		// The end of the body is that of a leg that nobody has ended, as behind a fault
		// of the Node.
		leg.End(ctx)
		r.done()
	})
	r.attempt.FirstContent = r.first()
	if _, over := r.answer.result(); over != nil {
		r.settle()
	}
	r.open = nil
}

// served tells the routing that the last attempt answers, and later when its first
// content comes, if its stream was committed without any
// (docs/architecture/06-ai-llm-gateway.md "Model routing").
func (r *run) served() {
	a := r.attempt
	r.routing.Served(a)
	if s, ok := r.answer.(*events); ok && a.FirstContent.IsZero() {
		s.f.began = func(now time.Time) {
			a.FirstContent = now
			r.routing.Began(a)
		}
	}
}

// first returns when the first content of the answer came.
func (r *run) first() time.Time {
	switch a := r.answer.(type) {
	case *events:
		return a.f.first
	case *scanned:
		return a.first
	case *document:
		return a.first
	default:
		return time.Time{}
	}
}

// gate reads raw to its end into r.buffer, for the answer that is made of it.
func (r *run) gate(ctx context.Context, raw io.Reader, declared, most int64) (err error) {
	r.buffer, err = body.ReadGate(ctx, raw, declared, most, r.env.Budget, r.out.Stripe)
	return err
}

// release gives back an answer that the Node has read whole and nobody gets.
func (r *run) release() {
	if r.buffer != nil {
		r.buffer.Release()
		r.buffer = nil
	}
}

// hold reads the stream s, the answer in u, to its end before the client gets any
// of it, unless a Policy of the Upstream has read it, and returns u with what there
// is of it (docs/architecture/06-ai-llm-gateway.md "Streaming"). It returns nil when
// the answer has failed by then, which another candidate may make good, and keeps a
// refusal for the case that none does.
func (r *run) hold(ctx context.Context, u *snapshot.UpstreamResponse, s *events, read bool) *snapshot.UpstreamResponse {
	if !read {
		r.held = true
		if err := r.gate(ctx, u.Body, -1, r.env.Limits.ResponseBody); err != nil && r.failure == nil {
			r.fail(err, true)
			r.spoil(ctx)
		}
	}
	if r.failure != nil && !r.declined() {
		r.discard(ctx, u)
		return nil
	}
	if !read {
		// The document outlives the parser, whose memory goes back with the stream.
		of, _ := s.result()
		said := *of
		d := &document{r: bytes.NewReader(r.buffer.Bytes()), form: s.form, first: s.f.first, out: &said}
		if d.buffer, r.buffer = r.buffer, nil; u.Leg != nil {
			d.under = u.Body
		} else {
			_ = u.Body.Close()
		}
		resize(u.Header, d.r.Size())
		u.Body, r.answer = d, d
	}
	switch u.Held = r.o.HoldStreams; {
	case !u.Held:
		u.Source = r.reread(s.form, u.Body)
	case u.Leg != nil:
		// A Policy of the leg waits for the events, which it gets when the gate reads
		// them.
		format, _ := r.call.Format()
		u.Source = giving(r.env.Clock, format, s.form, u.Body, r.env.Limits)
	}
	if r.declined() {
		r.forget()
		r.refused, r.text, r.open = &refused{attempt: r.attempt, answer: r.answer, endpoint: u.Endpoint, text: r.text, held: u}, nil, nil
		return nil
	}
	return u
}

// discard lets go of u, the response with an answer that has failed before the client
// got any of it. The Policies of the Upstream have had their Phases for that answer, so
// the next one gets to them in a leg of its own.
func (r *run) discard(ctx context.Context, u *snapshot.UpstreamResponse) {
	r.release()
	if u.Body != nil {
		_ = u.Body.Close()
	}
	if u.Leg != nil {
		u.Leg.End(ctx)
		r.hooks = nil
	}
	r.unhook(ctx)
	r.open = nil
}

// spoil ends the attempt whose answer was read whole before the client gets any of it,
// and asks the routing what follows where that answer has failed. A request that has
// ended judges nobody, and the answer of a refusal was judged before.
func (r *run) spoil(ctx context.Context) {
	r.broken = r.failure != nil && !r.declined()
	if r.failure == nil || r.taken || ctx.Err() != nil {
		r.settle()
		return
	}
	r.reroute()
}

// reread returns the Source of a stream in the framing form that a Policy of the
// Upstream has read whole, and that those of the Route read event by event.
func (r *run) reread(form dialect.Framing, stream io.Reader) *events {
	format, _ := r.call.Format()
	s := giving(r.env.Clock, format, form, stream, r.env.Limits)
	if r.chunks() {
		s.f.read = newNative(format, form, dialect.AnswerOptions{Runs: true, MaxCost: filter.DecodedLimitFactor * r.env.Limits.Chunk})
		s.shown = r.call.NewStream(s.again)
	}
	return s
}

// take returns the answer of p as the response of the call, through the Phases of
// the leg that an answer goes through.
func (r *run) take(ctx context.Context, p *refused) (*snapshot.UpstreamResponse, error) {
	r.refused, r.taken, r.attempt, r.response, r.answer, r.failure = nil, true, p.attempt, p.response, p.answer, nil
	r.text.Drop()
	r.text = p.text
	if u := p.held; u != nil {
		if r.open = u; u.Leg != nil {
			// The leg of the candidates that were asked meanwhile.
			r.unhook(ctx)
		}
		r.hand(ctx, u)
		return u, nil
	}
	leg := &filter.Leg{
		Upstream: r.up.Name, Step: r.step, Attempt: p.attempt.Number, Endpoint: p.endpoint,
		Request: p.asked, Response: p.response, MaxBodyBytes: r.most,
	}
	u := &snapshot.UpstreamResponse{Upstream: r.up.Name, Endpoint: p.endpoint}
	// The leg of a candidate whose answer has failed since is over.
	r.hook(ctx)
	if r.hooks != nil && (r.step != "" || r.out.Admit == nil || r.out.Admit(p.response.StatusCode, p.response.Header)) {
		if g := r.hooks.OnUpstreamResponseBody(ctx, leg); g != nil {
			_ = p.answer.Close()
			return r.answered(ctx, g), nil
		}
	}
	u.Status, u.Header, u.Body = leg.Response.StatusCode, leg.Response.Header, leg.Response.Body
	if u.Body != io.ReadCloser(p.answer) {
		u.Body = &joined{ReadCloser: u.Body, under: p.answer}
	}
	if r.hooks != nil && r.step == "" && r.hooks.Keep(leg, p.span) {
		u.Leg, r.hooks = snapshot.NewLegStream(r.hooks, nil), nil
	}
	if u = r.give(ctx, u); u != nil {
		return u, nil
	}
	// The answer is a whole one, so either the Node cannot hold it, or the request has
	// ended meanwhile.
	if g := ownEnd(r.failure); g != nil {
		return r.answered(ctx, g), nil
	}
	return nil, r.ended(ctx)
}

// settle ends the last attempt with what is known of it, once
// (docs/architecture/06-ai-llm-gateway.md "Settlement").
func (r *run) settle() {
	a := r.attempt
	if a == nil || a.Settlement != "" {
		return
	}
	end := modelcall.End{Settlement: r.lost(), OtherTools: r.costs, Failure: r.failure}
	oversized := false
	if r.failure != nil {
		code, _ := errcode.CodeOf(r.failure.Err)
		oversized = code == r.tooLong()
	}
	switch {
	case !r.reached.Load(), a.Status != 0 && a.Status/100 != 2:
		end.Settlement = usage.SettlementFailed
	case oversized:
		end.Settlement = usage.SettlementOversized
	}
	if r.answer != nil {
		said, over := r.answer.result()
		var state dialect.UsageState
		end.Usage, state = said.Usage()
		end.Stop, end.Reason = said.Stop, said.Reason
		whole := errors.Is(over, io.EOF)
		switch {
		case state == dialect.UsageFinal, whole && r.listed:
			end.Settlement = usage.SettlementReported
		case whole && !oversized:
			end.Settlement = usage.SettlementNoneReported
		}
		if whole && end.Failure == nil && r.request.Operation == dialect.OpGenerate && said.Refused() {
			// Without contentPolicyFallback the client has got this answer at once.
			end.Failure = r.policyRefusal(said)
		}
		a.FirstContent = r.first()
	}
	a.End(r.env.Clock.Now(), end)
}

// lost returns how an attempt is settled whose usage never came.
func (r *run) lost() usage.Settlement {
	if s, ok := r.answer.(*events); ok && s.stuck() {
		return usage.SettlementDisconnect
	}
	if gone := r.out.Gone; gone != nil && gone() {
		return usage.SettlementDisconnect
	}
	return usage.SettlementInterrupted
}

// leave ends the call where the client gets no answer of a provider.
func (r *run) leave(ctx context.Context) {
	r.settle()
	r.count()
	r.forget()
	r.unhook(ctx)
	r.done()
}

// unhook ends the Phases of the leg, unless the response has them.
func (r *run) unhook(ctx context.Context) {
	if h := r.hooks; h != nil {
		r.hooks = nil
		h.End(ctx)
	}
}

// forget lets go of a refusal that the client does not get, and of the leg that a
// Policy waits in for its events.
func (r *run) forget() {
	p := r.refused
	if p == nil {
		return
	}
	p.close()
	r.refused = nil
	if attempts := r.call.Attempts(); attempts[len(attempts)-1] != p.attempt {
		p.text.Drop()
		return
	}
	// The call may still end without an answer, and with this attempt as its last.
	r.text = p.text
}

// done gives back all that the call holds, once its answer is over.
func (r *run) done() {
	r.count()
	r.text.Attach()
	r.text = nil
	r.drop()
	r.release()
	if d := r.draft; d != nil {
		// Its request belongs to the step, and not to the exchange.
		r.call.Forget()
		if r.draft, r.request, r.known = nil, nil, (known{}); d.body != nil {
			d.body.Release()
		}
	}
	r.memory.ReleaseAll()
}

// fault gives back what the call holds where the Node itself has failed at it. The
// request handler answers for that, and knows of no response that it could close, while
// a composition may go on without the step, whose usage its onLog Policies and the
// access log read. The span of the attempt may never end, so it gets no text.
func (r *run) fault(ctx context.Context) {
	defer r.done()
	defer r.unhook(ctx)
	defer func() {
		r.forget()
		r.text.Drop()
	}()
	defer func() {
		r.settle()
		r.count()
	}()
	if u := r.open; u != nil {
		defer u.Leg.End(ctx)
		_ = u.Body.Close()
	}
	if r.answer != nil {
		_ = r.answer.Close()
	}
}
