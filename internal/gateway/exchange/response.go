// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// response is the client response onResponse acts on.
type response struct {
	set       bool
	status    int
	header    http.Header
	generated bool
	// cached is a response the Response Cache serves (filter.Response
	// Cached): no generated response, its literal body the stored one.
	cached bool
	// code and detail are a generated error response's RZ code and problem
	// detail, words says whose words its body has (filter.Response.Words), and literal
	// is a generated response's literal body.
	code, detail string
	words        bool
	literal      []byte
	// stream is the Upstream body; the handler closes it whatever happens.
	stream io.ReadCloser
	// gated is set when respBody holds the body: gated, or set by a
	// Filter; gateErr is a failed gate's error.
	gated   bool
	gateErr error
}

// SetResponse makes u the client response onResponse runs on: an Upstream
// response, or the response a leg Filter generated (u.Generated). The
// last leg's Upstream and Endpoint become CEL upstream. An Upstream
// response is the leg response Final.LegStatus reports; on a Route that
// tees its response (BodyNeeds.ResponseTee) its header is also copied
// before any onResponse Policy edits it, for the Response Cache store
// (filter.Exchange.LegResponse). One that is only the beginning of something
// (u.Live) is none for the Response Cache: it neither keeps it nor drops
// anything because of it.
func (x *Request) SetResponse(u *snapshot.UpstreamResponse) {
	if u == nil {
		return
	}
	x.up = expr.Upstream{Name: u.Upstream, Endpoint: u.Endpoint, Composed: u.Composed, Step: u.Step}
	x.vars.Upstream = nil
	if u.Upstream != "" {
		x.vars.Upstream = &x.up
	}
	x.legStatus, x.legHdr, x.legKept, x.legLost, x.legLostBudget = 0, nil, false, false, false
	if u.Generated != nil {
		x.setGenerated(u.Generated)
		x.resp.stream = u.Body
		return
	}
	x.clearResponse()
	h := u.Header
	if h == nil {
		h = x.nextHeader()
	}
	if !u.Live {
		x.keepLeg(u.Status, h)
	}
	x.resp = response{set: true, status: u.Status, header: h, stream: u.Body}
	x.respV = expr.Response{Status: u.Status, Header: h}
	x.vars.Response = &x.respV
}

// keepLeg keeps what the Response Cache store has to know of a leg response with
// the status and the header h.
func (x *Request) keepLeg(status int, h http.Header) {
	x.legStatus = status
	if x.route == nil || !x.route.Body.ResponseTee {
		return
	}
	if x.legHdr = h.Clone(); x.legHdr == nil {
		x.legHdr = http.Header{}
	}
}

// SetGenerated makes r, a Filter's short-circuit or a Node-generated
// response, the client response onResponse runs on; r.Header's fields are
// copied, so onResponse edits never reach r. A Cached r, which the
// Response Cache serves, is no generated response: its literal body is
// the body Policies read and rewrite, and CEL response.body decodes it.
func (x *Request) SetGenerated(r *filter.Response) {
	if r == nil {
		return
	}
	x.vars.Upstream = nil
	x.setGenerated(r)
}

// SetEnded makes r, which the client got in the place of its response because
// the ending protocol ended the request before the commit, the response onLog
// reads. CEL upstream stays that of the last leg.
func (x *Request) SetEnded(r *filter.Response) { x.setGenerated(r) }

// SetSent makes status the CEL response.status of onLog and of accessLog.when, for a
// response that its client gets with another one than the response Phases saw, as a refusal
// is that goes out in an event stream.
func (x *Request) SetSent(status int) { x.respV.Status = status }

// setGenerated replaces the client response with r, keeping the Upstream
// stream for the handler to close; any gate or Filter body is dropped. The code
// of r is CEL response.code from there on, for the Policies that still run.
func (x *Request) setGenerated(r *filter.Response) {
	h := x.nextHeader()
	for k, vs := range r.Header {
		// Clipped, so an append in onResponse never writes into r's arrays.
		h[k] = slices.Clip(vs)
	}
	stream := x.resp.stream
	x.clearResponse()
	x.resp = response{
		set: true, status: r.Status, header: h, generated: !r.Cached, cached: r.Cached,
		code: r.Code, detail: r.Detail, words: r.Words, literal: r.Body, stream: stream,
	}
	if r.Cached {
		x.resp.code, x.resp.detail = "", ""
		x.presentReply()
	}
	x.respV = expr.Response{Status: r.Status, Header: h, Code: x.resp.code}
	x.vars.Response = &x.respV
}

