// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/backupstream"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/ulid"
)

// settlePatience is how long a restore goes on asking what became of its
// transaction after the connection broke under it (target).
const settlePatience = 30 * time.Second

// RestoreConfig configures an offline restore.
type RestoreConfig struct {
	// DataDir is the data directory of the replica that serves the restored
	// Control Store; it must not exist or be empty.
	DataDir string
	// URL returns the connection string of the database to fill, which must
	// not hold a Control Store.
	URL func() (string, error)
	// Plan is what the restore changes before the replica serves.
	Plan controlstore.RestorePlan
	// BinaryVersion is the restoring binary's product version.
	BinaryVersion string
	// Keep names the files at DataDir's root that may be there before the
	// restore and stay after it, as under the raft driver.
	Keep []string
	// Check, when set, inspects the restored state after the whole stream is
	// read and before the database is written; an error fails the restore.
	Check func(*controlstore.Snapshot) error

	// tables, waits, jitter and migrations, set only by tests, are as in
	// Config.
	tables     tables
	waits      clock.Clock
	jitter     func(time.Duration) time.Duration
	migrations []migration
}

// CheckVacant returns why Restore cannot fill the database whose connection
// string url returns, or nil: it does not answer, this user may not create the
// schema there, or it holds a Control Store. It changes nothing.
func CheckVacant(ctx context.Context, url func() (string, error)) error {
	clk := clock.Real()
	// A panic while a connection opens goes on here, once the others are closed.
	var opening goroutine.Group
	defer opening.Wait()
	db, err := openDatabase(ctx, url, migrations(), clk, opening.Fail)
	if err != nil {
		return err
	}
	defer db.close()
	ctx, cancel := boundedBy(ctx, clk, setUpTimeout)
	defer cancel()
	return db.vacant(ctx)
}

// Restore fills a database without a Control Store from a backup stream, of
// this driver or the other, under the restore rules
// (controlstore.Snapshot.Rebase). The whole backup is read and checked first;
// then one transaction writes it as a deployment with an ID of its own, so a
// replica of the deployment before halts on it. DataDir becomes that of a
// replica which applied what was restored. Every failure is RZ-CP-015 and
// leaves nothing behind; only when the database did not say what became of the
// transaction, the error says that.
func Restore(ctx context.Context, r io.Reader, cfg RestoreConfig) (controlstore.BackupInfo, error) {
	fail := func(err error) (controlstore.BackupInfo, error) {
		return controlstore.BackupInfo{}, controlstore.Errorf(controlstore.ErrBackup, "restore: %w", err)
	}
	binary, err := controlstore.ParseVersion(cfg.BinaryVersion)
	if err != nil {
		return fail(err)
	}
	if err := backupstream.CheckEmpty(cfg.DataDir, cfg.Keep); err != nil {
		return fail(err)
	}
	if cfg.waits == nil {
		cfg.waits = clock.Real()
	}
	if cfg.jitter == nil {
		cfg.jitter = randomPart
	}
	if cfg.migrations == nil {
		cfg.migrations = migrations()
	}
	t := &restoreTarget{cfg: cfg, db: cfg.tables}
	// A panic while a connection opens goes on here, once the restore is undone.
	var opening goroutine.Group
	defer opening.Wait()
	if t.db == nil {
		db, err := openDatabase(ctx, cfg.URL, cfg.migrations, cfg.waits, opening.Fail)
		if err != nil {
			return fail(err)
		}
		t.db = db
	}
	defer t.db.close()
	info, err := backupstream.Restore(ctx, r, backupstream.RestoreOptions{Plan: cfg.Plan, Binary: binary, Check: cfg.Check}, t)
	if err != nil {
		if cerr := backupstream.Clear(cfg.DataDir, cfg.Keep); cerr != nil {
			err = errors.Join(err, cerr)
		}
		return fail(err)
	}
	return info, nil
}

// restoreTarget is the data directory and the database that a restore fills.
type restoreTarget struct {
	cfg     RestoreConfig
	db      tables
	content *contentdir.Dir
}

// Compile-time check of the contract.
var _ backupstream.Target = (*restoreTarget)(nil)

