// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
)

// addNode records a Node of prod with certificates of some serials.
func (c *control) addNode(id string, revokedAt, notAfter time.Time, serials ...string) {
	c.t.Helper()
	c.commit(c.nodeOp(id, revokedAt, notAfter, serials...))
}

// nodeOp returns the write of a Node's record.
func (c *control) nodeOp(id string, revokedAt, notAfter time.Time, serials ...string) controlstore.Op {
	c.t.Helper()
	op, err := fleet.Put(fleet.BucketNodes, id, fleet.Node{ID: id, Cluster: prod, Environment: env, Admission: "token", EnrolledAt: t0(), Serials: serials, NotAfter: notAfter, RevokedAt: revokedAt}, controlstore.Cond{})
	if err != nil {
		c.t.Fatal(err)
	}
	return op
}

// certificate returns the item of a Node's certificate.
func (c *control) certificate(serial string, notAfter time.Time) revocation.Item {
	c.t.Helper()
	n, ok := new(big.Int).SetString(serial, 16)
	if !ok {
		c.t.Fatalf("serial %q", serial)
	}
	i, err := revocation.CertificateItem(c.ca.RawSubject, n, notAfter)
	if err != nil {
		c.t.Fatal(err)
	}
	return i
}

func TestRevokedNodes(t *testing.T) {
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	n.pull()
	end := t0().Add(20 * time.Hour)
	c.addNode("node-a", time.Time{}, end, "a1")
	c.addNode("node-b", time.Time{}, end, "b1", "b2")
	c.addNode("node-c", t0(), t0().Add(-time.Hour), "c1") // expired
	c.pass(time.Second)
	if got, want := c.shape(prod), "-1-0 collected"; got != want {
		t.Fatalf("feed = %s before a Node was revoked, want %s", got, want)
	}
	c.addNode("node-b", c.clk.Now(), end, "b1", "b2")
	c.pass(time.Second)
	if got, want := c.shape(prod), "-1-0 collected, 1 certificate, 2 certificate"; got != want {
		t.Fatalf("feed = %s, want %s", got, want)
	}
	n.pull()
	for serial, want := range map[string]bool{"a1": false, "b1": true, "b2": true, "c1": false} {
		if got := n.refuses(c.certificate(serial, end)); got != want {
			t.Errorf("the Node refuses certificate %s = %v, want %v", serial, got, want)
		}
	}
	want := []string{
		fmt.Sprintf(`system control-1: revocation entry %s.%d added: certificate b1 of issuer "CN=Ruralz Control node CA"; reason: Node node-b was revoked`, prod, base()+1),
		fmt.Sprintf(`system control-1: revocation entry %s.%d added: certificate b2 of issuer "CN=Ruralz Control node CA"; reason: Node node-b was revoked`, prod, base()+2),
	}
	if got := c.audits("credential.revoked"); !slices.Equal(got, want) {
		t.Errorf("audit = %q, want %q", got, want)
	}
	// Neither another pass nor the next leader revokes them again.
	before := c.store.Proposals
	c.pass(time.Minute)
	c.term()
	c.pass(time.Minute)
	if c.store.Proposals != before {
		t.Errorf("%d proposals followed", c.store.Proposals-before)
	}
	// A certificate the Node gained before it was cut off is revoked too.
	c.addNode("node-b", t0(), end, "b1", "b2", "b3")
	c.pass(time.Second)
	n.pull()
	if !n.refuses(c.certificate("b3", end)) {
		t.Error("the Node accepts the newest certificate")
	}
}

func TestRevokedNodesInSeveralProposals(t *testing.T) {
	c := newControl(t)
	c.maxOps = 3000 // a handful of entries
	c.work()
	end := t0().Add(20 * time.Hour)
	for i := range 20 {
		c.addNode(fmt.Sprintf("node-%02d", i), t0(), end, fmt.Sprintf("%x", 0xa00+i), fmt.Sprintf("%x", 0xb00+i))
	}
	before := c.store.Proposals
	c.pass(time.Second)
	if got := c.stateOf(prod).Entries; got != 40 {
		t.Errorf("%d certificates are revoked, want 40", got)
	}
	if n := c.store.Proposals - before; n < 3 {
		t.Errorf("%d proposals took them all", n)
	}
}

