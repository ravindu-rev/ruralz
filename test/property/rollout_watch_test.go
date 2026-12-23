// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package property

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// rolloutWatch holds a history to the state table. The leader's Store tells
// it of every commit, and it compares the records with those before: each
// change of a Rollout's state is an arrow of Figure 3 and happens for the
// reason the arrow gives, and what the Nodes are served and the promoted
// digest change only where the table says so. It judges by the records, by
// what the Nodes reported and by what the simulation knows, and by nothing
// of how the engine decides.
type rolloutWatch struct {
	env   *rolloutEnv
	table map[arrow]bool
	// made counts the transitions of the history.
	made map[arrow]int
	last *rolloutRecords
	// told is what the watch remembers of each Rollout, by ID.
	told map[string]*rolloutStory
	// complete is each Cluster's Rollout that completed last.
	complete map[string]fleet.Rollout
	// serving is what each Cluster was served before the commit under way,
	// which the leader decided it from.
	serving map[string]*rolloutServing
}

// rolloutStory is what the watch remembers of one Rollout.
type rolloutStory struct {
	// spec is Cluster.spec.rollout when the Rollout was recorded.
	spec    rolloutSpec
	batches []rolloutBatch
	// from is the state it was last paused in, and by the operator's action
	// that did, actNone for Ruralz Control.
	from fleet.RolloutState
	by   rolloutAct
	// passed is how many batches an operator resumed it past, and anyway
	// reports that one had it go on with fewer Nodes than half the Cluster.
	passed int
	anyway bool
	// failed reports that Ruralz Control stopped it in its canary and no
	// operator resumed it since.
	failed bool
	// rolled reports that an operator rolled it back.
	rolled bool
}

// rolloutBatch is a batch that was dispatched: its members, and those of
// them that were connected then.
type rolloutBatch struct {
	at         time.Time
	nodes, own []string
}

// rolloutRecords are the committed records the watch compares.
type rolloutRecords struct {
	// rollouts are every Cluster's by ID, with raw, their stored form.
	rollouts   map[string]fleet.Rollout
	raw        map[string]string
	promotions map[string]fleet.Promotion
	// promoted is each Cluster's promoted digest.
	promoted map[string]controlstore.Digest
	// served is what each enrolled Node is served by node.id, and held the
	// Nodes a quarantine keeps that from.
	served map[string]servedTo
	held   map[string]bool
}

// servedTo is the Revision a Node is served and the Rollout whose assignment
// delivers it.
type servedTo struct {
	digest  controlstore.Digest
	rollout string
}

// String names what a Node is served.
func (s servedTo) String() string {
	if s.digest.IsZero() {
		return "nothing"
	}
	return shortDigest(s.digest) + " of rollout " + s.rollout
}

// shortDigest returns the start of a digest for a message.
func shortDigest(d controlstore.Digest) string {
	if d.IsZero() {
		return "nothing"
	}
	return fmt.Sprintf("%x", d[:4])
}

// keptRollouts is how many Rollouts of a Cluster are kept whatever they are
// (docs/architecture/04-control-plane-and-gitops.md "Rollout states").
const keptRollouts = 50

// reconnectGrace is how long after its streams' last disturbance a Node may
// still be on its way back ("Replica roles").
const reconnectGrace = 5 * time.Minute

// newRolloutWatch returns the watch of a history that begins now.
func newRolloutWatch(env *rolloutEnv, table map[arrow]bool) *rolloutWatch {
	return &rolloutWatch{
		env: env, table: table, made: map[arrow]int{}, last: env.records(),
		told: map[string]*rolloutStory{}, complete: map[string]fleet.Rollout{}, serving: map[string]*rolloutServing{},
	}
}

// before notes what the leader's next commit is decided from.
func (w *rolloutWatch) before() {
	w.env.t.Helper()
	for _, c := range w.env.clusters {
		w.serving[c] = w.env.serving(c)
	}
}

