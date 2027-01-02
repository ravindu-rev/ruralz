// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// versionOf reads a replica's Control Store version.
func versionOf(r *replica) controlstore.Version {
	var v controlstore.Version
	_ = r.store.View(func(view controlstore.View) { v, _ = view.Version() })
	return v
}

// TestPipelinedReplicationOff: raft replicates one request at a time. A
// newer term ends the reader of its pipeline while the sender may still
// wait for it, so a leader that handed its leadership over could never
// stop.
func TestPipelinedReplicationOff(t *testing.T) {
	r := newCluster(t).bootstrap()
	if _, err := r.store.nt.AppendEntriesPipeline("r2", "127.0.0.1:1"); !errors.Is(err, hraft.ErrPipelineReplicationNotSupported) {
		t.Errorf("AppendEntriesPipeline = %v, want %v", err, hraft.ErrPipelineReplicationNotSupported)
	}
}

// TestStopWithEntriesQueued: a store stops, and answers every proposer,
// while committed entries wait for its state machine, which raft leaves
// behind at a shutdown: when it is asked to, and when one of them halts it.
func TestStopWithEntriesQueued(t *testing.T) {
	for _, tt := range []struct {
		name   string
		halted bool
	}{
		{"asked to stop", false},
		{"halted by one of them", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newCluster(t)
			r := c.bootstrap()
			c.leader()
			s := r.store
			waitFor(t, "the Control Store version", func() bool { return versionOf(r) != (controlstore.Version{}) })
			version := versionOf(r)
			// The state machine applies nothing while a View reads it.
			reading, release := make(chan struct{}), make(chan struct{})
			go s.machine.View(func(controlstore.View) { close(reading); <-release })
			<-reading
			const entries = 100
			answers := make(chan error, entries)
			for i := range entries {
				cmd := controlstore.Command{Version: version, At: c.clk.Now().UTC(), Ops: []controlstore.Op{controlstore.Put{Bucket: "a", Key: strconv.Itoa(i), Value: []byte("{}")}}}
				if tt.halted && i == 1 {
					cmd.Version.Minor += 2
				}
				data, err := controlstore.EncodeCommand(cmd)
				if err != nil {
					t.Fatal(err)
				}
				before := s.r.CommitIndex()
				go func() { answers <- s.wait(context.Background(), func() hraft.Future { return s.r.Apply(data, 0) }) }()
				waitFor(t, "the entry to commit", func() bool { return s.r.CommitIndex() > before })
			}
			stopped := make(chan struct{})
			stop := func() { defer close(stopped); r.stop() }
			if tt.halted {
				close(release)
				waitFor(t, "the halt", func() bool { return s.Halted() != nil })
				go stop()
			} else {
				go stop()
				waitFor(t, "the store to close", func() bool { return s.check() != nil })
				close(release)
			}
			bound := time.After(waitBound)
			for i := range entries {
				select {
				case err := <-answers:
					if err != nil {
						t.Errorf("an entry was answered with %v", err)
					}
				case <-bound:
					t.Fatalf("%d of %d entries were answered", i, entries)
				}
			}
			select {
			case <-stopped:
			case <-bound:
				t.Fatal("the store did not stop")
			}
		})
	}
}

// TestStopWithoutAQuorum: a leader that lost the other voters stops too: an
// entry that cannot commit is answered once raft's leader lease ends.
func TestStopWithoutAQuorum(t *testing.T) {
	c, rs := three(t)
	l := c.leader()
	for _, r := range others(rs, l) {
		r.stop()
	}
	answer := make(chan error, 1)
	go func() {
		_, err := l.store.Propose(context.Background(), controlstore.Proposal{Ops: []controlstore.Op{controlstore.Put{Bucket: "a", Key: "b", Value: []byte("{}")}}})
		answer <- err
	}()
	stopped := make(chan struct{})
	go func() { defer close(stopped); l.stop() }()
	bound := time.After(waitBound)
	select {
	case <-stopped:
	case <-bound:
		t.Fatal("the store did not stop")
	}
	select {
	case err := <-answer:
		if err == nil {
			t.Error("an entry committed without a quorum")
		}
	case <-bound:
		t.Fatal("the proposer was not answered")
	}
}

// TestRestoreIntoAUsedDirectory: a restore takes an empty data directory, and
// leaves any other one as it is, with RZ-CP-015.
func TestRestoreIntoAUsedDirectory(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "x")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := RestoreConfig{DataDir: dir, BinaryVersion: "0.2.0"}
	if _, err := Restore(boundedCtx(t), strings.NewReader(""), cfg); !errors.Is(err, controlstore.ErrBackup) || !strings.Contains(err.Error(), "not an empty Control Store") {
		t.Errorf("Restore into a used directory = %v, want RZ-CP-015", err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Errorf("the file of the used directory is gone: %v", err)
	}
}

// TestBackupWithoutAnObject: a backup fails with RZ-CP-015 when an object that
// the state references is on no replica.
func TestBackupWithoutAnObject(t *testing.T) {
	c := newCluster(t)
	r := c.bootstrap()
	plan := controlstore.Object{Kind: controlstore.KindPlan, Format: "plan.v1", Data: []byte("p")}
	c.propose(controlstore.Proposal{Content: []controlstore.Object{plan}, Ops: []controlstore.Op{
		controlstore.Put{Bucket: "rollouts", Key: "r", Refs: []controlstore.Digest{plan.Digest()}},
	}})
	r.store.content.Remove(plan.Digest())
	if _, err := r.store.Backup(boundedCtx(t), io.Discard); !errors.Is(err, controlstore.ErrBackup) {
		t.Errorf("a backup without an object = %v, want RZ-CP-015", err)
	}
}
