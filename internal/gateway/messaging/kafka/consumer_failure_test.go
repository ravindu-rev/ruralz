// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"errors"
	"fmt"
	"maps"
	"os"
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
)

// reaction is what the state of a source has because of an answer: the reason, once
// the answer has been the same for that long. Without a reason nobody hears of it.
type reaction struct {
	reason messaging.Reason
	after  time.Duration
	// asks says that the consumer asks the brokers who leads the partition.
	asks bool
}

func atOnce(reason messaging.Reason) reaction { return reaction{reason: reason} }

// lasting is for an answer that may be another one by the next time, and moved for
// one of a broker that does not lead the partition.
func lasting() reaction { return reaction{reason: messaging.ReasonBusy, after: electionTime} }

func moved() reaction {
	return reaction{reason: messaging.ReasonBusy, after: electionTime, asks: true}
}

// groupCodes are the error codes which the package documentation names for the broker
// that keeps the group, and what the state has because of them.
func groupCodes() map[*kerr.Error]reaction {
	return map[*kerr.Error]reaction{
		kerr.RebalanceInProgress: {reason: messaging.ReasonBusy, after: shareTime},

		kerr.MemberIDRequired:  lasting(),
		kerr.IllegalGeneration: lasting(),
		kerr.UnknownMemberID:   lasting(),
		kerr.FencedInstanceID:  lasting(),

		kerr.NotCoordinator:            lasting(),
		kerr.CoordinatorNotAvailable:   lasting(),
		kerr.CoordinatorLoadInProgress: lasting(),
		kerr.UnstableOffsetCommit:      lasting(),

		kerr.GroupAuthorizationFailed:   atOnce(messaging.ReasonNotReadable),
		kerr.TopicAuthorizationFailed:   atOnce(messaging.ReasonNotReadable),
		kerr.ClusterAuthorizationFailed: atOnce(messaging.ReasonNotReadable),

		kerr.InconsistentGroupProtocol: atOnce(messaging.ReasonConsumer),
		kerr.InvalidGroupID:            atOnce(messaging.ReasonConsumer),
		kerr.InvalidSessionTimeout:     atOnce(messaging.ReasonConsumer),
		kerr.GroupMaxSizeReached:       atOnce(messaging.ReasonConsumer),
		kerr.GroupIDNotFound:           atOnce(messaging.ReasonConsumer),

		kerr.UnsupportedVersion: atOnce(messaging.ReasonUnsupported),
	}
}

// leaderCodes are those for the broker that leads a partition.
func leaderCodes() map[*kerr.Error]reaction {
	return map[*kerr.Error]reaction{
		kerr.OffsetOutOfRange: lasting(),

		kerr.TopicAuthorizationFailed:   atOnce(messaging.ReasonNotReadable),
		kerr.ClusterAuthorizationFailed: atOnce(messaging.ReasonNotReadable),

		kerr.CorruptMessage: atOnce(messaging.ReasonDamaged),

		kerr.UnsupportedVersion:          atOnce(messaging.ReasonUnsupported),
		kerr.UnsupportedCompressionType:  atOnce(messaging.ReasonUnsupported),
		kerr.UnsupportedForMessageFormat: atOnce(messaging.ReasonUnsupported),

		kerr.UnknownTopicOrPartition: moved(),
		kerr.UnknownTopicID:          moved(),
		kerr.InconsistentTopicID:     moved(),
		kerr.LeaderNotAvailable:      moved(),
		kerr.NotLeaderForPartition:   moved(),
		kerr.ReplicaNotAvailable:     moved(),
		kerr.BrokerNotAvailable:      moved(),
		kerr.ListenerNotFound:        moved(),
		kerr.FencedLeaderEpoch:       moved(),
		kerr.UnknownLeaderEpoch:      moved(),
		kerr.KafkaStorageError:       moved(),
	}
}

// topicCodes are those for what a broker says of a topic.
func topicCodes() map[*kerr.Error]reaction {
	return map[*kerr.Error]reaction{
		// After three answers.
		kerr.UnknownTopicOrPartition: atOnce(messaging.ReasonUnknownTopic),
		kerr.InvalidTopicException:   atOnce(messaging.ReasonUnknownTopic),

		kerr.TopicAuthorizationFailed:           atOnce(messaging.ReasonNotReadable),
		kerr.ClusterAuthorizationFailed:         atOnce(messaging.ReasonNotReadable),
		kerr.TransactionalIDAuthorizationFailed: atOnce(messaging.ReasonNotReadable),
	}
}

