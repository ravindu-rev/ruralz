// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/nodedir"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// wallClock is the Node's own clock, which may be off.
type wallClock struct {
	*clocktest.Fake
	off atomic.Int64
}

// Now returns the time the Node reads.
func (w *wallClock) Now() time.Time { return w.Fake.Now().Add(time.Duration(w.off.Load())) }

// testNode is a Node's data directory with the Feed that uses it.
type testNode struct {
	t      *testing.T
	clk    *wallClock
	dir    *nodedir.Dir
	lock   *nodedir.Lock
	status *status
	logs   *bytes.Buffer
	keys   keySet
	*Feed
}

// newNode opens the Feed of testCluster in a new data directory, which it
// holds, with an anchor set that trusts signers.
func newNode(t *testing.T, signers ...*testSigner) *testNode {
	t.Helper()
	dir, err := nodedir.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	n := &testNode{t: t, clk: &wallClock{Fake: clocktest.New(t0())}, dir: dir, keys: keysOfSigners(signers...)}
	n.lock = n.takeLock()
	n.open(testCluster)
	return n
}

// takeLock locks the data directory.
func (n *testNode) takeLock() *nodedir.Lock {
	n.t.Helper()
	l, err := n.dir.TryLock()
	if errors.Is(err, errors.ErrUnsupported) {
		n.t.Skipf("flock unsupported: %v", err)
	}
	if err != nil {
		n.t.Fatal(err)
	}
	return l
}

// held is the Lock function of the Node's process.
func (n *testNode) held() *nodedir.Lock {
	if n.lock == nil || !n.lock.Held() {
		return nil
	}
	return n.lock
}

// open starts the Node's process anew: a Feed that knows only what the
// data directory holds.
func (n *testNode) open(cluster string) {
	n.t.Helper()
	n.status, n.logs = &status{}, &bytes.Buffer{}
	n.Feed = Open(n.t.Context(), Options{
		Dir: n.dir, Lock: n.held, Cluster: cluster, Keys: n.keys, Clock: n.clk,
		Logger: slog.New(slog.NewTextHandler(n.logs, nil)), Status: n.status,
	})
}

// apply hands the Feed an update that must be taken whole.
func (n *testNode) apply(mark signed.Envelope, entries ...signed.Envelope) {
	n.t.Helper()
	if err := n.Apply(entries, mark, n.keys); err != nil {
		n.t.Fatalf("Apply: %v", err)
	}
}

// refused hands the Feed an update that must fail with want.
func (n *testNode) refused(want error, mark signed.Envelope, entries ...signed.Envelope) {
	n.t.Helper()
	if err := n.Apply(entries, mark, n.keys); !errors.Is(err, want) {
		n.t.Fatalf("Apply = %v, want %v", err, want)
	}
}

// pass lets d pass, a second at a time, with a tick each as Run does.
func (n *testNode) pass(d time.Duration) {
	n.t.Helper()
	for range int(d / tickInterval) {
		n.clk.Advance(tickInterval)
		n.tick(n.t.Context())
	}
}

// at asserts the Sequence.
func (n *testNode) at(want uint64) {
	n.t.Helper()
	if got := n.Sequence(); got != want {
		n.t.Fatalf("Sequence = %d, want %d", got, want)
	}
}

// refusesUsers asserts exactly which of the users u1 to u9 are refused.
func (n *testNode) refusesUsers(want ...int) {
	n.t.Helper()
	var got []int
	for i := 1; i <= 9; i++ {
		if n.RevokedBasic("u" + strconv.Itoa(i)) {
			got = append(got, i)
		}
	}
	if !slices.Equal(got, want) {
		n.t.Fatalf("refused users = %v, want %v", got, want)
	}
}

// path is the feed's file.
func (n *testNode) path() string { return n.dir.Path(nodedir.RevocationFile) }

// stored returns the lines of the feed's file.
func (n *testNode) stored() []string {
	n.t.Helper()
	b, err := os.ReadFile(n.path())
	if err != nil {
		n.t.Fatal(err)
	}
	lines := strings.SplitAfter(string(b), "\n")
	return lines[:len(lines)-1]
}

// user is the auth.basic item of user ui.
func user(i int) Item { return Item{Type: TypeBasic, Username: "u" + strconv.Itoa(i)} }

// token is a jwt item that expires at exp.
func token(i int, exp time.Time) Item {
	return Item{Type: TypeJWT, Issuer: "iss", JTI: "j" + strconv.Itoa(i), Exp: exp}
}

// gap reports whether revocation_sequence_gap is raised.
func (n *testNode) gapRaised() bool { return n.status.raised(catalog.ReasonRevocationSequenceGap) }

// TestFeedEnforcesEveryType covers a signed feed with an entry of every
// type, which refuse at once and again after a restart without Ruralz
// Control.
func TestFeedEnforcesEveryType(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	var items []Item
	var entries []signed.Envelope
	for _, i := range everyItem() {
		if !i.Type.Housekeeping() {
			if i.Type == TypeCertificate {
				i.Issuer = "CN=Example CA"
			}
			items = append(items, i)
			entries = append(entries, s.entry(uint64(len(items)), i))
		}
	}
	for _, i := range items {
		if refuses(t, n.List, i) {
			t.Fatalf("%s refused before its entry", i.Type)
		}
	}
	n.apply(s.mark(6, t0()), entries...)
	check := func(when string) {
		t.Helper()
		n.at(6)
		for _, i := range items {
			if !refuses(t, n.List, i) {
				t.Errorf("%s: %s is not refused", when, i.Type)
			}
		}
	}
	check("at once")
	n.open(testCluster)
	check("after a restart")
	if n.gapRaised() || n.status.raised(catalog.ReasonRevocationWriteFailed) {
		t.Errorf("degraded: %v", n.status.changes())
	}
}

