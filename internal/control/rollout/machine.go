// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// Codes a Rollout waits, pauses or is refused with.
const (
	// CodeGate is a promotion gate that is not satisfied.
	CodeGate = "RZ-CP-005"
	// CodeHeld is a revert or a promotion that awaits an approval.
	CodeHeld = "RZ-CP-006"
	// CodeTransition is a transition the state does not allow.
	CodeTransition = "RZ-CP-008"
	// CodeActive is a Cluster with another active Rollout.
	CodeActive = "RZ-CP-009"
	// CodeEnvironment is a Revision of another Environment.
	CodeEnvironment = "RZ-CP-016"
	// CodeNeverComplete is a Revision never complete in the Cluster.
	CodeNeverComplete = "RZ-CP-017"
	// CodeTombstoned is a rollback target that holds a revoked API key
	// hash.
	CodeTombstoned = "RZ-CP-023"
	// CodeSkew is a Revision with a field newer than a Node serves.
	CodeSkew = "RZ-CFG-024"
)

// Times of a Rollout, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Replica roles" and
// "Rollout plan, batches and gates").
const (
	// ReconnectGrace is how long after the streams' last disturbance, a
	// replica lost or a leader elected, a missing Node may only be on its
	// way to another replica, and after a Cluster had too few Nodes
	// connected, only on its way back with the others.
	ReconnectGrace = 5 * time.Minute
	// lostAfter is how long a Node may be gone before it lags: what an
	// assignment and its retries take to time out.
	lostAfter = (1 + controlstream.AckRetries) * controlstream.AckTimeout
	// revertAfter is how long a Node has to return to the previous
	// Revision.
	revertAfter = 3 * controlstream.AckTimeout
	// batchWindow is how long the gate of a batch after the canary set runs:
	// the longer of 30 s and three heartbeats.
	batchWindow = max(30*time.Second, controlstream.MissedHeartbeats*controlstream.HeartbeatInterval)
	// valueWait is the least time a gate window stays open past its end for
	// an external gate that returns no value.
	valueWait = 5 * time.Minute
)

// maxQuarantines bounds the quarantines of one step, each a record and an
// audit entry, and maxDetail what a Node's own words add to one, so an
// entry stays under the Control Store's limit; the next step takes the
// rest.
const (
	maxQuarantines = 250
	maxDetail      = 256
)

// NackClass is what became of a NACK whose Node claims it reproduces.
type NackClass string

// NACK classes; empty while the claim was not checked yet.
const (
	// NackReproduced: compiling the Revision fails the same way.
	NackReproduced NackClass = "deterministic"
	// NackTransient: it does not, so the NACK counts as transient and
	// quarantines its Node.
	NackTransient NackClass = "transient"
)

// Node is what the leader knows of a Node: its last report, and what the
// leader noted about it.
type Node struct {
	fleet.NodeStatus
	// Class classifies Nack.
	Class NackClass
	// Asked is the assignment the leader first saw sent to the Node at
	// AskedAt and that the Node has not acknowledged since, over however
	// many streams; zero for none. Returns counts how often the Node came
	// back since, each a retry.
	Asked   fleet.AssignmentRef
	AskedAt time.Time
	Returns int
	// UnreadyAt is when the leader first saw the Node not ready, zero while
	// it is ready.
	UnreadyAt time.Time
	// AckedAt is when the leader saw the Node acknowledge Acked, zero when
	// it had before the leader knew it.
	AckedAt time.Time
}

// unanswered reports whether a Node goes without an assignment that no ACK
// timeout of a stream ever ends: it loses its stream instead of answering,
// as one that crashes on the Revision does, or it refused the assignment,
// which is then not sent again. The time an assignment and its retries take
// passed since it was first sent, and since the Node came back it had an
// ACK timeout, or came back as often as there are retries. It returns when
// that may hold, zero for never.
func (n *Node) unanswered(now time.Time) (bool, time.Time) {
	if n.AskedAt.IsZero() || n.Unsent() {
		return false, time.Time{}
	}
	end := n.AskedAt.Add(lostAfter)
	if n.Returns < controlstream.AckRetries {
		end = later(end, n.ConnectedAt.Add(controlstream.AckTimeout))
	}
	return !now.Before(end), end
}

// Input is everything one step of a Rollout decides from. Nothing in it is
// modified.
type Input struct {
	Now time.Time
	// Steady is when the streams were last disturbed, as fleet.Live says.
	Steady time.Time
	// Rollout is the record, Plan its plan, the zero Plan without one, and
	// Acks its ACK bitmaps.
	Rollout fleet.Rollout
	Plan    fleet.Plan
	Acks    Acks
	// Epoch is the current storeEpoch, and Next the assignmentSeq the
	// Cluster's next assignment takes.
	Epoch, Next uint64
	// Nodes are the Cluster's, sorted by node.id.
	Nodes []Node
	// Quarantined are the quarantines that hold the assignment the Rollout
	// delivers, by node.id.
	Quarantined map[string]fleet.Quarantine
	// Revoked are the Nodes whose identity was revoked, or that a restore
	// refuses: none returns under its node.id.
	Revoked map[string]bool
	// Missing is how many enrolled Nodes of the Cluster are not connected.
	Missing int
	// Unserved are the Nodes that acknowledged no Revision and that none is
	// served to: their Cluster serves them nothing yet, or a quarantine
	// keeps it from them.
	Unserved map[string]bool
	// Known is the Cluster's Node count when its last Rollout completed, and
	// Published the one Ruralz Control publishes now, zero while it withholds
	// it. Count is what the plan is held against: Known, or as good a one as
	// there is, zero for none.
	Count, Known, Published uint32
	// Levels are the schema levels the Revision needs, by apiVersion.
	Levels map[string]uint32
	// PreviousTombstoned and TargetTombstoned report that the previous
	// Revision and the Rollout's own are no rollback targets.
	PreviousTombstoned, TargetTombstoned bool
	// Readings are what the external gates returned in the window under
	// way.
	Readings []Reading
}