// laterKafka is a code that the client does not know.
func laterKafka() *kerr.Error { return &kerr.Error{Message: "OF_A_LATER_KAFKA", Code: 999} }

// anyCode returns every error code that there is, and one of a later Kafka.
func anyCode() []*kerr.Error {
	all := []*kerr.Error{laterKafka()}
	for code := int16(-1); code < 200; code++ {
		if err, ok := errors.AsType[*kerr.Error](kerr.ErrorForCode(code)); ok && err.Code == code {
			all = append(all, err)
		}
	}
	return all
}

// section returns a part of the package documentation.
func section(t *testing.T, title string) string {
	t.Helper()
	doc, err := os.ReadFile("doc.go")
	if err != nil {
		t.Fatal(err)
	}
	_, text, ok := strings.Cut(string(doc), "\n// # "+title+"\n")
	if !ok {
		t.Fatalf("the package documentation has no section %q", title)
	}
	text, _, _ = strings.Cut(text, "\n// # ")
	return text
}

// codesIn returns the error codes at the beginning of the lines of a table.
func codesIn(text string) []string {
	var all []string
	for line := range strings.Lines(text) {
		row, ok := strings.CutPrefix(line, "//\t")
		code, _, _ := strings.Cut(strings.TrimRight(row, "\n"), " ")
		if ok && strings.Contains(code, "_") && code == strings.ToUpper(code) {
			all = append(all, code)
		}
	}
	return all
}

// TestCodesInTheDocumentation checks that the package documentation names the codes
// that the tests hold, and no other ones.
func TestCodesInTheDocumentation(t *testing.T) {
	for title, codes := range map[string]map[*kerr.Error]reaction{
		"What the group may answer":        groupCodes(),
		"What a leader may answer":         leaderCodes(),
		"What a broker may say of a topic": topicCodes(),
	} {
		var want []string
		for code := range codes {
			want = append(want, code.Message)
		}
		if got := codesIn(section(t, title)); !same(got, want) {
			t.Errorf("%s: the package documentation names %q, want %q", title, got, want)
		}
	}
}

// TestCodes checks what every error code means for a consumer: one that the package
// documentation does not name may not come the next time.
func TestCodes(t *testing.T) {
	reasonIn := func(codes map[*kerr.Error]reaction, code *kerr.Error) messaging.Reason {
		if w, ok := codes[code]; ok {
			return w.reason
		}
		return messaging.ReasonBusy
	}
	for _, code := range anyCode() {
		said := kerr.ErrorForCode(code.Code)
		want := reasonIn(groupCodes(), code)
		if got := groupFailure(code.Code); got.Kind != resilience.KindRefused || got.Reason != want || !errors.Is(got.Err, said) {
			t.Errorf("groupFailure(%s) = %v, want the reason %q", code.Message, got, want)
		}
		b := newBare(t, 1<<20, 1, "orders")
		l := b.lane(0)
		l.step, l.quest = seeking, newQuest(seekFirst, -1)
		b.with(func() { b.refused(l, code.Code) })
		want = reasonIn(leaderCodes(), code)
		if got := l.trouble.why; got == nil || got.Kind != resilience.KindRefused || got.Reason != want || !errors.Is(got.Err, said) {
			t.Errorf("after %s the partition has the trouble %v, want the reason %q", code.Message, got, want)
		}
		if got, want := l.place().stale, leaderCodes()[code].asks; got != want {
			t.Errorf("after %s the consumer asks who leads the partition: %t, want %t", code.Message, got, want)
		}
	}
}

