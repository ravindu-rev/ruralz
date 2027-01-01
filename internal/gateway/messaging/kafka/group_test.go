// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// counts returns a function that returns how many requests of these kinds the
// cluster has got since then. Each takes the cluster a moment, so that one who asks
// without a pause does not stop the clock.
func (r *rig) counts(keys ...kmsg.Key) func() int {
	var n atomic.Int64
	for _, key := range keys {
		r.watchRequests(key, func(kmsg.Request) {
			n.Add(1)
			time.Sleep(time.Millisecond)
		})
	}
	return func() int {
		r.settled()
		return int(n.Load())
	}
}

// shares has the group give each member what f makes of its partitions from now on, as
// another program does that shares them out. A nil f leaves them as they are.
func (r *rig) shares(f func(got map[string][]int32) []byte) {
	r.mu.Lock()
	installed := r.share != nil
	r.share = func(all []kmsg.SyncGroupRequestGroupAssignment) {
		for i := range all {
			got, err := kgo.ParseConsumerSyncAssignment(all[i].MemberAssignment)
			if err != nil {
				r.t.Errorf("the partitions that the Node shares out: %v", err)
			}
			if f != nil {
				all[i].MemberAssignment = f(got)
			}
		}
	}
	r.mu.Unlock()
	if !installed {
		r.watchRequests(kmsg.SyncGroup, func(req kmsg.Request) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.share(req.(*kmsg.SyncGroupRequest).GroupAssignment)
		})
	}
}

// sharing returns the partitions as a group tells a member of them.
func sharing(got map[string][]int32) []byte {
	m := kmsg.NewConsumerMemberAssignment()
	for _, topic := range slices.Sorted(maps.Keys(got)) {
		t := kmsg.NewConsumerMemberAssignmentTopic()
		t.Topic, t.Partitions = topic, got[topic]
		m.Topics = append(m.Topics, t)
	}
	return m.AppendTo(nil)
}

// TestConsumeSharedOutWrongly checks what becomes of a source whose group gives the
// Node partitions that there cannot be: the source says so, and begins once the
// partitions are good ones.
func TestConsumeSharedOutWrongly(t *testing.T) {
	for _, tc := range []struct {
		name string
		give func(got map[string][]int32) []byte
	}{
		{"a number less than zero", func(map[string][]int32) []byte { return sharing(map[string][]int32{"orders": {-1}}) }},
		{"a number less than zero beside good ones", func(map[string][]int32) []byte { return sharing(map[string][]int32{"orders": {0, 1, -2147483648}}) }},
		{"a number less than zero in another topic", func(map[string][]int32) []byte { return sharing(map[string][]int32{"orders": {0}, "bills": {-1}}) }},
		{"bytes that are no partitions", func(map[string][]int32) []byte { return []byte("who knows") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "a")
				r.shares(tc.give)
				n := r.join()
				n.down(resilience.KindRefused, messaging.ReasonConsumer)
				time.Sleep(3 * time.Minute)
				r.settled()
				if got, parts := places(n.got()), n.parts(); len(got) > 0 || len(parts) > 0 {
					t.Errorf("the Node has the partitions %q and Work the records %q, want none", parts, got)
				}
				if all := n.told(); len(all) != 1 {
					t.Errorf("the states are %+v, want one", all)
				}
				r.shares(nil)
				n.connected()
				n.has(1)
				r.through("orders")
			})
		})
	}
}

// TestSharedOutOddly checks that a group may give the Node no partitions in no bytes, and
// that one of a topic which the source does not have changes nothing.
func TestSharedOutOddly(t *testing.T) {
	for _, tc := range []struct {
		name string
		give func(got map[string][]int32) []byte
		want []string
	}{
		{"no bytes", func(map[string][]int32) []byte { return nil }, nil},
		{"another topic", func(map[string][]int32) []byte {
			return sharing(map[string][]int32{"another": {0, 7}, "orders": {1}})
		}, []string{"orders/1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "a")
				r.put("orders", 1, "b")
				r.shares(tc.give)
				n := r.join()
				n.connected()
				time.Sleep(time.Minute)
				r.settled()
				if got := n.parts(); !slices.Equal(got, tc.want) {
					t.Errorf("the Node has %q, want %q", got, tc.want)
				}
				if got := len(n.got()); got != len(tc.want) {
					t.Errorf("Work got %d records, want %d", got, len(tc.want))
				}
				if all := n.told(); len(all) != 1 {
					t.Errorf("the states are %+v, want one", all)
				}
			})
		})
	}
}