// presentReply has the client response describe the text of its message, where a
// Policy of the Route reads that.
func (x *Request) presentReply() {
	if x.replyForm() != nil && x.route != nil && x.route.Body.ResponseGate {
		presentJSON(x.resp.header)
	}
}

// nextHeader returns the generated header map not in use, cleared, and
// makes it the one in use.
func (x *Request) nextHeader() http.Header {
	x.genIdx ^= 1
	h := x.genHdr[x.genIdx]
	if h == nil {
		h = make(http.Header)
		x.genHdr[x.genIdx] = h
	}
	clear(h)
	return h
}

// clearResponse drops the response body state: the gate or Filter body and
// its reservation, the decoded view and every started tee.
func (x *Request) clearResponse() {
	x.letGo(true)
	x.respBody.Reset()
	x.resp.gated, x.resp.gateErr = false, nil
	x.invalidateResponseView()
	x.dropTees()
}

// GateResponse reads the Upstream response whole within
// limits.maxResponseBodyBytes, for a Route that gates it
// (BodyNeeds.ResponseGate, or DocumentGate for one that is no stream of
// messages), before onResponse. A body over the limit is
// filter.ErrTooLarge (502 RZ-UP-010), a refused reservation
// filter.ErrBudget (503 RZ-RT-004); body.Code maps them with
// body.SideResponse. An event stream that the Route deadline ended is
// filter.ErrStreamTimeout (504 RZ-RT-034). Of a stream that a Filter ended on
// purpose the client gets what came, which nothing stores. A generated
// response, or one already gated, needs nothing.
func (x *Request) GateResponse(ctx context.Context) error {
	r := &x.resp
	switch {
	case !r.set || r.generated || r.cached || r.gated:
		return nil
	case r.gateErr != nil:
		return r.gateErr
	}
	var src io.Reader
	if r.stream != nil {
		x.respGate.R = r.stream
		src = &x.respGate
	}
	events := x.GatesStream(r.header)
	err := x.respBody.Prepare(ctx, src, declaredLength(r.header), true, x.limits.MaxResponseBodyBytes, x.pool.budget, x.stripe)
	x.legLost = x.legLost || x.respGate.Cut
	x.respGate = stream.Gated{}
	if err != nil {
		if events {
			err = streamTimeout(ctx, err)
		}
		r.gateErr = err
		return err
	}
	r.gated = true
	if err := x.ReadyReply(); err != nil {
		// The client cannot have the message, whatever the Policies make of it.
		x.respBody.Reset()
		r.gated, r.gateErr = false, err
		return err
	}
	x.presentReply()
	return nil
}

// GateResult makes b the body of the client response, whole: the one result of an
// operation that a session carries, which its server has read itself
// (snapshot.SessionOperation). onResponse Policies read and rewrite it as a body that
// GateResponse has read. b over limits.maxResponseBodyBytes is filter.ErrTooLarge and a
// refused reservation filter.ErrBudget; body.Code maps them with body.SideResponse. The
// caller must not change b as long as x has it.
func (x *Request) GateResult(ctx context.Context, b []byte) error {
	x.clearResponse()
	// An empty body reads nothing: it binds the response body to the budget b is
	// reserved from.
	if err := x.respBody.Prepare(ctx, nil, 0, false, x.limits.MaxResponseBodyBytes, x.pool.budget, x.stripe); err != nil {
		return err
	}
	if err := body.CheckDeclared(int64(len(b)), x.limits.MaxResponseBodyBytes); err != nil {
		return err
	}
	// Room behind it is not for this body.
	if err := x.respBody.Replace(slices.Clip(b)); err != nil {
		return err
	}
	x.resp.gated = true
	return nil
}

// Streams reports whether a response with the header h is a stream of messages:
// an event stream, or one in the framing of the Route's protocol, which its
// Decoder knows (snapshot.Replayer).
func (x *Request) Streams(h http.Header) bool {
	if sse.Is(h) {
		return true
	}
	if x.route == nil {
		return false
	}
	r, ok := x.route.Decoder.(snapshot.Replayer)
	return ok && r.Streams(x.Exchange(), h)
}

