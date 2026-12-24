// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rollout

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// committed is the engine's decoded copy of the committed state it works
// from. A pass loads it once, which decodes only the records that changed
// since the last, and reads again the records its own proposals wrote.
type committed struct {
	// index is the Raft index the copy holds, zero before the first load
	// and once a proposal was rejected, which makes the next load read
	// everything again.
	index    uint64
	epoch    uint64
	version  controlstore.Version
	anchor   uint64
	recovery backup.Recovery
	refusal  refusal

	environments *mirror[fleet.Environment]
	clusters     *mirror[fleet.Cluster]
	builds       *mirror[fleet.Build]
	promotions   *mirror[fleet.Promotion]
	rollouts     *mirror[fleet.Rollout]
	acks         *mirror[Acks]
	deliveries   *mirror[fleet.Delivery]
	quarantines  *mirror[fleet.Quarantine]
	redeliveries *mirror[fleet.Redelivery]
	counts       *mirror[fleet.NodeCount]
	qualified    *mirror[qualification]
	tampered     *mirror[tampering]
	nodes        *mirror[fleet.Node]
	signatures   *mirror[signature]
	tombstones   *mirror[fleet.Tombstone]

	streams map[string]*stream
}

// newCommitted returns an empty copy.
func newCommitted() *committed {
	return &committed{
		environments: newMirror[fleet.Environment](fleet.BucketEnvironments, nil),
		clusters:     newMirror(fleet.BucketClusters, func(_ string, c *fleet.Cluster) string { return c.Spec.Environment }),
		builds:       newMirror[fleet.Build](fleet.BucketBuilds, nil),
		promotions:   newMirror(fleet.BucketPromotions, func(_ string, p *fleet.Promotion) string { return p.Environment }),
		rollouts:     newMirror[fleet.Rollout](fleet.BucketRollouts, nil),
		acks:         newMirror[Acks](fleet.BucketRolloutAcks, nil),
		deliveries:   newMirror[fleet.Delivery](fleet.BucketDeliveries, nil),
		quarantines:  newMirror[fleet.Quarantine](fleet.BucketQuarantine, nil),
		redeliveries: newMirror[fleet.Redelivery](fleet.BucketRedeliveries, nil),
		counts:       newMirror[fleet.NodeCount](fleet.BucketNodeCounts, nil),
		qualified:    newMirror[qualification](fleet.BucketQualifications, nil),
		tampered:     newMirror[tampering](fleet.BucketTampering, nil),
		nodes:        newMirror(fleet.BucketNodes, func(_ string, n *fleet.Node) string { return n.Cluster }),
		signatures:   newMirror[signature](fleet.BucketRevisionSignatures, nil),
		tombstones:   newMirror[fleet.Tombstone](fleet.BucketTombstones, nil),
		streams:      map[string]*stream{},
	}
}

// bucket is what committed needs of each mirror, whatever it holds.
type bucket interface {
	name() string
	load(controlstore.View) error
	reread(controlstore.View, string) error
}

// buckets returns the mirrors.
func (s *committed) buckets() []bucket {
	return []bucket{
		s.environments, s.clusters, s.builds, s.promotions, s.rollouts, s.acks, s.deliveries, s.quarantines,
		s.redeliveries, s.counts, s.qualified, s.tampered, s.nodes, s.signatures, s.tombstones,
	}
}

// load brings the copy to the view's index.
func (s *committed) load(v controlstore.View) error {
	if s.index != 0 && s.index == v.Index() {
		return nil
	}
	s.index = 0
	for _, b := range s.buckets() {
		if err := b.load(v); err != nil {
			return err
		}
	}
	if err := s.facts(v); err != nil {
		return err
	}
	known := v.Clusters()
	maps.DeleteFunc(s.streams, func(c string, _ *stream) bool { return !slices.Contains(known, c) })
	for _, c := range known {
		s.streams[c] = readStream(v, c, s.streams[c])
	}
	s.index = v.Index()
	return nil
}

// facts reads what the Control Store holds outside its buckets.
func (s *committed) facts(v controlstore.View) error {
	s.epoch = v.Epoch()
	s.version, _ = v.Version()
	s.anchor = 0
	if a, ok := v.AnchorSet(); ok {
		s.anchor = a.Version
	}
	var err error
	if s.recovery, err = backup.RecoveryOf(v); err != nil {
		return err
	}
	return s.refusal.of(s.recovery.Restore)
}

