// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package feed

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/controlstoretest/peertest"
)

// TestWholeStateThenChanges feeds a relay without a state: it gets all that it
// may see, and after that each change, several of one record in one, and the
// index up to which it has everything also when nothing was for it.
func TestWholeStateThenChanges(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 100)
	c := rawFeed(t, r.server(), hello{})
	b := c.nextBatch()
	if b.Whole != WholeStart || b.At == nil || *b.At != r.position() {
		t.Errorf("first batch = %+v, want a whole state at %+v", b, r.position())
	}
	if got, want := keysOf(t, b), []string{"of eu,us", "version 0.7", "anchors 5", "eu/a=1", "us/a=1"}; !slices.Equal(got, want) {
		t.Errorf("whole state = %v, want %v", got, want)
	}
	r.put("eu/b", "1")
	if b := c.nextBatch(); b.Whole != "" || *b.At != r.position() || !slices.Equal(keysOf(t, b), []string{"eu/b=1"}) {
		t.Errorf("batch = %+v, want the new record", b)
	}
	r.put("asia/b", "secret")
	if b := c.nextBatch(); *b.At != r.position() || len(b.Items) != 0 {
		t.Errorf("batch = %+v, want the index alone", b)
	}
	// What changes while the relay does not read comes in one.
	r.put("eu/c", "1")
	at := r.position()
	for i := range 5 {
		r.put("eu/d", fmt.Sprint(i))
	}
	r.apply(controlstore.Delete{Bucket: things, Key: "eu/a"})
	var got []string
	for {
		b := c.nextBatch()
		got = append(got, keysOf(t, b)...)
		if b.At.Before(at) {
			t.Errorf("a batch goes back to %+v", *b.At)
		}
		if *b.At == r.position() {
			break
		}
	}
	if got[0] != "eu/c=1" || !slices.Contains(got, "eu/d=4") || got[len(got)-1] != "-eu/a" || len(got) > 4 {
		t.Errorf("changes = %v, want eu/c, the last eu/d and the end of eu/a", got)
	}
}

// TestNodeThatChangesCluster deletes a record whose bucket does not name the
// Cluster, and gives its key to another Cluster: a relay of the old one hears
// that it is gone and nothing else, and a relay hears nothing at all of a record
// that was never one of its Clusters.
func TestNodeThatChangesCluster(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 100)
	node := func(key, cluster string) controlstore.Op {
		return controlstore.Put{Bucket: nodes, Key: key, Value: []byte(cluster)}
	}
	r.apply(node("n1", "eu"), node("n2", "asia"))
	c := rawFeed(t, r.server(), hello{})
	if got := keysOf(t, c.nextBatch()); !slices.Contains(got, "n1=eu") || strings.Contains(strings.Join(got, " "), "n2") {
		t.Errorf("whole state = %v, want n1 and not n2", got)
	}
	for _, step := range []struct {
		ops  []controlstore.Op
		want []string
	}{
		{[]controlstore.Op{node("n1", "us"), node("n2", "asia")}, []string{"n1=us"}},
		{[]controlstore.Op{node("n1", "asia")}, []string{"-n1"}},
		{[]controlstore.Op{controlstore.Delete{Bucket: nodes, Key: "n1"}, controlstore.Delete{Bucket: nodes, Key: "n2"}}, nil},
		{[]controlstore.Op{node("n2", "eu")}, []string{"n2=eu"}},
		{[]controlstore.Op{controlstore.Delete{Bucket: nodes, Key: "n2"}}, []string{"-n2"}},
	} {
		r.apply(step.ops...)
		if got := keysOf(t, c.nextBatch()); !slices.Equal(got, step.want) {
			t.Errorf("after %+v the relay got %v, want %v", step.ops, got, step.want)
		}
	}
}

