// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// Prefix is the beginning of a request body, read before the Route of the
// request is known, which match.graphql decides
// (docs/architecture/07-multi-protocol.md "Route selection by operation"), and a
// reader of the whole body for the Route it goes to: the beginning again, then
// the rest as the client sends it.
//
// Its array is reserved from the budget (Gate kind) until a reader took all of
// it, or until Release at the latest. Read, Close and Release are safe for
// concurrent use, since a goroutine of a protocol's Server may read the body
// while its request ends.
type Prefix struct {
	src io.ReadCloser
	// size is the length of the prefix. ended is set once src said that the body
	// ends with it, and whole also when it is as long as the body was declared to
	// be.
	size         int64
	ended, whole bool

	mu     sync.Mutex
	b      []byte
	off    int
	held   int64 // increments reserved; cap(b) == held*Increment
	bud    *Budget
	stripe emit.Stripe
	done   bool
}

// ReadPrefix reads up to size bytes of the request body src, or the whole of a
// shorter one. declared is the length that the client gave, -1 when unknown: over
// limit it is ErrTooLarge before src is read, and so is a body that goes on past
// limit. size bytes are reserved from bud before the first is read, else the error
// is ErrBudget; an empty body takes none. ctx is checked between reads, and what
// bounds one of a client that sends nothing is the read deadline of its
// connection. On an error nothing stays reserved.
func ReadPrefix(ctx context.Context, src io.ReadCloser, size, declared, limit int64, bud *Budget, s emit.Stripe) (*Prefix, error) {
	if err := CheckDeclared(declared, limit); err != nil {
		return nil, err
	}
	if declared == 0 || src == nil || src == http.NoBody {
		return &Prefix{src: http.NoBody, ended: true, whole: true}, nil
	}
	p := &Prefix{src: src, bud: bud, stripe: s}
	if bud == nil || !bud.reserve(Gate, increments(size), s) {
		return nil, ErrBudget
	}
	p.held = increments(size)
	p.b = bud.array(p.held * Increment)
	if err := p.fill(ctx, size, declared, limit); err != nil {
		p.Release()
		return nil, err
	}
	return p, nil
}

// fill reads the prefix.
func (p *Prefix) fill(ctx context.Context, size, declared, limit int64) error {
	switch {
	case declared >= 0:
		size = min(size, declared)
	case limit < size:
		// The one byte more says that the body is too long.
		size = max(0, limit) + 1
	}
	for int64(len(p.b)) < size {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := p.src.Read(p.b[len(p.b):size])
		p.b = p.b[:len(p.b)+n]
		if errors.Is(err, io.EOF) {
			p.ended = true
			break
		}
		if err != nil {
			return err
		}
	}
	if int64(len(p.b)) > limit {
		return ErrTooLarge
	}
	p.size = int64(len(p.b))
	p.whole = p.ended || p.size == declared
	return nil
}

// Bytes returns the prefix, which is valid until Release and until a reader took
// the whole of it.
func (p *Prefix) Bytes() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clip(p.b)
}

// Len returns the length of the prefix, also once its array went back.
func (p *Prefix) Len() int64 { return p.size }

// Whole reports whether the prefix is the whole body.
func (p *Prefix) Whole() bool { return p.whole }

// Read implements io.Reader over the whole body. The array of the prefix goes
// back once its last byte was read.
func (p *Prefix) Read(b []byte) (int, error) {
	p.mu.Lock()
	switch {
	case p.done:
		p.mu.Unlock()
		return 0, errStale
	case p.off < len(p.b):
		n := copy(b, p.b[p.off:])
		if p.off += n; p.off == len(p.b) {
			p.freeLocked()
		}
		p.mu.Unlock()
		return n, nil
	}
	p.mu.Unlock()
	if p.ended {
		return 0, io.EOF
	}
	return p.src.Read(b)
}

// Close closes the client's body, as whoever reads the whole of it does.
func (p *Prefix) Close() error { return p.src.Close() }

// Release returns the array, if a reader left it, and fails every later read. A
// second Release does nothing.
func (p *Prefix) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done = true
	p.freeLocked()
}

// freeLocked gives the array and its reservation back.
func (p *Prefix) freeLocked() {
	if p.held == 0 {
		return
	}
	b, held := p.b, p.held
	p.b, p.off, p.held = nil, 0, 0
	p.bud.recycle(b)
	p.bud.release(Gate, held, p.stripe)
}
