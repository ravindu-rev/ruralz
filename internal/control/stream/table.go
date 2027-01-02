// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// known is what the leader knows of a Node, from the newest stream any
// replica reported.
type known struct {
	// st is the Node's status in the leader's clock. As in held, its maps,
	// slices and NACK are replaced and never written, so copies share them.
	st fleet.NodeStatus
	// instance, stream and rev name the stream and the change of its status
	// last applied; st.Replica holds the stream, which opened at opened.
	instance    string
	stream, rev uint64
	opened      time.Time
	interval    time.Duration
	// open is true until the stream's replica reports its end or is gone.
	open      bool
	takeovers takeovers
	// rehashes counts the failed re-hashes the Node reported on earlier
	// streams since it connected.
	rehashes int
	// said is the revocation sequence that the status last reported says the Node
	// acknowledged, and proven the highest one that a replica vouched for, or that
	// the Node's own signature showed through a regional relay. st has the lower of
	// the two.
	said, proven uint64
}

// alive reports whether the Node still uses its stream, as far as the
// leader knows.
func (k *known) alive() bool { return k.open && k.st.Connected && !k.st.Draining }

// yields reports whether a stream another replica reports, which opened at
// opened, took the place of the Node's: the stream opened last does. An age
// grows on the report's way, so two streams opened within that time may
// seem swapped: a live stream also takes the place of an ended one whose
// Node was heard from before it.
func (k *known) yields(opened time.Time, st *fleet.NodeStatus) bool {
	return opened.After(k.opened) || !k.open && st.Connected && st.LastSeen.After(k.st.LastSeen)
}

// source is a replica that reports to the leader.
type source struct {
	instance string
	heard    time.Time
	// streams is how many the replica said it holds, fresh how often it
	// became fresh again, refused how many Enroll requests it refused and
	// events the last event counted.
	streams                int
	fresh, refused, events uint64
	// ends are the replica's streams to end, told with its next report.
	ends []uint64
	lost bool
	// clusters are those that a regional relay may serve, nil for a replica,
	// which serves every one.
	clusters []string
}

// table is the leader's half of fleet.Live: the statuses of every Node any
// replica reported during a term, which replicas hold streams, and which
// of two streams of one Node wins.
type table struct {
	clk clock.Clock

	mu      sync.Mutex
	nodes   map[string]*known
	sources map[controlstore.ServerID]*source
	// sorted caches the node.ids of a Cluster, or of every one under the
	// empty name, in order.
	sorted map[string][]string
	// steady is when the streams of a replica last moved, or when the term
	// began, and moves when those of a regional relay did, by the Clusters that
	// it may serve: no other Cluster's Nodes dial it.
	steady  time.Time
	moves   map[string]time.Time
	changed chan struct{}
}

func newTable(clk clock.Clock) *table {
	return &table{
		clk: clk, nodes: map[string]*known{}, sources: map[controlstore.ServerID]*source{},
		sorted: map[string][]string{}, steady: clk.Now(), moves: map[string]time.Time{}, changed: make(chan struct{}),
	}
}

// signal announces a change; t.mu is held.
func (t *table) signal() {
	close(t.changed)
	t.changed = make(chan struct{})
}

// announce has whoever waits for a change look again, as when the term
// ended.
func (t *table) announce() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.signal()
}

// merged is what a report says beside the Nodes' statuses, each once.
type merged struct {
	events []event
	// refused counts the Enroll requests refused since the last report.
	refused uint64
}

// told is what the leader takes of a report.
type told struct {
	report
	nodes []nodeReport
	beats []beatReport
	// clusters are those that the regional relay may serve which sent it, nil for
	// a replica's.
	clusters []string
}

