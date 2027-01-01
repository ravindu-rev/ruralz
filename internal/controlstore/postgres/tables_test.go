// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// rig is a database for the cases of testTables, and what its replicas share.
type rig struct {
	t *testing.T
	// open returns what one more replica does in the database, whose binary
	// knows the schema versions up to newest, which is 1 or 2.
	open func(newest int) tables
	// pass lets d pass by the database's clock, and back sets that back by d.
	pass, back func(d time.Duration)
	// clk is the clock by which the replicas wait.
	clk *clocktest.Fake
}

// TestMemoryTables holds the tables in memory, on which the tests of the
// driver's rules run, to what PostgreSQL does (TestDatabaseTables).
func TestMemoryTables(t *testing.T) {
	testTables(t, func(t *testing.T) *rig {
		clk := clocktest.New(testStart)
		m := newMemory(clk)
		return &rig{
			t: t, clk: clk, pass: clk.Advance, back: func(d time.Duration) { m.turn(-d) },
			open: func(newest int) tables { return &access{m: m, newest: newest} },
		}
	})
}

// testTables checks what the rules of the driver rely on in the tables, each
// case on an empty database of fresh.
func testTables(t *testing.T, fresh func(t *testing.T) *rig) {
	for _, tc := range []struct {
		name string
		run  func(r *rig)
	}{
		{"deployment", (*rig).testDeployment},
		{"deployment of several at one moment", (*rig).testOneDeployment},
		{"newer schema", (*rig).testNewerSchema},
		{"migration", (*rig).testMigration},
		{"lease", (*rig).testLease},
		{"lease of an own process", (*rig).testOwnLease},
		{"reserved lease", (*rig).testReservedLease},
		{"lease that outlived its time", (*rig).testOutlivedLease},
		{"log", (*rig).testLog},
		{"log in batches", (*rig).testLogBatches},
		{"log of a deposed leader", (*rig).testDeposed},
		{"settled commit", (*rig).testSettled},
		{"trace", (*rig).testTrace},
		{"snapshot", (*rig).testSnapshot},
		{"entries behind a snapshot", (*rig).testKeptEntries},
		{"content", (*rig).testContent},
		{"content that nothing references", (*rig).testSweptContent},
		{"restored deployment", (*rig).testRestored},
		{"letters", (*rig).testLetters},
		{"removed letters", (*rig).testRemovedLetters},
	} {
		t.Run(tc.name, func(t *testing.T) { tc.run(fresh(t)) })
	}
}

// suiteLease is how long a lease lasts here: longer than any case takes.
const suiteLease = time.Hour

// givenWhole reports whether the lease l was given its whole time. A server
// reads its clock for the end of a lease a moment after it did for the start.
func givenWhole(l leaseRow) bool { return l.For >= suiteLease && l.For < suiteLease+time.Minute }

// fellow is a replica of these cases: what it does in the database, and what
// it knows of the log.
type fellow struct {
	tables
	r    *rig
	id   controlstore.ServerID
	head position
	// l is its lease, once it took one, and termID the ID of its term.
	l      lease
	termID string
	terms  int
}

// fellow returns the replica id, whose process is its first.
func (r *rig) fellow(id controlstore.ServerID) *fellow {
	r.t.Helper()
	f := &fellow{tables: r.open(1), r: r, id: id}
	store, err := f.setUp(r.t.Context(), "the deployment")
	if err != nil {
		r.t.Fatalf("setUp of %s: %v", id, err)
	}
	f.head.Digest = chainStart(store)
	return f
}

// claim returns the replica's claim of the lease.
func (f *fellow) claim() claim {
	f.terms++
	return claim{
		ID: f.id, Address: address(f.id), Process: "process of " + string(f.id), Key: "key of " + string(f.id),
		TermID: fmt.Sprintf("term %d of %s", f.terms, f.id), Applied: f.head, For: suiteLease,
	}
}

// try claims the lease with c, and returns the term, 0 when it did not get it.
func (f *fellow) try(c claim) uint64 {
	f.r.t.Helper()
	term, err := f.take(f.r.t.Context(), c)
	if err != nil {
		f.r.t.Fatalf("take of %s: %v", f.id, err)
	}
	if term != 0 {
		f.l, f.termID = lease{Process: c.Process, Term: term, Head: c.Applied, For: suiteLease}, c.TermID
	}
	return term
}

// lead takes the lease, which it has to get as the term want.
func (f *fellow) lead(want uint64) {
	f.r.t.Helper()
	if got := f.try(f.claim()); got != want {
		f.r.t.Fatalf("%s took the term %d, want %d", f.id, got, want)
	}
}

// entries returns entries of the replica's term that hold data.
func (f *fellow) entries(data ...string) []entry {
	out, at := make([]entry, len(data)), f.l.Head
	for i, text := range data {
		out[i] = at.next(f.l.Term, f.termID, kindCommand, []byte(text))
		at = out[i].at()
	}
	return out
}

// write appends entries that hold data, and reports whether it could.
func (f *fellow) write(data ...string) bool {
	f.r.t.Helper()
	es := f.entries(data...)
	ok, err := f.append(f.r.t.Context(), f.l, es, 0)
	if err != nil {
		f.r.t.Fatalf("append of %s: %v", f.id, err)
	}
	if ok {
		f.l.Head = es[len(es)-1].at()
		f.head = f.l.Head
	}
	return ok
}

