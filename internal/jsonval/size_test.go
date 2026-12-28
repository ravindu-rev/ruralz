// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package jsonval

import (
	"math"
	"math/rand/v2"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/testkit/allocs"
)

// heapNoise is what the runtime may allocate beside a test that measures the
// heap in use: a timer, a list of timers.
const heapNoise = 512

// measureHeap makes the test one that measures the heap in use, on one processor
// and without the race detector.
func measureHeap(t *testing.T) {
	t.Helper()
	if raceEnabled {
		t.Skip("the race detector changes what small allocations take")
	}
	procs := runtime.GOMAXPROCS(1)
	t.Cleanup(func() { runtime.GOMAXPROCS(procs) })
}

// memberNames returns n names that differ.
func memberNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = "k" + strconv.Itoa(i)
	}
	return names
}

// TestAllocSize checks every size up to 140,000 bytes, which passes the largest
// size class, against what append makes of it: append takes the whole of the
// allocation that it gets.
func TestAllocSize(t *testing.T) {
	bytes, pointers := make([]byte, 140000), make([]*byte, 20000)
	for n := tinyBytes; n <= len(bytes); n++ {
		if past := n % pageBytes; n > 40000 && past > 1 && past < pageBytes-1 {
			continue // Every size of a page takes the whole of it.
		}
		if got, want := AllocSize(int64(n), false), int64(cap(append([]byte(nil), bytes[:n]...))); got != want {
			t.Fatalf("AllocSize(%d bytes) = %d, want %d", n, got, want)
		}
	}
	for n := 1; n <= len(pointers); n++ {
		size := int64(n) * 8
		want := int64(cap(append([]*byte(nil), pointers[:n]...))) * 8
		if size > plainBytes && size <= smallBytes {
			want += headerBytes
		}
		if got := AllocSize(size, true); got != want {
			t.Fatalf("AllocSize(%d bytes of pointers) = %d, want %d", size, got, want)
		}
	}
	for _, tc := range []struct {
		n        int64
		pointers bool
		want     int64
	}{
		{-1, false, 0},
		{0, true, 0},
		{1, false, tinyBytes},
		{15, false, tinyBytes},
		{1, true, 8},
		{math.MaxInt64 - 1, false, math.MaxInt64},
	} {
		if got := AllocSize(tc.n, tc.pointers); got != tc.want {
			t.Errorf("AllocSize(%d, %v) = %d, want %d", tc.n, tc.pointers, got, tc.want)
		}
	}
}

