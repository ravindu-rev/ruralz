// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestTimedSoakFollowsReload: a store given TimedFinalizeAudit and no
// soak finalizes nothing by itself; SetTimedSoak starts the timed soak,
// zero stops it again, and the leader then finalizes at the soak's time.
func TestTimedSoakFollowsReload(t *testing.T) {
	c := newCluster(t)
	c.tweak = func(cfg *Config) {
		cfg.TimedFinalizeAudit = func(st controlstore.FinalizeStatus) []byte {
			return []byte("audit: timed finalize to " + st.Target.String())
		}
	}
	r := c.bootstrap()
	c.leader()
	waitFor(t, "the Control Store version", func() bool { return versionOf(r) == (controlstore.Version{Major: 0, Minor: 2}) })
	r.cfg.BinaryVersion = "0.3.0"
	if err := r.restart(); err != nil {
		t.Fatal(err)
	}
	c.leader()
	waitFor(t, "the soak start", func() bool {
		st, err := r.store.FinalizeStatus()
		return err == nil && !st.SoakStart.IsZero()
	})
	if st, _ := r.store.FinalizeStatus(); !st.FinalizesAt.IsZero() {
		t.Fatalf("FinalizesAt = %v without a timed soak", st.FinalizesAt)
	}
	if err := r.store.SetTimedSoak(-time.Hour); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("SetTimedSoak(-1h) = %v, want ErrInvalid", err)
	}
	if err := r.store.SetTimedSoak(time.Hour); err != nil {
		t.Fatal(err)
	}
	st, _ := r.store.FinalizeStatus()
	if want := st.SoakStart.Add(controlstore.FinalizeSoak + time.Hour); !st.FinalizesAt.Equal(want) {
		t.Fatalf("FinalizesAt = %v, want %v", st.FinalizesAt, want)
	}
	if err := c.fake.BlockUntilDue(boundedCtx(t), st.FinalizesAt); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetTimedSoak(0); err != nil {
		t.Fatal(err)
	}
	c.fake.Set(st.FinalizesAt.Add(time.Minute))
	if now, _ := r.store.FinalizeStatus(); !now.FinalizesAt.IsZero() || versionOf(r) != (controlstore.Version{Major: 0, Minor: 2}) {
		t.Fatalf("the stopped soak still finalizes at %v", now.FinalizesAt)
	}
	if err := r.store.SetTimedSoak(time.Hour); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the timed finalize", func() bool { return versionOf(r) == (controlstore.Version{Major: 0, Minor: 3}) })
}

// TestSetTimedSoakNeedsItsAuditEntry: a store without TimedFinalizeAudit
// refuses a soak, so no version advance commits without its audit entry.
func TestSetTimedSoakNeedsItsAuditEntry(t *testing.T) {
	c := newCluster(t)
	r := c.bootstrap()
	if err := r.store.SetTimedSoak(time.Hour); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("SetTimedSoak = %v, want ErrInvalid", err)
	}
	if err := r.store.SetTimedSoak(0); err != nil {
		t.Errorf("SetTimedSoak(0) = %v", err)
	}
}

// TestAuditRetentionFollowsReload: shortening the retention prunes a held
// segment at once that the old retention still kept.
func TestAuditRetentionFollowsReload(t *testing.T) {
	c := newCluster(t)
	c.tweak = func(cfg *Config) { cfg.AuditRetention = 48 * time.Hour }
	r := c.bootstrap()
	c.leader()
	ctx := boundedCtx(t)
	seqs := c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{[]byte("e1")}}}}).AuditSeqs
	seg := controlstore.Object{Kind: controlstore.KindAuditSegment, Format: "audit.v1", Data: []byte("e1")}
	if err := r.store.SealAudit(ctx, seg, seqs[0], seqs[0]); err != nil {
		t.Fatal(err)
	}
	c.propose(controlstore.Proposal{Ops: []controlstore.Op{controlstore.RecordBackup{Backup: controlstore.BackupRecord{ID: "b1", Index: r.store.machine.Index()}}}})
	if err := c.fake.BlockUntilDue(ctx, testStart.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	c.fake.Advance(24 * time.Hour)
	segments := func() int {
		n := 0
		_ = r.store.View(func(v controlstore.View) { n = len(v.AuditSegments()) })
		return n
	}
	if n, err := r.store.PruneAudit(ctx); err != nil || n != 0 || segments() != 1 {
		t.Fatalf("PruneAudit under 48 h = %d, %v", n, err)
	}
	if err := r.store.SetAuditRetention(-time.Hour); !errors.Is(err, controlstore.ErrInvalid) {
		t.Errorf("SetAuditRetention(-1h) = %v, want ErrInvalid", err)
	}
	if err := r.store.SetAuditRetention(24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the segment past the new retention to be pruned", func() bool { return segments() == 0 })
}

// TestLiveReportsCarryTheConfigDigest: the leader holds every replica's
// newest report with its process configuration digest; a follower holds
// none.
func TestLiveReportsCarryTheConfigDigest(t *testing.T) {
	c := newCluster(t)
	c.tweak = func(cfg *Config) {
		id := cfg.ServerID
		cfg.ConfigDigest = func() string { return "sha256:" + string(id) }
	}
	r1 := c.bootstrap()
	c.leader()
	r2 := c.join("r2")
	var got []LiveReport
	waitFor(t, "both reports", func() bool {
		c.fake.Advance(ReportInterval)
		got = c.leader().store.LiveReports()
		return len(got) == 2
	})
	for i, id := range []controlstore.ServerID{"r1", "r2"} {
		if got[i].ServerID != id || got[i].ConfigDigest != "sha256:"+string(id) || got[i].BinaryVersion != "0.2.0" || got[i].At.IsZero() {
			t.Errorf("report %d = %+v", i, got[i])
		}
	}
	for _, r := range []*replica{r1, r2} {
		if r != c.leader() && r.store.LiveReports() != nil {
			t.Errorf("follower %s holds reports", r.id)
		}
	}
}

// TestAwaitLeadershipWaitsForTheVersion: on a new store AwaitLeadership
// returns only once the first leader committed the Control Store version,
// so the caller's first proposal is accepted.
func TestAwaitLeadershipWaitsForTheVersion(t *testing.T) {
	c := newCluster(t)
	reached, release := make(chan struct{}), make(chan struct{})
	var reachOnce, releaseOnce sync.Once
	c.tweak = func(cfg *Config) {
		cfg.beforeInitVersion = func() {
			reachOnce.Do(func() { close(reached) })
			<-release
		}
	}
	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free)
	r := c.bootstrap()
	select {
	case <-reached:
	case <-boundedCtx(t).Done():
		t.Fatal("the first leader never proposed the version")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := r.store.AwaitLeadership(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AwaitLeadership before the version = %v, want it to wait", err)
	}
	free()
	if _, err := r.store.AwaitLeadership(boundedCtx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Propose(boundedCtx(t), controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "b", Key: "k"}}}); err != nil {
		t.Errorf("the first proposal after AwaitLeadership = %v", err)
	}
}

// TestSendStatusWithoutTargets: a replica knowing no leader, peer or
// member fails a status request with RZ-CP-004 naming why.
func TestSendStatusWithoutTargets(t *testing.T) {
	c := newCluster(t)
	r := c.startOn("solo", listen(t, ""), false)
	_, err := r.store.SendStatus(boundedCtx(t), "kind", nil)
	if controlstore.CodeOf(err) != controlstore.CodeNoLeader || strings.Contains(err.Error(), "%!") || !strings.Contains(err.Error(), "no leader is known") {
		t.Errorf("SendStatus = %v", err)
	}
}