// see observes the log after an index.
func (f *fellow) see(after uint64) observation {
	f.r.t.Helper()
	o, err := f.observe(f.r.t.Context(), after)
	if err != nil {
		f.r.t.Fatalf("observe of %s: %v", f.id, err)
	}
	return o
}

// texts returns what entries hold.
func texts(es []entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = string(e.Data)
	}
	return out
}

// wantHaltFor checks that err is a halt for reason.
func wantHaltFor(t *testing.T, call string, err error, reason string) {
	t.Helper()
	var h *controlstore.HaltError
	if !errors.As(err, &h) || h.Reason != reason {
		t.Errorf("%s = %v, want a halt for %q", call, err, reason)
	}
}

// testDeployment: nobody begins a deployment without a name for it, the first
// replica that has one does, and every other one finds that.
func (r *rig) testDeployment() {
	t, a, b := r.t, r.open(1), r.open(1)
	if id, err := a.setUp(t.Context(), ""); !errors.Is(err, errNoDeployment) {
		t.Errorf("setUp of an empty database = %q, %v, want errNoDeployment", id, err)
	}
	if _, err := a.observe(t.Context(), 0); !errors.Is(err, errNoDeployment) {
		t.Errorf("observe of an empty database = %v, want errNoDeployment", err)
	}
	if _, err := a.trace(t.Context(), 1); !errors.Is(err, errNoDeployment) {
		t.Errorf("trace of an empty database = %v, want errNoDeployment", err)
	}
	for _, tc := range []struct {
		who       string
		at        tables
		newStore  string
		wantStore string
	}{{"the first", a, "one", "one"}, {"the second", b, "two", "one"}, {"one that knows a deployment", b, "", "one"}} {
		if id, err := tc.at.setUp(t.Context(), tc.newStore); err != nil || id != tc.wantStore {
			t.Errorf("setUp of %s = %q, %v, want %q", tc.who, id, err, tc.wantStore)
		}
	}
	got, err := b.observe(t.Context(), 0)
	if want := (observation{StoreID: "one", Head: position{Digest: chainStart("one")}}); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("observe of a new deployment = %+v, %v, want %+v", got, err, want)
	}
}

// testOneDeployment: of several replicas that start on an empty database at
// one moment, one begins the deployment.
func (r *rig) testOneDeployment() {
	const replicas = 4
	stores := make([]string, replicas)
	errs := make([]error, replicas)
	var wg sync.WaitGroup
	for i := range replicas {
		at := r.open(1)
		wg.Go(func() {
			for stores[i] == "" && r.t.Context().Err() == nil {
				stores[i], errs[i] = at.setUp(r.t.Context(), fmt.Sprintf("store %d", i))
			}
		})
	}
	wg.Wait()
	for i := range replicas {
		if errs[i] != nil || stores[i] != stores[0] {
			r.t.Errorf("replica %d found deployment %q, %v, and replica 0 %q", i, stores[i], errs[i], stores[0])
		}
	}
}

// testNewerSchema: a binary halts on a schema version above its own.
func (r *rig) testNewerSchema() {
	newer, older := r.open(2), r.open(1)
	if _, err := newer.setUp(r.t.Context(), "one"); err != nil {
		r.t.Fatalf("setUp: %v", err)
	}
	if _, err := newer.observe(r.t.Context(), 0); err != nil {
		r.t.Errorf("observe of the newer binary: %v", err)
	}
	_, err := older.setUp(r.t.Context(), "two")
	wantHaltFor(r.t, "setUp of the older binary", err, controlstore.HaltVersion)
	_, err = older.observe(r.t.Context(), 0)
	wantHaltFor(r.t, "observe of the older binary", err, controlstore.HaltVersion)
}

// testMigration: the schema moves with the entry that needs it, and stays when
// that is not written.
func (r *rig) testMigration() {
	t, f := r.t, r.fellow("a")
	newer := r.open(2)
	if _, err := newer.setUp(t.Context(), ""); err != nil {
		t.Fatalf("setUp of a newer binary on the schema before: %v", err)
	}
	f.lead(1)
	es := f.entries("finalize")
	old := f.l
	old.Term--
	if ok, err := newer.append(t.Context(), old, es, 2); ok || err != nil {
		t.Errorf("append without the lease = %v, %v, want false", ok, err)
	}
	if o := f.see(0); len(o.Entries) != 0 {
		t.Errorf("the log holds %d entries, want none", len(o.Entries))
	}
	if ok, err := newer.append(t.Context(), f.l, es, 2); !ok || err != nil {
		t.Fatalf("append = %v, %v, want true", ok, err)
	}
	_, err := f.observe(t.Context(), 0)
	wantHaltFor(t, "observe of the older binary", err, controlstore.HaltVersion)
	o, err := newer.observe(t.Context(), 0)
	if err != nil || !slices.Equal(texts(o.Entries), []string{"finalize"}) {
		t.Errorf("observe of the newer binary = %q, %v", texts(o.Entries), err)
	}
	// The next one that needs the same version finds it there.
	f.l.Head = es[0].at()
	if ok, err := newer.append(t.Context(), f.l, f.entries("again"), 2); !ok || err != nil {
		t.Errorf("append in the newer schema = %v, %v, want true", ok, err)
	}
}

