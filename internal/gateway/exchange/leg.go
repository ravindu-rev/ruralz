// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/ai/usage"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/internal/statestore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// noAttempt is the attempt number of a leg before its first SetLeg.
const noAttempt = -1

// handleChunk is how many leg handles one allocation holds. Handles are
// never reused, so each leg takes a fresh one; carving them out of
// pooled chunks keeps the request path at one allocation per handleChunk
// legs, which rounds to none per request.
const handleChunk = 64

// errClosed is returned by a leg response body read after Close, and by a request body
// that is to be held once its leg is over.
var errClosed = errors.New("exchange: body closed")

// errHeld is returned by a request body that is to be held once more.
var errHeld = errors.New("exchange: the body is held already")

// leg is one upstream leg's pooled memory: the client request read-only,
// with the leg's own attempt, messages, Vars copy, PolicyState slots,
// spec.when decisions, buffer account, State Store budget copy and
// records. Only its live legHandle reaches it, from the leg's goroutine.
type leg struct {
	pool   *Pool
	parent *Request
	// pgen is the parent's generation when the leg was issued: a release
	// after the parent was put back merges nothing into it.
	pgen uint64
	step string

	// vars copies the client activation with the upstream fields replaced;
	// req is the outgoing request's view (headers and query of the
	// attempt's request, the leg's current body).
	vars  expr.Vars
	req   expr.Request
	up    expr.Upstream
	errV  expr.AttemptError
	respV expr.Response

	cur   *snapshot.Policy
	ph    phase.Phase
	span  emit.Span
	whens decisions
	slots slots

	attempt  *filter.Leg
	attemptN int
	budget   statestore.RequestBudget
	// acct charges decoded values, rewritten request bodies and Filter
	// reservations; bodies is what the rewritten bodies of all attempts take of it.
	acct   body.Account
	bodies int64

	// sent is what the leg sends in place of the client request, nil when it sends
	// that itself, and forms are those of the messages of the leg.
	sent  *snapshot.Sent
	forms forms

	// This attempt's own request body, a rewritten one or that of a request the
	// Node has worded itself, and its decoded view.
	rewritten bool
	reqBytes  []byte
	reqDec    decoded
	reqText   shown
	// This attempt's gated response body (or the gate's error, and the code
	// of that) and its decoded view.
	rb       *legBody
	rbErr    error
	unread   string
	respDec  decoded
	respText shown

	// chunk is the chunk of the current onChunk call.
	chunk filter.Chunk

	// scratch serves a message whose attempt has no request or response.
	scratch http.Header
	// editor is storage for editing the outgoing request's raw query.
	editor httpfield.Query

	rec record
}

// legHandle is the snapshot.RequestState of one leg, and the identity of
// its Filter view and messages. A handle is issued once per Leg call and
// never reused, while its leg's memory is pooled: once the handle is
// released (Release, or Pool.Put of its request), it and every view and
// message taken from it do nothing, so a stale or second Release, or any
// call through a stale handle, never reaches the leg's next owner.
type legHandle struct {
	// l is set when the handle is issued and never changes.
	l *leg
	// done is set once, by the one release that wins it.
	done atomic.Bool
}

// handleChunks is a block of handles taken one by one, each once.
type handleChunks struct {
	hs   [handleChunk]legHandle
	next int
}

var _ snapshot.RequestState = (*legHandle)(nil)

// newLeg returns a fresh handle to a pooled leg state for one leg of x to
// upstream; on a request already put back, a released handle.
func (p *Pool) newLeg(x *Request, upstream, step string) *legHandle {
	if !x.live.Load() {
		return released(&leg{pool: p})
	}
	l, _ := p.legs.Get().(*leg)
	if l == nil {
		l = &leg{pool: p, attemptN: noAttempt}
	}
	return p.issue(x, l, upstream, step)
}

// issue binds l to x for one leg to upstream and returns its new handle,
// which x lists so Pool.Put can end the legs still live.
func (p *Pool) issue(x *Request, l *leg, upstream, step string) *legHandle {
	l.parent, l.pgen, l.step = x, x.gen.Load(), step
	l.vars = x.vars
	l.up = expr.Upstream{Name: upstream}
	l.vars.Upstream = &l.up
	l.vars.Response, l.vars.Error, l.vars.Attempt = nil, nil, 0
	l.forms = forms{request: x.forms.request, reply: x.forms.reply, unary: x.forms.unary}
	if t := x.out.Transcoded; t != nil {
		if l.sent = t.Sent(); l.sent != nil {
			l.forms = forms{request: l.sent.Forms.Request, reply: l.sent.Forms.Reply, unary: l.sent.Unary}
		}
	}
	l.copyRequestView()
	l.vars.Request = &l.req
	// A copy: a leg's State Store calls never race the client's or another
	// leg's.
	l.budget = x.budget
	l.acct.Bind(p.budget, body.Gate, x.stripe)
	h := p.handle(l)
	x.legMu.Lock()
	x.legs = append(x.legs, h)
	x.legsIssued.Store(true)
	x.legMu.Unlock()
	return h
}

