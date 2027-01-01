// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
)

// first returns a function that tells the first position that the group had in each
// partition, as the cluster had it with one of its requests.
func (r *rig) first() func() map[string]int64 {
	var mu sync.Mutex
	all := map[string]int64{}
	look := func() {
		at := r.commits()
		mu.Lock()
		defer mu.Unlock()
		for spot, offset := range at {
			if _, ok := all[spot]; !ok {
				all[spot] = offset
			}
		}
	}
	r.cluster.Fault(kfake.Fault{Observe: true, Count: -1, When: func(kmsg.Request) bool {
		look()
		return true
	}})
	return func() map[string]int64 {
		look()
		mu.Lock()
		defer mu.Unlock()
		return maps.Clone(all)
	}
}

// flow stores one record after the other in all partitions of a topic, a millisecond
// apart for half a second and then twenty each second, until the function that it
// returns is called.
func (r *rig) flow(topic string, parts int32) (stop func()) {
	cl := r.writer(kgo.DisableIdempotentWrite(), kgo.RequiredAcks(kgo.LeaderAck()))
	ctx, cancel := context.WithCancel(context.Background())
	var tasks sync.WaitGroup
	tasks.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			for part := range parts {
				// The end of the flow does not cut off the record that is on its way.
				if err := cl.ProduceSync(context.WithoutCancel(ctx), &kgo.Record{Topic: topic, Partition: part, Value: []byte(strconv.Itoa(i))}).FirstErr(); err != nil {
					r.t.Errorf("store a record in %s/%d: %v", topic, part, err)
					return
				}
			}
			if i < 500 {
				time.Sleep(time.Millisecond)
			} else {
				time.Sleep(50 * time.Millisecond)
			}
		}
	})
	return func() {
		cancel()
		tasks.Wait()
	}
}

// complete checks that the Nodes together got every record of a topic from the
// position on where the group began, and returns how many came more than once.
func (r *rig) complete(topic string, begun map[string]int64, nodes ...*node) (twice int) {
	r.t.Helper()
	got := map[string]int{}
	for _, n := range nodes {
		for _, j := range n.got() {
			got[j.Position]++
		}
	}
	for _, p := range r.cluster.PartitionInfos(topic) {
		at := topic + "/" + strconv.Itoa(int(p.Partition))
		from, ok := begun[at]
		if !ok {
			r.t.Errorf("the group never began in %s", at)
			continue
		}
		var missing []int64
		for offset := from; offset < p.HighWatermark; offset++ {
			n := got[fmt.Sprintf("%s/%d", at, offset)]
			if n == 0 {
				missing = append(missing, offset)
			}
			twice += max(0, n-1)
		}
		if len(missing) > 0 {
			r.t.Errorf("no Node got the records %v of %s, where the group began at %d of %d", missing, at, from, p.HighWatermark)
		}
	}
	return twice
}

// slow has each request of these kinds wait for up to so long at the cluster, while
// others go on.
func (r *rig) slow(most time.Duration, seed uint64, keys ...kmsg.Key) {
	d := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // G404: a seed has the same ones each time.
	var over atomic.Bool
	for _, key := range keys {
		r.watchRequests(key, func(kmsg.Request) {
			if !over.Load() {
				pause := time.Duration(d.Int64N(int64(most) + 1))
				r.cluster.SleepControl(func() { time.Sleep(pause) })
			}
		})
	}
	r.t.Cleanup(func() {
		// The cluster does not wait for those that wait.
		over.Store(true)
		time.Sleep(2 * most)
	})
}

// beginnings are the requests with which a group begins.
func beginnings() []kmsg.Key {
	return []kmsg.Key{
		kmsg.Metadata, kmsg.FindCoordinator, kmsg.JoinGroup, kmsg.SyncGroup, kmsg.OffsetFetch, kmsg.ListOffsets, kmsg.OffsetCommit, kmsg.Fetch,
	}
}

