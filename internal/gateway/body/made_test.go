// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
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

// written returns what Build runs for a text of n bytes that comes in pieces, with beside
// bytes that stand beside it while it is written. fail is its error.
func written(n, beside int, fail error) func(to *jsonval.Buffer) error {
	return func(to *jsonval.Buffer) error {
		if err := to.Reserve(int64(beside)); err != nil {
			return err
		}
		defer to.Release(int64(beside))
		piece := strings.Repeat("x", 100)
		for left := n; left > 0; left -= len(piece) {
			to.AppendText(piece[:min(left, len(piece))])
		}
		return errors.Join(to.Err(), fail)
	}
}

// TestBuild covers that a text takes no memory that is not charged, while it grows and
// moves over included, and that what stays charged is what the text holds, or nothing
// after an error. The length of the input is only a guess: where the budget has no room
// for as much, it may have it for the text.
func TestBuild(t *testing.T) {
	t.Parallel()
	const kib = 1 << 10
	other := errors.New("no message")
	for _, tc := range []struct {
		name               string
		size, text, beside int
		limit              int64
		fail, want         error
	}{
		{name: "nothing"},
		{name: "nothing of an input", size: 100},
		{name: "small", size: 10, text: 100},
		{name: "as long as the input", size: 5000, text: 5000},
		{name: "much shorter than the input", size: 1 << 20, text: 100},
		{name: "many times the input", size: 100, text: 300 * kib},
		{name: "beside something", size: 100, text: 3 * kib, beside: 200 * kib},
		{name: "room for the text alone", size: 64 * kib, text: 1000, limit: 4 * kib},
		{name: "no room", size: 64 * kib, text: 1000, limit: 999, want: ErrBudget},
		{name: "no room for more", size: 100, text: 100 * kib, limit: 100 * kib, want: ErrBudget},
		{name: "no room beside the text", size: 100, text: 100, beside: 5 * kib, limit: 5 * kib, want: ErrBudget},
		{name: "another error", size: 100, text: 100 * kib, fail: other, want: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l := &allocs.Ledger{Limit: tc.limit, Refusal: ErrBudget}
			text, held, err := Build(l, tc.size, written(tc.text, tc.beside, tc.fail))
			if !errors.Is(err, tc.want) || err == nil && len(text) != tc.text {
				t.Fatalf("%d bytes, error %v; want %d and %v", len(text), err, tc.text, tc.want)
			}
			if takes := jsonval.AllocSize(int64(cap(text)), false); held != takes || l.Reserved != held {
				t.Errorf("%d bytes stay charged and %d are said to, for a text that takes %d", l.Reserved, held, takes)
			}
			if err == nil && cap(text) > max(2*tc.text, 64) {
				t.Errorf("a text of %d bytes keeps room for %d", tc.text, cap(text))
			}
		})
	}
}

// TestBuildChargesFirst measures that: the heap is never above what is charged.
func TestBuildChargesFirst(t *testing.T) {
	var works []allocs.Work
	for _, n := range []int{100, 40 << 10, 300 << 10, 3 << 20} {
		for _, size := range []int{0, n, 4 * n} {
			works = append(works, allocs.Work{Name: fmt.Sprintf("%d bytes of %d", n, size), Do: func(b *allocs.Ledger) (any, int64, error) {
				return Build(b, size, written(n, 0, nil))
			}})
		}
	}
	allocs.CheckFirst(t, works...)
}