// commit compares the records as a commit left them with those before.
func (w *rolloutWatch) commit() {
	w.env.t.Helper()
	before := w.last
	next := w.env.records()
	w.last = next
	for _, id := range slices.Sorted(maps.Keys(before.rollouts)) {
		if _, ok := next.rollouts[id]; !ok {
			w.gone(before, before.rollouts[id])
		}
	}
	for _, id := range slices.Sorted(maps.Keys(next.rollouts)) {
		w.changed(before, next, id)
	}
	w.free(next)
	w.delivered(before, next)
	w.promotes(before, next)
}

// fail ends the history at a violation, with what led to it.
func (w *rolloutWatch) fail(format string, args ...any) {
	w.env.t.Helper()
	w.env.t.Fatalf("%s\n%s", fmt.Sprintf(format, args...), w.env.story())
}

// move records a transition and fails when the table lacks it.
func (w *rolloutWatch) move(r fleet.Rollout, a arrow) {
	w.env.t.Helper()
	w.made[a]++
	w.env.note("%s: rollout %s %s, batch %d of %d, %s %s", r.Cluster, r.ID, a, r.Dispatched, r.Batches, r.Code, r.Reason)
	if !w.table[a] {
		w.fail("rollout %s made the transition %s, which the state table lacks", r.ID, a)
	}
}

// gone checks a record that was deleted: a pending revert that an operator
// rejected or whose Revision holds a revoked API key hash, or one that ended
// long ago.
func (w *rolloutWatch) gone(before *rolloutRecords, r fleet.Rollout) {
	w.env.t.Helper()
	w.move(r, arrow{r.State, noRollout})
	if r.State.Terminal() {
		kept := 0
		for _, other := range before.rollouts {
			if other.Cluster == r.Cluster {
				kept++
			}
		}
		if kept <= keptRollouts {
			w.fail("the record of rollout %s, %s, is gone among %d of Cluster %s", r.ID, r.State, kept, r.Cluster)
		}
		return
	}
	if r.StartedBy == "" || w.env.acting != actReject && !w.env.tombstoned(r.Environment, r.Digest) {
		w.fail("the record of rollout %s, %s and started by %q, is gone without a rejection", r.ID, r.State, r.StartedBy)
	}
}

// changed checks what a commit made of one Rollout.
func (w *rolloutWatch) changed(before, next *rolloutRecords, id string) {
	w.env.t.Helper()
	was, had := before.rollouts[id]
	r := next.rollouts[id]
	if !had {
		w.told[id] = &rolloutStory{spec: w.env.specs[r.Cluster]}
		w.move(r, arrow{noRollout, r.State})
		w.started(next, r)
		return
	}
	if before.raw[id] == next.raw[id] {
		return
	}
	if was.State.Terminal() {
		w.fail("rollout %s ended %s and its record changed again:\n%s\n%s", id, was.State, before.raw[id], next.raw[id])
	}
	s := w.told[id]
	if w.env.acting == actResume && (was.Short || was.State == fleet.RolloutPending) {
		s.anyway = true
	}
	if (was.Revert == nil) != (r.Revert == nil) {
		w.reverting(was, r, s)
	}
	if was.State != r.State {
		a := arrow{was.State, r.State}
		w.move(r, a)
		w.caused(a, was, r, s)
	} else if was.Short && !r.Short {
		s.by = w.env.acting
	}
	if r.Dispatched != was.Dispatched {
		w.dispatched(was, r, s)
	}
}

