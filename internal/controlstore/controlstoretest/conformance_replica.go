// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstoretest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// RunConformance checks what Ruralz Control relies on in a Control Store
// driver, with one replica at a time. Every driver has to pass it, and
// RunClusterConformance, so no feature depends on the driver
// (docs/adr/0006-control-store-raft-boltdb.md "Confirmation").
func RunConformance(t *testing.T, on Runner) {
	runCases(t, on, []conformanceCase{
		{"first replica", testFirstReplica},
		{"restart", testRestart},
		{"proposals", testProposals},
		{"shutdown", testShutdown},
		{"timed soak", testTimedSoak},
		{"timed soak of a reload", testTimedSoakReload},
		{"timed soak without its audit entry", testSoakWithoutAudit},
		{"audit retention", testAuditRetention},
		{"audit retention of a reload", testAuditRetentionReload},
		{"Revisions that nothing uses", testPruneRevisions},
		{"older binary", testOlderBinary},
		{"backup and restore", func(c *trial) { c.testRestore(c.start("r1", Settings{})) }},
		{"refused restore", testRefusedRestore},
	})
}

// RunMove checks that a deployment moves from one driver to another with a
// backup: on gives deployments of the one, whose Restore fills one of the
// other.
func RunMove(t *testing.T, on Runner) {
	runCases(t, on, []conformanceCase{{"backup and restore", func(c *trial) { c.testRestore(c.start("r1", Settings{})) }}})
}

// testFirstReplica: the first replica of a deployment begins it, leads it
// alone, and may propose as soon as AwaitLeadership returns.
func testFirstReplica(c *trial) {
	t, r := c.t, c.start("r1", Settings{})
	lead := c.await(r)
	if lead.Term == 0 || lead.BarrierIndex == 0 {
		t.Errorf("the leadership is of term %d from entry %d on, want neither 0", lead.Term, lead.BarrierIndex)
	}
	if _, err := c.ask(r, put("a", "1")); err != nil {
		t.Errorf("the first proposal after AwaitLeadership = %v", err)
	}
	select {
	case <-r.Ready():
	default:
		t.Error("Ready is open although the replica leads")
	}
	if got := version(r); got != "0.7" {
		t.Errorf("the Control Store version is %q, want that of the binary, 0.7", got)
	}
	if id, addr := r.Leader(); id != "r1" || addr == "" || r.ServerID() != "r1" {
		t.Errorf("Leader of %s = %q at %q, want r1 and its address", r.ServerID(), id, addr)
	}
	if f, age := r.Freshness(); f != controlstore.Fresh || age != 0 || r.LeaderInfo() != 1 || r.LeaderContactAgeSeconds() != 0 {
		t.Errorf("the leader is %s for %s, with LeaderInfo %d and a contact of %d s ago", f, age, r.LeaderInfo(), r.LeaderContactAgeSeconds())
	}
	c.view(r, func(v controlstore.View) {
		if ms := v.Members(); len(ms) != 1 || ms[0].ServerID != "r1" || !ms[0].Voter || ms[0].Address == "" {
			t.Errorf("Members = %+v, want r1 as the one voter", ms)
		}
	})
	if err := r.Halted(); err != nil || r.Waiting() != "" {
		t.Errorf("Halted = %v, Waiting = %q, want neither of a replica that loaded", err, r.Waiting())
	}
	for voters := 1; voters <= 5; voters++ {
		if n := r.WriteQuorum(voters); n < 1 || n > voters {
			t.Errorf("a write needs %d of %d voters", n, voters)
		}
	}
	changed := r.Changed()
	c.propose(put("b", "2"))
	c.Until("Changed to close", func() bool {
		select {
		case <-changed:
			return true
		default:
			return false
		}
	})
}

