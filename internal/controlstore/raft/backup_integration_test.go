// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package raft

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestRestoreShutsOutThePredecessor: no replica of the backed-up deployment
// reaches the restored one, as the restore revoked their peer certificates.
func TestRestoreShutsOutThePredecessor(t *testing.T) {
	c, rs := three(t)
	c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "x", Key: "y"}}})
	var buf bytes.Buffer
	if _, err := c.leader().store.Backup(boundedCtx(t), &buf); err != nil {
		t.Fatal(err)
	}
	ln := listen(t, "")
	dir := filepath.Join(t.TempDir(), "restored")
	plan := controlstore.RestorePlan{
		ServerID: "restored-1", Address: ln.Addr().String(),
		AnchorSet: controlstore.AnchorSet{Version: 99, Epoch: 99, Signed: []byte("root-signed, new online key")},
		Fork:      []byte("audit fork: restored"), At: testStart,
	}
	if _, err := Restore(boundedCtx(t), &buf, RestoreConfig{DataDir: dir, Plan: plan, BinaryVersion: "0.2.0"}); err != nil {
		t.Fatal(err)
	}
	restored := &replica{t: t, id: "restored-1", dir: dir, addr: ln.Addr().String()}
	restored.cfg = c.config(restored, false, nil)
	restored.cfg.Listener = ln
	var err error
	if restored.store, err = Open(restored.cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.stop)
	if _, err := restored.store.AwaitLeadership(boundedCtx(t)); err != nil {
		t.Fatal(err)
	}
	for _, r := range rs {
		if tc, _, err := r.store.trans.dial(boundedCtx(t), restored.addr, controlstore.ClassStatus); err == nil {
			_ = tc.SetReadDeadline(time.Now().Add(waitBound))
			if _, rerr := tc.Read(make([]byte, 1)); rerr == nil {
				t.Errorf("the restored replica talked to predecessor replica %s", r.id)
			}
			r.store.trans.release(tc)
		}
	}
}

// TestCommittedEntriesReplayWithoutLeader: a replica restarted while no
// majority is up applies its committed entries from the persisted commit
// index, so it loads, and is ready, with them before any leader contact.
func TestCommittedEntriesReplayWithoutLeader(t *testing.T) {
	c, rs := three(t)
	res := c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "rollouts", Key: "a", Value: []byte("1")}}})
	c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "rollouts", Key: "b", Value: []byte("2")}}})
	c.applied(res.Index+1, rs...)
	for _, r := range rs {
		r.stop()
	}
	if err := rs[0].restart(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-rs[0].store.Ready():
	case <-time.After(waitBound):
		t.Fatal("Ready never closed without a quorum")
	}
	if l, _ := rs[0].store.Leader(); l != "" {
		t.Fatalf("a leader %s without a quorum", l)
	}
	if got := raftVoters(t, rs[0]); got != 3 {
		t.Errorf("the lone replica knows %d voters, want 3", got)
	}
	_ = rs[0].store.View(func(v controlstore.View) {
		for _, k := range []string{"a", "b"} {
			if _, ok := v.Record("rollouts", k); !ok {
				t.Errorf("committed record %s was not replayed", k)
			}
		}
	})
}

// TestFinalizeTruncatesTheLog: every replica that runs when an upgrade is
// finalized snapshots past the version-advance entry and truncates its log
// there, so no binary of the release after it meets an older entry.
func TestFinalizeTruncatesTheLog(t *testing.T) {
	c, rs := three(t)
	for _, r := range rs {
		r.cfg.BinaryVersion = "0.3.0"
		if err := r.restart(); err != nil {
			t.Fatal(err)
		}
		c.leader()
	}
	waitFor(t, "every replica to report 0.3.0", func() bool {
		c.fake.Advance(controlstore.ReportInterval)
		st, err := c.leader().store.FinalizeStatus()
		return err == nil && !st.SoakStart.IsZero()
	})
	c.fake.Advance(controlstore.FinalizeSoak)
	l := c.leader()
	if err := l.store.Finalize(boundedCtx(t), []byte("audit: finalize 0.3")); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	var adv controlstore.VersionAdvance
	_ = l.store.View(func(v controlstore.View) { adv, _ = v.LastAdvance() })
	waitFor(t, "the replicas to snapshot past the advance and truncate their logs", func() bool {
		for _, r := range rs {
			first, err := r.store.logs.FirstIndex()
			if err != nil || r.store.newestSnapshot() < adv.Index || (first != 0 && first <= adv.Index) {
				return false
			}
		}
		return true
	})
}
