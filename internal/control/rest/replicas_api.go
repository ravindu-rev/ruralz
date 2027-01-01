// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// replicasResource is the replicas of the Control Store.
func replicasResource() resource {
	return resource{
		operations: []Operation{
			{Name: "replicas.list", Method: http.MethodGet, Path: "/api/v1/replicas", Role: access.RoleAdmin, Placing: Leader},
			{Name: "replicas.create", Method: http.MethodPost, Path: "/api/v1/replicas", Role: access.RoleAdmin, Placing: Leader, Bootstrap: true},
			{Name: "replicas.delete", Method: http.MethodDelete, Path: "/api/v1/replicas/{serverId}", Role: access.RoleAdmin, StepUp: true, Placing: Leader, TokenStepUp: true},
			{Name: "replicas.transfer", Method: http.MethodPost, Path: "/api/v1/replicas/{serverId}/transfer", Role: access.RoleAdmin, Placing: Leader},
			{Name: "replicas.health", Method: http.MethodGet, Path: "/api/v1/replicas/health", Role: access.RoleViewer, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"replicas.list": s.listReplicas, "replicas.create": s.createJoinToken, "replicas.delete": s.removeReplica,
				"replicas.transfer": s.transferLeadership, "replicas.health": s.replicaHealth,
			}
		},
	}
}

// controlStoreResource is the Control Store's version, upgrade state and
// restore hold.
func controlStoreResource() resource {
	return resource{
		operations: []Operation{
			{Name: "control-store.get", Method: http.MethodGet, Path: "/api/v1/control-store", Role: access.RoleAdmin, Placing: Leader},
			{Name: "control-store.finalize", Method: http.MethodPost, Path: "/api/v1/control-store/finalize", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
			{Name: "control-store.confirm", Method: http.MethodPost, Path: "/api/v1/control-store/confirm", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"control-store.get": s.getControlStore, "control-store.finalize": s.finalize, "control-store.confirm": s.confirmHold,
			}
		},
	}
}

// Membership states of a replica.
const (
	membershipVoter    = "voter"
	membershipNonVoter = "non-voter"
	membershipPending  = "pending"
)

// replicaView is one replica's health: its membership and the leader's
// newest report of it.
type replicaView struct {
	ServerID      string     `json:"serverId"`
	Address       string     `json:"address"`
	Membership    string     `json:"membership"`
	Leader        bool       `json:"leader"`
	BinaryVersion string     `json:"binaryVersion,omitempty"`
	AppliedIndex  uint64     `json:"appliedIndex,omitempty"`
	SnapshotIndex uint64     `json:"snapshotIndex,omitempty"`
	ConfigDigest  string     `json:"configDigest,omitempty"`
	ConfigMatches bool       `json:"configMatches"`
	LastReport    *time.Time `json:"lastReport,omitempty"`
}

// listReplicas lists the members and pending members with their reports;
// it runs on the leader, which holds the reports.
func (s *Server) listReplicas(w http.ResponseWriter, _ *request) error {
	replicas, err := s.replicaViews()
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, struct {
		Replicas []replicaView `json:"replicas"`
	}{replicas})
}

