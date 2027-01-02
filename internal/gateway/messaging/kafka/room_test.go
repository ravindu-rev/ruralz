// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// store has the log of each partition of a test's broker, batch by batch.
type store map[spot][]kept

// kept is a batch in the log with its last offset, and how many records it has.
type kept struct {
	last    int64
	data    []byte
	records int
}

// end returns the offset behind the last batch.
func (s store) end(at spot) int64 {
	if all := s[at]; len(all) > 0 {
		return all[len(all)-1].last + 1
	}
	return 0
}

// add appends a batch with these values to the log of a partition.
func (s store) add(t testing.TB, at spot, c codec, values ...string) {
	e := entry{first: s.end(at), values: values, codec: c}
	s[at] = append(s[at], kept{last: e.first + int64(len(values)) - 1, data: e.bytes(t), records: len(values)})
}

// answer returns the answer of a broker to the fetch: each partition has as many
// bytes as the fetch asks for, and all together too, but the first batch of all is
// always whole.
func (s store) answer(version int16, h *haul) []byte {
	var parts []slice
	left, none := int(h.req.MaxBytes), true
	for _, t := range h.req.Topics {
		for _, p := range t.Partitions {
			at := spot{topic: t.Topic, part: p.Partition}
			var data []byte
			for _, b := range s[at] {
				if b.last < p.FetchOffset {
					continue
				}
				room := min(left, int(p.PartitionMaxBytes)) - len(data)
				if len(b.data) > room {
					if none && len(data) == 0 {
						data = b.data
					} else if room > 0 {
						data = append(slices.Clip(data), b.data[:room]...)
					}
					break
				}
				data = append(slices.Clip(data), b.data...)
			}
			none = none && len(data) == 0
			left = max(0, left-len(data))
			parts = append(parts, slice{topic: at.topic, part: at.part, data: data})
		}
	}
	return answerOf(version, parts...)
}

// serves has the consumer fetch what it needs now from s. look runs whenever it reads
// from the connection.
func (b *bare) serves(s store, look func()) {
	b.t.Helper()
	if h := b.plan(); h != nil {
		b.answers(s, h, look)
	}
}

// answers has the consumer read the answer to h from s.
func (b *bare) answers(s store, h *haul, look func()) {
	b.t.Helper()
	const version = 18
	answer := s.answer(version, h)
	in := newIncoming(version, &io.LimitedReader{R: pieces{r: bytes.NewReader(answer), look: look}, N: int64(len(answer))}, b.fetchers[1].buf)
	b.take(b.t.Context(), h, in)
	if in.err != nil && !h.enough {
		b.t.Fatalf("the answer to the fetch: %v", in.err)
	}
	b.hauled(b.fetchers[1], h, nil)
}

// pieces reads from r a few bytes at a time, and calls look each time.
type pieces struct {
	r    io.Reader
	look func()
}

func (p pieces) Read(to []byte) (int, error) {
	if p.look != nil {
		p.look()
	}
	return p.r.Read(to[:min(len(to), 700)])
}

// consistent checks that the room counts what there is, and never more than all, and that
// no record has much more of it than it needs. reading says that an answer is on its way.
func (b *bare) consistent(when string, reading bool) {
	b.t.Helper()
	m := b.room
	var held, over, granted int64
	for _, l := range m.lanes {
		want := l.queued
		all := slices.Clone(l.queue)
		if l.work != nil {
			want += l.work.cost
			all = append(all, l.work)
		}
		for _, it := range all {
			needs := it.raw.cost(l.topic) + allocated(int64(it.bytes()))
			if it.cost > 2*needs && needs <= m.part || it.cost > 7*needs {
				b.t.Fatalf("%s: a record of %s/%d takes %d bytes, and needs %d", when, l.topic, l.part, it.cost, needs)
			}
		}
		if l.held < want || l.held > want && !reading {
			b.t.Fatalf("%s: %s/%d holds %d bytes, and has %d", when, l.topic, l.part, l.held, want)
		}
		held += l.held
		over += m.beyond(l, l.held)
		granted += l.want.kept()
	}
	switch {
	case m.held != held || m.over != over || m.granted != granted:
		b.t.Fatalf("%s: the room has held, over, granted = %d, %d, %d, want %d, %d, %d", when, m.held, m.over, m.granted, held, over, granted)
	case !reading && (m.coming != 0 || m.extra != 0):
		b.t.Fatalf("%s: batches have %d and %d bytes, and there are none", when, m.coming, m.extra)
	case m.coming < 0 || m.coming > m.part || m.extra < 0 || m.granted < 0:
		b.t.Fatalf("%s: the room has coming, extra, granted = %d, %d, %d", when, m.coming, m.extra, m.granted)
	case m.used() > m.all || m.held+m.extra+m.granted > m.all-m.part:
		b.t.Fatalf("%s: %d bytes are taken of %d, and %d are kept", when, m.used(), m.all, m.granted)
	}
}

