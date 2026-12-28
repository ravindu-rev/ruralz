// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package transcode

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/grpc/httprule"
	"github.com/ravindu-rev/ruralz/internal/grpc/message"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// Response is an HTTP response, as far as a rule maps it to a message.
type Response struct {
	// Status is the HTTP status.
	Status int
	// ContentType are the values of the Content-Type field lines.
	ContentType []string
	// Body is the whole body.
	Body []byte
	// Coded says that the body is in a content coding, as Request.Coded does.
	// WriteResponse and WriteStatus set none.
	Coded bool
	// Raw says of a response of WriteResponse that its body is the content of a
	// google.api.HttpBody, and so memory of the message of the reply.
	Raw bool
	// Held is how many bytes are reserved for a response of WriteResponse or
	// WriteStatus. Whoever has it gives them back when nothing refers to it any more.
	Held int64
}

// WriteResponse returns the HTTP response with the reply that msg encodes, to a
// call that came by the rule b: the status 200 and the JSON form of the message,
// or of its field that response_body names. A google.api.HttpBody in the place
// of either is the content of the response as it is, with its content type, or
// application/octet-stream when it has none, so that nobody guesses one from
// the bytes. The body shares the memory of msg then ([Response.Raw]).
//
// The error is [ErrStreams], [ErrNoRule] or that of [ReplyError] for a message
// without such a form, or with one of more than limit bytes. Or it is that of memory,
// in which all memory is reserved, and with an error none of it stays so.
func (t *Transcoder) WriteResponse(memory jsonval.Budget, b *httprule.Binding, msg []byte, limit int) (*Response, error) {
	if _, err := t.shape(b); err != nil {
		return nil, err
	}
	res := &Response{Status: http.StatusOK, ContentType: []string{jsonType}}
	m, f := b.Method().Output(), b.ResponseField()
	shape, err := responseShape(b)
	if err != nil {
		return nil, err
	}
	switch {
	case shape.HTTPBody():
		res.Raw = true
		var contentType string
		contentType, res.Body, err = t.codec.RawBody(memory, m, f, msg, limit)
		res.Held = jsonval.StringSize(int64(len(contentType)))
		switch {
		case contentType != "":
			res.ContentType[0] = contentType
		case len(res.Body) > 0:
			res.ContentType[0] = "application/octet-stream"
		default:
			res.ContentType = nil
		}
	case f != nil:
		res.Body, res.Held, err = jsonval.Build(memory, len(msg), func(to *jsonval.Buffer) error { return t.codec.WriteFieldJSON(to, m, f, msg, limit) })
	default:
		res.Body, res.Held, err = jsonval.Build(memory, len(msg), func(to *jsonval.Buffer) error { return t.codec.WriteJSON(to, m, msg, limit) })
	}
	if err != nil {
		return nil, ReplyError(err)
	}
	return res, nil
}

// responseShape returns the shape of the responses of b: the body holds the
// whole message or one field.
func responseShape(b *httprule.Binding) (*message.Shape, error) {
	f := b.ResponseField()
	return message.NewShape(b.Method().Output(), nil, f == nil, f)
}
