// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"

	"github.com/ravindu-rev/ruralz/internal/gateway/messaging"
	"github.com/ravindu-rev/ruralz/internal/gateway/upstream/resilience"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// question is a metadata request with topics in it.
type question struct {
	at    time.Time
	names []string
}

// watchQuestions returns a function that gives the questions about topics so far.
// It fails the test for one that asks for every topic or lets a broker create
// one.
func (r *rig) watchQuestions() func() []question {
	var all []question
	r.watchRequests(kmsg.Metadata, func(req kmsg.Request) {
		m := req.(*kmsg.MetadataRequest)
		if m.Topics == nil || m.AllowAutoTopicCreation {
			r.t.Errorf("a metadata request asks for every topic (%t) or lets the broker create one (%t)", m.Topics == nil, m.AllowAutoTopicCreation)
		}
		if len(m.Topics) == 0 {
			return
		}
		q := question{at: time.Now()}
		for _, t := range m.Topics {
			q.names = append(q.names, *t.Topic)
		}
		all = append(all, q)
	})
	return func() []question {
		// The cluster has seen what the client sent once both are idle.
		r.settled()
		return all
	}
}

// remembers returns how many topics the client remembers, and how many names
// without one.
func (r *rig) remembers() (known, strange int) {
	r.pub.mu.Lock()
	defer r.pub.mu.Unlock()
	known, strange = r.pub.known.Len(), r.pub.strange.Len()
	if n := len(r.pub.topics); n != known+strange || len(r.pub.due) > n {
		r.t.Errorf("the client has %d topics in its lists, %d by name and %d to ask for", known+strange, n, len(r.pub.due))
	}
	return known, strange
}

// use publishes to the topic "orders" every minute for d, so that the client keeps
// it.
func (r *rig) use(d time.Duration) {
	r.t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); {
		r.must("orders", "", "v")
		time.Sleep(time.Minute)
	}
}

// TestNeverCreatesATopic checks that a topic that is missing stays missing,
// whatever the broker would allow.
func TestNeverCreatesATopic(t *testing.T) {
	bubble(t, 1, []kfake.Opt{kfake.AllowAutoTopicCreation()}, func(t *testing.T, r *rig) {
		questions := r.watchQuestions()
		r.open()
		s := r.send("orders", "", "v")
		r.failed(s, resilience.KindRefused, messaging.ReasonUnknownTopic)
		// The library asks for the cluster by itself after an hour.
		time.Sleep(2 * time.Hour)
		if n := len(questions()); n != unknownTries {
			t.Errorf("%d questions about the topic, want %d", n, unknownTries)
		}
		if r.cluster.TopicInfo("orders") != nil {
			t.Error("the topic is there now")
		}
	})
}

// TestUnknownTopic checks how long a message waits for a topic that is missing,
// and how often the client asks for it.
func TestUnknownTopic(t *testing.T) {
	bubble(t, 1, topics(1, "orders"), func(t *testing.T, r *rig) {
		questions := r.watchQuestions()
		r.open()
		r.must("orders", "", "v")
		first := r.send("absent", "", "v")
		r.failed(first, resilience.KindRefused, messaging.ReasonUnknownTopic)
		// Two pauses after an answer: 100 to 200 ms, and 200 to 400 ms.
		if first.took < 300*time.Millisecond || first.took > 600*time.Millisecond {
			t.Errorf("the message waited %v for its topic", first.took)
		}
		refused := time.Now()
		for time.Since(refused) < refusalAge {
			if s := r.send("absent", "", "v"); s.took != 0 {
				t.Fatalf("a message for a topic that is known to be missing took %v", s.took)
			}
			time.Sleep(refusalAge / 50)
		}
		if n := len(questions()); n != 1+unknownTries {
			t.Errorf("%d questions about topics, want %d", n, 1+unknownTries)
		}
		if err := r.cluster.CreateTopic("absent", 1, nil); err != nil {
			t.Fatal(err)
		}
		r.must("absent", "", "v")
	})
}

