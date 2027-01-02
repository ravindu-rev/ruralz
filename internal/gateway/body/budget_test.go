// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package body

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/telemetry/emit"
	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// Tests for the Node buffer budget (one per Node, carried across Hot
// Reloads, 32 KiB increments, 25% stream share gates cannot take,
// ErrBudget 503 RZ-RT-004, gauge ruralz_node_buffered_bytes), handover
// external usage and the memory of a copy.

// sumGauge is an emit.Gauge summing its adds across stripes.
type sumGauge struct{ v atomic.Int64 }

func (g *sumGauge) Add(_ emit.Stripe, d int64) { g.v.Add(d) }
func (g *sumGauge) Set(v int64)                { g.v.Store(v) }

const kib = 1 << 10

// invariantErr reports how the budget breaks its invariants, if it does:
// the reserved total must stay within the effective total, and gates never
// inside the stream share.
func invariantErr(b *Budget) error {
	g, s := unpack(b.used.Load())
	eff, share := unpack(b.lim.Load())
	switch {
	case g < 0 || s < 0:
		return fmt.Errorf("negative budget: gate %d, stream %d increments", g, s)
	case g+s > eff:
		return fmt.Errorf("used %d increments over the effective total %d", g+s, eff)
	case g+max(s, share) > eff:
		return fmt.Errorf("gates (%d) took the stream share (%d, streams %d, total %d)", g, share, s, eff)
	}
	return nil
}

func checkInvariants(t testing.TB, b *Budget) {
	t.Helper()
	if err := invariantErr(b); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetLimits(t *testing.T) {
	tests := []struct {
		name      string
		total     int64
		external  int64
		effective int64
		share     int64
	}{
		{"default 512 MiB, 128 MiB share", DefaultMaxBufferedBytes, 0, 512 << 20, 128 << 20},
		{"128 KiB", 128 * kib, 0, 128 * kib, 32 * kib},
		{"64 KiB: share rounds down to zero increments", 64 * kib, 0, 64 * kib, 0},
		{"not a multiple of 32 KiB rounds down", 100 * kib, 0, 96 * kib, 0},
		{"zero", 0, 0, 0, 0},
		{"negative is zero", -1, 0, 0, 0},
		{"handover external lowers the total, share kept", 128 * kib, 64 * kib, 64 * kib, 32 * kib},
		{"external above the total", 128 * kib, 1 << 30, 0, 32 * kib},
		{"negative external is zero", 128 * kib, -5, 128 * kib, 32 * kib},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBudget(tt.total, nil)
			b.SetExternal(tt.external)
			if b.Effective() != tt.effective || b.StreamShare() != tt.share {
				t.Fatalf("effective %d, share %d; want %d, %d", b.Effective(), b.StreamShare(), tt.effective, tt.share)
			}
			if got := StreamShareOf(tt.total); got != tt.share {
				t.Fatalf("StreamShareOf(%d) = %d, want the budget's %d", tt.total, got, tt.share)
			}
			if b.Total() != max(0, tt.total) {
				t.Fatalf("Total = %d", b.Total())
			}
		})
	}
	// A total beyond 2^32 increments is clamped, never wrapped.
	b := NewBudget(1<<62, nil)
	if b.Effective() != counterMask*Increment {
		t.Fatalf("huge total effective %d", b.Effective())
	}
}

