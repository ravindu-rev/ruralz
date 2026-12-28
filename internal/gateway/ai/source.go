// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package ai

import (
	"bytes"
	"context"
	"io"

	"github.com/ravindu-rev/ruralz/internal/ai/dialect"
	"github.com/ravindu-rev/ruralz/internal/ai/modelcall"
	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream/sse"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/problem"
)

// events is a streamed answer: the stream.Source by which its events go to the
// client one by one, through the onChunk Policies, and the body of the response for
// whoever reads it whole, an onUpstreamResponseBody Policy or the Forwarder that
// holds it. Only one of the two reads it.
type events struct {
	fate
	f *flow
	// form is the framing of what the client gets.
	form dialect.Framing
	// shown shows the events to the Policies. nil is a stream whose texts they have
	// read whole or do not read.
	shown *modelcall.Stream

	// at is the event at hand, and out says that the client has not got it yet.
	at  event
	out bool
	// half is the side of the stream that it goes out on.
	half *stream.Half
	// opened says that the client has got something of a JSON array, and tail is
	// what the last bytes that it got lack for others to follow.
	opened bool
	tail   string

	// left is what a Read has still to give out, and room how much it gives out in
	// all: whoever reads the stream like that holds it whole.
	left []byte
	room int64

	// over is the error of the end, once the client gets nothing more, and off
	// reports that the client has left.
	over error
	off  func() bool
	// raw is the body of the provider's answer, and body the one of the response,
	// whose end ends the attempt.
	raw  io.Closer
	body io.Reader
	// buffer holds an answer that came as one document and goes out as a stream.
	buffer *body.Buffer
	// said is what the provider has said, once Close has let go of all else.
	said *dialect.Outcome
}

var _ stream.Source = (*events)(nil)

// Next implements stream.Source.
func (s *events) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	if s.over != nil {
		return stream.Piece{}, s.over
	}
	s.half = h
	if err := s.f.keep(ctx, h); err != nil {
		return stream.Piece{}, s.stop(ctx, err)
	}
	for len(s.f.pending) == 0 {
		if s.f.over != nil {
			return stream.Piece{}, s.stop(ctx, s.f.over)
		}
		s.f.next(ctx, h)
	}
	data, plain := s.take(), !s.at.message()
	if s.shown != nil && !plain {
		s.shown.Next(s.at.e, data)
	}
	return stream.Piece{Data: data, Plain: plain}, nil
}

// take takes the next pending event and returns its bytes.
func (s *events) take() []byte {
	s.at, s.out = s.f.pop(), true
	return s.placed(s.at.data)
}

// Sent implements stream.Source. All that still refers to the event lets go of it
// here, before its memory goes back.
func (s *events) Sent(b []byte) {
	if len(b) > 0 {
		s.opened = s.opened || len(bytes.TrimSpace(b)) > 0
		s.tail = s.Tail(stream.ToClient, b)
		if s.at.e != nil {
			s.f.read.sent(s.at.e)
		}
	}
	s.let()
}

// stuck reports whether the client did not take what the stream sent it.
func (s *events) stuck() bool { return s.out && s.half != nil }

// let lets go of the event at hand.
func (s *events) let() {
	if s.shown != nil {
		s.shown.Clear()
	}
	if s.out {
		s.out = false
		s.f.let(&s.at)
	}
}

// stop ends the stream with err. The attempt ends here too, with its slot, its
// connection and its span, for a read of the body finds the end: a client may take
// a while for what it still gets.
func (s *events) stop(ctx context.Context, err error) error {
	s.finish(err, resilience.Canceled(ctx))
	if s.body != nil {
		past(s.body)
	}
	return s.over
}

// past reads behind the end of an answer in b, the body of a response of the
// upstream layer, which ends the attempt where it finds that.
func past(b io.Reader) {
	var none [1]byte
	_, _ = b.Read(none[:])
}

// finish notes the end. left says that nobody waits for more.
func (s *events) finish(err error, left bool) {
	s.over = ending(err, left || s.off != nil && s.off())
	s.end(err)
}

