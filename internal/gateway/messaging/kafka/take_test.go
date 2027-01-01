// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// takeRoom is the room of these tests. Its common part has 192 KiB, the one for batches 32,
// and that for the queues of the partitions as much.
const takeRoom = 256 << 10

// valuesOf returns values of so many KiB.
func valuesOf(sizes ...int) []string {
	values := make([]string, len(sizes))
	for i, size := range sizes {
		values[i] = strings.Repeat("v", size<<10)
	}
	return values
}

// TestRecordTakesItsOwnRoom checks what a record has of the room while Work has it, which
// may be an hour: about its own size, and not that of the batch that it came in. Where
// there is no room for both of them, its batch makes room for it.
func TestRecordTakesItsOwnRoom(t *testing.T) {
	of := valuesOf
	for _, tc := range []struct {
		name string
		// batch has the values of partition 0. Work has a record of other KiB of
		// partition 1 before that, and keeps it.
		batch []string
		codec codec
		other int
		// fetches is how many of them the partition needs until Work has its first record,
		// and most how much that takes of the room then, in KiB.
		fetches, most int
	}{
		{name: "a small one in a small batch", batch: of(1, 20), fetches: 1, most: 3},
		{name: "a small one in a large batch", batch: of(1, 100), fetches: 1, most: 3},
		{name: "a small one in a batch without room for anything else", batch: of(1, 188), fetches: 1, most: 3},
		// The share of its partition has no room for this one either.
		{name: "one in a batch without room for both", batch: of(20, 168), fetches: 1, most: 26},
		{name: "one in such a batch, compressed", batch: of(20, 156), codec: zstded, fetches: 1, most: 26},
		{name: "one that is half of its batch", batch: of(95, 80), fetches: 1, most: 177},
		{name: "a large one beside its batch", batch: of(40, 60), fetches: 1, most: 42},
		// Its batch is read again once there is room for both.
		{name: "a large one that has to wait for that", batch: of(40, 60), other: 80, fetches: 2, most: 42},
		// Nothing else does than to keep all of it.
		{name: "a large one that never fits beside its batch", batch: of(50, 130), fetches: 1, most: 184},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, s := newBare(t, takeRoom, 2, "orders"), store{}
			first, other := spot{topic: "orders"}, spot{topic: "orders", part: 1}
			if tc.other > 0 {
				s.add(t, other, uncompressed, of(tc.other)...)
				b.serves(s, nil)
				if len(b.works) != 1 {
					t.Fatalf("Work has %d records, want the one of the other partition", len(b.works))
				}
			}
			s.add(t, first, tc.codec, tc.batch...)
			l, fetches := b.lanes[first], 0
			for l.work == nil {
				h := b.plan()
				if h == nil {
					t.Fatalf("the consumer fetches nothing after %d fetches of the partition", fetches)
				}
				if _, ok := h.asks[first]; ok {
					fetches++
				}
				b.answers(s, h, nil)
				if l.want != nil && !l.want.here {
					if tc.other == 0 || fetches != 1 {
						t.Fatalf("the partition is in line for %d bytes after %d fetches", l.want.n, fetches)
					}
					b.done() // That makes room.
				}
			}
			if fetches != tc.fetches {
				t.Errorf("Work has the record after %d fetches, want %d", fetches, tc.fetches)
			}
			if got := l.work.cost >> 10; got > int64(tc.most) {
				t.Errorf("the record takes %d KiB, want %d at most", got, tc.most)
			}
			if got, want := string(l.work.value), tc.batch[0]; got != want {
				t.Errorf("Work got %d bytes, want %d as they were sent", len(got), len(want))
			}
			b.consistent("with the record at Work", false)
			b.done()
			for range 5 {
				b.serves(s, nil)
				b.done()
			}
			if got, want := b.of(0), counting(len(tc.batch)); strings.Join(got, " ") != strings.Join(want, " ") {
				t.Errorf("Work got %q, want %q", got, want)
			}
			b.balanced("in the end")
		})
	}
}

