// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package grpc

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/grpc/field"
	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/transcode"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

const (
	headerContentLength = "Content-Length"
	mediaTypeJSON       = "application/json"
)

// transcoder makes calls out of the requests of a Route with HTTP criteria.
type transcoder struct {
	lib    *Library
	rules  *transcode.Forward
	limits snapshot.Limits
}

var _ snapshot.Transcoder = (*transcoder)(nil)

// Transcoder returns the Transcoder of a Route to grpc Upstreams whose requests are
// calls by rules. limits are those of the Revision.
func (l *Library) Transcoder(rules *transcode.Forward, limits snapshot.Limits) snapshot.Transcoder {
	return &transcoder{lib: l, rules: rules, limits: limits}
}

// Transcode implements snapshot.Transcoder. The rules read the path that a Policy
// of the Route wrote, the one an http Upstream would get.
func (t *transcoder) Transcode(_ context.Context, o *snapshot.Outbound) error {
	x := o.X
	path, query := filter.Target(x)
	b, err := t.rules.Find(x.Method(), path)
	if err != nil {
		return unserved(err.Error())
	}
	h := x.Header()
	req := &transcode.Request{Method: x.Method(), Path: path, Query: query, ContentType: h[headerContentType], Coded: sse.Coded(h)}
	if o.Body != nil {
		req.Body = o.Body.Buffered()
	}
	by := t.rules.Transcoder()
	msg, err := body.Build(x, len(path)+len(query)+len(req.Body), t.limits.MaxRequestBodyBytes, func(limit int64) ([]byte, error) {
		msg, err := by.ReadRequest(nil, b, req, bytesOf(limit))
		return msg, explained(err, transcode.RequestError)
	})
	if err != nil {
		return err
	}
	o.Transcoded = &forwarded{
		t: t, b: b, x: x, stripe: o.Stripe, msg: msg, head: x.Method() == http.MethodHead,
		forms: snapshot.Forms{
			Request: &form{codec: by.Codec(), typ: b.Method().Input(), coded: transcode.RequestError},
			Reply:   &form{codec: by.Codec(), typ: b.Method().Output(), coded: transcode.ReplyError},
		},
	}
	return nil
}

// forwarded is one request of an HTTP API that is a call by the rule b.
type forwarded struct {
	t      *transcoder
	b      *httprule.Binding
	x      filter.Exchange
	stripe emit.Stripe
	// msg is the message of the call, and forms are those of its messages.
	msg   []byte
	forms snapshot.Forms
	// head tells that the client wants the header section of the response alone.
	head bool
	sent *snapshot.Sent
}

var _ snapshot.Transcoding = (*forwarded)(nil)

// Request implements snapshot.Transcoding. The leg starts behind onRoute, so what a
// Policy sets there goes to the Upstream with the other fields.
func (f *forwarded) Request(_ context.Context, o *snapshot.Outbound, _ string) (*snapshot.Sent, error) {
	client := o.X.Header()
	h := make(http.Header, len(client)+1)
	maps.Copy(h, client)
	httpfield.DropContent(h)
	h[headerContentType] = []string{mediaTypeJSON}
	f.sent = &snapshot.Sent{
		Method: http.MethodPost, Path: f.b.Method().Path(), Header: h, Body: body.NewMade(f.msg, true), Unary: true, Forms: f.forms,
	}
	return f.sent, nil
}

// Sent implements snapshot.Transcoding.
func (f *forwarded) Sent() *snapshot.Sent { return f.sent }

// Response implements snapshot.Transcoding: the reply in the form that the rule
// gives it, or the google.rpc.Status of a call that failed. The attempt is over once
// its message was read.
func (f *forwarded) Response(ctx context.Context, u *snapshot.UpstreamResponse) *snapshot.UpstreamResponse {
	if u.Generated != nil {
		f.given(u)
		return u
	}
	c := &content{}
	c.held.Bind(f.t.lib.budget, body.Gate, f.stripe)
	res, err := f.answer(ctx, u, c)
	if u.Body != nil {
		_ = u.Body.Close()
	}
	u.Leg = nil
	if err != nil {
		c.free()
		u.Header, u.Trailer, u.Body = maps.Clone(u.Header), nil, io.NopCloser(failed{err})
		delete(u.Header, headerContentLength)
		return u
	}
	u.Status, u.Header, u.Trailer, u.Body = res.Status, headerOf(u.Header, res), trailerOf(u.Trailer), c
	c.r.Reset(res.Body)
	if f.head {
		c.free()
		u.Trailer, u.Body = nil, http.NoBody
	}
	return u
}

// answer returns the response to the client that u stands for, with its memory
// charged to c.
func (f *forwarded) answer(ctx context.Context, u *snapshot.UpstreamResponse, c *content) (*transcode.Response, error) {
	if st, ok := field.StatusOf(u.Header); ok && st.Code != transcode.OK {
		return f.status(&c.held, &st)
	}
	if !success(u.Status) {
		// A Policy of the Upstream took the status of the call away, and left that of
		// the response.
		res, err := f.status(&c.held, &field.Status{Code: transcode.CodeFromHTTP(u.Status), Message: http.StatusText(u.Status)})
		if err != nil {
			return nil, err
		}
		res.Status = u.Status
		return res, nil
	}
	msg, err := body.ReadGate(ctx, u.Body, -1, f.t.limits.MaxResponseBodyBytes, f.t.lib.budget, f.stripe)
	if err != nil {
		return nil, err
	}
	res, err := f.reply(&c.held, msg.Bytes())
	if err != nil {
		msg.Release()
		return nil, err
	}
	res.Status = u.Status
	if res.Raw {
		c.message = msg
	} else {
		msg.Release()
	}
	return res, nil
}

