// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package supergraph

import (
	"github.com/ravindu-rev/ruralz/internal/graphql"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
)

// memory is what the work on a request holds beside the texts that it writes: the
// maps, lists and records that it makes of the operation. Each of them is taken from
// the budget of the request before it is made, as large as it is in the heap, and
// counts toward no bound.
//
// Once there is none for what was asked, whatever is asked after that is refused,
// from this memory and from those beside it. So whoever works asks for that where
// there is much left to do and at the end, and what is missing until then says
// nothing about the operation.
type memory struct {
	budget *graphql.Budget
	// held is what was taken and not given back.
	held int64
	// err is why there is no more, nil as long as there was enough.
	err *error
}

func newMemory(b *graphql.Budget) memory { return memory{budget: b, err: new(error)} }

// beside returns a memory for what goes at another time than what is in m.
func (m *memory) beside() memory { return memory{budget: m.budget, err: m.err} }

// failure returns why something is missing, or nil.
func (m *memory) failure() error { return *m.err }

// failed reports whether something is missing.
func (m *memory) failed() bool { return *m.err != nil }

// fail keeps err, unless it is nil or there was one before.
func (m *memory) fail(err error) {
	if *m.err == nil {
		*m.err = err
	}
}

// Reserve takes n bytes, or returns the error of the budget. That is not kept, for
// a text may do with less than it has asked for.
func (m *memory) Reserve(n int64) error {
	if err := m.budget.Reserve(n); err != nil {
		return err
	}
	m.held += n
	return nil
}

// Release gives n bytes back.
func (m *memory) Release(n int64) {
	m.held -= n
	m.budget.Release(n)
}

// take takes n bytes, and reports whether there were as many.
func (m *memory) take(n int64) bool {
	if *m.err == nil {
		*m.err = m.Reserve(n)
	}
	return *m.err == nil
}

// backTo gives back all but held bytes, for what was taken since there were as many
// and is no longer in use.
func (m *memory) backTo(held int64) { m.Release(m.held - held) }

// made returns a new T, or nil without the memory for it.
func made[T any](m *memory) *T {
	if !m.take(jsonval.ListSize[T](1)) {
		return nil
	}
	return new(T)
}

// push appends v to s, unless there is no memory for that.
func push[T any](m *memory, s []T, v T) []T {
	if !m.failed() {
		var err error
		s, err = jsonval.Add(m, s, v)
		m.fail(err)
	}
	return s
}

// table is a map whose memory is taken as it grows. The zero table is empty.
type table[K comparable, V any] struct {
	at map[K]V
	// room is for how many entries there is memory, and size how much that is.
	room int
	size int64
}

// entry has the size of a key of a map with its value, as the map holds them.
type entry[K comparable, V any] struct {
	_ K
	_ V
}

// set gives the key k the value v, unless there is no memory for that.
func (t *table[K, V]) set(m *memory, k K, v V) {
	moved := int64(0)
	if len(t.at) == t.room {
		if _, is := t.at[k]; !is {
			room, size, stays := jsonval.MapGrowth(t.room, jsonval.SizeOf[entry[K, V]]())
			if !m.take(size - t.size + stays) {
				return
			}
			if t.at == nil {
				t.at = map[K]V{}
			}
			t.room, t.size, moved = room, size, stays
		}
	}
	t.at[k] = v
	m.Release(moved)
}

// mapSize returns what a map takes that is made for n entries.
func mapSize[K comparable, V any](n int) int64 {
	size := jsonval.SizeOf[entry[K, V]]()
	return jsonval.MapSizeOf(int64(n), size) + jsonval.MapSpare(int64(n), size)
}