// TestRelayAwayForAsManyChangesAsAreKept asks for the changes that a replica
// remembers, and for one more.
func TestRelayAwayForAsManyChangesAsAreKept(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), controlstore.ChangesKept)
	s := r.server()
	whole := rawFeed(t, s, hello{}).nextBatch()
	for i := range controlstore.ChangesKept - 1 {
		r.put(fmt.Sprintf("asia/%d", i%7), "x")
	}
	back := hello{At: whole.At, Sight: whole.Sight}
	for _, tc := range []struct {
		missed int
		whole  WholeReason
	}{{controlstore.ChangesKept - 1, ""}, {controlstore.ChangesKept, ""}, {controlstore.ChangesKept + 1, WholeForgotten}} {
		b := rawFeed(t, s, back).nextBatch()
		if b.Whole != tc.whole || *b.At != r.position() {
			t.Errorf("after %d changes the relay gets %q up to %+v, want %q", tc.missed, b.Whole, *b.At, tc.whole)
		}
		r.put("eu/late", fmt.Sprint(tc.missed))
	}
}

// TestWholeStateWhenChangesDoNotDo gives a relay that has a state the whole one
// again, each time for its reason.
func TestWholeStateWhenChangesDoNotDo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   WholeReason
		change func(r *replica, h *hello)
	}{
		{"nothing changed", "", func(*replica, *hello) {}},
		{"other Clusters are asked for", WholeSight, func(_ *replica, h *hello) { h.Clusters = []string{"us"} }},
		{"the relay sees something else", WholeSight, func(r *replica, _ *hello) { r.see("other ") }},
		{"a storeEpoch began", WholeEpoch, func(r *replica, _ *hello) {
			r.apply(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 9, Epoch: 9, Signed: []byte("anchors")}})
		}},
		{"a snapshot was installed", WholeForgotten, func(r *replica, _ *hello) { r.m.Restore(r.m.Snapshot()) }},
		{"another entry is at that index", WholeLost, func(_ *replica, h *hello) { h.At.Entry = controlstore.Sum([]byte("lost")) }},
		{"the relay has its state from a snapshot", WholeForgotten, func(_ *replica, h *hello) { h.At.Entry = controlstore.Digest{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplica(t, clocktest.New(begin), 100)
			s := r.server()
			first := rawFeed(t, s, hello{}).nextBatch()
			at := *first.At
			h := hello{At: &at, Sight: first.Sight}
			tc.change(r, &h)
			b := rawFeed(t, s, h).nextBatch()
			if want := r.position(); b.Whole != tc.want || b.At.Epoch != want.Epoch || b.At.Index != want.Index || b.At.Entry != want.Entry {
				t.Errorf("batch = %q up to %+v, want %q up to %+v", b.Whole, *b.At, tc.want, want)
			}
			if tc.want == "" && len(b.Items) != 0 || tc.want != "" && len(b.Items) < 3 {
				t.Errorf("batch = %v", keysOf(t, b))
			}
		})
	}
}

// TestChangesBeneathAnOpenFeed has the same happen while a relay is connected:
// it gets the whole state once, and then changes again.
func TestChangesBeneathAnOpenFeed(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 100)
	c := rawFeed(t, r.server(), hello{})
	c.nextBatch()
	for i, step := range []struct {
		name   string
		want   WholeReason
		change func()
	}{
		{"a storeEpoch", WholeEpoch, func() {
			r.apply(controlstore.AcceptAnchorSet{AnchorSet: controlstore.AnchorSet{Version: 9, Epoch: 9, Signed: []byte("anchors")}})
		}},
		{"another sight", WholeSight, func() {
			r.see("other ")
			r.put("asia/b", "x")
		}},
		{"a snapshot", WholeForgotten, func() {
			r.put("eu/s", "x")
			c.nextBatch()
			r.m.Restore(r.m.Snapshot())
		}},
	} {
		step.change()
		if b := c.nextBatch(); b.Whole != step.want {
			t.Errorf("%s: batch = %q, want %q", step.name, b.Whole, step.want)
		}
		for range 2 {
			r.put("eu/z", fmt.Sprint(i))
			if b := c.nextBatch(); b.Whole != "" || len(b.Items) != 1 {
				t.Errorf("after %s: batch = %q with %v, want one change", step.name, b.Whole, keysOf(t, b))
			}
		}
	}
}

