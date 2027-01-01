// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// wantDiverged waits until the replica halted because the database does not
// hold what it applied, and checks that the reason says what to do.
func (r *replica) wantDiverged(says string) {
	r.d.t.Helper()
	h := r.halted(controlstore.HaltDatabase)
	for _, part := range []string{says, "restore a backup", "ruralz control restore"} {
		if !strings.Contains(h.Error(), part) {
			r.d.t.Errorf("the halt of %s = %q, want it to say %q", r.id, h, part)
		}
	}
}

// TestDatabaseSetBackWhileItServes: when the database goes back in time, as
// after a failover to a standby that lagged, every replica that applied what
// it lost halts, and one that had not applied it goes on.
func TestDatabaseSetBackWhileItServes(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		a.mustPropose(audit("kept"))
		d.pass(time.Second)
		kept := d.db.copied()
		c.db.cutOff(errors.New("no route to the database"))
		a.mustPropose(audit("lost"))
		d.pass(0)
		if got := b.audits(); !slices.Equal(got, []string{"kept", "lost"}) {
			t.Fatalf("replica b applied %q", got)
		}
		d.db.setBack(kept)
		a.wantDiverged("but this replica applied entry")
		b.wantDiverged("but this replica applied entry")
		c.db.cutOff(nil)
		if l := d.await(); l != c {
			t.Errorf("replica %s leads, want c, which the database holds all of", l.id)
		}
		c.mustPropose(audit("after"))
	})
}

// TestDatabaseSetBackWhileAReplicaIsAway: a replica finds out when it starts,
// also once the database holds other entries in place of the lost ones.
func TestDatabaseSetBackWhileAReplicaIsAway(t *testing.T) {
	for name, tc := range map[string]struct {
		others int
		says   string
	}{
		"the log is shorter":        {0, "ends at entry"},
		"the log is as long":        {1, "holds another entry"},
		"the log is longer by now":  {5, "holds another entry"},
		"the log is trimmed by now": {snapshotEntries + keptEntries + 10, "holds another entry"},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				a, b := d.start("a"), d.start("b")
				d.pass(time.Second)
				kept := d.db.copied()
				b.stop()
				a.mustPropose(audit("lost"))
				a.crash()
				d.db.setBack(kept)
				d.db.write(t, tc.others, tc.others >= snapshotEntries)
				b.open()
				if tc.others > 0 {
					b.joinedAlone()
				}
				a.open()
				a.wantDiverged(tc.says)
				if a.loaded() {
					t.Error("a replica that found another history is ready")
				}
				if b.Halted() != nil {
					t.Errorf("the other replica halted: %v", b.Halted())
				}
			})
		})
	}
}

// joinedAlone waits until the replica leads.
func (r *replica) joinedAlone() {
	r.d.t.Helper()
	r.d.until("replica "+string(r.id)+" leads", time.Minute, func() bool { return r.LeaderInfo() == 1 })
}

// write has another leader append n entries to the log and, when trim says so,
// store a snapshot and trim the log behind it.
func (m *memory) write(t *testing.T, n int, trim bool) {
	t.Helper()
	if n == 0 {
		return
	}
	a := &access{m: m}
	id, other := newID(), newID()
	o, err := a.observe(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	number, err := a.take(t.Context(), claim{ID: "x", Address: address("x"), Process: other, TermID: id, Applied: o.Head, Own: true, For: time.Second})
	if err != nil || number == 0 {
		// The last leader's lease is still there.
		m.mu.Lock()
		m.lease.expires = m.now()
		m.mu.Unlock()
		if number, err = a.take(t.Context(), claim{ID: "x", Address: address("x"), Process: other, TermID: id, Applied: o.Head, For: time.Second}); err != nil || number == 0 {
			t.Fatalf("take = %d, %v", number, err)
		}
	}
	machine := controlstore.NewMachine(controlstore.Version{Minor: 8})
	m.replay(t, machine)
	at := o.Head
	for left := n; left > 0; {
		var entries []entry
		for range min(left, 64) {
			data, err := machine.Prepare(audit(fmt.Sprintf("other %d", left)), testStart)
			if err != nil {
				t.Fatal(err)
			}
			e := at.next(number, id, kindCommand, data)
			if _, err := machine.Apply(e.Index, e.Data); err != nil {
				t.Fatal(err)
			}
			entries = append(entries, e)
			at = e.at()
			left--
		}
		if held, err := a.append(t.Context(), lease{Process: other, Term: number, Head: position{Index: entries[0].Index - 1, Digest: m.copied().head.Digest}, For: time.Second}, entries, 0); err != nil || !held {
			t.Fatalf("append = %v, %v", held, err)
		}
	}
	if trim {
		m.save(t, a, machine, at, number, id)
	}
	if err := a.release(t.Context(), lease{Process: other, Term: number}, "", 0); err != nil {
		t.Fatal(err)
	}
}

// replay applies the log to machine.
func (m *memory) replay(t *testing.T, machine *controlstore.Machine) {
	t.Helper()
	for _, e := range m.copied().entries {
		if e.Kind == kindMembers {
			ms, err := decodeMembers(e.Data)
			if err != nil {
				t.Fatal(err)
			}
			machine.SetConfiguration(e.Index, ms)
			continue
		}
		if _, err := machine.Apply(e.Index, e.Data); err != nil {
			t.Fatal(err)
		}
	}
}

// save stores a snapshot of machine, as a leader does.
func (m *memory) save(t *testing.T, a *access, machine *controlstore.Machine, at position, number uint64, id string) {
	t.Helper()
	var b strings.Builder
	if _, err := machine.Snapshot().WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	newest, err := a.saveSnapshot(t.Context(), snapshotRow{At: at, Term: number, TermID: id}, strings.NewReader(b.String()), keep{Entries: keptEntries, Bytes: keptBytes})
	if err != nil || newest != at.Index {
		t.Fatalf("saveSnapshot = %d, %v, want %d", newest, err, at.Index)
	}
}

// TestAnotherDeployment: a replica halts on a database that holds another
// deployment, or none, and creates nothing in it.
func TestAnotherDeployment(t *testing.T) {
	for name, tc := range map[string]struct {
		fill func(t *testing.T, other *memory)
		says string
	}{
		"an empty database": {func(*testing.T, *memory) {}, "holds no Control Store"},
		"another deployment": {func(t *testing.T, other *memory) {
			if _, err := (&access{m: other}).setUp(t.Context(), "another"); err != nil {
				t.Fatal(err)
			}
		}, "holds deployment another"},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				a := d.start("a")
				a.stop()
				other := newMemory(d.clk)
				tc.fill(t, other)
				before := other.copied()
				a.db.m = other
				a.open()
				a.wantDiverged(tc.says)
				if after := other.copied(); after.store != before.store || after.head != before.head || after.lease != before.lease {
					t.Errorf("the replica changed the other database: %+v", after)
				}
			})
		})
	}
}

