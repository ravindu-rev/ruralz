// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/pierrec/lz4/v4"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// within is gets for an answer that the client has to be through with before ctx ends, and
// during which it has to stay within its room.
func (b *bare) within(ctx context.Context, parts ...slice) {
	b.t.Helper()
	const version = 18
	answer, over := answerOf(version, parts...), make(chan error, 1)
	wrong := ""
	look := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if m := b.room; wrong == "" && (m.coming < 0 || m.coming > m.part || m.extra < 0 || m.used() > m.all) {
			wrong = fmt.Sprintf("the batches have %d and %d bytes and the records %d of %d", m.coming, m.extra, m.held, m.all)
		}
	}
	go func() {
		over <- b.fetch(ctx, version, len(answer), pieces{r: bytes.NewReader(answer), look: look})
	}()
	select {
	case err := <-over:
		if err != nil || wrong != "" {
			b.t.Fatalf("the answer to the fetch ends with %v; %s", err, wrong)
		}
	case <-ctx.Done():
		b.t.Fatalf("the client is not through with the answer: %v", context.Cause(ctx))
	}
}

// oneOf returns the value of a record that takes size bytes in a batch and does not
// compress.
func oneOf(t testing.TB, size int) string {
	t.Helper()
	value := noiseOf(1, size)
	for n := size - 1; n >= 0; n-- {
		x := kmsg.Record{Value: value[:n]}
		x.Length = int32(len(x.AppendTo(nil)) - 1) //nolint:gosec // G115: a test has small ones.
		if len(x.AppendTo(nil)) == size {
			return string(value[:n])
		}
	}
	t.Fatalf("no record takes %d bytes", size)
	return ""
}

// empty is a part of gzip without content that has size bytes, and hollow a frame of zstd
// or LZ4 without any.
func empty(size int) []byte {
	const least = 10 + 2 + 2 + 8
	p := append([]byte{0x1F, 0x8B, 8, 4, 0, 0, 0, 0, 0, 0xFF}, byte(size-least), byte((size-least)>>8)) //nolint:gosec // G115: the two bytes of the length.
	return append(append(p, make([]byte, size-least)...), 3, 0, 0, 0, 0, 0, 0, 0, 0, 0)
}

func hollow(size int) []byte {
	p := binary.LittleEndian.AppendUint32([]byte{0x50, 0x2A, 0x4D, 0x18}, uint32(size-8)) //nolint:gosec // G115: a length.
	return append(p, make([]byte, size-8)...)
}

// quiet are the ways to compress p into size bytes so that the batch does not tell what it
// becomes, or tells another size. Where p does not come in fewer, it has as many as it
// takes.
func quiet(t testing.TB, p []byte, size int) []packed {
	t.Helper()
	gzip := squeeze(t, gzipped, p)
	for len(gzip) < size {
		gzip = append(gzip, empty(min(size-len(gzip), 32<<10))...)
	}
	fill := func(p []byte) []byte {
		if len(p) < size {
			p = append(p, hollow(size-len(p))...)
		}
		return p
	}
	half := len(p) / 2
	return []packed{
		{"gzip that says nothing at its end", gzipped, gzip},
		{"zstd of Kafka's own client", zstded, fill(stream(t, p))},
		{"zstd of which one frame does not say its size", zstded, fill(append(squeeze(t, zstded, p[:half]), stream(t, p[half:])...))},
	}
}

