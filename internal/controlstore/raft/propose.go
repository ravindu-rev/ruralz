// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"context"
	"errors"
	"fmt"

	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// Propose writes the proposal's content to a replica quorum, then commits
// its ops as one entry. Only client ops pass.
func (s *Store) Propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if err := s.check(); err != nil {
		return controlstore.Result{}, err
	}
	if err := p.CheckClientOps(); err != nil {
		return controlstore.Result{}, err
	}
	return s.propose(ctx, p)
}

// propose commits ops after the Barrier of this replica's leadership,
// writing their content to a quorum first. A digest an op references is
// either in the proposal, so it reaches the quorum now, or already
// referenced, so it reached one before.
func (s *Store) propose(ctx context.Context, p controlstore.Proposal) (controlstore.Result, error) {
	if err := s.check(); err != nil {
		return controlstore.Result{}, err
	}
	if err := s.checkLeader(); err != nil {
		return controlstore.Result{}, err
	}
	data, err := s.machine.Prepare(p, s.clk.Now())
	if err != nil {
		return controlstore.Result{}, err
	}
	if len(p.Content) > 0 {
		if err := s.putQuorum(ctx, p.Content); err != nil {
			return controlstore.Result{}, err
		}
	}
	var f hraft.ApplyFuture
	if err := s.wait(ctx, func() hraft.Future { f = s.r.Apply(data, 0); return f }); err != nil {
		if ctx.Err() != nil {
			return controlstore.Result{}, ctx.Err()
		}
		if errors.Is(err, hraft.ErrNotLeader) || errors.Is(err, hraft.ErrLeadershipLost) ||
			errors.Is(err, hraft.ErrLeadershipTransferInProgress) || errors.Is(err, hraft.ErrRaftShutdown) {
			return controlstore.Result{}, controlstore.Errorf(controlstore.ErrNoLeader, "the entry did not commit under this leader: %w", err)
		}
		return controlstore.Result{}, fmt.Errorf("controlstore: apply: %w", err)
	}
	resp, ok := f.Response().(*applyResponse)
	if !ok {
		return controlstore.Result{}, fmt.Errorf("controlstore: apply returned %T", f.Response())
	}
	return controlstore.Outcome(resp.res, resp.err)
}
