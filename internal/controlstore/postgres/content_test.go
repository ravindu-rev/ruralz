// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// plan returns a proposal that stores o and has the record key reference it.
func plan(key string, o controlstore.Object) controlstore.Proposal {
	return controlstore.Proposal{Content: []controlstore.Object{o}, Ops: []controlstore.Op{
		controlstore.Put{Bucket: "rollouts", Key: key, Value: []byte("pending"), Refs: []controlstore.Digest{o.Digest()}},
	}}
}

// TestContentComesFirst: an object is in the database before the entry that
// references it, every replica fetches it at once, and when the database does
// not take it the proposal fails with RZ-CP-013 and leaves no entry.
func TestContentComesFirst(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b, c := d.three()
		o := object(controlstore.KindPlan, "nodes")
		first := true
		a.db.faulty(func(op string) fault {
			if op == "append" && first {
				first = false
				if _, ok := d.db.copied().content[o.Digest()]; !ok {
					t.Error("the entry is under way and the object is not in the database")
				}
			}
			return faultNone
		})
		a.mustPropose(plan("r1", o))
		synctest.Wait()
		for _, r := range []*replica{a, b, c} {
			if !r.HasContent(o.Digest()) {
				t.Errorf("replica %s lacks the object", r.id)
			}
			got, err := r.Content(t.Context(), o.Digest())
			if err != nil || got.Kind != o.Kind || got.Format != o.Format || !bytes.Equal(got.Data, o.Data) {
				t.Errorf("Content on %s = %+v, %v", r.id, got, err)
			}
		}

		lost := object(controlstore.KindPlan, "never stored")
		index := d.db.copied().head.Index
		a.db.refuse("putContent")
		began := d.clk.Now()
		if _, err := a.propose(plan("r2", lost)); !errors.Is(err, controlstore.ErrContentQuorum) {
			t.Errorf("Propose = %v, want RZ-CP-013", err)
		}
		if took := d.clk.Since(began); took < contentPatience || took > contentPatience+retryMax {
			t.Errorf("the proposal failed after %s, want it to try for %s", took, contentPatience)
		}
		if got := d.db.copied().head.Index; got != index {
			t.Errorf("the log went from entry %d to %d", index, got)
		}
		if a.LeaderInfo() != 1 {
			t.Error("the leader stopped leading")
		}
	})
}

// TestContentTriedAgain: an object whose transaction broke is stored again,
// which changes nothing when it was there.
func TestContentTriedAgain(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		a.db.once("putContent", faultLost, faultBroken, faultRefused)
		o := object(controlstore.KindPlan, "nodes")
		a.mustPropose(plan("r1", o))
		if got := d.db.copied().content[o.Digest()]; !bytes.Equal(got.Data, o.Data) {
			t.Errorf("the database holds %q", got.Data)
		}
	})
}

// TestPutContent: an object that a follower stores is in the database for every
// replica, and a malformed one is refused.
func TestPutContent(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		o := object(controlstore.KindPlan, "nodes")
		if err := b.PutContent(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		if got, err := a.Content(t.Context(), o.Digest()); err != nil || !bytes.Equal(got.Data, o.Data) {
			t.Errorf("Content on the other replica = %+v, %v", got, err)
		}
		if err := b.PutContent(t.Context(), controlstore.Object{}); err == nil {
			t.Error("PutContent of an object without a kind succeeds")
		}
		if _, err := a.Content(t.Context(), controlstore.Sum([]byte("absent"))); !errors.Is(err, controlstore.ErrNotFound) {
			t.Errorf("Content of an absent object = %v, want ErrNotFound", err)
		}
	})
}

// TestDamagedContent: an object whose bytes do not hash to its digest counts as
// missing, is not served and not kept.
func TestDamagedContent(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		b.stop()
		as := d.assign(a, 1, "A")
		st := d.db.copied()
		good := st.content[as.Digest]
		bad := good
		bad.Data = []byte("something else")
		st.content[as.Digest] = bad
		d.db.setBack(st)
		b.open()
		b.joined()
		if b.HasContent(as.Digest) || b.MayServe(as, false) {
			t.Error("the replica serves an object whose digest does not fit")
		}
		if _, err := b.Content(t.Context(), as.Digest); !errors.Is(err, controlstore.ErrNotFound) {
			t.Errorf("Content = %v, want ErrNotFound", err)
		}
		st = d.db.copied()
		st.content[as.Digest] = good
		d.db.setBack(st)
		d.until("served", 2*controlstore.ReportInterval, func() bool { return b.MayServe(as, false) })
	})
}