// TestRecordOfARelayChanges beneath an open feed: the relay gets the state of what it
// may serve then of the Clusters that it wants to, which may be none, and nothing more
// of a Cluster that was taken away. What changes nothing of that is one change like any
// other.
func TestRecordOfARelayChanges(t *testing.T) {
	type step struct {
		// record are the Clusters that the record of the relay has from then on.
		record []string
		whole  WholeReason
		want   []string
	}
	of := func(clusters string, things ...string) []string {
		return append([]string{"of " + clusters, "version 0.7", "anchors 5"}, things...)
	}
	for _, tc := range []struct {
		name string
		// wants are the Clusters that the settings of the relay name.
		wants []string
		first []string
		steps []step
	}{
		{"all of its record", nil, of("eu,us", "eu/a=1", "us/a=1"), []step{
			{[]string{"us"}, WholeSight, of("us", "us/a=1")},
			{[]string{"asia", "us"}, WholeSight, of("asia,us", "asia/a=1", "us/a=1")},
			{[]string{"eu"}, WholeSight, of("eu", "eu/a=1")},
		}},
		{"some of its record", []string{"eu", "us"}, of("eu,us", "eu/a=1", "us/a=1"), []step{
			{[]string{"asia", "eu", "us"}, "", nil},
			{[]string{"asia", "us"}, WholeSight, of("us", "us/a=1")},
			{[]string{"us"}, "", nil},
			{[]string{"asia"}, WholeSight, of("")},
			{[]string{"eu"}, WholeSight, of("eu", "eu/a=1")},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplica(t, clocktest.New(begin), 100)
			c := rawFeed(t, r.server(), hello{Clusters: tc.wants})
			if got := keysOf(t, c.nextBatch()); !slices.Equal(got, tc.first) {
				t.Errorf("the relay begins with %v, want %v", got, tc.first)
			}
			for _, s := range tc.steps {
				r.allow(s.record...)
				if b := c.nextBatch(); b.Whole != s.whole || *b.At != r.position() || !slices.Equal(keysOf(t, b), s.want) {
					t.Errorf("with %v on record: batch = %q with %v, want %q with %v", s.record, b.Whole, keysOf(t, b), s.whole, s.want)
				}
			}
			// None of these is its Cluster any more.
			r.put("us/late", "secret")
			r.put("asia/late", "secret")
			for at := (controlstore.Position{}); at != r.position(); {
				b := c.nextBatch()
				if at = *b.At; len(b.Items) != 0 {
					t.Errorf("the relay gets %v of a Cluster that it may not serve", keysOf(t, b))
				}
			}
		})
	}
}

// TestSightIsKept asks for the sight of an open feed once as long as it holds.
func TestSightIsKept(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 100)
	c := rawFeed(t, r.server(), hello{})
	c.nextBatch()
	for range 10 {
		r.put("eu/b", "x")
		c.nextBatch()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.looks != 1 {
		t.Errorf("%d sights were made, want one", r.looks)
	}
}

// TestRefusals names why a relay gets no feed, how far the replica is when it can
// say so, and to a relay that is ahead of it also how far the leader is.
func TestRefusals(t *testing.T) {
	ahead := controlstore.Position{Epoch: 5, Index: 1000, Entry: controlstore.Sum([]byte("x"))}
	newer := controlstore.Position{Epoch: 6, Index: 1, Entry: controlstore.Sum([]byte("x"))}
	for _, tc := range []struct {
		name  string
		hello hello
		set   func(r *replica)
		want  refusalReason
	}{
		{"stale", hello{}, func(r *replica) { r.hear(bound) }, refusedStale},
		{"halted", hello{}, func(r *replica) { r.fail(controlstore.ErrHalted) }, refusedStale},
		{"without a state", hello{}, func(r *replica) { r.m = controlstore.NewMachine(v07) }, refusedStale},
		{"behind in the log", hello{At: &ahead}, func(*replica) {}, refusedBehind},
		{"behind a storeEpoch", hello{At: &newer}, func(*replica) {}, refusedBehind},
		{"another Cluster", hello{Clusters: []string{"eu", "asia"}}, func(*replica) {}, refusedClusters},
		{"another Cluster after a start", hello{Clusters: []string{"eu", "asia"}, At: &controlstore.Position{Epoch: 5, Index: 2}}, func(*replica) {}, refusedClusters},
		{"no such relay", hello{}, func(r *replica) {
			r.apply(controlstore.Delete{Bucket: controlstore.BucketRelays, Key: string(relay.ServerID)})
		}, refusedUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplica(t, clocktest.New(begin), 100)
			tc.set(r)
			c := rawFeed(t, r.server(), tc.hello)
			m := c.next()
			if m.Refusal == nil || m.Refusal.Reason != tc.want || m.Refusal.Detail == "" {
				t.Fatalf("message = %+v, want a refusal as %s", m, tc.want)
			}
			want := r.position()
			if tc.name == "halted" {
				want = controlstore.Position{}
			}
			if got := m.Refusal.At; got.Epoch != want.Epoch || got.Index != want.Index || got.Entry != want.Entry {
				t.Errorf("the replica says that it is at %+v, want %+v", got, want)
			}
			if leader := m.Refusal.Leader; (leader != nil) != (tc.want == refusedBehind) || leader != nil && leader.Index != want.Index {
				t.Errorf("the replica says that the leader is at %+v", leader)
			}
			if _, err := c.read(); !errors.Is(err, io.EOF) {
				t.Errorf("after the refusal: %v, want the end", err)
			}
		})
	}
}