// TestConsumerCodes checks what becomes of a source when a broker answers a request of
// one kind with the same error code each time: what the state has, and after how long,
// how often the consumer asks again, that its other topic goes on where the code is
// about one, and that the source goes on by itself once the code does not come any
// more.
func TestConsumerCodes(t *testing.T) {
	type table = map[*kerr.Error]reaction
	// The group waits for the member that this Node was, and only then shares out its
	// partitions to the one that it is.
	notTheSame := reaction{reason: messaging.ReasonBusy, after: sessionTime + electionTime}
	for _, tc := range []struct {
		name  string
		fault kfake.Fault
		codes table
		// but are the codes that mean something else for this request.
		but table
		// reading says that the Node has read before the code comes, and then is what
		// it takes to have the Node send the request.
		reading bool
		then    func(r *rig)
	}{
		{name: "find coordinator", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.FindCoordinator}, Group: group}, codes: groupCodes()},
		{name: "join group", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.JoinGroup}, TopLevel: true}, codes: groupCodes()},
		{
			name: "sync group", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.SyncGroup}, TopLevel: true}, codes: groupCodes(),
			but: table{kerr.UnknownMemberID: notTheSame, kerr.RebalanceInProgress: {reason: messaging.ReasonBusy, after: rebalanceTime + sessionTime}},
		},
		{
			name: "heartbeat", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.Heartbeat}, TopLevel: true}, codes: groupCodes(), reading: true,
			but: table{kerr.UnknownMemberID: notTheSame, kerr.RebalanceInProgress: {}},
		},
		{
			name: "offset fetch", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetFetch}}, codes: groupCodes(),
			but: table{kerr.RebalanceInProgress: {}},
		},
		{
			name: "offset fetch of one topic", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetFetch}, Topic: "orders"},
			codes: table{kerr.UnknownTopicOrPartition: moved(), kerr.UnknownTopicID: moved(), kerr.TopicAuthorizationFailed: atOnce(messaging.ReasonNotReadable)},
		},
		{
			name: "offset commit", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}}, codes: groupCodes(), reading: true,
			but: table{kerr.RebalanceInProgress: {}},
		},
		{
			name: "offset commit of one topic", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Topic: "orders"}, reading: true,
			codes: table{kerr.UnknownTopicOrPartition: moved(), kerr.InvalidCommitOffsetSize: moved(), kerr.TopicAuthorizationFailed: atOnce(messaging.ReasonNotReadable)},
		},
		{name: "fetch", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.Fetch}, Topic: "orders"}, codes: leaderCodes(), reading: true},
		{
			name: "whole fetch", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.Fetch}, TopLevel: true}, reading: true,
			codes: table{kerr.UnknownServerError: lasting(), kerr.InvalidFetchSessionEpoch: lasting()},
		},
		{
			name: "list offsets", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Topic: "orders"}, codes: leaderCodes(),
			but: table{kerr.UnsupportedForMessageFormat: {}},
		},
		{
			name: "offset for leader epoch", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetForLeaderEpoch}, Topic: "orders"}, codes: leaderCodes(), reading: true,
			then: func(r *rig) { r.lead(1, 0) },
		},
		{name: "metadata", fault: kfake.Fault{Keys: []kmsg.Key{kmsg.Metadata}, Topic: "orders"}, codes: topicCodes()},
	} {
		codes := maps.Clone(tc.codes)
		if len(codes) > 3 {
			codes[kerr.RequestTimedOut], codes[laterKafka()] = lasting(), lasting()
		}
		maps.Copy(codes, tc.but)
		for code, want := range codes {
			t.Run(tc.name+" "+code.Message, func(t *testing.T) {
				bubble(t, 2, topics(2, "orders", "bills"), func(_ *testing.T, r *rig) {
					f := tc.fault
					f.Err, f.Count = code, -1
					r.reacts(harmOf(f), want, tc.reading, tc.then)
				})
			})
		}
	}
}

// harm is what the brokers do with the requests of one kind.
type harm struct {
	key kmsg.Key
	// begin has them do so from now on. hits returns how often they have done it since
	// then, and end ends it.
	begin func(r *rig) (hits func() int, end func())
	// one says that it is about the topic "orders" alone, and joins that the Node may
	// join its group again each time.
	one, joins bool
}

// harmOf returns the harm of a fault.
func harmOf(f kfake.Fault) harm {
	return harm{key: f.Keys[0], one: f.Topic != "", joins: f.TopLevel, begin: func(r *rig) (func() int, func()) {
		fault := r.cluster.Fault(f)
		return fault.Hits, fault.Remove
	}}
}