// handle returns a never-used handle for l from the pooled chunks.
func (p *Pool) handle(l *leg) *legHandle {
	c, _ := p.chunks.Get().(*handleChunks)
	if c == nil {
		c = new(handleChunks)
	}
	h := &c.hs[c.next]
	h.l = l
	c.next++
	if c.next < len(c.hs) {
		p.chunks.Put(c)
	}
	return h
}

// released returns a handle to l that is already released.
func released(l *leg) *legHandle {
	h := &legHandle{l: l}
	h.done.Store(true)
	return h
}

// leg returns h's leg state, nil once h is released.
func (h *legHandle) leg() *leg {
	if h.done.Load() {
		return nil
	}
	return h.l
}

// end releases h's leg once: the release that sets done resets the leg
// and returns it to its pool; merge says whether its records join the
// request's (Release) or not (Pool.Put, which drops the request's).
func (h *legHandle) end(merge bool) {
	if !h.done.CompareAndSwap(false, true) {
		return
	}
	l := h.l
	if merge {
		x := l.parent
		x.rec.mu.Lock()
		// A leg released after its request was put back would merge into a
		// request that is gone, or that already serves another one: it
		// merges nothing.
		if x.gen.Load() == l.pgen {
			x.rec.merge(&l.rec, l.step == "")
			l.handOver(&x.replies)
		}
		x.rec.mu.Unlock()
	}
	l.reset()
	l.pool.legs.Put(l)
}

// Exchange implements snapshot.RequestState: the leg's Filter view.
func (h *legHandle) Exchange() filter.Exchange { return (*legView)(h) }

// Enter implements snapshot.RequestState. In response Phases CEL response
// is the attempt's response.
func (h *legHandle) Enter(p *snapshot.Policy, ph phase.Phase, span emit.Span) {
	if l := h.leg(); l != nil {
		l.enter(p, ph, span)
	}
}

// SetLeg implements snapshot.RequestState: the attempt a's Phases follow.
func (h *legHandle) SetLeg(a *filter.Leg) {
	if l := h.leg(); l != nil {
		l.setLeg(a)
	}
}

// SetChunk implements snapshot.RequestState: the chunk of the onChunk call
// that follows, nil after it.
func (h *legHandle) SetChunk(c filter.Chunk) {
	if l := h.leg(); l != nil {
		l.chunk = c
	}
}

// OpenStream implements snapshot.RequestState: a stream of the leg's request;
// on a released handle, a stream that is refused.
func (h *legHandle) OpenStream(chain stream.Chain, codec stream.Codec) (*stream.Stream, error) {
	if l := h.leg(); l != nil {
		return l.parent.OpenStream(chain, codec)
	}
	return stream.Open(stream.Config{Chain: chain, Codec: codec})
}

// When implements snapshot.RequestState: p's decision on this leg.
func (h *legHandle) When(p *snapshot.Policy) (decided, skip bool) {
	if l := h.leg(); l != nil {
		return l.whens.get(p.Index)
	}
	return false, false
}

// SetWhen implements snapshot.RequestState.
func (h *legHandle) SetWhen(p *snapshot.Policy, skip bool) {
	if l := h.leg(); l != nil {
		l.whens.set(p.Index, skip)
	}
}

// RecordShortCircuit implements snapshot.RequestState; Release merges it
// into the request.
func (h *legHandle) RecordShortCircuit(p *snapshot.Policy, ph phase.Phase, status int) {
	if l := h.leg(); l != nil {
		l.rec.shortCircuit(p, ph, status)
	}
}

// RecordFailure implements snapshot.RequestState; Release merges it into
// the request.
func (h *legHandle) RecordFailure(p *snapshot.Policy, ph phase.Phase, mode v1alpha1.FailureMode) {
	if l := h.leg(); l != nil {
		l.rec.failure(p, ph, mode)
	}
}

