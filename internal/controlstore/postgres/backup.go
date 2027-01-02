// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"io"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/backupstream"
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

// OpenBackup takes the state a backup writes: the content is pinned first, so
// no object that a later entry releases goes before the backup holds it, then
// the state machine's snapshot is taken. An object this replica lacks comes
// from the database.
func (s *Store) OpenBackup() (controlstore.BackupSource, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	unpin := s.content.Pin()
	return backupstream.Open(s.machine.Snapshot(), s.cfg.BinaryVersion, s.object, unpin), nil
}