// started checks a Rollout that was recorded: its promotion is approved or
// not gated, or an operator started it as a revert.
func (w *rolloutWatch) started(next *rolloutRecords, r fleet.Rollout) {
	w.env.t.Helper()
	if r.Promotion == "" {
		if w.env.acting != actRevert || r.StartedBy == "" {
			w.fail("rollout %s belongs to no promotion and no operator started it", r.ID)
		}
		return
	}
	p, ok := next.promotions[r.Promotion]
	switch {
	case !ok:
		w.fail("rollout %s belongs to the promotion %s, which is not recorded", r.ID, r.Promotion)
	case r.Environment == envProd && w.env.setup.has(setupApproval) && (p.Needs < 1 || len(p.Approvals) < p.Needs):
		w.fail("rollout %s starts with %d of %d approvals of its promotion", r.ID, len(p.Approvals), p.Needs)
	}
	for i, a := range p.Approvals {
		if p.Source.Authored(a.User) || slices.ContainsFunc(p.Approvals[:i], func(b fleet.Approval) bool { return b.User == a.User }) {
			w.fail("rollout %s starts with the approval of %s, who authored the change or approved it twice", r.ID, a.User)
		}
	}
}

// caused checks the reason of a transition against the one its arrow gives
// in the state diagram.
func (w *rolloutWatch) caused(a arrow, was, r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	const (
		pending     = fleet.RolloutPending
		canary      = fleet.RolloutCanary
		progressing = fleet.RolloutProgressing
		paused      = fleet.RolloutPaused
		complete    = fleet.RolloutComplete
		rolledBack  = fleet.RolloutRolledBack
		failed      = fleet.RolloutFailed
	)
	switch a {
	case arrow{pending, canary}, arrow{pending, progressing}:
		if w.servesNothing(r.Cluster) {
			s.spec.canary = false // a canary protects nothing there
		}
		if s.spec.canary != (a.to == canary) {
			w.fail("rollout %s goes to %s under the strategy canary: %v", r.ID, a.to, s.spec.canary)
		}
		if !was.Held.Released() {
			w.fail("the held revert %s dispatches with %d of %d approvals", r.ID, len(was.Held.Approvals), was.Held.Needs)
		}
		w.planned(r, s)
	case arrow{canary, progressing}:
		w.gated(r, s)
		w.acknowledged(r, s)
	case arrow{canary, paused}, arrow{progressing, paused}:
		w.paused(a, r, s)
	case arrow{paused, canary}, arrow{paused, progressing}:
		w.resumed(a, was, s)
	case arrow{canary, rolledBack}, arrow{progressing, rolledBack}, arrow{paused, rolledBack}:
		w.returned(a, was, r, s)
	case arrow{canary, failed}, arrow{progressing, failed}, arrow{paused, failed}:
		w.stranded(a, was, r, s)
	case arrow{progressing, complete}:
		if s.failed {
			w.fail("rollout %s failed in its canary and completes", r.ID)
		}
		if r.Revert != nil || len(s.batches) != r.Batches {
			w.fail("rollout %s completes with %d of %d batches, reverting: %v", r.ID, len(s.batches), r.Batches, r.Revert != nil)
		}
		w.gated(r, s)
		w.acknowledged(r, s)
	}
}

// servesNothing reports whether no Rollout completed in a Cluster and none
// of its Nodes runs a Revision, so its next Rollout is its first.
func (w *rolloutWatch) servesNothing(cluster string) bool {
	if _, ok := w.complete[cluster]; ok {
		return false
	}
	for _, n := range w.env.live.Nodes(cluster) {
		if !n.ActiveDigest.IsZero() || n.Acked.Seq != 0 {
			return false
		}
	}
	return true
}

// members returns the members a plan of a Cluster made now has: its
// connected Nodes without those that drain and the late ones, which have yet
// to acknowledge their first Revision. None is late when none acknowledged
// one, and none that no Revision is served to.
func (w *rolloutWatch) members(cluster string) []fleet.NodeStatus {
	var in, all []fleet.NodeStatus
	acked := false
	for _, n := range w.env.live.Nodes(cluster) {
		if !n.Connected || n.Draining {
			continue
		}
		_, served := w.serving[cluster].assigned(n.NodeID)
		acked = acked || ran(n)
		if all = append(all, n); ran(n) || !served || w.serving[cluster].holds(n.NodeID) {
			in = append(in, n)
		}
	}
	if acked {
		return in
	}
	return all
}