// ends checks what becomes of a batch with a record at offset 1 of partition 0, which has
// others before and behind it: the partition goes on with all of them, or stops at the
// batch for that reason until the batch is gone. Partition 1 goes on in the same answers,
// and in the end the room is as it was.
func (b *bare) ends(ctx context.Context, batch []byte, want messaging.Reason) {
	t := b.t
	t.Helper()
	before, behind := entry{values: []string{"before"}}.bytes(t), entry{first: 2, values: []string{"behind"}}.bytes(t)
	first := slice{topic: "orders", part: 0, data: slices.Concat(before, batch, behind)}
	other := slice{topic: "orders", part: 1, data: logOf(t, entry{values: []string{"a", "b"}})}
	l := b.lane(0)
	for range 6 { // Some need more than one fetch to know what they need.
		b.within(ctx, first, other)
		b.consistent("then", false)
		b.done()
	}
	got, all := b.of(0), []string{"0", "1", "2"}
	switch {
	case want == messaging.ReasonNone:
		if !slices.Equal(got, all) || l.trouble.why != nil {
			t.Errorf("Work got %q of the partition, want %q; it has the trouble %v and waits for %+v", got, all, l.trouble.why, l.want)
		}
	case l.trouble.why == nil || l.trouble.why.Reason != want || l.next != 1 || !slices.Equal(got, all[:1]):
		t.Errorf("Work got %q, and the partition stops at %d because of %v, want that it stops at 1 because of %v", got, l.next, l.trouble.why, want)
	default:
		first.data = behind
		b.clk.Advance(messaging.SignInAgain().Most)
		b.within(ctx, first, other)
		b.done()
		if got := b.of(0); !slices.Equal(got, []string{"0", "2"}) || l.trouble.why != nil {
			t.Errorf("Work got %q once the batch was gone, and the partition has the trouble %v", got, l.trouble.why)
		}
	}
	if got := b.of(1); !slices.Equal(got, all[:2]) {
		t.Errorf("Work got %q of the other partition, want all of its records", got)
	}
	b.balanced("in the end")
	if used := b.room.used(); used != 0 || b.room.free() != b.room.limit() {
		t.Errorf("%d bytes are taken in the end, and %d of %d are free", used, b.room.free(), b.room.limit())
	}
}

// TestBatchFillsTheRoom checks batches that do not tell how large they are and come in
// about as many bytes as ever fit. The room that is left for their records may be none at
// all: such a batch never fits, and the consumer says so in the end, whatever else it has to
// try before.
func TestBatchFillsTheRoom(t *testing.T) {
	const limit = takeRoom * 3 / 4
	fits, huge := messaging.ReasonNone, messaging.ReasonBatch
	// whole returns how many bytes take all of n.
	whole := func(n int64) int {
		i := 0
		for allocated(int64(i+1)) <= n {
			i++
		}
		return i
	}
	// least is the size of the smallest record, and some what it takes.
	least := len(oneOf(t, 7)) + 7
	some := allocated(int64(least))
	for _, tc := range []struct {
		name string
		// comes is how many bytes the batch has, and becomes what its record takes.
		comes, becomes int
		// beyond is how much more room there is than limit, which are whole pages.
		beyond int64
		want   messaging.Reason
	}{
		{"all of the room, for a large record", limit, 180 << 10, 0, huge},
		{"all of the room, for a small record", limit, 40, 0, huge},
		{"all of the room but for what nothing else can have", limit - page + 1, 40, 0, huge},
		{"all but the bytes that not even one takes", limit, 40, allocated(1) - 1, huge},
		{"all but the bytes that one takes", limit, 40, allocated(1), huge},
		{"all but a byte less than the smallest record takes", limit, least, some - 1, huge},
		{"all but what the smallest record takes", limit, least, some, fits},
		{"all but a page, for a large record", limit - page, 180 << 10, 0, huge},
		{"all but a page, for one that is a byte larger", limit - page, whole(page) + 1, 0, huge},
		{"all but a page, for one that takes the page", limit - page, whole(page), 0, fits},
		{"all but a page, for a small record", limit - page, 40, 0, fits},
		{"half of it, for one that is a byte larger than the other half", limit/2 + page, limit/2 - page + 1, 0, huge},
		{"half of it, for one that takes the other half", limit/2 + page, limit/2 - page, 0, fits},
	} {
		for i, how := range quiet(t, []byte("a value"), 0) {
			t.Run(tc.name+", "+how.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var as, is int
				batch := entry{first: 1, values: []string{oneOf(t, tc.becomes)}, codec: how.codec, pack: func(p []byte) []byte {
					short := quiet(t, p, tc.comes)[i].src
					as, is = len(short), len(p)
					return short
				}}.bytes(t)
				if is != tc.becomes || allocated(int64(as)) != allocated(int64(tc.comes)) {
					t.Fatalf("the batch has %d bytes, and %d unpacked, want %d and %d", as, is, tc.comes, tc.becomes)
				}
				// Three quarters of the room are for a batch, and what eight do not divide.
				most := limit + tc.beyond
				b := newBare(t, most/6*8+most%6, 2, "orders")
				if b.room.limit() != most {
					t.Fatalf("the largest batch has %d bytes, want %d", b.room.limit(), most)
				}
				b.ends(ctx, batch, tc.want)
			})
		}
	}
}