// TestFeedRefusesForgeries covers updates that no leader of the Node's
// Cluster sent: none changes what the Node enforces but the entries that
// verify, and the Node does not acknowledge them.
func TestFeedRefusesForgeries(t *testing.T) {
	s, foreign := newSigner(t), newSigner(t)
	now := t0().Add(time.Second)
	tampered := func(env signed.Envelope, from, to string) signed.Envelope {
		payload := bytes.Replace(env.Payload, []byte(from), []byte(to), 1)
		if bytes.Equal(payload, env.Payload) {
			t.Fatalf("%q is not in %s", from, env.Payload)
		}
		env.Payload = payload
		return env
	}
	relabeled := func(env signed.Envelope) signed.Envelope { env.KeyID = s.id; return env }
	for _, tt := range []struct {
		name    string
		mark    signed.Envelope
		entries []signed.Envelope
		want    error
		seq     uint64
		users   []int
	}{
		{"a mark of a key the Node does not trust", foreign.mark(2, now), []signed.Envelope{s.entry(2, user(2))}, ErrMark, 1, []int{1}},
		{"a mark that names the trusted key", relabeled(foreign.mark(2, now)), []signed.Envelope{s.entry(2, user(2))}, ErrMark, 1, []int{1}},
		{"a changed mark", tampered(s.mark(1, now), `"sequence":1`, `"sequence":2`), []signed.Envelope{s.entry(2, user(2))}, ErrMark, 1, []int{1}},
		{"another Cluster's mark", s.of("us-1").mark(2, now), []signed.Envelope{s.entry(2, user(2))}, ErrMark, 1, []int{1}},
		{"an entry passed off as a mark", s.entry(2, user(2)), nil, ErrMark, 1, []int{1}},
		{"no mark", signed.Envelope{}, []signed.Envelope{s.entry(2, user(2))}, ErrMark, 1, []int{1}},
		{"a mark of an earlier store epoch", s.inEpoch(s.epoch.Add(-time.Hour)).mark(2, now), nil, ErrMark, 1, []int{1}},
		{"an entry of a key the Node does not trust", s.mark(2, now), []signed.Envelope{foreign.entry(2, user(2))}, ErrEntry, 1, []int{1}},
		{"an entry that names the trusted key", s.mark(2, now), []signed.Envelope{relabeled(foreign.entry(2, user(2)))}, ErrEntry, 1, []int{1}},
		{"a changed entry", s.mark(2, now), []signed.Envelope{tampered(s.entry(2, user(2)), "u2", "u3")}, ErrEntry, 1, []int{1}},
		{"another Cluster's entry", s.mark(2, now), []signed.Envelope{s.of("us-1").entry(2, user(2))}, ErrEntry, 1, []int{1}},
		{"an entry of another store epoch", s.mark(2, now), []signed.Envelope{s.inEpoch(t0()).entry(2, user(2))}, ErrEntry, 1, []int{1}},
		{"a mark passed off as an entry", s.mark(2, now), []signed.Envelope{s.mark(2, now)}, ErrEntry, 1, []int{1}},
		{"one entry twice", s.mark(2, now), []signed.Envelope{s.entry(2, user(2)), s.entry(2, user(3))}, ErrEntry, 2, []int{1, 2}},
		{"a collected run that ends before it begins", s.mark(2, now), []signed.Envelope{s.raw(2, `{"type":"collected","through":1}`)}, ErrEntry, 1, []int{1}},
		{"a changed entry among good ones", s.mark(4, now), []signed.Envelope{s.entry(2, user(2)), tampered(s.entry(3, user(3)), "u3", "u9"), s.entry(4, user(4))}, ErrEntry, 2, []int{1, 2, 4}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, s)
			n.apply(s.mark(1, t0()), s.entry(1, user(1)))
			n.clk.Set(now)
			n.refused(tt.want, tt.mark, tt.entries...)
			n.at(tt.seq)
			n.refusesUsers(tt.users...)
			if want := errors.Is(tt.want, ErrEntry); n.gapRaised() != want {
				t.Errorf("degraded = %v, want %v", n.gapRaised(), want)
			}
			// A restart finds the same: nothing refused was stored.
			n.open(testCluster)
			n.at(tt.seq)
			n.refusesUsers(tt.users...)
			// The leader's own copy heals it.
			n.clk.Advance(time.Second)
			n.apply(s.mark(4, n.clk.Now()), s.entry(2, user(2)), s.entry(3, user(3)), s.entry(4, user(4)))
			n.at(4)
			n.refusesUsers(1, 2, 3, 4)
			if n.gapRaised() {
				t.Error("still degraded after a complete update")
			}
		})
	}
}

