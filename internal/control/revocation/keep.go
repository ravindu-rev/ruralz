// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/goroutine"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// Timings of the leader's work on the feeds.
const (
	// keepSpacing spaces its looks at the Control Store (target).
	keepSpacing = time.Second
	// keepIdle is when it looks again at the latest (target): it watches
	// what Nodes report, and tries what failed again.
	keepIdle = 10 * time.Second
)

// Lead does the leader's work on the feeds until ctx is done, for one term
// at a time: it signs the high-water marks, begins the feed of a new
// Cluster, revokes the certificates of revoked Nodes, signs the feeds anew
// after the online key or the storeEpoch changed, and collects entries.
// Every step is computed from committed state, so a new leader goes on
// where the last one stopped. A panic of one half ends the other, and goes on
// in Lead.
func (s *Service) Lead(ctx context.Context) {
	s.leading.Store(true)
	defer func() {
		s.leading.Store(false)
		s.entries.Store(0)
		s.served.Store(0)
	}()
	marks, ctx := goroutine.NewGroup(ctx)
	defer marks.Stop()
	marks.Go(func() { s.markLoop(ctx) })
	s.loop(ctx, keepSpacing, keepIdle, newKeeper(s).step)
}

// keeper is what a leader knows of its work during one term.
type keeper struct {
	s *Service
	// nodes are the Node records that need no entry, by node.id at their
	// modify index, and refused the Nodes whose entry the cap refused.
	nodes   map[string]uint64
	refused map[string]struct{}
	// resigning is the progress of the feeds being signed anew, and
	// leftovers are the keys of the records still to delete, by Cluster.
	resigning map[string]*resigning
	leftovers map[string][]string
	// watch is what Nodes reported of revoked IdP keys.
	watch watch
	// passed is when the last look for entries to collect ended, and
	// collecting is set while one goes on.
	passed     time.Time
	collecting bool
	// failures are the failures last logged, by the work and its Cluster,
	// and crowded the Clusters whose feed was logged as nearly full.
	failures map[string]string
	crowded  map[string]struct{}
}

// newKeeper returns the keeper of a term.
func newKeeper(s *Service) *keeper {
	return &keeper{
		s: s, nodes: map[string]uint64{}, refused: map[string]struct{}{}, resigning: map[string]*resigning{}, leftovers: map[string][]string{},
		watch: newWatch(), failures: map[string]string{}, crowded: map[string]struct{}{},
	}
}

// step does what is due and reports whether more of it is: long work is
// done a proposal at a time, so a Node revoked meanwhile never waits for it.
func (k *keeper) step(ctx context.Context) bool {
	if k.failed(ctx, "read the revocation feeds", "", k.s.sync(ctx)) {
		return false
	}
	k.beginFeeds(ctx)
	k.revokeNodes(ctx)
	resigning := k.resignFeeds(ctx)
	k.observe(ctx)
	if now := k.s.o.Clock.Now(); k.collecting || now.Sub(k.passed) >= passInterval {
		if k.collecting = k.collectFeeds(ctx); !k.collecting {
			k.passed = now
		}
	}
	k.measure(ctx)
	return (resigning || k.collecting) && ctx.Err() == nil
}

// failed logs a failure of the leader's work on a Cluster's feed when its
// text is news, and reports whether there is one.
func (k *keeper) failed(ctx context.Context, work, cluster string, err error) bool {
	key := work + "/" + cluster
	if err == nil {
		delete(k.failures, key)
		return false
	}
	if text := err.Error(); ctx.Err() == nil && k.failures[key] != text {
		k.failures[key] = text
		k.s.log.WarnContext(ctx, "work on a revocation feed failed; it is tried again", slog.String(catalog.KeyReason, work), slog.String(catalog.KeyCluster, cluster), slog.String(catalog.KeyError, text))
	}
	return true
}

// beginFeeds begins the feed of each Cluster that has none, so its Nodes
// hold a mark before the first entry.
func (k *keeper) beginFeeds(ctx context.Context) {
	const work = "begin the feed"
	feeds := *k.s.feeds.Load()
	var missing []string
	if k.failed(ctx, work, "", k.s.o.Store.View(func(v controlstore.View) {
		v.Records(fleet.BucketClusters, "", func(r controlstore.Record) bool {
			if feeds[r.Key] == nil {
				missing = append(missing, r.Key)
			}
			return true
		})
	})) {
		return
	}
	for _, cluster := range missing {
		k.failed(ctx, work, cluster, k.s.update(ctx, cluster, func(context.Context, *draft) error { return nil }))
	}
}