// TestReservationIncrements: an Account reserves whole 32 KiB
// increments as its charge grows and returns those no longer needed; a
// charge past the int64 range or the budget is ErrBudget and charges
// nothing.
func TestReservationIncrements(t *testing.T) {
	g := &sumGauge{}
	b := NewBudget(1<<20, g)
	var a Account
	a.Bind(b, Gate, 0)
	steps := []struct {
		reserve, release int64
		err              error
		charged, held    int64
	}{
		{reserve: 1, charged: 1, held: 32 * kib},
		{reserve: 32*kib - 1, charged: 32 * kib, held: 32 * kib},
		{reserve: 1, charged: 32*kib + 1, held: 64 * kib},
		{reserve: 100 * kib, charged: 132*kib + 1, held: 160 * kib},
		{release: 100 * kib, charged: 32*kib + 1, held: 64 * kib},
		{release: 1, charged: 32 * kib, held: 32 * kib},
		{reserve: 0, charged: 32 * kib, held: 32 * kib},
		{reserve: -7, charged: 32 * kib, held: 32 * kib},
		{release: -3, charged: 32 * kib, held: 32 * kib},
		{release: 1 << 20, charged: 0, held: 0}, // more than charged clamps
		{reserve: 1, charged: 1, held: 32 * kib},
		// 1 + maxInt64 overflows: refused, never a negative charge.
		{reserve: maxInt64, err: ErrBudget, charged: 1, held: 32 * kib},
		{reserve: maxInt64 - 1, err: ErrBudget, charged: 1, held: 32 * kib},
		// Within range but past the 768 KiB of gate budget.
		{reserve: 1 << 20, err: ErrBudget, charged: 1, held: 32 * kib},
		{release: 1, charged: 0, held: 0},
		{reserve: maxInt64, err: ErrBudget, charged: 0, held: 0},
	}
	for i, st := range steps {
		if st.reserve != 0 {
			if err := a.Reserve(st.reserve); !errors.Is(err, st.err) || (st.err == nil && err != nil) {
				t.Fatalf("step %d: Reserve(%d) = %v, want %v", i, st.reserve, err, st.err)
			}
		}
		a.Release(st.release)
		if a.Charged() != st.charged || a.Reserved() != st.held || b.GateUsed() != st.held || g.v.Load() != st.held {
			t.Fatalf("step %d: charged %d, reserved %d, budget %d, gauge %d; want %d, %d", i, a.Charged(), a.Reserved(), b.GateUsed(), g.v.Load(), st.charged, st.held)
		}
		checkInvariants(t, b)
	}
}

// TestGatesNeverTakeStreamShare runs gate and stream reservations
// against a 128 KiB budget (32 KiB share): gates stop at 96 KiB, streams
// use the share and then free general budget.
func TestGatesNeverTakeStreamShare(t *testing.T) {
	type op struct {
		kind    Kind
		release bool
		n       int64
		ok      bool
	}
	tests := []struct {
		name string
		ops  []op
		gate int64
		strm int64
	}{
		{
			name: "gates stop before the share",
			ops:  []op{{Gate, false, 96 * kib, true}, {Gate, false, 1, false}},
			gate: 96 * kib,
		},
		{
			name: "one gate cannot reach into the share",
			ops:  []op{{Gate, false, 96*kib + 1, false}},
		},
		{
			name: "a stream takes the share while gates hold the rest",
			ops:  []op{{Gate, false, 96 * kib, true}, {Stream, false, 32 * kib, true}, {Stream, false, 1, false}},
			gate: 96 * kib, strm: 32 * kib,
		},
		{
			name: "streams use the share then free general budget",
			ops:  []op{{Stream, false, 32 * kib, true}, {Stream, false, 64 * kib, true}, {Gate, false, 32 * kib, true}, {Gate, false, 1, false}},
			gate: 32 * kib, strm: 96 * kib,
		},
		{
			name: "streams in the general budget squeeze gates",
			ops:  []op{{Stream, false, 128 * kib, true}, {Gate, false, 1, false}, {Stream, false, 1, false}},
			strm: 128 * kib,
		},
		{
			name: "released general budget returns to gates",
			ops:  []op{{Stream, false, 128 * kib, true}, {Stream, true, 64 * kib, true}, {Gate, false, 64 * kib, true}},
			gate: 64 * kib, strm: 64 * kib,
		},
		{
			name: "a stream larger than the budget",
			ops:  []op{{Stream, false, 128*kib + 1, false}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBudget(128*kib, nil)
			var gate Account
			gate.Bind(b, Gate, 0)
			for i, o := range tt.ops {
				var err error
				switch {
				case o.kind == Stream && o.release:
					b.ReleaseStream(o.n, 0)
				case o.kind == Stream:
					err = b.ReserveStream(o.n, 0)
				default:
					err = gate.Reserve(o.n)
				}
				if (err == nil) != o.ok {
					t.Fatalf("op %d: err %v, want ok %v", i, err, o.ok)
				}
				if err != nil && !errors.Is(err, ErrBudget) {
					t.Fatalf("op %d: %v is not ErrBudget", i, err)
				}
				checkInvariants(t, b)
			}
			if b.GateUsed() != tt.gate || b.StreamUsed() != tt.strm {
				t.Fatalf("gate %d, stream %d; want %d, %d", b.GateUsed(), b.StreamUsed(), tt.gate, tt.strm)
			}
			gate.ReleaseAll()
			b.ReleaseStream(b.StreamUsed(), 0)
			if b.Used() != 0 {
				t.Fatalf("Used = %d after releasing everything", b.Used())
			}
		})
	}
}

