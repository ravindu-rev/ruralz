// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// TestBatchBomb checks batches that become 100 MiB, in each codec and as the producer
// sent them, and begin with a small record. Each stops its partition at that record, and
// the state says why. The consumer never takes more memory than it has room, the partition
// behind it in the same answer goes on, and so does this one once the batch is gone.
func TestBatchBomb(t *testing.T) {
	const size, room = 100 << 20, 1 << 20
	values := []string{"small", string(make([]byte, size))}
	for c := range codecs {
		t.Run(fmt.Sprint("codec ", c), func(t *testing.T) {
			bomb := entry{values: values, codec: c}.bytes(t)
			t.Logf("the batch comes in %d KiB", len(bomb)>>10)
			b := newBare(t, room, 2, "orders")
			const version = 18
			answer := answerOf(
				version,
				slice{topic: "orders", part: 0, data: bomb},
				slice{topic: "orders", part: 1, data: logOf(t, entry{values: []string{"a", "b"}})},
			)
			var err error
			// The bytes that the codecs keep come on top.
			if got := spends(func() { err = b.fetch(t.Context(), version, len(answer), bytes.NewReader(answer)) }); got > room+(2<<20) {
				t.Errorf("the consumer takes %d bytes for a batch that does not fit in %d", got, room)
			}
			if err != nil {
				t.Fatalf("the answer ends with %v", err)
			}
			l := b.lane(0)
			if !l.stuck || l.trouble.why.Reason != messaging.ReasonBatch {
				t.Errorf("the partition stops because of %v, want %v", l.trouble.why, messaging.ReasonBatch)
			}
			if n := len(b.states); n == 0 || b.states[n-1].Connected || b.states[n-1].Err.Reason != messaging.ReasonBatch {
				t.Errorf("the states are %+v, want that the source is not connected because of the batch", b.states)
			}
			b.balanced("with the batch")
			// Where the client has ended the connection at the batch, the next fetch is
			// for the other partition alone.
			b.done()
			for range 3 {
				b.gets(slice{topic: "orders", part: 1, data: logOf(t, entry{values: []string{"a", "b"}})})
				b.done()
			}
			if got := b.of(1); !slices.Equal(got, []string{"0", "1"}) {
				t.Errorf("Work got %q of the other partition, want its two records", got)
			}
			if got := b.of(0); len(got) > 0 {
				t.Errorf("Work got %q of the batch that does not fit", got)
			}
			b.clk.Advance(messaging.SignInAgain().Most)
			b.gets(slice{topic: "orders", part: 0, data: logOf(t, entry{first: 7, values: []string{"behind"}})})
			if got := b.of(0); !slices.Equal(got, []string{"7"}) || l.stuck {
				t.Errorf("Work got %q once the batch was gone, and the partition is stopped: %t", got, l.stuck)
			}
			if n := len(b.states); !b.states[n-1].Connected {
				t.Errorf("the state is %+v once the batch was gone", b.states[n-1])
			}
		})
	}
}