// testLease: one replica holds the lease, until it gives it up or does not
// renew it in time.
func (r *rig) testLease() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	a.lead(1)
	l := b.see(0).Lease
	if l.Term != 1 || l.Holder != "a" || l.Address != address("a") || l.Process != "process of a" || l.Key != "key of a" {
		t.Errorf("the lease is %+v", l)
	}
	if l.Left > suiteLease || l.Left < suiteLease/2 || l.Age < 0 || l.Age > suiteLease/2 {
		t.Errorf("the lease of %s was renewed %s ago and lasts %s", suiteLease, l.Age, l.Left)
	}
	if got := b.try(b.claim()); got != 0 {
		t.Errorf("b took the term %d while a holds the lease", got)
	}
	r.pass(suiteLease * 3 / 4)
	if l := b.see(0).Lease; l.Left > suiteLease/4 || l.Age < suiteLease*3/4 {
		t.Errorf("after three quarters of the lease, it was renewed %s ago and lasts %s", l.Age, l.Left)
	}
	if ok, err := a.renew(t.Context(), a.l); !ok || err != nil {
		t.Errorf("renew = %v, %v, want true", ok, err)
	}
	if l := b.see(0).Lease; l.Term != 1 || l.Left < suiteLease/2 {
		t.Errorf("after the renewal the lease is %+v", l)
	}
	for name, l := range map[string]lease{
		"another process": {Process: "process of b", Term: 1, Head: a.head, For: suiteLease},
		"another term":    {Process: "process of a", Term: 2, Head: a.head, For: suiteLease},
		"another index":   {Process: "process of a", Term: 1, Head: position{Index: 1, Digest: a.head.Digest}, For: suiteLease},
		"another digest":  {Process: "process of a", Term: 1, Head: position{Digest: chainStart("another")}, For: suiteLease},
	} {
		if ok, err := b.renew(t.Context(), l); ok || err != nil {
			t.Errorf("renew of %s = %v, %v, want false", name, ok, err)
		}
	}
	r.pass(suiteLease + time.Second)
	if ok, err := a.renew(t.Context(), a.l); ok || err != nil {
		t.Errorf("renew of an expired lease = %v, %v, want false", ok, err)
	}
	if l := b.see(0).Lease; l.Left > 0 || l.Holder != "a" {
		t.Errorf("an expired lease is %+v", l)
	}
	// A replica that did not apply the whole log does not get it, and the term
	// is above everyone that the replica knows.
	c := b.claim()
	c.Applied = position{Index: 1, Digest: chainStart("another")}
	if got := b.try(c); got != 0 {
		t.Errorf("b took the term %d without the end of the log", got)
	}
	c = b.claim()
	c.Above = 41
	if got := b.try(c); got != 42 {
		t.Errorf("b took the term %d, want the one after 41", got)
	}
	// Who lost the lease cannot give it up.
	if err := a.release(t.Context(), a.l, "", 0); err != nil {
		t.Errorf("release of a lost lease: %v", err)
	}
	if l := a.see(0).Lease; l.Holder != "b" {
		t.Errorf("after the release of another term, the lease is %+v", l)
	}
	if err := b.release(t.Context(), b.l, "", 0); err != nil {
		t.Errorf("release: %v", err)
	}
	if l := a.see(0).Lease; l.Term != 42 || l.Holder != "" || l.Address != "" || l.Process != "" || l.Key != "" || l.Left > 0 {
		t.Errorf("a lease that was given up is %+v", l)
	}
	a.lead(43)
}

// testOwnLease: a process takes its own lease again at any time, and the
// replica that was it before only where no other process can be it.
func (r *rig) testOwnLease() {
	a := r.fellow("a")
	a.lead(1)
	a.lead(2)
	c := a.claim()
	c.Process = "next process of a"
	if got := a.try(c); got != 0 {
		r.t.Errorf("another process with the server ID took the term %d", got)
	}
	c.Own = true
	if got := a.try(c); got != 3 {
		r.t.Errorf("the only process with the server ID took the term %d, want 3", got)
	}
	b := r.fellow("b")
	c = b.claim()
	c.Own = true
	if got := b.try(c); got != 0 {
		r.t.Errorf("another replica took the term %d", got)
	}
}

// testReservedLease: a lease that is handed over goes to its successor alone,
// for a while.
func (r *rig) testReservedLease() {
	t, a, b, c := r.t, r.fellow("a"), r.fellow("b"), r.fellow("c")
	a.lead(1)
	if err := a.release(t.Context(), a.l, "c", suiteLease); err != nil {
		t.Fatalf("release: %v", err)
	}
	if l := b.see(0).Lease; l.Successor != "c" || l.SuccessorLeft <= suiteLease/2 || l.SuccessorLeft > suiteLease {
		t.Errorf("a lease reserved for c is %+v", l)
	}
	if got := b.try(b.claim()); got != 0 {
		t.Errorf("b took the term %d, reserved for c", got)
	}
	c.lead(2)
	if l := b.see(0).Lease; l.Holder != "c" || l.Successor != "" || l.SuccessorLeft != 0 {
		t.Errorf("the lease that c took is %+v", l)
	}
	if err := c.release(t.Context(), c.l, "a", suiteLease); err != nil {
		t.Fatalf("release: %v", err)
	}
	r.pass(suiteLease + time.Second)
	if l := b.see(0).Lease; l.Successor != "" || l.SuccessorLeft != 0 {
		t.Errorf("after its time, the lease reserved for a is %+v", l)
	}
	b.lead(3)
}