// TestStringSize checks what the bytes of a string take: nothing for one byte,
// up to 15 bytes twice their number up to a whole block of the allocator
// (TestTinyBlocks), and from there on what AllocSize says.
func TestStringSize(t *testing.T) {
	for _, tc := range []struct{ n, want int64 }{
		{0, 0},
		{1, 0},
		{2, 4},
		{5, 10},
		{8, 16},
		{9, 16},
		{15, 16},
		{16, 16},
		{17, 24},
		{24, 24},
		{25, 32},
		{33, 48},
		{256, 256},
		{257, 288},
		{32 << 10, 32 << 10},
		{32<<10 + 1, 40 << 10},
	} {
		if got := StringSize(tc.n); got != tc.want {
			t.Errorf("StringSize(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
	for n := int64(tinyBytes); n < 1000; n++ {
		if got, want := StringSize(n), AllocSize(n, false); got != want {
			t.Errorf("StringSize(%d) = %d, want %d", n, got, want)
		}
	}
}

// tinyBlocks replays how the allocator of Go 1.27 places allocations of these
// sizes without pointers, each shorter than a block: one is aligned to 8, 4
// or 2 bytes where its size is a multiple of them, and goes into the current
// block where it fits, else into a new one, which becomes the current one when
// it has more room left. It returns the bytes of them that each block holds, and
// which block is the current one.
func tinyBlocks(sizes []int) (blocks []int, current int) {
	current = -1
	offset := 0
	for _, size := range sizes {
		align := 1
		switch {
		case size%8 == 0:
			align = 8
		case size%4 == 0:
			align = 4
		case size%2 == 0:
			align = 2
		}
		at := (offset + align - 1) / align * align
		if current >= 0 && at+size <= tinyBytes {
			blocks[current] += size
			offset = at + size
			continue
		}
		blocks = append(blocks, size)
		if current < 0 || size < offset {
			current, offset = len(blocks)-1, size
		}
	}
	return blocks, current
}

// TestTinyBlocks checks that strings of less than 16 bytes never take more than
// StringSize says. Every block that the allocator leaves holds tinyFill bytes of
// them at least, after every sequence of up to five sizes and random longer ones,
// so that a string takes twice its bytes, or its own block, at most. The
// allocator itself then places strings of every such length, alone and in the
// sequences that waste most, as the replay does.
func TestTinyBlocks(t *testing.T) {
	least, at := tinyBytes, []int(nil)
	check := func(sizes []int) {
		blocks, current := tinyBlocks(sizes)
		for i, b := range blocks {
			if i != current && b < least {
				least, at = b, slices.Clone(sizes)
			}
		}
	}
	var sizes []int
	var all func(depth int)
	all = func(depth int) {
		if depth == 0 {
			return
		}
		for size := 2; size < tinyBytes; size++ {
			sizes = append(sizes, size)
			check(sizes)
			all(depth - 1)
			sizes = sizes[:len(sizes)-1]
		}
	}
	all(5)
	rng := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // G404: a fixed seed makes the test the same each time; nothing here is secret.
	for range 20000 {
		sizes = sizes[:0]
		for range 1 + rng.IntN(60) {
			sizes = append(sizes, 2+rng.IntN(tinyBytes-2))
		}
		check(sizes)
	}
	if least != tinyFill || !slices.Equal(at, []int{2, 4, 2, 7}) {
		t.Errorf("the fewest bytes in a block that was left: %d after %v, want %d after [2 4 2 7]", least, at, tinyFill)
	}
	// Allocations of one byte, which no string makes, would leave less in one.
	if blocks, current := tinyBlocks([]int{1, 4, 1, 8}); current != 1 || blocks[0] != 6 {
		t.Errorf("tinyBlocks(1, 4, 1, 8) = %v, current %d, want the first block left with 6 bytes", blocks, current)
	}
	measureHeap(t)
	sequences := [][]int{{2, 4, 2, 7}, {1, 4, 1, 8}, {9, 8}, {9, 2, 9}, {15, 2}, {10, 7}, {7, 10}, {3, 15}}
	for n := 1; n < tinyBytes; n++ {
		sequences = append(sequences, []int{n})
	}
	for _, seq := range sequences {
		got := placeStrings(seq)
		if whole := tinyBytes * int64(max(got.replayed-1, 0)); got.size < whole {
			t.Errorf("%v: StringSize adds up to %d, under the %d of the blocks but the current one", seq, got.size, whole)
		}
		if got.blocks < got.replayed-tinyApart || got.blocks > got.replayed+tinyApart {
			t.Errorf("%v: %d strings lie in %d blocks, the replay places them in %d", seq, tinyStrings, got.blocks, got.replayed)
		}
		if got.single > 1 {
			t.Errorf("%v: the strings of one byte lie at %d places, want one", seq, got.single)
		}
		if got.held > tinyBytes*int64(got.blocks)+heapNoise {
			t.Errorf("%v: %d strings hold %d bytes, their %d blocks %d", seq, tinyStrings, got.held, got.blocks, tinyBytes*got.blocks)
		}
	}
}

// tinyStrings is how many strings placeStrings builds, and tinyApart how many
// blocks the allocator may take more or less than the replay, which does not
// know the block that it starts with, nor what the runtime puts in between.
const tinyStrings, tinyApart = 60000, 8

// placement is what placeStrings measures: in how many blocks the strings lie,
// and in how many the replay places them, at how many places those of one byte
// lie, what all of them hold and what StringSize says.
type placement struct {
	blocks, replayed, single int
	held, size               int64
}

// placeStrings builds tinyStrings strings of the lengths of seq in turn. No
// collection runs while it does, as that would start a new block.
func placeStrings(seq []int) placement {
	var p placement
	src := []byte(strings.Repeat("s", tinyBytes))
	sizes, allocated := make([]int, tinyStrings), make([]int, 0, tinyStrings)
	for i := range sizes {
		sizes[i] = seq[i%len(seq)]
		p.size += StringSize(int64(sizes[i]))
		if sizes[i] > 1 {
			allocated = append(allocated, sizes[i])
		}
	}
	replayed, _ := tinyBlocks(allocated)
	p.replayed = len(replayed)
	keep := make([]string, tinyStrings)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	p.held = allocs.Held(func() any {
		for i := range keep {
			keep[i] = string(src[:sizes[i]])
		}
		return nil
	})
	blocks, single := map[uintptr]bool{}, map[uintptr]bool{}
	for _, s := range keep {
		if at := reflect.ValueOf(s).Pointer(); len(s) == 1 {
			single[at] = true
		} else {
			blocks[at/tinyBytes] = true
		}
	}
	p.blocks, p.single = len(blocks), len(single)
	return p
}

// counts returns the sizes of arrays and objects that a test measures: every one
// up to 40, and those around the places where the storage changes its size.
func counts(most int) []int {
	var out []int
	for n := range 41 {
		out = append(out, n)
	}
	for _, at := range []int{56, 64, 112, 128, 224, 256, 448, 512, 896, 1024, 1200, 1792, 2047, 3584, 7168, 14336, 57344} {
		for _, n := range []int{at - at/8, at - 1, at, at + 1, at + at/8, at + at/3} {
			if n > 40 && n <= most {
				out = append(out, n)
			}
		}
	}
	return out
}

// TestArraySize checks that an array holds what ArraySize says, to the byte.
func TestArraySize(t *testing.T) {
	measureHeap(t)
	for _, n := range counts(100000) {
		held := allocs.Held(func() any { return make([]any, n) })
		if got := ArraySize(int64(n)); got < held || got > held+heapNoise {
			t.Errorf("ArraySize(%d) = %d, the array holds %d", n, got, held)
		}
	}
	if got := ArraySize(math.MaxInt64 / 2); got < math.MaxInt64/2 {
		t.Errorf("ArraySize of an array that cannot be = %d", got)
	}
}

// TestMapSize checks that a map never holds more than MapSize says, whether it
// was made for its members or grew with them, and not much less: to the byte up
// to one table, and beyond that not less than half of it. A member takes 91.5
// bytes there at most.
func TestMapSize(t *testing.T) {
	measureHeap(t)
	names := memberNames(80000)
	for _, n := range counts(len(names)) {
		size := MapSize(int64(n))
		if n > mapTableFull && float64(size) > 91.6*float64(n) {
			t.Errorf("MapSize(%d) = %d, more than 91.5 for each member", n, size)
		}
		for _, room := range []int{0, n} {
			held := allocs.Held(func() any {
				m := make(map[string]any, room)
				for _, name := range names[:n] {
					m[name] = nil
				}
				return m
			})
			if held > size+heapNoise {
				t.Errorf("MapSize(%d) = %d, a map made for %d members holds %d", n, size, room, held)
			}
			if n <= mapTableFull && held < size-heapNoise || float64(held) < 0.5*float64(size)-heapNoise {
				t.Errorf("MapSize(%d) = %d, a map made for %d members holds only %d", n, size, room, held)
			}
		}
	}
	if got := MapSize(math.MaxInt64 / 2); got != math.MaxInt64 {
		t.Errorf("MapSize of a map that cannot be = %d", got)
	}
}

// TestMapSizeOf checks the same of maps with smaller entries, which other libraries
// make of decoded values: one of a hash and a pointer, and one of a hash and a value.
// While such a map gets its entries, it never takes more than MapSpare beside it, and
// nothing where it has one table.
func TestMapSizeOf(t *testing.T) {
	measureHeap(t)
	for _, n := range counts(80000) {
		hash := func(i int) int { return i * 0x9E3779B1 }
		for entry, build := range map[int64]func() any{
			16: func() any {
				m := make(map[int]*int, n)
				for i := range n {
					m[hash(i)] = nil
				}
				return m
			},
			24: func() any {
				m := make(map[uint64]any, n)
				for i := range n {
					m[uint64(hash(i))] = nil //nolint:gosec // G115: any key will do.
				}
				return m
			},
		} {
			size := MapSizeOf(int64(n), entry)
			var took uint64
			held := allocs.Held(func() (m any) {
				took = allocs.Bytes(func() { m = build() })
				return m
			})
			if held > size+heapNoise || n <= mapTableFull && held < size-heapNoise || float64(held) < 0.5*float64(size)-heapNoise {
				t.Errorf("MapSizeOf(%d, %d) = %d, the map holds %d", n, entry, size, held)
			}
			spare := MapSpare(int64(n), entry)
			if garbage := int64(took) - held; n <= mapTableFull && (garbage > heapNoise || spare != 0) {
				t.Errorf("a map of %d entries of %d bytes left %d bytes of garbage, MapSpare = %d", n, entry, garbage, spare)
			}
			if n > mapTableFull && spare != groupsSize(mapTable, entry) {
				t.Errorf("MapSpare(%d, %d) = %d, want the largest table", n, entry, spare)
			}
		}
	}
	if MapSizeOf(5, mapSlotBytes) != MapSize(5) || MapSizeOf(5000, mapSlotBytes) != MapSize(5000) || MapSizeOf(0, 16) != mapHeadBytes {
		t.Error("MapSizeOf and MapSize differ")
	}
}

// TestObjectSize checks the same of an Object with its index.
func TestObjectSize(t *testing.T) {
	measureHeap(t)
	names := memberNames(80000)
	for _, n := range counts(len(names)) {
		held := allocs.Held(func() any {
			o := &Object{members: make([]Member, n)}
			for i := range o.members {
				o.members[i].Name = names[i]
			}
			o.reindex()
			return o
		})
		if size := ObjectSize(int64(n)); held > size+heapNoise || n <= mapTableFull && held < size-heapNoise || float64(held) < 0.5*float64(size)-heapNoise {
			t.Errorf("ObjectSize(%d) = %d, the object holds %d", n, size, held)
		}
	}
}

// TestMapGrowth checks that MapGrowth foresees each time that a map allocates,
// and as much as it does: a map that grows member by member never takes more than
// was said when it last had no room left.
func TestMapGrowth(t *testing.T) {
	measureHeap(t)
	names := memberNames(20000)
	m := map[string]any{}
	room, size, moved := MapGrowth(0, mapSlotBytes)
	if size != MapSize(1) || moved != 0 {
		t.Fatalf("MapGrowth(0) = %d, %d, %d, want %d bytes in place of none", room, size, moved, MapSize(1))
	}
	// The first member brings the first group.
	m[names[0]] = nil
	for n := 1; n < len(names); n++ {
		had := size
		grows := n == room
		if grows {
			room, size, moved = MapGrowth(room, mapSlotBytes)
			if n < mapTableFull && moved != had || n >= mapTableFull && moved != 0 {
				t.Fatalf("MapGrowth(%d) says that %d of %d bytes are still there", n, moved, had)
			}
		}
		took := int64(allocs.Bytes(func() { m[names[n]] = nil })) //nolint:gosec // G115: a few kilobytes.
		switch {
		case n >= mapTableFull:
			// One of its tables is split, at any member.
			if most := size - MapSize(int64(n)) + groupsSize(mapTable, mapSlotBytes); took > most+heapNoise {
				t.Fatalf("member %d took %d bytes, more than the %d that were left", n+1, took, most)
			}
		case !grows && took > heapNoise:
			t.Fatalf("member %d took %d bytes, which MapGrowth does not foresee", n+1, took)
		case grows && (took > size || took < size/2):
			t.Fatalf("member %d took %d bytes; MapGrowth says %d in place of %d", n+1, took, size, had)
		}
	}
	runtime.KeepAlive(m)
}

// TestMapGrowthCoversEverySize checks that what MapGrowth says holds for every
// number of members until the next time, and that a map with more members never
// takes less.
func TestMapGrowthCoversEverySize(t *testing.T) {
	last := int64(0)
	room, size := mapGroup, MapSize(1)
	for n := 1; n < 300000; n++ {
		if n > room {
			more, grown, _ := MapGrowth(room, mapSlotBytes)
			if more <= room || grown < size-groupsSize(mapTable, mapSlotBytes) {
				t.Fatalf("MapGrowth(%d) = %d, %d after %d", room, more, grown, size)
			}
			room, size = more, grown
		}
		got := MapSize(int64(n))
		if got > size {
			t.Fatalf("MapSize(%d) = %d, MapGrowth said %d", n, got, size)
		}
		if got < last {
			t.Fatalf("MapSize(%d) = %d, less than the %d of one member less", n, got, last)
		}
		last = got
	}
}
