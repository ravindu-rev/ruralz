// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// Pause returns a Rollout paused by an operator, what ruralz rollout pause
// asks for: its Nodes stay on the Revisions they run until it is resumed or
// rolled back. A Rollout that paused because too few Nodes were connected
// stays paused once they return. RZ-CP-008 for one that is not under way.
func Pause(r fleet.Rollout, by string, now time.Time) (fleet.Rollout, error) {
	switch {
	case r.Revert != nil:
		return r, errcode.Errorf(CodeTransition, "rollout %s is being reverted", r.ID)
	case r.State == fleet.RolloutPaused && r.Short:
		r.Short = false
	case r.State == fleet.RolloutCanary || r.State == fleet.RolloutProgressing:
		r.PausedFrom, r.State = r.State, fleet.RolloutPaused
	default:
		return r, errcode.Errorf(CodeTransition, "rollout %s is %s, not canary or progressing", r.ID, r.State)
	}
	r.PausedBy, r.Code, r.Reason = by, "", "paused by "+by
	r.UpdatedAt = now.UTC()
	return r, nil
}

// Resume returns a paused Rollout continued, what ruralz rollout resume asks
// for: it takes up its persisted plan in the state it was paused from. One
// that a gate or the lagging threshold paused leaves both behind for the
// batches dispatched, and one that waits for its Nodes to return, paused
// or still pending, goes on with those connected and gives the others no
// grace. RZ-CP-006 for a revert that awaits its approval, and RZ-CP-008 for
// a Rollout with nothing to resume.
func Resume(r fleet.Rollout, now time.Time) (fleet.Rollout, error) {
	switch {
	case r.Revert != nil:
		return r, errcode.Errorf(CodeTransition, "rollout %s is being reverted", r.ID)
	case r.State == fleet.RolloutPending && !r.Held.Released():
		return r, errcode.Errorf(CodeHeld, "rollout %s awaits its approval", r.ID)
	case r.State == fleet.RolloutPending:
		if r.AnyMembers {
			return r, errcode.Errorf(CodeTransition, "rollout %s was resumed already", r.ID)
		}
		r.AnyMembers = true
		return r, nil
	case r.State != fleet.RolloutPaused:
		return r, errcode.Errorf(CodeTransition, "rollout %s is %s, not paused", r.ID, r.State)
	}
	switch {
	case r.Short:
		r.AnyMembers, r.Away = true, false
	case r.PausedBy == "":
		r.Waived = r.Dispatched
	}
	r.State, r.PausedFrom = r.PausedFrom, ""
	r.PausedBy, r.Short, r.Code, r.Reason = "", false, "", ""
	r.UpdatedAt = now.UTC()
	return r, nil
}

// Rollback returns a Rollout that delivers its previous Revision again, what
// ruralz rollout rollback asks for; one already reverting is returned
// unchanged. RZ-CP-008 for one that is not under way: a pending Rollout
// delivered nothing, and a complete one is reverted with ruralz rollout
// start. RZ-CP-023 when the previous Revision holds a revoked API key hash,
// as tombstoned says.
func Rollback(r fleet.Rollout, by string, tombstoned bool, now time.Time) (fleet.Rollout, error) {
	switch {
	case r.Revert != nil && !r.State.Terminal():
		return r, nil
	case r.State != fleet.RolloutCanary && r.State != fleet.RolloutProgressing && r.State != fleet.RolloutPaused:
		return r, errcode.Errorf(CodeTransition, "rollout %s is %s, not canary, progressing or paused", r.ID, r.State)
	case tombstoned && !r.Previous.IsZero():
		return r, errcode.Errorf(CodeTombstoned, "the previous Revision %s holds a revoked API key hash", r.Previous)
	}
	r.Revert = &fleet.Revert{At: now.UTC(), By: by}
	r.Code, r.Reason = "", "rolled back by "+by
	return r, nil
}
