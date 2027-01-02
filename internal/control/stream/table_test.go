// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// The replicas and the Node of the table tests.
const (
	replicaA = controlstore.ServerID("a")
	replicaB = controlstore.ServerID("b")
	nodeOne  = "01J00000000000000000000001"
)

// tabled is a leader's table fed by hand.
type tabled struct {
	t   *testing.T
	clk *clocktest.Fake
	*table
	// late is how long the next reports take to reach the leader.
	late time.Duration
}

func newTabled(t *testing.T) *tabled {
	clk := clocktest.New(testStart())
	return &tabled{t: t, clk: clk, table: newTable(clk)}
}

// streamOf is one stream of a Node as its replica reports it.
type streamOf struct {
	node            string
	stream, rev     uint64
	opened, seen    time.Time
	ended, draining bool
	change          func(*nodeReport)
}

// say reports the streams of a replica and returns the leader's answer.
func (t *tabled) say(from controlstore.ServerID, streams ...streamOf) reportAnswer {
	t.t.Helper()
	a, _ := t.sayAs(from, "start-1", report{Streams: len(streams)}, streams...)
	return a
}

// sayAs reports as one start of a replica.
func (t *tabled) sayAs(from controlstore.ServerID, instance string, r report, streams ...streamOf) (reportAnswer, merged) {
	t.t.Helper()
	r.Instance = instance
	now := t.clk.Now()
	nodes := make([]nodeReport, 0, len(streams))
	for _, s := range streams {
		if s.node == "" {
			s.node = nodeOne
		}
		if s.seen.IsZero() {
			s.seen = s.opened
		}
		n := nodeReport{
			Stream: s.stream, Rev: max(s.rev, 1), Opened: milli(now.Sub(s.opened)), Seen: milli(now.Sub(s.seen)), Connected: milli(now.Sub(s.opened)),
			Interval: milli(controlstream.HeartbeatInterval), Status: fleet.NodeStatus{NodeID: s.node, Cluster: prod, Connected: !s.ended, Draining: s.draining},
		}
		if s.change != nil {
			s.change(&n)
		}
		nodes = append(nodes, n)
	}
	t.clk.Advance(t.late)
	return t.merge(from, told{report: r, nodes: nodes})
}

// beats reports one heartbeat of a replica that holds one stream.
func (t *tabled) beats(from controlstore.ServerID, b beatReport) reportAnswer {
	t.t.Helper()
	a, _ := t.merge(from, told{report: report{Instance: "start-1", Streams: 1}, beats: []beatReport{b}})
	return a
}

// one returns the status of the tests' Node.
func (t *tabled) one() fleet.NodeStatus {
	t.t.Helper()
	st, ok := t.status(nodeOne)
	if !ok {
		t.t.Fatal("the leader does not know the Node")
	}
	return st
}

// TestTableNumbersTheStreamsOfOneReplica: of two streams of one Node on one
// replica the later one is the one with the higher number, however long
// each report took, and a report that arrives late changes nothing.
func TestTableNumbersTheStreamsOfOneReplica(t *testing.T) {
	x := newTabled(t)
	start := x.clk.Now()
	x.late = 3 * time.Second
	x.say(replicaA, streamOf{stream: 1, opened: start})
	x.late = 0
	// The second opened a second after the first, whose report took three.
	second := streamOf{stream: 2, opened: start.Add(time.Second), seen: start.Add(2 * time.Second)}
	if a := x.say(replicaA, second); len(a.Ends)+len(a.Refused) != 0 {
		t.Fatalf("the later stream of a replica is told to end: %+v", a)
	}
	if st := x.one(); !st.Connected || !st.LastSeen.Equal(second.seen) {
		t.Errorf("status = %+v, want the second stream's", st)
	}
	if a := x.say(replicaA, streamOf{stream: 1, rev: 9, opened: start, ended: true}); len(a.Ends) != 0 || !x.one().Connected {
		t.Errorf("a late report of the first stream answered %+v and left %+v", a, x.one())
	}
	stale := second
	stale.ended = true
	if x.say(replicaA, stale); !x.one().Connected {
		t.Error("a repeated revision of the status applied")
	}
	stale.rev = 2
	if x.say(replicaA, stale); x.one().Connected {
		t.Error("the end of the stream did not apply")
	}
}

