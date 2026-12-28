// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
)

// TestMade covers the body of a request that the Node made: every attempt gets a
// reader of its own that stays good, and one that is a message is handed over
// whole.
func TestMade(t *testing.T) {
	t.Parallel()
	for _, message := range []bool{false, true} {
		m := NewMade([]byte("content"), message)
		if m.ContentLength() != 7 || !m.Replayable() || string(m.Buffered()) != "content" {
			t.Fatalf("message %v: length %d, replayable %v, buffered %q", message, m.ContentLength(), m.Replayable(), m.Buffered())
		}
		first, err := m.Open()
		if err != nil {
			t.Fatal(err)
		}
		second, err := m.Open()
		if err != nil {
			t.Fatal(err)
		}
		for i, r := range []io.ReadCloser{second, first} {
			got, err := io.ReadAll(r)
			if err != nil || string(got) != "content" {
				t.Errorf("message %v, reader %d: %q, %v", message, i, got, err)
			}
			whole, ok := r.(interface{ Message() []byte })
			if ok != message || ok && string(whole.Message()) != "content" {
				t.Errorf("message %v, reader %d hands over a message: %v", message, i, ok)
			}
		}
	}
	for _, b := range [][]byte{nil, {}} {
		m := NewMade(b, true)
		r, err := m.Open()
		if err != nil || r != http.NoBody || m.ContentLength() != 0 || m.Buffered() == nil {
			t.Errorf("an empty body opens as %v, %v, with length %d and buffered %v", r, err, m.ContentLength(), m.Buffered())
		}
	}
}

// charges is a Charger that keeps what it was asked for.
type charges struct {
	held, limit, peak int64
	asked             []int64
}

func (c *charges) Reserve(n int64) error {
	c.asked = append(c.asked, n)
	if c.held+n > c.limit {
		return ErrBudget
	}
	c.held += n
	c.peak = max(c.peak, c.held)
	return nil
}

func (c *charges) Release(n int64) { c.held -= n }

// TestBuildChargesFirst covers that memory is charged before a conversion takes
// it: the conversion gets no more room than the budget gave, tries again with more
// when that was too little, and leaves only its result charged.
func TestBuildChargesFirst(t *testing.T) {
	t.Parallel()
	const kib = int64(1) << 10
	other := errors.New("no message")
	for _, tc := range []struct {
		name          string
		size, need    int64
		limit, budget int64
		grown         int64
		fail          error
		rooms         []int64
		want          error
		held          int64
	}{
		{name: "small", size: 10, need: 100, limit: 1 << 20, budget: 1 << 30, rooms: []int64{32 * kib}, held: 100},
		{name: "four times the input", size: 100 * kib, need: 300 * kib, limit: 1 << 20, budget: 1 << 30, rooms: []int64{400 * kib}, held: 300 * kib},
		{name: "again with more", size: 1, need: 600 * kib, limit: 1 << 20, budget: 1 << 30, rooms: []int64{32 * kib, 128 * kib, 512 * kib, 1024 * kib}, held: 600 * kib},
		{name: "at the limit", size: 1, need: 10, limit: 10, budget: 1 << 30, rooms: []int64{10}, held: 10},
		{name: "one over the limit", size: 1, need: 11, limit: 10, budget: 1 << 30, rooms: []int64{10}, want: ErrTooLarge},
		{name: "no limit", size: 1, need: 1, limit: 0, budget: 1 << 30, rooms: []int64{0}, want: ErrTooLarge},
		{name: "no budget", size: 1, need: 10, limit: 1 << 20, budget: 32*kib - 1, want: ErrBudget},
		{name: "no budget for more", size: 1, need: 100 * kib, limit: 1 << 20, budget: 100 * kib, rooms: []int64{32 * kib, 64 * kib}, want: ErrBudget},
		{name: "less near the ceiling", size: 100 * kib, need: 90 * kib, limit: 1 << 20, budget: 110 * kib, rooms: []int64{100 * kib}, held: 90 * kib},
		{name: "a larger array", size: 1, need: 32 * kib, grown: 40 * kib, limit: 1 << 20, budget: 1 << 30, rooms: []int64{32 * kib}, held: 40 * kib},
		{name: "no budget for a larger array", size: 1, need: 32 * kib, grown: 40 * kib, limit: 1 << 20, budget: 32 * kib, rooms: []int64{32 * kib}, want: ErrBudget},
		{name: "another error", size: 1, need: 10, limit: 1 << 20, budget: 1 << 30, fail: other, rooms: []int64{32 * kib}, want: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &charges{limit: tc.budget}
			var rooms []int64
			b, err := Build(c, int(tc.size), tc.limit, func(room int64) ([]byte, error) {
				rooms = append(rooms, room)
				if c.held < room {
					t.Errorf("%d bytes are charged for a room of %d", c.held, room)
				}
				if tc.fail != nil {
					return nil, tc.fail
				}
				if tc.need > room {
					return nil, fmt.Errorf("converting: %w", ErrTooLarge)
				}
				return append(make([]byte, 0, max(tc.need, tc.grown)), bytes.Repeat([]byte("x"), int(tc.need))...), nil
			})
			if !errors.Is(err, tc.want) || err == nil && int64(len(b)) != tc.need {
				t.Fatalf("%d bytes, error %v; want %d and %v", len(b), err, tc.need, tc.want)
			}
			if !slices.Equal(rooms, tc.rooms) {
				t.Errorf("rooms %v, want %v", rooms, tc.rooms)
			}
			if c.held != tc.held || int64(cap(b)) != tc.held {
				t.Errorf("%d bytes stay charged for a result with room for %d, want %d", c.held, cap(b), tc.held)
			}
		})
	}
}
