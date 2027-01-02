// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package audit is the audit entry of Ruralz Control
// (docs/architecture/04-control-plane-and-gitops.md "Audit and security",
// docs/architecture/08-security-and-identity.md "Audit log" and
// "Compliance"). Every state change commits one audit entry before the
// write returns, in the change's own entry of the Control Store's log: its
// time, actor, role, action, target, any digests, source address and result,
// never a secret.
// The Control Store numbers entries and seals them into hash-chained
// segments; an entry's bytes are the RFC 8785 canonical JSON of Entry, so
// they never depend on the encoder.
package audit

import (
	"bytes"
	"encoding/json"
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
	// member recorded, or, where the Control Store is in PostgreSQL, a
	// replica became a member, or came back at another address.
	ActionReplicaJoined = "control.replica.joined"
	// ActionTrustPolicyChanged: a trust policy, anchor set, root link or
	// signing key changed.
	ActionTrustPolicyChanged = "trust-policy.changed"
	// ActionBackupCreated: a backup completed or failed, or a Node
	// revocation list was downloaded.
	ActionBackupCreated = "control.backup.created"
	// ActionRestored: a restore completed; the entry is the restored audit
	// log's fork record.
	ActionRestored = "control.restored"
	// ActionFinalized: an upgrade was finalized, by an operator or the
	// timed soak; the entry commits with the version advance.
	ActionFinalized = "control.finalized"
	// ActionJoinTokenIssued: a join token was minted.
	ActionJoinTokenIssued = "control.join-token.issued"
	// ActionReplicaChanged: the Clusters that a regional relay may serve were
	// changed; the target names those before and after.
	ActionReplicaChanged = "control.replica.changed"
	// ActionReplicaRemoved: a voter or pending member, or a regional relay, was
	// removed and its peer certificates revoked.
	ActionReplicaRemoved = "control.replica.removed"
	// ActionLeadershipTransferred: leadership moved off a replica on
	// request.
	ActionLeadershipTransferred = "control.leadership.transferred"
	// ActionSessionCreated, ActionSessionFailed, ActionSessionRevoked:
	// a sign-in, the sign-in failures of one minute, and a session or API
	// token revoked.
	ActionSessionCreated = "session.created"
	ActionSessionFailed  = "session.failed"
	ActionSessionRevoked = "session.revoked"
	// ActionTokenCreated: an API token or the bootstrap credential was
	// issued.
	ActionTokenCreated = "token.created"
	// ActionUserChanged: a local account was created, enrolled or
	// deleted.
	ActionUserChanged = "user.changed"
	// ActionBindingChanged: a role binding was created or deleted.
	ActionBindingChanged = "rbac.binding.changed"
	// ActionSourceChanged and ActionCRDChanged: a Git source, credential
	// reference or CRD changed.
	ActionSourceChanged = "source.changed"
	ActionCRDChanged    = "crd.changed"
	// ActionDefinitionChanged: an Environment or Cluster definition was
	// applied or deleted.
	ActionDefinitionChanged = "definition.changed"
	// ActionRevisionRecorded, ActionRevisionPushed: a Revision was built
	// and signed, or pushed by ruralz bundle push.
	ActionRevisionRecorded = "revision.recorded"
	ActionRevisionPushed   = "revision.pushed"
	// ActionRevisionRejected: validation or a digest check failed.
	ActionRevisionRejected = "revision.rejected"
	// ActionRevisionTombstoned: a Revision stopped being a rollback
	// target.
	ActionRevisionTombstoned = "revision.tombstoned"
	// ActionWritebackSubmitted: a Ruralz Console write-back was submitted.
	ActionWritebackSubmitted = "writeback.submitted"
	// ActionRolloutChanged: a promotion or Rollout changed state or was
	// approved.
	ActionRolloutChanged = "rollout.changed"
	// ActionNodeTokenIssued: an Enrollment token was issued.
	ActionNodeTokenIssued = "node.token.issued"
	// ActionNodeEnrolled and ActionNodeRevoked: a Node enrolled, or
	// ruralz node revoke ran.
	ActionNodeEnrolled = "node.enrolled"
	ActionNodeRevoked  = "node.revoked"
	// ActionNodeQuarantined and ActionNodeRedelivered: a Node was
	// quarantined, or its assignment was ordered sent again.
	ActionNodeQuarantined = "node.quarantined"
	ActionNodeRedelivered = "node.redelivered"
	// ActionCredentialRevoked: a revocation entry was added, collected,
	// removed by an operator or refused.
	ActionCredentialRevoked = "credential.revoked" //nolint:gosec // G101: the name of an action, not a credential.
	// ActionSignatureFailed: a signature failed at ingest, on a Node, or
	// on an uploaded anchor set or root link.
	ActionSignatureFailed = "signature.failed"
	// ActionConfirmed: a restored Control Store was confirmed, which ends
	// its restore hold.
	ActionConfirmed = "control.confirmed"
)

