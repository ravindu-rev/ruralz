// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// moment runs when somebody reads from it, and has nothing.
type moment func()

func (f moment) Read([]byte) (int, error) {
	f()
	return 0, io.EOF
}

// TestPartitionGoesWhileItsRecordsCome takes a partition from the Node at any moment while
// the answer with its records is on its way. Work gets no more of it then, its records
// leave the room, and the partition behind it in the same answer gets all of its own.
func TestPartitionGoesWhileItsRecordsCome(t *testing.T) {
	log := logOf(
		t,
		entry{first: 0, values: []string{"a", "b"}},
		entry{first: 2, values: []string{"rolled", "back"}, producer: 7, transactional: true},
		entry{first: 4, producer: 7, control: true, rollback: true},
		entry{first: 5, values: []string{"c", "d"}, codec: zstded},
		entry{first: 7, values: []string{"e"}},
	)
	back := []rolled{{producer: 7, first: 2}}
	const version = 18
	whole := answerOf(version, slice{topic: "orders", part: 0, rolled: back, data: log}, slice{topic: "orders", part: 1, rolled: back, data: log})
	for name, goes := range map[string]func(b *bare, l *lane){
		"to another Node": func(b *bare, l *lane) { b.dismiss(l, b.clk.Now()) },
		"at once, since the group has thrown the Node out": func(b *bare, l *lane) {
			b.halt(l)
			b.drop(l)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for n := range whole {
				when := fmt.Sprintf("after %d of %d bytes", n, len(whole))
				b := newBare(t, 64<<10, 2, "orders")
				l, before := b.lane(0), 0
				from := io.MultiReader(bytes.NewReader(whole[:n]), moment(func() {
					b.with(func() { goes(b, l) })
					before = len(b.of(0))
				}), bytes.NewReader(whole[n:]))
				if err := b.fetch(t.Context(), version, len(whole), from); err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				b.balanced(when)
				b.done()
				if got := len(b.of(0)); got != before || got > 1 {
					t.Fatalf("%s: Work got %d records of the partition, and had %d when it went", when, got, before)
				}
				if got, want := b.of(1), counting(8, 2, 3, 4); !slices.Equal(got, want) {
					t.Fatalf("%s: Work got %q of the other partition, want %q", when, got, want)
				}
				if l.trouble.why != nil || len(b.room.line) > 0 {
					t.Fatalf("%s: the partition has the trouble %v, and %d are in line", when, l.trouble.why, len(b.room.line))
				}
				if used := b.room.used(); used != 0 {
					t.Fatalf("%s: %d bytes are taken in the end", when, used)
				}
				b.quit()
			}
		})
	}
}

// TestDamagedWhenUnpacked writes other bytes into the compressed records of a batch and
// gives it the checksum that they have. The partition stops there with a state, and Work
// gets nothing of the batch, or what is in it still when that follows its format. The
// other partition goes on, and so does this one once the batch is gone.
func TestDamagedWhenUnpacked(t *testing.T) {
	other := slice{topic: "orders", part: 1, data: logOf(t, entry{values: []string{"1"}})}
	text := strings.Repeat("the same again, ", 20) + "and another end"
	for c := gzipped; c < codecs; c++ {
		t.Run(fmt.Sprint("codec ", c), func(t *testing.T) {
			good, stopped := entry{values: []string{text}, codec: c}, 0
			size := len(good.bytes(t))
			for at := headerBytes; at < size; at++ {
				for _, x := range []byte{0x00, 0x7F, 0xFF} {
					when := fmt.Sprintf("byte %d = %#x", at, x)
					bad := good
					bad.wrong = func(b []byte) { b[at] = x }
					b := newBare(t, 64<<10, 2, "orders")
					b.gets(slice{topic: "orders", part: 0, data: bad.bytes(t)}, other)
					l := b.lane(0)
					if got := b.of(1); !slices.Equal(got, []string{"0"}) {
						t.Fatalf("%s: Work got %q of the other partition", when, got)
					}
					b.balanced(when)
					if !l.stuck {
						b.quit()
						continue // It follows its format.
					}
					stopped++
					// One that says that it is larger than the room never fits.
					if why := l.trouble.why.Reason; why != messaging.ReasonDamaged && why != messaging.ReasonBatch {
						t.Fatalf("%s: the partition stops because of %v", when, l.trouble.why)
					}
					if got := b.of(0); len(got) > 0 {
						t.Fatalf("%s: Work got %q of a damaged batch", when, got)
					}
					if n := len(b.states); n == 0 || b.states[n-1].Connected {
						t.Fatalf("%s: the states are %+v, want that the source is not connected", when, b.states)
					}
					b.clk.Advance(messaging.SignInAgain().Most)
					b.gets(slice{topic: "orders", part: 0, data: logOf(t, entry{first: 1, values: []string{"behind it"}})})
					if got := b.of(0); !slices.Equal(got, []string{"1"}) || l.stuck {
						t.Fatalf("%s: Work got %q once the batch was gone, and the partition is stopped: %t", when, got, l.stuck)
					}
					b.quit()
				}
			}
			if stopped < size-headerBytes {
				t.Errorf("the partition stopped at %d of the batches", stopped)
			}
		})
	}
}

