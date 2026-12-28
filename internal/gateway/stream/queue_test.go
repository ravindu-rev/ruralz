// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream_test

import (
	"bytes"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
)

// Tests for the bytes a stream holds beside its chunks: the queue of a protocol
// whose source waits for no reader, and the message somebody still reads once
// the stream is closed (docs/architecture/07-multi-protocol.md "Multiplexing").

// TestReserveBesideTheChunks: the messages of a queue take increments of their
// own once they do not fit in what the stream has beside its chunks, and give
// them back one by one.
func TestReserveBesideTheChunks(t *testing.T) {
	b := body.NewBudget(1<<20, nil)
	s := open(t, b, nil)
	defer s.Close()
	for _, step := range []struct {
		n    int
		want int64
	}{{20 * kib, 32}, {12 * kib, 32}, {1, 64}, {200 * kib, 256}} {
		if !s.Reserve(step.n) {
			t.Fatalf("%d bytes are refused", step.n)
		}
		wantUsed(t, b, "with a message more,", step.want*kib)
	}
	h := s.Half(stream.ToClient)
	msg := message(28 * kib)
	if _, err := h.Read(t.Context(), bytes.NewReader(msg), int64(len(msg))); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, b, "with a chunk beside them,", 288*kib)
	s.Release(200 * kib)
	wantUsed(t, b, "with the largest message gone,", 64*kib)
	h.Done()
	wantUsed(t, b, "with the chunk gone,", 64*kib)
	s.Release(1)
	s.Release(12 * kib)
	s.Release(20 * kib)
	wantUsed(t, b, "with every message gone,", 32*kib)
}

// TestReserveNeverWaits: a message for which the budget has no bytes is refused
// at once and takes nothing, and so is every one of a closed stream.
func TestReserveNeverWaits(t *testing.T) {
	b := body.NewBudget(96*kib, nil)
	s := open(t, b, nil)
	if !s.Reserve(60*kib) || s.Reserve(40*kib) {
		t.Error("100 KiB beside a chunk fit in 96, or 60 do not")
	}
	wantUsed(t, b, "with one message refused,", 64*kib)
	if !s.Reserve(36 * kib) {
		t.Error("what is left of the budget is refused")
	}
	if b.Waiting() != 0 {
		t.Errorf("%d streams wait", b.Waiting())
	}
	s.Close()
	wantUsed(t, b, "after Close,", 0)
	if s.Reserve(1) {
		t.Error("a closed stream takes a message")
	}
	s.Release(60 * kib)
	wantUsed(t, b, "after a late Release,", 0)
}

// TestReleaseCoversAWait: a chunk that waits for bytes gets those of a message
// that leaves the queue, and one that the queue took bytes from meanwhile goes on
// waiting for what it needs.
func TestReleaseCoversAWait(t *testing.T) {
	for name, d := range directions() {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := body.NewBudget(64*kib, nil)
				s := open(t, b, nil)
				defer s.Close()
				if !s.Reserve(20 * kib) {
					t.Fatal("a message is refused")
				}
				if err := b.ReserveStream(32*kib, 0); err != nil {
					t.Fatal(err)
				}
				o := start(t.Context(), readings()[0], s.Half(d), message(20*kib))
				if o.done || b.Waiting() != 1 {
					t.Fatalf("a message and a chunk of 20 KiB fit in 32: %t, %v", o.done, o.err)
				}
				if !s.Reserve(10 * kib) {
					t.Fatal("a message that fits is refused while a chunk waits")
				}
				s.Release(10 * kib)
				synctest.Wait()
				if o.done {
					t.Fatalf("the chunk is read beside a message of 20 KiB, %v", o.err)
				}
				s.Release(20 * kib)
				synctest.Wait()
				if !o.done || o.err != nil {
					t.Fatalf("done %t, %v", o.done, o.err)
				}
				wantUsed(t, b, "with the chunk read,", 64*kib)
				s.Half(d).Done()
				wantUsed(t, b, "with the chunk gone,", 64*kib)
			})
		})
	}
}

