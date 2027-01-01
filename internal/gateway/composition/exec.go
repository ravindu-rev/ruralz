// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/routematch"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// headerPartial is the field a response carries when an optional step was
	// left out.
	headerPartial = "Ruralz-Partial"
	// headerRetryAfter says when an Upstream wants to be asked again.
	headerRetryAfter = "Retry-After"
)

// exec runs step i: its target, its leg, and, for a step that gates its
// body, the body read whole, decoded for later steps and shaped for the
// merge. The outcome is in r.res[i]; a fault in the step is recovered as
// its failure (RZ-RT-015).
func (r *run) exec(ctx context.Context, i int) {
	st, res := &r.c.steps[i], &r.res[i]
	res.executed = true
	defer goroutine.Catch(func(f goroutine.Fault) {
		r.logPanic(ctx, st, f)
		r.fail(ctx, i, errcode.Wrap(CodeStepFailed, errPanic), nil, failOwn)
	})
	path, query, kind, err := r.target(ctx, st)
	if err != nil {
		r.fail(ctx, i, err, nil, kind)
		return
	}
	method := st.method
	if method == "" {
		method = r.incoming
	}
	res.method = method
	res.out = *r.o
	if method != r.incoming {
		// Only a step whose method is the incoming one sends the client
		// body.
		res.out.Body = nil
	}
	if st.gate() {
		// The engine reads this body, whatever representation the client takes.
		res.out.Readable = true
	}
	res.out.Unconditional = !r.getsConditions(i, method)
	t := upstream.Target{Step: st.name, Method: method, Path: path, RawQuery: query, MaxBodyBytes: st.maxBody}
	clk := r.c.e.clk
	res.sent = clk.Now()
	resp, err := st.leg.Leg(ctx, &res.out, t)
	res.received = clk.Now()
	res.ran, res.upstream = true, st.upstream
	if err != nil {
		r.legFailed(ctx, i, err)
		return
	}
	r.responded(ctx, i, resp)
}

// getsConditions reports whether step i, sent with method, gets the client's
// preconditions and its Range (docs/architecture/03-data-plane.md "Composition
// engine"):
//
//   - Those of a GET or HEAD speak of an answer that the client has. They go to
//     the step that answers by itself, when it is sent with GET or HEAD: in a
//     sequential composition the last one of the list, since of an earlier one
//     nobody knows yet whether it is the last to run, and in a conditional
//     composition the one that runs.
//   - Those of any other request guard what it changes. They go to every step
//     that is no GET or HEAD.
func (r *run) getsConditions(i int, method string) bool {
	if !reads(r.incoming) {
		return !reads(method)
	}
	if !reads(method) || r.c.steps[i].merges {
		return false
	}
	return r.c.mode == v1alpha1.CompositionModeConditional || i == len(r.c.steps)-1
}