// TestRelayThatLostItsHistory: a relay that holds the history of its state for lost
// gets an older one only when the leader is behind it too. A replica that is not
// behind feeds it as always.
func TestRelayThatLostItsHistory(t *testing.T) {
	const ahead, asFar = 1000, 0
	for _, tc := range []struct {
		name string
		// index is how far the relay is, asFar for as far as the replica.
		index  uint64
		sure   bool
		leader func(r *replica) func(context.Context) (controlstore.Position, error)
		want   WholeReason
		// behind is true when the replica refuses instead, and told is how far
		// it says that the leader is.
		behind bool
		told   uint64
	}{
		{"the leader is behind too", ahead, true, leaderAt(5, 7), WholeLost, false, 0},
		{"the relay is not sure", ahead, false, leaderAt(5, 7), "", true, 7},
		{"the leader is as far", ahead, true, leaderAt(5, ahead), "", true, ahead},
		{"the leader is in an earlier storeEpoch", ahead, true, leaderAt(4, 7), "", true, 7},
		{"the leader is in a later storeEpoch", ahead, true, leaderAt(6, 7), "", true, 7},
		{"the leader says nothing", ahead, true, func(*replica) func(context.Context) (controlstore.Position, error) {
			return func(context.Context) (controlstore.Position, error) {
				return controlstore.Position{}, controlstore.ErrNoLeader
			}
		}, "", true, 0},
		{"the leader has no state", ahead, true, leaderAt(0, 0), "", true, 0},
		{"the replica caught up meanwhile", 7, true, func(r *replica) func(context.Context) (controlstore.Position, error) {
			return func(context.Context) (controlstore.Position, error) {
				p := r.position()
				r.put("eu/late", "1")
				return p, nil
			}
		}, WholeLost, false, 0},
		{"the replica is not behind", asFar, true, leaderAt(5, 7), "", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReplica(t, clocktest.New(begin), 100)
			r.leader = tc.leader(r)
			at := r.position()
			if tc.index != asFar {
				at = controlstore.Position{Epoch: 5, Index: tc.index, Entry: controlstore.Sum([]byte("lost"))}
			}
			c := rawFeed(t, r.server(), hello{At: &at, Sight: clusterSight{clusters: relay.Clusters}.Token(), Lost: tc.sure})
			if tc.behind {
				got := c.nextRefusal()
				if got.Reason != refusedBehind || (got.Leader != nil) != (tc.told != 0) || got.Leader != nil && got.Leader.Index != tc.told {
					t.Errorf("refusal = %+v, want behind with a leader at %d", got, tc.told)
				}
				return
			}
			if b := c.nextBatch(); b.Whole != tc.want || b.At.Index != r.position().Index {
				t.Errorf("batch = %q up to %+v, want %q", b.Whole, *b.At, tc.want)
			}
			// Only what the relay said of its first state makes it take an older
			// one.
			r.put("eu/next", "1")
			if b := c.nextBatch(); b.Whole != "" || !slices.Equal(keysOf(t, b), []string{"eu/next=1"}) {
				t.Errorf("batch = %q with %v, want the change", b.Whole, keysOf(t, b))
			}
		})
	}
}

