// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// capAlertPercent is the use of the entry cap above which a feed alerts
// (target) (docs/architecture/08-security-and-identity.md "Revocation").
const capAlertPercent = 80

// watch is what the leader learned of revoked IdP keys from Nodes since its
// term began.
type watch struct {
	// seen is when a Node last reported a key served, and unwatched when a
	// Cluster last had no connected Node to report any.
	seen      map[sighting]time.Time
	unwatched map[string]time.Time
	// behind is since when each connected Node, by its node.id, has not
	// acknowledged all key entries of its Cluster, and lacked when such a Node
	// last had not for longer than ackGrace.
	behind map[string]time.Time
	lacked map[sighting]time.Time
	// serving are the keys that a connected Node reports served.
	serving map[sighting]struct{}
}

// sighting names a key entry of a Cluster's feed.
type sighting struct {
	cluster string
	id      credential
}

// newWatch returns an empty watch.
func newWatch() watch {
	return watch{
		seen: map[sighting]time.Time{}, unwatched: map[string]time.Time{}, behind: map[string]time.Time{}, lacked: map[sighting]time.Time{},
		serving: map[sighting]struct{}{},
	}
}

// observe takes in what Nodes report of the revoked IdP keys, and logs a
// key whose issuer still serves it. Only a Node that holds the entry of a key
// looks for the key.
func (k *keeper) observe(ctx context.Context) {
	live := k.s.o.Live()
	if live == nil {
		return
	}
	now := k.s.o.Clock.Now()
	next := newWatch()
	for cluster, f := range *k.s.feeds.Load() {
		revoked := map[credential]int{}
		newest := uint64(0)
		for i := range f.recs {
			if f.recs[i].typ == revocation.TypeKey {
				revoked[f.recs[i].cred] = i
				newest = max(newest, f.recs[i].seq)
			}
		}
		if len(revoked) == 0 {
			continue
		}
		for id := range revoked {
			at := sighting{cluster: cluster, id: id}
			if t, ok := k.watch.seen[at]; ok {
				next.seen[at] = t
			}
			if t, ok := k.watch.lacked[at]; ok {
				next.lacked[at] = t
			}
		}
		next.unwatched[cluster] = k.watch.unwatched[cluster]
		connected, serving := 0, map[credential][]string{}
		for _, n := range live.Nodes(cluster) {
			if n.Connected {
				connected++
				if n.RevocationSeq < newest {
					since, ok := k.watch.behind[n.NodeID]
					if !ok {
						since = now
					}
					next.behind[n.NodeID] = since
					if now.Sub(since) >= ackGrace {
						for id, i := range revoked {
							if f.recs[i].seq > n.RevocationSeq {
								next.lacked[sighting{cluster: cluster, id: id}] = now
							}
						}
					}
				}
			}
			for _, key := range n.RevokedKeysServed {
				id := credentialOf(revocation.Item{Type: revocation.TypeKey, Issuer: key.Issuer, KID: key.KeyID})
				if _, ok := revoked[id]; !ok {
					continue
				}
				at := sighting{cluster: cluster, id: id}
				if n.LastSeen.After(next.seen[at]) {
					next.seen[at] = n.LastSeen
				}
				if n.Connected {
					serving[id] = append(serving[id], n.NodeID)
				}
			}
		}
		if connected == 0 {
			next.unwatched[cluster] = now
		}
		for id, nodes := range serving {
			at := sighting{cluster: cluster, id: id}
			next.serving[at] = struct{}{}
			if _, ok := k.watch.serving[at]; !ok {
				k.s.log.WarnContext(ctx, "an issuer still serves a revoked key", slog.String(catalog.KeyCluster, cluster), slog.String(catalog.KeyCredential, nameOf(f.item(revoked[id]))),
					slog.Int(catalog.KeyCount, len(nodes)), slog.String(catalog.KeyNodeID, nodes[0]))
			}
		}
		for at := range k.watch.serving {
			if _, ok := next.serving[at]; at.cluster == cluster && !ok {
				if i, ok := revoked[at.id]; ok {
					k.s.log.InfoContext(ctx, "no connected Node sees a revoked key served any longer", slog.String(catalog.KeyCluster, cluster), slog.String(catalog.KeyCredential, nameOf(f.item(i))))
				}
			}
		}
	}
	k.watch = next
}

// collectFeeds collects the entries whose work is done and tombstones the
// Revisions that hold a revoked API key, a proposal a feed, and reports
// whether more is due.
func (k *keeper) collectFeeds(ctx context.Context) bool {
	const work = "collect entries"
	more := false
	feeds := *k.s.feeds.Load()
	for _, cluster := range slices.Sorted(maps.Keys(feeds)) {
		if feeds[cluster].err != nil {
			continue
		}
		left, err := k.collectDone(ctx, cluster)
		if err == nil && !left {
			left, err = k.collectHeld(ctx, cluster)
		}
		if !k.failed(ctx, work, cluster, err) && left {
			more = true
		}
	}
	return more
}