// TestTopicCreatedMeanwhile checks that a message reaches a topic of which the
// broker has not heard at first.
func TestTopicCreatedMeanwhile(t *testing.T) {
	bubble(t, 1, nil, func(t *testing.T, r *rig) {
		r.open()
		s := r.publish(t.Context(), message("orders", "", "v"))
		time.Sleep(50 * time.Millisecond)
		if err := r.cluster.CreateTopic("orders", 1, nil); err != nil {
			t.Fatal(err)
		}
		if err := s.end(); err != nil || !s.receipt.Stored {
			t.Errorf("Publish = %v, %v", s.receipt, err)
		}
	})
}

// TestManyWrongNames checks that wrong names, however many, cost the brokers ten
// small questions a second and the client a bounded memory, and that they hold
// back no message for a topic that is there.
func TestManyWrongNames(t *testing.T) {
	bubble(t, 1, topics(1, "orders", "late"), func(t *testing.T, r *rig) {
		questions := r.watchQuestions()
		r.open()
		r.must("orders", "", "v")
		var all []*sent
		for i := range 3000 {
			all = append(all, r.publish(t.Context(), message(fmt.Sprintf("absent-%04d", i), "", "v")))
			time.Sleep(time.Millisecond)
			if i%300 == 0 {
				if s := r.must("orders", "", "v"); s.took != 0 {
					t.Errorf("a message for a known topic took %v", s.took)
				}
			}
		}
		if s := r.must("late", "", "v"); s.took > 2*time.Second {
			t.Errorf("the first message of a topic that is there took %v", s.took)
		}
		for _, s := range all {
			_ = s.end()
			r.failed(s, resilience.KindRefused, messaging.ReasonUnknownTopic)
			if s.took > r.set.ConnectTimeout {
				t.Errorf("a message for a wrong name took %v", s.took)
			}
		}
		asked := questions()
		for i, q := range asked {
			if len(q.names) > maxNames {
				t.Errorf("a question has %d names, want %d at most", len(q.names), maxNames)
			}
			for j, first := range asked[:i] {
				if n, most := i-j+1, topicsBurst+int(q.at.Sub(first.at)/topicsGap); n > most {
					t.Fatalf("%d questions within %v, want %d at most", n, q.at.Sub(first.at), most)
				}
			}
		}
		time.Sleep(lookEvery)
		if known, strange := r.remembers(); known != 2 || strange > maxTopics {
			t.Errorf("the client remembers %d topics and %d wrong names, want 2 and %d at most", known, strange, maxTopics)
		}
		time.Sleep(topicIdle)
		if known, strange := r.remembers(); known != 0 || strange != 0 {
			t.Errorf("the client still remembers %d topics and %d wrong names that nobody uses", known, strange)
		}
	})
}

// TestForgetsTopics checks that the client remembers no more than so many topics,
// those used last, and that the others go on working.
func TestForgetsTopics(t *testing.T) {
	names := make([]string, maxTopics+50)
	for i := range names {
		names[i] = fmt.Sprintf("topic-%04d", i)
	}
	bubble(t, 1, topics(1, names...), func(t *testing.T, r *rig) {
		r.open()
		for round := range 2 {
			for _, name := range names {
				if s := r.must(name, "k", fmt.Sprint(round)); s.receipt.Offset != int64(round) {
					t.Errorf("round %d of %s has offset %d", round, name, s.receipt.Offset)
				}
			}
			if known, strange := r.remembers(); known != maxTopics || strange != 0 {
				t.Errorf("the client remembers %d topics and %d wrong names, want %d and none", known, strange, maxTopics)
			}
		}
	})
}

// TestTopicsInUseStay checks that the client forgets no topic that a message
// waits for, even where more than it likes to remember have one.
func TestTopicsInUseStay(t *testing.T) {
	names := make([]string, maxTopics+20)
	for i := range names {
		names[i] = fmt.Sprintf("topic-%04d", i)
	}
	bubble(t, 1, topics(1, names...), func(t *testing.T, r *rig) {
		r.set.ConnectTimeout = time.Minute
		r.set.Timeout = time.Minute
		r.open()
		r.connected()
		fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Metadata}, Err: kerr.LeaderNotAvailable, Count: -1})
		var all []*sent
		for _, name := range names {
			all = append(all, r.publish(t.Context(), message(name, "", "v")))
			time.Sleep(time.Millisecond)
		}
		fault.Remove()
		for i, s := range all {
			if err := s.end(); err != nil {
				t.Errorf("message %d: %v", i, err)
			}
		}
	})
}

