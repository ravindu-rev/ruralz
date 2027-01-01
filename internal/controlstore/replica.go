// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net"
	"time"
)

// Replica is a Store as Ruralz Control runs it: the Store contract, and what
// the replicas of a deployment tell each other. Every driver offers all of
// it, so no feature depends on the driver (P1).
type Replica interface {
	Store

	// Run watches the goroutines of the store until ctx ends: a panic of one
	// goes on in Run, whose caller stops the replica. They end with Shutdown,
	// not with ctx. The library of a driver starts goroutines of its own, and a
	// panic there ends the process.
	Run(ctx context.Context)

	// Waiting says, for an operator, what this replica needs from outside
	// before its Control Store can load, such as a database that does not
	// answer; "" when it needs nothing, or has loaded. That of a regional relay
	// says, once it has loaded, what it needs to serve a Cluster.
	Waiting() string
	// WriteQuorum returns how many of voters voters a write needs: a majority
	// under Raft, and the leader alone where a database keeps the log.
	WriteQuorum(voters int) int

	// StaleAfter returns how long a replica is fresh without word from a
	// leader: Raft's election timeout, or the lease of the database.
	StaleAfter() time.Duration

	// RemoveRelay takes a relay off the record and revokes its server ID,
	// committing audit, the audit entry of the removal, in the same entry. It
	// depends on no quorum beyond that of the write. ErrNotFound when no relay
	// id is on record, and RZ-CP-004 on a replica that does not lead.
	RemoveRelay(ctx context.Context, id ServerID, audit []byte) error

	// LiveReports returns, on the leader, the newest report this term of
	// every member, pending member and relay, ordered by server ID, so a
	// replica whose process configuration differs shows; a follower receives
	// none.
	LiveReports() []LiveReport
	// SendStatus delivers one status-forwarding request of kind to the
	// leader, whose StatusHandler answers it: the way of the Control
	// Stream's ACK, NACK and heartbeat aggregates. The leader answers its
	// own. A refusal is a *StatusError, and with no leader reachable the
	// request fails with RZ-CP-004.
	SendStatus(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error)
	// DialLeader opens a write-forwarding connection to the leader, whose
	// forward Handler re-authorizes each forwarded write as its original
	// principal. RZ-CP-004 when no leader is known or none answers;
	// ErrInvalid on the leader itself, which applies writes directly.
	DialLeader(ctx context.Context) (net.Conn, error)

	// LeaderInfo is ruralz_control_leader_info: 1 while this replica leads.
	LeaderInfo() int64
	// LeaderContactAgeSeconds is ruralz_control_leader_contact_age_seconds:
	// zero while this replica leads, else the age of its last leader
	// contact.
	LeaderContactAgeSeconds() int64

	// SetTimedSoak changes the timed soak while the store runs, as a reload
	// of controlStore.finalizeAfter does: zero stops finalizing without an
	// operator.
	SetTimedSoak(d time.Duration) error
	// SetAuditRetention changes the audit retention while the store runs,
	// as a reload of audit.retentionDays does; zero is
	// DefaultAuditRetention.
	SetAuditRetention(d time.Duration) error
}

// ReportInterval is how often every replica reports its status to the
// leader: the 5 s (target) cadence of status forwarding
// (docs/architecture/04-control-plane-and-gitops.md "Replica roles"). A
// replica also reports at once when the leader changes and after each
// snapshot.
const ReportInterval = 5 * time.Second

// ReportFresh is how old the newest status report of a replica or of a regional
// relay may be while it counts as reporting: three report intervals (target), so
// one lost report raises nothing.
const ReportFresh = 3 * ReportInterval

// SilenceLimit is how long a replica waits for another one that is silent
// (target) (docs/architecture/04-control-plane-and-gitops.md "Replica
// roles"), such as one whose host vanished.
const SilenceLimit = 10 * time.Second

// ErrSilent ends what waited SilenceLimit for another replica that was
// silent.
var ErrSilent = fmt.Errorf("the replica was silent for %s", SilenceLimit)

// PeerConn is one authorized connection of another replica, or of a caller
// that joins, handed to a Handler.
type PeerConn struct {
	net.Conn
	// Class is the class of the connection.
	Class Class
	// Peer is the peer's identity; zero for a Join without a certificate.
	Peer PeerIdentity
	// Certificate is the verified client certificate, nil without one.
	Certificate *x509.Certificate
}

// Handler serves one connection of a class; the connection closes when it
// returns.
type Handler func(ctx context.Context, c *PeerConn)

// RefusesPeer is what the committed state says of a peer on 8092. Of a
// replica: a revoked server ID is refused, and once this replica knows the
// membership, so is one that is neither a member nor pending. Of a relay: it
// is refused unless the deployment has it on record. It returns why, or nil.
func (v View) RefusesPeer(p PeerIdentity) error {
	if p.Role == RoleRelay {
		if _, ok := v.Record(BucketRelays, string(p.ServerID)); !ok {
			return fmt.Errorf("no relay %s is on record", p.ServerID)
		}
		return nil
	}
	switch _, pending := v.PendingMember(p.ServerID); {
	case v.Revoked(p.ServerID):
		return fmt.Errorf("server %s is revoked", p.ServerID)
	case v.KnowsMembers() && !v.IsMember(p.ServerID) && !pending:
		return fmt.Errorf("server %s is neither a member nor pending", p.ServerID)
	default:
		return nil
	}
}
