// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

const (
	// minBuffer is the size of a direction's first buffer. Buffers double
	// from there, so a stream of small chunks keeps its reads, and what
	// Filters put in their place, within its Reservation.
	minBuffer = 4 << 10
	// idleBuffers bounds the buffers a direction keeps between two chunks:
	// those of both fit in the Reservation, so they are not charged.
	idleBuffers = Reservation / 2
	// page is what the allocator hands large buffers out in: one of whole pages
	// takes no more than it has room for.
	page = 8 << 10
)

// taken returns what a buffer with room for n bytes takes of the heap.
func taken(n int) int64 { return jsonval.AllocSize(int64(n), false) }

// Piece is what a direction read off its stream.
type Piece struct {
	// Data is the bytes of a chunk: what its subscribers see and, unless one
	// replaces it, exactly what is forwarded.
	Data []byte
	// Value is Data decoded, when the protocol did so to read it; with nil,
	// the stream's Codec decodes it once a Filter asks.
	Value any
	// Plain marks bytes between chunks that carry no message, such as a
	// comment that keeps a connection busy: they are forwarded in their
	// place, and no subscriber sees them.
	Plain bool
	// Idle marks words that a Source says by itself while it has no piece for its
	// client, such as a comment in a silence of its service. They go to the client
	// as they are, and the caller asks for the next piece at once, without Run, Sent
	// and Done: what the Source waits for may be using the Half still.
	Idle bool
}

// Splitter finds the pieces of a stream that arrives as bytes (Half.Scan).
type Splitter interface {
	// Split looks at data, the unread bytes from the end of the last piece
	// on and never empty, and says where the piece they begin with ends.
	// Until it finds one, the next call gets the same bytes and more behind
	// them, so an implementation remembers how far it looked. eof says no
	// more follow: what it then leaves is a stream cut inside a chunk. An
	// error ends the stream.
	Split(data []byte, eof bool) (Cut, error)
}

// Cut is what a Splitter found.
type Cut struct {
	// N is the length of the piece, 0 when its end is not in yet.
	N int
	// Least is, with an N of 0, the length the piece has at least, for a
	// protocol that declares it: one over the cap ends the stream before it
	// is read.
	Least int
	// Plain is as for Piece.
	Plain bool
}

// Half is one direction of a Stream. The goroutine that uses it repeats four
// steps: read one piece, with Scan, Read or a library of the protocol, Run
// it, forward what Run returns, and Done.
type Half struct {
	s     *Stream
	d     Direction
	count atomic.Int64

	// buf is the buffer Scan and Read read into, lent what Hold reserved, work
	// what Work and Grab did, kept what Keep did, and charged what the stream's
	// account holds for the direction.
	buf              []byte
	lent, work, kept int64
	charged          int64
	// made holds the text of Make, for which making bytes are taken, with what its
	// writer has beside it. short is what the direction would have taken when there
	// was no room for that.
	made          jsonval.Buffer
	making, short int64
	// off is where the bytes of buf that Scan has not handed out begin, and
	// err what ended its reads.
	off int
	err error
	// next is the byte readOn reads.
	next [1]byte

	chunk Chunk
}

// Count returns the chunks the direction carried so far. It is safe for
// concurrent use.
func (h *Half) Count() int64 { return h.count.Load() }

// Run passes p through the subscribers of its direction, one after the other
// on the caller's goroutine, and returns the bytes to forward, valid until
// Done: an empty message when they are empty, or nothing at all where the
// protocol frames its chunks in the bytes.
//
// A non-nil error ends the stream after those bytes: ErrEnd as if the stream
// were complete, any other as its protocol ends a stream with the RZ code
// errcode.CodeOf reads from it. That is the code of a closed failure or of a
// chunk over the cap, which forward nothing, nil, or the one a Filter ended
// the stream with. From then on Run returns nil and the same error in both
// directions, for plain bytes too, and so it does with ErrClosed once the
// stream was closed.
func (h *Half) Run(ctx context.Context, p Piece) ([]byte, error) {
	s := h.s
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.ended != nil:
		return nil, s.ended
	case p.Plain:
		return p.Data, nil
	case int64(len(p.Data)) > s.max:
		s.ended = tooLarge(s.max)
		return nil, s.ended
	}
	h.count.Add(1)
	out := p.Data
	if s.chain != nil {
		c := &h.chunk
		c.begin(h, p)
		defer c.clear()
		if err := s.chain.Run(ctx, c); err != nil {
			s.ended = err
			return nil, err
		}
		out, s.ended = c.now.data, c.now.end
	}
	if out == nil {
		out = []byte{}
	}
	return out, s.ended
}

