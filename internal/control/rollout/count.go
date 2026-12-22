// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"context"
	"math"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// Rules of the published Node count, every one a target
// (docs/architecture/04-control-plane-and-gitops.md "Replica roles" and
// docs/architecture/11-scalability-and-distributed-state.md "Ruralz Control
// availability").
const (
	// qualifyAfter is how long a Node stays connected before it counts.
	qualifyAfter = 10 * time.Minute
	// silentAfter is how long a qualified Node may be silent.
	silentAfter = controlstream.MissedHeartbeats * controlstream.HeartbeatInterval
	// riseEvery is the least time between two increases, and riseBy how
	// much the count rises in it.
	riseEvery = time.Minute
	riseBy    = 1.1
	// caughtUp is the share of the connected Nodes that acknowledged, in
	// percent, that qualify before a withheld count is published.
	caughtUp = 90
	// maxRecords bounds the records one sweep writes for a Cluster, so an
	// entry stays under the Control Store's limit; the next sweep takes the
	// rest.
	maxRecords = 1000
)

// qualification records what qualified a Node for its Cluster's Node count:
// that it stayed connected and ready for qualifyAfter. It outlives leaders
// and streams, so neither lowers a count.
type qualification struct {
	NodeID  string    `json:"nodeId"`
	Cluster string    `json:"cluster"`
	At      time.Time `json:"at"`
}

// rise is an increase of a published count under way: the count it began
// from, and when. A new leader starts it over from the committed count.
type rise struct {
	from uint32
	at   time.Time
}

// count publishes a Cluster's Node count: how many of its Nodes qualified.
// Only a qualified Node that went silent lowers it, and only once the
// reconnect grace passed since a replica was lost or began to lead; it
// drops at once and rises at most 10% per minute. A Cluster without a
// count, as at first and after a restore, gets one once nearly all its
// Nodes qualified: until then the count is withheld, and Nodes keep the
// last one they know.
func (t *Term) count(ctx context.Context, cluster string) error {
	nodes := t.nodesOf(cluster)
	byID := make(map[string]*Node, len(nodes))
	able := 0
	for i := range nodes {
		n := &nodes[i]
		byID[n.NodeID] = n
		if countable(n) {
			able++
		}
	}
	steady := !t.now.Before(t.steady().Add(ReconnectGrace))
	c := t.change()
	qualified := map[string]bool{}
	for _, h := range t.st.qualified.under(cluster) {
		if t.before(h.rec.At) || (steady && t.silent(byID[h.rec.NodeID])) {
			if len(c.ops) < maxRecords {
				c.remove(fleet.BucketQualifications, h.key, h.index)
			}
			continue
		}
		qualified[h.rec.NodeID] = true
	}
	for i := range nodes {
		n := &nodes[i]
		if qualified[n.NodeID] || !countable(n) || t.now.Before(n.ConnectedAt.Add(qualifyAfter)) || len(c.ops) >= maxRecords {
			continue
		}
		key := fleet.Key(cluster, n.NodeID)
		index := uint64(0)
		if old := t.st.qualified.get(key); old != nil {
			index = old.index
		}
		c.put(fleet.BucketQualifications, key, qualification{NodeID: n.NodeID, Cluster: cluster, At: t.now}, index)
		qualified[n.NodeID] = true
	}
	t.publish(c, cluster, uint32(min(len(qualified), math.MaxUint32)), able, steady) //nolint:gosec // G115: bounded by the min.
	return c.commit(ctx)
}

// countable reports a Node that may qualify: connected, ready and past its
// first acknowledgment.
func countable(n *Node) bool {
	return n.Connected && n.Ready && (n.Acked.Seq != 0 || !n.ActiveDigest.IsZero())
}

// silent reports a Node that missed three heartbeats, or was not heard at
// all.
func (t *Term) silent(n *Node) bool {
	return n == nil || (!n.Connected && !t.now.Before(n.LastSeen.Add(silentAfter)))
}

// before reports whether a record is of before the restore that started the
// deployment: the Nodes it counted may be gone.
func (t *Term) before(at time.Time) bool {
	r := t.st.recovery.Restore
	return r != nil && at.Before(r.At)
}

// publish writes the count that follows from the qualified Nodes. It never
// publishes zero, which a Node would take for its Cluster's size: a Cluster
// without a qualified Node has its count withheld.
func (t *Term) publish(c *change, cluster string, qualified uint32, able int, steady bool) {
	old := t.st.counts.get(cluster)
	index, current := uint64(0), uint32(0)
	if old != nil {
		index = old.index
		if t.st.recovery.Hold == nil && !t.before(old.rec.At) {
			current = old.rec.Count
		}
	}
	next := current
	switch {
	case t.st.recovery.Hold != nil:
		// Nodes keep the last count they know while a restore is examined.
	case current == 0:
		if steady && 100*int(qualified) >= caughtUp*able {
			next = qualified
		}
	case qualified <= current:
		delete(t.rising, cluster)
		next = qualified
	default:
		next = t.climb(cluster, current, qualified)
	}
	switch {
	case next == 0 && old != nil:
		delete(t.rising, cluster)
		c.remove(fleet.BucketNodeCounts, cluster, index)
	case next != current:
		c.put(fleet.BucketNodeCounts, cluster, fleet.NodeCount{Cluster: cluster, Count: next, At: t.now}, index)
	}
}

// climb returns the count a rise from current to goal has reached: 10% more
// for every minute since it began, compounded, a new value once a minute.
func (t *Term) climb(cluster string, current, goal uint32) uint32 {
	r, under := t.rising[cluster]
	if !under {
		r = rise{from: current, at: t.now}
		t.rising[cluster] = r
	}
	minutes := t.now.Sub(r.at) / riseEvery
	reached := math.Floor(float64(r.from) * math.Pow(riseBy, float64(minutes)))
	if reached >= float64(goal) {
		delete(t.rising, cluster)
		return goal
	}
	return max(current, uint32(reached)) //nolint:gosec // G115: below goal.
}
