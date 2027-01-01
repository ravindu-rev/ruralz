// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upkeep

import (
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// SetTimedSoak changes the timed soak while the store runs, as a reload
// of controlStore.finalizeAfter does (docs/architecture/04-control-plane-and-gitops.md
// "Finalizing an upgrade"): zero stops finalizing without an operator,
// and a positive soak needs Config.TimedFinalizeAudit.
func (k *Keeper) SetTimedSoak(d time.Duration) error {
	switch {
	case d < 0:
		return fmt.Errorf("%w: a negative timed soak", controlstore.ErrInvalid)
	case d > 0 && k.cfg.TimedFinalizeAudit == nil:
		return fmt.Errorf("%w: a timed soak needs its audit entry", controlstore.ErrInvalid)
	}
	k.soak.Store(int64(d))
	k.retune()
	return nil
}

// SetAuditRetention changes the audit retention while the store runs, as
// a reload of audit.retentionDays does; zero is DefaultAuditRetention.
func (k *Keeper) SetAuditRetention(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("%w: a negative audit retention", controlstore.ErrInvalid)
	}
	if d == 0 {
		d = controlstore.DefaultAuditRetention
	}
	k.retention.Store(int64(d))
	k.retune()
	return nil
}

// timedSoak returns the current timed soak.
func (k *Keeper) timedSoak() time.Duration { return time.Duration(k.soak.Load()) }

// auditRetention returns the current audit retention.
func (k *Keeper) auditRetention() time.Duration { return time.Duration(k.retention.Load()) }

// tuned returns a channel closed at the next SetTimedSoak or
// SetAuditRetention.
func (k *Keeper) tuned() <-chan struct{} {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tunedCh
}

// retune wakes the loops waiting on tuned.
func (k *Keeper) retune() {
	k.mu.Lock()
	defer k.mu.Unlock()
	close(k.tunedCh)
	k.tunedCh = make(chan struct{})
}
