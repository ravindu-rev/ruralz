// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package detect

import (
	"iter"
	"math/bits"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// cover says which bytes of a text belong to a match, a bit for each, so
// matches that overlap or touch are one run, and what it takes is a small part
// of the text that is held, however many matches that has.
type cover struct {
	// base is the place in the text of the first bit, a multiple of 64.
	base int
	bits []uint64
	// room is how many words the text at hand may need, for all of which the first
	// match in it makes room.
	room int
	// floor is where the text starts that may still change: what is before it
	// is settled, and a match that is certain later takes no part of it.
	floor int
	// from and to are the run that the last match belongs to.
	from, to int
}

// coverWords returns for how many words the list of the bits makes room that a text
// of n bytes has, wherever in a word its first byte has its bit. A stream whose text
// gets longer byte by byte moves its list for every 1 KiB of that.
func coverWords(n int) int { return ((n+126)>>6 + 15) &^ 15 }

// coverCost is what the bits of n bytes take at most, in bytes: those of the text at
// hand, and those that move to a longer list.
func coverCost(n int) int64 { return 2 * jsonval.AllocSize(8*int64(coverWords(n)), false) }

// reset forgets the text and starts another.
func (c *cover) reset() { *c = cover{bits: c.bits[:0]} }

// holds says that the text from the first bit on, or from any place up to 63 bytes
// behind it, has n bytes.
func (c *cover) holds(n int) { c.room = coverWords(n) }

// add marks the text of a match. A match goes on a character at a time as
// long as a longer one is preferred, so only what the last run does not
// have is marked.
func (c *cover) add(from, to int) {
	from = max(from, c.floor)
	if from >= to {
		return
	}
	if to < c.from || c.to < from {
		c.mark(from, to)
		c.from, c.to = from, to
		return
	}
	if from < c.from {
		c.mark(from, c.from)
		c.from = from
	}
	if c.to < to {
		c.mark(c.to, to)
		c.to = to
	}
}

// mark sets the bits of from up to to.
func (c *cover) mark(from, to int) {
	from, to = max(from, c.floor)-c.base, to-c.base
	if had, need := len(c.bits), (to-1)>>6+1; need > had {
		if need > cap(c.bits) {
			c.bits = append(make([]uint64, 0, max(need, c.room)), c.bits...)
		}
		c.bits = c.bits[:need]
		clear(c.bits[had:])
	}
	for from < to {
		next := min(to, (from|63)+1)
		c.bits[from>>6] |= ^uint64(0) >> (64 - (next - from)) << (from & 63)
		from = next
	}
}

// ranges yields the runs from from up to end, with places that count from
// there.
func (c *cover) ranges(from, end int) iter.Seq[Range] {
	return func(yield func(Range) bool) {
		for at := from; at < end; {
			start, stop := c.next(at, end)
			if start == stop || !yield(Range{From: start - from, To: stop - from}) {
				return
			}
			at = stop
		}
	}
}

// next returns the first run at or after from that starts before end, cut
// off there, or end twice when there is none.
func (c *cover) next(from, end int) (start, stop int) {
	start = c.scan(from, end, 0)
	return start, c.scan(start, end, ^uint64(0))
}

// past returns the end of the run that the byte at is in, or at. Text that is
// settled is not looked at.
func (c *cover) past(at, end int) int { return c.scan(max(at, c.floor), end, ^uint64(0)) }

// scan returns the first byte at or after from and before end whose bit is
// not that of same, or end.
func (c *cover) scan(from, end int, same uint64) int {
	for at := from - c.base; at < end-c.base; at = (at | 63) + 1 {
		word := uint64(0)
		if at>>6 < len(c.bits) {
			word = c.bits[at>>6]
		} else if same == 0 {
			break
		}
		if word = (word ^ same) >> (at & 63); word != 0 {
			return min(end, c.base+at+bits.TrailingZeros64(word))
		}
	}
	return end
}

// drop forgets the text before until, which has left.
func (c *cover) drop(until int) {
	if words := (until - c.base) >> 6; words > 0 {
		c.base += words << 6
		c.bits = c.bits[:copy(c.bits, c.bits[min(words, len(c.bits)):])]
	}
}
