// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// read returns the records of the entries in p, unpacked.
func read(p []byte) ([]*ingress.Message, error) {
	var all []*ingress.Message
	for len(p) > 0 {
		h, err := headOf(p[:min(len(p), headerBytes)], int64(len(p)))
		if err != nil {
			return all, err
		}
		if crc32.Checksum(p[h.from:h.size], h.table()) != h.sum {
			return all, errChecksum
		}
		data := p[h.begin:h.size]
		if h.codec != uncompressed {
			src, err := h.packed(data)
			if err != nil {
				return all, err
			}
			_, most, err := unpackedSize(h.codec, src)
			if err != nil {
				return all, err
			}
			if data, err = (&unpacker{}).unpack(h.codec, make([]byte, 0, most), src); err != nil {
				return all, err
			}
		}
		err = h.each(data, func(r *raw) bool {
			own := r.own()
			all = append(all, own.message("orders", 3))
			return true
		})
		if err != nil {
			return all, err
		}
		p = p[h.size:]
	}
	return all, nil
}

// old is an entry of a client or a broker from before Kafka 0.11: a message, or more
// of them compressed in one.
type old struct {
	offset     int64
	magic      int8
	attributes int8
	at         int64
	key, value []byte
}

func (o old) bytes() []byte {
	var wire []byte
	if o.magic == 0 {
		m := kmsg.MessageV0{Offset: o.offset, Attributes: o.attributes, Key: o.key, Value: o.value}
		wire = m.AppendTo(nil)
	} else {
		m := kmsg.MessageV1{Offset: o.offset, Magic: o.magic, Attributes: o.attributes, Timestamp: o.at, Key: o.key, Value: o.value}
		wire = m.AppendTo(nil)
	}
	binary.BigEndian.PutUint32(wire[8:], uint32(len(wire)-sizeBytes)) //nolint:gosec // G115: a test has small ones.
	binary.BigEndian.PutUint32(wire[12:], crc32.ChecksumIEEE(wire[16:]))
	return wire
}

// wrap returns the messages compressed in one with that offset.
func wrap(t testing.TB, offset int64, c codec, attributes int8, at int64, in ...old) []byte {
	t.Helper()
	var all []byte
	for _, o := range in {
		all = append(all, o.bytes()...)
	}
	return old{offset: offset, magic: in[0].magic, attributes: int8(c) | attributes, at: at, value: squeeze(t, c, all)}.bytes() //nolint:gosec // G115: a codec is less than 8.
}