// refusal is what a restore refuses
// (docs/architecture/04-control-plane-and-gitops.md "Backup, restore and
// postgres"): every Node certificate issued before it, or, when it was
// given a Node revocation list, those of the Nodes that one names. Their
// Nodes enroll again under another node.id.
type refusal struct {
	at time.Time
	// listed are the node.ids of the list, nil without one.
	listed map[string]bool
}

// of brings the refusal to that of a restore, nil for none.
func (r *refusal) of(restore *backup.RestoreRecord) error {
	if restore == nil {
		*r = refusal{}
		return nil
	}
	if r.at.Equal(restore.At) {
		return nil
	}
	next := refusal{at: restore.At}
	if env := restore.RevocationList; env != nil {
		var l signed.RevocationList
		if err := json.Unmarshal(env.Payload, &l); err != nil {
			return fmt.Errorf("the restore's Node revocation list: %w", err)
		}
		next.listed = make(map[string]bool, len(l.NodeIDs))
		for _, id := range l.NodeIDs {
			next.listed[id] = true
		}
	}
	*r = next
	return nil
}

// refused reports a Node whose identity never connects again: it was
// revoked, or a restore refuses it.
func (s *committed) refused(n *fleet.Node) bool {
	switch r := &s.refusal; {
	case !n.RevokedAt.IsZero():
		return true
	case r.at.IsZero():
		return false
	case r.listed != nil:
		return r.listed[n.ID]
	default:
		return n.EnrolledAt.Before(r.at)
	}
}

// reread reads the records ops wrote again, after an entry of them
// committed. It moves the copy to the view's index only when that entry
// was the next one: another part's entry in between is read by the next
// load.
func (s *committed) reread(v controlstore.View, ops []controlstore.Op) error {
	at := s.index
	s.index = 0
	byName := map[string]bucket{}
	for _, b := range s.buckets() {
		byName[b.name()] = b
	}
	for _, op := range ops {
		var err error
		switch o := op.(type) {
		case controlstore.Put:
			if b := byName[o.Bucket]; b != nil {
				err = b.reread(v, o.Key)
			}
		case controlstore.Delete:
			if b := byName[o.Bucket]; b != nil {
				err = b.reread(v, o.Key)
			}
		case controlstore.Assign:
			s.streams[o.Assignment.Cluster] = readStream(v, o.Assignment.Cluster, s.streams[o.Assignment.Cluster])
		case controlstore.Promote:
			s.streams[o.Promotion.Cluster] = readStream(v, o.Promotion.Cluster, s.streams[o.Promotion.Cluster])
		case controlstore.DropAssignments:
			s.streams[o.Cluster] = readStream(v, o.Cluster, s.streams[o.Cluster])
		default:
		}
		if err != nil {
			return err
		}
	}
	if at != 0 && v.Index() == at+1 {
		s.index = v.Index()
	}
	return nil
}

// mirror is one bucket decoded. Its records are never modified: a change
// replaces them.
type mirror[T any] struct {
	bucket string
	// parent is what a record belongs to, by default the first part of its
	// key.
	parent func(key string, rec *T) string
	recs   map[string]*held[T]
	// groups are the keys of each parent's records, sorted.
	groups map[string][]string
	round  uint64
	stale  bool
}

// held is one decoded record: its key, the modify index it was read at
// and the load that last saw it.
type held[T any] struct {
	key   string
	index uint64
	rec   T
	round uint64
}

// newMirror returns an empty mirror; a nil parent takes the first part of
// a record's key, none for a key of one part.
func newMirror[T any](name string, parent func(string, *T) string) *mirror[T] {
	if parent == nil {
		parent = func(key string, _ *T) string {
			p, _, found := strings.Cut(key, "/")
			if !found {
				return ""
			}
			return p
		}
	}
	return &mirror[T]{bucket: name, parent: parent, recs: map[string]*held[T]{}, groups: map[string][]string{}}
}

// name returns the bucket's name.
func (m *mirror[T]) name() string { return m.bucket }

// decode decodes a record.
func (m *mirror[T]) decode(r controlstore.Record) (*held[T], error) {
	h := &held[T]{key: r.Key, index: r.ModifyIndex}
	if err := json.Unmarshal(r.Value, &h.rec); err != nil {
		return nil, fmt.Errorf("record %s/%s: %w", m.bucket, r.Key, err)
	}
	return h, nil
}

