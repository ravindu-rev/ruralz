// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// FuzzRollout drives the Rollout engine through histories of what happens to
// a deployment: changes of every kind that supersede each other, Nodes that
// acknowledge, refuse, stay silent, disconnect, storm back, join, drain and
// leave, gates that hold and fail, operators who pause, resume, roll back,
// revert, approve and reject, and leaders lost in the middle. The watch
// holds every commit to the state table of
// docs/architecture/04-control-plane-and-gitops.md "Rollout states", and
// once the trouble ends every Rollout ends too, or waits for an operator.
// The seeds are the named histories, each of which makes the transitions it
// is there for.
func FuzzRollout(f *testing.F) {
	histories := rolloutHistories()
	for _, h := range histories {
		f.Add(h.seed, h.nodes, uint8(h.setup), []byte(h.script))
	}
	f.Fuzz(func(t *testing.T, seed uint64, nodes, setup uint8, script []byte) {
		w := runRollout(t, seed, nodes, rolloutSetup(setup), script)
		for _, h := range histories {
			if h.seed != seed || h.nodes != nodes || h.setup != rolloutSetup(setup) || !bytes.Equal(h.script, script) {
				continue
			}
			for _, a := range h.makes {
				if w.made[a] == 0 {
					t.Errorf("the history %q does not make %s\n%s", h.name, a, w.env.story())
				}
			}
		}
	})
}

// maxRolloutSteps bounds how many steps of a fuzzed script run, which keeps
// one history short enough to fuzz many.
const maxRolloutSteps = 40

// runRollout runs a history and what must follow every one of them, and
// returns what the watch saw.
func runRollout(t *testing.T, seed uint64, nodes uint8, setup rolloutSetup, script rolloutScript) *rolloutWatch {
	t.Helper()
	e := newRolloutEnv(t, seed, sizes()[int(nodes)%len(sizes())], setup)
	defer e.close()
	for _, b := range script[:min(len(script), maxRolloutSteps)] {
		e.step(rolloutStep(b&0x0f), int(b>>4))
	}
	e.finish()
	return e.watch
}

// sizes returns how many Nodes a Cluster may start with: few, where every
// Node counts, and enough for four batches.
func sizes() []int { return []int{4, 0, 1, 2, 3, 5, 8, 12, 20, 40} }

// maxRolloutNodes bounds the Nodes of a history.
const maxRolloutNodes = 100

// rolloutScript is what happens in a history: one byte a step, whose low
// half is the step's kind and whose high half its argument, so every fuzzed
// input is a history.
type rolloutScript []byte

// rolloutStep is what a step does.
type rolloutStep int

// Steps, and what their argument says.
const (
	// stepWait lets waits()[arg] pass.
	stepWait rolloutStep = iota
	// stepBuild builds the next change, of kind arg%8, by an author who is
	// not verified from 8 on.
	stepBuild
	// stepMood gives a Node, from 8 on every Node, the mood arg%8.
	stepMood
	// stepStreams ends streams, one of streamOne20s and the others.
	stepStreams
	// stepMembers changes which Nodes there are, one of memberJoins and the
	// others.
	stepMembers
	// stepOutside changes what lies outside: the answer of the metrics
	// store, or one of outsideSilent and the others.
	stepOutside
	// stepPause, stepResume and stepRollback act on the newest Rollout of
	// Cluster arg.
	stepPause
	stepResume
	stepRollback
	// stepRevert starts a Rollout of the rollback target arg%8, zero the
	// Revision served, from 8 on in the second Cluster.
	stepRevert
	// stepApprove has user arg%4 approve what waits for it, a held revert
	// before a promotion.
	stepApprove
	// stepReject rejects a pending revert, or a promotion that did not
	// start, which odd arguments prefer.
	stepReject
	// stepRetry retries the newest stopped promotion.
	stepRetry
	// stepNode has an operator act on Nodes, one of nodeRedeliver and the
	// others.
	stepNode
	// stepLead makes another replica the leader: at once, or at one of the
	// leader's next eight commits, which took effect for an even argument.
	stepLead
	// stepDefine changes Cluster.spec.rollout, one of defineCanary and the
	// others, from 8 on of the second Cluster.
	stepDefine
)

