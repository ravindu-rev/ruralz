// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/twmb/franz-go/pkg/kbin"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

const (
	// sizeBytes is the part of an entry that its size does not count, and magicAt
	// the place of the version of its format.
	sizeBytes = 8 + 4
	magicAt   = sizeBytes + 4
)

var (
	// errCutOff is the error of an entry that the broker sent only a part of, for
	// it returns as many bytes as the client asked for.
	errCutOff = errors.New("the broker cut the batch off")
	// errFormat is the error of records that do not follow their format, and
	// errChecksum of those that are not the ones that the producer sent.
	errFormat   = errors.New("the records do not follow their format")
	errChecksum = errors.New("the records do not have their checksum")
)

// head is the head of an entry in what a broker returns of a partition. An entry
// is a batch or, from a client before Kafka 0.11, a message, which may have others
// compressed in it.
type head struct {
	// first and last are the offsets of its first and its last record, as far as
	// compaction has left them. A message with others in it has the last one twice.
	first, last int64
	// size is that of the whole entry, and begin that of its head.
	size, begin int64
	magic       int8
	// sum is the checksum of all that begins at from.
	sum   uint32
	from  int
	codec codec
	// epoch is the one of the leader that took the entry, -1 where nobody knows it.
	epoch int32
	// producer wrote it, in a transaction or not. An entry of control has no record
	// for anybody, and says how a transaction ended.
	producer               int64
	transactional, control bool
	// stamped says that every record has the time until, which a broker gave them.
	// Else since is what their own times count from.
	stamped      bool
	since, until int64
	count        int32
}

// headOf returns the head of the entry that begins with p, which has headerBytes of
// it where there are so many. rest is how many bytes there are from there on.
func headOf(p []byte, rest int64) (*head, error) {
	if len(p) <= magicAt {
		return nil, errCutOff
	}
	be := binary.BigEndian
	h := &head{
		first: int64(be.Uint64(p)),                               //nolint:gosec // G115: these are the bits of the number, as below.
		size:  sizeBytes + int64(int32(be.Uint32(p[8:]))),        //nolint:gosec // G115: see above.
		magic: int8(p[magicAt]), epoch: -1, since: -1, until: -1, //nolint:gosec // G115: see above.
	}
	least := int64(headerBytes)
	switch h.magic {
	case 0, 1:
		h.from, h.begin = magicAt, magicAt+2+8*int64(h.magic)
		// The lengths of the key and the value follow.
		least = h.begin + 8
	case 2:
		h.from, h.begin = 21, headerBytes
	default:
		return nil, fmt.Errorf("%w: there is no version %d", errFormat, h.magic)
	}
	switch {
	case h.first < 0 || h.first == math.MaxInt64 || h.size < least:
		return nil, errFormat
	case h.size > rest || int64(len(p)) < h.begin:
		return nil, errCutOff
	}
	if h.magic < 2 {
		h.last = h.first
		h.sum, h.codec = be.Uint32(p[12:]), codec(p[17]&7)
		if h.codec > lz4ed {
			return nil, fmt.Errorf("%w: version %d has no codec %d", errFormat, h.magic, h.codec)
		}
		if h.magic == 1 {
			h.since = int64(be.Uint64(p[18:])) //nolint:gosec // G115: see above.
			h.until, h.stamped = h.since, p[17]&8 != 0
		}
		return h, nil
	}
	h.epoch, h.sum = int32(be.Uint32(p[12:])), be.Uint32(p[17:]) //nolint:gosec // G115: see above.
	attributes := be.Uint16(p[21:])
	h.codec, h.stamped = codec(attributes&7), attributes&8 != 0
	h.transactional, h.control = attributes&16 != 0, attributes&32 != 0
	h.last = h.first + int64(int32(be.Uint32(p[23:])))                    //nolint:gosec // G115: see above.
	h.since, h.until = int64(be.Uint64(p[27:])), int64(be.Uint64(p[35:])) //nolint:gosec // G115: see above.
	h.producer = int64(be.Uint64(p[43:]))                                 //nolint:gosec // G115: see above.
	h.count = int32(be.Uint32(p[57:]))                                    //nolint:gosec // G115: see above.
	if h.last < h.first || h.last == math.MaxInt64 || h.count < 0 {
		return nil, errFormat
	}
	return h, nil
}