// TestFeedGap covers a sequence the Node was not given: it is told at
// once, the entries that came are enforced, and the missing one ends it.
func TestFeedGap(t *testing.T) {
	s := newSigner(t)
	t.Run("entries that skip one", func(t *testing.T) {
		n := newNode(t, s)
		n.apply(s.mark(1, t0()), s.entry(1, user(1)))
		n.refused(ErrGap, s.mark(3, t0().Add(1)), s.entry(3, user(3)))
		n.at(1)
		n.refusesUsers(1, 3)
		if !n.gapRaised() {
			t.Fatal("a skipped sequence raised nothing")
		}
		// It survives a restart.
		n.open(testCluster)
		n.at(1)
		n.refusesUsers(1, 3)
		n.apply(s.mark(3, t0().Add(1)), s.entry(2, user(2)))
		n.at(3)
		n.refusesUsers(1, 2, 3)
		if n.gapRaised() {
			t.Error("the gap was closed, and it is still raised")
		}
	})
	t.Run("a hole within an update", func(t *testing.T) {
		n := newNode(t, s)
		n.refused(ErrGap, s.mark(4, t0()), s.entry(1, user(1)), s.entry(2, user(2)), s.entry(4, user(4)))
		n.at(2)
		n.refusesUsers(1, 2, 4)
	})
	t.Run("a mark ahead of the entries, alone", func(t *testing.T) {
		n := newNode(t, s)
		n.apply(s.mark(1, t0()), s.entry(1, user(1)))
		n.refused(ErrGap, s.mark(2, t0().Add(time.Second)))
		n.at(1)
		if !n.gapRaised() {
			t.Fatal("a mark that names a missing sequence raised nothing")
		}
		n.apply(s.mark(2, t0().Add(2*time.Second)), s.entry(2, user(2)))
		n.at(2)
		if n.gapRaised() {
			t.Error("still raised once the entry came")
		}
	})
	t.Run("a long list in several updates", func(t *testing.T) {
		n := newNode(t, s)
		mark := s.mark(4, t0())
		n.apply(mark, s.entry(1, user(1)), s.entry(2, user(2)))
		if n.gapRaised() {
			t.Error("raised while the rest is on its way")
		}
		n.apply(mark, s.entry(3, user(3)), s.entry(4, user(4)))
		n.at(4)
		n.pass(10 * time.Second)
		if n.gapRaised() {
			t.Error("raised for a complete list")
		}
	})
	t.Run("the rest never comes", func(t *testing.T) {
		n := newNode(t, s)
		n.apply(s.mark(2, t0()), s.entry(1, user(1)))
		// Fresh marks alone do not hide that an entry is missing. Entries
		// that repeat what the Node holds keep the update from being one of
		// a mark alone.
		for i := range 7 {
			n.pass(5 * time.Second)
			if want := i >= 6; n.gapRaised() != want {
				t.Fatalf("after %v: raised %v, want %v", n.clk.Since(t0()), n.gapRaised(), want)
			}
			n.apply(s.mark(2, n.clk.Now()), s.entry(1, user(1)))
		}
	})
}

// TestFeedMarkAge covers the mark's age: more than 30 s without a newer
// one raises revocation_sequence_gap, a replayed one does not help, and a
// fresh one clears it.
func TestFeedMarkAge(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	first := s.mark(1, t0())
	n.apply(first, s.entry(1, user(1)))
	n.pass(30 * time.Second)
	if n.gapRaised() || n.MarkAge() != 30*time.Second {
		t.Fatalf("at 30 s: raised %v, age %v", n.gapRaised(), n.MarkAge())
	}
	n.apply(first)
	n.pass(time.Second)
	if !n.gapRaised() || n.MarkAge() != 31*time.Second {
		t.Fatalf("a replayed mark: raised %v, age %v; want the age to go on", n.gapRaised(), n.MarkAge())
	}
	n.refusesUsers(1)
	// An older one the Node never saw is no better.
	n.apply(s.mark(1, t0().Add(-time.Second)))
	if n.MarkAge() != 31*time.Second || !n.gapRaised() {
		t.Errorf("an older mark: raised %v, age %v", n.gapRaised(), n.MarkAge())
	}
	// Nor is a newer one that names a lower sequence, a deposed leader's.
	n.apply(s.mark(0, n.clk.Now()))
	if n.MarkAge() != 31*time.Second || !n.gapRaised() {
		t.Errorf("a mark of a lower sequence: raised %v, age %v", n.gapRaised(), n.MarkAge())
	}
	n.apply(s.mark(1, n.clk.Now()))
	if n.gapRaised() || n.MarkAge() != 0 {
		t.Errorf("a fresh mark: raised %v, age %v", n.gapRaised(), n.MarkAge())
	}
	want := []string{"revocation_sequence_gap by revocation feed raised", "revocation_sequence_gap by revocation feed cleared"}
	if got := n.status.changes(); !slices.Equal(got, want) {
		t.Errorf("changes = %q, want %q", got, want)
	}

	t.Run("a Node whose clock is behind", func(t *testing.T) {
		n := newNode(t, s)
		n.apply(s.mark(0, t0().Add(5*time.Second)))
		n.clk.Advance(3 * time.Second)
		if got := n.MarkAge(); got != 3*time.Second {
			t.Errorf("age = %v, want the time since the Node got it", got)
		}
	})
	t.Run("before the first mark", func(t *testing.T) {
		n := newNode(t, s)
		n.pass(30 * time.Second)
		if n.gapRaised() {
			t.Error("raised after 30 s")
		}
		n.pass(time.Second)
		if !n.gapRaised() || n.MarkAge() != 31*time.Second {
			t.Errorf("a Node that never got a mark: raised %v, age %v", n.gapRaised(), n.MarkAge())
		}
	})
}

