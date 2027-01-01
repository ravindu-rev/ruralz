// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package raft

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"

	hraft "github.com/hashicorp/raft"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/frame"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// errNoLeaderReachable reports a status request no leader received.
var errNoLeaderReachable = errors.New("controlstore: no leader received the status request")

// serveStatus serves one status-forwarding connection.
func (s *Store) serveStatus(ctx context.Context, pc *controlstore.PeerConn) {
	br := bufio.NewReader(pc)
	w := &limitedWriter{ctx: ctx, w: pc, lim: s.trans.lim.of(pc.Peer.ServerID)}
	for {
		var req controlstore.StatusRequest
		if err := frame.ReadHeader(br, &req); err != nil {
			return
		}
		if err := frame.WriteHeader(w, s.Answer(ctx, pc.Peer, req)); err != nil {
			return
		}
	}
}

// admit is what a replica's report means for Raft's membership: the first
// 8092 connection of a pending member adds it as a non-voter, and a
// non-voter that reached the commit index becomes a voter.
func (s *Store) admit(ctx context.Context, st controlstore.ReplicaStatus) {
	var pending, member, voter bool
	var joinAddr, memberAddr string
	s.machine.View(func(v controlstore.View) {
		var p controlstore.PendingMember
		p, pending = v.PendingMember(st.ServerID)
		joinAddr = p.Address
		for _, m := range v.Members() {
			if m.ServerID == st.ServerID {
				member, voter, memberAddr = true, m.Voter, m.Address
			}
		}
	})
	switch {
	case pending && !member:
		if err := s.wait(ctx, func() hraft.Future {
			return s.r.AddNonvoter(hraft.ServerID(st.ServerID), hraft.ServerAddress(joinAddr), 0, 0)
		}); err != nil {
			s.log.WarnContext(ctx, "add a pending member as a non-voter", slog.String(catalog.KeyError, err.Error()))
		}
	case member && !voter && st.AppliedIndex >= s.r.CommitIndex():
		if err := s.wait(ctx, func() hraft.Future {
			return s.r.AddVoter(hraft.ServerID(st.ServerID), hraft.ServerAddress(memberAddr), 0, 0)
		}); err != nil {
			s.log.WarnContext(ctx, "promote a caught-up non-voter", slog.String(catalog.KeyError, err.Error()))
		}
	}
}

// ownStatus is this replica's status report.
func (s *Store) ownStatus() controlstore.ReplicaStatus {
	st := controlstore.ReplicaStatus{
		ServerID: s.id, Address: s.cfg.Address, BinaryVersion: s.cfg.BinaryVersion,
		AppliedIndex: s.machine.Index(), SnapshotIndex: s.newestSnapshot(),
	}
	if s.cfg.ConfigDigest != nil {
		st.ConfigDigest = s.cfg.ConfigDigest()
	}
	return st
}

// reportLoop reports this replica's status to the leader every
// controlstore.ReportInterval, at start, when the leader changes and after
// each forced snapshot; a report the leader rejects with RZ-CP-021 halts the
// replica. It also retries fetching missing content at the same cadence.
func (s *Store) reportLoop() {
	t := s.clk.NewTimer(controlstore.ReportInterval)
	defer t.Stop()
	signal(s.reportCh)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C():
			t.Reset(controlstore.ReportInterval)
		case <-s.reportCh:
		}
		s.reportOnce()
		signal(s.fetchCh)
	}
}

// reportOnce sends one report.
func (s *Store) reportOnce() {
	if s.haltErr() != nil {
		return
	}
	st := s.ownStatus()
	resp, err := s.askLeader(s.ctx, controlstore.StatusRequest{Kind: controlstore.StatusReplica, Replica: &st})
	if err != nil {
		s.log.DebugContext(s.ctx, "status report not delivered", slog.String(catalog.KeyError, err.Error()))
		return
	}
	if !resp.Accepted && resp.Code == controlstore.CodeFinalize {
		s.haltWith(&controlstore.HaltError{Reason: controlstore.HaltReport, Err: fmt.Errorf("%s: %s", resp.Code, resp.Detail)})
	}
}

// statusTargets returns where a status request may reach the leader: the
// known leader, the configured peers, then the members.
func (s *Store) statusTargets() []string {
	var targets []string
	add := func(a string) {
		if a != "" && a != s.cfg.Address && !slices.Contains(targets, a) {
			targets = append(targets, a)
		}
	}
	_, leader := s.Leader()
	add(leader)
	for _, p := range s.cfg.Peers {
		add(p)
	}
	s.machine.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			add(m.Address)
		}
	})
	return targets
}