// Delivery is the change a step makes to what the Cluster's Nodes are
// served.
type Delivery string

// Delivery changes; empty for none.
const (
	// DeliverFirst assigns the Revision at Input.Next and dispatches the
	// first batch.
	DeliverFirst Delivery = "first-batch"
	// DeliverNext dispatches one more batch of the plan.
	DeliverNext Delivery = "next-batch"
	// DeliverAll serves every Node the Revision and promotes it: the
	// Rollout is complete.
	DeliverAll Delivery = "all"
	// DeliverPrevious assigns the previous Revision at Input.Next to every
	// Node.
	DeliverPrevious Delivery = "previous"
	// DeliverNone stops serving the Revision when the Cluster has no
	// previous one to return to.
	DeliverNone Delivery = "none"
)

// Decision is what a step decided.
type Decision struct {
	// Rollout and Acks are the records after the step, each to commit when
	// Changed or AcksChanged says so.
	Rollout     fleet.Rollout
	Changed     bool
	Acks        Acks
	AcksChanged bool
	// Plan is a plan to store in place of the committed one, nil to keep
	// it; whoever commits the step sets Rollout.Plan to its digest.
	Plan *fleet.Plan
	// Deliver is what changes for the Nodes.
	Deliver Delivery
	// Quarantine are the Nodes to quarantine.
	Quarantine []fleet.Quarantine
	// Discard reports that the record is deleted: a pending revert whose
	// target is no rollback target anymore.
	Discard bool
	// Code and Waiting say what the Rollout waits for when nothing changed.
	Code, Waiting string
	// Wake is when time alone may change the answer, zero for never.
	Wake time.Time
}

// Done reports a step that changed nothing: the next one waits for a
// report, an operator or Wake.
func (d Decision) Done() bool {
	return !d.Changed && !d.AcksChanged && !d.Discard && len(d.Quarantine) == 0
}

// newMachine returns a machine over an input, whose records it never
// changes.
func newMachine(in *Input) *machine {
	m := &machine{in: in, r: in.Rollout, acks: in.Acks.Clone(), plan: in.Plan, nodes: make(map[string]*Node, len(in.Nodes))}
	for i := range in.Nodes {
		m.nodes[in.Nodes[i].NodeID] = &in.Nodes[i]
	}
	return m
}

// Step returns what a Rollout does next. It is a pure function of its
// input: the same committed state, reports and time give the same answer
// on any replica, and every change of state it returns is one of
// Transitions. A caller commits the decision and steps again until Done.
func Step(in Input) Decision {
	if in.Rollout.State.Terminal() {
		return Decision{Rollout: in.Rollout, Acks: in.Acks.Clone()}
	}
	m := newMachine(&in)
	switch {
	case m.r.Revert != nil:
		m.revert()
	case m.r.State == fleet.RolloutPending:
		m.pending()
	case m.r.State == fleet.RolloutPaused:
		m.paused()
	default:
		m.run()
	}
	if m.r.State != in.Rollout.State {
		m.d.Changed = true
		m.r.UpdatedAt = in.Now.UTC()
	}
	if len(m.d.Quarantine) > 0 {
		slices.SortFunc(m.d.Quarantine, func(a, b fleet.Quarantine) int { return compare(a.NodeID, b.NodeID) })
	}
	m.d.Rollout, m.d.Acks = m.r, m.acks
	return m.d
}

// machine is one step under way: r, acks and plan are the records as the
// step leaves them.
type machine struct {
	in    *Input
	r     fleet.Rollout
	acks  Acks
	plan  fleet.Plan
	nodes map[string]*Node
	// members are those a dispatched Rollout has now.
	members []string
	d       Decision
}

// wait records why nothing changes.
func (m *machine) wait(code, format string, args ...any) {
	m.d.Code, m.d.Waiting = code, fmt.Sprintf(format, args...)
}

// wake asks for another step at t, the earliest asked for winning.
func (m *machine) wake(t time.Time) {
	if m.d.Wake.IsZero() || t.Before(m.d.Wake) {
		m.d.Wake = t
	}
}

// steady reports whether the reconnect grace passed, since the streams were
// disturbed and since the Cluster had too few Nodes connected, so a missing
// Node is gone, and else asks to be woken once it did.
func (m *machine) steady() bool {
	end := later(m.in.Steady, m.r.BackAt).Add(ReconnectGrace)
	if m.in.Now.Before(end) {
		m.wake(end)
		return false
	}
	return true
}