// testOutlivedLease: every change of the lease counts as a renewal, and a
// replica that names the last one gets the lease, or one that is kept for
// another replica, however long the database's clock has it last.
func (r *rig) testOutlivedLease() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	if l := b.see(0).Lease; l.Renewals != 0 || l.For != 0 {
		t.Errorf("a lease that nobody ever took is %+v", l)
	}
	a.lead(1)
	r.back(3 * suiteLease)
	if l := b.see(0).Lease; l.Renewals != 1 || !givenWhole(l) || l.Left <= 3*suiteLease || l.Age > -2*suiteLease {
		t.Errorf("after the clock was set back, the lease is %+v", l)
	}
	outlived := func(f *fellow, renewals int64) uint64 {
		t.Helper()
		c := f.claim()
		c.Outlived = renewals
		return f.try(c)
	}
	if got := b.try(b.claim()); got != 0 {
		t.Errorf("b took the term %d of a lease that did not expire", got)
	}
	if ok, err := a.renew(t.Context(), a.l); !ok || err != nil {
		t.Errorf("renew after the clock was set back = %v, %v, want true", ok, err)
	}
	if l := b.see(0).Lease; l.Renewals != 2 || l.Left > suiteLease || l.Age < 0 {
		t.Errorf("after a renewal by the clock that was set back, the lease is %+v", l)
	}
	if got := outlived(b, 1); got != 0 {
		t.Errorf("b took the term %d of a lease that was renewed since", got)
	}
	a.write("one")
	b.head = a.head
	if got := outlived(b, 2); got != 0 {
		t.Errorf("b took the term %d of a lease that an entry renewed since", got)
	}
	if got := outlived(b, 3); got != 2 {
		t.Errorf("b took the term %d of a lease that outlived its time, want 2", got)
	}
	if term, _, err := b.settle(t.Context(), b.l, "settled"); term != 3 || err != nil {
		t.Fatalf("settle = term %d, %v, want 3", term, err)
	}
	b.l.Term = 3
	if err := b.release(t.Context(), b.l, "c", suiteLease); err != nil {
		t.Fatalf("release: %v", err)
	}
	r.back(3 * suiteLease)
	l := a.see(0).Lease
	if l.Renewals != 6 || !givenWhole(l) || l.Successor != "c" || l.SuccessorLeft <= 3*suiteLease {
		t.Errorf("the lease that is kept for c is %+v", l)
	}
	if got := outlived(a, 5); got != 0 {
		t.Errorf("a took the term %d of a lease that was given up since", got)
	}
	if got := outlived(a, 6); got != 4 {
		t.Errorf("a took the term %d of a lease that c left for its whole time, want 4", got)
	}
}

// testLog: the log holds what was appended, as it was, and an append extends
// the lease.
func (r *rig) testLog() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	a.lead(1)
	r.pass(suiteLease * 3 / 4)
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	first := a.entries("one", "", string(all))
	first[1].Kind = kindMembers
	first[1].Digest = chained(first[0].Digest, first[1])
	first[2].Digest = chained(first[1].Digest, first[2])
	if ok, err := a.append(t.Context(), a.l, first, 0); !ok || err != nil {
		t.Fatalf("append = %v, %v, want true", ok, err)
	}
	o := b.see(0)
	if o.Head != first[2].at() || o.Lease.Left < suiteLease/2 {
		t.Errorf("after an append the log ends at %+v and the lease lasts %s", o.Head, o.Lease.Left)
	}
	if len(o.Entries) != 3 {
		t.Fatalf("the log holds %d entries, want 3", len(o.Entries))
	}
	for i, e := range o.Entries {
		want := first[i]
		if e.Index != want.Index || e.Term != want.Term || e.TermID != want.TermID || e.Kind != want.Kind || e.Digest != want.Digest || !bytes.Equal(e.Data, want.Data) {
			t.Errorf("entry %d = %+v, want %+v", i+1, e, want)
		}
	}
	a.l.Head = first[2].at()
	if !a.write("four") {
		t.Errorf("append after the first one = false, want true")
	}
	if o := b.see(3); !slices.Equal(texts(o.Entries), []string{"four"}) || o.Head != a.head {
		t.Errorf("after entry 3 the log holds %q and ends at %+v", texts(o.Entries), o.Head)
	}
	if o := b.see(4); len(o.Entries) != 0 {
		t.Errorf("after its last entry the log holds %q", texts(o.Entries))
	}
}

// testLogBatches: one look reads a bounded part of the log, and always at
// least one entry.
func (r *rig) testLogBatches() {
	a := r.fellow("a")
	a.lead(1)
	many := make([]string, observedEntries+3)
	for i := range many {
		many[i] = fmt.Sprintf("entry %d", i+1)
	}
	a.write(many...)
	if got := texts(a.see(0).Entries); !slices.Equal(got, many[:observedEntries]) {
		r.t.Errorf("the first look read %d entries, want the first %d", len(got), observedEntries)
	}
	if got := texts(a.see(observedEntries).Entries); !slices.Equal(got, many[observedEntries:]) {
		r.t.Errorf("the second look read %q", got)
	}
	from := a.head.Index
	big := strings.Repeat("x", controlstore.MaxEntryBytes)
	for range observedBytes/controlstore.MaxEntryBytes + 1 {
		a.write(big)
	}
	if got := len(a.see(from).Entries); got != observedBytes/controlstore.MaxEntryBytes {
		r.t.Errorf("one look read %d entries of %d bytes, want %d", got, len(big), observedBytes/controlstore.MaxEntryBytes)
	}
	from = a.head.Index
	a.write(strings.Repeat("y", observedBytes+1))
	a.write("after it")
	if got := a.see(from).Entries; len(got) != 1 || len(got[0].Data) != observedBytes+1 {
		r.t.Errorf("one look read %d entries, want the one that is above the bound", len(got))
	}
}