// reply returns the response with the reply msg, its body charged to c unless it is
// memory of msg.
func (f *forwarded) reply(c body.Charger, msg []byte) (*transcode.Response, error) {
	var res *transcode.Response
	_, err := body.Build(c, len(msg), f.t.limits.MaxResponseBodyBytes, func(limit int64) ([]byte, error) {
		var err error
		res, err = f.t.rules.Transcoder().WriteResponse(f.b, msg, bytesOf(limit))
		switch {
		case err != nil:
			return nil, explained(err, transcode.ReplyError)
		case res.Raw:
			return nil, nil
		default:
			return res.Body, nil
		}
	})
	return res, err
}

// status returns the response with st, the status of a call that failed, its body
// charged to c. One that passes the limit goes without some of what it says.
func (f *forwarded) status(c body.Charger, st *field.Status) (*transcode.Response, error) {
	var res *transcode.Response
	limit := f.t.limits.MaxResponseBodyBytes
	_, err := body.Build(c, len(st.Message)+len(st.Details), limit, func(room int64) ([]byte, error) {
		var whole bool
		res, whole = f.t.rules.Transcoder().WriteStatus(&transcode.Status{Code: st.Code, Message: st.Message, Details: st.List()}, bytesOf(room))
		if !whole && room < limit {
			return nil, body.ErrTooLarge
		}
		return res.Body, nil
	})
	return res, err
}

// given makes the answer that a Policy of the Upstream gave itself the client's. The
// Policy knows the messages of the call, so a success has the JSON form of the reply
// as its body, or none for a message without fields, and a grpc-status that it sets
// is the status of the call. Any other answer goes to the client as it is, as do
// the errors of the Node.
func (f *forwarded) given(u *snapshot.UpstreamResponse) {
	g := u.Generated
	if g.Code != "" {
		return
	}
	var res *transcode.Response
	var err error
	if st, ok := field.StatusOf(g.Header); ok && st.Code != transcode.OK {
		res, err = f.status(f.x, &st)
	} else if !success(g.Status) {
		return
	} else if res, err = f.made(g.Body); err == nil {
		res.Status = g.Status
	}
	if err != nil {
		u.Generated = f.t.lib.undecided(err)
	} else {
		u.Generated = &filter.Response{Status: res.Status, Header: headerOf(g.Header, res), Body: res.Body}
	}
	u.Status = u.Generated.Status
}

// made returns the response with the reply that text is the JSON form of. Its memory
// is charged to the request until that is over.
func (f *forwarded) made(text []byte) (*transcode.Response, error) {
	msg, err := messageOf(f.x, f.forms.Reply, text, f.t.limits.MaxResponseBodyBytes)
	if err != nil {
		return nil, err
	}
	res, err := f.reply(f.x, msg)
	if err != nil || !res.Raw {
		f.x.Release(int64(cap(msg)))
	}
	return res, err
}

// messageOf returns the message that text is the JSON form of, or one without
// fields for no text, charged to c.
func messageOf(c body.Charger, f snapshot.Form, text []byte, limit int64) ([]byte, error) {
	if len(text) == 0 {
		return nil, nil
	}
	return body.Build(c, len(text), limit, func(limit int64) ([]byte, error) { return f.AppendMessage(nil, nil, text, limit) })
}

// textOf returns the JSON form of msg, which may be longer than limit when that has no
// room for an empty one, charged to c.
func textOf(c body.Charger, f snapshot.Form, msg []byte, limit int64) ([]byte, error) {
	return body.Build(c, len(msg), max(limit, int64(len("{}"))), func(limit int64) ([]byte, error) { return f.AppendText(nil, msg, limit) })
}

// undecided returns the answer of the Node to a request that a Policy answered with
// what is no reply: err is why.
func (l *Library) undecided(err error) *filter.Response {
	if errors.Is(err, filter.ErrBudget) {
		return &filter.Response{Status: l.statusBudget, Code: codeBudget}
	}
	return &filter.Response{Status: l.statusUndecided, Code: codeUndecided, Detail: notReply}
}

// success reports whether status is of the class 2xx.
func success(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

// headerOf returns the header section of the response res to the client: the metadata
// in h, that of the answer to the call, and what describes the content.
func headerOf(h http.Header, res *transcode.Response) http.Header {
	out := make(http.Header, len(h)+2)
	for name, values := range h {
		if !field.Reserved(strings.ToLower(name)) {
			out[name] = values
		}
	}
	httpfield.DropContent(out)
	if len(res.ContentType) > 0 {
		out[headerContentType] = res.ContentType
	}
	out[headerContentLength] = []string{strconv.Itoa(len(res.Body))}
	return out
}

// trailerOf returns the metadata in h, what an Upstream sent behind the messages of a
// call, as the trailer section of a response, nil when there is none.
func trailerOf(h http.Header) http.Header {
	var out http.Header
	for name, values := range h {
		if field.Reserved(strings.ToLower(name)) {
			continue
		}
		if out == nil {
			out = make(http.Header, len(h))
		}
		out[name] = values
	}
	return out
}
