// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// together publishes messages so that they share a batch, as far as the client
// puts them in one: they wait while another message is under way.
func (r *rig) together(all ...*messaging.Message) []*sent {
	r.t.Helper()
	r.net.hush(true)
	before := r.publish(r.t.Context(), message(all[0].Topic, "before", "before"))
	time.Sleep(time.Millisecond)
	var under []*sent
	for _, m := range all {
		under = append(under, r.publish(r.t.Context(), m))
		time.Sleep(time.Microsecond)
	}
	r.net.hush(false)
	if err := before.end(); err != nil {
		r.t.Fatal(err)
	}
	for _, s := range under {
		_ = s.end()
	}
	return under
}

// produced is a batch of a produce request.
type produced struct {
	node    int32
	topic   string
	part    int32
	numbers numbers
	records int32
}

// watchBatches returns a function that gives the batches that the brokers got so
// far, in order.
func (r *rig) watchBatches() func() []produced {
	var all []produced
	r.watchRequests(kmsg.Produce, func(req kmsg.Request) {
		for _, t := range req.(*kmsg.ProduceRequest).Topics {
			for _, p := range t.Partitions {
				var b kmsg.RecordBatch
				if err := b.ReadFrom(p.Records); err != nil {
					r.t.Errorf("read a batch: %v", err)
				}
				all = append(all, produced{
					node: r.cluster.CurrentNode(), topic: t.Topic, part: p.Partition,
					numbers: numbers{b.ProducerID, b.ProducerEpoch, b.FirstSequence}, records: b.NumRecords,
				})
			}
		}
	})
	return func() []produced {
		r.settled()
		return all
	}
}

// TestBatches checks that messages that come while a request is under way go out
// together with the next one, which has one batch of each partition.
func TestBatches(t *testing.T) {
	bubble(t, 1, topics(2, "orders", "others"), func(t *testing.T, r *rig) {
		batches := r.watchBatches()
		r.open()
		var all []*messaging.Message
		for i := range 30 {
			all = append(all, message("orders", keyOf(i%2, 2), fmt.Sprint(i)), message("others", keyOf(0, 2), fmt.Sprint(i)))
		}
		for _, s := range r.together(all...) {
			if s.err != nil {
				t.Errorf("Publish = %v", s.err)
			}
		}
		got := batches()
		if len(got) != 4 || got[1].records != 15 && got[1].records != 30 {
			t.Errorf("the broker got the batches %+v, want the first message alone and then one for each partition", got)
		}
	})
}

// TestOnlyTheLargeMessageFails checks that a message that the topic has no room
// for costs the others of its batch nothing.
func TestOnlyTheLargeMessageFails(t *testing.T) {
	bubble(t, 1, nil, func(t *testing.T, r *rig) {
		if err := r.cluster.CreateTopic("orders", 1, map[string]string{"max.message.bytes": "1000"}); err != nil {
			t.Fatal(err)
		}
		batches := r.watchBatches()
		r.open()
		var all []*messaging.Message
		want := []string{"before"}
		for i := range 40 {
			value := fmt.Sprintf("%02d%s", i, strings.Repeat("x", 60))
			if i == 7 || i == 20 || i == 21 {
				value = strings.Repeat("large", 300)
			} else {
				want = append(want, value)
			}
			all = append(all, message("orders", "k", value))
		}
		for i, s := range r.together(all...) {
			if len(all[i].Value) < 1000 {
				if s.err != nil {
					t.Errorf("message %d: %v", i, s.err)
				}
				continue
			}
			r.failed(s, resilience.KindRefused, messaging.ReasonTooLarge)
		}
		if got := values(r.stored()); !slices.Equal(got, want) {
			t.Errorf("the topic has %.5q, want %.5q", got, want)
		}
		if n := len(batches()); n > 40 {
			t.Errorf("%d batches went out for 41 messages", n)
		}
	})
}

