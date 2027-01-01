// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
)

// Bounds of what a replica remembers of its streams (targets).
const (
	// maxEvents bounds the events that wait for a leader; the oldest go
	// first.
	maxEvents = 1024
	// maxEnded bounds the Nodes whose stream ended that a replica
	// remembers until a leader heard of it.
	maxEnded = 20000
	// maxTakeovers streams of one node.id that were alive when a newer one
	// ended them within takeoverWindow mean two Nodes with one identity:
	// the next stream is refused while the one held lives.
	maxTakeovers   = 3
	takeoverWindow = 10 * time.Minute
)

// disconnectAfter is how long a Node told the heartbeat interval stays
// connected without a message.
func disconnectAfter(interval time.Duration) time.Duration {
	return controlstream.MissedHeartbeats * interval
}

// takeovers are the times a newer stream of one node.id ended an older one
// that was alive and not draining, the last maxTakeovers.
type takeovers []time.Time

// copied reports whether the streams of one node.id keep ending each
// other.
func (t takeovers) copied(now time.Time) bool {
	return len(t) >= maxTakeovers && now.Sub(t[len(t)-maxTakeovers]) < takeoverWindow
}

// add records a takeover.
func (t takeovers) add(now time.Time) takeovers {
	t = append(t, now)
	if len(t) > maxTakeovers {
		t = slices.Delete(t, 0, len(t)-maxTakeovers)
	}
	return t
}

// Kinds of events a replica reports.
const (
	// eventNack is a NACK of a configuration message or TrustUpdate.
	eventNack = "nack"
	// eventRehash is a failed re-hash of a Node's configuration.
	eventRehash = "rehash"
	// eventAck is an acknowledgment of a RevocationUpdate whose signature
	// does not verify.
	eventAck = "ack"
)

// event is something a Node did that the leader counts and audits, once:
// Seq numbers a replica's events.
type event struct {
	Seq           uint64 `json:"seq"`
	Kind          string `json:"kind"`
	Cluster       string `json:"cluster"`
	NodeID        string `json:"nodeId"`
	Code          string `json:"code"`
	Deterministic bool   `json:"deterministic,omitempty"`
	Digest        string `json:"digest,omitempty"`
	Detail        string `json:"detail,omitempty"`
	// SignatureFailed is set for a NACK whose Code is that of an artifact whose
	// signature did not pass on the Node, as the Node says (signatureFailed).
	SignatureFailed bool `json:"signatureFailed,omitempty"`
}

// held is what a replica knows of a Node whose stream it holds, or held
// last.
type held struct {
	// st is the Node's status in this replica's clock; Connected is false
	// once the stream ended. A change replaces its maps, slices and NACK
	// and never writes into them, so a copy of st shares them safely.
	st fleet.NodeStatus
	// sess is the Node's stream, nil once it ended; stream is its number,
	// which grows with each stream this replica opens, and opened when it
	// did.
	sess   *session
	stream uint64
	opened time.Time
	// interval is the heartbeat interval the Node was last told.
	interval time.Duration
	// rev counts the changes of st, and sent is the count the leader has.
	rev, sent uint64
	takeovers takeovers
	// proof shows the newest revocations that the Node acknowledged on its
	// stream, nil for none and on a replica, whose word the leader takes, and
	// proven is the sequence up to which the leader was shown one.
	proof  *ackProof
	proven uint64
}

// local is what one replica knows of its own Nodes. It implements the
// follower's half of fleet.Live.
type local struct {
	clk clock.Clock
	// proves is true on a regional relay, which shows the leader what its Nodes
	// acknowledged.
	proves bool

	mu    sync.Mutex
	nodes map[string]*held
	// open is how many streams are open, and last the newest one's number.
	open int
	last uint64
	// dirty names the Nodes whose status the leader lacks, and beats the
	// ones it has but for a newer heartbeat.
	dirty, beats map[string]struct{}
	events       []event
	eventSeq     uint64
	// refused counts the Enroll requests this replica refused itself,
	// counted of which a leader knows.
	refused, counted uint64
	changed          chan struct{}
	// urgent holds a signal while a change waits to be reported at once.
	urgent chan struct{}
}

func newLocal(clk clock.Clock, proves bool) *local {
	return &local{
		clk: clk, proves: proves, nodes: map[string]*held{}, dirty: map[string]struct{}{}, beats: map[string]struct{}{},
		changed: make(chan struct{}), urgent: make(chan struct{}, 1),
	}
}

// signal announces a change, and orders it reported at once when urgent;
// l.mu is held.
func (l *local) signal(urgent bool) {
	close(l.changed)
	l.changed = make(chan struct{})
	if urgent {
		select {
		case l.urgent <- struct{}{}:
		default:
		}
	}
}

// announce has whoever waits for a change look again.
func (l *local) announce() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.signal(false)
}