// testRestart: what was committed, with its content, is there after a restart,
// and the next term is above the one before.
func testRestart(c *trial) {
	t, r := c.t, c.start("r1", Settings{})
	before := c.await(r)
	plan := controlstore.Object{Kind: controlstore.KindPlan, Format: "plan.v1", Data: []byte("nodes")}
	res := c.propose(controlstore.Proposal{Content: []controlstore.Object{plan}, Ops: []controlstore.Op{
		controlstore.Put{Bucket: "rollouts", Key: "a", Value: []byte("pending"), Refs: []controlstore.Digest{plan.Digest()}},
	}})
	if res.Index == 0 {
		t.Error("the entry has the index 0")
	}
	if got, err := c.content(r, plan.Digest()); err != nil || !bytes.Equal(got.Data, plan.Data) || got.Kind != plan.Kind || got.Format != plan.Format {
		t.Errorf("Content = %+v, %v", got, err)
	}
	c.propose(put("b", "last"))
	r = c.start("r1", Settings{})
	for key, want := range map[string]string{"a": "pending", "b": "last"} {
		if got, ok := record(r, key); !ok || got != want {
			t.Errorf("after the restart the record %s holds %q, %v, want %q", key, got, ok, want)
		}
	}
	if !r.HasContent(plan.Digest()) {
		t.Error("the object did not outlast the restart")
	}
	if after := c.await(r); after.Term <= before.Term || after.BarrierIndex < res.Index {
		t.Errorf("after the restart the replica leads in term %d from entry %d on, want above term %d and entry %d",
			after.Term, after.BarrierIndex, before.Term, res.Index)
	}
}

// testProposals: only client ops pass, and only when what they reference
// travels with them or is there; an entry that the state machine rejected says
// why; and one is bounded.
func testProposals(c *trial) {
	t, r := c.t, c.start("r1", Settings{})
	c.await(r)
	refused := func(name string, p controlstore.Proposal, want error) {
		t.Helper()
		if _, err := c.ask(r, p); !errors.Is(err, want) {
			t.Errorf("%s = %v, want %v", name, err, want)
		}
	}
	refused("an op of the store itself", ops(controlstore.AdvanceVersion{}), controlstore.ErrInvalid)
	refused("a reference to an object that is nowhere", ops(
		controlstore.Put{Bucket: "x", Key: "y", Refs: []controlstore.Digest{controlstore.Sum([]byte("nowhere"))}}), controlstore.ErrInvalid)
	diff := controlstore.Object{Kind: controlstore.KindDiff, Format: "f", Data: []byte("rev")}
	refused("a Revision whose content is a diff", controlstore.Proposal{Content: []controlstore.Object{diff}, Ops: []controlstore.Op{
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "prod", Digest: diff.Digest()}},
	}}, controlstore.ErrInvalid)
	c.epoch(3)
	rev := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: []byte("{}")}
	pinned := controlstore.Object{Kind: controlstore.KindPinned, Format: "ruralz.pinned.v1", Data: []byte("schema")}
	recordRev := controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "prod", Digest: rev.Digest(), Pinned: []controlstore.Digest{pinned.Digest()}}}
	refused("a Revision without a file it pins",
		controlstore.Proposal{Content: []controlstore.Object{rev}, Ops: []controlstore.Op{recordRev}}, controlstore.ErrInvalid)
	c.propose(controlstore.Proposal{Content: []controlstore.Object{rev, pinned}, Ops: []controlstore.Op{recordRev}})
	// Whoever pins the bytes of another object keeps nobody from recording
	// that object, in one entry with the pinned file or after it.
	twin := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: pinned.Data}
	c.propose(controlstore.Proposal{Content: []controlstore.Object{twin, pinned}, Ops: []controlstore.Op{
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{Environment: "staging", Digest: twin.Digest(), Pinned: []controlstore.Digest{twin.Digest()}}},
	}})
	a := assignment(rev, 3, 2, "s")
	res, err := c.ask(r, ops(controlstore.Assign{Assignment: a}))
	var rej *controlstore.Rejection
	if !errors.Is(err, controlstore.ErrRejected) || !errors.As(err, &rej) || rej.Fence != (controlstore.Fence{Epoch: 3}) || res.Rejected == nil {
		t.Errorf("an assignment past a gap = %v, %+v, want a rejection at the fence 3.0", err, res)
	}
	if r.MayServe(a, false) {
		t.Error("an assignment that was rejected may be served")
	}
	a.Fence.Seq = 1
	c.propose(ops(controlstore.Assign{Assignment: a}))
	if !r.MayServe(a, true) {
		t.Error("the leader may not serve the assignment it committed")
	}
	refused("an entry that is too large", put("big", string(bytes.Repeat([]byte{'x'}, controlstore.MaxEntryBytes))), controlstore.ErrEntryTooLarge)
}