// DropShortCircuit implements snapshot.RequestState: the response that the last
// attempt's Policy made went to nobody.
func (h *legHandle) DropShortCircuit() {
	if l := h.leg(); l != nil {
		l.rec.drop()
	}
}

// Unread implements snapshot.RequestState.
func (h *legHandle) Unread() string {
	if l := h.leg(); l != nil {
		return l.unread
	}
	return ""
}

// Budget implements snapshot.RequestState: the leg's copy of the request's
// State Store budget; a released handle's is its own empty one.
func (h *legHandle) Budget() *statestore.RequestBudget {
	if l := h.leg(); l != nil {
		return &l.budget
	}
	return new(statestore.RequestBudget)
}

// Leg implements snapshot.RequestState: a sibling leg of the same request;
// on a released handle, that handle.
func (h *legHandle) Leg(upstream, step string) snapshot.RequestState {
	l := h.leg()
	if l == nil {
		return h
	}
	return l.pool.newLeg(l.parent, upstream, step)
}

// Release implements snapshot.RequestState: the leg's records join the
// request's, its reservations are returned and its memory goes back to its
// pool. Only the first release of a handle acts: a second one, a release
// racing it, and one after Pool.Put ended the leg do nothing. A gated
// response body keeps its own buffer until it is closed, and what Filters have
// reserved for a response that one of them made stays with the request.
func (h *legHandle) Release() { h.end(true) }

// handOver charges replies with what the Filters of l still have reserved, when one
// of them answered the request: the response that it made outlives the leg.
func (l *leg) handOver(replies *body.Account) {
	if l.rec.sc == nil {
		return
	}
	l.reqDec.drop(&l.acct)
	l.reqText.drop(&l.acct)
	l.respDec.drop(&l.acct)
	l.respText.drop(&l.acct)
	l.acct.Release(l.bodies)
	l.bodies = 0
	_ = l.acct.Move(l.acct.Charged(), replies) // All of it takes no more increments than l has.
}

// copyRequestView sets the leg's request view from the client's, with the
// attempt's outgoing method, headers, query and path when it has a request: in
// onUpstreamRequest CEL request describes the attempt's outgoing request,
// such as a composition step's own path (docs/architecture/03-data-plane.md
// "Transform Policies"), or the call that the request was transcoded to.
func (l *leg) copyRequestView() {
	pr := &l.parent.req
	l.req = expr.Request{
		Method: pr.Method, Scheme: pr.Scheme, Host: pr.Host, Path: pr.Path,
		PathParams: pr.PathParams, Header: pr.Header,
	}
	l.req.SetRawQuery(pr.RawQuery())
	if s := l.sent; s != nil {
		l.req.Method, l.req.Path, l.req.Header = s.Method, s.Path, s.Header
		l.req.SetRawQuery(s.RawQuery)
	}
	if a := l.attempt; a != nil && a.Request != nil {
		if a.Request.Method != "" {
			l.req.Method = a.Request.Method
		}
		if a.Request.Header != nil {
			l.req.Header = a.Request.Header
		}
		if u := a.Request.URL; u != nil {
			l.req.SetRawQuery(u.RawQuery)
			if u.Path != "" || u.RawPath != "" {
				l.req.Path = routematch.RequestPath(u)
			}
		}
	}
}

// enter selects the next Filter call (snapshot.RequestState.Enter).
func (l *leg) enter(p *snapshot.Policy, ph phase.Phase, span emit.Span) {
	l.cur, l.ph, l.span = p, ph, span
	switch ph {
	case phase.OnUpstreamRequest:
		l.vars.Response = nil
	case phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody, phase.OnChunk:
		l.vars.Response = nil
		if a := l.attempt; a != nil && a.Response != nil {
			l.respV.Status, l.respV.Header = a.Response.StatusCode, a.Response.Header
			l.vars.Response = &l.respV
			if ph == phase.OnUpstreamResponseBody && l.replyForm() != nil {
				presentJSON(a.Response.Header)
			}
		}
	default:
	}
}

// replyForm returns the form of the message that the attempt's response holds,
// nil when it holds none.
func (l *leg) replyForm() snapshot.Form {
	if a := l.attempt; a == nil || a.Response == nil || a.Response.StatusCode != http.StatusOK {
		return nil
	}
	return l.forms.reply
}

