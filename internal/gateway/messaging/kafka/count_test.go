// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/internal/goroutine/goroutinetest"
)

// waiting waits until the consumer says that so many records wait.
func (n *node) waiting(want int64) {
	n.r.t.Helper()
	n.r.until(fmt.Sprintf("sure that %d records wait", want), func() bool {
		got, known := n.c.Lag()
		return known && got == want
	})
}

// unsure waits until the consumer does not know how many records wait, and returns how
// long that took.
func (n *node) unsure() time.Duration {
	n.r.t.Helper()
	began := time.Now()
	n.r.until("without a number of the records that wait", func() bool {
		_, known := n.c.Lag()
		return !known
	})
	return time.Since(began)
}

// pauses has Work pause at each record that it gets from now on.
func (n *node) pauses() {
	n.holds(func(j *job) bool {
		go j.Pause(true)
		return true
	})
}

// returns gives back the records that the consumer wants.
func (n *node) returns() {
	for _, j := range n.got() {
		if !j.wanted() && !j.ended {
			j.end(false)
		}
	}
}

// TestLagComesWithTheRecords checks that the number of the records that wait follows what
// comes and what Work is done with, for partitions of more than one leader, and that
// nobody asks a broker for it: every answer to a fetch has where the log ends.
func TestLagComesWithTheRecords(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, 1)
		r.put("orders", 0, "1", "2")
		n := r.join()
		n.connected()
		n.waiting(0)
		asked := r.counts(kmsg.ListOffsets)
		for i := range int32(20) {
			n.holds(all)
			r.put("orders", i%2, "a", "b", "c")
			n.waiting(3)
			n.frees()
			n.waiting(0)
			for range 60 {
				time.Sleep(time.Second)
				if got, known := n.c.Lag(); !known || got != 0 {
					t.Fatalf("Lag = %d, %t while no record waits", got, known)
				}
			}
		}
		if got := asked(); got != 0 {
			t.Errorf("the consumer asked %d times where a log ends", got)
		}
	})
}

// TestLagOfWhatStandsStill checks the number for partitions that nobody fetches from: the
// consumer asks each leader at a fixed pace, with one question for all of them, so that the
// number is never older than that.
func TestLagOfWhatStandsStill(t *testing.T) {
	const parts, leaders, minutes = 6, 2, 30
	for _, paused := range []bool{true, false} {
		t.Run(fmt.Sprintf("Work pauses: %t", paused), func(t *testing.T) {
			bubble(t, leaders, topics(parts, "orders"), func(t *testing.T, r *rig) {
				r.lead(0, 1, 0, 1, 0, 1)
				put := func(v string) {
					for part := range int32(parts) {
						r.put("orders", part, v)
					}
				}
				put("0")
				n := r.node()
				if n.holds(all); paused {
					n.pauses()
				}
				n.open()
				n.has(parts)
				// The fetches have said the number until Work had its records for a while.
				time.Sleep(2 * ingress.LagPace)
				var asks, named atomic.Int64
				r.watchRequests(kmsg.ListOffsets, func(req kmsg.Request) {
					asks.Add(1)
					for _, topic := range req.(*kmsg.ListOffsetsRequest).Topics {
						named.Add(int64(len(topic.Partitions)))
					}
				})
				began := time.Now()
				for i := range minutes {
					put(strconv.Itoa(i))
					time.Sleep(ingress.LagPace + time.Second)
					for range 48 {
						if got, known := n.c.Lag(); !known || got != int64(parts*(i+2)) {
							t.Fatalf("Lag = %d, %t after minute %d, want %d", got, known, i, parts*(i+2))
						}
						time.Sleep(time.Second)
					}
				}
				rounds := int64(time.Since(began) / ingress.LagPace)
				if got := asks.Load(); got < leaders*(rounds-1) || got > leaders*(rounds+1) {
					t.Errorf("the brokers got %d questions in %v, want about %d", got, time.Since(began), leaders*rounds)
				}
				if got := named.Load(); got != asks.Load()*parts/leaders {
					t.Errorf("%d questions were about %d partitions, want all of a leader in each", asks.Load(), got)
				}
				n.frees()
				n.waiting(0)
			})
		})
	}
}