// waits returns the times a step may wait.
func waits() []time.Duration {
	return []time.Duration{
		5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second, 45 * time.Second, time.Minute, 90 * time.Second, 2 * time.Minute,
		3 * time.Minute, 4 * time.Minute, 5 * time.Minute, 6 * time.Minute, 8 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	}
}

// Arguments of stepStreams: which Nodes lose their stream and for how long.
const (
	streamOne20s = iota
	streamOne2m
	streamOne10m
	streamHalf20s
	streamHalf2m
	streamHalf10m
	streamAll20s
	streamAll2m
	streamAll10m
	// streamOneGone is a Node that does not come back.
	streamOneGone
	// streamStorm has every Node dial again within 30 s, and
	// streamSlowStorm to replicas that admit them over 3 min.
	streamStorm
	streamSlowStorm
	// streamWiped is a Node that starts again without its data, and
	// streamHalfWiped half of them.
	streamWiped
	streamHalfWiped
	// streamReplica is a lost replica, whose Nodes dial another one within a
	// minute.
	streamReplica
	// streamRestarted is a Node that starts again with its data: its
	// counters start from zero.
	streamRestarted
)

// Arguments of stepMembers.
const (
	memberJoins = iota
	memberFiveJoin
	memberTwentyJoin
	// memberDrainsAway drains and does not come back, and memberDrains comes
	// back after 2 min.
	memberDrainsAway
	memberDrains
	memberHalfDrainAway
	// memberAllGone are all gone at once, and memberAllDrainAway drained.
	memberAllGone
	memberAllDrainAway
	memberRevoked
	memberHalfRevoked
	// memberUpgraded serves the next schema level, as memberAllUpgraded do.
	memberUpgraded
	memberAllUpgraded
	// memberDraining drains and stays connected.
	memberDraining
	// memberReturn is every Node that is gone coming back.
	memberReturn
	// memberUSJoins joins the second Cluster, if there is one.
	memberUSJoins
	memberLast
)

// Arguments of stepOutside after the answers of the metrics store.
const (
	outsideSilent = int(gateBroken) + 1 + iota
	outsideAnswers
	// outsideCrowded has the replicas admit streams over 3 min, and
	// outsideRoom at once again.
	outsideCrowded
	outsideRoom
	// outsideTampered is a Node whose configuration fails its re-hash.
	outsideTampered
	// outsideRotates adds an online key, and outsideEpoch opens a new
	// storeEpoch.
	outsideRotates
	outsideEpoch
	// outsideRevokes revokes an API key that the Revision before the served
	// one holds.
	outsideRevokes
	outsideLast
)

// Arguments of stepNode.
const (
	nodeRedeliver = iota
	nodeQuarantine
	nodeRelease
	nodeReleaseAll
	nodeLast
)

// Arguments of stepDefine.
const (
	defineCanary = iota
	defineAllAtOnce
	defineReverts
	definePauses
	defineTenth
	defineHalf
	defineShort
	defineLong
)

// then adds a step.
func (s rolloutScript) then(step rolloutStep, arg int) rolloutScript {
	if arg < 0 || arg > 15 {
		panic(fmt.Sprintf("step %d has no argument %d", step, arg))
	}
	return append(slices.Clip(s), byte(arg<<4|int(step))) //nolint:gosec // G115: two halves of a byte.
}

// wait adds a wait, one of waits.
func (s rolloutScript) wait(d time.Duration) rolloutScript {
	return s.then(stepWait, slices.Index(waits(), d))
}

// build adds a change of a kind.
func (s rolloutScript) build(kind rolloutKind) rolloutScript { return s.then(stepBuild, int(kind)) }

// one gives a Node a mood.
func (s rolloutScript) one(m rolloutMood) rolloutScript { return s.then(stepMood, int(m)) }

// every gives every Node a mood.
func (s rolloutScript) every(m rolloutMood) rolloutScript { return s.then(stepMood, 8+int(m)) }

