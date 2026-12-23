// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
)

// rolloutHistories returns the seeds of FuzzRollout, by what each is there
// for: together they make every transition of the state table and meet every
// event the property names, random ACKs, NACKs, timeouts and reconnects.
func rolloutHistories() []rolloutHistory {
	const (
		pending     = fleet.RolloutPending
		canary      = fleet.RolloutCanary
		progressing = fleet.RolloutProgressing
		paused      = fleet.RolloutPaused
		complete    = fleet.RolloutComplete
		rolledBack  = fleet.RolloutRolledBack
		failed      = fleet.RolloutFailed
	)
	// The sizes of the histories' Clusters, by their index in sizes.
	const four, none, one, two, three, eight, twenty, forty = 0, 1, 2, 3, 4, 6, 8, 9
	const bob, carol, author = 0, 1, 3
	var s rolloutScript
	return []rolloutHistory{
		// Every arrow of the state table, one reason at least for each.
		{
			name: "a first change completes at once and the next under canary", nodes: twenty,
			script: s.build(kindSound).wait(5 * time.Minute).build(kindSound).wait(10 * time.Minute),
			makes:  []arrow{{noRollout, pending}, {pending, progressing}, {progressing, complete}, {pending, canary}, {canary, progressing}},
		},
		{
			name: "a change completes all at once", nodes: four, setup: setupAllAtOnce,
			script: s.build(kindSound).wait(5 * time.Minute),
			makes:  []arrow{{pending, progressing}, {progressing, complete}},
		},
		{
			name: "the canary set refuses the Revision", nodes: twenty, setup: setupServed,
			script: s.build(kindBroken).wait(10 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "the canary set answers with 5xx", nodes: twenty, setup: setupServed,
			script: s.build(kindErring).wait(10 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "the canary set is not ready", nodes: twenty, setup: setupServed,
			script: s.build(kindUnready).wait(10 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "a failed canary pauses without autoRollback and is rolled back", nodes: twenty, setup: setupServed | setupPauses,
			script: s.build(kindErring).wait(10*time.Minute).then(stepRollback, 0).wait(5 * time.Minute),
			makes:  []arrow{{canary, paused}, {paused, rolledBack}},
		},
		{
			name: "a failed canary is resumed and the next batch fails", nodes: twenty, setup: setupServed | setupPauses,
			script: s.build(kindErring).wait(10*time.Minute).then(stepResume, 0).wait(10 * time.Minute),
			makes:  []arrow{{canary, paused}, {paused, canary}, {canary, progressing}, {progressing, paused}},
		},
		{
			name: "an operator pauses a batch and resumes it", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(90*time.Second).then(stepPause, 0).wait(5*time.Minute).then(stepResume, 0).wait(10 * time.Minute),
			makes:  []arrow{{progressing, paused}, {paused, progressing}, {progressing, complete}},
		},
		{
			name: "an external gate fails a later batch", nodes: twenty, setup: setupServed | setupGated,
			script: s.build(kindSound).wait(90*time.Second).then(stepOutside, int(gateFails)).wait(10 * time.Minute),
			makes:  []arrow{{progressing, rolledBack}},
		},
		{
			name: "a first change fails after some Nodes activated it", nodes: twenty,
			script: s.one(moodSilent).one(moodSilent).one(moodSilent).build(kindSound).wait(15 * time.Minute),
			makes:  []arrow{{progressing, failed}},
		},
		{
			name: "a first change that nobody activated ends rolled-back", nodes: twenty,
			script: s.build(kindBroken).wait(10 * time.Minute),
			makes:  []arrow{{progressing, rolledBack}},
		},
		{
			name: "a canary's revert is not acknowledged", nodes: twenty, setup: setupServed | setupHalf,
			script: s.build(kindErring).wait(10 * time.Second).every(moodSilent).wait(30 * time.Minute),
			makes:  []arrow{{canary, failed}},
		},
		{
			name: "a batch's revert is not acknowledged", nodes: twenty, setup: setupServed | setupGated | setupHalf,
			script: s.build(kindSound).wait(90*time.Second).every(moodSilent).then(stepOutside, int(gateFails)).wait(30 * time.Minute),
			makes:  []arrow{{progressing, failed}},
		},
		{
			name: "a paused Rollout's revert is not acknowledged", nodes: twenty, setup: setupServed | setupPauses | setupHalf,
			script: s.build(kindErring).wait(10*time.Minute).every(moodSilent).then(stepRollback, 0).wait(30 * time.Minute),
			makes:  []arrow{{canary, paused}, {paused, failed}},
		},
		{
			name: "a held revert is rejected", nodes: four, setup: setupServed | setupAllAtOnce,
			script: s.build(kindGuarded).wait(5*time.Minute).build(kindSound).wait(5*time.Minute).then(stepRevert, 1).wait(time.Minute).then(stepReject, 0).wait(5 * time.Minute),
			makes:  []arrow{{pending, noRollout}},
		},

		// The gates.
		{
			name: "a canary that served too little pauses", nodes: twenty, setup: setupServed,
			script: s.build(kindQuiet).wait(10*time.Minute).then(stepResume, 0).wait(10 * time.Minute),
			makes:  []arrow{{canary, paused}, {paused, canary}, {progressing, complete}},
		},
		{
			name: "an external gate without a value pauses", nodes: eight, setup: setupServed | setupGated,
			script: s.then(stepOutside, int(gateEmpty)).build(kindSound).wait(15*time.Minute).then(stepOutside, int(gateHolds)).then(stepResume, 0).wait(10 * time.Minute),
			makes:  []arrow{{canary, paused}, {paused, canary}, {progressing, complete}},
		},
		{
			name: "an external gate finds its value again", nodes: eight, setup: setupServed | setupGated,
			script: s.then(stepOutside, int(gateNaN)).build(kindSound).wait(3*time.Minute).then(stepOutside, int(gateBroken)).wait(time.Minute).then(stepOutside, int(gateHolds)).wait(10 * time.Minute),
			makes:  []arrow{{canary, progressing}, {progressing, complete}},
		},

		// Nodes that answer late, badly or never.
		{
			name: "one Node stays silent", nodes: forty, setup: setupServed,
			script: s.one(moodSilent).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "every Node stays silent", nodes: eight, setup: setupServed | setupAllAtOnce,
			script: s.every(moodSilent).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, rolledBack}},
		},
		{
			name: "every Node answers after the ACK timeout", nodes: eight, setup: setupServed,
			script: s.every(moodSlow).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "every Node answers just in time", nodes: eight, setup: setupServed,
			script: s.every(moodLate).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "every Node refuses twice for the moment", nodes: eight, setup: setupServed,
			script: s.every(moodFlaky).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "every Node refuses for a reason of its own", nodes: eight, setup: setupServed,
			script: s.every(moodLocal).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "one Node claims a NACK that does not reproduce", nodes: forty, setup: setupServed,
			script: s.one(moodClaims).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "every Node claims a NACK that does not reproduce", nodes: eight, setup: setupServed | setupAllAtOnce,
			script: s.every(moodClaims).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, rolledBack}},
		},
		{
			name: "the registry does not answer while a NACK waits for its check", nodes: twenty, setup: setupServed,
			script: s.then(stepOutside, outsideSilent).build(kindBroken).wait(2*time.Minute).then(stepOutside, outsideAnswers).wait(10 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "a NACK is never checked", nodes: twenty, setup: setupServed,
			script: s.then(stepOutside, outsideSilent).build(kindBroken).wait(30 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "every Node loses its stream instead of answering", nodes: eight, setup: setupServed,
			script: s.every(moodGone).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "the Nodes that refuse a change refuse to return too", nodes: twenty, setup: setupServed | setupHalf,
			script: s.build(kindErring).wait(10 * time.Second).every(moodClaims).wait(30 * time.Minute),
			makes:  []arrow{{canary, failed}},
		},

		{
			name: "Nodes in quarantine lose their data", nodes: three, setup: setupServed | setupAllAtOnce | setupPauses,
			script: s.every(moodLocal).build(kindSound).wait(15*time.Minute).then(stepResume, 0).then(stepStreams, streamHalfWiped).wait(2 * time.Minute),
			makes:  []arrow{{progressing, paused}, {paused, progressing}, {progressing, complete}},
		},

		// Streams that end.
		{
			name: "a reconnect storm during a canary", nodes: forty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepStreams, streamSlowStorm).wait(10 * time.Minute),
			makes:  []arrow{{canary, progressing}, {progressing, complete}},
		},
		{
			name: "storms between the batches", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(90*time.Second).then(stepStreams, streamStorm).wait(time.Minute).then(stepStreams, streamStorm).wait(10 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "half the Nodes are gone for long", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(15*time.Second).then(stepStreams, streamHalf10m).wait(30 * time.Minute),
		},
		{
			name: "every Node is gone and the Rollout waits for them", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepStreams, streamAll10m).wait(8 * time.Minute).wait(15 * time.Minute),
			makes:  []arrow{{canary, paused}, {paused, canary}, {progressing, complete}},
		},
		{
			name: "every Node is gone between two batches", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(90*time.Second).then(stepStreams, streamAll10m).wait(8 * time.Minute).wait(15 * time.Minute),
			makes:  []arrow{{progressing, paused}, {paused, progressing}, {progressing, complete}},
		},
		{
			name: "Nodes start again without their data", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(45*time.Second).then(stepStreams, streamHalfWiped).wait(time.Minute).then(stepStreams, streamWiped).then(stepStreams, streamRestarted).wait(15 * time.Minute),
		},
		{
			name: "a replica that holds streams is lost", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepStreams, streamReplica).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},

		// Nodes that join, drain and leave.
		{
			name: "a Cluster without Nodes completes at once and grows", nodes: none,
			script: s.build(kindSound).wait(time.Minute).then(stepMembers, memberFiveJoin).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "Nodes join during a canary", nodes: four, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepMembers, memberTwentyJoin).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "Nodes drain and leave between the batches", nodes: forty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepMembers, memberDrainsAway).wait(time.Minute).then(stepMembers, memberDrains).then(stepMembers, memberDraining).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "a Cluster scales in to less than half", nodes: twenty, setup: setupServed,
			script: s.then(stepMembers, memberHalfDrainAway).then(stepMembers, memberHalfDrainAway).build(kindSound).wait(10*time.Minute).then(stepResume, 0).wait(15 * time.Minute),
			makes:  []arrow{{pending, canary}, {progressing, complete}},
		},
		{
			name: "Nodes are revoked during a Rollout", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepMembers, memberRevoked).wait(time.Minute).then(stepMembers, memberHalfRevoked).wait(15 * time.Minute),
		},
		{
			name: "a Node is revoked as its Rollout is rolled back", nodes: two, setup: setupServed | setupPauses,
			script: s.build(kindErring).wait(10*time.Minute).then(stepMembers, memberHalfRevoked).then(stepRollback, 0),
			makes:  []arrow{{paused, rolledBack}},
		},
		{
			name: "a Revision waits for Nodes that serve its schema level", nodes: four, setup: setupServed,
			script: s.build(kindAhead).wait(5*time.Minute).then(stepMembers, memberUpgraded).wait(5*time.Minute).then(stepMembers, memberAllUpgraded).wait(15 * time.Minute),
			makes:  []arrow{{pending, canary}, {progressing, complete}},
		},

		// Operators, approvers and newer changes.
		{
			name: "changes supersede one that is under way", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(30 * time.Second).build(kindSound).build(kindBroken).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "a change supersedes one that failed and was paused", nodes: twenty, setup: setupServed | setupPauses,
			script: s.build(kindErring).wait(10*time.Minute).build(kindSound).wait(5*time.Minute).then(stepRollback, 0).wait(15 * time.Minute),
			makes:  []arrow{{paused, rolledBack}, {progressing, complete}},
		},
		{
			name: "a change that failed is built again on the Nodes it left behind", nodes: twenty, setup: setupServed | setupHalf,
			script: s.build(kindErring).wait(10 * time.Second).every(moodSilent).wait(30 * time.Minute).build(kindAgain).wait(30 * time.Minute),
			makes:  []arrow{{canary, failed}},
		},
		{
			name: "a first change that failed is built again", nodes: twenty,
			script: s.one(moodSilent).one(moodSilent).one(moodSilent).build(kindSound).wait(15 * time.Minute).every(moodSilent).build(kindAgain).wait(30 * time.Minute),
			makes:  []arrow{{progressing, failed}, {canary, failed}},
		},
		{
			name: "a stopped promotion is retried", nodes: twenty, setup: setupServed,
			script: s.build(kindErring).wait(10*time.Minute).then(stepRetry, 0).wait(10 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "a change waits for its approvals", nodes: four, setup: setupServed | setupApproval,
			script: s.then(stepBuild, 8+int(kindSound)).wait(5*time.Minute).then(stepApprove, author).then(stepApprove, bob).then(stepApprove, bob).wait(time.Minute).then(stepApprove, carol).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "a change is rejected and the next one approved", nodes: four, setup: setupServed | setupApproval,
			script: s.build(kindSound).wait(5*time.Minute).then(stepReject, 1).build(kindSound).wait(5*time.Minute).then(stepApprove, carol).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "a held revert is approved", nodes: four, setup: setupServed | setupAllAtOnce,
			script: s.build(kindGuarded).wait(5*time.Minute).build(kindSound).wait(5*time.Minute).then(stepRevert, 1).then(stepApprove, bob).wait(5 * time.Minute),
			makes:  []arrow{{pending, progressing}, {progressing, complete}},
		},
		{
			name: "an operator reverts the last change", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(10*time.Minute).then(stepRevert, 1).wait(10*time.Minute).then(stepRevert, 0).wait(10 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "an operator rolls a canary back and a batch", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepRollback, 0).wait(5*time.Minute).build(kindSound).wait(90*time.Second).then(stepRollback, 0).wait(5 * time.Minute),
			makes:  []arrow{{canary, rolledBack}, {progressing, rolledBack}},
		},
		{
			name: "an operator quarantines Nodes and releases them", nodes: eight, setup: setupServed,
			script: s.then(stepNode, nodeQuarantine).build(kindSound).wait(30*time.Second).then(stepNode, nodeQuarantine).wait(5*time.Minute).then(stepNode, nodeReleaseAll).then(stepNode, nodeRedeliver).wait(10 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "Cluster.spec.rollout changes during a Rollout", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepDefine, defineAllAtOnce).then(stepDefine, definePauses).wait(10*time.Minute).build(kindBroken).wait(10*time.Minute).then(stepDefine, defineCanary).then(stepDefine, defineReverts).wait(10 * time.Minute),
			makes:  []arrow{{canary, progressing}, {progressing, complete}, {pending, progressing}, {progressing, paused}},
		},

		// Leaders lost in the middle.
		{
			name: "every leader of a Rollout is lost at a commit", nodes: twenty, setup: setupServed,
			script: s.then(stepLead, 1).build(kindSound).wait(30*time.Second).then(stepLead, 2).wait(30*time.Second).then(stepLead, 1).wait(30*time.Second).then(stepLead, 4).wait(time.Minute).then(stepLead, 3).wait(time.Minute).then(stepLead, 0).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "every leader of a revert is lost at a commit", nodes: twenty, setup: setupServed,
			script: s.build(kindErring).then(stepLead, 2).wait(time.Minute).then(stepLead, 1).wait(30*time.Second).then(stepLead, 2).wait(30*time.Second).then(stepLead, 1).wait(30*time.Second).then(stepLead, 0).wait(15 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "a leader is lost while Nodes stay silent", nodes: eight, setup: setupServed | setupPauses,
			script: s.every(moodSilent).build(kindSound).wait(2*time.Minute).then(stepLead, 0).wait(30 * time.Minute),
			makes:  []arrow{{canary, paused}},
		},

		// Trust, keys and Drift under a Rollout.
		{
			name: "the online key rotates during a Rollout", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(30*time.Second).then(stepOutside, outsideRotates).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "a new storeEpoch opens during a Rollout", nodes: twenty, setup: setupServed,
			script: s.build(kindSound).wait(90*time.Second).then(stepOutside, outsideEpoch).wait(15 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},
		{
			name: "a new storeEpoch opens during a revert", nodes: twenty, setup: setupServed | setupHalf,
			script: s.build(kindErring).wait(10*time.Second).every(moodLate).wait(30*time.Second).then(stepOutside, outsideEpoch).wait(15 * time.Minute),
			makes:  []arrow{{canary, rolledBack}},
		},
		{
			name: "a Node joins as a new storeEpoch opens", nodes: four, setup: setupServed | setupTwo,
			script: s.then(stepMembers, memberUSJoins).then(stepOutside, outsideEpoch).wait(5 * time.Minute),
		},
		{
			name: "the previous Revision holds a revoked API key", nodes: twenty, setup: setupServed,
			script: s.build(kindErring).wait(10*time.Second).then(stepOutside, outsideRevokes).wait(10*time.Minute).then(stepRollback, 0).then(stepResume, 0).wait(30 * time.Minute),
			makes:  []arrow{{canary, paused}},
		},
		{
			name: "a held revert's Revision turns out to hold a revoked API key", nodes: four, setup: setupServed | setupAllAtOnce,
			script: s.build(kindGuarded).wait(5*time.Minute).build(kindSound).wait(5*time.Minute).then(stepRevert, 1).then(stepOutside, outsideRevokes).wait(5 * time.Minute),
		},
		{
			name: "a configuration fails its re-hash", nodes: four, setup: setupServed,
			script: s.then(stepOutside, outsideTampered).wait(10*time.Minute).build(kindSound).wait(30*time.Second).then(stepOutside, outsideTampered).wait(10 * time.Minute),
			makes:  []arrow{{progressing, complete}},
		},

		// Two Clusters and small ones.
		{
			name: "the second Cluster follows the first", nodes: two, setup: setupServed | setupTwo,
			script: s.build(kindSound).wait(30 * time.Minute).build(kindBroken).wait(10 * time.Minute).build(kindSound).wait(30 * time.Minute),
			makes:  []arrow{{progressing, complete}, {canary, rolledBack}},
		},
		{
			name: "a Cluster of one Node", nodes: one, setup: setupServed,
			script: s.build(kindErring).wait(10*time.Minute).build(kindSound).wait(10*time.Minute).then(stepStreams, streamWiped).build(kindBroken).wait(10 * time.Minute),
			makes:  []arrow{{canary, rolledBack}, {progressing, complete}},
		},
	}
}
