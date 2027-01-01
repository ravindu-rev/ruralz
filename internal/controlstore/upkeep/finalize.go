// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package upkeep

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// FinalizeStatus evaluates the finalize conditions on committed state at
// the store's time.
func (k *Keeper) FinalizeStatus() (controlstore.FinalizeStatus, error) {
	if err := k.cfg.Check(); err != nil {
		return controlstore.FinalizeStatus{}, err
	}
	return k.finalizeStatus(), nil
}

// finalizeStatus evaluates without the state check.
func (k *Keeper) finalizeStatus() controlstore.FinalizeStatus {
	st := k.standing()
	return controlstore.EvaluateFinalize(st.version, st.last, st.members, st.relays, st.reports, k.clk.Now(), k.timedSoak())
}

// Finalize commits the version-advance entry, with its audit entry, once
// every replica and relay reports N, the soak passed and every replica reported a
// snapshot past the previous version-advance entry; RZ-CP-021 otherwise,
// also when another entry moved the state between the check and the
// commit.
func (k *Keeper) Finalize(ctx context.Context, audit []byte) error {
	if err := k.cfg.Check(); err != nil {
		return err
	}
	if err := k.cfg.CheckLeader(); err != nil {
		return err
	}
	return k.finalize(ctx, audit)
}

// finalize checks and commits.
func (k *Keeper) finalize(ctx context.Context, audit []byte) error {
	st := k.finalizeStatus()
	if !st.Ready {
		return controlstore.Errorf(controlstore.ErrFinalize, "%s", strings.Join(st.Blockers, "; "))
	}
	ops := []controlstore.Op{controlstore.AdvanceVersion{From: st.Version, To: st.Target}}
	if len(audit) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: [][]byte{audit}})
	}
	if _, err := k.cfg.Commit(ctx, controlstore.Proposal{Ops: ops}); err != nil {
		if errors.Is(err, controlstore.ErrRejected) {
			return controlstore.Errorf(controlstore.ErrFinalize, "%w", err)
		}
		return err
	}
	return nil
}

// timedSoakLoop finalizes without an operator: once the conditions have
// held without a break for the timed soak's healthy time, the leader
// commits the version advance with the audit entry TimedFinalizeAudit
// builds. It re-evaluates after every applied index, when the due time
// arrives and when SetTimedSoak changes the soak; without a soak it waits.
func (k *Keeper) timedSoakLoop(ctx context.Context) {
	var timer clock.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	due := make(chan struct{}, 1)
	for {
		changed, tuned := k.machine.Changed(), k.tuned()
		st := k.finalizeStatus()
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		if !st.FinalizesAt.IsZero() {
			if st.Ready && !k.clk.Now().Before(st.FinalizesAt) {
				if err := k.finalize(ctx, k.cfg.TimedFinalizeAudit(st)); err != nil && ctx.Err() == nil {
					// Retry at the status-report cadence, as nothing may
					// commit meanwhile.
					k.log.WarnContext(ctx, "timed finalize", slog.String(catalog.KeyError, err.Error()))
					timer = k.clk.AfterFunc(controlstore.ReportInterval, func() { signal(due) })
				}
			} else {
				timer = k.clk.AfterFuncAt(st.FinalizesAt, func() { signal(due) })
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-tuned:
		case <-due:
		}
	}
}