// setLeg makes a the current attempt (snapshot.RequestState.SetLeg). A new
// attempt number starts from the client's input again: no rewritten
// request body, no gated response, the outgoing request's view. So does the
// attempt behind a nil a, whatever its number.
func (l *leg) setLeg(a *filter.Leg) {
	l.attempt = a
	if a == nil {
		l.attemptN = noAttempt
		return
	}
	if a.Attempt != l.attemptN {
		l.attemptN = a.Attempt
		l.newAttempt()
	}
	l.up.Endpoint = a.Endpoint
	l.vars.Attempt = a.Attempt
	l.vars.Error = nil
	if a.ErrorKind != "" {
		l.errV.Kind = a.ErrorKind
		l.vars.Error = &l.errV
	}
}

// newAttempt drops the previous attempt's body state and the header writes
// a Filter made on an attempt without a message (scratchHeader);
// reservations of a rewritten request body stay until Release, since a
// transport may still read it. A request that the Node has worded itself has a
// body of its own from the start (filter.Leg.Body).
func (l *leg) newAttempt() {
	clear(l.scratch)
	l.reqBytes = l.attempt.Body
	l.rewritten = l.reqBytes != nil
	l.reqDec.drop(&l.acct)
	l.reqText.drop(&l.acct)
	l.rb, l.rbErr, l.unread = nil, nil, ""
	l.respDec.drop(&l.acct)
	l.respText.drop(&l.acct)
	l.respV = expr.Response{}
	l.copyRequestView()
}

// reset drops everything l holds, keeping memory, and then what was reserved for
// it.
func (l *leg) reset() {
	l.whens.reset()
	l.slots.reset()
	l.rec.reset()
	clear(l.scratch)
	l.parent, l.pgen, l.step = nil, 0, ""
	l.vars, l.req, l.up, l.errV, l.respV = expr.Vars{}, expr.Request{}, expr.Upstream{}, expr.AttemptError{}, expr.Response{}
	l.cur, l.ph, l.span = nil, 0, nil
	l.attempt, l.attemptN, l.budget = nil, noAttempt, statestore.RequestBudget{}
	l.sent, l.forms = nil, forms{}
	l.rewritten, l.reqBytes, l.reqDec, l.reqText = false, nil, decoded{}, shown{}
	l.rb, l.rbErr, l.unread, l.respDec, l.respText, l.chunk = nil, nil, "", decoded{}, shown{}, nil
	l.acct.ReleaseAll()
	l.bodies = 0
}

// activation returns the leg's CEL activation of the current Phase: request.body is the
// leg's current body in onUpstreamRequest, and response.body the gated response in
// onUpstreamResponseBody, each where something reads it.
//
// In onUpstreamResponseBody the response body is decoded for CEL only when
// it is gated already, because a Filter read it, as a Policy that needs the
// body does before it evaluates an expression, or the executor did for a
// spec.when that reads response.body. A Policy without a body need, such as
// a transform.response that edits only headers, so runs while the body
// streams on (docs/architecture/02-configuration-model.md "Body buffering
// and limits").
func (l *leg) activation() *expr.Vars {
	switch l.ph {
	case phase.OnUpstreamRequest:
		if !l.parent.readsBody() {
			break
		}
		if d, ok := l.requestDecoded(); ok {
			l.req.Body = d.cel()
		}
	case phase.OnUpstreamResponseBody:
		if (l.rb != nil || l.rbErr != nil) && l.parent.readsReply() {
			// The body is there, or it failed, so nothing is read here.
			l.respV.Body = l.responseDecoded(context.Background()).cel()
		}
	default:
	}
	return &l.vars
}

// requestBody returns this attempt's request body: its own one, the one the request
// was transcoded to, or the client's gated input; nil when there is none of them.
func (l *leg) requestBody() []byte {
	switch {
	case l.rewritten:
		return l.reqBytes
	case l.sent != nil:
		return l.sent.Body.Buffered()
	default:
		b, _ := l.parent.gatedRequest()
		return b
	}
}

// own reports whether the attempt has a request body of its own, whose text and
// decoded view the leg makes itself. Any other is the client's.
func (l *leg) own() bool { return l.rewritten || l.sent != nil }

// requestText returns what Policies read of this attempt's request body: the
// text of one that is a message, else the body itself; ok is false when there is
// none.
func (l *leg) requestText() (b []byte, ok bool, err error) {
	if !l.own() {
		if _, ok := l.parent.gatedRequest(); !ok {
			return nil, false, nil
		}
		b, err = l.parent.requestText()
		return b, true, err
	}
	b = l.requestBody()
	if f := l.forms.request; f != nil {
		b, err = l.reqText.of(f, &l.acct, b, l.parent.limits.MaxRequestBodyBytes)
	}
	return b, true, err
}

