// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"
)

const (
	// fetchKey is the number of a fetch among the requests. From flexibleFetch on
	// its answer has tagged fields, and from nameless on the IDs of the topics in
	// place of their names.
	fetchKey      = 1
	flexibleFetch = 12
	nameless      = 13
	// maxName is the length of the longest name that a topic has.
	maxName = 249
	// scanBytes is how much of an answer the client reads at a time, other than the
	// records.
	scanBytes = 4 << 10
	// rolledBytes is the size of a transaction in an answer, and of a rolled.
	rolledBytes = 16
)

// errAnswer is the error of an answer that does not follow its format.
var errAnswer = errors.New("the answer to the fetch is damaged")

// fetchRequest is a fetch whose answer the client reads itself from the
// connection (line).
type fetchRequest struct {
	*kmsg.FetchRequest
	// byName says that the ID of a topic is not known, so that the request needs a
	// version with names.
	byName bool
}

// MaxVersion implements kmsg.Request.
func (r fetchRequest) MaxVersion() int16 {
	if r.byName {
		return nameless - 1
	}
	return r.FetchRequest.MaxVersion()
}

// Timeout implements kmsg.TimeoutRequest. The client ends a request that takes too
// long by its own clock, and not while it waits for room.
func (fetchRequest) Timeout() int32 { return int32(24 * time.Hour / time.Millisecond) }

// ResponseKind implements kmsg.Request.
func (r fetchRequest) ResponseKind() kmsg.Response {
	return emptyAnswer{&kmsg.FetchResponse{Version: r.Version}}
}

// emptyAnswer is the answer that the library gets for a fetchRequest.
type emptyAnswer struct{ *kmsg.FetchResponse }

// ReadFrom implements kmsg.Response.
func (emptyAnswer) ReadFrom([]byte) error { return nil }

// incoming reads the answer to a fetch as it arrives. After an error it returns
// zeros and reads nothing more.
type incoming struct {
	version int16
	from    *io.LimitedReader
	buf     *bufio.Reader
	err     error
	none    [headerBytes]byte
}

// newIncoming returns a reader of the answer in from, which begins behind the
// number of the request. buf is the buffer that it uses.
func newIncoming(version int16, from *io.LimitedReader, buf *bufio.Reader) *incoming {
	buf.Reset(from)
	in := &incoming{version: version, from: from, buf: buf}
	in.tags()
	return in
}

func (in *incoming) flexible() bool { return in.version >= flexibleFetch }

// left returns how many bytes of the answer are still to come.
func (in *incoming) left() int64 { return in.from.N + int64(in.buf.Buffered()) }

func (in *incoming) fail(err error) {
	if in.err == nil {
		if errors.Is(err, io.EOF) && in.from.N == 0 {
			err = errAnswer // It is the answer that ends here, and not the connection.
		}
		in.err = err
	}
}

// peek returns the next n bytes, headerBytes at most, without taking them.
func (in *incoming) peek(n int) []byte {
	if in.err == nil {
		p, err := in.buf.Peek(n)
		if err == nil {
			return p
		}
		in.fail(err)
	}
	return in.none[:n]
}

func (in *incoming) take(n int) []byte {
	p := in.peek(n)
	if in.err == nil {
		_, _ = in.buf.Discard(n) // They are in the buffer.
	}
	return p
}

func (in *incoming) int16() int16 { return int16(binary.BigEndian.Uint16(in.take(2))) } //nolint:gosec // G115: these are the bits of the number, as below.
func (in *incoming) int32() int32 { return int32(binary.BigEndian.Uint32(in.take(4))) } //nolint:gosec // G115: see above.
func (in *incoming) int64() int64 { return int64(binary.BigEndian.Uint64(in.take(8))) } //nolint:gosec // G115: see above.

func (in *incoming) uvarint() uint32 {
	var n uint64
	for shift := 0; shift < 35; shift += 7 {
		b := in.take(1)[0]
		n |= uint64(b&0x7F) << shift
		if b < 0x80 {
			if n > 1<<32-1 {
				break
			}
			return uint32(n)
		}
	}
	in.fail(errAnswer)
	return 0
}

