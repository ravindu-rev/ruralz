// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// spread waits until every partition of "orders" has one of the Nodes, and each Node
// some of them.
func (r *rig) spread(parts int, nodes ...*node) {
	r.t.Helper()
	r.until("shared out", func() bool {
		all := map[string]bool{}
		for _, n := range nodes {
			own := n.parts()
			if len(own) < parts/len(nodes) {
				return false
			}
			for _, p := range own {
				if all[p] {
					return false
				}
				all[p] = true
			}
		}
		return len(all) == parts
	})
}

// TestNodesComeAndGo checks that Nodes which join and leave while records run take
// none of them twice and lose none, whatever Work has at that moment.
func TestNodesComeAndGo(t *testing.T) {
	const parts = 12
	bubble(t, 3, topics(parts, "orders"), func(t *testing.T, r *rig) {
		// Work runs beside the test, so each of them has a source of its own.
		steps := rand.New(rand.NewPCG(3, 4))  //nolint:gosec // G404: a test has the same ones each time.
		pauses := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // G404: as above.
		busy := func(s *ingress.Subscription) {
			next := s.Work
			s.Work = func(ctx context.Context, d *ingress.Delivery) bool {
				var pause time.Duration
				r.with(func() { pause = time.Duration(pauses.IntN(50)) * time.Millisecond })
				time.Sleep(pause)
				return next(ctx, d)
			}
		}
		stop := r.flow("orders", parts)
		var all, open []*node
		join := func() {
			n := r.join(busy)
			all, open = append(all, n), append(open, n)
		}
		leave := func(i int) {
			open[i].close(5 * time.Second)
			open = slices.Delete(open, i, i+1)
		}
		join()
		for i := range 12 {
			time.Sleep(time.Duration(steps.IntN(3000)) * time.Millisecond)
			if len(open) > 1 && i%3 == 2 {
				leave(steps.IntN(len(open)))
			} else {
				join()
			}
		}
		stop()
		r.spread(parts, open...)
		r.through("orders")
		begun := map[string]int64{}
		for part := range parts {
			begun["orders/"+strconv.Itoa(part)] = 0
		}
		if twice := r.complete("orders", begun, all...); twice > 0 {
			t.Errorf("%d records came twice", twice)
		}
		for i, n := range all {
			// One that left soon had got no partitions yet.
			if states := n.told(); len(states) > 1 || len(states) == 0 && slices.Contains(open, n) || len(states) == 1 && !states[0].Connected {
				t.Errorf("the states of Node %d are %+v, want that it is connected, once", i, states)
			}
			for _, l := range n.logged() {
				t.Errorf("the log of Node %d says %+v", i, l)
			}
		}
	})
}

// moving opens a Node that has all four partitions of "orders" with a record of each
// at Work and two more behind it, and then one more Node. It returns both, and the
// records at Work of the two partitions that go to the other Node.
func (r *rig) moving() (from, to *node, leaving []*job) {
	r.t.Helper()
	for part := range int32(4) {
		r.put("orders", part, "1", "2", "3")
	}
	from = r.node()
	from.holds(all)
	from.open()
	from.connected()
	from.has(4)
	r.settled()
	to = r.join()
	r.until("told that two partitions go", func() bool {
		leaving = nil
		for _, j := range from.got() {
			if !j.wanted() {
				leaving = append(leaving, j)
			}
		}
		return len(leaving) == 2
	})
	return from, to, leaving
}

// TestPartitionMoves checks what becomes of a partition that goes to another Node,
// for each thing that Work may do with its record meanwhile.
func TestPartitionMoves(t *testing.T) {
	for _, tc := range []struct {
		name string
		// work is what Work does with a record of a partition that goes.
		work func(j *job)
		// again says that the other Node gets the record once more.
		again bool
		// after is how long the group waits for the partition, at least.
		after time.Duration
	}{
		{"done at once", func(j *job) { j.end(true) }, false, 0},
		{"given back at once", func(j *job) { j.end(false) }, true, 0},
		{"paused, and given back", func(j *job) { j.Pause(true); j.end(false) }, true, 0},
		{"done after a while", func(j *job) { time.Sleep(8 * time.Second); j.end(true) }, false, 8 * time.Second},
		{"done when the time is over", func(j *job) { <-j.ctx.Done(); j.end(true) }, false, handBack},
		{"given back when the time is over", func(j *job) { <-j.ctx.Done(); j.end(false) }, true, handBack},
		{"never returned", func(*job) {}, true, handBack + returnTime},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(4, "orders"), func(t *testing.T, r *rig) {
				from, to, leaving := r.moving()
				began := time.Now()
				for _, j := range leaving {
					go tc.work(j)
				}
				stays := slices.DeleteFunc(from.got(), func(j *job) bool { return !j.wanted() })
				// Those that stay go on meanwhile.
				from.holds(nil)
				for _, j := range stays {
					if !j.wanted() || j.ctx.Err() != nil {
						t.Errorf("Work shall give %s back, which stays", j.Position)
					}
					j.end(true)
				}
				from.has(8)
				r.spread(4, from, to)
				if took := time.Since(began); took < tc.after || took > tc.after+2*beatEvery {
					t.Errorf("the partitions moved after %v, want about %v", took, tc.after)
				}
				want := 4
				if tc.again {
					want = 6
				}
				to.has(want)
				r.through("orders")
				r.settled()
				if got := len(to.got()); got != want {
					t.Errorf("the other Node got %d records, want %d", got, want)
				}
				if got := len(from.got()); got != 8 {
					t.Errorf("the Node got %d records, want 8", got)
				}
				for _, n := range []*node{from, to} {
					if states := n.told(); len(states) != 1 || !states[0].Connected {
						t.Errorf("the states are %+v, want that the Node is connected, once", states)
					}
				}
				for _, j := range leaving {
					if late := j.ctx.Err() != nil; late != (tc.after >= handBack) && !j.ended {
						t.Errorf("the context of %s has ended: %t", j.Position, late)
					}
				}
			})
		})
	}
}

