// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// errNoLeaderReachable reports a status request no leader received.
var errNoLeaderReachable = errors.New("controlstore: no leader received the status request")

// ownStatus is this replica's status report.
func (s *Store) ownStatus() controlstore.ReplicaStatus {
	st := controlstore.ReplicaStatus{
		ServerID: s.id, Address: s.cfg.Address, BinaryVersion: s.cfg.BinaryVersion,
		AppliedIndex: s.machine.Index(), SnapshotIndex: s.newest.Load(),
	}
	if s.cfg.ConfigDigest != nil {
		st.ConfigDigest = s.cfg.ConfigDigest()
	}
	return st
}

// reportLoop reports this replica's status to the leader every
// controlstore.ReportInterval, once it read the log, when the leader changes and
// when the database has a new snapshot; a report the leader rejects with
// RZ-CP-021 halts the replica. The first one has the leader take a new replica
// in. The loop also retries fetching missing content at the same cadence.
func (s *Store) reportLoop() {
	select {
	case <-s.read:
	case <-s.stopped:
		return
	}
	t := s.clk.NewTimer(controlstore.ReportInterval)
	defer t.Stop()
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

// otherLeader returns the leader, unless its process is among tried. When
// that leaves none, the database is asked first: another replica may lead by
// now, or this one.
func (s *Store) otherLeader(ctx context.Context, tried []string) (leaseRow, bool) {
	l, known := s.leaderRow()
	if !known || slices.Contains(tried, l.Process) {
		s.refresh(ctx)
		s.awaitElection(ctx)
		l, known = s.leaderRow()
	}
	return l, known && !slices.Contains(tried, l.Process)
}

// askLeader has the leader answer a status request: this replica while it
// leads, else the process that holds the lease. One that does not answer may
// have taken so long that another one leads by now, which is asked then.
func (s *Store) askLeader(ctx context.Context, req controlstore.StatusRequest) (controlstore.StatusResponse, error) {
	var asked []string
	var errs []error
	for {
		l, known := s.otherLeader(ctx, asked)
		if s.leadership() != nil {
			return s.Answer(ctx, controlstore.PeerIdentity{Role: controlstore.RoleReplica, ServerID: s.id}, req), nil
		}
		if !known || l.Process == s.process {
			break
		}
		asked = append(asked, l.Process)
		resp, err := s.office.ask(ctx, l, req)
		if err == nil {
			if resp.Accepted || resp.Code != "" {
				return resp, nil
			}
			err = errors.New(resp.Detail)
		}
		errs = append(errs, fmt.Errorf("controlstore: ask %s: %w", l.Address, err))
	}
	if len(errs) == 0 {
		return controlstore.StatusResponse{}, fmt.Errorf("%w: no leader is known", errNoLeaderReachable)
	}
	return controlstore.StatusResponse{}, fmt.Errorf("%w: %w", errNoLeaderReachable, errors.Join(errs...))
}

// SendStatus delivers one status-forwarding request of kind to the leader and
// returns its answer. With no leader reachable it is RZ-CP-004.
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
// ForwardHandler re-authorizes each forwarded write as its original principal.
// A leader that does not let it in may have taken so long that another replica
// leads by now, which is dialed then. RZ-CP-004 when no leader is known or none
// answers; ErrInvalid on the leader itself, which applies writes directly.
func (s *Store) DialLeader(ctx context.Context) (net.Conn, error) {
	var dialed []string
	var errs []error
	for {
		if err := s.check(); err != nil {
			return nil, err
		}
		l, known := s.otherLeader(ctx, dialed)
		switch {
		case s.leadership() != nil:
			return nil, fmt.Errorf("%w: this replica leads; it forwards nothing", controlstore.ErrInvalid)
		case known && l.Process != s.process:
		case len(errs) == 0:
			return nil, controlstore.NotLeader("")
		default:
			return nil, controlstore.Errorf(controlstore.ErrNoLeader, "dial the leader: %w", errors.Join(errs...))
		}
		conn, err := s.office.dial(ctx, l)
		if err == nil {
			return conn, nil
		}
		dialed, errs = append(dialed, l.Process), append(errs, fmt.Errorf("%s: %w", l.Address, err))
	}
}
