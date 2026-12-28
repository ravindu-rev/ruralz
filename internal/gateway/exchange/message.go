// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package exchange

import (
	"context"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/expr"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/phase"
	"github.com/ravindu-rev/ruralz/internal/routematch"
)

// The four filter.Message views (filter.Message documents the methods).
// Each is a conversion of the Request or leg handle it belongs to, so
// returning one allocates nothing.
var (
	_ filter.Message = (*requestMessage)(nil)
	_ filter.Message = (*responseMessage)(nil)
	_ filter.Message = (*legRequestMessage)(nil)
	_ filter.Message = (*legResponseMessage)(nil)
)

// requestMessage is the client request, the message of onRequestHeaders,
// onRequestBody and onRoute. Its body is available in onRequestBody and
// onRoute once PrepareBody gated it.
type requestMessage Request

// Header returns the client request's live header map.
func (m *requestMessage) Header() http.Header { return m.hdr }

// Body returns the gated request body, the JSON form of one that is a message;
// filter.ErrNotAvailable outside onRequestBody and onRoute or when the body
// streams.
func (m *requestMessage) Body(context.Context) ([]byte, error) {
	x := (*Request)(m)
	if !x.requestPhase() {
		return nil, filter.ErrNotAvailable
	}
	if _, ok := x.gatedRequest(); !ok {
		return nil, filter.ErrNotAvailable
	}
	b, err := x.requestText()
	return b, toPolicy(err)
}

// SetBody replaces the gated request body (body.Request.Replace) for the
// later Policies and every leg, one that is a message by the message that b is
// the JSON form of; filter.ErrNotAvailable where Body is.
func (m *requestMessage) SetBody(ctx context.Context, b []byte) error {
	return m.SetReservedBody(ctx, b, 0)
}

// SetReservedBody is SetBody with held bytes of the request's account.
func (m *requestMessage) SetReservedBody(_ context.Context, b []byte, held int64) error {
	x := (*Request)(m)
	was, ok := x.gatedRequest()
	if !ok || !x.requestPhase() {
		return filter.ErrNotAvailable
	}
	err := replace(&x.acct, x.forms.request, was, b, held, x.limits.MaxRequestBodyBytes, func(next []byte, held int64) error {
		x.letGo(false)
		return x.reqBody.ReplaceReserved(next, held, &x.acct)
	})
	if err != nil {
		return err
	}
	setBodyFields(x.hdr, len(b))
	x.invalidateRequestView()
	return nil
}

// replace has set put b, a Policy's body of which acct has held bytes, in the place
// of was: b itself or, for f, the form of a message, the message that b is the text
// of. That is made before anything changes, so a b that fits no message leaves the
// body as it was. set gets the new body and how many bytes of acct are its own, which
// it takes over unless it returns an error. After an error of replace the held bytes
// are still the Policy's (filter.Message.SetReservedBody).
func replace(
	acct *body.Account, f snapshot.Form, was, b []byte, held, limit int64, set func(next []byte, held int64) error,
) error {
	if f == nil {
		return set(b, held)
	}
	next, err := converted(acct, f, was, b, limit)
	if err != nil {
		return toPolicy(err)
	}
	if err := set(next, int64(cap(next))); err != nil {
		acct.Release(int64(cap(next)))
		return err
	}
	acct.Release(held)
	return nil
}

// Decoded returns the shared decoded request body, the value CEL reads as
// request.body; filter.ErrNotAvailable where Body is.
func (m *requestMessage) Decoded(context.Context) (expr.Value, error) {
	x := (*Request)(m)
	if _, ok := x.gatedRequest(); !ok || !x.requestPhase() {
		return nil, filter.ErrNotAvailable
	}
	d, ok := x.requestView()
	if !ok {
		return nil, filter.ErrNotAvailable
	}
	return d.value()
}

// RawQuery returns the client request's raw query.
func (m *requestMessage) RawQuery() string { return m.req.RawQuery() }

