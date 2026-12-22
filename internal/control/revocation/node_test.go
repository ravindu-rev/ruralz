// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// TestEveryTypeReachesANode adds an entry of each type and asks a Node that
// was there, one that came later and one that restarted.
func TestEveryTypeReachesANode(t *testing.T) {
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	n.pull()
	items := []revocation.Item{
		jwt("t-1", time.Hour),
		{Type: revocation.TypeSubject, Issuer: issuer, Subject: "u-1", CutOff: t0()},
		kid("leaked"),
		apiKey("stolen"),
		user("alice"),
		c.certificate("a1", t0().Add(time.Hour)),
	}
	for _, i := range items {
		if n.refuses(i) {
			t.Errorf("%s is refused before its entry", nameOf(i))
		}
		c.revoke(prod, i)
		n.pull()
		if !n.refuses(i) {
			t.Errorf("%s is accepted after its entry", nameOf(i))
		}
	}
	late := c.newNode(prod)
	late.pull()
	n.start()
	for name, n := range map[string]*node{"a later Node": late, "a restarted Node": n} {
		for _, i := range items {
			if !n.refuses(i) {
				t.Errorf("%s accepts %s", name, nameOf(i))
			}
		}
		if n.Sequence() != c.headSequence(prod) || n.degraded() {
			t.Errorf("%s is at sequence %d, degraded %v", name, rel(n.Sequence()), n.degraded())
		}
	}
	// Another Cluster's Node hears nothing of it.
	c.addCluster("prod-us", env)
	c.work()
	other := c.newNode("prod-us")
	other.pull()
	for _, i := range items {
		if other.refuses(i) {
			t.Errorf("a Node of another Cluster refuses %s", nameOf(i))
		}
	}
}