// TestOnlyTheInvalidMessageFails checks the same of a message that the broker
// finds invalid, whether the broker says which one it is or not.
func TestOnlyTheInvalidMessageFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version *kversion.Versions
	}{{"listed", kversion.Stable()}, {"not listed", kversion.V2_3_0()}} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, []kfake.Opt{kfake.MaxVersions(tc.version)}, func(t *testing.T, r *rig) {
				if err := r.cluster.CreateTopic("orders", 1, map[string]string{"cleanup.policy": "compact"}); err != nil {
					t.Fatal(err)
				}
				batches := r.watchBatches()
				r.open()
				var all []*messaging.Message
				want := []string{"before"}
				for i := range 64 {
					key := "k"
					if i == 5 || i == 6 || i == 63 {
						key = ""
					} else {
						want = append(want, fmt.Sprint(i))
					}
					all = append(all, message("orders", key, fmt.Sprint(i)))
				}
				for i, s := range r.together(all...) {
					if all[i].Key != nil {
						if s.err != nil {
							t.Errorf("message %d: %v", i, s.err)
						}
						continue
					}
					r.failed(s, resilience.KindRefused, messaging.ReasonInvalid)
				}
				if got := values(r.stored()); !slices.Equal(got, want) {
					t.Errorf("the topic has %q, want %q", got, want)
				}
				n := len(batches())
				if tc.name == "listed" && n != 3 {
					t.Errorf("%d batches went out, want the first message, the batch and what is left of it", n)
				}
				if n > 40 {
					t.Errorf("%d batches went out to find 3 of 64 messages", n)
				}
			})
		})
	}
}

// TestNumbers checks the numbers by which a broker tells a batch that it has: one
// producer and one sequence for each partition.
func TestNumbers(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		batches := r.watchBatches()
		r.open()
		for range 3 {
			r.together(message("orders", keyOf(0, 2), "a"), message("orders", keyOf(1, 2), "b"), message("orders", keyOf(0, 2), "c"))
		}
		next := map[int32]int32{}
		all := batches()
		for _, b := range all {
			if b.numbers.id != all[0].numbers.id || b.numbers.epoch != 0 || b.numbers.first != next[b.part] {
				t.Errorf("a batch for partition %d has the numbers %+v, want the first to be %d", b.part, b.numbers, next[b.part])
			}
			next[b.part] += b.records
		}
		if next[0]+next[1] != 12 {
			t.Errorf("the numbers end at %v, want 12 messages", next)
		}
	})
}

// TestSequenceBeginsAgain checks that the sequence goes on from zero after the
// largest number of the protocol.
func TestSequenceBeginsAgain(t *testing.T) {
	for _, tc := range []struct{ first, records, want int32 }{
		{0, 1, 1}, {math.MaxInt32 - 1, 1, math.MaxInt32}, {math.MaxInt32, 1, 0}, {math.MaxInt32 - 2, 10, 7},
	} {
		if got := (numbers{id: 1, first: tc.first}).after(int(tc.records)); got.first != tc.want {
			t.Errorf("%d records after %d = %d, want %d", tc.records, tc.first, got.first, tc.want)
		}
	}
	if got := noNumbers().after(3); got != noNumbers() {
		t.Errorf("the numbers of no producer became %+v", got)
	}
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		// The cluster takes any first number from a producer whose ID it does not
		// know for a partition that has records, as Kafka does.
		r.seed("orders")
		r.cluster.ControlKey(int16(kmsg.InitProducerID), func(req kmsg.Request) (kmsg.Response, error, bool) {
			resp := req.ResponseKind().(*kmsg.InitProducerIDResponse)
			resp.ProducerID = 4242
			return resp, nil, true
		})
		batches := r.watchBatches()
		r.open()
		r.settled()
		r.pub.mu.Lock()
		r.pub.id.begin.first = math.MaxInt32 - 3
		r.pub.mu.Unlock()
		for range 10 {
			r.must("orders", "", "v")
		}
		if got := batches(); len(got) != 10 || got[3].numbers.first != math.MaxInt32 || got[4].numbers.first != 0 || got[9].numbers.first != 5 {
			t.Errorf("the batches of 10 messages are %+v, want one each with numbers up to the largest and then from 0", got)
		}
	})
}

