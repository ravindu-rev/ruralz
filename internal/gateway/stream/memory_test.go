// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream_test

import (
	"bytes"
	"context"
	"runtime"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/gateway/body"
	"github.com/ravindu-rev/ruralz/internal/gateway/stream"
	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests that a stream reserves the memory of its buffers before it takes it
// (docs/architecture/02-configuration-model.md "Body buffering and limits").

// beside is what a stream may take that it does not reserve: itself, and nothing in
// proportion to its chunks.
const beside = 2 * kib

// TestGrowthIsReserved: a buffer that a chunk outgrows stays reserved, beside the
// larger one, until its bytes are there, and so does the smaller one that takes
// what is left of a large one.
func TestGrowthIsReserved(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	msg := message(1 << 20)
	for _, tt := range []struct {
		reading
		// peak is what is reserved at most: every byte of the message, and of the
		// buffer with half of it where that is outgrown.
		peak int64
	}{
		{readings()[0], 1024 * kib},
		{readings()[1], 1536 * kib},
		{readings()[2], 1536 * kib},
	} {
		g := &allocs.Gauge[emit.Stripe]{}
		b := body.NewBudget(8<<20, g)
		g.Watch()
		s := open(t, b, nil)
		h := s.Half(stream.ToClient)
		got, err := tt.read(t.Context(), h, msg)
		if err != nil || !bytes.Equal(got, msg) {
			t.Fatalf("%s: read %d bytes, %v", tt.name, len(got), err)
		}
		if g.Peak != tt.peak {
			t.Errorf("%s: %d KiB are reserved at most, want %d", tt.name, g.Peak/kib, tt.peak/kib)
		}
		if g.Heap.Over > beside {
			t.Errorf("%s: the heap was %d bytes above what was reserved", tt.name, g.Heap.Over)
		}
		s.Close()
	}

	// A piece of 600 KiB with 200 KiB of the next one behind it.
	g := &allocs.Gauge[emit.Stripe]{}
	b := body.NewBudget(8<<20, g)
	s := open(t, b, nil)
	defer s.Close()
	h := s.Half(stream.ToClient)
	if _, err := h.Scan(t.Context(), bytes.NewReader(msg[:800*kib]), pieces(600*kib)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Run(t.Context(), stream.Piece{Data: msg[:1]}); err != nil {
		t.Fatal(err)
	}
	wantUsed(t, b, "with the piece read,", 1024*kib)
	g.Watch()
	h.Done()
	if want := int64(1024+224) * kib; g.Peak != want {
		t.Errorf("%d KiB are reserved at most while the rest moves, want %d", g.Peak/kib, want/kib)
	}
	wantUsed(t, b, "with the rest moved,", 224*kib)
}

// pieces is a Splitter of a first piece of a length nobody declared, which waits
// until as much as it can have is there.
type pieces int

func (n pieces) Split(data []byte, _ bool) (stream.Cut, error) {
	if len(data) < int(n)+200*kib {
		return stream.Cut{}, nil
	}
	return stream.Cut{N: int(n)}, nil
}

// TestBuffersAreReservedAtTheirSize: what a stream reserves covers the memory of all
// the buffers it has, whole pages for each: one with the chunk of each direction, and
// two with what Filters put in its place.
func TestBuffersAreReservedAtTheirSize(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	// It takes five pages of 8 KiB.
	msg := message(33 * kib)
	b := body.NewBudget(8<<20, nil)
	var used, held int64
	base := int64(0)
	calls := 0
	s := open(t, b, func(_ context.Context, c *stream.Chunk) error {
		calls++
		for range 2 {
			if err := c.Replace(msg); err != nil {
				return err
			}
			c.Mark()
		}
		used, held = b.StreamUsed(), allocs.InUse()-base
		return nil
	})
	defer s.Close()
	base = allocs.InUse()
	for _, d := range []stream.Direction{stream.ToClient, stream.ToUpstream} {
		data, err := s.Half(d).Read(t.Context(), bytes.NewReader(msg), int64(len(msg)))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := s.Half(d).Run(t.Context(), stream.Piece{Data: data}); err != nil || !bytes.Equal(out, msg) {
			t.Fatalf("Run = %d bytes, %v", len(out), err)
		}
	}
	if calls != 2 || held < 6*40*kib || used < held-beside || used >= held+stream.Reservation {
		t.Errorf("with %d chunks replaced %d bytes are held and %d reserved", calls, held, used)
	}
}