// reads reports whether method asks for an answer and changes nothing: GET or HEAD.
func reads(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// take keeps the response resp: the leg Filter's, whose body, when it has
// one, nobody reads, or the Upstream's with its unread body.
func (res *result) take(resp *snapshot.UpstreamResponse) {
	res.answered = true
	if g := resp.Generated; g != nil {
		closeBody(resp.Body)
		res.gen, res.status, res.header, res.trailer = g, g.Status, g.Header, nil
		res.stream, res.source, res.leg = nil, nil, nil
		return
	}
	res.status, res.header, res.trailer = resp.Status, resp.Header, resp.Trailer
	res.stream, res.source, res.leg = resp.Body, resp.Source, resp.Leg
}

// ok reports whether the step got a 2xx response.
func (res *result) ok() bool { return res.status >= 200 && res.status <= 299 }

// target returns step st's path and raw query: its literal path, or its
// pathExpression result split at the first "?", the path checked with the
// hardening of the client path and the query for raw control bytes;
// without a "?", the client's raw query. A failure says whether a
// sibling's cancellation can have caused it.
func (r *run) target(ctx context.Context, st *step) (path, query string, kind failKind, err error) {
	if st.pathExpr == nil {
		if st.hasQuery {
			return st.path, st.query, failOwn, nil
		}
		return st.path, r.query, failOwn, nil
	}
	s, err := r.evalPath(ctx, st)
	if err != nil {
		return "", "", failIO, errcode.Wrap(ExpressionCode(ctx, r.o.X, err), err)
	}
	path, query, hasQuery := strings.Cut(s, "?")
	if err := routematch.CheckForwardPath(path); err != nil {
		return "", "", failOwn, errcode.Errorf(CodeStepFailed, "computed path refused: %w", err)
	}
	if !hasQuery {
		return path, r.query, failOwn, nil
	}
	if err := routematch.CheckForwardQuery(query); err != nil {
		return "", "", failOwn, errcode.Errorf(CodeStepFailed, "computed query refused: %w", err)
	}
	return path, query, failOwn, nil
}

// evalPath evaluates a step's pathExpression; a fault in the evaluation is
// a runtime error.
func (r *run) evalPath(ctx context.Context, st *step) (s string, err error) {
	defer goroutine.Catch(func(f goroutine.Fault) {
		r.logPanic(ctx, st, f)
		s, err = "", errPanic
	})
	return st.pathExpr.EvalString(&r.vars)
}

// legFailed records a leg that ended without a response: its code, or
// RZ-RT-015 for an error without one.
func (r *run) legFailed(ctx context.Context, i int, err error) {
	res := &r.res[i]
	if le := (*upstream.LegError)(nil); errors.As(err, &le) {
		res.upstream, res.endpoint, res.attempts, res.final = le.Upstream, le.Endpoint, le.Attempts, le.Final
	}
	if _, ok := errcode.CodeOf(err); !ok {
		err = errcode.Wrap(CodeStepFailed, err)
	}
	r.fail(ctx, i, err, nil, failIO)
}

// responded handles a step's response: a non-2xx result fails a step
// that merges at once and is deferred for one that does not; a declared
// length over maxBodyBytes fails it before any byte is read; a step that
// gates its body reads it, a stream of messages as the onChunk Policies of
// its leg leave them (snapshot.LegHooks.Whole), decodes it for later steps
// and shapes it for the merge, while any other keeps it unread for a possible
// passthrough.
func (r *run) responded(ctx context.Context, i int, resp *snapshot.UpstreamResponse) {
	st, res := &r.c.steps[i], &r.res[i]
	res.upstream, res.endpoint, res.attempts = resp.Upstream, resp.Endpoint, resp.Attempts
	if res.upstream == "" {
		res.upstream = st.upstream
	}
	res.take(resp)
	if st.gate() && r.o.Hooks != nil && (res.ok() || !st.merges) {
		if n := r.declared(res); n != 0 && n <= st.maxBody {
			r.o.Hooks.Whole(ctx, resp)
			res.take(resp)
		}
	}
	if !res.ok() {
		if st.merges {
			r.drop(res)
			r.refused(ctx, i)
			return
		}
		res.deferred = true
	}
	declared := r.declared(res)
	if declared > st.maxBody {
		r.drop(res)
		r.fail(ctx, i, errcode.Errorf(CodeStepFailed, "declared body of %d bytes over maxBodyBytes (%d)", declared, st.maxBody), nil, failOwn)
		return
	}
	if !st.gate() {
		return
	}
	if err := r.gateBody(ctx, i, declared); err != nil {
		r.bodyFailed(ctx, i, err)
		return
	}
	if st.readLater {
		if err := r.decodeForSteps(i); err != nil {
			r.fail(ctx, i, err, nil, failOwn)
			return
		}
	}
	if st.merges {
		if err := r.contribute(i); err != nil {
			r.fail(ctx, i, err, nil, failOwn)
			return
		}
		if r.c.read != nil {
			return
		}
		// The merge holds decoded values, not the body's bytes.
		buf := res.buf
		res.buf, res.data = nil, nil
		if buf != nil {
			buf.Release()
		}
	}
}

// declared returns the length a response declares for its body: a
// generated response's literal body, else a valid Content-Length; 0 for a
// response that cannot have content (to a HEAD, or 1xx, 204 or 304), and
// -1 when unknown.
func (r *run) declared(res *result) int64 {
	switch {
	case res.method == http.MethodHead, res.status < 200, res.status == http.StatusNoContent, res.status == http.StatusNotModified:
		return 0
	case res.gen != nil:
		return int64(len(res.gen.Body))
	}
	lines := res.header["Content-Length"]
	if len(lines) != 1 {
		return -1
	}
	n, err := strconv.ParseInt(lines[0], 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// gateBody reads step i's body whole within its maxBodyBytes, reserved
// from the buffer budget (body.ReadGate), and closes the leg's body, which
// ends its attempt. A stream that a Filter ended on purpose is whole with
// what came until then.
func (r *run) gateBody(ctx context.Context, i int, declared int64) error {
	res := &r.res[i]
	if res.gen != nil {
		if declared > 0 {
			res.data = res.gen.Body
		}
		return nil
	}
	rc := res.stream
	res.stream = nil
	if declared == 0 {
		closeBody(rc)
		return nil
	}
	whole := stream.Gated{R: rc}
	buf, err := body.ReadGate(ctx, &whole, declared, r.c.steps[i].maxBody, r.c.e.budget, r.o.Stripe)
	res.trailer = trailerOf(rc, res.trailer)
	closeBody(rc)
	if err != nil {
		return err
	}
	res.buf, res.data, res.cut = buf, buf.Bytes(), whole.Cut
	return nil
}

// bodyFailed records a failed body read: a stream that ended with a code, of
// an onChunk Policy or the cap of a chunk, keeps it, over maxBodyBytes is
// RZ-RT-015, a spent budget RZ-RT-004, and a read that failed an Upstream
// error, RZ-UP-003 when a deadline ended it, else RZ-UP-004 (a body cut
// before its end is no response).
func (r *run) bodyFailed(ctx context.Context, i int, err error) {
	if code, ok := errcode.CodeOf(err); ok {
		gen := &filter.Response{Status: errcode.Status(code), Code: code}
		if gen.Status == 0 {
			gen.Status = http.StatusBadGateway
		}
		r.fail(ctx, i, err, gen, failIO)
		return
	}
	switch {
	case errors.Is(err, body.ErrTooLarge):
		r.fail(ctx, i, errcode.Errorf(CodeStepFailed, "body over maxBodyBytes (%d): %w", r.c.steps[i].maxBody, err), nil, failOwn)
	case errors.Is(err, body.ErrBudget):
		r.fail(ctx, i, errcode.Wrap(CodeBudget, err), nil, failOwn)
	default:
		code := resilience.CodeReset
		if resilience.Classify(ctx, err) == resilience.KindTimeout {
			code = resilience.CodeTimeout
		}
		r.fail(ctx, i, errcode.Errorf(code, "read the step body: %w", err), nil, failIO)
	}
}

// decodeForSteps decodes step i's body for later steps
// (steps.<name>.body), within filter.DecodedLimitFactor times its
// maxBodyBytes and in memory reserved from the buffer budget: JSON null for a
// body that is empty, not JSON by its Content-Type, or not valid JSON, as
// response.body reads (docs/architecture/03-data-plane.md "Transform
// Policies").
func (r *run) decodeForSteps(i int) error {
	st, res := &r.c.steps[i], &r.res[i]
	res.celBody = nullBody{}
	dec := r.c.e.dec
	if len(res.data) == 0 || !jsonBody(res.header) || dec == nil {
		return nil
	}
	v, _, err := dec.DecodeJSON(res.data, body.DecodedCap(st.maxBody), &res.acct)
	switch {
	case errors.Is(err, expr.ErrTooLarge):
		return errcode.Errorf(CodeStepFailed, "decoded body over %d times maxBodyBytes: %w", filter.DecodedLimitFactor, err)
	case errors.Is(err, body.ErrBudget):
		return errcode.Wrap(CodeBudget, err)
	case err != nil:
		return nil //nolint:nilerr // a body that is not valid JSON reads as JSON null, not as a failed step.
	}
	res.celBody = v
	return nil
}

// contribute decodes step i's body for the merge under the Transform
// Policies rule and shapes it: the value at target, an array of objects
// with collection, else an object, with select and rename applied. The body of
// a Single is read by whoever made it.
func (r *run) contribute(i int) error {
	st, res := &r.c.steps[i], &r.res[i]
	switch {
	case len(res.data) == 0:
		return errcode.Errorf(CodeStepFailed, "merged body is empty")
	case !jsonBody(res.header):
		return errcode.Errorf(CodeStepFailed, "merged body is not JSON by its Content-Type")
	}
	if r.c.read != nil {
		a, err := r.c.read(res.data, &res.acct)
		switch {
		case errors.Is(err, body.ErrBudget):
			return errcode.Wrap(CodeBudget, err)
		case err != nil:
			return errcode.Wrap(CodeStepFailed, err)
		}
		res.answer = a
		return nil
	}
	tree, err := r.c.e.decode(res.data, body.DecodedCap(st.maxBody), &res.acct)
	switch {
	case errors.Is(err, body.ErrBudget):
		return errcode.Wrap(CodeBudget, err)
	case errors.Is(err, jsonval.ErrTooLarge):
		return errcode.Errorf(CodeStepFailed, "decoded body over %d times maxBodyBytes: %w", filter.DecodedLimitFactor, err)
	case err != nil:
		return errcode.Errorf(CodeStepFailed, "merged body is not valid JSON: %w", err)
	}
	v, err := st.shape(tree, &res.acct)
	switch {
	case errors.Is(err, body.ErrBudget):
		return errcode.Wrap(CodeBudget, err)
	case err != nil:
		return errcode.Wrap(CodeStepFailed, err)
	}
	res.contrib = v
	return nil
}

// decode returns the value of a body that costs at most limit, for the caller to
// change, in memory reserved on acct before it is taken.
func (e *Engine) decode(data []byte, limit int64, acct *body.Account) (any, error) {
	d, _ := e.decoders.Get().(*jsonval.Decoder)
	if d == nil {
		d = new(jsonval.Decoder)
	}
	defer e.decoders.Put(d)
	d.Reset(jsonval.Options{MaxCost: limit})
	v, _, _, err := d.DecodeWithin(data, acct)
	return v, err
}

// refused fails step i for its non-2xx result: with the leg Filter's response, when
// that is the result, which fails the request with its own status and code, else with
// CodeStepStatus, what the Upstream answered and how long its Retry-After asks to
// wait.
func (r *run) refused(ctx context.Context, i int) {
	res := &r.res[i]
	if res.gen == nil {
		res.refused = res.status
		res.retryAfter, _ = resilience.ParseRetryAfter(res.header.Get(headerRetryAfter), r.c.e.clk.Now())
	}
	r.fail(ctx, i, r.statusError(i), res.gen, failOwn)
}

// statusError is the failure of step i's non-2xx result: RZ-UP-011 for an
// Upstream's, the code of a leg Filter's response otherwise.
func (r *run) statusError(i int) error {
	res := &r.res[i]
	if g := res.gen; g != nil && g.Code != "" {
		return errcode.Errorf(g.Code, "step response %d", g.Status)
	}
	if res.gen != nil {
		return fmt.Errorf("composition: step response %d", res.status)
	}
	return errcode.Errorf(CodeStepStatus, "step response %d", res.status)
}

// drop closes the unread body of a step the request no longer needs.
func (r *run) drop(res *result) {
	closeBody(res.stream)
	res.stream = nil
}

// passthrough returns final step i's own response: a leg Filter's, the
// gated bytes, or the leg's body streamed and cut past maxBodyBytes with
// RZ-UP-009, with the leg and the Source that go on with a stream of
// messages. Its caching is that of restrict, which nothing in its trailer
// section changes, and it carries ruralz-partial: true when an optional step
// was left out.
func (r *run) passthrough(i int) *snapshot.UpstreamResponse {
	st, res := &r.c.steps[i], &r.res[i]
	upstreamName, endpoint, attempts := r.last()
	if g := res.gen; g != nil {
		return &snapshot.UpstreamResponse{Status: g.Status, Generated: r.generated(g, r.partial), Partial: r.partial, Upstream: upstreamName, Endpoint: endpoint, Attempts: attempts}
	}
	h := res.header
	if h == nil {
		h = make(http.Header, 1)
	}
	restricted := r.restrict(h)
	if r.partial {
		h[headerPartial] = []string{"true"}
	}
	out := &snapshot.UpstreamResponse{
		Status: res.status, Header: h, Trailer: res.trailer, Partial: r.partial,
		Upstream: upstreamName, Endpoint: endpoint, Attempts: attempts, Step: st.name,
	}
	if restricted {
		out.Trailer = withoutCaching(res.trailer)
	}
	switch {
	case res.buf != nil:
		held := &heldBody{buf: res.buf, data: res.data}
		if res.cut {
			held.end = stream.ErrEnd
		}
		out.Body = held
		res.buf, res.data = nil, nil
	case res.stream != nil:
		b := newLimitedBody(res.stream, st.maxBody)
		b.trailer, b.restricted = res.trailer, restricted
		out.Body, out.Leg = b, res.leg
		if res.source != nil {
			out.Source = &limitedSource{Source: res.source, left: st.maxBody}
		}
		res.stream = nil
	default:
		out.Body = &heldBody{}
	}
	return out
}

// generated returns the response g of the last step's leg Filter as the client gets it:
// with the caching of restrict and, when partial is set, ruralz-partial: true. These go on
// a copy, since g belongs to its Filter.
func (r *run) generated(g *filter.Response, partial bool) *filter.Response {
	c := *g
	c.Header = make(http.Header, len(g.Header)+3)
	maps.Copy(c.Header, g.Header)
	// The Node dates the response when it goes out.
	delete(c.Header, "Date")
	if !r.restrict(c.Header) && !partial {
		return g
	}
	if partial {
		c.Header[headerPartial] = []string{"true"}
	}
	return &c
}

// jsonBody reports whether the body under the header h is JSON to the Node
// (jsonval.IsJSONBody); a Content-Type that names more than one media type is
// ambiguous.
func jsonBody(h http.Header) bool { return jsonval.IsJSONBody(h) }

// nullBody is JSON null, what a later step reads as the body of a step
// whose body is not JSON.
type nullBody struct{}

// IsNull reports true.
func (nullBody) IsNull() bool { return true }

// AppendBody appends null.
func (nullBody) AppendBody(dst []byte) ([]byte, error) { return append(dst, "null"...), nil }

// Native returns nil, JSON null.
func (nullBody) Native() (any, error) { return nil, nil }