// testShutdown: a store that stopped ends its leadership and answers ErrClosed
// from then on, also to a second Shutdown's caller without a complaint.
func testShutdown(c *trial) {
	t, r := c.t, c.start("r1", Settings{})
	lead := c.await(r)
	select {
	case <-lead.Lost():
		t.Error("Lost is closed while the replica leads")
	default:
	}
	c.stop("r1")
	select {
	case <-lead.Lost():
	default:
		t.Error("Lost is open after the shutdown")
	}
	if err := r.View(func(controlstore.View) {}); !errors.Is(err, controlstore.ErrClosed) {
		t.Errorf("View after Shutdown = %v, want ErrClosed", err)
	}
	if _, err := c.ask(r, put("a", "b")); !errors.Is(err, controlstore.ErrClosed) {
		t.Errorf("Propose after Shutdown = %v, want ErrClosed", err)
	}
	c.Do("a second Shutdown", func(ctx context.Context) {
		if err := r.Shutdown(ctx); err != nil {
			t.Errorf("a second Shutdown = %v", err)
		}
	})
}

// upgraded starts r1 again with the second release, and returns it with the
// state of the upgrade once its soak began.
func (c *trial) upgraded(s Settings) (controlstore.Replica, controlstore.FinalizeStatus) {
	c.t.Helper()
	c.Until("the Control Store version 0.7", func() bool { return version(c.leader()) == "0.7" })
	s.BinaryVersion = secondRelease
	r := c.start("r1", s)
	c.await(r)
	var st controlstore.FinalizeStatus
	c.Until("the soak to begin", func() bool {
		var err error
		st, err = r.FinalizeStatus()
		return err == nil && !st.SoakStart.IsZero()
	})
	return r, st
}

// timedAudit is the audit entry of a timed finalize in these cases.
func timedAudit(st controlstore.FinalizeStatus) []byte {
	return []byte("timed finalize to " + st.Target.String())
}

// due waits until the replicas have a timer at a time of the store clock.
func (c *trial) due(at time.Time) {
	c.t.Helper()
	c.Do("a timer at "+at.String(), func(ctx context.Context) {
		if err := c.Clock().BlockUntilDue(ctx, at); err != nil {
			c.t.Errorf("no timer at %s: %v", at, err)
		}
	})
}

// testTimedSoak: with a timed soak, the leader finalizes an upgrade by itself
// once the conditions held for that long after the 24-hour soak, and the
// advance holds the audit entry of it.
func testTimedSoak(c *trial) {
	t, soak := c.t, Settings{TimedSoak: time.Hour, TimedFinalizeAudit: timedAudit}
	c.start("r1", Settings{})
	r, st := c.upgraded(soak)
	if want := st.SoakStart.Add(controlstore.FinalizeSoak + time.Hour); !st.FinalizesAt.Equal(want) {
		t.Fatalf("FinalizesAt = %s, want %s", st.FinalizesAt, want)
	}
	c.due(st.FinalizesAt)
	c.Clock().Advance(controlstore.FinalizeSoak)
	if got := version(r); got != "0.7" {
		t.Fatalf("the Control Store version is %s before the timed soak ended", got)
	}
	c.Clock().Set(st.FinalizesAt)
	c.Until("the timed finalize", func() bool { return version(r) == "0.8" })
	c.view(r, func(v controlstore.View) {
		adv, _ := v.LastAdvance()
		if !slices.ContainsFunc(v.AuditEntries(), func(e controlstore.AuditEntry) bool {
			return e.Index == adv.Index && string(e.Data) == "timed finalize to 0.8"
		}) {
			t.Errorf("the entry %d of the advance holds no audit entry", adv.Index)
		}
	})
}