// TestBatchDoesNotFit checks the same with brokers, which send such a batch again and
// again: the partition stops before it and the others go on. Once the batch is gone from
// the log, the partition goes on behind it with a warning.
func TestBatchDoesNotFit(t *testing.T) {
	const size = 4 << 20
	for name, codec := range map[string]kgo.CompressionCodec{
		"uncompressed": kgo.NoCompression(), "gzip": kgo.GzipCompression(), "snappy": kgo.SnappyCompression(), "LZ4": kgo.Lz4Compression(), "zstd": kgo.ZstdCompression(),
	} {
		t.Run(name, func(t *testing.T) {
			opts := append(topics(2, "orders"), kfake.BrokerConfigs(map[string]string{"message.max.bytes": strconv.Itoa(2 * size)}))
			bubble(t, 2, opts, func(t *testing.T, r *rig) {
				r.lead(0, 1)
				n := r.join()
				n.connected()
				cl := r.writer(kgo.ProducerBatchCompression(codec), kgo.ProducerBatchMaxBytes(2*size), kgo.ProducerLinger(time.Second))
				r.put("orders", 0, "0")
				large := []*kgo.Record{{Topic: "orders", Value: []byte("small")}, {Topic: "orders", Value: make([]byte, size)}}
				if err := cl.ProduceSync(t.Context(), large...).FirstErr(); err != nil {
					t.Fatal(err)
				}
				r.put("orders", 0, "3")
				n.down(resilience.KindRefused, messaging.ReasonBatch)
				fetches := r.counts(kmsg.Fetch)
				const minutes = 30
				for i := range minutes {
					r.put("orders", 1, strconv.Itoa(i))
					time.Sleep(time.Minute)
				}
				if got := texts(n.of("orders", 1)); !slices.Equal(got, counting(minutes)) {
					t.Errorf("Work got %q of the other partition, want all of its records", got)
				}
				if got := texts(n.of("orders", 0)); !slices.Equal(got, []string{"0"}) {
					t.Errorf("Work got %q of the partition, want the record before the batch alone", got)
				}
				if got := r.committed(0); got != 1 {
					t.Errorf("the group is at %d, want the batch", got)
				}
				// Broker 1 has two fetches a second, and the one with the batch about one in
				// a minute.
				if got, most := fetches(), (2*60+4)*minutes; got > most {
					t.Errorf("the brokers got %d fetches, want %d at most", got, most)
				}
				if got := n.state(); got.Connected || len(n.told()) != 2 {
					t.Errorf("the states are %+v, want that it was connected, and then the batch alone", n.told())
				}
				if err := r.cluster.DeleteRecords("orders", 0, 3); err != nil {
					t.Fatal(err)
				}
				n.connected()
				r.through("orders")
				if got := texts(n.of("orders", 0)); !slices.Equal(got, []string{"0", "3"}) {
					t.Errorf("Work got %q of the partition, want what is behind the batch", got)
				}
				if all := warnings(n); len(all) != 1 || all[0].attrs["offset"] != "1" || all[0].attrs["next_offset"] != "3" {
					t.Errorf("the log says %+v", all)
				}
			})
		})
	}
}

// TestLargestBatch checks that Work gets the record of a batch which fits as it came and
// unpacked, up to the last page, whatever the batch tells of its size, and that one which
// does not fit stops its partition.
func TestLargestBatch(t *testing.T) {
	const limit = takeRoom * 3 / 4
	for i, how := range packs(t, []byte("a value")) {
		t.Run(how.name, func(t *testing.T) {
			fit := 0
			sizes := []int{100 << 10, 130 << 10, 170 << 10, 200 << 10}
			for size := 181 << 10; size < 194<<10; size += 2 << 10 {
				sizes = append(sizes, size)
			}
			for _, size := range sizes {
				var as, is int
				e := entry{values: []string{strings.Repeat("the same again, ", size/16)}, codec: how.codec, pack: func(p []byte) []byte {
					short := packs(t, p)[i].src
					as, is = len(short), len(p)
					return short
				}}
				b := newBare(t, takeRoom, 1, "orders")
				data := e.bytes(t)
				for range 3 { // Some need more than one fetch to know what they need.
					b.gets(slice{topic: "orders", data: data})
				}
				want := allocated(int64(as))+allocated(int64(is)) <= limit
				if want {
					fit++
				}
				l := b.lane(0)
				if got := len(b.works) == 1; got != want {
					t.Errorf("%d bytes that come in %d: Work has the record: %t, want %t; the partition has %v and waits for %+v", is, as, got, want, l.trouble.why, l.want)
				}
				if !want && (l.trouble.why == nil || l.trouble.why.Reason != messaging.ReasonBatch) {
					t.Errorf("%d bytes that come in %d: the partition stops because of %v, want %v", is, as, l.trouble.why, messaging.ReasonBatch)
				}
				b.consistent("then", false)
				b.done()
				b.balanced("in the end")
				b.quit()
			}
			if fit < 3 || fit == len(sizes) {
				t.Errorf("%d of %d batches fit", fit, len(sizes))
			}
		})
	}
}