// leaderAt has the leader of a replica be at a position.
func leaderAt(epoch, index uint64) func(*replica) func(context.Context) (controlstore.Position, error) {
	return func(*replica) func(context.Context) (controlstore.Position, error) {
		return func(context.Context) (controlstore.Position, error) {
			return controlstore.Position{Epoch: epoch, Index: index}, nil
		}
	}
}

// TestLeaderThatDoesNotAnswer: a replica waits for its leader no longer than half of
// SilenceLimit, and then says that it is behind without the leader's word.
func TestLeaderThatDoesNotAnswer(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		r := newReplica(t, clk, 100)
		r.leader = func(ctx context.Context) (controlstore.Position, error) {
			<-ctx.Done()
			return controlstore.Position{}, ctx.Err()
		}
		began := clk.Now()
		c := rawFeed(t, r.server(), hello{At: &controlstore.Position{Epoch: 5, Index: 1000}, Lost: true})
		if got, took := c.nextRefusal(), clk.Since(began); got.Reason != refusedBehind || got.Leader != nil || took != controlstore.SilenceLimit/2 {
			t.Errorf("refusal = %+v after %s, want behind without a leader after %s", got, took, controlstore.SilenceLimit/2)
		}
	})
}

// TestOpenFeedEnds ends a feed that is open once the replica is stale, and once
// the relay is removed.
func TestOpenFeedEnds(t *testing.T) {
	t.Run("stale", func(t *testing.T) {
		clk := clocktest.New(begin)
		r := newReplica(t, clk, 100)
		s := r.server()
		c := rawFeed(t, s, hello{})
		c.nextBatch()
		r.hear(0)
		clk.Advance(bound)
		if got := c.nextRefusal(); got.Reason != refusedStale {
			t.Errorf("refusal = %+v, want stale", got)
		}
		peertest.WaitFor(t, "the end of the feed", func() bool { return s.Relays() == 0 })
	})
	t.Run("removed", func(t *testing.T) {
		r := newReplica(t, clocktest.New(begin), 100)
		c := rawFeed(t, r.server(), hello{})
		c.nextBatch()
		r.apply(controlstore.Delete{Bucket: controlstore.BucketRelays, Key: string(relay.ServerID)})
		if got := c.nextRefusal(); got.Reason != refusedUnknown || got.At != r.position() {
			t.Errorf("refusal = %+v, want unknown at %+v", got, r.position())
		}
	})
}

// TestBeatsOfAReplica sends a beat with the first state and then eight within the
// bound, each with the age of the word of a leader that the state has, which is
// as old as before the state was read.
func TestBeatsOfAReplica(t *testing.T) {
	bubble(t, func(t *testing.T, clk clock.Clock) {
		r := newReplica(t, clk, 100)
		r.hear(100 * time.Millisecond)
		c := rawFeed(t, r.server(), hello{})
		c.nextBatch()
		last := clk.Now()
		for i, want := range []time.Duration{100, 225, 350, 475, 600, 725, 125, 250} {
			want *= time.Millisecond
			if m := c.next(); m.Beat == nil || m.Beat.Bound != bound || m.Beat.Age != want || m.Beat.Alive != 1 {
				t.Fatalf("message %d = %+v, want a beat of %s", i, m, want)
			}
			if i > 0 && clk.Since(last) != bound/8 {
				t.Errorf("beat %d came after %s, want %s", i, clk.Since(last), bound/8)
			}
			if last = clk.Now(); i == 5 {
				r.hear(0)
			}
		}
	})
}