// TestLagGetsTooOld checks that nobody hears a number that no leader has confirmed for two
// paces, whatever the leader does with the question. The records of other partitions come
// as before, the state has nothing of it, and the number is there again once the leader
// answers.
func TestLagGetsTooOld(t *testing.T) {
	for _, tc := range []struct {
		name  string
		begin func(r *rig) (end func())
	}{
		{"the leader refuses to say it", func(r *rig) func() {
			return r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Topic: "orders", Err: kerr.NotLeaderForPartition, Count: -1}).Remove
		}},
		{"the leader does not answer", func(r *rig) func() {
			over := make(chan struct{})
			r.cluster.ControlKey(int16(kmsg.ListOffsets), func(kmsg.Request) (kmsg.Response, error, bool) {
				r.cluster.KeepControl()
				return nil, nil, !isClosed(over)
			})
			return func() { close(over) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
				// The leader has no other questions of the Node to answer.
				other := r.cluster.CoordinatorFor(group)
				r.lead(1-other, other)
				n := r.node(func(s *ingress.Subscription) { s.Addresses = []string{brokerAt(int(other))} })
				stands := n.stops(0, true)
				r.put("orders", 0, "1", "2")
				n.open()
				stands()
				n.waiting(2)
				time.Sleep(time.Minute)
				end := tc.begin(r)
				if took := n.unsure(); took < ingress.LagAge-ingress.LagPace || took > ingress.LagAge+time.Second {
					t.Errorf("the consumer does not say the number any more after %v, want it within %v of the last answer", took, ingress.LagAge)
				}
				if all := n.c.Partitions(); len(all) != 2 || all[0].End != -1 || all[0].Next != 0 || all[1].End != 0 {
					t.Errorf("Partitions = %+v, want no end of the first one alone", all)
				}
				for i := range 20 {
					r.put("orders", 1, strconv.Itoa(i))
					n.has(i + 2)
					time.Sleep(15 * time.Second)
					if got, known := n.c.Lag(); known {
						t.Errorf("Lag = %d although nobody says where a log ends", got)
					}
				}
				r.put("orders", 0, "3")
				end()
				n.waiting(3)
				if states := n.told(); len(states) != 1 {
					t.Errorf("the states are %+v, want that the Node is connected, once", states)
				}
			})
		})
	}
}

// TestLagBesideASilentLeader checks that a leader which does not say where a log ends has
// one question at a time, and does not hold up the others.
func TestLagBesideASilentLeader(t *testing.T) {
	const silent = 1
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, silent)
		r.put("orders", 0, "1", "2")
		r.put("orders", 1, "1", "2")
		n := r.node()
		n.pauses()
		n.open()
		n.has(2)
		n.waiting(4)
		var asked atomic.Int64
		r.cluster.ControlKey(int16(kmsg.ListOffsets), func(kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			if r.cluster.CurrentNode() != silent {
				return nil, nil, false
			}
			asked.Add(1)
			return nil, nil, true
		})
		n.unsure()
		began, before := time.Now(), asked.Load()
		for range 30 {
			time.Sleep(10 * time.Second)
			if all := n.c.Partitions(); all[0].End != 2 || all[silent].End != -1 {
				t.Fatalf("Partitions = %+v, want the end of the first one", all)
			}
		}
		if got, most := asked.Load()-before, int64(time.Since(began)/n.c.net.patience())+1; got > most {
			t.Errorf("the silent leader got %d questions, want %d at most", got, most)
		}
	})
}