// pending dispatches the plan's first batch once nothing holds it back.
func (m *machine) pending() {
	if m.r.StartedBy != "" && m.in.TargetTombstoned {
		m.d.Discard = true
		m.wait(CodeTombstoned, "the Revision holds a revoked API key hash")
		return
	}
	if !m.r.Held.Released() {
		m.wait(CodeHeld, "the revert waits for %d of %d approvals", m.r.Held.Needs-len(m.r.Held.Approvals), m.r.Held.Needs)
		return
	}
	members := Members(m.in.Nodes, m.in.Unserved)
	if !m.r.AnyMembers {
		known := m.in.Missing == 0 || (m.in.Count > 0 && len(members) >= int(m.in.Count))
		if !known && !m.steady() {
			m.wait("", "%d enrolled Nodes are not connected and may still be reconnecting", m.in.Missing)
			return
		}
		if m.tooFew(len(members)) {
			m.wait("", "%s", m.fewReason(len(members)))
			return
		}
	}
	if why := Skew(m.in.Levels, m.in.Nodes, members); why != "" {
		m.wait(CodeSkew, "%s", why)
		return
	}
	if m.first() {
		m.r.Strategy = v1alpha1.RolloutStrategyAllAtOnce
	}
	m.replace(NewPlan(m.r, members))
	m.r.State = fleet.RolloutProgressing
	if m.r.Strategy == v1alpha1.RolloutStrategyCanary {
		m.r.State = fleet.RolloutCanary
	}
	m.r.StartedAt = m.in.Now.UTC()
	m.dispatch()
}

// first reports whether the Cluster serves nothing yet: no Rollout completed
// there and no Node runs a Revision. A canary protects nothing then, and
// keeps the other Nodes from their first Revision until its gate passed,
// which it does not where nobody sends requests to a Cluster that is not
// ready.
func (m *machine) first() bool {
	return m.r.Previous.IsZero() && !slices.ContainsFunc(m.in.Nodes, func(n Node) bool { return acknowledged(&n) })
}

// tooFew reports whether n members number below half the Cluster's Node
// count, so a plan holds until its Nodes return.
func (m *machine) tooFew(n int) bool { return 2*n < int(m.in.Count) }

// fewReason says that n members are too few, and how many connected Nodes
// are late, which would else be missed among them.
func (m *machine) fewReason(n int) string {
	beside := ""
	if late := len(present(m.in.Nodes, func(*Node) bool { return true })) - n; late > 0 {
		beside = fmt.Sprintf(" beside %d that acknowledged no Revision yet", late)
	}
	return fmt.Sprintf("%d Nodes are connected%s, fewer than half of the %d the Cluster had", n, beside, m.in.Count)
}

// Skew returns why a Revision that needs levels cannot reach members: the
// first one that serves a lower schema level (RZ-CFG-024), and how many
// do; empty when every member serves it.
func Skew(levels map[string]uint32, nodes []Node, members []string) string {
	first, version, count := "", "", 0
	in := make(map[string]bool, len(members))
	for _, id := range members {
		in[id] = true
	}
	for i := range nodes {
		n := &nodes[i]
		if !in[n.NodeID] {
			continue
		}
		if v := behind(levels, n.SchemaLevels); v != "" {
			if count++; count == 1 {
				first, version = n.NodeID, v
			}
		}
	}
	if count == 0 {
		return ""
	}
	return fmt.Sprintf("%d Nodes serve a lower schema level of %s than the Revision needs, %s the first", count, version, first)
}

// behind returns the first apiVersion, in order, of which serves offers a
// lower level than needs, empty for none.
func behind(needs, serves map[string]uint32) string {
	found := ""
	for v, level := range needs {
		if serves[v] < level && (found == "" || v < found) {
			found = v
		}
	}
	return found
}

// replace makes p the Rollout's plan, unless it is the committed one.
func (m *machine) replace(p fleet.Plan) {
	if !m.r.Plan.IsZero() && reflect.DeepEqual(p, m.plan) {
		return
	}
	m.plan = p
	m.d.Plan, m.d.Changed = &p, true
	m.r.Members, m.r.Batches = len(p.Nodes), len(p.Batches)
}

// dispatch delivers the Revision to the next batch. A member that is not
// connected now is absent: it counts toward nothing until it
// acknowledged, like a late Node.
func (m *machine) dispatch() {
	start, end := span(m.plan, m.r.Dispatched)
	for i := start; i < end; i++ {
		if n := m.nodes[m.plan.Nodes[i]]; n == nil || !n.Connected {
			m.acks.Absent.Set(i)
			m.d.AcksChanged = true
		}
	}
	m.d.Deliver = DeliverNext
	if m.r.Dispatched == 0 {
		m.d.Deliver = DeliverFirst
		m.r.FirstSeq, m.r.Seq = m.in.Next, m.in.Next
	}
	m.r.Dispatched++
	m.r.BatchAt, m.r.WindowAt = m.in.Now.UTC(), time.Time{}
	m.d.Changed = true
}

// delivers reports whether ref is the Rollout's Revision in the current
// storeEpoch.
func (m *machine) delivers(ref fleet.AssignmentRef) bool {
	return ref.Epoch == m.in.Epoch && ref.Seq >= m.r.FirstSeq && ref.Digest == m.r.Digest && m.r.FirstSeq != 0
}

// nack returns a Node's NACK of the Rollout's Revision, nil without one.
func (m *machine) nack(n *Node) *fleet.NodeNack {
	if n == nil || n.Nack == nil || !m.delivers(n.Nack.Assignment) {
		return nil
	}
	return n.Nack
}

// dispatched returns how many plan members receive the Revision.
func (m *machine) dispatched() int {
	if m.r.Dispatched == 0 {
		return 0
	}
	return m.plan.Batches[m.r.Dispatched-1].End
}

