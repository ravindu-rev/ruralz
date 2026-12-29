// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package h3

import (
	"context"
	"slices"
	"sync"

	"github.com/quic-go/quic-go"
	h3log "github.com/quic-go/quic-go/http3/qlog"
	"github.com/quic-go/quic-go/qlog"
	"github.com/quic-go/quic-go/qlogwriter"
	"github.com/quic-go/quic-go/quicvarint"
)

// What one piece of request data takes, in bytes: the data of a stream that
// came together in one packet. TestPieceMemory measures them.
const (
	// pieceEntry is its place in the table of its stream. The table keeps its
	// size after a read, so it counts for the most pieces that ever waited.
	pieceEntry = 96
	// pieceHead is what describes the piece.
	pieceHead = 64
	// pieceBuffer holds the data of a piece of at least smallPiece bytes,
	// however long it is. A smaller one takes as much as it has data.
	pieceBuffer = 1536
	smallPiece  = 128
)

// pieceMemory returns what a piece of n bytes takes beside its pieceEntry.
func pieceMemory(n int64) int {
	if n < smallPiece {
		return pieceHead + int(n)
	}
	return pieceHead + pieceBuffer
}

const (
	// blockSize is the part of a stream whose pieces leave the count together,
	// once all of it was read.
	blockSize = 2 << 10
	// blocks are as many as the pieces of a full window can end in.
	blocks = MaxStreamWindow/blockSize + 1
	// maxInflows is the most streams a connection can have at a time: those
	// open, and those whose handlers outlive them.
	maxInflows = 2*MaxStreams + MaxUniStreams
)

// unread counts the memory of the request data that waits on one connection:
// the pieces that nobody has read yet, those behind a gap included.
//
// It learns what came from the events that quic-go records for a tracer, and
// what was read from the events of quic-go's HTTP/3 server and from the body
// of each request. In doubt it counts more, not less: a piece that came twice
// counts twice, and the pieces of a block count until all of it was read.
type unread struct {
	mu     sync.Mutex
	memory int
	// inflows are the client's streams that quic-go may still hold, and last
	// the one looked up last. Records are used again.
	inflows []*inflow
	last    *inflow
	spare   []*inflow
	// opened and gone count the client's streams of each kind: all that it
	// opened, and those that quic-go let go of.
	opened, gone [2]int64
	// full is set once memory passed MaxUnreadMemory; onFull runs then.
	full   bool
	onFull func()
}

// inflow is one of the client's streams.
type inflow struct {
	id quic.StreamID
	// at is how far the reader of the stream got, by its reports, and skip
	// how much more it reads before its next one. Everything before read was
	// read: that is at, or what the window tells where that is further.
	at, skip, read int64
	// high is the end of the furthest piece, and size the length of the
	// stream, -1 until its end came.
	high, size int64
	// ahead is set once a piece came before one that belongs in front of it.
	ahead bool

	// pieces wait and take waiting; most is the highest that pieces ever was.
	pieces, most int
	waiting      int
	// blocks hold the same for the pieces that end in each block of the
	// stream, as a ring.
	blocks [blocks]struct{ pieces, waiting uint32 }

	// taken is set while a request of this package has the stream.
	taken bool
	// stopped is set once quic-go keeps no further piece, since the Node
	// gave up reading.
	stopped bool
	// aborted is set once the client reset the stream, and answered once the
	// Node reset its own half.
	aborted, answered bool
}

// memory returns what the stream takes.
func (s *inflow) memory() int { return s.waiting + s.most*pieceEntry }

// over reports whether the stream has no reader left that could need its
// record: quic-go may let go of it at any time, and no piece comes any more.
func (s *inflow) over() bool {
	whole := s.size >= 0 && (s.read >= s.size || s.high == s.size && !s.ahead)
	return !s.taken && (s.stopped || s.aborted || whole)
}

// unreadKey keys the unread in a connection's context.
type unreadKey struct{}

// withUnread returns a context for a new connection, with its unread.
func withUnread(ctx context.Context) context.Context {
	return context.WithValue(ctx, unreadKey{}, new(unread))
}

// unreadOf returns the unread of the connection that ctx belongs to.
func unreadOf(ctx context.Context) *unread { return ctx.Value(unreadKey{}).(*unread) }

// AddProducer implements qlogwriter.Trace: the QUIC connection and its HTTP/3
// server report to the same count.
func (u *unread) AddProducer() qlogwriter.Recorder { return u }

// Close implements qlogwriter.Recorder.
func (u *unread) Close() error { return nil }

