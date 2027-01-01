// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
)

// TestRelayBeforeItsState: until the first whole state is there the relay has
// nothing to read, and says which replica answered what.
func TestRelayBeforeItsState(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		stale := r.open(homeA)
		stale.lose()
		pass(5 * time.Second)
		rel := r.relay(relayEU, "", func(c *StoreConfig) { c.JoinPeer = "" }, homeA, homeB)
		pass(time.Second)
		if err := rel.View(func(controlstore.View) { t.Error("there is a state") }); !errors.Is(err, controlstore.ErrLoading) {
			t.Errorf("View = %v, want ErrLoading", err)
		}
		select {
		case <-rel.Ready():
			t.Error("the relay is ready")
		default:
		}
		got := rel.Waiting()
		for _, want := range []string{
			"no replica gives the relay the state of its Clusters", "at " + homeA + ": replica cp-1: refused: this replica has not heard from a leader for",
			"at " + homeB + ": controlstore: dial " + homeB + ": nobody listens",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("Waiting() = %q, without %q", got, want)
			}
		}
		if f, _ := rel.Freshness(); f != controlstore.Stale {
			t.Errorf("without a state the relay is %s, want stale", f)
		}
		// The other replica has a leader.
		r.open(homeB)
		r.loads(rel)
		if got := rel.Waiting(); got != "" {
			t.Errorf("with its state the relay waits: %q", got)
		}
		covered := false
		if err := rel.View(func(v controlstore.View) { covered = v.Covers("eu") && !v.Covers("us") }); err != nil || !covered {
			t.Errorf("the relay covers its Cluster alone: %t, %v", covered, err)
		}
		if st := rel.Feed(); st.Peer != homeB || len(st.Said) != 0 {
			t.Errorf("the relay is fed by %+v, want by %s", st, homeB)
		}
		if f, _ := rel.Freshness(); f != controlstore.Fresh || rel.StaleAfter() != bound || rel.LeaderContactAgeSeconds() != 0 {
			t.Errorf("the relay is %s with a bound of %s", f, rel.StaleAfter())
		}
	})
}

// TestClusterTheRecordLacks: a Cluster in relay.clusters[] that the record of the
// relay lacks when it starts keeps it from becoming ready, and it says so.
func TestClusterTheRecordLacks(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.open(homeA)
		rel := r.relay(relayEU, "", nil)
		rel.set(feed.Settings{Peers: []string{homeA}, Clusters: []string{"eu", "us"}})
		pass(time.Minute)
		if got, want := rel.Waiting(), "the relay may not serve Cluster us: its record has Cluster eu"; !strings.Contains(got, want) {
			t.Errorf("Waiting() = %q, without %q", got, want)
		}
		rel.set(feed.Settings{Peers: []string{homeA}, Clusters: []string{"eu"}})
		r.loads(rel)
	})
}

// TestRecordOfARelayThatChanges: a relay goes by its record as it is now, and neither
// side starts again for it. The relay serves a Cluster that the record gained, and
// holds nothing more of one that the record lost, not a file of its Revisions either.
// Of what relay.clusters[] names it serves what the record has, and without any of
// that left none, which it says. OnRecord hears of each record once.
func TestRecordOfARelayThatChanges(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.open(homeA)
		revisions := map[string]controlstore.RevisionRecord{"eu": r.revision("prod", "one"), "us": r.revision("qa", "two")}
		for cluster, rev := range revisions {
			r.assign(cluster, rev, 1)
		}
		var told atomic.Int64
		rel := r.relay(relayEU, "", func(c *StoreConfig) { c.OnRecord = func() { told.Add(1) } }, homeA)
		r.loads(rel)
		serves := func(when string, records int64, waits string, clusters ...string) {
			t.Helper()
			pass(time.Second)
			if got := told.Load(); got != records {
				t.Errorf("%s: OnRecord heard of %d records, want %d", when, got, records)
			}
			if got := rel.Waiting(); got != waits {
				t.Errorf("%s: Waiting() = %q, want %q", when, got, waits)
			}
			for cluster, rev := range revisions {
				var covers, assigned bool
				if err := rel.View(func(v controlstore.View) { covers, assigned = v.Covers(cluster), len(v.Assignments(cluster)) > 0 }); err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				want := slices.Contains(clusters, cluster)
				defined, form := rel.record(fleet.BucketClusters, cluster) != "", rel.HasContent(rev.Digest)
				file := rel.HasContent(rev.Pinned[0])
				if covers != want || assigned != want || defined != want || form != want || file != want {
					t.Errorf("%s: of Cluster %s the relay has the state %t, its definition %t, an assignment %t, and of its Revision the form %t and a file %t, want each %t",
						when, cluster, covers, defined, assigned, form, file, want)
				}
			}
		}
		serves("at first", 1, "", "eu")
		r.allow("eu", "us")
		serves("with a Cluster more", 2, "", "eu", "us")
		r.allow("us")
		serves("without the first Cluster", 3, "", "us")
		rel.set(feed.Settings{Peers: []string{homeA}, Clusters: []string{"us"}})
		serves("with the Cluster in its settings", 3, "", "us")
		r.allow("eu", "us")
		serves("with a Cluster that its settings do not name", 4, "", "us")
		r.allow("eu")
		serves("without any that its settings name", 5, "the relay may not serve Cluster us: its record has Cluster eu")
		r.allow("eu", "us")
		serves("with it again", 6, "", "us")
		if got := rel.halted(); len(got) != 0 {
			t.Errorf("the relay halted: %v", got)
		}
	})
}

