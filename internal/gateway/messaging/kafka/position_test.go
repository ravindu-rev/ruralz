// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// committing returns a function that returns the commits that the cluster has got since
// then, each as its time, and the partitions with the offsets.
func (r *rig) committing() func() []string {
	var all []string
	r.watchRequests(kmsg.OffsetCommit, func(req kmsg.Request) {
		var one []string
		for _, t := range req.(*kmsg.OffsetCommitRequest).Topics {
			for _, p := range t.Partitions {
				one = append(one, fmt.Sprintf("%s/%d=%d", t.Topic, p.Partition, p.Offset))
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		all = append(all, fmt.Sprintf("%s %s", time.Since(r.begun).Round(time.Millisecond), strings.Join(one, " ")))
	})
	return func() []string {
		r.settled()
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Clone(all)
	}
}

// TestCommits checks that the group hears once a second where a partition is that goes
// on, all of them in one request, and that it hears nothing where nothing has changed.
func TestCommits(t *testing.T) {
	bubble(t, 2, topics(3, "orders"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		time.Sleep(10 * time.Second)
		commits := r.committing()
		for range 40 { // for 4 s
			r.put("orders", 0, "a")
			r.put("orders", 1, "a")
			time.Sleep(100 * time.Millisecond)
		}
		r.through("orders")
		if got := len(commits()); got < 4 || got > 6 {
			t.Errorf("the group got %d commits within 4 s, want one each second: %q", got, commits())
		}
		before := len(commits())
		time.Sleep(10 * time.Minute)
		if got := commits()[before:]; len(got) > 0 {
			t.Errorf("the group got %q although nothing has changed", got)
		}
		// A broker before 2.1 forgets a position that is a day old.
		time.Sleep(renewEvery)
		if got := commits()[before:]; len(got) != 1 || !strings.HasSuffix(got[0], "orders/0=40 orders/1=40 orders/2=0") {
			t.Errorf("the group got %q within an hour, want every position once", got)
		}
	})
}

// TestFailedCommits checks that a commit which fails is tried again, with what is done
// by then, and that the group never goes back.
func TestFailedCommits(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  *kerr.Error
		// down is the reason that the state has where it goes on for a minute; none
		// where the Node is a member no more.
		down messaging.Reason
	}{
		{"the coordinator moves", kerr.NotCoordinator, messaging.ReasonBusy},
		{"the coordinator loads the group", kerr.CoordinatorLoadInProgress, messaging.ReasonBusy},
		{"there is no coordinator", kerr.CoordinatorNotAvailable, messaging.ReasonBusy},
		{"the brokers take too long", kerr.RequestTimedOut, messaging.ReasonBusy},
		{"the topic is not there", kerr.UnknownTopicOrPartition, messaging.ReasonBusy},
		{"an error that nobody knows", kerr.UnknownServerError, messaging.ReasonBusy},
		{"the user may not read the topic", kerr.TopicAuthorizationFailed, messaging.ReasonNotReadable},
		{"the user may not read the group", kerr.GroupAuthorizationFailed, messaging.ReasonNotReadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "a")
				n := r.join()
				n.connected()
				r.through("orders")
				fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Err: tc.err, Count: -1})
				asked := r.counts(kmsg.OffsetCommit)
				r.put("orders", 0, "b")
				n.has(2)
				time.Sleep(30 * time.Second)
				r.put("orders", 0, "c") // Work goes on meanwhile.
				n.has(3)
				n.down(resilience.KindRefused, tc.down)
				if got := asked(); got < 4 || got > 400 {
					t.Errorf("the Node has tried it %d times", got)
				}
				// A broker that says that there is no coordinator may have taken it.
				if got := r.committed(0); got != 1 && tc.err != kerr.CoordinatorNotAvailable {
					t.Errorf("the group is at %d, want 1", got)
				}
				fault.Remove()
				r.through("orders")
				n.connected()
				if states := n.told(); len(states) != 3 {
					t.Errorf("the states are %+v, want three", states)
				}
			})
		})
	}
}

// TestCommitNeverGoesBack checks that the answer to a commit which the Node did not
// wait for cannot leave the group at an old position for long.
func TestCommitNeverGoesBack(t *testing.T) {
	bubble(t, 1, append(topics(1, "orders"), kfake.SleepOutOfOrder()), func(t *testing.T, r *rig) {
		r.put("orders", 0, "a")
		n := r.join()
		n.connected()
		r.through("orders")
		held := false
		r.cluster.ControlKey(int16(kmsg.OffsetCommit), func(kmsg.Request) (kmsg.Response, error, bool) {
			if !held {
				held = true
				// The broker takes this one long after the client has given it up.
				r.cluster.SleepControl(func() { time.Sleep(7 * time.Second) })
			}
			return nil, nil, false
		})
		r.put("orders", 0, "b")
		n.has(2)
		time.Sleep(2 * time.Second)
		r.put("orders", 0, "c")
		n.has(3)
		r.through("orders")
		time.Sleep(time.Minute)
		if got := r.committed(0); got != 3 {
			t.Errorf("the group is at %d a minute later, want 3", got)
		}
	})
}

