// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"sort"
)

// ChangesKept is how many changes of a part of the state a replica remembers
// (target) (docs/architecture/04-control-plane-and-gitops.md "Relay feed"). A
// relay that lacks more than these gets the whole state.
const ChangesKept = 10_000

// PartKind is a kind of Part.
type PartKind string

// Part kinds.
const (
	// PartVersion is the Control Store version.
	PartVersion PartKind = "version"
	// PartAnchorSet is the accepted anchor set.
	PartAnchorSet PartKind = "anchorSet"
	// PartMembers is the list of the replicas, and of those about to become one.
	PartMembers PartKind = "members"
	// PartRevoked is the server ID of a replica or a relay that was removed.
	PartRevoked PartKind = "revoked"
	// PartNewestAudit is when the newest audit entry committed.
	PartNewestAudit PartKind = "newestAudit"
	// PartRecord is a generic record.
	PartRecord PartKind = "record"
	// PartRevision is a recorded Revision.
	PartRevision PartKind = "revision"
	// PartAssignment is an accepted assignment.
	PartAssignment PartKind = "assignment"
	// PartPromotion is a Cluster's last accepted promotion.
	PartPromotion PartKind = "promotion"
)

// Part names a part of the committed state that changes as a whole. What
// relays never see, such as an audit entry or a status report, is none.
type Part struct {
	Kind PartKind `json:"kind"`
	// Scope is the bucket of a record, the Environment of a Revision, or the
	// Cluster of an assignment or a promotion.
	Scope string `json:"scope,omitempty"`
	// Key is the key of a record, or a revoked server ID.
	Key string `json:"key,omitempty"`
	// Digest is the digest of a Revision.
	Digest Digest `json:"digest,omitzero"`
	// Seq is the sequence of an assignment.
	Seq uint64 `json:"seq,omitempty"`
}

// Position is how far a replica applied the log of a deployment: the index
// and storeEpoch of its state, and the digest of the entry at that index, which
// is zero while the replica has the state from a snapshot and not from that
// entry. Two replicas at one index have the same state only when the entries
// there are the same too: a database that went back writes others at the indexes
// that it lost.
type Position struct {
	Epoch uint64 `json:"epoch"`
	Index uint64 `json:"index"`
	Entry Digest `json:"entry,omitzero"`
	// snapshot tells the snapshots of one replica apart, where Entry is zero:
	// only the replica that gave the position knows which state it is of.
	snapshot uint64
}

// Before reports whether p is of an older state than q, in the order of the
// storeEpochs and then of the log.
func (p Position) Before(q Position) bool {
	return p.Epoch < q.Epoch || p.Epoch == q.Epoch && p.Index < q.Index
}

// Change is a part that is another one than it was, or gone.
type Change struct {
	Part Part
	// Before is the Cluster of the record that was there before, of a bucket
	// whose keys do not name it (MachineOption ClusterOf), and "" where there
	// was none.
	Before string
}

// change is a Change with the index of the entry that made it.
type change struct {
	Change
	index uint64
}

// entryDigest is the digest of the entry at an index.
type entryDigest struct {
	index  uint64
	digest Digest
}

// changeLog is what a Machine remembers of the entries that it applied last:
// every change above floor, and the digests of the newest entries.
type changeLog struct {
	floor   uint64
	changes ring[change]
	entries ring[entryDigest]
	// snapshots counts the states that came from elsewhere than an entry.
	snapshots uint64
}

// newChangeLog returns a log of up to size changes of an empty state. It holds
// one more entry than that, as whoever lacks size changes is at the entry before
// them.
func newChangeLog(size int) *changeLog {
	return &changeLog{changes: ring[change]{size: size}, entries: ring[entryDigest]{size: size + 1}}
}

// add remembers the entry at index, and what it changed.
func (l *changeLog) add(index uint64, entry Digest, changes []Change) {
	l.entries.add(entryDigest{index: index, digest: entry})
	for _, c := range changes {
		if old, dropped := l.changes.add(change{Change: c, index: index}); dropped {
			l.floor = old.index
		}
	}
}

// forget drops everything up to index, which changed the state in a way that
// the log does not say.
func (l *changeLog) forget(index uint64) {
	l.floor = index
	l.snapshots++
	l.changes.clear()
	l.entries.clear()
}