// TestLagOfAGroup checks that the numbers of the Nodes add up to what waits for their
// group, with no record counted twice at any time while partitions move, and none for a
// Node that is gone. One that has no partition has no record to wait for.
func TestLagOfAGroup(t *testing.T) {
	const parts, each = 2, 5
	bubble(t, 2, topics(parts, "orders"), func(t *testing.T, r *rig) {
		for part := range int32(parts) {
			r.put("orders", part, slices.Repeat([]string{"v"}, each)...)
		}
		var nodes []*node
		// shared waits until the Nodes have so many records each.
		shared := func(want ...int64) {
			t.Helper()
			r.until(fmt.Sprintf("sharing out %v records", want), func() bool {
				var all []int64
				var sum int64
				for _, n := range nodes {
					n.returns()
					if got, known := n.c.Lag(); known {
						all, sum = append(all, got), sum+got
					}
				}
				if sum > parts*each {
					t.Fatalf("the Nodes say that %v records wait, more than there are", all)
				}
				slices.Sort(all)
				return slices.Equal(all, want)
			})
		}
		join := func() *node {
			n := r.node()
			n.holds(all)
			nodes = append(nodes, n)
			n.open()
			return n
		}
		first := join()
		shared(parts * each)
		join()
		shared(each, each)
		join()
		shared(0, each, each)
		first.close(0)
		if got, known := first.c.Lag(); known || len(first.c.Partitions()) > 0 {
			t.Errorf("Lag = %d and Partitions = %+v of a Node that is gone", got, first.c.Partitions())
		}
		shared(each, each)
		nodes[1].close(0)
		shared(parts * each)
	})
}

// TestLagWithoutABroker checks that the number is gone once no broker answers, and that it
// is the one of then once they are back.
func TestLagWithoutABroker(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		n := r.node()
		n.holds(all)
		n.net.cut("", true)
		n.open()
		n.down(resilience.KindConnect, messaging.ReasonNone)
		if got, known := n.c.Lag(); known {
			t.Errorf("Lag = %d of a cluster that the Node has never seen", got)
		}
		n.net.cut("", false)
		r.put("orders", 0, "1", "2")
		n.waiting(2)
		n.net.cut("", true)
		n.down(resilience.KindConnect, messaging.ReasonNone)
		for range 60 {
			if got, known := n.c.Lag(); known {
				t.Fatalf("Lag = %d while no broker answers", got)
			}
			time.Sleep(time.Second)
		}
		r.put("orders", 1, "1")
		n.net.cut("", false)
		n.connected()
		n.waiting(3)
	})
}

// TestLagWithoutALeader checks that a partition whose leader is away leaves no number once
// that is too old, though the other leaders answer.
func TestLagWithoutALeader(t *testing.T) {
	bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, 1, 2)
		gone := (r.cluster.CoordinatorFor(group) + 1) % 3
		n := r.join()
		n.connected()
		n.waiting(0)
		n.net.cut(brokerAt(int(gone)), true)
		r.put("orders", gone, "a", "b")
		if took := n.unsure(); took > ingress.LagAge+time.Second {
			t.Errorf("the consumer says the number for %v, want %v at most", took, ingress.LagAge)
		}
		for part, p := range n.c.Partitions() {
			if (p.End == -1) != (part == int(gone)) {
				t.Errorf("partition %d ends at %d", part, p.End)
			}
		}
		n.holds(all)
		n.net.cut(brokerAt(int(gone)), false)
		n.waiting(2)
	})
}

// TestLagOfATopicMadeAgain checks that a topic which somebody deletes takes its number
// with it, and that the one of the new topic has nothing of that.
func TestLagOfATopicMadeAgain(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "1", "2", "3", "4", "5")
		n := r.join()
		n.has(5)
		n.waiting(0)
		n.holds(all)
		if err := r.cluster.DeleteTopic("orders"); err != nil {
			t.Fatal(err)
		}
		n.unsure()
		time.Sleep(time.Minute)
		if got, known := n.c.Lag(); known {
			t.Errorf("Lag = %d of a topic that is gone", got)
		}
		if err := r.cluster.CreateTopic("orders", 1, nil); err != nil {
			t.Fatal(err)
		}
		r.write = nil // It knows the old one.
		r.put("orders", 0, "a", "b")
		n.waiting(2)
		if got := n.c.Partitions(); len(got) != 1 || got[0].Next != 0 || got[0].End != 2 {
			t.Errorf("Partitions = %+v, want the new one from its first record", got)
		}
	})
}

