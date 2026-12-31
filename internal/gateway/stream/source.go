// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

// Source is an Upstream response as the chunks its protocol cuts it into, for
// a response that ends up in an HTTP response body: Server-Sent Events (sse),
// the event stream of a model provider in the client's dialect, or the events
// of a GraphQL subscription. A leg that returns one in
// snapshot.UpstreamResponse.Source has its response read as a stream; the
// request handler runs the loop, and closes the response's Body after it.
type Source interface {
	Codec
	// Next returns the next piece of the response, read through h, the
	// ToClient side of the stream, valid until h.Done, and io.EOF after the
	// last. A Source that keeps more than h does reserves it, with h.Hold, with
	// h.Work what it takes to read the piece, and with h.Keep what it holds after
	// Sent, for a stream can be silent for minutes with that. In such a silence it may
	// return words of its own first (Piece.Idle). An error without an RZ code is a
	// failure of the Upstream.
	Next(ctx context.Context, h *Half) (Piece, error)
	// Sent tells the Source what the client got of the last piece, once it
	// was forwarded: its bytes, those a Filter put in their place, or none. The
	// Source lets go of the piece then, since its memory goes back with h.Done.
	Sent(b []byte)
	// End returns the bytes that tell the client why the stream ends before
	// its end, written behind what it got so far. nil says the protocol has
	// no way to say it there: the client then sees the response cut.
	End(e End) []byte
}

// Framer is what a Source implements whose messages stand between bytes of the
// protocol that are no part of them, as the JSON of a GraphQL result does in an
// event: the subscribers of the stream get the message alone, and may put nothing but
// another one in its place.
type Framer interface {
	// Frame returns what stands before b and behind it, a message on its way to the
	// client as the subscribers left it, which is not empty. It may change b in place
	// where the protocol cannot carry it as it is, and its error ends the stream in
	// the place of a message that the protocol cannot carry at all.
	Frame(b []byte) (before, behind []byte, err error)
	// Last returns the words that tell the client that the stream is complete, nil
	// for none: behind the last message, and behind the one with which a Filter ended
	// the stream on purpose (ErrEnd).
	Last() []byte
}

// Resumer is what a Source implements whose client may connect again when its
// stream ends early (End.Retry).
type Resumer interface{ Resumable() }

// End is why a stream ends early.
type End struct {
	// Code is the RZ code of what ended the stream.
	Code string
	// Problem is Code's problem document (docs/architecture/03-data-plane.md
	// "Error response format"), on one line.
	Problem []byte
	// Retry is set when nothing failed: the snapshot of the stream retires,
	// or its Node drains, and the client is to connect again after Retry. It is
	// 0 for a stream that its client cannot take up again where it stopped, for
	// which that is a failure as any other.
	Retry time.Duration
}

// Interrupter is a response body whose reads another goroutine can end, now
// or later: a stream that has to go away does not wait for its Upstream's
// next chunk. Interrupt does not block, and does nothing on a closed body.
type Interrupter interface{ Interrupt() }

// NewReader returns what src has for the client, after the subscribers of
// st, as one body of plain bytes, for a caller that reads a stream whole: a
// response gate (Gated), or the Response Cache's revalidation. Its reads run
// under ctx, that of the request. A stream that ends before src does, because
// of a subscriber, a cap or the Upstream, ends in that error and never in
// io.EOF, so nobody takes it for a whole one. What a Source says in a silence is
// left out, since no client waits yet. Close closes st and then body,
// whose trailer section, if it has one, the reader exposes too.
func NewReader(ctx context.Context, src Source, st *Stream, body io.Closer) io.ReadCloser {
	h := st.Half(ToClient)
	return &reader{st: st, body: body, next: func() ([]byte, error) {
		h.Done()
		p, err := src.Next(ctx, h)
		for err == nil && p.Idle {
			p, err = src.Next(ctx, h)
		}
		if err != nil {
			return nil, err
		}
		out, err := h.Run(ctx, p)
		src.Sent(out)
		return out, err
	}}
}

// reader is a Source's stream as a body.
type reader struct {
	st   *Stream
	body io.Closer
	// next returns the bytes of the next chunk and why none follow them.
	next func() ([]byte, error)
	left []byte
	err  error
}

// Read implements io.Reader.
func (r *reader) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for len(r.left) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		r.left, r.err = r.next()
	}
	n := copy(b, r.left)
	r.left = r.left[n:]
	return n, nil
}

// Close implements io.Closer.
func (r *reader) Close() error {
	r.left, r.err = nil, io.ErrClosedPipe
	r.st.Close()
	return r.body.Close()
}

// Interrupt implements Interrupter for a body that does.
func (r *reader) Interrupt() {
	if i, ok := r.body.(Interrupter); ok {
		i.Interrupt()
	}
}

// Trailer returns the trailer section of a body that exposes it, as that of a
// leg does, and nil without one.
func (r *reader) Trailer() http.Header {
	if t, ok := r.body.(interface{ Trailer() http.Header }); ok {
		return t.Trailer()
	}
	return nil
}

// Gated reads R, a body of NewReader or any other, for a response gate, whose
// client gets what a Filter let through of a stream it ended on purpose
// (ErrEnd): for the client that is all of it. Cut then says that it is not
// all the Upstream had, so nothing may store it.
type Gated struct {
	R   io.Reader
	Cut bool
}

// Read implements io.Reader.
func (g *Gated) Read(p []byte) (int, error) {
	n, err := g.R.Read(p)
	if errors.Is(err, ErrEnd) {
		g.Cut, err = true, io.EOF
	}
	return n, err
}
