// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
)

// spareStep rounds up the size of a buffer that holds what a Filter put in
// the place of a chunk.
const spareStep = 1 << 10

// fromSource is the content.buf of a chunk nobody replaced.
const fromSource = -1

// Chunk is the chunk whose subscribers run: the filter.Chunk each of them
// gets, and what the executor needs to undo what a Filter did to it.
type Chunk struct {
	h *Half
	// read is the chunk as it was read.
	read []byte
	// now is what the next subscriber sees and mark what Restore goes back
	// to.
	now, mark content
	// spares hold what Filters put in the chunk's place. mark's bytes are
	// in one at most, so the other is free to write to.
	spares [2][]byte
}

// content is a chunk between two Filter calls.
type content struct {
	data []byte
	// buf is the index in spares of the buffer data is in, or fromSource.
	buf int
	// value is data decoded, once decoded is set.
	value   any
	decoded bool
	// end is why the stream ends after this chunk, nil when it goes on.
	end error
}

var _ filter.Chunk = (*Chunk)(nil)

// begin makes c the chunk p, read by h.
func (c *Chunk) begin(h *Half, p Piece) {
	c.h, c.read = h, p.Data
	c.now = content{data: p.Data, buf: fromSource, value: p.Value, decoded: p.Value != nil}
	c.mark = c.now
}

// whole reports whether the protocol's reader finds the chunk whole as it was
// read. One the stream was over inside of is not, and neither is what a Filter
// puts in its place: completing that would hand the reader, as a message, what
// it drops.
func (c *Chunk) whole() bool {
	return len(c.read) == 0 || c.h.s.codec.Tail(c.h.d, c.read) == ""
}

// Data implements filter.Chunk.
func (c *Chunk) Data() []byte { return c.now.data }

// ToClient implements filter.Chunk.
func (c *Chunk) ToClient() bool { return c.h.d == ToClient }

// Value implements filter.Chunk: the chunk decoded by the stream's Codec, at
// most once until a Filter replaces it.
func (c *Chunk) Value() any {
	if !c.now.decoded {
		c.now.decoded = true
		if codec := c.h.s.codec; codec != nil {
			c.now.value = codec.Value(c.h.d, c.now.data)
		}
	}
	return c.now.value
}

// Replace implements filter.Chunk. The copy is reserved from the budget
// without waiting, since the other direction waits for the Filter call to
// end.
func (c *Chunk) Replace(b []byte) error {
	s := c.h.s
	var tail string
	if s.codec != nil && len(b) > 0 && c.whole() {
		tail = s.codec.Tail(c.h.d, b)
	}
	n := len(b) + len(tail)
	if int64(n) > s.max {
		return filter.ErrTooLarge
	}
	i := c.now.buf
	if i == c.mark.buf {
		// The first replacement since Mark leaves the marked bytes alone.
		i = (i + 1) % len(c.spares)
	}
	put := func(buf []byte) {
		buf = append(append(buf[:0], b...), tail...)
		c.spares[i] = buf
		c.now.data, c.now.buf, c.now.value, c.now.decoded = buf, i, nil, false
	}
	had := cap(c.spares[i])
	if n <= had {
		put(c.spares[i])
		return nil
	}
	size := taken((n + spareStep - 1) / spareStep * spareStep)
	take := c.h.size() + size - taken(had)
	if !s.acct.grab(c.h.d, take) {
		return filter.ErrBudget
	}
	c.h.charged = take
	// b may be from the smaller buffer, which is there until b was copied then.
	s.acct.beside(taken(had), func() { put(make([]byte, 0, size)) })
	return nil
}

// End implements filter.Chunk: the first Filter that gives a code decides
// it.
func (c *Chunk) End(code string) {
	switch had, _ := errcode.CodeOf(c.now.end); {
	case had != "":
	case code != "":
		c.now.end = errcode.Wrap(code, errCoded)
	default:
		c.now.end = ErrEnd
	}
}

// Mark remembers the chunk as it is, before the next Filter sees it.
func (c *Chunk) Mark() { c.mark = c.now }

// Restore takes back what was done to the chunk since Mark: a Filter that
// fails open passes the chunk as it got it.
func (c *Chunk) Restore() { c.now = c.mark }

// clear lets go of the chunk's bytes and values, keeping its buffers.
func (c *Chunk) clear() { c.read, c.now, c.mark = nil, content{}, content{} }

// size returns what the buffers of replaced chunks take.
func (c *Chunk) size() int64 { return taken(cap(c.spares[0])) + taken(cap(c.spares[1])) }