// Done ends the chunk Run got last, once its bytes were forwarded: what it
// took of the stream's bytes is free for the next one, and what it took past
// the Reservation goes back to the budget. So whoever reads the direction refers
// to nothing of the chunk any more, or has Keep hold it.
func (h *Half) Done() {
	h.made.Drop()
	h.lent, h.work = 0, 0
	rest := h.buf[h.off:]
	switch {
	case len(rest) == 0 && cap(h.buf) > idleBuffers:
		h.buf, h.off = nil, 0
	case len(rest) == 0:
		h.buf, h.off = h.buf[:0], 0
	case cap(h.buf) > Reservation && len(rest) < cap(h.buf)/2:
		size := taken(len(rest))
		h.s.acct.beside(size, func() { h.buf, h.off = append(make([]byte, 0, size), rest...), 0 })
	}
	if h.size() > idleBuffers {
		h.chunk.spares = [2][]byte{}
	}
	if h.size()+taken(cap(h.made.Bytes())) > idleBuffers {
		h.made = jsonval.Buffer{}
	}
	take := h.size()
	if len(rest) == 0 && h.kept == 0 {
		take = 0
	}
	h.giveBack(take)
}

// giveBack makes the direction take no more than n bytes.
func (h *Half) giveBack(n int64) {
	if n < h.charged {
		h.s.acct.shrink(h.d, n)
		h.charged = n
	}
}

// Hold reserves the n bytes a message takes that a library of the protocol
// read into memory of its own, until Done. It waits for them and fails as
// Read does.
func (h *Half) Hold(ctx context.Context, n int) error {
	if int64(n) > h.s.max {
		return tooLarge(h.s.max)
	}
	return h.Lend(ctx, taken(n))
}

// Lend reserves n bytes, in the place of those of an earlier call, that the
// message in hand takes beside its own until Done: another form of it, or the
// copy that a library of the protocol writes it from. It waits for them as Read
// does. The cap is for the message, not for what is made of it.
func (h *Half) Lend(ctx context.Context, n int64) error {
	h.lent = n
	return h.charge(ctx)
}

// Make returns the text that write makes of the message in hand, such as its JSON
// form, valid until the next call or Done. Its memory, and that of what write reserves
// beside it (jsonval.Buffer), is the stream's before it is taken. What Lend or ReadLent
// reserved for the message serves first. More of it comes without a wait, since write
// has a part of the text by then: where the budget has no room, write returns the error
// it got and has nothing reserved any more, Make waits as Read does, for all of it at
// once, and write begins anew. So it has no other effects. Any other error of write
// comes back as it is. The cap of a chunk is not about the text, of which write
// knows itself how long it may get.
func (h *Half) Make(ctx context.Context, write func(to *jsonval.Buffer) error) ([]byte, error) {
	for !h.s.acct.closed.Load() {
		h.made.Reset((*making)(h), 0)
		err := write(&h.made)
		if err == nil {
			err = h.made.Err()
		}
		if err == nil {
			h.giveBack(h.size())
			if b := h.made.Bytes(); b != nil {
				return b, nil
			}
			return []byte{}, nil
		}
		h.made.Drop()
		if !errors.Is(err, errShort) {
			return nil, err
		}
		h.giveBack(h.size())
		// A text that is not whole yet needs more than what it was short of.
		n, err := h.s.acct.hold(ctx, h.d, h.short, 2*h.short-h.size())
		if err != nil {
			return nil, waited(err)
		}
		h.charged = n
	}
	return nil, ErrClosed
}

// making is the budget of a text that Make has written.
type making Half

// errShort is the error of a text that has to wait for its memory.
var errShort = errors.New("stream: no room for the text without a wait")

// Reserve implements jsonval.Budget.
func (m *making) Reserve(n int64) error {
	h := (*Half)(m)
	h.making += n
	take := h.size()
	if take <= h.charged {
		return nil
	}
	if !h.s.acct.grab(h.d, take) {
		h.making -= n
		h.short = take
		return errShort
	}
	h.charged = take
	return nil
}

