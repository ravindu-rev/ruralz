// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
)

// None stands for no Rollout in a Transition: before it is recorded, and
// after a rejected revert was discarded.
const None fleet.RolloutState = ""

// Transition is one arrow between Rollout states.
type Transition struct {
	From, To fleet.RolloutState
}

// Transitions returns every transition a Rollout may make, those of
// docs/architecture/04-control-plane-and-gitops.md Figure 3 and no other.
func Transitions() []Transition {
	const (
		pending     = fleet.RolloutPending
		canary      = fleet.RolloutCanary
		progressing = fleet.RolloutProgressing
		paused      = fleet.RolloutPaused
		complete    = fleet.RolloutComplete
		rolledBack  = fleet.RolloutRolledBack
		failed      = fleet.RolloutFailed
	)
	return []Transition{
		{None, pending},
		{pending, None},
		{pending, canary},
		{pending, progressing},
		{canary, progressing},
		{canary, paused},
		{canary, rolledBack},
		{canary, failed},
		{progressing, complete},
		{progressing, paused},
		{progressing, rolledBack},
		{progressing, failed},
		{paused, canary},
		{paused, progressing},
		{paused, rolledBack},
		{paused, failed},
	}
}

// Allowed reports whether a Rollout may go from one state to another.
func Allowed(from, to fleet.RolloutState) bool {
	return slices.Contains(Transitions(), Transition{From: from, To: to})
}