// step does one step of a history, and has the leader work on what it
// changed.
func (e *rolloutEnv) step(step rolloutStep, arg int) {
	e.t.Helper()
	switch step {
	case stepWait:
		e.note("wait %s", waits()[arg])
		e.wait(waits()[arg])
		return
	case stepBuild:
		e.note("build kind %d, verified %v", arg%8, arg < 8)
		e.build(rolloutKind(arg%8), arg < 8)
	case stepMood:
		e.note("mood %d, of every Node %v", arg%8, arg >= 8)
		nodes := e.some(1)
		if arg >= 8 {
			nodes = e.prod()
		}
		for _, n := range nodes {
			n.mood = rolloutMood(arg % 8)
		}
	case stepStreams:
		e.note("streams %d", arg)
		e.streams(arg)
	case stepMembers:
		e.note("members %d", arg%memberLast)
		e.members(arg % memberLast)
	case stepOutside:
		e.note("outside %d", arg%outsideLast)
		e.change(arg % outsideLast)
	case stepPause, stepResume, stepRollback:
		_ = e.operate(step, e.newest(e.cluster(arg)))
	case stepRevert:
		e.revert(e.cluster(arg/8), arg%8)
	case stepApprove:
		e.approve([]string{"bob", "carol", userOperator, userAuthor}[arg%4])
	case stepReject:
		e.reject(arg%2 == 1)
	case stepRetry:
		e.retry()
	case stepNode:
		e.note("Nodes %d", arg%nodeLast)
		e.tend(arg % nodeLast)
	case stepLead:
		if arg == 0 {
			e.elect()
			break
		}
		e.store.left, e.store.after = (arg-1)/2, arg%2 == 0
		e.note("the leader is lost %d commits from now, after it: %v", e.store.left, e.store.after)
	case stepDefine:
		c := e.cluster(arg / 8)
		e.note("define %s %d", c, arg%8)
		spec := e.specs[c]
		switch arg % 8 {
		case defineCanary, defineAllAtOnce:
			spec.canary = arg%8 == defineCanary
		case defineReverts, definePauses:
			spec.pauses = arg%8 == definePauses
		case defineTenth, defineHalf:
			spec.percent = 10 + 40*(arg%8-defineTenth)
		case defineShort, defineLong:
			spec.bake = time.Minute + 14*time.Minute*time.Duration(arg%8-defineShort)
		}
		e.specs[c] = spec
		e.redefine(c)
	}
	e.pass()
}

// cluster returns the i-th Cluster of the production Environment, counted
// around.
func (e *rolloutEnv) cluster(i int) string {
	clusters := slices.DeleteFunc(slices.Clone(e.clusters), func(c string) bool { return c == clusterStage })
	return clusters[i%len(clusters)]
}

// prod returns the Nodes of the production Environment that were not
// revoked: the ones trouble comes to.
func (e *rolloutEnv) prod() []*rolloutNode {
	return slices.DeleteFunc(slices.Clone(e.nodes), func(n *rolloutNode) bool { return n.revoked || n.cluster == clusterStage })
}

// some returns up to n of the connected production Nodes, at random, or half
// of them for zero.
func (e *rolloutEnv) some(n int) []*rolloutNode {
	up := e.up()
	e.rng.Shuffle(len(up), func(i, j int) { up[i], up[j] = up[j], up[i] })
	if n == 0 {
		n = (len(up) + 1) / 2
	}
	return up[:min(n, len(up))]
}

// up returns the connected production Nodes.
func (e *rolloutEnv) up() []*rolloutNode {
	return slices.DeleteFunc(e.prod(), func(n *rolloutNode) bool { return !n.up })
}

// streams ends streams.
func (e *rolloutEnv) streams(arg int) {
	now := e.now()
	soon := func(d time.Duration) time.Time { return now.Add(time.Duration(e.rng.Int64N(int64(d)))) }
	var nodes []*rolloutNode
	switch arg / 3 {
	case 0:
		nodes = e.some(1)
	case 1:
		nodes = e.some(0)
	case 2:
		nodes = e.up()
	}
	for _, n := range nodes {
		n.drop(now.Add([]time.Duration{20 * time.Second, 2 * time.Minute, 10 * time.Minute}[arg%3]))
	}
	switch arg {
	case streamOneGone:
		for _, n := range e.some(1) {
			n.drop(time.Time{})
		}
	case streamStorm, streamSlowStorm:
		if arg == streamSlowStorm {
			e.admission = 3 * time.Minute
		}
		for _, n := range e.up() {
			n.drop(soon(30 * time.Second))
		}
	case streamWiped, streamHalfWiped:
		for _, n := range e.some(streamHalfWiped - arg) {
			n.drop(soon(time.Minute))
			n.wipe()
		}
	case streamReplica:
		for _, n := range e.some(0) {
			n.drop(soon(time.Minute))
		}
		e.disturb()
	case streamRestarted:
		for _, n := range e.some(1) {
			n.drop(soon(time.Minute))
			n.counts, n.status.Counters = "", nil
		}
	}
}

