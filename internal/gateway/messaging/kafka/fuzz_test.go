// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
	"github.com/twmb/franz-go/pkg/kbin"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
)

// piecemeal reads p in pieces of up to n bytes, as a connection may bring them.
type piecemeal struct {
	p []byte
	n int
}

func (r *piecemeal) Read(b []byte) (int, error) {
	if len(r.p) == 0 {
		return 0, io.EOF
	}
	n := copy(b, r.p[:min(len(r.p), r.n)])
	r.p = r.p[n:]
	return n, nil
}

// portionWords is a partition of an answer in words.
func portionWords(topic string, id [16]byte, part int32, code int16, back []rolled, records []byte) string {
	return fmt.Sprintf("%q %x/%d: code %d, rolled back %v, records %x", topic, id, part, code, back, records)
}

// partsOf returns what the client finds in an answer that comes in pieces of n bytes: its
// partitions, as far as they came whole, and how it ends.
func partsOf(version int16, answer []byte, n int) (parts []string, end string, err error) {
	in := newIncoming(version, &io.LimitedReader{R: &piecemeal{answer, n}, N: int64(len(answer))}, bufio.NewReaderSize(nil, scanBytes))
	var back []rolled
	wait, code := in.each(func(p *portion) []rolled {
		back = make([]rolled, p.rolled)
		return back
	}, func(p *portion, size int64) {
		records := make([]byte, size)
		if in.read(records); in.err == nil {
			parts = append(parts, portionWords(p.topic, p.id, p.part, p.code, back, records))
		}
	})
	return parts, fmt.Sprintf("wait %v, code %d", wait, code), in.err
}

// FuzzAnswer checks that the client finds the same in an answer to a fetch however it is
// cut, that this is what the library of the protocol finds, and that it takes every answer
// that a broker can write.
func FuzzAnswer(f *testing.F) {
	log := logOf(f, entry{values: []string{"a", "b"}}, entry{first: 2, values: []string{"c"}, codec: gzipped})
	back := []rolled{{producer: 7, first: 2}, {producer: 8, first: 90}}
	for _, version := range fetchVersions() {
		for _, parts := range [][]slice{
			nil,
			{{topic: "orders", data: log}},
			{{topic: "orders", part: 3, rolled: back, data: log}, {topic: "orders", part: 4, code: 3}, {topic: "bills", data: log[:30]}},
		} {
			f.Add(version, answerOf(version, parts...), uint8(1))
			f.Add(version, answerOf(version, parts...), uint8(200))
		}
	}
	versions := fetchVersions()
	f.Fuzz(func(t *testing.T, version int16, answer []byte, n uint8) {
		if !slices.Contains(versions, version) {
			version = versions[int(uint16(version))%len(versions)] //nolint:gosec // G115: any one of them will do.
		}
		parts, end, err := partsOf(version, answer, int(n)+1)
		if all, same, why := partsOf(version, answer, len(answer)+1); !slices.Equal(parts, all) || end != same || fmt.Sprint(err) != fmt.Sprint(why) {
			t.Fatalf("in pieces of %d bytes: %q, %s, %v\nat once: %q, %s, %v", int(n)+1, parts, end, err, all, same, why)
		}

		src := &kbin.Reader{Src: answer}
		if version >= flexibleFetch {
			kmsg.SkipTags(src)
		}
		resp, known := &kmsg.FetchResponse{Version: version}, src.Ok()
		rest := src.Src
		known = known && resp.ReadFrom(rest) == nil
		var theirs []string
		longest := 0
		for _, topic := range resp.Topics {
			longest = max(longest, len(topic.Topic))
			for _, p := range topic.Partitions {
				back := make([]rolled, 0, len(p.AbortedTransactions))
				for _, x := range p.AbortedTransactions {
					back = append(back, rolled{producer: x.ProducerID, first: x.FirstOffset})
				}
				theirs = append(theirs, portionWords(topic.Topic, topic.TopicID, p.Partition, p.ErrorCode, back, p.RecordBatches))
			}
		}
		theirEnd := fmt.Sprintf("wait %v, code %d", time.Duration(resp.ThrottleMillis)*time.Millisecond, resp.ErrorCode)
		switch {
		case err == nil && known && (!slices.Equal(parts, theirs) || end != theirEnd):
			t.Errorf("the client finds %q, %s\nand the library %q, %s", parts, end, theirs, theirEnd)
		case err == nil && !known && version < flexibleFetch:
			t.Errorf("the client finds %q in an answer that the library does not read", parts)
		case err != nil && known && longest <= maxName && bytes.Equal(resp.AppendTo(nil), rest):
			t.Errorf("the client does not read what the library writes: %v", err)
		}
	})
}