// table returns what the checksum of h is made with.
func (h *head) table() *crc32.Table {
	if h.magic < 2 {
		return crc32.IEEETable
	}
	return crc32.MakeTable(crc32.Castagnoli)
}

// packed returns the compressed part of what follows the head.
func (h *head) packed(body []byte) ([]byte, error) {
	if h.magic == 2 {
		return body, nil
	}
	b := kbin.Reader{Src: body}
	b.NullableBytes() // the key, which there is none of
	p := b.NullableBytes()
	if b.Complete() != nil || len(b.Src) > 0 || p == nil {
		return nil, errFormat
	}
	return p, nil
}

// raw is a record as it lies in the bytes of its entry.
type raw struct {
	offset int64
	// at is its time in milliseconds since 1970; less than zero for none.
	at int64
	// key and value are nil for none, and headers are the bytes of so many headers, those
	// that Work gets. more is how many bytes the others have.
	key, value, headers []byte
	count, more         int32
}

// each calls f with the records of the entry, for as long as f returns true. data
// is what follows its head, unpacked where that is compressed.
func (h *head) each(data []byte, f func(r *raw) bool) error {
	switch {
	case h.magic == 2:
		return h.batch(data, f)
	case h.codec == uncompressed:
		r, err := h.message(data)
		if err == nil {
			f(&r)
		}
		return err
	}
	// The messages of the newer format count from the first one in it, and the
	// offset of the whole is the one of the last. Each has a checksum of its own.
	last := int64(-1)
	err := h.inner(data, func(in *head, one []byte) error {
		if last = in.last; crc32.Checksum(one[in.from:], in.table()) != in.sum {
			return errChecksum
		}
		return nil
	})
	if err != nil {
		return err
	}
	shift := int64(0)
	if h.magic == 1 {
		shift = h.last - last
	}
	if shift < 0 {
		return errFormat
	}
	before := int64(-1)
	err = h.inner(data, func(in *head, one []byte) error {
		r, err := in.message(one[in.begin:])
		if r.offset += shift; err != nil || r.offset <= before || r.offset > h.last {
			return errFormat
		}
		if before = r.offset; h.stamped {
			r.at = h.until
		}
		if !f(&r) {
			return errCutOff
		}
		return nil
	})
	if errors.Is(err, errCutOff) {
		return nil
	}
	return err
}

// inner calls f with the head and all bytes of each message in data, as far as f returns no
// error.
func (h *head) inner(data []byte, f func(in *head, one []byte) error) error {
	for len(data) > 0 {
		in, err := headOf(data[:min(len(data), headerBytes)], int64(len(data)))
		if err != nil || in.magic != h.magic || in.codec != uncompressed {
			return errFormat
		}
		if err := f(in, data[:in.size]); err != nil {
			return err
		}
		data = data[in.size:]
	}
	return nil
}

// message returns the record that a message is, with body behind its head.
func (h *head) message(body []byte) (raw, error) {
	b := kbin.Reader{Src: body}
	r := raw{offset: h.first, at: h.since, key: b.NullableBytes(), value: b.NullableBytes()}
	if b.Complete() != nil || len(b.Src) > 0 {
		return raw{}, errFormat
	}
	return r, nil
}

func (h *head) batch(data []byte, f func(r *raw) bool) error {
	all := kbin.Reader{Src: data}
	before := h.first - 1
	for range h.count {
		one := kbin.Reader{Src: all.Span(int(all.Varint()))}
		one.Int8() // the attributes, of which there are none
		r := raw{at: h.since + one.Varlong(), offset: h.first + int64(one.Varint())}
		if h.stamped {
			r.at = h.until
		}
		r.key, r.value = one.VarintBytes(), one.VarintBytes()
		r.count, r.headers = one.Varint(), one.Src
		if !all.Ok() || !one.Ok() || r.offset <= before || r.offset > h.last || !r.sound() {
			return errFormat
		}
		before = r.offset
		if !f(&r) {
			return nil
		}
	}
	if len(all.Src) > 0 {
		return errFormat
	}
	return nil
}