// load brings the mirror to the view.
func (m *mirror[T]) load(v controlstore.View) error {
	m.round++
	seen := 0
	var failed error
	v.Records(m.bucket, "", func(r controlstore.Record) bool {
		h := m.recs[r.Key]
		if h == nil || h.index != r.ModifyIndex {
			next, err := m.decode(r)
			if err != nil {
				failed = err
				return false
			}
			m.recs[r.Key], h, m.stale = next, next, true
		}
		h.round = m.round
		seen++
		return true
	})
	if failed != nil {
		return failed
	}
	if len(m.recs) != seen {
		maps.DeleteFunc(m.recs, func(_ string, h *held[T]) bool { return h.round != m.round })
		m.stale = true
	}
	return nil
}

// reread brings one record to the view.
func (m *mirror[T]) reread(v controlstore.View, key string) error {
	old := m.recs[key]
	r, ok := v.Record(m.bucket, key)
	if !ok {
		if old != nil {
			delete(m.recs, key)
			m.ungroup(m.parent(key, &old.rec), key)
		}
		return nil
	}
	h, err := m.decode(r)
	if err != nil {
		return err
	}
	h.round = m.round
	m.recs[key] = h
	p := m.parent(key, &h.rec)
	if old != nil {
		was := m.parent(key, &old.rec)
		if was == p {
			return nil
		}
		m.ungroup(was, key)
	}
	if g := m.groups[p]; !m.stale {
		if i, found := slices.BinarySearch(g, key); !found {
			m.groups[p] = slices.Insert(g, i, key)
		}
	}
	return nil
}

// ungroup takes a key out of a parent's group.
func (m *mirror[T]) ungroup(parent, key string) {
	if m.stale {
		return
	}
	g := m.groups[parent]
	if i, found := slices.BinarySearch(g, key); found {
		m.groups[parent] = slices.Delete(g, i, i+1)
	}
	if len(m.groups[parent]) == 0 {
		delete(m.groups, parent)
	}
}

// regroup sorts the keys into their groups again after a load changed
// them.
func (m *mirror[T]) regroup() {
	if !m.stale {
		return
	}
	m.groups = map[string][]string{}
	for _, k := range slices.Sorted(maps.Keys(m.recs)) {
		p := m.parent(k, &m.recs[k].rec)
		m.groups[p] = append(m.groups[p], k)
	}
	m.stale = false
}

// get returns the record at key, nil for none.
func (m *mirror[T]) get(key string) *held[T] { return m.recs[key] }

// under returns the records of a parent in key order.
func (m *mirror[T]) under(parent string) []*held[T] {
	m.regroup()
	keys := m.groups[parent]
	out := make([]*held[T], len(keys))
	for i, k := range keys {
		out[i] = m.recs[k]
	}
	return out
}

// parents returns every parent that has a record, sorted.
func (m *mirror[T]) parents() []string {
	m.regroup()
	return slices.Sorted(maps.Keys(m.groups))
}

// all returns every record, in key order.
func (m *mirror[T]) all() []*held[T] {
	out := make([]*held[T], 0, len(m.recs))
	for _, k := range slices.Sorted(maps.Keys(m.recs)) {
		out = append(out, m.recs[k])
	}
	return out
}

// signature is a signed object as far as the engine reads it: the ID of
// the key that signed.
type signature struct {
	KeyID string `json:"keyId"`
}

// keyOf returns the ID of the key that signed an object's JSON form, empty
// for one that names none, which is signed again like any other key's.
func keyOf(b []byte) string {
	var s signature
	if json.Unmarshal(b, &s) != nil {
		return ""
	}
	return s.KeyID
}

// stream is what a Cluster's fenced streams hold in the current epoch.
type stream struct {
	// next and nextPromotion are the sequences the next assignment and the
	// next promotion take.
	next, nextPromotion uint64
	assignments         map[uint64]assigned
	promoted            assigned
}

// assigned is one accepted assignment or promotion: its Revision, the
// Rollout ID and Environment it names and the key that signed it.
type assigned struct {
	digest               controlstore.Digest
	rollout, environment string
	key                  string
	index                uint64
}