// TestBatchSaysThatItIsNothing checks batches with a record that tell a size of zero. Gzip
// tells its size but for the multiples of 4 GiB, and that of its last part alone. The
// others say what is not so.
func TestBatchSaysThatItIsNothing(t *testing.T) {
	zero := func(at, n int) func(p []byte) []byte {
		return func(p []byte) []byte {
			if at < 0 {
				at += len(p)
			}
			clear(p[at : at+n])
			return p
		}
	}
	plain := func(c codec) func(p []byte) []byte { return func(p []byte) []byte { return squeeze(t, c, p) } }
	then := func(f, g func(p []byte) []byte) func(p []byte) []byte {
		return func(p []byte) []byte { return g(f(p)) }
	}
	for _, tc := range []struct {
		name  string
		codec codec
		size  int
		pack  func(p []byte) []byte
		want  messaging.Reason
	}{
		{"gzip with an empty part behind the other", gzipped, 30 << 10, func(p []byte) []byte { return append(squeeze(t, gzipped, p), empty(22)...) }, messaging.ReasonNone},
		// The consumer does not get to the end of one of 4 GiB, as it does not of this one.
		{"gzip that is too large", gzipped, 1 << 20, func(p []byte) []byte { return zero(-4, 4)(squeeze(t, gzipped, make([]byte, 64*len(p)))) }, messaging.ReasonBatch},
		{"gzip that is not that large", gzipped, 100, then(plain(gzipped), zero(-4, 4)), messaging.ReasonDamaged},
		{"snappy", snappy, 100, then(plain(snappy), zero(0, 1)), messaging.ReasonDamaged},
		// The consumer counts itself what the blocks of LZ4 become.
		{"LZ4", lz4ed, 100, then(func(p []byte) []byte { return frame(t, p, lz4.SizeOption(uint64(len(p)))) }, zero(6, 8)), messaging.ReasonNone},
		// One block as it is, in a frame whose head has one byte for its size.
		{"zstd", zstded, 100, func(p []byte) []byte {
			return append([]byte{0x28, 0xB5, 0x2F, 0xFD, 0x20, 0, byte(len(p)<<3 | 1), byte(len(p) >> 5), 0}, p...) //nolint:gosec // G115: the bytes of the length.
		}, messaging.ReasonDamaged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			batch := entry{first: 1, values: []string{oneOf(t, tc.size)}, codec: tc.codec, pack: func(p []byte) []byte {
				short := tc.pack(p)
				if n, _, err := unpackedSize(tc.codec, short); n != 0 && tc.codec != lz4ed || err != nil {
					t.Errorf("the batch says that it has %d bytes, %v, want none", n, err)
				}
				return short
			}}.bytes(t)
			newBare(t, takeRoom, 2, "orders").ends(ctx, batch, tc.want)
		})
	}
}

