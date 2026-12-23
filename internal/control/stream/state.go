// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package stream

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/control/pki"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	controlv1 "github.com/ravindu-rev/ruralz/internal/gen/proto/ruralz/control/v1"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// trust is what a Node trusts Ruralz Control by, in wire form: the anchor
// set with the root chain that signs it and the retirement records.
type trust struct {
	key trustKey

	// version and epoch are the anchor set's, Unix nanoseconds.
	version, epoch uint64
	anchorSet      *controlv1.Signed
	// root is the first root's key, a SubjectPublicKeyInfo, and links the
	// root links after it.
	root    []byte
	links   []*controlv1.Signed
	retired []*controlv1.Signed
	// serverCA is the 8091 server CA's certificate.
	serverCA []byte
	// online holds the IDs of the online keys the anchor set lists.
	online map[string]struct{}
	// chain verifies what a Node presents.
	chain signed.RootChain
	// newestRoot is the newest root's key, which an Enrollment token pins.
	newestRoot []byte
}

// trustKey changes whenever a trust read from another view would differ.
type trustKey struct {
	anchor, chain uint64
	retired       int
}

// assigned is an accepted assignment, in wire form.
type assigned struct {
	controlstore.Assignment
	ref  fleet.AssignmentRef
	wire *controlv1.Signed
	// signature is the signed Revision record; nil while the Control Store
	// holds none.
	signature *controlv1.Signed
}

// clusterState is what a Cluster's Nodes are served, read from one view. It
// never changes, so every stream of the Cluster shares it and its wire
// objects; a change in the Control Store makes another one.
type clusterState struct {
	key stateKey

	// hold is true in the restore hold, when nothing new reaches a Node.
	hold  bool
	epoch uint64
	trust *trust
	// delivery is the Cluster's delivery, valid with delivers, and target
	// and base the assignments it names, nil when there is none.
	delivery     fleet.Delivery
	delivers     bool
	target, base *assigned
	promotion    *controlv1.Signed
	// count is the published Node count, nil while it is withheld.
	count *uint32
}

// stateKey changes whenever a clusterState read from another view would
// differ.
type stateKey struct {
	epoch                      uint64
	definition, hold, restore  uint64
	delivery, promotion, count uint64
	target, targetSignature    uint64
	base, baseSignature        uint64
	trust                      trustKey
}

// states caches the state of each Cluster a stream of this replica belongs
// to.
type states struct {
	mu       sync.Mutex
	trust    *trust
	clusters map[string]*clusterState
}

// modified returns a record's modify index, zero for none.
func modified(v controlstore.View, bucket, key string) uint64 {
	r, ok := v.Record(bucket, key)
	if !ok {
		return 0
	}
	return r.ModifyIndex
}

// trustOf returns the trust of a view, nil before a root is pinned and an
// anchor set accepted.
func (s *states) trustOf(v controlstore.View) (*trust, error) {
	set, ok := v.AnchorSet()
	chainIndex := keys.RootChainIndex(v)
	if !ok || chainIndex == 0 {
		return nil, nil
	}
	k := trustKey{anchor: set.Index, chain: chainIndex}
	v.Records(backup.BucketRecovery, backup.PrefixRetired, func(controlstore.Record) bool { k.retired++; return true })
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trust != nil && s.trust.key == k {
		return s.trust, nil
	}
	t, err := readTrust(v, k, set)
	if err != nil {
		return nil, err
	}
	s.trust = t
	return t, nil
}

// readTrust reads a view's trust.
func readTrust(v controlstore.View, k trustKey, set controlstore.AnchorSet) (*trust, error) {
	env, err := signed.ParseEnvelope(set.Signed)
	if err != nil {
		return nil, fmt.Errorf("stream: the anchor set: %w", err)
	}
	var content signed.AnchorSet
	if err := json.Unmarshal(env.Payload, &content); err != nil {
		return nil, fmt.Errorf("stream: the anchor set: %w", err)
	}
	online := make(map[string]struct{}, len(content.OnlineKeys))
	for _, k := range content.OnlineKeys {
		online[k.KeyID] = struct{}{}
	}
	chain, _, err := keys.RootChainOf(v)
	if err != nil {
		return nil, err
	}
	links, err := keys.RootLinksOf(v)
	if err != nil {
		return nil, err
	}
	newest, _, err := chain.Newest()
	if err != nil {
		return nil, fmt.Errorf("stream: the root chain: %w", err)
	}
	ca, err := pki.CAOf(v, pki.KindServer)
	if err != nil {
		return nil, err
	}
	t := &trust{
		key: k, version: set.Version, epoch: set.Epoch, anchorSet: controlstream.Signed(env),
		root: chain.Roots[0].PublicKey, links: controlstream.SignedList(links),
		serverCA: ca.Raw, online: online, chain: chain, newestRoot: newest.PublicKey,
	}
	v.Records(backup.BucketRecovery, backup.PrefixRetired, func(r controlstore.Record) bool {
		env, perr := signed.ParseEnvelope(r.Value)
		if perr != nil {
			err = fmt.Errorf("stream: retirement record %s: %w", r.Key, perr)
			return false
		}
		t.retired = append(t.retired, controlstream.Signed(env))
		return true
	})
	return t, err
}