// RecordEvent implements qlogwriter.Recorder. quic-go calls it for every
// packet, so it must not wait for the connection.
func (u *unread) RecordEvent(ev qlogwriter.Event) {
	switch ev := ev.(type) {
	case qlog.PacketReceived:
		u.received(ev.Frames)
	case qlog.PacketSent:
		u.sent(ev.Frames)
	case h3log.FrameParsed:
		u.parsed(ev)
	case h3log.StreamTypeSet:
		u.advance(ev.StreamID, int64(quicvarint.Len(ev.StreamTypeBytes)))
	}
}

// received takes in the frames of a packet that quic-go handled.
func (u *unread) received(frames []qlog.Frame) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, f := range frames {
		switch f := f.Frame.(type) {
		case *qlog.StreamFrame:
			if s := u.inflow(f.StreamID); s != nil {
				u.add(s, f)
			}
		case *qlog.ResetStreamFrame:
			if s := u.inflow(f.StreamID); s != nil {
				s.aborted = true
			}
		// These open a stream too.
		case *qlog.StopSendingFrame:
			u.inflow(f.StreamID)
		case *qlog.MaxStreamDataFrame:
			u.inflow(f.StreamID)
		case *qlog.StreamDataBlockedFrame:
			u.inflow(f.StreamID)
		}
	}
}

// sent takes in the frames of a packet that quic-go sends. Most packets hold
// none of these, so each case locks for itself.
func (u *unread) sent(frames []qlog.Frame) {
	for _, f := range frames {
		switch f := f.Frame.(type) {
		case *qlog.MaxStreamDataFrame:
			// The window begins where the stream was read to.
			u.edit(f.StreamID, func(s *inflow) { u.readTo(s, int64(f.MaximumStreamData)-MaxStreamWindow) })
		case *qlog.StopSendingFrame:
			u.edit(f.StreamID, func(s *inflow) { s.stopped = true })
		case *qlog.ResetStreamFrame:
			u.edit(f.StreamID, func(s *inflow) { s.answered = true })
		case *qlog.MaxStreamsFrame:
			u.letGo(int(f.Type), int64(f.MaxStreamNum))
		}
	}
}

// parsed takes in a frame that quic-go's HTTP/3 server read from a stream.
func (u *unread) parsed(ev h3log.FrameParsed) {
	length, payload := int64(ev.Raw.Length), int64(ev.Raw.PayloadLength)
	if length < 0 || payload < 0 {
		return // The section was not read, and its stream ends.
	}
	u.edit(ev.StreamID, func(s *inflow) {
		s.at += s.skip + length - payload
		s.skip = 0
		switch ev.Frame.Frame.(type) {
		case h3log.DataFrame: // Its payload is read by the body of the request.
		case h3log.HeadersFrame:
			s.at += payload
		default: // It may be reported before its payload was skipped.
			s.skip = payload
		}
		u.readTo(s, s.at)
	})
}

// edit runs f on the record of a stream, unless the stream is over.
func (u *unread) edit(id quic.StreamID, f func(*inflow)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s := u.inflow(id); s != nil {
		f(s)
	}
}

// advance takes in that n more bytes of a stream were read.
func (u *unread) advance(id quic.StreamID, n int64) {
	u.edit(id, func(s *inflow) {
		s.at += n
		u.readTo(s, s.at)
	})
}

// left returns how much of a stream came and was not read, up to the end of
// its furthest piece.
func (u *unread) left(id quic.StreamID) (n int64) {
	u.edit(id, func(s *inflow) { n = max(s.high-s.read, 0) })
	return n
}

// opening reports whether a request is on its way whose header section did
// not come whole yet.
func (u *unread) opening() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.ContainsFunc(u.inflows, func(s *inflow) bool {
		return s.id%4 == 0 && !s.taken && !s.stopped && !s.aborted && !s.answered
	})
}

// take keeps the record of a stream until give, for a request that has it.
func (u *unread) take(id quic.StreamID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.inflow(id)
	if s == nil {
		s = u.record(id)
	}
	s.taken = true
}

// give ends what take began. The request no longer reads the stream, whose
// pieces count until quic-go lets go of it.
func (u *unread) give(id quic.StreamID) {
	u.edit(id, func(s *inflow) {
		s.taken, s.stopped = false, true
		u.forget()
	})
}

// whenFull sets what to do once the memory passed MaxUnreadMemory, and does
// it at once where it already has. f must not wait for the connection.
func (u *unread) whenFull(f func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.onFull = f
	if u.full && f != nil {
		f()
	}
}

