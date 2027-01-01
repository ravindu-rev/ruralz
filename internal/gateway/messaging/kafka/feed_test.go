// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"

	"github.com/ravindu-rev/ruralz/internal/gateway/ingress"
	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
)

// both has a Node read the topics "orders" and "bills".
func both(s *ingress.Subscription) { s.Topics = []string{"orders", "bills"} }

// TestTopicThatIsNotThere checks that a source goes on with its other topics while the
// cluster does not have one of them, never creates it, and takes it up with all of its
// records once it is there.
func TestTopicThatIsNotThere(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start func(s *ingress.Subscription)
	}{{"earliest", func(*ingress.Subscription) {}}, {"latest", latest}} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, append(topics(2, "orders"), kfake.AllowAutoTopicCreation()), func(t *testing.T, r *rig) {
				n := r.join(both, tc.start)
				n.down(resilience.KindRefused, messaging.ReasonUnknownTopic)
				r.until("begun", func() bool { return tc.name == "earliest" || len(r.commits()) == 2 })
				r.put("orders", 0, "a")
				n.has(1)
				r.through("orders")
				time.Sleep(10 * time.Minute)
				if r.cluster.TopicInfo("bills") != nil {
					t.Fatal("the Node has created the topic")
				}
				if err := r.cluster.CreateTopic("bills", 2, nil); err != nil {
					t.Fatal(err)
				}
				r.put("bills", 1, "b")
				began := time.Now()
				n.has(2)
				if took := time.Since(began); took > lookEvery+time.Second {
					t.Errorf("the Node found the topic after %v, want %v at most", took, lookEvery)
				}
				n.connected()
				r.through("orders", "bills")
				if states := n.told(); len(states) != 2 {
					t.Errorf("the states are %+v, want that the topic is not there, and then that the Node is connected", states)
				}
			})
		})
	}
}

// TestTopicThatIsNotPermitted checks that a source goes on with its other topics while
// the Node may not read one of them, whichever request a broker refuses.
func TestTopicThatIsNotPermitted(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []kmsg.Key
	}{
		{"none of it", []kmsg.Key{kmsg.Metadata, kmsg.OffsetFetch, kmsg.ListOffsets, kmsg.Fetch, kmsg.OffsetCommit}},
		{"its position in the group", []kmsg.Key{kmsg.OffsetFetch}},
		{"its offsets", []kmsg.Key{kmsg.ListOffsets}},
		{"its records", []kmsg.Key{kmsg.Fetch}},
		{"a commit", []kmsg.Key{kmsg.OffsetCommit}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(2, "orders", "bills"), func(t *testing.T, r *rig) {
				r.put("orders", 0, "a")
				r.put("bills", 0, "b")
				asked := r.counts(tc.keys...)
				fault := r.cluster.Fault(kfake.Fault{Keys: tc.keys, Topic: "bills", Err: kerr.TopicAuthorizationFailed, Count: -1})
				n := r.join(both)
				n.down(resilience.KindRefused, messaging.ReasonNotReadable)
				if at := n.told()[len(n.told())-1].at; at > 2*time.Second {
					t.Errorf("the state has it after %v, want it at once", at)
				}
				r.through("orders")
				before := asked()
				time.Sleep(10 * time.Minute)
				// The others go on with two fetches a second, and one question about the topics
				// every ten.
				if got := asked() - before; got > 2*2*600+600 {
					t.Errorf("the Node has asked %d times in 10 minutes", got)
				}
				r.put("orders", 1, "c")
				r.through("orders")
				fault.Remove()
				n.connected()
				r.through("orders", "bills")
				if got := texts(n.got()); !same(got, []string{"a", "b", "c"}) {
					t.Errorf("Work got %q, want each record once", got)
				}
			})
		})
	}
}