// testDeposed: nothing of a leader that lost the lease commits, nor anything
// that does not follow the end of the log.
func (r *rig) testDeposed() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	a.lead(1)
	if !a.write("one") {
		t.Fatalf("append of the leader = false")
	}
	other := *a
	other.l.Head = position{Index: 1, Digest: chainStart("another")}
	if other.write("on another end") {
		t.Errorf("an append after another entry than the last one went through")
	}
	r.pass(suiteLease + time.Second)
	if a.write("expired") {
		t.Errorf("an append under an expired lease went through")
	}
	b.head = a.head
	b.lead(2)
	if a.write("deposed") {
		t.Errorf("an append of a leader that lost the lease went through")
	}
	if !b.write("two") {
		t.Errorf("an append of the next leader did not go through")
	}
	if o := a.see(0); !slices.Equal(texts(o.Entries), []string{"one", "two"}) || o.Head != b.head {
		t.Errorf("the log holds %q and ends at %+v, want one and two and %+v", texts(o.Entries), o.Head, b.head)
	}
}

// testSettled: a leader that settles a broken commit gets a new term, learns
// where the log ends, and nothing of its term before commits any more.
func (r *rig) testSettled() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	a.lead(1)
	a.write("one")
	r.pass(suiteLease + time.Second)
	term, head, err := a.settle(t.Context(), a.l, "settled")
	if err != nil || term != 2 || head != a.head {
		t.Fatalf("settle = %d, %+v, %v, want 2 and %+v", term, head, err, a.head)
	}
	if a.write("under way") {
		t.Errorf("an append of the term before went through")
	}
	a.l.Term, a.termID = term, "settled"
	if !a.write("two") {
		t.Errorf("an append of the new term did not go through")
	}
	if tr, err := b.trace(t.Context(), 2); err != nil || tr.TermID != "settled" {
		t.Errorf("trace of entry 2 = %+v, %v, want the term that settled", tr, err)
	}
	term, head, err = b.settle(t.Context(), lease{Process: "process of b", Term: 2, Head: b.head, For: suiteLease}, "not its")
	if err != nil || term != 0 || head != (position{}) {
		t.Errorf("settle of a process without the lease = %d, %+v, %v, want 0", term, head, err)
	}
}

// testTrace: the database says what the log holds at an index, and which term
// wrote it, as long as it knows.
func (r *rig) testTrace() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	// The first term writes nothing, and the third one neither.
	a.lead(1)
	a.lead(2)
	a.write("one", "two", "three")
	a.lead(3)
	a.lead(4)
	a.write("four", "five")
	all := b.see(0).Entries
	four := snapshotRow{At: all[3].at(), Term: 4, TermID: a.termID}
	if _, err := a.saveSnapshot(t.Context(), four, strings.NewReader("state"), keep{}); err != nil {
		t.Fatalf("saveSnapshot: %v", err)
	}
	if got := texts(b.see(0).Entries); !slices.Equal(got, []string{"five"}) {
		t.Fatalf("behind the snapshot the log holds %q, want five alone", got)
	}
	for _, tc := range []struct {
		index uint64
		want  trace
	}{
		{0, trace{Head: a.head}},
		{2, trace{Head: a.head, TermID: all[1].TermID}},
		{4, trace{Head: a.head, Digest: all[3].Digest, Known: true, TermID: a.termID}},
		{5, trace{Head: a.head, Digest: a.head.Digest, Known: true, TermID: a.termID}},
		{6, trace{Head: a.head}},
	} {
		if got, err := b.trace(t.Context(), tc.index); err != nil || got != tc.want {
			t.Errorf("trace of %d = %+v, %v, want %+v", tc.index, got, err, tc.want)
		}
	}
	// A term that wrote nothing leaves nothing behind.
	a.lead(5)
	a.lead(6)
	a.write("six")
	if got, err := b.trace(t.Context(), 6); err != nil || got.TermID != a.termID {
		t.Errorf("trace of 6 = %+v, %v, want the term %q", got, err, a.termID)
	}
}

// saved is a snapshot as snapshot returns it.
type saved struct {
	row  snapshotRow
	body string
}

// snapshotOf returns the newest snapshot, as f reads it, or nil.
func (r *rig) snapshotOf(f *fellow) *saved {
	r.t.Helper()
	var s saved
	found, err := f.snapshot(r.t.Context(), func(row snapshotRow, body io.Reader) error {
		b, err := io.ReadAll(body)
		s = saved{row: row, body: string(b)}
		return err
	})
	switch {
	case err != nil:
		r.t.Fatalf("snapshot: %v", err)
	case !found:
		return nil
	}
	return &s
}