// TestFeedHousekeeping covers the items the leader writes for the feed
// itself: a removal ends an entry at once and for good, a collected run
// stands for its entries, and no older copy brings one back.
func TestFeedHousekeeping(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(3, t0()), s.entry(1, user(1)), s.entry(2, user(2)), s.entry(3, user(3)))
	n.apply(s.mark(4, t0().Add(1)), s.entry(4, Item{Type: TypeRemoved, Sequence: 2}))
	n.at(4)
	n.refusesUsers(1, 3)
	n.open(testCluster)
	n.at(4)
	n.refusesUsers(1, 3)

	// A replica that lags, or a relay, sends the removed entry again.
	n.apply(s.mark(3, t0()), s.entry(2, user(2)))
	n.at(4)
	n.refusesUsers(1, 3)

	// The whole feed after the leader collected 1 and 2.
	n.apply(s.mark(5, t0().Add(2)), s.entry(1, Item{Type: TypeCollected, Through: 2}), s.entry(3, user(3)), s.entry(4, Item{Type: TypeRemoved, Sequence: 2}), s.entry(5, user(5)))
	n.at(5)
	n.refusesUsers(3, 5)
	n.apply(s.mark(3, t0()), s.entry(1, user(1)), s.entry(2, user(2)))
	n.at(5)
	n.refusesUsers(3, 5)

	// The run grows; a shorter copy of it changes nothing.
	n.apply(s.mark(6, t0().Add(3)), s.entry(1, Item{Type: TypeCollected, Through: 5}), s.entry(6, user(6)))
	n.at(6)
	n.refusesUsers(6)
	n.apply(s.mark(6, t0().Add(3)), s.entry(1, Item{Type: TypeCollected, Through: 2}))
	n.at(6)
	n.refusesUsers(6)
	n.open(testCluster)
	n.at(6)
	n.refusesUsers(6)

	// An entry and its removal in one update.
	n.apply(s.mark(8, t0().Add(4)), s.entry(7, user(7)), s.entry(8, Item{Type: TypeRemoved, Sequence: 7}))
	n.at(8)
	n.refusesUsers(6)

	// A run may begin before what the Node asked for and reach past it.
	n.apply(s.mark(12, t0().Add(5)), s.entry(7, Item{Type: TypeCollected, Through: 11}), s.entry(12, user(9)))
	n.at(12)
	n.refusesUsers(6, 9)
	n.open(testCluster)
	n.at(12)
	n.refusesUsers(6, 9)
	if n.gapRaised() {
		t.Errorf("degraded: %v", n.status.changes())
	}
}

// TestFeedRotation covers a rotation of the online key: entries of the old
// key count until the anchor set drops it; then the Node asks for them
// again from the first on, and goes on enforcing them meanwhile.
func TestFeedRotation(t *testing.T) {
	old, now := newSigner(t), newSigner(t)
	n := newNode(t, old)
	n.apply(old.mark(2, t0()), old.entry(1, user(1)), old.entry(2, user(2)))
	n.keys = keysOfSigners(old, now)
	n.apply(now.mark(3, t0().Add(1)), now.entry(3, user(3)))
	n.at(3)

	n.keys = keysOfSigners(now)
	n.apply(now.mark(3, t0().Add(2)))
	n.at(0)
	n.refusesUsers(1, 2, 3)
	if n.gapRaised() {
		t.Error("degraded at once, though every entry is held")
	}
	n.apply(now.mark(3, t0().Add(3)), now.entry(1, user(1)), now.entry(2, user(2)))
	n.at(3)
	n.refusesUsers(1, 2, 3)

	n.open(testCluster)
	n.at(3)
	n.refusesUsers(1, 2, 3)

	t.Run("a restart with the key gone", func(t *testing.T) {
		n := newNode(t, old)
		n.apply(old.mark(2, t0()), old.entry(1, user(1)), old.entry(2, user(2)))
		n.keys = keysOfSigners(now)
		n.open(testCluster)
		n.at(0)
		n.refusesUsers()
		if strings.Contains(n.logs.String(), "level=WARN") {
			t.Errorf("a rotation reads as damage: %s", n.logs)
		}
	})
}

// TestFeedNewStoreEpoch covers a restore, after which the feed may end
// before the entries the Node holds: they stay enforced until the new
// feed is complete, and what it does not have then ends.
func TestFeedNewStoreEpoch(t *testing.T) {
	old := newSigner(t)
	restored := old.inEpoch(t0().Add(time.Minute))
	n := newNode(t, old)
	n.apply(old.mark(4, t0()), old.entry(1, user(1)), old.entry(2, user(2)), old.entry(3, user(3)), old.entry(4, user(4)))
	n.clk.Set(t0().Add(2 * time.Minute))

	// The backup held 1 and 2, and u5 was revoked since the restore.
	mark := restored.mark(3, n.clk.Now())
	n.apply(mark, restored.entry(1, user(1)))
	n.at(1)
	n.refusesUsers(1, 2, 3, 4)
	n.open(testCluster)
	n.at(1)
	n.refusesUsers(1, 2, 3, 4)
	n.apply(mark, restored.entry(2, user(2)), restored.entry(3, user(5)))
	n.at(3)
	n.refusesUsers(1, 2, 5)

	// The retired deployment's leader is not heard any more.
	n.refused(ErrMark, old.mark(9, n.clk.Now().Add(time.Second)), old.entry(4, user(9)))
	n.at(3)
	n.refusesUsers(1, 2, 5)
	n.open(testCluster)
	n.at(3)
	n.refusesUsers(1, 2, 5)
}

// TestFeedEpochMarkAlone covers a mark of a new storeEpoch without entries:
// the sequences the Node holds are the earlier epoch's, so it answers with
// no Ack that would claim the new one's, and says that it lacks them.
func TestFeedEpochMarkAlone(t *testing.T) {
	old := newSigner(t)
	restored := old.inEpoch(t0().Add(time.Minute))
	n := newNode(t, old)
	n.apply(old.mark(4, t0()), old.entry(1, user(1)), old.entry(2, user(2)), old.entry(3, user(3)), old.entry(4, user(4)))
	n.clk.Set(t0().Add(2 * time.Minute))
	n.refused(ErrGap, restored.mark(2, n.clk.Now()))
	n.at(0)
	n.refusesUsers(1, 2, 3, 4)
	if !n.gapRaised() {
		t.Error("nothing tells that the new epoch's entries are missing")
	}
	n.clk.Advance(time.Second)
	n.apply(restored.mark(2, n.clk.Now()), restored.entry(1, user(1)), restored.entry(2, user(5)))
	n.at(2)
	n.refusesUsers(1, 5)
	if n.gapRaised() {
		t.Error("still degraded once they came")
	}
}