func TestRevokedNodeAtTheCap(t *testing.T) {
	c := newControl(t)
	c.limit, c.reserved = 4, 1
	c.work()
	c.revoke(prod, jwt("a", time.Hour))
	c.revoke(prod, user("alice"))
	end := t0().Add(20 * time.Hour)
	c.addNode("node-a", t0(), end, "a1", "a2")
	c.addNode("node-b", t0(), end, "b1")
	for range 3 {
		c.pass(10 * time.Second)
	}
	if got, want := c.shape(prod), "-1-0 collected, 1 jwt, 2 basic, 3 certificate"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	var refused []string
	for _, a := range c.audits("credential.revoked") {
		if strings.HasSuffix(a, "(failure)") {
			refused = append(refused, a)
		}
	}
	want := []string{
		`system control-1: revocation entry of Cluster prod-eu refused at the entry cap: certificate a2 of issuer "CN=Ruralz Control node CA"; reason: Node node-a was revoked (failure)`,
		`system control-1: revocation entry of Cluster prod-eu refused at the entry cap: certificate b1 of issuer "CN=Ruralz Control node CA"; reason: Node node-b was revoked (failure)`,
	}
	if !slices.Equal(refused, want) {
		t.Errorf("refusals = %q, want %q", refused, want)
	}
	if n := c.log.count("level=WARN", "entry cap"); n == 0 {
		t.Error("the refusal is not logged")
	}
	// They go in once there is room.
	c.limit = 10
	c.pass(10 * time.Second)
	if got, want := c.shape(prod), "-1-0 collected, 1 jwt, 2 basic, 3 certificate, 4 certificate, 5 certificate"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
}

func TestDamagedNodeRecords(t *testing.T) {
	c := newControl(t)
	c.work()
	end := t0().Add(20 * time.Hour)
	c.commit(controlstore.Put{Bucket: fleet.BucketNodes, Key: "node-a", Value: []byte("{")})
	c.addNode("node-b", t0(), end, "xyz", "b2")
	c.addNode("node-c", t0(), end, strings.Repeat("f", 60))
	c.addNode("node-d", t0(), end, "d1")
	for range 3 {
		c.pass(10 * time.Second)
	}
	if got, want := c.shape(prod), "-1-0 collected, 1 certificate, 2 certificate"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if n := c.log.count("read the revoked Nodes", "node-a", "node-b", "node-c"); n != 1 {
		t.Errorf("the damage was logged %d times, want once", n)
	}
}

func TestRevokedNodesWaitForTheCA(t *testing.T) {
	c := newControl(t)
	ca := c.ca
	c.o.NodeCA = func() (*x509.Certificate, error) { return nil, errors.New("the CA does not exist yet") }
	c.addNode("node-a", t0(), t0().Add(20*time.Hour), "a1")
	c.work()
	if got, want := c.shape(prod), "-1-0 collected"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	c.o.NodeCA = func() (*x509.Certificate, error) { return ca, nil }
	c.pass(time.Second)
	if got, want := c.shape(prod), "-1-0 collected, 1 certificate"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
}

