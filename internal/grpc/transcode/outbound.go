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
// for the first rule. Or it is that of memory, in which all memory is reserved, and
// with an error none of it stays so.
func (t *Transcoder) WriteRequest(memory jsonval.Budget, m *descriptor.Method, msg []byte, limit int) (*httprule.Binding, *Request, error) {
	r, err := t.sender(m)
	if err != nil {
		return nil, nil, err
	}
	var f fitting
	f.path.Reset(memory, 0)
	defer f.path.Drop()
	b, req, err := t.writeRequest(&f, r, msg, limit)
	if err != nil {
		return nil, nil, RequestError(err)
	}
	return b, req, nil
}

// writeRequest is WriteRequest by the rules r.
func (t *Transcoder) writeRequest(f *fitting, r *rules, msg []byte, limit int) (*httprule.Binding, *Request, error) {
	try := func(i int) (*httprule.Binding, *Request, error) {
		req, err := t.request(f, r.bindings[i], r.shapes[i], msg, limit)
		return r.bindings[i], req, err
	}
	if r.paths == nil {
		return try(r.sends[0])
	}
	values, held, err := t.codec.PathValues(&f.path, r.paths, msg, httprule.MaxPath, limit)
	if err != nil {
		return nil, nil, err
	}
	defer f.path.Release(held)
	var first error
	tries := 0
	for n, i := range r.sends {
		fits, err := f.fits(r.bindings[i].Template(), r.fields[n], values)
		if err != nil {
			return nil, nil, err
		}
		if !fits {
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
	path  jsonval.Buffer
	texts []string
}

// fits reports whether the path of a template holds the values at fields, one
// for each of its variables. The error is that of the budget.
func (f *fitting) fits(t *httprule.Template, fields []int, values []message.PathValue) (bool, error) {
	f.texts = f.texts[:0]
	for _, i := range fields {
		if !values[i].Set || values[i].Long {
			return false, nil
		}
		f.texts = append(f.texts, values[i].Text)
	}
	_, bad, err := f.expand(t, f.texts)
	return bad < 0, err
}

// expand returns what [httprule.Template.Expand] does, in memory that serves the next
// call too.
func (f *fitting) expand(t *httprule.Template, values []string) (path []byte, bad int, err error) {
	n := t.ExpandedLen(values)
	// The path is checked as a string of its own.
	size := jsonval.StringSize(int64(n))
	if err := f.path.Reserve(size); err != nil {
		return nil, 0, err
	}
	defer f.path.Release(size)
	f.path.Clear()
	path, ok := f.path.Spare(n)
	if !ok {
		return nil, 0, f.path.Err()
	}
	path, bad = t.Expand(path, values)
	f.path.Set(path)
	return path, bad, nil
}

// request returns the request of the rule b, of shape s, for a message.
func (t *Transcoder) request(f *fitting, b *httprule.Binding, s *message.Shape, msg []byte, limit int) (*Request, error) {
	parts, err := t.codec.Split(&f.path, s, msg, limit)
	if err != nil {
		return nil, err
	}
	req, err := t.requestOf(f, b, s, parts)
	f.path.Release(parts.Beside)
	if err != nil {
		f.path.Release(parts.Held)
		return nil, err
	}
	return req, nil
}

// requestOf returns the request of the rule b, of shape s, with parts.
func (t *Transcoder) requestOf(f *fitting, b *httprule.Binding, s *message.Shape, parts *message.Parts) (*Request, error) {
	path, bad, err := f.expand(b.Template(), parts.Values)
	if err != nil {
		return nil, err
	}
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
	beside := jsonval.StringSize(int64(len(path))) + jsonval.StringSize(int64(len(parts.Query))) + jsonval.StringSize(int64(len(parts.ContentType)))
	if err := f.path.Reserve(beside); err != nil {
		return nil, err
	}
	req := &Request{
		Method: b.HTTPMethod(), Path: string(path), Query: string(parts.Query),
		Body: parts.Body, Raw: parts.HasBody && s.HTTPBody(), Held: parts.Held, Beside: beside,
	}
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

// ReadResponse writes the message of the reply that the HTTP response res
// holds to to, where the request followed the rule b, or returns the status of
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
// that is no such message, or whose message has more than limit bytes. Or it is that
// of the budget of to, from which all memory is taken but for the status, which has as
// much as its trailer fields. After an error to has a part of the message.
func (t *Transcoder) ReadResponse(to *jsonval.Buffer, b *httprule.Binding, res *Response, limit int) (*Status, error) {
	if _, err := t.shape(b); err != nil {
		return nil, err
	}
	if !success(res.Status) {
		return t.statuses.read(to, res)
	}
	return nil, ReplyError(t.readReply(to, b, res, limit))
}

// readReply writes the message that the body of res is.
func (t *Transcoder) readReply(to *jsonval.Buffer, b *httprule.Binding, res *Response, limit int) error {
	shape, err := responseShape(b)
	if err != nil {
		return err
	}
	m, f := b.Method().Output(), b.ResponseField()
	switch {
	case shape.HTTPBody() || len(res.Body) == 0:
		msg := t.codec.NewBuilder(to, shape, limit)
		defer msg.Drop()
		if !shape.HTTPBody() {
			return msg.Write(to)
		}
		return writeContent(to, msg, res.ContentType, res.Body, res.Coded)
	case !jsonval.IsJSONContent(res.ContentType):
		return fault("the response has a body without one Content-Type of a JSON media type")
	case res.Coded:
		return errCoded()
	case f != nil:
		return t.codec.WriteFieldWire(to, m, f, res.Body, limit, message.Ignore)
	default:
		return t.codec.WriteWire(to, m, res.Body, limit, message.Ignore)
	}
}