// TestLatest checks that a group which begins at the latest message gets each one from
// its beginning on, and none from before, for records that come at any moment of it
// and for two Nodes that start at about the same time.
func TestLatest(t *testing.T) {
	for seed := range uint64(12) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			bubble(t, 3, append(topics(3, "orders"), kfake.SleepOutOfOrder()), func(t *testing.T, r *rig) {
				r.put("orders", 0, "old", "old")
				r.put("orders", 2, "old")
				first := r.first()
				r.slow(20*time.Millisecond, seed, beginnings()...)
				var (
					mu    sync.Mutex
					early []string
				)
				work := func(s *ingress.Subscription) {
					latest(s)
					next := s.Work
					s.Work = func(ctx context.Context, d *ingress.Delivery) bool {
						if len(first()) < 3 {
							mu.Lock()
							early = append(early, d.Position)
							mu.Unlock()
						}
						return next(ctx, d)
					}
				}
				stop := r.flow("orders", 3)
				a := r.join(work)
				time.Sleep(time.Duration(seed) * 7 * time.Millisecond) //nolint:gosec // G115: less than 12.
				b := r.join(work)
				a.connected()
				b.connected()
				time.Sleep(time.Second)
				stop()
				r.through("orders")
				begun := first()
				if twice := r.complete("orders", begun, a, b); twice > 0 {
					t.Errorf("%d records came twice", twice)
				}
				for at, least := range map[string]int64{"orders/0": 2, "orders/1": 0, "orders/2": 1} {
					if begun[at] < least {
						t.Errorf("the group began at %d in %s, want the end, %d or more", begun[at], at, least)
					}
				}
				for _, n := range []*node{a, b} {
					for _, j := range n.got() {
						if string(j.Value) == "old" {
							t.Errorf("Work got %s, which is older than the group", j.Position)
						}
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if len(early) > 0 {
					t.Errorf("Work got %q before the group had its position in every partition", early)
				}
			})
		})
	}
}

// TestLatestAfterACrash has the first Node of a group die at any moment of the
// beginning, and another one go on: no record is missing from the first position on
// that the group ever had.
func TestLatestAfterACrash(t *testing.T) {
	for requests := 1; requests < 40; requests += 2 {
		t.Run(fmt.Sprintf("after %d requests", requests), func(t *testing.T) {
			bubble(t, 2, append(topics(3, "orders"), kfake.SleepOutOfOrder()), func(t *testing.T, r *rig) {
				r.put("orders", 0, "old")
				first := r.first()
				r.slow(5*time.Millisecond, uint64(requests), beginnings()...) //nolint:gosec // G115: a count.
				stop := r.flow("orders", 3)
				a := r.node(latest)
				var (
					mu sync.Mutex
					n  int
				)
				a.net.sniff = func(string, []byte) {
					mu.Lock()
					defer mu.Unlock()
					if n++; n == requests {
						// The cluster gets this one still, and the Node no answer any more.
						go a.net.cut("", true)
					}
				}
				a.open()
				time.Sleep(100 * time.Millisecond)
				b := r.join(latest)
				b.connected()
				time.Sleep(time.Second)
				stop()
				r.through("orders")
				r.complete("orders", first(), a, b)
				for _, j := range append(a.got(), b.got()...) {
					if string(j.Value) == "old" {
						t.Errorf("Work got %s, which is older than the group", j.Position)
					}
				}
			})
		})
	}
}

// TestLaterPartition checks that a partition which a topic gets later is read from
// its first record, whatever the group began with, and whether a Node is there then
// or comes back much later.
func TestLaterPartition(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(s *ingress.Subscription)
		opts  []kfake.Opt
		// away closes the Node before the partition comes.
		away bool
	}{
		{name: "latest", start: latest},
		{name: "latest, while no Node is there", start: latest, away: true},
		{name: "latest, and brokers that have no IDs of topics", start: latest, opts: older()},
		{name: "earliest", start: func(*ingress.Subscription) {}},
		{name: "earliest, while no Node is there", start: func(*ingress.Subscription) {}, away: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, append(topics(2, "orders"), tc.opts...), func(t *testing.T, r *rig) {
				n := r.join(tc.start)
				n.connected()
				r.put("orders", 0, "a")
				r.through("orders")
				if tc.away {
					n.close(0)
				}
				r.partitions("orders", 4)
				r.put("orders", 2, "b", "c")
				r.put("orders", 3, "d")
				began := time.Now()
				m := n
				if tc.away {
					time.Sleep(6 * 24 * time.Hour)
					m = r.join(tc.start)
				}
				r.until("given the records of the new partitions", func() bool { return len(m.of("orders", 2)) == 2 && len(m.of("orders", 3)) == 1 })
				if took := time.Since(began); !tc.away && took > lookEvery+time.Second {
					t.Errorf("the Node found the new partitions after %v, want %v at most", took, lookEvery)
				}
				r.through("orders")
				if got := texts(append(n.got(), m.got()...)); tc.away && !slices.Equal(got, []string{"a", "b", "c", "d"}) && len(got) != 4 {
					t.Errorf("Work got %q", got)
				}
			})
		})
	}
}

