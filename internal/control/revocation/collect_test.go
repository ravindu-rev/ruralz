// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
)

func TestExpiredEntriesAreCollected(t *testing.T) {
	c := newControl(t)
	c.work()
	c.revoke(prod, jwt("a", time.Hour))
	c.revoke(prod, jwt("b", time.Hour))
	c.revoke(prod, user("alice"))
	c.revoke(prod, jwt("c", 3*time.Hour))
	c.revoke(prod, c.certificate("c1", t0().Add(time.Hour)))
	c.revoke(prod, revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: t0().Add(-22 * time.Hour)})
	n := c.newNode(prod)
	n.pull()
	before := len(c.audits("credential.revoked"))
	// An entry ends with the skew auth.jwt allows, and leaves a minute
	// later.
	c.pass(time.Hour + 2*time.Minute - time.Second)
	if got, want := c.shape(), "-1-0 collected, 1 jwt, 2 jwt, 3 basic, 4 jwt, 5 certificate, 6 subject"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	c.pass(time.Minute)
	if got, want := c.shape(), "-1-2 collected, 3 basic, 4 jwt, 5 collected, 6 subject"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	c.pass(2 * time.Hour)
	if got, want := c.shape(), "-1-2 collected, 3 basic, 4-6 collected"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	want := []string{
		"system control-1: revocation entries of Cluster prod-eu collected, expired or outdated by a cut-off: 1 certificate, 2 jwt",
		"system control-1: revocation entries of Cluster prod-eu collected, expired or outdated by a cut-off: 1 jwt, 1 subject",
	}
	if got := c.audits("credential.revoked")[before:]; !slices.Equal(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
	// Nothing that ended by itself takes a sequence.
	if n.Sequence() != c.headSequence(prod) {
		t.Errorf("the collection moved the feed to %d", rel(c.headSequence(prod)))
	}
	late := c.newNode(prod)
	late.pull()
	if late.Len() != 1 {
		t.Errorf("a later Node holds %d entries, want alice's alone", late.Len())
	}
	for name, n := range map[string]*node{"a Node that held the entries": n, "a later Node": late} {
		if !n.refuses(user("alice")) || n.refuses(jwt("a", 0)) || n.refuses(c.certificate("c1", t0())) {
			t.Errorf("%s refuses something else than alice", name)
		}
	}
}

func TestLargeCollectionTakesSeveralProposals(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 100 {
		c.revoke(prod, jwt(fmt.Sprint("t", i), time.Hour))
	}
	c.revoke(prod, user("alice"))
	c.maxOps = 5000
	before := c.store.Proposals
	c.pass(2 * time.Hour)
	if got, want := c.shape(), "-1-100 collected, 101 basic"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if n := c.store.Proposals - before; n < 3 {
		t.Errorf("%d proposals collected 100 entries", n)
	}
	c.compare("collected in steps")
}

func TestOutdatedTokensAreCollectedLater(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 40 {
		c.revoke(prod, revocation.Item{Type: revocation.TypeJWT, Issuer: issuer, JTI: fmt.Sprint("t", i), Subject: "u-1", Exp: t0().Add(10 * time.Hour)})
		c.revoke(prod, jwt(fmt.Sprint("other", i), 10*time.Hour))
	}
	c.clk.Advance(2 * time.Minute)
	c.maxOps = 8000 // the cut-off's own proposal has no room for all
	c.revoke(prod, revocation.Item{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: c.clk.Now()})
	if got := c.stateOf().ByType[revocation.TypeJWT]; got <= 40 || got >= 80 {
		t.Errorf("%d jwt entries are left after the cut-off, want some of the 40 it outdates", got)
	}
	c.maxOps = maxOps
	c.pass(time.Minute)
	if got := c.stateOf().ByType[revocation.TypeJWT]; got != 40 {
		t.Errorf("%d jwt entries are left, want the 40 of other subjects", got)
	}
}