// testSnapshot: the database holds the newest snapshot, whole.
func (r *rig) testSnapshot() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	if s := r.snapshotOf(b); s != nil {
		t.Errorf("a new deployment has the snapshot %+v", s.row)
	}
	a.lead(1)
	a.write("one", "two", "three", "four")
	all := b.see(0).Entries
	stay := keep{Entries: 100, Bytes: 1 << 20}
	save := func(e entry, body io.Reader) (uint64, error) {
		return a.saveSnapshot(t.Context(), snapshotRow{At: e.at(), Term: e.Term, TermID: e.TermID}, body, stay)
	}
	var want *saved
	for i, size := range []int{2*chunkBytes + 17, chunkBytes, 0, 5} {
		body := strings.Repeat(string(rune('a'+i)), size)
		if got, err := save(all[i], strings.NewReader(body)); err != nil || got != all[i].Index {
			t.Fatalf("saveSnapshot at %d = %d, %v", all[i].Index, got, err)
		}
		want = &saved{row: snapshotRow{At: all[i].at(), Term: all[i].Term, TermID: all[i].TermID}, body: body}
		if got := r.snapshotOf(b); got == nil || *got != *want {
			t.Errorf("the snapshot of %d bytes at %d comes back otherwise", size, all[i].Index)
		}
		if got := b.see(0).Snapshot; got != all[i].Index {
			t.Errorf("observe knows the snapshot %d, want %d", got, all[i].Index)
		}
	}
	// Neither an older one, nor one of another history, nor half of one
	// changes what is there.
	a.write("five")
	five := b.see(4).Entries[0]
	if got, err := save(all[1], strings.NewReader("older")); err != nil || got != 4 {
		t.Errorf("saveSnapshot of an older one = %d, %v, want the newest, 4", got, err)
	}
	strange := five
	strange.Digest = chainStart("another")
	if got, err := save(strange, strings.NewReader("strange")); err != nil || got != 0 {
		t.Errorf("saveSnapshot of another history = %d, %v, want 0", got, err)
	}
	broken := errors.New("the state cannot be read")
	if got, err := save(five, io.MultiReader(strings.NewReader(strings.Repeat("z", chunkBytes+1)), failingReader{broken})); !errors.Is(err, broken) {
		t.Errorf("saveSnapshot of a broken one = %d, %v, want its error", got, err)
	}
	if got := r.snapshotOf(b); got == nil || *got != *want {
		t.Errorf("the newest snapshot changed")
	}
	if got := texts(b.see(0).Entries); len(got) != 5 {
		t.Errorf("the log holds %q, want every entry", got)
	}
	// What fn says of a snapshot is what the caller learns.
	if _, err := b.snapshot(t.Context(), func(snapshotRow, io.Reader) error { return broken }); !errors.Is(err, broken) {
		t.Errorf("snapshot whose reader fails = %v, want its error", err)
	}
}

// failingReader fails.
type failingReader struct{ err error }

// Read implements io.Reader.
func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// testKeptEntries: behind a snapshot, the log keeps as many entries as asked,
// and every one after it.
func (r *rig) testKeptEntries() {
	t, a := r.t, r.fellow("a")
	a.lead(1)
	a.write("1234567890", "2234567890", "3234567890", "4234567890", "5234567890", "6234567890", "7234567890", "8234567890", "9234567890")
	all := a.see(0).Entries
	row := snapshotRow{At: all[6].at(), Term: 1, TermID: a.termID}
	for _, tc := range []struct {
		name  string
		k     keep
		first uint64
	}{
		{"every one", keep{Entries: 7, Bytes: 70}, 1},
		{"six entries", keep{Entries: 6, Bytes: 1000}, 2},
		{"no more bytes than five have", keep{Entries: 100, Bytes: 59}, 3},
		{"none up to the fourth", keep{After: 4, Entries: 100, Bytes: 1000}, 5},
		{"none that the snapshot has", keep{}, 8},
		{"none that the snapshot has, and every later one", keep{After: 9}, 8},
	} {
		if _, err := a.saveSnapshot(t.Context(), row, strings.NewReader("state"), tc.k); err != nil {
			t.Fatalf("saveSnapshot that keeps %s: %v", tc.name, err)
		}
		if got := a.see(0).Entries; len(got) == 0 || got[0].Index != tc.first || got[len(got)-1].Index != 9 {
			t.Errorf("a snapshot that keeps %s left %q, want those from %d on", tc.name, texts(got), tc.first)
		}
	}
}

// testContent: an object comes back as it was stored, whatever its size.
func (r *rig) testContent() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	for _, size := range []int{0, 1, chunkBytes, 2*chunkBytes + 1} {
		want := object(controlstore.KindRevision, strings.Repeat("x", size))
		d := controlstore.Sum(want.Data)
		if _, err := b.content(t.Context(), d); !errors.Is(err, controlstore.ErrNotFound) {
			t.Errorf("content of an unknown object = %v, want ErrNotFound", err)
		}
		for range 2 {
			if err := a.putContent(t.Context(), d, want); err != nil {
				t.Fatalf("putContent of %d bytes: %v", size, err)
			}
		}
		got, err := b.content(t.Context(), d)
		if err != nil || got.Kind != want.Kind || got.Format != want.Format || !bytes.Equal(got.Data, want.Data) {
			t.Errorf("an object of %d bytes comes back as %s of %q with %d bytes, %v", size, got.Kind, got.Format, len(got.Data), err)
		}
	}
}