// requestDecoded returns the decoded view of this attempt's request body:
// the leg's own when the attempt has a body of its own, else the client's shared
// one.
func (l *leg) requestDecoded() (d *decoded, ok bool) {
	if !l.own() {
		return l.parent.requestView()
	}
	if !l.reqDec.done {
		l.reqDec = l.pool.view(&l.reqText, l.forms.request, &l.acct, l.outHeader(), l.requestBody(), l.parent.limits.MaxRequestBodyBytes)
	}
	return &l.reqDec, true
}

// setRequestBody installs b as this attempt's outgoing request body
// (filter.Message.SetReservedBody in onUpstreamRequest): the leg's account, which
// has held bytes of it, has all of it until Release. It is readable again through
// GetBody, with the body fields updated. In a call b is the text of a message,
// which takes its place. h is the leg's handle.
func (l *leg) setRequestBody(h *legHandle, b []byte, held int64) error {
	a, x := l.attempt, l.parent
	if a == nil || a.Request == nil || x.fixed {
		return filter.ErrNotAvailable
	}
	var size int64
	err := replace(&l.acct, l.forms.request, l.requestBody(), b, held, x.limits.MaxRequestBodyBytes, func(next []byte, held int64) error {
		size = int64(cap(next))
		if err := l.acct.Reserve(size - held); err != nil {
			return err
		}
		l.acct.Release(held - size)
		l.bodies += size
		l.rewritten, l.reqBytes = true, slices.Clip(next)
		return nil
	})
	if err != nil {
		return err
	}
	_, holder := a.Request.Body.(snapshot.BodyHolder)
	installBody(a.Request, l.reqBytes, l.forms.unary)
	if holder {
		a.Request.Body = &heldBody{Reader: bytes.NewReader(l.reqBytes), b: l.reqBytes, size: size, h: h}
	}
	setBodyFields(a.Request.Header, len(b))
	l.reqDec.drop(&l.acct)
	l.reqText.drop(&l.acct)
	l.req.Body = nil
	return nil
}

// installBody makes b r's body, closing the body it replaces. GetBody
// reopens b for the transport's own retries; it holds b itself, never the
// pooled leg state. A message is handed over whole, and GetBody gives what a
// signer signs, the message as the call carries it.
func installBody(r *http.Request, b []byte, message bool) {
	if r.Body != nil && r.Body != http.NoBody {
		_ = r.Body.Close()
	}
	r.ContentLength = int64(len(b))
	if message {
		r.Body = body.NewMessage(b)
		r.GetBody = func() (io.ReadCloser, error) { return body.Framed(b), nil }
		return
	}
	if len(b) == 0 {
		r.Body = http.NoBody
		r.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(b))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil }
}

// heldBody is a body that a Policy put in the place of one that can be held, and can be
// held as well (snapshot.BodyHolder).
type heldBody struct {
	*bytes.Reader
	b []byte
	// size is what the account of the leg has for b, and h the handle of that leg; nil
	// once b is held.
	size int64
	h    *legHandle
}

// Close implements io.Closer: there is nothing to close.
func (*heldBody) Close() error { return nil }

// Hold implements snapshot.BodyHolder: what the leg has reserved for the body goes over
// to whoever holds it. The client's body is held along with it, since a Policy may have
// given back a part of that one.
func (r *heldBody) Hold() (b []byte, release func(), err error) {
	if r.h == nil {
		return nil, nil, errHeld
	}
	l := r.h.leg()
	if l == nil {
		return nil, nil, errClosed
	}
	_, client, err := l.parent.reqBody.Hold()
	if err != nil {
		return nil, nil, err
	}
	own, err := l.acct.Detach(r.size)
	if err != nil {
		client()
		return nil, nil, err
	}
	l.bodies -= r.size
	r.h = nil
	return r.b, func() { own(); client() }, nil
}