// TestPartitionComesBack checks that a partition which the Node gets back while Work
// still has its record from before waits for that one: never two records of it at a
// time.
func TestPartitionComesBack(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "1", "2")
		r.put("orders", 1, "1", "2")
		from := r.node()
		from.holds(all)
		from.open()
		from.has(2)
		to := r.node()
		to.holds(all)
		to.open()
		r.spread(2, from, to) // Work has not returned the record that went.
		to.has(1)
		to.close(0)
		r.until("given the partition back", func() bool { return len(from.parts()) == 2 })
		time.Sleep(time.Minute)
		r.settled()
		if got := len(from.got()); got != 2 {
			t.Errorf("Work got %d records, want that the third one waits", got)
		}
		from.frees()
		from.has(5)
		r.through("orders")
		counts := map[string]int{}
		for _, j := range from.got() {
			counts[j.Position]++
		}
		twice := 0
		for _, n := range counts {
			twice += n - 1
		}
		if len(counts) != 4 || twice != 1 {
			t.Errorf("Work got %v, want each record, and the one that it had lost once more", counts)
		}
	})
}

// TestLostPartitions checks that a Node which the group has thrown out commits nothing
// of its partitions, says so in the log, and joins again.
func TestLostPartitions(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(r *rig, n *node)
	}{
		{"it did not hear from the Node", func(r *rig, n *node) {
			n.net.cut("", true)
			time.Sleep(sessionTime + 5*time.Second)
			r.settled()
			if parts := n.parts(); len(parts) > 0 {
				r.t.Errorf("the Node still has %q", parts)
			}
		}},
		{"a coordinator that does not know the member", func(r *rig, n *node) {
			r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Heartbeat}, TopLevel: true, Err: kerr.UnknownMemberID})
			r.until("thrown out", func() bool { return len(n.parts()) == 0 })
		}},
		{"a generation that is over", func(r *rig, n *node) {
			r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Heartbeat}, TopLevel: true, Err: kerr.IllegalGeneration})
			r.until("thrown out", func() bool { return len(n.parts()) == 0 })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "a", "b")
				n := r.node()
				n.holds(all)
				n.open()
				n.connected()
				lost := n.has(1)[0]
				var commits atomic.Int64
				r.watchRequests(kmsg.OffsetCommit, func(req kmsg.Request) {
					for _, topic := range req.(*kmsg.OffsetCommitRequest).Topics {
						for _, p := range topic.Partitions {
							if p.Partition == 0 && p.Offset > 0 {
								commits.Add(1)
							}
						}
					}
				})
				tc.lose(r, n)
				if lost.wanted() {
					t.Error("Work still shall go on with the record of a lost partition")
				}
				lost.end(true)
				r.settled()
				time.Sleep(time.Second)
				if r.committed(0) > 0 || commits.Load() > 0 {
					t.Errorf("the Node has committed %d of a partition that it has lost", r.committed(0))
				}
				if all := n.logged(); len(all) != 1 || all[0].attrs["count"] != "2" {
					t.Errorf("the log says %+v, want that the Node has lost 2 partitions", all)
				}
				n.frees()
				n.net.cut("", false)
				n.has(3)
				if got := places(n.got()); !slices.Equal(got, []string{"orders/0/0", "orders/0/0", "orders/0/1"}) {
					t.Errorf("Work got %q", got)
				}
				n.connected()
				r.through("orders")
			})
		})
	}
}

// TestThrownOut checks that the partitions of a Node which the group does not hear any
// more go to another one, and that the first one takes none of them back with what it
// commits later.
func TestThrownOut(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "a", "b")
		r.put("orders", 1, "a", "b")
		n := r.node()
		n.holds(all)
		n.open()
		n.has(2)
		n.net.cut("", true)
		m := r.join()
		m.has(4)
		r.through("orders")
		n.net.cut("", false)
		n.frees()
		r.spread(2, n, m)
		n.connected()
		time.Sleep(5 * time.Second)
		r.through("orders")
		if got := len(n.got()); got != 2 {
			t.Errorf("the first Node got %d records, want the two that it had", got)
		}
	})
}