// TestContentIsServedFromDisk: a replica serves what it fetched while the
// database is away, also after a restart.
func TestContentIsServedFromDisk(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		as := d.assign(a, 1, "A")
		if !b.HasContent(as.Digest) {
			t.Fatal("the follower did not fetch the object")
		}
		b.stop()
		b.open()
		b.joined()
		gets := d.db.count("content")
		d.db.stop()
		if got, err := b.Content(t.Context(), as.Digest); err != nil || got.Digest() != as.Digest {
			t.Errorf("Content while the database is away = %+v, %v", got, err)
		}
		if !b.MayServe(as, false) {
			t.Error("the replica does not serve the assignment from its disk")
		}
		if got := d.db.count("content"); got != gets {
			t.Errorf("the replica asked the database for %d objects it has", got-gets)
		}
		d.db.serve()
	})
}

// TestUnreferencedContent: an object that no entry references goes from every
// replica at once, and from the database after an hour, unless an entry
// references it again meanwhile, or a backup holds it.
func TestUnreferencedContent(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a, b := d.start("a"), d.start("b")
		gone, kept, back := object(controlstore.KindPlan, "gone"), object(controlstore.KindPlan, "kept"), object(controlstore.KindPlan, "back")
		a.mustPropose(plan("gone", gone))
		a.mustPropose(plan("kept", kept))
		a.mustPropose(plan("back", back))
		synctest.Wait()
		has := func(o controlstore.Object) bool { _, ok := d.db.copied().content[o.Digest()]; return ok }
		drop := func(key string) {
			a.mustPropose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Delete{Bucket: "rollouts", Key: key}}})
		}
		drop("gone")
		drop("back")
		synctest.Wait()
		if a.HasContent(gone.Digest()) || b.HasContent(gone.Digest()) {
			t.Error("a replica keeps an object that no entry references")
		}
		d.pass(contentGrace)
		if !has(gone) || !has(back) {
			t.Error("the database lost an object within the grace")
		}
		// An entry that needs it again stores it again.
		a.mustPropose(plan("back", back))
		backup, err := a.OpenBackup()
		if err != nil {
			t.Fatal(err)
		}
		d.pass(contentGrace)
		if !has(gone) {
			t.Error("the database lost an object while a backup was under way")
		}
		backup.Close()
		d.until("the object gone", 2*contentInterval, func() bool { return !has(gone) })
		if !has(kept) || !has(back) || !b.HasContent(back.Digest()) {
			t.Error("an object that an entry references is gone")
		}
	})
}

// TestContentLeftBehind: what a replica stored, and no entry came to reference,
// goes when the replica starts again.
func TestContentLeftBehind(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		stray, kept := object(controlstore.KindPlan, "stray"), object(controlstore.KindPlan, "kept")
		if err := a.PutContent(t.Context(), stray); err != nil {
			t.Fatal(err)
		}
		a.mustPropose(plan("kept", kept))
		a.stop()
		a.open()
		a.joinedAlone()
		if a.HasContent(stray.Digest()) || !a.HasContent(kept.Digest()) {
			t.Errorf("after a restart the replica has the stray object %v and the other %v", a.HasContent(stray.Digest()), a.HasContent(kept.Digest()))
		}
	})
}

// TestBackupHoldsReleasedContent: a backup writes the state and the objects of
// the moment it was opened, also those that later entries released, and
// fetches one that the replica lacks.
func TestBackupHoldsReleasedContent(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		a := d.start("a")
		released, missing := object(controlstore.KindPlan, "released"), object(controlstore.KindPlan, "missing")
		a.mustPropose(plan("released", released))
		a.mustPropose(plan("missing", missing))
		src, err := a.OpenBackup()
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		a.mustPropose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Delete{Bucket: "rollouts", Key: "released"}}})
		a.content.Remove(missing.Digest())
		var b bytes.Buffer
		if err := src.WriteTo(t.Context(), &b); err != nil {
			t.Fatal(err)
		}
		if got := src.Info().Objects; got != 2 || !bytes.Contains(b.Bytes(), released.Data) || !bytes.Contains(b.Bytes(), missing.Data) {
			t.Errorf("the backup holds %d objects, want both", got)
		}
		info, err := a.Backup(t.Context(), &b)
		if err != nil || info.Objects != 1 || info.BinaryVersion != testVersion {
			t.Errorf("Backup = %+v, %v, want one object", info, err)
		}
	})
}
