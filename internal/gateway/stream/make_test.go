// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream_test

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/filter"
	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/jsonval"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for the text that a stream makes of the message in hand.

// upper returns a writer of msg in capitals, a kilobyte at a time, which has the
// kilobyte beside the text.
func upper(msg []byte) func(to *jsonval.Buffer) error {
	return func(to *jsonval.Buffer) error {
		if err := to.Reserve(kib); err != nil {
			return err
		}
		defer to.Release(kib)
		for part := range chunksOf(msg, kib) {
			to.Append(bytes.ToUpper(part))
		}
		return to.Err()
	}
}

// chunksOf yields the parts of n bytes that msg has.
func chunksOf(msg []byte, n int) func(yield func([]byte) bool) {
	return func(yield func([]byte) bool) {
		for len(msg) > 0 {
			part := msg[:min(n, len(msg))]
			if msg = msg[len(part):]; !yield(part) {
				return
			}
		}
	}
}

// TestMake: a text made of the message is charged beside it until Done, and no more
// than it takes once it is whole. The next one takes its place, and what was lent to the
// message serves it first.
func TestMake(t *testing.T) {
	b := body.NewBudget(8<<20, nil)
	s := open(t, b, nil)
	defer s.Close()
	h := s.Half(stream.ToUpstream)
	makes := func(msg []byte) {
		t.Helper()
		text, err := h.Make(t.Context(), upper(msg))
		if err != nil || !bytes.Equal(text, bytes.ToUpper(msg)) {
			t.Fatalf("Make = %d bytes, %v", len(text), err)
		}
	}
	msg, err := h.Read(t.Context(), bytes.NewReader(message(200*kib)), 200*kib)
	if err != nil {
		t.Fatal(err)
	}
	makes(msg[:20*kib])
	wantUsed(t, b, "with a text of 20 KiB in an array of 32,", 256*kib)
	makes(msg)
	if used := b.StreamUsed(); used < 400*kib || used > (200+250+32)*kib {
		t.Errorf("%d KiB are charged for two times 200", used/kib)
	}
	h.Done()
	wantUsed(t, b, "with the message forwarded,", 32*kib)

	// A text of no bytes is one.
	if text, err := h.Make(t.Context(), func(*jsonval.Buffer) error { return nil }); err != nil || text == nil || len(text) > 0 {
		t.Errorf("Make of nothing = %v, %v", text, err)
	}

	if msg, err = h.ReadLent(t.Context(), bytes.NewReader(message(64*kib)), 64*kib, 192*kib); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, b, "with 192 KiB lent to a message of 64,", 256*kib)
	makes(msg)
	wantUsed(t, b, "with a text in what was lent,", 256*kib)
	h.Done()
	wantUsed(t, b, "with that forwarded,", 32*kib)
}

// TestMakeReservesFirst: the heap has nothing of a text, nor of the smaller array that
// it outgrew, which the stream has not reserved, and a stream between two messages has
// no more than its Reservation.
func TestMakeReservesFirst(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	for _, size := range []int{100, 10 * kib, 60 * kib, 1024 * kib} {
		g := &allocs.Gauge[emit.Stripe]{}
		b := body.NewBudget(8<<20, g)
		msg := bytes.Repeat([]byte("A"), size)
		g.Watch()
		s := open(t, b, nil)
		h := s.Half(stream.ToClient)
		for range 3 {
			text, err := h.Make(t.Context(), func(to *jsonval.Buffer) error {
				for part := range chunksOf(msg, 100) {
					to.Append(part)
				}
				return to.Err()
			})
			if err != nil || !bytes.Equal(text, msg) {
				t.Fatalf("Make = %d bytes, %v, want %d", len(text), err, size)
			}
			g.Heap.Measure(b.Used())
			h.Done()
			g.Heap.Measure(b.Used())
			wantUsed(t, b, "between two messages,", stream.Reservation)
		}
		if g.Heap.Over > beside {
			t.Errorf("with texts of %d bytes the heap was %d bytes above what was reserved", size, g.Heap.Over)
		}
		s.Close()
		wantUsed(t, b, "closed,", 0)
	}
}

