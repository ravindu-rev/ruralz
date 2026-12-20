// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package audit is the audit entry of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Audit and security",
// docs/architecture/08-security-and-identity.md "Audit log" and
// "Compliance"). Every state change commits one entry through Raft before
// the write returns, in the change's own entry: its time, actor, role,
// action, target, any digests, source address and result, never a secret.
// The Control Store numbers entries and seals them into hash-chained
// segments; an entry's bytes are the RFC 8785 canonical JSON of Entry, so
// they never depend on the encoder.
package audit

import (
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/signed"
)

// Actions this build records, from the Compliance table.
const (
	// ActionConfigApplied: a replica applied a process configuration
	// file; the target is the replica, the digest the file's.
	ActionConfigApplied = "control.config.applied"
	// ActionCACreated: the first serve generated or loaded a CA.
	ActionCACreated = "control.ca.created"
	// ActionReplicaJoined: a join token was redeemed and a pending
	// member recorded.
	ActionReplicaJoined = "control.replica.joined"
	// ActionTrustPolicyChanged: a trust policy, anchor set, root link or
	// signing key changed.
	ActionTrustPolicyChanged = "trust-policy.changed"
	// ActionFinalized: an upgrade was finalized, by an operator or the
	// timed soak; the entry commits with the version advance.
	ActionFinalized = "control.finalized"
)

// Actor kinds.
const (
	// ActorSystem is Ruralz Control itself, such as a replica applying
	// its configuration.
	ActorSystem = "system"
	// ActorReplica is a replica, by server ID.
	ActorReplica = "replica"
	// ActorJoinToken is a join token's redeemer, by token ID.
	ActorJoinToken = "join-token"
)

// Results.
const (
	ResultSuccess = "success"
	ResultFailure = "failure"
)

// Actor is who acted: a kind and a name, such as a user, an API token's
// ID, a Node's node.id or a replica's server ID.
type Actor struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Entry is one audit entry.
type Entry struct {
	Time    time.Time `json:"time"`
	Actor   Actor     `json:"actor"`
	Role    string    `json:"role,omitempty"`
	Action  string    `json:"action"`
	Target  string    `json:"target,omitempty"`
	Digests []string  `json:"digests,omitempty"`
	Source  string    `json:"source,omitempty"`
	Result  string    `json:"result"`
}

// Encode returns the entry's bytes, its canonical JSON, after checking
// that it names an actor, an action and a result.
func (e Entry) Encode() ([]byte, error) {
	if e.Time.IsZero() || e.Actor.Kind == "" || e.Action == "" || (e.Result != ResultSuccess && e.Result != ResultFailure) {
		return nil, errors.New("audit: an entry needs a time, an actor, an action and a result")
	}
	e.Time = e.Time.UTC()
	b, err := signed.Canonical(e)
	if err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	return b, nil
}