// TestRoom has partitions with batches of every size and kind, whose records Work has
// for any time, come and go, and checks at each step that the consumer stays within
// its room and that it counts what it has. In the end Work has got every record of
// every batch that fits, each partition in order, and no other one.
func TestRoom(t *testing.T) {
	const all = 256 << 10
	for seed := range uint64(60) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 7)) //nolint:gosec // G404: a seed has the same steps each time.
			n := int32(1 + r.IntN(12))          //nolint:gosec // G115: a few.
			b, s := newBare(t, all, n, "orders"), store{}
			random := noiseOf(seed, 400<<10)
			some := func() codec { return codec(r.IntN(int(codecs))) } //nolint:gosec // G115: there are five.
			// misfit are the partitions that end at a batch which never fits, and where.
			misfit := map[spot]int64{}
			for part := range n {
				at := spot{topic: "orders", part: part}
				for range 1 + r.IntN(12) {
					values := make([]string, 1+r.IntN(15))
					c := some()
					for i := range values {
						size := r.IntN(1500)
						switch r.IntN(20) {
						case 0:
							size = r.IntN(30 << 10)
						case 1:
							size = r.IntN(90 << 10)
						}
						from := r.IntN(len(random) - size)
						values[i] = string(random[from : from+size])
						if c != uncompressed && r.IntN(3) == 0 {
							values[i] = string(make([]byte, size))
						}
					}
					if sum := len(fmt.Sprint(values)); sum > 60<<10 {
						values = values[:1] // Else many batches never fit.
					}
					s.add(t, at, c, values...)
				}
				if r.IntN(8) == 0 {
					misfit[at] = s.end(at)
					s.add(t, at, some(), string(random[:300<<10]))
					s.add(t, at, uncompressed, "behind it")
				}
			}
			next := map[spot]int64{}
			hand := b.hand
			b.hand = func(l *lane, it *item) {
				if it.offset != next[l.spot] {
					t.Fatalf("Work got the record %d of partition %d, want %d", it.offset, l.part, next[l.spot])
				}
				hand(l, it)
			}
			look := func() { b.consistent("while it reads", true) }
			end := func(i int, done bool) {
				w := b.works[i]
				b.works = slices.Delete(b.works, i, i+1)
				if done {
					next[w.l.spot] = w.it.offset + 1
				}
				b.finished(w.l, w.it, done)
			}
			beat := func(d time.Duration) {
				b.clk.Advance(d)
				b.with(func() {
					b.room.advance(b.clk.Now())
					for _, l := range b.sorted() {
						if l.step == reading {
							l.kept = l.done
						}
					}
					b.partWith(b.clk.Now(), func(time.Time) {})
				})
			}
			join := func(part int32) {
				b.with(func() {
					at := spot{topic: "orders", part: part}
					if b.lanes[at] != nil {
						return
					}
					l := newLane(b.feeds["orders"], part)
					l.step = reading
					l.begin(next[at], -1)
					b.lanes[at] = l
					b.room.add(l)
					b.room.settle()
				})
			}
			for range 400 {
				switch x := r.IntN(20); {
				case x < 9:
					b.serves(s, look)
				case x < 14 && len(b.works) > 0:
					end(r.IntN(len(b.works)), true)
				case x < 16 && len(b.works) > 0:
					w := b.works[r.IntN(len(b.works))]
					b.pause(w.l, w.it, r.IntN(2) == 0)
				case x < 18:
					beat(time.Duration(r.IntN(8000)) * time.Millisecond)
				case x < 19 && n > 1:
					if l := b.lane(r.Int32N(n)); l != nil && !l.leaving {
						b.with(func() { b.dismiss(l, b.clk.Now()) })
						if i := slices.IndexFunc(b.works, func(w handed) bool { return w.l == l }); i >= 0 {
							end(i, r.IntN(2) == 0)
						}
						beat(0)
					}
				default:
					join(r.Int32N(n))
				}
				b.consistent("then", false)
			}
			for part := range n {
				join(part)
			}
			for round := 0; ; round++ {
				open := false
				for part := range n {
					at := spot{topic: "orders", part: part}
					want, ends := misfit[at]
					if !ends {
						want = s.end(at)
					}
					if next[at] > want {
						t.Fatalf("Work got the record %d of partition %d, which is in a batch that does not fit, or behind it", next[at]-1, part)
					}
					l := b.lanes[at]
					open = open || next[at] < want || ends && (l == nil || !l.stuck || l.trouble.why.Reason != messaging.ReasonBatch)
				}
				if !open {
					break
				}
				if round > 3000 {
					t.Fatalf("partitions wait for ever: %v of %v, and %v do not fit", next, s.ends(), misfit)
				}
				b.serves(s, look)
				for len(b.works) > 0 {
					end(0, true)
				}
				beat(100 * time.Millisecond)
				b.consistent("in the end", false)
			}
			if used := b.room.used(); used != 0 {
				t.Errorf("%d bytes are taken in the end", used)
			}
		})
	}
}

