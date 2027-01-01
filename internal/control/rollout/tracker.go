// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"iter"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// tracked is what a term noted about a Node: when things it reports began,
// which a report alone does not say.
type tracked struct {
	cluster string
	// asked is the assignment first sent at askedAt and not acknowledged
	// since, returns how often the Node came back in between, and
	// connectedAt when it last did.
	asked       fleet.AssignmentRef
	askedAt     time.Time
	returns     int
	connectedAt time.Time
	// acked is the assignment acknowledged last, seen at ackedAt, zero when
	// the leader learned of the Node with it.
	acked   fleet.AssignmentRef
	ackedAt time.Time
	// unreadyAt is when the Node was first seen not ready, laggingAt when
	// its active digest was first seen other than the served one, and
	// behindAt when its Last-Known-Good was first seen other than the
	// promoted digest; each zero while it is not so.
	unreadyAt, laggingAt, behindAt time.Time
	// served is the assignment the Node is served now, since servedAt.
	served   fleet.AssignmentRef
	servedAt time.Time
	// counters are the last cumulative counters by Rollout ID.
	counters map[string]fleet.Counters
}

// since keeps when a condition began: the zero time while it does not
// hold.
func since(at *time.Time, holds bool, now time.Time) {
	switch {
	case !holds:
		*at = time.Time{}
	case at.IsZero():
		*at = now
	}
}

// nodesOf returns what a Cluster's Nodes report, the same for the whole
// pass.
func (t *Term) nodesOf(cluster string) []Node {
	if ns, ok := t.statuses[cluster]; ok {
		return ns
	}
	return t.note(cluster, t.e.live.Nodes(cluster))
}

// statuses returns what nodes report.
func statuses(nodes []Node) iter.Seq[*fleet.NodeStatus] {
	return func(yield func(*fleet.NodeStatus) bool) {
		for i := range nodes {
			if !yield(&nodes[i].NodeStatus) {
				return
			}
		}
	}
}

// gather reads what every Node reports at once, for a sweep.
func (t *Term) gather() {
	byCluster := map[string][]fleet.NodeStatus{}
	for _, s := range t.e.live.Nodes("") {
		byCluster[s.Cluster] = append(byCluster[s.Cluster], s)
	}
	for _, c := range t.st.known() {
		t.note(c, byCluster[c])
	}
	seen := make(map[string]bool, len(t.tracked))
	for _, ns := range t.statuses {
		for i := range ns {
			seen[ns[i].NodeID] = true
		}
	}
	for id := range t.tracked {
		if !seen[id] {
			delete(t.tracked, id)
		}
	}
}

// note keeps the statuses of a Cluster's Nodes for the pass and notes since
// when what they report holds.
func (t *Term) note(cluster string, statuses []fleet.NodeStatus) []Node {
	out := make([]Node, len(statuses))
	for i, s := range statuses {
		n := t.tracked[s.NodeID]
		if n == nil || n.cluster != cluster {
			n = &tracked{cluster: cluster, acked: s.Acked}
			t.tracked[s.NodeID] = n
		}
		ordered := false
		if r := t.st.redeliveries.get(fleet.Key(cluster, s.NodeID)); r != nil {
			n.again(&s, r.rec.At, t.now)
			ordered = s.RedeliveredAt.Before(r.rec.At)
		}
		n.ask(&s, ordered, t.now)
		since(&n.unreadyAt, !s.Ready, t.now)
		out[i] = Node{NodeStatus: s, Asked: n.asked, AskedAt: n.askedAt, Returns: n.returns, UnreadyAt: n.unreadyAt, AckedAt: n.ackedAt}
	}
	t.statuses[cluster] = out
	return out
}

// ask notes which assignment the Node was sent and has not acknowledged,
// and how often it came back without doing so. A NACK tells of an
// assignment that was sent and answered between two passes. While a
// re-delivery is ordered, the Node has to acknowledge its Snapshot, whatever
// it acknowledged before.
func (n *tracked) ask(s *fleet.NodeStatus, ordered bool, now time.Time) {
	sent := s.Delivery == fleet.DeliverySent || s.Delivery == fleet.DeliveryLagging || s.Refused()
	switch {
	case sent && (ordered || s.Owed != s.Acked) && s.Owed != n.asked:
		n.asked, n.askedAt, n.returns = s.Owed, now, 0
	case !ordered && n.asked == s.Acked:
		n.asked, n.askedAt, n.returns = fleet.AssignmentRef{}, time.Time{}, 0
	case !s.ConnectedAt.Equal(n.connectedAt):
		n.returns++
	}
	n.connectedAt = s.ConnectedAt
	if n.acked != s.Acked {
		n.acked, n.ackedAt = s.Acked, now
	}
}

// again starts a Node's time to answer over at a re-delivery ordered since
// it was first sent the assignment. It lags no sooner than one ACK timeout
// after it: until then the report is of before it. A NACK of before it says
// nothing about the re-delivery, and is still reported until the Node
// answers that; it counts again once the Node had the time an assignment
// and its retries take.
func (n *tracked) again(s *fleet.NodeStatus, ordered, now time.Time) {
	if !n.askedAt.IsZero() && ordered.After(n.askedAt) {
		n.askedAt, n.returns = ordered, 0
	}
	if s.Delivery == fleet.DeliveryLagging && now.Before(ordered.Add(controlstream.AckTimeout)) {
		s.Delivery = fleet.DeliverySent
	}
	if s.Nack != nil && s.Nack.At.Before(ordered) && now.Before(ordered.Add(lostAfter)) {
		s.Nack = nil
	}
}

