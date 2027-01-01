// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package revocation

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/internal/revocation"
	"github.com/ravindu-rev/ruralz/internal/signed"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// feed is a replica's copy of one Cluster's feed. Once stored it never
// changes: a write of the feed makes another one, which may go on in the
// same arrays behind the end of this one.
type feed struct {
	head headRecord
	// index is the head record's modify index.
	index uint64
	// recs are the entries in order of sequence, and envs their signed
	// forms, at the same positions.
	recs []rec
	envs []signed.Envelope
	// mark is the newest high-water mark that names no sequence the copy
	// lacks.
	mark mark
	// signers counts the entries each online key signed.
	signers map[string]int
	// credentials are the API keys and auth.basic users that are revoked,
	// in order of sequence, and coverage what Covering worked out from them.
	credentials []revoked
	coverage    *coverage
	// err says why the feed cannot be used, nil when it can.
	err error
}

// revoked is a revoked credential that a Revision may hold.
type revoked struct {
	id  credential
	seq uint64
}

// since returns the signed entries after seq.
func (f *feed) since(seq uint64) []signed.Envelope {
	if seq >= f.head.Sequence {
		// A Node ahead of this replica's copy lacks nothing that the copy
		// could give it.
		return nil
	}
	if seq < f.head.Horizon {
		return slices.Clip(f.envs)
	}
	i := sort.Search(len(f.recs), func(i int) bool { return f.recs[i].through > seq })
	return slices.Clip(f.envs[i:])
}

// find returns the position of the entry at a sequence.
func (f *feed) find(seq uint64) (int, bool) {
	return slices.BinarySearchFunc(f.recs, seq, func(r rec, seq uint64) int { return cmp.Compare(r.seq, seq) })
}

// match returns the position of the newest entry that revokes a
// credential at now.
func (f *feed) match(id credential, now int64) (int, bool) {
	for i := len(f.recs) - 1; i >= 0; i-- {
		if r := &f.recs[i]; r.cred == id && r.live(now) {
			return i, true
		}
	}
	return 0, false
}

// count returns how many entries refuse something at now, and how many of
// them are key entries.
func (f *feed) count(now int64) (live, keys int) {
	for i := range f.recs {
		if r := &f.recs[i]; r.live(now) {
			live++
			if r.typ == revocation.TypeKey {
				keys++
			}
		}
	}
	return live, keys
}

// item returns the item of the entry at position i, which was read when the
// copy was made.
func (f *feed) item(i int) revocation.Item {
	_, it, _, _, _ := openRecord(f.recs[i].value)
	return it
}

// reading is what a sync read of one feed inside a View.
type reading struct {
	head  headRecord
	index uint64
	// records are every record of the feed when whole is set, else those
	// behind the copy's last sequence.
	whole   bool
	records []controlstore.Record
	err     error
}

// read reads a feed whose head record is not the one the copy f was made
// from; f is nil without a copy.
func read(v controlstore.View, r controlstore.Record, f *feed) reading {
	out := reading{index: r.ModifyIndex}
	if err := json.Unmarshal(r.Value, &out.head); err != nil {
		out.err = fmt.Errorf("the head: %w", err)
		return out
	}
	h := &out.head
	if h.Cluster != r.Key {
		out.err = fmt.Errorf("the head is cluster %q's", h.Cluster)
		return out
	}
	if out.whole = f == nil || f.err != nil || f.head.Generation != h.Generation || f.head.Rewrites != h.Rewrites || f.head.Sequence > h.Sequence; out.whole {
		v.Records(bucketEntries, entryPrefix(h.Cluster, h.Generation), func(e controlstore.Record) bool {
			out.records = append(out.records, e)
			return true
		})
		return out
	}
	// Without a rewrite the feed only grew, by an entry a sequence.
	for seq := f.head.Sequence + 1; seq <= h.Sequence; seq++ {
		e, ok := v.Record(bucketEntries, entryKey(h.Cluster, h.Generation, seq))
		if !ok {
			out.err = fmt.Errorf("sequence %d has no record", seq)
			return out
		}
		out.records = append(out.records, e)
	}
	return out
}