// Release implements jsonval.Budget.
func (m *making) Release(n int64) { m.making -= n }

// Work reserves the n bytes that reading the piece at hand takes beside its own,
// such as to decode it, until Done: n in all, so a reader that finds out as it
// goes asks again with what it takes by then, and gives back what it has let go
// of with a smaller n. It waits for them and fails as Read does. The cap of a
// chunk is not about them.
func (h *Half) Work(ctx context.Context, n int64) error {
	h.work = n
	return h.reserve(ctx)
}

// Grab is Work for n bytes more without a wait, and reports whether it has them:
// for a Codec, which decodes a chunk while its subscribers run and the other
// direction waits for them.
func (h *Half) Grab(n int64) bool {
	take := h.size() + n
	if take > h.charged {
		if !h.s.acct.grab(h.d, take) {
			return false
		}
		h.charged = take
	}
	h.work += n
	return true
}

// Free gives back n of the bytes that Work and Grab reserved, once nothing of what they
// were for is in use. After Done there are none, and it does nothing.
func (h *Half) Free(n int64) {
	h.work = max(h.work-n, 0)
	h.giveBack(h.size())
}

// Spend leaves n of the bytes that Work and Grab reserved to what is read next, which so
// does not wait for them. A reader that knows how long the next piece is before a library
// of the protocol takes it in reserves for both copies at once: a stream that waits for
// the second with the first in hand could wait for other streams that do the same.
func (h *Half) Spend(n int64) { h.work -= n }

// Keep reserves the n bytes that whoever reads the direction holds from one piece
// to the next, n in all, until another call says how much that is or the stream
// closes. They take the place of what Work reserved, since the piece at hand is
// read once its reader knows what stays of it. It waits for them and fails as Read
// does.
func (h *Half) Keep(ctx context.Context, n int64) error {
	h.work, h.kept = 0, n
	return h.reserve(ctx)
}

// reserve has the account hold what the direction takes, be it more or less.
func (h *Half) reserve(ctx context.Context) error {
	h.giveBack(h.size())
	return h.charge(ctx)
}

// Read reads one message whole from r, which ends with it, and returns its
// bytes, valid until Done. size is the length the protocol declared, or
// negative when it declares none.
//
// A message larger than what the stream reserved grows the reservation, from
// the stream share, then from free general budget. When neither covers it,
// Read waits for bytes to free up before it reads on, and returns the cause
// of ctx when that ends first. A message over the cap ends the stream with
// CodeTooLarge, before any of it is read when its length is declared.
func (h *Half) Read(ctx context.Context, r io.Reader, size int64) ([]byte, error) {
	return h.ReadLent(ctx, r, size, 0)
}

// ReadLent is Read for a message that takes n bytes more until Done (Lend). With
// a declared length both are reserved at once, so a stream that waits for the
// second keeps nothing of the first.
func (h *Half) ReadLent(ctx context.Context, r io.Reader, size, n int64) ([]byte, error) {
	h.buf, h.off, h.lent = h.buf[:0], 0, n
	// The message is handed out whole, so none of buf is left to read.
	defer func() { h.off = len(h.buf) }()
	if size >= 0 {
		if err := h.grow(ctx, max(size, 1)); err != nil {
			return nil, err
		}
	}
	if err := h.charge(ctx); err != nil {
		return nil, err
	}
	if size >= 0 {
		h.buf = h.buf[:size]
		if _, err := io.ReadFull(r, h.buf); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return h.buf, nil
	}
	for {
		if len(h.buf) == cap(h.buf) {
			if err := h.readOn(ctx, r); errors.Is(err, io.EOF) {
				return h.buf, nil
			} else if err != nil {
				return nil, err
			}
		}
		n, err := r.Read(h.buf[len(h.buf):cap(h.buf)])
		h.buf = h.buf[:len(h.buf)+n]
		switch {
		case errors.Is(err, io.EOF):
			return h.buf, nil
		case err != nil:
			return nil, err
		}
	}
}