func TestSignedAnewAfterARotation(t *testing.T) {
	c := newControl(t)
	c.work()
	c.revoke(prod, user("alice"))
	c.revoke(prod, kid("leaked"))
	c.newer(prod)
	n, detached := c.newNode(prod), c.newNode(prod)
	n.pull()
	detached.pull()
	before := c.audits("credential.revoked")
	old, next := c.active, newKey(t)
	c.activate(next)
	c.pass(time.Second)
	if got, want := c.shape(prod), "-1-0 collected, 1 basic, 2 key, 3 passkey, 4 collected"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	entries, env, _ := c.Since(prod, n.Sequence())
	if got, want := sequencesOf(t, entries, next), []int64{-1, 1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Errorf("a Node that holds the old entries gets %v, want %v", got, want)
	}
	if env.KeyID != next.id {
		t.Error("the mark is signed by the old key")
	}
	if c.Signs(old.id) {
		t.Error("the old key still signs an entry")
	}
	if got := c.audits("credential.revoked"); !slices.Equal(got, before) {
		t.Errorf("signing anew was audited: %q", got[len(before):])
	}
	if got, want := c.records(prod), []string{"2/", "2/", "2/", "2/", "2/"}; !equalPrefixes(got, want) {
		t.Errorf("records = %q, want only the second generation's", got)
	}
	// What an entry says stays.
	e, err := c.Get(fmt.Sprintf("%s.%d", prod, base()+1))
	if err != nil || e.Item != user("alice") || e.Reason != "leaked" || e.CreatedBy != operator().Actor || !e.CreatedAt.Equal(t0()) {
		t.Errorf("Get after signing anew = %+v, %v", e, err)
	}
	// A Node that trusts both keys takes the new ones; one whose anchor set
	// already dropped the old key asks for them.
	n.keys = public(old, next)
	n.pull()
	n.keys = public(next)
	if err := n.Apply(nil, env, n.keys); err != nil || n.Sequence() != base()+4 {
		t.Errorf("without the old key the Node holds the feed up to %d, %v", rel(n.Sequence()), err)
	}
	detached.keys = public(next)
	if err := detached.Apply(nil, env, detached.keys); err == nil {
		t.Error("a Node acknowledges a mark whose entries it cannot prove")
	}
	detached.pull()
	for name, n := range map[string]*node{"current": n, "detached": detached} {
		if !n.refuses(user("alice")) || !n.refuses(kid("leaked")) {
			t.Errorf("the %s Node accepts a revoked credential", name)
		}
	}
	// Nothing more is due.
	proposals := c.store.Proposals
	c.pass(time.Minute)
	if c.store.Proposals != proposals {
		t.Error("the feed was signed anew again")
	}
}

// equalPrefixes reports whether each text begins with its prefix.
func equalPrefixes(texts, prefixes []string) bool {
	return slices.EqualFunc(texts, prefixes, strings.HasPrefix)
}

func TestSignedAnewInANewEpoch(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 6 {
		c.revoke(prod, user(fmt.Sprint("u", i)))
	}
	n := c.newNode(prod)
	n.pull()
	restored := t0().Add(time.Hour)
	c.clk.Advance(time.Hour)
	c.openEpoch(restored)
	c.work()
	h := c.headOf(prod)
	if want := sequenceBase(nanos(restored)); h.Sequence != want || h.Horizon != want || h.Epoch != nanos(restored) || h.Leftover {
		t.Errorf("head = %+v, want the new epoch's base %d", h, want)
	}
	m := currentMark(t, c.Service, prod)
	if !m.StoreEpoch.Equal(restored) {
		t.Errorf("mark = %+v, want the new store epoch", m)
	}
	if entries, _, _ := c.Since(prod, n.Sequence()); len(entries) != 8 {
		t.Errorf("a Node of the earlier epoch gets %d entries, want the whole feed", len(entries))
	}
	n.pull()
	for i := range 6 {
		if !n.refuses(user(fmt.Sprint("u", i))) {
			t.Errorf("the Node accepts u%d after the restore", i)
		}
	}
	// The next entry goes on from there.
	if e := c.revoke(prod, user("later")); e.Sequence != sequenceBase(nanos(restored))+1 {
		t.Errorf("the next entry is at %d", e.Sequence)
	}
	n.pull()
}

func TestRestoredFeedCoversWhatNodesHold(t *testing.T) {
	// A Node held entries that the restored backup does not know.
	c := newControl(t)
	c.work()
	n := c.newNode(prod)
	for i := range 3 {
		c.revoke(prod, user(fmt.Sprint("lost", i)))
	}
	n.pull()
	restored := newControl(t)
	restored.activate(c.active)
	restored.clk.Advance(time.Hour)
	restored.openEpoch(t0().Add(time.Hour))
	restored.revoke(prod, user("again"))
	restored.work()
	n.from = restored.Service
	entries, _, _ := restored.Since(prod, n.Sequence())
	if len(entries) != len((*restored.feeds.Load())[prod].recs) {
		t.Errorf("the Node gets %d entries, want the whole feed", len(entries))
	}
	n.pull()
	if !n.refuses(user("again")) {
		t.Error("the Node accepts the entry made after the restore")
	}
}

