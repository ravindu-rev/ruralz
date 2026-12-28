// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"net/http"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// maxTries is how many rules of a method whose paths hold a message are tried
// for its other fields at the most.
const maxTries = 8

// WriteRequest returns the HTTP request that stands for a call of m with the
// message that msg encodes, and the rule that it follows, which
// [Transcoder.ReadResponse] takes.
//
// The rules of the method are tried in order, first the outermost one: the
// first whose path holds the values of its fields, and whose query holds the
// fields that neither the path nor the body has, is the one. A field of the
// path that has presence must be set, and a value must have the segments that
// the template asks for. A query holds no map, no list of messages and no
// message without a field. Of the rules whose paths fit, the first 8 are tried.
// A record that the type of the message does not declare has no place in the
// request and is left out.
//
// A rule for every HTTP method sends POST, which promises nothing about what
// the call does. The body is JSON with the content type application/json, or
// the content of a google.api.HttpBody with its own type, or with none. That body
// shares the memory of msg ([Request.Raw]).
//
// The error is [ErrStreams], [ErrNoRule] or that of [RequestError] for a
// request of more than limit bytes, or for a message that no rule carries: what
// is wrong with it for the first rule whose path holds it, or, when none does,
// for the first rule.
func (t *Transcoder) WriteRequest(m *descriptor.Method, msg []byte, limit int) (*httprule.Binding, *Request, error) {
	r, err := t.sender(m)
	if err != nil {
		return nil, nil, err
	}
	b, req, err := t.writeRequest(r, msg, limit)
	if err != nil {
		return nil, nil, RequestError(err)
	}
	return b, req, nil
}

// writeRequest is WriteRequest by the rules r.
func (t *Transcoder) writeRequest(r *rules, msg []byte, limit int) (*httprule.Binding, *Request, error) {
	try := func(i int) (*httprule.Binding, *Request, error) {
		req, err := t.request(r.bindings[i], r.shapes[i], msg, limit)
		return r.bindings[i], req, err
	}
	if r.paths == nil {
		return try(r.sends[0])
	}
	values, err := t.codec.PathValues(r.paths, msg, httprule.MaxPath, limit)
	if err != nil {
		return nil, nil, err
	}
	var first error
	tries := 0
	var f fitting
	for n, i := range r.sends {
		if !f.fits(r.bindings[i].Template(), r.fields[n], values) {
			continue
		}
		b, req, err := try(i)
		if err == nil || kindOf(err) != message.NoRequest {
			return b, req, err
		}
		if first == nil {
			first = err
		}
		if tries++; tries == maxTries {
			break
		}
	}
	if first == nil {
		// No path fits. The first rule says why.
		return try(r.sends[0])
	}
	return nil, nil, first
}

// fitting is the memory that the rules of a method share while the first one is
// found whose path holds a message.
type fitting struct {
	path  []byte
	texts []string
}

// fits reports whether the path of a template holds the values at fields, one
// for each of its variables.
func (f *fitting) fits(t *httprule.Template, fields []int, values []message.PathValue) bool {
	f.texts = f.texts[:0]
	for _, i := range fields {
		if !values[i].Set || values[i].Long {
			return false
		}
		f.texts = append(f.texts, values[i].Text)
	}
	var bad int
	f.path, bad = t.Expand(f.path[:0], f.texts)
	return bad < 0
}

// request returns the request of the rule b, of shape s, for a message.
func (t *Transcoder) request(b *httprule.Binding, s *message.Shape, msg []byte, limit int) (*Request, error) {
	parts, err := t.codec.Split(s, msg, limit)
	if err != nil {
		return nil, err
	}
	path, bad := b.Template().Expand(nil, parts.Values)
	if bad >= 0 {
		return nil, &message.Error{
			Kind:   message.NoRequest,
			Field:  strings.Join(b.Template().Variables()[bad].Path(), "."),
			Msg:    "has a value that the path template of the request does not take",
			Offset: -1,
		}
	}
	reply, err := responseShape(b)
	if err != nil {
		return nil, err
	}
	req := &Request{Method: b.HTTPMethod(), Path: string(path), Query: string(parts.Query), Body: parts.Body, Raw: parts.HasBody && s.HTTPBody()}
	if req.Method == httprule.AnyMethod {
		req.Method = http.MethodPost
	}
	if !reply.HTTPBody() {
		req.Accept = jsonType
	}
	switch {
	case !parts.HasBody:
	case !req.Raw:
		req.ContentType = []string{jsonType}
	case parts.ContentType != "":
		req.ContentType = []string{parts.ContentType}
	}
	return req, nil
}

// ReadResponse appends the message of the reply that the HTTP response res
// holds to dst, where the request followed the rule b, or returns the status of
// a call that failed.
//
// A status of the class 2xx is a reply. Its body is strict JSON with one
// Content-Type field line of a JSON media type: the form of the message, or of
// its field that response_body names. A member or the name of an enum value
// that the message does not declare is left out, since an API may gain some
// before the descriptor set does. A google.api.HttpBody takes any content, and
// a response without a body is a message whose fields are not set. A body in a
// content coding is no reply, and says nothing about a call that failed.
//
// Any other status ends the call. When the body is the JSON form of a
// google.rpc.Status with a code of the HTTP status, or has it as its member
// error (https://google.aip.dev/193), the status has its code and as much of the
// rest as 7 KiB of the trailer fields grpc-status, grpc-message and
// grpc-status-details-bin carry, counted as HTTP/2 counts fields: the beginning
// of the message, and then of the first 64 details each one that there is room
// for. A detail without a type, or that is none of its type, is left out.
// Otherwise the code is that of [CodeFromHTTP], and the message names the HTTP
// status and nothing of the body.
//
// The error is [ErrStreams], [ErrNoRule] or that of [ReplyError] for a body
// that is no such message, or whose message has more than limit bytes.
func (t *Transcoder) ReadResponse(dst []byte, b *httprule.Binding, res *Response, limit int) (msg []byte, status *Status, err error) {
	if _, err := t.shape(b); err != nil {
		return dst, nil, err
	}
	if !success(res.Status) {
		return dst, t.statuses.read(res), nil
	}
	if msg, err = t.readReply(dst, b, res, limit); err != nil {
		return dst, nil, ReplyError(err)
	}
	return msg, nil, nil
}

// readReply appends the message that the body of res is.
func (t *Transcoder) readReply(dst []byte, b *httprule.Binding, res *Response, limit int) ([]byte, error) {
	shape, err := responseShape(b)
	if err != nil {
		return dst, err
	}
	m, f := b.Method().Output(), b.ResponseField()
	switch {
	case shape.HTTPBody():
		return appendContent(dst, t.codec.NewBuilder(shape, limit), res.ContentType, res.Body, res.Coded)
	case len(res.Body) == 0:
		return t.codec.NewBuilder(shape, limit).Append(dst)
	case !jsonval.IsJSONContent(res.ContentType):
		return dst, fault("the response has a body without one Content-Type of a JSON media type")
	case res.Coded:
		return dst, errCoded()
	case f != nil:
		return t.codec.AppendFieldWire(dst, m, f, res.Body, limit, message.Ignore)
	default:
		return t.codec.AppendWire(dst, m, res.Body, limit, message.Ignore)
	}
}