// TestTableNewerStreamWins: when a Node opens a stream on another replica,
// the older one is told to end with its replica's next report, the Node
// stays connected since it first was, and the new replica learns since
// when.
func TestTableNewerStreamWins(t *testing.T) {
	x := newTabled(t)
	start := x.clk.Now()
	x.say(replicaA, streamOf{stream: 7, opened: start})
	x.clk.Advance(20 * time.Second)
	moved := streamOf{stream: 3, opened: x.clk.Now()}
	a := x.say(replicaB, moved)
	if len(a.Ends)+len(a.Refused) != 0 || a.Connected[nodeOne] != 20_000 {
		t.Errorf("the newer stream's replica reads %+v, want connected for 20 s", a)
	}
	if st := x.one(); st.Replica != replicaB || !st.Connected || !st.ConnectedAt.Equal(start) {
		t.Errorf("status = %+v, want on b, connected since %s", st, start)
	}
	if a := x.say(replicaA); !slices.Equal(a.Ends, []uint64{7}) {
		t.Errorf("the older stream's replica reads %+v, want stream 7 ended", a)
	}
	if a := x.say(replicaA); len(a.Ends) != 0 {
		t.Errorf("an ended stream is named twice: %+v", a)
	}
	// What the older stream still says of the Node changes nothing.
	if a := x.say(replicaA, streamOf{stream: 7, rev: 5, opened: start, seen: x.clk.Now()}); !slices.Equal(a.Ends, []uint64{7}) || x.one().Replica != replicaB {
		t.Errorf("an update of the older stream answered %+v", a)
	}
	if a := x.beats(replicaA, beatReport{NodeID: nodeOne, Stream: 7, Interval: 15_000}); !slices.Equal(a.Ends, []uint64{7}) {
		t.Errorf("a heartbeat of the older stream answered %+v", a)
	}
	// Its own replica's newer stream may be reported after the heartbeat.
	if a := x.beats(replicaB, beatReport{NodeID: nodeOne, Stream: 4, Interval: 15_000}); len(a.Ends) != 0 {
		t.Errorf("a heartbeat of a stream still to be reported answered %+v", a)
	}
}

// TestTableConnectedSince: the leader's time since when a Node is connected
// is late by as long as the first report took. It stays while the Node only
// changes streams, so no change of it is taken for a Node that came back,
// and a replica is told it only when it says a later one.
func TestTableConnectedSince(t *testing.T) {
	const late = 3 * time.Second
	start := testStart()
	for _, tc := range []struct {
		name string
		// from reports the next stream, which opened at opened, of a Node
		// that it says is connected since says.
		from         controlstore.ServerID
		opened, says time.Duration
		told         map[string]int64
	}{
		{name: "the replica of the first stream", from: replicaA, opened: 5 * time.Second, says: 0},
		{name: "that replica, which forgot the first stream", from: replicaA, opened: 5 * time.Second, says: 5 * time.Second, told: map[string]int64{nodeOne: 2000}},
		{name: "another replica", from: replicaB, opened: 5 * time.Second, says: 5 * time.Second, told: map[string]int64{nodeOne: 2000}},
		{name: "a replica that says the same", from: replicaA, opened: 5 * time.Second, says: late},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newTabled(t)
			x.late = late
			x.say(replicaA, streamOf{stream: 1, opened: start})
			x.late = 0
			x.clk.Set(start.Add(tc.opened))
			next := streamOf{stream: 2, opened: x.clk.Now(), change: func(n *nodeReport) { n.Connected = milli(tc.opened - tc.says) }}
			if a := x.say(tc.from, next); !maps.Equal(a.Connected, tc.told) {
				t.Errorf("the replica is told %v, want %v", a.Connected, tc.told)
			}
			if st := x.one(); st.Replica != tc.from || !st.ConnectedAt.Equal(start.Add(late)) {
				t.Errorf("on %s, connected since %s, want on %s since %s", st.Replica, st.ConnectedAt, tc.from, start.Add(late))
			}
		})
	}
}