func TestItemsOfALaterVersionStay(t *testing.T) {
	c := newControl(t)
	c.work()
	c.newer(prod)
	c.revoke(prod, jwt("a", time.Hour))
	c.pass(1000 * time.Hour)
	if got, want := c.shape(), "-1-0 collected, 1 passkey, 2 collected"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if st := c.stateOf(); st.Entries != 1 || st.ByType["passkey"] != 1 {
		t.Errorf("state = %+v, want the entry of a later version counted", st)
	}
}

func TestRemovedItemsAreCollected(t *testing.T) {
	c := newControl(t)
	c.work()
	end := func(id string) {
		t.Helper()
		e := c.revoke(prod, kid(id))
		if err := c.Remove(t.Context(), operator(), e.ID); err != nil {
			t.Fatal(err)
		}
	}
	end("a")
	c.pass(23 * time.Hour)
	end("b")
	if got, want := c.shape(), "-1-1 collected, 2 removed, 3 collected, 4 removed"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if h := c.headOf().Horizon; h != base() {
		t.Errorf("horizon = %d, want the base", rel(h))
	}
	audited := len(c.audits("credential.revoked"))
	c.pass(time.Hour)
	if got, want := c.shape(), "-1-3 collected, 4 removed"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if h := c.headOf().Horizon; h != base()+2 {
		t.Errorf("horizon = %d, want the collected removal's sequence 2", rel(h))
	}
	if got := len(c.audits("credential.revoked")); got != audited {
		t.Error("joining housekeeping items was audited")
	}
	// Of many only the newest stay, whatever their age.
	f := &feed{}
	for i := range maxRemoved + 3 {
		f.recs = append(f.recs, rec{seq: uint64(i + 1), through: uint64(i + 1), typ: revocation.TypeRemoved, at: t0().UnixNano()})
	}
	if got, want := f.done(t0().UnixNano()), []span{{0, 2}}; !slices.Equal(got, want) {
		t.Errorf("done = %v, want %v", got, want)
	}
}