// TestAssigned checks what the Node makes of the bytes that a group gives it: a broker has
// none for a member that the one which shares out the partitions has left out.
func TestAssigned(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    []byte
		want map[string][]int32
		ok   bool
	}{
		{"no bytes", nil, nil, true},
		{"no partitions", sharing(nil), nil, true},
		{"partitions", sharing(map[string][]int32{"a": {1, 0}, "b": {7}}), map[string][]int32{"a": {1, 0}, "b": {7}}, true},
		{"a part of them", sharing(map[string][]int32{"a": {1, 0}, "b": {7}})[:12], nil, false},
		{"a number less than zero", sharing(map[string][]int32{"a": {1, 0}, "b": {-7}}), nil, false},
	} {
		got, err := assigned(tc.p)
		if (err == nil) != tc.ok || !maps.EqualFunc(got, tc.want, slices.Equal[[]int32]) {
			t.Errorf("assigned of %s = %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}

// TestNobodyKeepsTheGroup checks that a request for the group which was made while that
// had a coordinator goes nowhere once it has none.
func TestNobodyKeepsTheGroup(t *testing.T) {
	b := newBare(t, 1<<20, 1, "orders")
	b.group.node, b.group.warm = noNode, b.clk.Now()
	if _, err := b.consult(t.Context(), kmsg.NewPtrHeartbeatRequest()); !errors.Is(err, errNoGroup) {
		t.Errorf("consult = %v, want %v", err, errNoGroup)
	}
}

// TestConsumeAbsentPartition checks what becomes of a partition that the group gives
// the Node although the topic does not have it: the others go on, the consumer asks
// for it at a pace, the state has it after a while, and once the topic has the
// partition the consumer reads it.
func TestConsumeAbsentPartition(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.put("orders", 0, "a")
		r.put("orders", 1, "b")
		r.shares(func(got map[string][]int32) []byte {
			return sharing(map[string][]int32{"orders": append(got["orders"], 2, 1000)})
		})
		positions, metadata := r.counts(kmsg.OffsetFetch), r.counts(kmsg.Metadata)
		n := r.join()
		n.has(2)
		r.through("orders")
		if s := n.state(); s != (messaging.State{}) {
			t.Errorf("the state is %+v before anybody can know that the partitions do not come", s)
		}
		n.down(resilience.KindRefused, messaging.ReasonConsumer)
		if at := n.told()[0].at; at < electionTime || at > electionTime+2*time.Second {
			t.Errorf("the state has it after %v, want about %v", at, electionTime)
		}
		if got := positions(); got > 2 {
			t.Errorf("the Node asked %d times for the positions of the group", got)
		}
		if got := metadata(); got < unknownTries || got > unknownTries+5 {
			t.Errorf("the Node asked %d times for the topics, want about %d", got, unknownTries)
		}
		before, asked := positions(), metadata()
		time.Sleep(time.Minute)
		if got := positions() - before; got != 0 {
			t.Errorf("the Node asked %d times more for the positions within a minute", got)
		}
		if got, want := metadata()-asked, int(time.Minute/lookEvery); got > want+1 {
			t.Errorf("the Node asked %d times more for the topics within a minute, want %d", got, want)
		}
		r.put("orders", 0, "c")
		n.has(3)
		r.through("orders")
		if got, want := n.parts(), []string{"orders/0", "orders/1", "orders/2", "orders/1000"}; !slices.Equal(got, want) {
			t.Errorf("the Node has %q, want %q", got, want)
		}

		r.shares(sharing)
		r.partitions("orders", 3)
		r.put("orders", 2, "d")
		n.connected()
		if got := texts(n.has(4)); !same(got, []string{"a", "b", "c", "d"}) {
			t.Errorf("Work got %q", got)
		}
		r.through("orders")
	})
}

// partitions makes the partitions of a topic that many.
func (r *rig) partitions(topic string, n int32) {
	r.t.Helper()
	req := kmsg.NewPtrCreatePartitionsRequest()
	t := kmsg.NewCreatePartitionsRequestTopic()
	t.Topic, t.Count = topic, n
	req.Topics = append(req.Topics, t)
	resp := r.admin(req).(*kmsg.CreatePartitionsResponse)
	if code := resp.Topics[0].ErrorCode; code != 0 {
		r.t.Fatalf("add partitions to %s: %v", topic, brokerError(code, nil))
	}
	r.write = nil // It knows the old ones.
}

// TestConsumePanic checks that a panic anywhere in the consumer ends none of its
// parts for good: the consumer begins anew, goes on where the group is, and can be
// closed.
func TestConsumePanic(t *testing.T) {
	for _, tc := range []struct {
		name string
		// harm does something to the consumer on which that part of it panics.
		harm func(c *consumer)
	}{
		{"of who judges the state", func(c *consumer) {
			c.lanes[spot{topic: "orders"}].feed = nil
			c.changed = true
		}},
		{"of who beats time", func(c *consumer) { c.room = nil }},
		{"of who commits", func(c *consumer) {
			c.feeds["orders"].start = &beginning{ends: []*probe{nil}}
			c.lanes[spot{topic: "orders"}].step = unplaced
			poke(c.files)
		}},
		{"of who keeps the place in the group", func(c *consumer) {
			c.lanes[spot{topic: "orders"}].leaving = true
			c.room = nil
			poke(c.sits)
		}},
		{"of who looks for the topics", func(c *consumer) {
			c.feeds["orders"] = nil
			c.looks = time.Time{}
			poke(c.asks)
		}},
		{"of who reads an answer", func(c *consumer) { c.fetchers[c.feeds["orders"].places[0].leader].buf = nil }},
		{"of who plans a fetch", func(c *consumer) {
			c.feeds["orders"].start = &beginning{ends: []*probe{nil}}
			c.stir(c.lanes[spot{topic: "orders"}])
		}},
		{"of who hands a record to Work", func(c *consumer) {
			l := c.lanes[spot{topic: "orders"}]
			l.queue = []*item{{raw: raw{count: -1}}}
			c.start(l)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "a")
				n := r.join()
				n.connected()
				n.has(1)
				r.through("orders")
				n.c.with(func() { tc.harm(n.c) })
				r.until("fallen", func() bool { return len(n.logged()) > 0 })
				for _, l := range n.logged() {
					if l.text != "an event source of Kafka panicked; it begins anew" || l.attrs["error"] == "" {
						t.Errorf("the log says %+v", l)
					}
				}
				r.put("orders", 0, "b")
				r.put("orders", 1, "c")
				if got := texts(n.has(3)); !same(got, []string{"a", "b", "c"}) {
					t.Errorf("Work got %q, want each record once", got)
				}
				n.connected()
				r.through("orders")
				if all := n.told(); len(all) != 3 || !all[0].Connected || all[1].Err.Kind != resilience.KindReset || !all[2].Connected {
					t.Errorf("the states are %+v, want one that is an end of the connection", all)
				}
			})
		})
	}
}