// merge applies a replica's report and returns its answer.
func (t *table) merge(from controlstore.ServerID, r told) (reportAnswer, merged) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clk.Now()
	src, seen := t.sources[from], merged{}
	switch {
	case src == nil:
		src = &source{instance: r.Instance, fresh: r.Fresh, refused: r.Counted, clusters: r.clusters}
		t.sources[from] = src
		t.moved(now, src, r.Streams)
	case src.instance != r.Instance:
		// The replica started again: the streams of its earlier start are gone.
		t.moved(now, src, max(src.streams, r.Streams))
		*src = source{instance: r.Instance, fresh: r.Fresh, refused: r.Counted}
		for _, k := range t.nodes {
			if k.st.Replica == from && k.instance != r.Instance {
				k.open, k.st.Connected = false, false
			}
		}
	case src.lost || src.fresh != r.Fresh:
		t.moved(now, src, max(src.streams, r.Streams))
	}
	if !slices.Equal(src.clusters, r.clusters) {
		t.leave(from, r.clusters, now)
	}
	src.heard, src.lost, src.streams, src.fresh, src.clusters = now, false, r.Streams, r.Fresh, r.clusters
	if r.Refused > src.refused {
		seen.refused, src.refused = r.Refused-src.refused, r.Refused
	}
	for _, e := range r.Events {
		if e.Seq > src.events {
			src.events = e.Seq
			seen.events = append(seen.events, e)
		}
	}
	a := reportAnswer{Ends: src.ends}
	src.ends = nil
	for _, n := range r.nodes {
		if r.clusters == nil {
			n.acked = n.Status.RevocationSeq
		}
		t.node(from, r.Instance, n, now, &a)
	}
	for _, b := range r.beats {
		t.beat(from, r.Instance, b, now, &a)
	}
	t.signal()
	return a, seen
}

// moved notes that a replica or a regional relay that holds streams appeared,
// vanished or serves again; t.mu is held.
func (t *table) moved(now time.Time, src *source, streams int) {
	switch {
	case streams <= 0:
	case src.clusters == nil:
		t.steady = now
	default:
		for _, c := range src.clusters {
			t.moves[c] = now
		}
	}
}

// leave notes that the regional relay from may serve clusters and no other: it ends
// the streams of the other Nodes that it had, which are on their way to another
// address, and nothing that it says of them counts any more, not the end either; t.mu
// is held.
func (t *table) leave(from controlstore.ServerID, clusters []string, now time.Time) {
	for _, k := range t.nodes {
		if k.open && k.st.Replica == from && !slices.Contains(clusters, k.st.Cluster) {
			k.open, k.st.Connected = false, false
			t.moves[k.st.Cluster] = now
		}
	}
}

// node applies the status of one Node's stream; t.mu is held. The stream
// opened last is the Node's: an older one is told to end, and so is a
// newer one while streams of the node.id keep ending each other.
func (t *table) node(from controlstore.ServerID, instance string, n nodeReport, now time.Time, a *reportAnswer) {
	id, opened := n.Status.NodeID, ago(now, n.Opened)
	k := t.nodes[id]
	if k == nil {
		k = &known{}
		t.nodes[id] = k
	}
	// What the Node acknowledged counts whichever report shows it, also one that
	// says nothing else anew.
	k.proven = max(k.proven, n.acked)
	k.st.RevocationSeq = min(k.said, k.proven)
	st := n.Status
	st.Replica, st.LastSeen, st.ConnectedAt = from, ago(now, n.Seen), ago(now, n.Connected)
	st.RevocationSeq = min(n.Status.RevocationSeq, k.proven)
	switch sameReplica := k.st.Replica == from && k.instance == instance; {
	case k.stream == 0:
	case sameReplica && (n.Stream < k.stream || n.Stream == k.stream && n.Rev <= k.rev):
		// The replica numbers its streams: this report was late on its way.
		return
	case sameReplica && n.Stream == k.stream:
		st.ConnectedAt = k.st.ConnectedAt
		if opened.After(k.opened) {
			opened = k.opened
		}
	default:
		if !sameReplica && !k.yields(opened, &st) {
			if st.Connected {
				a.Ends = append(a.Ends, n.Stream)
			}
			return
		}
		// The replica itself ended the older of two streams it holds.
		if alive := k.alive() && !sameReplica && !t.gone(k.st.Replica); alive && k.takeovers.copied(now) {
			if st.Connected {
				a.Refused = append(a.Refused, n.Stream)
			}
			return
		} else if alive {
			k.takeovers = k.takeovers.add(now)
		}
		if src := t.sources[k.st.Replica]; k.open && !sameReplica && src != nil && src.instance == k.instance {
			src.ends = append(src.ends, k.stream)
		}
		k.rehashes = 0
		if opened.Sub(k.st.LastSeen) < disconnectAfter(k.interval) {
			// The Node only changed streams: it stays connected since, and its
			// replica is told when it says a later time. An earlier one is of a
			// replica that knows the first stream, whose report took a while.
			if st.Connected && k.st.ConnectedAt.Before(st.ConnectedAt) {
				if a.Connected == nil {
					a.Connected = map[string]int64{}
				}
				a.Connected[id] = milli(now.Sub(k.st.ConnectedAt))
			}
			k.rehashes, st.ConnectedAt = k.st.RehashFailures, k.st.ConnectedAt
		}
	}
	if st.RehashFailedAt.IsZero() && k.rehashes > 0 {
		st.RehashFailedAt = k.st.RehashFailedAt
	}
	st.RehashFailures += k.rehashes
	if k.st.RedeliveredAt.After(st.RedeliveredAt) {
		st.RedeliveredAt = k.st.RedeliveredAt
	}
	if st.Cluster != k.st.Cluster {
		clear(t.sorted)
	}
	k.st, k.instance, k.stream, k.rev, k.said = st, instance, n.Stream, n.Rev, n.Status.RevocationSeq
	k.opened, k.interval, k.open = opened, time.Duration(n.Interval)*time.Millisecond, st.Connected
}