// readStream reads a Cluster's streams, taking from old what did not
// change.
func readStream(v controlstore.View, cluster string, old *stream) *stream {
	s := &stream{
		next: v.AssignmentFence(cluster).Next().Seq, nextPromotion: v.PromotionFence(cluster).Next().Seq,
		assignments: map[uint64]assigned{},
	}
	for _, a := range v.Assignments(cluster) {
		if old != nil {
			if was, ok := old.assignments[a.Fence.Seq]; ok && was.index == a.Index {
				s.assignments[a.Fence.Seq] = was
				continue
			}
		}
		s.assignments[a.Fence.Seq] = assigned{
			digest: a.Digest, rollout: a.RolloutID, environment: a.Environment, key: keyOf(a.Signed), index: a.Index,
		}
	}
	if p, ok := v.Promotion(cluster); ok {
		if old != nil && old.promoted.index == p.Index && p.Index != 0 {
			s.promoted = old.promoted
		} else {
			s.promoted = assigned{digest: p.PromotedDigest, key: keyOf(p.Signed), index: p.Index}
		}
	}
	return s
}

// stream returns a Cluster's streams; the ones of a Cluster that never had
// any start at sequence one.
func (s *committed) stream(cluster string) *stream {
	if st := s.streams[cluster]; st != nil {
		return st
	}
	return &stream{next: 1, nextPromotion: 1}
}

// delivery returns a Cluster's delivery in the current epoch, nil without
// one.
func (s *committed) delivery(cluster string) *fleet.Delivery {
	h := s.deliveries.get(cluster)
	if h == nil || h.rec.Epoch == 0 || h.rec.Epoch != s.epoch {
		return nil
	}
	return &h.rec
}

// rolloutsOf returns a Cluster's Rollouts, newest first.
func (s *committed) rolloutsOf(cluster string) []*held[fleet.Rollout] {
	out := s.rollouts.under(cluster)
	slices.Reverse(out)
	return out
}

// active returns a Cluster's Rollout that has not ended, nil for none.
func (s *committed) active(cluster string) *held[fleet.Rollout] {
	for _, h := range s.rolloutsOf(cluster) {
		if !h.rec.State.Terminal() {
			return h
		}
	}
	return nil
}

// lastComplete returns a Cluster's last complete Rollout, whose Revision
// is the promoted digest, nil for none.
func (s *committed) lastComplete(cluster string) *fleet.Rollout {
	for _, h := range s.rolloutsOf(cluster) {
		if h.rec.State == fleet.RolloutComplete {
			return &h.rec
		}
	}
	return nil
}

// targets returns the Revisions a revert in the Cluster may name: the last
// fleet.TargetsKept distinct complete ones of the Environment, newest
// first.
func (s *committed) targets(cluster, environment string) []controlstore.Digest {
	var out []controlstore.Digest
	for _, h := range s.rolloutsOf(cluster) {
		if h.rec.State != fleet.RolloutComplete || h.rec.Environment != environment || slices.Contains(out, h.rec.Digest) {
			continue
		}
		if out = append(out, h.rec.Digest); len(out) == fleet.TargetsKept {
			break
		}
	}
	return out
}

// tombstoned reports whether a Revision stopped being a rollback target.
func (s *committed) tombstoned(environment string, d controlstore.Digest) bool {
	return s.tombstones.get(fleet.Key(environment, d.String())) != nil
}

// known returns every Cluster that has a definition or that Nodes are
// served for, sorted: one whose definition was deleted keeps what its Nodes
// run and ends its Rollout.
func (s *committed) known() []string {
	names := map[string]bool{}
	for k := range s.clusters.recs {
		names[k] = true
	}
	for _, p := range s.rollouts.parents() {
		names[p] = true
	}
	return slices.Sorted(maps.Keys(names))
}

// enrolled returns the node.ids of a Cluster's enrolled Nodes that may
// connect at a time: neither refused nor past their certificate's end.
func (s *committed) enrolled(cluster string, now time.Time) []string {
	var out []string
	for _, h := range s.nodes.under(cluster) {
		if !s.refused(&h.rec) && h.rec.NotAfter.After(now) {
			out = append(out, h.key)
		}
	}
	return out
}

// restored reports whether a restore opened the current storeEpoch, so its
// Clusters serve what their Nodes run rather than what the backup says.
func (s *committed) restored() bool {
	r := s.recovery.Restore
	if r == nil {
		return false
	}
	n, err := r.StoreEpoch.Nanos()
	return err == nil && n == s.epoch
}