// TestTamperedUpdates changes what Ruralz Control sends on its way to a
// Node, which refuses it and takes the honest update afterwards.
func TestTamperedUpdates(t *testing.T) {
	type update struct {
		entries []signed.Envelope
		mark    signed.Envelope
	}
	stranger := newKey(t)
	sign := func(t *testing.T, k onlineKey, v interface{ Validate() error }) signed.Envelope {
		t.Helper()
		env, err := signed.Sign(context.Background(), signed.KeySigner{Key: k.key}, v)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}
	open := func(t *testing.T, c *control, env signed.Envelope) signed.RevocationEntry {
		t.Helper()
		var e signed.RevocationEntry
		if err := signed.Open(env, public(c.active), &e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	tests := []struct {
		name   string
		tamper func(t *testing.T, c *control, u *update)
		want   error
		// alice and mallory report whether the entry at sequence 1 and the
		// one at sequence 2 are enforced: an entry that verifies is, even
		// when the Node cannot acknowledge the update.
		alice, mallory bool
	}{
		{"an entry that names another user", func(_ *testing.T, _ *control, u *update) {
			u.entries[1].Payload = bytes.Replace(u.entries[1].Payload, []byte("mallory"), []byte("nobody0"), 1)
		}, revocation.ErrEntry, true, false},
		{"an entry signed by a stranger", func(t *testing.T, c *control, u *update) {
			u.entries[1] = sign(t, stranger, open(t, c, u.entries[1]))
		}, revocation.ErrEntry, true, false},
		{"an entry signed by a stranger in the name of the online key", func(t *testing.T, c *control, u *update) {
			u.entries[1] = sign(t, stranger, open(t, c, u.entries[1]))
			u.entries[1].KeyID = c.active.id
		}, revocation.ErrEntry, true, false},
		{"an entry of another Cluster", func(t *testing.T, c *control, u *update) {
			e := open(t, c, u.entries[1])
			e.Cluster = "prod-us"
			u.entries[1] = sign(t, c.active, e)
		}, revocation.ErrEntry, true, false},
		{"an entry of an earlier store epoch", func(t *testing.T, c *control, u *update) {
			e := open(t, c, u.entries[1])
			e.StoreEpoch = signed.Time{Time: t0().Add(-48 * time.Hour)}
			u.entries[1] = sign(t, c.active, e)
		}, revocation.ErrEntry, true, false},
		{"an entry left out", func(_ *testing.T, _ *control, u *update) { u.entries = u.entries[:1] }, nil, true, false},
		{"every entry left out", func(_ *testing.T, _ *control, u *update) { u.entries = nil }, revocation.ErrGap, false, false},
		{"the first entry left out", func(_ *testing.T, _ *control, u *update) { u.entries = u.entries[1:] }, revocation.ErrGap, false, true},
		{"entries out of order", func(_ *testing.T, _ *control, u *update) { slices.Reverse(u.entries) }, revocation.ErrGap, false, true},
		{"a mark signed by a stranger", func(t *testing.T, c *control, u *update) {
			m, err := readMark(u.mark)
			if err != nil {
				t.Fatal(err)
			}
			u.mark = sign(t, stranger, m.HighWaterMark)
		}, revocation.ErrMark, false, false},
		{"a mark made younger", func(_ *testing.T, _ *control, u *update) {
			u.mark.Payload = bytes.Replace(u.mark.Payload, []byte("2027-01-04T10"), []byte("2027-01-04T11"), 1)
		}, revocation.ErrMark, false, false},
		{"a mark of another Cluster", func(t *testing.T, c *control, u *update) {
			_, u.mark, _ = c.Since("prod-us", 0)
		}, revocation.ErrMark, false, false},
		{"an entry in the mark's place", func(_ *testing.T, _ *control, u *update) { u.mark = u.entries[0] }, revocation.ErrMark, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newControl(t)
			c.addCluster("prod-us", env)
			c.work()
			n := c.newNode(prod)
			n.pull()
			c.revoke(prod, user("alice"))
			c.revoke(prod, user("mallory"))
			entries, env, _ := c.Since(prod, n.Sequence())
			u := update{entries: slices.Clone(entries), mark: env}
			for i := range u.entries {
				u.entries[i].Payload = bytes.Clone(u.entries[i].Payload)
			}
			u.mark.Payload = bytes.Clone(u.mark.Payload)
			tt.tamper(t, c, &u)
			if err := n.Apply(u.entries, u.mark, n.keys); !errors.Is(err, tt.want) || (err == nil) != (tt.want == nil) {
				t.Errorf("Apply = %v, want %v", err, tt.want)
			}
			if tt.want == nil {
				// Held back entries show once the mark is 30 s ahead of them.
				c.clk.Advance(31 * time.Second)
				if err := c.signMarks(t.Context()); err != nil {
					t.Fatal(err)
				}
				_, env, _ := c.Since(prod, 0)
				if err := n.Apply(nil, env, n.keys); !errors.Is(err, revocation.ErrGap) || !n.degraded() {
					t.Errorf("Apply of the next mark = %v, degraded %v", err, n.degraded())
				}
			}
			if n.Sequence() >= base()+2 || n.refuses(user("nobody0")) {
				t.Errorf("the Node took the update: sequence %d", rel(n.Sequence()))
			}
			for name, want := range map[string]bool{"alice": tt.alice, "mallory": tt.mallory} {
				if got := n.refuses(user(name)); got != want {
					t.Errorf("the entry of %s is enforced = %v, want %v", name, got, want)
				}
			}
			n.pull()
			if !n.refuses(user("mallory")) || !n.refuses(user("alice")) || n.degraded() {
				t.Errorf("after the honest update: mallory refused %v, alice refused %v, degraded %v", n.refuses(user("mallory")), n.refuses(user("alice")), n.degraded())
			}
		})
	}
}

// TestReplayOfAnOlderUpdate replays an update to a Node that has a newer
// one: it changes nothing, and does not keep the mark young.
func TestReplayOfAnOlderUpdate(t *testing.T) {
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	c.revoke(prod, kid("leaked"))
	oldEntries, oldMark, _ := c.Since(prod, 0)
	n.pull()
	if err := c.Remove(t.Context(), operator(), fmt.Sprintf("%s.%d", prod, base()+1)); err != nil {
		t.Fatal(err)
	}
	c.revoke(prod, user("alice"))
	n.pull()
	held := n.MarkAge()
	for range 4 {
		c.clk.Advance(10 * time.Second)
		if err := n.Apply(oldEntries, oldMark, n.keys); err != nil {
			t.Fatal(err)
		}
	}
	if got := n.MarkAge(); got != held+40*time.Second {
		t.Errorf("the mark is %v old after the replays, want %v", got, held+40*time.Second)
	}
	if !n.refuses(user("alice")) || n.refuses(kid("leaked")) || n.Sequence() != base()+3 {
		t.Errorf("a replay changed the list: alice refused %v, the key refused %v, sequence %d", n.refuses(user("alice")), n.refuses(kid("leaked")), rel(n.Sequence()))
	}
	if !n.degraded() {
		t.Error("a Node fed with replays for 40 s does not report the gap")
	}
	if err := c.signMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	n.pull()
	if n.degraded() || n.MarkAge() != 0 {
		t.Errorf("after the next mark degraded = %v at age %v", n.degraded(), n.MarkAge())
	}
}

// TestNodeResumesAfterALostUpdate loses an update on its way.
func TestNodeResumesAfterALostUpdate(t *testing.T) {
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	n.pull()
	c.revoke(prod, user("alice"))
	lost := c.headSequence(prod)
	c.revoke(prod, user("bob"))
	entries, env, _ := c.Since(prod, lost)
	if err := n.Apply(entries, env, n.keys); !errors.Is(err, revocation.ErrGap) || !n.degraded() {
		t.Errorf("Apply behind a lost update = %v, degraded %v", err, n.degraded())
	}
	if !n.refuses(user("bob")) || n.refuses(user("alice")) || n.Sequence() != base() {
		t.Errorf("bob refused %v, alice refused %v, sequence %d", n.refuses(user("bob")), n.refuses(user("alice")), rel(n.Sequence()))
	}
	n.pull()
	if !n.refuses(user("alice")) || n.degraded() {
		t.Error("the Node did not resume at its sequence")
	}
}

// TestUpdateInParts sends one feed in several messages that carry the same
// mark, as a Control Stream does with more entries than one holds.
func TestUpdateInParts(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 10 {
		c.revoke(prod, user(fmt.Sprint("u", i)))
	}
	n := c.newNode(prod)
	entries, env, _ := c.Since(prod, 0)
	for part := range slices.Chunk(entries, 4) {
		if err := n.Apply(part, env, n.keys); err != nil {
			t.Fatal(err)
		}
	}
	if n.Sequence() != base()+10 || n.degraded() || !n.refuses(user("u0")) || !n.refuses(user("u9")) {
		t.Errorf("after the parts the Node is at sequence %d, degraded %v", rel(n.Sequence()), n.degraded())
	}
}

// TestDetachedNode restarts a Node while no replica is there. It enforces
// what it stored, ends entries by its own clock, and takes only what it
// lacks once a replica is back.
func TestDetachedNode(t *testing.T) {
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	c.revoke(prod, jwt("short", time.Hour))
	c.revoke(prod, jwt("long", 5*time.Hour))
	c.revoke(prod, user("alice"))
	n.pull()
	c.clk.Advance(2 * time.Hour)
	n.start()
	if n.refuses(jwt("short", 0)) || !n.refuses(jwt("long", 0)) || !n.refuses(user("alice")) || n.Sequence() != base()+3 {
		t.Errorf("the detached Node: short refused %v, long refused %v, alice refused %v, sequence %d",
			n.refuses(jwt("short", 0)), n.refuses(jwt("long", 0)), n.refuses(user("alice")), rel(n.Sequence()))
	}
	if got := n.MarkAge(); got < 2*time.Hour-time.Second {
		t.Errorf("the stored mark is %v old, want what passed while detached", got)
	}
	c.revoke(prod, user("bob"))
	entries, _, _ := c.Since(prod, n.Sequence())
	if got := sequencesOf(t, entries, c.active); !slices.Equal(got, []int64{4}) {
		t.Errorf("the Node is sent %v, want only what it lacks", got)
	}
	n.pull()
	if !n.refuses(user("bob")) || n.degraded() {
		t.Error("the Node did not go on where it was")
	}
}

// TestNodeMovesToALaggingReplica connects a Node to a replica whose copy is
// behind the Node's: the Node loses nothing.
func TestNodeMovesToALaggingReplica(t *testing.T) {
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	c.revoke(prod, user("alice"))
	lag := &laggingStore{Store: c.store}
	follower := c.replica(lag)
	if err := follower.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	lag.hold()
	c.revoke(prod, user("bob"))
	n.pull()
	entries, env, ok := follower.Since(prod, n.Sequence())
	if !ok || len(entries) != 0 {
		t.Fatalf("Since a sequence ahead of the replica = %d entries, %v", len(entries), ok)
	}
	if err := n.Apply(entries, env, n.keys); err != nil {
		t.Errorf("Apply of the lagging replica's mark = %v", err)
	}
	if n.Sequence() != base()+2 || !n.refuses(user("bob")) || n.degraded() {
		t.Errorf("the Node is at sequence %d, degraded %v", rel(n.Sequence()), n.degraded())
	}
	lag.release()
	if err := follower.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.revoke(prod, user("carol"))
	if err := follower.sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	n.from = follower
	n.pull()
	if !n.refuses(user("carol")) {
		t.Error("the Node did not go on with the replica")
	}
}

// TestNodeReportsKeysServed takes a revoked key from a Node's report to the
// end of its entry.
func TestNodeReportsKeysServed(t *testing.T) {
	c := newControl(t)
	c.work()
	e := c.revoke(prod, kid("leaked"))
	n := c.newNode(prod)
	n.pull()
	report := func() {
		s := fleet.NodeStatus{NodeID: "node-a", Connected: true, LastSeen: c.clk.Now(), RevocationSeq: n.Sequence()}
		for iss, id := range n.RevokedKeysServed() {
			s.RevokedKeysServed = append(s.RevokedKeysServed, fleet.ServedKey{Issuer: iss, KeyID: id})
		}
		c.live.report(s)
	}
	n.ObserveKeys(issuer, "https://idp.example/jwks", []string{"good", "leaked"})
	report()
	c.pass(keepIdle)
	if c.served.Load() != 1 || len(c.stateOf(prod).KeysServed) != 1 {
		t.Errorf("the gauge is %d, the state %+v", c.served.Load(), c.stateOf(prod).KeysServed)
	}
	n.ObserveKeys(issuer, "https://idp.example/jwks", []string{"good"})
	report()
	c.pass(keepIdle)
	if c.served.Load() != 0 {
		t.Errorf("the gauge is %d once no Node sees the key", c.served.Load())
	}
	c.pass(KeyUnseen)
	if _, err := c.Get(e.ID); code(err) != "not found" {
		t.Errorf("the entry is still there: %v", err)
	}
	n.pull()
	if n.refuses(kid("leaked")) {
		t.Error("the Node still refuses the key")
	}
}

// TestAppendedAtomically: a commit that fails leaves neither an entry nor
// its audit entry.
func TestAppendedAtomically(t *testing.T) {
	c := newControl(t)
	c.work()
	before := c.audits("credential.revoked")
	failing := c.replica(&failingStore{Store: c.store})
	if _, _, err := failing.Create(t.Context(), operator(), prod, itemJSON(t, user("alice")), "x"); !errors.Is(err, controlstore.ErrContentQuorum) {
		t.Errorf("Create = %v, want the store's failure", err)
	}
	if got := c.audits("credential.revoked"); !slices.Equal(got, before) || c.stateOf(prod).Entries != 0 {
		t.Errorf("a failed write left %q and %+v", got, c.stateOf(prod))
	}
}

// failingStore loses every proposal.
type failingStore struct{ Store }

// Propose fails.
func (*failingStore) Propose(context.Context, controlstore.Proposal) (controlstore.Result, error) {
	return controlstore.Result{}, controlstore.ErrContentQuorum
}

// TestStoredFormIsTheSignedOne checks that Nodes and the Control Store hold
// the same bytes, so a backup restores what Nodes verified.
func TestStoredFormIsTheSignedOne(t *testing.T) {
	c := newControl(t)
	c.work()
	c.revoke(prod, user("alice"))
	entries, _, _ := c.Since(prod, base())
	var stored entryRecord
	if err := c.store.View(func(v controlstore.View) {
		r, ok := v.Record(bucketEntries, entryKey(prod, 1, base()+1))
		if !ok {
			t.Fatal("no record")
		}
		if err := json.Unmarshal(r.Value, &stored); err != nil {
			t.Fatal(err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || !bytes.Equal(stored.Entry.Payload, entries[0].Payload) || !bytes.Equal(stored.Entry.Signature, entries[0].Signature) {
		t.Errorf("stored %+v, sent %+v", stored.Entry, entries)
	}
}