// TestTableReconnectAfterSilence: a Node that comes back after three
// heartbeats connected anew, and its failed re-hashes count anew.
func TestTableReconnectAfterSilence(t *testing.T) {
	x := newTabled(t)
	start := x.clk.Now()
	x.say(replicaA, streamOf{stream: 1, opened: start, change: func(n *nodeReport) {
		n.Status.RehashFailures, n.Status.RehashFailedAt = 2, start
	}})
	x.clk.Advance(30 * time.Second)
	x.say(replicaB, streamOf{stream: 1, opened: x.clk.Now()})
	if st := x.one(); !st.ConnectedAt.Equal(start) || st.RehashFailures != 2 || !st.RehashFailedAt.Equal(start) {
		t.Errorf("after a redial the status is %+v", st)
	}
	x.say(replicaB, streamOf{stream: 1, rev: 2, opened: x.clk.Now(), change: func(n *nodeReport) {
		n.Status.RehashFailures, n.Status.RehashFailedAt = 1, x.clk.Now()
	}})
	if st := x.one(); st.RehashFailures != 3 || !st.RehashFailedAt.Equal(x.clk.Now()) {
		t.Errorf("a third failed re-hash left %d at %s", st.RehashFailures, st.RehashFailedAt)
	}
	x.clk.Advance(time.Minute)
	if a := x.say(replicaA, streamOf{stream: 2, opened: x.clk.Now()}); a.Connected != nil {
		t.Errorf("a new connection answered %+v", a)
	}
	if st := x.one(); !st.ConnectedAt.Equal(x.clk.Now()) || st.RehashFailures != 0 || !st.RehashFailedAt.IsZero() {
		t.Errorf("after a minute of silence the status is %+v", st)
	}
}

// TestTableLiveStreamReplacesAnEndedOne: a live stream takes the place of
// an ended one that seems newer only as its report took longer.
func TestTableLiveStreamReplacesAnEndedOne(t *testing.T) {
	x := newTabled(t)
	start := x.clk.Now()
	x.late = 2 * time.Second
	x.say(replicaA, streamOf{stream: 1, opened: start, ended: true})
	x.late = 0
	x.clk.Advance(time.Second)
	live := streamOf{stream: 1, opened: start.Add(time.Second), seen: start.Add(2500 * time.Millisecond)}
	if a := x.say(replicaB, live); len(a.Ends) != 0 || x.one().Replica != replicaB || !x.one().Connected {
		t.Errorf("the live stream answered %+v and left %+v", a, x.one())
	}
	// An ended one never replaces a live one that opened later.
	if x.say(replicaA, streamOf{stream: 1, rev: 2, opened: start, seen: start.Add(time.Hour), ended: true}); !x.one().Connected {
		t.Error("an older stream's end disconnected the Node")
	}
}

// TestTableCopiedIdentity: once three live streams of a node.id were ended
// by newer ones on other replicas within ten minutes, the next one is
// refused while the Node's lives; streams that drain, or that ended before
// the next opened, never count.
func TestTableCopiedIdentity(t *testing.T) {
	x := newTabled(t)
	number := uint64(0)
	open := func(from controlstore.ServerID, draining bool) reportAnswer {
		x.clk.Advance(time.Second)
		number++
		return x.say(from, streamOf{stream: number, opened: x.clk.Now(), draining: draining})
	}
	replicas := []controlstore.ServerID{replicaA, replicaB}
	for i := range 6 {
		if a := open(replicas[i%2], true); len(a.Refused) != 0 {
			t.Fatalf("stream %d after a draining one is refused", i)
		}
	}
	for i := range maxTakeovers + 1 {
		if a := open(replicas[i%2], false); len(a.Refused) != 0 {
			t.Fatalf("live stream %d is refused", i)
		}
	}
	a := open(replicaA, false)
	if !slices.Equal(a.Refused, []uint64{number}) || x.one().Replica != replicaB {
		t.Fatalf("the stream after %d takeovers answered %+v, the Node is on %s", maxTakeovers, a, x.one().Replica)
	}
	// Once the stream held ends, the next one is welcome.
	x.say(replicaB, streamOf{stream: number - 1, rev: 2, opened: x.clk.Now().Add(-time.Second), ended: true})
	if a := open(replicaA, false); len(a.Refused) != 0 || x.one().Replica != replicaA {
		t.Errorf("after the held stream ended the next one answered %+v", a)
	}
	x.clk.Advance(takeoverWindow)
	x.say(replicaB, streamOf{stream: 99, opened: x.clk.Now()})
	if x.one().Replica != replicaB {
		t.Error("old takeovers still refuse a stream")
	}
}