// testTimedSoakReload: SetTimedSoak starts the timed soak of a store that runs,
// and zero stops it.
func testTimedSoakReload(c *trial) {
	t := c.t
	c.start("r1", Settings{})
	r, st := c.upgraded(Settings{TimedFinalizeAudit: timedAudit})
	if !st.FinalizesAt.IsZero() {
		t.Fatalf("FinalizesAt = %s without a timed soak", st.FinalizesAt)
	}
	if err := r.SetTimedSoak(-time.Hour); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("SetTimedSoak(-1h) = %v, want ErrInvalid", err)
	}
	set := func(d time.Duration) {
		t.Helper()
		if err := r.SetTimedSoak(d); err != nil {
			t.Fatalf("SetTimedSoak(%s) = %v", d, err)
		}
	}
	set(time.Hour)
	st, _ = r.FinalizeStatus()
	at := st.SoakStart.Add(controlstore.FinalizeSoak + time.Hour)
	if !st.FinalizesAt.Equal(at) {
		t.Fatalf("FinalizesAt = %s, want %s", st.FinalizesAt, at)
	}
	c.due(at)
	set(0)
	c.Clock().Set(at.Add(time.Minute))
	if st, _ := r.FinalizeStatus(); !st.FinalizesAt.IsZero() || version(r) != "0.7" {
		t.Fatalf("a soak that was stopped still finalizes at %s", st.FinalizesAt)
	}
	set(time.Hour)
	c.Until("the timed finalize", func() bool { return version(r) == "0.8" })
}

// testSoakWithoutAudit: a store that could not write the audit entry of a
// timed finalize takes no timed soak.
func testSoakWithoutAudit(c *trial) {
	r := c.start("r1", Settings{})
	if err := r.SetTimedSoak(time.Hour); !errors.Is(err, controlstore.ErrInvalid) {
		c.t.Errorf("SetTimedSoak = %v, want ErrInvalid", err)
	}
	if err := r.SetTimedSoak(0); err != nil {
		c.t.Errorf("SetTimedSoak(0) = %v", err)
	}
}

// segments returns the sealed audit segments as a replica has them.
func segments(r controlstore.Replica) []controlstore.AuditSegment {
	var out []controlstore.AuditSegment
	_ = r.View(func(v controlstore.View) { out = v.AuditSegments() })
	return out
}

// audited appends entries to the audit log, seals them into a segment, and
// returns that.
func (c *trial) audited(r controlstore.Replica, text string) controlstore.Object {
	c.t.Helper()
	seqs := c.propose(ops(controlstore.AppendAudit{Entries: [][]byte{[]byte(text + " 1"), []byte(text + " 2")}})).AuditSeqs
	if len(seqs) != 2 {
		c.t.Fatalf("AuditSeqs = %v, want two", seqs)
	}
	seg := controlstore.Object{Kind: controlstore.KindAuditSegment, Format: "audit.v1", Data: []byte(text)}
	if err := c.seal(r, seg, seqs[0], seqs[1]); err != nil {
		c.t.Fatalf("SealAudit: %v", err)
	}
	return seg
}

// seal seals entries of the audit log.
func (c *trial) seal(r controlstore.Replica, seg controlstore.Object, first, last uint64) error {
	c.t.Helper()
	var err error
	c.Do("a sealed segment", func(ctx context.Context) { err = r.SealAudit(ctx, seg, first, last) })
	return err
}

