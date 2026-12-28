// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package message

import (
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/grpc/descriptor"
	"github.com/ravindu-rev/ruralz/internal/grpc/wire"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
)

// HTTPBody reports whether the body of the request is a google.api.HttpBody,
// whose content is the body as it is, and not JSON.
func (s *Shape) HTTPBody() bool {
	switch {
	case s.whole:
		return s.message.WellKnown() == descriptor.HTTPBody
	case s.body == nil || s.body.Repeated() || !s.body.IsMessage():
		return false
	default:
		return s.body.Message().WellKnown() == descriptor.HTTPBody
	}
}

// httpBody is what a google.api.HttpBody holds: the media type of an HTTP
// message and the bytes of its body as they are
// (https://github.com/googleapis/googleapis/blob/master/google/api/httpbody.proto).
type httpBody struct {
	contentType string
	data        []byte
	// extended is set when it has extensions, which are for a client or a
	// server of the API and no part of the HTTP message.
	extended bool
}

// RawBody returns the content of a google.api.HttpBody, which an HTTP message
// has as its body: that of the message which data encodes, of type m, or that
// of its field f when f is not nil. The body shares the memory of data. Both
// are empty for a field that is not set. The extensions of the message are left
// out, and the records of other fields are read past.
//
// The error is an [*Error]: [NotMessage], [NoJSON] for a content type that no
// header field can have, or [TooLarge] for a content type and a body that have,
// with what the walk holds beside them, more than limit bytes.
func (c *Codec) RawBody(m *descriptor.Message, f *descriptor.Field, data []byte, limit int) (contentType string, body []byte, err error) {
	w, err := newWalk(c, nil, data, limit)
	if err != nil {
		return "", nil, err
	}
	whole := w.all()
	pieces := whole[:]
	if f != nil {
		if _, err := w.gatherOnly(m, pieces, planOf(f)); err != nil {
			return "", nil, err
		}
		w.at(place{field: f})
		pieces = nil
		for _, h := range w.held {
			if h.field != f {
				continue
			}
			if _, err := w.pieces(h); err != nil {
				return "", nil, err
			}
			pieces = w.spans
		}
		m = f.Message()
	}
	b, err := w.httpBody(m, pieces)
	if err != nil {
		return "", nil, err
	}
	return b.contentType, b.data, nil
}

// httpBody returns the google.api.HttpBody m in pieces. It holds nothing but
// the last value of each field, and counts them as part of the result.
func (w *walk) httpBody(m *descriptor.Message, pieces []span) (httpBody, error) {
	var b httpBody
	var contentType wire.Record
	for _, piece := range pieces {
		r := w.each(piece)
		var rec wire.Record
		for {
			ok, err := r.read(&rec)
			if err != nil {
				return httpBody{}, err
			}
			if !ok {
				break
			}
			switch f := m.ByNumber(int32(rec.Number)); {
			case f == nil || !reads(f, rec.Type):
			case f.Number() == 1:
				contentType = rec
			case f.Number() == 2:
				b.data = rec.Data
			default:
				b.extended = true
			}
		}
	}
	if !w.room(len(contentType.Data) + len(b.data)) {
		return httpBody{}, w.tooLarge(begin(pieces))
	}
	w.aside += len(contentType.Data) + len(b.data)
	b.contentType = string(contentType.Data)
	if !utf8.Valid(contentType.Data) || httpfield.CheckValue(b.contentType) != nil {
		w.at(place{field: m.ByNumber(1)})
		return httpBody{}, w.fail(NoJSON, contentType.At, "is no value that a header field can have")
	}
	return b, nil
}

// raw makes the google.api.HttpBody m in pieces the body.
func (w *splitter) raw(m *descriptor.Message, pieces []span) error {
	body, err := w.httpBody(m, pieces)
	if err != nil {
		return err
	}
	if body.extended {
		return w.fail(NoRequest, begin(pieces), "is a google.api.HttpBody with extensions, which no request carries")
	}
	w.parts.ContentType, w.parts.Body, w.parts.HasBody = body.contentType, body.data, true
	return nil
}

// AppendRaw appends the message to dst whose body, a google.api.HttpBody by
// the shape, has a content type and data.
func (b *Builder) AppendRaw(dst []byte, contentType string, data []byte) ([]byte, error) {
	if b.err != nil {
		return dst, b.err
	}
	r := b.reader(dst, nil)
	if b.shape.whole {
		if err := r.raw(b.shape.message, contentType, data); err != nil {
			return dst, err
		}
		return r.out, nil
	}
	f := b.shape.body
	r.at(place{field: f})
	r.tag(f)
	start := r.begin()
	if err := r.raw(f.Message(), contentType, data); err != nil {
		return dst, err
	}
	r.end(start)
	r.back()
	r.seen = append(r.seen, seen{field: f, set: true})
	if err := r.finish(b.shape.message, 0, root); err != nil {
		return dst, err
	}
	return r.out, nil
}

// raw appends the content of a google.api.HttpBody of type m.
func (r *reader) raw(m *descriptor.Message, contentType string, data []byte) error {
	if contentType != "" {
		f := m.ByNumber(1)
		if !utf8.ValidString(contentType) {
			r.at(place{field: f})
			return r.fail(Mismatch, -1, "is no valid UTF-8")
		}
		r.tag(f)
		if err := r.data([]byte(contentType), -1); err != nil {
			return err
		}
	}
	if len(data) > 0 {
		r.tag(m.ByNumber(2))
		if err := r.data(data, -1); err != nil {
			return err
		}
	}
	return r.check(-1)
}