// testSweptContent: an object goes once nothing referenced it for the whole
// grace, as far as the sweeps saw, and not when somebody stored it again.
func (r *rig) testSweptContent() {
	t, a := r.t, r.fellow("a")
	const grace = time.Hour
	kept, lost := object(controlstore.KindRevision, "referenced"), object(controlstore.KindRevision, "forgotten")
	dk, dl := controlstore.Sum(kept.Data), controlstore.Sum(lost.Data)
	put := func(o controlstore.Object) {
		t.Helper()
		if err := a.putContent(t.Context(), controlstore.Sum(o.Data), o); err != nil {
			t.Fatalf("putContent: %v", err)
		}
	}
	sweep := func(want int, referenced ...controlstore.Digest) {
		t.Helper()
		if got, err := a.sweepContent(t.Context(), referenced, grace); err != nil || got != want {
			t.Errorf("sweepContent = %d, %v, want %d", got, err, want)
		}
	}
	put(kept)
	put(lost)
	r.pass(2 * grace)
	sweep(0, dk) // The first sweep that misses it.
	r.pass(grace - time.Second)
	sweep(0, dk)
	put(lost) // Stored again, so it counts as referenced.
	r.pass(2 * time.Second)
	sweep(0, dk)
	r.pass(grace - time.Second)
	sweep(0, dk, dl) // Referenced again.
	r.pass(grace + time.Second)
	sweep(0, dk)
	r.pass(grace + time.Second)
	sweep(1, dk)
	if _, err := a.content(t.Context(), dl); !errors.Is(err, controlstore.ErrNotFound) {
		t.Errorf("content of an object that was swept = %v, want ErrNotFound", err)
	}
	if got, err := a.content(t.Context(), dk); err != nil || !bytes.Equal(got.Data, kept.Data) {
		t.Errorf("content of a referenced object = %q, %v", got.Data, err)
	}
	// Many go, in more than one batch, when nothing is referenced at all.
	for i := range sweptObjects + 5 {
		put(object(controlstore.KindRevision, fmt.Sprintf("object %d", i)))
	}
	sweep(0)
	r.pass(grace + time.Second)
	sweep(sweptObjects + 6)
}

// restorationOf returns what a restore writes of the deployment store, whose
// log begins after entry 41 with the state that body holds.
func restorationOf(store string, body io.Reader, objs ...controlstore.Object) restoration {
	return restoration{
		Store: store, Schema: 1, Snapshot: snapshotRow{At: position{Index: 41, Digest: chainStart(store)}}, Body: body,
		Content: func(yield func(controlstore.Object, error) bool) {
			for _, o := range objs {
				if !yield(o, nil) {
					return
				}
			}
		},
	}
}

// testRestored: a restore writes a whole deployment into a database without
// one, in the schema version that the restored state needs, or it writes
// nothing. One that is there already stays as it is.
func (r *rig) testRestored() {
	t, a := r.t, r.open(2)
	first, second := object(controlstore.KindRevision, "one"), object(controlstore.KindSource, strings.Repeat("2", chunkBytes+1))
	state := strings.Repeat("s", chunkBytes+9)
	for range 2 {
		if err := a.vacant(t.Context()); err != nil {
			t.Errorf("vacant of an empty database = %v", err)
		}
	}
	broken := errors.New("the backup cannot be read")
	half := restorationOf("one", strings.NewReader(state), first)
	half.Content = func(yield func(controlstore.Object, error) bool) {
		_ = yield(first, nil) && yield(controlstore.Object{}, broken)
	}
	for name, res := range map[string]restoration{
		"state":   restorationOf("one", io.MultiReader(strings.NewReader(state), failingReader{broken}), first),
		"content": half,
	} {
		if err := a.restore(t.Context(), res); !errors.Is(err, broken) {
			t.Errorf("a restore whose %s breaks off = %v, want its error", name, err)
		}
		if id, err := a.setUp(t.Context(), ""); !errors.Is(err, errNoDeployment) {
			t.Errorf("a restore whose %s broke off left the deployment %q, %v", name, id, err)
		}
	}
	for range 2 {
		if err := a.restore(t.Context(), restorationOf("one", strings.NewReader(state), first, second)); err != nil {
			t.Fatalf("restore: %v", err)
		}
	}
	if err := a.vacant(t.Context()); !errors.Is(err, errOtherDeployment) {
		t.Errorf("vacant of a database with a deployment = %v, want errOtherDeployment", err)
	}
	if err := a.restore(t.Context(), restorationOf("two", strings.NewReader("another"))); !errors.Is(err, errOtherDeployment) {
		t.Errorf("restore over a deployment = %v, want errOtherDeployment", err)
	}

	f, at := r.fellow("f"), position{Index: 41, Digest: chainStart("one")}
	if got, want := f.see(0), (observation{StoreID: "one", Head: at, Snapshot: 41}); !reflect.DeepEqual(got, want) {
		t.Errorf("observe of a restored deployment = %+v, want %+v", got, want)
	}
	if got := r.snapshotOf(f); got == nil || got.body != state || got.row != (snapshotRow{At: at}) {
		t.Errorf("the restored state comes back otherwise")
	}
	for _, want := range []controlstore.Object{first, second} {
		if got, err := f.content(t.Context(), want.Digest()); err != nil || got.Kind != want.Kind || got.Format != want.Format || !bytes.Equal(got.Data, want.Data) {
			t.Errorf("a restored object of %d bytes comes back with %d, %v", len(want.Data), len(got.Data), err)
		}
	}
	f.head = at
	f.lead(1)
	f.write("the first entry")
	if got := f.see(41).Entries; len(got) != 1 || got[0].Index != 42 || got[0].Digest != chained(at.Digest, got[0]) {
		t.Errorf("the log of the restored deployment goes on with %+v", got)
	}
	if tr, err := f.trace(t.Context(), 41); err != nil || !tr.Known || tr.Digest != at.Digest || tr.TermID != "" {
		t.Errorf("trace of where the log begins = %+v, %v", tr, err)
	}
}