// TestPeersOfARelay: without relay.peers[] the relay asks the replica that the
// join named and then those that the state names; with it, these alone.
func TestPeersOfARelay(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}, {ServerID: "cp-2", Address: homeB, Voter: true}})
		a := r.open(homeA)
		rel := r.relay(relayEU, "", func(c *StoreConfig) { c.JoinPeer = homeA })
		r.loads(rel)
		if got := rel.Store.settings().Peers; !slices.Equal(got, []string{homeA, homeB}) {
			t.Errorf("the relay knows %v, want the peer of the join and the members", got)
		}
		r.open(homeB)
		a.lose()
		pass(5 * time.Second)
		if got := rel.Feed().Peer; got != homeB {
			t.Errorf("once the peer of the join lost its leader the relay is fed by %q, want by %s", got, homeB)
		}
		rel.set(feed.Settings{Peers: []string{homeC}})
		pass(5 * time.Second)
		if got := rel.Store.settings().Peers; !slices.Equal(got, []string{homeC}) || rel.Feed().Peer != "" {
			t.Errorf("with relay.peers[] the relay asks %v, and is fed by %q", got, rel.Feed().Peer)
		}
	})
}

// unknownReplica is what the log has of a replica that the relay took without
// knowing it.
const unknownReplica = "the relay takes a replica that it does not know"

// TestReplicaThatIsNoMember: a relay takes nothing from a replica that its state
// does not name, until it heard nothing for so long that the replicas may be
// others by now, and then it says so once. One whose own state does not name it,
// or no longer, ends there too.
func TestReplicaThatIsNoMember(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		first := []controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}}
		r.SetMembers(first)
		a := r.open(homeA)
		r.open(homeB)
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		// The relay hears no more of what the deployment does: another replica
		// takes the place of the one that it knows.
		a.net.Close()
		r.SetMembers([]controlstore.Member{{ServerID: "cp-2", Address: homeB, Voter: true}})
		rel.set(feed.Settings{Peers: []string{homeB}})
		pass(20 * time.Second)
		if got := rel.Feed(); got.Peer != "" || !strings.Contains(got.Said[homeB], "server cp-2 is neither a member nor pending") {
			t.Errorf("a replica that the state does not name feeds the relay: %+v", got)
		}
		if got := rel.logs.lines(unknownReplica, "server_id=cp-2"); len(got) != 0 {
			t.Errorf("the relay says that it takes a replica that it refuses: %q", got)
		}
		pass(20 * time.Second)
		if got := rel.Feed().Peer; got != homeB {
			t.Errorf("after %s without a word the relay is fed by %q, want by %s", controlstore.RebalanceAfter, got, homeB)
		}
		if got := rel.logs.lines(unknownReplica, "level=WARN", "server_id=cp-2", "address="+homeB, "it heard nothing of its deployment for more than 30s"); len(got) != 1 {
			t.Errorf("the log has %q of the replica that the relay did not know, want one line", got)
		}
		r.open(homeA)
		r.SetMembers(first)
		pass(5 * time.Second)
		if got := rel.Feed(); got.Peer != "" || !strings.Contains(got.Said[homeB], "server cp-2 is neither a member nor pending") {
			t.Errorf("a replica that was removed still feeds the relay: %+v", got)
		}
		rel.set(feed.Settings{Peers: []string{homeA, homeB}})
		pass(5 * time.Second)
		if got := rel.Feed().Peer; got != homeA {
			t.Errorf("the relay is fed by %q, want by %s", got, homeA)
		}
	})
}