// remaining returns how many members a dispatched Rollout has now: those a
// plan made now would have, and the connected Nodes of its own.
func (w *rolloutWatch) remaining(r fleet.Rollout) int {
	in := map[string]bool{}
	for _, n := range w.members(r.Cluster) {
		in[n.NodeID] = true
	}
	for _, id := range w.env.plan(r.Plan).Nodes {
		if st, ok := w.env.live.Node(id); ok && st.Connected && !st.Draining {
			in[id] = true
		}
	}
	return len(in)
}

// ran reports whether a Node acknowledged any Revision.
func ran(n fleet.NodeStatus) bool {
	return n.Acked != (fleet.AssignmentRef{}) || !n.ActiveDigest.IsZero()
}

// count returns the Node count a plan holds by: the one committed when the
// Cluster's last Rollout completed, or else what stands in for it.
func (w *rolloutWatch) count(cluster string, or uint32) uint32 {
	if n := w.complete[cluster].NodeCount; n != 0 {
		return n
	}
	return or
}

// settled reports whether the reconnect grace passed, so a Node that is not
// connected is not on its way back.
func (w *rolloutWatch) settled() bool {
	return !w.env.now().Before(w.env.led.Add(reconnectGrace)) && !w.env.now().Before(w.env.live.steady.Add(reconnectGrace))
}

// planned checks a Rollout that dispatches its first batch: the plan has the
// members there are, ordered by stable hash, and the first batch of a canary
// Rollout is the share of them that canary.percent says, at least one. Every
// member serves the schema levels the Revision needs, no Node is still on
// its way back unless the members are as many as the Cluster had, and unless
// an operator resumed it they are half as many at least.
func (w *rolloutWatch) planned(r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	members := w.members(r.Cluster)
	ids := make([]string, len(members))
	for i, n := range members {
		ids[i] = n.NodeID
		if w.env.outside.kinds[r.Digest] == kindAhead && n.SchemaLevels["ruralz/v1alpha1"] < 2 {
			w.fail("rollout %s is dispatched and its member %s serves a lower schema level than it needs", r.ID, n.NodeID)
		}
	}
	plan := w.env.plan(r.Plan)
	if want := fleet.Order(r.ID, ids); !slices.Equal(plan.Nodes, want) {
		w.fail("the plan of rollout %s has the members %v, want %v", r.ID, plan.Nodes, want)
	}
	first := len(ids)
	if s.spec.canary && first > 0 {
		first = max(1, (first*s.spec.percent+99)/100)
	}
	if plan.Batches[0].End != first {
		w.fail("the first batch of rollout %s has %d of %d Nodes, want %d", r.ID, plan.Batches[0].End, len(ids), first)
	}
	if s.anyway {
		return
	}
	count := w.count(r.Cluster, w.env.counted(r.Cluster))
	if 2*len(ids) < int(count) {
		w.fail("rollout %s is dispatched to %d Nodes, fewer than half of %d", r.ID, len(ids), count)
	}
	if missing := w.missing(r.Cluster); len(missing) > 0 && !w.settled() && (count == 0 || len(ids) < int(count)) {
		w.fail("rollout %s is dispatched while the Nodes %v may be on their way back", r.ID, missing)
	}
}

// missing returns the enrolled Nodes of a Cluster that the leader does not
// know connected, without those that drained.
func (w *rolloutWatch) missing(cluster string) []string {
	var out []string
	for _, n := range w.env.nodes {
		if st, ok := w.env.live.Node(n.id); n.cluster == cluster && !n.revoked && (!ok || !st.Connected && !st.Draining) {
			out = append(out, n.id)
		}
	}
	return out
}