// backedUp records a backup that holds everything up to here.
func (c *trial) backedUp(id string) {
	c.t.Helper()
	at := c.propose(put("before "+id, "")).Index
	c.propose(ops(controlstore.RecordBackup{Backup: controlstore.BackupRecord{ID: id, Index: at}}))
}

// prune has the leader prune the audit log, and returns how many segments went.
func (c *trial) prune(r controlstore.Replica) int {
	c.t.Helper()
	var n int
	var err error
	c.Do("the audit log pruned", func(ctx context.Context) { n, err = r.PruneAudit(ctx) })
	if err != nil {
		c.t.Errorf("PruneAudit: %v", err)
	}
	return n
}

// testAuditRetention: a sealed segment goes once its newest entry passed the
// retention and a backup holds it, only then, and its object with it.
func testAuditRetention(c *trial) {
	t := c.t
	start := c.Clock().Now()
	r := c.start("r1", Settings{AuditRetention: 48 * time.Hour})
	c.await(r)
	first := c.audited(r, "one")
	c.backedUp("b1")
	second := c.audited(r, "two")
	if err := c.seal(r, second, 3, 4); !errors.Is(err, controlstore.ErrRejected) {
		t.Errorf("sealing what is sealed = %v, want ErrRejected", err)
	}
	if err := c.seal(r, controlstore.Object{Kind: controlstore.KindPlan, Format: "f", Data: []byte("x")}, 1, 1); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("sealing a plan = %v, want ErrInvalid", err)
	}
	c.due(start.Add(48 * time.Hour))
	c.Clock().Advance(48 * time.Hour)
	c.Until("the segment that a backup holds to go", func() bool { return len(segments(r)) == 1 })
	if got := segments(r)[0].Digest; got != second.Digest() {
		t.Errorf("the segment %s is left, want the one that no backup holds", got)
	}
	c.Until("its object to go", func() bool { return !r.HasContent(first.Digest()) })
	c.backedUp("b2")
	c.Until("the other segment to go", func() bool { return len(segments(r)) == 0 })
	if n := c.prune(r); n != 0 {
		t.Errorf("PruneAudit = %d with nothing left to prune", n)
	}
}

// testAuditRetentionReload: a shorter retention prunes at once what the one
// before still kept.
func testAuditRetentionReload(c *trial) {
	t := c.t
	start := c.Clock().Now()
	r := c.start("r1", Settings{AuditRetention: 48 * time.Hour})
	c.await(r)
	c.audited(r, "one")
	c.backedUp("b1")
	c.due(start.Add(48 * time.Hour))
	c.Clock().Advance(24 * time.Hour)
	if n := c.prune(r); n != 0 || len(segments(r)) != 1 {
		t.Fatalf("PruneAudit = %d after half the retention", n)
	}
	if err := r.SetAuditRetention(-time.Hour); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("SetAuditRetention(-1h) = %v, want ErrInvalid", err)
	}
	if err := r.SetAuditRetention(24 * time.Hour); err != nil {
		t.Fatalf("SetAuditRetention: %v", err)
	}
	c.Until("the segment past the new retention to go", func() bool { return len(segments(r)) == 0 })
}

// testPruneRevisions: of each Environment the newest Revisions stay, and every
// one that an assignment names or keep holds.
func testPruneRevisions(c *trial) {
	t, r := c.t, c.start("r1", Settings{})
	c.await(r)
	c.epoch(4)
	var revs []controlstore.Object
	for i := range controlstore.RevisionsKept + 2 {
		revs = append(revs, c.revision(fmt.Sprintf("revision %d", i)))
	}
	c.propose(ops(controlstore.Assign{Assignment: assignment(revs[0], 4, 1, "s")}))
	prune := func(keep func(string, controlstore.Digest) bool, want int) {
		t.Helper()
		c.Do("the Revisions pruned", func(ctx context.Context) {
			if n, err := r.PruneRevisions(ctx, keep); err != nil || n != want {
				t.Errorf("PruneRevisions = %d, %v, want %d", n, err, want)
			}
		})
	}
	prune(nil, 1)
	if r.HasContent(revs[1].Digest()) || !r.HasContent(revs[0].Digest()) {
		t.Error("another Revision went than the oldest that nothing uses")
	}
	c.revision("one more")
	prune(func(_ string, d controlstore.Digest) bool { return d == revs[2].Digest() }, 0)
}

