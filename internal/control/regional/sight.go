// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

// Package regional is what a regional Ruralz Control, a relay, has in place of a
// Control Store of its own (docs/architecture/04-control-plane-and-gitops.md "The
// regional relay").
//
// On a replica, Hub serves the relays on 8092: it gives them the state of their
// Clusters and the content that the Nodes of these get, and passes on to the
// leader what relays have to say. What a relay may see is one list, rules.
//
// On a relay, Store is the Control Store that the services for Nodes read. The
// relay feed (internal/controlstore/feed) fills it, and what only a leader may do
// goes to the leader.
package regional

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/feed"
)

// sight is what one relay may see of the state (feed.Sight).
type sight struct {
	// origin is what the sight was made from: while it is the same, so is the
	// sight.
	origin origin
	relay  controlstore.ServerID
	// clusters are the Clusters that the relay serves, and environments theirs.
	clusters, environments map[string]bool
	rules                  map[string][]rule
	token                  string
}

// origin says from which records a sight was made.
type origin struct {
	version controlstore.Version
	// indexes are the modify indexes of the relay's record and, of each of its
	// Clusters, of the record that names its Environment.
	indexes []uint64
}

// same reports whether nothing changed between two origins.
func (o origin) same(other origin) bool {
	return o.version == other.version && slices.Equal(o.indexes, other.indexes)
}

// Clusters returns the Clusters that the relay id serves when its settings name
// those of named, sorted: all of its record when they name none, and otherwise the
// ones of its record that they name. A relay that is not on record serves none.
func Clusters(v controlstore.View, id controlstore.ServerID, named []string) []string {
	relay, _ := v.Relay(id)
	if len(named) == 0 {
		return slices.Sorted(slices.Values(relay.Clusters))
	}
	out := slices.Compact(slices.Sorted(slices.Values(named)))
	return slices.DeleteFunc(out, func(c string) bool { return !relay.Serves(c) })
}

// Admits is the Admit of a feed.ServerConfig: why the relay id may not serve the
// Clusters of named, which its settings name, nil when its record has each of them.
func Admits(v controlstore.View, id controlstore.ServerID, named []string) error {
	relay, ok := v.Relay(id)
	if !ok {
		return notOnRecord(id)
	}
	lacks := slices.Compact(slices.Sorted(slices.Values(named)))
	lacks = slices.DeleteFunc(lacks, relay.Serves)
	if len(lacks) == 0 {
		return nil
	}
	return fmt.Errorf("the relay may not serve %s: its record has %s", controlstore.ClusterNames(lacks), controlstore.ClusterNames(relay.Clusters))
}

// notOnRecord says that there is no such relay.
func notOnRecord(id controlstore.ServerID) error { return fmt.Errorf("no relay %s is on record", id) }

// Look is the Look of a feed.ServerConfig: what the relay id sees of v when it
// serves those Clusters of named that it may. It returns before again while that
// still holds.
func Look(v controlstore.View, id controlstore.ServerID, named []string, before feed.Sight) (feed.Sight, error) {
	if _, ok := v.Relay(id); !ok {
		return nil, notOnRecord(id)
	}
	clusters := Clusters(v, id, named)
	version, _ := v.Version()
	from := origin{version: version, indexes: []uint64{modified(v, controlstore.BucketRelays, string(id))}}
	for _, c := range clusters {
		defined, delivered := modified(v, fleet.BucketClusters, c), uint64(0)
		if defined == 0 {
			delivered = modified(v, fleet.BucketDeliveries, c)
		}
		from.indexes = append(from.indexes, defined, delivered)
	}
	if old, ok := before.(*sight); ok && old.origin.same(from) {
		return old, nil
	}
	s := &sight{origin: from, relay: id, clusters: map[string]bool{}, environments: map[string]bool{}, rules: map[string][]rule{}}
	for _, c := range clusters {
		s.clusters[c] = true
		env, err := environmentOf(v, c)
		if err != nil {
			return nil, err
		}
		if env != "" {
			s.environments[env] = true
		}
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\n%q\n%q\n", version, clusters, slices.Sorted(maps.Keys(s.environments)))
	for _, r := range rules() {
		if r.reach != nobody {
			s.rules[r.bucket] = append(s.rules[r.bucket], r)
			_, _ = fmt.Fprintf(h, "%q %d %q %q\n", r.bucket, r.reach, r.key, r.fields)
		}
	}
	s.token = hex.EncodeToString(h.Sum(nil))
	return s, nil
}

// modified returns the modify index of a record, zero for none.
func modified(v controlstore.View, bucket, key string) uint64 {
	r, _ := v.Record(bucket, key)
	return r.ModifyIndex
}

// environmentOf returns the Environment of a Cluster: the one that its definition
// names or, once it has none any more, the one of what its Nodes are served. It
// is "" for a Cluster without either.
func environmentOf(v controlstore.View, cluster string) (string, error) {
	c, _, defined, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, cluster)
	if err != nil || defined {
		return c.Spec.Environment, err
	}
	d, _, _, err := fleet.Get[fleet.Delivery](v, fleet.BucketDeliveries, cluster)
	return d.Environment, err
}