// letterTo returns a letter whose every field is its own.
func letterTo(process string, n int) letter {
	return letter{
		To: process, From: fmt.Sprintf("sender %d", n), Sender: controlstore.ServerID(fmt.Sprintf("server-%d", n)),
		Key: fmt.Sprintf("key %d", n), Number: math.MaxInt64 - uint64(n), Type: fmt.Sprintf("type %d", n), //nolint:gosec // G115: n is small.
		ID: fmt.Sprintf("request %d", n), Seq: uint64(n), Body: []byte{0, 0xff, '\\', byte(n)}, //nolint:gosec // G115: n is small.
	}
}

// box opens the mailbox of a process.
func (f *fellow) box(process string) mailbox {
	f.r.t.Helper()
	b, err := f.mailbox(f.r.t.Context(), process)
	if err != nil {
		f.r.t.Fatalf("mailbox: %v", err)
	}
	f.r.t.Cleanup(b.close)
	return b
}

// wantMail checks that the mailbox of a process, opened now, holds want in one
// batch. A replica has a connection for one mailbox alone, so each closes before
// the next one opens.
func (f *fellow) wantMail(process string, want ...letter) {
	f.r.t.Helper()
	b, err := f.mailbox(f.r.t.Context(), process)
	if err != nil {
		f.r.t.Fatalf("mailbox: %v", err)
	}
	defer b.close()
	f.r.wantLetters(b, want...)
}

// send posts letters.
func (f *fellow) send(ls ...letter) {
	f.r.t.Helper()
	if err := f.post(f.r.t.Context(), ls); err != nil {
		f.r.t.Fatalf("post: %v", err)
	}
}

// wantLetters takes one batch out of a mailbox, and checks that it holds want.
func (r *rig) wantLetters(b mailbox, want ...letter) {
	r.t.Helper()
	got, err := b.take(r.t.Context())
	if err != nil {
		r.t.Fatalf("take: %v", err)
	}
	if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
		r.t.Errorf("the mailbox held %+v, want %+v", got, want)
	}
}

// wantNotices checks which notices a mailbox hears next.
func (r *rig) wantNotices(who string, b mailbox, want ...notice) {
	r.t.Helper()
	for _, w := range want {
		if got, err := b.wait(r.t.Context(), time.Minute); err != nil || got != w {
			r.t.Errorf("the mailbox of %s heard %d, %v, want %d", who, got, err, w)
		}
	}
}

// testLetters: a letter reaches its recipient once, in the order of its
// sender, with every field as it was; everybody hears what goes on.
func (r *rig) testLetters() {
	t, a, b := r.t, r.fellow("a"), r.fellow("b")
	ours, theirs := a.box("a"), b.box("b")
	var toA []letter
	for i := range takenLetters + 3 {
		toA = append(toA, letterTo("a", i))
	}
	toB := letterTo("b", 1000)
	b.send(append(slices.Clone(toA), toB)...)
	r.wantNotices("a", ours, noticeMail, noticeOther)
	r.wantNotices("b", theirs, noticeOther, noticeMail)
	r.wantLetters(ours, toA[:takenLetters]...)
	r.wantLetters(ours, toA[takenLetters:]...)
	r.wantLetters(ours)
	r.wantLetters(theirs, toB)
	r.wantLetters(theirs)
	if err := a.notify(t.Context()); err != nil {
		t.Errorf("notify: %v", err)
	}
	r.wantNotices("a", ours, noticeLog)
	r.wantNotices("b", theirs, noticeLog)

	// Without a notification the wait ends in its time, and the mailbox
	// still works.
	armed := r.clk.Pending()
	heard := make(chan notice, 1)
	go func() {
		n, err := ours.wait(t.Context(), time.Minute)
		if err != nil {
			t.Errorf("wait: %v", err)
		}
		heard <- n
	}()
	if err := r.clk.BlockUntil(t.Context(), armed+1); err != nil {
		t.Fatal(err)
	}
	r.clk.Advance(time.Minute)
	if n := <-heard; n != noticeNone {
		t.Errorf("without a notification the mailbox heard %d", n)
	}
	again := letterTo("a", 7)
	b.send(again)
	r.wantNotices("a", ours, noticeMail)
	r.wantLetters(ours, again)

	ctx, cancel := context.WithCancelCause(t.Context())
	stopped := errors.New("the replica stops")
	cancel(stopped)
	if _, err := ours.wait(ctx, time.Minute); !errors.Is(err, stopped) {
		t.Errorf("wait of a replica that stops = %v, want its reason", err)
	}
}

// testRemovedLetters: the letters to a process that went away go, and so do
// those that nobody took.
func (r *rig) testRemovedLetters() {
	t, a := r.t, r.fellow("a")
	toA, toB, toC := letterTo("a", 1), letterTo("b", 2), letterTo("c", 3)
	a.send(toA, toB)
	if err := a.dropMail(t.Context(), "a"); err != nil {
		t.Errorf("dropMail: %v", err)
	}
	a.wantMail("a")
	r.pass(2 * time.Minute)
	a.send(toC)
	if err := a.dropOldMail(t.Context(), time.Minute); err != nil {
		t.Errorf("dropOldMail: %v", err)
	}
	a.wantMail("b")
	a.wantMail("c", toC)
	a.send(toA)
	r.back(2 * time.Minute)
	a.send(toB)
	if err := a.dropOldMail(t.Context(), time.Minute); err != nil {
		t.Errorf("dropOldMail: %v", err)
	}
	a.wantMail("a")
	a.wantMail("b", toB)
}
