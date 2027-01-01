// Copyright 2027 Revington
// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/telemetry/catalog"
)

// withMember returns ms with m, in place of the member of its server ID where
// there is one, or nil when ms has m already.
func withMember(ms []controlstore.Member, m controlstore.Member) []controlstore.Member {
	i := slices.IndexFunc(ms, func(o controlstore.Member) bool { return o.ServerID == m.ServerID })
	switch {
	case i < 0:
		return append(slices.Clone(ms), m)
	case ms[i] == m:
		return nil
	default:
		out := slices.Clone(ms)
		out[i] = m
		return out
	}
}

// admit makes the replica of a status report a member of the deployment: it
// needs no join, as the database's credentials and the key-encryption key let
// it in. A binary whose reports the leader refuses becomes none.
func (s *Store) admit(ctx context.Context, st controlstore.ReplicaStatus) {
	if s.Refusal(st.BinaryVersion) != "" {
		return
	}
	if _, _, err := net.SplitHostPort(st.Address); err != nil {
		s.log.WarnContext(ctx, "a replica reports no address", slog.String(catalog.KeyServerID, string(st.ServerID)), slog.String(catalog.KeyError, err.Error()))
		return
	}
	if err := s.addMember(ctx, member(st.ServerID, st.Address)); err != nil {
		s.log.WarnContext(ctx, "add a replica to the deployment", slog.String(catalog.KeyServerID, string(st.ServerID)), slog.String(catalog.KeyError, err.Error()))
	}
}

// member returns the replica id at address as the list of members holds it.
func member(id controlstore.ServerID, address string) controlstore.Member {
	return controlstore.Member{ServerID: id, Address: address, Voter: true}
}

// joining returns the entries that make m a member, or note its new address:
// the list of members, and the audit entry of that. Whoever adds a member
// writes all of them in one transaction, so none gets in without the entry. It
// returns none for a member that is at this address already, and for a replica
// that was removed.
//
// The replica that begins a deployment joins nobody, so it alone leaves no
// audit entry, as under the raft driver.
func (s *Store) joining(m controlstore.Member) ([]part, error) {
	var before, after []controlstore.Member
	s.machine.View(func(v controlstore.View) {
		if before = v.Members(); !v.Revoked(m.ServerID) {
			after = withMember(before, m)
		}
	})
	if after == nil {
		return nil, nil
	}
	data, err := encodeMembers(after)
	if err != nil {
		return nil, err
	}
	parts := []part{{kind: kindMembers, data: data}}
	if len(before) == 0 || s.cfg.JoinAudit == nil {
		return parts, nil
	}
	audit, err := s.cfg.JoinAudit(m)
	if err != nil {
		return nil, fmt.Errorf("the audit entry of replica %s: %w", m.ServerID, err)
	}
	ops := []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{audit}}}
	if data, err = s.machine.Prepare(controlstore.Proposal{Ops: ops}, s.clk.Now()); err != nil {
		return nil, err
	}
	return append(parts, part{kind: kindCommand, data: data}), nil
}

// addMember commits that m is a member, unless it is one already.
func (s *Store) addMember(ctx context.Context, m controlstore.Member) error {
	s.members.Lock()
	defer s.members.Unlock()
	t := s.leadership()
	if t == nil {
		return s.notLeader()
	}
	parts, err := s.joining(m)
	if err != nil || len(parts) == 0 {
		return err
	}
	_, err = s.submit(ctx, &proposal{term: t, parts: parts, done: make(chan answer, 1)})
	return err
}

// removed returns the halt of a replica that was removed from the deployment,
// or nil.
func (s *Store) removed() error {
	var revoked bool
	s.machine.View(func(v controlstore.View) { revoked = v.Revoked(s.id) })
	if !revoked {
		return nil
	}
	return &controlstore.HaltError{
		Reason: controlstore.HaltRemoved,
		Err:    fmt.Errorf("server %s was removed from the deployment; a replica that is to take its place starts with an empty data directory", s.id),
	}
}

// RemoveVoter removes a replica and revokes its server ID, in one transaction
// that also commits audit, so the replica halts and its data directory never
// serves again (docs/architecture/04-control-plane-and-gitops.md "Removing a
// voter"). It is refused with RZ-CP-019 when id leads. The replicas form no
// quorum, as the database holds the log, so the ones left are never too few.
func (s *Store) RemoveVoter(ctx context.Context, id controlstore.ServerID, audit []byte) error {
	if err := s.check(); err != nil {
		return err
	}
	if err := id.Validate(); err != nil {
		return err
	}
	if err := s.checkLeader(); err != nil {
		return err
	}
	if id == s.id {
		return controlstore.Errorf(controlstore.ErrRemoveRefused, "server %s is the leader; transfer leadership first", id)
	}
	ops := []controlstore.Op{controlstore.RevokePeer{ServerID: id}}
	if len(audit) > 0 {
		ops = append(ops, controlstore.AppendAudit{Entries: [][]byte{audit}})
	}
	s.members.Lock()
	defer s.members.Unlock()
	t := s.leadership()
	if t == nil {
		return s.notLeader()
	}
	var members []controlstore.Member
	var pending bool
	s.machine.View(func(v controlstore.View) {
		members = v.Members()
		_, pending = v.PendingMember(id)
	})
	left := slices.DeleteFunc(slices.Clone(members), func(m controlstore.Member) bool { return m.ServerID == id })
	if len(left) == len(members) && !pending {
		return fmt.Errorf("%w: server %s is not a member", controlstore.ErrNotFound, id)
	}
	p := &proposal{term: t, done: make(chan answer, 1)}
	if len(left) < len(members) {
		data, err := encodeMembers(left)
		if err != nil {
			return err
		}
		p.parts = append(p.parts, part{kind: kindMembers, data: data})
	}
	data, err := s.machine.Prepare(controlstore.Proposal{Ops: ops}, s.clk.Now())
	if err != nil {
		return err
	}
	p.parts = append(p.parts, part{kind: kindCommand, data: data})
	_, err = s.submit(ctx, p)
	return err
}