// beat applies a heartbeat that changed nothing but the counters; t.mu is
// held. A stream that is not the Node's any more is told to end.
func (t *table) beat(from controlstore.ServerID, instance string, b beatReport, now time.Time, a *reportAnswer) {
	k := t.nodes[b.NodeID]
	if k == nil {
		return
	}
	switch {
	case k.st.Replica != from || k.instance != instance:
		a.Ends = append(a.Ends, b.Stream)
		return
	case k.stream != b.Stream:
		return
	}
	if at := ago(now, b.Seen); at.After(k.st.LastSeen) {
		k.st.LastSeen = at
	}
	k.st.Counters, k.interval = b.Counters, time.Duration(b.Interval)*time.Millisecond
	if now.Sub(k.st.LastSeen) < disconnectAfter(k.interval) {
		k.open, k.st.Connected = true, true
	}
}

// gone reports whether the leader no longer hears from a replica; t.mu is
// held.
func (t *table) gone(id controlstore.ServerID) bool {
	src := t.sources[id]
	return src == nil || src.lost
}

// tick notes the replicas and the Nodes that fell silent.
func (t *table) tick(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	changed := false
	for _, src := range t.sources {
		if !src.lost && now.Sub(src.heard) >= lostAfter {
			src.lost, changed = true, true
			t.moved(now, src, src.streams)
		}
	}
	for _, k := range t.nodes {
		if k.st.Connected && now.Sub(k.st.LastSeen) >= disconnectAfter(k.interval) {
			k.st.Connected, changed = false, true
		}
	}
	if changed {
		t.signal()
	}
}

// keep forgets the disconnected Nodes enrolled does not name, the replicas that
// are gone, and when streams of a Cluster moved before those of every one did.
func (t *table) keep(enrolled map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, k := range t.nodes {
		if !enrolled[id] && !k.st.Connected {
			delete(t.nodes, id)
			clear(t.sorted)
		}
	}
	for id, src := range t.sources {
		if src.lost {
			delete(t.sources, id)
		}
	}
	maps.DeleteFunc(t.moves, func(_ string, at time.Time) bool { return at.Before(t.steady) })
}

// status returns a Node's status.
func (t *table) status(id string) (fleet.NodeStatus, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	k := t.nodes[id]
	if k == nil {
		return fleet.NodeStatus{}, false
	}
	return k.st, true
}

// list returns the statuses of a Cluster's Nodes, or with an empty name of
// every Node, sorted by node.id.
func (t *table) list(cluster string) []fleet.NodeStatus {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids, ok := t.sorted[cluster]
	if !ok {
		for id, k := range t.nodes {
			if cluster == "" || k.st.Cluster == cluster {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		if len(ids) > 0 {
			t.sorted[cluster] = ids
		}
	}
	out := make([]fleet.NodeStatus, len(ids))
	for i, id := range ids {
		out[i] = t.nodes[id].st
	}
	return out
}

// steadySince returns when a replica that holds streams, or a regional relay that
// may serve the Cluster and holds some, last was lost, came back or became fresh
// again, or the term began.
func (t *table) steadySince(cluster string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if at := t.moves[cluster]; at.After(t.steady) {
		return at
	}
	return t.steady
}

// changes returns the channel closed at the next change.
func (t *table) changes() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.changed
}
