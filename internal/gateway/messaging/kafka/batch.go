// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"time"

	"github.com/twmb/franz-go/pkg/kbin"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

const (
	// idHeader is the record header with Message.ID.
	idHeader = "ruralz-message-id"
	// headerBytes is the size of a batch without its records.
	headerBytes = 61
	// maxRecordBytes is the largest record that the client tries to send, a
	// little below the largest request that the library writes.
	maxRecordBytes = 1<<30 - 1<<20
)

// record is one message under way, from Publish until it is released. What may
// change is guarded by the mutex of the client.
type record struct {
	m       *messaging.Message
	release func()
	at      time.Time
	// size is an upper bound of its bytes in a batch.
	size int

	topic *topic
	// anywhere says that any partition will do.
	anywhere bool
	// part is its partition, nil while those of the topic are unknown, and batch
	// the batch that it is in, nil while it waits for one.
	part  *partition
	batch *batch

	// seen says that a request with it went out. tries is how many of those have
	// failed, and why how the last one did.
	seen  bool
	tries int
	why   *messaging.Error

	// left says that its Publish waits no longer. Before that, done is closed
	// once receipt and err are set.
	left    bool
	done    chan struct{}
	receipt messaging.Receipt
	err     error
}

// sizeOf returns an upper bound of the bytes that m takes in a batch.
func sizeOf(m *messaging.Message) int {
	const number = binary.MaxVarintLen32
	size := 1 + binary.MaxVarintLen64 + 5*number + len(m.Key) + len(m.Value) + 2*number + len(idHeader) + len(m.ID)
	for _, h := range m.Headers {
		size += 2*number + len(h.Name) + len(h.Value)
	}
	return size
}

// batch is some messages for one partition that the broker takes or refuses
// together. Its records and its numbers never change.
type batch struct {
	part    *partition
	records []*record
	size    int

	// numbers are those of the idempotent producer, by which a broker tells a
	// batch that it has already.
	numbers numbers
	// wire is the batch as it goes out; nil before the first try. The library may
	// read it longer than its request lasts.
	wire []byte

	// on says that a request with it is under way, and maybe that the broker may
	// have stored it.
	on, maybe bool
}

// numbers name a batch to a broker: the producer, its epoch and the place of the
// first record among those that the producer sent to the partition.
type numbers struct {
	id    int64
	epoch int16
	first int32
}

// noNumbers returns the numbers of a batch from a producer that is not
// idempotent.
func noNumbers() numbers { return numbers{id: -1, epoch: -1, first: -1} }

// after returns the numbers of the batch that follows n records.
func (ns numbers) after(n int) numbers {
	if ns.id >= 0 {
		ns.first = int32((int64(ns.first) + int64(n)) & math.MaxInt32)
	}
	return ns
}

// went notes that a request with b went out.
func (b *batch) went() {
	for _, r := range b.records {
		r.seen = true
	}
}

// waited reports whether anybody still waits for a message of b.
func (b *batch) waited() bool {
	for _, r := range b.records {
		if !r.left {
			return true
		}
	}
	return false
}

// encode returns b as a record batch of Kafka, compressed where that is shorter.
func (b *batch) encode(c kgo.Compressor) []byte {
	first, last := b.records[0].at.UnixMilli(), int64(math.MinInt64)
	wire := make([]byte, headerBytes, headerBytes+b.size)
	for i, r := range b.records {
		at := r.at.UnixMilli()
		last = max(last, at)
		wire = appendRecord(wire, r.m, at-first, int32(i))
	}
	codec := kgo.CodecNone
	if c != nil {
		short, used := c.Compress(new(bytes.Buffer), wire[headerBytes:])
		if used != kgo.CodecError && len(short) < len(wire)-headerBytes {
			wire = append(append(make([]byte, 0, headerBytes+len(short)), wire[:headerBytes]...), short...)
			codec = used
		}
	}
	head := kmsg.RecordBatch{
		Length:               int32(len(wire) - 12), //nolint:gosec // G115: maxRecordBytes bounds it.
		PartitionLeaderEpoch: -1,
		Magic:                2,
		Attributes:           int16(codec),
		LastOffsetDelta:      int32(len(b.records) - 1), //nolint:gosec // G115: see above.
		FirstTimestamp:       first,
		MaxTimestamp:         last,
		ProducerID:           b.numbers.id,
		ProducerEpoch:        b.numbers.epoch,
		FirstSequence:        b.numbers.first,
		NumRecords:           int32(len(b.records)), //nolint:gosec // G115: see above.
	}
	head.AppendTo(wire[:0])
	// The checksum covers what follows it.
	binary.BigEndian.PutUint32(wire[17:], crc32.Checksum(wire[21:], crc32.MakeTable(crc32.Castagnoli)))
	return wire
}

// appendRecord appends m as the record number n of a batch, since milliseconds
// after the first one.
func appendRecord(dst []byte, m *messaging.Message, since int64, n int32) []byte {
	length := func(n int) int { return kbin.VarintLen(int32(n)) + n } //nolint:gosec // G115: maxRecordBytes bounds it.
	// orNull is length for a key or a value, which may be null.
	orNull := func(n int, null bool) int {
		if null {
			return kbin.VarintLen(-1)
		}
		return length(n)
	}
	headers := len(m.Headers)
	size := 1 + kbin.VarlongLen(since) + kbin.VarintLen(n) + orNull(len(m.Key), m.Key == nil) + orNull(len(m.Value), m.Null)
	for _, h := range m.Headers {
		size += length(len(h.Name)) + length(len(h.Value))
	}
	if m.ID != "" {
		headers++
		size += length(len(idHeader)) + length(len(m.ID))
	}
	size += kbin.VarintLen(int32(headers)) //nolint:gosec // G115: a message has few headers.

	dst = kbin.AppendVarint(dst, int32(size)) //nolint:gosec // G115: maxRecordBytes bounds it.
	dst = append(dst, 0)
	dst = kbin.AppendVarlong(dst, since)
	dst = kbin.AppendVarint(dst, n)
	dst = kbin.AppendVarintBytes(dst, m.Key)
	if m.Null {
		dst = kbin.AppendVarint(dst, -1)
	} else {
		dst = kbin.AppendVarint(dst, int32(len(m.Value))) //nolint:gosec // G115: as above. Nil is no null here.
		dst = append(dst, m.Value...)
	}
	dst = kbin.AppendVarint(dst, int32(headers)) //nolint:gosec // G115: as above.
	for _, h := range m.Headers {
		dst = kbin.AppendVarintString(dst, h.Name)
		dst = kbin.AppendVarintString(dst, h.Value)
	}
	if m.ID != "" {
		dst = kbin.AppendVarintString(dst, idHeader)
		dst = kbin.AppendVarintString(dst, m.ID)
	}
	return dst
}

// compressor returns what compresses the batches, or nil for none.
func compressor(c v1alpha1.MessagingCompression) (kgo.Compressor, error) {
	switch c {
	case "", v1alpha1.MessagingCompressionNone:
		return nil, nil
	case v1alpha1.MessagingCompressionGzip:
		return kgo.DefaultCompressor(kgo.GzipCompression())
	case v1alpha1.MessagingCompressionSnappy:
		return kgo.DefaultCompressor(kgo.SnappyCompression())
	case v1alpha1.MessagingCompressionLZ4:
		return kgo.DefaultCompressor(kgo.Lz4Compression())
	case v1alpha1.MessagingCompressionZstd:
		return kgo.DefaultCompressor(kgo.ZstdCompression())
	default:
		return nil, fmt.Errorf("kafka has no compression %q", c)
	}
}
