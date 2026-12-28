// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// mediaTypeGRPC is the content type that the response to a call has for Policies,
// whichever protocol its Upstream speaks.
const mediaTypeGRPC = "application/grpc"

// reversed is one call of a Route to http Upstreams. Each leg sends the request that
// the call is by the rules of its Upstream.
type reversed struct {
	s *Server
	// get tells that the client, or the Response Cache in its place, may have the
	// answer already: the call is a Connect GET.
	get bool
	// form is that of the reply for Policies and the client.
	form snapshot.Form
	// o, by, rule and sent are those of the last request.
	o    *snapshot.Outbound
	by   *transcode.Transcoder
	rule *httprule.Binding
	sent *snapshot.Sent
}

var _ snapshot.Transcoding = (*reversed)(nil)

// noRequest is the fault of a call to a method that no HTTP rule says a request of.
func noRequest() error { return unserved("the method has no HTTP request that the call could be") }

// sends reports whether the call has a request of the HTTP API behind the Route,
// where that is one. The rules have the method that the Policies before onRoute left.
func (v *served) sends(ctx context.Context) bool {
	if v.s.rules == nil {
		return true
	}
	if path, _ := filter.Target(v.c.Exchange()); v.s.rules.Sends(path) {
		return true
	}
	v.refuse(ctx, noRequest())
	return false
}

// Request implements snapshot.Transcoding. Its errors all have a code.
func (r *reversed) Request(_ context.Context, o *snapshot.Outbound, upstream string) (*snapshot.Sent, error) {
	path, _ := filter.Target(o.X)
	if !r.s.rules.Sends(path) {
		return nil, noRequest()
	}
	by, m := r.s.rules.Upstream(slices.Index(r.s.upstreams, upstream), path)
	msg := o.Body.Buffered()
	var rule *httprule.Binding
	var req *transcode.Request
	_, err := body.Build(o.X, len(msg), r.s.limits.MaxRequestBodyBytes, func(limit int64) ([]byte, error) {
		var err error
		switch rule, req, err = by.WriteRequest(m, msg, bytesOf(limit)); {
		case err != nil:
			return nil, explained(err, transcode.RequestError)
		case req.Raw:
			return nil, nil
		default:
			return req.Body, nil
		}
	})
	if err == nil {
		err = o.X.Reserve(int64(len(req.Path) + len(req.Query)))
	}
	if err != nil {
		if errors.Is(err, filter.ErrBudget) {
			err = errcode.Wrap(codeBudget, err)
		}
		return nil, err
	}
	r.o, r.by, r.rule = o, by, rule
	r.sent = &snapshot.Sent{
		Method: req.Method, Path: req.Path, RawQuery: req.Query, Header: requestHeader(o.X.Header(), req), Body: body.NewMade(req.Body, false),
	}
	return r.sent, nil
}

// Sent implements snapshot.Transcoding.
func (r *reversed) Sent() *snapshot.Sent { return r.sent }

// Response implements snapshot.Transcoding: the response to a unary call as a leg to a
// grpc Upstream has it, a message with its status behind it or the status alone. The
// response of the API is read as the Policies of its Upstream leave it, those of its
// events included.
func (r *reversed) Response(ctx context.Context, u *snapshot.UpstreamResponse) *snapshot.UpstreamResponse {
	if u.Generated == nil && r.o.Hooks != nil {
		r.o.Hooks.Whole(ctx, u)
	}
	if u.Generated != nil {
		r.given(u)
		return u
	}
	c := &content{}
	c.held.Bind(r.s.lib.budget, body.Gate, r.o.Stripe)
	var st *transcode.Status
	var err error
	same := r.unmodified(u)
	if !same {
		st, err = r.answer(ctx, u, c)
	}
	trailer := trailerOf(trailerSection(u))
	if u.Body != nil {
		_ = u.Body.Close()
	}
	u.Leg = nil
	switch {
	case err != nil:
		c.free()
		u.Header, u.Trailer, u.Body = maps.Clone(u.Header), nil, io.NopCloser(failed{err})
		delete(u.Header, headerContentLength)
	case same:
		u.Header, u.Trailer, u.Body = responseHeader(u.Header), nil, http.NoBody
	case st != nil:
		// Without trailer fields the API has sent one block, as gRPC calls it.
		u.Status, u.Header, u.Trailer, u.Body = st.Code.HTTPStatus(), responseHeader(u.Header), trailer, http.NoBody
		field.Of(st).Put(u.Header)
	default:
		if trailer == nil {
			trailer = http.Header{}
		}
		u.Status, u.Header, u.Trailer, u.Body = http.StatusOK, responseHeader(u.Header), trailer, c
		u.Header[headerContentType] = []string{mediaTypeGRPC}
	}
	return u
}

// unmodified reports whether u tells whoever asked that the answer it has still
// holds. That is a success of a Connect GET, for which the client, its browser or the
// Response Cache asks with the condition of HTTP.
func (r *reversed) unmodified(u *snapshot.UpstreamResponse) bool {
	h := r.sent.Header
	return r.get && u.Status == http.StatusNotModified && (len(h["If-None-Match"]) > 0 || len(h["If-Modified-Since"]) > 0)
}