// Begin refuses a database that cannot take the restore before the objects are
// read, and creates the data directory.
func (t *restoreTarget) Begin(ctx context.Context) error {
	ctx, cancel := boundedBy(ctx, t.cfg.waits, setUpTimeout)
	defer cancel()
	if err := t.db.vacant(ctx); err != nil {
		return err
	}
	var err error
	t.content, err = contentdir.Open(filepath.Join(t.cfg.DataDir, contentDir), func(controlstore.Digest) bool { return true })
	return err
}

// Put stores one content object in the data directory, from which Commit takes
// what the restored state references.
func (t *restoreTarget) Put(_ context.Context, d controlstore.Digest, h controlstore.ObjectHeader, r io.Reader) error {
	return t.content.Write(d, h, r)
}

// Commit writes the restored state into the database, as the snapshot where the
// log of the new deployment begins. The data directory says before that this
// replica applied it.
func (t *restoreTarget) Commit(ctx context.Context, snap *controlstore.Snapshot) error {
	store := newID()
	at := position{Index: snap.Index(), Digest: chainStart(store)}
	process, err := ulid.New(t.cfg.waits.Now(), nil)
	if err != nil {
		return err
	}
	if err := writeMarker(t.cfg.DataDir, marker{Store: store, Index: at.Index, Digest: at.Digest, Process: process}); err != nil {
		return err
	}
	res := restoration{Store: store, Snapshot: snapshotRow{At: at}}
	var refs []controlstore.Digest
	snap.View(func(v controlstore.View) {
		version, _ := v.Version()
		res.Schema, refs = schemaFor(t.cfg.migrations, version), v.References()
	})
	res.Content = func(yield func(controlstore.Object, error) bool) {
		for _, d := range refs {
			o, err := t.content.Get(d)
			if !yield(o, err) || err != nil {
				return
			}
		}
	}
	return t.settled(ctx, func() error {
		body, end := encoded(snap)
		defer end()
		res.Body = body
		return t.db.restore(ctx, res)
	})
}

// settled runs write until it is certain what became of it. A transaction that
// was under way when its connection broke may have committed. The next one
// finds out: it cannot begin before the other ended, and writes only what is
// not there.
func (t *restoreTarget) settled(ctx context.Context, write func() error) error {
	err := write()
	if !errors.Is(err, errOutcomeUnknown) {
		return err
	}
	began := t.cfg.waits.Now()
	for failures := 0; ; failures++ {
		if t.cfg.waits.Since(began) >= settlePatience || t.cfg.waits.Sleep(ctx, backoffBy(failures, t.cfg.jitter)) != nil {
			return fmt.Errorf("it is not known whether the database holds the restored Control Store, which nobody can serve then: "+
				"run DROP SCHEMA IF EXISTS ruralz CASCADE before the next attempt: %w", err)
		}
		if err = write(); err == nil || errors.Is(err, errOtherDeployment) {
			return err
		}
	}
}

// vacant implements tables.
func (d *database) vacant(ctx context.Context) error {
	return d.transact(ctx, d.short, func(tx pgx.Tx) (bool, error) {
		there, err := d.prepare(ctx, tx)
		if err == nil && there {
			err = told{errOtherDeployment}
		}
		return false, err
	})
}

// restore implements tables.
func (d *database) restore(ctx context.Context, r restoration) error {
	ctx, step, cancel := d.watched(ctx)
	defer cancel()
	return d.transact(ctx, d.bulk, func(tx pgx.Tx) (bool, error) {
		there, err := d.prepare(ctx, tx)
		if err != nil {
			return false, err
		}
		if there {
			var store string
			if err := tx.QueryRow(ctx, `SELECT store_id FROM ruralz.deployment`).Scan(&store); err != nil || store == r.Store {
				return false, err
			}
			return false, told{errOtherDeployment}
		}
		if err := d.create(ctx, tx, r.Store, r.Schema, r.Snapshot.At); err != nil {
			return false, err
		}
		for o, err := range r.Content {
			if err != nil {
				return false, told{err}
			}
			step()
			if _, err := insertContent(ctx, tx, o.Digest(), o, step); err != nil {
				return false, err
			}
		}
		step()
		err = d.insertSnapshot(ctx, tx, r.Snapshot, &chunkWriter{key: r.Snapshot.At.Index, r: r.Body, step: step})
		step()
		return err == nil, err
	})
}