// TestGivenUpBatch checks that a partition begins a new sequence after a batch
// that the client gave up and that the broker may have or not.
func TestGivenUpBatch(t *testing.T) {
	for _, stored := range []bool{true, false} {
		t.Run(fmt.Sprintf("stored=%t", stored), func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.set.Repeats = 0
				r.set.RequestTimeout = 2 * time.Second
				batches := r.watchBatches()
				r.open()
				key, other := keyOf(0, 2), keyOf(1, 2)
				r.must("orders", key, "0")
				r.must("orders", other, "0")
				if stored {
					r.net.hush(true)
				} else {
					r.cluster.ControlKey(int16(kmsg.Produce), func(kmsg.Request) (kmsg.Response, error, bool) { return nil, nil, true })
				}
				r.failed(r.send("orders", key, "1"), resilience.KindTimeout, messaging.ReasonNone)
				r.net.hush(false)
				r.must("orders", key, "2")
				r.must("orders", other, "1")
				r.must("orders", key, "3")
				var got []string
				for _, b := range batches() {
					got = append(got, fmt.Sprintf("%d: %d/%d", b.part, b.numbers.epoch, b.numbers.first))
				}
				if want := []string{"0: 0/0", "1: 0/0", "0: 0/1", "0: 1/0", "1: 0/1", "0: 1/1"}; !slices.Equal(got, want) {
					t.Errorf("the batches have the epochs and sequences %q, want %q", got, want)
				}
			})
		})
	}
}

// TestBrokerForgotTheProducer checks that the client begins anew with a broker
// that does not expect its numbers.
func TestBrokerForgotTheProducer(t *testing.T) {
	for _, err := range []*kerr.Error{kerr.UnknownProducerID, kerr.OutOfOrderSequenceNumber, kerr.InvalidProducerEpoch} {
		t.Run(err.Message, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.set.Repeats = 0
				r.open()
				for i := range 5 {
					r.must("orders", "k", fmt.Sprint(i))
				}
				batches := r.watchBatches()
				r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Produce}, Err: err})
				if s := r.must("orders", "k", "5"); s.took != 0 {
					t.Errorf("the message took %v, want no pause", s.took)
				}
				r.must("orders", "k", "6")
				var got []string
				for _, b := range batches() {
					got = append(got, fmt.Sprintf("%d/%d", b.numbers.epoch, b.numbers.first))
				}
				if want := []string{"0/5", "1/0", "1/1"}; !slices.Equal(got, want) {
					t.Errorf("the batches have the epochs and sequences %q, want %q", got, want)
				}
				if got := values(r.stored()); !slices.Equal(got, []string{"0", "1", "2", "3", "4", "5", "6"}) {
					t.Errorf("the topic has %q", got)
				}
			})
		})
	}
}

// TestLastEpoch checks that the client asks for a new producer ID once the epochs
// of the one that it has are used up.
func TestLastEpoch(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "k", "v")
		r.pub.mu.Lock()
		first := r.pub.id.begin.id
		r.pub.id.begin.epoch = math.MaxInt16
		r.pub.restart(r.pub.topics["orders"].parts[0])
		r.pub.mu.Unlock()
		batches := r.watchBatches()
		r.must("orders", "k", "v")
		if got := batches(); len(got) != 1 || got[0].numbers.id == first || got[0].numbers.epoch != 0 || got[0].numbers.first != 0 {
			t.Errorf("the next batch has the numbers %+v, want those of a new producer", got)
		}
	})
}