// revokeNodes revokes the unexpired certificates of every revoked Node in
// its Cluster's feed.
func (k *keeper) revokeNodes(ctx context.Context) {
	const reading, work = "read the revoked Nodes", "revoke the certificates of a Node"
	done := map[string]uint64{}
	var due []revokedNode
	var damaged error
	now := k.s.o.Clock.Now()
	if k.failed(ctx, reading, "", k.s.o.Store.View(func(v controlstore.View) {
		v.Records(fleet.BucketNodes, "", func(r controlstore.Record) bool {
			if k.nodes[r.Key] == r.ModifyIndex {
				done[r.Key] = r.ModifyIndex
				return true
			}
			n := revokedNode{index: r.ModifyIndex}
			if err := json.Unmarshal(r.Value, &n.Node); err != nil {
				damaged = errors.Join(damaged, fmt.Errorf("the record of Node %s: %w", r.Key, err))
				return true
			}
			if n.RevokedAt.IsZero() || !n.NotAfter.Add(revocation.ClockSkew).After(now) {
				done[r.Key] = r.ModifyIndex
				return true
			}
			due = append(due, n)
			return true
		})
	})) {
		return
	}
	k.nodes = done
	clusters := map[string][]certificate{}
	if len(due) > 0 {
		ca, err := k.s.o.NodeCA()
		if k.failed(ctx, work, "", err) {
			return
		}
		for i := range due {
			certs, err := due[i].certificates(ca.RawSubject)
			damaged = errors.Join(damaged, err)
			clusters[due[i].Cluster] = append(clusters[due[i].Cluster], certs...)
		}
	}
	k.failed(ctx, reading, "", damaged)
	for _, cluster := range slices.Sorted(maps.Keys(clusters)) {
		k.revokeCertificates(ctx, work, cluster, clusters[cluster])
	}
}

// revokedNode is a revoked Node's record.
type revokedNode struct {
	fleet.Node
	index uint64
}

// certificate is an unexpired certificate of a revoked Node, whose record
// is at index.
type certificate struct {
	node  string
	index uint64
	item  revocation.Item
}

// certificates returns the Node's certificates, which the CA with the DER
// name issuer issued.
func (n *revokedNode) certificates(issuer []byte) ([]certificate, error) {
	out := make([]certificate, 0, len(n.Serials))
	var failed error
	for _, s := range n.Serials {
		serial, ok := new(big.Int).SetString(s, 16)
		if !ok {
			failed = errors.Join(failed, fmt.Errorf("node %s has a malformed serial %q", n.ID, s))
			continue
		}
		i, err := revocation.CertificateItem(issuer, serial, n.NotAfter)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("node %s: %w", n.ID, err))
			continue
		}
		out = append(out, certificate{node: n.ID, index: n.index, item: i})
	}
	return out, failed
}

// reason is the reason of the certificate's entry.
func (c *certificate) reason() string { return "Node " + c.node + " was revoked" }