// testOlderBinary: a binary below the Control Store version halts before it
// serves, and OnHalt learns why.
func testOlderBinary(c *trial) {
	t := c.t
	c.start("r1", Settings{BinaryVersion: secondRelease})
	c.Until("the Control Store version 0.8", func() bool { return version(c.leader()) == "0.8" })
	told := make(chan *controlstore.HaltError, 2)
	_, err := c.try("r1", Settings{OnHalt: func(h *controlstore.HaltError) { told <- h }})
	var h *controlstore.HaltError
	if !errors.As(err, &h) || h.Reason != controlstore.HaltVersion {
		t.Errorf("an older binary starts with %v, want a halt for %q", err, controlstore.HaltVersion)
	}
	if len(told) != 1 {
		t.Errorf("OnHalt was told %d times, want once", len(told))
	}
}

// restorePlan is a plan that restores into a deployment of the replica
// restored-1.
func restorePlan(at time.Time) controlstore.RestorePlan {
	return controlstore.RestorePlan{
		ServerID: "restored-1", Address: "127.0.0.1:8092",
		AnchorSet:   controlstore.AnchorSet{Version: 99, Epoch: 99, Signed: []byte("root-signed, new online key")},
		DropBuckets: []string{"sessions", "tokens"}, Fork: []byte("fork: restored"), At: at,
		Records: []controlstore.Put{{Bucket: "recovery", Key: "hold", Value: []byte("until confirmed")}},
	}
}