func (s store) ends() map[spot]int64 {
	all := map[spot]int64{}
	for at := range s {
		all[at] = s.end(at)
	}
	return all
}

// TestPlaceInLine checks the order in which partitions get the room that they wait for.
// The one that has waited longest is the first. One whose broker is away lets the others
// pass, and gives up the room that is kept for it, but not its place.
func TestPlaceInLine(t *testing.T) {
	b, s := newBare(t, takeRoom, 4, "orders"), store{}
	for part, size := range []int{180, 80, 80, 80} {
		s.add(t, spot{topic: "orders", part: int32(part)}, uncompressed, valuesOf(size)...)
		for range 2 {
			b.serves(s, nil)
		}
		b.clk.Advance(time.Second)
	}
	away := func(parts ...int32) {
		t.Helper()
		b.with(func() {
			for part := range int32(4) {
				b.feeds["orders"].places[part].stale = slices.Contains(parts, part)
			}
			b.room.advance(b.clk.Now())
		})
	}
	// is checks which partitions are in line, and for which there is room.
	is := func(when string, line, here []int32) {
		t.Helper()
		var gotLine, gotHere []int32
		for _, l := range b.room.line {
			gotLine = append(gotLine, l.part)
		}
		for _, l := range b.sorted() {
			if l.want != nil && l.want.here {
				gotHere = append(gotHere, l.part)
			}
		}
		if !slices.Equal(gotLine, line) || !slices.Equal(gotHere, here) {
			t.Errorf("%s: %v are in line and there is room for %v, want %v and %v", when, gotLine, gotHere, line, here)
		}
		b.consistent(when, false)
	}
	is("while Work has the large record", []int32{1, 2, 3}, nil)
	away(1)
	b.done()
	is("with the broker of the first one away", []int32{1}, []int32{2, 3})
	away(1, 3)
	is("with that of another one away before its fetch", []int32{1, 3}, []int32{2})
	away()
	is("with both back", []int32{3}, []int32{1, 2})
	away(1)
	is("with the first one away once more", []int32{1}, []int32{2, 3})
	away()
	for range 10 {
		b.serves(s, nil)
		b.done()
	}
	if got, want := b.seen, []string{"orders/0/0", "orders/2/0", "orders/1/0", "orders/3/0"}; !slices.Equal(got, want) {
		t.Errorf("Work got %q, want %q", got, want)
	}
	b.balanced("in the end")
}

// TestWaitsForMore checks that a partition keeps its place where the room that it has
// waited for does not do, since its batch becomes larger than anybody knew.
func TestWaitsForMore(t *testing.T) {
	b, s, l := besides(t, 100, 62)
	text := strings.Repeat("the same again, ", 150<<10/16)
	e := entry{values: []string{text}, pack: func(p []byte) []byte { return stream(t, p) }, codec: zstded}
	s[l.spot] = []kept{{data: e.bytes(t), records: 1}}
	b.serves(s, nil)
	if l.want == nil || l.want.here {
		t.Fatalf("the partition waits for %+v, want that it is in line", l.want)
	}
	first, since := l.want.n, l.want.since
	b.clk.Advance(time.Second)
	b.finished(b.works[0].l, b.works[0].it, true)
	b.works = b.works[1:]
	if !l.want.here {
		t.Fatalf("the partition waits for %+v, want that there is room for it", l.want)
	}
	b.serves(s, nil)
	if l.want == nil || l.want.here || l.want.n <= first || !l.want.since.Equal(since) {
		t.Fatalf("the partition waits for %+v, want more than %d bytes since %v", l.want, first, since)
	}
	b.consistent("in line again", false)
	b.done()
	b.serves(s, nil)
	if got := b.of(int(l.part)); !slices.Equal(got, []string{"0"}) {
		t.Errorf("Work got %q, want the record", got)
	}
	b.done()
	b.balanced("in the end")
}
