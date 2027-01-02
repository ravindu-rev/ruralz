// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"slices"
	"sync/atomic"
	"testing"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
)

// inPlace has the function that f returns answer the requests of one kind in place of the
// brokers, which do so themselves where that returns nil.
func inPlace(key kmsg.Key, f func(r *rig) func(req kmsg.Request) kmsg.Response) harm {
	return harm{key: key, one: true, begin: func(r *rig) (func() int, func()) {
		var (
			hits   atomic.Int64
			over   atomic.Bool
			answer = f(r)
		)
		r.cluster.ControlKey(int16(key), func(req kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			if over.Load() {
				return nil, nil, false
			}
			resp := answer(req)
			if resp == nil {
				return nil, nil, false
			}
			hits.Add(1)
			return resp, nil, true
		})
		return func() int { return int(hits.Load()) }, func() { over.Store(true) }
	}}
}

// topicSaid is a topic in an answer about the cluster.
type topicSaid = kmsg.MetadataResponseTopic

// topicsSaid has the brokers tell of their topics as they are, but what change makes of
// "orders". Where that returns false they leave the topic out.
func topicsSaid(change func(t *topicSaid) bool) harm {
	return inPlace(kmsg.Metadata, func(r *rig) func(req kmsg.Request) kmsg.Response {
		say := r.says(change)
		return func(req kmsg.Request) kmsg.Response {
			if len(req.(*kmsg.MetadataRequest).Topics) == 0 {
				return nil
			}
			return say(req)
		}
	})
}

// says returns a function that answers a question about the topics "orders" and "bills"
// as the brokers would do it now, but what change makes of "orders".
func (r *rig) says(change func(t *topicSaid) bool) func(req kmsg.Request) kmsg.Response {
	known := map[string]topicSaid{}
	for _, name := range []string{"orders", "bills"} {
		info := r.cluster.TopicInfo(name)
		if info == nil {
			continue
		}
		t := kmsg.NewMetadataResponseTopic()
		t.Topic, t.TopicID = kmsg.StringPtr(name), info.TopicID
		for _, p := range r.cluster.PartitionInfos(name) {
			part := kmsg.NewMetadataResponseTopicPartition()
			part.Partition, part.Leader, part.LeaderEpoch = p.Partition, p.Leader, p.Epoch
			t.Partitions = append(t.Partitions, part)
		}
		known[name] = t
	}
	brokers := len(r.set.Addresses)
	return func(req kmsg.Request) kmsg.Response {
		resp := req.ResponseKind().(*kmsg.MetadataResponse)
		for i := range brokers {
			b := kmsg.NewMetadataResponseBroker()
			b.NodeID, b.Host, b.Port = int32(i), "127.0.0.1", int32(9092+i)
			resp.Brokers = append(resp.Brokers, b)
		}
		for _, q := range req.(*kmsg.MetadataRequest).Topics {
			t, ok := known[*q.Topic]
			if !ok {
				t = kmsg.NewMetadataResponseTopic()
				t.Topic, t.ErrorCode = q.Topic, kerr.UnknownTopicOrPartition.Code
			}
			t.Partitions = slices.Clone(t.Partitions)
			if *q.Topic != "orders" || change(&t) {
				resp.Topics = append(resp.Topics, t)
			}
		}
		return resp
	}
}

// positionsSaid has the group say that it has no positions, but what change makes of its
// answer about the topic "orders".
func positionsSaid(change func(t *kmsg.OffsetFetchResponseGroupTopic)) harm {
	return inPlace(kmsg.OffsetFetch, func(*rig) func(req kmsg.Request) kmsg.Response {
		return func(req kmsg.Request) kmsg.Response { return positionsOf(req, change) }
	})
}

func positionsOf(req kmsg.Request, change func(t *kmsg.OffsetFetchResponseGroupTopic)) kmsg.Response {
	resp := req.ResponseKind().(*kmsg.OffsetFetchResponse)
	g := kmsg.NewOffsetFetchResponseGroup()
	g.Group = group
	for _, q := range req.(*kmsg.OffsetFetchRequest).Groups[0].Topics {
		t := kmsg.NewOffsetFetchResponseGroupTopic()
		t.Topic = q.Topic
		for _, part := range q.Partitions {
			t.Partitions = append(t.Partitions, positionSaid(part, -1))
		}
		if t.Topic == "orders" {
			change(&t)
		}
		g.Topics = append(g.Topics, t)
	}
	resp.Groups = append(resp.Groups, g)
	return resp
}

func positionSaid(part int32, offset int64) kmsg.OffsetFetchResponseGroupTopicPartition {
	p := kmsg.NewOffsetFetchResponseGroupTopicPartition()
	p.Partition, p.Offset = part, offset
	return p
}