// reacts checks what becomes of a source because of x, as TestConsumerCodes says.
func (r *rig) reacts(x harm, want reaction, reading bool, then func(r *rig)) {
	t := r.t
	t.Helper()
	r.lead(0, 1)
	put := func(v string) {
		for part := range int32(2) {
			r.put("orders", part, v)
			r.put("bills", part, v)
		}
	}
	// refusals returns the states that are none of a source that takes messages.
	n := r.node(both)
	refusals := func() []told {
		return slices.DeleteFunc(n.told(), func(s told) bool { return s.Connected })
	}
	put("1")
	if reading {
		n.open()
		n.connected()
		r.through("orders", "bills")
	}
	// Each request takes a moment, so that one without a pause after the one before does
	// not stop the clock.
	_, about := r.counts(x.key), r.counts(kmsg.Metadata)
	hits, end := x.begin(r)
	if reading {
		put("2")
		if then != nil {
			then(r)
		}
	} else {
		n.open()
	}
	r.until("refused", func() bool { return hits() > 0 })
	met, before := time.Since(r.begun), about()
	// A partition in trouble is tried again within a second, and where only somebody who
	// runs the brokers can help after up to a minute. There are four of them.
	most, refused := 4*90, 0
	if want.reason != messaging.ReasonNone {
		refused = 1
		n.down(resilience.KindRefused, want.reason)
		took := refusals()[0].at - met
		if took < want.after-time.Second || took > want.after+3*time.Second {
			t.Errorf("the state has it after %v, want about %v", took, want.after)
		}
		// A Node that joins the group again and again asks for the topics each time.
		if got := about() - before - int(took/lookEvery); x.key != kmsg.Metadata && !x.joins && want.asks != (got > 5) {
			t.Errorf("the consumer has asked for its topics %d times more than usual, want that it asks who leads them: %t", got, want.asks)
		}
		if firm(refusals()[0].Err) {
			most = 4 * 8
		}
	}
	before = hits()
	time.Sleep(time.Minute)
	if got := hits() - before; got > most {
		t.Errorf("the consumer has asked %d times within a minute, want %d at most", got, most)
	}
	if x.one {
		r.put("bills", 0, "meanwhile")
		r.until("through with the other topic", func() bool {
			return slices.Contains(texts(n.of("bills", 0)), "meanwhile")
		})
	}
	if got := refusals(); len(got) != refused || refused > 0 && n.state().Connected {
		t.Errorf("the states are %+v, want %d other than connected, and no change after that", n.told(), refused)
	}
	end()
	n.connected()
	put("3")
	r.through("orders", "bills")
	for _, v := range []string{"1", "3"} {
		if got := texts(n.of("orders", 0)); !slices.Contains(got, v) {
			t.Errorf("Work got %q, want all records", got)
		}
	}
	all := 1 + refused
	if reading {
		all += refused
	}
	if got := n.told(); len(got) != all {
		t.Errorf("the states are %+v, want %d", got, all)
	}
}

// TestTriesTogether checks that a source whose partitions are all in trouble has the
// brokers answer a few requests each second and not one for each partition.
func TestTriesTogether(t *testing.T) {
	const many = 100
	orders := topics(many, "orders")
	var names []string
	for i := range many {
		names = append(names, fmt.Sprint("topic-", i))
	}
	for _, tc := range []struct {
		name  string
		opts  []kfake.Opt
		fault kfake.Fault
		read  func(s *ingress.Subscription)
		// most is how many requests of that kind the brokers may get within a minute.
		most int
	}{
		{"fetches", orders, kfake.Fault{Keys: []kmsg.Key{kmsg.Fetch}, Topic: "orders"}, func(*ingress.Subscription) {}, 1200},
		{"questions for the first records", orders, kfake.Fault{Keys: []kmsg.Key{kmsg.ListOffsets}, Topic: "orders"}, func(*ingress.Subscription) {}, 1200},
		{"commits", orders, kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Topic: "orders", Err: kerr.UnknownTopicOrPartition}, latest, 60},
		{
			"questions for the positions", topics(1, names...),
			kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetFetch}, Partitions: []int32{0}, Err: kerr.UnknownTopicOrPartition},
			func(s *ingress.Subscription) { s.Topics = names }, 1200,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, 1, tc.opts, func(t *testing.T, r *rig) {
				asked := r.counts(tc.fault.Keys[0])
				tc.fault.Count = -1
				fault := r.cluster.Fault(tc.fault)
				n := r.join(tc.read)
				n.down(resilience.KindRefused, messaging.ReasonBusy)
				time.Sleep(time.Minute)
				before := asked()
				time.Sleep(time.Minute)
				if got := asked() - before; got < 30 || got > tc.most {
					t.Errorf("the brokers got %d requests within a minute, want %d at most", got, tc.most)
				}
				fault.Remove()
				n.connected()
			})
		})
	}
}

