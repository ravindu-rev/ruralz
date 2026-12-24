// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// rolloutVerdict is the testing.TB of a history that is meant to break the
// property: it keeps what the watch says and ends the history there.
type rolloutVerdict struct {
	testing.TB
	said string
}

// Fatalf keeps the message and unwinds, as no caller expects it to return.
func (v *rolloutVerdict) Fatalf(format string, args ...any) {
	v.said = fmt.Sprintf(format, args...)
	panic(v)
}

// judge runs a history and returns what the watch said of it, empty when it
// found nothing.
func judge(t *testing.T, run func(testing.TB)) (said string) {
	t.Helper()
	v := &rolloutVerdict{TB: t}
	defer func() {
		if p := recover(); p != nil {
			if p != any(v) {
				panic(p)
			}
			said, _, _ = strings.Cut(v.said, "\n")
		}
	}()
	run(v)
	return ""
}

// commit commits ops as the leader's, so the watch sees them.
func (e *rolloutEnv) commit(ops ...controlstore.Op) {
	e.t.Helper()
	_, err := e.store.Propose(e.t.Context(), controlstore.Proposal{Ops: ops})
	e.must(err)
}

// record returns the op that writes a Rollout.
func (e *rolloutEnv) record(r fleet.Rollout) controlstore.Op {
	e.t.Helper()
	op, err := fleet.Put(fleet.BucketRollouts, fleet.Key(r.Cluster, r.ID), r, controlstore.Cond{})
	e.must(err)
	return op
}

// deliver returns the op that writes what a Cluster is served, changed.
func (e *rolloutEnv) deliver(cluster string, change func(*fleet.Delivery)) controlstore.Op {
	e.t.Helper()
	d := e.serving(cluster).delivery
	change(&d)
	op, err := fleet.Put(fleet.BucketDeliveries, cluster, d, controlstore.Cond{})
	e.must(err)
	return op
}

// assign returns the op that accepts an assignment, and its sequence.
func (e *rolloutEnv) assign(r fleet.Rollout, d controlstore.Digest) (controlstore.Op, uint64) {
	e.t.Helper()
	var next controlstore.Fence
	e.view(func(v controlstore.View) {
		next.Epoch = v.Epoch()
		for _, a := range v.Assignments(r.Cluster) {
			next.Seq = max(next.Seq, a.Fence.Seq)
		}
	})
	next.Seq++
	return controlstore.Assign{Assignment: controlstore.Assignment{
		Cluster: r.Cluster, Environment: r.Environment, Digest: d, RolloutID: r.ID, Fence: next, Signed: []byte("signed"),
	}}, next.Seq
}

// promote returns the op that promotes a Revision.
func (e *rolloutEnv) promote(cluster string, d controlstore.Digest) controlstore.Op {
	e.t.Helper()
	next := controlstore.Fence{Epoch: 0, Seq: 1}
	e.view(func(v controlstore.View) {
		next.Epoch = v.Epoch()
		if p, ok := v.Promotion(cluster); ok {
			next = p.Fence.Next()
		}
	})
	return controlstore.Promote{Promotion: controlstore.Promotion{Cluster: cluster, PromotedDigest: d, Fence: next, Signed: []byte("signed")}}
}

