// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// mill is a cluster whose partitions never end: each has the same batch over and
// over. It writes an answer as the consumer reads it and keeps nothing of it, so
// that all that grows while it runs is what the consumer holds.
type mill struct {
	t       *testing.T
	brokers int
	parts   int32
	// batch has so many records.
	batch   []byte
	records int64
	// look runs while an answer is on its way.
	look func()

	tasks sync.WaitGroup
	mu    sync.Mutex
	open  []net.Conn
}

// dial is a messaging.Connection.Dial. What one end writes waits for the other one
// to read it.
func (m *mill) dial(_ context.Context, _, address string) (net.Conn, error) {
	_, port, _ := net.SplitHostPort(address)
	node, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}
	near, far := net.Pipe()
	m.mu.Lock()
	m.open = append(m.open, far)
	m.mu.Unlock()
	m.tasks.Go(func() { m.serve(int32(node-9092), far) }) //nolint:gosec // G115: a few brokers.
	return near, nil
}

func (m *mill) close() {
	m.mu.Lock()
	for _, c := range m.open {
		_ = c.Close()
	}
	m.mu.Unlock()
	m.tasks.Wait()
}

func (m *mill) serve(node int32, c net.Conn) {
	for {
		var head [4]byte
		if _, err := io.ReadFull(c, head[:]); err != nil {
			return
		}
		p := make([]byte, binary.BigEndian.Uint32(head[:]))
		if _, err := io.ReadFull(c, p); err != nil {
			return
		}
		key, version := int16(binary.BigEndian.Uint16(p)), int16(binary.BigEndian.Uint16(p[2:])) //nolint:gosec // G115: these are the bits of the numbers.
		req := kmsg.RequestForKey(key)
		req.SetVersion(version)
		rest := p[10+int(binary.BigEndian.Uint16(p[8:])):]
		if req.IsFlexible() {
			rest = rest[1:] // no tagged fields
		}
		if err := req.ReadFrom(rest); err != nil {
			m.t.Errorf("read a %s: %v", kmsg.NameForKey(key), err)
			return
		}
		var err error
		if fetch, ok := req.(*kmsg.FetchRequest); ok {
			err = m.fetch(c, p[4:8], fetch)
		} else {
			resp := m.answer(node, req)
			resp.SetVersion(version)
			b := append([]byte{0, 0, 0, 0}, p[4:8]...)
			if resp.IsFlexible() && key != int16(kmsg.ApiVersions) {
				b = append(b, 0)
			}
			b = resp.AppendTo(b)
			binary.BigEndian.PutUint32(b, uint32(len(b)-4)) //nolint:gosec // G115: a small answer.
			_, err = c.Write(b)
		}
		if err != nil {
			return
		}
	}
}

const millTopic = "orders"