// replicaViews returns the members and pending members by server ID, each
// with the leader's newest report of it.
func (s *Server) replicaViews() ([]replicaView, error) {
	leaderID, _ := s.o.Store.Leader()
	byID := map[string]*replicaView{}
	var order []string
	add := func(v replicaView) {
		if _, ok := byID[v.ServerID]; !ok {
			order = append(order, v.ServerID)
		}
		cp := v
		byID[v.ServerID] = &cp
	}
	if err := s.o.Store.View(func(v controlstore.View) {
		for _, m := range v.Members() {
			ms := membershipNonVoter
			if m.Voter {
				ms = membershipVoter
			}
			add(replicaView{ServerID: string(m.ServerID), Address: m.Address, Membership: ms, Leader: m.ServerID == leaderID})
		}
		for _, p := range v.Pending() {
			add(replicaView{ServerID: string(p.ServerID), Address: p.Address, Membership: membershipPending})
		}
	}); err != nil {
		return nil, err
	}
	reports := s.o.Store.LiveReports()
	leaderDigest := ""
	for _, r := range reports {
		if r.ServerID == leaderID {
			leaderDigest = r.ConfigDigest
		}
	}
	for _, r := range reports {
		v, ok := byID[string(r.ServerID)]
		if !ok {
			continue
		}
		at := r.At.UTC()
		v.BinaryVersion, v.AppliedIndex, v.SnapshotIndex, v.ConfigDigest, v.LastReport = r.BinaryVersion, r.AppliedIndex, r.SnapshotIndex, r.ConfigDigest, &at
		v.ConfigMatches = r.ConfigDigest != "" && r.ConfigDigest == leaderDigest
	}
	sort.Strings(order)
	out := make([]replicaView, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out, nil
}

// joinTokenAnswer is a minted join token, shown once.
type joinTokenAnswer struct {
	Token   string    `json:"token"`
	Peer    string    `json:"peer"`
	Expires time.Time `json:"expires"`
}

// createJoinToken mints a join token naming the leader's peer address;
// one the bootstrap credential mints keeps it valid until redeemed. Where no
// replica joins, it says what a new one needs instead.
func (s *Server) createJoinToken(w http.ResponseWriter, req *request) error {
	if s.o.Joiner == nil {
		return join.ErrPostgres
	}
	opts := join.MintOptions{
		Peer: s.o.Advertise,
		Audit: func(id string) ([]byte, error) {
			return s.entry(req, audit.ActionJoinTokenIssued, "join token "+id, audit.ResultSuccess)
		},
	}
	if req.principal.Kind == access.KindBootstrap {
		opts.Extra = s.o.Access.BootstrapJoinTokenOp
	}
	t, err := s.o.Joiner.Mint(req.r.Context(), opts)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, joinTokenAnswer{Token: t.String(), Peer: t.Peer, Expires: t.Expires})
}

// entry builds an audit entry of the request.
func (s *Server) entry(req *request, action, target, result string) ([]byte, error) {
	return audit.Entry{
		Time: s.o.Clock.Now(), Actor: req.principal.Actor(), Role: req.op.Role, Action: action, Target: target,
		Source: req.source, Result: result,
	}.Encode()
}