// TestLargeStateGoesInParts sends a state that does not fit into a message: no
// part is larger than it has to be, the last one alone says how far it reaches,
// and an item as large as an entry of the log fits.
func TestLargeStateGoesInParts(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 100)
	for i := range 40 {
		r.put(fmt.Sprintf("eu/%02d", i), strings.Repeat("x", 10<<10))
	}
	r.put("us/large", strings.Repeat("y", 700<<10))
	c := rawFeed(t, r.server(), hello{})
	parts, items, largest := 0, 0, 0
	for {
		b := c.nextBatch()
		parts++
		items += len(b.Items)
		size := 0
		for _, it := range b.Items {
			size += len(it)
		}
		largest = max(largest, size)
		if size > fullMessage && len(b.Items) > 1 {
			t.Errorf("part %d has %d bytes in %d items", parts, size, len(b.Items))
		}
		if (b.Whole != "") != (parts == 1) {
			t.Errorf("part %d is a whole state for %q", parts, b.Whole)
		}
		if b.At != nil {
			break
		}
	}
	if parts < 8 || items != 46 || largest < 700<<10 {
		t.Errorf("%d items in %d parts, the largest of %d bytes", items, parts, largest)
	}
}

// TestSlowRelay has one relay read nothing while another one gets every change:
// the slow one waits for nobody and nobody for it, and once it reads again it
// gets the whole state, as the replica forgot what it lacks.
func TestSlowRelay(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 10)
	other := relay
	other.ServerID = "relay-2"
	r.join(other)
	s := r.server()
	slow := rawFeed(t, s, hello{})
	slow.nextBatch()
	quick := rawFeedOf(t, s, other.ServerID, hello{})
	quick.nextBatch()
	for i := range 30 {
		r.put("eu/b", fmt.Sprint(i))
		if b := quick.nextBatch(); b.Whole != "" || !slices.Equal(keysOf(t, b), []string{fmt.Sprintf("eu/b=%d", i)}) {
			t.Fatalf("the quick relay got %q with %v after change %d", b.Whole, keysOf(t, b), i)
		}
	}
	var wholes []WholeReason
	for {
		b := slow.nextBatch()
		if b.Whole != "" {
			wholes = append(wholes, b.Whole)
		}
		if *b.At == r.position() {
			if got := keysOf(t, b); !slices.Contains(got, "eu/b=29") {
				t.Errorf("the slow relay has %v, want the last change", got)
			}
			break
		}
	}
	if !reflect.DeepEqual(wholes, []WholeReason{WholeForgotten}) {
		t.Errorf("the slow relay got whole states for %v, want one that was forgotten", wholes)
	}
}

// TestNewestFeedOfARelay opens a second feed of one relay: the first one ends,
// also while it waits for the relay, and the replica counts one.
func TestNewestFeedOfARelay(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 100)
	s := r.server()
	first := rawFeed(t, s, hello{})
	peertest.WaitFor(t, "the first feed", func() bool { return s.Relays() == 1 })
	second := rawFeed(t, s, hello{})
	second.nextBatch()
	peertest.WaitFor(t, "the end of the first feed", func() bool {
		_, err := first.conn.Write([]byte{0})
		return err != nil
	})
	if n := s.Relays(); n != 1 {
		t.Errorf("the replica feeds %d relays, want one", n)
	}
	r.put("eu/b", "1")
	if got := keysOf(t, second.nextBatch()); !slices.Equal(got, []string{"eu/b=1"}) {
		t.Errorf("the second feed got %v", got)
	}
	_ = second.conn.Close()
	peertest.WaitFor(t, "the end of the second feed", func() bool { return s.Relays() == 0 })
}

// TestMalformedBeginning ends a feed whose first two messages are not what a relay
// begins with.
func TestMalformedBeginning(t *testing.T) {
	r := newReplica(t, clocktest.New(begin), 100)
	for name, bodies := range map[string][]string{
		"no JSON":                       {"x"},
		"an unknown field":              {`{"binaryVersion":"0.7.0","secrets":true}`},
		"something else than an alive":  {`{"binaryVersion":"0.7.0"}`, `{"binaryVersion":"0.7.0"}`},
		"an alive that has no number 1": {`{"binaryVersion":"0.7.0"}`, `{"number":-1}`},
	} {
		conn, end := serveOn(r.server(), relay.ServerID)
		t.Cleanup(end)
		for _, body := range bodies {
			b := binary.BigEndian.AppendUint32(nil, uint32(len(body))) //nolint:gosec // G115: a few bytes.
			if _, err := conn.Write(append(b, body...)); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := io.ReadAll(conn); err != nil || len(bytes.TrimSpace(got)) != 0 {
			t.Errorf("%s: the replica answers %q, %v", name, got, err)
		}
	}
}