// TestCommitWithoutANote checks that a cluster which allows no words with a position
// gets the position alone.
func TestCommitWithoutANote(t *testing.T) {
	for _, start := range []string{"earliest", "latest"} {
		t.Run(start, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				refused := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Err: kerr.OffsetMetadataTooLarge, Count: -1, When: func(req kmsg.Request) bool {
					words := req.(*kmsg.OffsetCommitRequest).Topics[0].Partitions[0].Metadata
					return words != nil && len(*words) > 4
				}})
				n := r.node()
				if start == "latest" {
					latest(&n.set)
				}
				n.open()
				n.connected()
				r.put("orders", 0, "a")
				n.has(1)
				r.through("orders")
				if at := r.cluster.GroupInfo(group).Commits["orders"][0]; at.Metadata != "" {
					t.Errorf("the words with the position are %q", at.Metadata)
				}
				if got := refused.Hits(); got != 1 {
					t.Errorf("the Node has sent its words %d times, want once", got)
				}
			})
		})
	}
}

// TestLogLostItsFront checks that a group whose records were removed before it read
// them goes on at the first one that there is, and says so, whether the Node was there
// or not.
func TestLogLostItsFront(t *testing.T) {
	for _, away := range []bool{true, false} {
		t.Run(fmt.Sprintf("the Node is away: %t", away), func(t *testing.T) {
			bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "0")
				n := r.join()
				n.connected()
				r.through("orders")
				if away {
					n.close(0)
				} else {
					// The records come and go while the Node cannot read them.
					n.net.cut("", true)
				}
				r.put("orders", 0, "1", "2", "3", "4")
				if err := r.cluster.DeleteRecords("orders", 0, 3); err != nil {
					t.Fatal(err)
				}
				if away {
					n = r.join()
				} else {
					n.net.cut("", false)
				}
				r.through("orders")
				if got := texts(n.got()); !slices.Equal(got[len(got)-2:], []string{"3", "4"}) || slices.Contains(got, "1") {
					t.Errorf("Work got %q, want that the group goes on with 3", got)
				}
				want := map[string]string{"topic": "orders", "partition": "0", "offset": "1", "next_offset": "3"}
				if all := warnings(n); len(all) != 1 || !maps.Equal(all[0].attrs, want) {
					t.Errorf("the log says %+v, want one line with %v", all, want)
				}
				n.connected()
			})
		})
	}
}

// warnings returns what the log of n says beside the loss of its partitions.
func warnings(n *node) []line2 {
	return slices.DeleteFunc(n.logged(), func(l line2) bool { return l.attrs["topic"] == "" })
}

// TestLogLostItsEnd checks that a group which is behind the end of a log, since a
// broker has lost records, goes on there, and says so.
func TestLogLostItsEnd(t *testing.T) {
	// again creates the topic anew with so many records, on brokers that have no IDs
	// of topics: to the consumer it is the same one with a shorter log.
	again := func(r *rig, n int) {
		r.t.Helper()
		if err := r.cluster.DeleteTopic("orders"); err != nil {
			r.t.Fatal(err)
		}
		if err := r.cluster.CreateTopic("orders", 1, nil); err != nil {
			r.t.Fatal(err)
		}
		r.write = nil
		for i := range n {
			r.put("orders", 0, "new "+strconv.Itoa(i))
		}
	}
	t.Run("while the Node reads it", func(t *testing.T) {
		bubble(t, 1, append(topics(1, "orders"), older()...), func(t *testing.T, r *rig) {
			r.put("orders", 0, "0", "1", "2", "3", "4", "5")
			n := r.join()
			n.has(6)
			r.through("orders")
			time.Sleep(time.Hour)
			n.net.cut("", true)
			again(r, 3)
			n.net.cut("", false)
			r.until("warned", func() bool { return len(warnings(n)) > 0 })
			r.put("orders", 0, "new 3")
			r.through("orders")
			// All of the records are newer than a minute before the last one.
			if got := texts(n.got()[6:]); !slices.Equal(got, []string{"new 0", "new 1", "new 2", "new 3"}) {
				t.Errorf("Work got %q", got)
			}
			if all := warnings(n); len(all) != 1 || all[0].attrs["offset"] != "6" || all[0].attrs["next_offset"] != "0" {
				t.Errorf("the log says %+v", all)
			}
			n.connected()
		})
	})
	t.Run("while no Node is there", func(t *testing.T) {
		bubble(t, 1, append(topics(1, "orders"), older()...), func(t *testing.T, r *rig) {
			again(r, 2)
			// The group has a position behind the end.
			cl := r.writer(kgo.ConsumerGroup(group), kgo.ConsumeTopics("orders"))
			cl.CommitOffsetsSync(t.Context(), map[string]map[int32]kgo.EpochOffset{"orders": {0: {Epoch: -1, Offset: 9}}}, nil)
			cl.Close()
			n := r.join()
			r.until("warned", func() bool { return len(warnings(n)) > 0 })
			r.put("orders", 0, "a")
			r.through("orders")
			if got := texts(n.got()); !slices.Equal(got, []string{"new 0", "new 1", "a"}) {
				t.Errorf("Work got %q, want all that there is", got)
			}
			if all := warnings(n); len(all) != 1 || all[0].attrs["offset"] != "9" || all[0].attrs["next_offset"] != "0" {
				t.Errorf("the log says %+v", all)
			}
			n.connected()
		})
	})
}