// GatesStream implements snapshot.StreamGates: whether a gate that is about to
// read the body of a response with header h reads a stream of messages. It counts
// the request's first one (ruralz_sse_buffered_total): no Policy can act on such a
// stream while it runs, and its client gets nothing before it ended.
func (x *Request) GatesStream(h http.Header) bool {
	if x.req.Method == http.MethodHead || !x.Streams(h) {
		return false
	}
	if !x.sseBuffered {
		x.sseBuffered = true
		if c := x.routeMetrics().SSEBuffered; c != nil {
			c.Add(x.stripe, 1)
		}
	}
	return true
}

// streamTimeout returns err, the failure of a gate that read an event stream,
// as filter.ErrStreamTimeout when a deadline ended it: only the Route's bounds
// a response body.
func streamTimeout(ctx context.Context, err error) error {
	if timedOut(ctx, err) {
		return fmt.Errorf("%w: %w", filter.ErrStreamTimeout, err)
	}
	return err
}

// timedOut reports whether a deadline ended the read that failed with err.
func timedOut(ctx context.Context, err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(context.Cause(ctx), context.DeadlineExceeded)
}

// Codes of a response body that a gate could not read to its end, beside those
// of body.Code.
const (
	codeStreamTimeout = "RZ-RT-034"
	codeTimeout       = "RZ-UP-003"
	codeReset         = "RZ-UP-004"
	codeAfterCommit   = "RZ-UP-009"
)

// UnreadCode returns the code of err, which kept a gate from reading the
// response body of side to its end under ctx
// (docs/architecture/09-traffic-management-and-resilience.md "Error codes this
// document owns"): 502 RZ-UP-010, or RZ-RT-015 on a composition step, for a body
// over its limit, 503 RZ-RT-004 for a spent budget, 504 RZ-RT-034 for an event
// stream that a deadline ended and 504 RZ-UP-003 for any other body, the code a
// Policy ended the stream with, and 502 RZ-UP-004 for any other failed read. It
// is "" where neither did but the request ended: its client left, or the Node
// ended it.
func UnreadCode(ctx context.Context, err error, side body.Side) string {
	if errors.Is(err, filter.ErrStreamTimeout) {
		return codeStreamTimeout
	}
	// RZ-UP-009 tells of a response that was committed, which this one is not.
	if code, _ := errcode.CodeOf(err); code != "" && code != codeAfterCommit {
		return code
	}
	if code := body.Code(err, side); code != "" {
		return code
	}
	switch {
	case timedOut(ctx, err):
		return codeTimeout
	case ctx.Err() != nil:
		return ""
	default:
		return codeReset
	}
}

// responseBody returns what Policies read of the whole client response body in
// onResponse (wholeResponse): the text of one that is a message.
func (x *Request) responseBody(ctx context.Context) ([]byte, error) {
	b, err := x.wholeResponse(ctx)
	if err != nil {
		return nil, err
	}
	if f := x.replyForm(); f != nil {
		b, err = x.respText.of(f, &x.acct, b, x.limits.MaxResponseBodyBytes)
	}
	return b, toPolicy(err)
}

// wholeResponse returns the whole client response body for onResponse: the
// gated or replaced body, a generated response's literal body, or the
// Upstream body gated now when the Route gates it; filter.ErrNotAvailable
// otherwise.
func (x *Request) wholeResponse(ctx context.Context) ([]byte, error) {
	r := &x.resp
	switch {
	case !r.set:
		return nil, filter.ErrNotAvailable
	case r.gated:
		b, _ := x.respBody.Gated()
		return b, nil
	case r.generated, r.cached:
		return r.literal, nil
	case x.route == nil || !x.route.Body.ResponseGate:
		return nil, filter.ErrNotAvailable
	}
	if err := x.GateResponse(ctx); err != nil {
		return nil, err
	}
	b, _ := x.respBody.Gated()
	return b, nil
}