func TestKeyIsCollectedOnceUnseen(t *testing.T) {
	const h = time.Hour
	seen := func(at time.Duration, connected bool) func(c *control) {
		return func(c *control) {
			c.live.report(fleet.NodeStatus{NodeID: "node-a", Connected: connected, LastSeen: t0().Add(at), RevocationSeq: holdsAll, RevokedKeysServed: []fleet.ServedKey{{Issuer: issuer, KeyID: "leaked"}}})
		}
	}
	holding := func(c *control, node string, seq uint64) {
		c.live.report(fleet.NodeStatus{NodeID: node, Connected: true, LastSeen: c.clk.Now(), RevocationSeq: seq})
	}
	idle := func(c *control) { holding(c, "node-a", holdsAll) }
	tests := []struct {
		name  string
		setup func(c *control)
		// after is what happens an hour later.
		after func(c *control)
		// want is when the entry goes.
		want time.Duration
	}{
		{"a key nobody ever saw", idle, nil, 30 * h},
		{"a key a Node saw once", seen(0, true), func(c *control) { seen(h, true)(c); c.pass(0); idle(c) }, 31 * h},
		{"a key a Node saw before it left", idle, func(c *control) {
			seen(h, false)(c)
			holding(c, "node-b", holdsAll)
		}, 31 * h},
		{"a replica came back", idle, func(c *control) { c.live.setSteady(t0().Add(h)) }, 31 * h},
		{"no Node was there to see it", func(*control) {}, idle, 31 * h},
		{"another key is served", func(c *control) {
			c.live.report(fleet.NodeStatus{NodeID: "node-a", Connected: true, LastSeen: t0(), RevocationSeq: holdsAll, RevokedKeysServed: []fleet.ServedKey{{Issuer: issuer, KeyID: "good"}, {Issuer: "https://other.example", KeyID: "leaked"}}})
		}, nil, 30 * h},
		{"a Node that did not hold the entry", func(c *control) { idle(c); holding(c, "node-b", base()) }, func(c *control) { holding(c, "node-b", base()+1) }, 31 * h},
		{"a disconnected Node that does not", func(c *control) {
			idle(c)
			c.live.report(fleet.NodeStatus{NodeID: "node-b", LastSeen: t0()})
		}, nil, 30 * h},
		{"a Node whose streams begin again and again", idle, func(c *control) {
			for range 10 {
				holding(c, "node-a", 0)
				c.pass(ackGrace - time.Second)
				idle(c)
				c.pass(time.Second)
			}
		}, 30 * h},
		{"a new leader's term", idle, func(c *control) { c.term(); c.live.setSteady(t0().Add(h)) }, 31 * h},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newControl(t)
			c.work()
			tt.setup(c)
			e := c.revoke(prod, kid("leaked"))
			n := c.newNode(prod)
			n.pull()
			c.work()
			// The hour in which no Node may be there passes unwatched.
			c.clk.Advance(h - keepIdle)
			c.work()
			c.pass(keepIdle)
			if tt.after != nil {
				tt.after(c)
			}
			c.work()
			c.pass(t0().Add(tt.want - passInterval).Sub(c.clk.Now()))
			if _, err := c.Get(e.ID); err != nil {
				t.Fatalf("the entry is gone a minute early: %v", err)
			}
			c.pass(2 * passInterval)
			if _, err := c.Get(e.ID); code(err) != "not found" {
				t.Fatalf("the entry is still there: %v", err)
			}
			if got, want := c.shape(), "-1-0 collected, 1 collected, 2 removed"; got != want {
				t.Errorf("feed = %s, want %s", got, want)
			}
			if got, want := c.audits("credential.revoked")[1:], []string{"system control-1: revocation entry " + e.ID + ` collected: key "leaked" of issuer "https://idp.example"`}; !slices.Equal(got, want) {
				t.Errorf("audit = %q, want %q", got, want)
			}
			n.pull()
			if n.refuses(kid("leaked")) {
				t.Error("the Node still refuses the key")
			}
		})
	}
}

func TestKeyStaysWhileNodesCannotTell(t *testing.T) {
	c := newControl(t)
	c.o.Live = func() fleet.Live { return nil }
	c.work()
	e := c.revoke(prod, kid("leaked"))
	c.pass(100 * time.Hour)
	if _, err := c.Get(e.ID); err != nil {
		t.Errorf("the entry is gone without a Node's word: %v", err)
	}
	if st := c.stateOf(); len(st.KeysServed) != 0 {
		t.Errorf("keys served = %+v", st.KeysServed)
	}
}

