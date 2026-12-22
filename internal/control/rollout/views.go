// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// MemberState says where a Node stands in a Rollout.
type MemberState string

// Member states.
const (
	// MemberQueued: the batch that delivers the Revision to the Node was
	// not dispatched yet.
	MemberQueued MemberState = "queued"
	// MemberWaiting: the Node owes an acknowledgment, or, while the Rollout
	// reverts, has not returned from its Revision.
	MemberWaiting MemberState = "waiting"
	// MemberAck: it acknowledged the Revision.
	MemberAck MemberState = "ack"
	// MemberNack: it refused the Revision, which it is sent again unless the
	// refusal reproduces.
	MemberNack MemberState = "nack"
	// MemberLagging: it acknowledged the Revision and is gone or not ready
	// for too long, or never returned from a reverted one.
	MemberLagging MemberState = "lagging"
	// MemberQuarantined: it receives no assignment up to the one it failed.
	MemberQuarantined MemberState = "quarantined"
	// MemberAbsent: it counts toward nothing, as it was not connected when
	// its batch was dispatched, drained and left, or its identity is
	// refused.
	MemberAbsent MemberState = "absent"
	// MemberReturned: the Rollout reverts or reverted, and the Node does not
	// run its Revision.
	MemberReturned MemberState = "returned"
)

// Member is where one Node stands in a Rollout.
type Member struct {
	NodeID string `json:"nodeId"`
	// Batch is the index of the Node's batch in the plan, from zero. A Late
	// Node is outside the plan: it receives the Revision with the final
	// batch and counts toward no gate.
	Batch int         `json:"batch"`
	Late  bool        `json:"late,omitempty"`
	State MemberState `json:"state"`
	// Lagging reports that it counts toward the lagging threshold of its
	// batch, as a Node does that is quarantined for failing the Revision.
	Lagging bool `json:"lagging,omitempty"`
	// Quarantine is why it is quarantined, empty while it is not.
	Quarantine fleet.QuarantineReason `json:"quarantine,omitempty"`
	// Code is the RZ code of its NACK, and Detail what it said or why it is
	// in State.
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
	// At is since when, as far as the leader knows: a new leader knows of
	// NACKs and quarantines only.
	At time.Time `json:"at,omitzero"`
	// Connected, Ready and ActiveDigest are what the Node reports now, the
	// digest empty for none.
	Connected    bool   `json:"connected"`
	Ready        bool   `json:"ready"`
	ActiveDigest string `json:"activeDigest,omitempty"`
}

// Batch is what one batch of a Rollout amounts to.
type Batch struct {
	// Nodes is how many members it has, and Dispatched whether they receive
	// the Revision.
	Nodes      int  `json:"nodes"`
	Dispatched bool `json:"dispatched"`
	// Acked, Waiting and Lagging count its members, as the gate and the
	// lagging threshold do; the rest counts toward nothing. While the
	// Rollout reverts, Waiting are the Nodes that have not returned.
	Acked   int `json:"acked"`
	Waiting int `json:"waiting"`
	Lagging int `json:"lagging"`
	// Counters are what the Nodes that acknowledged served with the
	// Revision, which its gate compares with the Rollout's Baseline, and
	// GateEndsAt when the gate window under way ends, zero without one.
	fleet.Counters
	GateEndsAt time.Time `json:"gateEndsAt,omitzero"`
}

// Progress is where a Rollout stands.
type Progress struct {
	// Rollout is the record. Its digests are zero for none, and so are not
	// for a document as they are.
	Rollout fleet.Rollout
	// Code and Waiting say what an active Rollout waits for, with the RZ
	// code of an approval or a schema level it lacks; empty when nothing
	// holds it. External are the readings of its external gates in the gate
	// window under way.
	Code     string
	Waiting  string
	External []fleet.GateValue
	// Batches are the batches of its plan, none before it has one. Members
	// are the plan's Nodes in the order they are delivered to, and then,
	// while the Rollout is active, the late ones by node.id.
	Batches []Batch
	Members []Member
}

// Progress returns where a Rollout stands: what each Node of its plan
// answered, what every batch amounts to, and what the Rollout waits for.
// It reads committed state and what the Nodes report to the leader, and
// writes nothing. A Rollout that ended shows what was committed when it
// did. It returns access.ErrNotFound for an unknown Rollout.
func (e *Engine) Progress(ctx context.Context, id string) (Progress, error) {
	var out Progress
	err := e.look(ctx, func(ctx context.Context, t *Term) error {
		h, err := t.find(id)
		if err != nil {
			return err
		}
		if h.rec.State.Terminal() {
			in, err := t.records(ctx, h)
			if err != nil {
				return err
			}
			in.Nodes = t.nodesOf(h.rec.Cluster)
			for _, q := range t.st.quarantines.under(h.rec.Cluster) {
				if !q.rec.At.Before(h.rec.StartedAt) && !q.rec.At.After(h.rec.UpdatedAt) {
					in.Quarantined[q.rec.NodeID] = q.rec
				}
			}
			out = progress(in)
			return nil
		}
		in, err := t.input(ctx, h)
		if err != nil {
			return err
		}
		out = progress(in)
		if notes := e.notes.Load(); notes != nil {
			n := (*notes)[id]
			out.Code, out.Waiting, out.External = n.Code, n.Waiting, n.External
		}
		return nil
	})
	return out, err
}