// The methods below have their caller hold u.mu.

// inflow returns the record of a stream, nil for one of the Node's own and
// for one that is over. A new stream opens those of its kind below it too
// (RFC 9000 section 3.2).
func (u *unread) inflow(id quic.StreamID) *inflow {
	if u.last != nil && u.last.id == id {
		return u.last
	}
	kind, number := id>>1&1, int64(id/4)
	if id%2 != 0 || number >= u.opened[kind]+[2]int64{MaxStreams, MaxUniStreams}[kind] {
		return nil // The second is an error, which ends the connection.
	}
	for ; u.opened[kind] <= number; u.opened[kind]++ {
		u.record(quic.StreamID(u.opened[kind]*4) + kind<<1)
	}
	i := slices.IndexFunc(u.inflows, func(s *inflow) bool { return s.id == id })
	if i < 0 {
		return nil
	}
	u.last = u.inflows[i]
	return u.last
}

// record begins the record of a stream.
func (u *unread) record(id quic.StreamID) *inflow {
	var s *inflow
	if n := len(u.spare); n > 0 {
		s, u.spare = u.spare[n-1], u.spare[:n-1]
	} else {
		s = new(inflow)
	}
	*s = inflow{id: id, size: -1}
	u.inflows = append(u.inflows, s)
	u.check()
	return s
}

// add counts the piece that f brought.
func (u *unread) add(s *inflow, f *qlog.StreamFrame) {
	end := f.Offset + f.Length
	if s.stopped || end > s.read+MaxStreamWindow {
		return // The second is an error, which ends the connection.
	}
	if f.Fin {
		s.size = end
	}
	s.ahead = s.ahead || f.Offset > s.high
	s.high = max(s.high, end)
	if f.Length == 0 || end <= s.read {
		return
	}
	m := pieceMemory(f.Length)
	b := &s.blocks[(end-1)/blockSize%blocks]
	b.pieces++
	b.waiting += uint32(m) //nolint:gosec // G115: at most pieceHead and pieceBuffer.
	s.pieces++
	s.waiting += m
	if s.pieces > s.most {
		s.most = s.pieces
		m += pieceEntry
	}
	u.memory += m
	u.check()
}

// readTo takes the pieces off the count that end before to.
func (u *unread) readTo(s *inflow, to int64) {
	from := s.read
	if to <= from {
		return
	}
	s.read = to
	if s.pieces == 0 {
		return
	}
	before := s.waiting
	if to >= s.high {
		clear(s.blocks[:])
		s.pieces, s.waiting = 0, 0
	} else {
		for i := from / blockSize; i < to/blockSize; i++ {
			b := &s.blocks[i%blocks]
			s.pieces -= int(b.pieces)
			s.waiting -= int(b.waiting)
			b.pieces, b.waiting = 0, 0
		}
	}
	u.memory -= before - s.waiting
}

// letGo takes in the limit of a MAX_STREAMS frame, which quic-go raises by
// one for each stream that it let go of.
func (u *unread) letGo(kind int, limit int64) {
	// quic-go numbers unidirectional streams 0 there, and the others 1.
	kind = 1 - kind
	u.mu.Lock()
	defer u.mu.Unlock()
	if gone := limit - [2]int64{MaxStreams, MaxUniStreams}[kind]; gone > u.gone[kind] {
		u.gone[kind] = gone
		u.forget()
	}
}

// forget drops the records of streams that quic-go let go of. It is known how
// many these are, not which ones, so of those that are over the ones that
// take the least go.
func (u *unread) forget() {
	held := int(u.opened[0] + u.opened[1] - u.gone[0] - u.gone[1])
	for {
		records, least := len(u.inflows), -1
		for i, s := range u.inflows {
			switch {
			case s.taken && s.answered:
				records-- // It may be one of them, and is over once its request ended.
			case s.over() && (least < 0 || s.memory() < u.inflows[least].memory()):
				least = i
			}
		}
		if records <= held || least < 0 {
			return
		}
		s := u.inflows[least]
		u.memory -= s.memory()
		u.inflows = slices.Delete(u.inflows, least, least+1)
		u.spare = append(u.spare, s)
		if u.last == s {
			u.last = nil
		}
	}
}

// check calls onFull, once, when the connection holds too much: too much
// memory, or records of streams that no client leaves open.
func (u *unread) check() {
	if u.full || u.memory <= MaxUnreadMemory && len(u.inflows) <= maxInflows {
		return
	}
	u.full = true
	if u.onFull != nil {
		u.onFull()
	}
}