// members changes which Nodes there are.
func (e *rolloutEnv) members(arg int) {
	now := e.now()
	drain := func(back time.Time, nodes ...*rolloutNode) {
		for _, n := range nodes {
			// The leader hears that a Node drains before it is gone.
			n.status.Draining = true
			e.live.nodes[n.id] = n.status
			n.drop(back)
		}
	}
	join := func(cluster string, n int) { e.join(cluster, max(0, min(n, maxRolloutNodes-len(e.nodes)))) }
	switch arg {
	case memberJoins:
		join(clusterEU, 1)
	case memberFiveJoin:
		join(clusterEU, 5)
	case memberTwentyJoin:
		join(clusterEU, 20)
	case memberUSJoins:
		if e.setup.has(setupTwo) {
			join(clusterUS, 1)
		}
	case memberDrainsAway:
		drain(time.Time{}, e.some(1)...)
	case memberDrains:
		drain(now.Add(2*time.Minute), e.some(1)...)
	case memberHalfDrainAway:
		drain(time.Time{}, e.some(0)...)
	case memberAllGone:
		for _, n := range e.up() {
			n.drop(time.Time{})
		}
	case memberAllDrainAway:
		drain(time.Time{}, e.up()...)
	case memberRevoked:
		for _, n := range e.some(1) {
			n.revoke()
		}
	case memberHalfRevoked:
		for _, n := range e.some(0) {
			n.revoke()
		}
	case memberUpgraded:
		for _, n := range e.some(1) {
			n.status.SchemaLevels = levelsOf(2)
		}
	case memberAllUpgraded:
		for _, n := range e.prod() {
			n.status.SchemaLevels = levelsOf(2)
		}
	case memberDraining:
		for _, n := range e.some(1) {
			n.status.Draining = true
		}
	case memberReturn:
		for _, n := range e.prod() {
			if !n.up {
				n.back = now
			}
		}
	}
}

// change changes what lies outside the Nodes.
func (e *rolloutEnv) change(arg int) {
	e.t.Helper()
	switch arg {
	case outsideSilent, outsideAnswers:
		e.outside.silent = arg == outsideSilent
	case outsideCrowded:
		e.admission = 3 * time.Minute
	case outsideRoom:
		e.admission = 0
	case outsideTampered:
		for _, n := range e.some(1) {
			if !n.status.ActiveDigest.IsZero() {
				n.redo = true
				n.status.RehashFailures++
				n.status.RehashFailedAt = e.now()
			}
		}
	case outsideRotates, outsideEpoch:
		held, _, err := e.admin.OnlineKeys()
		e.must(err)
		if arg == outsideRotates && len(held) == 1 {
			// Keys are told apart by when they were made.
			e.clk.Advance(time.Second)
			next, err := e.admin.Rotate(e.t.Context(), nil)
			e.must(err)
			held = append(held, next)
		}
		e.anchor(arg == outsideEpoch, held...)
	case outsideRevokes:
		if r := e.newest(clusterEU); !r.Previous.IsZero() {
			e.put(fleet.BucketTombstones, fleet.Key(envProd, r.Previous.String()), fleet.Tombstone{
				Environment: envProd, Digest: r.Previous, Cluster: clusterEU, Sequence: 1, At: e.now(),
			})
		}
	default:
		e.outside.value = gateAnswer(arg)
	}
}

// rolloutAct is the operator's action under way, which the watch asks for.
type rolloutAct int

// Actions.
const (
	actNone rolloutAct = iota
	actPause
	actResume
	actRollback
	actRevert
	actApprove
	actReject
	actRetry
	actNode
)

// Users of a history beside its approvers, bob and carol.
const (
	userAuthor   = "alice"
	userOperator = "omar"
)

// operatorOf returns a user as Ruralz Control sees who asks for an action.
func operatorOf(user string) rollout.Operator {
	return rollout.Operator{User: user, Who: access.Who{Actor: audit.Actor{Kind: "user", Name: user}, Role: "admin", Source: "192.0.2.1"}}
}

