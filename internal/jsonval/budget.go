// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import "math"

// Budget is what the memory of a body is taken from, the Node's
// limits.maxBufferedBytes on the request path: a reader reserves the bytes that
// it is about to use, and gives them back once it has let go of them. An error
// of Reserve reserves nothing. A Budget is used by one goroutine at a time.
type Budget interface {
	Reserve(n int64) error
	Release(n int64)
}

// firstStep is what a Meter reserves at first, and lastStep the most that it
// reserves ahead of what is used.
const firstStep, lastStep = 4 << 10, 32 << 10

// Meter counts what a reader uses of a Budget, and is one itself, for a reader
// that makes many small allocations. It asks before each of them, which takes an
// addition: the Meter reserves ahead, little for a small body and lastStep for a
// large one, and gives back at the end what nobody used. Without a Budget it
// refuses nothing. The first call is Begin, and the last one End or Drop.
type Meter struct {
	budget Budget
	// used is what the reader uses, and reserved what it may use before the
	// Meter asks for more.
	used, reserved int64
}

// Begin makes the Meter ready to count what is taken from b, which may be nil.
func (m *Meter) Begin(b Budget) {
	m.budget, m.used, m.reserved = b, 0, 0
	if b == nil {
		m.reserved = math.MaxInt64
	}
}

// Reserve counts n bytes as used, or returns the error of the Budget and counts
// none.
func (m *Meter) Reserve(n int64) error {
	if n > m.reserved-m.used {
		return m.more(n)
	}
	m.used += n
	return nil
}

// more is Reserve when the n bytes are not there yet.
func (m *Meter) more(n int64) error {
	lack := n - (m.reserved - m.used)
	step := max(lack, min(max(m.reserved, firstStep), lastStep))
	err := m.budget.Reserve(step)
	if err != nil && step > lack {
		// The Budget may still have what is needed now.
		step = lack
		err = m.budget.Reserve(step)
	}
	if err != nil {
		return err
	}
	m.reserved += step
	m.used += n
	return nil
}

// Release counts n bytes as used no longer.
func (m *Meter) Release(n int64) { m.used -= n }

// End gives the Budget back what is not used, and returns how much is, which stays
// reserved until the caller gives it back.
func (m *Meter) End() int64 {
	used := m.used
	if m.budget != nil && m.reserved > used {
		m.budget.Release(m.reserved - used)
	}
	m.budget, m.used, m.reserved = nil, 0, 0
	return used
}

// Drop gives the Budget back all of it, for a reader that failed and refers to
// nothing that it made.
func (m *Meter) Drop() {
	m.used = 0
	m.End()
}

// Add appends v to s, whose array b holds: a longer one is reserved before it is made,
// and the one whose place it takes is given back then. With an error, that of b, s is
// what it was.
func Add[T any](b Budget, s []T, v T) ([]T, error) {
	if room := cap(s); len(s) == room {
		// It grows as an append does: twofold at first, and by a quarter later.
		more := max(room, 1)
		if room > 256 {
			more = room/4 + 192
		}
		if err := b.Reserve(ListSize[T](room + more)); err != nil {
			return s, err
		}
		longer := make([]T, room, room+more)
		copy(longer, s)
		s = longer
		b.Release(ListSize[T](room))
	}
	return append(s, v), nil
}