// TestLagCountsOffsets checks that the number is the one of Kafka's own tools, the
// distance to the end of the log: with the records of an open transaction, which Work does
// not get yet, and without those that the log has lost at its front.
func TestLagCountsOffsets(t *testing.T) {
	t.Run("an open transaction", func(t *testing.T) {
		bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
			n := r.join()
			n.connected()
			n.waiting(0)
			cl := r.writer(kgo.TransactionalID("a writer"))
			if err := cl.BeginTransaction(); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if err := cl.ProduceSync(t.Context(), &kgo.Record{Topic: "orders", Value: []byte("v")}).FirstErr(); err != nil {
					t.Fatal(err)
				}
			}
			n.waiting(3)
			if got := n.got(); len(got) > 0 {
				t.Errorf("Work got %q of an open transaction", texts(got))
			}
			if err := cl.EndTransaction(t.Context(), kgo.TryAbort); err != nil {
				t.Fatal(err)
			}
			n.waiting(0)
		})
	})
	t.Run("a log without its front", func(t *testing.T) {
		bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
			r.put("orders", 0, "0")
			n := r.join()
			n.connected()
			r.through("orders")
			n.close(0)
			r.put("orders", 0, "1", "2", "3", "4")
			if err := r.cluster.DeleteRecords("orders", 0, 3); err != nil {
				t.Fatal(err)
			}
			n = r.node()
			n.holds(all)
			n.open()
			n.waiting(2)
			if got := n.c.Partitions(); got[0].Next != 3 || got[0].End != 5 {
				t.Errorf("Partitions = %+v, want the first record that there is", got)
			}
		})
	})
}

// TestPartitionsThatStandStill checks what the consumer says of a partition whose records
// it cannot get: why, since when, and from which offset. Nothing is in the way of the other
// partition, and nothing once it is over.
func TestPartitionsThatStandStill(t *testing.T) {
	const stands = 1
	fault := func(code *kerr.Error) func(r *rig, n *node, leader int32) func() {
		return func(r *rig, _ *node, _ int32) func() {
			f := kfake.Fault{Keys: []kmsg.Key{kmsg.Fetch}, Topic: "orders", Partitions: []int32{stands}, Err: code, Count: -1}
			return r.cluster.Fault(f).Remove
		}
	}
	for _, tc := range []struct {
		name  string
		begin func(r *rig, n *node, leader int32) (end func())
		kind  resilience.Kind
		why   messaging.Reason
		// after is how long the consumer waits whether it passes.
		after time.Duration
	}{
		{"its leader does not let the Node read it", fault(kerr.TopicAuthorizationFailed), resilience.KindRefused, messaging.ReasonNotReadable, 0},
		{"its leader says that the log is damaged", fault(kerr.CorruptMessage), resilience.KindRefused, messaging.ReasonDamaged, 0},
		{"a batch does not fit", func(r *rig, _ *node, _ int32) func() {
			r.put("orders", stands, string(make([]byte, 900<<10)))
			return func() {
				if err := r.cluster.DeleteRecords("orders", stands, 3); err != nil {
					r.t.Fatal(err)
				}
			}
		}, resilience.KindRefused, messaging.ReasonBatch, 0},
		{"its broker does not lead it", fault(kerr.NotLeaderForPartition), resilience.KindRefused, messaging.ReasonBusy, electionTime},
		{"its leader is away", func(_ *rig, n *node, leader int32) func() {
			n.net.cut(brokerAt(int(leader)), true)
			return func() { n.net.cut(brokerAt(int(leader)), false) }
		}, resilience.KindConnect, messaging.ReasonNone, electionTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
				keeps := r.cluster.CoordinatorFor(group)
				r.lead(keeps, 1-keeps)
				r.put("orders", 0, "a")
				r.put("orders", stands, "a", "b")
				n := r.join()
				n.connected()
				r.through("orders")
				began := time.Now()
				end := tc.begin(r, n, 1-keeps)
				var at ingress.Partition
				r.until("sure that the partition stands still", func() bool {
					at = n.c.Partitions()[stands]
					return at.Stopped != nil
				})
				if took := time.Since(began); took < tc.after || took > tc.after+5*time.Second {
					t.Errorf("the consumer says so after %v, want about %v", took, tc.after)
				}
				if at.Stopped.Kind != tc.kind || at.Stopped.Reason != tc.why || at.Next != 2 || at.Offset != 2 ||
					at.Since.Before(began) || at.Since.After(began.Add(5*time.Second)) {
					t.Errorf("Partitions = %+v, want that it stands still at 2 for %v %v since %v", at, tc.kind, tc.why, began)
				}
				if other := n.c.Partitions()[0]; other.Stopped != nil || other.Offset != -1 || !other.Since.IsZero() {
					t.Errorf("the other partition is %+v, want nothing in its way", other)
				}
				end()
				r.put("orders", stands, "c")
				r.until("past it", func() bool { return n.c.Partitions()[stands].Stopped == nil })
				n.has(4)
			})
		})
	}
	t.Run("the group does not take its position", func(t *testing.T) {
		bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
			f := kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Topic: "orders", Partitions: []int32{stands}, Err: kerr.TopicAuthorizationFailed, Count: -1}
			refuses := r.cluster.Fault(f)
			r.put("orders", 0, "a")
			r.put("orders", stands, "a")
			n := r.join(latest)
			r.until("sure that the partition stands still", func() bool {
				all := n.c.Partitions()
				return len(all) == 2 && all[stands].Stopped != nil
			})
			if at := n.c.Partitions()[stands]; at.Stopped.Reason != messaging.ReasonNotReadable {
				t.Errorf("Partitions = %+v, want that the group refuses it", at)
			}
			refuses.Remove()
			r.until("past it", func() bool { return n.c.Partitions()[stands].Stopped == nil })
		})
	})
	t.Run("Work pauses", func(t *testing.T) {
		bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
			r.put("orders", 0, "a", "b", "c")
			n := r.node()
			n.holds(func(j *job) bool { return string(j.Value) == "b" })
			n.open()
			n.has(2)[1].Pause(true)
			time.Sleep(time.Minute)
			want := ingress.Partition{Topic: "orders", Next: 1, End: 3, Offset: -1}
			if all := n.c.Partitions(); len(all) != 1 || all[0] != want {
				t.Errorf("Partitions = %+v, want %+v", all, want)
			}
		})
	})
}

