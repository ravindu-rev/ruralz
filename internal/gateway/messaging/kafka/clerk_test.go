// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// commit gives the group a position in a partition of "orders" with these words, as n
// does it, or for nil a program that is no member.
func (r *rig) commit(n *node, part int32, offset int64, words string) {
	r.t.Helper()
	req := kmsg.NewPtrOffsetCommitRequest()
	req.Group, req.Generation = group, -1
	if n != nil {
		n.c.with(func() { req.MemberID, req.Generation = n.c.group.id, n.c.group.gen })
	}
	topic := kmsg.NewOffsetCommitRequestTopic()
	topic.Topic = "orders"
	at := kmsg.NewOffsetCommitRequestTopicPartition()
	at.Partition, at.Offset, at.Metadata = part, offset, kmsg.StringPtr(words)
	topic.Partitions = append(topic.Partitions, at)
	req.Topics = append(req.Topics, topic)
	if code := r.admin(req).(*kmsg.OffsetCommitResponse).Topics[0].Partitions[0].ErrorCode; code != 0 {
		r.t.Fatalf("commit %d in orders/%d: %v", offset, part, brokerError(code, nil))
	}
}

// begunAt is the note of a Node that has the group begin now at the end of the topic
// "orders", when that has so many partitions.
func (r *rig) begunAt(parts int32) string {
	return note{id: r.cluster.TopicInfo("orders").TopicID, parts: parts, at: time.Now(), start: v1alpha1.EventStartLatest}.String()
}

// starting waits until n is about to begin for the group in the topic "orders".
func (n *node) starting() {
	n.r.t.Helper()
	n.r.until("about to begin", func() (ok bool) {
		n.c.with(func() { ok = n.c.feeds["orders"].start != nil })
		return ok
	})
}

// TestPositionsOfOthers checks that a group goes on where another program has left it: a
// partition without a position is one that came later.
func TestPositionsOfOthers(t *testing.T) {
	for _, tc := range []struct {
		name string
		// words are those with the position behind the first record of partition 0.
		words func(r *rig) string
		want  []string
	}{
		{"which has written nothing down about the beginning", func(*rig) string { return "words of another program" }, []string{"a", "b"}},
		{"which is a Node that knew one partition alone", func(r *rig) string { return r.begunAt(1) }, []string{"a", "b"}},
		{"which has read another topic of that name", func(*rig) string {
			return note{id: idOf("another"), parts: 3, at: time.Now(), start: v1alpha1.EventStartLatest}.String()
		}, []string{"done", "a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "done", "a")
				r.put("orders", 1, "b")
				r.commit(nil, 0, 1, tc.words(r))
				n := r.join(latest)
				if got := texts(n.has(len(tc.want))); !same(got, tc.want) {
					t.Errorf("Work got %q, want %q", got, tc.want)
				}
				r.through("orders")
				if got := len(n.got()); got != len(tc.want) {
					t.Errorf("Work got %d records, want %d", got, len(tc.want))
				}
			})
		})
	}
}

