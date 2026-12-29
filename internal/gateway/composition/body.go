// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package composition

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// errBodyClosed is returned by a read of a held body after Close.
var errBodyClosed = errors.New("composition: response body closed")

// heldBody is a response body the engine holds whole: the merged bytes,
// reserved through acct, or a final step's gated body, whose buffer holds
// its own reservation. Close returns the reservation once; a read after it
// fails. It is safe for concurrent use.
type heldBody struct {
	mu   sync.Mutex
	data []byte
	off  int
	// end is what follows data: nil for io.EOF, stream.ErrEnd for a body a
	// Filter cut on purpose, which nothing may store.
	end    error
	acct   body.Account
	buf    *body.Buffer
	closed bool
}

// Read reads the held bytes.
func (b *heldBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, errBodyClosed
	}
	if b.off >= len(b.data) {
		if b.end != nil {
			return 0, b.end
		}
		return 0, io.EOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	return n, nil
}

// Close returns the reservation; a second Close does nothing.
func (b *heldBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	b.data = nil
	b.acct.ReleaseAll()
	if b.buf != nil {
		b.buf.Release()
		b.buf = nil
	}
	return nil
}

// limitedBody is the streamed body of a final step, cut where it passes
// the step's maxBodyBytes: the read that passes it fails with an error
// carrying RZ-UP-009, which ends the stream after commit
// (docs/architecture/03-data-plane.md "Failures and partial responses").
// Close closes the leg's body, which ends its attempt.
type limitedBody struct {
	lim body.Limited
	rc  io.ReadCloser
	// trailer is what the leg's response has declared of its trailer section, and
	// restricted leaves out the fields of that on caching.
	trailer    http.Header
	restricted bool
}

// newLimitedBody returns rc cut at limit bytes.
func newLimitedBody(rc io.ReadCloser, limit int64) *limitedBody {
	b := &limitedBody{rc: rc}
	b.lim.Reset(rc, limit)
	return b
}

// Read reads the leg's body within the limit.
func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.lim.Read(p)
	if errors.Is(err, body.ErrTooLarge) {
		err = errcode.Wrap(CodeAfterCommit, err)
	}
	return n, err
}

// Close closes the leg's body.
func (b *limitedBody) Close() error { return b.rc.Close() }

// Trailer returns the trailer section that the client gets, whole once the body
// was read to its end.
func (b *limitedBody) Trailer() http.Header {
	t := trailerOf(b.rc, b.trailer)
	if b.restricted {
		return withoutCaching(t)
	}
	return t
}

// trailerOf returns the trailer section of the response with the body rc: the one that
// the body has by now, with what the Upstream did not declare, else declared.
func trailerOf(rc io.Reader, declared http.Header) http.Header {
	if b, ok := rc.(interface{ Trailer() http.Header }); ok {
		if t := b.Trailer(); t != nil {
			return t
		}
	}
	return declared
}

// Interrupt implements stream.Interrupter for a leg's body that does.
func (b *limitedBody) Interrupt() {
	if i, ok := b.rc.(stream.Interrupter); ok {
		i.Interrupt()
	}
}

// limitedSource is the Source of a final step, cut as limitedBody is where
// its pieces pass the step's maxBodyBytes.
type limitedSource struct {
	stream.Source
	left int64
}

// Next implements stream.Source.
func (s *limitedSource) Next(ctx context.Context, h *stream.Half) (stream.Piece, error) {
	p, err := s.Source.Next(ctx, h)
	if s.left -= int64(len(p.Data)); err == nil && s.left < 0 {
		return stream.Piece{}, errcode.Wrap(CodeAfterCommit, body.ErrTooLarge)
	}
	return p, err
}