// gateResponse reads this attempt's response body whole within its cap
// (responseLimit) and puts the gated body in its place, once per attempt.
// The gated body owns its buffer and reservation until it is closed (the
// response may stream to the client after the leg ended); its Close closes
// the original body. The event stream of a plain leg, which is the client's
// response, is told apart as in Request.GateResponse. A failure leaves the
// leg without a response (snapshot.RequestState.Unread), since part of the
// body may be read and gone.
func (l *leg) gateResponse(ctx context.Context) (*legBody, error) {
	switch {
	case l.rb != nil:
		return l.rb, nil
	case l.rbErr != nil:
		return nil, l.rbErr
	}
	a := l.attempt
	if a == nil || a.Response == nil {
		return nil, filter.ErrNotAvailable
	}
	resp := a.Response
	lb := &legBody{orig: resp.Body}
	events := l.step == "" && l.parent.GatesStream(resp.Header)
	if err := lb.q.Prepare(ctx, resp.Body, resp.ContentLength, true, l.responseLimit(), l.pool.budget, l.parent.stripe); err != nil {
		if events {
			err = streamTimeout(ctx, err)
		}
		side := body.SideResponse
		if l.step != "" {
			side = body.SideStep
		}
		l.rbErr, l.unread = err, UnreadCode(ctx, err, side)
		return nil, err
	}
	resp.Body = lb
	l.rb = lb
	return lb, nil
}

// responseDecoded returns the decoded view of this attempt's gated
// response body, gating it first.
func (l *leg) responseDecoded(ctx context.Context) *decoded {
	if l.respDec.done {
		return &l.respDec
	}
	lb, err := l.gateResponse(ctx)
	if err != nil {
		l.respDec = decoded{done: true, err: err}
		return &l.respDec
	}
	l.respDec = l.pool.view(&l.respText, l.replyForm(), &l.acct, l.attempt.Response.Header, lb.bytes(), l.responseLimit())
	return &l.respDec
}

// responseLimit returns the cap of this attempt's response body: the
// leg's MaxBodyBytes (a composition step's maxBodyBytes), else
// limits.maxResponseBodyBytes. A body over it is filter.ErrTooLarge.
func (l *leg) responseLimit() int64 {
	if a := l.attempt; a != nil && a.MaxBodyBytes > 0 {
		return a.MaxBodyBytes
	}
	return l.parent.limits.MaxResponseBodyBytes
}

// setResponseBody replaces this attempt's response body with b
// (filter.Message.SetReservedBody in onUpstreamResponseBody), of which the leg's
// account has held bytes: the text of a message in the reply of a call. A status
// that comes without one has no body to replace.
func (l *leg) setResponseBody(ctx context.Context, b []byte, held int64) error {
	f := l.replyForm()
	if a := l.attempt; f == nil && l.forms.unary && a != nil && a.Response != nil && a.Response.StatusCode != http.StatusOK {
		return filter.ErrNotAvailable
	}
	lb, err := l.gateResponse(ctx)
	if err != nil {
		return err
	}
	n := 0
	err = replace(&l.acct, f, lb.bytes(), b, held, l.responseLimit(), func(next []byte, held int64) error {
		n = len(next)
		return lb.replace(next, held, &l.acct)
	})
	if err != nil {
		return err
	}
	resp := l.attempt.Response
	resp.ContentLength = int64(n)
	setBodyFields(resp.Header, n)
	l.respDec.drop(&l.acct)
	l.respText.drop(&l.acct)
	l.respV.Body = nil
	return nil
}

// outHeader returns the attempt's outgoing request header map.
func (l *leg) outHeader() http.Header {
	if a := l.attempt; a != nil && a.Request != nil && a.Request.Header != nil {
		return a.Request.Header
	}
	return l.scratchHeader()
}

// inHeader returns the attempt's response header map.
func (l *leg) inHeader() http.Header {
	if a := l.attempt; a != nil && a.Response != nil && a.Response.Header != nil {
		return a.Response.Header
	}
	return l.scratchHeader()
}

// scratchHeader returns an empty header map for a message without one, so
// a Filter never writes into a nil map.
func (l *leg) scratchHeader() http.Header {
	if l.scratch == nil {
		l.scratch = make(http.Header)
	}
	return l.scratch
}

// legBody is a leg response body the exchange gated or a Filter replaced:
// the bytes, read from the first byte. It owns them and their reservation
// until Close, independent of the leg state, because the response may
// stream to the client after the leg ended. Close also closes the original
// body. It is safe for concurrent use.
type legBody struct {
	mu     sync.Mutex
	q      body.Request
	orig   io.ReadCloser
	rd     io.ReadCloser
	closed bool
}

var _ io.ReadCloser = (*legBody)(nil)

// Read reads the body; errClosed after Close.
func (b *legBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, errClosed
	}
	if b.rd == nil {
		rd, err := b.q.Open()
		if err != nil {
			return 0, err
		}
		b.rd = rd
	}
	return b.rd.Read(p)
}