// SetRawQuery replaces the client request's raw query, which CEL
// request.query and the Forwarder read. All of it is then written by Policies
// (snapshot.Outbound.Written).
func (m *requestMessage) SetRawQuery(q string) {
	m.req.SetRawQuery(q)
	m.written.Reset(q)
}

// EditQuery changes the client request's raw query and what Policies wrote of
// it (snapshot.Outbound.Written) by the same edits, so a parameter that the
// client sent too, with the value a Policy gives it, is the Policy's.
func (m *requestMessage) EditQuery(edits ...httpfield.QueryEdit) {
	if q, changed := editQuery(&m.editor, m.req.RawQuery(), edits); changed {
		m.req.SetRawQuery(q)
	}
	m.written.Edit(edits...)
}

// editQuery returns the raw query with edits applied and whether they changed
// it. q is storage that it leaves empty.
func editQuery(q *httpfield.Query, raw string, edits []httpfield.QueryEdit) (string, bool) {
	q.Reset(raw)
	changed := q.Edit(edits...)
	if changed {
		raw = q.String()
	}
	q.Reset("")
	return raw, changed
}

// Path returns the path the client request is forwarded with, CEL
// request.path: the normalized path, or the one a transform.request
// rewrote it to.
func (m *requestMessage) Path() string { return m.req.Path }

// SetPath rewrites the forwarded path, which every plain upstreams leg
// sends and CEL request.path, composition pathExpressions included, reads
// from then on; Exchange.Path, the Router's match, the access record and
// /tap keep the client's path (docs/architecture/03-data-plane.md
// "Transform Policies").
func (m *requestMessage) SetPath(p string) { m.req.Path = p }

// Status returns 0: a request has none.
func (*requestMessage) Status() int { return 0 }

// Generated reports false.
func (*requestMessage) Generated() bool { return false }

// responseMessage is the client response, the message of onResponse (and
// read-only in onLog). Its body is available in onResponse: a generated
// response's literal body, or the Upstream body gated within
// limits.maxResponseBodyBytes when the Route gates it.
type responseMessage Request

// Header returns the client response's live header map; before a response
// is set, an empty map that later Phases keep.
func (m *responseMessage) Header() http.Header {
	x := (*Request)(m)
	if x.resp.header == nil {
		x.resp.header = x.nextHeader()
	}
	return x.resp.header
}

// Body returns the client response body in onResponse.
func (m *responseMessage) Body(ctx context.Context) ([]byte, error) {
	x := (*Request)(m)
	if x.ph != phase.OnResponse {
		return nil, filter.ErrNotAvailable
	}
	return x.responseBody(ctx)
}

// SetBody replaces the client response body in onResponse; every started
// tee stops, since it copied the old response.
func (m *responseMessage) SetBody(ctx context.Context, b []byte) error {
	return m.SetReservedBody(ctx, b, 0)
}

// SetReservedBody is SetBody with held bytes of the request's account.
func (m *responseMessage) SetReservedBody(ctx context.Context, b []byte, held int64) error {
	x := (*Request)(m)
	if x.ph != phase.OnResponse {
		return filter.ErrNotAvailable
	}
	return x.setResponseBody(ctx, b, held)
}

// Decoded returns the decoded client response body in onResponse, the
// value CEL reads as response.body.
func (m *responseMessage) Decoded(ctx context.Context) (expr.Value, error) {
	x := (*Request)(m)
	if x.ph != phase.OnResponse {
		return nil, filter.ErrNotAvailable
	}
	d := x.responseView(ctx)
	if !x.resp.generated {
		x.respV.Body = d.cel()
	}
	return d.value()
}

// RawQuery returns "": a response has none.
func (*responseMessage) RawQuery() string { return "" }

// SetRawQuery does nothing on a response.
func (*responseMessage) SetRawQuery(string) {}

// EditQuery does nothing on a response.
func (*responseMessage) EditQuery(...httpfield.QueryEdit) {}

// Path returns "": a response has none.
func (*responseMessage) Path() string { return "" }

// SetPath does nothing on a response.
func (*responseMessage) SetPath(string) {}

