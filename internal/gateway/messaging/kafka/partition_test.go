// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestKeyHash checks that a key has the partition that Kafka's own clients give
// it: the remainder of its murmur2 hash without the sign. The first six hashes
// are known answers of the tests of Kafka's Java client.
func TestKeyHash(t *testing.T) {
	bubble(t, 1, append(topics(7, "few"), topics(100, "many")...), func(t *testing.T, r *rig) {
		r.open()
		for _, tc := range []struct {
			key       string
			hash      int32
			few, many int32
		}{
			{"21", -973932308, 3, 40},
			{"foobar", -790332482, 0, 66},
			{"a-little-bit-long-string", -985981536, 1, 12},
			{"a-little-bit-longer-string", -1486304829, 0, 19},
			{"lkjh234lh9fiuh90y23oiuhsafujhadof229phr9h19h89h8", -58897971, 3, 77},
			{"abc", 479470107, 4, 7},
			{"", 275646681, 2, 81},
			{"Größe", -255045697, 5, 51},
			{"\x00\xff\x80", -1788735621, 1, 27},
		} {
			for topic, want := range map[string]int32{"few": tc.few, "many": tc.many} {
				s := r.publish(t.Context(), &messaging.Message{Topic: topic, Key: []byte(tc.key), Value: []byte("v")})
				if err := s.end(); err != nil || s.receipt.Partition != want {
					t.Errorf("the key %q with the hash %d went to partition %d of %q, want %d (%v)", tc.key, tc.hash, s.receipt.Partition, topic, want, err)
				}
			}
		}
	})
}

// TestKeylessBatchByBatch checks that messages without a key share a batch, and
// that the batches are spread over the partitions.
func TestKeylessBatchByBatch(t *testing.T) {
	bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "first")
		const rounds, together = 60, 20
		batches := map[int32]int{}
		for range rounds {
			r.net.hush(true)
			alone := r.publish(t.Context(), message("orders", "", "alone"))
			time.Sleep(time.Millisecond)
			var all []*sent
			for range together {
				all = append(all, r.publish(t.Context(), message("orders", "", "together")))
				time.Sleep(time.Microsecond)
			}
			r.net.hush(false)
			_ = alone.end()
			for i, s := range all {
				if err := s.end(); err != nil {
					t.Fatal(err)
				}
				if first := all[0].receipt; s.receipt.Partition != first.Partition || s.receipt.Offset != first.Offset+int64(i) {
					t.Fatalf("message %d of a batch is at %+v, the first one at %+v", i, s.receipt, first)
				}
			}
			batches[all[0].receipt.Partition]++
			batches[alone.receipt.Partition]++
		}
		for part := range int32(3) {
			if n := batches[part]; n < 2*rounds/3/2 {
				t.Errorf("partition %d has %d of %d batches", part, n, 2*rounds)
			}
		}
	})
}

// TestRoundRobin checks that round-robin takes the partitions in turn, whatever
// the key.
func TestRoundRobin(t *testing.T) {
	bubble(t, 2, topics(3, "orders", "others"), func(t *testing.T, r *rig) {
		r.set.Partitioner = v1alpha1.MessagingPartitionerRoundRobin
		r.open()
		for i, key := range []string{"k", "k", "k", "k", "", "k", "", "x"} {
			if s := r.must("orders", key, "v"); s.receipt.Partition != int32(i%3) {
				t.Errorf("message %d is in partition %d, want %d", i, s.receipt.Partition, i%3)
			}
			if i == 3 {
				r.must("others", "k", "v")
			}
		}
	})
}