// TestReplicaThatItsStateDoesNotName: a relay that never had a state takes the
// first replica that the peer CA vouches for, and says so once. When the state
// that it gets there does not name that replica, this ends at once, also for the
// connections that are no feed.
func TestReplicaThatItsStateDoesNotName(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}})
		r.open(homeB).answer(func(controlstore.ServerID, controlstore.StatusRequest) controlstore.StatusResponse {
			t.Error("the relay reports through a replica that it does not know")
			return controlstore.StatusResponse{}
		})
		rel := r.relay(relayEU, "", nil, homeB)
		r.loads(rel)
		pass(time.Second)
		if got := rel.Feed(); got.Peer != "" || !strings.Contains(got.Said[homeB], "server cp-2 is neither a member nor pending") {
			t.Errorf("a replica that is not in its own state feeds the relay: %+v", got)
		}
		if got := rel.logs.lines(unknownReplica, "level=WARN", "server_id=cp-2", "address="+homeB, "it knows no replica yet"); len(got) != 1 {
			t.Errorf("the log has %q of the replica that the relay did not know, want one line", got)
		}
		r.open(homeA)
		rel.set(feed.Settings{Peers: []string{homeA}})
		pass(time.Second)
		if got := rel.Feed(); got.ServerID != "cp-1" {
			t.Errorf("the relay is fed by %+v, want by the replica that the state names", got)
		}
		if got := rel.logs.lines(unknownReplica, "server_id=cp-1"); len(got) != 0 {
			t.Errorf("the relay says of a replica that its state names: %q", got)
		}
	})
}

// TestRemovedReplica: a replica that the deployment removed feeds no relay that
// knows it, whatever the age of what the relay knows, and also after a restart.
func TestRemovedReplica(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}, {ServerID: "cp-2", Address: homeB, Voter: true}})
		r.open(homeA)
		b := r.open(homeB)
		rel := r.relay(relayEU, "", nil, homeB)
		r.loads(rel)
		refused := func(rel *relay, when string) {
			t.Helper()
			if got := rel.Feed(); got.Peer != "" || !strings.Contains(got.Said[homeB], "server cp-2 is revoked") {
				t.Errorf("%s the removed replica feeds the relay, or it says something else: %+v", when, got)
			}
			if err := rel.net.Fetch(t.Context(), homeB, controlstore.Sum(nil), func(controlstore.ObjectHeader, io.Reader) error { return nil }); err == nil || !strings.Contains(err.Error(), "server cp-2 is revoked") {
				t.Errorf("%s the removed replica is asked for content: %v", when, err)
			}
			if _, err := rel.net.Ask(t.Context(), homeB, controlstore.StatusRequest{Kind: "quick"}); err == nil || !strings.Contains(err.Error(), "server cp-2 is revoked") {
				t.Errorf("%s the removed replica passes requests on: %v", when, err)
			}
			if got := rel.logs.lines(unknownReplica); len(got) != 0 && when != "fresh" {
				t.Errorf("%s the relay says that it takes %q", when, got)
			}
		}
		// The replica that feeds the relay tells it of its own end.
		r.SetMembers([]controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}})
		r.revoke("cp-2")
		pass(500 * time.Millisecond)
		if f, _ := rel.Freshness(); f != controlstore.Fresh {
			t.Errorf("the state of the relay is %s", f)
		}
		refused(rel, "fresh")
		pass(5 * time.Second)
		rel.logs.mu.Lock()
		rel.logs.text.Reset()
		rel.logs.mu.Unlock()
		if f, _ := rel.Freshness(); f != controlstore.Stale {
			t.Errorf("after 5 s without a feed the relay is %s", f)
		}
		refused(rel, "stale")
		pass(time.Hour)
		if f, _ := rel.Freshness(); f != controlstore.Rebalancing {
			t.Errorf("after an hour without a feed the relay is %s", f)
		}
		refused(rel, "after an hour without a word")
		if err := rel.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		again := r.relay(relayEU, rel.dir, nil, homeB)
		refused(again, "after a restart")
		pass(time.Hour)
		refused(again, "an hour after a restart")
		if b.hub.Relays() != 0 {
			t.Errorf("the removed replica feeds %d relays", b.hub.Relays())
		}
		// A replica that the relay never heard of takes their place, now that the
		// relay knows of nothing for so long.
		r.SetMembers([]controlstore.Member{{ServerID: "cp-3", Address: homeC, Voter: true}})
		r.open(homeC)
		again.set(feed.Settings{Peers: []string{homeB, homeC}})
		r.loads(again)
		if got := again.Feed(); got.ServerID != "cp-3" {
			t.Errorf("the relay is fed by %+v, want by cp-3", got)
		}
	})
}