// End implements stream.Source: the event with which the API says an error, or nil
// where it has none, as inside of a JSON document. A stream that ends because its
// Node drains or its snapshot retires says so too, since nobody can take up a
// completion again where it stopped (docs/architecture/06-ai-llm-gateway.md "Error
// answers").
func (s *events) End(e stream.End) []byte {
	d, err := problem.Decode(e.Problem)
	if err != nil {
		return nil
	}
	b := s.f.read.problem(problem.Problem{Title: d.Title, Status: d.Status, Code: d.Code, RequestID: d.RequestID, Detail: d.Detail})
	if b == nil {
		return nil
	}
	return append([]byte(s.tail), s.placed(b)...)
}

// placed returns data, the next bytes for the client, as they read where they go: a
// JSON array begins with the first element that the client gets, which is another
// one than that of the provider where a Policy has taken that one out.
func (s *events) placed(data []byte) []byte {
	if s.opened || s.form != dialect.FramingArray {
		return data
	}
	rest := bytes.TrimLeft(data, " \t\r\n")
	switch {
	case len(rest) == 0:
	case rest[0] == ',':
		rest[0] = '['
	case rest[0] == ']':
		return append([]byte{'['}, rest...)
	}
	return data
}

// Value implements stream.Codec: a *modelcall.Chunk.
func (s *events) Value(_ stream.Direction, b []byte) any {
	if s.shown == nil {
		return modelcall.Replayed()
	}
	return s.shown.Value(b)
}

// Tail implements stream.Codec. An array and an AWS event stream say themselves
// where an event ends.
func (s *events) Tail(_ stream.Direction, b []byte) string {
	switch s.form {
	case dialect.FramingSSE:
		return sse.Tail(b)
	case dialect.FramingLines:
		if b[len(b)-1] != '\n' {
			return "\n"
		}
	default:
	}
	return ""
}

// again reads what a Policy has made of the event at hand, for modelcall.Stream.
func (s *events) again(data []byte) ([]*dialect.Event, error) {
	return s.f.read.again(data, int(s.f.longest), func(n int64) error {
		if s.half == nil || !s.half.Grab(n) {
			return filter.ErrBudget
		}
		return nil
	})
}

// Read implements io.Reader: the events as Next has them, for whoever reads the stream
// whole before the client gets any of it. That may have limits.maxResponseBodyBytes.
func (s *events) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for len(s.left) == 0 {
		s.let()
		switch {
		case s.over != nil:
			return 0, s.over
		case len(s.f.pending) > 0:
			s.left = s.take()
			s.opened = s.opened || len(bytes.TrimSpace(s.left)) > 0
		case s.f.over != nil:
			s.finish(s.f.over, false)
		default:
			s.f.fill()
		}
	}
	if s.room == 0 {
		s.left, s.f.over = nil, filter.ErrTooLarge
		s.finish(s.f.over, false)
		return 0, s.over
	}
	n := copy(b[:min(int64(len(b)), s.room)], s.left)
	s.left, s.room = s.left[n:], s.room-int64(n)
	return n, nil
}

// Close implements io.Closer.
func (s *events) Close() error {
	if s.said != nil {
		return nil
	}
	if s.over == nil {
		s.finish(errClosed, true)
	}
	err := s.raw.Close()
	s.let()
	said := *s.f.read.outcome()
	s.said = &said
	s.left, s.f.read, s.f.pending, s.f.buffer = nil, nil, nil, nil
	s.f.give(0)
	if s.buffer != nil {
		s.buffer.Release()
	}
	s.close()
	return err
}

// result implements answer.
func (s *events) result() (*dialect.Outcome, error) {
	if s.said != nil {
		return s.said, s.f.over
	}
	return s.f.read.outcome(), s.f.over
}

// reported implements answer.
func (s *events) reported() *dialect.Failure { return s.f.failure }

// giving returns the Source of a stream that every Policy has read whole, framed as
// framing says in the format f, which r has. Its events go out as they are.
func giving(clk clock.Clock, f dialect.Format, framing dialect.Framing, r io.Reader, limits modelcall.Limits) *events {
	return &events{
		form: framing,
		room: limits.ResponseBody,
		raw:  io.NopCloser(r),
		f: &flow{
			clock:   clk,
			raw:     r,
			frames:  splitter{s: dialect.NewSplitter(framing, int(limits.Chunk))},
			read:    given{newNative(f, framing, dialect.AnswerOptions{MaxCost: filter.DecodedLimitFactor * limits.Chunk})},
			longest: limits.Chunk,
		},
	}
}