// enter records a new stream of a Node. The Node's newer stream wins: it
// returns the older one this replica holds, which the caller ends. It
// returns false, and records nothing, when streams of the node.id keep
// ending each other while the older one lives.
func (l *local) enter(s *session, st fleet.NodeStatus) (*session, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clk.Now()
	h := l.nodes[st.NodeID]
	if h == nil {
		h = &held{}
		l.nodes[st.NodeID] = h
	}
	old := h.sess
	if old != nil && !h.st.Draining {
		if h.takeovers.copied(now) {
			return nil, false
		}
		h.takeovers = h.takeovers.add(now)
	}
	st.ConnectedAt = now
	if h.stream != 0 && now.Sub(h.st.LastSeen) < disconnectAfter(h.interval) {
		// A redial within three heartbeats is not a new connection.
		st.ConnectedAt = h.st.ConnectedAt
	}
	if old == nil {
		l.open++
	}
	l.last++
	st.Connected, st.LastSeen = true, now
	h.st, h.sess, h.stream, h.opened, h.interval = st, s, l.last, now, controlstream.HeartbeatInterval
	// What the leader took on an earlier stream is shown once more on this one.
	h.proof, h.proven = nil, 0
	s.stream = l.last
	l.touch(h)
	l.signal(true)
	return old, true
}

// touch counts a change of a status; l.mu is held.
func (l *local) touch(h *held) {
	h.rev++
	l.dirty[h.st.NodeID] = struct{}{}
	delete(l.beats, h.st.NodeID)
}

// update changes the status of a stream's Node with fn, unless a newer
// stream took its place. The leader hears of it at once when urgent, else
// with the next aggregate.
func (l *local) update(s *session, urgent bool, fn func(*fleet.NodeStatus)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.nodes[s.peer.NodeID]
	if h == nil || h.sess != s {
		return
	}
	fn(&h.st)
	l.touch(h)
	l.signal(urgent)
}

// tolerate records the heartbeat interval a Node may keep from now on, by
// which the leader judges its silence too.
func (l *local) tolerate(s *session, interval time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if h := l.nodes[s.peer.NodeID]; h != nil && h.sess == s && h.interval != interval {
		h.interval = interval
		l.touch(h)
	}
}

// beat records a heartbeat that changed nothing but the counters.
func (l *local) beat(s *session, at time.Time, counters map[string]fleet.Counters) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.nodes[s.peer.NodeID]
	if h == nil || h.sess != s {
		return
	}
	h.st.LastSeen, h.st.Counters = at, counters
	if _, ok := l.dirty[h.st.NodeID]; !ok {
		l.beats[h.st.NodeID] = struct{}{}
	}
	l.signal(false)
}

// leave records the end of a stream, last heard from at seen.
func (l *local) leave(s *session, seen time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.nodes[s.peer.NodeID]
	if h == nil || h.sess != s {
		return
	}
	h.sess = nil
	h.st.Connected = false
	if seen.After(h.st.LastSeen) {
		h.st.LastSeen = seen
	}
	l.open--
	l.touch(h)
	l.trim()
	l.signal(true)
}

// trim forgets the ended streams past maxEnded, the ones a leader heard of
// first, then the oldest; l.mu is held.
func (l *local) trim() {
	if len(l.nodes)-l.open <= maxEnded {
		return
	}
	ended := make([]*held, 0, len(l.nodes)-l.open)
	for _, h := range l.nodes {
		if h.sess == nil {
			ended = append(ended, h)
		}
	}
	slices.SortFunc(ended, func(a, b *held) int {
		if ra, rb := a.rev == a.sent, b.rev == b.sent; ra != rb {
			if ra {
				return -1
			}
			return 1
		}
		return a.st.LastSeen.Compare(b.st.LastSeen)
	})
	// A tenth goes at once, so one more ended stream does not sort again.
	for _, h := range ended[:len(ended)-maxEnded*9/10] {
		l.forget(h.st.NodeID)
	}
}

// forget drops a Node; l.mu is held.
func (l *local) forget(id string) {
	delete(l.nodes, id)
	delete(l.dirty, id)
	delete(l.beats, id)
}

// streams returns how many streams are open.
func (l *local) streams() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.open
}

// sessions returns the open streams.
func (l *local) sessions() []*session {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*session, 0, l.open)
	for _, h := range l.nodes {
		if h.sess != nil {
			out = append(out, h.sess)
		}
	}
	return out
}

// clusterCounts returns how many streams are open per Cluster.
func (l *local) clusterCounts() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]int{}
	for _, h := range l.nodes {
		if h.sess != nil {
			out[h.st.Cluster]++
		}
	}
	return out
}

// record queues an event for the leader.
func (l *local) record(e event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.eventSeq++
	e.Seq = l.eventSeq
	l.events = append(l.events, e)
	if len(l.events) > maxEvents {
		l.events = slices.Delete(l.events, 0, len(l.events)-maxEvents)
	}
	l.signal(true)
}

// refuse counts an Enroll request this replica refused without the leader.
func (l *local) refuse() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refused++
}

// node returns a Node's status.
func (l *local) node(id string) (fleet.NodeStatus, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.nodes[id]
	if h == nil {
		return fleet.NodeStatus{}, false
	}
	return h.st, true
}

// list returns the statuses of a Cluster's Nodes, or with an empty name of
// every Node, sorted by node.id.
func (l *local) list(cluster string) []fleet.NodeStatus {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []fleet.NodeStatus
	for _, h := range l.nodes {
		if cluster == "" || h.st.Cluster == cluster {
			out = append(out, h.st)
		}
	}
	slices.SortFunc(out, func(a, b fleet.NodeStatus) int { return strings.Compare(a.NodeID, b.NodeID) })
	return out
}

// changes returns the channel closed at the next change.
func (l *local) changes() <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.changed
}