// TestDamagedBehindGoodOnes checks that Work gets no record of a batch whose records do not
// follow their format, those before the damage neither: nobody knows what they are.
func TestDamagedBehindGoodOnes(t *testing.T) {
	for name, log := range map[string][]byte{
		"a batch":                              entry{values: []string{"a", "b"}, wrong: func(b []byte) { b[60] = 3 }}.bytes(t),
		"compressed messages that go back":     wrap(t, 7, gzipped, 0, 0, old{offset: 5}, old{offset: 7}, old{offset: 6}),
		"a compressed message without a value": old{offset: 7, attributes: 1}.bytes(),
	} {
		t.Run(name, func(t *testing.T) {
			b := newBare(t, 64<<10, 2, "orders")
			b.gets(slice{topic: "orders", part: 0, data: log}, slice{topic: "orders", part: 1, data: logOf(t, entry{values: []string{"1"}})})
			if l := b.lane(0); !l.stuck || l.trouble.why.Reason != messaging.ReasonDamaged || l.next != 0 {
				t.Errorf("the partition stops at %d because of %v, want at 0 because of %v", l.next, l.trouble.why, messaging.ReasonDamaged)
			}
			if got := b.seen; !slices.Equal(got, []string{"orders/1/0"}) {
				t.Errorf("Work got %q, want the record of the other partition alone", got)
			}
			b.balanced("then")
		})
	}
}

// TestPartOfAMessageSet checks that messages from before Kafka 0.11, compressed in one
// that has more of them than the queue of their partition takes, all come to Work once
// and in their order.
func TestPartOfAMessageSet(t *testing.T) {
	const count = 75
	value := []byte(strings.Repeat("v", 2<<10))
	for _, magic := range []int8{0, 1} {
		t.Run(fmt.Sprint("version ", magic), func(t *testing.T) {
			var in []old
			for i := range int64(count) {
				in = append(in, old{offset: i, magic: magic, value: value})
			}
			b, s := newBare(t, takeRoom, 1, "orders"), store{}
			s[spot{topic: "orders"}] = []kept{{last: count - 1, data: wrap(t, count-1, gzipped, 0, 0, in...), records: count}}
			b.serves(s, nil)
			if l := b.lane(0); l.next == 0 || l.next == count {
				t.Fatalf("the consumer has read up to %d, want a part of the %d messages", l.next, count)
			}
			for range 2 * count {
				if len(b.works) > 0 {
					w := b.works[0]
					b.works = b.works[1:]
					b.finished(w.l, w.it, true)
				}
				b.serves(s, nil)
				b.consistent("on the way", false)
			}
			if got, want := b.of(0), counting(count); !slices.Equal(got, want) {
				t.Errorf("Work got %q, want %q", got, want)
			}
			b.balanced("in the end")
		})
	}
}

// besides returns a consumer with a partition beside others, each of which has a record of
// so many KiB at Work. It is the last one, and nothing of it has come yet.
func besides(t *testing.T, others ...int) (*bare, store, *lane) {
	t.Helper()
	b, s := newBare(t, takeRoom, int32(len(others)+1), "orders"), store{} //nolint:gosec // G115: a few.
	for i, size := range others {
		s.add(t, spot{topic: "orders", part: int32(i)}, uncompressed, valuesOf(size)...)
		for range 2 {
			b.serves(s, nil) // The first answer may have only a part of the batch.
		}
		if len(b.works) != i+1 {
			t.Fatalf("Work has %d records, want those of %d partitions", len(b.works), i+1)
		}
	}
	return b, s, b.lane(int32(len(others))) //nolint:gosec // G115: see above.
}