// TestUnlockPanicking checks that a panic is not lost in the unlock that runs while
// it goes on, and that it leaves the mutex free.
func TestUnlockPanicking(t *testing.T) {
	b := newBare(t, 1<<20, 1, "orders")
	got := func() (v any) {
		defer func() { v = recover() }()
		b.with(func() {
			b.changed = true
			panic("a fault of the caller")
		})
		return nil
	}()
	if got != "a fault of the caller" {
		t.Errorf("recover() = %v, want the panic of the caller", got)
	}
	if !b.mu.TryLock() {
		t.Fatal("the mutex is still locked")
	}
	b.mu.Unlock()
}

// TestConsumeTopicMadeAgain checks that a source goes on with a topic that somebody
// deletes and creates again with fewer partitions, at any time. Where the topics have
// IDs the consumer knows that all records of the new one are newer than the group.
func TestConsumeTopicMadeAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []kfake.Opt
		// hold says that no broker tells where a partition ends until the topic is
		// there again, so that the group is about to begin.
		hold bool
		want []string
	}{
		{name: "while the group begins", hold: true, want: []string{"a", "b", "c"}},
		{name: "while the group begins, and brokers that have no IDs of topics", hold: true, opts: older(), want: []string{"c"}},
		{name: "while the group reads it", want: []string{"a", "b", "c"}},
		{name: "while the group reads it, and brokers that have no IDs of topics", opts: older(), want: []string{"a", "b", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, append(topics(4, "orders"), tc.opts...), func(t *testing.T, r *rig) {
				r.put("orders", 3, "old")
				var fault *kfake.FaultHandle
				if tc.hold {
					fault = r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Count: -1})
				}
				n := r.join(latest)
				if tc.hold {
					r.until("about to begin", func() (ok bool) {
						n.c.with(func() { ok = n.c.feeds["orders"].start != nil })
						return ok
					})
				} else {
					n.connected()
				}
				if err := r.cluster.DeleteTopic("orders"); err != nil {
					t.Fatal(err)
				}
				if err := r.cluster.CreateTopic("orders", 1, nil); err != nil {
					t.Fatal(err)
				}
				r.write = nil // It knows the old one.
				r.put("orders", 0, "a", "b")
				n.net.drop("") // So that the Node asks for its topics.
				r.until("aware of the new topic", func() (ok bool) {
					n.c.with(func() { ok = len(n.c.feeds["orders"].places) == 1 })
					return ok
				})
				if fault != nil {
					fault.Remove()
				}
				r.until("begun", func() bool { return r.committed(0) == 2 })
				r.put("orders", 0, "c")
				if got := texts(n.has(len(tc.want))); !slices.Equal(got, tc.want) {
					t.Errorf("Work got %q, want %q", got, tc.want)
				}
				n.connected()
				r.through("orders")
				if got := n.parts(); !slices.Equal(got, []string{"orders/0"}) {
					t.Errorf("the Node has %q", got)
				}
				for _, l := range n.logged() {
					t.Errorf("the log says %+v", l)
				}
			})
		})
	}
}

