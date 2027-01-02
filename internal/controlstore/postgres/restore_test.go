// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// backedUp returns a backup of a deployment of one replica, which stays as it
// is, stopped.
func backedUp(d *deployment) (*replica, []byte) {
	d.t.Helper()
	r := d.start("a")
	plan := object(controlstore.KindPlan, "nodes")
	r.mustPropose(controlstore.Proposal{Content: []controlstore.Object{plan}, Ops: []controlstore.Op{
		controlstore.Put{Bucket: "rollouts", Key: "r", Value: []byte("pending"), Refs: []controlstore.Digest{plan.Digest()}},
	}})
	var buf bytes.Buffer
	var err error
	d.do("a backup", time.Minute, func() { _, err = r.Backup(context.Background(), &buf) })
	if err != nil {
		d.t.Fatalf("Backup: %v", err)
	}
	r.stop()
	return r, buf.Bytes()
}

// restoring returns an empty deployment on the clock of d, the replica that a
// restore is to fill, and its configuration.
func restoring(d *deployment) (*replica, RestoreConfig) {
	next := &deployment{t: d.t, clk: d.clk, db: newMemory(d.clk), versions: map[controlstore.ServerID]string{}}
	r := next.add("restored")
	return r, RestoreConfig{
		DataDir: r.dir, BinaryVersion: testVersion, Plan: controlstore.RestorePlan{
			ServerID: r.id, Address: address(r.id), AnchorSet: controlstore.AnchorSet{Version: 9, Epoch: 9, Signed: []byte("root")},
			Fork: []byte("fork"), At: testStart,
		},
		tables: r.db, waits: d.clk, jitter: func(time.Duration) time.Duration { return 0 },
	}
}

// restoreWithin runs a restore while time passes, for limit at most.
func restoreWithin(ctx context.Context, d *deployment, limit time.Duration, backup io.Reader, cfg RestoreConfig) error {
	d.t.Helper()
	var err error
	d.do("a restore", limit, func() { _, err = Restore(ctx, backup, cfg) })
	return err
}

// TestRestoreSettlesABrokenCommit: a restore whose connection broke under its
// transaction asks the database what became of it, and writes again only what
// is not there. The deployment of the last attempt is that of the data
// directory.
func TestRestoreSettlesABrokenCommit(t *testing.T) {
	for _, tc := range []struct {
		name string
		fs   []fault
	}{
		{"after the commit", []fault{faultLost}},
		{"before the commit", []fault{faultBroken}},
		{"again and again", []fault{faultBroken, faultRefused, faultBroken, faultLost, faultRefused}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T, d *deployment) {
				_, backup := backedUp(d)
				r, cfg := restoring(d)
				r.db.once("restore", tc.fs...)
				if err := restoreWithin(context.Background(), d, settlePatience, bytes.NewReader(backup), cfg); err != nil {
					t.Fatalf("Restore = %v", err)
				}
				m, ok, err := readMarker(r.dir)
				if held := r.d.db.copied(); err != nil || !ok || m.Store != held.store || m.at() != held.head || m.Index == 0 {
					t.Errorf("the data directory says %+v, %v, and the database holds the deployment %s up to %+v", m, err, held.store, held.head)
				}
				r.open()
				r.joined()
				if got := r.audits(); len(got) != 1 || got[0] != "fork" {
					t.Errorf("the audit log of the restored deployment holds %q, want one fork", got)
				}
			})
		})
	}
}

// TestRestoreOfUnknownOutcome: when the database does not say what became of
// the transaction, or the operator does not wait for that, the error says so
// and what to do before the next attempt. The data directory is empty then.
func TestRestoreOfUnknownOutcome(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		_, backup := backedUp(d)
		r, cfg := restoring(d)
		r.db.faulty(func(op string) fault {
			if op == "restore" {
				return faultBroken
			}
			return faultNone
		})
		for name, leaves := range map[string]bool{"a database that stays away": false, "an operator who leaves": true} {
			ctx, cancel := context.WithCancel(context.Background())
			if leaves {
				d.clk.AfterFunc(time.Second, cancel)
			}
			began := d.clk.Now()
			err := restoreWithin(ctx, d, settlePatience+2*retryMax, bytes.NewReader(backup), cfg)
			cancel()
			if !errors.Is(err, controlstore.ErrBackup) || !errors.Is(err, errOutcomeUnknown) ||
				!strings.Contains(err.Error(), "not known") || !strings.Contains(err.Error(), "DROP SCHEMA IF EXISTS ruralz CASCADE") {
				t.Errorf("Restore with %s = %v, want RZ-CP-015 that tells what to do", name, err)
			}
			if took := d.clk.Since(began); leaves && took > retryMax || !leaves && took < settlePatience {
				t.Errorf("Restore with %s took %s", name, took)
			}
			if left := leftBehind(r.dir, r.d.db.copied().store); left != "" {
				t.Errorf("Restore with %s left %s", name, left)
			}
		}
	})
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int
}