// TestTableReplicaRestart: a replica that started again holds none of its
// earlier streams, and one of a new start has numbers of its own.
func TestTableReplicaRestart(t *testing.T) {
	x := newTabled(t)
	x.say(replicaA, streamOf{stream: 9, opened: x.clk.Now()})
	x.clk.Advance(5 * time.Second)
	x.sayAs(replicaA, "start-2", report{})
	if x.one().Connected {
		t.Error("a stream outlives its replica's start")
	}
	x.clk.Advance(time.Second)
	if a, _ := x.sayAs(replicaA, "start-2", report{Streams: 1}, streamOf{stream: 1, opened: x.clk.Now()}); len(a.Ends) != 0 || !x.one().Connected {
		t.Errorf("the first stream of the new start answered %+v and left %+v", a, x.one())
	}
}

// TestTableSteady: Nodes may be on their way to another replica since the
// term began, and since a replica that holds streams appeared, was lost,
// came back, started again or became fresh again; no other report counts.
func TestTableSteady(t *testing.T) {
	x := newTabled(t)
	want := x.clk.Now()
	step := func(name string, moves bool, fn func()) {
		t.Helper()
		x.clk.Advance(2 * time.Second)
		fn()
		if moves {
			want = x.clk.Now()
		}
		if got := x.steadySince(prod); !got.Equal(want) {
			t.Errorf("%s: steady since %s, want %s", name, got, want)
		}
	}
	hold := func(from controlstore.ServerID, instance string, r report) func() {
		return func() { x.sayAs(from, instance, r) }
	}
	step("a replica without streams", false, hold(replicaA, "1", report{}))
	step("its first stream", false, hold(replicaA, "1", report{Streams: 1}))
	step("the end of it", false, hold(replicaA, "1", report{}))
	step("a replica with streams", true, hold(replicaB, "1", report{Streams: 4}))
	step("its next report", false, hold(replicaB, "1", report{Streams: 5}))
	step("a replica that became fresh again", true, hold(replicaB, "1", report{Streams: 5, Fresh: 1}))
	step("a replica that started again", true, hold(replicaB, "2", report{Fresh: 0}))
	step("one more report", false, hold(replicaB, "2", report{Streams: 3}))
	step("a pause", false, func() { x.clk.Advance(lostAfter - 3*time.Second); x.tick(x.clk.Now()) })
	step("silence", true, func() { x.clk.Advance(lostAfter); x.tick(x.clk.Now()) })
	step("more silence", false, func() { x.clk.Advance(lostAfter); x.tick(x.clk.Now()) })
	step("a lost replica that came back", true, hold(replicaB, "2", report{Streams: 3}))
	step("a lost replica without streams that came back", false, func() {
		x.sayAs(replicaA, "1", report{})
		x.clk.Advance(lostAfter + time.Second)
		x.sayAs(replicaB, "2", report{Streams: 3})
	})
}

// TestTableSteadyOfARelay: the Nodes of a regional relay that appears, is lost or comes
// back may be on their way, and no Node of a Cluster that it may not serve. A relay
// that comes and goes thus holds up what waits for steady streams in its own Clusters
// alone.
func TestTableSteadyOfARelay(t *testing.T) {
	x := newTabled(t)
	start := x.clk.Now()
	want := map[string]time.Time{prod: start, other: start}
	relay := controlstore.ServerID("relay")
	say := func(streams int, clusters ...string) {
		t.Helper()
		x.merge(relay, told{report: report{Instance: "1", Streams: streams}, clusters: clusters})
	}
	step := func(name string, fn func(), moved ...string) {
		t.Helper()
		x.clk.Advance(2 * time.Second)
		fn()
		for _, c := range moved {
			want[c] = x.clk.Now()
		}
		for c, at := range want {
			if got := x.steadySince(c); !got.Equal(at) {
				t.Errorf("%s: Cluster %s is steady since %s, want %s", name, c, got, at)
			}
		}
	}
	silence := func() { x.clk.Advance(lostAfter); x.tick(x.clk.Now()) }
	step("a relay with streams", func() { say(3, prod) }, prod)
	step("its next report", func() { say(4, prod) })
	step("its silence", silence, prod)
	step("its return", func() { say(4, prod) }, prod)
	step("a record with another Cluster too", func() { say(4, prod, other) })
	step("the silence of both", silence, prod, other)
	step("the sweep", func() { x.keep(nil) })
	step("a replica with streams", func() { x.sayAs(replicaA, "1", report{Streams: 1}) }, prod, other)
	if x.keep(nil); len(x.moves) != 0 {
		t.Errorf("the table keeps %v, which the replica's move outdates", x.moves)
	}
}