func TestServedKeysAlert(t *testing.T) {
	c := newControl(t)
	c.addCluster("prod-us", env)
	c.work()
	e := c.revoke(prod, kid("leaked"))
	c.revoke(prod, kid("rotated"))
	c.revoke("prod-us", kid("leaked"))
	leaked := []fleet.ServedKey{{Issuer: issuer, KeyID: "leaked"}, {Issuer: issuer, KeyID: "not-revoked"}}
	c.live.report(fleet.NodeStatus{NodeID: "node-a", Connected: true, LastSeen: t0(), RevokedKeysServed: leaked})
	c.live.report(fleet.NodeStatus{NodeID: "node-b", Connected: true, LastSeen: t0(), RevokedKeysServed: leaked})
	c.live.report(fleet.NodeStatus{NodeID: "node-c", Connected: false, LastSeen: t0(), RevokedKeysServed: append(leaked, fleet.ServedKey{Issuer: issuer, KeyID: "rotated"})})
	for range 3 {
		c.pass(keepIdle)
	}
	if got := c.served.Load(); got != 1 {
		t.Errorf("the gauge counts %d keys, want 1", got)
	}
	if want := []KeyServed{{EntryID: e.ID, Issuer: issuer, KID: "leaked", Nodes: 2}}; !slices.Equal(c.stateOf().KeysServed, want) {
		t.Errorf("keys served = %+v, want %+v", c.stateOf().KeysServed, want)
	}
	if n := c.log.count("level=WARN", "still serves a revoked key", "cluster="+prod, "leaked", "count=2"); n != 1 {
		t.Errorf("the key was logged %d times, want once", n)
	}
	c.live.report(fleet.NodeStatus{NodeID: "node-d", Cluster: "prod-us", Connected: true, LastSeen: t0(), RevokedKeysServed: leaked})
	c.pass(keepIdle)
	if got := c.served.Load(); got != 2 {
		t.Errorf("the gauge counts %d keys, want one of each Cluster", got)
	}
	for _, id := range []string{"node-a", "node-b"} {
		c.live.report(fleet.NodeStatus{NodeID: id, Connected: true, LastSeen: c.clk.Now()})
	}
	c.pass(keepIdle)
	if got := c.served.Load(); got != 1 {
		t.Errorf("the gauge counts %d keys, want 1", got)
	}
	if n := c.log.count("level=INFO", "no connected Node sees", "cluster="+prod); n != 1 {
		t.Errorf("the end was logged %d times, want once", n)
	}
}

func TestCrowdedFeedIsLogged(t *testing.T) {
	c := newControl(t)
	c.limit, c.reserved = 10, 0
	c.work()
	for i := range 8 {
		c.revoke(prod, jwt(fmt.Sprint("t", i), time.Hour))
	}
	c.pass(keepIdle)
	if n := c.log.count("nears its entry cap"); n != 0 {
		t.Errorf("80%% of the cap was logged %d times", n)
	}
	c.revoke(prod, user("alice"))
	for range 3 {
		c.pass(keepIdle)
	}
	if n := c.log.count("level=WARN", "nears its entry cap", "cluster="+prod, "count=9"); n != 1 {
		t.Errorf("more than 80%% of the cap was logged %d times, want once", n)
	}
	c.pass(2 * time.Hour)
	for i := range 8 {
		c.revoke(prod, jwt(fmt.Sprint("later", i), 9*time.Hour))
	}
	c.pass(keepIdle)
	if n := c.log.count("nears its entry cap"); n != 2 {
		t.Errorf("a feed that filled again was logged %d times in all, want twice", n)
	}
}

// history is an Environment whose Cluster prod completed a Revision holding
// an API key and a user, and then one that does not.
type history struct {
	*control
	with, without controlstore.Digest
	node          fleet.NodeStatus
}

// newHistory returns the history with one Node, which runs the last
// Revision.
func newHistory(t *testing.T) *history {
	t.Helper()
	h := &history{control: newControl(t)}
	h.with = h.revision(env, "r1", []string{"stolen"}, []string{"alice"})
	h.without = h.revision(env, "r2", nil, nil)
	h.rollout(prod, h.with, controlstore.Digest{})
	h.rollout(prod, h.without, h.with)
	h.addNode("node-a", time.Time{}, t0().Add(1000*time.Hour), "a1")
	h.node = fleet.NodeStatus{NodeID: "node-a", Connected: true, ActiveDigest: h.without, LKGDigest: h.without}
	h.live.report(h.node)
	h.work()
	return h
}

// settle reads the Revisions and lets the leader collect, an hour later.
func (h *history) settle() {
	h.t.Helper()
	h.readRevisions()
	h.pass(credentialAge)
	h.pass(2 * passInterval)
}