// TestSetTotalCarriesReservations: an activation lowering
// maxBufferedBytes keeps outstanding reservations; new ones fail until
// enough is released (a new value applies to new reservations).
func TestSetTotalCarriesReservations(t *testing.T) {
	b := NewBudget(256*kib, nil)
	var a, c Account
	a.Bind(b, Gate, 0)
	c.Bind(b, Gate, 0)
	if err := a.Reserve(192 * kib); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	b.SetTotal(128 * kib)
	if a.Reserved() != 192*kib || b.Used() != 192*kib {
		t.Fatalf("SetTotal changed an outstanding reservation: %d", b.Used())
	}
	if err := c.Reserve(1); !errors.Is(err, ErrBudget) {
		t.Fatalf("Reserve over the lowered total = %v, want ErrBudget", err)
	}
	if err := b.ReserveStream(1, 0); !errors.Is(err, ErrBudget) {
		t.Fatalf("stream over the lowered total = %v, want ErrBudget", err)
	}
	a.Release(128 * kib)
	if err := c.Reserve(1); err != nil {
		t.Fatalf("Reserve after release: %v", err)
	}
	b.SetTotal(1 << 20)
	if err := c.Reserve(512 * kib); err != nil {
		t.Fatalf("Reserve after raising: %v", err)
	}
	a.ReleaseAll()
	c.ReleaseAll()
	if b.Used() != 0 {
		t.Fatalf("Used = %d", b.Used())
	}
}

// stripeGauge is an emit.Gauge keeping one sum per stripe.
type stripeGauge struct{ v [8]atomic.Int64 }

func (g *stripeGauge) Add(s emit.Stripe, d int64) { g.v[s].Add(d) }
func (g *stripeGauge) Set(int64)                  {}

// TestGaugeStripes: every holder records ruralz_node_buffered_bytes on
// its own request stripe, so concurrent requests never share one gauge
// cache line Node-wide, and each stripe returns to zero.
func TestGaugeStripes(t *testing.T) {
	g := &stripeGauge{}
	b := NewBudget(4<<20, g)
	var a Account
	a.Bind(b, Gate, 1)
	if err := a.Reserve(kib); err != nil {
		t.Fatal(err)
	}
	gate, err := ReadGate(context.Background(), bytes.NewReader(pattern(40*kib)), -1, 1<<20, b, 2)
	if err != nil {
		t.Fatal(err)
	}
	tee := b.NewTee(1<<20, nil, 3)
	_, _ = tee.Write(pattern(kib))
	if err := b.ReserveStream(kib, 4); err != nil {
		t.Fatal(err)
	}
	var q Request
	if err := q.Prepare(context.Background(), bytes.NewReader(pattern(kib)), -1, true, 1<<20, b, 5); err != nil {
		t.Fatal(err)
	}
	if err := q.Replace(pattern(40 * kib)); err != nil {
		t.Fatal(err)
	}
	want := [8]int64{0, Increment, 2 * Increment, Increment, Increment, 2 * Increment, 0, 0}
	for s := range g.v {
		if got := g.v[s].Load(); got != want[s] {
			t.Fatalf("stripe %d: gauge %d, want %d", s, got, want[s])
		}
	}
	a.ReleaseAll()
	gate.Release()
	tee.Release()
	b.ReleaseStream(kib, 4)
	q.Reset()
	for s := range g.v {
		if got := g.v[s].Load(); got != 0 {
			t.Fatalf("stripe %d: gauge %d after every release", s, got)
		}
	}
}

// TestStreamZero: an empty stream reservation takes nothing.
func TestStreamZero(t *testing.T) {
	b := NewBudget(0, nil)
	if err := b.ReserveStream(0, 0); err != nil {
		t.Fatalf("ReserveStream(0, 0) = %v", err)
	}
	if err := b.ReserveStream(1, 0); !errors.Is(err, ErrBudget) {
		t.Fatalf("ReserveStream on an empty budget = %v", err)
	}
	b.ReleaseStream(0, 0)
	if b.Used() != 0 {
		t.Fatalf("Used = %d", b.Used())
	}
}

