// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstore

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

// Item is a part of the committed state with what it holds: exactly one field
// is set. A relay feed carries the state of a relay's Clusters as items.
type Item struct {
	// Scope are the Clusters whose state this is, which every whole state says:
	// empty for none, and nil in every other item. It is no part of what a replica
	// has.
	Scope     []string   `json:"scope,omitzero"`
	Version   *Version   `json:"version,omitempty"`
	AnchorSet *AnchorSet `json:"anchorSet,omitempty"`
	// Members are the replicas, and Pending beside them those about to become one.
	Members []Member        `json:"members,omitempty"`
	Pending []PendingMember `json:"pending,omitempty"`
	// Revoked is the server ID of one that was removed.
	Revoked     ServerID        `json:"revoked,omitempty"`
	NewestAudit time.Time       `json:"newestAudit,omitzero"`
	Record      *Record         `json:"record,omitempty"`
	Revision    *RevisionRecord `json:"revision,omitempty"`
	Assignment  *Assignment     `json:"assignment,omitempty"`
	Promotion   *Promotion      `json:"promotion,omitempty"`
	// Gone names a record, a Revision or an assignment that the state holds no
	// longer.
	Gone *Part `json:"gone,omitempty"`
}

// Validate checks that the item is one part, whole enough to be read.
func (it Item) Validate() error {
	fields := 0
	ok := true
	if it.Scope != nil {
		fields++
	}
	if it.Version != nil {
		fields++
	}
	if a := it.AnchorSet; a != nil {
		fields++
		ok = a.Version != 0 && a.Epoch != 0 && len(a.Signed) > 0
	}
	if len(it.Members) > 0 {
		fields++
	}
	if it.Revoked != "" {
		fields++
		ok = it.Revoked.Validate() == nil
	}
	if !it.NewestAudit.IsZero() {
		fields++
	}
	if r := it.Record; r != nil {
		fields++
		ok = validBucket(r.Bucket) && r.Key != ""
	}
	if r := it.Revision; r != nil {
		fields++
		ok = r.Environment != "" && !r.Digest.IsZero()
	}
	if a := it.Assignment; a != nil {
		fields++
		ok = a.Cluster != "" && a.Fence.Seq != 0 && !a.Digest.IsZero() && len(a.Signed) > 0
	}
	if p := it.Promotion; p != nil {
		fields++
		ok = p.Cluster != "" && p.Fence.Seq != 0 && !p.PromotedDigest.IsZero() && len(p.Signed) > 0
	}
	if p := it.Gone; p != nil {
		fields++
		switch p.Kind {
		case PartRecord, PartRevision, PartAssignment:
		default:
			ok = false
		}
	}
	if fields != 1 || !ok || len(it.Pending) > 0 && len(it.Members) == 0 {
		return fmt.Errorf("%w: a malformed item of the state", ErrInvalid)
	}
	return nil
}

// Item returns what the state holds of a part now, which may be that it is
// gone, and false for a part that the state never had, such as the anchor set
// of a new deployment. The values are shared and never modified.
func (v View) Item(p Part) (Item, bool) {
	var it Item
	switch p.Kind {
	case PartVersion:
		if version, ok := v.Version(); ok {
			it.Version = &version
		}
	case PartAnchorSet:
		it.AnchorSet = v.st.anchor
	case PartMembers:
		if it.Members = v.Members(); len(it.Members) > 0 {
			it.Pending = v.Pending()
		}
	case PartRevoked:
		if id := ServerID(p.Key); v.Revoked(id) {
			it.Revoked = id
		}
	case PartNewestAudit:
		it.NewestAudit = v.NewestAudit()
	case PartRecord:
		it.Record = v.st.buckets[p.Scope][p.Key]
	case PartRevision:
		it.Revision = v.st.envs[p.Scope][p.Digest]
	case PartAssignment:
		if c := v.st.clusters[p.Scope]; c != nil {
			it.Assignment = c.assignments[p.Seq]
		}
	case PartPromotion:
		if c := v.st.clusters[p.Scope]; c != nil {
			it.Promotion = c.promotion
		}
	}
	switch {
	case it.Validate() == nil:
		return it, true
	case p.Kind == PartRecord || p.Kind == PartRevision || p.Kind == PartAssignment:
		return Item{Gone: &p}, true
	default:
		return Item{}, false
	}
}

// Known is what a relay knows of its deployment while it has no state: how far
// that was when the relay heard of it last, and which replicas it had.
type Known struct {
	Position Position        `json:"position"`
	Members  []Member        `json:"members,omitempty"`
	Pending  []PendingMember `json:"pending,omitempty"`
	// Revoked are the server IDs of those that were removed, sorted.
	Revoked []ServerID `json:"revoked,omitempty"`
}