// observe records the acknowledgments of the dispatched members and
// quarantines the Nodes that failed theirs: one whose assignment and
// retries timed out, one that loses its stream instead of answering, one
// gone for that long, and one whose NACK does not reproduce.
//
// While too few of the Cluster's Nodes are connected none is taken for
// gone: they all left together, and the Rollout holds until they return,
// each at its own time.
func (m *machine) observe() {
	m.members = Remaining(m.plan, m.in.Nodes, m.in.Unserved)
	if away := !m.r.AnyMembers && m.tooFew(len(m.members)); away != m.r.Away {
		m.r.Away, m.d.Changed = away, true
		if !away {
			m.r.BackAt = m.in.Now.UTC()
		}
	}
	end := m.dispatched()
	for i, id := range m.plan.Nodes[:end] {
		if n := m.nodes[id]; n != nil && m.delivers(n.Acked) && !m.acks.Acked.Has(i) {
			m.acks.Acked.Set(i)
			m.acks.Absent.Clear(i)
			m.d.AcksChanged = true
		}
	}
	for i, id := range m.plan.Nodes[:end] {
		if m.free(id) {
			m.check(id, m.acks.Acked.Has(i), m.acks.Absent.Has(i))
		}
	}
	if m.r.Dispatched < m.r.Batches {
		return
	}
	// The final batch took in every late Node; one never lags, so only a
	// NACK that does not reproduce quarantines it.
	members := make(map[string]bool, end)
	for _, id := range m.plan.Nodes {
		members[id] = true
	}
	for i := range m.in.Nodes {
		if n := &m.in.Nodes[i]; !members[n.NodeID] && m.free(n.NodeID) {
			m.unfounded(n)
		}
	}
}

// free reports whether a Node may still be quarantined.
func (m *machine) free(id string) bool {
	_, held := m.in.Quarantined[id]
	return !held && !m.in.Revoked[id] && len(m.d.Quarantine) < maxQuarantines
}

// check quarantines a dispatched member that failed its assignment. One
// whose NACK reproduces fails the Rollout instead, after an operator's pause
// once that is resumed.
func (m *machine) check(id string, acked, absent bool) {
	n := m.nodes[id]
	if m.unfounded(n) || acked || m.reproduced(n) {
		return
	}
	connected := n != nil && n.Connected
	switch {
	case connected && n.Delivery == fleet.DeliveryLagging && m.delivers(n.Owed), m.evades(n):
		reason, detail := fleet.QuarantineLagging, "it lost its stream each time it was sent the assignment"
		switch k := m.nack(n); {
		case connected && k != nil && k.Deterministic:
			reason, detail = fleet.QuarantineNack, "it answered the assignment with "+describe(k)+", which could not be checked against the Revision"
		case connected && k != nil:
			reason, detail = fleet.QuarantineNack, "it kept answering the assignment with "+describe(k)
		case connected && n.Delivery == fleet.DeliveryLagging:
			detail = "it acknowledged neither the assignment nor its retries"
		}
		m.quarantine(id, reason, detail)
	case !connected && !absent && !m.left(n) && m.lost(n):
		m.quarantine(id, fleet.QuarantineLagging, "it disconnected without acknowledging the assignment")
	}
}

// evades reports whether a Node lets the Rollout's assignment go unanswered
// by losing its stream, and else asks to be woken when that may hold. One
// that is gone does not while it may only be on its way back.
func (m *machine) evades(n *Node) bool {
	if n == nil || !m.delivers(n.Asked) {
		return false
	}
	is, end := n.unanswered(m.in.Now)
	switch {
	case is && !n.Connected:
		return !m.r.Away && m.steady()
	case !is && !end.IsZero():
		m.wake(end)
	}
	return is
}

// unfounded quarantines a Node that claims its NACK reproduces from the
// Revision when it does not.
func (m *machine) unfounded(n *Node) bool {
	k := m.nack(n)
	if k == nil || !k.Deterministic || n.Class != NackTransient {
		return false
	}
	m.quarantine(n.NodeID, fleet.QuarantineNack, "it answered the assignment with "+describe(k)+", which does not reproduce from the Revision")
	return true
}

// describe returns a NACK's code and the start of its detail, which is
// whatever the Node sent.
func describe(k *fleet.NodeNack) string {
	if k.Detail == "" {
		return clip(k.Code)
	}
	return clip(k.Code + ": " + k.Detail)
}

// clip returns s cut to maxDetail bytes.
func clip(s string) string { return cut8(s, maxDetail) }

// cut8 returns s as valid UTF-8, cut to limit bytes at a character.
func cut8(s string, limit int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= limit {
		return s
	}
	end := limit
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "..."
}

// quarantine holds a Node back from the assignment the Rollout delivers.
func (m *machine) quarantine(id string, reason fleet.QuarantineReason, detail string) {
	seq := m.r.Seq
	m.d.Quarantine = append(m.d.Quarantine, fleet.Quarantine{
		NodeID: id, Cluster: m.r.Cluster, Epoch: m.in.Epoch, Seq: seq,
		Reason: reason, Detail: detail, At: m.in.Now.UTC(),
	})
}

// left reports a Node that drained and closed its stream: it is not coming
// back.
func (m *machine) left(n *Node) bool { return n != nil && !n.Connected && n.Draining }

// lost reports a Node that is gone for longer than an assignment and its
// retries take, once the reconnect grace passed; until then it asks to be
// woken. None is while the Cluster has too few.
func (m *machine) lost(n *Node) bool {
	if m.r.Away || (n != nil && n.Connected) {
		return false
	}
	from := m.r.BatchAt
	if n != nil {
		from = n.LastSeen
	}
	end := from.Add(lostAfter)
	if m.in.Now.Before(end) {
		m.wake(end)
		return false
	}
	return m.steady()
}