// TestReplicasThatARelayKnows: whatever its Clusters are, a relay gets which
// replicas the deployment has, which are about to join and which it removed, with
// its first state and with every change.
func TestReplicasThatARelayKnows(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		members := []controlstore.Member{{ServerID: "cp-1", Address: homeA, Voter: true}, {ServerID: "cp-2", Address: homeB, Voter: true}}
		r.SetMembers(members)
		r.revoke("cp-7")
		r.commit(controlstore.AddPending{Member: controlstore.PendingMember{ServerID: "cp-3", Address: homeC, At: time.Now()}})
		r.open(homeA)
		r.join("relay-none", "nowhere")
		relays := []*relay{r.relay(relayEU, "", nil, homeA), r.relay(relayUS, "", nil, homeA), r.relay("relay-none", "", nil, homeA)}
		expect := func(when string, members []controlstore.Member, pending []controlstore.PendingMember, revoked ...controlstore.ServerID) {
			t.Helper()
			for _, rel := range relays {
				r.loads(rel)
				got := rel.mirror.Known()
				if !slices.Equal(got.Members, members) || !slices.Equal(got.Pending, pending) || !slices.Equal(got.Revoked, revoked) {
					t.Errorf("%s %s knows %+v, want the members %v, the pending ones %v and the removed ones %v", when, rel.ServerID(), got, members, pending, revoked)
				}
			}
		}
		one, two, three := controlstore.Member{ServerID: "cp-1", Address: homeA}, controlstore.Member{ServerID: "cp-2", Address: homeB}, controlstore.Member{ServerID: "cp-3", Address: homeC}
		expect("with its first state", []controlstore.Member{one, two}, []controlstore.PendingMember{{ServerID: "cp-3", Address: homeC}}, "cp-7")
		r.SetMembers(append(members, controlstore.Member{ServerID: "cp-3", Address: homeC, Voter: true}))
		pass(time.Second)
		expect("once one joined", []controlstore.Member{one, two, three}, nil, "cp-7")
		r.SetMembers([]controlstore.Member{members[0], {ServerID: "cp-3", Address: homeC, Voter: true}})
		r.revoke("cp-2")
		pass(time.Second)
		expect("once one was removed", []controlstore.Member{one, three}, nil, "cp-2", "cp-7")
	})
}

// TestOneAddressManyReplicas gives a relay one address, where the replicas of
// the deployment answer in turn with certificates that name other hosts. Whichever
// answers feeds the relay, passes its requests on and gives it content, and where
// one cannot, the relay comes to the next one within a moment.
func TestOneAddressManyReplicas(t *testing.T) {
	const front = "control.home.example:8092"
	// begin starts three replicas behind the address, and a relay that knows no
	// other.
	begin := func(t *testing.T) (*region, []*home, *relay) {
		r := newRegion(t)
		homes := []*home{r.open(homeA), r.open(homeB), r.open(homeC)}
		r.SetMembers([]controlstore.Member{
			{ServerID: "cp-1", Address: "cp-1.peers.home.internal:8092", Voter: true},
			{ServerID: "cp-2", Address: "cp-2.peers.home.internal:8092", Voter: true},
			{ServerID: "cp-3", Address: "cp-3.peers.home.internal:8092", Voter: true},
		})
		r.lead(front, homes...)
		rel := r.relay(relayEU, "", nil, front)
		r.loads(rel)
		return r, homes, rel
	}
	t.Run("status", func(t *testing.T) {
		bubble(t, func(t *testing.T) {
			_, homes, rel := begin(t)
			for range 6 {
				if _, err := rel.SendStatus(t.Context(), "nodeReport", nil); err != nil {
					t.Errorf("SendStatus = %v", err)
				}
			}
			for _, h := range homes {
				h.mu.Lock()
				asked := len(h.asked)
				h.mu.Unlock()
				if asked < 2 {
					t.Errorf("%s passed %d requests on, want every replica to have its turn", h.id, asked)
				}
			}
			// One of them no longer takes connections.
			homes[1].net.Close()
			for range 6 {
				if _, err := rel.SendStatus(t.Context(), "nodeReport", nil); err != nil {
					t.Errorf("with one of three replicas gone SendStatus = %v", err)
				}
			}
		})
	})
	t.Run("content", func(t *testing.T) {
		bubble(t, func(t *testing.T) {
			r, homes, rel := begin(t)
			// Only one replica has what a new Revision brings.
			form := object(controlstore.KindRevision, "form of one")
			homes[0].lack(form.Digest())
			homes[1].lack(form.Digest())
			rev := r.revision("prod", "one")
			pass(3 * time.Second)
			if !rel.HasContent(rev.Digest) || !rel.HasContent(rev.Pinned[0]) {
				t.Errorf("after 3 s the relay has the form %t and the pinned file %t, want both", rel.HasContent(rev.Digest), rel.HasContent(rev.Pinned[0]))
			}
			rel.content.Remove(rev.Digest)
			began := time.Now()
			if got, err := rel.Content(t.Context(), rev.Digest); err != nil || string(got.Data) != "form of one" || time.Since(began) > 3*time.Second {
				t.Errorf("Content = %q, %v after %s", got.Data, err, time.Since(began))
			}
		})
	})
	t.Run("a replica that becomes stale", func(t *testing.T) {
		bubble(t, func(t *testing.T) {
			r, homes, rel := begin(t)
			for range homes[1:] {
				from := rel.Feed().ServerID
				i := slices.IndexFunc(homes, func(h *home) bool { return h.id == from })
				if i < 0 {
					t.Fatalf("the relay is fed by %q", from)
				}
				pass(time.Minute)
				homes[i].lose()
				pass(bound + 2*time.Second)
				if got := rel.Feed().ServerID; got == "" || got == from {
					t.Errorf("once %s was stale for 2 s the relay is fed by %q, want by another one", from, got)
				}
				if f, age := rel.Freshness(); f != controlstore.Fresh {
					t.Errorf("the relay is %s, and its state %s old", f, age)
				}
			}
			rev := r.revision("prod", "after that")
			pass(3 * time.Second)
			if !rel.HasContent(rev.Digest) {
				t.Error("the relay has no content from the last replica that has a leader")
			}
		})
	})
}