// noRecords returns the answer to a fetch of a broker that has no records.
func noRecords(req kmsg.Request) *kmsg.FetchResponse {
	resp := req.ResponseKind().(*kmsg.FetchResponse)
	for _, q := range req.(*kmsg.FetchRequest).Topics {
		t := kmsg.NewFetchResponseTopic()
		t.Topic, t.TopicID = q.Topic, q.TopicID
		for _, p := range q.Partitions {
			part := kmsg.NewFetchResponseTopicPartition()
			part.Partition = p.Partition
			t.Partitions = append(t.Partitions, part)
		}
		resp.Topics = append(resp.Topics, t)
	}
	return resp
}

// TestFetchLeavesPartitionsOut checks that a broker may leave those partitions out of the
// answer to a fetch for which it has no room there, but not the first one.
func TestFetchLeavesPartitionsOut(t *testing.T) {
	b := newBare(t, 1<<20, 3, "orders")
	record := func(part int32) slice {
		return slice{topic: "orders", part: part, data: entry{values: []string{"a"}}.bytes(t)}
	}
	trouble := func(want ...bool) {
		t.Helper()
		for part := range int32(3) {
			why := b.lane(part).trouble.why
			if got := why != nil; got != want[part] || got && why.Reason != messaging.ReasonBusy {
				t.Errorf("partition %d has the trouble %v, want one: %t", part, why, want[part])
			}
		}
	}
	b.gets(record(0))
	trouble(false, false, false)
	b.gets(record(2)) // Partition 1 has waited longest.
	trouble(false, true, false)
	if got := b.seen; !slices.Equal(got, []string{"orders/0/0", "orders/2/0"}) {
		t.Errorf("Work got %q", got)
	}
	b.balanced("then")
}