// done returns the runs of neighboring entries whose work is done at now,
// but for those already covered by one collected item: entries a minute
// after they expired, jwt entries that a cut-off of their subject outdates,
// and removed items that are old or many.
func (f *feed) done(now int64) []span {
	cutOffs := map[credential]int64{}
	removed := 0
	for i := range f.recs {
		switch r := &f.recs[i]; r.typ {
		case revocation.TypeSubject:
			if r.live(now) {
				cutOffs[r.cred] = max(cutOffs[r.cred], r.expires-int64(revocation.MaxTokenLifetime+revocation.ClockSkew))
			}
		case revocation.TypeRemoved:
			removed++
		default:
		}
	}
	var at []int
	for i := range f.recs {
		r := &f.recs[i]
		over := r.expires != 0 && r.expires+int64(expiryMargin) <= now
		switch r.typ {
		case revocation.TypeCollected:
			over = true
		case revocation.TypeRemoved:
			over = removed > maxRemoved || r.at+int64(removedAge) <= now
			removed--
		case revocation.TypeJWT:
			over = over || r.outdated(cutOffs[r.subject])
		default:
		}
		if over {
			at = append(at, i)
		}
	}
	return slices.DeleteFunc(spans(at), func(s span) bool { return s.first == s.last && f.recs[s.first].typ == revocation.TypeCollected })
}

// collectDone collects the entries of a feed whose work is done, as many
// as one proposal takes, under one audit entry, and reports whether some
// are left.
func (k *keeper) collectDone(ctx context.Context, cluster string) (left bool, err error) {
	if len((*k.s.feeds.Load())[cluster].done(k.s.o.Clock.Now().UnixNano())) == 0 {
		return false, nil
	}
	err = k.s.update(ctx, cluster, func(ctx context.Context, d *draft) error {
		left = false
		counts := map[revocation.Type]int{}
		for _, r := range d.f.done(d.at.UnixNano()) {
			if d.full() {
				left = true
				break
			}
			last, err := d.cover(ctx, r)
			if err != nil {
				return err
			}
			for i := r.first; i <= last; i++ {
				if t := d.f.recs[i].typ; !t.Housekeeping() {
					counts[t]++
				}
			}
			left = left || last < r.last
		}
		if len(counts) == 0 {
			// Only housekeeping items were joined: nothing changed in what
			// is revoked.
			return nil
		}
		var parts []string
		for _, t := range slices.Sorted(maps.Keys(counts)) {
			parts = append(parts, fmt.Sprintf("%d %s", counts[t], t))
		}
		return d.audit(k.s.self(), audit.ActionCredentialRevoked,
			"revocation entries of Cluster "+cluster+" collected, expired or outdated by a cut-off: "+strings.Join(parts, ", "))
	})
	return left, err
}

// ending is an entry that would not end by itself and whose work is done.
type ending struct {
	seq  uint64
	cred credential
}

// tombstone is a Revision that stops being a rollback target, because it
// holds the API key of the entry seq.
type tombstone struct {
	digest controlstore.Digest
	seq    uint64
}

// collectHeld collects the entries that end only when what they revoke is
// gone: a key no Node sees served any longer, an API key or a user no
// Revision holds. It tombstones the older Revisions that keep an API key's
// entry. It reports whether some are left.
func (k *keeper) collectHeld(ctx context.Context, cluster string) (left bool, err error) {
	f := (*k.s.feeds.Load())[cluster]
	now := k.s.o.Clock.Now()
	ends := k.unseenKeys(cluster, f, now)
	var environment string
	var tombs []tombstone
	if len(f.credentials) > 0 {
		var free []ending
		if environment, free, tombs, err = k.unheld(cluster, f, now); err != nil {
			return false, err
		}
		ends = append(ends, free...)
	}
	if len(ends) == 0 && len(tombs) == 0 {
		return false, nil
	}
	err = k.s.update(ctx, cluster, func(ctx context.Context, d *draft) error {
		left = false
		for _, t := range tombs {
			if err := d.tombstone(k.s.self(), environment, t); err != nil {
				return err
			}
		}
		for _, e := range ends {
			at, ok := d.f.find(e.seq)
			if !ok || d.f.recs[at].cred != e.cred {
				continue
			}
			if d.full() {
				left = true
				break
			}
			if err := d.end(ctx, k.s.self(), at, "collected"); err != nil {
				return err
			}
		}
		return nil
	})
	return left, err
}