// TestFeedExpiry covers entries that end by themselves: lookups end them
// by the Node's clock, and the Node drops them once the leader's clock
// says so too, so a Node clock that ran ahead costs nothing.
func TestFeedExpiry(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	revoked := func(i int) bool { return n.RevokedJWT("iss", "", "j"+strconv.Itoa(i), "", time.Time{}) }
	n.apply(s.mark(3, t0()), s.entry(1, token(1, t0().Add(time.Hour))), s.entry(2, token(2, t0().Add(time.Hour))), s.entry(3, token(3, t0().Add(3*time.Hour))))

	// The Node's clock runs two hours ahead for a while.
	n.clk.off.Store(int64(2 * time.Hour))
	n.tick(t.Context())
	if revoked(1) || !revoked(3) || n.Len() != 3 {
		t.Fatalf("by a clock ahead: %v %v, %d entries held", revoked(1), revoked(3), n.Len())
	}
	n.clk.off.Store(0)
	n.tick(t.Context())
	if !revoked(1) || !revoked(2) {
		t.Fatal("entries were dropped by the Node's clock alone")
	}

	n.clk.Jump(2 * time.Hour)
	n.apply(s.mark(3, n.clk.Now()))
	n.pass(time.Minute)
	if n.Len() != 1 || revoked(1) || !revoked(3) || len(n.records) != 2 {
		t.Fatalf("after the leader's mark: %d entries, %d records", n.Len(), len(n.records))
	}
	n.at(3)
	// A copy that comes late brings nothing back.
	n.apply(s.mark(3, n.clk.Now()), s.entry(1, token(1, t0().Add(time.Hour))))
	n.at(3)
	if n.Len() != 1 {
		t.Errorf("%d entries, want the live one", n.Len())
	}
}

// TestFeedRestartDetached covers a Node that restarts without Ruralz
// Control: it enforces what it stored, and the mark it read back ages into
// revocation_sequence_gap.
func TestFeedRestartDetached(t *testing.T) {
	s := newSigner(t)
	for _, tt := range []struct {
		name string
		// change edits the stored lines: a header, a mark, and two entries.
		change func(lines []string) []string
		seq    uint64
		users  []int
		damage bool
	}{
		{"as it was", func(l []string) []string { return l }, 2, []int{1, 2}, false},
		{"a torn append", func(l []string) []string { return append(l, `{"entry":{"payl`) }, 2, []int{1, 2}, false},
		{"an entry taken out", func(l []string) []string { return slices.Delete(l, 2, 3) }, 0, []int{2}, false},
		{"an entry changed", func(l []string) []string {
			l[3] = strings.Replace(l[3], `"payload":"ey`, `"payload":"ex`, 1)
			return l
		}, 1, []int{1}, true},
		{"a line that is no JSON", func(l []string) []string { return slices.Insert(l, 2, "garbage\n") }, 2, []int{1, 2}, true},
		{"a line without end", func(l []string) []string {
			return slices.Insert(l, 2, strings.Repeat("x", 3*maxLine)+"\n")
		}, 2, []int{1, 2}, true},
		{"the mark taken out", func(l []string) []string { return slices.Delete(l, 1, 2) }, 0, []int{1, 2}, false},
		{"another format", func(l []string) []string {
			l[0] = strings.Replace(l[0], fileFormat, "ruralz.revocations.v9", 1)
			return l
		}, 0, nil, true},
		{"another Cluster's", func(l []string) []string {
			l[0] = strings.Replace(l[0], testCluster, "us-1", 1)
			return l
		}, 0, nil, true},
		{"no header", func(l []string) []string { return l[1:] }, 0, nil, true},
		{"an empty file", func([]string) []string { return nil }, 0, nil, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := newNode(t, s)
			n.apply(s.mark(2, t0()), s.entry(1, user(1)), s.entry(2, user(2)))
			lines := n.stored()
			if len(lines) != 4 {
				t.Fatalf("stored %d lines, want a header, a mark and two entries: %q", len(lines), lines)
			}
			// The first write orders entries before the mark.
			slices.SortStableFunc(lines[1:], func(a, b string) int {
				return strings.Index(b, `{"mark"`) - strings.Index(a, `{"mark"`)
			})
			if err := os.WriteFile(n.path(), []byte(strings.Join(tt.change(lines), "")), 0o600); err != nil {
				t.Fatal(err)
			}
			n.open(testCluster)
			n.at(tt.seq)
			n.refusesUsers(tt.users...)
			if got := strings.Contains(n.logs.String(), "level=WARN"); got != tt.damage {
				t.Errorf("warned = %v, want %v: %s", got, tt.damage, n.logs)
			}
			n.pass(30 * time.Second)
			early := n.gapRaised()
			n.pass(time.Second)
			if early || !n.gapRaised() {
				t.Errorf("the mark read back: raised at 30 s %v, at 31 s %v; want false and true", early, n.gapRaised())
			}
			// Ruralz Control sends what is missing, and the file is whole
			// again.
			n.apply(s.mark(3, n.clk.Now()), []signed.Envelope{s.entry(1, user(1)), s.entry(2, user(2)), s.entry(3, user(3))}[tt.seq:]...)
			n.at(3)
			n.refusesUsers(1, 2, 3)
			if n.gapRaised() {
				t.Error("still raised after a complete update")
			}
			n.open(testCluster)
			n.at(3)
			n.refusesUsers(1, 2, 3)
		})
	}
}