// standing is what a dispatched member counts as.
type standing int

// Standings.
const (
	// standsOut: nothing, as something else than the Revision holds it
	// back, its identity is refused, or it drained and left.
	standsOut standing = iota
	// standsAbsent: nothing, as it was not connected when its batch was
	// dispatched and has not acknowledged since.
	standsAbsent
	// standsWaiting: it owes an acknowledgment.
	standsWaiting
	// standsFailed: it lags, quarantined for failing the Revision.
	standsFailed
	// standsLost: it lags, as it acknowledged and is gone for longer than
	// an assignment and its retries take.
	standsLost
	// standsAcked: it acknowledged and counts toward the gate.
	standsAcked
)

// stand returns what position i of the plan counts as once dispatched.
func (m *machine) stand(i int) standing {
	id := m.plan.Nodes[i]
	n := m.nodes[id]
	q, held := m.in.Quarantined[id]
	switch {
	case held && lags(q.Reason):
		return standsFailed
	case held || m.in.Revoked[id] || m.left(n):
		return standsOut
	case !m.acks.Acked.Has(i) && m.acks.Absent.Has(i):
		return standsAbsent
	case !m.acks.Acked.Has(i):
		return standsWaiting
	case m.lost(n):
		return standsLost
	default:
		return standsAcked
	}
}

// share is what one batch's members amount to.
type share struct {
	size int
	// acked count toward the gate, lagging toward the threshold, and
	// waiting still owe an acknowledgment.
	acked, lagging, waiting int
	// apart acknowledged but are gone, not yet for long, or were not heard
	// since the window opened.
	apart int
	// unready are the acked Nodes that are not ready, and overdue the ones
	// not ready for longer than an ACK timeout.
	unready, overdue []string
	samples          []Sample
	// refusal is the NACK of the first member that lags since it refused the
	// Revision, refuser; nil when none did.
	refusal *fleet.NodeNack
	refuser string
}

// share returns what batch b amounts to.
func (m *machine) share(b int) share {
	start, end := span(m.plan, b)
	s := share{size: end - start}
	for i := start; i < end; i++ {
		switch m.stand(i) {
		case standsOut, standsAbsent:
		case standsWaiting:
			s.waiting++
		case standsFailed, standsLost:
			s.lagging++
			if id := m.plan.Nodes[i]; s.refusal == nil {
				s.refusal, s.refuser = m.nack(m.nodes[id]), id
			}
		case standsAcked:
			m.counted(&s, m.plan.Nodes[i], m.nodes[m.plan.Nodes[i]])
		}
	}
	return s
}

// because returns the code and the reason of a Rollout that the members fail
// by lagging: with the NACK of one that refused the Revision, else why alone.
func (s share) because(why string) (code, reason string) {
	if s.refusal == nil {
		return "", why
	}
	return s.refusal.Code, fmt.Sprintf("%s; Node %s refused the Revision with %s", why, s.refuser, describe(s.refusal))
}

// lags reports whether a quarantine for reason counts toward the lagging
// threshold: the Node failed the Revision, rather than an operator or a
// tampered file holding it back.
func lags(reason fleet.QuarantineReason) bool {
	return slices.Contains([]fleet.QuarantineReason{fleet.QuarantineLagging, fleet.QuarantineNack, fleet.QuarantineLaggard}, reason)
}

// counted adds a Node that acknowledged to its batch.
func (m *machine) counted(s *share, id string, n *Node) {
	s.acked++
	if n == nil {
		s.apart++
		return
	}
	s.samples = append(s.samples, Sample{Node: id, Counters: n.Counters[m.r.ID]})
	if m.apart(n) {
		s.apart++
		return
	}
	unready, overdue := m.unready(n)
	if unready {
		s.unready = append(s.unready, id)
	}
	if overdue {
		s.overdue = append(s.overdue, id)
	}
}

// apart reports a Node that is disconnected, or was not heard since the
// gate window opened.
func (m *machine) apart(n *Node) bool {
	return !n.Connected || (!m.r.WindowAt.IsZero() && n.LastSeen.Before(m.r.WindowAt))
}

// unready reports whether a Node is not ready, and whether for longer than
// an ACK timeout; until then it asks to be woken.
func (m *machine) unready(n *Node) (is, overdue bool) {
	if n.Ready || n.Draining {
		return false, false
	}
	since := n.UnreadyAt
	if since.IsZero() {
		since = m.in.Now
	}
	end := since.Add(controlstream.AckTimeout)
	if m.in.Now.Before(end) {
		m.wake(end)
		return true, false
	}
	return true, true
}

// over reports whether more Nodes than the lagging threshold allows, one
// or 5% of size, are lagging.
func over(lagging, size int) bool { return 20*lagging > max(20, size) }

