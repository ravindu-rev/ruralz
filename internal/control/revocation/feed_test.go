// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// sequencesOf returns the sequences of signed entries, counted from base,
// and checks that each verifies under a key.
func sequencesOf(t *testing.T, envs []signed.Envelope, k onlineKey) []int64 {
	t.Helper()
	out := []int64{}
	for _, env := range envs {
		var e signed.RevocationEntry
		if err := signed.Open(env, public(k), &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, rel(e.Sequence))
	}
	return out
}

func TestBeginFeed(t *testing.T) {
	c := newControl(t)
	if _, _, ok := c.Since(prod, 0); ok {
		t.Fatal("Since before the feed began has a mark")
	}
	c.work()
	entries, env, ok := c.Since(prod, 0)
	if !ok || len(entries) != 1 {
		t.Fatalf("Since = %d entries, %v, want the filler and a mark", len(entries), ok)
	}
	m, err := readMark(env)
	if err != nil {
		t.Fatal(err)
	}
	if m.Sequence != base() || m.Cluster != prod || !m.IssueTime.Equal(t0()) || !m.StoreEpoch.Equal(t0().Add(-24*time.Hour)) {
		t.Errorf("mark = %+v", m.HighWaterMark)
	}
	n := c.newNode(prod)
	n.pull()
	if n.Sequence() != base() || n.MarkAge() != 0 || n.Len() != 0 {
		t.Errorf("the Node holds %d entries up to sequence %d with a mark of age %v", n.Len(), n.Sequence(), n.MarkAge())
	}
	if again, _, _ := c.Since(prod, n.Sequence()); len(again) != 0 {
		t.Errorf("Since the last sequence = %d entries, want none", len(again))
	}
	before := c.store.Proposals
	c.pass(time.Minute)
	if c.store.Proposals != before {
		t.Errorf("a feed without entries cost %d proposals", c.store.Proposals-before)
	}
	if got := c.audits("credential.revoked"); len(got) != 0 {
		t.Errorf("the beginning of a feed was audited: %q", got)
	}
	if _, _, ok := c.Since("other", 0); ok {
		t.Error("Since of an unknown Cluster has a mark")
	}
}

func TestSince(t *testing.T) {
	c := newControl(t)
	c.work()
	// 1 to 5 are jwt entries; 2 to 4 expire and are collected into one run.
	for i := 1; i <= 5; i++ {
		d := 10 * time.Hour
		if i >= 2 && i <= 4 {
			d = time.Hour
		}
		c.revoke(prod, jwt(fmt.Sprint("t", i), d))
	}
	c.pass(2 * time.Hour)
	if got, want := c.shape(), "-1-0 collected, 1 jwt, 2-4 collected, 5 jwt"; got != want {
		t.Fatalf("feed = %s, want %s", got, want)
	}
	tests := []struct {
		name string
		seq  uint64
		want []int64
	}{
		{"a Node that holds nothing", 0, []int64{-1, 1, 2, 5}},
		{"a sequence from before the feed", base() - 1000, []int64{-1, 1, 2, 5}},
		{"the filler", base(), []int64{1, 2, 5}},
		{"the first entry", base() + 1, []int64{2, 5}},
		{"inside a run", base() + 3, []int64{2, 5}},
		{"the end of a run", base() + 4, []int64{5}},
		{"the last entry", base() + 5, []int64{}},
		{"a Node ahead of this replica", base() + 9, []int64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entries, _, ok := c.Since(prod, tt.seq)
			if got := sequencesOf(t, entries, c.active); !ok || !slices.Equal(got, tt.want) {
				t.Errorf("Since(%d) = %v, %v, want %v", rel(tt.seq), got, ok, tt.want)
			}
		})
	}
}

// compare fails the test unless a copy kept current by syncs equals one
// read from scratch.
func (c *control) compare(what string) {
	c.t.Helper()
	fresh := c.replica(c.store)
	if err := fresh.sync(context.Background()); err != nil {
		c.t.Fatal(err)
	}
	a, b := (*c.feeds.Load())[prod], (*fresh.feeds.Load())[prod]
	if a.err != nil || b.err != nil {
		c.t.Fatalf("%s: the feed is damaged: %v, %v", what, a.err, b.err)
	}
	if !reflect.DeepEqual(a.recs, b.recs) || !reflect.DeepEqual(a.envs, b.envs) || !reflect.DeepEqual(a.signers, b.signers) ||
		!slices.Equal(a.credentials, b.credentials) || !reflect.DeepEqual(a.head, b.head) || a.index != b.index {
		c.t.Fatalf("%s: the copy differs from the Control Store's:\n%+v\n%+v", what, a, b)
	}
}

