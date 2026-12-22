// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// RolloutState is a Rollout's state, foundation pack section 8.3's.
type RolloutState string

// Rollout states.
const (
	RolloutPending     RolloutState = "pending"
	RolloutCanary      RolloutState = "canary"
	RolloutProgressing RolloutState = "progressing"
	RolloutPaused      RolloutState = "paused"
	RolloutComplete    RolloutState = "complete"
	RolloutRolledBack  RolloutState = "rolled-back"
	RolloutFailed      RolloutState = "failed"
)

// Terminal reports whether no Rollout leaves the state.
func (s RolloutState) Terminal() bool {
	return s == RolloutComplete || s == RolloutRolledBack || s == RolloutFailed
}

// Rollout is the delivery of one Revision to one Cluster. The Rollout
// engine writes it; the other parts read which Revisions a Cluster
// completed.
type Rollout struct {
	ID          string              `json:"id"`
	Cluster     string              `json:"cluster"`
	Environment string              `json:"environment"`
	Digest      controlstore.Digest `json:"digest"`
	// Previous is the Revision a revert delivers again: the Cluster's last
	// complete one when the Rollout was recorded, zero for its first.
	Previous controlstore.Digest `json:"previous"`
	// Promotion is the promotion the Rollout belongs to; a Rollout without
	// one was started by an operator.
	Promotion string `json:"promotion,omitempty"`
	// Source is the change the Revision came from.
	Source   Source                   `json:"source"`
	State    RolloutState             `json:"state"`
	Strategy v1alpha1.RolloutStrategy `json:"strategy"`
	// StartedBy is the operator who started it, empty for a promotion's.
	StartedBy string    `json:"startedBy,omitempty"`
	At        time.Time `json:"at"`
	UpdatedAt time.Time `json:"updatedAt"`
	// Seq is the last assignmentSeq the Rollout delivered.
	Seq uint64 `json:"seq,omitempty"`
}

// TargetsKept is how many complete Revisions of a Cluster stay rollback
// targets (target) (docs/architecture/08-security-and-identity.md
// "Revocation").
const TargetsKept = 10

// Rollouts returns a Cluster's Rollouts, newest first.
func Rollouts(v controlstore.View, cluster string) ([]Rollout, error) {
	out, err := List[Rollout](v, BucketRollouts, Under(cluster))
	slices.Reverse(out)
	return out, err
}

// ActiveRollout returns a Cluster's Rollout that has not ended; a Cluster
// has at most one (RZ-CP-009).
func ActiveRollout(v controlstore.View, cluster string) (Rollout, bool, error) {
	all, err := Rollouts(v, cluster)
	if err != nil {
		return Rollout{}, false, err
	}
	i := slices.IndexFunc(all, func(r Rollout) bool { return !r.State.Terminal() })
	if i < 0 {
		return Rollout{}, false, nil
	}
	return all[i], true, nil
}

// LastComplete returns a Cluster's last complete Rollout, whose Revision
// is the promoted digest.
func LastComplete(v controlstore.View, cluster string) (Rollout, bool, error) {
	all, err := Rollouts(v, cluster)
	if err != nil {
		return Rollout{}, false, err
	}
	i := slices.IndexFunc(all, func(r Rollout) bool { return r.State == RolloutComplete })
	if i < 0 {
		return Rollout{}, false, nil
	}
	return all[i], true, nil
}

// RollbackTargets returns the last TargetsKept distinct Revisions complete
// in a Cluster, newest first, the promoted digest among them: what a
// revert may name, tombstoned ones included.
func RollbackTargets(v controlstore.View, cluster string) ([]controlstore.Digest, error) {
	all, err := Rollouts(v, cluster)
	if err != nil {
		return nil, err
	}
	var out []controlstore.Digest
	for _, r := range all {
		if r.State != RolloutComplete || slices.Contains(out, r.Digest) {
			continue
		}
		if out = append(out, r.Digest); len(out) == TargetsKept {
			break
		}
	}
	return out, nil
}