func (m *mill) answer(node int32, req kmsg.Request) kmsg.Response {
	switch req := req.(type) {
	case *kmsg.ApiVersionsRequest:
		resp := req.ResponseKind().(*kmsg.ApiVersionsResponse)
		for _, key := range []kmsg.Key{
			kmsg.ListOffsets, kmsg.Metadata, kmsg.OffsetCommit, kmsg.OffsetFetch, kmsg.FindCoordinator,
			kmsg.JoinGroup, kmsg.Heartbeat, kmsg.LeaveGroup, kmsg.SyncGroup, kmsg.ApiVersions,
		} {
			resp.ApiKeys = append(resp.ApiKeys, kmsg.ApiVersionsResponseApiKey{ApiKey: int16(key), MaxVersion: kmsg.RequestForKey(int16(key)).MaxVersion()})
		}
		// The newest version of a fetch without tagged fields.
		resp.ApiKeys = append(resp.ApiKeys, kmsg.ApiVersionsResponseApiKey{ApiKey: int16(kmsg.Fetch), MaxVersion: 11})
		return resp
	case *kmsg.MetadataRequest:
		resp := req.ResponseKind().(*kmsg.MetadataResponse)
		for i := range m.brokers {
			resp.Brokers = append(resp.Brokers, kmsg.MetadataResponseBroker{NodeID: int32(i), Host: "127.0.0.1", Port: int32(9092 + i)})
		}
		for _, t := range req.Topics {
			topic := kmsg.NewMetadataResponseTopic()
			topic.Topic, topic.TopicID = t.Topic, idOf(*t.Topic)
			for i := range m.parts {
				part := kmsg.NewMetadataResponseTopicPartition()
				part.Partition, part.Leader = i, i%int32(m.brokers) //nolint:gosec // G115: a few brokers.
				topic.Partitions = append(topic.Partitions, part)
			}
			resp.Topics = append(resp.Topics, topic)
		}
		return resp
	case *kmsg.FindCoordinatorRequest:
		resp := req.ResponseKind().(*kmsg.FindCoordinatorResponse)
		resp.Coordinators = append(resp.Coordinators, kmsg.FindCoordinatorResponseCoordinator{Key: group})
		return resp
	case *kmsg.JoinGroupRequest:
		resp := req.ResponseKind().(*kmsg.JoinGroupResponse)
		resp.Generation, resp.MemberID, resp.LeaderID = 1, "member", "member"
		resp.Protocol = &req.Protocols[0].Name
		resp.Members = append(resp.Members, kmsg.JoinGroupResponseMember{MemberID: "member", ProtocolMetadata: req.Protocols[0].Metadata})
		return resp
	case *kmsg.SyncGroupRequest:
		resp := req.ResponseKind().(*kmsg.SyncGroupResponse)
		resp.MemberAssignment = req.GroupAssignment[0].MemberAssignment
		return resp
	case *kmsg.OffsetFetchRequest:
		resp := req.ResponseKind().(*kmsg.OffsetFetchResponse)
		words := note{id: idOf(millTopic), parts: m.parts, at: time.Now(), start: v1alpha1.EventStartEarliest}.String()
		t := kmsg.OffsetFetchResponseGroupTopic{Topic: millTopic}
		for i := range m.parts {
			t.Partitions = append(t.Partitions, kmsg.OffsetFetchResponseGroupTopicPartition{Partition: i, LeaderEpoch: -1, Metadata: &words})
		}
		resp.Groups = append(resp.Groups, kmsg.OffsetFetchResponseGroup{Group: group, Topics: []kmsg.OffsetFetchResponseGroupTopic{t}})
		return resp
	case *kmsg.OffsetCommitRequest:
		resp := req.ResponseKind().(*kmsg.OffsetCommitResponse)
		for _, t := range req.Topics {
			topic := kmsg.OffsetCommitResponseTopic{Topic: t.Topic}
			for _, p := range t.Partitions {
				topic.Partitions = append(topic.Partitions, kmsg.OffsetCommitResponseTopicPartition{Partition: p.Partition})
			}
			resp.Topics = append(resp.Topics, topic)
		}
		return resp
	case *kmsg.ListOffsetsRequest:
		resp := req.ResponseKind().(*kmsg.ListOffsetsResponse)
		for _, t := range req.Topics {
			topic := kmsg.ListOffsetsResponseTopic{Topic: t.Topic}
			for _, p := range t.Partitions {
				topic.Partitions = append(topic.Partitions, kmsg.ListOffsetsResponseTopicPartition{Partition: p.Partition, Offset: 1 << 62})
			}
			resp.Topics = append(resp.Topics, topic)
		}
		return resp
	case *kmsg.HeartbeatRequest, *kmsg.LeaveGroupRequest:
		return req.ResponseKind()
	default:
		m.t.Errorf("broker %d got a %s", node, kmsg.NameForKey(req.Key()))
		return req.ResponseKind()
	}
}

// fetch writes the answer to req: of each partition as much as it asks for, and of
// the first one at least a whole batch.
func (m *mill) fetch(c net.Conn, id []byte, req *kmsg.FetchRequest) error {
	be := binary.BigEndian
	t := req.Topics[0]
	sizes := make([]int, len(t.Partitions))
	left, all := int(req.MaxBytes), 0
	for i, p := range t.Partitions {
		size := min(left, int(p.PartitionMaxBytes))
		if i == 0 {
			size = max(size, len(m.batch))
		}
		sizes[i], left = size, max(0, left-size)
		all += size
	}
	const head, perPart = 4 + 4 + 2 + 4 + 4 + 2 + len(millTopic) + 4, 4 + 2 + 8 + 8 + 8 + 4 + 4 + 4
	b := be.AppendUint32(nil, uint32(head+len(sizes)*perPart+all)) //nolint:gosec // G115: a few MiB, as below.
	b = append(b, id...)
	b = be.AppendUint32(b, 0)                  // no wait
	b = be.AppendUint16(b, 0)                  // no error
	b = be.AppendUint32(b, 0)                  // no session
	b = append(b, 0, 0, 0, 1, 0, 6)            // one topic with a name of that length
	b = append(b, millTopic...)                //
	b = be.AppendUint32(b, uint32(len(sizes))) //nolint:gosec // G115: see above.
	for i, p := range t.Partitions {
		b = be.AppendUint32(b, uint32(p.Partition)) //nolint:gosec // G115: see above.
		b = be.AppendUint16(b, 0)
		b = be.AppendUint64(b, 1<<62)
		b = be.AppendUint64(b, 1<<62)
		b = be.AppendUint64(b, 0)
		b = be.AppendUint32(b, 0) // no transactions
		b = be.AppendUint32(b, 1<<32-1)
		b = be.AppendUint32(b, uint32(sizes[i])) //nolint:gosec // G115: see above.
		if _, err := c.Write(b); err != nil {
			return err
		}
		b = b[:0]
		first := p.FetchOffset / m.records * m.records
		for rest := sizes[i]; rest > 0; first += m.records {
			// The checksum does not count the offset.
			at := be.AppendUint64(nil, uint64(first)) //nolint:gosec // G115: a count.
			if _, err := c.Write(at[:min(8, rest)]); err != nil {
				return err
			}
			rest -= min(8, rest)
			for some := range slices.Chunk(m.batch[8:min(len(m.batch), 8+rest)], 64<<10) {
				m.look()
				if _, err := c.Write(some); err != nil {
					return err
				}
				rest -= len(some)
			}
		}
	}
	return nil
}