// TestTrouble checks which reason the state has, and when the next try is, for something
// that fails in more than one way.
func TestTrouble(t *testing.T) {
	var (
		timeout = &messaging.Error{Kind: resilience.KindTimeout}
		reset   = &messaging.Error{Kind: resilience.KindReset}
		busy    = messaging.Refused(messaging.ReasonBusy, nil)
		refused = messaging.Refused(messaging.ReasonNotReadable, nil)
	)
	// try is a failure so long after the first one, what the state has then, and the
	// pause before the next one.
	type try struct {
		at        time.Duration
		why, want *messaging.Error
		pause     time.Duration
	}
	const ms = time.Millisecond
	for _, tc := range []struct {
		name  string
		tries []try
	}{
		{"the last reason counts until the state has one", []try{
			{0, reset, reset, 250 * ms},
			{5 * time.Second, timeout, timeout, 500 * ms},
			{14 * time.Second, reset, reset, time.Second},
			{15 * time.Second, reset, reset, 2 * time.Second},
		}},
		{"one that comes now and then does not count after that", []try{
			{0, timeout, timeout, 250 * ms},
			{15 * time.Second, reset, timeout, 500 * ms},
			{20 * time.Second, timeout, timeout, time.Second},
			{40 * time.Second, reset, timeout, 2 * time.Second},
			{50 * time.Second, timeout, timeout, 4 * time.Second},
		}},
		{"other ones alone do after a while", []try{
			{0, timeout, timeout, 250 * ms},
			{20 * time.Second, reset, timeout, 500 * ms},
			{30 * time.Second, busy, timeout, 100 * ms},
			{34 * time.Second, busy, timeout, 200 * ms},
			{35 * time.Second, reset, reset, 250 * ms},
			{36 * time.Second, busy, reset, 100 * ms},
		}},
		{"one that needs somebody does at once", []try{
			{0, timeout, timeout, 250 * ms},
			{20 * time.Second, refused, refused, time.Second},
			{21 * time.Second, refused, refused, 2 * time.Second},
			{30 * time.Second, timeout, refused, 250 * ms},
			{44 * time.Second, timeout, refused, 500 * ms},
			{45 * time.Second, timeout, timeout, time.Second},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var x trouble
			begun := time.Unix(1_000_000, 0)
			for _, try := range tc.tries {
				now := begun.Add(try.at)
				x.meet(try.why, now, 0)
				if x.why != try.want || !x.since.Equal(begun) || x.next.Sub(now) != try.pause {
					t.Errorf("after %v with %v: %v since %v, and the next try after %v; want %v since %v, after %v",
						try.at, try.why, x.why, x.since, x.next.Sub(now), try.want, begun, try.pause)
				}
			}
		})
	}
}