// verdict is what compiling a Revision the way a Node does gave: the codes
// it fails with. One that could not be found is looked for again.
type verdict struct {
	known bool
	codes []string
	again time.Time
}

// classified returns the Nodes of a Rollout's Cluster with each claimed
// deterministic NACK of its Revision classified. A Revision nobody checked
// yet is checked beside the passes, one at a time, and its NACKs count once
// that ended.
func (t *Term) classified(ctx context.Context, r fleet.Rollout) []Node {
	nodes := t.nodesOf(r.Cluster)
	claims := func(n *Node) bool {
		return n.Nack != nil && n.Nack.Deterministic && n.Nack.Assignment.Digest == r.Digest
	}
	if !slices.ContainsFunc(nodes, func(n Node) bool { return claims(&n) }) {
		return nodes
	}
	v := t.check(ctx, r.Digest)
	if v == nil || !v.known {
		return nodes
	}
	out := slices.Clone(nodes)
	for i := range out {
		if !claims(&out[i]) {
			continue
		}
		out[i].Class = NackTransient
		if slices.Contains(v.codes, out[i].Nack.Code) {
			out[i].Class = NackReproduced
		}
	}
	return out
}

// check returns what compiling a Revision gave, nil until it ran, which it
// starts.
func (t *Term) check(ctx context.Context, d controlstore.Digest) *verdict {
	v := t.verdicts[d]
	if v != nil && (v.known || t.now.Before(v.again)) {
		t.at(v.again)
		return v
	}
	if t.checking {
		return nil
	}
	t.checking = true
	t.jobs.start(ctx, func(ctx context.Context) func() {
		var codes []string
		err := t.e.attempt(ctx, func() (err error) {
			codes, err = t.e.reproduce(ctx, d)
			return err
		})
		return func() {
			t.checking = false
			next := &verdict{known: err == nil, codes: codes}
			if err != nil {
				next.again = t.e.o.Clock.Now().Add(checkRetry)
			}
			t.verdicts[d] = next
			t.failed(ctx, "the check of Revision "+d.String(), err)
		}
	})
	return t.verdicts[d]
}

// checkRetry is how long a failed attempt to reproduce a NACK waits for the
// next one (target).
const checkRetry = 5 * time.Second

// traffic is what a Cluster's Nodes served lately, by the minute.
type traffic struct{ minutes map[int64]fleet.Counters }

// recentMinutes is how much of a Cluster's traffic a baseline without
// Nodes on the previous Revision takes: 15 minutes (target).
const recentMinutes = 15

// serveTraffic adds what a Cluster's Nodes served since the last sweep to
// its current minute. Counters start again when a Node restarts, and those
// a leader sees first may be of long ago, so they only start its count.
func (t *Term) serveTraffic(cluster string) {
	tr := t.traffic[cluster]
	if tr == nil {
		tr = &traffic{minutes: map[int64]fleet.Counters{}}
		t.traffic[cluster] = tr
	}
	minute := t.now.Unix() / 60
	sum := tr.minutes[minute]
	nodes := t.nodesOf(cluster)
	for i := range nodes {
		s := &nodes[i].NodeStatus
		n := t.tracked[s.NodeID]
		first := n.counters == nil
		next := make(map[string]fleet.Counters, len(s.Counters))
		for id, c := range s.Counters {
			c = clamp(c)
			next[id] = c
			old, known := n.counters[id]
			switch {
			case first:
			case known && c.Requests >= old.Requests && c.ServerErrors >= old.ServerErrors:
				add(&sum, fleet.Counters{Requests: c.Requests - old.Requests, ServerErrors: c.ServerErrors - old.ServerErrors})
			default:
				add(&sum, c)
			}
		}
		n.counters = next
	}
	tr.minutes[minute] = sum
	for m := range tr.minutes {
		if m <= minute-recentMinutes {
			delete(tr.minutes, m)
		}
	}
}

// baseline returns what a new Rollout's gates compare with
// (docs/architecture/04-control-plane-and-gitops.md "Rollout plan, batches
// and gates"): the counters of the Nodes on the previous Revision, or, when
// those served too little to judge by, every request of the Cluster in the
// last 15 minutes this leader saw; of two too small ones the larger.
func (t *Term) baseline(cluster string, last *fleet.Rollout) fleet.Baseline {
	var before, recent fleet.Baseline
	if last != nil {
		before.From = fleet.BaselinePrevious
		for _, n := range t.nodesOf(cluster) {
			if n.Connected && n.ActiveDigest == last.Digest {
				c := clamp(n.Counters[last.ID])
				before.Requests += c.Requests
				before.ServerErrors += c.ServerErrors
			}
		}
	}
	if tr := t.traffic[cluster]; tr != nil {
		recent.From = fleet.BaselineRecent
		for _, c := range tr.minutes {
			recent.Requests += c.Requests
			recent.ServerErrors += c.ServerErrors
		}
	}
	switch {
	case before.Requests >= MinSample || (before.Requests > 0 && before.Requests >= recent.Requests):
		return before
	case recent.Requests > 0:
		return recent
	default:
		return fleet.Baseline{}
	}
}