// testRestore: a backup of r holds the state at one index and every object that
// it references. Restored, it opens a higher storeEpoch before any delivery,
// has one voter under a new server ID, and none of the old replicas, sessions
// or API tokens, and a fork in its audit log. It serves no assignment of the
// deployment before, and goes on from there.
func (c *trial) testRestore(r controlstore.Replica) {
	t := c.t
	l := c.leader()
	c.epoch(11)
	rev := controlstore.Object{Kind: controlstore.KindRevision, Format: "ruralz.canonical.v1", Data: bytes.Repeat([]byte(`{"kind":"Route"}`), 100_000)}
	src := controlstore.Object{Kind: controlstore.KindSource, Format: "source.v1", Data: []byte("bundle tree")}
	diff := controlstore.Object{Kind: controlstore.KindDiff, Format: "ruralz.diff.v1", Data: []byte(`{"ops":[]}`)}
	pinned := controlstore.Object{Kind: controlstore.KindPinned, Format: "ruralz.pinned.v1", Data: []byte("\x0a\xffdescriptors")}
	plan := controlstore.Object{Kind: controlstore.KindPlan, Format: "plan.v1"}
	c.propose(controlstore.Proposal{Content: []controlstore.Object{rev, src, diff, pinned}, Ops: []controlstore.Op{
		controlstore.RecordRevision{Revision: controlstore.RevisionRecord{
			Environment: "prod", Digest: rev.Digest(), Source: src.Digest(), Diff: diff.Digest(), Pinned: []controlstore.Digest{pinned.Digest()},
		}},
	}})
	c.propose(controlstore.Proposal{Content: []controlstore.Object{plan}, Ops: []controlstore.Op{
		controlstore.Put{Bucket: "rollouts", Key: "01JR", Value: []byte("pending"), Refs: []controlstore.Digest{plan.Digest()}},
		controlstore.Put{Bucket: "users", Key: "alice", Value: []byte("admin")},
		controlstore.Put{Bucket: "sessions", Key: "s1", Value: []byte("cookie")},
		controlstore.Put{Bucket: "tokens", Key: "t1", Value: []byte("hash")},
	}})
	old := assignment(rev, 11, 1, "old online key")
	c.propose(ops(controlstore.Assign{Assignment: old}))
	seg := c.audited(l, "segment")
	c.applied(c.propose(ops(controlstore.AppendAudit{Entries: [][]byte{[]byte("unsealed")}})).Index)
	objs := []controlstore.Object{rev, src, diff, pinned, plan, seg}
	backup, info := c.backup(r)
	if info.Objects != len(objs) || info.Index == 0 || info.Version.String() != "0.7" || info.BinaryVersion != FirstRelease {
		t.Errorf("BackupInfo = %+v, want %d objects", info, len(objs))
	}
	var members []controlstore.Member
	c.view(l, func(v controlstore.View) { members = v.Members() })

	checked := 0
	next, err := c.Restore(bytes.NewReader(backup), RestoreSettings{
		Plan: restorePlan(c.Clock().Now()), BinaryVersion: FirstRelease,
		Check: func(s *controlstore.Snapshot) error {
			checked++
			s.View(func(v controlstore.View) {
				if v.Epoch() != 99 {
					t.Errorf("Check sees the storeEpoch %d, want 99", v.Epoch())
				}
			})
			return nil
		},
	})
	if err != nil || checked != 1 {
		t.Fatalf("Restore = %v, and Check ran %d times", err, checked)
	}
	n := &trial{t: t, Deployment: next, running: map[controlstore.ServerID]controlstore.Replica{}}
	r = n.start("restored-1", Settings{})
	c.view(r, func(v controlstore.View) {
		if v.Epoch() != 99 {
			t.Errorf("the storeEpoch is %d, want 99 before any delivery", v.Epoch())
		}
		if ms := v.Members(); len(ms) != 1 || ms[0].ServerID != "restored-1" || !ms[0].Voter {
			t.Errorf("Members = %+v, want restored-1 as the one voter", ms)
		}
		for _, m := range members {
			if !v.Revoked(m.ServerID) {
				t.Errorf("the old replica %s is not revoked", m.ServerID)
			}
		}
		for _, b := range []string{"sessions", "tokens"} {
			v.Records(b, "", func(rec controlstore.Record) bool {
				t.Errorf("the record %s of %s is still there", rec.Key, rec.Bucket)
				return true
			})
		}
		for bucket, key := range map[string]string{"users": "alice", "rollouts": "01JR", "recovery": "hold"} {
			if _, ok := v.Record(bucket, key); !ok {
				t.Errorf("the record %s of %s is missing", key, bucket)
			}
		}
		if _, ok := v.Revision("prod", rev.Digest()); !ok {
			t.Error("the Revision is missing")
		}
		if len(v.AuditSegments()) != 1 {
			t.Errorf("%d sealed audit segments, want 1", len(v.AuditSegments()))
		}
	})
	if got := audits(r); len(got) < 2 || !slices.Contains(got, "unsealed") || !slices.Contains(got, "fork: restored") {
		t.Errorf("the audit log holds %q, want what was unsealed and then the fork", got)
	}
	for _, o := range objs {
		if got, err := n.content(r, o.Digest()); err != nil || !bytes.Equal(got.Data, o.Data) {
			t.Errorf("the object %s comes back with %d of %d bytes, %v", o.Digest(), len(got.Data), len(o.Data), err)
		}
	}
	if r.MayServe(old, false) || r.MayServe(old, true) {
		t.Error("an assignment of the deployment before may be served")
	}
	n.await(r)
	fresh := assignment(rev, 99, 1, "new online key")
	n.propose(ops(controlstore.Assign{Assignment: fresh}))
	if !r.MayServe(fresh, true) {
		t.Error("the first assignment of the new storeEpoch may not be served")
	}
	r = n.start("restored-1", Settings{})
	if v, ok := record(r, "01JR"); !ok || v != "pending" || !r.MayServe(fresh, false) {
		t.Errorf("after a restart the record holds %q, %v", v, ok)
	}
	n.stop("restored-1")
}