// Read implements io.Reader.
func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestRestoreNeedsAnEmptyTarget: a restore refuses a database with a Control
// Store before it reads the objects of the backup, and a data directory that is
// in use before it reads anything, and leaves both as they are.
func TestRestoreNeedsAnEmptyTarget(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		old, backup := backedUp(d)
		r, cfg := restoring(d)
		cfg.tables = old.db
		// The backup goes on after its snapshot, which does not hold that.
		long := bytes.Repeat([]byte("x"), 1<<20)
		in := &countingReader{r: io.MultiReader(bytes.NewReader(backup), bytes.NewReader(long))}
		before := d.db.copied()
		err := restoreWithin(context.Background(), d, time.Minute, in, cfg)
		if !errors.Is(err, controlstore.ErrBackup) || !errors.Is(err, errOtherDeployment) || !strings.Contains(err.Error(), "DROP SCHEMA ruralz CASCADE") {
			t.Errorf("Restore into a database with a Control Store = %v, want RZ-CP-015 that says so", err)
		}
		if in.n > len(long) {
			t.Errorf("Restore read %d bytes of a backup that it refuses", in.n)
		}
		if after := d.db.copied(); after.store != before.store || after.head != before.head {
			t.Errorf("the deployment in the database changed from %s to %s", before.store, after.store)
		}
		if left := leftBehind(r.dir, ""); left != "" {
			t.Errorf("Restore left %s", left)
		}

		cfg.tables, cfg.DataDir = r.db, old.dir
		in = &countingReader{r: bytes.NewReader(backup)}
		if err := restoreWithin(context.Background(), d, time.Minute, in, cfg); !errors.Is(err, controlstore.ErrBackup) || in.n != 0 {
			t.Errorf("Restore into a used data directory = %v, after %d bytes of the backup, want RZ-CP-015 at once", err, in.n)
		}
		if _, ok, err := readMarker(old.dir); !ok || err != nil {
			t.Errorf("the used data directory lost its marker: %v", err)
		}
	})
}

// TestRestoreKeepsWhatItIsTold: the files that were there before a restore stay
// after it, also after one that failed.
func TestRestoreKeepsWhatItIsTold(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		_, backup := backedUp(d)
		r, cfg := restoring(d)
		cfg.Keep = []string{"prepared.json"}
		if err := os.MkdirAll(r.dir, 0o750); err != nil {
			t.Fatal(err)
		}
		kept := filepath.Join(r.dir, "prepared.json")
		if err := os.WriteFile(kept, []byte("key"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := restoreWithin(context.Background(), d, time.Minute, bytes.NewReader(backup[:len(backup)-1]), cfg); err == nil {
			t.Error("Restore takes a backup without its end")
		}
		if entries, err := os.ReadDir(r.dir); err != nil || len(entries) != 1 {
			t.Errorf("after a restore that failed the data directory holds %v, %v, want the kept file alone", entries, err)
		}
		if err := restoreWithin(context.Background(), d, time.Minute, bytes.NewReader(backup), cfg); err != nil {
			t.Errorf("Restore = %v", err)
		}
		if b, err := os.ReadFile(kept); err != nil || string(b) != "key" { //nolint:gosec // G304: a file under t.TempDir.
			t.Errorf("the kept file holds %q, %v", b, err)
		}
	})
}

// TestPredecessorHaltsOnARestoredDatabase: a replica of the deployment that was
// backed up does not serve the one that a restore wrote in its place.
func TestPredecessorHaltsOnARestoredDatabase(t *testing.T) {
	bubble(t, func(t *testing.T, d *deployment) {
		old, backup := backedUp(d)
		r, cfg := restoring(d)
		if err := restoreWithin(context.Background(), d, time.Minute, bytes.NewReader(backup), cfg); err != nil {
			t.Fatalf("Restore = %v", err)
		}
		old.db = &access{m: r.d.db}
		old.open()
		if h := old.halted(controlstore.HaltDatabase); !strings.Contains(h.Error(), "belongs to deployment") {
			t.Errorf("the replica halted with %v", h)
		}
	})
}