// left reports a Node that is not coming back: its identity is refused, or
// it drained before it was gone.
func (w *rolloutWatch) left(id string) bool {
	st, ok := w.env.live.Node(id)
	return w.env.node(id).revoked || ok && !st.Connected && st.Draining
}

// dispatched checks a batch that was dispatched: the next one, and under
// canary once the gate of the one before had its window and no member of it
// is on its way back.
func (w *rolloutWatch) dispatched(was, r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	if r.Dispatched != was.Dispatched+1 || r.Dispatched > r.Batches {
		w.fail("rollout %s has %d of %d batches dispatched after %d", r.ID, r.Dispatched, r.Batches, was.Dispatched)
	}
	if len(s.batches) > 0 {
		w.gated(r, s)
		w.acknowledged(r, s)
	}
	plan := w.env.plan(r.Plan)
	start, end := 0, plan.Batches[r.Dispatched-1].End
	if r.Dispatched > 1 {
		start = plan.Batches[r.Dispatched-2].End
	}
	b := rolloutBatch{at: w.env.now(), nodes: plan.Nodes[start:end]}
	for _, id := range b.nodes {
		st, ok := w.env.live.Node(id)
		switch {
		case ok && st.Connected:
			b.own = append(b.own, id)
		case !w.left(id) && !w.settled():
			w.fail("rollout %s dispatches batch %d while its member %s may be on its way back", r.ID, r.Dispatched, id)
		}
	}
	s.batches = append(s.batches, b)
}

// gated checks that the gate of the last batch dispatched had its window: a
// canary's is canary.bake, and a later one's the longer of 30 s and three
// heartbeats. An operator resumes a Rollout past its gates, and a batch
// whose Nodes all left has nothing to wait for.
func (w *rolloutWatch) gated(r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	n := len(s.batches)
	b := s.batches[n-1]
	counts := func(id string) bool { return w.env.node(id).acked[r.ID] && !w.left(id) && !w.last.held[id] }
	if !s.spec.canary || n <= s.passed || !slices.ContainsFunc(b.nodes, counts) {
		return
	}
	window := max(30*time.Second, controlstream.MissedHeartbeats*controlstream.HeartbeatInterval)
	if n == 1 {
		window = s.spec.bake
	}
	if since := w.env.now().Sub(b.at); since < window {
		w.fail("rollout %s goes on %s after batch %d, within its gate window of %s", r.ID, since, n, window)
	}
}

// acknowledged checks a Rollout that goes on or completes: every member that
// was connected when its batch was dispatched acknowledged the Revision,
// unless it is quarantined or left. One that was not counts toward nothing
// until it does.
func (w *rolloutWatch) acknowledged(r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	for i, b := range s.batches {
		for _, id := range b.own {
			if !w.env.node(id).acked[r.ID] && !w.last.held[id] && !w.left(id) {
				w.fail("rollout %s goes on, and the Node %s of batch %d neither acknowledged its Revision nor is quarantined", r.ID, id, i+1)
			}
		}
	}
}

// paused checks what stopped a Rollout: an operator, a failure where
// autoRollback is false, or what the document makes a pause even where it is
// true: a canary that served too little, an external gate without a value,
// too few Nodes, or a previous Revision that may not be delivered again.
func (w *rolloutWatch) paused(a arrow, r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	if s.from, s.by = a.from, w.env.acting; s.by == actPause {
		return
	}
	if r.Short {
		if n, count := w.remaining(r), w.count(r.Cluster, uint32(r.Members)); 2*n >= int(count) || !w.settled() { //nolint:gosec // G115: a count of Nodes.
			w.fail("rollout %s is paused for too few Nodes with %d of %d connected, and none on its way back: %v", r.ID, n, count, w.settled())
		}
		return
	}
	s.failed = s.failed || a.from == fleet.RolloutCanary
	if s.spec.pauses || r.Code == "RZ-CP-023" && w.env.tombstoned(r.Environment, r.Previous) {
		return
	}
	if n := len(r.Gates); n > 0 {
		if g := r.Gates[n-1]; g.Outcome == fleet.GateNoValue || g.Outcome == fleet.GateThin && g.Batch == 0 {
			return
		}
	}
	w.fail("rollout %s has autoRollback and is paused for %s %s", r.ID, r.Code, r.Reason)
}