// TestFeedUnknownItem covers an entry of a type a newer leader knows: the
// Node says so, counts the sequence, and a version that knows the type
// finds it in the data directory.
func TestFeedUnknownItem(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(3, t0()), s.entry(1, user(1)), s.raw(2, `{"type":"passkey","id":"x"}`), s.entry(3, user(3)))
	n.at(3)
	n.refusesUsers(1, 3)
	if !strings.Contains(n.logs.String(), msgUnknownItem) || !strings.Contains(n.logs.String(), "passkey") {
		t.Errorf("no word of the unknown item: %s", n.logs)
	}
	if got := strings.Join(n.stored(), ""); strings.Count(got, `{"entry"`) != 3 {
		t.Errorf("the unknown entry was not stored: %s", got)
	}
	n.open(testCluster)
	n.at(3)
	n.refusesUsers(1, 3)
}

// TestFeedBind covers a Node that learns its Cluster only from its first
// Enrollment, and one that moves to another Cluster.
func TestFeedBind(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(2, t0()), s.entry(1, user(1)), s.entry(2, user(2)))

	n.open("")
	n.refused(ErrUnbound, s.mark(3, t0()), s.entry(1, user(1)))
	n.pass(time.Minute)
	if n.gapRaised() || n.MarkAge() != 0 {
		t.Errorf("a Node of no Cluster: raised %v, age %v", n.gapRaised(), n.MarkAge())
	}
	// Its data directory may still hold the feed of the Cluster it joins.
	n.Bind(t.Context(), testCluster, n.keys)
	n.at(2)
	n.refusesUsers(1, 2)
	n.Bind(t.Context(), testCluster, n.keys)
	n.at(2)

	// In another Cluster the old entries stay until the new feed is
	// complete.
	us := s.of("us-1")
	n.Bind(t.Context(), "us-1", n.keys)
	n.at(0)
	n.refusesUsers(1, 2)
	n.refused(ErrMark, s.mark(3, n.clk.Now()), s.entry(3, user(3)))
	n.apply(us.mark(2, n.clk.Now()), us.entry(1, user(4)))
	n.refusesUsers(1, 2, 4)
	n.apply(us.mark(2, n.clk.Now()), us.entry(2, user(5)))
	n.at(2)
	n.refusesUsers(4, 5)
	n.open("us-1")
	n.at(2)
	n.refusesUsers(4, 5)
}

// TestFeedBindBeforeTheKeys covers a Node that opened its Feed before its
// first Enrollment, on a data directory with the Cluster's entries: the
// anchor set of the Enrollment proves them at once.
func TestFeedBindBeforeTheKeys(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(2, t0()), s.entry(1, user(1)), s.entry(2, user(2)))
	trusted := n.keys
	n.keys = nil
	n.open("")
	n.Bind(t.Context(), testCluster, trusted)
	n.at(2)
	n.refusesUsers(1, 2)
}

// TestFeedBindFollowsTheAnchorSet covers anchor sets that arrive while no
// update does. A key the set drops proves nothing from then on, while its
// entries stay enforced. A successor that read entries of a key it did not
// know yet enforces them once it knows the set, though Ruralz Control is
// away, whichever of Bind and Apply tells it first.
func TestFeedBindFollowsTheAnchorSet(t *testing.T) {
	old, now := newSigner(t), newSigner(t)
	n := newNode(t, old)
	n.apply(old.mark(1, t0()), old.entry(1, user(1)))
	n.Bind(t.Context(), testCluster, keysOfSigners(now))
	n.at(0)
	n.refusesUsers(1)
	n.Bind(t.Context(), testCluster, keysOfSigners(old, now))
	n.at(1)

	for name, tell := range map[string]func(next *testNode){
		"Bind":  func(next *testNode) { next.Bind(t.Context(), testCluster, next.keys) },
		"Apply": func(next *testNode) { next.apply(now.mark(2, t0().Add(1))) },
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, old)
			n.apply(old.mark(1, t0()), old.entry(1, user(1)))
			next := &testNode{t: t, clk: n.clk, dir: n.dir, keys: n.keys}
			next.open(testCluster)

			n.keys = keysOfSigners(old, now)
			n.apply(now.mark(2, t0().Add(1)), now.entry(2, user(2)))
			next.tick(t.Context())
			next.at(1)
			next.refusesUsers(1)

			next.keys = n.keys
			tell(next)
			next.at(2)
			next.refusesUsers(1, 2)
			if next.MarkAge() != 0 {
				t.Errorf("the mark is %v old, want the one signed now", next.MarkAge())
			}
			if strings.Contains(next.logs.String(), "level=WARN") {
				t.Errorf("an anchor set still on its way reads as damage: %s", next.logs)
			}
		})
	}
}

