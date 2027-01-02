// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// The status-forwarding kinds that the Control Store answers itself.
const (
	// StatusReplica is a replica's or a relay's own status report.
	StatusReplica = "replicaStatus"
	// StatusRelayed is a request of a relay, which the replica that feeds the
	// relay passes on with the relay's name: its payload is a RelayedRequest.
	StatusRelayed = "relayed"
	// StatusPosition asks the leader how far it is: the payload of the answer
	// is its Position. Replicas alone ask it.
	StatusPosition = "position"
)

// ReplicaStatus is the status report of one replica, or of one relay.
type ReplicaStatus struct {
	ServerID ServerID `json:"serverId"`
	// Address is that of the replica's 8092, or of the relay's 8091.
	Address       string `json:"address"`
	BinaryVersion string `json:"binaryVersion"`
	AppliedIndex  uint64 `json:"appliedIndex"`
	// SnapshotIndex is zero in a relay's, which takes no snapshot.
	SnapshotIndex uint64 `json:"snapshotIndex"`
	// ConfigDigest is the digest of the process configuration the replica
	// applies.
	ConfigDigest string `json:"configDigest,omitempty"`
}

// StatusRequest is one status-forwarding request: a replica's own report,
// or the payload of another kind.
type StatusRequest struct {
	Kind    string          `json:"kind"`
	Replica *ReplicaStatus  `json:"replica,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// RelayedRequest is a request of a relay on its way to the leader. The leader
// believes the replica that passed it on who the relay is, and reads everything
// else that it has to know of the relay from the relay's record.
type RelayedRequest struct {
	Relay   ServerID      `json:"relay"`
	Request StatusRequest `json:"request"`
}

// StatusResponse answers one request: accepted, a redirect to the leader,
// or a rejection with its RZ code.
type StatusResponse struct {
	Accepted bool            `json:"accepted"`
	Leader   string          `json:"leader,omitempty"`
	Code     string          `json:"code,omitempty"`
	Detail   string          `json:"detail,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
}

// StatusHandler serves, on the leader, the status-forwarding requests of
// the kinds that the Control Store does not answer itself, which followers send
// with SendStatus. Those of a relay come from that relay, whichever replica
// passed them on. An error with an RZ code is the leader's answer: a StatusError with
// that code for who asked. One without is a failure of the leader, after which
// whoever asks goes on looking for another leader.
type StatusHandler func(ctx context.Context, from PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error)

// StatusKind is what the leader does with one status-forwarding kind that the
// Control Store does not answer itself.
type StatusKind struct {
	// Answer answers a request.
	Answer func(ctx context.Context, from PeerIdentity, payload json.RawMessage) (json.RawMessage, error)
	// Relays is set for a kind that a regional relay may send too. Its Answer
	// holds the relay to the Clusters of its record (View.ScopeOf), in the view that
	// it acts on. Every other kind is a replica's alone, so a new one is refused to
	// relays until somebody decides what of it a relay may say.
	Relays bool
}

// StatusError is a status-forwarding request the leader's StatusHandler
// refused, with the RZ code it gave.
type StatusError struct {
	Code   string
	Detail string
}

// Error describes the refusal.
func (e *StatusError) Error() string {
	if e.Code == "" {
		return "controlstore: status request refused: " + e.Detail
	}
	return e.Code + ": " + e.Detail
}

// ForwardedKind checks the kind of a request that SendStatus takes: any but
// the Control Store's own.
func ForwardedKind(kind string) error {
	if kind == "" || kind == StatusReplica {
		return fmt.Errorf("%w: status kind %q", ErrInvalid, kind)
	}
	return nil
}

// Answer returns what SendStatus returns for the leader's response r: its
// payload, or the refusal.
func (r StatusResponse) Answer() (json.RawMessage, error) {
	if !r.Accepted {
		return nil, &StatusError{Code: r.Code, Detail: r.Detail}
	}
	return r.Payload, nil
}

// LiveReport is the leader's newest status report of one replica, or of one
// relay.
type LiveReport struct {
	ServerID      ServerID
	Address       string
	BinaryVersion string
	AppliedIndex  uint64
	SnapshotIndex uint64
	// ConfigDigest is the digest of the replica's process configuration.
	ConfigDigest string
	// At is when the leader received the report.
	At time.Time
}