// TestDeletedTopic checks how a message ends whose topic somebody has deleted
// since the client used it.
func TestDeletedTopic(t *testing.T) {
	bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "k", "v")
		if err := r.cluster.DeleteTopic("orders"); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			s := r.send("orders", "k", "v")
			r.failed(s, resilience.KindRefused, messaging.ReasonUnknownTopic)
			if s.took > time.Second {
				t.Errorf("the message took %v", s.took)
			}
		}
	})
}

// TestTopicCreatedAgain checks that messages go on after somebody has deleted
// their topic and created it again, with other partitions.
func TestTopicCreatedAgain(t *testing.T) {
	for _, tc := range []struct {
		name         string
		before, then int32
	}{{"fewer", 6, 2}, {"more", 2, 6}, {"as many", 3, 3}} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 2, topics(tc.before, "orders"), func(t *testing.T, r *rig) {
				r.open()
				for i := range 12 {
					r.must("orders", fmt.Sprint(i), "before")
				}
				if err := r.cluster.DeleteTopic("orders"); err != nil {
					t.Fatal(err)
				}
				if err := r.cluster.CreateTopic("orders", tc.then, nil); err != nil {
					t.Fatal(err)
				}
				var all []*sent
				for i := range 12 {
					all = append(all, r.publish(t.Context(), message("orders", fmt.Sprint(i), fmt.Sprint(i))))
				}
				var want []string
				for i, s := range all {
					if err := s.end(); err != nil {
						t.Errorf("message %d: %v", i, err)
					}
					want = append(want, fmt.Sprint(i))
				}
				got := values(r.stored())
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("the new topic has %q, want %q", got, want)
				}
			})
		})
	}
}

// TestFewerPartitionsWithoutIDs checks the same with brokers that do not tell
// whether a topic is still the same one. Messages for a partition that is not
// there any more then fail where the broker may have them, and the next ones
// arrive.
func TestFewerPartitionsWithoutIDs(t *testing.T) {
	opts := append(topics(6, "orders"), kfake.MaxVersions(kversion.V2_7_0()))
	bubble(t, 2, opts, func(t *testing.T, r *rig) {
		r.open()
		for i := range 6 {
			r.must("orders", keyOf(i, 6), "before")
		}
		if err := r.cluster.DeleteTopic("orders"); err != nil {
			t.Fatal(err)
		}
		if err := r.cluster.CreateTopic("orders", 2, nil); err != nil {
			t.Fatal(err)
		}
		var want []string
		for i := range 6 {
			value := fmt.Sprint(i)
			if s := r.send("orders", keyOf(i, 6), value); s.err != nil {
				r.failed(s, resilience.KindRefused, messaging.ReasonBusy)
			} else {
				want = append(want, value)
			}
			r.must("orders", keyOf(i, 6), "again "+value)
			want = append(want, "again "+value)
		}
		got := values(r.stored())
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("the new topic has %q, want %q", got, want)
		}
	})
}

// TestLaggingBroker checks that an answer that names an earlier leader than the
// client knows changes nothing, unless brokers keep saying so.
func TestLaggingBroker(t *testing.T) {
	bubble(t, 2, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.lead(0)
		r.open()
		r.must("orders", "", "v")
		// The answer that a broker that lags behind gives: node 0 leads.
		req := aboutTopics([]string{"orders"})
		old := r.admin(req).(*kmsg.MetadataResponse)
		r.lead(1)
		r.must("orders", "", "v")
		r.cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			if len(req.(*kmsg.MetadataRequest).Topics) == 0 {
				return nil, nil, false
			}
			resp := *old
			resp.SetVersion(req.GetVersion())
			return &resp, nil, true
		})
		strayed := 0
		r.cluster.ControlKey(int16(kmsg.Produce), func(kmsg.Request) (kmsg.Response, error, bool) {
			if r.cluster.CurrentNode() == 0 {
				strayed++
			}
			return nil, nil, false
		})
		r.use(2 * topicAge)
		r.settled()
		if strayed != 0 {
			t.Errorf("%d messages went to the broker that leads no more", strayed)
		}
		// Node 0 leads again, and no answer has a later epoch: so it is after the
		// cluster has lost what it knew.
		r.lead(0)
		if s := r.must("orders", "", "v"); s.took > r.set.ConnectTimeout {
			t.Errorf("the message took %v", s.took)
		}
	})
}