// TestProducerIDCodes checks how messages end while no broker gives the client a
// producer ID.
func TestProducerIDCodes(t *testing.T) {
	for _, tc := range []struct {
		err    *kerr.Error
		reason messaging.Reason
		// refused says that the client fails the message at once and by itself for
		// a moment; else it goes on asking.
		refused bool
	}{
		{kerr.ClusterAuthorizationFailed, messaging.ReasonNotAllowed, true},
		{kerr.TransactionalIDAuthorizationFailed, messaging.ReasonNotAllowed, true},
		{kerr.UnsupportedVersion, messaging.ReasonUnsupported, true},
		{kerr.CoordinatorLoadInProgress, messaging.ReasonBusy, false},
		{kerr.CoordinatorNotAvailable, messaging.ReasonBusy, false},
		{kerr.UnknownServerError, messaging.ReasonBusy, false},
	} {
		t.Run(tc.err.Message, func(t *testing.T) {
			bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
				fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.InitProducerID}, TopLevel: true, Err: tc.err, Count: -1})
				r.open()
				for range 5 {
					s := r.send("orders", "k", "v")
					r.failed(s, resilience.KindRefused, tc.reason)
					if want := r.set.ConnectTimeout; tc.refused && s.took != 0 || !tc.refused && s.took != want {
						t.Errorf("the message took %v", s.took)
					}
				}
				if n := fault.Hits(); tc.refused && n > 2 || n > 60 {
					t.Errorf("the client asked %d times", n)
				}
				waits := r.publish(t.Context(), message("orders", "k", "v"))
				time.Sleep(time.Millisecond)
				fault.Remove()
				if err := waits.end(); !tc.refused && err != nil {
					t.Errorf("Publish = %v after the broker gave the ID", err)
				}
				time.Sleep(refusalAge)
				r.must("orders", "k", "v")
				r.wantStates("connected")
			})
		})
	}
}

// dethrone has the broker that gets the next batches store them, and lose their
// partitions to the broker called to before the others have confirmed that, which
// it answers with err. It never loses them for a negative number.
func (r *rig) dethrone(to int32, err *kerr.Error) {
	var begun atomic.Bool
	r.cluster.ControlKey(int16(kmsg.Produce), func(req kmsg.Request) (kmsg.Response, error, bool) {
		if begun.Swap(true) {
			return nil, nil, false
		}
		node, batches := r.cluster.CurrentNode(), *req.(*kmsg.ProduceRequest)
		var resp *kmsg.ProduceResponse
		r.cluster.SleepControl(func() {
			if resp = r.store(node, &batches); resp == nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
			for i := range resp.Topics {
				topic := &resp.Topics[i]
				for j := range topic.Partitions {
					part := &topic.Partitions[j]
					if part.ErrorCode != 0 {
						continue
					}
					part.ErrorCode = err.Code
					if to < 0 {
						continue
					}
					if err := r.cluster.MoveTopicPartition(topic.Topic, part.Partition, to); err != nil {
						r.t.Error(err)
					}
				}
			}
		})
		if resp == nil {
			return nil, errors.New("gone"), true
		}
		resp.SetVersion(req.GetVersion())
		return resp, nil, true
	})
}

// store gives the batches of req to node, past the client, and returns the
// answer, or nil where there is none.
func (r *rig) store(node int32, req *kmsg.ProduceRequest) *kmsg.ProduceResponse {
	newest := kversion.Stable()
	newest.SetMaxKeyVersion(int16(kmsg.Produce), namedTopics)
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(r.net.reach), kgo.DisableClientMetrics(), kgo.MaxVersions(newest))
	if err != nil {
		r.t.Error(err)
		return nil
	}
	defer cl.Close()
	resp, err := cl.Broker(int(node)).Request(r.t.Context(), req)
	if err != nil {
		r.t.Errorf("store a batch: %v", err)
		return nil
	}
	return resp.(*kmsg.ProduceResponse)
}

// TestLeaderLosesABatch checks that a message is stored once although its leader
// says that it does not lead the partition: it has stored the message and loses
// the partition to a replica that has it too. Other messages that came meanwhile
// change nothing.
func TestLeaderLosesABatch(t *testing.T) {
	for _, err := range []*kerr.Error{kerr.NotLeaderForPartition, kerr.UnknownTopicOrPartition} {
		t.Run(err.Message, func(t *testing.T) {
			bubble(t, 2, topics(1, "orders"), func(t *testing.T, r *rig) {
				r.set.Repeats = 0
				r.lead(0)
				r.open()
				r.must("orders", "k", "0")
				batches := r.watchBatches()
				r.dethrone(1, err)
				want := []string{"0"}
				var all []*sent
				for i := range 5 {
					want = append(want, fmt.Sprint(1+i))
					all = append(all, r.publish(t.Context(), message("orders", "k", want[1+i])))
					time.Sleep(time.Microsecond)
				}
				for i, s := range all {
					if err := s.end(); err != nil || s.receipt != (messaging.Receipt{Stored: true, Offset: int64(1 + i)}) {
						t.Errorf("message %d: Publish = %+v, %v, want offset %d", 1+i, s.receipt, err, 1+i)
					}
				}
				if got := values(r.stored()); !slices.Equal(got, want) {
					t.Errorf("the topic has %q, want %q", got, want)
				}
				for _, b := range batches() {
					if b.numbers.epoch != 0 {
						t.Errorf("a batch has the numbers %+v, want no new epoch", b.numbers)
					}
				}
			})
		})
	}
}