// Token changes with the Control Store version, the Clusters, their Environments
// and the rules.
func (s *sight) Token() string { return s.token }

// Clusters are those that the relay serves, sorted.
func (s *sight) Clusters() []string { return slices.Sorted(maps.Keys(s.clusters)) }

// Whole adds every part that the relay may see by its name.
func (s *sight) Whole(v controlstore.View, add func(controlstore.Item)) {
	part := func(p controlstore.Part) {
		if !s.Wants(p) {
			return
		}
		if it, ok := v.Item(p); ok {
			add(it)
		}
	}
	for _, kind := range []controlstore.PartKind{controlstore.PartVersion, controlstore.PartAnchorSet, controlstore.PartMembers, controlstore.PartNewestAudit} {
		part(controlstore.Part{Kind: kind})
	}
	for _, id := range v.RevokedIDs() {
		part(controlstore.Part{Kind: controlstore.PartRevoked, Key: string(id)})
	}
	for bucket := range s.rules {
		for key := range v.Keys(bucket) {
			part(controlstore.Part{Kind: controlstore.PartRecord, Scope: bucket, Key: key})
		}
	}
	for env := range s.environments {
		for _, r := range v.Revisions(env) {
			part(controlstore.Part{Kind: controlstore.PartRevision, Scope: env, Digest: r.Digest})
		}
	}
	for cluster := range s.clusters {
		for _, a := range v.Assignments(cluster) {
			part(controlstore.Part{Kind: controlstore.PartAssignment, Scope: cluster, Seq: a.Fence.Seq})
		}
		part(controlstore.Part{Kind: controlstore.PartPromotion, Scope: cluster})
	}
}

// Wants reports whether the relay may see a part, as far as its name says.
func (s *sight) Wants(p controlstore.Part) bool {
	switch p.Kind {
	case controlstore.PartVersion, controlstore.PartAnchorSet, controlstore.PartMembers, controlstore.PartRevoked, controlstore.PartNewestAudit:
		return true
	case controlstore.PartRecord:
		_, ok := s.rule(p.Scope, p.Key)
		return ok
	case controlstore.PartRevision:
		return s.environments[p.Scope]
	case controlstore.PartAssignment, controlstore.PartPromotion:
		return s.clusters[p.Scope]
	default:
		return false
	}
}

// rule returns the rule that lets the relay have the record at key of bucket,
// and false when none does. Of a record that is of a Cluster by its value alone
// that is still to be seen.
func (s *sight) rule(bucket, key string) (rule, bool) {
	parent, _, _ := strings.Cut(key, "/")
	for _, r := range s.rules[bucket] {
		if !r.covers(key) {
			continue
		}
		switch r.reach {
		case everybody, byValue:
			return r, true
		case itself:
			return r, key == string(s.relay)
		case byCluster:
			return r, s.clusters[parent]
		case byEnvironment:
			return r, s.environments[parent]
		case nobody:
		}
	}
	return rule{}, false
}