// Close returns the buffer and reservation and closes the original body;
// a second Close does nothing.
func (b *legBody) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed, b.rd = true, nil
	b.q.Reset()
	orig := b.orig
	b.orig = nil
	b.mu.Unlock()
	if orig == nil {
		return nil
	}
	return orig.Close()
}

// bytes returns the body; nil for an empty one.
func (b *legBody) bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, _ := b.q.Gated()
	return v
}

// replace makes p the body, of which from has held bytes
// (body.Request.ReplaceReserved: reserved, copied when it shares the gate's
// memory); a reader not yet started reads p.
func (b *legBody) replace(p []byte, held int64, from *body.Account) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errClosed
	}
	if err := b.q.ReplaceReserved(p, held, from); err != nil {
		return err
	}
	b.rd = nil
	return nil
}

// legView is a leg's handle as the filter.Exchange of its upstream-leg
// Phases: the client request read-only (filter.Exchange documents what a
// leg view does not do). Once the handle is released, every method does
// nothing and reports zero values: a view kept past its leg never reaches
// the leg's next owner.
type legView legHandle

var _ filter.Exchange = (*legView)(nil)

// state returns the leg state, nil once the handle is released.
func (v *legView) state() *leg { return (*legHandle)(v).leg() }

// parent returns the leg's request, nil once the handle is released.
func (v *legView) parent() *Request {
	if l := v.state(); l != nil {
		return l.parent
	}
	return nil
}

// RequestID implements filter.Exchange.
func (v *legView) RequestID() string {
	if x := v.parent(); x != nil {
		return x.requestID()
	}
	return ""
}

// Now implements filter.Exchange.
func (v *legView) Now() time.Time {
	if x := v.parent(); x != nil {
		return x.start
	}
	return time.Time{}
}

// Listener implements filter.Exchange.
func (v *legView) Listener() string {
	if x := v.parent(); x != nil {
		return x.listener
	}
	return ""
}

// Route implements filter.Exchange.
func (v *legView) Route() *expr.Route {
	if x := v.parent(); x != nil {
		return x.vars.Route
	}
	return nil
}

// Method implements filter.Exchange.
func (v *legView) Method() string {
	if x := v.parent(); x != nil {
		return x.req.Method
	}
	return ""
}

// Scheme implements filter.Exchange.
func (v *legView) Scheme() string {
	if x := v.parent(); x != nil {
		return x.req.Scheme
	}
	return ""
}

// Host implements filter.Exchange.
func (v *legView) Host() string {
	if x := v.parent(); x != nil {
		return x.req.Host
	}
	return ""
}

// Path implements filter.Exchange.
func (v *legView) Path() string {
	if x := v.parent(); x != nil {
		return x.path
	}
	return ""
}

// Received implements filter.Exchange: the client request as it arrived.
func (v *legView) Received() filter.Received {
	if x := v.parent(); x != nil {
		return x.received()
	}
	return filter.Received{}
}

// Header implements filter.Exchange: the client request headers, read-only
// on a leg (the outgoing request's are Message().Header()).
func (v *legView) Header() http.Header {
	if x := v.parent(); x != nil {
		return x.hdr
	}
	return nil
}

// Source implements filter.Exchange.
func (v *legView) Source() filter.Source {
	if x := v.parent(); x != nil {
		return x.src
	}
	return filter.Source{}
}

// TLS implements filter.Exchange.
func (v *legView) TLS() *filter.ConnTLS {
	if x := v.parent(); x != nil {
		return x.tls
	}
	return nil
}

// Message implements filter.Exchange: the outgoing request in
// onUpstreamRequest, the attempt's response in the response Phases, and in
// Finish the response when one arrived, else the request.
func (v *legView) Message() filter.Message {
	h := (*legHandle)(v)
	l := h.leg()
	if l == nil {
		return (*legRequestMessage)(h)
	}
	switch l.ph {
	case phase.OnUpstreamRequest:
		return (*legRequestMessage)(h)
	case phase.OnUpstreamResponseHeaders, phase.OnUpstreamResponseBody:
		return (*legResponseMessage)(h)
	default:
		if a := l.attempt; a != nil && a.Response != nil {
			return (*legResponseMessage)(h)
		}
		return (*legRequestMessage)(h)
	}
}

// Protocol implements filter.Exchange: the request's decoded request.
func (v *legView) Protocol() any {
	if x := v.parent(); x != nil {
		return x.proto
	}
	return nil
}

// Leg implements filter.Exchange: the current attempt.
func (v *legView) Leg() *filter.Leg {
	if l := v.state(); l != nil {
		return l.attempt
	}
	return nil
}