// TestBudgetSetExternal reduces the budget by the other process's
// buffered bytes during a handover.
func TestBudgetSetExternal(t *testing.T) {
	b := NewBudget(512*kib, nil)
	b.SetExternal(256 * kib)
	var a Account
	a.Bind(b, Gate, 0)
	// 256 KiB effective, 128 KiB share: gates get 128 KiB.
	if err := a.Reserve(128 * kib); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if err := a.Reserve(1); !errors.Is(err, ErrBudget) {
		t.Fatalf("Reserve = %v, want ErrBudget", err)
	}
	b.SetExternal(0)
	if err := a.Reserve(1); err != nil {
		t.Fatalf("Reserve after the holder exited: %v", err)
	}
	a.ReleaseAll()
}

// TestAccountUnbound: the zero Account refuses and releases nothing.
// TestBudgetHolds: what a budget has room for when it is empty depends on neither what is
// reserved now nor what the other process of a handover has.
func TestBudgetHolds(t *testing.T) {
	for _, tt := range []struct {
		total, most int64
	}{
		{0, 0},
		{Increment - 1, 0},
		{Increment, Increment},
		{4 * Increment, 3 * Increment},
		{9*Increment + 5, 7 * Increment},
		{512 << 20, 384 << 20},
	} {
		b := NewBudget(tt.total, nil)
		var a Account
		a.Bind(b, Gate, 0)
		if err := a.Reserve(tt.most); err != nil {
			t.Errorf("total %d: Reserve(%d) = %v", tt.total, tt.most, err)
		}
		for n, want := range map[int64]bool{-1: true, 0: true, tt.most: true, tt.most + 1: false, 1<<63 - 1: false} {
			if got := b.Holds(n); got != want {
				t.Errorf("total %d: Holds(%d) = %t beside %d reserved bytes, want %t", tt.total, n, got, a.Reserved(), want)
			}
			b.SetExternal(tt.total)
			if got := b.Holds(n); got != want {
				t.Errorf("total %d: Holds(%d) = %t during a handover, want %t", tt.total, n, got, want)
			}
			b.SetExternal(0)
		}
	}
}

func TestAccountUnbound(t *testing.T) {
	var a Account
	if err := a.Reserve(1); !errors.Is(err, ErrBudget) {
		t.Fatalf("unbound Reserve = %v", err)
	}
	a.Release(1)
	a.ReleaseAll()
	if err := a.Reserve(0); err != nil {
		t.Fatalf("Reserve(0) = %v", err)
	}
	// Bind returns what an Account holds before rebinding.
	b1, b2 := NewBudget(1<<20, nil), NewBudget(1<<20, nil)
	a.Bind(b1, Gate, 0)
	if err := a.Reserve(40 * kib); err != nil {
		t.Fatal(err)
	}
	a.Bind(b2, Stream, 0)
	if b1.Used() != 0 || a.Charged() != 0 {
		t.Fatalf("rebinding kept %d bytes on the old budget", b1.Used())
	}
	if err := a.Reserve(1); err != nil || b2.StreamUsed() != 32*kib {
		t.Fatalf("stream account: %v, %d", err, b2.StreamUsed())
	}
	a.ReleaseAll()
	if b2.Used() != 0 {
		t.Fatalf("Used = %d", b2.Used())
	}
}

