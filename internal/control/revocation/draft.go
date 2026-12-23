// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/keys"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// writeAttempts is how often a write is computed again after another one
// changed the feed under it.
const writeAttempts = 3

// Budgets of one proposal, which stays under the 1 MiB of a Raft entry.
const (
	// maxOps bounds the encoded ops on entry records. The head, its mark,
	// the audit entries and one op beyond the bound take the rest.
	maxOps = 800 << 10
	// opOverhead is what an op's JSON adds to its key and value.
	opOverhead = 160
)

// draft is one write of a Cluster's feed: entries it adds and runs it
// collects, which commit together with the head, the mark signed for them
// and their audit entries.
type draft struct {
	s *Service
	// f is the copy the draft is computed from, nil for a Cluster without a
	// feed, whose first records the draft holds.
	f      *feed
	signer signed.Signer
	at     time.Time
	// head is the head as the draft leaves it.
	head headRecord
	ops  []controlstore.Op
	size int
	// audits are the encoded audit entries.
	audits [][]byte
	// live and keys count the entries that refuse something once the draft
	// is committed, and the key entries among them.
	live, keys int
	// moved is set once the last sequence changed, so a mark is due,
	// rewritten once an entry record of the generation was replaced, and
	// touched once the head changed in another way.
	moved, rewritten, touched bool
}

// update computes and commits one write of a Cluster's feed: fill adds what
// the feed, as this replica last read it, still needs. Writes of a replica
// follow each other, and one that another leader's write overtook is
// computed again. A fill that adds nothing commits nothing.
func (s *Service) update(ctx context.Context, cluster string, fill func(ctx context.Context, d *draft) error) error {
	select {
	case s.writing <- struct{}{}:
		defer func() { <-s.writing }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for attempt := 1; ; attempt++ {
		d, err := s.draft(ctx, cluster)
		if err != nil {
			return err
		}
		if err := fill(ctx, d); err != nil {
			return err
		}
		if len(d.ops) == 0 && !d.touched {
			return nil
		}
		err = d.commit(ctx)
		if errors.Is(err, controlstore.ErrRejected) && attempt < writeAttempts {
			continue
		}
		return err
	}
}

// draft returns an empty write of a Cluster's feed. That of a Cluster
// without one begins the feed: a collected run stands for every sequence up
// to the storeEpoch in milliseconds.
func (s *Service) draft(ctx context.Context, cluster string) (*draft, error) {
	if err := s.sync(ctx); err != nil {
		return nil, err
	}
	f, err := s.feedOf(cluster)
	if err != nil {
		return nil, err
	}
	signer, err := s.o.Signer()
	if err != nil {
		return nil, err
	}
	d := &draft{s: s, f: f, signer: signer, at: s.o.Clock.Now().UTC()}
	if f != nil {
		d.head = f.head
		d.live, d.keys = f.count(d.at.UnixNano())
		return d, nil
	}
	epoch, err := s.epoch()
	if err != nil {
		return nil, err
	}
	d.head = headRecord{Cluster: cluster, Epoch: epoch, Generation: 1}
	return d, d.begin(ctx, sequenceBase(epoch))
}

// epoch returns the current storeEpoch, or RZ-CP-014 before an anchor set
// opened one: without it no Node trusts anything signed here.
func (s *Service) epoch() (uint64, error) {
	var epoch uint64
	if err := s.o.Store.View(func(v controlstore.View) { epoch = v.Epoch() }); err != nil {
		return 0, fmt.Errorf("revocation: %w", err)
	}
	if epoch == 0 {
		return 0, errcode.Errorf(keys.CodeKeyUnavailable, "no anchor set was accepted yet")
	}
	return epoch, nil
}

// sequenceBase returns the sequence after which a feed of a storeEpoch
// begins: the epoch in Unix milliseconds. No feed gains an entry every
// millisecond, so it lies past every sequence of an earlier epoch.
func sequenceBase(epoch uint64) uint64 { return epoch / uint64(time.Millisecond) }

// self is the actor of what the leader does by itself.
func (s *Service) self() access.Who {
	return access.Who{Actor: audit.Actor{Kind: audit.ActorSystem, Name: s.o.ServerID}}
}

// begin adds, at the next sequence, the collected run up to through that
// makes every Node before it take the whole feed.
func (d *draft) begin(ctx context.Context, through uint64) error {
	seq := d.head.Sequence + 1
	through = max(through, seq)
	if err := d.write(ctx, seq, revocation.Item{Type: revocation.TypeCollected, Through: through}, "", d.s.self().Actor); err != nil {
		return err
	}
	d.head.Sequence, d.head.Horizon, d.moved = through, through, true
	return nil
}

// append adds an entry at the feed's next sequence, which it returns.
func (d *draft) append(ctx context.Context, i revocation.Item, reason string, by audit.Actor) (uint64, error) {
	seq := d.head.Sequence + 1
	if err := d.write(ctx, seq, i, reason, by); err != nil {
		return 0, err
	}
	d.head.Sequence, d.moved = seq, true
	if !i.Type.Housekeeping() {
		d.live++
		if i.Type == revocation.TypeKey {
			d.keys++
		}
	}
	return seq, nil
}

// write signs an item and puts it at a sequence of the draft's generation.
func (d *draft) write(ctx context.Context, seq uint64, i revocation.Item, reason string, by audit.Actor) error {
	item, err := json.Marshal(i)
	if err != nil {
		return err
	}
	env, err := signed.Sign(ctx, d.signer, d.content(seq, item))
	if err != nil {
		return signingFailed(err)
	}
	return d.put(seq, entryRecord{Entry: env, Reason: reason, At: d.at, By: by})
}

// content returns the signed content of an item at a sequence.
func (d *draft) content(seq uint64, item json.RawMessage) signed.RevocationEntry {
	return signed.RevocationEntry{Cluster: d.head.Cluster, StoreEpoch: signed.TimeOf(d.head.Epoch), Sequence: seq, Item: item}
}

// put adds the write of an entry record to the draft's generation.
func (d *draft) put(seq uint64, e entryRecord) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	key := entryKey(d.head.Cluster, d.head.Generation, seq)
	d.ops = append(d.ops, controlstore.Put{Bucket: bucketEntries, Key: key, Value: b})
	d.size += putSize(key, b)
	return nil
}

