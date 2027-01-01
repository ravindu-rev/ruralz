// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/binary"
	"hash/crc32"
	"io"
	"slices"
	"testing"

	"github.com/klauspost/compress/s2"
	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// entry is a batch in the log of a partition, as the library writes it.
type entry struct {
	// first is the offset that the records count from, and last the one that the
	// batch ends with; zero for that of its last record.
	first, last int64
	// values are the values of its records, one offset after the other. records are
	// records in place of those, with what they count from first.
	values  []string
	records []kmsg.Record
	// pack compresses its records, where that is not squeeze.
	codec codec
	pack  func(p []byte) []byte
	epoch int32
	// at is the time of the records, which a broker gave them where stamped is set.
	at      int64
	stamped bool
	// producer wrote it in a transaction. control and rollback make it the end of
	// that transaction.
	producer                         int64
	transactional, control, rollback bool
	// wrong changes its bytes before they get their checksum, and torn after that.
	wrong, torn func(b []byte)
}

// squeeze compresses p.
func squeeze(t testing.TB, c codec, p []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	pack := func(w io.WriteCloser) []byte {
		if _, err := w.Write(p); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	switch c {
	case gzipped:
		return pack(gzip.NewWriter(&b))
	case snappy:
		return s2.EncodeSnappy(nil, p)
	case lz4ed:
		return pack(lz4.NewWriter(&b))
	case zstded:
		z, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = z.Close() }()
		return z.EncodeAll(p, nil)
	default:
		return p
	}
}

// bytes returns e as a broker sends it.
func (e entry) bytes(t testing.TB) []byte {
	t.Helper()
	records := e.records
	for i, v := range e.values {
		records = append(records, kmsg.Record{OffsetDelta: int32(i), Value: []byte(v)})
	}
	if e.control {
		end := []byte{0, 0, 0, 1} // the version, and that the transaction was committed
		if e.rollback {
			end[3] = 0
		}
		records = []kmsg.Record{{Key: end, Value: []byte{0, 0, 0, 0, 0, 7}}}
	}
	var body []byte
	last := int64(0)
	for _, r := range records {
		r.Length = int32(len(r.AppendTo(nil)) - 1) //nolint:gosec // G115: a test has few records, and small ones.
		body = r.AppendTo(body)
		last = int64(r.OffsetDelta)
	}
	if e.last > 0 {
		last = e.last - e.first
	}
	if e.pack == nil {
		body = squeeze(t, e.codec, body)
	} else {
		body = e.pack(body)
	}
	b := kmsg.RecordBatch{
		FirstOffset: e.first, Length: int32(headerBytes - 12 + len(body)), PartitionLeaderEpoch: e.epoch, Magic: 2, //nolint:gosec // G115: see above.
		Attributes: int16(e.codec), LastOffsetDelta: int32(last), FirstTimestamp: e.at, MaxTimestamp: e.at,
		ProducerID: e.producer, FirstSequence: -1, NumRecords: int32(len(records)), Records: body, //nolint:gosec // G115: see above.
	}
	for bit, on := range map[int16]bool{8: e.stamped, 16: e.transactional || e.control, 32: e.control} {
		if on {
			b.Attributes |= bit
		}
	}
	wire := b.AppendTo(nil)
	if e.wrong != nil {
		e.wrong(wire)
	}
	binary.BigEndian.PutUint32(wire[17:], crc32.Checksum(wire[21:], crc32.MakeTable(crc32.Castagnoli)))
	if e.torn != nil {
		e.torn(wire)
	}
	return wire
}

// logOf returns entries one behind the other.
func logOf(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var all []byte
	for _, e := range entries {
		all = append(all, e.bytes(t)...)
	}
	return all
}

// slice is what an answer to a fetch has of a partition.
type slice struct {
	topic  string
	part   int32
	code   int16
	rolled []rolled
	data   []byte
	// end is where the log ends; zero stands for 1000.
	end int64
}

// idOf is the ID of a topic of a test.
func idOf(topic string) (id [16]byte) {
	copy(id[:], "id of "+topic)
	return id
}

// answerOf returns an answer to a fetch as a broker sends it, behind the number of
// the request.
func answerOf(version int16, parts ...slice) []byte {
	resp := kmsg.NewPtrFetchResponse()
	resp.Version = version
	for _, p := range parts {
		part := kmsg.NewFetchResponseTopicPartition()
		part.Partition, part.ErrorCode, part.RecordBatches = p.part, p.code, p.data
		part.HighWatermark, part.LastStableOffset, part.LogStartOffset = cmp.Or(p.end, 1000), 1000, 0
		part.CurrentLeader.LeaderID, part.CurrentLeader.LeaderEpoch = 7, 7 // tagged, for who knows them
		for _, x := range p.rolled {
			part.AbortedTransactions = append(part.AbortedTransactions, kmsg.FetchResponseTopicPartitionAbortedTransaction{ProducerID: x.producer, FirstOffset: x.first})
		}
		i := slices.IndexFunc(resp.Topics, func(t kmsg.FetchResponseTopic) bool { return t.Topic == p.topic })
		if i < 0 {
			topic := kmsg.NewFetchResponseTopic()
			topic.Topic, topic.TopicID = p.topic, idOf(p.topic)
			i, resp.Topics = len(resp.Topics), append(resp.Topics, topic)
		}
		resp.Topics[i].Partitions = append(resp.Topics[i].Partitions, part)
	}
	var head []byte
	if version >= flexibleFetch {
		head = append(head, 0) // no tagged fields
	}
	return append(head, resp.AppendTo(nil)...)
}