// Actor kinds.
const (
	// ActorSystem is Ruralz Control itself, such as a replica applying
	// its configuration.
	ActorSystem = "system"
	// ActorReplica is a replica, by server ID.
	ActorReplica = "replica"
	// ActorRelay is a regional relay, by server ID.
	ActorRelay = "relay"
	// ActorJoinToken is a join token's redeemer, by token ID.
	ActorJoinToken = "join-token"
	// ActorNode is a Node, by node.id.
	ActorNode = "node"
	// ActorGit is a Git source, by the repository's URL without
	// credentials.
	ActorGit = "git"
	// ActorKubernetes is who changed a Kubernetes object, by the field
	// manager the Kubernetes API recorded, which names itself. The name is
	// empty when nobody is known, as after a deletion. What Ruralz Control
	// does with a set of objects is by the source that holds them, such as
	// "namespace shop".
	ActorKubernetes = "kubernetes"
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

// SegmentFormat is the content format of a sealed audit segment.
const SegmentFormat = "ruralz.audit.v1"

// Segment is a sealed audit segment's content: the oldest unsealed
// entries FirstSeq to LastSeq, chained by Prev to the previous segment's
// digest, empty for the first. Its bytes are the RFC 8785 canonical JSON
// of Segment, and its digest the content object's.
type Segment struct {
	Prev     string        `json:"prev,omitempty"`
	FirstSeq uint64        `json:"firstSeq"`
	LastSeq  uint64        `json:"lastSeq"`
	Entries  []SealedEntry `json:"entries"`
}

// SealedEntry is one entry of a segment: its sequence number, the log
// index and time it committed at, and its bytes.
type SealedEntry struct {
	Seq   uint64          `json:"seq"`
	Index uint64          `json:"index"`
	At    time.Time       `json:"at"`
	Data  json.RawMessage `json:"data"`
}

// EncodeSegment returns a segment's canonical bytes, after checking its
// entries run from FirstSeq to LastSeq without a gap.
func EncodeSegment(s Segment) ([]byte, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	for i := range s.Entries {
		s.Entries[i].At = s.Entries[i].At.UTC()
	}
	b, err := signed.Canonical(s)
	if err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	return b, nil
}

// DecodeSegment reads a segment and checks its sequence.
func DecodeSegment(b []byte) (Segment, error) {
	var s Segment
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Segment{}, fmt.Errorf("audit: segment: %w", err)
	}
	if err := s.check(); err != nil {
		return Segment{}, err
	}
	return s, nil
}

// check verifies the entries run from FirstSeq to LastSeq.
func (s Segment) check() error {
	if len(s.Entries) == 0 || s.Entries[0].Seq != s.FirstSeq || s.Entries[len(s.Entries)-1].Seq != s.LastSeq {
		return errors.New("audit: a segment's entries do not span its sequence numbers")
	}
	for i := 1; i < len(s.Entries); i++ {
		if s.Entries[i].Seq != s.Entries[i-1].Seq+1 {
			return fmt.Errorf("audit: a segment skips from %d to %d", s.Entries[i-1].Seq, s.Entries[i].Seq)
		}
	}
	return nil
}