// progress returns where the Rollout of an input stands. Like Step it is a
// pure function, and it counts every member as Step does.
func progress(in Input) Progress {
	m := newMachine(&in)
	out := Progress{Rollout: m.r}
	planned := make(map[string]bool, len(m.plan.Nodes))
	for b := range m.plan.Batches {
		start, end := span(m.plan, b)
		at := Batch{Nodes: end - start, Dispatched: b < m.r.Dispatched}
		for i := start; i < end; i++ {
			planned[m.plan.Nodes[i]] = true
			v := m.member(i, b)
			switch {
			case v.Lagging:
				at.Lagging++
			case v.State == MemberAck:
				at.Acked++
			case v.State == MemberWaiting:
				at.Waiting++
			}
			out.Members = append(out.Members, v)
		}
		if at.Dispatched && m.r.Revert == nil && !m.r.State.Terminal() {
			s := m.share(b)
			// A Node that was absent at the dispatch owes nothing, though it
			// may have refused the Revision since.
			at.Waiting = s.waiting
			at.Counters = Judge(s.samples, m.r.Baseline).Counters
			if b == m.r.Dispatched-1 && !m.r.WindowAt.IsZero() && !m.closed(b) {
				at.GateEndsAt = m.r.WindowAt.Add(window(m.r, b)).UTC()
			}
		}
		out.Batches = append(out.Batches, at)
	}
	if m.r.State.Terminal() || m.r.Dispatched == 0 {
		return out
	}
	for i := range in.Nodes {
		if n := &in.Nodes[i]; !planned[n.NodeID] && (n.Connected || n.ActiveDigest == m.r.Digest) {
			out.Members = append(out.Members, m.late(n))
		}
	}
	return out
}

// about returns what a Node reports now, and its quarantine and NACK.
func (m *machine) about(id string) Member {
	out := Member{NodeID: id}
	n := m.nodes[id]
	if n != nil {
		out.Connected, out.Ready = n.Connected, n.Ready
		if !n.ActiveDigest.IsZero() {
			out.ActiveDigest = n.ActiveDigest.String()
		}
	}
	k := m.nack(n)
	if q, held := m.in.Quarantined[id]; held {
		out.State, out.Quarantine, out.Detail, out.At = MemberQuarantined, q.Reason, q.Detail, q.At
		out.Lagging = lags(q.Reason)
		if k != nil {
			out.Code = k.Code
		}
		return out
	}
	if k != nil {
		out.State, out.Code, out.Detail, out.At = MemberNack, k.Code, clip(k.Detail), k.At
	}
	return out
}

// member returns where position i of the plan, in batch b, stands.
func (m *machine) member(i, b int) Member {
	id := m.plan.Nodes[i]
	n := m.nodes[id]
	out := m.about(id)
	out.Batch = b
	switch {
	case m.r.Revert != nil:
		return m.reverting(out, n, m.acks.Acked.Has(i))
	case b >= m.r.Dispatched:
		return Member{
			NodeID: id, Batch: b, State: MemberQueued,
			Connected: out.Connected, Ready: out.Ready, ActiveDigest: out.ActiveDigest,
		}
	case out.State == MemberQuarantined:
		return out
	case m.r.State.Terminal():
		return m.ended(out, i)
	}
	switch m.stand(i) {
	case standsOut:
		out.State, out.Code, out.Detail, out.At = MemberAbsent, "", m.why(id), time.Time{}
	case standsAbsent:
		if out.State == "" {
			out.State, out.Detail = MemberAbsent, "it was not connected when its batch was dispatched"
		}
	case standsLost:
		out.State, out.Lagging, out.Code, out.Detail = MemberLagging, true, "", "it acknowledged the Revision and is gone since"
		if out.At = (time.Time{}); n != nil {
			out.At = n.LastSeen
		}
	case standsAcked:
		m.answered(&out, n)
		if b == 0 || n == nil || m.apart(n) {
			break
		}
		if _, overdue := m.unready(n); overdue {
			out.State, out.Lagging, out.Detail, out.At = MemberLagging, true, "it acknowledged the Revision and is not ready since", n.UnreadyAt
		}
	case standsWaiting:
		m.owing(&out, n)
	case standsFailed:
		// Its quarantine said so.
	}
	return out
}

// why says why a member counts toward nothing.
func (m *machine) why(id string) string {
	if m.in.Revoked[id] {
		return "its identity is refused"
	}
	return "it drained and left"
}

// answered records an acknowledgment.
func (m *machine) answered(out *Member, n *Node) {
	out.State, out.Code, out.Detail, out.At = MemberAck, "", "", time.Time{}
	if n != nil && m.delivers(n.Acked) {
		out.At = n.AckedAt
	}
}