// tombstoned returns the tombstones' digests with their entry's sequence.
func (h *history) tombstoned() map[controlstore.Digest]int64 {
	h.t.Helper()
	out := map[controlstore.Digest]int64{}
	if err := h.store.View(func(v controlstore.View) {
		all, err := fleet.List[fleet.Tombstone](v, fleet.BucketTombstones, "")
		if err != nil {
			h.t.Fatal(err)
		}
		for _, s := range all {
			if !fleet.Tombstoned(v, s.Environment, s.Digest) || s.Cluster != prod {
				h.t.Errorf("tombstone = %+v", s)
			}
			out[s.Digest] = rel(s.Sequence)
		}
	}); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func TestAPIKeyIsCollected(t *testing.T) {
	h := newHistory(t)
	e := h.revoke(prod, apiKey("stolen"))
	n := h.newNode(prod)
	n.pull()
	// The older Revision stops being a target at once.
	h.readRevisions()
	h.pass(passInterval)
	if got := h.tombstoned(); len(got) != 1 || got[h.with] != 1 {
		t.Fatalf("tombstones = %v, want the older Revision's", got)
	}
	want := []string{fmt.Sprintf("system control-1: Revision %s of Environment prod is no rollback target any longer: it holds the API key of revocation entry %s", h.with, e.ID)}
	if got := h.audits("revision.tombstoned"); !slices.Equal(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
	// The entry stays for an hour.
	h.pass(credentialAge - passInterval - time.Second)
	if _, err := h.Get(e.ID); err != nil {
		t.Fatalf("the entry is gone early: %v", err)
	}
	h.pass(passInterval)
	if _, err := h.Get(e.ID); code(err) != "not found" {
		t.Fatalf("the entry is still there: %v", err)
	}
	if got, want := h.shape(), "-1-0 collected, 1 collected, 2 removed"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if got, want := h.audits("credential.revoked")[1:], []string{"system control-1: revocation entry " + e.ID + " collected: API key " + hashOf("stolen")}; !slices.Equal(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
	n.pull()
	if n.refuses(apiKey("stolen")) {
		t.Error("the Node still holds the entry")
	}
	if got := len(h.audits("revision.tombstoned")); got != 1 {
		t.Errorf("%d tombstones were audited", got)
	}
}

func TestAPIKeyEntryStays(t *testing.T) {
	tests := []struct {
		name string
		// before runs before the entry is added.
		before func(h *history)
		// tombstoned reports whether the older Revision is.
		tombstoned bool
		// release makes the entry's end possible.
		release func(h *history)
	}{
		{
			"the last complete Revision holds the key",
			func(h *history) { h.rollout(prod, h.with, h.without) }, false,
			func(h *history) { h.rollout(prod, h.without, h.with) },
		},
		{
			"no Rollout completed",
			func(h *history) {
				h.commit(controlstore.Delete{Bucket: fleet.BucketRollouts, Key: h.firstRollout()}, controlstore.Delete{Bucket: fleet.BucketRollouts, Key: h.lastRollout()})
			}, false,
			func(h *history) { h.rollout(prod, h.without, controlstore.Digest{}) },
		},
		{
			"a Node runs the older Revision",
			func(h *history) { h.node.ActiveDigest = h.with; h.live.report(h.node) }, true,
			func(h *history) { h.node.ActiveDigest = h.without; h.live.report(h.node) },
		},
		{
			"a Node would fall back to it",
			func(h *history) { h.node.LKGDigest = h.with; h.live.report(h.node) }, true,
			func(h *history) { h.node.LKGDigest = h.without; h.live.report(h.node) },
		},
		{
			"a Node that is away runs it",
			func(h *history) { h.node.ActiveDigest, h.node.Connected = h.with, false; h.live.report(h.node) }, true,
			func(h *history) { h.addNode("node-a", h.clk.Now(), h.clk.Now().Add(1000*time.Hour), "a1") }, // revoked
		},
		{
			"a Node has not reported yet",
			func(h *history) { h.addNode("node-b", time.Time{}, t0().Add(1000*time.Hour), "b1") }, true,
			func(h *history) { h.live.report(fleet.NodeStatus{NodeID: "node-b", Connected: true}) },
		},
		{
			"a Node that never reports, until its certificate ends",
			func(h *history) { h.addNode("node-b", time.Time{}, t0().Add(4*time.Hour), "b1") }, true,
			func(h *history) { h.pass(time.Hour) },
		},
		{
			"a Node runs a Revision nobody knows",
			func(h *history) { h.node.ActiveDigest = controlstore.Digest{9}; h.live.report(h.node) }, true,
			func(h *history) { h.node.ActiveDigest = h.without; h.live.report(h.node) },
		},
		{
			"no replica holds a stream yet",
			func(h *history) { h.o.Live = func() fleet.Live { return nil } }, true,
			func(h *history) { h.o.Live = func() fleet.Live { return h.live } },
		},
		{
			"a revert to it is under way",
			func(h *history) { h.setRollout("r-999999", prod, h.with, fleet.RolloutProgressing, h.without) }, false,
			func(h *history) { h.setRollout("r-999999", prod, h.with, fleet.RolloutRolledBack, h.without) },
		},
		{
			"a Rollout under way would roll back to it",
			func(h *history) { h.setRollout("r-999999", prod, h.without, fleet.RolloutCanary, h.with) }, false,
			func(h *history) { h.setRollout("r-999999", prod, h.without, fleet.RolloutComplete, h.with) },
		},
		{
			"it is still delivered",
			func(h *history) { h.deliver(h.with) }, false,
			func(h *history) { h.deliver(h.without) },
		},
		{
			"another Cluster of the Environment runs it",
			func(h *history) {
				h.addCluster("prod-us", env)
				h.rollout("prod-us", h.with, controlstore.Digest{})
			}, false,
			func(h *history) { h.rollout("prod-us", h.without, h.with) },
		},
		{
			"a newer Revision brings the key back",
			func(h *history) { h.revision(env, "r3", []string{"stolen"}, nil) }, true,
			func(h *history) {
				h.rollout(prod, h.revision(env, "r4", nil, nil), h.without)
			},
		},
		{
			"a promotion would deliver the key",
			func(h *history) { h.promote("p-1", h.with, fleet.PromotionQueued) }, true,
			func(h *history) { h.promote("p-1", h.with, fleet.PromotionReplaced) },
		},
		{
			"a stopped promotion may be tried again",
			func(h *history) { h.promote("p-1", h.with, fleet.PromotionStopped) }, true,
			func(h *history) { h.promote("p-2", h.without, fleet.PromotionComplete) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHistory(t)
			tt.before(h)
			e := h.revoke(prod, apiKey("stolen"))
			for range 3 {
				h.settle()
			}
			if _, err := h.Get(e.ID); err != nil {
				t.Fatalf("the entry is gone: %v", err)
			}
			if _, got := h.tombstoned()[h.with]; got != tt.tombstoned {
				t.Errorf("the older Revision is tombstoned = %v, want %v", got, tt.tombstoned)
			}
			tt.release(h)
			h.settle()
			h.settle()
			if _, err := h.Get(e.ID); code(err) != "not found" {
				t.Errorf("the entry is still there: %v, %s", err, h.log.b.String())
			}
		})
	}
}

// firstRollout returns the key of the Cluster's oldest Rollout.
func (h *history) firstRollout() string { return h.rolloutKeys()[0] }

// lastRollout returns the key of the Cluster's newest Rollout.
func (h *history) lastRollout() string { return h.rolloutKeys()[len(h.rolloutKeys())-1] }

// rolloutKeys returns the keys of the Rollouts, oldest first.
func (h *history) rolloutKeys() []string {
	h.t.Helper()
	var out []string
	if err := h.store.View(func(v controlstore.View) {
		v.Records(fleet.BucketRollouts, fleet.Under(prod), func(r controlstore.Record) bool {
			out = append(out, r.Key)
			return true
		})
	}); err != nil {
		h.t.Fatal(err)
	}
	return out
}

// promote records a promotion.
func (h *history) promote(id string, d controlstore.Digest, state fleet.PromotionState) {
	h.t.Helper()
	h.put(fleet.BucketPromotions, id, fleet.Promotion{ID: id, Kind: fleet.PromotionRevision, Environment: env, Digest: d, State: state, At: h.clk.Now()})
}

// deliver accepts the next assignment of prod and delivers it to every
// Node.
func (h *history) deliver(d controlstore.Digest) {
	h.t.Helper()
	var fence controlstore.Fence
	if err := h.store.View(func(v controlstore.View) { fence = v.AssignmentFence(prod).Next() }); err != nil {
		h.t.Fatal(err)
	}
	h.commit(controlstore.Assign{Assignment: controlstore.Assignment{Cluster: prod, Environment: env, Digest: d, RolloutID: "r", Fence: fence, Signed: []byte("{}")}})
	h.put(fleet.BucketDeliveries, prod, fleet.Delivery{Cluster: prod, Environment: env, Epoch: fence.Epoch, Target: fence.Seq})
}

func TestUserIsCollected(t *testing.T) {
	h := newHistory(t)
	e := h.revoke(prod, user("alice"))
	for range 3 {
		h.settle()
	}
	if _, err := h.Get(e.ID); err != nil {
		t.Fatalf("the entry is gone while a rollback target holds the user: %v", err)
	}
	if got := h.tombstoned(); len(got) != 0 {
		t.Errorf("a user's entry tombstoned %v", got)
	}
	// Ten later Revisions push the older one out of the targets.
	for i := range fleet.TargetsKept {
		h.rollout(prod, h.revision(env, fmt.Sprint("later", i), nil, nil), h.without)
	}
	h.settle()
	if _, err := h.Get(e.ID); code(err) != "not found" {
		t.Errorf("the entry is still there: %v", err)
	}
}

func TestOneTombstoneForSeveralKeys(t *testing.T) {
	h := newHistory(t)
	both := h.revision(env, "both", []string{"stolen", "lost"}, nil)
	h.rollout(prod, both, h.without)
	clean := h.revision(env, "clean", nil, nil)
	h.rollout(prod, clean, both)
	h.live.report(fleet.NodeStatus{NodeID: "node-a", Connected: true, ActiveDigest: clean, LKGDigest: clean})
	h.revoke(prod, apiKey("stolen"))
	h.revoke(prod, apiKey("lost"))
	h.readRevisions()
	h.pass(passInterval)
	if got := h.tombstoned(); len(got) != 2 || got[h.with] != 1 || got[both] != 1 {
		t.Errorf("tombstones = %v, want one for each older Revision, of the first entry", got)
	}
	h.settle()
	if st := h.stateOf(); st.Entries != 0 {
		t.Errorf("state = %+v, want both entries collected", st)
	}
}

func TestUnreadRevisionsHoldEntries(t *testing.T) {
	h := newHistory(t)
	e := h.revoke(prod, apiKey("stolen"))
	for range 3 {
		h.pass(credentialAge) // the Revisions are never read
	}
	if _, err := h.Get(e.ID); err != nil {
		t.Errorf("the entry is gone: %v", err)
	}
	if got := h.tombstoned(); len(got) != 0 {
		t.Errorf("tombstones = %v", got)
	}
}

func TestCollectionFailuresAreLoggedOnce(t *testing.T) {
	h := newHistory(t)
	h.revoke(prod, apiKey("stolen"))
	h.commit(controlstore.Put{Bucket: fleet.BucketRollouts, Key: fleet.Key(prod, "r-zzz"), Value: []byte("{")})
	for range 3 {
		h.settle()
	}
	if n := h.log.count("collect entries", "cluster="+prod, "r-zzz"); n != 1 {
		t.Errorf("the failure was logged %d times, want once: %s", n, strings.TrimSpace(h.log.b.String()))
	}
}