// stranger has another program be a member of the group, by the protocol of a Node,
// which says what nobody can read: of itself, and of the partitions of all where it has to
// share them out. leave ends that.
func (r *rig) stranger() (leave func()) {
	r.t.Helper()
	words := []byte("who knows")
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokerAt(0)), kgo.Dialer(r.net.reach), kgo.DisableClientMetrics())
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(r.t.Context())
	over, id := make(chan struct{}), ""
	// turn joins the group, and stays until that shares out its partitions once more.
	turn := func() {
		defer time.Sleep(time.Second)
		join := kmsg.NewPtrJoinGroupRequest()
		join.Group, join.MemberID, join.ProtocolType = group, id, protocolType
		join.SessionTimeoutMillis, join.RebalanceTimeoutMillis = 45_000, 60_000
		how := kmsg.NewJoinGroupRequestProtocol()
		how.Name, how.Metadata = kgo.CooperativeStickyBalancer().ProtocolName(), words
		join.Protocols = append(join.Protocols, how)
		in, err := join.RequestWith(ctx, cl)
		if err != nil {
			return
		}
		if id = in.MemberID; in.ErrorCode != 0 {
			return
		}
		sync := kmsg.NewPtrSyncGroupRequest()
		sync.Group, sync.MemberID, sync.Generation = group, id, in.Generation
		sync.ProtocolType, sync.Protocol = in.ProtocolType, in.Protocol
		for _, m := range in.Members {
			give := kmsg.NewSyncGroupRequestGroupAssignment()
			give.MemberID, give.MemberAssignment = m.MemberID, words
			sync.GroupAssignment = append(sync.GroupAssignment, give)
		}
		for got, err := sync.RequestWith(ctx, cl); err == nil && got.ErrorCode == 0; {
			time.Sleep(time.Second)
			beat := kmsg.NewPtrHeartbeatRequest()
			beat.Group, beat.MemberID, beat.Generation = group, id, in.Generation
			if said, err := beat.RequestWith(ctx, cl); err != nil || said.ErrorCode != 0 {
				return
			}
		}
	}
	go func() {
		defer close(over)
		defer cl.Close()
		for ctx.Err() == nil {
			turn()
		}
		bye := kmsg.NewPtrLeaveGroupRequest()
		bye.Group, bye.MemberID = group, id
		member := kmsg.NewLeaveGroupRequestMember()
		member.MemberID = id
		bye.Members = append(bye.Members, member)
		_, _ = bye.RequestWith(context.WithoutCancel(ctx), cl)
	}()
	return func() {
		stop()
		<-over
	}
}