// TestBehindAnother checks why a request has no answer which waits behind another one
// over the same connection: the broker did not answer that one in time, or has ended the
// connection. The library tells both in the same words.
func TestBehindAnother(t *testing.T) {
	for _, ends := range []bool{false, true} {
		t.Run(fmt.Sprintf("the broker ends the connection: %t", ends), func(t *testing.T) {
			bubble(t, 1, nil, func(t *testing.T, r *rig) {
				c, err := newClient(&r.set.Connection, watch{lost: func(int32) {}})
				if err != nil {
					t.Fatal(err)
				}
				defer c.close()
				node, err := c.find(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				over := make(chan struct{})
				defer close(over)
				r.cluster.ControlKey(int16(kmsg.Heartbeat), func(kmsg.Request) (kmsg.Response, error, bool) {
					r.cluster.SleepControl(func() {
						if ends {
							time.Sleep(time.Second)
							return
						}
						<-over
					})
					return nil, errors.New("gone"), true
				})
				go func() { _, _ = c.askFor(t.Context(), node, kmsg.NewPtrHeartbeatRequest(), time.Minute) }()
				r.settled()
				_, err = c.askFor(t.Context(), node, aboutBrokers(), time.Minute)
				if got := errors.Is(err, errSlow); got == ends || behindAnother(err) != ends {
					t.Errorf("the request behind it failed with %v, which is %v: %t", err, errSlow, got)
				}
			})
		})
	}
}

// TestConsumerUnanswered checks what becomes of a source when a broker never answers a
// request of one kind, or ends the connection each time: the state has it after a while
// and until the broker answers again, nobody asks without a pause, and no record is
// lost.
func TestConsumerUnanswered(t *testing.T) {
	// For the answer to the first request over a connection the library waits itself, as
	// long as for a sign-in, and for the group as long as its members may take.
	const soon, slow = signInTimeout, rebalanceTime + signInTimeout
	for _, tc := range []struct {
		name string
		key  kmsg.Key
		// silent is how long the consumer waits for the first answer.
		silent  time.Duration
		reading bool
		then    func(r *rig)
	}{
		{name: "topics", key: kmsg.Metadata, silent: soon},
		{name: "find coordinator", key: kmsg.FindCoordinator, silent: soon},
		{name: "join group", key: kmsg.JoinGroup, silent: slow},
		{name: "sync group", key: kmsg.SyncGroup, silent: slow},
		{name: "heartbeat", key: kmsg.Heartbeat, silent: soon, reading: true},
		{name: "offset fetch", key: kmsg.OffsetFetch, silent: soon},
		{name: "offset commit", key: kmsg.OffsetCommit, silent: soon, reading: true},
		{name: "fetch", key: kmsg.Fetch, silent: soon, reading: true},
		{name: "list offsets", key: kmsg.ListOffsets, silent: soon},
		{name: "offset for leader epoch", key: kmsg.OffsetForLeaderEpoch, silent: soon, reading: true, then: func(r *rig) { r.lead(1, 0) }},
	} {
		for _, ends := range []bool{false, true} {
			name, kind, after := "no answer to "+tc.name, resilience.KindTimeout, electionTime+tc.silent+2*pulse
			if ends {
				name, kind, after = "the connection ends at "+tc.name, resilience.KindReset, electionTime+2*pulse
			}
			t.Run(name, func(t *testing.T) {
				bubble(t, 2, topics(2, "orders"), func(t *testing.T, r *rig) {
					r.lead(0, 1)
					n := r.node()
					r.put("orders", 0, "1")
					r.put("orders", 1, "1")
					if tc.reading {
						n.open()
						n.connected()
						r.through("orders")
					}
					// first is when the consumer asked for the first time, and -1 before.
					var first, asked atomic.Int64
					first.Store(-1)
					over := make(chan struct{})
					r.cluster.ControlKey(int16(tc.key), func(req kmsg.Request) (kmsg.Response, error, bool) {
						r.cluster.KeepControl()
						if m, ok := req.(*kmsg.MetadataRequest); isClosed(over) || ok && len(m.Topics) == 0 {
							return nil, nil, false
						}
						asked.Add(1)
						first.CompareAndSwap(-1, int64(time.Since(r.begun)))
						time.Sleep(time.Millisecond) // So that one who asks without a pause does not stop the clock.
						if !ends {
							// Nor does the broker answer what follows over this connection.
							r.cluster.SleepControl(func() { <-over })
						}
						return nil, errors.New("gone"), true
					})
					if tc.reading {
						r.write = nil
						time.Sleep(time.Second)
						if tc.then != nil {
							first.Store(int64(time.Since(r.begun)))
							tc.then(r)
						}
						r.settled()
						if tc.key != kmsg.OffsetForLeaderEpoch {
							r.put("orders", 0, "2")
							r.put("orders", 1, "2")
						}
					} else {
						n.open()
					}
					n.down(kind, messaging.ReasonNone)
					states := n.told()
					if took := states[len(states)-1].at - time.Duration(first.Load()); took < electionTime || took > after {
						t.Errorf("the state has it after %v, want %v to %v", took, electionTime, after)
					}
					had := len(states)
					r.settled()
					before := asked.Load()
					time.Sleep(10 * time.Minute)
					if got := asked.Load() - before; got > 10*60 {
						t.Errorf("the consumer has asked %d times within 10 minutes", got)
					}
					if states := n.told(); len(states) != had {
						t.Errorf("the states are %+v, want no change while the broker does not answer", states)
					}
					close(over)
					n.connected()
					r.put("orders", 0, "3")
					r.put("orders", 1, "3")
					r.through("orders")
					for part := range 2 {
						if got := texts(n.of("orders", part)); !slices.Contains(got, "1") || !slices.Contains(got, "3") {
							t.Errorf("Work got %q of partition %d, want all records", got, part)
						}
					}
				})
			})
		}
	}
}