// owing records that a Node has not acknowledged, unless it answered with a
// NACK.
func (m *machine) owing(out *Member, n *Node) {
	if out.State == MemberNack {
		return
	}
	out.State = MemberWaiting
	switch {
	case n == nil || !n.Connected:
		out.Detail = "it is not connected"
		if n != nil {
			out.At = n.LastSeen
		}
	case m.delivers(n.Asked):
		out.At = n.AskedAt
	default:
		out.Detail = "the assignment waits to be sent"
	}
}

// reverting returns where a Node stands in a Rollout that reverts or
// reverted: on its way back from the Revision, or not on it.
func (m *machine) reverting(out Member, n *Node, stays bool) Member {
	held := out.Quarantine
	out.Lagging, out.Code, out.Detail, out.At = false, "", "", time.Time{}
	switch q := m.in.Quarantined[out.NodeID]; {
	case held == fleet.QuarantineUnreverted:
		out.Lagging, out.Detail, out.At = true, q.Detail, q.At
	case m.in.Revoked[out.NodeID] || m.left(n):
		out.State, out.Quarantine, out.Detail = MemberAbsent, "", m.why(out.NodeID)
	case held != "":
		out.Detail, out.At = q.Detail, q.At
	case m.r.State.Terminal() && stays:
		out.State, out.Lagging, out.Detail = MemberLagging, true, "it did not return from the Revision"
	case !m.r.State.Terminal() && !m.returned(n) && (stays || (n != nil && n.ActiveDigest == m.r.Digest)):
		out.State = MemberWaiting
	default:
		out.State = MemberReturned
	}
	return out
}

// ended returns where a member stood when a Rollout without a revert ended.
func (m *machine) ended(out Member, i int) Member {
	out.Code, out.Detail, out.At = "", "", time.Time{}
	out.State = MemberAbsent
	if m.acks.Acked.Has(i) {
		m.answered(&out, m.nodes[out.NodeID])
	}
	return out
}

// late returns where a Node outside the plan stands.
func (m *machine) late(n *Node) Member {
	out := m.about(n.NodeID)
	out.Late = true
	switch {
	case m.r.Revert != nil:
		out = m.reverting(out, n, false)
	case out.State == MemberQuarantined:
	case m.delivers(n.Acked):
		m.answered(&out, n)
	case m.r.Dispatched < m.r.Batches:
		out.State, out.Code, out.Detail, out.At = MemberQueued, "", "", time.Time{}
	default:
		m.owing(&out, n)
	}
	// It never counts toward a threshold.
	out.Lagging = false
	return out
}

// ClusterImpact is what a promotion changes in one Cluster.
type ClusterImpact struct {
	Cluster string
	// From is the Revision the promotion replaces there, zero when it is
	// the Cluster's first.
	From controlstore.Digest
	Impact
}

// RolloutImpact returns what a Rollout changes in its Cluster: the diff
// from the Revision the Cluster had completed when the Rollout was
// recorded, which an approver of a held revert is shown. It returns
// access.ErrNotFound for an unknown Rollout.
func (e *Engine) RolloutImpact(ctx context.Context, id string) (Impact, error) {
	var r fleet.Rollout
	if err := e.look(ctx, func(_ context.Context, t *Term) error {
		h, err := t.find(id)
		if err != nil {
			return err
		}
		r = h.rec
		return nil
	}); err != nil {
		return Impact{}, err
	}
	return e.compare(ctx, r.Previous, r.Digest)
}

// PromotionImpact returns what a promotion changes in each Cluster of its
// Environment, in the order they take it: the diff from what the Cluster
// completed last, or from what the promotion's own Rollout there replaced.
// A definitions promotion has none, as its changes say themselves what they
// relax. It returns access.ErrNotFound for an unknown promotion.
func (e *Engine) PromotionImpact(ctx context.Context, id string) ([]ClusterImpact, error) {
	var out []ClusterImpact
	var to controlstore.Digest
	if err := e.look(ctx, func(_ context.Context, t *Term) error {
		h, err := t.lookup(id)
		if err != nil {
			return err
		}
		if h.rec.Kind != fleet.PromotionRevision {
			return nil
		}
		to = h.rec.Digest
		for _, c := range t.st.clusters.under(h.rec.Environment) {
			out = append(out, ClusterImpact{Cluster: c.key, From: t.replaces(c.key, id)})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for i := range out {
		impact, err := e.compare(ctx, out[i].From, to)
		if err != nil {
			return nil, err
		}
		out[i].Impact = impact
	}
	return out, nil
}

// replaces returns the Revision a promotion replaces in a Cluster, zero
// when it is the Cluster's first: what its first Rollout there replaced,
// else what the Cluster completed last.
func (t *Term) replaces(cluster, promotion string) controlstore.Digest {
	for _, h := range t.st.rollouts.under(cluster) {
		if h.rec.Promotion == promotion {
			return h.rec.Previous
		}
	}
	if last := t.st.lastComplete(cluster); last != nil {
		return last.Digest
	}
	return controlstore.Digest{}
}