// TestPanicOfTheCount checks a panic of the goroutines that ask where the logs end: the
// consumer begins anew, goes on where the group is, and knows the number again.
func TestPanicOfTheCount(t *testing.T) {
	for _, in := range []string{"(*consumer).uncounted(", "(*consumer).counted("} {
		t.Run(in, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.falls = true
				r.put("orders", 0, "a", "b")
				n := r.node(func(s *ingress.Subscription) {
					s.Clock = goroutinetest.OnUse(clock.Real(), goroutinetest.PanicIn(in))
				})
				stands := n.stops(0, true)
				n.open()
				stands()
				n.fallen()
				r.put("orders", 1, "c")
				n.has(2)
				n.connected()
				n.waiting(2)
				n.frees()
				n.waiting(0)
				r.through("orders")
				n.panics.Once(t, n.told(), n.logged())
			})
		})
	}
}

// TestLagOfStrangeAnswers checks that the number is none that cannot be, whatever a broker
// says of the ends of its logs.
func TestLagOfStrangeAnswers(t *testing.T) {
	b := newBare(t, 1<<20, 3, "orders")
	says := func(first, second, third int64) {
		t.Helper()
		b.gets(slice{topic: "orders", part: 0, end: first}, slice{topic: "orders", part: 1, end: second}, slice{topic: "orders", part: 2, end: third})
	}
	wants := func(want int64, known bool) {
		t.Helper()
		if got, ok := b.Lag(); got != want || ok != known {
			t.Errorf("Lag = %d, %t, want %d, %t", got, ok, want, known)
		}
	}
	wants(0, false)
	says(7, 8, 9)
	wants(24, true)
	// The sum is no number below zero.
	says(math.MaxInt64, math.MaxInt64, 1)
	wants(math.MaxInt64, true)
	// A broker that does not know it says -1, and what it said before counts.
	says(5, -1, -1)
	wants(math.MaxInt64, true)
	says(5, 6, 7)
	b.lane(1).pass(100) // The log of a new leader ends before what the consumer has read.
	wants(12, true)
	b.clk.Advance(ingress.LagAge)
	wants(12, true)
	b.clk.Advance(1)
	wants(0, false)
}