func TestSignedAnewInSeveralProposals(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 60 {
		c.revoke(prod, user(fmt.Sprintf("u%02d", i)))
	}
	n := c.newNode(prod)
	n.pull()
	c.maxOps = 8000 // about ten entries
	next := newKey(t)
	c.activate(next)
	steps, served := 0, 0
	for c.keep.step(t.Context()) {
		if steps++; steps > 100 {
			t.Fatal("signing anew does not end")
		}
		if entries, _, ok := c.Since(prod, base()); !ok || len(entries) < 60 {
			t.Fatalf("step %d: Since = %d entries, %v", steps, len(entries), ok)
		}
		if c.headOf(prod).Generation == 1 {
			served++
		}
		switch steps {
		case 2:
			// Entries added, ended and outdated meanwhile are taken over.
			c.revoke(prod, kid("leaked"))
			c.revoke(prod, jwt("a", time.Hour))
			c.revoke(prod, jwt("a", 2*time.Hour))
		case 4:
			if err := c.Remove(t.Context(), operator(), fmt.Sprintf("%s.%d", prod, base()+61)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if steps < 6 || served < 4 {
		t.Errorf("it took %d steps, %d of them with the entries as they were", steps, served)
	}
	c.compare("signed anew in steps")
	f := (*c.feeds.Load())[prod]
	if len(f.signers) != 1 || f.signers[next.id] != len(f.recs) || c.headOf(prod).Leftover {
		t.Errorf("signers = %v of %d entries, head %+v", f.signers, len(f.recs), f.head)
	}
	for _, r := range c.records(prod) {
		if !strings.HasPrefix(r, "2/") {
			t.Fatalf("record %s is left of another generation", r)
		}
	}
	n.keys = public(next)
	n.pull()
	late := c.newNode(prod)
	late.pull()
	for name, n := range map[string]*node{"a Node that held the entries": n, "a later Node": late} {
		if !n.refuses(user("u00")) || !n.refuses(user("u59")) || !n.refuses(jwt("a", 0)) || n.refuses(kid("leaked")) {
			t.Errorf("%s does not hold the feed", name)
		}
	}
}

func TestSigningAnewSurvivesALeader(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 40 {
		c.revoke(prod, jwt(fmt.Sprintf("t%02d", i), time.Hour))
	}
	c.revoke(prod, user("alice"))
	c.maxOps = 8000
	next := newKey(t)
	c.activate(next)
	for range 2 {
		if !c.keep.step(t.Context()) {
			t.Fatal("signed anew at once")
		}
	}
	if h := c.headOf(prod); !h.Leftover || h.Generation != 1 {
		t.Fatalf("head = %+v, want a next generation begun", h)
	}
	// The next leader collected most entries before it began again: what the
	// last one copied of them must not come back.
	c.maxOps = maxOps
	c.term()
	c.keep.passed = c.clk.Now()
	c.activate(newKey(t))
	c.pass(2 * time.Hour)
	c.compare("signed anew by the next leader")
	if got := c.stateOf(prod); got.Entries != 1 || got.ByType[revocation.TypeBasic] != 1 {
		t.Errorf("state = %+v, want alice's entry alone", got)
	}
	n := c.newNode(prod)
	n.pull()
	if !n.refuses(user("alice")) {
		t.Error("a Node accepts the user")
	}
	if h := c.headOf(prod); h.Leftover {
		t.Errorf("head = %+v", h)
	}
}

func TestTheKeyChangesWhileSigningAnew(t *testing.T) {
	c := newControl(t)
	c.work()
	for i := range 40 {
		c.revoke(prod, user(fmt.Sprintf("u%02d", i)))
	}
	c.maxOps = 8000
	first, second := newKey(t), newKey(t)
	c.activate(first)
	for range 2 {
		if !c.keep.step(t.Context()) {
			t.Fatal("signed anew at once")
		}
	}
	c.activate(second)
	c.work()
	if f := (*c.feeds.Load())[prod]; f.signers[second.id] != len(f.recs) || c.Signs(first.id) {
		t.Errorf("signers = %v of %d entries, want the last key alone", f.signers, len(f.recs))
	}
	c.compare("signed anew twice")
	n := c.newNode(prod)
	n.pull()
	// Back to a key that signed everything: the copy begun is dropped.
	c.activate(first)
	if !c.keep.step(t.Context()) {
		t.Fatal("signed anew at once")
	}
	c.activate(second)
	c.work()
	if h := c.headOf(prod); h.Leftover {
		t.Errorf("head = %+v, want no leftovers", h)
	}
	for _, r := range c.records(prod) {
		if !strings.HasPrefix(r, fmt.Sprint(c.headOf(prod).Generation)+"/") {
			t.Fatalf("record %s is left of another generation", r)
		}
	}
	n.pull()
}

func TestLeaderWithoutAKey(t *testing.T) {
	c := newControl(t)
	c.seal(errSealed())
	for range 3 {
		c.pass(10 * time.Second)
	}
	if _, _, ok := c.Since(prod, 0); ok {
		t.Error("a feed began without a key")
	}
	if n := c.log.count("begin the feed", "RZ-CP-014", prod); n != 1 {
		t.Errorf("the failure was logged %d times, want once", n)
	}
	c.seal(nil)
	c.pass(10 * time.Second)
	if _, _, ok := c.Since(prod, 0); !ok {
		t.Error("the feed did not begin once the key was back")
	}
}

func TestBeforeAnAnchorSet(t *testing.T) {
	c := newControl(t)
	empty := newControl(t)
	empty.store = storeWithoutEpoch(empty)
	s := empty.replica(empty.store)
	empty.Service, empty.active = s, c.active
	empty.term()
	empty.addCluster(prod, env)
	empty.work()
	if _, _, ok := empty.Since(prod, 0); ok {
		t.Error("a feed began before an anchor set was accepted")
	}
	if _, _, err := empty.Create(t.Context(), operator(), prod, itemJSON(t, user("alice")), "x"); code(err) != "RZ-CP-014" {
		t.Errorf("Create = %v, want RZ-CP-014", err)
	}
	empty.openEpoch(t0())
	empty.pass(time.Second)
	if _, _, ok := empty.Since(prod, 0); !ok {
		t.Error("the feed did not begin with the anchor set")
	}
}

func TestDeletedCluster(t *testing.T) {
	c := newControl(t)
	c.work()
	c.revoke(prod, user("alice"))
	c.revoke(prod, jwt("a", time.Hour))
	n := c.newNode(prod)
	n.pull()
	c.deleteCluster(prod)
	c.pass(2 * time.Hour)
	if got, want := c.shape(prod), "-1-0 collected, 1 basic, 2 collected"; got != want {
		t.Errorf("feed = %s, want %s", got, want)
	}
	if _, _, err := c.Create(t.Context(), operator(), prod, itemJSON(t, user("bob")), "x"); code(err) != "not found" {
		t.Errorf("Create in a deleted Cluster = %v, want not found", err)
	}
	if err := c.signMarks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if m := currentMark(t, c.Service, prod); !m.IssueTime.Equal(c.clk.Now()) {
		t.Errorf("the deleted Cluster's Nodes get no mark any longer: %+v", m)
	}
	// Defined again it goes on.
	c.addCluster(prod, env)
	c.pass(time.Second)
	if e := c.revoke(prod, user("bob")); e.Sequence != base()+3 {
		t.Errorf("the next entry is at %d, want 3", rel(e.Sequence))
	}
	n.pull()
}

func TestLead(t *testing.T) {
	c := newControl(t)
	ctx, cancel := context.WithCancel(t.Context())
	ran, led := make(chan struct{}), make(chan struct{})
	go func() { defer close(ran); c.Run(ctx) }()
	term, end := context.WithCancel(ctx)
	go func() { defer close(led); c.Lead(term) }()
	eventually(t, "the feed of prod", func() bool { _, _, ok := c.Since(prod, 0); return ok })
	c.revoke(prod, user("alice"))
	eventually(t, "the leader's gauge", func() bool { c.clk.Advance(time.Second); return c.entries.Load() == 1 })
	c.addNode("node-a", t0(), t0().Add(20*time.Hour), "a1")
	eventually(t, "the certificate's entry", func() bool { c.clk.Advance(time.Second); return c.stateOf(prod).Entries == 2 })
	at := c.clk.Now()
	eventually(t, "a later mark", func() bool {
		c.clk.Advance(time.Second)
		return currentMark(t, c.Service, prod).IssueTime.After(at)
	})
	end()
	<-led
	if c.entries.Load() != 0 || c.leading.Load() {
		t.Errorf("after the term the gauge is %d", c.entries.Load())
	}
	cancel()
	<-ran
}