// setResponseBody replaces the client response body with b in onResponse
// (filter.Message.SetReservedBody), of which x's account has held bytes. A body
// that was not gated is replaced whole: the response body is first bound, empty,
// to the budget (an empty body reads nothing, so ctx is never used). The Response
// Cache stores the body the leg delivered, so on a Route that tees, the
// first replacement of a gated leg body keeps a copy of it, and a streamed
// one replaced whole is lost to the store; a tee still copying the old
// stream stops, while one already filled with the leg body stays. In the reply of
// a call b is the text of a message; a status that comes without a message has no
// body to replace.
func (x *Request) setResponseBody(ctx context.Context, b []byte, held int64) error {
	if !x.resp.set || x.forms.unary && !x.resp.generated && x.resp.status != http.StatusOK {
		return filter.ErrNotAvailable
	}
	f, was := x.replyForm(), []byte(nil)
	if f != nil {
		var err error
		if was, err = x.wholeResponse(ctx); err != nil {
			return err
		}
	}
	err := replace(&x.acct, f, was, b, held, x.limits.MaxResponseBodyBytes, func(next []byte, held int64) error {
		x.keepLegBody()
		if !x.resp.gated {
			_ = x.respBody.Prepare(ctx, nil, 0, false, 0, x.pool.budget, x.stripe)
		}
		x.letGo(true)
		return x.respBody.ReplaceReserved(next, held, &x.acct)
	})
	if err != nil {
		return err
	}
	x.resp.gated, x.resp.gateErr, x.resp.literal = true, nil, nil
	setBodyFields(x.resp.header, len(b))
	x.invalidateResponseView()
	x.dropCopyingTees()
	return nil
}

// keepLegBody copies the leg's body before an onResponse Policy first
// replaces it, on a Route that tees an Upstream response: a gated body is
// copied, charged to the request's account (legLostBudget when refused),
// and a streamed one is lost, as the handler will never write it.
func (x *Request) keepLegBody() {
	r := &x.resp
	if x.legKept || x.legLost || r.generated || r.cached || x.legStatus == 0 || x.route == nil || !x.route.Body.ResponseTee {
		return
	}
	if !r.gated {
		x.legLost = true
		return
	}
	b, _ := x.respBody.Gated()
	if err := x.acct.Reserve(jsonval.AllocSize(int64(len(b)), false)); err != nil {
		x.legLost, x.legLostBudget = true, true
		return
	}
	x.legBody = append(x.legBody[:0], b...)
	x.legKept = true
}

// dropCopyingTees stops the tees still copying the response stream, whose
// body was replaced; a tee already filled with the leg's body is kept.
func (x *Request) dropCopyingTees() {
	for _, t := range x.tees {
		if _, complete := t.Result(); !complete {
			t.Release()
		}
	}
}

// ensureResponseView builds the client response body's decoded view and
// puts it in response.body, for an Upstream response the Route gates (or
// one already gated or replaced); a generated response is never decoded
// for CEL, since the Policies reading response.body do not run on it.
func (x *Request) ensureResponseView(ctx context.Context) {
	r := &x.resp
	if x.respDec.done || !r.set || r.generated {
		return
	}
	if !r.gated && (x.route == nil || !x.route.Body.ResponseGate) {
		return
	}
	x.respV.Body = x.responseView(ctx).cel()
}

// responseView returns the decoded view of the client response body,
// building it once per body version; a body not available yet is not
// remembered, so a later gate still builds the view.
func (x *Request) responseView(ctx context.Context) *decoded {
	if x.respDec.done {
		return &x.respDec
	}
	b, err := x.responseBody(ctx)
	if err != nil {
		x.respDec = decoded{done: !errors.Is(err, filter.ErrNotAvailable), err: err}
		return &x.respDec
	}
	if x.replyForm() != nil && x.pool.dec != nil {
		// b is JSON, whatever the header section says.
		x.respDec = x.pool.decodeJSON(&x.acct, b, x.limits.MaxResponseBodyBytes)
		return &x.respDec
	}
	x.respDec = x.pool.decode(&x.acct, x.resp.header, b, x.limits.MaxResponseBodyBytes)
	return &x.respDec
}

// invalidateResponseView drops the response body's decoded view and its
// charge after the body changed.
func (x *Request) invalidateResponseView() {
	x.respDec.drop(&x.acct)
	x.respText.drop(&x.acct)
	x.respV.Body = nil
}

// replaceResponse replaces the uncommitted client response with r in
// onResponse (filter.Exchange.ReplaceResponse).
func (x *Request) replaceResponse(r *filter.Response) {
	if r == nil || x.ph != phase.OnResponse {
		return
	}
	x.setGenerated(r)
}