// readOn makes room in the full buf, but only for a message that goes on, by
// reading its next byte first; io.EOF when it does not.
func (h *Half) readOn(ctx context.Context, r io.Reader) error {
	if len(h.buf) == 0 {
		return h.grow(ctx, 1)
	}
	if _, err := io.ReadFull(r, h.next[:]); err != nil {
		return err
	}
	if err := h.grow(ctx, int64(len(h.buf))+1); err != nil {
		return err
	}
	h.buf = append(h.buf, h.next[0])
	return nil
}

// Scan reads r, the stream itself, until the next piece sp cuts off it is
// whole, and returns it, its bytes valid until the next Scan or Done. After
// the last piece it returns io.EOF, and io.ErrUnexpectedEOF when r ended
// inside a chunk. When r fails, the bytes of an unfinished chunk are dropped:
// no subscriber sees, and no client gets, half a message.
//
// A chunk larger than what the stream reserved grows the reservation, waits
// for bytes and is capped as in Read. Every Scan of a stream gets the same r
// and sp.
func (h *Half) Scan(ctx context.Context, r io.Reader, sp Splitter) (Piece, error) {
	if h.s.acct.closed.Load() {
		return Piece{}, ErrClosed
	}
	for {
		data, least := h.buf[h.off:], 1
		if len(data) > 0 {
			cut, err := sp.Split(data, errors.Is(h.err, io.EOF))
			switch {
			case err != nil:
				return Piece{}, err
			case cut.N > 0:
				h.off += cut.N
				return Piece{Data: data[:cut.N:cut.N], Plain: cut.Plain}, nil
			}
			least = max(len(data)+1, cut.Least)
		}
		if h.err != nil {
			if len(data) > 0 && errors.Is(h.err, io.EOF) {
				return Piece{}, io.ErrUnexpectedEOF
			}
			return Piece{}, h.err
		}
		if h.off > 0 {
			h.buf, h.off = h.buf[:copy(h.buf, data)], 0
		}
		if err := h.grow(ctx, int64(least)); err != nil {
			return Piece{}, err
		}
		n, err := r.Read(h.buf[len(h.buf):cap(h.buf)])
		h.buf, h.err = h.buf[:len(h.buf)+n], err
		if n > 0 {
			if err := h.charge(ctx); err != nil {
				return Piece{}, err
			}
		}
	}
}

// grow gives buf, with the bytes it holds, room for least bytes, and for
// twice what it has room for now when the budget has that free.
func (h *Half) grow(ctx context.Context, least int64) error {
	had, limit := cap(h.buf), h.s.max
	if least <= int64(had) {
		return nil
	}
	if least > limit {
		return tooLarge(limit)
	}
	// No chunk is on its way, so what the last one was replaced with goes.
	h.chunk.spares = [2][]byte{}
	least = taken(int(least))
	most := max(least, taken(int(min(max(2*int64(had), minBuffer), limit))))
	beside := h.beside()
	n, err := h.s.acct.hold(ctx, h.d, beside+least, beside+most)
	if err != nil {
		return waited(err)
	}
	h.charged = n
	size := n - beside
	if taken(int(size)) != size {
		// The budget has a part of most, which need not be what a buffer takes.
		size = max(least, size/page*page)
	}
	room := min(size, limit)
	if len(h.buf) == 0 {
		h.buf = nil
		h.buf = make([]byte, 0, size)[:0:room]
		return nil
	}
	h.s.acct.beside(taken(had), func() { h.buf = append(make([]byte, 0, size)[:0:room], h.buf...) })
	return nil
}

// charge has the account hold what the direction's buffers take, now that a
// chunk is in them; ErrClosed on a closed stream, whatever they take.
func (h *Half) charge(ctx context.Context) error {
	if h.s.acct.closed.Load() {
		return ErrClosed
	}
	n := h.size()
	if n <= h.charged {
		return nil
	}
	if _, err := h.s.acct.hold(ctx, h.d, n, n); err != nil {
		return waited(err)
	}
	h.charged = n
	return nil
}

// size returns what the direction's buffers take, and what goes with them.
func (h *Half) size() int64 { return taken(cap(h.buf)) + h.beside() + h.chunk.size() }

// beside returns what the direction takes beside its buffers. The text of Make has the
// room that was lent to the message.
func (h *Half) beside() int64 { return max(h.lent, h.making) + h.work + h.kept }

// waited is the end of a wait for bytes with err, the cause of its context.
func waited(err error) error {
	return fmt.Errorf("stream: waiting for buffer budget: %w", err)
}