// TestAccountMove: bytes that move from one account to another stay reserved all
// the time, each account with the increments of its own bytes; a move that needs an
// increment more than there is leaves both as they are.
func TestAccountMove(t *testing.T) {
	tests := []struct {
		name string
		// from and to are what the accounts have, and move is what moves.
		from, to, move int64
		// free is what the budget has left, in increments.
		free int64
		err  error
		// left and got are what the accounts then have, and peak the most
		// increments that were reserved.
		left, got, peak int64
	}{
		{name: "all of it", from: 100 * kib, move: 100 * kib, left: 0, got: 100 * kib, peak: 4},
		{name: "a part", from: 100 * kib, move: 36 * kib, free: 1, left: 64 * kib, got: 36 * kib, peak: 4},
		{name: "a part that splits an increment", from: 100 * kib, move: 40 * kib, free: 1, left: 60 * kib, got: 40 * kib, peak: 4},
		{name: "one byte", from: 32 * kib, move: 1, free: 1, left: 32*kib - 1, got: 1, peak: 2},
		{name: "one byte, no increment left", from: 32 * kib, move: 1, err: ErrBudget, left: 32 * kib, got: 0, peak: 1},
		{name: "beside what is there", from: 40 * kib, to: 30 * kib, move: 40 * kib, left: 0, got: 70 * kib, peak: 3},
		{name: "an increment falls free", from: 33 * kib, to: 1 * kib, move: 1 * kib, left: 32 * kib, got: 2 * kib, peak: 3},
		{name: "more than there is", from: 10 * kib, move: 1 << 30, left: 0, got: 10 * kib, peak: 1},
		{name: "nothing", from: 10 * kib, left: 10 * kib, peak: 1},
		{name: "less than nothing", from: 10 * kib, move: -1, left: 10 * kib, peak: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &allocs.Gauge[emit.Stripe]{}
			b := NewBudget(1<<20, g)
			var from, to, other Account
			from.Bind(b, Gate, 0)
			to.Bind(b, Gate, 0)
			if err := errors.Join(from.Reserve(tt.from), to.Reserve(tt.to)); err != nil {
				t.Fatal(err)
			}
			other.Bind(b, Gate, 0)
			taken := b.Effective() - b.StreamShare() - b.GateUsed() - tt.free*Increment
			if err := other.Reserve(taken); err != nil {
				t.Fatal(err)
			}
			if err := from.Move(tt.move, &to); !errors.Is(err, tt.err) || (tt.err == nil && err != nil) {
				t.Fatalf("Move = %v, want %v", err, tt.err)
			}
			if from.Charged() != tt.left || to.Charged() != tt.got {
				t.Errorf("the accounts have %d and %d bytes, want %d and %d", from.Charged(), to.Charged(), tt.left, tt.got)
			}
			if from.Reserved() != increments(tt.left)*Increment || to.Reserved() != increments(tt.got)*Increment {
				t.Errorf("reserved %d and %d for %d and %d bytes", from.Reserved(), to.Reserved(), tt.left, tt.got)
			}
			if got := (g.Peak - taken) / Increment; got != tt.peak {
				t.Errorf("%d increments reserved at most, want %d", got, tt.peak)
			}
			other.ReleaseAll()
			if used := from.Reserved() + to.Reserved(); b.GateUsed() != used {
				t.Errorf("the budget counts %d bytes, the accounts %d", b.GateUsed(), used)
			}
			from.ReleaseAll()
			to.ReleaseAll()
			if b.Used() != 0 {
				t.Errorf("Used = %d after every release", b.Used())
			}
		})
	}
}

