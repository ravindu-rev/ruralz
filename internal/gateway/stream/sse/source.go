// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package sse

import (
	"context"
	"io"

	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// Source is the event stream of an Upstream, each event a chunk of exactly
// the bytes that arrived (stream.Source).
type Source struct {
	r     io.Reader
	split Splitter
	// plain is set while the last piece is one between events, and comment
	// while the client is in a comment one of them began.
	plain, comment bool
	// at is where the last event the client got ended: behind its blank line,
	// or inside it when the stream was over there.
	at Position
}

var (
	_ stream.Source  = (*Source)(nil)
	_ stream.Resumer = (*Source)(nil)
)

// NewSource returns the event stream r.
func NewSource(r io.Reader) *Source { return &Source{r: r} }

// Resumable implements stream.Resumer: a client goes on with Last-Event-ID.
func (*Source) Resumable() {}

// Next implements stream.Source.
func (s *Source) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	p, err := h.Scan(ctx, s.r, &s.split)
	s.plain = p.Plain
	return p, err
}

// Sent implements stream.Source.
func (s *Source) Sent(b []byte) {
	switch {
	case len(b) == 0:
	case s.plain:
		s.comment = s.split.comment
	default:
		s.at.Write(b)
	}
}

// Value implements stream.Codec: a Filter reads the bytes of an event.
func (*Source) Value(stream.Direction, []byte) any { return nil }

// Tail implements stream.Codec.
func (*Source) Tail(_ stream.Direction, b []byte) string { return Tail(b) }

// Tail returns what b, whole events but for the end of the last one, lacks of
// the blank line that ends that, and "" where it lacks nothing.
func Tail(b []byte) string {
	var at Position
	at.Write(b)
	switch {
	case at.Between():
		return ""
	case at.midLine():
		return "\n\n"
	default:
		return "\n"
	}
}

// End implements stream.Source: the retry hint, or an error event with the
// problem document. A stream that was over inside an event has no place for
// an error event.
func (s *Source) End(e stream.End) []byte {
	var (
		at = s.at
		b  []byte
	)
	if s.comment {
		// The comment ends with its line, and no event is around it.
		at, b = Position{}, []byte{'\n'}
	}
	switch {
	case e.Retry > 0:
		return at.AppendRetry(b, e.Retry)
	case at.Between():
		return AppendError(b, e.Problem)
	default:
		return nil
	}
}