// TestUnreadableMember checks what the state has when the Node has to share out the
// partitions of a group with a member that it cannot read, and that it goes on once
// that one has left.
func TestUnreadableMember(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		leave := r.stranger()
		n.down(resilience.KindRefused, messaging.ReasonConsumer)
		if at := n.told()[1].at; at > 2*beatEvery {
			t.Errorf("the state has it after %v, want it at once", at)
		}
		joined := r.counts(kmsg.SyncGroup)
		time.Sleep(10 * time.Minute)
		if got := n.told(); len(got) != 2 {
			t.Errorf("the states are %+v, want two", got)
		}
		leave()
		if got := joined(); got > 100 {
			t.Errorf("the members have asked for their partitions %d times in 10 minutes", got)
		}
		n.connected()
		r.put("orders", 0, "a")
		r.put("orders", 1, "b")
		n.has(2)
		r.through("orders")
	})
}

// TestTopicsOfOthers checks that a Node shares out the topics of the other members too,
// and again when one of those gets more partitions.
func TestTopicsOfOthers(t *testing.T) {
	bubble(t, 2, topics(2, "orders", "bills"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		m := r.join(both)
		want := []string{"bills/0", "bills/1"}
		r.until("shared out", func() bool {
			got := m.parts()
			return slices.Contains(got, want[0]) && slices.Contains(got, want[1])
		})
		m.connected()
		r.partitions("bills", 4)
		r.put("bills", 3, "a")
		began := time.Now()
		m.has(1)
		if took := time.Since(began); took > lookEvery+2*beatEvery {
			t.Errorf("the group had the new partition after %v, want %v at most", took, lookEvery+2*beatEvery)
		}
		r.through("bills")
		if got := len(n.parts()) + len(m.parts()); got != 6 {
			t.Errorf("the Nodes have %q and %q, want 6 partitions in all", n.parts(), m.parts())
		}
		for _, x := range []*node{n, m} {
			if states := x.told(); len(states) != 1 || !states[0].Connected {
				t.Errorf("the states are %+v, want that the Node is connected, once", states)
			}
		}
	})
}

// TestCounts checks how many partitions of a topic a Node shares out, for what a broker
// says of it: none less because of one that lags behind.
func TestCounts(t *testing.T) {
	const had = 3
	says := func(code int16, id [16]byte, n int) *kmsg.MetadataResponseTopic {
		topic := kmsg.NewMetadataResponseTopic()
		topic.ErrorCode, topic.TopicID = code, id
		topic.Partitions = make([]kmsg.MetadataResponseTopicPartition, n)
		return &topic
	}
	same := idOf("orders")
	for _, tc := range []struct {
		name string
		says *kmsg.MetadataResponseTopic
		// before is what other answers have done to the topic.
		before func(f *feed)
		// own is how many it has for a topic of the Node, and other for one that it
		// shares out for other members alone.
		own, other int32
	}{
		{name: "nothing", own: had, other: had},
		{name: "as many", says: says(0, same, had), own: had, other: had},
		{name: "more", says: says(0, same, had+1), own: had + 1, other: had + 1},
		{name: "fewer", says: says(0, same, 1), own: had, other: 1},
		{name: "fewer again and again", says: says(0, same, 1), before: func(f *feed) { f.old = oldTries }, own: 1, other: 1},
		{name: "fewer of another topic with the same name", says: says(0, idOf("another"), 1), own: 1, other: 1},
		{name: "no such topic", says: says(kerr.UnknownTopicOrPartition.Code, [16]byte{}, 0), own: had, other: 0},
		{name: "no such topic again and again", says: says(kerr.UnknownTopicOrPartition.Code, [16]byte{}, 0), before: func(f *feed) { f.unknown = unknownTries }, own: 0, other: 0},
		{name: "no name for a topic", says: says(kerr.InvalidTopicException.Code, [16]byte{}, 0), own: 0, other: 0},
		{name: "not for this user", says: says(kerr.TopicAuthorizationFailed.Code, [16]byte{}, 0), own: 0, other: 0},
		{name: "no leader", says: says(kerr.LeaderNotAvailable.Code, same, 0), own: had, other: had},
		{name: "another error", says: says(kerr.UnknownServerError.Code, same, 0), own: had, other: had},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBare(t, 1<<20, had, "orders")
			b.consumer.plan = map[string]int32{"bills": had}
			if tc.before != nil {
				tc.before(b.feeds["orders"])
			}
			if got := b.counts("orders", tc.says); got != tc.own {
				t.Errorf("the topic of the Node has %d partitions, want %d", got, tc.own)
			}
			if got := b.counts("bills", tc.says); got != tc.other {
				t.Errorf("the topic of another member has %d partitions, want %d", got, tc.other)
			}
		})
	}
}