// length returns the length of an array or of bytes, -1 for none.
func (in *incoming) length() int64 {
	n := int64(-1)
	if in.flexible() {
		n += int64(in.uvarint())
	} else {
		n = int64(in.int32())
	}
	if n < -1 || n > in.left() {
		// The smallest element has one byte.
		in.fail(errAnswer)
	}
	if in.err != nil {
		return -1
	}
	return n
}

// name returns the name of a topic.
func (in *incoming) name() string {
	n := 0
	if in.flexible() {
		n = int(in.uvarint()) - 1
	} else {
		n = int(in.int16())
	}
	if n < 0 || n > maxName {
		in.fail(errAnswer)
		return ""
	}
	p := make([]byte, n)
	in.read(p)
	return string(p)
}

// read fills p.
func (in *incoming) read(p []byte) {
	if in.err != nil {
		return
	}
	if _, err := io.ReadFull(in.buf, p); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			err = io.EOF
		}
		in.fail(err)
	}
}

// skip drops the next n bytes.
func (in *incoming) skip(n int64) { in.sum(0, nil, n) }

// sum drops the next n bytes and returns sum with them added to it, where table is
// not nil.
func (in *incoming) sum(sum uint32, table *crc32.Table, n int64) uint32 {
	for n > 0 && in.err == nil {
		p, err := in.buf.Peek(int(min(n, scanBytes)))
		if table != nil {
			sum = crc32.Update(sum, table, p)
		}
		_, _ = in.buf.Discard(len(p))
		if n -= int64(len(p)); err != nil {
			in.fail(err)
		}
	}
	return sum
}

// tags drops the tagged fields, of which the client needs none.
func (in *incoming) tags() {
	if !in.flexible() {
		return
	}
	for n := in.uvarint(); n > 0 && in.err == nil; n-- {
		in.uvarint()
		size := int64(in.uvarint())
		if size > in.left() {
			in.fail(errAnswer)
		}
		in.skip(size)
	}
}

// portion is what the answer to a fetch says of a partition before its records.
type portion struct {
	// topic is the name of the topic, and id its ID. A version has one of them.
	topic string
	id    [16]byte
	part  int32
	code  int16
	// end is the offset behind the last record of the log that the replicas have,
	// those of open transactions included (the high watermark); -1 where the broker
	// does not know it.
	end int64
	// rolled is how many transactions follow that were rolled back.
	rolled int64
}

// each reads the answer. It calls begin with each partition, which returns where
// its transactions go that were rolled back, or nil, and then records with the size
// of its records, which reads those. It returns how long the broker asks the client
// to wait, and the code that holds for the whole answer.
func (in *incoming) each(begin func(p *portion) []rolled, records func(p *portion, size int64)) (wait time.Duration, code int16) {
	wait = time.Duration(in.int32()) * time.Millisecond
	if in.version >= 7 {
		code = in.int16()
		in.int32() // the session
	}
	for topics := in.length(); topics > 0 && in.err == nil; topics-- {
		var p portion
		if in.version >= nameless {
			copy(p.id[:], in.take(len(p.id)))
		} else {
			p.topic = in.name()
		}
		for parts := in.length(); parts > 0 && in.err == nil; parts-- {
			p.part, p.code = in.int32(), in.int16()
			p.end = in.int64()
			in.int64() // the end of what is not in an open transaction
			if in.version >= 5 {
				in.int64() // where the log begins
			}
			if p.rolled = max(0, in.length()); p.rolled > in.left()/rolledBytes {
				in.fail(errAnswer)
			}
			if in.err != nil {
				return wait, code
			}
			to := begin(&p)
			for i := 0; int64(i) < p.rolled && in.err == nil; i++ {
				t := rolled{producer: in.int64(), first: in.int64()}
				if in.tags(); i < len(to) {
					to[i] = t
				}
			}
			if in.version >= 11 {
				in.int32() // a replica that is nearer
			}
			if size := in.length(); in.err == nil {
				after := in.left() - max(0, size)
				records(&p, max(0, size))
				if in.err == nil && in.left() != after {
					in.fail(fmt.Errorf("%w: %d bytes of the records are left", errAnswer, in.left()-after))
				}
			}
			in.tags()
		}
		in.tags()
	}
	in.tags()
	return wait, code
}