// TestGrowthKeepsBothArrays: while a gate or a tee copies its bytes into a larger
// array, both are reserved; where the budget has no room for the old one, the body
// still passes when it fits.
func TestGrowthKeepsBothArrays(t *testing.T) {
	gate := func(b *Budget, size int) (reserved int64, release func(), err error) {
		g, err := ReadGate(t.Context(), bytes.NewReader(pattern(size)), int64(size), 64<<20, b, 0)
		if err != nil {
			return 0, nil, err
		}
		if !bytes.Equal(g.Bytes(), pattern(size)) {
			t.Error("the gate does not have the body")
		}
		return g.Reserved(), g.Release, nil
	}
	tee := func(b *Budget, size int) (reserved int64, release func(), err error) {
		c := b.NewTee(64<<20, nil, 0)
		for part := range slices.Chunk(pattern(size), 32*kib) {
			_, _ = c.Write(part)
		}
		c.Complete()
		if got, ok := c.Result(); !ok || !bytes.Equal(got, pattern(size)) {
			return 0, nil, ErrBudget
		}
		return c.Reserved(), c.Release, nil
	}
	tests := []struct {
		name string
		read func(b *Budget, size int) (reserved int64, release func(), err error)
		size int
		// room is what gates may reserve, and peak the most that is, in
		// increments; 0 is a body with no room.
		room, peak int64
	}{
		{name: "a gate of one array", read: gate, size: 32 * kib, room: 100, peak: 1},
		{name: "a gate of two arrays", read: gate, size: 64 * kib, room: 100, peak: 1 + 2},
		{name: "a gate of many", read: gate, size: 1 << 20, room: 100, peak: 16 + 32},
		{name: "a gate whose last array is as long as the body", read: gate, size: 20 * 32 * kib, room: 100, peak: 16 + 20},
		{name: "a gate with room for both, and no more", read: gate, size: 1 << 20, room: 48, peak: 48},
		{name: "a gate with room for the body alone", read: gate, size: 1 << 20, room: 32, peak: 32},
		{name: "a gate without room", read: gate, size: 1 << 20, room: 31},
		{name: "a tee of one array", read: tee, size: 32 * kib, room: 100, peak: 1},
		{name: "a tee of two arrays", read: tee, size: 64 * kib, room: 100, peak: 1 + 2},
		{name: "a tee of many", read: tee, size: 1 << 20, room: 100, peak: 16 + 32},
		{name: "a tee with room for the body alone", read: tee, size: 1 << 20, room: 32, peak: 32},
		{name: "a tee without room", read: tee, size: 1 << 20, room: 31},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := &allocs.Gauge[emit.Stripe]{}
			b := NewBudget(1<<30, g)
			var other Account
			other.Bind(b, Gate, 0)
			taken := b.Effective() - b.StreamShare() - tt.room*Increment
			if err := other.Reserve(taken); err != nil {
				t.Fatal(err)
			}
			reserved, release, err := tt.read(b, tt.size)
			if tt.peak == 0 {
				if !errors.Is(err, ErrBudget) || b.GateUsed() != taken {
					t.Fatalf("%v, with %d bytes left reserved, want ErrBudget and none", err, b.GateUsed()-taken)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := (g.Peak - taken) / Increment; got != tt.peak {
				t.Errorf("%d increments reserved at most, want %d", got, tt.peak)
			}
			if b.GateUsed()-taken != reserved || reserved != increments(int64(tt.size))*Increment {
				t.Errorf("%d bytes stay reserved, %d of them for the body, want %d", b.GateUsed()-taken, reserved, tt.size)
			}
			release()
			if b.GateUsed() != taken {
				t.Errorf("%d bytes left reserved", b.GateUsed()-taken)
			}
		})
	}
}

// TestBesideTakesTurns: with room in the budget, copies run at once and each has its
// old array reserved; without it, one runs at a time, so the Node holds one array more
// than it reserved at most, and each of them runs in the end.
func TestBesideTakesTurns(t *testing.T) {
	tests := []struct {
		name string
		kind Kind
		// room is how many copies the budget has room for.
		room int64
		// most is how many copies may run at once.
		most int64
	}{
		{"no room for a gate", Gate, 0, 1},
		{"no room for a stream", Stream, 0, 1},
		{"room for two gates", Gate, 2, 3},
		{"room for two streams", Stream, 2, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBudget(1<<20, nil)
			var other Account
			other.Bind(b, tt.kind, 0)
			free := b.Effective()
			if tt.kind == Gate {
				free -= b.StreamShare()
			}
			taken := free - 2*tt.room*Increment
			if err := other.Reserve(taken); err != nil {
				t.Fatal(err)
			}
			var running, most, done atomic.Int64
			var wg sync.WaitGroup
			for range 16 {
				wg.Go(func() {
					b.Beside(tt.kind, 2*Increment, 0, func() {
						n := running.Add(1)
						for old := most.Load(); n > old && !most.CompareAndSwap(old, n); {
							old = most.Load()
						}
						for range 100 {
							runtime.Gosched()
						}
						running.Add(-1)
						done.Add(1)
					})
				})
			}
			wg.Wait()
			if most.Load() > tt.most || done.Load() != 16 {
				t.Errorf("%d copies at once, want %d at most, and %d of 16 done", most.Load(), tt.most, done.Load())
			}
			if b.Used() != taken {
				t.Errorf("%d bytes left reserved", b.Used()-taken)
			}
		})
	}
}