// revokeCertificates adds the entries of a Cluster's revoked Nodes, and
// remembers the Nodes that need no other.
func (k *keeper) revokeCertificates(ctx context.Context, work, cluster string, certs []certificate) {
	left := certs
	for len(left) > 0 {
		var n int
		err := k.s.update(ctx, cluster, func(ctx context.Context, d *draft) error {
			for n = 0; n < len(left) && !d.full(); n++ {
				_, _, err := d.revoke(ctx, k.s.self(), left[n].item, left[n].reason())
				if errors.Is(err, errCap) && n > 0 {
					return nil // the ones before it still commit
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
		if errors.Is(err, errCap) {
			err = errors.Join(err, k.refuseCertificates(ctx, cluster, left))
		}
		if k.failed(ctx, work, cluster, err) {
			break
		}
		left = left[n:]
	}
	open := map[string]struct{}{}
	for i := range left {
		open[left[i].node] = struct{}{}
	}
	for i := range certs {
		if _, ok := open[certs[i].node]; !ok {
			k.nodes[certs[i].node] = certs[i].index
		}
	}
}

// refuseCertificates audits, once a term for each Node, that the entry cap
// keeps certificates of revoked Nodes out of the feed.
func (k *keeper) refuseCertificates(ctx context.Context, cluster string, certs []certificate) error {
	for i := range certs {
		c := &certs[i]
		if _, ok := k.refused[c.node]; ok {
			continue
		}
		if err := k.s.refuse(ctx, k.s.self(), cluster, c.item, c.reason()); !errors.Is(err, errCap) {
			return err
		}
		k.refused[c.node] = struct{}{}
	}
	return nil
}

// resigning is the progress of a feed that is signed anew: the next
// generation of its records, signed by one key in one storeEpoch.
type resigning struct {
	keyID      string
	epoch      uint64
	generation uint64
	// done holds, by sequence, the modify index of each record of the
	// generation in force of which the next one holds a copy.
	done map[uint64]uint64
}

// stale reports whether an entry or the committed mark is not signed by the
// online key keyID, or not in the storeEpoch epoch.
func (f *feed) stale(keyID string, epoch uint64) bool {
	return f.head.Epoch != epoch || f.head.Mark.KeyID != keyID || f.signers[keyID] != len(f.recs)
}

// resignFeeds takes a step of signing anew each feed that is not signed by
// the active online key in the current storeEpoch, and reports whether
// another step is due. A re-signing changes no entry: the audit log holds
// the key change or the anchor set that caused it.
func (k *keeper) resignFeeds(ctx context.Context) bool {
	const work = "sign the feed anew"
	feeds := *k.s.feeds.Load()
	if len(feeds) == 0 {
		return false
	}
	epoch, err := k.s.epoch()
	if k.failed(ctx, work, "", err) {
		return false
	}
	signer, err := k.s.o.Signer()
	if k.failed(ctx, work, "", err) {
		return false
	}
	keyID, err := signed.KeyID(signer.Public())
	if k.failed(ctx, work, "", err) {
		return false
	}
	due := false
	for _, cluster := range slices.Sorted(maps.Keys(feeds)) {
		if f := feeds[cluster]; f.err != nil || (!f.head.Leftover && !f.stale(keyID, epoch)) {
			continue
		}
		more, err := k.resign(ctx, cluster, epoch)
		if !k.failed(ctx, work, cluster, err) && more {
			due = true
		}
	}
	return due
}

// resign takes one step of signing a feed anew: a proposal of records of
// the next generation beside the one in force, or, once every entry has
// one, the head that puts them in its place, or a proposal of deletions of
// a generation that is not in force. Until the head changes, Nodes are
// served the entries as they were. It reports whether another step is due.
func (k *keeper) resign(ctx context.Context, cluster string, epoch uint64) (bool, error) {
	var more bool
	var committed func()
	err := k.s.update(ctx, cluster, func(ctx context.Context, d *draft) error {
		keyID, err := signed.KeyID(d.signer.Public())
		if err != nil {
			return err
		}
		stale, p := d.f.stale(keyID, epoch), k.resigning[cluster]
		if p != nil && (!stale || p.keyID != keyID || p.epoch != epoch || p.generation != d.head.Generation+1) {
			// The key or the storeEpoch changed again.
			delete(k.resigning, cluster)
			p = nil
		}
		if p == nil && d.head.Leftover {
			var left bool
			if left, committed, err = k.clean(d); err != nil {
				return err
			}
			more = left || stale
			return nil
		}
		if !stale {
			more, committed = false, func() {}
			return nil
		}
		if p == nil {
			p = &resigning{keyID: keyID, epoch: epoch, generation: d.head.Generation + 1, done: map[uint64]uint64{}}
			k.resigning[cluster] = p
		}
		more = true // at least the generation in force is to be deleted
		committed, err = k.copyOver(ctx, d, p)
		return err
	})
	if err != nil {
		return false, err
	}
	committed()
	return more, nil
}

// copyOver adds to a draft what the next generation still lacks, as much as
// one proposal takes, and the change of the generation once it lacks
// nothing. It returns what to do once the draft is committed.
func (k *keeper) copyOver(ctx context.Context, d *draft, p *resigning) (func(), error) {
	head := d.head
	d.head = headRecord{Cluster: head.Cluster, Epoch: p.epoch, Sequence: head.Sequence, Mark: head.Mark, Horizon: head.Horizon, Generation: p.generation, Leftover: true}
	complete := true
	// Entries that a collected run took in since the next generation got
	// them.
	var gone []uint64
	for seq := range p.done {
		if _, ok := d.f.find(seq); ok {
			continue
		}
		if d.full() {
			complete = false
			break
		}
		d.remove(entryKey(head.Cluster, p.generation, seq))
		gone = append(gone, seq)
	}
	// Entries it has no copy of, or one of another record.
	var lacking []rec
	size := d.size
	for i := range d.f.recs {
		r := &d.f.recs[i]
		if p.done[r.seq] == r.index {
			continue
		}
		if size >= d.s.maxOps {
			complete = false
			break
		}
		size += putSize("", r.value)
		lacking = append(lacking, *r)
	}
	if err := d.signOver(ctx, lacking); err != nil {
		return nil, err
	}
	if complete {
		through := head.Sequence + 1
		if p.epoch != head.Epoch {
			through = max(through, sequenceBase(p.epoch))
		}
		return func() { delete(k.resigning, head.Cluster) }, d.begin(ctx, through)
	}
	// The generation in force stays; the head says that another begins.
	d.head = head
	d.head.Leftover, d.touched = true, true
	return func() {
		for _, seq := range gone {
			delete(p.done, seq)
		}
		for i := range lacking {
			p.done[lacking[i].seq] = lacking[i].index
		}
	}, nil
}

// signOver signs copies of records for the draft's generation and
// storeEpoch. What an entry says, why and by whom stays, also in members
// this version does not know.
func (d *draft) signOver(ctx context.Context, recs []rec) error {
	entries, contents := make([]entryRecord, len(recs)), make([]signed.RevocationEntry, len(recs))
	for i := range recs {
		e, _, _, c, err := openRecord(recs[i].value)
		if err != nil {
			return err
		}
		entries[i], contents[i] = e, d.content(recs[i].seq, c.Item)
	}
	envs, err := signAll(ctx, d.signer, contents)
	if err != nil {
		return err
	}
	for i := range entries {
		entries[i].Entry = envs[i]
		if err := d.put(recs[i].seq, entries[i]); err != nil {
			return err
		}
	}
	return nil
}

// clean adds the deletion of records that are not of the feed's generation
// to a draft, as many as one proposal takes. It reports whether some are
// left, and returns what to do once the draft is committed.
func (k *keeper) clean(d *draft) (bool, func(), error) {
	cluster := d.head.Cluster
	keys, ok := k.leftovers[cluster]
	if !ok {
		current := entryPrefix(cluster, d.head.Generation)
		if err := k.s.o.Store.View(func(v controlstore.View) {
			v.Records(bucketEntries, cluster+"/", func(r controlstore.Record) bool {
				if !strings.HasPrefix(r.Key, current) {
					keys = append(keys, r.Key)
				}
				return true
			})
		}); err != nil {
			return false, nil, err
		}
	}
	n := 0
	for ; n < len(keys) && !d.full(); n++ {
		d.remove(keys[n])
	}
	left := n < len(keys)
	d.head.Leftover, d.touched = left, true
	return left, func() {
		if left {
			k.leftovers[cluster] = keys[n:]
		} else {
			delete(k.leftovers, cluster)
		}
	}, nil
}

// measure sets the leader's gauges, and logs a feed that nears its cap.
func (k *keeper) measure(ctx context.Context) {
	now, most := k.s.o.Clock.Now().UnixNano(), 0
	for cluster, f := range *k.s.feeds.Load() {
		live, _ := f.count(now)
		most = max(most, live)
		_, logged := k.crowded[cluster]
		if crowded := live*100 > k.s.limit*capAlertPercent; crowded == logged {
			continue
		} else if !crowded {
			delete(k.crowded, cluster)
			continue
		}
		k.crowded[cluster] = struct{}{}
		k.s.log.WarnContext(ctx, "a revocation feed nears its entry cap, at which new entries are refused",
			slog.String(catalog.KeyCluster, cluster), slog.Int(catalog.KeyCount, live))
	}
	k.s.entries.Store(int64(most))
	k.s.served.Store(int64(len(k.watch.serving)))
}