// TestContentOnDisk: the relay fetches what its state names, keeps it by its
// digest, and lets go of what the state names no longer, also of what an earlier
// run left.
func TestContentOnDisk(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.open(homeA)
		one := r.revision("prod", "one")
		dir := t.TempDir()
		left, err := contentdir.Open(filepath.Join(dir, contentDir), func(controlstore.Digest) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		old := object(controlstore.KindRevision, "of an earlier run")
		if err := left.Put(old); err != nil {
			t.Fatal(err)
		}
		rel := r.relay(relayEU, dir, nil, homeA)
		r.loads(rel)
		if rel.HasContent(old.Digest()) || !rel.HasContent(one.Digest) || !rel.HasContent(one.Pinned[0]) {
			t.Errorf("the relay has the object of an earlier run %t, and those of its state %t and %t", rel.HasContent(old.Digest()), rel.HasContent(one.Digest), rel.HasContent(one.Pinned[0]))
		}
		two := r.revision("prod", "two")
		pass(time.Second)
		if got, err := rel.Content(t.Context(), two.Digest); err != nil || string(got.Data) != "form of two" {
			t.Errorf("Content = %q, %v", got.Data, err)
		}
		// An object that is damaged on disk is fetched again.
		if err := os.WriteFile(rel.content.Path(two.Digest), []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := rel.Content(t.Context(), two.Digest); err != nil || string(got.Data) != "form of two" {
			t.Errorf("Content of a damaged object = %q, %v", got.Data, err)
		}
		plan := object(controlstore.KindPlan, "plan")
		op, err := fleet.Put(fleet.BucketDeliveries, "eu", fleet.Delivery{Cluster: "eu"}, controlstore.Cond{}, plan.Digest())
		if err != nil {
			t.Fatal(err)
		}
		r.store([]controlstore.Object{plan}, op)
		pass(time.Second)
		if !rel.HasContent(plan.Digest()) {
			t.Error("the relay lacks the plan of a delivery")
		}
		r.put(fleet.BucketDeliveries, "eu", fleet.Delivery{Cluster: "eu"})
		pass(time.Second)
		if rel.HasContent(plan.Digest()) {
			t.Error("the relay still has a plan that no record names")
		}
		if got, err := rel.Content(t.Context(), two.Source); !isNotFound(err) {
			t.Errorf("the relay gets a source tree: %q, %v", got.Data, err)
		}
	})
}

// TestContentWithoutAFeed: while no replica feeds the relay, any that answers
// gives it an object that its state names.
func TestContentWithoutAFeed(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		a := r.open(homeA)
		one := r.revision("prod", "one")
		rel := r.relay(relayEU, "", nil, homeA, homeB)
		r.loads(rel)
		rel.content.Remove(one.Digest)
		a.net.Close()
		b := r.open(homeB)
		b.lose()
		pass(5 * time.Second)
		if got := rel.Feed().Peer; got != "" {
			t.Fatalf("the relay is fed by %q", got)
		}
		if got, err := rel.Content(t.Context(), one.Digest); err != nil || string(got.Data) != "form of one" {
			t.Errorf("Content = %q, %v", got.Data, err)
		}
		// The loop has it again too, with the next report.
		rel.content.Remove(one.Digest)
		pass(2 * controlstore.ReportInterval)
		if !rel.HasContent(one.Digest) {
			t.Error("the relay did not fetch again what it lacks")
		}
	})
}