// of returns the state of a Cluster in a view, the one it returned before
// while nothing the state holds changed.
func (s *states) of(v controlstore.View, cluster string) (*clusterState, error) {
	t, err := s.trustOf(v)
	if err != nil {
		return nil, err
	}
	d, deliveryIndex, delivers, err := deliveryOf(v, cluster)
	if err != nil {
		return nil, err
	}
	k := stateKey{
		epoch: v.Epoch(), definition: modified(v, fleet.BucketClusters, cluster),
		hold: modified(v, backup.BucketRecovery, backup.KeyHold), restore: modified(v, backup.BucketRecovery, backup.KeyRestore),
		delivery: deliveryIndex, count: modified(v, fleet.BucketNodeCounts, cluster),
	}
	if t != nil {
		k.trust = t.key
	}
	promotion, promoted := v.Promotion(cluster)
	if promoted {
		k.promotion = promotion.Index
	}
	var target, base controlstore.Assignment
	var hasTarget, hasBase bool
	if delivers {
		if target, hasTarget = v.Assignment(cluster, d.Target); hasTarget {
			k.target, k.targetSignature = target.Index, modified(v, fleet.BucketRevisionSignatures, fleet.Key(target.Environment, target.Digest.String()))
		}
		if base, hasBase = v.Assignment(cluster, d.Base); hasBase {
			k.base, k.baseSignature = base.Index, modified(v, fleet.BucketRevisionSignatures, fleet.Key(base.Environment, base.Digest.String()))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cs := s.clusters[cluster]; cs != nil && cs.key == k {
		return cs, nil
	}
	cs := &clusterState{key: k, hold: k.hold != 0, epoch: k.epoch, trust: t, delivery: d, delivers: delivers}
	if hasTarget {
		if cs.target, err = readAssigned(v, target); err != nil {
			return nil, err
		}
	}
	if hasBase {
		if cs.base, err = readAssigned(v, base); err != nil {
			return nil, err
		}
	}
	if promoted {
		env, err := signed.ParseEnvelope(promotion.Signed)
		if err != nil {
			return nil, fmt.Errorf("stream: the promotion of Cluster %s: %w", cluster, err)
		}
		cs.promotion = controlstream.Signed(env)
	}
	count, _, counted, err := fleet.Get[fleet.NodeCount](v, fleet.BucketNodeCounts, cluster)
	if err != nil {
		return nil, err
	}
	if counted {
		cs.count = &count.Count
	}
	if s.clusters == nil {
		s.clusters = map[string]*clusterState{}
	}
	s.clusters[cluster] = cs
	return cs, nil
}

// deliveryOf is fleet.DeliveryOf without decoding, for the common Cluster
// that has none.
func deliveryOf(v controlstore.View, cluster string) (fleet.Delivery, uint64, bool, error) {
	if modified(v, fleet.BucketDeliveries, cluster) == 0 {
		return fleet.Delivery{}, 0, false, nil
	}
	return fleet.DeliveryOf(v, cluster)
}

// readAssigned returns an accepted assignment with its Revision's
// signature.
func readAssigned(v controlstore.View, a controlstore.Assignment) (*assigned, error) {
	env, err := signed.ParseEnvelope(a.Signed)
	if err != nil {
		return nil, fmt.Errorf("stream: assignment %d of Cluster %s: %w", a.Fence.Seq, a.Cluster, err)
	}
	out := &assigned{
		Assignment: a, wire: controlstream.Signed(env),
		ref: fleet.AssignmentRef{Epoch: a.Fence.Epoch, Seq: a.Fence.Seq, Digest: a.Digest},
	}
	sig, ok, err := fleet.SignatureOf(v, a.Environment, a.Digest)
	if err != nil {
		return nil, err
	}
	if ok {
		out.signature = controlstream.Signed(sig)
	}
	return out, nil
}

// keep forgets the Clusters live does not name.
func (s *states) keep(live map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.clusters {
		if !live[c] {
			delete(s.clusters, c)
		}
	}
}