// TestPartitionsAdded checks that the client uses the partitions that a topic gets,
// and that an answer without them changes nothing, unless brokers keep saying so.
func TestPartitionsAdded(t *testing.T) {
	bubble(t, 1, topics(2, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "v")
		// The answer that a broker that lags behind gives.
		old := r.admin(aboutTopics([]string{"orders"})).(*kmsg.MetadataResponse)
		more := kmsg.NewCreatePartitionsRequestTopic()
		more.Topic, more.Count = "orders", 4
		req := kmsg.NewPtrCreatePartitionsRequest()
		req.Topics = append(req.Topics, more)
		if a := r.admin(req).(*kmsg.CreatePartitionsResponse).Topics[0]; a.ErrorCode != 0 {
			t.Fatal(kerr.ErrorForCode(a.ErrorCode))
		}
		last := keyOf(3, 4)
		r.use(topicAge + 2*time.Minute)
		if s := r.must("orders", last, "v"); s.receipt.Partition != 3 {
			t.Errorf("the message went to partition %d, want 3", s.receipt.Partition)
		}
		var asked atomic.Int64
		r.cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
			r.cluster.KeepControl()
			if len(req.(*kmsg.MetadataRequest).Topics) == 0 {
				return nil, nil, false
			}
			asked.Add(1)
			resp := *old
			resp.SetVersion(req.GetVersion())
			return &resp, nil, true
		})
		for range 15 {
			if s := r.must("orders", last, "v"); s.receipt.Partition != 3 {
				t.Errorf("the message went to partition %d, want 3", s.receipt.Partition)
			}
			time.Sleep(time.Minute)
		}
		if n := asked.Load(); n < 2 {
			t.Errorf("the client asked %d times, want once in %v", n, topicAge)
		}
		// Now no broker has that partition: so it is after the cluster has lost what
		// it knew.
		r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Produce}, Topic: "orders", Partitions: []int32{2, 3}, Err: kerr.UnknownTopicOrPartition, Count: -1})
		s := r.send("orders", last, "v")
		r.failed(s, resilience.KindRefused, messaging.ReasonBusy)
		if s.took > 2*time.Second {
			t.Errorf("the message took %v", s.took)
		}
		if s := r.must("orders", last, "v"); s.receipt.Partition > 1 {
			t.Errorf("the message went to partition %d, want 0 or 1", s.receipt.Partition)
		}
	})
}

// TestMetadataCodes checks what a message meets when the brokers do not say where
// its topic is.
func TestMetadataCodes(t *testing.T) {
	for _, tc := range []struct {
		err    *kerr.Error
		reason messaging.Reason
		// questions is how many the client asks, 0 for as many as the time allows.
		questions int
	}{
		{kerr.UnknownTopicOrPartition, messaging.ReasonUnknownTopic, unknownTries},
		{kerr.InvalidTopicException, messaging.ReasonUnknownTopic, 1},
		{kerr.TopicAuthorizationFailed, messaging.ReasonNotAllowed, 1},
		{kerr.LeaderNotAvailable, messaging.ReasonBusy, 0},
		{kerr.UnknownServerError, messaging.ReasonBusy, 0},
	} {
		t.Run(tc.err.Message, func(t *testing.T) {
			bubble(t, 1, topics(1, "orders", "others"), func(t *testing.T, r *rig) {
				questions := r.watchQuestions()
				fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Metadata}, Topic: "orders", Err: tc.err, Count: -1})
				r.open()
				s := r.send("orders", "", "v")
				r.failed(s, resilience.KindRefused, tc.reason)
				switch n := len(questions()); {
				case tc.questions > 0 && n != tc.questions:
					t.Errorf("%d questions, want %d", n, tc.questions)
				case tc.questions == 0 && (s.took != r.set.ConnectTimeout || n < 5 || n > 20):
					t.Errorf("the message waited %v with %d questions, want the connectTimeout of %v", s.took, n, r.set.ConnectTimeout)
				}
				r.must("others", "", "v")
				fault.Remove()
				time.Sleep(refusalAge)
				r.must("orders", "", "v")
			})
		})
	}
}

