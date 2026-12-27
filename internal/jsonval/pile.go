// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

// firstItems is the room that a pile has at first.
const firstItems = 16

// pile holds what the open arrays or objects of a text have so far, one behind
// the other, so that each gets its storage once, at the size that it needs, when
// it ends. It grows by blocks: what it holds is not moved once it is large, and
// is no more than a block larger than it has to be. A pile takes its memory from
// a Meter, that of the block that it keeps from one text to the next included.
type pile[T any] struct {
	// top is the block that takes the next item, with the capacity that the
	// Meter knows of, and under are the full blocks below it.
	top   []T
	under [][]T
	// first is the lowest block, which the pile keeps, and spare a block that
	// is empty again.
	first, spare []T
	// firstUsed is the most of first that a text used, and held what the pile
	// takes from the Meter.
	firstUsed int
	held      int64
}

// blockOf returns how many items of size bytes a block holds.
func blockOf(size int64) int { return int(maxScratch / size) }

// push puts an item of size bytes on the pile.
func (p *pile[T]) push(m *Meter, size int64, item T) error {
	if len(p.top) < cap(p.top) {
		p.top = append(p.top, item)
		return nil
	}
	return p.pushMore(m, size, item)
}

// pushMore is push when the top block is full.
func (p *pile[T]) pushMore(m *Meter, size int64, item T) error {
	if err := p.grow(m, size); err != nil {
		return err
	}
	p.top = append(p.top, item)
	return nil
}

// grow makes room for one more item at least.
func (p *pile[T]) grow(m *Meter, size int64) error {
	block := blockOf(size)
	if cap(p.top) == block {
		next := p.spare
		p.spare = nil
		if next == nil {
			if err := m.Reserve(blockSize); err != nil {
				return err
			}
			p.held += blockSize
			next = make([]T, 0, block)
		}
		p.under = append(p.under, p.top)
		p.top = next
		return nil
	}
	// The first block grows as an append does, up to its full size.
	n := min(max(2*cap(p.top), firstItems), block)
	next := AllocSize(int64(n)*size, true)
	if n <= cap(p.first) {
		if err := m.Reserve(next - p.held); err != nil {
			return err
		}
		p.top = p.first[:len(p.top):n]
	} else {
		if err := m.Reserve(next); err != nil {
			return err
		}
		p.first = append(make([]T, 0, n), p.top...)
		p.top = p.first
		m.Release(p.held)
	}
	p.firstUsed, p.held = n, next
	return nil
}

// blockSize is what a block takes with its place in pile.under, twice for the
// growth of that list.
const blockSize = maxScratch + 2*24

// pop takes the last items off the pile, n of them or as many as lie side by
// side, and returns them in the order in which they came. They stay as they are
// until the next push.
func (p *pile[T]) pop(m *Meter, n int) []T {
	if len(p.top) == 0 {
		// The block is empty. One stays, for the items that a text puts on and
		// takes off here again and again.
		if p.spare == nil {
			p.spare = p.top
		} else {
			m.Release(blockSize)
			p.held -= blockSize
		}
		last := len(p.under) - 1
		p.top, p.under[last] = p.under[last], nil
		p.under = p.under[:last]
	}
	from := max(len(p.top)-n, 0)
	items := p.top[from:]
	p.top = p.top[:from]
	return items
}

// drop empties the pile and gives the Meter back what it took. The pile keeps
// its first block for the next text, and refers to nothing in it.
func (p *pile[T]) drop(m *Meter) {
	m.Release(p.held)
	clear(p.first[:p.firstUsed])
	*p = pile[T]{first: p.first}
}