// sealed returns the log p as its producers could have sent it: its records compressed by
// the codec that the head of their entry names, and with the right checksums. So what a
// fuzzer makes of a record gets behind both.
func sealed(t testing.TB, p []byte) []byte {
	var log []byte
	for len(p) > 0 {
		h, err := headOf(p[:min(len(p), headerBytes)], int64(len(p)))
		if err != nil {
			return append(log, p...)
		}
		one := slices.Clone(p[:h.size])
		p = p[h.size:]
		if h.control {
			// Only brokers write one, and the library trusts them less than the client does.
			log = append(log, entry{first: h.first, producer: h.producer, control: true, rollback: h.size%2 == 0}.bytes(t)...)
			continue
		}
		switch body := one[h.begin:]; {
		case h.magic == 2 && h.count == 0:
			one[22] &^= 7 // The library looks at the codec of a batch without records too.
		case h.codec == uncompressed || h.codec >= codecs:
		case h.magic == 2:
			one = slices.Concat(one[:h.begin], squeeze(t, h.codec, body))
		default:
			if in, err := h.packed(body); err == nil {
				in = squeeze(t, h.codec, sealed(t, in))
				body = binary.BigEndian.AppendUint32([]byte{0xFF, 0xFF, 0xFF, 0xFF}, uint32(len(in))) //nolint:gosec // G115: a fuzzer has small ones, as below.
				one = slices.Concat(one[:h.begin], body, in)
			}
		}
		if h.magic < 2 {
			// The library takes no other attributes, and not the time of the broker that a
			// message with others in it may have for all of them.
			one[17] &= 7
		} else {
			one[22] &= 127 // The library has a use of its own for a bit that has no meaning in Kafka.
		}
		binary.BigEndian.PutUint32(one[8:], uint32(len(one)-sizeBytes)) //nolint:gosec // G115: see above.
		binary.BigEndian.PutUint32(one[h.from-4:], crc32.Checksum(one[h.from:], h.table()))
		log = append(log, one...)
	}
	return log
}

// messageWords is a record as Work gets it in words.
func messageWords(m *ingress.Message) string {
	headers := make([]string, 0, len(m.Headers))
	for _, h := range m.Headers {
		headers = append(headers, h.Name+": "+h.Value)
	}
	return recordWords(m.Position, m.Time, m.Key, m.Value, headers)
}

// recordWords tells no value from an empty one, and has no time for one before 1970.
func recordWords(at string, when time.Time, key, value []byte, headers []string) string {
	ms := int64(-1)
	if !when.IsZero() {
		ms = max(ms, when.UnixMilli())
	}
	return fmt.Sprintf("%s: at %d, key %x %t, value %x %t, headers %q", at, ms, key, key == nil, value, value == nil, headers)
}