// askLeader has the leader answer a status request: this replica while it
// leads, else the first of its targets that answers as the leader. A target
// names the leader it knows, and one that fails may have taken so long that
// another replica leads by now; the leader comes next then.
func (s *Store) askLeader(ctx context.Context, req controlstore.StatusRequest) (controlstore.StatusResponse, error) {
	left := s.statusTargets()
	var asked []string
	var errs []error
	for {
		if s.leadership() != nil {
			return s.Answer(ctx, controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: s.id}, req), nil
		}
		if len(left) == 0 {
			break
		}
		address := left[0]
		left, asked = left[1:], append(asked, address)
		resp, err := s.sendTo(ctx, address, req)
		leader := resp.Leader
		if err != nil {
			errs = append(errs, err)
			_, leader = s.Leader()
		} else if resp.Accepted || resp.Code != "" {
			return resp, nil
		}
		if leader != "" && leader != s.cfg.Address && !slices.Contains(asked, leader) {
			left = append([]string{leader}, slices.DeleteFunc(left, func(a string) bool { return a == leader })...)
		}
	}
	if len(errs) == 0 {
		return controlstore.StatusResponse{}, fmt.Errorf("%w: no leader is known", errNoLeaderReachable)
	}
	return controlstore.StatusResponse{}, fmt.Errorf("%w: %w", errNoLeaderReachable, errors.Join(errs...))
}

// sendTo sends one request to one peer, whose answer has to be there within
// ioTimeout, connecting included: a leader takes no time over a status, and
// a replica whose reports it lacks for a little longer counts as lost.
func (s *Store) sendTo(ctx context.Context, address string, req controlstore.StatusRequest) (controlstore.StatusResponse, error) {
	ctx, cancel := s.trans.patient(ctx)
	defer cancel()
	tc, id, err := s.trans.dial(ctx, address, controlstore.ClassStatus)
	if err != nil {
		return controlstore.StatusResponse{}, err
	}
	defer s.trans.release(tc)
	defer hangUp(ctx, tc)()
	failed := func(err error) (controlstore.StatusResponse, error) {
		return controlstore.StatusResponse{}, fmt.Errorf("controlstore: ask %s: %w", address, reason(ctx, err))
	}
	w := &limitedWriter{ctx: ctx, w: tc, lim: s.trans.lim.of(id.ServerID)}
	if err := frame.WriteHeader(w, req); err != nil {
		return failed(err)
	}
	var resp controlstore.StatusResponse
	if err := frame.ReadHeader(bufio.NewReader(tc), &resp); err != nil {
		return failed(err)
	}
	return resp, nil
}

// SendStatus delivers one status-forwarding request of kind to the
// leader and returns its answer: the class that carries the Control
// Stream's ACK, NACK and heartbeat aggregates from followers to the
// leader, whose StatusHandler serves them. With no leader reachable it is
// RZ-CP-004.
func (s *Store) SendStatus(ctx context.Context, kind string, payload json.RawMessage) (json.RawMessage, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if err := controlstore.ForwardedKind(kind); err != nil {
		return nil, err
	}
	resp, err := s.askLeader(ctx, controlstore.StatusRequest{Kind: kind, Payload: payload})
	if err != nil {
		return nil, controlstore.Errorf(controlstore.ErrNoLeader, "%w", err)
	}
	return resp.Answer()
}

// DialLeader opens a write-forwarding connection to the leader, whose
// ForwardHandler re-authorizes each forwarded write as its original
// principal. A leader that cannot be dialed may have taken so long that
// another replica leads by now, which is dialed then. RZ-CP-004 when no
// leader is known or none can be dialed; ErrInvalid on the leader itself,
// which applies writes directly.
func (s *Store) DialLeader(ctx context.Context) (net.Conn, error) {
	var dialed []string
	var errs []error
	for {
		if err := s.check(); err != nil {
			return nil, err
		}
		if s.leadership() != nil {
			return nil, fmt.Errorf("%w: this replica leads; it forwards nothing", controlstore.ErrInvalid)
		}
		_, leader := s.Leader()
		known := leader != "" && leader != s.cfg.Address
		switch {
		case !known && len(errs) == 0:
			return nil, controlstore.NotLeader("")
		case !known || slices.Contains(dialed, leader):
			return nil, controlstore.Errorf(controlstore.ErrNoLeader, "dial the leader: %w", errors.Join(errs...))
		}
		tc, id, err := s.trans.dial(ctx, leader, controlstore.ClassForward)
		if err == nil {
			return s.trans.forwarding(tc, id.ServerID), nil
		}
		dialed, errs = append(dialed, leader), append(errs, err)
	}
}

// truncateLoop forces a snapshot past each version-advance entry and
// truncates the log behind it, then reports the snapshot (rule 3 of
// "Ruralz Control upgrades").
func (s *Store) truncateLoop() {
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.truncCh:
		}
		if err := s.snapshotAndTruncate(); err != nil && s.ctx.Err() == nil {
			s.log.Error("snapshot past the version-advance entry", slog.String(catalog.KeyError, err.Error()))
			continue
		}
		signal(s.reportCh)
	}
}

// snapshotAndTruncate takes a snapshot keeping no trailing log entries.
func (s *Store) snapshotAndTruncate() error {
	rc := s.r.ReloadableConfig()
	trailing := rc.TrailingLogs
	rc.TrailingLogs = 0
	if err := s.r.ReloadConfig(rc); err != nil {
		return err
	}
	err := s.wait(s.ctx, func() hraft.Future { return s.r.Snapshot() })
	rc.TrailingLogs = trailing
	if rerr := s.r.ReloadConfig(rc); err == nil {
		err = rerr
	}
	if errors.Is(err, hraft.ErrNothingNewToSnapshot) {
		return nil
	}
	return err
}