// TestMayServe holds the relay to the rule for a replica: the newest assignment
// whose content is here to everybody while the relay is fresh, and then to Nodes
// without an active digest alone.
func TestMayServe(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		first := r.assign("eu", r.revision("prod", "one"), 1)
		rel := r.relay(relayEU, "", nil)
		if rel.MayServe(first, false) {
			t.Error("without a state the relay serves an assignment")
		}
		rel.set(feed.Settings{Peers: []string{homeA}})
		r.loads(rel)
		other := r.assign("us", r.revision("qa", "two"), 1)
		second := r.assign("eu", r.revision("prod", "three"), 2)
		pass(time.Second)
		check := func(when string, want map[string]bool) {
			t.Helper()
			got := map[string]bool{
				"old": rel.MayServe(first, true), "new": rel.MayServe(second, true), "new without active": rel.MayServe(second, false),
				"old without active": rel.MayServe(first, false), "another Cluster's": rel.MayServe(other, false),
			}
			for what, ok := range want {
				if got[what] != ok {
					t.Errorf("%s the relay serves the %s assignment: %t, want %t", when, what, got[what], ok)
				}
			}
		}
		check("fresh", map[string]bool{"old": true, "new": true, "new without active": true, "another Cluster's": false})
		h.lose()
		pass(2 * time.Second)
		check("stale", map[string]bool{"old": false, "new": false, "new without active": true, "old without active": false, "another Cluster's": false})

		// Content that is not here yet.
		r.open(homeB)
		rel.set(feed.Settings{Peers: []string{homeB}})
		pass(5 * time.Second)
		rel.content.Remove(second.Digest)
		if rel.MayServe(second, true) {
			t.Error("the relay serves an assignment whose content it lacks")
		}
		synctest.Wait()
		if !rel.MayServe(second, true) {
			t.Error("the relay did not fetch the content that an assignment waits for")
		}
	})
}

// TestRequestsOfARelay: without a replica that feeds the relay its requests fail
// with RZ-CP-004, and it has no more than 64 under way.
func TestRequestsOfARelay(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		release := make(chan struct{})
		h.answer(func(_ controlstore.ServerID, req controlstore.StatusRequest) controlstore.StatusResponse {
			if req.Kind == "slow" {
				<-release
			}
			return controlstore.StatusResponse{Accepted: true}
		})
		rel := r.relay(relayEU, "", nil)
		if _, err := rel.SendStatus(t.Context(), "nodeReport", nil); controlstore.CodeOf(err) != controlstore.CodeNoLeader || !strings.Contains(err.Error(), "no replica feeds this relay") {
			t.Errorf("without a feed: %v, want RZ-CP-004", err)
		}
		if _, err := rel.SendStatus(t.Context(), controlstore.StatusReplica, nil); !errors.Is(err, controlstore.ErrInvalid) {
			t.Errorf("a report as a request of another kind: %v, want ErrInvalid", err)
		}
		rel.set(feed.Settings{Peers: []string{homeA}})
		r.loads(rel)
		var asking sync.WaitGroup
		for range maxRequests {
			asking.Go(func() { _, _ = rel.SendStatus(t.Context(), "slow", nil) })
		}
		synctest.Wait()
		// The one beyond them waits for its turn, and no longer than for a
		// replica that is silent.
		began := time.Now()
		_, err := rel.SendStatus(t.Context(), "quick", nil)
		if waited := time.Since(began); controlstore.CodeOf(err) != controlstore.CodeNoLeader || waited != controlstore.SilenceLimit {
			t.Errorf("beyond %d requests the next one failed after %s with %v", maxRequests, waited, err)
		}
		close(release)
		asking.Wait()
		synctest.Wait()
		if _, err := rel.SendStatus(t.Context(), "quick", nil); err != nil {
			t.Errorf("once they were answered: %v", err)
		}
	})
}

// TestReportsOfARelay: the leader hears of the relay's release and progress at
// once when a replica feeds it, and every 5 seconds.
func TestReportsOfARelay(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		clk := clocktest.New(time.Now())
		rel := r.relay(relayEU, "", func(c *StoreConfig) {
			c.Clock = clk
			c.ConfigDigest = func() string { return "sha256:config" }
		}, homeA)
		r.loads(rel)
		at := func() uint64 { return rel.mirror.Position().Index }
		want := controlstore.ReplicaStatus{ServerID: relayEU, BinaryVersion: rel.cfg.BinaryVersion, AppliedIndex: at(), ConfigDigest: "sha256:config"}
		if got := h.reports(); len(got) != 1 || got[0] != want {
			t.Fatalf("with its first state the relay reports %+v, want %+v", got, want)
		}
		r.revision("prod", "one")
		pass(time.Minute)
		if got := h.reports(); len(got) != 1 {
			t.Errorf("before its interval the relay reports %d times", len(got))
		}
		clk.Advance(controlstore.ReportInterval)
		synctest.Wait()
		if got := h.reports(); len(got) != 2 || got[1].AppliedIndex != at() || got[1].AppliedIndex <= want.AppliedIndex {
			t.Errorf("after the interval the relay reports %+v, and is at %d", got, at())
		}
		// Another replica feeds it.
		b := r.open(homeB)
		rel.set(feed.Settings{Peers: []string{homeB}})
		pass(5 * time.Second)
		if got := b.reports(); len(got) != 1 {
			t.Errorf("the relay reports %d times through the replica that feeds it since, want at once", len(got))
		}
	})
}

