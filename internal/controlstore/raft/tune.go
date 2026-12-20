// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// SetTimedSoak changes the timed soak while the store runs, as a reload
// of controlStore.finalizeAfter does (docs/architecture/04-control-plane-and-gitops.md
// "Finalizing an upgrade"): zero stops finalizing without an operator,
// and a positive soak needs Config.TimedFinalizeAudit.
func (s *Store) SetTimedSoak(d time.Duration) error {
	switch {
	case d < 0:
		return fmt.Errorf("%w: a negative timed soak", controlstore.ErrInvalid)
	case d > 0 && s.cfg.TimedFinalizeAudit == nil:
		return fmt.Errorf("%w: a timed soak needs its audit entry", controlstore.ErrInvalid)
	}
	s.soak.Store(int64(d))
	s.retune()
	return nil
}

// SetAuditRetention changes the audit retention while the store runs, as
// a reload of audit.retentionDays does; zero is DefaultAuditRetention.
func (s *Store) SetAuditRetention(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("%w: a negative audit retention", controlstore.ErrInvalid)
	}
	if d == 0 {
		d = controlstore.DefaultAuditRetention
	}
	s.retention.Store(int64(d))
	s.retune()
	return nil
}

// timedSoak returns the current timed soak.
func (s *Store) timedSoak() time.Duration { return time.Duration(s.soak.Load()) }

// auditRetention returns the current audit retention.
func (s *Store) auditRetention() time.Duration { return time.Duration(s.retention.Load()) }

// tuned returns a channel closed at the next SetTimedSoak or
// SetAuditRetention.
func (s *Store) tuned() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tunedCh
}

// retune wakes the loops waiting on tuned.
func (s *Store) retune() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.tunedCh)
	s.tunedCh = make(chan struct{})
}