// act runs an operator's action. One that is refused names a code, of
// Ruralz Control or of the Control Store, or an object that does not exist.
func (e *rolloutEnv) act(act rolloutAct, what string, fn func() error) error {
	e.t.Helper()
	e.acting = act
	err := fn()
	e.acting = actNone
	e.note("%s: %v", what, err)
	if err == nil || errors.Is(err, access.ErrNotFound) {
		return err
	}
	if _, ok := errcode.CodeOf(err); !ok && controlstore.CodeOf(err) == "" {
		e.watch.fail("%s is refused without a code: %v", what, err)
	}
	return err
}

// newest returns a Cluster's newest Rollout, the active one if any, or the
// zero one.
func (e *rolloutEnv) newest(cluster string) fleet.Rollout {
	var out fleet.Rollout
	for _, r := range e.watch.last.rollouts {
		if r.Cluster == cluster && r.ID > out.ID {
			out = r
		}
	}
	return out
}

// operate pauses, resumes or rolls back a Rollout.
func (e *rolloutEnv) operate(step rolloutStep, r fleet.Rollout) error {
	e.t.Helper()
	ctx, by := e.t.Context(), operatorOf(userOperator)
	act, what, run := actPause, "pause", e.engine.PauseRollout
	switch step {
	case stepResume:
		act, what, run = actResume, "resume", e.engine.ResumeRollout
	case stepRollback:
		act, what, run = actRollback, "rollback", e.engine.RollbackRollout
	default:
	}
	return e.act(act, what+" of rollout "+r.ID, func() error {
		_, err := run(ctx, r.ID, by)
		return err
	})
}

// revert starts a Rollout of a Cluster's n-th rollback target.
func (e *rolloutEnv) revert(cluster string, n int) {
	e.t.Helper()
	var targets []controlstore.Digest
	e.view(func(v controlstore.View) {
		var err error
		targets, err = fleet.RollbackTargets(v, cluster)
		e.must(err)
	})
	if len(targets) == 0 {
		return
	}
	to := targets[n%len(targets)]
	_ = e.act(actRevert, fmt.Sprintf("revert of %s to %s", cluster, shortDigest(to)), func() error {
		_, err := e.engine.StartRollout(e.t.Context(), cluster, to, operatorOf(userOperator))
		return err
	})
}