// TestPositionsAnsweredLate checks what the consumer makes of an answer about the
// positions in a topic that has changed since the question.
func TestPositionsAnsweredLate(t *testing.T) {
	// asks opens a Node whose first question for the positions gets its answer once the
	// function is called that it returns: the one that say returns now, or that of the
	// group where there is none.
	asks := func(r *rig, say func(req kmsg.Request) kmsg.Response, change ...func(s *ingress.Subscription)) (n *node, answer func()) {
		var held atomic.Bool
		release := make(chan struct{})
		r.cluster.ControlKey(int16(kmsg.OffsetFetch), func(req kmsg.Request) (kmsg.Response, error, bool) {
			if held.Swap(true) {
				return nil, nil, false
			}
			var resp kmsg.Response
			if say != nil {
				resp = say(req)
			}
			r.cluster.SleepControl(func() { <-release })
			return resp, nil, resp != nil
		})
		// What the Node asks of the topics does not wait behind that question.
		keeps := int(r.cluster.CoordinatorFor(group))
		n = r.join(append(change, func(s *ingress.Subscription) { s.Addresses = []string{brokerAt(1 - keeps)} })...)
		r.until("asked for the positions", func() bool {
			r.settled()
			return held.Load()
		})
		return n, func() { close(release) }
	}
	// knows has the Node ask for its topics, until ok holds of the one that it reads.
	knows := func(n *node, ok func(f *feed) bool) {
		n.r.t.Helper()
		n.c.with(func() { n.c.lookSoon(n.c.clk.Now()) })
		n.r.until("aware of the topic", func() (known bool) {
			n.c.with(func() { known = ok(n.c.feeds["orders"]) })
			return known
		})
	}
	quiet := func(t *testing.T, nodes ...*node) {
		t.Helper()
		for _, n := range nodes {
			for _, l := range n.logged() {
				t.Errorf("the log says %+v", l)
			}
			if states := n.told(); len(states) != 1 || !states[0].Connected {
				t.Errorf("the states are %+v, want that the Node is connected, once", states)
			}
		}
	}
	t.Run("another topic of that name", func(t *testing.T) {
		bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
			words := r.begunAt(2)
			n, answer := asks(r, func(req kmsg.Request) kmsg.Response {
				return positionsOf(req, func(t *kmsg.OffsetFetchResponseGroupTopic) {
					t.Partitions[0].Offset, t.Partitions[0].Metadata = 1, &words
				})
			})
			if err := r.cluster.DeleteTopic("orders"); err != nil {
				t.Fatal(err)
			}
			if err := r.cluster.CreateTopic("orders", 2, nil); err != nil {
				t.Fatal(err)
			}
			r.write = nil // It knows the old one.
			r.put("orders", 0, "a", "b")
			id := r.cluster.TopicInfo("orders").TopicID
			knows(n, func(f *feed) bool { return f.id == id })
			answer()
			if got := texts(n.has(2)); !slices.Equal(got, []string{"a", "b"}) {
				t.Errorf("Work got %q, want all records of the new topic", got)
			}
			r.through("orders")
			n.close(0)
			// What the group has written down is about the new one.
			r.put("orders", 0, "c")
			m := r.join()
			m.has(1)
			r.through("orders")
			if got := texts(m.got()); !slices.Equal(got, []string{"c"}) {
				t.Errorf("Work of the next Node got %q, want what is new", got)
			}
			quiet(t, n, m)
		})
	})
	t.Run("a partition more", func(t *testing.T) {
		bubble(t, 2, topics(1, "orders"), func(t *testing.T, r *rig) {
			r.put("orders", 0, "done", "a")
			r.commit(nil, 0, 1, r.begunAt(1))
			n, answer := asks(r, nil, latest)
			r.partitions("orders", 2)
			r.put("orders", 1, "b")
			knows(n, func(f *feed) bool { return len(f.places) == 2 })
			// The group gives the Node the new one at once.
			n.c.with(func() { n.c.given(map[string][]int32{"orders": {0, 1}}, n.c.clk.Now()) })
			answer()
			if got := texts(n.has(2)); !same(got, []string{"a", "b"}) {
				t.Errorf("Work got %q", got)
			}
			r.through("orders")
			quiet(t, n)
		})
	})
}

// TestBegunByAnother checks that a Node which is about to begin for the group leaves the
// positions alone that another one has committed meanwhile.
func TestBegunByAnother(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "old", "a", "b")
		ends := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Count: -1})
		n := r.node(latest)
		n.holds(all)
		n.open()
		n.starting()
		words := r.begunAt(2)
		r.commit(n, 0, 1, words)
		r.commit(n, 1, 0, words)
		ends.Remove()
		if got := texts(n.has(1)); !slices.Equal(got, []string{"a"}) {
			t.Errorf("Work got %q, want the first record since the group began", got)
		}
		time.Sleep(time.Minute)
		if got, want := r.commits(), map[string]int64{"orders/0": 1, "orders/1": 0}; !maps.Equal(got, want) {
			t.Errorf("the group is at %v, want %v", got, want)
		}
		n.frees()
		n.has(2)
		r.through("orders")
	})
}

// TestBeginsLate checks that a Node which has stood still between its question for the ends
// of the partitions and the commit of them asks anew: others may have begun meanwhile.
func TestBeginsLate(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		var notes []time.Time
		r.watchRequests(kmsg.OffsetCommit, func(req kmsg.Request) {
			r.mu.Lock()
			defer r.mu.Unlock()
			for _, topic := range req.(*kmsg.OffsetCommitRequest).Topics {
				for _, p := range topic.Partitions {
					if n := noteIn(p.Metadata); n != nil {
						notes = append(notes, n.at)
					}
				}
			}
		})
		ends := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Partitions: []int32{1}, Count: -1})
		n := r.join(latest)
		n.starting()
		began := time.Now()
		n.c.with(func() {
			f := n.c.feeds["orders"]
			f.start.note.at = f.start.note.at.Add(-beginLate - time.Second)
			poke(n.c.files)
		})
		ends.Remove()
		n.connected()
		r.settled()
		var taken []time.Time
		r.with(func() { taken = slices.Clone(notes) })
		if len(taken) != 2 {
			t.Fatalf("the group has taken %d positions, want one of each partition", len(taken))
		}
		for _, at := range taken {
			if at.Before(began.Truncate(time.Millisecond)) {
				t.Errorf("the group has begun with the ends from %v ago", began.Sub(at))
			}
		}
		r.put("orders", 0, "a")
		n.has(1)
		r.through("orders")
	})
}