// sound reports whether r has its headers and nothing behind them, and leaves r those
// that Work gets.
func (r *raw) sound() bool {
	if r.count < 0 || int(r.count) > len(r.headers) {
		return false
	}
	b := kbin.Reader{Src: r.headers}
	for i := range r.count {
		if i == ingress.MaxHeaders {
			r.more = int32(len(b.Src)) //nolint:gosec // G115: the length of a record has 32 bits.
		}
		b.Span(int(b.Varint()))
		b.VarintBytes()
	}
	r.count, r.headers = min(r.count, ingress.MaxHeaders), r.headers[:len(r.headers)-int(r.more)]
	return b.Ok() && len(b.Src) == 0
}

// own returns r in bytes of its own.
func (r *raw) own() raw {
	all := make([]byte, 0, r.bytes())
	part := func(p []byte) []byte {
		if p == nil {
			return nil
		}
		from := len(all)
		all = append(all, p...)
		return all[from:len(all):len(all)]
	}
	c := *r
	c.key, c.value, c.headers = part(r.key), part(r.value), part(r.headers)
	return c
}

func (r *raw) bytes() int { return len(r.key) + len(r.value) + len(r.headers) }

// message returns r as Work gets it, from that partition of topic. It shares the
// bytes of r.
func (r *raw) message(topic string, part int32) *ingress.Message {
	m := &ingress.Message{
		Topic: topic, Key: r.key, Value: r.value,
		Position: topic + "/" + strconv.Itoa(int(part)) + "/" + strconv.FormatInt(r.offset, 10),
	}
	if r.at >= 0 {
		m.Time = time.UnixMilli(r.at)
	}
	if r.count == 0 {
		return m
	}
	// One text has them all.
	text := string(r.headers)
	b := kbin.Reader{Src: r.headers}
	next := func() string {
		n := int(b.Varint())
		from := len(text) - len(b.Src)
		b.Span(max(n, 0)) // A header may have no value.
		return text[from : len(text)-len(b.Src)]
	}
	m.Headers = make([]messaging.Header, r.count)
	for i := range m.Headers {
		m.Headers[i] = messaging.Header{Name: next(), Value: next()}
	}
	return m
}

const (
	// itemBytes is what a record takes beside its own bytes, in the queue of its
	// partition and as the message that Work gets. placeBytes is the length of its
	// position without the topic, and fieldBytes what a header takes beside its text.
	itemBytes  = 128 + 144
	placeBytes = 1 + 10 + 1 + 19
	fieldBytes = 32
)

// cost returns what r, a record of topic, takes until Work is done with it, beside
// the bytes that it lies in.
func (r *raw) cost(topic string) int64 {
	return itemBytes + allocated(int64(len(topic)+placeBytes)) + allocated(int64(len(r.headers))) + allocated(fieldBytes*int64(r.count))
}

// page is the unit in which large pieces of memory come.
const page = 8 << 10

// allocated returns how much memory n bytes take at most.
func allocated(n int64) int64 {
	switch {
	case n == 0:
		return 0
	case n > 4*page:
		return (n + page - 1) / page * page
	}
	return n + n/5 + 16
}

// within returns how many bytes take n bytes of memory at most; zero for none.
func within(n int64) int64 {
	if whole := n / page * page; whole > 4*page {
		return whole
	}
	n = max(0, n-16)
	// Five bytes take six. Of the next six the last one does for no other byte.
	return min(n/6*5+min(n%6, 4), 4*page)
}

// rolled is a transaction that was rolled back: its producer, and its first offset.
type rolled struct{ producer, first int64 }

// undone are the transactions of a partition that were rolled back, as far as the
// records after the position may have a part of them.
type undone []rolled

// has reports whether h is a part of one.
func (u undone) has(h *head) bool {
	return h.transactional && slices.ContainsFunc(u, func(t rolled) bool { return t.producer == h.producer && t.first <= h.last })
}

// end drops the transaction that h ends, an entry of control with that body, if it
// was rolled back.
func (u undone) end(h *head, body []byte) undone {
	rollback := false
	err := h.batch(body, func(r *raw) bool {
		key := kbin.Reader{Src: r.key}
		key.Int16() // the version
		rollback = key.Int16() == 0 && key.Ok()
		return false
	})
	if err != nil || !rollback {
		return u
	}
	ended := -1
	for i, t := range u {
		if t.producer == h.producer && t.first <= h.last && (ended < 0 || t.first < u[ended].first) {
			ended = i
		}
	}
	if ended < 0 {
		return u
	}
	return slices.Delete(u, ended, ended+1)
}