// TestLeaderLosesAnyPartition checks where a message for any partition goes when
// its leader says that it leads no more and nobody does for a while. With acks
// all it stays, since the leader may have stored it. With acks leader a leader
// that says so has stored nothing.
func TestLeaderLosesAnyPartition(t *testing.T) {
	for _, tc := range []struct {
		acks  v1alpha1.MessagingAcks
		stays bool
	}{{v1alpha1.MessagingAcksAll, true}, {v1alpha1.MessagingAcksLeader, false}} {
		t.Run(string(tc.acks), func(t *testing.T) {
			bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
				r.set.Acks = tc.acks
				r.open()
				r.must("orders", "", "first")
				var vacant atomic.Int32
				vacant.Store(-1)
				r.watchRequests(kmsg.Produce, func(req kmsg.Request) {
					vacant.CompareAndSwap(-1, req.(*kmsg.ProduceRequest).Topics[0].Partitions[0].Partition)
				})
				if tc.stays {
					r.dethrone(-1, kerr.NotLeaderForPartition)
				} else {
					r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Produce}, Err: kerr.NotLeaderForPartition})
				}
				var elected atomic.Bool
				end := r.leaders("orders", 3, func(part int32) int32 {
					if part == vacant.Load() && !elected.Load() {
						return noNode
					}
					return 0
				})
				s := r.publish(t.Context(), message("orders", "", "second"))
				time.Sleep(2 * time.Second)
				elected.Store(true)
				if err := s.end(); err != nil {
					t.Fatalf("Publish = %v", err)
				}
				if stayed := s.receipt.Partition == vacant.Load(); stayed != tc.stays || stayed != (s.took >= 2*time.Second) {
					t.Errorf("the message went to partition %d after %v, and %d lost its leader for 2s", s.receipt.Partition, s.took, vacant.Load())
				}
				end()
				got := values(r.stored())
				slices.Sort(got)
				if want := []string{"first", "second"}; !slices.Equal(got, want) {
					t.Errorf("the topic has %q, want %q", got, want)
				}
			})
		})
	}
}