// TestReserveWhileAChunkWaits: bytes that come free for a chunk which waits are
// not enough any more once a message took more of the stream's: the chunk asks
// for the rest and holds nothing meanwhile that another stream waits for.
func TestReserveWhileAChunkWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := body.NewBudget(160*kib, nil)
		if err := b.ReserveStream(128*kib, 0); err != nil {
			t.Fatal(err)
		}
		s := open(t, b, nil)
		defer s.Close()
		o := start(t.Context(), readings()[0], s.Half(stream.ToUpstream), message(40*kib))
		if o.done || !s.Reserve(30*kib) {
			t.Fatalf("done %t with %v, or a message of 30 KiB is refused", o.done, o.err)
		}
		b.ReleaseStream(32*kib, 0)
		synctest.Wait()
		if o.done || b.Waiting() != 1 {
			t.Fatalf("70 KiB fit in 64: %t, %v", o.done, o.err)
		}
		wantUsed(t, b, "while the chunk waits for more,", 128*kib)
		b.ReleaseStream(32*kib, 0)
		synctest.Wait()
		if !o.done || o.err != nil {
			t.Fatalf("done %t, %v", o.done, o.err)
		}
		wantUsed(t, b, "with the chunk read,", (64+96)*kib)
	})
}

// TestLentBytesOutliveTheStream: a closed stream keeps the increments of the
// bytes somebody still reads, and returns them when they do not any more.
func TestLentBytesOutliveTheStream(t *testing.T) {
	b := body.NewBudget(1<<20, nil)
	s := open(t, b, nil)
	msg := message(100 * kib)
	h := s.Half(stream.ToUpstream)
	if _, err := h.Read(t.Context(), bytes.NewReader(msg), int64(len(msg))); err != nil {
		t.Fatal(err)
	}
	if !s.Reserve(200) || !s.Reserve(300*kib) {
		t.Fatal("a message is refused")
	}
	s.Lend(len(msg))
	s.Lend(200)
	wantUsed(t, b, "with bytes lent,", 416*kib)
	s.Close()
	wantUsed(t, b, "after Close,", 128*kib)
	s.Return(200)
	wantUsed(t, b, "with a part returned,", 128*kib)
	s.Return(len(msg))
	wantUsed(t, b, "with everything returned,", 0)

	// An open stream has them for the chunk either way.
	s = open(t, b, nil)
	h = s.Half(stream.ToUpstream)
	if _, err := h.Read(t.Context(), bytes.NewReader(msg), int64(len(msg))); err != nil {
		t.Fatal(err)
	}
	s.Lend(len(msg))
	h.Done()
	wantUsed(t, b, "with the chunk done and its bytes lent,", 128*kib)
	s.Return(len(msg))
	wantUsed(t, b, "with them returned,", 32*kib)
	s.Close()
	wantUsed(t, b, "after the other Close,", 0)
}

// TestQueuesUnderLoad: streams whose queues fill and drain while chunks go both
// ways keep to the budget, all get on, and give everything back, also what was
// lent when they closed.
func TestQueuesUnderLoad(t *testing.T) {
	b := body.NewBudget(1<<20, nil)
	sizes := []int{0, 100, 31 * kib, 40 * kib, 100 * kib}
	var all sync.WaitGroup
	for i := range 6 {
		s := open(t, b, nil)
		all.Go(func() {
			var parts sync.WaitGroup
			for _, d := range directions() {
				parts.Go(func() {
					h := s.Half(d)
					for k := range 60 {
						msg := message(sizes[(i+k)%len(sizes)])
						if _, err := h.Read(t.Context(), bytes.NewReader(msg), int64(len(msg))); err != nil {
							t.Error(err)
							return
						}
						h.Done()
					}
				})
			}
			parts.Go(func() {
				held := 0
				for k := range 200 {
					if n := sizes[(i+k)%len(sizes)]; s.Reserve(n) {
						held += n
					}
					if k%3 == 0 {
						s.Release(held)
						held = 0
					}
				}
				s.Release(held)
			})
			parts.Wait()
			if !s.Reserve(100) {
				t.Error("a small message is refused")
			}
			s.Lend(100)
			s.Close()
			s.Return(100)
		})
	}
	all.Wait()
	if b.Used() != 0 || b.Waiting() != 0 {
		t.Errorf("%d bytes held and %d streams waiting after the last stream", b.Used(), b.Waiting())
	}
}