// FuzzRecords checks that Work gets the records that the library of the protocol finds in
// the same log, each as it does, and all of them unless the partition stops and says why.
// Whatever the log has, all room is free again in the end.
func FuzzRecords(f *testing.F) {
	const at = 1_800_000_000_000
	plain := func(p []byte) []byte { return p }
	full := []kmsg.Record{
		{TimestampDelta64: 250, Key: []byte("k\x00"), Value: []byte("v\xFF"), Headers: []kmsg.Header{{Key: "b", Value: []byte("2")}, {Key: "a", Value: []byte{}}, {Key: "b"}}},
		{TimestampDelta64: -at - 1, OffsetDelta: 2},
		{OffsetDelta: 7, Key: []byte{}, Value: []byte{}},
	}
	for c := range codecs {
		f.Add(entry{first: 40, at: at, codec: c, pack: plain, records: full}.bytes(f), uint8(7))
		if c > lz4ed {
			continue
		}
		inner := func(magic int8, offsets ...int64) []byte {
			var all []byte
			for _, offset := range offsets {
				all = append(all, old{offset: offset, magic: magic, at: at + offset, key: []byte("k"), value: []byte("v")}.bytes()...)
			}
			return all
		}
		if c == uncompressed {
			f.Add(append(inner(0, 3, 9), inner(1, 10, 11)...), uint8(50))
			continue
		}
		f.Add(old{offset: 12, attributes: int8(c), value: inner(0, 10, 12)}.bytes(), uint8(7))
		f.Add(old{offset: 12, magic: 1, at: at, attributes: int8(c), value: inner(1, 0, 1, 4)}.bytes(), uint8(7))
	}
	f.Add(logOf(
		f, entry{first: 5, last: 20, at: at, stamped: true, records: full}, entry{first: 21, last: 30, records: []kmsg.Record{}},
		entry{first: 31, producer: 7, control: true}, entry{first: 32, producer: 7, transactional: true, values: []string{"in a transaction"}},
		entry{first: 30, values: []string{"before the position", "before the position", "before the position", "behind it"}},
	), uint8(255))
	f.Add(logOf(f, entry{values: []string{"a"}}, entry{first: 1, values: []string{"cut off"}})[:100], uint8(1))

	library := kgo.DefaultDecompressor()
	f.Fuzz(func(t *testing.T, p []byte, n uint8) {
		if len(p) > 16<<10 {
			t.Skip("the other targets have large ones")
		}
		log := sealed(t, p)
		// end is the offset behind the entries that are whole. The library gets those that go
		// on from one to the next: the client leaves others aside, be they damaged or not.
		var (
			end   int64
			ahead []byte
		)
		for rest := log; len(rest) > 0; {
			h, err := headOf(rest[:min(len(rest), headerBytes)], int64(len(rest)))
			if err != nil {
				ahead = append(ahead, rest...)
				break
			}
			if h.last >= end {
				ahead = append(ahead, rest[:h.size]...)
				end = h.last + 1
			}
			rest = rest[h.size:]
		}
		theirs, _ := kgo.ProcessFetchPartition(kgo.ProcessFetchPartitionOpts{Topic: "orders"}, &kmsg.FetchResponseTopicPartition{RecordBatches: ahead}, library, nil)
		var want []string
		for _, r := range theirs.Records {
			var headers []string
			for _, h := range r.Headers[:min(len(r.Headers), ingress.MaxHeaders)] {
				headers = append(headers, h.Key+": "+string(h.Value))
			}
			want = append(want, recordWords(fmt.Sprintf("orders/0/%d", r.Offset), r.Timestamp, r.Key, r.Value, headers))
		}

		b := newBare(t, 64<<20, 1, "orders")
		var got []string
		hand := b.hand
		b.hand = func(l *lane, it *item) {
			got = append(got, messageWords(it.message(l.topic, l.part)))
			hand(l, it)
		}
		answer := answerOf(18, slice{topic: "orders", data: log})
		if err := b.fetch(t.Context(), 18, len(answer), &piecemeal{answer, int(n) + 1}); err != nil {
			t.Fatalf("the client does not read the answer: %v", err)
		}
		b.balanced("with the records")
		b.done()
		b.balanced("without them")
		if used := b.room.used(); used != 0 {
			t.Errorf("%d bytes are taken in the end", used)
		}

		l := b.lane(0)
		for i := range min(len(got), len(want)) {
			if got[i] != want[i] {
				t.Fatalf("Work got as record %d\n%s\nand the library has\n%s", i, got[i], want[i])
			}
		}
		switch why := l.trouble.why; {
		case len(got) > len(want):
			t.Errorf("Work got %d records, and the library finds %d (%v)", len(got), len(want), theirs.Err)
		case why == nil && (len(got) < len(want) || l.next != end):
			t.Errorf("Work got %d records of %d, and the partition goes on at %d without a word, want %d", len(got), len(want), l.next, end)
		case l.done != l.next:
			t.Errorf("the partition is done up to %d and goes on at %d", l.done, l.next)
		}
	})
}

// decoded returns what src becomes by a library that reads its codec as a stream, up to
// most bytes, and false where that is not sound.
func decoded(c codec, src []byte, most int64) ([]byte, bool) {
	var (
		from = bytes.NewReader(src)
		r    io.Reader
		err  error
	)
	switch c {
	case gzipped:
		r, err = gzip.NewReader(from)
	case lz4ed:
		r = lz4.NewReader(from)
	case zstded:
		var z *zstd.Decoder
		if z, err = zstd.NewReader(from, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true)); err == nil {
			defer z.Close()
			r = z
		}
	default:
		if head := xerial(nil, 1); len(src) == len(head) && bytes.HasPrefix(src, head[:8]) {
			return nil, true // The library does not know the frame of Kafka's own client without a block.
		}
		// The size that snappy tells is one that the caller has looked at.
		p, err := kgo.DefaultDecompressor().Decompress(src, kgo.CodecSnappy)
		return p, err == nil
	}
	if err != nil {
		return nil, false
	}
	p, err := io.ReadAll(io.LimitReader(r, most+1))
	return p, err == nil
}