// Mirror is the committed state of a deployment as far as a relay is given it:
// fed from outside instead of from a log, and read through the same View as a
// replica's. Its methods are safe for concurrent use.
type Mirror struct {
	mu sync.RWMutex
	st *state
	at Position
	// loaded is true once there was a whole state.
	loaded bool
	// changed is closed and replaced after every Load and Apply.
	changed chan struct{}
}

// NewMirror returns a mirror without a state, which covers no Cluster. What an
// earlier one knew last holds until the first Load: it names the replicas, and no
// older state than that takes its place. The zero Known is for a relay that
// never had a state.
func NewMirror(known Known) *Mirror {
	st := newState()
	st.scope = []string{}
	st.takeMembers(known.Members, known.Pending)
	for _, id := range known.Revoked {
		st.revoked[id] = known.Position.Index
	}
	return &Mirror{st: st, at: known.Position, changed: make(chan struct{})}
}

// Known returns what the mirror knows now, for the next one.
func (m *Mirror) Known() Known {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v := View{st: m.st}
	return Known{Position: m.at, Members: v.Members(), Pending: v.Pending(), Revoked: v.RevokedIDs()}
}

// View runs fn on a consistent view of the state; fn must not keep the view or
// block for long.
func (m *Mirror) View(fn func(View)) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	fn(View{st: m.st})
}

// Changed returns a channel closed once the state changes.
func (m *Mirror) Changed() <-chan struct{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.changed
}

// Position returns up to where the state is complete. Before the first Load it
// is the one that is known, zero for none.
func (m *Mirror) Position() Position {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.at
}