// TestTransactionsInLine checks that a partition gets in line where there is no room for
// the transactions that were rolled back, and goes on once there is.
func TestTransactionsInLine(t *testing.T) {
	b, _, l := besides(t, 187)
	back := make([]rolled, 2000)
	for i := range back {
		back[i] = rolled{producer: int64(i), first: 1000}
	}
	back[7] = rolled{producer: 7}
	answer := slice{topic: "orders", part: 1, rolled: back, data: logOf(
		t, entry{values: []string{"rolled back"}, producer: 7, transactional: true}, entry{first: 1, producer: 7, control: true, rollback: true}, entry{first: 2, values: []string{"a"}},
	)}
	b.gets(answer)
	if l.want == nil || l.want.here || l.want.alone || l.want.n < 2000*rolledBytes {
		t.Fatalf("the partition waits for %+v, want that it is in line for its transactions", l.want)
	}
	if got := b.of(1); len(got) > 0 {
		t.Errorf("Work got %q of it meanwhile", got)
	}
	b.consistent("in line", false)
	b.done() // That makes room.
	b.gets(answer)
	if got := b.of(1); !slices.Equal(got, []string{"2"}) || l.want != nil {
		t.Errorf("Work got %q, and the partition waits for %+v", got, l.want)
	}
	b.done()
	b.balanced("in the end")
}

// TestRoomOfABrokenFetch checks that the room which is kept for a partition is there for
// others once the fetch for it breaks, and that the partition keeps its place in line.
func TestRoomOfABrokenFetch(t *testing.T) {
	b, s, l := besides(t, 120, 21)
	s.add(t, l.spot, gzipped, valuesOf(22, 32)...)
	b.serves(s, nil)
	if l.want == nil || !l.want.here || b.room.granted != l.want.n {
		t.Fatalf("the partition waits for %+v, and %d bytes are kept, want that they are for its batch", l.want, b.room.granted)
	}
	since := l.want.since
	b.clk.Advance(time.Second)
	gone := false
	from := moment(func() {
		if !gone {
			gone = true
			b.with(func() { b.failed(b.fetchers[1], &messaging.Error{Kind: resilience.KindReset}, b.clk.Now()) })
		}
	})
	if err := b.fetch(t.Context(), 18, 1000, from); err == nil {
		t.Fatal("the client does not notice that the connection has ended")
	}
	b.consistent("without a broker", false)
	if l.want == nil || l.want.here || !l.want.since.Equal(since) || b.room.granted != 0 || !slices.Equal(b.room.line, []*lane{l}) {
		t.Errorf("the partition waits for %+v, want that it is in line since %v; %d bytes are kept", l.want, since, b.room.granted)
	}
	b.clk.Advance(time.Minute)
	b.with(func() {
		b.fetchers[1].trouble = trouble{}
		b.room.advance(b.clk.Now())
	})
	for range 4 {
		b.serves(s, nil)
		b.done()
	}
	if got, want := b.of(2), counting(2); !slices.Equal(got, want) {
		t.Errorf("Work got %q, want %q", got, want)
	}
	b.balanced("in the end")
}

// TestRecordInLine checks for what a partition waits whose next record has no room beside
// its batch: for the room of that record alone where the part for batches has room for the
// batch, and else for that of the batch too. It gets the record once there is so much.
func TestRecordInLine(t *testing.T) {
	for _, tc := range []struct {
		name   string
		others []int
		codec  codec
		values []string
		// alone says that the partition waits for its batch, here that there is room for
		// that already, and least for how many bytes it waits at least, which are not many
		// more.
		alone, here bool
		least       int64
	}{
		{"its batch has room in the part for batches", []int{120, 70}, uncompressed, valuesOf(25), false, false, 25 << 10},
		// Two such batches could wait for each other's part.
		{"its batch has some of both parts", []int{120, 21}, gzipped, valuesOf(22, 32), true, true, 54 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, s, l := besides(t, tc.others...)
			s.add(t, l.spot, tc.codec, tc.values...)
			b.serves(s, nil)
			if l.want == nil || l.want.here != tc.here || l.want.alone != tc.alone || l.want.n < tc.least || l.want.n > tc.least*5/4 {
				t.Fatalf("the partition waits for %+v, want %d bytes or a little more, for its batch: %t, and has them: %t", l.want, tc.least, tc.alone, tc.here)
			}
			b.consistent("in line", false)
			if !tc.here {
				for range 100 {
					if h := b.plan(); h != nil && h.asks[l.spot] != nil {
						t.Fatal("the consumer fetches for a partition that is in line")
					}
					b.clk.Advance(time.Second)
				}
				b.done()
			}
			b.serves(s, nil)
			if got := b.of(int(l.part)); !slices.Equal(got, []string{"0"}) {
				t.Errorf("Work got %q with the next fetch, want the record", got)
			}
			for range 2 * len(tc.values) {
				b.consistent("then", false)
				b.done()
				b.serves(s, nil)
			}
			if got, want := b.of(int(l.part)), counting(len(tc.values)); !slices.Equal(got, want) {
				t.Errorf("Work got %q, want %q", got, want)
			}
			b.balanced("in the end")
		})
	}
}