// TestRecords checks that a record comes to Work as the producer sent it, in every
// format that a log may have.
func TestRecords(t *testing.T) {
	const at = 1_800_000_000_000
	message := func(offset int, at int64, key, value []byte, headers ...messaging.Header) *ingress.Message {
		m := &ingress.Message{Topic: "orders", Key: key, Value: value, Headers: headers, Position: fmt.Sprintf("orders/3/%d", offset)}
		if at >= 0 {
			m.Time = time.UnixMilli(at)
		}
		return m
	}
	for _, tc := range []struct {
		name string
		log  []byte
		want []*ingress.Message
	}{
		{
			"everything that a record has",
			entry{first: 40, at: at, records: []kmsg.Record{{
				TimestampDelta64: 250, OffsetDelta: 2, Key: []byte("k\x00"), Value: []byte("v\xFF"),
				Headers: []kmsg.Header{{Key: "b", Value: []byte("2")}, {Key: "a", Value: []byte{}}, {Key: "b", Value: []byte("ü\x80")}, {Key: "", Value: nil}},
			}}}.bytes(t),
			[]*ingress.Message{message(
				42, at+250, []byte("k\x00"), []byte("v\xFF"),
				messaging.Header{Name: "b", Value: "2"}, messaging.Header{Name: "a"}, messaging.Header{Name: "b", Value: "ü\x80"}, messaging.Header{},
			)},
		},
		{
			"no key and no value are not the same as empty ones",
			entry{at: at, records: []kmsg.Record{{}, {OffsetDelta: 1, Key: []byte{}, Value: []byte{}}}}.bytes(t),
			[]*ingress.Message{message(0, at, nil, nil), message(1, at, []byte{}, []byte{})},
		},
		{
			"a time before the one of the batch, and none",
			entry{at: at, records: []kmsg.Record{{TimestampDelta64: -at}, {OffsetDelta: 1, TimestampDelta64: -at - 1}}}.bytes(t),
			[]*ingress.Message{message(0, 0, nil, nil), message(1, -1, nil, nil)},
		},
		{
			"the time of the broker",
			entry{at: at, stamped: true, records: []kmsg.Record{{TimestampDelta64: -5}}}.bytes(t),
			[]*ingress.Message{message(0, at, nil, nil)},
		},
		{
			"gaps that compaction has left",
			logOf(t, entry{first: 5, last: 20, at: at, records: []kmsg.Record{{OffsetDelta: 3}, {OffsetDelta: 7}}}, entry{first: 90, at: at, values: []string{"x"}}),
			[]*ingress.Message{message(8, at, nil, nil), message(12, at, nil, nil), message(90, at, nil, []byte("x"))},
		},
		{"a batch that compaction has emptied", entry{first: 5, last: 20, records: []kmsg.Record{}}.bytes(t), nil},
		{
			"messages from before Kafka 0.10",
			append(old{offset: 7, key: []byte("k"), value: []byte("v")}.bytes(), old{offset: 9, value: []byte{}}.bytes()...),
			[]*ingress.Message{message(7, -1, []byte("k"), []byte("v")), message(9, -1, nil, []byte{})},
		},
		{
			"messages from before Kafka 0.11",
			append(old{offset: 7, magic: 1, at: at, key: []byte("k"), value: []byte("v")}.bytes(), old{offset: 8, magic: 1, at: -1}.bytes()...),
			[]*ingress.Message{message(7, at, []byte("k"), []byte("v")), message(8, -1, nil, nil)},
		},
		{
			"compressed messages from before Kafka 0.10, which have their own offsets",
			wrap(t, 12, gzipped, 0, 0, old{offset: 10, value: []byte("a")}, old{offset: 12, value: []byte("b")}),
			[]*ingress.Message{message(10, -1, nil, []byte("a")), message(12, -1, nil, []byte("b"))},
		},
		{
			"compressed messages from before Kafka 0.11, which count from the first one",
			wrap(t, 12, snappy, 0, at+9, old{magic: 1, at: at, value: []byte("a")}, old{offset: 2, magic: 1, at: at + 9, value: []byte("b")}),
			[]*ingress.Message{message(10, at, nil, []byte("a")), message(12, at+9, nil, []byte("b"))},
		},
		{
			"compressed messages with the time of the broker",
			wrap(t, 1, lz4ed, 8, at, old{magic: 1, at: 5, value: []byte("a")}, old{offset: 1, magic: 1, at: 6, value: []byte("b")}),
			[]*ingress.Message{message(0, at, nil, []byte("a")), message(1, at, nil, []byte("b"))},
		},
		{
			"every codec of a batch",
			logOf(
				t, entry{first: 0, at: at, values: []string{"a"}, codec: gzipped}, entry{first: 1, at: at, values: []string{"b"}, codec: snappy},
				entry{first: 2, at: at, values: []string{"c"}, codec: lz4ed}, entry{first: 3, at: at, values: []string{"d"}, codec: zstded},
			),
			[]*ingress.Message{message(0, at, nil, []byte("a")), message(1, at, nil, []byte("b")), message(2, at, nil, []byte("c")), message(3, at, nil, []byte("d"))},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := read(tc.log)
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Errorf("the records are %s, %v, want %s", told2(got), err, told2(tc.want))
			}
		})
	}
}

func told2(all []*ingress.Message) string {
	var b strings.Builder
	for _, m := range all {
		fmt.Fprintf(&b, "%+v ", *m)
	}
	return b.String()
}