// Pass returns what the relay gets of an item.
func (s *sight) Pass(it controlstore.Item, before string) (controlstore.Item, bool, error) {
	none := func() (controlstore.Item, bool, error) { return controlstore.Item{}, false, nil }
	switch {
	case it.Version != nil, it.AnchorSet != nil, it.Revoked != "", !it.NewestAudit.IsZero():
		return it, true, nil
	case len(it.Members) > 0:
		// A relay dials the replicas, and has no part in who votes or since when one
		// waits to join.
		var out controlstore.Item
		for _, m := range it.Members {
			out.Members = append(out.Members, controlstore.Member{ServerID: m.ServerID, Address: m.Address})
		}
		for _, p := range it.Pending {
			out.Pending = append(out.Pending, controlstore.PendingMember{ServerID: p.ServerID, Address: p.Address})
		}
		return out, true, nil
	case it.Record != nil:
		return s.record(*it.Record, before)
	case it.Revision != nil:
		if !s.environments[it.Revision.Environment] {
			return none()
		}
		r, err := revisionFor(*it.Revision)
		return controlstore.Item{Revision: &r}, err == nil, err
	case it.Assignment != nil:
		return it, s.clusters[it.Assignment.Cluster], nil
	case it.Promotion != nil:
		return it, s.clusters[it.Promotion.Cluster], nil
	case it.Gone != nil:
		if it.Gone.Kind == controlstore.PartRecord {
			if r, ok := s.rule(it.Gone.Scope, it.Gone.Key); !ok || r.reach == byValue && !s.clusters[before] {
				return none()
			}
		}
		return it, s.Wants(*it.Gone), nil
	default:
		return none()
	}
}

// record returns what the relay gets of a record: the fields that its rule names
// or, of a record that became one of a Cluster that the relay does not serve,
// that it is gone.
func (s *sight) record(rec controlstore.Record, before string) (controlstore.Item, bool, error) {
	r, ok := s.rule(rec.Bucket, rec.Key)
	if !ok {
		return controlstore.Item{}, false, nil
	}
	if r.reach == byValue && !s.clusters[ClusterOf(rec.Bucket, rec.Value)] {
		return controlstore.Item{Gone: &controlstore.Part{Kind: controlstore.PartRecord, Scope: rec.Bucket, Key: rec.Key}}, s.clusters[before], nil
	}
	out, err := r.pass(rec)
	return controlstore.Item{Record: &out}, err == nil, err
}

// revisionFor returns what a relay gets of a recorded Revision: what names the
// content that Nodes get, and not its source tree and its diff.
func revisionFor(r controlstore.RevisionRecord) (controlstore.RevisionRecord, error) {
	out := controlstore.RevisionRecord{Environment: r.Environment, Digest: r.Digest, Pinned: r.Pinned, RecordedAt: r.RecordedAt, Index: r.Index}
	if len(r.Meta) == 0 {
		return out, nil
	}
	var err error
	if out.Meta, err = reduced(r.Meta, metaFields()); err != nil {
		return controlstore.RevisionRecord{}, fmt.Errorf("the metadata of Revision %s of %s: %w", r.Digest, r.Environment, err)
	}
	return out, nil
}

// mayFetch reports whether the relay id may have the object d: the form of a
// Revision recorded for an Environment of its Clusters, a file that such a
// Revision pins, or what a record references that the relay gets with its
// content.
func mayFetch(v controlstore.View, id controlstore.ServerID, d controlstore.Digest) bool {
	if !v.Referenced(d) {
		return false
	}
	seen, err := Look(v, id, nil, nil)
	if err != nil {
		return false
	}
	s, ok := seen.(*sight)
	if !ok {
		return false
	}
	for env := range s.environments {
		for _, r := range v.Revisions(env) {
			if r.Digest == d || slices.Contains(r.Pinned, d) {
				return true
			}
		}
	}
	for bucket, rs := range s.rules {
		if !slices.ContainsFunc(rs, func(r rule) bool { return r.content }) {
			continue
		}
		for key := range v.Keys(bucket) {
			if r, ok := s.rule(bucket, key); !ok || !r.content {
				continue
			}
			if rec, _ := v.Record(bucket, key); slices.Contains(rec.Refs, d) {
				return true
			}
		}
	}
	return false
}