// testRefusedRestore: a restore takes nothing but a whole backup, of a Control
// Store version that the binary reads, under a plan that opens a higher
// storeEpoch. It answers RZ-CP-015 otherwise, and leaves nothing behind.
func testRefusedRestore(c *trial) {
	t, r := c.t, c.start("r1", Settings{})
	c.await(r)
	plan := controlstore.Object{Kind: controlstore.KindPlan, Format: "plan.v1", Data: []byte("the nodes")}
	c.propose(controlstore.Proposal{Content: []controlstore.Object{plan}, Ops: []controlstore.Op{
		controlstore.Put{Bucket: "rollouts", Key: "r", Refs: []controlstore.Digest{plan.Digest()}},
	}})
	full, _ := c.backup(r)
	changed := func(from, to string) []byte {
		t.Helper()
		out := bytes.Replace(full, []byte(from), []byte(to), 1)
		if bytes.Equal(out, full) {
			t.Fatalf("the backup does not hold %q", from)
		}
		return out
	}
	good := restorePlan(c.Clock().Now())
	opensNone, member := good, good
	opensNone.AnchorSet.Epoch = 3
	member.ServerID = "r1"
	refusal := errors.New("the state is not what the caller expects")
	for _, tc := range []struct {
		name   string
		backup []byte
		s      RestoreSettings
		want   error
	}{
		{"the first half of a backup", full[:len(full)/2], RestoreSettings{Plan: good}, nil},
		{"a backup without its last byte", full[:len(full)-1], RestoreSettings{Plan: good}, nil},
		{"a backup with another count at its end", changed(`{"t":"end","objects":1}`, `{"t":"end","objects":2}`), RestoreSettings{Plan: good}, nil},
		{"an object with other bytes", changed("the nodes", "the n0des"), RestoreSettings{Plan: good}, nil},
		{"something else than a backup", []byte("garbage"), RestoreSettings{Plan: good}, nil},
		{"a backup above the binary", full, RestoreSettings{Plan: good, BinaryVersion: "0.6.0"}, nil},
		{"a plan that opens no storeEpoch", full, RestoreSettings{Plan: opensNone}, nil},
		{"a server ID of the backup", full, RestoreSettings{Plan: member}, nil},
		{"a state that Check refuses", full, RestoreSettings{Plan: good, Check: func(*controlstore.Snapshot) error { return refusal }}, refusal},
	} {
		if tc.s.BinaryVersion == "" {
			tc.s.BinaryVersion = FirstRelease
		}
		_, err := c.Restore(bytes.NewReader(tc.backup), tc.s)
		if !errors.Is(err, controlstore.ErrBackup) || controlstore.CodeOf(err) != controlstore.CodeBackup || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("a restore of %s = %v, want RZ-CP-015", tc.name, err)
		}
		if left := c.Left(); left != "" {
			t.Errorf("a refused restore of %s left %s", tc.name, left)
		}
	}
	// A backup under way ends with the writer, and holds on to nothing then.
	broken := errors.New("the disk is full")
	c.Do("a backup to a full disk", func(ctx context.Context) {
		if _, err := r.Backup(ctx, failingWriter{broken}); !errors.Is(err, controlstore.ErrBackup) || !errors.Is(err, broken) {
			t.Errorf("Backup to a full disk = %v, want RZ-CP-015 and its error", err)
		}
	})
}

// failingWriter is a writer that fails.
type failingWriter struct{ err error }

// Write implements io.Writer.
func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

// Compile-time check of the contract.
var _ io.Writer = failingWriter{}