// putSize is about what the write of a record takes of a proposal, in which
// a value is base64.
func putSize(key string, value []byte) int { return len(key) + len(value)*4/3 + opOverhead }

// remove adds the deletion of an entry record.
func (d *draft) remove(key string) {
	d.ops = append(d.ops, controlstore.Delete{Bucket: bucketEntries, Key: key})
	d.size += len(key) + opOverhead
}

// full reports whether the proposal has no room for another op.
func (d *draft) full() bool { return d.size >= d.s.maxOps }

// span is a run of neighboring entries of a copy, by position.
type span struct{ first, last int }

// spans joins positions in ascending order into runs of neighbors.
func spans(positions []int) []span {
	var out []span
	for _, i := range positions {
		if n := len(out); n > 0 && out[n-1].last == i-1 {
			out[n-1].last = i
		} else {
			out = append(out, span{first: i, last: i})
		}
	}
	return out
}

// cover replaces a run of the copy's entries by one collected item at the
// first one's sequence, and returns the last position it reached: the
// proposal may have no room for the whole run. A Node that has not seen a
// removed item among them could no longer learn what it ended, so the
// horizon moves past that one.
func (d *draft) cover(ctx context.Context, r span) (int, error) {
	first := d.f.recs[r.first].seq
	last := min(r.last, r.first+max(0, d.s.maxOps-d.size)/(len(entryKey(d.head.Cluster, d.head.Generation, first))+opOverhead))
	run := revocation.Item{Type: revocation.TypeCollected, Through: d.f.recs[last].through}
	if err := d.write(ctx, first, run, "", d.s.self().Actor); err != nil {
		return 0, err
	}
	now := d.at.UnixNano()
	for i := r.first; i <= last; i++ {
		c := &d.f.recs[i]
		if i > r.first {
			d.remove(entryKey(d.head.Cluster, d.head.Generation, c.seq))
		}
		if c.typ == revocation.TypeRemoved {
			d.head.Horizon = max(d.head.Horizon, c.seq)
		}
		if c.live(now) {
			d.live--
			if c.typ == revocation.TypeKey {
				d.keys--
			}
		}
	}
	d.rewritten = true
	return last, nil
}

// audit adds an audit entry.
func (d *draft) audit(who access.Who, action, target string, digests ...string) error {
	b, err := audit.Entry{
		Time: d.at, Actor: who.Actor, Role: who.Role, Action: action, Target: target, Digests: digests, Source: who.Source, Result: audit.ResultSuccess,
	}.Encode()
	if err != nil {
		return err
	}
	d.audits = append(d.audits, b)
	d.size += len(b)*4/3 + 8
	return nil
}

// commit proposes the draft and brings the copy up to it.
func (d *draft) commit(ctx context.Context) error {
	if d.rewritten {
		d.head.Rewrites++
	}
	var index uint64
	if d.f != nil {
		index = d.f.index
	}
	if d.moved {
		env, err := signed.Sign(ctx, d.signer, d.s.markOf(d.head, d.f))
		if err != nil {
			return signingFailed(err)
		}
		d.head.Mark = env
	}
	head, err := fleet.Put(bucketFeeds, d.head.Cluster, d.head, fleet.Unchanged(index))
	if err != nil {
		return err
	}
	ops := append([]controlstore.Op{head}, d.ops...)
	if len(d.audits) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: d.audits})
	}
	if _, err := d.s.o.Store.Propose(ctx, controlstore.Proposal{Ops: ops}); err != nil {
		return err
	}
	return d.s.sync(ctx)
}