// TestDatabaseEmptiedWhileItServes: a replica halts when the tables are gone.
func TestDatabaseEmptiedWhileItServes(t *testing.T) {
	bubble(t, func(_ *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		empty := newMemory(d.clk).copied()
		empty.content = map[controlstore.Digest]memoryObject{}
		d.db.setBack(empty)
		a.wantDiverged("holds no Control Store any more")
		b.wantDiverged("holds no Control Store any more")
	})
}

// TestDamagedEntry: a replica halts on an entry whose bytes do not fit its
// digest, and applies nothing of it.
func TestDamagedEntry(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		b.stop()
		a.mustPropose(audit("good"))
		a.mustPropose(audit("damaged"))
		st := d.db.copied()
		last := &st.entries[len(st.entries)-1]
		last.Data = append(slices.Clone(last.Data), ' ')
		d.db.setBack(st)
		b.open()
		b.wantDiverged("does not follow what this replica applied")
		if got := b.audits(); slices.Contains(got, "damaged") {
			t.Errorf("the replica applied %q", got)
		}
	})
}

// TestPlaceIsKeptBeforeAnybodySeesIt: a replica that cannot write how far it
// applied the log applies nothing, and a leader gives up the lease and refuses
// its proposals; both go on once they can write again.
func TestPlaceIsKeptBeforeAnybodySeesIt(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		// A directory in the place of the file keeps it from being replaced.
		unblock := blockMarker(t, b.dir)
		a.mustPropose(audit("one"))
		d.pass(10 * time.Second)
		if got := b.audits(); len(got) != 0 {
			t.Errorf("replica b shows %q although it could not note that it applied it", got)
		}
		if b.Halted() != nil {
			t.Errorf("replica b halted: %v", b.Halted())
		}
		unblock()
		d.until("applied by b", time.Minute, func() bool { return len(b.audits()) == 1 })

		unblock = blockMarker(t, a.dir)
		if _, err := a.propose(audit("two")); !errors.Is(err, controlstore.ErrNoLeader) {
			t.Errorf("Propose on a leader that cannot keep its place = %v, want RZ-CP-004", err)
		}
		if got := a.audits(); !slices.Equal(got, []string{"one"}) {
			t.Errorf("the leader shows %q although it could not note that it applied it", got)
		}
		if l := d.await(); l != b {
			t.Errorf("replica %s leads, want b", l.id)
		}
		unblock()
		d.until("applied by a", time.Minute, func() bool { return len(a.audits()) == 2 })
	})
}

// blockMarker keeps the marker of dir from being written until the returned
// function runs.
func blockMarker(t *testing.T, dir string) (unblock func()) {
	t.Helper()
	path := filepath.Join(dir, Dir, markerFile)
	old, err := os.ReadFile(path) //nolint:gosec // G304: a file under the test's temporary directory.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(path, "x"), 0o750); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, old, 0o600); err != nil { //nolint:gosec // G703: a file under t.TempDir.
			t.Fatal(err)
		}
	}
}