// tombstone adds a Revision's tombstone to a draft. A Cluster has at most
// ten rollback targets, so a proposal has room for them all.
func (d *draft) tombstone(who access.Who, environment string, t tombstone) error {
	key := fleet.Key(environment, t.digest.String())
	op, err := fleet.Put(fleet.BucketTombstones, key,
		fleet.Tombstone{Environment: environment, Digest: t.digest, Cluster: d.head.Cluster, Sequence: t.seq, At: d.at}, controlstore.Cond{Absent: true})
	if err != nil {
		return err
	}
	d.ops = append(d.ops, op)
	d.size += putSize(key, op.Value)
	return d.audit(who, audit.ActionRevisionTombstoned, fmt.Sprintf("Revision %s of Environment %s is no rollback target any longer: it holds the API key of revocation entry %s",
		t.digest, environment, entryID(d.head.Cluster, t.seq)), t.digest.String())
}

// unseenKeys returns the key entries whose key no Node saw served for
// KeyUnseen, all through which Nodes were there to see it: since the entry
// was added, since this replica, or another or a regional relay that holds
// Control Streams of the Cluster, came or went, since the Cluster had no
// connected Node, and since a connected one lacked the entry.
func (k *keeper) unseenKeys(cluster string, f *feed, now time.Time) []ending {
	live := k.s.o.Live()
	if live == nil {
		return nil
	}
	steady := live.Steady(cluster)
	var out []ending
	for i := range f.recs {
		r := &f.recs[i]
		if r.typ != revocation.TypeKey {
			continue
		}
		last, at := time.Unix(0, r.at), sighting{cluster: cluster, id: r.cred}
		for _, t := range []time.Time{steady, k.watch.unwatched[cluster], k.watch.seen[at], k.watch.lacked[at]} {
			if t.After(last) {
				last = t
			}
		}
		if now.Sub(last) >= KeyUnseen {
			out = append(out, ending{seq: r.seq, cred: r.cred})
		}
	}
	return out
}

// unheld returns the API key and user entries of a Cluster that nothing
// needs any longer, and the Revisions to tombstone for the others. An entry
// goes once the last complete Revision does not hold its credential, and no
// Node reports a Revision that does or may still be served one.
func (k *keeper) unheld(cluster string, f *feed, now time.Time) (environment string, free []ending, tombs []tombstone, err error) {
	var u usage
	if verr := k.s.o.Store.View(func(v controlstore.View) { err = u.read(v, cluster, now) }); verr != nil || err != nil {
		return "", nil, nil, errors.Join(verr, err)
	}
	last, ok := k.s.holdings.of(u.last)
	if !ok {
		// The Cluster completed no Rollout yet, before which no Revision can
		// have removed a credential, or the Revision is not read yet.
		return "", nil, nil, nil
	}
	buried := map[controlstore.Digest]struct{}{}
	for i := range f.recs {
		r := &f.recs[i]
		if (r.typ != revocation.TypeAPIKey && r.typ != revocation.TypeBasic) || last.has(r.cred) {
			continue
		}
		held := k.held(u.other, r.cred)
		for _, d := range u.targets {
			c, known := k.s.holdings.of(d)
			if known && !c.has(r.cred) {
				continue
			}
			held = true
			_, shared := u.shared[d]
			if _, ok := buried[d]; known && !shared && !ok && r.typ == revocation.TypeAPIKey {
				buried[d] = struct{}{}
				tombs = append(tombs, tombstone{digest: d, seq: r.seq})
			}
		}
		if !held && now.Sub(time.Unix(0, r.at)) >= credentialAge {
			free = append(free, ending{seq: r.seq, cred: r.cred})
		}
	}
	if len(free) > 0 {
		reported, all, err := k.reported(cluster, now)
		if err != nil {
			return "", nil, nil, err
		}
		free = slices.DeleteFunc(free, func(e ending) bool { return !all || k.held(reported, e.cred) })
	}
	return u.environment, free, tombs, nil
}

// held reports whether one of some Revisions holds a credential, or one's
// credentials are not known.
func (k *keeper) held(revisions map[controlstore.Digest]struct{}, id credential) bool {
	for d := range revisions {
		if c, ok := k.s.holdings.of(d); !ok || c.has(id) {
			return true
		}
	}
	return false
}

// reported returns the Revisions that a Cluster's Nodes report, active or
// as Last-Known-Good; all is false while a Node that may still connect with
// its certificate has not reported.
func (k *keeper) reported(cluster string, now time.Time) (revisions map[controlstore.Digest]struct{}, all bool, err error) {
	var nodes []fleet.Node
	if verr := k.s.o.Store.View(func(v controlstore.View) {
		nodes, err = fleet.List[fleet.Node](v, fleet.BucketNodes, "")
	}); verr != nil || err != nil {
		return nil, false, errors.Join(verr, err)
	}
	live := k.s.o.Live()
	revisions, all = map[controlstore.Digest]struct{}{}, true
	for i := range nodes {
		n := &nodes[i]
		if n.Cluster != cluster || !n.RevokedAt.IsZero() || !n.NotAfter.After(now) {
			continue
		}
		if live == nil {
			return nil, false, nil
		}
		status, ok := live.Node(n.ID)
		if !ok {
			return nil, false, nil
		}
		for _, d := range []controlstore.Digest{status.ActiveDigest, status.LKGDigest} {
			if !d.IsZero() {
				revisions[d] = struct{}{}
			}
		}
	}
	return revisions, all, nil
}

