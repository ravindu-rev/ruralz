// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
)

// RZ codes a stream itself ends with.
const (
	// CodeBudget refuses a stream whose Reservation the buffer budget cannot
	// cover: 503 before commit.
	CodeBudget = "RZ-RT-004"
	// CodeTooLarge ends a stream with a chunk over limits.maxChunkBytes,
	// under any failureMode.
	CodeTooLarge = "RZ-RT-013"
)

// Sentinel errors.
var (
	// ErrEnd ends a stream that a Filter ended on purpose and without a
	// code, as a Plugin's END_STREAM does: the bytes that came with it go
	// out and the client's side closes as that of a complete stream. It is
	// not complete, though, so nothing stores it as one.
	ErrEnd = errors.New("stream: ended by a Filter")
	// ErrClosed is what every use of a closed stream gets: it is over, so
	// the direction that still held a chunk forwards nothing and takes
	// nothing from the budget. Whoever closed the stream tells the peers.
	ErrClosed = errors.New("stream: closed")
	// errCoded is the cause of an end a Filter gave a code.
	errCoded = errors.New("stream: ended by a Filter with a code")
)

// Direction is the way a chunk goes.
type Direction uint8

// Directions.
const (
	// ToClient is the way of an Upstream's chunk: its subscribers run in
	// response order, the leg's before the client chain's.
	ToClient Direction = iota
	// ToUpstream is the way of a client's chunk: its subscribers run in
	// request order.
	ToUpstream
	numDirections
)

// other returns the opposite direction.
func (d Direction) other() Direction { return ToUpstream - d }

// Chain runs the onChunk subscribers of one stream, those of the client
// chain and those of the leg; the executor implements it
// (executor.Run.Chunks). The Stream calls it for one chunk at a time,
// whatever the direction.
type Chain interface {
	// Run calls the subscribers of c's direction in their order. A non-nil
	// error ends the stream in place of the chunk, with the RZ code
	// errcode.CodeOf reads from it.
	Run(ctx context.Context, c *Chunk) error
	// Close ends the run after the stream's last chunk.
	Close()
}

// Codec is what a protocol's chunks mean to the subscribers.
type Codec interface {
	// Value decodes b, a chunk going d, for the Filters that know the
	// protocol (filter.Chunk.Value); nil when there is nothing for them. The
	// Stream has the bytes of b reserved and nothing for what Value makes of
	// them: a Codec whose values take more than a few of them reserves it
	// (Stream.Reserve) before it makes them.
	Value(d Direction, b []byte) any
	// Tail returns what b, bytes that go d, lacks at its end for the
	// protocol's reader to find whole chunks in it, such as the blank line
	// that ends an event; "" for a protocol that frames its chunks outside
	// their bytes. b is not empty. The Stream completes with it what a Filter
	// puts in the place of a chunk, but only of one that lacked nothing
	// itself: an event the stream was over inside of, which a client drops,
	// stays incomplete whatever a Filter makes of it.
	Tail(d Direction, b []byte) string
}

// Config is what a stream is opened with.
type Config struct {
	// Budget is the Node's buffer budget, whose gauge records on Stripe; nil
	// has nothing for any stream.
	Budget Budget
	Stripe emit.Stripe
	// MaxChunk is limits.maxChunkBytes, the cap of one chunk.
	MaxChunk int64
	// Chain runs the onChunk subscribers. It is nil for a stream without
	// any that reserves all the same, as a gRPC stream does: its chunks are
	// capped and counted. The Stream closes it, also when Open fails.
	Chain Chain
	// Codec is the protocol's; without one Filters get no Value and what
	// they put in the place of a chunk is forwarded as it is.
	Codec Codec
	// Scratch has the stream reserve nothing before a Half asks for it with
	// Half.Work, and keep nothing after Half.Done. It is for one without a Chain
	// whose chunks nobody holds whole, though it takes memory to pass one on, such
	// as to decompress it: its Halves read nothing.
	Scratch bool
}

// Stream is one open stream of chunks. One goroutine at a time uses each
// Half; the two may run at once.
type Stream struct {
	acct  account
	max   int64
	chain Chain
	codec Codec
	halfs [numDirections]Half

	// mu serializes the Filter calls of the two directions, which share the
	// request's exchange. No direction holds it while it waits for bytes,
	// reads or writes.
	mu sync.Mutex
	// ended is what ended the stream, ErrClosed when Close did, guarded by
	// mu. Once it is set no chunk passes: a stream whose subscribers are gone
	// is not one that has none.
	ended error
}

// Open opens a stream, before its response commits: it reserves Reservation
// bytes from the stream share, then from free general budget, but for one of
// Config.Scratch. When neither has them the error carries CodeBudget, the answer
// in the response's place.
// The caller calls Close once it uses neither Half any more.
func Open(cfg Config) (*Stream, error) {
	s := &Stream{max: cfg.MaxChunk, chain: cfg.Chain, codec: cfg.Codec}
	for d := range numDirections {
		s.halfs[d].s, s.halfs[d].d = s, d
	}
	if err := s.acct.open(cfg.Budget, cfg.Stripe, cfg.Scratch); err != nil {
		s.Close()
		return nil, errcode.Wrap(CodeBudget, err)
	}
	return s, nil
}

// Half returns the side of the stream that reads the chunks going d, runs
// their subscribers and forwards them.
func (s *Stream) Half(d Direction) *Half { return &s.halfs[d] }

// Subscribed reports whether the open stream has a Chain, which its chunks go
// through whole.
func (s *Stream) Subscribed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chain != nil
}

// Reserve charges n bytes to the stream for a message that waits beside its
// chunks, in a queue that is the protocol's own: from the moment it is there
// until Release, so also while a Half runs it and it is forwarded. Reserve
// never waits, since what waits for the message is a peer: it reports false when
// neither the stream share nor free general budget has the bytes, and on a
// closed stream. Any goroutine may call it.
func (s *Stream) Reserve(n int) bool { return s.acct.park(int64(n)) }

// Release gives back n of the bytes Reserve charged. What is left of them ends
// with the stream.
func (s *Stream) Release(n int) { s.acct.unpark(int64(n)) }

// Beside runs move, which copies a buffer of n bytes into the larger one that takes
// its place, both reserved already, with those of the smaller one reserved for as long
// as both are there. Where the budget has no room for that, move waits for its turn:
// one buffer at a time on the Node is copied without. Any goroutine may call it.
func (s *Stream) Beside(n int, move func()) { s.acct.beside(int64(n), move) }

// Lend has n of the bytes that the stream holds, in a chunk or reserved, stay
// reserved beyond its Close, until Return: for whoever still reads them then,
// such as a goroutine that writes the last message of one session to a
// connection it shares with others.
func (s *Stream) Lend(n int) { s.acct.lend(int64(n)) }

// Return ends what Lend began, for n bytes.
func (s *Stream) Return(n int) { s.acct.lend(-int64(n)) }

// Close ends the stream, the subscribers' run and every wait for bytes, and
// returns what the stream reserved, but for what it lent. It waits for a Run in
// progress, whose bytes may still go out; from then on neither Half forwards or
// reserves anything (ErrClosed). A second Close does nothing.
func (s *Stream) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended == nil {
		s.ended = ErrClosed
	}
	if s.chain != nil {
		s.chain.Close()
		s.chain = nil
	}
	s.acct.close()
}

// tooLarge is the end of a stream whose next chunk is over its cap of limit
// bytes.
func tooLarge(limit int64) error {
	return errcode.Wrap(CodeTooLarge, fmt.Errorf("stream: a chunk over %d bytes: %w", limit, filter.ErrTooLarge))
}