// run moves a dispatched Rollout on: it fails on a NACK that reproduces,
// pauses when most of the Cluster is gone, fails when too many Nodes of a
// batch lag, and else judges its last batch.
func (m *machine) run() {
	m.observe()
	if id, k := m.refused(); k != nil {
		m.fail(k.Code, fmt.Sprintf("Node %s refused the Revision with %s, which reproduces from it", id, describe(k)))
		return
	}
	if m.r.Away {
		if m.steady() {
			m.r.Short = true
			m.pause("", m.fewReason(len(m.members)))
			return
		}
		m.wait("", "%s, and may still be reconnecting", m.fewReason(len(m.members)))
		return
	}
	last := m.r.Dispatched - 1
	s := share{}
	for b := 0; b <= last; b++ {
		s = m.share(b)
		lagging := s.lagging
		if b > 0 {
			lagging += len(s.overdue)
		}
		if b >= m.r.Waived && over(lagging, s.size) {
			m.fail(s.because(fmt.Sprintf("%d of the %d Nodes of batch %d lag", lagging, s.size, b+1)))
			return
		}
	}
	if !m.closed(last) && !m.gate(last, s) {
		return
	}
	more := m.r.Dispatched < m.r.Batches
	if m.r.State == fleet.RolloutCanary {
		m.r.State, m.d.Changed = fleet.RolloutProgressing, true
		if !more {
			return
		}
	}
	switch {
	case !more:
		m.complete()
	case m.dispatchable():
		m.dispatch()
	default:
		m.wait("", "Nodes of batch %d are not connected and may still be reconnecting", m.r.Dispatched+1)
	}
}

// refused returns the first Node, by node.id, whose NACK of the Revision
// reproduces.
func (m *machine) refused() (string, *fleet.NodeNack) {
	for i := range m.in.Nodes {
		n := &m.in.Nodes[i]
		if _, held := m.in.Quarantined[n.NodeID]; !held && m.reproduced(n) {
			return n.NodeID, n.Nack
		}
	}
	return "", nil
}

// reproduced reports whether a Node refused the Revision with a NACK that
// reproduces from it.
func (m *machine) reproduced(n *Node) bool {
	k := m.nack(n)
	return k != nil && k.Deterministic && n.Class == NackReproduced
}

// dispatchable reports whether every member of the next batch is
// connected, or the reconnect grace passed, so one that is not is absent.
func (m *machine) dispatchable() bool {
	start, end := span(m.plan, m.r.Dispatched)
	for _, id := range m.plan.Nodes[start:end] {
		if n := m.nodes[id]; (n == nil || !n.Connected) && !m.left(n) && !m.in.Revoked[id] {
			return m.steady()
		}
	}
	return true
}

// closed reports whether the gate of batch b decided to go on.
func (m *machine) closed(b int) bool {
	return slices.ContainsFunc(m.r.Gates, func(g fleet.GateResult) bool {
		return g.Batch == b && (g.Outcome == fleet.GatePassed || g.Outcome == fleet.GateWaived || (g.Outcome == fleet.GateThin && b > 0))
	})
}

// gate reports whether batch b, whose members amount to s, lets the
// Rollout go on; else it recorded what it waits for, or failed or paused
// the Rollout.
func (m *machine) gate(b int, s share) bool {
	if s.waiting > 0 {
		m.wait("", "%d of the %d Nodes of batch %d have not acknowledged the Revision", s.waiting, s.size, b+1)
		return false
	}
	if m.r.Strategy != v1alpha1.RolloutStrategyCanary || len(m.plan.Nodes) == 0 {
		if s.acked == 0 && s.lagging > 0 && b >= m.r.Waived {
			m.fail(s.because("no Node acknowledged the Revision"))
			return false
		}
		return true
	}
	if b < m.r.Waived {
		m.close(b, fleet.GateWaived, "an operator resumed the Rollout", s)
		return true
	}
	if s.acked == 0 {
		// A canary whose Nodes all refused or never took the Revision tells
		// against it, while one whose Nodes all left tells nothing.
		if b == 0 && s.lagging > 0 {
			code, why := s.because("no Node acknowledged the Revision")
			return m.failGate(b, s, code, why)
		}
		return m.thin(b, s, "no Node of it is left to count")
	}
	if m.r.WindowAt.IsZero() {
		m.r.WindowAt, m.d.Changed = m.in.Now.UTC(), true
		return false
	}
	return m.judge(b, s)
}

// window returns how long the gate of batch b of a Rollout runs.
func window(r fleet.Rollout, b int) time.Duration {
	if b == 0 {
		return spec(r).CanaryBake()
	}
	return batchWindow
}

// judge evaluates the open gate window of batch b.
func (m *machine) judge(b int, s share) bool {
	end := m.r.WindowAt.Add(window(m.r, b))
	// A new leader evaluates nothing until the batch reported to it, or
	// would have.
	if heard := m.in.Steady.Add(controlstream.AckTimeout); s.apart > 0 && m.in.Now.Before(heard) {
		m.wake(heard)
		m.wait("", "%d Nodes of batch %d have not reported yet", s.apart, b+1)
		return false
	}
	if len(s.overdue) > 0 && b == 0 {
		return m.failGate(b, s, "", fmt.Sprintf("canary Node %s is not ready", s.overdue[0]))
	}
	j := Judge(s.samples, m.r.Baseline)
	if j.Outcome == fleet.GateFailed {
		return m.failGate(b, s, "", j.Reason)
	}
	for _, g := range m.gates() {
		if v, ok := m.reading(g.Name); ok && v.Broken != "" {
			return m.failGate(b, s, "", fmt.Sprintf("the value %s of external gate %s does not hold", v.Broken, g.Name))
		}
	}
	if m.in.Now.Before(end) {
		m.wake(end)
		m.wait("", "the gate of batch %d runs until %s", b+1, end.UTC().Format(time.RFC3339))
		return false
	}
	if s.apart > 0 || len(s.unready) > len(s.overdue) {
		m.wait("", "%d Nodes of batch %d are disconnected or not ready", s.apart+len(s.unready), b+1)
		return false
	}
	for _, g := range m.gates() {
		v, ok := m.reading(g.Name)
		if ok && v.Error == "" && !v.At.Before(end) {
			continue
		}
		deadline := end.Add(max(valueWait, 3*interval(g)))
		if m.in.Now.Before(deadline) {
			m.wake(deadline)
			m.wait("", "external gate %s has no value yet", g.Name)
			return false
		}
		why := v.Error
		if why == "" {
			why = "no query ended"
		}
		m.close(b, fleet.GateNoValue, fmt.Sprintf("external gate %s has no value: %s", g.Name, why), s)
		m.pause("", m.r.Gates[len(m.r.Gates)-1].Reason)
		return false
	}
	if j.Outcome == fleet.GateThin {
		return m.thin(b, s, j.Reason)
	}
	m.close(b, fleet.GatePassed, "", s)
	return true
}

