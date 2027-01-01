// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// When the leader takes a snapshot (targets): after as many entries as raft
// waits for, or after that many bytes.
const (
	snapshotEntries = 8192
	snapshotBytes   = 64 << 20
)

// What stays in the log behind a snapshot (targets), so that a replica which
// is a little behind needs no snapshot, as under raft.
const (
	keptEntries = 10240
	keptBytes   = 64 << 20
)

// How often the leader removes what nobody needs any longer (targets): an
// object once no entry has referenced it for contentGrace, which a proposal
// that stores it is far from taking, and letters that nobody took.
const (
	mailInterval    = time.Minute
	mailAge         = time.Minute
	contentInterval = 10 * time.Minute
	contentGrace    = time.Hour
)

// noteSnapshot notes that the database has a snapshot at index, which the next
// status report says, and reports whether that is news.
func (s *Store) noteSnapshot(index uint64) bool {
	for {
		newest := s.newest.Load()
		if index <= newest {
			return false
		}
		if s.newest.CompareAndSwap(newest, index) {
			break
		}
	}
	s.logged.Store(0)
	signal(s.reportCh)
	return true
}

// snapshotDue reports whether the log since the newest snapshot is long
// enough for another one, or advances the Control Store version: no entry of
// the version before may stay behind a snapshot past that
// (docs/engineering/04-release-versioning-and-compatibility.md "Ruralz
// Control upgrades").
func (s *Store) snapshotDue() bool {
	newest := s.newest.Load()
	var index, advance uint64
	s.machine.View(func(v controlstore.View) {
		index = v.Index()
		if a, ok := v.LastAdvance(); ok {
			advance = a.Index
		}
	})
	return advance > newest || index >= newest+snapshotEntries || s.logged.Load() >= snapshotBytes
}

// snapshotLoop takes the snapshots of a term.
func (s *Store) snapshotLoop(ctx context.Context) {
	for failures := 0; ; {
		if s.snapshotDue() {
			err := s.takeSnapshot(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				s.log.WarnContext(ctx, "store a snapshot", slog.String(catalog.KeyError, err.Error()))
				if s.rclk.Sleep(ctx, s.backoff(failures)) != nil {
					return
				}
				failures++
				continue
			}
			failures = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-s.snapshotCh:
		}
	}
}

// state returns the state of this replica, and how far it got.
func (s *Store) state() (*controlstore.Snapshot, applied) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.machine.Snapshot(), s.applied
}

// takeSnapshot stores the state as the newest snapshot of the database, and
// shortens the log behind it.
func (s *Store) takeSnapshot(ctx context.Context) error {
	snap, at := s.state()
	k := keep{Entries: keptEntries, Bytes: keptBytes}
	snap.View(func(v controlstore.View) {
		if a, ok := v.LastAdvance(); ok {
			k.After = a.Index
		}
	})
	var newest uint64
	if err := s.inBulk(ctx, func(ctx context.Context) error {
		body, end := encoded(snap)
		defer end()
		var err error
		newest, err = s.db.saveSnapshot(ctx, snapshotRow{At: at.position, Term: at.term, TermID: at.termID}, body, k)
		return err
	}); err != nil {
		return err
	}
	if s.noteSnapshot(newest) {
		signal(s.office.announceCh)
	}
	return nil
}

// errCutShort ends the reading of a snapshot whose writing panicked.
var errCutShort = errors.New("the snapshot is cut short")

// encoded returns the bytes of a snapshot, which are written as they are read,
// and the function that ends that. A panic of the writing goes on in that
// function; what was read until then ends with an error.
func encoded(snap *controlstore.Snapshot) (io.Reader, func()) {
	r, w := io.Pipe()
	var writing goroutine.Group
	writing.Go(func() {
		err := errCutShort
		defer func() { _ = w.CloseWithError(err) }()
		_, err = snap.WriteTo(w)
	})
	return r, func() {
		_ = r.Close()
		writing.Wait()
	}
}

// sweepLoop removes, in a term, what nobody needs any longer.
func (s *Store) sweepLoop(ctx context.Context) {
	timer := s.rclk.NewTimer(mailInterval)
	defer timer.Stop()
	contentDue := s.rclk.Now().Add(contentInterval)
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C():
			timer.Reset(mailInterval)
		}
		err := s.dropOldMail(ctx)
		if err == nil && !s.rclk.Now().Before(contentDue) {
			contentDue = s.rclk.Now().Add(contentInterval)
			err = s.sweepContent(ctx)
		}
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "remove what nobody needs any longer from the database", slog.String(catalog.KeyError, err.Error()))
		}
	}
}

// dropOldMail removes the letters that their recipients did not take.
func (s *Store) dropOldMail(ctx context.Context) error {
	return s.inBulk(ctx, func(ctx context.Context) error { return s.db.dropOldMail(ctx, mailAge) })
}

// sweepContent removes the objects that no entry references any longer. While
// a backup of this replica is under way it removes none, as the backup may
// still need to fetch one.
func (s *Store) sweepContent(ctx context.Context) error {
	if s.content.Pinned() {
		return nil
	}
	var refs []controlstore.Digest
	s.machine.View(func(v controlstore.View) { refs = v.References() })
	return s.inBulk(ctx, func(ctx context.Context) error {
		_, err := s.db.sweepContent(ctx, refs, contentGrace)
		return err
	})
}