func TestCopyFollowsTheStore(t *testing.T) {
	c := newControl(t)
	c.work()
	c.compare("begun")
	c.revoke(prod, jwt("a", time.Hour))
	c.revoke(prod, apiKey("k1"))
	c.compare("appended")
	held := (*c.feeds.Load())[prod]
	e := c.revoke(prod, kid("leaked"))
	c.revoke(prod, user("alice"))
	c.compare("appended behind a copy in use")
	if len(held.recs) != 3 || held.head.Sequence != base()+2 || len(held.since(base())) != 2 {
		t.Errorf("a copy changed after another one took its place: %+v", held.head)
	}
	if err := c.Remove(t.Context(), operator(), e.ID); err != nil {
		t.Fatal(err)
	}
	c.compare("rewritten")
	c.pass(2 * time.Hour)
	c.compare("collected")
	c.activate(newKey(t))
	c.pass(time.Minute)
	c.compare("signed anew")
	c.newer(prod)
	c.compare("an item of a later version")
}

// TestFeedLeavesWithItsHead: a feed whose head is gone is delivered no more, as on
// a relay that serves the Cluster no more, and begins anew with the next one.
func TestFeedLeavesWithItsHead(t *testing.T) {
	c := newControl(t)
	c.addCluster("prod-us", env)
	c.work()
	c.revoke(prod, user("alice"))
	h := c.headOf()
	changed := c.Changed()
	c.commit(controlstore.Delete{Bucket: bucketFeeds, Key: prod})
	if err := c.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Error("nobody heard that the feed is gone")
	}
	if _, _, ok := c.Since(prod, 0); ok {
		t.Error("the feed is still delivered without its head")
	}
	if _, _, ok := c.Since("prod-us", 0); !ok {
		t.Error("another Cluster's feed went with it")
	}
	if _, ok := c.known[prod]; ok {
		t.Error("the mark of the feed is kept")
	}
	c.put(bucketFeeds, prod, h)
	if err := c.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := c.shape(), "-1-0 collected, 1 basic"; got != want {
		t.Errorf("the feed came back as %s, want %s", got, want)
	}
}

func TestCopyReadsOnlyWhatChanged(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 5 {
		c.revoke(prod, jwt(fmt.Sprint("t", i), time.Hour))
	}
	f := (*c.feeds.Load())[prod]
	c.revoke(prod, jwt("last", time.Hour))
	g := (*c.feeds.Load())[prod]
	if len(g.recs) != len(f.recs)+1 || &g.recs[0] != &f.recs[0] || &g.envs[0].Payload[0] != &f.envs[0].Payload[0] {
		t.Error("an entry behind the others made the copy read them again")
	}
	if g.envs[1].KeyID != g.envs[2].KeyID || len(g.signers) != 1 {
		t.Errorf("signers = %v, want one key", g.signers)
	}
}

func TestBeforeTheFirstCopy(t *testing.T) {
	c := newControl(t)
	if _, _, ok := c.Since(prod, 0); ok {
		t.Error("Since has a mark")
	}
	if got := c.Covering(prod, c.revision(env, "r1", nil, nil)); got != math.MaxUint64 {
		t.Errorf("Covering = %d, want one no Node reaches", got)
	}
	if !c.Signs("sha256:any") {
		t.Error("Signs = false, want true while unknown")
	}
	_, getErr := c.Get(prod + ".1")
	_, _, listErr := c.List(Query{Covers: everyCluster, Limit: 1})
	_, statesErr := c.States(Query{Covers: everyCluster})
	for name, err := range map[string]error{
		"Get": getErr, "List": listErr, "States": statesErr, "Remove": c.Remove(t.Context(), operator(), prod+".1"),
	} {
		if code(err) != CodeUnavailable {
			t.Errorf("%s = %v, want %s", name, err, CodeUnavailable)
		}
	}
}

// everyCluster covers every Cluster.
func everyCluster(string) bool { return true }