// TestBeginningNotTaken checks what becomes of a source at whose beginning the group does
// not take the positions of one topic: the other topic goes on, the state has the reason,
// the Node tries again at a pace, and it begins once the group takes them.
func TestBeginningNotTaken(t *testing.T) {
	ofOrders := func(req kmsg.Request) bool {
		return slices.ContainsFunc(req.(*kmsg.OffsetCommitRequest).Topics, func(t kmsg.OffsetCommitRequestTopic) bool { return t.Topic == "orders" })
	}
	for _, tc := range []struct {
		name string
		harm harm
		want reaction
		// most is how often the Node may try it within 10 minutes.
		most int
	}{
		{"refused", harmOf(kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Topic: "orders", Err: kerr.TopicAuthorizationFailed, Count: -1}), atOnce(messaging.ReasonNotReadable), 50},
		{"left out of the answer", inPlace(kmsg.OffsetCommit, func(*rig) func(req kmsg.Request) kmsg.Response {
			return func(req kmsg.Request) kmsg.Response {
				if ofOrders(req) {
					return req.ResponseKind()
				}
				return nil
			}
		}), lasting(), 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders", "bills"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "old")
				var tries atomic.Int64
				r.watchRequests(kmsg.OffsetCommit, func(req kmsg.Request) {
					if ofOrders(req) {
						tries.Add(1)
					}
				})
				_, end := tc.harm.begin(r)
				n := r.join(both, latest)
				r.until("begun in the other topic", func() bool { return len(r.commits()) == 2 })
				r.put("bills", 1, "a")
				n.has(1)
				r.through("bills")
				n.down(resilience.KindRefused, tc.want.reason)
				if at := n.told()[0].at; at < tc.want.after-time.Second || at > tc.want.after+3*time.Second {
					t.Errorf("the state has it after %v, want about %v", at, tc.want.after)
				}
				r.settled()
				before := tries.Load()
				time.Sleep(10 * time.Minute)
				r.settled()
				if got := int(tries.Load() - before); got < 10 || got > tc.most {
					t.Errorf("the Node has tried it %d times within 10 minutes, want %d at most", got, tc.most)
				}
				if at := r.commits(); len(at) != 2 || at["bills/1"] != 1 {
					t.Errorf("the group is at %v, want none in the topic", at)
				}
				if states := n.told(); len(states) != 1 {
					t.Errorf("the states are %+v, want one", states)
				}
				end()
				n.connected()
				r.put("orders", 0, "b")
				n.has(2)
				r.through("orders", "bills")
				if got := texts(n.got()); !slices.Equal(got, []string{"a", "b"}) {
					t.Errorf("Work got %q", got)
				}
			})
		})
	}
}

// TestCommitRefusedAsItLeaves checks that a partition whose position the group does not
// take goes to the other Node at once, and that this one gets its record once more.
func TestCommitRefusedAsItLeaves(t *testing.T) {
	bubble(t, 2, topics(4, "orders"), func(t *testing.T, r *rig) {
		from, to, leaving := r.moving()
		var parts []int32
		for _, j := range leaving {
			var part int32
			if _, err := fmt.Sscanf(strings.ReplaceAll(j.Position, "/", " "), "orders %d 0", &part); err != nil {
				t.Fatal(err)
			}
			parts = append(parts, part)
		}
		fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Topic: "orders", Partitions: parts, Err: kerr.TopicAuthorizationFailed, Count: -1})
		began := time.Now()
		for _, j := range leaving {
			j.end(true)
		}
		r.until("without them", func() bool {
			left := 0
			from.c.with(func() { left = len(from.c.lanes) })
			return left == 2
		})
		if took := time.Since(began); took > time.Second {
			t.Errorf("the Node let go of them after %v, want that it does at once", took)
		}
		if got := fault.Hits(); got == 0 {
			t.Error("the Node has not told the group what is done")
		}
		fault.Remove()
		r.spread(4, from, to)
		from.frees()
		r.through("orders")
		for _, j := range leaving {
			if !slices.Contains(places(to.got()), j.Position) {
				t.Errorf("the other Node got %q, want %s once more", places(to.got()), j.Position)
			}
		}
		if got := len(to.got()); got != 6 {
			t.Errorf("the other Node got %d records, want 6", got)
		}
		for _, n := range []*node{from, to} {
			if states := n.told(); len(states) != 1 || !states[0].Connected {
				t.Errorf("the states are %+v, want that the Node is connected, once", states)
			}
		}
	})
}