// TestFirstHeaders checks that Work gets no more than the first headers of a record, as
// the producer sent them, that the others take no room, and that the consumer looks at
// them all the same.
func TestFirstHeaders(t *testing.T) {
	record := func(count int) kmsg.Record {
		r := kmsg.Record{Key: []byte("key"), Value: []byte("value")}
		for i := range count {
			r.Headers = append(r.Headers, kmsg.Header{Key: fmt.Sprint("name-", i), Value: []byte(fmt.Sprint(i))})
		}
		return r
	}
	first := func(log []byte) (one *raw) {
		err := (&head{first: 0, last: 1, magic: 2, count: 2}).each(log[headerBytes:], func(r *raw) bool {
			own := r.own()
			one = &own
			return false
		})
		if err != nil {
			t.Fatal(err)
		}
		return one
	}
	for _, count := range []int{ingress.MaxHeaders - 1, ingress.MaxHeaders, ingress.MaxHeaders + 1, 10_000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			next := kmsg.Record{OffsetDelta: 1, Value: []byte("the next one")}
			log := entry{records: []kmsg.Record{record(count), next}}.bytes(t)
			got, err := read(log)
			if err != nil || len(got) != 2 {
				t.Fatalf("the records are %d, %v, want two", len(got), err)
			}
			most := min(count, ingress.MaxHeaders)
			if m := got[0]; len(m.Headers) != most || string(m.Key) != "key" || string(m.Value) != "value" {
				t.Errorf("the record has the key %q, the value %q and %d headers, want %d", m.Key, m.Value, len(m.Headers), most)
			}
			for i, h := range got[0].Headers {
				if want := (messaging.Header{Name: fmt.Sprint("name-", i), Value: strconv.Itoa(i)}); h != want {
					t.Fatalf("header %d is %+v, want %+v", i, h, want)
				}
			}
			if string(got[1].Value) != "the next one" {
				t.Errorf("the record behind it has the value %q", got[1].Value)
			}
			if r, want := first(log), first(entry{records: []kmsg.Record{record(most), next}}.bytes(t)); r.bytes() != want.bytes() || r.cost("orders") != want.cost("orders") {
				t.Errorf("the record has %d bytes and takes %d, want the %d and %d of one with %d headers", r.bytes(), r.cost("orders"), want.bytes(), want.cost("orders"), most)
			}

			log = entry{records: []kmsg.Record{record(count)}, wrong: func(b []byte) { b[len(b)-len(strconv.Itoa(count-1))-1] = 0x7F }}.bytes(t)
			if got, err := read(log); len(got) > 0 || !errors.Is(err, errFormat) {
				t.Errorf("the records are %d, %v after a last header that is longer than its record, want %v", len(got), err, errFormat)
			}
		})
	}
}

// TestDamagedRecords checks that records which do not follow their format are an
// error, whatever their checksum says.
func TestDamagedRecords(t *testing.T) {
	good := entry{first: 5, values: []string{"a", "b"}}
	with := func(f func(e *entry)) []byte {
		e := good
		f(&e)
		return e.bytes(t)
	}
	record := func(r kmsg.Record, body ...byte) func(e *entry) {
		return func(e *entry) {
			e.values, e.records = nil, []kmsg.Record{r}
			e.wrong = func(b []byte) { copy(b[headerBytes:], body) }
		}
	}
	for _, tc := range []struct {
		name string
		log  []byte
		want error
	}{
		{"another version", with(func(e *entry) { e.wrong = func(b []byte) { b[16] = 3 } }), errFormat},
		{"a size less than zero", with(func(e *entry) { e.torn = func(b []byte) { b[8] = 0x80 } }), errFormat},
		{"a size that leaves no room for the head", with(func(e *entry) { e.torn = func(b []byte) { copy(b[8:], []byte{0, 0, 0, 40}) } }), errFormat},
		{"an offset less than zero", with(func(e *entry) { e.torn = func(b []byte) { b[0] = 0x80 } }), errFormat},
		{"an offset that no other one follows", with(func(e *entry) { e.first, e.values = math.MaxInt64, []string{"a"} }), errFormat},
		{"a last offset that no other one follows", with(func(e *entry) { e.first = math.MaxInt64 - 1 }), errFormat},
		{"a last offset before the first one", with(func(e *entry) { e.wrong = func(b []byte) { b[23] = 0x80 } }), errFormat},
		{"fewer records than it says", with(func(e *entry) { e.wrong = func(b []byte) { b[60] = 3 } }), errFormat},
		{"more records than it says", with(func(e *entry) { e.wrong = func(b []byte) { b[60] = 1 } }), errFormat},
		{"a number of records less than zero", with(func(e *entry) { e.wrong = func(b []byte) { b[57] = 0x80 } }), errFormat},
		{"records behind the last offset", with(func(e *entry) { e.last = 5; e.wrong = func(b []byte) { b[26] = 0 } }), errFormat},
		{"two records of one offset", with(func(e *entry) { e.values, e.records = nil, []kmsg.Record{{}, {}} }), errFormat},
		{"a record before the one before it", with(func(e *entry) {
			e.values, e.records, e.last = nil, []kmsg.Record{{OffsetDelta: 2}, {OffsetDelta: 1}}, 9
		}), errFormat},
		{"a length of a record less than zero", with(record(kmsg.Record{Value: []byte("value")}, 1)), errFormat},
		// The length of the record, its attributes, the time, the offset, the key, and
		// then the value.
		{"a value longer than its record", with(record(kmsg.Record{Value: []byte("value")}, 24, 0, 0, 0, 1, 100)), errFormat},
		{"more headers than there are", with(record(kmsg.Record{Value: []byte("value")}, 24, 0, 0, 0, 1, 10, 'v', 'a', 'l', 'u', 'e', 2)), errFormat},
		{"a number of headers less than zero", with(record(kmsg.Record{Value: []byte("value")}, 24, 0, 0, 0, 1, 10, 'v', 'a', 'l', 'u', 'e', 1)), errFormat},
		{"bytes behind the headers", with(record(kmsg.Record{Value: []byte("value")}, 24, 0, 0, 0, 1, 8, 'v', 'a', 'l', 'u', 0, 0)), errFormat},
		{"a wrong checksum", with(func(e *entry) { e.torn = func(b []byte) { b[len(b)-3]++ } }), errChecksum},
		{"a part of a batch", good.bytes(t)[:70], errCutOff},
		{"a part of a head", good.bytes(t)[:30], errCutOff},
		{"a part of a size", good.bytes(t)[:10], errCutOff},
		{"a message that is longer than its parts", func() []byte {
			b := append(old{offset: 7, value: []byte("v")}.bytes(), 0)
			b[11]++
			binary.BigEndian.PutUint32(b[12:], crc32.ChecksumIEEE(b[16:]))
			return b
		}(), errFormat},
		{"a compressed message without a value", old{offset: 7, attributes: 1}.bytes(), errFormat},
		{"compressed messages in a compressed one", wrap(t, 7, gzipped, 0, 0, old{attributes: 1, value: squeeze(t, gzipped, nil)}), errFormat},
		{"compressed messages of another format", wrap(t, 7, gzipped, 0, 0, old{}, old{offset: 1, magic: 1}), errFormat},
		{"a compressed message with a wrong checksum", func() []byte {
			in := old{value: []byte("v")}.bytes()
			in[len(in)-1]++
			return old{offset: 7, attributes: 1, value: squeeze(t, gzipped, in)}.bytes()
		}(), errChecksum},
		{"compressed messages that count from before the first one", wrap(t, 5, gzipped, 0, 0, old{offset: 7, magic: 1}, old{offset: 8, magic: 1}), errFormat},
		{"a codec that messages do not have", old{offset: 7, attributes: 4, value: squeeze(t, zstded, old{}.bytes())}.bytes(), errFormat},
		{"compressed messages that go back", wrap(t, 7, gzipped, 0, 0, old{offset: 7}, old{offset: 6}), errFormat},
		{"compressed messages behind the last offset", wrap(t, 7, gzipped, 0, 0, old{offset: 6}, old{offset: 8}), errFormat},
		{"a part of a compressed message", old{offset: 7, attributes: 1, value: squeeze(t, gzipped, old{}.bytes()[:12])}.bytes(), errFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := read(tc.log); !errors.Is(err, tc.want) {
				t.Errorf("the records are %s, %v, want the error %v", told2(got), err, tc.want)
			}
		})
	}
}