// Status returns the client response status.
func (m *responseMessage) Status() int { return m.resp.status }

// Generated reports a Filter- or Node-generated response.
func (m *responseMessage) Generated() bool { return m.resp.generated }

// legRequestMessage is the attempt's outgoing request, the message of
// onUpstreamRequest. Its body is the client's gated input, the same each
// attempt, until a Filter sets this attempt's body. Like the leg's view,
// it is its handle: once the handle is released it is an empty request
// whose writes reach nothing.
type legRequestMessage legHandle

// state returns the leg state in onUpstreamRequest; nil in another Phase
// and once the handle is released.
func (m *legRequestMessage) state() *leg {
	if l := (*legHandle)(m).leg(); l != nil && l.ph == phase.OnUpstreamRequest {
		return l
	}
	return nil
}

// Header returns the outgoing request's header map.
func (m *legRequestMessage) Header() http.Header {
	if l := (*legHandle)(m).leg(); l != nil {
		return l.outHeader()
	}
	return http.Header{}
}

// Body returns this attempt's request body in onUpstreamRequest, the JSON form
// of one that is a message; filter.ErrNotAvailable when the client body streams
// and none was set.
func (m *legRequestMessage) Body(context.Context) ([]byte, error) {
	l := m.state()
	if l == nil {
		return nil, filter.ErrNotAvailable
	}
	b, ok, err := l.requestText()
	if !ok {
		return nil, filter.ErrNotAvailable
	}
	return b, toPolicy(err)
}

// SetBody makes b, or the message that b is the JSON form of, this attempt's
// outgoing body in onUpstreamRequest; the client's input is unchanged, so the
// next attempt starts from it again. filter.ErrNotAvailable for a request that
// is a stream of messages.
func (m *legRequestMessage) SetBody(ctx context.Context, b []byte) error {
	return m.SetReservedBody(ctx, b, 0)
}

// SetReservedBody is SetBody with held bytes of the leg's account.
func (m *legRequestMessage) SetReservedBody(_ context.Context, b []byte, held int64) error {
	l := m.state()
	if l == nil {
		return filter.ErrNotAvailable
	}
	return l.setRequestBody(b, held)
}

// Decoded returns the decoded body of this attempt's request in
// onUpstreamRequest.
func (m *legRequestMessage) Decoded(context.Context) (expr.Value, error) {
	l := m.state()
	if l == nil {
		return nil, filter.ErrNotAvailable
	}
	d, ok := l.requestDecoded()
	if !ok {
		return nil, filter.ErrNotAvailable
	}
	return d.value()
}

// RawQuery returns the outgoing request's raw query.
func (m *legRequestMessage) RawQuery() string {
	l := (*legHandle)(m).leg()
	if l == nil {
		return ""
	}
	if a := l.attempt; a != nil && a.Request != nil && a.Request.URL != nil {
		return a.Request.URL.RawQuery
	}
	return l.req.RawQuery()
}

// SetRawQuery replaces the outgoing request's raw query and CEL
// request.query on the leg.
func (m *legRequestMessage) SetRawQuery(q string) {
	l := (*legHandle)(m).leg()
	if l == nil {
		return
	}
	if a := l.attempt; a != nil && a.Request != nil && a.Request.URL != nil {
		a.Request.URL.RawQuery = q
	}
	l.req.SetRawQuery(q)
}

// EditQuery changes the outgoing request's raw query and CEL request.query on
// the leg.
func (m *legRequestMessage) EditQuery(edits ...httpfield.QueryEdit) {
	l := (*legHandle)(m).leg()
	if l == nil {
		return
	}
	if q, changed := editQuery(&l.editor, m.RawQuery(), edits); changed {
		m.SetRawQuery(q)
	}
}

// Path returns the outgoing request's path, CEL request.path on the leg.
func (m *legRequestMessage) Path() string {
	l := (*legHandle)(m).leg()
	if l == nil {
		return ""
	}
	return l.req.Path
}

