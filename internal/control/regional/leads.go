// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package regional

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// neverLeads is what a controlstore.Replica does for a leader, on a relay, which
// never is one: no quorum and no lease has a place for it.
type neverLeads struct{}

// errNeverLeads refuses what only a leader does.
func errNeverLeads() error {
	return controlstore.Errorf(controlstore.ErrNoLeader, "a regional Ruralz Control leads nothing and keeps no log")
}

// AwaitLeadership waits for the end of ctx.
func (neverLeads) AwaitLeadership(ctx context.Context) (controlstore.Leadership, error) {
	<-ctx.Done()
	return controlstore.Leadership{}, ctx.Err()
}

// Leader returns nobody: the replica that feeds the relay knows the leader.
func (neverLeads) Leader() (controlstore.ServerID, string) { return "", "" }

// LeaderInfo is ruralz_control_leader_info, zero on a relay.
func (neverLeads) LeaderInfo() int64 { return 0 }

// WriteQuorum is zero: a relay writes nothing.
func (neverLeads) WriteQuorum(int) int { return 0 }

// LiveReports returns none: the leader gets them.
func (neverLeads) LiveReports() []controlstore.LiveReport { return nil }

// StepDown has nothing to hand over.
func (neverLeads) StepDown(context.Context) error { return nil }

// SetTimedSoak changes nothing: the leader finalizes.
func (neverLeads) SetTimedSoak(time.Duration) error { return nil }

// SetAuditRetention changes nothing: a relay has no audit entries.
func (neverLeads) SetAuditRetention(time.Duration) error { return nil }

// Propose is refused with RZ-CP-004, as is everything after it.
func (neverLeads) Propose(context.Context, controlstore.Proposal) (controlstore.Result, error) {
	return controlstore.Result{}, errNeverLeads()
}

// PutContent is refused.
func (neverLeads) PutContent(context.Context, ...controlstore.Object) error { return errNeverLeads() }

// DialLeader is refused: a relay serves no write that it could forward.
func (neverLeads) DialLeader(context.Context) (net.Conn, error) { return nil, errNeverLeads() }

// TransferLeadership is refused.
func (neverLeads) TransferLeadership(context.Context, controlstore.ServerID) error {
	return errNeverLeads()
}

// RemoveVoter is refused.
func (neverLeads) RemoveVoter(context.Context, controlstore.ServerID, []byte) error {
	return errNeverLeads()
}

// RemoveRelay is refused.
func (neverLeads) RemoveRelay(context.Context, controlstore.ServerID, []byte) error {
	return errNeverLeads()
}

// FinalizeStatus is refused.
func (neverLeads) FinalizeStatus() (controlstore.FinalizeStatus, error) {
	return controlstore.FinalizeStatus{}, errNeverLeads()
}

// Finalize is refused.
func (neverLeads) Finalize(context.Context, []byte) error { return errNeverLeads() }

// SealAudit is refused.
func (neverLeads) SealAudit(context.Context, controlstore.Object, uint64, uint64) error {
	return errNeverLeads()
}

// PruneAudit is refused.
func (neverLeads) PruneAudit(context.Context) (int, error) { return 0, errNeverLeads() }

// PruneRevisions is refused.
func (neverLeads) PruneRevisions(context.Context, func(string, controlstore.Digest) bool) (int, error) {
	return 0, errNeverLeads()
}

// Backup is refused.
func (neverLeads) Backup(context.Context, io.Writer) (controlstore.BackupInfo, error) {
	return controlstore.BackupInfo{}, errNeverLeads()
}

// OpenBackup is refused.
func (neverLeads) OpenBackup() (controlstore.BackupSource, error) { return nil, errNeverLeads() }