// TestAvoidsBrokersInTrouble checks that a message that any partition will do for
// waits for no broker that is away, throttles or leads nothing, and that one with
// a key waits for its own.
func TestAvoidsBrokersInTrouble(t *testing.T) {
	for _, partitioner := range []v1alpha1.MessagingPartitioner{v1alpha1.MessagingPartitionerKeyHash, v1alpha1.MessagingPartitionerRoundRobin} {
		t.Run(string(partitioner), func(t *testing.T) {
			bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
				r.set.Partitioner = partitioner
				r.lead(0, 1, 2)
				r.open()
				used := map[int32]bool{}
				for i := range 30 {
					used[r.must("orders", "", fmt.Sprint(i)).receipt.Partition] = true
				}
				if len(used) != 3 {
					t.Fatalf("the messages went to the partitions %v, want all three", used)
				}
				r.net.cut(brokerAt(1), true)
				r.settled()
				for i := range 60 {
					s := r.must("orders", "", fmt.Sprint(i))
					if s.receipt.Partition == 1 || s.took > 0 {
						t.Errorf("message %d went to partition %d after %v, want another one than 1 at once", i, s.receipt.Partition, s.took)
					}
					time.Sleep(time.Second)
				}
				if partitioner == v1alpha1.MessagingPartitionerKeyHash {
					s := r.send("orders", keyOf(1, 3), "v")
					r.failed(s, resilience.KindConnect, messaging.ReasonNone)
					if s.took != r.set.ConnectTimeout {
						t.Errorf("a message for a broker that is away took %v, want the connectTimeout of %v", s.took, r.set.ConnectTimeout)
					}
					r.must("orders", keyOf(0, 3), "v")
				}
				r.net.cut(brokerAt(1), false)
				time.Sleep(messaging.Reconnect().Most)
				clear(used)
				for i := range 30 {
					used[r.must("orders", "", fmt.Sprint(i)).receipt.Partition] = true
				}
				if !used[1] {
					t.Errorf("no message goes to the broker that is back")
				}
				r.wantStates("connected")
			})
		})
	}
}

// TestSilentBroker checks that a message that waits for a broker that does not
// answer a dial goes to another one where any partition will do, before its
// Publish gives up.
func TestSilentBroker(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.set.Partitioner = v1alpha1.MessagingPartitionerRoundRobin
		r.lead(0, 1)
		r.net.change(func() { r.net.silent[brokerAt(1)] = true })
		r.set.Addresses = []string{brokerAt(0)}
		r.open()
		for i := range 20 {
			s := r.must("orders", "", fmt.Sprint(i))
			if s.receipt.Partition != 0 || s.took > r.set.ConnectTimeout {
				t.Errorf("message %d went to partition %d after %v", i, s.receipt.Partition, s.took)
			}
		}
	})
}

// TestShortLivedConnections checks that a message waits for no pause that the
// client makes after connections that did not last, as soon as it can go out some
// other way: one without a key goes to another broker at once, and one with a key
// follows its partition.
func TestShortLivedConnections(t *testing.T) {
	bubble(t, 2, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, 1, 1)
		r.open()
		var sound atomic.Bool
		r.cluster.ControlKey(int16(kmsg.Produce), func(kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			if sound.Load() || r.cluster.CurrentNode() != 1 {
				return nil, nil, false
			}
			return nil, errors.New("gone"), true
		})
		r.until("a long pause", func() bool {
			_ = r.send("orders", keyOf(1, 3), "lost")
			r.pub.mu.Lock()
			defer r.pub.mu.Unlock()
			return time.Until(r.pub.senders[1].next) > r.set.ConnectTimeout
		})
		for i := range 20 {
			if s := r.must("orders", "", fmt.Sprint(i)); s.receipt.Partition != 0 || s.took > 0 {
				t.Errorf("message %d went to partition %d after %v, want 0 at once", i, s.receipt.Partition, s.took)
			}
		}
		// Partition 1 moves away from the broker, and then partition 0 to it, which has
		// become sound.
		r.lead(0, 0)
		if s := r.must("orders", keyOf(1, 3), "v"); s.took > askAgain().Most {
			t.Errorf("a message followed its partition to another broker after %v", s.took)
		}
		sound.Store(true)
		r.lead(1)
		if s := r.must("orders", keyOf(0, 3), "v"); s.took > askAgain().Most {
			t.Errorf("a message followed its partition to this broker after %v", s.took)
		}
		r.wantStates("connected")
	})
}

