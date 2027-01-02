// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"bytes"
	"iter"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Live is what Nodes report over their Control Streams, held in memory and
// never committed: on the leader, every Node any replica holds a stream
// of, which followers forward ACKs and NACKs of at once and heartbeats of
// every 5 s; on a follower, its own streams. The Control Stream servers
// implement it.
type Live interface {
	// Node returns a Node's status; false when no replica has reported the
	// Node since this replica began to lead.
	Node(id string) (NodeStatus, bool)
	// Nodes returns the statuses of a Cluster's Nodes, or with an empty
	// name of every Node, sorted by node.id. A Node that disconnected stays,
	// with Connected false.
	Nodes(cluster string) []NodeStatus
	// Steady returns the last time a replica that holds streams, or a regional
	// relay that may serve the Cluster and does, was lost, came back or became
	// fresh again, or this replica began to lead, whichever is latest. Before a
	// reconnect grace passed since then, a missing Node of the Cluster may only
	// be on its way to another one.
	Steady(cluster string) time.Time
	// Changed returns a channel closed at the next change of any status.
	Changed() <-chan struct{}
}

// MostRun returns the Revision most connected Nodes run and how many do, the
// zero digest when none runs any. Of two that as many run, prefer wins, else
// the lower digest. With the Revision of its last complete Rollout as prefer
// it is what a Cluster adopts after a restore or a rebuild
// (docs/architecture/04-control-plane-and-gitops.md "Rollouts after a
// restore or a rebuild").
func MostRun(nodes iter.Seq[*NodeStatus], prefer controlstore.Digest) (controlstore.Digest, int) {
	counts := map[controlstore.Digest]int{}
	for n := range nodes {
		if n.Connected && !n.ActiveDigest.IsZero() {
			counts[n.ActiveDigest]++
		}
	}
	var most controlstore.Digest
	on := 0
	for d, n := range counts {
		if n > on || (n == on && most != prefer && (d == prefer || bytes.Compare(d[:], most[:]) < 0)) {
			most, on = d, n
		}
	}
	return most, on
}

// DeliveryState is how far the assignment a Node is owed got.
type DeliveryState string

// Delivery states.
const (
	// DeliverySettled: the Node acknowledged its assignment, or is owed
	// none.
	DeliverySettled DeliveryState = "settled"
	// DeliveryPending: the assignment waits for admission, its content, the
	// Node's revocation sequence, a replica that is fresh again or the
	// retry of a transient NACK, or a deterministic NACK refused it; no ACK
	// timeout runs.
	DeliveryPending DeliveryState = "pending"
	// DeliverySent: the ACK timeout runs since the last byte sent.
	DeliverySent DeliveryState = "sent"
	// DeliveryLagging: the assignment and every retry timed out, or the
	// Node still answers it with transient NACKs as long after it was first
	// sent as that would have taken.
	DeliveryLagging DeliveryState = "lagging"
)