// gates returns the external gates of the Rollout.
func (m *machine) gates() []v1alpha1.RolloutGate {
	if m.r.Spec == nil {
		return nil
	}
	return m.r.Spec.Gates
}

// reading returns what an external gate returned in the window under way.
func (m *machine) reading(name string) (Reading, bool) {
	i := slices.IndexFunc(m.in.Readings, func(v Reading) bool { return v.Name == name })
	if i < 0 {
		return Reading{}, false
	}
	return m.in.Readings[i], true
}

// thin ends the gate of a batch with too little to judge: a canary pauses,
// and a batch passes with a warning.
func (m *machine) thin(b int, s share, why string) bool {
	m.close(b, fleet.GateThin, why, s)
	if b == 0 {
		m.pause("", "the canary gate is thin: "+why)
		return false
	}
	return true
}

// failGate ends the gate of batch b as failed and with it the Rollout; code
// is that of a NACK it failed for.
func (m *machine) failGate(b int, s share, code, why string) bool {
	m.close(b, fleet.GateFailed, why, s)
	what := "the canary gate"
	if b > 0 {
		what = fmt.Sprintf("the gate of batch %d", b+1)
	}
	m.fail(code, what+" failed: "+why)
	return false
}

// close records what the gate of batch b decided.
func (m *machine) close(b int, outcome fleet.GateOutcome, why string, s share) {
	g := fleet.GateResult{Batch: b, Outcome: outcome, Reason: why, At: m.in.Now.UTC(), Counters: Judge(s.samples, m.r.Baseline).Counters}
	for _, e := range m.gates() {
		if v, ok := m.reading(e.Name); ok {
			g.External = append(g.External, v.result())
		} else {
			g.External = append(g.External, fleet.GateValue{Name: e.Name, Error: "no query ended"})
		}
	}
	m.r.Gates = append(slices.Clone(m.r.Gates), g)
	m.d.Changed = true
}

// fail reverts the Rollout, or pauses it without autoRollback, or when a
// revert would deliver a revoked API key hash.
func (m *machine) fail(code, why string) {
	switch {
	case !spec(m.r).AutoRollback():
		m.pause(code, why)
	case m.in.PreviousTombstoned && !m.r.Previous.IsZero():
		m.pause(CodeTombstoned, why+"; the previous Revision holds a revoked API key hash, so it is not delivered again")
	default:
		m.r.Revert = &fleet.Revert{At: m.in.Now.UTC()}
		m.r.Code, m.r.Reason = code, why
		m.d.Changed = true
	}
}

// pause stops the delivery until an operator resumes or rolls back.
func (m *machine) pause(code, why string) {
	m.r.PausedFrom, m.r.State = m.r.State, fleet.RolloutPaused
	m.r.Code, m.r.Reason = code, why
	m.d.Changed = true
	m.expel()
}

// expel quarantines the Nodes that refused the Revision with a NACK that
// reproduces, which a Rollout that is resumed leaves behind.
func (m *machine) expel() {
	for i := range m.in.Nodes {
		if n := &m.in.Nodes[i]; m.reproduced(n) && m.free(n.NodeID) {
			m.quarantine(n.NodeID, fleet.QuarantineNack, "it refused the Revision with "+describe(n.Nack))
		}
	}
}

// paused records what the Nodes of a paused Rollout report and decides
// nothing, except that a pause for too few Nodes ends once they returned:
// the batches left are planned again with them. A Node that refuses the
// Revision only now is left behind like those before it, unless an operator
// paused the Rollout, which then fails once it is resumed.
func (m *machine) paused() {
	m.observe()
	if !m.r.Short && m.r.PausedBy == "" {
		m.expel()
	}
	if !m.r.Short || m.r.Away {
		m.wait(m.r.Code, "%s", m.r.Reason)
		return
	}
	m.r.State, m.r.PausedFrom, m.r.Short, m.r.Reason = m.r.PausedFrom, "", false, ""
	m.replace(Replan(m.r, m.plan, m.members))
}

// complete ends the Rollout with every Node that counts on its Revision.
func (m *machine) complete() {
	m.r.State = fleet.RolloutComplete
	// While the count is withheld the one known before stays. The size of a
	// plan never becomes one: late Nodes are not in it.
	m.r.NodeCount = cmp.Or(m.in.Published, m.in.Known)
	m.d.Deliver = DeliverAll
}