// TestConnectionEndsTooSoon checks that the messages that a request was under way
// for, or that waited behind it, do not wait for the next connection to that
// broker where they can go out some other way.
func TestConnectionEndsTooSoon(t *testing.T) {
	t.Run("another partition", func(t *testing.T) {
		bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
			r.set.Partitioner = v1alpha1.MessagingPartitionerRoundRobin
			r.lead(0, 1)
			r.open()
			r.connected()
			r.net.hush(true)
			var all []*sent
			for i := range 4 {
				all = append(all, r.publish(t.Context(), message("orders", "", fmt.Sprint(i))))
				r.settled()
			}
			r.net.drop(brokerAt(1))
			r.settled()
			r.net.hush(false)
			for i, want := range []int32{0, 1, 0, 0} {
				if err := all[i].end(); err != nil || all[i].receipt.Partition != want {
					t.Errorf("Publish of message %d = %+v, %v, want the partition %d", i, all[i].receipt, err, want)
				}
			}
			if least := messaging.Reconnect().Least; all[1].took < least || all[3].took >= least {
				t.Errorf("the message under way took %v and the one behind it %v, want the pause of %v for the first alone", all[1].took, all[3].took, least)
			}
		})
	})
	t.Run("another leader", func(t *testing.T) {
		bubble(t, 2, topics(1, "orders"), func(t *testing.T, r *rig) {
			r.lead(1)
			r.open()
			r.cluster.ControlKey(int16(kmsg.Produce), func(kmsg.Request) (kmsg.Response, error, bool) {
				r.lead(0)
				return nil, errors.New("gone"), true
			})
			if s := r.must("orders", "k", "v"); s.took >= messaging.Reconnect().Least {
				t.Errorf("the message followed its partition after %v", s.took)
			}
		})
	})
}

// TestMorePartitions checks that a topic in use gets the partitions that somebody
// adds to it, as in Kafka's own clients after five minutes at most.
func TestMorePartitions(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		key := keyOf(5, 6)
		r.must("orders", key, "v")
		req := kmsg.NewPtrCreatePartitionsRequest()
		topic := kmsg.NewCreatePartitionsRequestTopic()
		topic.Topic, topic.Count = "orders", 6
		req.Topics = append(req.Topics, topic)
		if resp := r.admin(req).(*kmsg.CreatePartitionsResponse); resp.Topics[0].ErrorCode != 0 {
			t.Fatalf("add partitions: %v", brokerError(resp.Topics[0].ErrorCode, resp.Topics[0].ErrorMessage))
		}
		if at := r.must("orders", key, "v").receipt; at.Partition != 0 {
			t.Errorf("the next message went to partition %d, before the client asked for the topic again", at.Partition)
		}
		// The first message after five minutes has the client ask, and does not wait
		// for the answer.
		r.use(topicAge + 2*time.Minute)
		if at := r.must("orders", key, "v").receipt; at.Partition != 5 {
			t.Errorf("after five minutes the key has partition %d, want 5", at.Partition)
		}
	})
}

// TestWithdrawn checks that a message whose caller has gone never goes out, where
// it waited for a broker or for its turn.
func TestWithdrawn(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "before")
		r.net.hush(true)
		first := r.publish(t.Context(), message("orders", "", "under way"))
		time.Sleep(time.Millisecond)
		gone := errors.New("the caller has gone")
		ctx, cancel := context.WithCancelCause(t.Context())
		waits := r.publish(ctx, message("orders", "", "waits for its turn"))
		time.Sleep(time.Millisecond)
		cancel(gone)
		if err := waits.end(); !errors.Is(err, gone) || messaging.Reached(err) {
			t.Errorf("Publish = %v, want the cause of its context for a message that no broker has", err)
		}
		r.net.hush(false)
		if err := first.end(); err != nil {
			t.Fatal(err)
		}
		r.net.cut("", true)
		r.settled()
		ctx, cancel = context.WithCancelCause(t.Context())
		waits = r.publish(ctx, message("orders", "", "waits for a broker"))
		time.Sleep(time.Second)
		cancel(gone)
		if err := waits.end(); !errors.Is(err, gone) || messaging.Reached(err) {
			t.Errorf("Publish = %v, want the cause of its context for a message that no broker has", err)
		}
		r.net.cut("", false)
		time.Sleep(time.Minute)
		r.must("orders", "", "after")
		if got, want := values(r.stored()), []string{"before", "under way", "after"}; !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
	})
}