// TestStrangeAnswers checks what becomes of a source when the brokers leave something out
// of their answers, or say what nobody has asked for or what cannot be, as TestConsumerCodes
// does for the error codes.
func TestStrangeAnswers(t *testing.T) {
	// lacks has the brokers leave a partition out of their answers of one kind.
	lacks := func(key kmsg.Key, without func(req kmsg.Request) kmsg.Response) harm {
		return inPlace(key, func(*rig) func(req kmsg.Request) kmsg.Response { return without })
	}
	// all is for an answer that stops the other topic as well.
	all := func(x harm) harm {
		x.one = false
		return x
	}
	joins := func(x harm) harm {
		x.one, x.joins = false, true
		return x
	}
	known := func(change func(t *topicSaid)) harm {
		return topicsSaid(func(t *topicSaid) bool {
			change(t)
			return true
		})
	}
	for _, tc := range []struct {
		name    string
		harm    harm
		want    reaction
		reading bool
		then    func(r *rig)
	}{
		{
			name: "a coordinator that is no broker of the cluster", want: moved(),
			harm: all(lacks(kmsg.FindCoordinator, func(req kmsg.Request) kmsg.Response {
				resp := req.ResponseKind().(*kmsg.FindCoordinatorResponse)
				at := kmsg.NewFindCoordinatorResponseCoordinator()
				at.Key, at.NodeID, at.Host, at.Port = group, 9, "127.0.0.1", 9999
				resp.Coordinators = append(resp.Coordinators, at)
				return resp
			})),
		},
		{
			name: "a group with another way to share out", want: atOnce(messaging.ReasonConsumer),
			harm: joins(lacks(kmsg.JoinGroup, func(req kmsg.Request) kmsg.Response {
				resp := req.ResponseKind().(*kmsg.JoinGroupResponse)
				resp.Generation, resp.MemberID, resp.LeaderID = 1, "this one", "another one"
				resp.ProtocolType, resp.Protocol = kmsg.StringPtr(protocolType), kmsg.StringPtr(kgo.RangeBalancer().ProtocolName())
				return resp
			})),
		},
		{
			name: "positions without one of a partition", want: moved(),
			harm: positionsSaid(func(t *kmsg.OffsetFetchResponseGroupTopic) { t.Partitions = t.Partitions[:1] }),
		},
		{
			name: "positions that nobody has asked for",
			harm: positionsSaid(func(t *kmsg.OffsetFetchResponseGroupTopic) {
				t.Partitions = append(t.Partitions, positionSaid(-1, 1), positionSaid(2, 1), positionSaid(1000, 1))
			}),
		},
		{
			name: "a code for all at one partition", want: lasting(),
			harm: all(positionsSaid(func(t *kmsg.OffsetFetchResponseGroupTopic) {
				t.Partitions[1].ErrorCode = kerr.CoordinatorLoadInProgress.Code
			})),
		},
		{
			name: "a commit without one of a topic", want: moved(), reading: true,
			harm: lacks(kmsg.OffsetCommit, func(req kmsg.Request) kmsg.Response {
				resp := req.ResponseKind().(*kmsg.OffsetCommitResponse)
				for _, q := range req.(*kmsg.OffsetCommitRequest).Topics {
					if q.Topic == "orders" {
						continue
					}
					t := kmsg.NewOffsetCommitResponseTopic()
					t.Topic = q.Topic
					for _, p := range q.Partitions {
						part := kmsg.NewOffsetCommitResponseTopicPartition()
						part.Partition = p.Partition
						t.Partitions = append(t.Partitions, part)
					}
					resp.Topics = append(resp.Topics, t)
				}
				return resp
			}),
		},
		{
			name: "offsets without one of a topic", want: lasting(),
			harm: lacks(kmsg.ListOffsets, func(req kmsg.Request) kmsg.Response {
				resp := req.ResponseKind().(*kmsg.ListOffsetsResponse)
				for _, q := range req.(*kmsg.ListOffsetsRequest).Topics {
					if q.Topic == "orders" {
						continue
					}
					t := kmsg.NewListOffsetsResponseTopic()
					t.Topic = q.Topic
					for _, p := range q.Partitions {
						part := kmsg.NewListOffsetsResponseTopicPartition()
						part.Partition, part.Offset = p.Partition, 0
						t.Partitions = append(t.Partitions, part)
					}
					resp.Topics = append(resp.Topics, t)
				}
				return resp
			}),
		},
		{
			name: "the end of an epoch without one of a topic", want: lasting(), reading: true,
			harm: lacks(kmsg.OffsetForLeaderEpoch, func(req kmsg.Request) kmsg.Response { return req.ResponseKind() }),
			then: func(r *rig) { r.lead(1, 0) },
		},
		{
			name: "the ends of epochs that nobody has asked for", reading: true,
			harm: lacks(kmsg.OffsetForLeaderEpoch, func(req kmsg.Request) kmsg.Response {
				resp := req.ResponseKind().(*kmsg.OffsetForLeaderEpochResponse)
				for _, q := range req.(*kmsg.OffsetForLeaderEpochRequest).Topics {
					t := kmsg.NewOffsetForLeaderEpochResponseTopic()
					t.Topic = q.Topic
					for _, p := range q.Partitions {
						// The broker does not know that epoch.
						part := kmsg.NewOffsetForLeaderEpochResponseTopicPartition()
						part.Partition, part.LeaderEpoch, part.EndOffset = p.Partition, -1, -1
						t.Partitions = append(t.Partitions, part)
					}
					for _, other := range []int32{-1, 2, 1000, q.Partitions[0].Partition} {
						part := kmsg.NewOffsetForLeaderEpochResponseTopicPartition()
						part.Partition = other
						t.Partitions = append(t.Partitions, part)
					}
					resp.Topics = append(resp.Topics, t)
				}
				return resp
			}),
			then: func(r *rig) { r.lead(1, 0) },
		},
		{
			name: "records without any of a partition", want: lasting(), reading: true,
			harm: all(lacks(kmsg.Fetch, func(req kmsg.Request) kmsg.Response { return req.ResponseKind() })),
		},
		{
			name: "no records, and at once", reading: true,
			harm: all(lacks(kmsg.Fetch, func(req kmsg.Request) kmsg.Response { return noRecords(req) })),
		},
		{name: "topics without one of them", want: lasting(), harm: topicsSaid(func(*topicSaid) bool { return false })},
		{name: "topics without one that the Node reads", want: lasting(), reading: true, harm: topicsSaid(func(*topicSaid) bool { return false })},
		{name: "a topic without partitions", want: lasting(), harm: known(func(t *topicSaid) { t.Partitions = nil })},
		{name: "a partition twice", want: lasting(), harm: known(func(t *topicSaid) { t.Partitions[1].Partition = 0 })},
		{name: "a partition twice in a topic that the Node reads", reading: true, harm: known(func(t *topicSaid) { t.Partitions[1].Partition = 0 })},
		{name: "a partition with a number less than zero", want: lasting(), harm: known(func(t *topicSaid) { t.Partitions[0].Partition = -1 })},
		{name: "a partition with too large a number", want: lasting(), harm: known(func(t *topicSaid) { t.Partitions[1].Partition = 2 })},
		{name: "a partition without a leader", want: lasting(), harm: known(func(t *topicSaid) { t.Partitions[1].Leader = noNode })},
		{
			name: "a partition that the Node reads without a leader", want: lasting(), reading: true,
			harm: known(func(t *topicSaid) {
				t.Partitions[1].Leader, t.Partitions[1].ErrorCode = noNode, kerr.LeaderNotAvailable.Code
			}),
		},
		{name: "a leader that is no broker of the cluster", want: lasting(), reading: true, harm: known(func(t *topicSaid) { t.Partitions[1].Leader = 9 })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders", "bills"), func(_ *testing.T, r *rig) {
				r.reacts(tc.harm, tc.want, tc.reading, tc.then)
			})
		})
	}
}