// TestRelayHalts: a relay that its deployment removed, whose release the leader
// refuses, or whose binary is older than the state, serves nothing more.
func TestRelayHalts(t *testing.T) {
	for name, tc := range map[string]struct {
		do     func(r *region, h *home)
		change func(*StoreConfig)
		want   string
	}{
		"removed": {
			do: func(r *region, _ *home) {
				r.commit(controlstore.Delete{Bucket: controlstore.BucketRelays, Key: string(relayEU)})
			},
			want: controlstore.HaltRemoved,
		},
		"refused by the leader": {
			do: func(_ *region, h *home) {
				h.answer(func(controlstore.ServerID, controlstore.StatusRequest) controlstore.StatusResponse {
					return controlstore.StatusResponse{Code: controlstore.CodeFinalize, Detail: "newer than the version allows"}
				})
				pass(controlstore.ReportInterval)
			},
			want: controlstore.HaltReport,
		},
		"older than the deployment": {
			change: func(c *StoreConfig) { c.BinaryVersion = "0.7.0" },
			want:   controlstore.HaltVersion,
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				r := newRegion(t)
				h := r.open(homeA)
				rel := r.relay(relayEU, "", tc.change, homeA)
				if tc.do != nil {
					r.loads(rel)
					tc.do(r, h)
				}
				pass(time.Second)
				if got := rel.halted(); !slices.Equal(got, []string{tc.want}) {
					t.Fatalf("the relay halted for %v, want once for %s", got, tc.want)
				}
				if err := rel.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrHalted) {
					t.Errorf("View = %v, want ErrHalted", err)
				}
				if _, err := rel.Content(t.Context(), controlstore.Digest{}); !errors.Is(err, controlstore.ErrHalted) {
					t.Errorf("Content = %v, want ErrHalted", err)
				}
				if _, err := rel.SendStatus(t.Context(), "nodeReport", nil); !errors.Is(err, controlstore.ErrHalted) {
					t.Errorf("SendStatus = %v, want ErrHalted", err)
				}
				if rel.Halted() == nil || rel.MayServe(controlstore.Assignment{}, false) {
					t.Errorf("Halted = %v", rel.Halted())
				}
			})
		})
	}
}

// TestLostHistory: a relay that serves ends its service when the deployment lost
// the history that it serves from, as what its services remember goes by entries
// that are gone. The relay that starts after it, like one that served nothing yet,
// takes the state that is left and goes on.
func TestLostHistory(t *testing.T) {
	for name, serves := range map[string]bool{"a relay that serves": true, "a relay that only knows its deployment": false} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				r, left := newRegion(t), newRegion(t)
				left.pki = r.pki
				r.put(fleet.BucketNodeCounts, "eu/lost", map[string]int{"count": 1})
				left.put(fleet.BucketNodeCounts, "eu/left", map[string]int{"count": 1})
				r.open(homeA)
				h := left.open(homeB)
				r.lead(homeB, h)
				rel := r.relay(relayEU, "", nil, homeA)
				r.loads(rel)
				if serves {
					rel.set(feed.Settings{Peers: []string{homeB}})
					pass(5 * time.Second)
					if got := rel.halted(); !slices.Equal(got, []string{controlstore.HaltHistory}) {
						t.Errorf("the relay halted for %v, want once for %s", got, controlstore.HaltHistory)
					}
					if err := rel.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrHalted) {
						t.Errorf("View = %v, want ErrHalted", err)
					}
				}
				if err := rel.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
				again := r.relay(relayEU, rel.dir, nil, homeB)
				r.loads(again)
				pass(time.Minute)
				if got := again.halted(); len(got) != 0 {
					t.Errorf("the relay that starts again halted for %v", got)
				}
				if again.record(fleet.BucketNodeCounts, "eu/left") == "" || again.record(fleet.BucketNodeCounts, "eu/lost") != "" {
					t.Error("the relay that starts again does not serve the state that is left")
				}
				// What the deployment does from there on is no lost history.
				left.put(fleet.BucketNodeCounts, "eu/next", map[string]int{"count": 1})
				pass(time.Second)
				if again.record(fleet.BucketNodeCounts, "eu/next") == "" || len(again.halted()) != 0 {
					t.Errorf("the relay does not follow the state that is left, or halted for %v", again.halted())
				}
			})
		})
	}
}

