// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestSnapshotAfterManyEntries: the leader stores a snapshot once the log since
// the last one has 8,192 entries, and keeps the newest 10,240 that it covers.
func TestSnapshotAfterManyEntries(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		a.stop()
		index := d.db.copied().head.Index
		d.db.append(t, int(snapshotEntries-index)-10)
		a.open()
		a.joinedAlone()
		if st := d.db.copied(); st.snap != nil || st.head.Index >= snapshotEntries {
			t.Fatalf("the database has the snapshot %+v at entry %d", st.snap, st.head.Index)
		}
		for range 10 {
			a.mustPropose(audit("x"))
		}
		d.until("a snapshot", time.Minute, func() bool { return d.db.copied().snap != nil })
		st := d.db.copied()
		if st.snap.At.Index < snapshotEntries || st.entries[0].Index != 1 {
			t.Errorf("the snapshot is at entry %d and the log starts at %d, want %d and 1", st.snap.At.Index, st.entries[0].Index, snapshotEntries)
		}
		if got := a.newest.Load(); got != st.snap.At.Index {
			t.Errorf("the leader takes entry %d for the newest snapshot, want %d", got, st.snap.At.Index)
		}
		// Two snapshots later the first entries are gone.
		a.stop()
		d.db.append(t, snapshotEntries)
		a.open()
		a.joinedAlone()
		d.until("another snapshot", time.Minute, func() bool { return d.db.copied().snap.At.Index >= 2*snapshotEntries })
		st = d.db.copied()
		if got, want := st.entries[0].Index, st.snap.At.Index-keptEntries+1; got != want {
			t.Errorf("the log starts at entry %d, want %d, %d entries before the snapshot", got, want, keptEntries)
		}
	})
}

// append has another leader append n entries.
func (m *memory) append(t *testing.T, n int) {
	t.Helper()
	m.write(t, n, false)
}

// TestSnapshotAfterManyBytes: entries of 64 MiB since the last snapshot ask for
// another one too, however few they are.
func TestSnapshotAfterManyBytes(t *testing.T) {
	s := &Store{machine: controlstore.NewMachine(controlstore.Version{Minor: 8})}
	if s.snapshotDue() {
		t.Error("an empty log asks for a snapshot")
	}
	s.logged.Store(snapshotBytes - 1)
	if s.snapshotDue() {
		t.Errorf("%d bytes ask for a snapshot", snapshotBytes-1)
	}
	s.logged.Store(snapshotBytes)
	if !s.snapshotDue() {
		t.Errorf("%d bytes ask for no snapshot", snapshotBytes)
	}
}

// TestStartFromASnapshot: a new replica loads the newest snapshot and only the
// entries after it.
func TestStartFromASnapshot(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		for i := range 20 {
			a.mustPropose(audit(fmt.Sprintf("entry %d", i)))
		}
		if err := a.snapshotNow(); err != nil {
			t.Fatal(err)
		}
		a.mustPropose(audit("after"))
		// Were the log read from its start, the replica would halt here.
		st := d.db.copied()
		st.entries[0].Data = []byte("{")
		d.db.setBack(st)
		b := d.start("b")
		if got, want := b.audits(), a.audits(); !slices.Equal(got, want) {
			t.Errorf("the new replica holds %q, want %q", got, want)
		}
		if got := b.ownStatus().SnapshotIndex; got != d.db.copied().snap.At.Index {
			t.Errorf("the new replica reports a snapshot at entry %d", got)
		}
	})
}

// snapshotNow has the leader store a snapshot.
func (r *replica) snapshotNow() error {
	r.d.t.Helper()
	var err error
	r.d.do("the snapshot stored", time.Minute, func() { err = r.takeSnapshot(r.ctx) })
	return err
}