// TestMemory counts what a consumer holds while it reads from brokers that have more
// than it can take, and while Work has as much of it as it gets: never more than its
// room, and a bit that is the same for any of them.
func TestMemory(t *testing.T) {
	const (
		room = 8 << 20
		// beside is for the connections, the decompressor and the partitions.
		beside = 2 << 20
	)
	random := noiseOf(1, 6<<20)
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: a test has the same ones each time.
	noise := func(size int) string {
		from := r.IntN(len(random) - size)
		return string(random[from : from+size])
	}
	many := func(n int, f func() string) []string {
		all := make([]string, n)
		for i := range all {
			all[i] = f()
		}
		return all
	}
	for _, tc := range []struct {
		name    string
		brokers int
		parts   int32
		batch   entry
		// least is how much of its room the consumer makes use of.
		least int64
	}{
		{"small records of many partitions", 3, 60, entry{values: many(100, func() string { return noise(150) })}, room / 4},
		{"records as large as they can be", 3, 9, entry{values: []string{noise(5 << 20)}}, room / 2},
		{"one partition", 1, 1, entry{values: many(40, func() string { return noise(10_000) })}, room / 3},
		{"batches that become a thousand times as large", 3, 60, entry{values: many(4000, func() string { return strings.Repeat("0", 1000) }), codec: zstded}, room / 2},
		{"batches that become a hundred times as large", 2, 20, entry{values: many(20, func() string { return strings.Repeat("0", 100_000) }), codec: gzipped}, room / 2},
		{"large records in compressed batches", 3, 12, entry{values: many(4, func() string { return noise(500_000) }), codec: lz4ed}, room / 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &mill{t: t, brokers: tc.brokers, parts: tc.parts, batch: tc.batch.bytes(t), records: int64(len(tc.batch.values))}
				var (
					mu      sync.Mutex
					most    uint64
					samples int
					next    = make(chan struct{})
					got     int
				)
				live := func() uint64 {
					var s runtime.MemStats
					runtime.GC()
					runtime.ReadMemStats(&s)
					return s.HeapAlloc
				}
				// What a pool has is gone after the second one.
				_ = live()
				base := live()
				m.look = func() {
					mu.Lock()
					defer mu.Unlock()
					if samples++; samples%4 == 0 {
						most = max(most, live())
					}
				}
				c, err := OpenConsumer(ingress.Subscription{
					Connection: messaging.Connection{
						Addresses: []string{"127.0.0.1:9092"}, Dial: m.dial, ConnectTimeout: time.Second, HandshakeTimeout: time.Second,
						OnState: func(messaging.State) {}, Clock: clock.Real(), Rand: rand.NewPCG(1, 2),
					},
					Topics: []string{millTopic}, Group: group, Start: v1alpha1.EventStartEarliest, MaxFetchBytes: room,
					Work: func(_ context.Context, d *ingress.Delivery) bool {
						mu.Lock()
						got++
						wait := next
						mu.Unlock()
						<-wait
						runtime.KeepAlive(d)
						return true
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				for range 12 {
					time.Sleep(time.Second)
					synctest.Wait()
					mu.Lock()
					most = max(most, live())
					close(next)
					next = make(chan struct{})
					mu.Unlock()
				}
				mu.Lock()
				close(next)
				next = make(chan struct{})
				close(next)
				mu.Unlock()
				c.Close(t.Context())
				m.close()
				held := int64(most - base) //nolint:gosec // G115: a few MiB.
				t.Logf("%d records, and at most %d KiB in %d samples", got, held>>10, samples)
				if held > room+beside {
					t.Errorf("the consumer held %d bytes, want at most %d and %d beside them", held, room, beside)
				}
				if held < tc.least {
					t.Errorf("the consumer held at most %d bytes, want at least %d of its %d", held, tc.least, room)
				}
			})
		})
	}
}
