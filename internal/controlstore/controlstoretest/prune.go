// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package controlstoretest

import (
	"context"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// PruneRevisions deletes the Revisions beyond the newest
// controlstore.RevisionsKept of each Environment that no accepted
// assignment or promotion names and keep does not hold, one entry each, as
// the Raft store does, and releases the content nothing references any
// longer.
func (s *Store) PruneRevisions(_ context.Context, keep func(environment string, d controlstore.Digest) bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.leading {
		return 0, controlstore.Errorf(controlstore.ErrNoLeader, "this replica does not lead")
	}
	var ops []controlstore.DeleteRevision
	var version controlstore.Version
	s.m.View(func(v controlstore.View) {
		version, _ = v.Version()
		for _, env := range v.Environments() {
			revs := v.Revisions(env)
			for i := controlstore.RevisionsKept; i < len(revs); i++ {
				if d := revs[i].Digest; !v.RevisionInUse(env, d) && (keep == nil || !keep(env, d)) {
					ops = append(ops, controlstore.DeleteRevision{Environment: env, Digest: d})
				}
			}
		}
	})
	for i, op := range ops {
		res, err := s.apply([]controlstore.Op{op}, version)
		if err != nil {
			return i, err
		}
		if res.Rejected != nil {
			return i, fmt.Errorf("%w: %w", controlstore.ErrRejected, res.Rejected)
		}
		for _, d := range res.Released {
			delete(s.content, d)
		}
	}
	return len(ops), nil
}