// TestNewLeaderLacksRecords checks that the consumer asks a new leader how far its log
// goes, and goes back to where that ends.
func TestNewLeaderLacksRecords(t *testing.T) {
	bubble(t, 2, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.lead(0)
		r.put("orders", 0, "0", "1", "2")
		n := r.join()
		n.has(3)
		r.through("orders")
		// The new one says that it ends the epoch of those records after the first.
		ask := r.cluster.PartitionInfo("orders", 0).Epoch
		r.cluster.ControlKey(int16(kmsg.OffsetForLeaderEpoch), func(req kmsg.Request) (kmsg.Response, error, bool) {
			resp := req.ResponseKind().(*kmsg.OffsetForLeaderEpochResponse)
			topic := kmsg.NewOffsetForLeaderEpochResponseTopic()
			topic.Topic = "orders"
			part := kmsg.NewOffsetForLeaderEpochResponseTopicPartition()
			part.LeaderEpoch, part.EndOffset = ask, 1
			topic.Partitions = append(topic.Partitions, part)
			resp.Topics = append(resp.Topics, topic)
			return resp, nil, true
		})
		r.lead(1)
		r.until("warned", func() bool { return len(warnings(n)) > 0 })
		if got := texts(n.has(5)); !slices.Equal(got, []string{"0", "1", "2", "1", "2"}) {
			t.Errorf("Work got %q, want that the group goes back to 1", got)
		}
		if all := warnings(n); len(all) != 1 || all[0].attrs["offset"] != "3" || all[0].attrs["next_offset"] != "1" {
			t.Errorf("the log says %+v", all)
		}
		r.through("orders")
	})
}

// TestGapsAndTransactions checks the position of a group behind records that are for
// nobody: those that compaction has taken, and those of a transaction that was rolled
// back. Nothing of an open one reaches Work.
func TestGapsAndTransactions(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		cl := r.writer(kgo.TransactionalID("a writer"))
		put := func(v string) {
			t.Helper()
			if err := cl.ProduceSync(t.Context(), &kgo.Record{Topic: "orders", Value: []byte(v)}).FirstErr(); err != nil {
				t.Fatal(err)
			}
		}
		end := func(how kgo.TransactionEndTry) {
			t.Helper()
			if err := cl.EndTransaction(t.Context(), how); err != nil {
				t.Fatal(err)
			}
		}
		begin := func() {
			t.Helper()
			if err := cl.BeginTransaction(); err != nil {
				t.Fatal(err)
			}
		}
		begin()
		put("rolled back")
		put("rolled back")
		time.Sleep(5 * time.Second)
		if got := n.got(); len(got) > 0 {
			t.Errorf("Work got %q of an open transaction", texts(got))
		}
		end(kgo.TryAbort)
		r.through("orders")
		begin()
		put("a")
		put("b")
		end(kgo.TryCommit)
		begin()
		put("rolled back")
		end(kgo.TryAbort)
		if got := texts(n.has(2)); !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("Work got %q", got)
		}
		r.through("orders")
		if got := r.committed(0); got != 9-1 {
			t.Errorf("the group is at %d, want the end of the log behind all transactions, 8", got)
		}
	})
}