func TestDamagedFeed(t *testing.T) {
	// good returns the key of the feed's last entry.
	good := func(c *control) string {
		var key string
		if err := c.store.View(func(v controlstore.View) {
			v.Records(bucketEntries, prod+"/", func(r controlstore.Record) bool {
				key = r.Key
				return true
			})
		}); err != nil {
			c.t.Fatal(err)
		}
		return key
	}
	resign := func(c *control, e signed.RevocationEntry) entryRecord {
		env, err := signed.Sign(context.Background(), signed.KeySigner{Key: c.active.key}, e)
		if err != nil {
			c.t.Fatal(err)
		}
		return entryRecord{Entry: env, At: t0()}
	}
	epoch := signed.Time{Time: t0().Add(-24 * time.Hour)}
	item := json.RawMessage(`{"type":"basic","username":"eve"}`)
	tests := []struct {
		name   string
		damage func(c *control)
	}{
		{"an entry that is no JSON", func(c *control) {
			key := good(c)
			c.commit(controlstore.Put{Bucket: bucketEntries, Key: key, Value: []byte("{")})
		}},
		{"an entry of another Cluster", func(c *control) {
			key := good(c)
			c.put(bucketEntries, key, resign(c, signed.RevocationEntry{Cluster: "other", StoreEpoch: epoch, Sequence: base() + 2, Item: item}))
		}},
		{"an entry of another sequence", func(c *control) {
			key := good(c)
			c.put(bucketEntries, key, resign(c, signed.RevocationEntry{Cluster: prod, StoreEpoch: epoch, Sequence: base() + 7, Item: item}))
		}},
		{"an entry of another store epoch", func(c *control) {
			key := good(c)
			c.put(bucketEntries, key, resign(c, signed.RevocationEntry{Cluster: prod, StoreEpoch: signed.Time{Time: t0()}, Sequence: base() + 2, Item: item}))
		}},
		{"a run that ends before it begins", func(c *control) {
			key := good(c)
			c.put(bucketEntries, key, resign(c, signed.RevocationEntry{Cluster: prod, StoreEpoch: epoch, Sequence: base() + 2, Item: json.RawMessage(`{"type":"collected","through":1}`)}))
		}},
		{"a missing entry", func(c *control) {
			c.commit(controlstore.Delete{Bucket: bucketEntries, Key: entryKey(prod, 1, base()+1)})
		}},
		{"a missing last entry", func(c *control) {
			key := good(c)
			c.commit(controlstore.Delete{Bucket: bucketEntries, Key: key})
		}},
		{"a head that is no JSON", func(c *control) {
			c.commit(controlstore.Put{Bucket: bucketFeeds, Key: prod, Value: []byte("[")})
		}},
		{"a head of another Cluster", func(c *control) {
			h := c.headOf()
			h.Cluster = "other"
			c.put(bucketFeeds, prod, h)
		}},
		{"a head without its mark", func(c *control) {
			h := c.headOf()
			h.Mark = signed.Envelope{}
			c.put(bucketFeeds, prod, h)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newControl(t)
			c.addCluster("prod-us", env)
			c.work()
			c.revoke(prod, user("mallory"))
			c.revoke(prod, user("trudy"))
			tt.damage(c)
			// The copy reads whole what a rewrite touched, as after a restart.
			if h := (*c.feeds.Load())[prod].head; json.Valid(headBytes(c)) && c.headOf().Cluster == prod && len(c.headOf().Mark.Payload) > 0 {
				h.Rewrites++
				c.put(bucketFeeds, prod, h)
			}
			c.work()
			if _, _, ok := c.Since(prod, 0); ok {
				t.Error("Since still answers")
			}
			if got := c.Covering(prod, controlstore.Digest{1}); got != math.MaxUint64 {
				t.Errorf("Covering = %d, want one no Node reaches", got)
			}
			if !c.Signs("sha256:any") {
				t.Error("Signs = false, want true while unknown")
			}
			_, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, user("eve")), "leaked")
			if code(err) != CodeUnavailable {
				t.Errorf("Create = %v, want %s", err, CodeUnavailable)
			}
			if _, _, err := c.List(Query{Covers: everyCluster, Limit: 10}); code(err) != CodeUnavailable {
				t.Errorf("List = %v, want %s", err, CodeUnavailable)
			}
			if n := c.log.count("level=ERROR", prod); n != 1 {
				t.Errorf("the damage was logged %d times, want once", n)
			}
			// Another Cluster is not affected.
			c.revoke("prod-us", user("mallory"))
			if _, _, ok := c.Since("prod-us", 0); !ok {
				t.Error("another Cluster's feed is gone")
			}
		})
	}
}