// Chunk implements filter.Exchange: the chunk SetChunk set.
func (v *legView) Chunk() filter.Chunk {
	if l := v.state(); l != nil {
		return l.chunk
	}
	return nil
}

// Vars implements filter.Exchange.
func (v *legView) Vars() *expr.Vars {
	if l := v.state(); l != nil {
		return l.activation()
	}
	return new(expr.Vars)
}

// Identity implements filter.Exchange: the request's identity.
func (v *legView) Identity() *filter.Identity {
	if x := v.parent(); x != nil {
		return x.ident
	}
	return nil
}

// SetIdentity implements filter.Exchange: filter.ErrNotAvailable on a leg.
func (*legView) SetIdentity(*filter.Identity) error { return filter.ErrNotAvailable }

// StateBudget implements filter.Exchange.
func (v *legView) StateBudget() *statestore.RequestBudget { return (*legHandle)(v).Budget() }

// Reserve implements filter.Exchange: charged to the leg's account;
// filter.ErrNotAvailable once the leg ended.
func (v *legView) Reserve(n int64) error {
	if l := v.state(); l != nil {
		return l.acct.Reserve(n)
	}
	return filter.ErrNotAvailable
}

// Release implements filter.Exchange.
func (v *legView) Release(n int64) {
	if l := v.state(); l != nil {
		l.acct.Release(n)
	}
}

// LegResponse implements filter.Exchange: nothing on a leg, which ends
// before the request's leg response is known.
func (*legView) LegResponse() (int, http.Header) { return 0, nil }

// TeeResponse implements filter.Exchange: nil on a leg.
func (*legView) TeeResponse(int64) filter.Tee { return nil }

// ReplaceResponse implements filter.Exchange: nothing on a leg.
func (*legView) ReplaceResponse(*filter.Response) {}

// AddRateLimitField implements filter.Exchange: nothing on a leg.
func (*legView) AddRateLimitField(filter.RateLimitField) {}

// Charge implements filter.Exchange: a leg keeps no record, so the caller
// charges as the first.
func (*legView) Charge(filter.Counter) (*filter.Charge, bool) { return nil, true }

// SetCacheResult implements filter.Exchange: nothing on a leg.
func (*legView) SetCacheResult(string) {}

// SetValidators implements filter.Exchange: nothing on a leg.
func (*legView) SetValidators(string, string) {}

// AddUsage implements filter.Exchange: a model call of the leg's request.
func (v *legView) AddUsage(r usage.Record) {
	if x := v.parent(); x != nil {
		x.addUsage(r)
	}
}

// Annotate implements filter.Exchange.
func (v *legView) Annotate(key string, val slog.Value) {
	if l := v.state(); l != nil && l.span != nil {
		l.span.SetAttr(key, val)
	}
}

// Final implements filter.Exchange: the zero value on a leg, which ends
// before the request does.
func (*legView) Final() filter.Final { return filter.Final{} }

// PolicyState implements filter.Exchange: the calling Policy's slot on
// this leg; once the leg ended, a slot of its own that nothing reads.
func (v *legView) PolicyState() *any {
	if l := v.state(); l != nil {
		return l.slots.at(l.cur)
	}
	return new(any)
}

// SharedState implements filter.Exchange: the calling Policy's slot of
// the leg's request, which every leg of the request shares; once the leg
// ended, a slot of its own that nothing reads.
func (v *legView) SharedState() *filter.SharedSlot {
	l := v.state()
	if l == nil || l.parent == nil {
		return new(filter.SharedSlot)
	}
	return l.parent.sharedAt(l.cur)
}

// Stripe implements filter.Exchange.
func (v *legView) Stripe() emit.Stripe {
	if x := v.parent(); x != nil {
		return x.stripe
	}
	return 0
}

// Excluder implements filter.Exchange: that of the leg's request; never nil.
func (v *legView) Excluder() emit.Excluder {
	if x := v.parent(); x != nil {
		return x.callClock
	}
	return emit.NoopExcluder()
}

// RouteMetrics implements filter.Exchange; never nil.
func (v *legView) RouteMetrics() *emit.RouteMetrics {
	if x := v.parent(); x != nil {
		return x.routeMetrics()
	}
	return &v.l.pool.noop
}

// Internal implements filter.Exchange: filter.ErrNotAvailable on a leg.
func (*legView) Internal(context.Context, *filter.InternalRequest) (*filter.InternalResponse, error) {
	return nil, filter.ErrNotAvailable
}