// SetPath rewrites this attempt's outgoing path and CEL request.path on
// the leg; the next attempt starts from the client's forwarded path again
// (docs/architecture/03-data-plane.md "Transform Policies": at Upstream
// scope the rewrite changes only its attempt's path).
func (m *legRequestMessage) SetPath(p string) {
	l := (*legHandle)(m).leg()
	if l == nil {
		return
	}
	if a := l.attempt; a != nil && a.Request != nil && a.Request.URL != nil {
		routematch.SetRequestPath(a.Request.URL, p)
	}
	l.req.Path = p
}

// Status returns 0: a request has none.
func (*legRequestMessage) Status() int { return 0 }

// Generated reports false.
func (*legRequestMessage) Generated() bool { return false }

// legResponseMessage is the attempt's response, the message of
// onUpstreamResponseHeaders and onUpstreamResponseBody. Its body is
// available in onUpstreamResponseBody, gated within the leg's
// MaxBodyBytes, else limits.maxResponseBodyBytes. An attempt without a
// response has an empty one: status 0, a header map that a new attempt
// clears, no body. Once the handle is released it is an empty response
// whose writes reach nothing.
type legResponseMessage legHandle

// state returns the leg state in onUpstreamResponseBody; nil in another
// Phase and once the handle is released.
func (m *legResponseMessage) state() *leg {
	if l := (*legHandle)(m).leg(); l != nil && l.ph == phase.OnUpstreamResponseBody {
		return l
	}
	return nil
}

// Header returns the response's live header map.
func (m *legResponseMessage) Header() http.Header {
	if l := (*legHandle)(m).leg(); l != nil {
		return l.inHeader()
	}
	return http.Header{}
}

// Body returns the gated response body in onUpstreamResponseBody, the JSON form
// of one that is a message.
func (m *legResponseMessage) Body(ctx context.Context) ([]byte, error) {
	l := m.state()
	if l == nil {
		return nil, filter.ErrNotAvailable
	}
	lb, err := l.gateResponse(ctx)
	if err != nil {
		return nil, err
	}
	if f := l.replyForm(); f != nil {
		b, err := l.respText.of(f, &l.acct, lb.bytes(), l.responseLimit())
		return b, toPolicy(err)
	}
	return lb.bytes(), nil
}

// SetBody replaces the response body in onUpstreamResponseBody.
func (m *legResponseMessage) SetBody(ctx context.Context, b []byte) error {
	return m.SetReservedBody(ctx, b, 0)
}

// SetReservedBody is SetBody with held bytes of the leg's account.
func (m *legResponseMessage) SetReservedBody(ctx context.Context, b []byte, held int64) error {
	l := m.state()
	if l == nil {
		return filter.ErrNotAvailable
	}
	return l.setResponseBody(ctx, b, held)
}

// Decoded returns the decoded response body in onUpstreamResponseBody, the
// value CEL reads as response.body.
func (m *legResponseMessage) Decoded(ctx context.Context) (expr.Value, error) {
	l := m.state()
	if l == nil {
		return nil, filter.ErrNotAvailable
	}
	d := l.responseDecoded(ctx)
	l.respV.Body = d.cel()
	return d.value()
}

// RawQuery returns "": a response has none.
func (*legResponseMessage) RawQuery() string { return "" }

// SetRawQuery does nothing on a response.
func (*legResponseMessage) SetRawQuery(string) {}

// EditQuery does nothing on a response.
func (*legResponseMessage) EditQuery(...httpfield.QueryEdit) {}

// Path returns "": a response has none.
func (*legResponseMessage) Path() string { return "" }

// SetPath does nothing on a response.
func (*legResponseMessage) SetPath(string) {}

// Status returns the response status; 0 without a response.
func (m *legResponseMessage) Status() int {
	if l := (*legHandle)(m).leg(); l != nil {
		if a := l.attempt; a != nil && a.Response != nil {
			return a.Response.StatusCode
		}
	}
	return 0
}

// Generated reports false: a leg's response comes from its Upstream.
func (*legResponseMessage) Generated() bool { return false }