// sync brings the copy up to the committed state. A feed leaves the copy when its
// head does, as on a regional relay that serves the Cluster no more.
func (s *Service) sync(ctx context.Context) error {
	s.syncMu.Lock()
	defer s.syncMu.Unlock()
	old := *s.feeds.Load()
	rs := map[string]reading{}
	var gone map[string]*feed
	if err := s.o.Store.View(func(v controlstore.View) {
		gone = maps.Clone(old)
		v.Records(bucketFeeds, "", func(r controlstore.Record) bool {
			delete(gone, r.Key)
			if f := old[r.Key]; f == nil || f.index != r.ModifyIndex {
				rs[r.Key] = read(v, r, f)
			}
			return true
		})
	}); err != nil {
		return fmt.Errorf("revocation: %w", err)
	}
	if len(rs) == 0 && len(gone) == 0 && s.loaded.Load() {
		return nil
	}
	next := maps.Clone(old)
	for cluster := range gone {
		delete(next, cluster)
		delete(s.known, cluster)
	}
	for cluster, r := range rs {
		f := old[cluster].next(r)
		if m, ok := s.known[cluster]; ok && f.err == nil && f.takes(m) {
			f.mark = m
		}
		if f.err != nil {
			s.log.ErrorContext(ctx, "a revocation feed cannot be read; its entries are not delivered",
				slog.String(catalog.KeyCluster, cluster), slog.String(catalog.KeyError, f.err.Error()))
		}
		next[cluster] = f
	}
	s.feeds.Store(&next)
	s.loaded.Store(true)
	s.notify()
	return nil
}

// next returns the copy after what a sync read of the feed; f is nil for
// the first one. An entry whose record did not change is taken over.
func (f *feed) next(r reading) *feed {
	out := &feed{head: r.head, index: r.index, err: r.err, signers: map[string]int{}, coverage: newCoverage()}
	if out.err != nil {
		return out
	}
	if out.mark, out.err = readMark(r.head.Mark); out.err != nil {
		out.err = fmt.Errorf("the high-water mark: %w", out.err)
		return out
	}
	if r.whole {
		out.recs, out.envs = make([]rec, 0, len(r.records)), make([]signed.Envelope, 0, len(r.records))
	} else {
		// The arrays go on behind f's end, which no reader of f looks at.
		// Only the newest copy is ever carried on, so no two copies write
		// the same place.
		out.recs, out.envs, out.credentials = f.recs, f.envs, f.credentials
		maps.Copy(out.signers, f.signers)
	}
	ids := map[string]string{} // one string for each key ID
	for _, record := range r.records {
		c, env, ok := f.held(record, r.head.Generation)
		if !ok {
			if c, env, out.err = readRecord(record, &r.head); out.err != nil {
				return out
			}
			if id, ok := ids[env.KeyID]; ok {
				env.KeyID = id
			} else {
				ids[env.KeyID] = env.KeyID
			}
		}
		after := uint64(0)
		if n := len(out.recs); n > 0 {
			after = out.recs[n-1].through
		}
		if c.seq != after+1 {
			out.err = fmt.Errorf("sequence %d follows sequence %d", c.seq, after)
			return out
		}
		out.recs, out.envs = append(out.recs, c), append(out.envs, env)
		out.signers[env.KeyID]++
		if c.typ == revocation.TypeAPIKey || c.typ == revocation.TypeBasic {
			out.credentials = append(out.credentials, revoked{id: c.cred, seq: c.seq})
		}
	}
	if n := len(out.recs); n == 0 || out.recs[n-1].through != r.head.Sequence {
		out.err = fmt.Errorf("the entries do not end at sequence %d", r.head.Sequence)
	}
	return out
}

// held returns the copy's entry of a record that has not changed.
func (f *feed) held(r controlstore.Record, generation uint64) (rec, signed.Envelope, bool) {
	if f == nil || f.err != nil || f.head.Generation != generation {
		return rec{}, signed.Envelope{}, false
	}
	i, ok := f.find(sequenceOf(r.Key))
	if !ok || f.recs[i].index != r.ModifyIndex {
		return rec{}, signed.Envelope{}, false
	}
	return f.recs[i], f.envs[i], true
}

// follow is a step of Run that keeps the copy current.
func (s *Service) follow(ctx context.Context) bool {
	if err := s.sync(ctx); err != nil && ctx.Err() == nil {
		s.log.WarnContext(ctx, "the revocation feeds cannot be read", slog.String(catalog.KeyError, err.Error()))
	}
	return false
}

// ready returns RZ-CP-020 until this replica has read the feeds.
func (s *Service) ready() error {
	if !s.loaded.Load() {
		return errcode.Errorf(CodeUnavailable, "this replica has not read the revocation entries yet")
	}
	return nil
}

// feedOf returns the copy of a Cluster's feed, nil when the Cluster has
// none, or RZ-CP-020.
func (s *Service) feedOf(cluster string) (*feed, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	f := (*s.feeds.Load())[cluster]
	if f != nil && f.err != nil {
		return nil, errcode.Errorf(CodeUnavailable, "the revocation entries of Cluster %s cannot be read: %v", cluster, f.err)
	}
	return f, nil
}