// FuzzUnpack checks that a batch becomes what another reader of its codec makes of it, or
// that both take it for damaged, that it never takes more room than it gets, and that it
// never is larger than it was said to be before.
func FuzzUnpack(f *testing.F) {
	for _, text := range []string{"", "a value", strings.Repeat("the same again, ", 200) + "and another end"} {
		for _, p := range packs(f, []byte(text)) {
			f.Add(uint8(p.codec), p.src, uint16(5))
		}
	}
	for _, p := range zeros(f, 1<<20) {
		f.Add(uint8(p.codec), p.src, uint16(1000))
	}
	f.Fuzz(func(t *testing.T, number uint8, src []byte, less uint16) {
		const room = 256 << 10
		c := gzipped + (codec(number)-gzipped)%(codecs-gzipped)
		n, most, err := unpackedSize(c, src)
		if err == nil && (n < 0 || n > most || (c == snappy || c == lz4ed) && n != most) {
			t.Fatalf("unpackedSize = %d, %d", n, most)
		}
		u := &unpacker{}
		defer u.close()
		unpack := func(size int64) ([]byte, error) {
			dst := make([]byte, 0, size)
			got, err := u.unpack(c, dst, src)
			if int64(len(got)) > size || err == nil && int64(cap(got)) > max(size, 1) {
				t.Fatalf("unpack = %d bytes of %d in a room of %d", len(got), cap(got), size)
			}
			return got, err
		}
		if err != nil {
			if got, err := unpack(room); err == nil {
				t.Errorf("unpack = %d bytes although nobody knows how many they become", len(got))
			}
			return
		}
		got, err := unpack(min(most, room))
		switch full := errors.Is(err, errFull); {
		case full && most > room:
			return
		case full && (c == snappy || c == lz4ed):
			t.Fatalf("unpack = %v in the %d bytes that it becomes", err, most)
		}
		// Of the other codecs, what becomes more than it says is damaged.
		want, sound := decoded(c, src, room)
		switch {
		case err == nil && sound && !bytes.Equal(got, want):
			t.Errorf("unpack = %d bytes, %x, want %d, %x", len(got), got, len(want), want)
		case err == nil && !sound && c != lz4ed:
			// Of LZ4 the client leaves the checksums aside.
			t.Errorf("unpack = %d bytes of what is damaged", len(got))
		case errors.Is(err, gzip.ErrHeader):
			// The standard library leaves the bits of a head aside that have to be zero.
		case err != nil && sound:
			t.Errorf("unpack = %v, want %d bytes", err, len(want))
		case err == nil && n != 0 && c != gzipped && n != int64(len(got)):
			t.Errorf("unpack = %d bytes, and it says that there are %d", len(got), n)
		case err == nil && len(got) > 0:
			if _, err := unpack(int64(int(less) % len(got))); !errors.Is(err, errFull) {
				t.Errorf("unpack = %v in a room of %d bytes for %d, want %v", err, int(less)%len(got), len(got), errFull)
			}
		}
	})
}

// FuzzNote checks that the text beside a position, which may be that of another program, is
// none of a note or reads the same once it is written again.
func FuzzNote(f *testing.F) {
	at := time.UnixMilli(1_800_000_000_123)
	for _, words := range []string{
		"", note{parts: 3, at: at, start: "earliest"}.String(), note{id: idOf("orders"), parts: math.MaxInt32, at: at, start: "latest"}.String(),
		"ruralz/1 latest -3 -9223372036854775808 -", "ruralz/1  +1 01 -", "ruralz/2 latest 1 1 -", "another program",
	} {
		f.Add(words)
	}
	f.Fuzz(func(t *testing.T, words string) {
		n := noteIn(&words)
		if n == nil {
			return
		}
		again := n.String()
		if got := noteIn(&again); got == nil || *got != *n {
			t.Errorf("noteIn(%q) = %+v, and %+v once it is written as %q", words, n, got, again)
		}
	})
}