// TestOtherPrograms checks that a Node shares a group with a program that uses the
// library's own consumer, whichever of them shares out the partitions.
func TestOtherPrograms(t *testing.T) {
	for _, first := range []bool{true, false} {
		t.Run(fmt.Sprintf("the Node is first: %t", first), func(t *testing.T) {
			bubble(t, 2, topics(6, "orders"), func(t *testing.T, r *rig) {
				for part := range int32(6) {
					r.put("orders", part, "1")
				}
				var n *node
				if first {
					n = r.join()
					n.has(6)
					r.through("orders")
				}
				other := newReader(t, r.net, []string{"orders"}, kgo.ConsumerGroup(group), kgo.Balancers(kgo.CooperativeStickyBalancer()), kgo.DisableAutoCommit())
				commit := func() {
					if err := other.cl.CommitUncommittedOffsets(t.Context()); err != nil {
						t.Errorf("the other program commits: %v", err)
					}
				}
				if !first {
					r.until("read by the other program", func() bool { return len(other.records()) == 6 })
					commit()
					r.through("orders")
					n = r.join()
				}
				r.until("shared out", func() bool { return len(n.parts()) == 3 })
				n.connected()
				before, theirs := len(n.got()), len(other.records())
				for part := range int32(6) {
					r.put("orders", part, "2")
				}
				r.until("read", func() bool { return len(n.got())-before+len(other.records())-theirs == 6 })
				commit()
				r.through("orders")
				if got := len(n.got()) - before; got != 3 {
					t.Errorf("the Node got %d of 6 records, want 3", got)
				}
				if states := n.told(); len(states) != 1 {
					t.Errorf("the states are %+v, want one", states)
				}
			})
		})
	}
}

// TestGroupRefuses checks what the state has when a group does not take the Node, and
// that the Node goes on once it does, at the pace of a refused sign-in.
func TestGroupRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		// refuse has the group refuse the Node, until the function that it returns is
		// called.
		refuse func(r *rig) (stop func())
		reason messaging.Reason
	}{
		{"another way to share out", func(r *rig) func() {
			cl, err := kgo.NewClient(
				kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(r.net.reach), kgo.DisableClientMetrics(), kgo.ConsumeTopics("orders"),
				kgo.ConsumerGroup(group), kgo.Balancers(kgo.RangeBalancer()),
			)
			if err != nil {
				r.t.Fatal(err)
			}
			r.until("taken by the other program", func() bool { return r.cluster.GroupInfo(group) != nil && r.cluster.GroupInfo(group).NumAssigned() > 0 })
			return cl.Close
		}, messaging.ReasonConsumer},
		{"times out of its bounds", func(r *rig) func() {
			fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.JoinGroup}, TopLevel: true, Err: kerr.InvalidSessionTimeout, Count: -1})
			return fault.Remove
		}, messaging.ReasonConsumer},
		{"too many members", func(r *rig) func() {
			fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.JoinGroup}, TopLevel: true, Err: kerr.GroupMaxSizeReached, Count: -1})
			return fault.Remove
		}, messaging.ReasonConsumer},
		{"a user that may not read the group", func(r *rig) func() {
			fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.FindCoordinator}, Err: kerr.GroupAuthorizationFailed, Count: -1})
			return fault.Remove
		}, messaging.ReasonNotReadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				stop := tc.refuse(r)
				asked := r.counts(kmsg.JoinGroup, kmsg.FindCoordinator)
				n := r.join()
				n.down(resilience.KindRefused, tc.reason)
				if at := n.told()[0].at; at > time.Second {
					t.Errorf("the state has it after %v, want it at once", at)
				}
				time.Sleep(10 * time.Minute)
				// The longest pause is between 30 s and a minute.
				if got := asked(); got < 10 || got > 50 {
					t.Errorf("the Node has asked %d times in 10 minutes", got)
				}
				if states := n.told(); len(states) != 1 {
					t.Errorf("the states are %+v, want one", states)
				}
				stop()
				n.connected()
				r.put("orders", 0, "a")
				n.has(1)
				r.through("orders")
			})
		})
	}
}

// TestCoordinatorMoves checks that the Node follows its group to another broker, and
// that nobody hears of it.
func TestCoordinatorMoves(t *testing.T) {
	bubble(t, 3, topics(3, "orders"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		for i := range 5 {
			r.cluster.RehashCoordinators()
			time.Sleep(time.Duration(i) * time.Second)
			r.put("orders", int32(i%3), "a")
			n.has(i + 1)
			r.through("orders")
		}
		if states := n.told(); len(states) != 1 {
			t.Errorf("the states are %+v, want one", states)
		}
		for _, l := range n.logged() {
			t.Errorf("the log says %+v", l)
		}
	})
}
