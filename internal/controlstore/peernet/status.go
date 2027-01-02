// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package peernet

import (
	"bufio"
	"context"
	"fmt"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
)

// Ask sends one status request to the replica at address, whose answer has to
// be there within SilenceLimit, connecting included: a leader takes no time
// over a status, and a process whose reports it lacks for a little longer
// counts as lost.
func (n *Net) Ask(ctx context.Context, address string, req controlstore.StatusRequest) (controlstore.StatusResponse, error) {
	ctx, cancel := n.Patient(ctx)
	defer cancel()
	tc, id, err := n.dial(ctx, address, controlstore.ClassStatus)
	if err != nil {
		return controlstore.StatusResponse{}, err
	}
	defer n.release(tc)
	defer hangUp(ctx, tc)()
	failed := func(err error) (controlstore.StatusResponse, error) {
		return controlstore.StatusResponse{}, fmt.Errorf("controlstore: ask %s: %w", address, reason(ctx, err))
	}
	if err := frame.WriteHeader(&budgetWriter{ctx: ctx, w: tc, budget: n.budgets.of(id.ServerID)}, req); err != nil {
		return failed(err)
	}
	var resp controlstore.StatusResponse
	if err := frame.ReadHeader(bufio.NewReader(tc), &resp); err != nil {
		return failed(err)
	}
	return resp, nil
}

// ServeStatus answers the requests of one connection of the status class, one
// after another, until the peer ends it.
func ServeStatus(ctx context.Context, pc *controlstore.PeerConn,
	answer func(ctx context.Context, from controlstore.PeerIdentity, req controlstore.StatusRequest) controlstore.StatusResponse,
) {
	br := bufio.NewReader(pc)
	for {
		var req controlstore.StatusRequest
		if err := frame.ReadHeader(br, &req); err != nil {
			return
		}
		if err := frame.WriteHeader(pc, answer(ctx, pc.Peer, req)); err != nil {
			return
		}
	}
}