// TestTopicGoesAway checks a topic that somebody deletes while the group reads it, and
// creates again later.
func TestTopicGoesAway(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []kfake.Opt
	}{{"with IDs of topics", nil}, {"without IDs of topics", older()}} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, append(topics(2, "orders", "bills"), tc.opts...), func(t *testing.T, r *rig) {
				r.put("orders", 0, "a", "b", "c")
				r.put("bills", 0, "d")
				n := r.join(both, latest)
				n.connected()
				r.put("orders", 0, "e")
				r.through("orders", "bills")
				if err := r.cluster.DeleteTopic("orders"); err != nil {
					t.Fatal(err)
				}
				n.down(resilience.KindRefused, messaging.ReasonUnknownTopic)
				r.put("bills", 0, "f")
				n.has(2)
				time.Sleep(time.Hour)
				if err := r.cluster.CreateTopic("orders", 3, nil); err != nil {
					t.Fatal(err)
				}
				r.write = nil
				r.put("orders", 0, "g")
				r.put("orders", 2, "h")
				n.connected()
				n.has(4)
				r.through("orders", "bills")
				if got := texts(n.got()); !same(got, []string{"e", "f", "g", "h"}) {
					t.Errorf("Work got %q", got)
				}
				if all := warnings(n); len(all) > 0 {
					t.Errorf("the log says %+v", all)
				}
			})
		})
	}
}

// TestBrokerLagsBehind checks that one broker which has not heard of a topic yet, or of
// its partitions, does not stop the source.
func TestBrokerLagsBehind(t *testing.T) {
	bubble(t, 2, topics(3, "orders"), func(t *testing.T, r *rig) {
		n := r.join()
		n.connected()
		var lag atomic.Int64
		r.cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
			if len(req.(*kmsg.MetadataRequest).Topics) == 0 || lag.Load() == 2 {
				return nil, nil, false
			}
			first := lag.Add(1) == 1
			r.cluster.KeepControl()
			resp := req.ResponseKind().(*kmsg.MetadataResponse)
			for i := range 2 {
				resp.Brokers = append(resp.Brokers, kmsg.MetadataResponseBroker{NodeID: int32(i), Host: "127.0.0.1", Port: int32(9092 + i)})
			}
			topic := kmsg.NewMetadataResponseTopic()
			topic.Topic, topic.TopicID = kmsg.StringPtr("orders"), r.cluster.TopicInfo("orders").TopicID
			if first {
				topic.ErrorCode, topic.TopicID = kerr.UnknownTopicOrPartition.Code, [16]byte{}
			} else {
				part := kmsg.NewMetadataResponseTopicPartition()
				topic.Partitions = append(topic.Partitions, part)
			}
			resp.Topics = append(resp.Topics, topic)
			return resp, nil, true
		})
		time.Sleep(time.Minute)
		if got := lag.Load(); got != 2 {
			t.Fatalf("the Node has asked a broker that lags behind %d times", got)
		}
		for part := range int32(3) {
			r.put("orders", part, "a")
		}
		n.has(3)
		r.through("orders")
		if states := n.told(); len(states) != 1 {
			t.Errorf("the states are %+v, want one", states)
		}
		if got := n.parts(); len(got) != 3 {
			t.Errorf("the Node has %q", got)
		}
	})
}

// TestManyTopics checks a source of many topics, more than one question is about.
func TestManyTopics(t *testing.T) {
	const many = maxNames + 20
	names := make([]string, many)
	for i := range names {
		names[i] = "t" + string(rune('0'+i/100)) + string(rune('0'+i/10%10)) + string(rune('0'+i%10))
	}
	bubble(t, 2, topics(1, names...), func(t *testing.T, r *rig) {
		r.put(names[0], 0, "first")
		r.put(names[many-1], 0, "last")
		n := r.join(func(s *ingress.Subscription) { s.Topics = append(slices.Clone(names), names[0]) })
		n.connected()
		if got := texts(n.has(2)); !same(got, []string{"first", "last"}) {
			t.Errorf("Work got %q", got)
		}
		if got := len(n.parts()); got != many {
			t.Errorf("the Node has %d partitions, want %d", got, many)
		}
		r.through(names[0], names[many-1])
	})
}