// TestAnyByteWrong checks that no byte of an entry makes the consumer read beyond it,
// where the checksum does not tell.
func TestAnyByteWrong(t *testing.T) {
	batch := entry{first: 5, at: 9, records: []kmsg.Record{
		{Key: []byte("k"), Value: []byte("value"), Headers: []kmsg.Header{{Key: "a", Value: []byte("1")}, {Key: "b"}}},
		{OffsetDelta: 1, Value: []byte("v")},
	}}
	for name, good := range map[string][]byte{
		"a batch":             batch.bytes(t),
		"a message":           old{offset: 7, magic: 1, at: 9, key: []byte("k"), value: []byte("v")}.bytes(),
		"compressed messages": wrap(t, 12, gzipped, 0, 9, old{magic: 1, at: 9, value: []byte("a")}, old{offset: 2, magic: 1, at: 9, value: []byte("b")}),
	} {
		for i := range good {
			for _, x := range []byte{0x00, 0x01, 0x7F, 0x80, 0xFF, good[i] + 1, good[i] - 1} {
				bad := slices.Clone(good)
				bad[i] = x
				h, err := headOf(bad[:min(len(bad), headerBytes)], int64(len(bad)))
				if err != nil {
					continue
				}
				binary.BigEndian.PutUint32(bad[h.from-4:], crc32.Checksum(bad[h.from:h.size], h.table()))
				if h.magic == 2 {
					binary.BigEndian.PutUint32(bad[17:], crc32.Checksum(bad[21:h.size], h.table()))
				}
				func() {
					defer func() {
						if v := recover(); v != nil {
							t.Errorf("%s with %#x as byte %d: %v", name, x, i, goroutine.Recovered(v))
						}
					}()
					got, _ := read(bad)
					for _, m := range got {
						if len(m.Key)+len(m.Value) > len(good) {
							t.Errorf("%s with %#x as byte %d: a record of %d bytes", name, x, i, len(m.Key)+len(m.Value))
						}
					}
				}()
			}
		}
	}
}