// TestOrderAndDuplicates checks what idempotence promises while connections break
// and partitions move: of the messages with one key, those that arrive do so once
// and in the order of their Publish, and every confirmed one is where its receipt
// says.
func TestOrderAndDuplicates(t *testing.T) {
	for seed := range uint64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			bubble(t, 3, topics(4, "orders"), func(t *testing.T, r *rig) {
				r.set.Repeats = 3
				r.set.RequestTimeout = 2 * time.Second
				r.open()
				draw := rand.New(rand.NewPCG(seed, 7)) //nolint:gosec // G404: a test draws the same each time.
				type one struct {
					*sent
					key   string
					value string
				}
				var all []one
				for i := range 1500 {
					key := fmt.Sprint("key-", i%10)
					m := message("orders", key, fmt.Sprintf("%05d", i))
					all = append(all, one{r.publish(t.Context(), m), key, string(m.Value)})
					time.Sleep(time.Duration(1+draw.IntN(20)) * time.Millisecond)
					switch at := brokerAt(draw.IntN(3)); draw.IntN(60) {
					case 0:
						r.net.drop(at)
					case 1:
						r.net.cut(at, true)
						time.AfterFunc(time.Duration(draw.IntN(3000))*time.Millisecond, func() { r.net.cut(at, false) })
					case 2:
						r.net.hush(true)
						time.AfterFunc(time.Duration(draw.IntN(3000))*time.Millisecond, func() { r.net.hush(false) })
					case 3:
						if err := r.cluster.MoveTopicPartition("orders", draw.Int32N(4), draw.Int32N(3)); err != nil {
							t.Error(err)
						}
					case 4:
						// The answer alone is lost.
						r.net.hush(true)
						time.AfterFunc(time.Duration(draw.IntN(50))*time.Millisecond, func() {
							r.net.drop(at)
							r.net.hush(false)
						})
					case 5, 6, 7:
						r.dethrone(draw.Int32N(3), kerr.NotLeaderForPartition)
					}
				}
				confirmed := map[string]messaging.Receipt{}
				for _, s := range all {
					if s.end() == nil {
						confirmed[s.value] = s.receipt
					}
				}
				if len(confirmed) < len(all)/2 {
					t.Errorf("only %d of %d messages were confirmed", len(confirmed), len(all))
				}
				time.Sleep(time.Minute)
				last, seen := map[string]string{}, map[string]bool{}
				for _, x := range r.stored() {
					key, value := string(x.Key), string(x.Value)
					if seen[value] {
						t.Errorf("the message %s is there twice", value)
					}
					seen[value] = true
					if value < last[key] {
						t.Errorf("the message %s of %s comes after %s", value, key, last[key])
					}
					last[key] = value
					if at, ok := confirmed[value]; ok && at != (messaging.Receipt{Stored: true, Partition: x.Partition, Offset: x.Offset}) {
						t.Errorf("the receipt of %s is %+v, and it is at %d of partition %d", value, at, x.Offset, x.Partition)
					}
				}
				for value := range confirmed {
					if !seen[value] {
						t.Errorf("the confirmed message %s is not there", value)
					}
				}
			})
		})
	}
}

// TestLeaderMoves checks that a message follows its partition to another broker
// and that this uses up no repeat.
func TestLeaderMoves(t *testing.T) {
	bubble(t, 3, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.set.Repeats = 0
		r.open()
		for i := range 30 {
			r.lead(int32(i % 3))
			if s := r.must("orders", "k", fmt.Sprint(i)); s.took > time.Second {
				t.Errorf("message %d took %v", i, s.took)
			}
		}
	})
}

// TestCallerGoes checks that each way in which a message can wait ends when its
// caller goes, that the error says whether a broker has seen the message, and that
// nothing of it is left.
func TestCallerGoes(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.set.Acks = v1alpha1.MessagingAcksAll
		r.open()
		r.must("orders", "", "v")
		var refusals *kfake.FaultHandle
		for _, tc := range []struct {
			name    string
			topic   string
			prepare func()
			after   func()
			seen    bool
		}{
			{"a topic", "absent", func() {}, func() {}, false},
			{"its answer", "orders", func() { r.net.hush(true) }, func() { r.net.hush(false) }, true},
			{"its turn", "orders", func() {
				r.net.hush(true)
				r.publish(t.Context(), message("orders", "", "before"))
				r.settled()
			}, func() { r.net.hush(false) }, false},
			{"another try", "orders", func() {
				refusals = r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Produce}, Err: kerr.NotEnoughReplicas, Count: -1})
			}, func() { refusals.Remove() }, true},
			{"a broker", "orders", func() { r.net.cut("", true); r.settled() }, func() { r.net.cut("", false) }, false},
			{"a connection", "orders", func() { r.net.cut("", true); time.Sleep(time.Minute) }, func() { r.net.cut("", false) }, false},
		} {
			tc.prepare()
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			s := r.publish(ctx, message(tc.topic, "", "v"))
			<-s.ended
			if !errors.Is(s.err, context.DeadlineExceeded) || messaging.Reached(s.err) != tc.seen || s.took != 50*time.Millisecond {
				t.Errorf("waiting for %s, Publish = %v after %v, want the cause of its context at once, seen by a broker: %t", tc.name, s.err, s.took, tc.seen)
			}
			cancel()
			tc.after()
			<-s.released
			time.Sleep(time.Minute)
			r.must("orders", "", "v")
		}
		r.pub.mu.Lock()
		defer r.pub.mu.Unlock()
		if r.pub.under != 0 || len(r.pub.all) != 0 {
			t.Errorf("%d messages are still under way", len(r.pub.all))
		}
	})
}
