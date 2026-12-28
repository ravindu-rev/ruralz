// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

// Tests for a stream that waits for bytes (docs/architecture/03-data-plane.md
// "Streaming": a larger chunk grows the reservation from the stream share,
// then free general budget, else the stream pauses until bytes free up,
// within the Route timeout).

// awaited is one AwaitStream call running on its own goroutine.
type awaited struct {
	done bool
	got  int64
	err  error
}

// await starts AwaitStream of n bytes and returns its outcome, read after
// synctest.Wait.
func await(ctx context.Context, b *Budget, n int64) *awaited {
	a := &awaited{}
	go func() {
		a.got, a.err = b.AwaitStream(ctx, n, n, 0)
		a.done = true
	}()
	synctest.Wait()
	return a
}

func (a *awaited) want(t *testing.T, done bool, err error) {
	t.Helper()
	synctest.Wait()
	if a.done != done || !errors.Is(a.err, err) {
		t.Fatalf("AwaitStream returned %v with %v, want %v with %v", a.done, a.err, done, err)
	}
}

// TestAwaitStreamTakesFreeBytes: bytes that are free are reserved without
// waiting, from the share and from general budget: as many of the most asked
// for as fit, and never fewer than the least.
func TestAwaitStreamTakesFreeBytes(t *testing.T) {
	tests := []struct {
		name        string
		held        int64
		least, most int64
		want        int64
	}{
		{"all of it", 0, 32 * kib, 96*kib + 1, 128 * kib},
		{"a part of it", 64 * kib, 32 * kib, 128 * kib, 64 * kib},
		{"the least", 64 * kib, 33 * kib, 96 * kib, 64 * kib},
		{"nothing needed, some free", 96 * kib, 0, 64 * kib, 32 * kib},
		{"nothing needed, nothing free", 128 * kib, 0, 64 * kib, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBudget(128*kib, nil)
			if err := b.ReserveStream(tt.held, 0); err != nil {
				t.Fatal(err)
			}
			got, err := b.AwaitStream(context.Background(), tt.least, tt.most, 0)
			if err != nil || got != tt.want {
				t.Fatalf("AwaitStream(%d, %d) = %d, %v, want %d", tt.least, tt.most, got, err, tt.want)
			}
			if b.StreamUsed() != tt.held+tt.want || b.Waiting() != 0 {
				t.Fatalf("stream %d, waiting %d", b.StreamUsed(), b.Waiting())
			}
			b.ReleaseStream(got, 0)
			b.ReleaseStream(tt.held, 0)
			if b.Used() != 0 {
				t.Fatalf("Used = %d after the release", b.Used())
			}
		})
	}
}

// TestAwaitStreamWaitsForBytes: whatever frees bytes ends the wait: another
// stream, a gate that held general budget, a raised limits.maxBufferedBytes
// and the end of a handover's external usage.
func TestAwaitStreamWaitsForBytes(t *testing.T) {
	tests := []struct {
		name string
		free func(b *Budget, gate *Account)
	}{
		{"a stream releases", func(b *Budget, _ *Account) { b.ReleaseStream(32*kib, 0) }},
		{"a gate releases", func(_ *Budget, gate *Account) { gate.ReleaseAll() }},
		{"the total rises", func(b *Budget, _ *Account) { b.SetTotal(256 * kib) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := NewBudget(128*kib, nil)
				var gate Account
				gate.Bind(b, Gate, 0)
				if err := gate.Reserve(64 * kib); err != nil {
					t.Fatal(err)
				}
				if err := b.ReserveStream(64*kib, 0); err != nil {
					t.Fatal(err)
				}
				a := await(t.Context(), b, 32*kib)
				a.want(t, false, nil)
				if b.Waiting() != 1 {
					t.Fatalf("Waiting = %d", b.Waiting())
				}
				if err := b.ReserveStream(1, 0); !errors.Is(err, ErrBudget) {
					t.Fatalf("ReserveStream of a spent budget = %v", err)
				}
				tt.free(b, &gate)
				a.want(t, true, nil)
				if b.Waiting() != 0 {
					t.Fatalf("Waiting = %d after the grant", b.Waiting())
				}
				checkInvariants(t, b)
			})
		})
	}
	t.Run("a handover ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			b := NewBudget(128*kib, nil)
			b.SetExternal(128 * kib)
			a := await(t.Context(), b, 32*kib)
			a.want(t, false, nil)
			b.SetExternal(0)
			a.want(t, true, nil)
		})
	})
}

// TestAwaitStreamServesInOrder: waiting streams are served in the order they
// began to wait, so small chunks that would fit never starve a large one, and
// a stream that could do with less than it asks for takes nothing past them.
func TestAwaitStreamServesInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBudget(128*kib, nil)
		if err := b.ReserveStream(128*kib, 0); err != nil {
			t.Fatal(err)
		}
		large := await(t.Context(), b, 96*kib)
		small := await(t.Context(), b, 32*kib)
		b.ReleaseStream(64*kib, 0)
		large.want(t, false, nil)
		small.want(t, false, nil)
		if got, err := b.AwaitStream(t.Context(), 0, 32*kib, 0); got != 0 || err != nil {
			t.Fatalf("AwaitStream took %d past the streams that wait, %v", got, err)
		}
		b.ReleaseStream(32*kib, 0)
		large.want(t, true, nil)
		small.want(t, false, nil)
		b.ReleaseStream(32*kib, 0)
		small.want(t, true, nil)
	})
}

// TestAwaitStreamEndsWithItsContext: a wait ends with the cause of its
// context, reserves nothing, and lets the streams behind it take what fits
// them.
func TestAwaitStreamEndsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBudget(128*kib, nil)
		if err := b.ReserveStream(96*kib, 0); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		large := await(ctx, b, 64*kib)
		small := await(t.Context(), b, 32*kib)
		large.want(t, false, nil)
		small.want(t, false, nil)
		cancel(context.DeadlineExceeded)
		large.want(t, true, context.DeadlineExceeded)
		small.want(t, true, nil)
		if b.StreamUsed() != 128*kib || b.Waiting() != 0 {
			t.Fatalf("stream %d, waiting %d", b.StreamUsed(), b.Waiting())
		}
	})
}

// TestAwaitStreamUnderLoad: streams that grow and shrink at once never pass
// the budget, never lose bytes and all get their turn.
func TestAwaitStreamUnderLoad(t *testing.T) {
	g := &sumGauge{}
	b := NewBudget(256*kib, g)
	sizes := []int64{1, 32 * kib, 64*kib + 1, 128 * kib, 256 * kib}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for i := range 16 {
		wg.Go(func() {
			for k := range 200 {
				n := sizes[(i+k)%len(sizes)]
				got, err := b.AwaitStream(t.Context(), n, n, 0)
				if err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}
				if err := invariantErr(b); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
				b.ReleaseStream(got, 0)
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		t.Fatal(errors.Join(slices.Compact(errs)...))
	}
	if b.Used() != 0 || g.v.Load() != 0 || b.Waiting() != 0 {
		t.Fatalf("used %d, gauge %d, waiting %d after every release", b.Used(), g.v.Load(), b.Waiting())
	}
}