// TestRolledBack checks which records of transactions reach Work.
func TestRolledBack(t *testing.T) {
	batch := func(first int64, producer int64, in bool) entry {
		return entry{first: first, values: []string{"v"}, producer: producer, transactional: in}
	}
	end := func(first, producer int64, rollback bool) entry {
		return entry{first: first, producer: producer, control: true, rollback: rollback}
	}
	for _, tc := range []struct {
		name   string
		rolled []rolled
		log    []entry
		want   []string
	}{
		{"one that was committed", nil, []entry{batch(0, 7, true), end(1, 7, false), batch(2, 7, true), end(3, 7, false)}, []string{"0", "2"}},
		{"one that was rolled back", []rolled{{7, 0}}, []entry{batch(0, 7, true), end(1, 7, true), batch(2, 7, true), end(3, 7, false)}, []string{"2"}},
		{"two at a time", []rolled{{7, 1}}, []entry{batch(0, 8, true), batch(1, 7, true), batch(2, 8, true), end(3, 8, false), batch(4, 7, true), end(5, 7, true)}, []string{"0", "2"}},
		{"two one after the other", []rolled{{7, 0}, {7, 4}}, []entry{batch(0, 7, true), end(1, 7, true), batch(2, 7, true), end(3, 7, false), batch(4, 7, true), end(5, 7, true), batch(6, 7, true)}, []string{"2", "6"}},
		{"records of the same producer outside of it", []rolled{{7, 1}}, []entry{batch(0, 7, false), batch(1, 7, true), batch(2, 7, false), end(3, 7, true)}, []string{"0", "2"}},
		{"the end of one that began before the position", []rolled{{7, 0}}, []entry{end(5, 7, true), batch(6, 7, true)}, []string{"6"}},
		{"an end that nobody knows", []rolled{{7, 0}}, []entry{end(0, 8, true), batch(1, 7, true), end(2, 9, false), batch(3, 7, true)}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBare(t, 64<<10, 1, "orders")
			b.gets(slice{topic: "orders", rolled: tc.rolled, data: logOf(t, tc.log...)})
			b.done()
			if got := b.of(0); !slices.Equal(got, tc.want) {
				t.Errorf("Work got %q, want %q", got, tc.want)
			}
			last := tc.log[len(tc.log)-1]
			if got := b.lane(0).done; got != last.first+1 {
				t.Errorf("the partition is done up to %d, want %d", got, last.first+1)
			}
			b.balanced("then")
		})
	}
}

// TestCost checks that a record takes no more memory than the room counts for it, in
// the queue and at Work.
func TestCost(t *testing.T) {
	for n := range int64(40 << 10) {
		if got := int64(cap(append([]byte(nil), make([]byte, n)...))); got > allocated(n) {
			t.Fatalf("allocated(%d) = %d, and it takes %d", n, allocated(n), got)
		}
	}
	for n := range int64(64 << 10) {
		if got := within(n); got < 0 || allocated(got) > n || allocated(got+1) <= n {
			t.Fatalf("within(%d) = %d, which take %d, and one more %d", n, got, allocated(got), allocated(got+1))
		}
	}
	long := strings.Repeat("o", maxName)
	for _, tc := range []struct {
		name  string
		topic string
		r     raw
	}{
		{"a small one", "orders", raw{value: []byte("v")}},
		{"one without anything", "o", raw{}},
		{"one of a topic with a long name", long, raw{}},
		{"one with a header", "orders", raw{key: []byte("key"), value: make([]byte, 100), headers: []byte("\x08name\x0Avalue"), count: 1}},
		{"one with many small headers", "orders", raw{value: make([]byte, 100), headers: make([]byte, 2000), count: 1000}},
		{"a large one", "orders", raw{key: make([]byte, 1000), value: make([]byte, 1<<20), headers: []byte("\x08name\x0Avalue"), count: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.r.offset = 1<<63 - 1
			const many = 200
			items, messages := make([]*item, many), make([]*ingress.Message, many)
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for i := range items {
				items[i] = &item{raw: tc.r.own()}
				messages[i] = items[i].message(tc.topic, 1<<31-1)
			}
			runtime.ReadMemStats(&after)
			got := int64(after.TotalAlloc-before.TotalAlloc) / many //nolint:gosec // G115: a test takes little.
			// The numbers of the position take a few bytes for a moment.
			if want := tc.r.cost(tc.topic) + allocated(int64(tc.r.bytes())); got > want+64 {
				t.Errorf("a record takes %d bytes, and the room counts %d", got, want)
			} else if want > 2*got {
				t.Errorf("a record takes %d bytes, and the room counts as many as %d", got, want)
			}
			runtime.KeepAlive(messages)
		})
	}
}