// TestBesideEndsWithAPanic: a copy that panics leaves neither its bytes nor its turn
// behind.
func TestBesideEndsWithAPanic(t *testing.T) {
	for _, total := range []int64{1 << 20, 0} {
		b := NewBudget(total, nil)
		func() {
			defer func() {
				if recover() == nil {
					t.Error("the panic is gone")
				}
			}()
			b.Beside(Gate, Increment, 0, func() { panic("copy") })
		}()
		ran := false
		b.Beside(Gate, Increment, 0, func() { ran = true })
		if !ran || b.Used() != 0 {
			t.Errorf("total %d: the next copy ran: %v, with %d bytes left reserved", total, ran, b.Used())
		}
	}
}

// lcg is a small deterministic generator for the property test.
type lcg struct{ s int64 }

func (x *lcg) int64n(n int64) int64 {
	x.s = (x.s*1103515245 + 12345) & 0x7fffffff
	return x.s % n
}

func (x *lcg) intn(n int) int { return int(x.int64n(int64(n))) }

// TestBudgetConcurrentProperty reserves and releases random sizes of
// both kinds from many goroutines while an observer checks the invariants;
// the budget never goes negative or over its total and returns to zero.
func TestBudgetConcurrentProperty(t *testing.T) {
	g := &sumGauge{}
	b := NewBudget(2<<20, g)
	stop := make(chan struct{})
	var observer sync.WaitGroup
	observer.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				if err := invariantErr(b); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	var ok, refused atomic.Int64
	var wg sync.WaitGroup
	for w := range 32 {
		wg.Go(func() {
			r := &lcg{s: int64(w)*7919 + 47}
			var gate Account
			gate.Bind(b, Gate, 0)
			var streams []int64
			for range 2_000 {
				switch r.intn(4) {
				case 0:
					if gate.Reserve(r.int64n(96*kib)+1) == nil {
						ok.Add(1)
					} else {
						refused.Add(1)
					}
				case 1:
					gate.Release(r.int64n(96 * kib))
				case 2:
					n := r.int64n(64*kib) + 1
					if b.ReserveStream(n, 0) == nil {
						streams = append(streams, n)
						ok.Add(1)
					} else {
						refused.Add(1)
					}
				default:
					if len(streams) > 0 {
						b.ReleaseStream(streams[len(streams)-1], 0)
						streams = streams[:len(streams)-1]
					}
				}
			}
			gate.ReleaseAll()
			for _, n := range streams {
				b.ReleaseStream(n, 0)
			}
		})
	}
	wg.Wait()
	close(stop)
	observer.Wait()
	checkInvariants(t, b)
	if b.Used() != 0 || g.v.Load() != 0 {
		t.Fatalf("Used %d, gauge %d after every release; want 0", b.Used(), g.v.Load())
	}
	if ok.Load() == 0 || refused.Load() == 0 {
		t.Fatalf("the property run did not reach the ceiling: %d ok, %d refused", ok.Load(), refused.Load())
	}
}

// FuzzBudget replays a byte string as reserve and release operations on
// three accounts and a stream holder, checking the invariants after each
// and a return to zero at the end.
func FuzzBudget(f *testing.F) {
	f.Add([]byte{0, 10, 1, 5, 2, 200, 3, 7}, uint16(8))
	f.Add([]byte{2, 255, 2, 255, 0, 1, 4, 4}, uint16(4))
	f.Add([]byte{}, uint16(0))
	f.Fuzz(func(t *testing.T, ops []byte, totalInc uint16) {
		b := NewBudget(int64(totalInc)*Increment+int64(totalInc%7), nil)
		var accts [3]Account
		for i := range accts {
			accts[i].Bind(b, Kind(i%2), 0)
		}
		var streams []int64
		for i := 0; i+1 < len(ops); i += 2 {
			op, n := ops[i]%6, int64(ops[i+1])*kib
			switch op {
			case 0, 1, 2:
				_ = accts[op].Reserve(n)
			case 3:
				accts[int(n/kib)%3].Release(n)
			case 4:
				if b.ReserveStream(n, 0) == nil {
					streams = append(streams, n)
				}
			default:
				if len(streams) > 0 {
					b.ReleaseStream(streams[0], 0)
					streams = streams[1:]
				}
			}
			checkInvariants(t, b)
		}
		for i := range accts {
			accts[i].ReleaseAll()
		}
		for _, n := range streams {
			b.ReleaseStream(n, 0)
		}
		if b.Used() != 0 {
			t.Fatalf("Used = %d at the end", b.Used())
		}
	})
}