// TestEndNobodyTells has the group begin while the leader of a partition is away: the
// others go on, and where nobody knew the end of that one, the group goes on there
// with the records since its beginning.
func TestEndNobodyTells(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.lead(0, 1)
		r.put("orders", 1, "old")
		time.Sleep(time.Hour)
		ends := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Partitions: []int32{1}, Count: -1})
		n := r.join(latest)
		r.until("begun in the other one", func() bool { return r.committed(0) == 0 })
		r.put("orders", 0, "a")
		n.has(1)
		r.put("orders", 1, "b", "c")
		time.Sleep(time.Minute)
		r.put("orders", 1, "d")
		if at := r.committed(1); at != -1 {
			t.Errorf("the group is at %d in a partition whose end nobody has told", at)
		}
		if n.state().Connected {
			t.Error("the Node is connected without a position in a partition")
		}
		ends.Remove()
		n.connected()
		n.has(4)
		r.through("orders")
		if got := texts(n.of("orders", 1)); !slices.Equal(got, []string{"b", "c", "d"}) {
			t.Errorf("Work got %q, want what has come since the group began", got)
		}
	})
}

// TestBeginsAlone checks that the Nodes of a group do not wait for one that has to
// begin for all of them and cannot: after a while each begins with its own partitions.
func TestBeginsAlone(t *testing.T) {
	bubble(t, 1, topics(4, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "old")
		r.put("orders", 1, "old")
		// Nobody can tell where partition 0 ends, and no request commits it.
		r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Count: -1, Partitions: []int32{0}})
		stuck := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Count: -1, When: func(req kmsg.Request) bool {
			for _, t := range req.(*kmsg.OffsetCommitRequest).Topics {
				if len(t.Partitions) > 2 {
					return true
				}
			}
			return false
		}})
		a := r.join(latest)
		time.Sleep(time.Second)
		b := r.join(latest)
		var own *node
		r.until("begun by the other Node", func() bool {
			at := r.commits()
			for _, n := range []*node{a, b} {
				if parts := n.parts(); len(parts) == 2 && !slices.Contains(parts, "orders/0") {
					own = n
				}
			}
			return own != nil && !slices.ContainsFunc(own.parts(), func(part string) bool { _, ok := at[part]; return !ok })
		})
		if at := time.Since(r.begun); at < beginAlone || at > beginAlone+5*time.Second {
			t.Errorf("it began after %v, want about %v", at, beginAlone)
		}
		for _, name := range own.parts() {
			part, _ := strconv.Atoi(strings.TrimPrefix(name, "orders/"))
			r.put("orders", int32(part), "a") //nolint:gosec // G115: a few.
		}
		if got := texts(own.has(2)); !slices.Equal(got, []string{"a", "a"}) {
			t.Errorf("Work got %q", got)
		}
		stuck.Remove()
	})
}

// TestEarliest checks that a group begins at the first record that the log has.
func TestEarliest(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "gone", "gone", "a", "b")
		r.put("orders", 1, "c")
		if err := r.cluster.DeleteRecords("orders", 0, 2); err != nil {
			t.Fatal(err)
		}
		n := r.join()
		if got := places(n.has(3)); !same(got, []string{"orders/0/2", "orders/0/3", "orders/1/0"}) {
			t.Errorf("Work got %q", got)
		}
		r.through("orders")
		for _, l := range n.logged() {
			t.Errorf("the log says %+v", l)
		}
	})
}

// TestAwayForAWeek checks that a group goes on where it was, however much later, also
// in a partition that had no record when it was there last.
func TestAwayForAWeek(t *testing.T) {
	bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "old")
		n := r.join(latest)
		n.connected()
		r.put("orders", 0, "a")
		r.through("orders")
		n.close(0)
		r.put("orders", 0, "b")
		r.put("orders", 1, "c")
		time.Sleep(6 * 24 * time.Hour)
		r.put("orders", 2, "d")
		n = r.join(latest)
		if got := texts(n.has(3)); !same(got, []string{"b", "c", "d"}) {
			t.Errorf("Work got %q", got)
		}
		r.through("orders")
	})
}

// TestNote checks that a note comes back as it was written down, and that the words of
// other programs are none.
func TestNote(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_123)
	for _, n := range []note{
		{id: idOf("orders"), parts: 12, at: at, start: "latest"},
		{parts: 0, at: at, start: "earliest"},
	} {
		words := n.String()
		if got := noteIn(&words); got == nil || *got != n {
			t.Errorf("noteIn(%q) = %+v, want %+v", words, got, n)
		}
		if len(words) > 100 {
			t.Errorf("%q has %d bytes", words, len(words))
		}
	}
	for _, words := range []string{
		"", "ruralz/1", "ruralz/2 latest 1 1 -", "ruralz/1 latest x 1 -", "ruralz/1 latest 1 x -", "ruralz/1 latest 1 1 !",
		"ruralz/1 latest 1 1 AAAA", "ruralz/1 latest 99999999999 1 -", "ruralz/1 latest 1 1 - -",
	} {
		if got := noteIn(&words); got != nil {
			t.Errorf("noteIn(%q) = %+v, want none", words, got)
		}
	}
	if noteIn(nil) != nil {
		t.Error("noteIn(nil) is a note")
	}
}