// TestTableRelayThatLosesACluster: once the record of a regional relay lacks a Cluster
// its Nodes are no longer connected there, without a word of the relay, which the
// leader would not take, and they count as on their way. The Nodes of its other Cluster
// stay, and so do those of the same Cluster elsewhere. A stream that the relay still
// holds when it has the Cluster again counts again.
func TestTableRelayThatLosesACluster(t *testing.T) {
	const nodeTwo, nodeThree = "01J00000000000000000000002", "01J00000000000000000000003"
	x := newTabled(t)
	start := x.clk.Now()
	relay := controlstore.ServerID("relay")
	say := func(clusters []string, nodes ...nodeReport) {
		x.merge(relay, told{report: report{Instance: "start-1", Streams: 2}, nodes: nodes, clusters: clusters})
	}
	stream := func(node, cluster string, number uint64) nodeReport {
		return nodeReport{
			Stream: number, Rev: 1, Interval: milli(controlstream.HeartbeatInterval), Status: fleet.NodeStatus{NodeID: node, Cluster: cluster, Connected: true},
		}
	}
	connected := func(when string, want ...string) {
		t.Helper()
		var got []string
		for _, st := range x.list("") {
			if st.Connected {
				got = append(got, st.NodeID)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s the Nodes %v are connected, want %v", when, got, want)
		}
	}
	say([]string{other, prod}, stream(nodeOne, prod, 1), stream(nodeTwo, other, 2))
	x.say(replicaA, streamOf{node: nodeThree, stream: 1, opened: start})
	connected("at first", nodeOne, nodeTwo, nodeThree)
	moved := x.steadySince(other)

	x.clk.Advance(time.Second)
	say([]string{other})
	connected("without the Cluster", nodeTwo, nodeThree)
	if st, now := x.one(), x.clk.Now(); st.Replica != relay || !st.LastSeen.Equal(start) || !x.steadySince(prod).Equal(now) || !x.steadySince(other).Equal(moved) {
		t.Errorf("the Node that left is %+v, and the Clusters are steady since %s and %s, want %s and %s", st, x.steadySince(prod), x.steadySince(other), now, moved)
	}
	x.clk.Advance(time.Second)
	say([]string{other})
	if at := x.steadySince(prod); !at.Equal(start.Add(time.Second)) {
		t.Errorf("the next report moves the Cluster again, at %s", at)
	}

	x.clk.Advance(time.Second)
	x.merge(relay, told{report: report{Instance: "start-1", Streams: 2}, clusters: []string{other, prod}, beats: []beatReport{{NodeID: nodeOne, Stream: 1, Interval: milli(controlstream.HeartbeatInterval)}}})
	connected("with the Cluster again", nodeOne, nodeTwo, nodeThree)
}

// TestTableSilence: a Node is disconnected once three intervals passed since
// it was heard from, by the interval it was told, and connected again by its
// next heartbeat.
func TestTableSilence(t *testing.T) {
	x := newTabled(t)
	start := x.clk.Now()
	x.say(replicaA, streamOf{stream: 1, opened: start, change: func(n *nodeReport) { n.Interval = 30_000 }})
	at := func(d time.Duration) bool {
		x.clk.Set(start.Add(d))
		x.tick(x.clk.Now())
		return x.one().Connected
	}
	changed := x.changes()
	if !at(89 * time.Second) {
		t.Error("the Node is disconnected before three of its intervals")
	}
	if at(90 * time.Second) {
		t.Error("the Node is connected after three of its intervals")
	}
	select {
	case <-changed:
	default:
		t.Error("the change of the Node was not announced")
	}
	counters := map[string]fleet.Counters{"r1": {Requests: 5}}
	x.beats(replicaA, beatReport{NodeID: nodeOne, Stream: 1, Seen: 2000, Interval: 15_000, Counters: counters})
	if st := x.one(); !st.Connected || !st.LastSeen.Equal(x.clk.Now().Add(-2*time.Second)) || st.Counters["r1"].Requests != 5 {
		t.Errorf("after a heartbeat the status is %+v", st)
	}
	if at(90*time.Second + 43*time.Second) {
		t.Error("the shorter interval does not count")
	}
}

// TestTableCountsOnce: an event and a refused Enroll request count once,
// though a report is sent again, and those a leader counted before this
// term do not count again.
func TestTableCountsOnce(t *testing.T) {
	x := newTabled(t)
	r := report{Refused: 5, Counted: 3, Events: []event{{Seq: 4, Code: "x"}, {Seq: 5, Code: "y"}}}
	_, m := x.sayAs(replicaA, "1", r)
	if m.refused != 2 || len(m.events) != 2 {
		t.Errorf("the first report counts %+v, want 2 refused and 2 events", m)
	}
	r.Refused, r.Events = 6, append(r.Events, event{Seq: 6, Code: "z"})
	if _, m = x.sayAs(replicaA, "1", r); m.refused != 1 || len(m.events) != 1 || m.events[0].Seq != 6 {
		t.Errorf("the next report counts %+v, want 1 refused and event 6", m)
	}
	if _, m = x.sayAs(replicaA, "2", report{Refused: 1, Events: []event{{Seq: 1}}}); m.refused != 1 || len(m.events) != 1 {
		t.Errorf("a new start counts %+v, want its own numbers", m)
	}
}

// TestTableKeepsWhatItMust: the sweep forgets a disconnected Node without a
// record and a lost replica, and no other.
func TestTableKeepsWhatItMust(t *testing.T) {
	x := newTabled(t)
	now := x.clk.Now()
	x.say(replicaA,
		streamOf{node: "n1", stream: 1, opened: now}, streamOf{node: "n2", stream: 2, opened: now, ended: true},
		streamOf{node: "n3", stream: 3, opened: now, ended: true}, streamOf{node: "n4", stream: 4, opened: now})
	x.keep(map[string]bool{"n1": true, "n3": true})
	names := func(nodes []fleet.NodeStatus) []string {
		out := make([]string, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, n.NodeID)
		}
		return out
	}
	if got := names(x.list("")); !slices.Equal(got, []string{"n1", "n3", "n4"}) {
		t.Errorf("Nodes = %v", got)
	}
	if got := names(x.list(prod)); !slices.Equal(got, []string{"n1", "n3", "n4"}) {
		t.Errorf("Nodes of the Cluster = %v", got)
	}
	x.say(replicaA, streamOf{node: "n0", stream: 5, opened: now})
	if got := names(x.list(prod)); !slices.Equal(got, []string{"n0", "n1", "n3", "n4"}) {
		t.Errorf("after another Node connected the Cluster's are %v", got)
	}
	if got := x.list(other); len(got) != 0 {
		t.Errorf("Nodes of another Cluster = %v", got)
	}
	x.clk.Advance(lostAfter)
	x.tick(x.clk.Now())
	x.keep(nil)
	if len(x.sources) != 0 {
		t.Errorf("%d lost replicas are kept", len(x.sources))
	}
}

// TestTableEventTimes: the times of a NACK and a failed re-hash are the ones
// the replica noted, however late its report.
func TestTableEventTimes(t *testing.T) {
	x := newTabled(t)
	x.late = 2 * time.Second
	refused, failed := x.clk.Now().Add(-4*time.Second), x.clk.Now().Add(-6*time.Second)
	x.say(replicaA, streamOf{stream: 1, opened: x.clk.Now(), change: func(n *nodeReport) {
		n.Status.Nack = &fleet.NodeNack{Code: codeSignature, Count: 1, At: refused}
		n.Status.RehashFailures, n.Status.RehashFailedAt = 1, failed
	}})
	if st := x.one(); !st.Nack.At.Equal(refused) || !st.RehashFailedAt.Equal(failed) {
		t.Errorf("a NACK at %s and a re-hash at %s, want %s and %s", st.Nack.At, st.RehashFailedAt, refused, failed)
	}
}