// Load replaces the whole state by items, complete up to p, one of which says
// the Clusters that it is of. A state before the one that there is it takes only
// when the deployment lost the history of that one, which lost says, and never one
// of an earlier storeEpoch: a restore opens a later one. It changes nothing when it
// fails. It returns the content that the state names no longer.
func (m *Mirror) Load(p Position, items []Item, lost bool) ([]Digest, error) {
	st := newState()
	for _, it := range items {
		if err := it.Validate(); err != nil {
			return nil, err
		}
		st.take(it)
	}
	if st.scope == nil {
		return nil, fmt.Errorf("%w: a whole state that does not say of which Clusters", ErrInvalid)
	}
	if st.epoch != p.Epoch {
		return nil, fmt.Errorf("%w: the state is of storeEpoch %d and not of %d", ErrInvalid, st.epoch, p.Epoch)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.Before(m.at) && (!lost || p.Epoch != m.at.Epoch) {
		return nil, fmt.Errorf("%w: a state at index %d of storeEpoch %d in the place of one at index %d of %d", ErrInvalid, p.Index, p.Epoch, m.at.Index, m.at.Epoch)
	}
	old := m.st.refs
	st.generation = m.st.generation + 1
	m.loaded = true
	m.become(st, p)
	return m.unnamed(func(yield func(Digest) bool) {
		for d := range old {
			if !yield(d) {
				return
			}
		}
	}), nil
}

// Apply changes the parts that items name, in order, after which the state is
// complete up to p. It changes nothing when it fails. It returns the content
// that the state names no longer.
func (m *Mirror) Apply(p Position, items []Item) ([]Digest, error) {
	for _, it := range items {
		if err := it.Validate(); err != nil {
			return nil, err
		}
		if a := it.AnchorSet; a != nil && a.Epoch != p.Epoch {
			return nil, fmt.Errorf("%w: an anchor set of storeEpoch %d in changes of %d", ErrInvalid, a.Epoch, p.Epoch)
		}
		if it.Scope != nil {
			return nil, fmt.Errorf("%w: changes that name the Clusters of the state", ErrInvalid)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.loaded {
		return nil, fmt.Errorf("%w: changes of a state that is not there", ErrInvalid)
	}
	if p.Epoch != m.at.Epoch || p.Index < m.at.Index {
		return nil, fmt.Errorf("%w: changes up to index %d of storeEpoch %d for a state at index %d of %d", ErrInvalid, p.Index, p.Epoch, m.at.Index, m.at.Epoch)
	}
	var dropped []Digest
	for _, it := range items {
		dropped = append(dropped, m.st.take(it)...)
	}
	m.become(m.st, p)
	return m.unnamed(slices.Values(dropped)), nil
}

// become makes st the state at p; m.mu is held for writing.
func (m *Mirror) become(st *state, p Position) {
	st.index = p.Index
	m.st, m.at = st, p
	close(m.changed)
	m.changed = make(chan struct{})
}

// unnamed returns those of ds that the state does not name, sorted, each once;
// m.mu is held.
func (m *Mirror) unnamed(ds func(yield func(Digest) bool)) []Digest {
	var out []Digest
	for d := range ds {
		if m.st.refs[d] == 0 {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b Digest) int { return slices.Compare(a[:], b[:]) })
	return slices.Compact(out)
}

// take puts a valid item into the state, and returns the references that the
// part had before.
func (s *state) take(it Item) []Digest {
	switch {
	case it.Scope != nil:
		s.scope = it.Scope
	case it.Version != nil:
		s.version, s.versionSet = *it.Version, true
	case it.AnchorSet != nil:
		s.anchor, s.epoch = it.AnchorSet, it.AnchorSet.Epoch
	case len(it.Members) > 0:
		s.takeMembers(it.Members, it.Pending)
	case it.Revoked != "":
		s.revoked[it.Revoked] = s.index
	case !it.NewestAudit.IsZero():
		s.newestAudit = it.NewestAudit
	case it.Record != nil:
		return s.takeRecord(it.Record.Bucket, it.Record.Key, it.Record)
	case it.Revision != nil:
		return s.takeRevision(it.Revision.Environment, it.Revision.Digest, it.Revision)
	case it.Assignment != nil:
		c := s.clusterAt(it.Assignment.Cluster)
		c.assignments[it.Assignment.Fence.Seq] = it.Assignment
		c.assignSeq = max(c.assignSeq, it.Assignment.Fence.Seq)
	case it.Promotion != nil:
		c := s.clusterAt(it.Promotion.Cluster)
		c.promotion, c.promoSeq = it.Promotion, it.Promotion.Fence.Seq
	case it.Gone != nil:
		switch p := it.Gone; p.Kind {
		case PartRecord:
			return s.takeRecord(p.Scope, p.Key, nil)
		case PartRevision:
			return s.takeRevision(p.Scope, p.Digest, nil)
		case PartAssignment:
			if c := s.clusters[p.Scope]; c != nil {
				delete(c.assignments, p.Seq)
			}
		default:
			// Validate lets no other kind be gone.
		}
	}
	return nil
}

// takeMembers puts the replicas, and those about to become one, in the place of
// the ones that there are.
func (s *state) takeMembers(members []Member, pending []PendingMember) {
	s.members, s.pending = members, make(map[ServerID]PendingMember, len(pending))
	for _, p := range pending {
		s.pending[p.ServerID] = p
	}
}

// clusterAt returns the streams of a Cluster, empty ones where it has none yet.
func (s *state) clusterAt(name string) *cluster {
	c := s.clusters[name]
	if c == nil {
		c = &cluster{assignments: map[uint64]*Assignment{}}
		s.clusters[name] = c
	}
	return c
}

// takeRecord puts a record in the place of the one at its key, or removes that
// one when rec is nil, and returns the references of the old one.
func (s *state) takeRecord(bucket, key string, rec *Record) []Digest {
	b := s.buckets[bucket]
	var old, refs []Digest
	if cur := b[key]; cur != nil {
		old = cur.Refs
	}
	switch {
	case rec != nil:
		if b == nil {
			b = map[string]*Record{}
			s.buckets[bucket] = b
		}
		b[key], refs = rec, rec.Refs
	case b != nil:
		delete(b, key)
		if len(b) == 0 {
			delete(s.buckets, bucket)
		}
	}
	s.reference(refs, old)
	return old
}

// takeRevision does the same with a Revision.
func (s *state) takeRevision(env string, d Digest, rec *RevisionRecord) []Digest {
	e := s.envs[env]
	var old, refs []Digest
	if cur := e[d]; cur != nil {
		old = cur.objects()
	}
	switch {
	case rec != nil:
		if e == nil {
			e = map[Digest]*RevisionRecord{}
			s.envs[env] = e
		}
		e[d], refs = rec, rec.objects()
	case e != nil:
		delete(e, d)
		if len(e) == 0 {
			delete(s.envs, env)
		}
	}
	s.reference(refs, old)
	return old
}

// reference counts the references that come and go.
func (s *state) reference(added, dropped []Digest) {
	for _, d := range added {
		s.refs[d]++
	}
	for _, d := range dropped {
		if s.refs[d]--; s.refs[d] <= 0 {
			delete(s.refs, d)
		}
	}
}