// waiting returns the pending reverts, and the promotions that did not
// start, oldest first.
func (e *rolloutEnv) waiting() (reverts []fleet.Rollout, promotions []fleet.Promotion) {
	last := e.watch.last
	for _, id := range slices.Sorted(maps.Keys(last.rollouts)) {
		if r := last.rollouts[id]; r.State == fleet.RolloutPending && r.StartedBy != "" {
			reverts = append(reverts, r)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(last.promotions)) {
		if p := last.promotions[id]; p.State == fleet.PromotionAwaitingApproval || p.State == fleet.PromotionQueued {
			promotions = append(promotions, p)
		}
	}
	return reverts, promotions
}

// approve has a user approve the first held revert, or else the first
// promotion that awaits it.
func (e *rolloutEnv) approve(user string) {
	e.t.Helper()
	reverts, promotions := e.waiting()
	for _, r := range reverts {
		if !r.Held.Released() {
			_ = e.act(actApprove, "approval of rollout "+r.ID+" by "+user, func() error {
				_, err := e.engine.ApproveRollout(e.t.Context(), r.ID, r.Digest, operatorOf(user))
				return err
			})
			return
		}
	}
	for _, p := range promotions {
		if p.State == fleet.PromotionAwaitingApproval {
			_ = e.act(actApprove, "approval of promotion "+p.ID+" by "+user, func() error {
				_, err := e.engine.ApprovePromotion(e.t.Context(), p.ID, p.Digest, operatorOf(user))
				return err
			})
			return
		}
	}
}

// reject rejects the first pending revert, or the first promotion that did
// not start; promotion says which goes first.
func (e *rolloutEnv) reject(promotion bool) {
	e.t.Helper()
	reverts, promotions := e.waiting()
	if len(reverts) > 0 && (!promotion || len(promotions) == 0) {
		r := reverts[0]
		_ = e.act(actReject, "rejection of rollout "+r.ID, func() error {
			return e.engine.RejectRollout(e.t.Context(), r.ID, r.Digest, "not now", operatorOf("bob"))
		})
		return
	}
	if len(promotions) > 0 {
		p := promotions[0]
		_ = e.act(actReject, "rejection of promotion "+p.ID, func() error {
			_, err := e.engine.RejectPromotion(e.t.Context(), p.ID, p.Digest, "not now", operatorOf("bob"))
			return err
		})
	}
}

// retry retries the newest stopped promotion.
func (e *rolloutEnv) retry() {
	e.t.Helper()
	last := e.watch.last
	for _, id := range slices.Backward(slices.Sorted(maps.Keys(last.promotions))) {
		if last.promotions[id].State == fleet.PromotionStopped {
			_ = e.act(actRetry, "retry of promotion "+id, func() error {
				_, err := e.engine.RetryPromotion(e.t.Context(), id, operatorOf(userOperator))
				return err
			})
			return
		}
	}
}

// tend has an operator act on Nodes.
func (e *rolloutEnv) tend(arg int) {
	e.t.Helper()
	nodes := e.some(1)
	if arg == nodeRelease || arg == nodeReleaseAll {
		nodes = slices.DeleteFunc(e.up(), func(n *rolloutNode) bool { return !e.serving(n.cluster).holds(n.id) })
		if arg == nodeRelease {
			nodes = nodes[:min(1, len(nodes))]
		}
	}
	for _, n := range nodes {
		what := "re-delivery to " + n.id
		if arg == nodeQuarantine {
			what = "quarantine of " + n.id
		}
		_ = e.act(actNode, what, func() error {
			if arg == nodeQuarantine {
				return e.engine.QuarantineNode(e.t.Context(), n.id, "it looks odd", operatorOf(userOperator))
			}
			return e.engine.RedeliverNode(e.t.Context(), n.id, operatorOf(userOperator))
		})
	}
}

// Bounds of what follows a history, each far beyond what it takes.
const (
	settleLimit = 4 * time.Hour
	// settleRounds bounds how often an operator has to roll back.
	settleRounds = 12
)

// finish ends the trouble of a history: whatever Node may come back does,
// new ones stand in for those revoked, each is upgraded and answers, the
// gates hold and approvers decide what waits for them. Then every Rollout
// ends or is paused, every promotion too, and every Node runs what it is
// served unless it is quarantined. Rolling the paused ones back ends them
// all, and the next change, a sound one, completes on every Node, so no
// history leaves a Cluster stuck.
func (e *rolloutEnv) finish() {
	e.t.Helper()
	e.note("the trouble ends")
	e.outside.silent, e.outside.value, e.admission = false, gateHolds, 0
	e.store.left = -1
	revoked := map[string]int{}
	for _, n := range e.nodes {
		if n.revoked {
			revoked[n.cluster]++
		}
	}
	for _, c := range e.clusters {
		e.join(c, revoked[c])
	}
	for _, n := range e.nodes {
		n.mood, n.admitted = moodSound, time.Time{}
		n.status.SchemaLevels, n.status.Draining = levelsOf(2), false
		if !n.up && !n.revoked {
			n.back = e.now()
		}
	}
	e.settle("every Rollout and promotion ended or waits for an operator, and every Node runs what it is served")
	for round := 0; ; round++ {
		paused := false
		for _, c := range e.clusters {
			r := e.newest(c)
			if r.State != fleet.RolloutPaused {
				continue
			}
			paused = true
			if err := e.operate(stepRollback, r); err != nil {
				// A previous Revision that holds a revoked API key hash is
				// not delivered again, so the operator goes on.
				e.must(e.operate(stepResume, r))
			}
		}
		if !paused {
			break
		}
		if round == settleRounds {
			e.watch.fail("a Rollout is still paused after %d rounds of rolling back", round)
		}
		e.settle("the Rollouts an operator rolled back ended")
	}
	e.build(kindSound, true)
	sound := e.contents[len(e.contents)-1].text
	e.note("one more sound change, %s", sound)
	d := revisionOf(envProd, sound).Digest()
	e.until("a sound change completed on every Node", settleLimit, func() string { return e.unserved(d) })
}

// settle lets time pass until nothing is under way, and stays so: what the
// end of a Rollout allows, as the promotion to the next Environment, begins
// a moment later.
func (e *rolloutEnv) settle(what string) {
	e.t.Helper()
	const rest = 4
	calm := 0
	e.until(what, settleLimit, func() string {
		why := e.restless()
		if calm++; why != "" {
			calm = 0
		} else if calm < rest {
			why = "nothing is under way, for a moment"
		}
		return why
	})
}

// unserved returns what keeps a Revision from having completed on every Node
// of the production Environment, empty for nothing.
func (e *rolloutEnv) unserved(d controlstore.Digest) string {
	e.t.Helper()
	if why := e.restless(); why != "" {
		return why
	}
	for _, c := range e.clusters {
		if c == clusterStage {
			continue
		}
		if got := e.watch.complete[c].Digest; got != d {
			r := e.newest(c)
			return fmt.Sprintf("Cluster %s completed %s last, not %s; its rollout %s is %s: %s %s", c, shortDigest(got), shortDigest(d), r.ID, r.State, r.Code, r.Reason)
		}
	}
	for _, n := range e.prod() {
		if !n.up || n.status.ActiveDigest != d {
			return fmt.Sprintf("the Node %s, connected: %v, runs %s", n.id, n.up, shortDigest(n.status.ActiveDigest))
		}
	}
	return ""
}

// restless has the approvers decide and returns what is still under way,
// empty for nothing: a Rollout that neither ended nor is paused, a promotion
// that neither ended nor waits for a paused Rollout, or a Node that does not
// run what it is served though no quarantine holds that from it.
func (e *rolloutEnv) restless() string {
	e.t.Helper()
	e.decide()
	last := e.watch.last
	// blocked are the Environments a paused Rollout holds up, and held the
	// Clusters whose Rollout an operator paused, which decides nothing about
	// the Nodes that refuse it.
	blocked, held := map[string]bool{}, map[string]bool{}
	for _, id := range slices.Sorted(maps.Keys(last.rollouts)) {
		switch r := last.rollouts[id]; {
		case r.State.Terminal():
		case r.State == fleet.RolloutPaused && !r.Short && r.Revert == nil:
			blocked[r.Environment], held[r.Cluster] = true, r.PausedBy != ""
		default:
			return fmt.Sprintf("rollout %s of Cluster %s is %s: %s %s", id, r.Cluster, r.State, r.Code, r.Reason)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(last.promotions)) {
		if p := last.promotions[id]; !p.State.Terminal() && !blocked[p.Environment] {
			return fmt.Sprintf("promotion %s to %s is %s: %s", id, p.Environment, p.State, p.Reason)
		}
	}
	for _, n := range e.nodes {
		s := e.serving(n.cluster)
		if a, ok := s.assigned(n.id); ok && !n.revoked && !s.holds(n.id) && n.status.ActiveDigest != a.Digest && (!held[n.cluster] || !n.refused) {
			return fmt.Sprintf("the Node %s runs %s and is served %s", n.id, shortDigest(n.status.ActiveDigest), shortDigest(a.Digest))
		}
	}
	return ""
}

// decide has two approvers approve what waits for them.
func (e *rolloutEnv) decide() {
	e.t.Helper()
	for _, user := range []string{"bob", "carol"} {
		reverts, promotions := e.waiting()
		if slices.ContainsFunc(reverts, func(r fleet.Rollout) bool { return !r.Held.Released() }) ||
			slices.ContainsFunc(promotions, func(p fleet.Promotion) bool { return p.State == fleet.PromotionAwaitingApproval }) {
			e.approve(user)
		}
	}
}

// rolloutHistory is a named history: a seed of FuzzRollout, with the
// transitions it is there for.
type rolloutHistory struct {
	name   string
	seed   uint64
	nodes  uint8
	setup  rolloutSetup
	script rolloutScript
	// makes are transitions the history makes, each for the reason its name
	// gives.
	makes []arrow
}

// TestRolloutTableReached proves that the seeds of FuzzRollout, which plain
// go test runs, reach every transition of the state table: the target fails
// for a history that does not make those it names, and together they name
// all of them.
func TestRolloutTableReached(t *testing.T) {
	table := lasting(readRolloutTable(t))
	reached, names := map[arrow]bool{}, map[string]bool{}
	for _, h := range rolloutHistories() {
		if h.name == "" || names[h.name] {
			t.Errorf("a history has the name %q, which is none or not its own", h.name)
		}
		names[h.name] = true
		for _, a := range h.makes {
			if reached[a] = true; !table[a] {
				t.Errorf("the history %q names %s, which the state table lacks", h.name, a)
			}
		}
	}
	for a := range table {
		if !reached[a] {
			t.Errorf("no history makes %s", a)
		}
	}
}