// TestRelayLeadsNothing: what only a leader does fails with RZ-CP-004, and what
// a stop or a reload asks of every Control Store does nothing.
func TestRelayLeadsNothing(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.open(homeA)
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		ctx := t.Context()
		for name, call := range map[string]func() error{
			"Propose":            func() error { _, err := rel.Propose(ctx, controlstore.Proposal{}); return err },
			"PutContent":         func() error { return rel.PutContent(ctx) },
			"DialLeader":         func() error { _, err := rel.DialLeader(ctx); return err },
			"TransferLeadership": func() error { return rel.TransferLeadership(ctx, "cp-1") },
			"RemoveVoter":        func() error { return rel.RemoveVoter(ctx, "cp-1", nil) },
			"RemoveRelay":        func() error { return rel.RemoveRelay(ctx, relayUS, nil) },
			"FinalizeStatus":     func() error { _, err := rel.FinalizeStatus(); return err },
			"Finalize":           func() error { return rel.Finalize(ctx, nil) },
			"SealAudit":          func() error { return rel.SealAudit(ctx, controlstore.Object{}, 1, 1) },
			"PruneAudit":         func() error { _, err := rel.PruneAudit(ctx); return err },
			"PruneRevisions":     func() error { _, err := rel.PruneRevisions(ctx, nil); return err },
			"Backup":             func() error { _, err := rel.Backup(ctx, io.Discard); return err },
			"OpenBackup":         func() error { _, err := rel.OpenBackup(); return err },
		} {
			if err := call(); !errors.Is(err, controlstore.ErrNoLeader) {
				t.Errorf("%s = %v, want RZ-CP-004", name, err)
			}
		}
		for name, err := range map[string]error{
			"StepDown": rel.StepDown(ctx), "SetTimedSoak": rel.SetTimedSoak(time.Hour), "SetAuditRetention": rel.SetAuditRetention(time.Hour),
		} {
			if err != nil {
				t.Errorf("%s = %v", name, err)
			}
		}
		waiting, cancel := context.WithTimeout(ctx, time.Hour)
		defer cancel()
		if _, err := rel.AwaitLeadership(waiting); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("AwaitLeadership = %v, want the end of its context", err)
		}
		if id, address := rel.Leader(); id != "" || address != "" || rel.LeaderInfo() != 0 || rel.WriteQuorum(3) != 0 || rel.LiveReports() != nil {
			t.Errorf("the relay knows the leader %q at %q, or is one", id, address)
		}
		if err := rel.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
		if err := rel.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrClosed) {
			t.Errorf("View after Shutdown = %v, want ErrClosed", err)
		}
	})
}

// TestRelayStopsMidState: a relay that stops while a whole state arrives has
// nothing of it, and takes it anew on the same directory.
func TestRelayStopsMidState(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		r.open(homeA)
		one := r.revision("prod", "one")
		for i := range 40 {
			r.put(fleet.BucketNodeCounts, "eu/"+string(rune('a'+i%26))+string(rune('a'+i/26)), map[string]string{"cluster": strings.Repeat("x", 10<<10)})
		}
		dir := t.TempDir()
		held := &held{region: r, after: 200 << 10}
		rel := r.relay(relayEU, dir, func(c *StoreConfig) { c.Dial = held.dial }, homeA)
		pass(time.Second)
		if held.passed() < 100<<10 {
			t.Fatalf("only %d bytes of the state arrived", held.passed())
		}
		if err := rel.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrLoading) {
			t.Errorf("with a part of the state the relay reads: %v", err)
		}
		if err := rel.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := files(t, dir); len(got) != 0 {
			t.Errorf("the stopped relay left %d bytes on disk", len(got))
		}
		again := r.relay(relayEU, dir, nil, homeA)
		r.loads(again)
		if got := again.record(fleet.BucketNodeCounts, "eu/aa"); got == "" || !again.HasContent(one.Digest) {
			t.Errorf("the relay that started again has %d bytes of a record, and the content %t", len(got), again.HasContent(one.Digest))
		}
	})
}

// TestReadingAnotherReportKind keeps the payload of an answer as it is.
func TestReadingAnotherReportKind(t *testing.T) {
	bubble(t, func(t *testing.T) {
		r := newRegion(t)
		h := r.open(homeA)
		h.answer(func(_ controlstore.ServerID, req controlstore.StatusRequest) controlstore.StatusResponse {
			return controlstore.StatusResponse{Accepted: true, Payload: req.Payload}
		})
		rel := r.relay(relayEU, "", nil, homeA)
		r.loads(rel)
		want := `{"a":"` + strings.Repeat("x", 56<<10) + `"}`
		if got, err := rel.SendStatus(t.Context(), "nodeReport", json.RawMessage(want)); err != nil || string(got) != want {
			t.Errorf("a report of 56 KiB comes back with %d bytes, %v", len(got), err)
		}
	})
}
