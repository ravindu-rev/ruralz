// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/gateway/snapshot"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	gql "github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/httpfield"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// What the Node writes around the results of an operation in an event stream. The last
// event has an empty line of data, since a client drops an event without data.
const (
	beforeResult = "event: " + eventNext + "\ndata: "
	behindResult = "\n\n"
	allResults   = "event: " + eventComplete + "\ndata:\n\n"
)

// comment is what the client of an event stream gets in a silence. It has no event, and
// ends as one does.
const comment = ":\n\n"

// framing puts results in the events of GraphQL over Server-Sent Events, for the Source of
// a response that hands them over one by one.
type framing struct {
	// half is the way to the client, and given the last result.
	half  *stream.Half
	given []byte
}

// Sent implements stream.Source. What the client got is free with the next result.
func (*framing) Sent([]byte) {}

// Value implements stream.Codec: a Filter reads the bytes of a result.
func (*framing) Value(stream.Direction, []byte) any { return nil }

// Tail implements stream.Codec: a result has its end in itself.
func (*framing) Tail(stream.Direction, []byte) string { return "" }

// Frame implements stream.Framer: b, what the Policies have left of the last result, is a
// result still, and one line of data.
func (f *framing) Frame(b []byte) (before, behind []byte, err error) {
	if err := spoiled(f.given, b, &memory{half: f.half}); err != nil {
		return nil, nil, err
	}
	oneLine(b)
	return []byte(beforeResult), []byte(behindResult), nil
}

// oneLine puts a space in the place of each line break of the JSON text b, which has them
// between its tokens alone.
func oneLine(b []byte) {
	for _, end := range [...]byte{'\n', '\r'} {
		rest := b
		for i := bytes.IndexByte(rest, end); i >= 0; i = bytes.IndexByte(rest, end) {
			rest[i] = ' '
			rest = rest[i+1:]
		}
	}
}

// Last implements stream.Framer.
func (*framing) Last() []byte { return []byte(allResults) }

// End implements stream.Source.
func (*framing) End(e stream.End) []byte {
	if e.Retry > 0 {
		return (&sse.Position{}).AppendRetry(nil, e.Retry)
	}
	return sse.AppendError(nil, e.Problem)
}

// Resumable implements stream.Resumer: the client sends its operation again.
func (*framing) Resumable() {}

// InEvents puts r into an event stream, for a client that takes nothing else: a next event
// with the result and then complete, with status 200 whatever status r had
// (docs/architecture/07-multi-protocol.md "Clients of events alone").
//
// It does so for the answers of GraphQL alone: a refusal of the Node
// (filter.Response.Words), and a whole body that is a GraphQL result, from an Upstream, a
// supergraph or the Response Cache. Any other answer stays as it is, such as that of a
// Policy or the error page of a service.
//
// A refusal goes out as the new body of r. A result has to pass the onChunk Policies of the
// client chain first, so it comes back as the Source of a stream with that one event, and
// r has no body then.
//
// The error is a *graphql.Error for a result of more than most bytes
// (limits.maxChunkBytes), or that of m, which holds the copies.
func InEvents(r *snapshot.Reply, most int64, m gql.Memory) (stream.Source, error) {
	if !r.Buffered || r.Generated && !r.Words {
		return nil, nil
	}
	if ok, err := isResult(r.Body, m); !ok || err != nil {
		return nil, err
	}
	if r.Generated {
		text, err := framed(m, beforeResult, r.Body, behindResult+allResults)
		if err != nil {
			return nil, err
		}
		r.Body = text
		streamHead(r)
		return nil, nil
	}
	text := r.Body
	if err := gql.NewEventBudget(most, nil).Room(int64(len(text))); err != nil {
		return nil, err
	}
	if bytes.ContainsAny(text, "\r\n") {
		// Others may read the text, such as another client of the Response Cache.
		var err error
		if text, err = framed(m, "", text, ""); err != nil {
			return nil, err
		}
	}
	r.Buffered, r.Body = false, nil
	streamHead(r)
	return &single{left: text}, nil
}

// isResult reports whether text is a GraphQL result with data or errors, read with the
// memory of m.
func isResult(text []byte, m gql.Memory) (bool, error) {
	o, err := gql.ReadOutcome(text, m)
	if none := (*gql.Error)(nil); errors.As(err, &none) {
		return false, nil
	}
	return err == nil && (o.Data || o.Errors != nil), err
}

// framed returns a copy of the JSON text on one line, with before and behind around it. m
// holds the memory for it.
func framed(m gql.Memory, before string, text []byte, behind string) ([]byte, error) {
	n := len(before) + len(text) + len(behind)
	if err := m.Reserve(jsonval.AllocSize(int64(n), false)); err != nil {
		return nil, err
	}
	b := append(append(make([]byte, 0, n), before...), text...)
	oneLine(b[len(before):])
	return append(b, behind...), nil
}

// streamHead makes the status and the header section of r, which has a result, those of an
// event stream with it. The other fields stay, those on caching too.
func streamHead(r *snapshot.Reply) {
	h := r.Header
	httpfield.DropContent(h)
	delete(h, "Accept-Ranges")
	httpfield.WeakenETag(h)
	h["Content-Type"] = []string{gql.MediaTypeEvents}
	VaryOnAccept(h)
	if r.Status != http.StatusOK && len(h["Cache-Control"]) == 0 {
		// A cache may keep a 200 by itself, where it would not keep an error.
		h["Cache-Control"] = []string{notStored}
	}
	r.Status = http.StatusOK
}

// VaryOnAccept adds Accept to the Vary field of h, the header section of a response whose
// form goes by that.
func VaryOnAccept(h http.Header) { h["Vary"] = varyOn(h["Vary"], "Accept") }

// single is the Source of a stream with one result, which the Node has already.
type single struct {
	framing
	// left is the result, on one line, until it is handed over.
	left []byte
}

var (
	_ stream.Source = (*single)(nil)
	_ stream.Framer = (*single)(nil)
)

// Next implements stream.Source.
func (s *single) Next(_ context.Context, h *stream.Half) (stream.Piece, error) {
	if s.left == nil {
		return stream.Piece{}, io.EOF
	}
	s.half, s.given, s.left = h, s.left, nil
	return stream.Piece{Data: s.given}, nil
}
