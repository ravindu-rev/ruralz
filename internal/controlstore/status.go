// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// StatusReplica is the status-forwarding kind of a replica's own status
// report, which the Control Store sends and answers itself.
const StatusReplica = "replicaStatus"

// ReplicaStatus is one replica's status report.
type ReplicaStatus struct {
	ServerID      ServerID `json:"serverId"`
	Address       string   `json:"address"`
	BinaryVersion string   `json:"binaryVersion"`
	AppliedIndex  uint64   `json:"appliedIndex"`
	SnapshotIndex uint64   `json:"snapshotIndex"`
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
// the kinds other than StatusReplica, which followers send with SendStatus.
type StatusHandler func(ctx context.Context, from PeerIdentity, kind string, payload json.RawMessage) (json.RawMessage, error)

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

// LiveReport is the leader's newest status report of one replica.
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