// TestFeedHandover covers two processes on one data directory: the
// successor follows what the holder writes, writes nothing itself, and
// goes on from there once it takes the lock.
func TestFeedHandover(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(1, t0()), s.entry(1, user(1)))

	next := &testNode{t: t, clk: n.clk, dir: n.dir, keys: n.keys}
	next.open(testCluster)
	next.at(1)
	next.refusesUsers(1)

	n.apply(s.mark(2, t0().Add(1)), s.entry(2, user(2)))
	next.tick(t.Context())
	next.at(2)
	next.refusesUsers(1, 2)

	// The successor has a session of its own and is ahead for a while.
	before := strings.Join(n.stored(), "")
	next.apply(s.mark(3, t0().Add(2)), s.entry(3, user(3)))
	next.refusesUsers(1, 2, 3)
	if got := strings.Join(n.stored(), ""); got != before {
		t.Error("a process without the lock wrote the file")
	}
	n.apply(s.mark(4, t0().Add(3)), s.entry(3, user(3)), s.entry(4, user(4)))
	// The holder replaces the file meanwhile.
	n.file.rewrite = true
	n.apply(s.mark(5, t0().Add(4)), s.entry(5, user(5)))

	if err := n.lock.Release(); err != nil {
		t.Fatal(err)
	}
	next.lock = next.takeLock()
	next.apply(s.mark(6, t0().Add(5)), s.entry(6, user(6)))
	next.at(6)
	next.refusesUsers(1, 2, 3, 4, 5, 6)

	// The draining predecessor follows in its turn, and writes nothing.
	n.tick(t.Context())
	n.at(6)
	n.refusesUsers(1, 2, 3, 4, 5, 6)
	n.apply(s.mark(6, t0().Add(6)))
	if n.status.raised(catalog.ReasonRevocationWriteFailed) {
		t.Error("the predecessor holds its released lock against itself")
	}

	next.open(testCluster)
	next.at(6)
	next.refusesUsers(1, 2, 3, 4, 5, 6)
	if got := strings.Join(next.stored(), ""); strings.Count(got, `{"entry"`) != 6 {
		t.Errorf("the file holds %d entries, want each of 6 once", strings.Count(got, `{"entry"`))
	}
}

// TestFeedSuccessorKeepsWhatItAloneGot covers entries that reached only the
// successor while it did not hold the data directory are stored once it
// does.
func TestFeedSuccessorKeepsWhatItAloneGot(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(1, t0()), s.entry(1, user(1)))
	next := &testNode{t: t, clk: n.clk, dir: n.dir, keys: n.keys}
	next.open(testCluster)
	next.apply(s.mark(2, t0().Add(1)), s.entry(2, user(2)))
	if err := n.lock.Release(); err != nil {
		t.Fatal(err)
	}
	next.lock = next.takeLock()
	next.tick(t.Context())
	next.open(testCluster)
	next.at(2)
	next.refusesUsers(1, 2)
}

// TestFeedRewrite covers a file that outgrew what counts: it is written
// anew with the live entries, the housekeeping and the newest mark, and a
// restart asks for what expired from its first sequence on.
func TestFeedRewrite(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	entries := []signed.Envelope{s.entry(1, user(1))}
	long := strings.Repeat("x", MaxText-8)
	for i := 2; i <= 600; i++ {
		entries = append(entries, s.entry(uint64(i), Item{Type: TypeJWT, Issuer: "iss", JTI: long + strconv.Itoa(i), Exp: t0().Add(time.Hour)}))
	}
	entries = append(entries, s.entry(601, user(3)), s.entry(602, Item{Type: TypeRemoved, Sequence: 601}), s.entry(603, user(5)))
	n.apply(s.mark(603, t0()), entries...)
	n.apply(s.mark(603, t0().Add(time.Second)))
	full := n.file.size
	if full <= minRewrite {
		t.Fatalf("the file has only %d bytes", full)
	}
	n.pass(time.Minute)
	if n.file.size != full {
		t.Fatal("a file whose lines count was rewritten")
	}

	// Two hours later the tokens have expired.
	n.clk.Set(t0().Add(2 * time.Hour))
	n.apply(s.mark(603, n.clk.Now()))
	n.pass(time.Minute)
	if lines := n.stored(); len(lines) != 6 || n.file.size > 4096 || len(n.records) != 5 {
		t.Fatalf("the file holds %d lines of %d bytes and memory %d records, want a header, 4 entries and a mark, and a run beside the entries", len(lines), n.file.size, len(n.records))
	}
	n.at(603)
	n.refusesUsers(1, 5)
	// It goes on from there.
	n.apply(s.mark(604, n.clk.Now()), s.entry(604, user(6)))
	n.at(604)
	n.open(testCluster)
	n.at(1)
	n.refusesUsers(1, 5, 6)
	if n.gapRaised() {
		t.Error("degraded before Ruralz Control had a chance")
	}
	// The leader has collected the expired ones since.
	n.apply(s.mark(604, n.clk.Now()), s.entry(2, Item{Type: TypeCollected, Through: 601}), s.entry(602, Item{Type: TypeRemoved, Sequence: 601}), s.entry(603, user(5)), s.entry(604, user(6)))
	n.at(604)
	n.refusesUsers(1, 5, 6)
	n.open(testCluster)
	n.at(604)
	n.refusesUsers(1, 5, 6)
}