// revert delivers the previous Revision to every Node and waits until the
// ones that activated the new one returned to it.
func (m *machine) revert() {
	if m.r.Previous.IsZero() {
		m.withdraw()
		return
	}
	if m.r.Revert.Seq == 0 {
		m.redeliver()
		return
	}
	waiting, stayed := 0, 0
	seen := make(map[string]bool, len(m.plan.Nodes))
	for i, id := range m.plan.Nodes[:m.dispatched()] {
		seen[id] = true
		n := m.nodes[id]
		// The bitmap keeps who still has to return, for the next leader.
		has := m.acks.Acked.Has(i)
		switch {
		case m.returned(n) || m.left(n) || m.in.Revoked[id]:
			if has {
				m.acks.Acked.Clear(i)
				m.d.AcksChanged = true
			}
			continue
		case !has && n != nil && n.ActiveDigest == m.r.Digest:
			m.acks.Acked.Set(i)
			m.d.AcksChanged = true
		case !has:
			continue
		}
		m.stay(id, n, &waiting, &stayed)
	}
	for i := range m.in.Nodes {
		if n := &m.in.Nodes[i]; !seen[n.NodeID] && n.ActiveDigest == m.r.Digest && !m.left(n) && !m.in.Revoked[n.NodeID] {
			m.stay(n.NodeID, n, &waiting, &stayed)
		}
	}
	switch {
	case waiting > 0:
		m.wait("", "%d Nodes have not returned to the previous Revision", waiting)
	case len(m.d.Quarantine) > 0 || m.d.AcksChanged:
	case over(stayed, m.dispatched()):
		m.r.State = fleet.RolloutFailed
		m.r.Reason = fmt.Sprintf("%s; %d Nodes did not return to the previous Revision", m.r.Reason, stayed)
	default:
		m.r.State = fleet.RolloutRolledBack
	}
}

// redeliver assigns the previous Revision, unless it stopped being a
// rollback target after the revert was decided: then the Rollout stays
// paused.
func (m *machine) redeliver() {
	if m.in.PreviousTombstoned {
		m.r.Revert = nil
		m.d.Changed = true
		why := "the previous Revision holds a revoked API key hash, so it is not delivered again"
		if m.r.State != fleet.RolloutPaused {
			m.pause(CodeTombstoned, m.r.Reason+"; "+why)
			return
		}
		m.r.Code, m.r.Reason = CodeTombstoned, why
		return
	}
	v := *m.r.Revert
	v.Seq, v.DeliveredAt = m.in.Next, m.in.Now.UTC()
	m.r.Revert, m.r.Seq = &v, v.Seq
	m.d.Deliver, m.d.Changed = DeliverPrevious, true
}

// withdraw ends the first Rollout of a Cluster, which has no previous
// Revision to return to: rolled back when no Node activated the Revision,
// else failed.
func (m *machine) withdraw() {
	m.d.Deliver = DeliverNone
	m.r.State = fleet.RolloutRolledBack
	if m.acks.Acked.Len() > 0 || slices.ContainsFunc(m.in.Nodes, func(n Node) bool { return n.ActiveDigest == m.r.Digest }) {
		m.r.State = fleet.RolloutFailed
		m.r.Reason += "; the Cluster has no previous Revision for the Nodes that activated this one"
	}
}

// returned reports whether a Node runs the previous Revision again.
func (m *machine) returned(n *Node) bool {
	return n != nil && (n.ActiveDigest == m.r.Previous ||
		(n.Acked.Epoch == m.in.Epoch && n.Acked.Seq >= m.r.Revert.Seq && n.Acked.Digest == m.r.Previous))
}

// stay counts a Node that still runs the reverted Revision, or was not
// heard since: waiting while it has time left, else stayed. A connected
// one that had its time is quarantined; a disconnected one receives the
// previous Revision once it returns.
func (m *machine) stay(id string, n *Node, waiting, stayed *int) {
	if q, held := m.in.Quarantined[id]; held {
		if q.Reason == fleet.QuarantineUnreverted {
			*stayed++
		}
		return
	}
	from := m.r.Revert.DeliveredAt
	connected := n != nil && n.Connected
	if connected && n.Unsent() {
		*waiting++
		return
	}
	// A Node has its time once it is sent the previous Revision, anew when
	// it comes back, but not for as long as it keeps leaving.
	asked := n != nil && n.Asked.Epoch == m.in.Epoch && n.Asked.Seq >= m.r.Revert.Seq
	if asked {
		from = later(from, n.AskedAt)
	}
	switch {
	case n == nil || (asked && n.Returns >= controlstream.AckRetries):
	case connected:
		from = later(from, n.ConnectedAt)
	default:
		from = later(from, n.LastSeen)
	}
	end := from.Add(revertAfter)
	if m.in.Now.Before(end) {
		m.wake(end)
		*waiting++
		return
	}
	switch {
	case connected && len(m.d.Quarantine) < maxQuarantines:
		detail := "it did not return to the previous Revision"
		if n.Refused() {
			detail += ", which it answered with " + describe(n.Nack)
		}
		m.quarantine(id, fleet.QuarantineUnreverted, detail)
	case !connected && !m.steady():
		*waiting++
	default:
		*stayed++
	}
}

// later returns the later of two times.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// compare orders strings.
func compare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// interval returns how often an external gate's query runs: its interval,
// at least MinInterval.
func interval(g v1alpha1.RolloutGate) time.Duration {
	return max(MinInterval, time.Duration(g.Interval))
}

// MinInterval is the shortest interval of an external gate (target): a
// shorter one runs as this.
const MinInterval = 5 * time.Second