// TestFollowerBehindTheLog: a replica that runs, and lacks entries that the log
// does not hold any more, goes on from the snapshot.
func TestFollowerBehindTheLog(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		a.mustPropose(audit("seen"))
		d.pass(time.Second)
		b.db.cutOff(errors.New("no route to the database"))
		for i := range 20 {
			a.mustPropose(audit(fmt.Sprintf("entry %d", i)))
		}
		if err := a.snapshotNow(); err != nil {
			t.Fatal(err)
		}
		a.mustPropose(audit("after"))
		st := d.db.copied()
		st.entries = st.entries[len(st.entries)-1:]
		d.db.setBack(st)
		b.db.cutOff(nil)
		d.until("caught up", time.Minute, func() bool { return b.machine.Index() == a.machine.Index() })
		if got, want := b.audits(), a.audits(); !slices.Equal(got, want) {
			t.Errorf("the replica holds %q, want %q", got, want)
		}
		if b.Halted() != nil {
			t.Errorf("the replica halted: %v", b.Halted())
		}
	})
}

// TestLogWithAGap: a replica halts when neither the log nor a snapshot holds
// the entry that it needs next.
func TestLogWithAGap(t *testing.T) {
	bubble(t, func(_ *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		b.stop()
		for i := range 5 {
			a.mustPropose(audit(fmt.Sprintf("entry %d", i)))
		}
		st := d.db.copied()
		st.entries = st.entries[len(st.entries)-1:]
		d.db.setBack(st)
		c := d.add("c")
		c.open()
		c.wantDiverged("no snapshot holds it")
	})
}

// TestSnapshotOfAnotherHistory: a snapshot is stored only while the log holds
// what it covers, so a leader of a database that went back leaves none there.
func TestSnapshotOfAnotherHistory(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		kept := d.db.copied()
		a.mustPropose(audit("lost"))
		d.db.setBack(kept)
		if err := a.snapshotNow(); err != nil {
			t.Errorf("takeSnapshot = %v", err)
		}
		if st := d.db.copied(); st.snap != nil {
			t.Errorf("the database holds a snapshot at entry %d of a log that ends at %d", st.snap.At.Index, st.head.Index)
		}
		a.wantDiverged("")
	})
}

// TestSnapshotTriedAgain: a leader that cannot store a snapshot tries again,
// with growing waits.
func TestSnapshotTriedAgain(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		a.db.once("saveSnapshot", faultRefused, faultLost, faultRefused)
		a.logged.Store(snapshotBytes)
		signal(a.snapshotCh)
		d.until("a snapshot", 2*retryMax, func() bool { return a.newest.Load() > 0 })
		if got := d.db.copied().snap; got == nil || got.At.Index != a.newest.Load() {
			t.Errorf("the database holds the snapshot %+v, and the leader takes entry %d for it", got, a.newest.Load())
		}
		if got := a.logs.count("store a snapshot"); got != 3 {
			t.Errorf("the log has %d failures, want 3", got)
		}
	})
}

// TestSnapshotBehindAnAdvance: a finalize is followed at once by a snapshot
// past it, and the log keeps no entry of the version before.
func TestSnapshotBehindAnAdvance(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		d.start("b")
		a.mustPropose(audit("before"))
		l := d.upgrade("0.9.0")
		if d.db.copied().snap != nil {
			t.Fatal("the database has a snapshot before the finalize")
		}
		l.finalize()
		d.until("a snapshot", time.Minute, func() bool { return d.db.copied().snap != nil })
		var advance uint64
		_ = l.View(func(v controlstore.View) {
			at, _ := v.LastAdvance()
			advance = at.Index
		})
		st := d.db.copied()
		if st.snap.At.Index < advance {
			t.Errorf("the snapshot is at entry %d, before the advance at %d", st.snap.At.Index, advance)
		}
		if len(st.entries) > 0 && st.entries[0].Index <= advance {
			t.Errorf("the log still holds entry %d, and the version advanced at %d", st.entries[0].Index, advance)
		}
		d.versions["c"] = "0.9.0"
		c := d.start("c")
		if got := c.audits(); !slices.Contains(got, "before") {
			t.Errorf("a replica that starts after the finalize holds %q", got)
		}
	})
}
