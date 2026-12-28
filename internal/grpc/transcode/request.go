// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"errors"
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
	// Held is how many bytes are reserved for a body of WriteRequest, 0 for one that
	// is memory of the message, and Beside how many are for the rest of the request.
	// Whoever has it gives them back when nothing refers to them any more.
	Held, Beside int64
}

// ReadRequest writes the message of a call of the method of b to to, in the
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
// request that is no such message, or whose message has more than limit bytes. Or it
// is that of the budget of to, from which all memory is taken. After an error to has
// a part of the message.
func (t *Transcoder) ReadRequest(to *jsonval.Buffer, b *httprule.Binding, req *Request, limit int) error {
	shape, err := t.shape(b)
	if err != nil {
		return err
	}
	return RequestError(t.readRequest(to, b, shape, req, limit))
}

// readRequest is ReadRequest for a request of shape s.
func (t *Transcoder) readRequest(to *jsonval.Buffer, b *httprule.Binding, s *message.Shape, req *Request, limit int) error {
	raw, ok := b.Template().Match(req.Path, make([]string, 0, 8))
	if !ok {
		return fault("the path of the request is none of the rule of the method")
	}
	msg := t.codec.NewBuilder(to, s, limit)
	defer msg.Drop()
	var decoded jsonval.Buffer // Holds each value of the path, and then each parameter of the query.
	decoded.Reset(to, 0)
	defer decoded.Drop()
	if err := bind(&decoded, msg, b.Template().Variables(), raw); err != nil {
		return err
	}
	if err := addQuery(&decoded, msg, req.Query); err != nil {
		return err
	}
	decoded.Drop()
	switch {
	case s.HTTPBody():
		return writeContent(to, msg, req.ContentType, req.Body, req.Coded)
	case len(req.Body) == 0:
		return msg.Write(to)
	}
	if err := checkJSON(req.ContentType); err != nil {
		return err
	}
	if req.Coded {
		return errCoded()
	}
	if b.Body() != httprule.BodyNone {
		return msg.WriteJSON(to, req.Body)
	}
	if err := t.statuses.checkEmpty(to, req.Body, limit); err != nil {
		return err
	}
	return msg.Write(to)
}

// bind binds the variables to what the path of the request has for each, raw. Each value
// is decoded in value.
func bind(value *jsonval.Buffer, msg *message.Builder, variables []httprule.Variable, raw []string) error {
	for i := range variables {
		// Decode makes a string that is no longer than what it decodes.
		size := jsonval.StringSize(int64(len(raw[i])))
		if err := value.Reserve(size); err != nil {
			return err
		}
		value.Clear()
		value.AppendText(variables[i].Decode(raw[i]))
		value.Release(size)
		if err := value.Err(); err != nil {
			return err
		}
		if err := msg.Bind(i, value.Bytes()); err != nil {
			return err
		}
	}
	return nil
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

// addQuery adds the parameters of a query to msg. Each is decoded in pair.
func addQuery(pair *jsonval.Buffer, msg *message.Builder, query string) error {
	n := 0
	for part := range strings.SplitSeq(query, "&") {
		if part == "" {
			continue
		}
		n++
		name, value, _ := strings.Cut(part, "=")
		pair.Clear()
		text, ok := pair.Spare(len(name) + len(value))
		if !ok {
			return pair.Err()
		}
		text, ok = httpfield.AppendQueryUnescape(text, name)
		at := len(text)
		text, valid := httpfield.AppendQueryUnescape(text, value)
		if !ok || !valid {
			return fault("query parameter %d has a percent sign without two hexadecimal digits after it", n)
		}
		if err := msg.Add(text[:at], text[at:]); err != nil {
			return err
		}
	}
	return nil
}

// writeContent writes the message to to whose google.api.HttpBody is the
// body of an HTTP message with the Content-Type field lines, in a content coding
// or not. Neither a body nor a content type is one that is not set.
func writeContent(to *jsonval.Buffer, msg *message.Builder, lines []string, body []byte, coded bool) error {
	switch {
	case coded && len(body) > 0:
		return fault("the body is in a content coding, which a google.api.HttpBody has no field for")
	case len(lines) > 1:
		return fault("the body has more than one Content-Type")
	case len(lines) == 1:
		return msg.WriteRaw(to, lines[0], body)
	case len(body) > 0:
		return msg.WriteRaw(to, "", body)
	default:
		return msg.Write(to)
	}
}

// checkEmpty returns an error for the JSON text of a body, unless it is the
// empty object. Its memory comes from b.
func (s *statuses) checkEmpty(b jsonval.Budget, text []byte, limit int) error {
	var none jsonval.Buffer
	none.Reset(b, 0)
	defer none.Drop()
	err := s.codec.WriteWire(&none, s.empty, text, limit, message.Refuse)
	if e, ok := errors.AsType[*message.Error](err); ok && e.Kind != message.NotJSON && e.Kind != message.TooLarge {
		return fault("the request has a body, and the rule of the method takes none")
	}
	return err
}