// answer returns the status of the call that u ends, or nil and has c hold the
// message of the reply. The body of a failed response only adds to its status, so one
// that cannot be read, or that has no room, counts as none.
func (r *reversed) answer(ctx context.Context, u *snapshot.UpstreamResponse, c *content) (*transcode.Status, error) {
	res := &transcode.Response{Status: u.Status, ContentType: u.Header[headerContentType], Coded: sse.Coded(u.Header)}
	var src *stream.Gated
	var from io.Reader
	if u.Body != nil {
		src = &stream.Gated{R: u.Body}
		from = src
	}
	var msg []byte
	var st *transcode.Status
	text, err := body.ReadGate(ctx, from, -1, r.s.limits.MaxResponseBodyBytes, r.s.lib.budget, r.o.Stripe)
	if err == nil {
		res.Body = text.Bytes()
		msg, st, err = r.read(&c.held, res)
		text.Release()
	}
	if err != nil && !success(u.Status) && ctx.Err() == nil {
		res.Body = nil
		msg, st, err = r.read(&c.held, res)
	}
	if err != nil || st != nil {
		return st, err
	}
	c.r.Reset(msg)
	if src != nil && src.Cut {
		// A Policy ended the stream of events that the content is, on purpose: what
		// came is the reply, and not all there was.
		c.end = stream.ErrEnd
	}
	return nil, nil
}

// read returns the message that res, a response of the API, holds, charged to c, or the
// status of the call that it ends.
func (r *reversed) read(c body.Charger, res *transcode.Response) ([]byte, *transcode.Status, error) {
	var st *transcode.Status
	msg, err := body.Build(c, len(res.Body), r.s.limits.MaxResponseBodyBytes, func(limit int64) ([]byte, error) {
		var msg []byte
		var err error
		msg, st, err = r.by.ReadResponse(nil, r.rule, res, bytesOf(limit))
		return msg, explained(err, transcode.ReplyError)
	})
	return msg, st, err
}

// given makes the answer that a Policy of the Upstream gave itself that of a Policy of
// the Route. It knows the messages of the API, so the body of a success is read as the
// response of the API and becomes the JSON form of the reply; it is JSON unless the
// Policy says that it is something else. Any other answer has a status, with which the
// call ends.
func (r *reversed) given(u *snapshot.UpstreamResponse) {
	g := u.Generated
	if g.Code != "" || !success(g.Status) {
		return
	}
	if st, ok := field.StatusOf(g.Header); ok && st.Code != transcode.OK {
		return
	}
	res := &transcode.Response{Status: g.Status, ContentType: g.Header[headerContentType], Body: g.Body, Coded: sse.Coded(g.Header)}
	if len(res.ContentType) == 0 && len(r.sent.Header[headerAccept]) > 0 {
		res.ContentType = []string{mediaTypeJSON}
	}
	text, err := r.text(res)
	if err != nil {
		u.Generated = r.s.lib.undecided(err)
	} else {
		h := responseHeader(g.Header)
		h[headerContentType] = []string{mediaTypeJSON}
		u.Generated = &filter.Response{Status: http.StatusOK, Header: h, Body: text}
	}
	u.Status = u.Generated.Status
}

// text returns the JSON form of the reply that res, a success, holds. Its memory is
// charged to the request until that is over.
func (r *reversed) text(res *transcode.Response) ([]byte, error) {
	x := r.o.X
	msg, _, err := r.read(x, res)
	if err != nil {
		return nil, err
	}
	defer x.Release(int64(cap(msg)))
	return textOf(x, r.form, msg, r.s.limits.MaxResponseBodyBytes)
}

const (
	headerAccept    = "Accept"
	headerUserAgent = "user-agent"
)

// requestHeader returns the header section of the request req that a call with the
// header section h becomes. The metadata of the call are its fields, and the API
// learns of the client's user agent as from any other. What the client says of the
// answers it takes is about the call: the media type is that of the rule, and the leg
// asks for the rest (snapshot.Outbound.Readable).
func requestHeader(h http.Header, req *transcode.Request) http.Header {
	out := make(http.Header, len(h)+2)
	for name, values := range h {
		if lower := strings.ToLower(name); lower == headerUserAgent || !field.Reserved(lower) {
			out[name] = values
		}
	}
	httpfield.DropContent(out)
	delete(out, headerAccept)
	if req.Accept != "" {
		out[headerAccept] = []string{req.Accept}
	}
	if len(req.ContentType) > 0 {
		out[headerContentType] = req.ContentType
	}
	return out
}

// responseHeader returns the metadata in h, the header section of a response of the
// API, as that of the response to the call.
func responseHeader(h http.Header) http.Header {
	out := make(http.Header, len(h)+3)
	for name, values := range h {
		if !field.Reserved(strings.ToLower(name)) {
			out[name] = values
		}
	}
	httpfield.DropContent(out)
	return out
}

// trailerSection returns the trailer section of u, whose body was read to its end:
// net/http adds the fields that the response did not declare only then.
func trailerSection(u *snapshot.UpstreamResponse) http.Header {
	if b, ok := u.Body.(interface{ Trailer() http.Header }); ok {
		if h := b.Trailer(); h != nil {
			return h
		}
	}
	return u.Trailer
}