// TestFeedWriteFailure covers a data directory that takes no writes: the
// entries are enforced all the same, revocation_write_failed tells, and
// they are stored once it does.
func TestFeedWriteFailure(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	// A directory in the file's place takes no rename.
	if err := os.MkdirAll(filepath.Join(n.path(), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	n.apply(s.mark(1, t0()), s.entry(1, user(1)))
	n.at(1)
	n.refusesUsers(1)
	if !n.status.raised(catalog.ReasonRevocationWriteFailed) || n.gapRaised() {
		t.Fatalf("changes = %v, want revocation_write_failed alone", n.status.changes())
	}
	n.apply(s.mark(2, t0().Add(1)), s.entry(2, user(2)))
	if got := strings.Count(n.logs.String(), msgWriteFailed); got != 1 {
		t.Errorf("logged %d times, want once", got)
	}
	if err := os.RemoveAll(n.path()); err != nil {
		t.Fatal(err)
	}
	n.pass(retryInterval)
	if n.status.raised(catalog.ReasonRevocationWriteFailed) {
		t.Fatal("still raised after a write that worked")
	}
	n.open(testCluster)
	n.at(2)
	n.refusesUsers(1, 2)
}

// TestFeedPendingBound covers a failure that lasts: the lines that wait
// stay within their bound, the entries stay enforced, and a restart asks
// for the ones that were never stored.
func TestFeedPendingBound(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(1, t0()), s.entry(1, user(1)))
	if err := os.Remove(n.path()); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(n.path(), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", MaxText)
	seq := uint64(1)
	for dropped := false; !dropped; {
		var entries []signed.Envelope
		for range 200 {
			seq++
			entries = append(entries, s.entry(seq, Item{Type: TypeKey, Issuer: long, KID: long[8:] + strconv.FormatUint(seq, 10)}))
		}
		held := n.file.bytes
		n.apply(s.mark(seq, t0().Add(time.Duration(seq))), entries...)
		if n.file.bytes > maxPending {
			t.Fatalf("%d bytes wait, over %d", n.file.bytes, maxPending)
		}
		dropped = n.file.bytes < held
	}
	n.at(seq)
	if err := os.RemoveAll(n.path()); err != nil {
		t.Fatal(err)
	}
	n.apply(s.mark(seq+1, t0().Add(time.Hour)), s.entry(seq+1, user(2)))
	n.at(seq + 1)
	n.refusesUsers(1, 2)
	n.open(testCluster)
	n.at(0)
	n.refusesUsers(2)
}

// TestFeedFileLost covers a file that something else removed or cut while
// the Node runs: the next update begins a new one.
func TestFeedFileLost(t *testing.T) {
	s := newSigner(t)
	for name, harm := range map[string]func(path string) error{
		"removed":              os.Remove,
		"cut":                  func(path string) error { return os.Truncate(path, 10) },
		"cut before a rewrite": func(path string) error { return os.Truncate(path, 200) },
	} {
		t.Run(name, func(t *testing.T) {
			n := newNode(t, s)
			n.apply(s.mark(1, t0()), s.entry(1, user(1)))
			if err := harm(n.path()); err != nil {
				t.Fatal(err)
			}
			n.file.rewrite = name == "cut before a rewrite"
			n.apply(s.mark(2, t0().Add(1)), s.entry(2, user(2)))
			n.refusesUsers(1, 2)
			if n.status.raised(catalog.ReasonRevocationWriteFailed) {
				t.Errorf("changes = %v", n.status.changes())
			}
			n.open(testCluster)
			n.at(0)
			n.refusesUsers(2)
		})
	}
}

// TestFeedRun covers the loop: it judges the mark every second and ends
// with its context.
func TestFeedRun(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(0, t0()))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	for range 31 {
		if err := n.clk.BlockUntil(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		n.clk.Advance(time.Second)
	}
	if err := n.clk.BlockUntil(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if !n.gapRaised() {
		t.Error("the loop did not notice the mark's age")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run = %v", err)
	}
	if n.Name() != FeedName {
		t.Errorf("Name = %q", n.Name())
	}
}

// TestFeedRunKeepsUpWithTheClock: the loop looks again a second after the
// time it judged by, so a mark that grows too old while it works is noticed
// without another second.
func TestFeedRunKeepsUpWithTheClock(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	n.apply(s.mark(0, t0()))
	clk := &clocktest.Held{Fake: n.clk.Fake}
	n.Feed.clk = clk
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	}()
	if err := clk.BlockUntilDue(t.Context(), t0().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	clk.Hold(1, 31*time.Second)
	clk.Advance(time.Second)
	if err := clk.BlockUntilDue(t.Context(), t0().Add(33*time.Second)); err != nil {
		t.Fatal(err)
	}
	if !n.gapRaised() {
		t.Error("the loop did not notice the mark's age")
	}
}

// TestFullFeedBounds holds a feed of MaxEntries to the documented memory,
// and one more entry to the cost of a short list.
func TestFullFeedBounds(t *testing.T) {
	s := newSigner(t)
	n := newNode(t, s)
	mark := s.mark(MaxEntries, t0())
	n.refused(ErrGap, mark, s.entry(MaxEntries+1, user(1)))
	n.apply(mark, s.entry(1, user(2)))

	if got := heapUse(func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		in := make([]record, 0, MaxEntries)
		for i := 1; i < MaxEntries; i++ {
			in = append(in, n.recordLocked(t.Context(), openedEntry{seq: uint64(i) + 1, signer: signer{key: s.id, epoch: s.epoch.UnixNano()}, item: fullItem(i), known: true}))
		}
		n.mergeLocked(in)
	}); got > 32<<20 {
		t.Errorf("a full feed takes %d bytes, over 32 MiB", got)
	} else {
		t.Logf("a full feed takes %d bytes", got)
	}
	n.at(MaxEntries + 1)
	if n.Len() != MaxEntries+1 {
		t.Fatalf("Len = %d, want %d", n.Len(), MaxEntries+1)
	}

	bulk := n.cur.Load().base
	n.apply(s.mark(MaxEntries+2, t0().Add(1)), s.entry(MaxEntries+2, user(3)))
	n.at(MaxEntries + 2)
	n.refusesUsers(1, 2, 3)
	if n.cur.Load().base != bulk {
		t.Error("one more entry copied the whole list")
	}
}
