// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package upkeep is what the replicas of a deployment do for their Control
// Store whatever its driver (docs/architecture/04-control-plane-and-gitops.md
// "Control Store and high availability"): the leader's answers to forwarded
// status, the finalize of an upgrade with the optional timed soak, the audit
// retention and the pruning of Revisions. A driver embeds a Keeper, so the
// rules are the same under each (P1).
package upkeep

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
)

// Config is what a driver gives its Keeper.
type Config struct {
	// Machine holds the committed state.
	Machine *controlstore.Machine
	// Clock runs the finalize soak, the audit retention and the times of
	// status reports.
	Clock  clock.Clock
	Logger *slog.Logger

	// Check returns why this replica takes no call, an error that wraps
	// ErrHalted or ErrClosed, or nil.
	Check func() error
	// CheckLeader returns nil while this replica leads, its barrier
	// applied, else RZ-CP-004 with the leader's address when one is known.
	CheckLeader func() error
	// Commit commits a proposal, ops of the store's own included, as one
	// entry.
	Commit func(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error)
	// Admit, when set, does what a replica's status report means for the
	// membership, on the leader and before the report is judged.
	Admit func(ctx context.Context, st controlstore.ReplicaStatus)
	// StatusHandler serves the status requests of the other kinds on the
	// leader; nil refuses them.
	StatusHandler controlstore.StatusHandler

	// AuditRetention, TimedSoak and TimedFinalizeAudit are the settings of
	// both drivers' Config.
	AuditRetention     time.Duration
	TimedSoak          time.Duration
	TimedFinalizeAudit func(controlstore.FinalizeStatus) []byte
}

// CheckSettings refuses settings no Keeper runs with: a negative duration,
// and a timed soak without the audit entry it commits.
func CheckSettings(auditRetention, timedSoak time.Duration, timedFinalizeAudit func(controlstore.FinalizeStatus) []byte) error {
	switch {
	case timedSoak < 0 || auditRetention < 0:
		return fmt.Errorf("%w: a negative timed soak or audit retention", controlstore.ErrInvalid)
	case timedSoak > 0 && timedFinalizeAudit == nil:
		return fmt.Errorf("%w: a timed soak needs its audit entry", controlstore.ErrInvalid)
	default:
		return nil
	}
}

// Keeper does the driver-neutral work of one replica. Its methods are safe
// for concurrent use.
type Keeper struct {
	cfg     Config
	machine *controlstore.Machine
	clk     clock.Clock
	log     *slog.Logger

	// soak and retention hold the timed soak and the audit retention,
	// which a process configuration reload changes.
	soak      atomic.Int64
	retention atomic.Int64

	mu sync.Mutex
	// tunedCh is closed and replaced at each SetTimedSoak and
	// SetAuditRetention, waking the loops that use them.
	tunedCh chan struct{}
	// live holds the newest status report of each replica this term.
	live map[controlstore.ServerID]controlstore.LiveReport
}

// New returns the Keeper of a replica; a zero audit retention is
// DefaultAuditRetention.
func New(cfg Config) *Keeper {
	k := &Keeper{
		cfg: cfg, machine: cfg.Machine, clk: cfg.Clock, log: cfg.Logger,
		tunedCh: make(chan struct{}), live: map[controlstore.ServerID]controlstore.LiveReport{},
	}
	k.soak.Store(int64(cfg.TimedSoak))
	retention := cfg.AuditRetention
	if retention <= 0 {
		retention = controlstore.DefaultAuditRetention
	}
	k.retention.Store(int64(retention))
	return k
}

// Lead does the leader's own work of one term until ctx ends: the audit
// retention and, where a timed soak may be set, the finalize without an
// operator.
func (k *Keeper) Lead(ctx context.Context) {
	loops, ctx := goroutine.NewGroup(ctx)
	defer loops.Wait()
	loops.Go(func() { k.auditLoop(ctx) })
	if k.cfg.TimedFinalizeAudit != nil {
		loops.Go(func() { k.timedSoakLoop(ctx) })
	}
}

// signal makes a coalescing wake-up.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