// Reply returns the client response to commit after onResponse; a buffered
// body is x's memory, valid until Put. The body of a message is its text for a
// client that gets it so, which ReadyReply made.
func (x *Request) Reply() snapshot.Reply {
	r := &x.resp
	out := snapshot.Reply{
		Status: r.status, Header: r.header, Generated: r.generated, Cached: r.cached,
		Code: r.code, Detail: r.detail, Words: r.words, Stream: r.stream,
	}
	switch {
	case r.gated:
		out.Body, _ = x.respBody.Gated()
		out.Buffered = true
	case r.literal != nil:
		out.Body, out.Buffered = r.literal, true
	}
	if x.forms.text && x.replyForm() != nil {
		out.Body, out.Buffered = x.respText.text, true
	}
	return out
}

// teeResponse starts the Response Cache store copy of the leg response's
// body for the calling Policy in onResponse (filter.Exchange.TeeResponse):
// the body as the leg delivered it, whatever an earlier onResponse Policy
// wrote to the client. A gated leg body, or the copy keepLegBody kept of
// one a Policy replaced, fills the tee at once; a streamed one is copied
// as the handler writes it (Tees). A body whose known length is over
// limit, or a negative limit, gets no tee and counts
// ruralz_cache_store_skipped_total{reason="size_limit"} on the Policy's
// handles, and one lost to a refused reservation counts buffer_budget;
// a generated or Cached response, a leg body lost to a replacement, and a
// Node without a budget get no tee.
func (x *Request) teeResponse(limit int64) filter.Tee {
	r := &x.resp
	if x.ph != phase.OnResponse || !r.set || r.generated || r.cached || x.pool.budget == nil {
		return nil
	}
	var skippedBy *[emit.NumSkipReasons]emit.Counter
	if p := x.cur; p != nil && p.Metrics != nil {
		skippedBy = &p.Metrics.StoreSkipped
	}
	skip := func(reason int) filter.Tee {
		if skippedBy != nil && skippedBy[reason] != nil {
			skippedBy[reason].Add(x.stripe, 1)
		}
		return nil
	}
	if x.legLost {
		if x.legLostBudget {
			return skip(emit.SkipBufferBudget)
		}
		return nil
	}
	body, whole := x.legBody, x.legKept
	if !whole && r.gated {
		body, whole = x.gatedLegBody(), true
	}
	n := int64(len(body))
	if !whole {
		n = declaredLength(r.header)
		if x.legHdr != nil {
			n = declaredLength(x.legHdr)
		}
	}
	if limit < 0 || n > limit {
		return skip(emit.SkipSizeLimit)
	}
	t := x.pool.budget.NewTee(limit, skippedBy, x.stripe)
	x.tees = append(x.tees, t)
	if whole {
		_, _ = t.Write(body)
		t.Complete()
	}
	return t
}

// gatedLegBody returns the gated client response body, which is the
// leg's own while no Policy replaced it.
func (x *Request) gatedLegBody() []byte {
	b, _ := x.respBody.Gated()
	return b
}

// dropTees stops every started tee: the response it copies was replaced,
// so its copy is never stored (Result reports none).
func (x *Request) dropTees() {
	for _, t := range x.tees {
		t.Release()
	}
}

// Tees returns the Response Cache tees Filters started in onResponse, for
// the handler to feed with the body it writes (body.Tee.Write or Reader,
// then Complete); a tee whose response was replaced copies nothing. The
// slice is x's memory, valid until Put, which releases the tees after
// Finish read them.
func (x *Request) Tees() []*body.Tee { return x.tees }

// addRateLimitField records f for the calling Policy, keeping the fields
// in request order of their Policies (filter.Exchange.AddRateLimitField):
// it goes after every field of a Policy that is not later than the
// calling one, so a batched member that completes after a later member
// decided in Prepare still lists first, and a Policy's own fields keep
// their order.
func (x *Request) addRateLimitField(f filter.RateLimitField) {
	i := len(x.rateLimits)
	for i > 0 && x.cur != nil && x.rateLimitBy[i-1] != nil && before(x.cur, x.rateLimitBy[i-1]) {
		i--
	}
	x.rateLimits = slices.Insert(x.rateLimits, i, f)
	x.rateLimitBy = slices.Insert(x.rateLimitBy, i, x.cur)
}

// RateLimitFields returns the applied limits Filters recorded, for the
// RateLimit-Policy and RateLimit fields the handler appends after
// onResponse. The slice is x's memory, valid until Put.
func (x *Request) RateLimitFields() []filter.RateLimitField { return x.rateLimits }