// NodeStatus is what a Node last reported.
type NodeStatus struct {
	NodeID  string `json:"nodeId"`
	Cluster string `json:"cluster"`
	// Replica holds, or last held, the Node's stream.
	Replica controlstore.ServerID `json:"replica"`
	// Connected is false after three missed heartbeats, or once the stream
	// ended and the Node opened no other. ConnectedAt is when the Node last
	// connected after being disconnected: a redial within three heartbeats,
	// to any replica, keeps it.
	Connected   bool      `json:"connected"`
	ConnectedAt time.Time `json:"connectedAt"`
	LastSeen    time.Time `json:"lastSeen"`

	BinaryVersion string            `json:"binaryVersion"`
	SchemaLevels  map[string]uint32 `json:"schemaLevels"`
	Ready         bool              `json:"ready"`
	Draining      bool              `json:"draining"`

	// ActiveDigest and LKGDigest are the zero digest for none, each beside
	// the ID of the key that signed the Revision.
	ActiveDigest       controlstore.Digest `json:"activeDigest"`
	ActiveSigningKeyID string              `json:"activeSigningKeyId,omitempty"`
	LKGDigest          controlstore.Digest `json:"lkgDigest"`
	LKGSigningKeyID    string              `json:"lkgSigningKeyId,omitempty"`
	// AnchorSetVersion is the accepted anchor set's, Unix nanoseconds.
	AnchorSetVersion uint64 `json:"anchorSetVersion"`
	// RevocationSeq is the highest revocation sequence the Node
	// acknowledged with a signature this replica verified.
	RevocationSeq uint64 `json:"revocationSeq"`
	// RevokedKeysServed are the revoked IdP keys the Node still saw in
	// their issuer's JWKS. RevokedKeysCut is true when it reported more than
	// a replica keeps, so a key missing here may still be served.
	RevokedKeysServed []ServedKey `json:"revokedKeysServed,omitempty"`
	RevokedKeysCut    bool        `json:"revokedKeysCut,omitempty"`

	// Delivery is the state of the assignment (Epoch, Seq) the Node is
	// owed.
	Delivery DeliveryState `json:"delivery"`
	Owed     AssignmentRef `json:"owed"`
	// Acked is the last assignment the Node acknowledged, by an Ack or by a
	// Hello that matched it.
	Acked AssignmentRef `json:"acked"`
	// Nack is the Node's last NACK of the assignment it is owed, nil once
	// it acknowledged one.
	Nack *NodeNack `json:"nack,omitempty"`
	// RedeliveredAt is the At of the last Redelivery whose Snapshot the
	// Node acknowledged on its stream, zero for none: the record is done.
	RedeliveredAt time.Time `json:"redeliveredAt,omitzero"`
	// RehashFailures counts the re-hashes of the Node's configuration that
	// mismatched since it connected, the last at RehashFailedAt: the time
	// the replica that held the stream noted, which every later report and
	// every leader repeats, so a later time means another failure.
	RehashFailures int       `json:"rehashFailures,omitempty"`
	RehashFailedAt time.Time `json:"rehashFailedAt,omitzero"`

	// Counters are cumulative per rolloutId since the Node activated that
	// Rollout's Revision.
	Counters map[string]Counters `json:"counters,omitempty"`
}

// Refused reports whether the Node answered the assignment it is owed with
// a NACK and has not acknowledged it since. An assignment whose NACK says
// that the failure reproduces is not sent again.
func (s *NodeStatus) Refused() bool { return s.Nack != nil && s.Nack.Assignment == s.Owed }

// Unsent reports whether the assignment the Node is owed was not sent to it
// yet, so that it has nothing to answer.
func (s *NodeStatus) Unsent() bool { return s.Delivery == DeliveryPending && !s.Refused() }

// AssignmentRef names an assignment: its fence and Revision, zero for
// none.
type AssignmentRef struct {
	Epoch  uint64              `json:"epoch"`
	Seq    uint64              `json:"seq"`
	Digest controlstore.Digest `json:"digest"`
}

// NodeNack is a Node's NACK of an assignment.
type NodeNack struct {
	Assignment AssignmentRef `json:"assignment"`
	Code       string        `json:"code"`
	// Deterministic is the Node's claim that the failure reproduces from
	// the Revision, which the Rollout engine checks.
	Deterministic bool      `json:"deterministic"`
	Detail        string    `json:"detail,omitempty"`
	At            time.Time `json:"at"`
	// Count is how many NACKs of the assignment the Node sent.
	Count int `json:"count"`
}

// Counters are a Node's request counts since it activated a Rollout's
// Revision.
type Counters struct {
	Requests     uint64 `json:"requests"`
	ServerErrors uint64 `json:"serverErrors"`
	Rejections   uint64 `json:"rejections"`
}

// ServedKey names one IdP signing key.
type ServedKey struct {
	Issuer string `json:"issuer"`
	KeyID  string `json:"kid"`
}

// Revocations is a replica's signed revocation feed, which the Control
// Stream servers deliver (docs/architecture/08-security-and-identity.md
// "Revocation").
type Revocations interface {
	// Since returns what a Node of a Cluster lacks that holds every entry
	// up to seq: the signed entries after it, in sequence order, and the
	// newest signed high-water mark; false before the Cluster has a mark. An
	// entry may stand for a run of sequences that were collected, so the
	// first may lie at or before seq, and a Node that may have missed what
	// was collected is given the whole feed. The caller does not change the
	// entries.
	Since(cluster string, seq uint64) (entries []signed.Envelope, mark signed.Envelope, ok bool)
	// Covering returns the revocation sequence a Node acknowledges before
	// it is served a Revision: the last one that revokes an API key hash or
	// an auth.basic username the Revision holds, zero for none.
	Covering(cluster string, d controlstore.Digest) uint64
	// Changed returns a channel closed at the next entry or mark.
	Changed() <-chan struct{}
}