// removeReplica removes a voter or pending member and revokes its peer
// certificates, with its audit entry in the same entry.
func (s *Server) removeReplica(w http.ResponseWriter, req *request) error {
	id := req.r.PathValue("serverId")
	e, err := s.entry(req, audit.ActionReplicaRemoved, "replica "+id, audit.ResultSuccess)
	if err != nil {
		return err
	}
	if err := s.o.Store.RemoveVoter(req.r.Context(), controlstore.ServerID(id), e); err != nil {
		if errors.Is(err, controlstore.ErrNotFound) {
			return fmt.Errorf("%w: replica %s", access.ErrNotFound, id)
		}
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// transferLeadership moves leadership off the named replica, a no-op
// unless it leads. The leader audits the transfer before it starts, and a
// transfer that fails adds a failure entry.
func (s *Server) transferLeadership(w http.ResponseWriter, req *request) error {
	id := controlstore.ServerID(req.r.PathValue("serverId"))
	if id != s.o.Store.ServerID() {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	target := "leadership off replica " + string(id)
	if err := s.commitEntry(req, target, audit.ResultSuccess); err != nil {
		return err
	}
	if err := s.o.Store.TransferLeadership(req.r.Context(), id); err != nil {
		_ = s.commitEntry(req, target, audit.ResultFailure)
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// commitEntry commits one leadership transfer audit entry.
func (s *Server) commitEntry(req *request, target, result string) error {
	e, err := s.entry(req, audit.ActionLeadershipTransferred, target, result)
	if err != nil {
		return err
	}
	_, err = s.o.Store.Propose(req.r.Context(), controlstore.Proposal{Ops: []controlstore.Op{controlstore.AppendAudit{Entries: [][]byte{e}}}})
	return err
}

// getControlStore shows the Control Store version and the finalize
// conditions: each reported binary version and snapshot, the soak start
// and, with a timed soak, when it finalizes.
func (s *Server) getControlStore(w http.ResponseWriter, _ *request) error {
	st, err := s.o.Store.FinalizeStatus()
	if err != nil {
		return err
	}
	out := controlStoreView{finalizeView: viewFinalize(st)}
	var rec backup.Recovery
	var recErr error
	if err := s.o.Store.View(func(v controlstore.View) {
		if rec, recErr = backup.RecoveryOf(v); recErr == nil && rec.Hold != nil {
			out.Hold, recErr = s.holdOf(v, *rec.Hold)
		}
	}); err != nil {
		return err
	}
	if recErr != nil {
		return recErr
	}
	if r := rec.Restore; r != nil {
		out.Restore = &restoreView{
			At: r.At, Backup: r.Backup, BackupIndex: r.BackupIndex, RetiredStoreEpoch: r.RetiredStoreEpoch, StoreEpoch: r.StoreEpoch,
			RevocationList: r.RevocationList != nil,
		}
	}
	for _, rr := range rec.Retired {
		out.Retired = append(out.Retired, retiredView{StoreEpoch: rr.RetiredStoreEpoch, ServerCAFingerprint: rr.ServerCAFingerprint})
	}
	return writeJSON(w, http.StatusOK, out)
}

// recovery reads the restore hold, the restore and the retirement records.
func (s *Server) recovery() (backup.Recovery, error) {
	var rec backup.Recovery
	var recErr error
	if err := s.o.Store.View(func(v controlstore.View) { rec, recErr = backup.RecoveryOf(v) }); err != nil {
		return backup.Recovery{}, err
	}
	return rec, recErr
}

// controlStoreView is the Control Store's state: the finalize status,
// the restore hold, the restore and the retired deployments.
type controlStoreView struct {
	finalizeView
	Hold    *holdView     `json:"hold,omitempty"`
	Restore *restoreView  `json:"restore,omitempty"`
	Retired []retiredView `json:"retired,omitempty"`
}

// restoreView is the restore that started this deployment.
type restoreView struct {
	At                time.Time   `json:"at"`
	Backup            string      `json:"backup"`
	BackupIndex       uint64      `json:"backupIndex"`
	RetiredStoreEpoch signed.Time `json:"retiredStoreEpoch"`
	StoreEpoch        signed.Time `json:"storeEpoch"`
	RevocationList    bool        `json:"revocationList"`
}

// retiredView is a deployment a retirement record retires.
type retiredView struct {
	StoreEpoch          signed.Time `json:"storeEpoch"`
	ServerCAFingerprint string      `json:"serverCaFingerprint"`
}

// finalizeAnswer is the Control Store version after a finalize.
type finalizeAnswer struct {
	Version string `json:"version"`
}

// finalize commits the version-advance entry with its audit entry;
// RZ-CP-021 names the conditions that fail.
func (s *Server) finalize(w http.ResponseWriter, req *request) error {
	st, err := s.o.Store.FinalizeStatus()
	if err != nil {
		return err
	}
	e, err := s.entry(req, audit.ActionFinalized, "control store version "+st.Target.String(), audit.ResultSuccess)
	if err != nil {
		return err
	}
	if err := s.o.Store.Finalize(req.r.Context(), e); err != nil {
		return err
	}
	var version controlstore.Version
	_ = s.o.Store.View(func(v controlstore.View) { version, _ = v.Version() })
	return writeJSON(w, http.StatusOK, finalizeAnswer{Version: version.String()})
}