// TestRolloutWatchCatches proves that the property is worth its name: a
// history whose leader commits what the state table forbids ends at that
// commit. Each case takes a Rollout as far as the engine brings it, and then
// commits what the engine never would.
func TestRolloutWatchCatches(t *testing.T) {
	const twenty = 8
	var s rolloutScript
	inCanary := s.build(kindSound).wait(10 * time.Second)
	inBatch := s.build(kindSound).wait(90 * time.Second)
	failedCanary := s.build(kindErring).wait(2 * time.Minute)
	for _, tt := range []struct {
		name   string
		setup  rolloutSetup
		script rolloutScript
		// broken commits what breaks the rule about r, the newest Rollout.
		broken func(e *rolloutEnv, r fleet.Rollout)
		want   string
	}{
		{
			name: "a transition the table lacks", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutComplete
				e.commit(e.record(r))
			},
			want: "made the transition canary --> complete, which the state table lacks",
		},
		{
			name: "a Rollout that goes back", script: inBatch,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutCanary
				e.commit(e.record(r))
			},
			want: "made the transition progressing --> canary, which the state table lacks",
		},
		{
			name: "a terminal state that changes",
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutProgressing
				e.commit(e.record(r))
			},
			want: "ended complete and its record changed again",
		},
		{
			name: "a terminal record that changes",
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.Reason = "on second thought"
				e.commit(e.record(r))
			},
			want: "ended complete and its record changed again",
		},
		{
			name: "a terminal record that is gone",
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				e.commit(controlstore.Delete{Bucket: fleet.BucketRollouts, Key: fleet.Key(r.Cluster, r.ID)})
			},
			want: "is gone among 1 of Cluster eu",
		},
		{
			name: "two active Rollouts of a Cluster", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				other := fleet.Rollout{
					ID: "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", Cluster: r.Cluster, Environment: r.Environment, Digest: r.Digest, Promotion: r.Promotion, State: fleet.RolloutPending,
				}
				e.commit(e.record(other))
			},
			want: "Cluster eu has the active Rollouts",
		},
		{
			name: "a Rollout nobody started",
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				e.commit(e.record(fleet.Rollout{ID: "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", Cluster: r.Cluster, Environment: r.Environment, Digest: r.Digest, State: fleet.RolloutPending}))
			},
			want: "belongs to no promotion and no operator started it",
		},
		{
			name: "a Rollout without its approvals", setup: setupApproval, script: s.build(kindSound).wait(5 * time.Minute),
			broken: func(e *rolloutEnv, _ fleet.Rollout) {
				_, waiting := e.waiting()
				p := waiting[0]
				e.commit(e.record(fleet.Rollout{ID: "7ZZZZZZZZZZZZZZZZZZZZZZZZZ", Cluster: clusterEU, Environment: envProd, Digest: p.Digest, Promotion: p.ID, State: fleet.RolloutPending}))
			},
			want: "starts with 0 of 1 approvals of its promotion",
		},
		{
			name: "a delivery while paused", script: inBatch.then(stepPause, 0),
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				e.commit(e.deliver(r.Cluster, func(d *fleet.Delivery) { d.Dispatched++ }))
			},
			want: "the paused rollout",
		},
		{
			name: "a canary that reaches another Node", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				e.commit(e.deliver(r.Cluster, func(d *fleet.Delivery) { d.Dispatched++ }))
			},
			want: "is in its canary, and the Node",
		},
		{
			name: "a canary that misses a Node of its set", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				e.commit(e.deliver(r.Cluster, func(d *fleet.Delivery) { d.Dispatched-- }))
			},
			want: "and reverts nothing",
		},
		{
			name: "a delivery of another Revision", script: inBatch,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				op, seq := e.assign(r, r.Previous)
				e.commit(op, e.deliver(r.Cluster, func(d *fleet.Delivery) { d.Base = seq }))
			},
			want: "and reverts nothing",
		},
		{
			name: "a batch within the gate window of the canary", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State, r.Dispatched = fleet.RolloutProgressing, r.Dispatched+1
				e.commit(e.record(r), e.deliver(r.Cluster, func(d *fleet.Delivery) { d.Dispatched++ }))
			},
			want: "after batch 1, within its gate window of 1m0s",
		},
		{
			name: "a batch that is skipped", script: inBatch,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.Dispatched += 2
				e.commit(e.record(r), e.deliver(r.Cluster, func(d *fleet.Delivery) { d.Dispatched += 2 }))
			},
			want: "batches dispatched after 2",
		},
		{
			name: "a batch while a Node of the canary set is silent", script: s.every(moodSilent).build(kindSound).wait(90 * time.Second),
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State, r.Dispatched = fleet.RolloutProgressing, r.Dispatched+1
				e.commit(e.record(r), e.deliver(r.Cluster, func(d *fleet.Delivery) { d.Dispatched++ }))
			},
			want: "neither acknowledged its Revision nor is quarantined",
		},
		{
			name: "a pause without a reason", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State, r.PausedFrom = fleet.RolloutPaused, r.State
				e.commit(e.record(r))
			},
			want: "has autoRollback and is paused for",
		},
		{
			name: "a pause for too few Nodes with all of them connected", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State, r.PausedFrom, r.Short = fleet.RolloutPaused, r.State, true
				e.commit(e.record(r))
			},
			want: "is paused for too few Nodes with 20 of 20 connected",
		},
		{
			name: "a failed canary that goes on without an operator", setup: setupPauses, script: failedCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutCanary
				e.commit(e.record(r))
			},
			want: "goes on without an operator after its pause",
		},
		{
			name: "a failed canary that is promoted", setup: setupPauses, script: failedCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) { e.commit(e.promote(r.Cluster, r.Digest)) },
			want:   "the promoted digest of Cluster eu is",
		},
		{
			name: "a paused Rollout that goes on in another state", setup: setupPauses, script: failedCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutProgressing
				e.commit(e.record(r))
			},
			want: "was paused in canary and goes on in progressing",
		},
		{
			name: "a promoted digest that changes before the last batch", script: inBatch,
			broken: func(e *rolloutEnv, r fleet.Rollout) { e.commit(e.promote(r.Cluster, r.Digest)) },
			want:   "the promoted digest of Cluster eu is",
		},
		{
			name: "a Rollout that completes without its promotion", script: inBatch,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				e.until("the last batch went out", time.Hour, func() string {
					if r = e.newest(r.Cluster); r.Dispatched < r.Batches {
						return fmt.Sprintf("%d of %d batches went out", r.Dispatched, r.Batches)
					}
					return ""
				})
				for range 12 {
					e.idle(shortTick)
				}
				r.State = fleet.RolloutComplete
				e.commit(e.record(r))
			},
			want: "the promoted digest of Cluster eu is",
		},
		{
			name: "a Rollout that completes with a batch left", script: inBatch,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutComplete
				e.commit(e.record(r))
			},
			want: "completes with 2 of 4 batches",
		},
		{
			name: "a rollback without a revert", script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutRolledBack
				e.commit(e.record(r))
			},
			want: "is rolled-back without a revert",
		},
		{
			name: "a revert nobody asked for", setup: setupPauses, script: inCanary,
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.Revert = &fleet.Revert{At: e.now()}
				e.commit(e.record(r))
			},
			want: "reverts and no operator rolled it back",
		},
		{
			name: "a rollback that ends before the Nodes returned", script: inCanary.then(stepRollback, 0),
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				r.State = fleet.RolloutRolledBack
				e.commit(e.record(r))
			},
			want: "still runs its Revision",
		},
		{
			name: "a failure though every Node returned", script: inCanary.then(stepRollback, 0),
			broken: func(e *rolloutEnv, r fleet.Rollout) {
				for range 12 {
					e.idle(shortTick)
				}
				r.State = fleet.RolloutFailed
				e.commit(e.record(r))
			},
			want: "is failed, and 0 Nodes did not return",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			said := judge(t, func(tb testing.TB) {
				e := newRolloutEnv(tb, 1, sizes()[twenty], tt.setup|setupServed)
				defer e.close()
				for _, b := range tt.script {
					e.step(rolloutStep(b&0x0f), int(b>>4))
				}
				tt.broken(e, e.newest(clusterEU))
			})
			if !strings.Contains(said, tt.want) {
				t.Errorf("the watch says %q, want %q", said, tt.want)
			}
		})
	}
}