// resumed checks what let a paused Rollout go on: an operator, or the Nodes
// that returned after a pause for too few of them. It goes on in the state
// it was paused in.
func (w *rolloutWatch) resumed(a arrow, was fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	if a.to != s.from {
		w.fail("rollout %s was paused in %s and goes on in %s", was.ID, s.from, a.to)
	}
	if w.env.acting != actResume {
		if n, count := w.remaining(was), w.count(was.Cluster, uint32(was.Members)); !was.Short || 2*n < int(count) { //nolint:gosec // G115: a count of Nodes.
			w.fail("rollout %s goes on without an operator after its pause for %s %s, with %d of %d Nodes", was.ID, was.Code, was.Reason, n, count)
		}
		return
	}
	s.failed = false
	if s.by != actPause && !was.Short {
		s.passed = len(s.batches)
	}
}

// reverting checks why a Rollout begins to return to the previous Revision,
// an operator who rolls it back or a failure where autoRollback is true, or
// why it stops to: that Revision holds a revoked API key hash.
func (w *rolloutWatch) reverting(was, r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	switch {
	case r.Revert == nil:
		if s.rolled = false; !w.env.tombstoned(r.Environment, r.Previous) || r.State != fleet.RolloutPaused {
			w.fail("rollout %s stops to revert and is %s", r.ID, r.State)
		}
	case w.env.acting == actRollback:
		s.rolled = true
	case s.spec.pauses || was.State == fleet.RolloutPaused:
		w.fail("the %s rollout %s, autoRollback: %v, reverts and no operator rolled it back: %s", was.State, r.ID, !s.spec.pauses, r.Reason)
	default:
		s.failed = s.failed || was.State == fleet.RolloutCanary
	}
}

// took reports whether a Node is on a Rollout's Revision or was: it
// acknowledged it, or it runs it, as one does that an earlier Rollout of the
// same Revision could not take back.
func (w *rolloutWatch) took(n *rolloutNode, r fleet.Rollout) bool {
	st, known := w.env.live.Node(n.id)
	return n.cluster == r.Cluster && (n.acked[r.ID] || known && st.ActiveDigest == r.Digest)
}

// staying returns the Nodes that took a Rollout's Revision and that the
// leader does not know back on another, in all, and those of them that a
// revert counts as not returned at least: disconnected ones it knows run the
// Revision, and those it quarantined for that.
func (w *rolloutWatch) staying(r fleet.Rollout) (all, counted int) {
	for _, n := range w.env.nodes {
		st, known := w.env.live.Node(n.id)
		if !w.took(n, r) || known && st.ActiveDigest != r.Digest {
			continue
		}
		all++
		q, held := w.env.serving(n.cluster).quarantines[n.id]
		if known && !w.left(n.id) && (held && q.Reason == fleet.QuarantineUnreverted || !held && !st.Connected) {
			counted++
		}
	}
	return all, counted
}

// over reports whether more Nodes than max(1, 5%) of those dispatched did
// not return.
func (s *rolloutStory) over(n int) bool {
	dispatched := 0
	for _, b := range s.batches {
		dispatched += len(b.nodes)
	}
	return 20*n > max(20, dispatched)
}

