// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"strings"

	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Request is an HTTP request, as far as a rule maps it to a message.
type Request struct {
	// Method is the HTTP method.
	Method string
	// Path is the normalized path (package routematch).
	Path string
	// Query is the query as the request target has it, without its question
	// mark.
	Query string
	// ContentType are the values of the Content-Type field lines.
	ContentType []string
	// Body is the whole body.
	Body []byte
	// Coded says that the body is in a content coding. Nothing here decodes
	// one, and a google.api.HttpBody has no field for it, so such a body fits no
	// rule. WriteRequest sets none.
	Coded bool
	// Accept is the media type of the reply that a request of WriteRequest asks for,
	// "" for a google.api.HttpBody, which takes any. ReadRequest does not look at it.
	Accept string
	// Raw says of a request of WriteRequest that its body is the content of a
	// google.api.HttpBody, and so memory of the message of the call.
	Raw bool
}

// ReadRequest appends the message of a call of the method of b to dst, in the
// wire format: the message that req stands for by the rule b, which the
// [httprule.Table] found for it.
//
//   - Each variable of the path template sets its field.
//   - Each parameter of the query sets the field that it names, unless the rule
//     has body "*". Segments of the query without a character are skipped, "+"
//     is a space, and ";" is data.
//   - The body sets the field that the rule names, or, for "*", every field that
//     the path does not bind. It is strict JSON, and its Content-Type says so
//     ([jsonval.IsJSONContent]). One that names JSON beside another type is
//     none ([jsonval.ClaimsJSON]). Where the rule names a google.api.HttpBody,
//     it is any content, and at most one Content-Type field line says its type.
//   - A request without a body leaves the fields of the body unset. A rule
//     without body takes one that is empty, or the empty JSON object.
//
// A field has one value: two parts of the request that set it are an error, but
// for a field of the path that the body has with the same value. A name that
// the message does not declare is an error too, wherever it stands.
//
// The error is [ErrStreams], [ErrNoRule] or that of [RequestError] for a
// request that is no such message, or whose message has more than limit bytes.
func (t *Transcoder) ReadRequest(dst []byte, b *httprule.Binding, req *Request, limit int) ([]byte, error) {
	shape, err := t.shape(b)
	if err != nil {
		return dst, err
	}
	msg, err := t.readRequest(dst, b, shape, req, limit)
	if err != nil {
		return dst, RequestError(err)
	}
	return msg, nil
}

// readRequest is ReadRequest for a request of shape s.
func (t *Transcoder) readRequest(dst []byte, b *httprule.Binding, s *message.Shape, req *Request, limit int) ([]byte, error) {
	raw, ok := b.Template().Match(req.Path, make([]string, 0, 8))
	if !ok {
		return dst, fault("the path of the request is none of the rule of the method")
	}
	msg := t.codec.NewBuilder(s, limit)
	variables := b.Template().Variables()
	for i := range variables {
		if err := msg.Bind(i, []byte(variables[i].Decode(raw[i]))); err != nil {
			return dst, err
		}
	}
	if err := addQuery(msg, req.Query); err != nil {
		return dst, err
	}
	switch {
	case s.HTTPBody():
		return appendContent(dst, msg, req.ContentType, req.Body, req.Coded)
	case len(req.Body) == 0:
		return msg.Append(dst)
	}
	if err := checkJSON(req.ContentType); err != nil {
		return dst, err
	}
	if req.Coded {
		return dst, errCoded()
	}
	if b.Body() != httprule.BodyNone {
		return msg.AppendJSON(dst, req.Body)
	}
	if err := t.statuses.checkEmpty(req.Body, limit); err != nil {
		return dst, err
	}
	return msg.Append(dst)
}

// checkJSON returns an error unless lines, the Content-Type field lines of a
// request, say that its body is JSON. A field that names JSON and is not one
// media type may be JSON to another reader, so its body is refused as one that
// is not strict JSON, which every reader of the Node does.
func checkJSON(lines []string) error {
	switch {
	case jsonval.IsJSONContent(lines):
		return nil
	case jsonval.ClaimsJSON(lines):
		return &message.Error{Kind: message.NotJSON, Msg: "has a Content-Type that names JSON and is not one media type", Offset: -1}
	default:
		return fault("the request has a body without one Content-Type of a JSON media type")
	}
}

// errCoded returns the error of a JSON text in a content coding, which is none
// before somebody decodes it.
func errCoded() error {
	return &message.Error{Kind: message.NotJSON, Msg: "is in a content coding", Offset: -1}
}

// addQuery adds the parameters of a query to msg.
func addQuery(msg *message.Builder, query string) error {
	var pair []byte
	n := 0
	for part := range strings.SplitSeq(query, "&") {
		if part == "" {
			continue
		}
		n++
		name, value, _ := strings.Cut(part, "=")
		var ok, valid bool
		pair, ok = httpfield.AppendQueryUnescape(pair[:0], name)
		at := len(pair)
		pair, valid = httpfield.AppendQueryUnescape(pair, value)
		if !ok || !valid {
			return fault("query parameter %d has a percent sign without two hexadecimal digits after it", n)
		}
		if err := msg.Add(pair[:at], pair[at:]); err != nil {
			return err
		}
	}
	return nil
}

// appendContent appends the message to dst whose google.api.HttpBody is the
// body of an HTTP message with the Content-Type field lines, in a content coding
// or not. Neither a body nor a content type is one that is not set.
func appendContent(dst []byte, msg *message.Builder, lines []string, body []byte, coded bool) ([]byte, error) {
	switch {
	case coded && len(body) > 0:
		return dst, fault("the body is in a content coding, which a google.api.HttpBody has no field for")
	case len(lines) > 1:
		return dst, fault("the body has more than one Content-Type")
	case len(lines) == 1:
		return msg.AppendRaw(dst, lines[0], body)
	case len(body) > 0:
		return msg.AppendRaw(dst, "", body)
	default:
		return msg.Append(dst)
	}
}

// checkEmpty returns an error for the JSON text of a body, unless it is the
// empty object.
func (s *statuses) checkEmpty(text []byte, limit int) error {
	_, err := s.codec.AppendWire(nil, s.empty, text, limit, message.Refuse)
	if err != nil && kindOf(err) != message.NotJSON && !tooLarge(err) {
		return fault("the request has a body, and the rule of the method takes none")
	}
	return err
}
