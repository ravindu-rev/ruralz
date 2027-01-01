// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/backupstream"
	"github.com/ravindu-rev/ruralz/internal/controlstore/contentdir"
)

// Backup writes the state at one index and every content object it
// references. Failures are RZ-CP-015.
func (s *Store) Backup(ctx context.Context, w io.Writer) (controlstore.BackupInfo, error) {
	src, err := s.OpenBackup()
	if err != nil {
		return controlstore.BackupInfo{}, err
	}
	return backupstream.WriteTo(ctx, w, src)
}

// OpenBackup takes the state a backup writes: the content store is pinned
// first, so no object a later entry releases goes before the backup holds
// it, then the state machine's snapshot is taken. An object this replica
// lacks comes from its peers.
func (s *Store) OpenBackup() (controlstore.BackupSource, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	unpin := s.content.Pin()
	return backupstream.Open(s.machine.Snapshot(), s.cfg.BinaryVersion, s.object, unpin), nil
}

// RestoreConfig configures an offline restore.
type RestoreConfig struct {
	// DataDir is the Control Store to fill; it must not exist or be empty.
	DataDir string
	// Plan is what the restore changes before the replica serves.
	Plan controlstore.RestorePlan
	// BinaryVersion is the restoring binary's product version.
	BinaryVersion string
	// Logger receives raft's records; nil discards.
	Logger *slog.Logger
	// Keep names the files at DataDir's root that may be there before the
	// restore and stay after it, such as the online key restore --prepare
	// wrote; anything else makes the directory non-empty.
	Keep []string
	// Check, when set, inspects the restored state after the whole
	// stream is read and before the Control Store is written; an error
	// fails the restore.
	Check func(*controlstore.Snapshot) error
}

// Restore fills an empty Control Store from a backup stream, under the
// restore rules: the plan's anchor set opens a higher storeEpoch, the
// membership becomes this one voter, old peer certificates are dropped,
// the plan's buckets (sessions and API tokens) are emptied and an audit
// fork record is appended. Serving the directory then elects this replica.
// Every failure is RZ-CP-015 and leaves no Control Store behind.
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
	info, err := backupstream.Restore(ctx, r, backupstream.RestoreOptions{Plan: cfg.Plan, Binary: binary, Check: cfg.Check}, &restoreTarget{cfg: cfg})
	if err != nil {
		if cerr := backupstream.Clear(cfg.DataDir, cfg.Keep); cerr != nil {
			err = errors.Join(err, cerr)
		}
		return fail(err)
	}
	return info, nil
}

// restoreTarget is the data directory a restore fills.
type restoreTarget struct {
	cfg     RestoreConfig
	content *contentdir.Dir
}

// Compile-time check of the contract.
var _ backupstream.Target = (*restoreTarget)(nil)

// Begin creates the directories.
func (t *restoreTarget) Begin(context.Context) error {
	dir := t.cfg.DataDir
	for _, d := range []string{dir, filepath.Join(dir, "raft"), filepath.Join(dir, "snapshots")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	var err error
	t.content, err = contentdir.Open(filepath.Join(dir, "content"), func(controlstore.Digest) bool { return true })
	return err
}

// Put stores one content object.
func (t *restoreTarget) Put(_ context.Context, d controlstore.Digest, h controlstore.ObjectHeader, r io.Reader) error {
	return t.content.Write(d, h, r)
}

// Commit writes the restored state as the newest snapshot, with the
// one-voter configuration, at term 1, so serving the directory elects this
// replica.
func (t *restoreTarget) Commit(_ context.Context, snap *controlstore.Snapshot) error {
	cfg := t.cfg
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	rlog := newRaftLogger(logger)
	snaps, err := hraft.NewFileSnapshotStoreWithLogger(filepath.Join(cfg.DataDir, "snapshots"), snapshotsKept, rlog)
	if err != nil {
		return err
	}
	_, codec := hraft.NewInmemTransport(hraft.ServerAddress(cfg.Plan.Address))
	conf := hraft.Configuration{Servers: []hraft.Server{{Suffrage: hraft.Voter, ID: hraft.ServerID(cfg.Plan.ServerID), Address: hraft.ServerAddress(cfg.Plan.Address)}}}
	sink, err := snaps.Create(hraft.SnapshotVersionMax, snap.Index(), 1, conf, snap.Index(), codec)
	if err != nil {
		return err
	}
	if _, err := snap.WriteTo(sink); err != nil {
		_ = sink.Cancel()
		return err
	}
	if err := sink.Close(); err != nil {
		return err
	}
	logs, err := openLog(filepath.Join(cfg.DataDir, "raft", "raft.db"))
	if err != nil {
		return err
	}
	if err := logs.SetUint64([]byte("CurrentTerm"), 1); err != nil {
		_ = logs.Close()
		return err
	}
	return logs.Close()
}