// TestNumbersTakeNothing writes numbers of every kind over each place of an answer, and
// checks that none of them makes the consumer take more than the answer and its room hold:
// it never allocates anything because a broker says that there is much to come.
func TestNumbersTakeNothing(t *testing.T) {
	const (
		room = 64 << 10
		// size is what the broker says of the whole answer.
		size = 1<<31 - 1
	)
	log := logOf(
		t,
		entry{values: []string{"a", "b"}, producer: 7, transactional: true},
		entry{first: 2, producer: 7, control: true},
		entry{first: 3, values: []string{"c", strings.Repeat("d", 300)}, codec: gzipped},
		entry{first: 5, values: []string{"c", strings.Repeat("d", 300)}, codec: snappy},
		entry{first: 7, values: []string{"c", strings.Repeat("d", 300)}, codec: lz4ed},
		entry{first: 9, values: []string{"c", strings.Repeat("d", 300)}, codec: zstded},
	)
	rolled := []rolled{{producer: 9, first: 90}}
	// The largest one of four bytes, -1, and the largest one with seven bits in each byte.
	numbers := [][]byte{{0x7F, 0xFF, 0xFF, 0xFF}, {0xFF, 0xFF, 0xFF, 0xFF}, {0xFF, 0xFF, 0xFF, 0xFF, 0x07}}
	for _, version := range []int16{4, 11, 12, 18} {
		t.Run(fmt.Sprint("version ", version), func(t *testing.T) {
			whole := answerOf(version, slice{topic: "orders", part: 0, rolled: rolled, data: log}, slice{topic: "orders", part: 1, rolled: rolled, data: log})
			for _, number := range numbers {
				for at := range len(whole) - len(number) {
					bad := slices.Clone(whole)
					copy(bad[at:], number)
					b := newBare(t, room, 2, "orders")
					got := spends(func() { _ = b.fetch(t.Context(), version, size, bytes.NewReader(bad)) })
					if got > room+(2<<20) {
						t.Fatalf("%x at %d of %d bytes: the consumer takes %d bytes", number, at, len(bad), got)
					}
					b.balanced(fmt.Sprintf("%x at %d", number, at))
					b.quit()
				}
			}
		})
	}
}

// TestChecksumFails checks that a record whose bytes have changed on their way or in the
// log of the broker never reaches Work: its partition stops, the state says so, and the
// others go on. Once the broker sends the bytes as they were the partition goes on.
func TestChecksumFails(t *testing.T) {
	good := entry{values: []string{"a", "b"}}
	whole := good.bytes(t)
	other := slice{topic: "orders", part: 1, data: logOf(t, entry{values: []string{"1"}})}
	for at := headerBytes; at < len(whole); at++ {
		torn := good
		torn.torn = func(b []byte) { b[at]++ }
		b := newBare(t, 64<<10, 2, "orders")
		b.gets(slice{topic: "orders", part: 0, data: torn.bytes(t)}, other)
		l := b.lane(0)
		if !l.stuck || l.trouble.why.Reason != messaging.ReasonDamaged {
			t.Errorf("byte %d: the partition stops because of %v, want %v", at, l.trouble.why, messaging.ReasonDamaged)
		}
		if n := len(b.states); n == 0 || b.states[n-1].Connected {
			t.Errorf("byte %d: the states are %+v, want that the source is not connected", at, b.states)
		}
		if got := b.seen; !slices.Equal(got, []string{"orders/1/0"}) {
			t.Errorf("byte %d: Work got %q, want the record of the other partition alone", at, got)
		}
		b.clk.Advance(messaging.SignInAgain().Most)
		b.gets(slice{topic: "orders", part: 0, data: whole})
		b.done()
		if got := b.of(0); !slices.Equal(got, []string{"0", "1"}) {
			t.Errorf("byte %d: Work got %q once the batch was whole again", at, got)
		}
		if n := len(b.states); !b.states[n-1].Connected {
			t.Errorf("byte %d: the state is %+v once the batch was whole again", at, b.states[n-1])
		}
		b.balanced("in the end")
	}
	// A number in the head that the checksum does not cover has to follow the format.
	for name, wrong := range map[string]func(b []byte){
		"an offset below zero":      func(b []byte) { b[0] = 0xFF },
		"a size below zero":         func(b []byte) { b[8] = 0xFF },
		"a size that is too small":  func(b []byte) { binary.BigEndian.PutUint32(b[8:], 20) },
		"a format that there is no": func(b []byte) { b[magicAt] = 3 },
	} {
		t.Run(name, func(t *testing.T) {
			torn := good
			torn.torn = wrong
			b := newBare(t, 64<<10, 2, "orders")
			b.gets(slice{topic: "orders", part: 0, data: torn.bytes(t)}, other)
			if l := b.lane(0); !l.stuck || l.trouble.why.Reason != messaging.ReasonDamaged {
				t.Errorf("the partition stops because of %v, want %v", l.trouble.why, messaging.ReasonDamaged)
			}
			b.balanced("then")
		})
	}
}