// TestMakeWaits: a text that the budget has no room for waits for it with nothing but
// the message in hand reserved, and is then written from its beginning.
func TestMakeWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(1024*kib, nil)
		s := open(t, b, nil)
		defer s.Close()
		h := s.Half(stream.ToClient)
		msg, err := h.Read(t.Context(), bytes.NewReader(message(100*kib)), 100*kib)
		if err != nil {
			t.Fatal(err)
		}
		const others = 800 * kib
		if err := b.ReserveStream(others, 0); err != nil {
			t.Fatal(err)
		}
		begun := 0
		made := reading{read: func(ctx context.Context, h *stream.Half, msg []byte) ([]byte, error) {
			return h.Make(ctx, func(to *jsonval.Buffer) error {
				begun++
				return upper(msg)(to)
			})
		}}
		o := start(t.Context(), made, h, msg)
		if o.done || b.Waiting() != 1 || begun != 1 {
			t.Fatalf("done %t with %d waiting after %d begins, %v", o.done, b.Waiting(), begun, o.err)
		}
		wantUsed(t, b, "while it waits,", others+128*kib)
		b.ReleaseStream(others, 0)
		synctest.Wait()
		if !o.done || o.err != nil || !bytes.Equal(o.msg, bytes.ToUpper(msg)) || begun != 2 {
			t.Fatalf("done %t with %d bytes after %d begins, %v", o.done, len(o.msg), begun, o.err)
		}
		if used := b.StreamUsed(); used < 200*kib || used > 256*kib {
			t.Errorf("%d KiB are charged for two times 100", used/kib)
		}
		h.Done()
		wantUsed(t, b, "with the message forwarded,", 32*kib)

		// A wait ends with its context, and leaves nothing of the text.
		if err := b.ReserveStream(1024*kib-32*kib, 0); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		o = start(ctx, made, h, msg)
		cancel(context.DeadlineExceeded)
		synctest.Wait()
		if !o.done || !errors.Is(o.err, context.DeadlineExceeded) || o.msg != nil {
			t.Fatalf("done %t with %d bytes, %v", o.done, len(o.msg), o.err)
		}
		wantUsed(t, b, "after the wait,", 1024*kib)
	})
}

// TestMakeFails: what keeps a writer from its text comes back as it is, with nothing
// of the text reserved, whether it had room for all of it or not. A closed stream makes
// none.
func TestMakeFails(t *testing.T) {
	b := body.NewBudget(256*kib, nil)
	s := open(t, b, nil)
	h := s.Half(stream.ToUpstream)
	fault := errors.New("no text")
	for _, size := range []int{0, 10 * kib, 100 * kib} {
		text, err := h.Make(t.Context(), func(to *jsonval.Buffer) error {
			to.Append(message(size))
			return fault
		})
		if text != nil || err != fault { //nolint:errorlint // The error itself, not one that wraps it.
			t.Errorf("Make = %d bytes, %v, want %v", len(text), err, fault)
		}
		h.Done()
		wantUsed(t, b, "after the fault,", 32*kib)
	}
	// The writer does not say what its text says.
	_, err := h.Make(t.Context(), func(to *jsonval.Buffer) error {
		to.Fail(filter.ErrTooLarge)
		return nil
	})
	if !errors.Is(err, filter.ErrTooLarge) {
		t.Errorf("Make = %v, want %v", err, filter.ErrTooLarge)
	}
	s.Close()
	if _, err := h.Make(t.Context(), func(to *jsonval.Buffer) error {
		to.AppendText(strings.Repeat("x", 10))
		return to.Err()
	}); !errors.Is(err, stream.ErrClosed) {
		t.Errorf("Make on a closed stream = %v, want %v", err, stream.ErrClosed)
	}
	wantUsed(t, b, "closed,", 0)
}