// usage is which Revisions the Control Store lets a Cluster's Nodes be
// served.
type usage struct {
	environment string
	// last is the Revision of the Cluster's last complete Rollout, zero
	// before one.
	last controlstore.Digest
	// targets are its older rollback targets that are recorded and not
	// tombstoned, and shared the Revisions that a Cluster of the
	// Environment uses, which stay targets.
	targets []controlstore.Digest
	shared  map[controlstore.Digest]struct{}
	// other are the Revisions beside the targets that a Rollout, a
	// promotion, or a revert that began before a tombstone may deliver.
	other map[controlstore.Digest]struct{}
}

// read reads a Cluster's usage; last stays zero when the Cluster does not
// exist or has completed no Rollout.
func (u *usage) read(v controlstore.View, cluster string, now time.Time) error {
	c, _, ok, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, cluster)
	if err != nil || !ok {
		return err
	}
	last, ok, err := fleet.LastComplete(v, cluster)
	if err != nil || !ok {
		return err
	}
	u.environment, u.last = c.Spec.Environment, last.Digest
	u.shared, u.other = map[controlstore.Digest]struct{}{}, map[controlstore.Digest]struct{}{}
	recorded := map[controlstore.Digest]struct{}{}
	newer := true
	for _, r := range v.Revisions(u.environment) {
		recorded[r.Digest] = struct{}{}
		if r.Digest == u.last {
			newer = false
		} else if newer {
			u.other[r.Digest] = struct{}{}
		}
	}
	clusters, err := fleet.ClustersOf(v, u.environment)
	if err != nil {
		return err
	}
	for _, c := range clusters {
		used, err := usedBy(v, c.Name)
		if err != nil {
			return err
		}
		for _, d := range used {
			u.shared[d] = struct{}{}
			if c.Name == cluster {
				u.other[d] = struct{}{}
			}
		}
	}
	if err := u.promotions(v); err != nil {
		return err
	}
	targets, err := fleet.RollbackTargets(v, cluster)
	if err != nil {
		return err
	}
	for _, d := range targets {
		if _, ok := recorded[d]; !ok || d == u.last {
			continue // what is not recorded is never delivered again
		}
		t, _, tombstoned, err := fleet.Get[fleet.Tombstone](v, fleet.BucketTombstones, fleet.Key(u.environment, d.String()))
		switch {
		case err != nil:
			return err
		case !tombstoned:
			u.targets = append(u.targets, d)
		case now.Sub(t.At) < tombstoneAge:
			u.other[d] = struct{}{}
		}
	}
	return nil
}

// usedBy returns the Revisions a Cluster completed last, rolls out, would
// roll back to and is delivered.
func usedBy(v controlstore.View, cluster string) ([]controlstore.Digest, error) {
	var out []controlstore.Digest
	last, ok, err := fleet.LastComplete(v, cluster)
	if err != nil {
		return nil, err
	}
	if ok {
		out = append(out, last.Digest)
	}
	active, ok, err := fleet.ActiveRollout(v, cluster)
	if err != nil {
		return nil, err
	}
	if ok {
		out = append(out, active.Digest, active.Previous)
	}
	d, _, ok, err := fleet.DeliveryOf(v, cluster)
	if err != nil {
		return nil, err
	}
	if ok {
		for _, seq := range []uint64{d.Target, d.Base} {
			if a, ok := v.Assignment(cluster, seq); ok {
				out = append(out, a.Digest)
			}
		}
	}
	return slices.DeleteFunc(out, controlstore.Digest.IsZero), nil
}

// promotions adds the Revisions that a promotion of the Environment may
// still deliver: of every one that has not ended, and of the one that
// stopped last unless a newer one ran, since an operator may retry it.
func (u *usage) promotions(v controlstore.View) error {
	all, err := fleet.Promotions(v, func(p fleet.Promotion) bool {
		return p.Kind == fleet.PromotionRevision && p.Environment == u.environment
	})
	if err != nil {
		return err
	}
	superseded := false
	for _, p := range slices.Backward(all) {
		if !p.State.Terminal() || (p.State == fleet.PromotionStopped && !superseded) {
			u.other[p.Digest] = struct{}{}
		}
		switch p.State {
		case fleet.PromotionRunning, fleet.PromotionComplete, fleet.PromotionStopped:
			superseded = true
		default:
		}
	}
	return nil
}