// TestBatchWaitsForItsTurn checks that a batch waits while others have the part for
// batches, and so does a record that needs it for its copy. Once they are through it goes
// on, and where the client closes before that it leaves nothing behind.
func TestBatchWaitsForItsTurn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		batch []string
	}{
		{"a batch", valuesOf(20)},
		{"the copy of a record", valuesOf(20, 168)},
	} {
		for _, closes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, the client closes: %t", tc.name, closes), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					b, s := newBare(t, takeRoom, 2, "orders"), store{}
					s.add(t, spot{topic: "orders"}, uncompressed, tc.batch...)
					var others *turn
					b.with(func() { others = b.room.turn(b.room.part) })
					<-others.here

					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					const version = 18
					h := b.plan()
					answer := s.answer(version, h)
					in := newIncoming(version, &io.LimitedReader{R: bytes.NewReader(answer), N: int64(len(answer))}, b.fetchers[1].buf)
					through := make(chan struct{})
					go func() {
						defer close(through)
						b.take(ctx, h, in)
					}()
					synctest.Wait()
					if isClosed(through) || len(b.works) > 0 {
						t.Error("it does not wait")
					}
					if closes {
						cancel()
						<-through
					}
					b.with(func() { b.room.quit(others) })
					<-through
					b.hauled(b.fetchers[1], h, in.err)
					if got := len(b.works) == 1; got == closes || (in.err != nil) != closes {
						t.Errorf("Work has the record: %t, and the answer ends with %v", got, in.err)
					}
					b.balanced("then")
				})
			})
		}
	}
}

// TestRecordOfManyHeaders checks a record whose headers take more than all of its batch:
// each of them has a text and a place of its own in the message. It stops its partition
// where it never fits.
func TestRecordOfManyHeaders(t *testing.T) {
	for _, tc := range []struct {
		name  string
		all   int64
		count int
		fits  bool
	}{
		{"many", takeRoom, 2000, true},
		{"more than Work gets", takeRoom, 10_000, true},
		{"too many", takeRoom / 2, 10_000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, s := newBare(t, tc.all, 1, "orders"), store{}
			at := spot{topic: "orders"}
			e := entry{records: []kmsg.Record{{Headers: make([]kmsg.Header, tc.count)}}}
			s[at] = append(s[at], kept{data: e.bytes(t), records: 1})
			for range 5 {
				b.serves(s, nil)
			}
			l := b.lanes[at]
			if got := len(b.works) == 1; got != tc.fits {
				t.Errorf("Work has the record: %t, want %t", got, tc.fits)
			}
			if tc.fits && len(b.works) == 1 {
				if got, want := len(b.works[0].it.message(l.topic, l.part).Headers), min(tc.count, ingress.MaxHeaders); got != want {
					t.Errorf("the record has %d headers, want %d", got, want)
				}
			}
			if !tc.fits && (l.trouble.why == nil || l.trouble.why.Reason != messaging.ReasonBatch) {
				t.Errorf("the partition stops because of %v, want %v", l.trouble.why, messaging.ReasonBatch)
			}
			b.consistent("then", false)
			b.done()
			b.balanced("in the end")
		})
	}
}

// TestManySmallestHeaders checks a batch that is small as it comes, and whose records
// consist of the smallest headers that there are: each of them takes sixteen times its
// bytes in a message. The consumer stays within its room, Work gets every record, and then
// the room is free again.
func TestManySmallestHeaders(t *testing.T) {
	const all, records, each = 2 << 20, 40, 10_000
	for _, c := range []codec{uncompressed, gzipped, snappy, lz4ed, zstded} {
		t.Run(fmt.Sprint("codec ", c), func(t *testing.T) {
			b, s := newBare(t, all, 2, "orders"), store{}
			e := entry{codec: c}
			for i := range records {
				e.records = append(e.records, kmsg.Record{OffsetDelta: int32(i), Headers: make([]kmsg.Header, each)})
			}
			data := e.bytes(t)
			if most := 2 * records * each; c == uncompressed && len(data) < most || c != uncompressed && len(data) > most/10 {
				t.Fatalf("the batch has %d bytes", len(data))
			}
			for part := range int32(2) {
				s[spot{topic: "orders", part: part}] = []kept{{last: records - 1, data: data, records: records}}
			}
			look := func() { b.consistent("on the way", true) }
			for range 100 * records {
				b.serves(s, look)
				b.consistent("then", false)
				if len(b.works) > 0 {
					w := b.works[0]
					if got := len(w.it.message(w.l.topic, w.l.part).Headers); got != ingress.MaxHeaders {
						t.Fatalf("the record has %d headers, want %d", got, ingress.MaxHeaders)
					}
					b.works = b.works[1:]
					b.finished(w.l, w.it, true)
				}
				b.clk.Advance(100 * time.Millisecond)
			}
			for part := range 2 {
				if got, want := b.of(part), counting(records); !slices.Equal(got, want) {
					t.Errorf("Work got the offsets %v of partition %d, want %v", got, part, want)
				}
			}
			b.balanced("in the end")
			if got := b.room.used(); got != 0 {
				t.Errorf("%d bytes of the room stay taken", got)
			}
		})
	}
}