// after returns the changes since p of a state that is at index in the
// storeEpoch epoch, each part once, in the order in which they first changed.
// It returns false when the log does not say which, or when p is of another
// history.
func (l *changeLog) after(p Position, epoch uint64) ([]Change, bool) {
	if p.Epoch != epoch || p.Index < l.floor || !l.knows(p) {
		return nil, false
	}
	first := sort.Search(l.changes.len(), func(i int) bool { return l.changes.at(i).index > p.Index })
	var out []Change
	seen := map[Part]bool{}
	for i := first; i < l.changes.len(); i++ {
		if c := l.changes.at(i); !seen[c.Part] {
			seen[c.Part] = true
			out = append(out, c.Change)
		}
	}
	return out, true
}

// knows reports whether p, which is not below floor, is a state that this log
// goes through: the one of the newest snapshot, or the one that an entry made.
func (l *changeLog) knows(p Position) bool {
	if p.Entry.IsZero() {
		return p.snapshot == l.snapshots && p.snapshot != 0 && p.Index == l.floor
	}
	i, found := l.find(p.Index)
	return found && l.entries.at(i).digest == p.Entry
}

// differs reports whether the log has another entry at the index of p than p
// names.
func (l *changeLog) differs(p Position) bool {
	i, found := l.find(p.Index)
	return found && !p.Entry.IsZero() && l.entries.at(i).digest != p.Entry
}

// find returns which of the entries is the one at index, and whether the log
// still has it.
func (l *changeLog) find(index uint64) (int, bool) {
	return sort.Find(l.entries.len(), func(i int) int { return cmp.Compare(index, l.entries.at(i).index) })
}

// digestAt returns the digest of the newest entry, zero when it is not at
// index.
func (l *changeLog) digestAt(index uint64) Digest {
	n := l.entries.len()
	if n == 0 || l.entries.at(n-1).index != index {
		return Digest{}
	}
	return l.entries.at(n - 1).digest
}

// ring holds the last size values that were added to it.
type ring[T any] struct {
	size int
	vals []T
	// oldest is where the oldest value is once vals is full.
	oldest int
}

// add adds v, and returns the value that it drops for that, if any.
func (r *ring[T]) add(v T) (dropped T, ok bool) {
	if len(r.vals) < r.size {
		r.vals = append(r.vals, v)
		return dropped, false
	}
	dropped, r.vals[r.oldest] = r.vals[r.oldest], v
	r.oldest = (r.oldest + 1) % r.size
	return dropped, true
}

// len returns how many values the ring holds.
func (r *ring[T]) len() int { return len(r.vals) }

// at returns the i-th oldest value.
func (r *ring[T]) at(i int) T { return r.vals[(r.oldest+i)%len(r.vals)] }

// clear drops every value.
func (r *ring[T]) clear() { r.vals, r.oldest = nil, 0 }

// membersDigest returns the digest that stands for a configuration entry, which
// carries members and no data.
func membersDigest(members []Member) Digest {
	h := sha256.New()
	_, _ = fmt.Fprintln(h, "members")
	for _, m := range members {
		_, _ = fmt.Fprintf(h, "%q %q %t\n", m.ServerID, m.Address, m.Voter)
	}
	return Digest(h.Sum(nil))
}

// Position returns how far this replica applied the log.
func (v View) Position() Position {
	p := Position{Epoch: v.st.epoch, Index: v.st.index}
	if v.log != nil {
		if p.Entry = v.log.digestAt(v.st.index); p.Entry.IsZero() {
			p.snapshot = v.log.snapshots
		}
	}
	return p
}

// ChangesAfter returns what changed since p, each part once, or false when this
// replica cannot tell: p is of another storeEpoch or of another history, or
// what the replica remembers does not reach back that far, as after a snapshot.
// A new storeEpoch changes more than a part, so nobody is told its changes. A
// position without the digest of an entry says something only to the replica
// that gave it, while it runs.
func (v View) ChangesAfter(p Position) ([]Change, bool) {
	if v.log == nil {
		return nil, false
	}
	return v.log.after(p, v.st.epoch)
}

// OtherHistory reports whether the deployment lost the history of p and went on
// without it: this replica applied another entry at the index of p, in the same
// storeEpoch. It cannot tell of an entry that it does not remember.
func (v View) OtherHistory(p Position) bool {
	return v.log != nil && p.Epoch == v.st.epoch && v.log.differs(p)
}