// headBytes returns the head record of prod as it is stored.
func headBytes(c *control) []byte {
	c.t.Helper()
	var b []byte
	if err := c.store.View(func(v controlstore.View) {
		if r, ok := v.Record(bucketFeeds, prod); ok {
			b = r.Value
		}
	}); err != nil {
		c.t.Fatal(err)
	}
	return b
}

func TestChanged(t *testing.T) {
	c := newControl(t)
	c.work()
	for _, tt := range []struct {
		name string
		do   func()
	}{
		{"an entry", func() { c.revoke(prod, user("alice")) }},
		{"a mark", func() {
			c.clk.Advance(MarkInterval)
			if err := c.signMarks(t.Context()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		changed := c.Changed()
		select {
		case <-changed:
			t.Fatalf("Changed is closed before %s", tt.name)
		default:
		}
		tt.do()
		select {
		case <-changed:
		default:
			t.Errorf("%s did not close Changed", tt.name)
		}
	}
	changed := c.Changed()
	c.put(fleet.BucketNodeCounts, prod, fleet.NodeCount{Cluster: prod, Count: 1})
	if err := c.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
		t.Error("another record's change closed Changed")
	default:
	}
}

func TestSigns(t *testing.T) {
	c := newControl(t)
	c.work()
	old, next := c.active, newKey(t)
	c.revoke(prod, user("alice"))
	if !c.Signs(old.id) || c.Signs(next.id) {
		t.Fatalf("Signs(active) = %v, Signs(next) = %v, want true and false", c.Signs(old.id), c.Signs(next.id))
	}
	c.activate(next)
	c.revoke(prod, user("bob"))
	if !c.Signs(old.id) || !c.Signs(next.id) {
		t.Errorf("Signs = %v, %v while both keys sign entries", c.Signs(old.id), c.Signs(next.id))
	}
	c.work()
	if c.Signs(old.id) || !c.Signs(next.id) {
		t.Errorf("Signs = %v, %v once the feed is signed anew", c.Signs(old.id), c.Signs(next.id))
	}
}

func TestRecordKeys(t *testing.T) {
	if a, b := entryKey("eu", 1, 9), entryKey("eu", 1, 10); a >= b {
		t.Errorf("keys %q and %q are not in order of sequence", a, b)
	}
	if got := sequenceOf(entryKey("eu.west", 3, 41)); got != 41 {
		t.Errorf("sequenceOf = %d, want 41", got)
	}
	if got := sequenceOf("eu/1/x"); got != 0 {
		t.Errorf("sequenceOf a malformed key = %d, want 0", got)
	}
	tests := []struct {
		id      string
		cluster string
		seq     uint64
		ok      bool
	}{
		{"prod-eu.17", "prod-eu", 17, true},
		{"prod.eu.example.17", "prod.eu.example", 17, true},
		{"prod-eu.0", "", 0, false},
		{"prod-eu.017", "", 0, false},
		{"prod-eu.+17", "", 0, false},
		{"prod-eu.", "", 0, false},
		{"prod-eu", "", 0, false},
		{".17", "", 0, false},
		{"", "", 0, false},
		{"prod-eu.18446744073709551616", "", 0, false},
	}
	for _, tt := range tests {
		if cluster, seq, ok := splitID(tt.id); cluster != tt.cluster || seq != tt.seq || ok != tt.ok {
			t.Errorf("splitID(%q) = %q, %d, %v, want %q, %d, %v", tt.id, cluster, seq, ok, tt.cluster, tt.seq, tt.ok)
		}
	}
	if credentialOf(revocation.Item{Type: revocation.TypeCollected, Through: 4}) != (credential{}) {
		t.Error("a housekeeping item has a credential")
	}
	if one, again := credentialOf(kid("a")), credentialOf(kid("a")); one != again || one == credentialOf(kid("b")) {
		t.Error("credentialOf does not tell credentials apart")
	}
}