// returned checks a Rollout that ended rolled-back: from paused only an
// operator's rollback does, no connected Node still runs its Revision unless
// it is quarantined or its identity is refused, and no more Nodes than the
// threshold did not return.
func (w *rolloutWatch) returned(a arrow, was, r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	w.reversed(a, was, r, s)
	if r.Previous.IsZero() {
		if all, _ := w.staying(r); all > 0 {
			w.fail("rollout %s is rolled-back without a previous Revision, and %d Nodes run its own", r.ID, all)
		}
		return
	}
	if r.Digest == r.Previous {
		return
	}
	for _, n := range w.env.live.Nodes(r.Cluster) {
		if n.Connected && n.ActiveDigest == r.Digest && !w.last.held[n.NodeID] && !w.left(n.NodeID) {
			w.fail("rollout %s is rolled-back, and the connected Node %s still runs its Revision", r.ID, n.NodeID)
		}
	}
	if _, counted := w.staying(r); s.over(counted) {
		w.fail("rollout %s is rolled-back, and %d Nodes did not return", r.ID, counted)
	}
}

// stranded checks a Rollout that ended failed: its revert could not finish,
// as more Nodes than the threshold did not return, or as a Cluster's first
// Rollout has no Revision to return to.
func (w *rolloutWatch) stranded(a arrow, was, r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	w.reversed(a, was, r, s)
	all, _ := w.staying(r)
	if r.Previous.IsZero() && w.activated(r) {
		return
	}
	if r.Previous.IsZero() || !s.over(all) {
		w.fail("rollout %s is failed, and %d Nodes did not return", r.ID, all)
	}
}

// activated reports whether any Node ever took a Rollout's Revision.
func (w *rolloutWatch) activated(r fleet.Rollout) bool {
	return slices.ContainsFunc(w.env.nodes, func(n *rolloutNode) bool { return w.took(n, r) })
}

// reversed checks what both ends of a revert have in common.
func (w *rolloutWatch) reversed(a arrow, was, r fleet.Rollout, s *rolloutStory) {
	w.env.t.Helper()
	if was.Revert == nil || r.Revert == nil {
		w.fail("rollout %s is %s without a revert", r.ID, r.State)
	}
	if a.from == fleet.RolloutPaused && !s.rolled {
		w.fail("the paused rollout %s is %s, and no operator rolled it back", r.ID, r.State)
	}
}

// free checks that a Cluster has at most one active Rollout.
func (w *rolloutWatch) free(next *rolloutRecords) {
	w.env.t.Helper()
	active := map[string]string{}
	for _, id := range slices.Sorted(maps.Keys(next.rollouts)) {
		r := next.rollouts[id]
		if r.State.Terminal() {
			continue
		}
		if other := active[r.Cluster]; other != "" {
			w.fail("Cluster %s has the active Rollouts %s and %s", r.Cluster, other, id)
		}
		active[r.Cluster] = id
	}
}