// leaders has broker 0, the only one, answer each question about topic with the
// leaders of its n partitions that of gives, until the returned function is
// called.
func (r *rig) leaders(topic string, n int32, of func(part int32) int32) (end func()) {
	var over atomic.Bool
	r.cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		r.cluster.KeepControl()
		if len(req.(*kmsg.MetadataRequest).Topics) == 0 || over.Load() {
			return nil, nil, false
		}
		resp := req.ResponseKind().(*kmsg.MetadataResponse)
		b := kmsg.NewMetadataResponseBroker()
		b.Host, b.Port = "127.0.0.1", 9092
		resp.Brokers = append(resp.Brokers, b)
		a := kmsg.NewMetadataResponseTopic()
		a.Topic = &topic
		for i := range n {
			part := kmsg.NewMetadataResponseTopicPartition()
			part.Partition, part.Leader, part.LeaderEpoch = i, of(i), 9
			if part.Leader == noNode {
				part.ErrorCode = kerr.LeaderNotAvailable.Code
			}
			a.Partitions = append(a.Partitions, part)
		}
		resp.Topics = append(resp.Topics, a)
		return resp, nil, true
	})
	return func() { over.Store(true) }
}

// TestLeaderOfNobody checks that a message waits for a partition without a leader,
// where it cannot go to another one.
func TestLeaderOfNobody(t *testing.T) {
	bubble(t, 1, topics(3, "orders"), func(t *testing.T, r *rig) {
		r.open()
		r.must("orders", "", "v")
		var elected atomic.Bool
		r.leaders("orders", 3, func(part int32) int32 {
			if part == 1 && !elected.Load() {
				return noNode
			}
			return 0
		})
		r.use(topicAge + 2*time.Minute)
		for range 20 {
			if s := r.must("orders", "", "v"); s.receipt.Partition == 1 || s.took != 0 {
				t.Errorf("a message without a key went to partition %d after %v", s.receipt.Partition, s.took)
			}
		}
		s := r.send("orders", keyOf(1, 3), "v")
		r.failed(s, resilience.KindRefused, messaging.ReasonBusy)
		if s.took != r.set.ConnectTimeout {
			t.Errorf("the message waited %v for a leader, want the connectTimeout of %v", s.took, r.set.ConnectTimeout)
		}
		waits := r.publish(t.Context(), message("orders", keyOf(1, 3), "v"))
		time.Sleep(2 * time.Second)
		elected.Store(true)
		if err := waits.end(); err != nil {
			t.Errorf("Publish = %v after the partition had a leader again", err)
		}
	})
}

// TestTopicRefusedByProduce checks that the client stops sending messages for a
// topic that it may not write to, and tries again a while later.
func TestTopicRefusedByProduce(t *testing.T) {
	for _, err := range []*kerr.Error{kerr.TopicAuthorizationFailed, kerr.InvalidTopicException} {
		t.Run(err.Message, func(t *testing.T) {
			bubble(t, 1, topics(3, "orders", "others"), func(t *testing.T, r *rig) {
				fault := r.cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Produce}, Topic: "orders", Err: err, Count: -1})
				r.open()
				for range 20 {
					r.failed(r.send("orders", "", "v"), resilience.KindRefused, messaging.ReasonNotAllowed)
					r.must("others", "", "v")
				}
				if n := fault.Hits(); n != 1 {
					t.Errorf("%d requests were refused, want 1", n)
				}
				fault.Remove()
				time.Sleep(refusalAge)
				r.must("orders", "", "v")
			})
		})
	}
}

// TestTopicWithoutAcks checks that a client that gets no answers still finds the
// new leader of a partition.
func TestTopicWithoutAcks(t *testing.T) {
	bubble(t, 2, topics(1, "orders"), func(t *testing.T, r *rig) {
		r.set.Acks = v1alpha1.MessagingAcksNone
		r.lead(0)
		r.open()
		r.must("orders", "", "before")
		r.settled()
		r.lead(1)
		// The old leader ends the connection at this one, which is all that it can
		// say.
		r.must("orders", "", "lost")
		time.Sleep(time.Second)
		r.must("orders", "", "after")
		r.settled()
		if got, want := values(r.stored()), []string{"before", "after"}; !slices.Equal(got, want) {
			t.Errorf("the topic has %q, want %q", got, want)
		}
	})
}