// TestSizes checks that a batch gets more room with each try, whatever the numbers are from
// which the tries come: soon as much as it can take at most, which is the last one, and as
// much as ever fits before more than that.
func TestSizes(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		first, largest, most int64
		want                 []int64
	}{
		{"what it tells", 100, 1000, 100, []int64{100}},
		{"more than it tells", 100, 1000, 350, []int64{100, 200, 350}},
		{"what fits before more", 300, 1000, 5000, []int64{300, 600, 1000, 2000, 4000, 5000}},
		{"more than fits at once", 300, 200, 1000, []int64{300, 600, 1000}},
		{"nothing fits", 0, 0, 5, []int64{1, 2, 4, 5}},
		{"it becomes nothing", 0, 1000, 0, []int64{1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := slices.Collect(sizes(tc.first, tc.largest, tc.most)); !slices.Equal(got, tc.want) {
				t.Errorf("sizes(%d, %d, %d) = %v, want %v", tc.first, tc.largest, tc.most, got, tc.want)
			}
		})
	}
	numbers := []int64{math.MinInt64, math.MinInt64 + 1, -page, -1, 0, 1, 2, 3, 60, 61, page, 1 << 31, 1 << 62, math.MaxInt64 - 1, math.MaxInt64}
	for _, first := range numbers {
		for _, largest := range numbers {
			for _, most := range numbers {
				var got []int64
				for n := range sizes(first, largest, most) {
					if got = append(got, n); len(got) > 66 {
						break // Each bit may have one, and what fits.
					}
				}
				last := max(1, most)
				rises := slices.IsSortedFunc(got, func(a, b int64) int {
					if a < b {
						return -1
					}
					return 1
				})
				if len(got) > 66 || !rises || got[0] != min(max(1, first), last) || got[len(got)-1] != last {
					t.Fatalf("sizes(%d, %d, %d) = %v, want numbers that rise to %d", first, largest, most, got, last)
				}
				if got[0] < largest && largest < last && !slices.Contains(got, largest) {
					t.Fatalf("sizes(%d, %d, %d) = %v, want what fits among them", first, largest, most, got)
				}
			}
		}
	}
}

// TestSwells checks how large the consumer takes a batch for that does not tell its size:
// like the last one, and never for more than there can be.
func TestSwells(t *testing.T) {
	for _, tc := range []struct {
		swell         float64
		n, most, want int64
	}{
		{0, 10, 1000, 10 * guessSwell},
		{0, 1 << 62, 1000, 1000},
		{2.5, 10, 1000, 25},
		{100, 10, 1000, 1000},
		{0.5, 1, 1000, 0},
		{1e-300, 1 << 31, 1000, 0},
		{1e300, 1 << 31, 1000, 1000},
		{1e300, 1, math.MaxInt64, math.MaxInt64},
		{1<<53 - 1, 1024, 1000, 1000},
		{math.Inf(1), 1, 1000, 1000},
		{1, 1, 0, 0},
	} {
		if got := (&lane{swell: tc.swell}).swells(tc.n, tc.most); got != tc.want {
			t.Errorf("after one that became %g times as large, %d bytes become %d of at most %d, want %d", tc.swell, tc.n, got, tc.most, tc.want)
		}
	}
}

// TestLastBatchSwelledStrangely checks that no number for how much larger the last batch of
// a partition became keeps the consumer from the next one.
func TestLastBatchSwelledStrangely(t *testing.T) {
	// The batch with a small record comes in that many bytes. So one of the numbers makes it
	// the largest int64, less a few bytes.
	const comes = 1024
	for _, swell := range []float64{1e-300, 1e-9, 0.5, 1, 1e9, 1<<53 - 1, 1e18, 1e300} {
		for i, how := range quiet(t, []byte("a value"), 0) {
			for becomes, want := range map[int]messaging.Reason{40: messaging.ReasonNone, 70 << 10: messaging.ReasonNone, 180 << 10: messaging.ReasonBatch} {
				t.Run(fmt.Sprintf("%g, %d bytes of %s", swell, becomes, how.name), func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
					defer cancel()
					b := newBare(t, takeRoom, 2, "orders")
					b.lane(0).swell = swell
					b.ends(ctx, entry{first: 1, values: []string{oneOf(t, becomes)}, codec: how.codec, pack: func(p []byte) []byte {
						return quiet(t, p, comes)[i].src
					}}.bytes(t), want)
				})
			}
		}
	}
}