// delivered checks what a commit changed of what Nodes are served: the
// Revision of a Rollout reaches a Node only in the states that deliver,
// canary, progressing and complete, and in canary only the canary set; the
// previous one only for a revert.
func (w *rolloutWatch) delivered(before, next *rolloutRecords) {
	w.env.t.Helper()
	for _, id := range slices.Sorted(maps.Keys(next.served)) {
		was, known := before.served[id]
		is := next.served[id]
		if !known || is == was {
			continue
		}
		cluster := w.env.clusterOf(id)
		r, ok := w.delivering(before, next, cluster)
		switch {
		case !ok:
			w.fail("the Node %s is served %s instead of %s, and Cluster %s has no Rollout under way", id, is, was, cluster)
		case r.Revert == nil && is.rollout == r.ID && is.digest == r.Digest:
			if r.State != fleet.RolloutCanary && r.State != fleet.RolloutProgressing && r.State != fleet.RolloutComplete {
				w.fail("the %s rollout %s delivers its Revision to the Node %s", r.State, r.ID, id)
			}
		case r.Revert == nil:
			w.fail("the Node %s is served %s instead of %s while rollout %s is %s and reverts nothing", id, is, was, r.ID, r.State)
		case is.digest != r.Previous:
			w.fail("the revert of rollout %s serves the Node %s %s, not the previous Revision", r.ID, id, is)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(next.rollouts)) {
		if r := next.rollouts[id]; r.State == fleet.RolloutCanary && (r.Revert == nil || r.Revert.Seq == 0) {
			w.canary(next, r)
		}
	}
}

// delivering returns the Rollout of a Cluster that was active before a
// commit or is after it.
func (w *rolloutWatch) delivering(before, next *rolloutRecords, cluster string) (fleet.Rollout, bool) {
	for _, id := range slices.Sorted(maps.Keys(next.rollouts)) {
		r := next.rollouts[id]
		if r.Cluster == cluster && (!r.State.Terminal() || !before.rollouts[id].State.Terminal()) {
			return r, true
		}
	}
	return fleet.Rollout{}, false
}

// canary checks that a Rollout in its canary reaches the canary set and no
// other Node, however often Nodes reconnect or join.
func (w *rolloutWatch) canary(next *rolloutRecords, r fleet.Rollout) {
	w.env.t.Helper()
	plan := w.env.plan(r.Plan)
	set := map[string]bool{}
	for _, id := range plan.Nodes[:plan.Batches[0].End] {
		set[id] = true
	}
	for id, to := range next.served {
		// Without another batch the canary set is all there is, and late
		// Nodes join it.
		if w.env.clusterOf(id) == r.Cluster && len(plan.Batches) > 1 && set[id] != (to.rollout == r.ID) {
			w.fail("rollout %s is in its canary, and the Node %s, in the canary set: %v, is served %s", r.ID, id, set[id], to)
		}
	}
}

// promotes checks the promoted digest of every Cluster: it is the Revision
// of the Rollout that completed last, so it changes with a transition to
// complete and with nothing else.
func (w *rolloutWatch) promotes(before, next *rolloutRecords) {
	w.env.t.Helper()
	for _, id := range slices.Sorted(maps.Keys(next.rollouts)) {
		if r := next.rollouts[id]; r.State == fleet.RolloutComplete && before.rollouts[id].State != fleet.RolloutComplete {
			w.complete[r.Cluster] = r
		}
	}
	for _, cluster := range w.env.clusters {
		if is, want := next.promoted[cluster], w.complete[cluster].Digest; is != want {
			w.fail("the promoted digest of Cluster %s is %s, and the Rollout that completed last delivered %s", cluster, shortDigest(is), shortDigest(want))
		}
	}
}

// rolloutSpec is what a history sets of Cluster.spec.rollout.
type rolloutSpec struct {
	// canary is the strategy, all-at-once without it.
	canary  bool
	percent int
	bake    time.Duration
	// pauses is autoRollback: false.
	pauses bool
	// gated adds an external gate.
	gated bool
}

// rollout returns the definition's form of the spec.
func (s rolloutSpec) rollout() *v1alpha1.ClusterRollout {
	strategy, auto := v1alpha1.RolloutStrategyAllAtOnce, !s.pauses
	if !s.canary {
		return &v1alpha1.ClusterRollout{Strategy: &strategy, AutoRollback: &auto}
	}
	strategy = v1alpha1.RolloutStrategyCanary
	percent, bake := int32(s.percent), v1alpha1.Duration(s.bake) //nolint:gosec // G115: a percentage.
	out := &v1alpha1.ClusterRollout{Strategy: &strategy, AutoRollback: &auto, Canary: &v1alpha1.Canary{Percent: &percent, Bake: &bake}}
	if s.gated {
		limit := 0.01
		out.Gates = []v1alpha1.RolloutGate{{
			Name: "errors", Interval: v1alpha1.Duration(30 * time.Second),
			Prometheus: v1alpha1.PrometheusQuery{Query: "errors"}, Threshold: v1alpha1.GateThreshold{Max: &limit},
		}}
	}
	return out
}
