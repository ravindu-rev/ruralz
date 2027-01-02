// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/join"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/signed"
)

// replicasResource is the replicas of the Control Store and the regional relays
// that they feed.
func replicasResource() resource {
	return resource{
		operations: []Operation{
			{Name: "replicas.list", Method: http.MethodGet, Path: "/api/v1/replicas", Role: access.RoleAdmin, Placing: Leader},
			{Name: "replicas.create", Method: http.MethodPost, Path: "/api/v1/replicas", Role: access.RoleAdmin, Placing: Leader, Bootstrap: true, MaxBody: MaxBody},
			{Name: "replicas.delete", Method: http.MethodDelete, Path: "/api/v1/replicas/{serverId}", Role: access.RoleAdmin, StepUp: true, Placing: Leader, TokenStepUp: true},
			{Name: "replicas.allow", Method: http.MethodPost, Path: "/api/v1/replicas/{serverId}/allow", Role: access.RoleAdmin, Placing: Leader, MaxBody: MaxBody},
			{Name: "replicas.transfer", Method: http.MethodPost, Path: "/api/v1/replicas/{serverId}/transfer", Role: access.RoleAdmin, Placing: Leader},
			{Name: "replicas.health", Method: http.MethodGet, Path: "/api/v1/replicas/health", Role: access.RoleViewer, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"replicas.list": s.listReplicas, "replicas.create": s.createJoinToken, "replicas.delete": s.removeReplica,
				"replicas.allow": s.allowClusters, "replicas.transfer": s.transferLeadership, "replicas.health": s.replicaHealth,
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

// Membership states of a replica, and of a regional relay, which is no member.
const (
	membershipVoter    = "voter"
	membershipNonVoter = "non-voter"
	membershipPending  = "pending"
	membershipRelay    = "relay"
)

// replicaView is the health of one replica or relay: its membership and the
// leader's newest report of it.
type replicaView struct {
	ServerID string `json:"serverId"`
	// Address is that of the replica's 8092, or the one that the relay's Nodes
	// dial.
	Address    string `json:"address"`
	Membership string `json:"membership"`
	// Clusters are those that a relay may serve; a replica serves every one.
	Clusters      []string `json:"clusters,omitempty"`
	Leader        bool     `json:"leader"`
	BinaryVersion string   `json:"binaryVersion,omitempty"`
	AppliedIndex  uint64   `json:"appliedIndex,omitempty"`
	SnapshotIndex uint64   `json:"snapshotIndex,omitempty"`
	ConfigDigest  string   `json:"configDigest,omitempty"`
	// ConfigMatches is whether the process configuration is the leader's. It is
	// nil for a relay, whose configuration is its own.
	ConfigMatches *bool      `json:"configMatches,omitempty"`
	LastReport    *time.Time `json:"lastReport,omitempty"`
}

// listReplicas lists the members, the pending members and the relays with their
// reports; it runs on the leader, which holds the reports.
func (s *Server) listReplicas(w http.ResponseWriter, _ *request) error {
	replicas, err := s.replicaViews()
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, struct {
		Replicas []replicaView `json:"replicas"`
	}{replicas})
}

// replicaViews returns the members and pending members by server ID, and after
// them the relays, each with the leader's newest report of it.
func (s *Server) replicaViews() ([]replicaView, error) {
	leaderID, _ := s.o.Store.Leader()
	byID := map[string]*replicaView{}
	var order, relays []string
	add := func(v replicaView) {
		if _, ok := byID[v.ServerID]; !ok {
			order = append(order, v.ServerID)
		}
		v.ConfigMatches = new(bool)
		byID[v.ServerID] = &v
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
		for _, r := range v.Relays() {
			relays = append(relays, string(r.ServerID))
			byID[string(r.ServerID)] = &replicaView{ServerID: string(r.ServerID), Address: r.Address, Membership: membershipRelay, Clusters: r.Clusters}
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
		if v.ConfigMatches != nil {
			*v.ConfigMatches = r.ConfigDigest != "" && r.ConfigDigest == leaderDigest
		}
	}
	sort.Strings(order)
	out := make([]replicaView, 0, len(byID))
	for _, id := range slices.Concat(order, relays) {
		out = append(out, *byID[id])
	}
	return out, nil
}

// joinTokenRequest says whom a join token is for: a replica, also without a body,
// or a regional relay with the Clusters that it may serve.
type joinTokenRequest struct {
	Role     controlstore.Role `json:"role"`
	Clusters []string          `json:"clusters"`
}

// joinTokenAnswer is a minted join token, shown once. It says whom the token is
// for, so that a client knows a leader that read no role.
type joinTokenAnswer struct {
	Token    string            `json:"token"`
	Peer     string            `json:"peer"`
	Expires  time.Time         `json:"expires"`
	Role     controlstore.Role `json:"role"`
	Clusters []string          `json:"clusters,omitempty"`
}

// createJoinToken mints a join token naming the leader's peer address;
// one the bootstrap credential mints keeps it valid until redeemed. Where no
// replica joins, it says what a new one needs instead.
func (s *Server) createJoinToken(w http.ResponseWriter, req *request) error {
	var in joinTokenRequest
	if err := decodeIfAny(req.r, &in); err != nil {
		return err
	}
	opts := join.MintOptions{
		Peer: s.o.Advertise, Role: in.Role, Clusters: in.Clusters, Defined: definedCluster,
		Audit: func(id string) ([]byte, error) {
			target := "join token " + id
			if in.Role == controlstore.RoleRelay {
				target += " of a relay for " + controlstore.ClusterNames(slices.Sorted(slices.Values(in.Clusters)))
			}
			return s.entry(req, audit.ActionJoinTokenIssued, target, audit.ResultSuccess)
		},
	}
	if req.principal.Kind == access.KindBootstrap {
		opts.Extra = s.o.Access.BootstrapJoinTokenOp
	}
	t, err := s.o.Joiner.Mint(req.r.Context(), opts)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusCreated, joinTokenAnswer{Token: t.String(), Peer: t.Peer, Expires: t.Expires, Role: t.Joins(), Clusters: t.Clusters})
}

// definedCluster refuses a Cluster that has no definition.
func definedCluster(v controlstore.View, cluster string) error {
	if _, ok := v.Record(fleet.BucketClusters, cluster); !ok {
		return fmt.Errorf("%w: Cluster %s", access.ErrNotFound, cluster)
	}
	return nil
}

// relayClustersRequest names all Clusters that a relay may serve from now on.
type relayClustersRequest struct {
	Clusters []string `json:"clusters"`
}

// relayClustersAnswer is which Clusters a relay may serve, and which it could before
// the request.
type relayClustersAnswer struct {
	ServerID controlstore.ServerID `json:"serverId"`
	Clusters []string              `json:"clusters"`
	Before   []string              `json:"before"`
}

// allowClusters has a relay serve the Clusters of the request in the place of those of
// its record, and commits the audit entry of both with it.
func (s *Server) allowClusters(w http.ResponseWriter, req *request) error {
	id := controlstore.ServerID(req.r.PathValue("serverId"))
	var in relayClustersRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	before, after, err := s.o.Joiner.Allow(req.r.Context(), join.AllowOptions{
		ID: id, Clusters: in.Clusters, Defined: definedCluster,
		Audit: func(before, after []string) ([]byte, error) {
			target := fmt.Sprintf("relay %s from %s to %s", id, controlstore.ClusterNames(before), controlstore.ClusterNames(after))
			return s.entry(req, audit.ActionReplicaChanged, target, audit.ResultSuccess)
		},
	})
	if errors.Is(err, controlstore.ErrNotFound) {
		return fmt.Errorf("%w: regional relay %s", access.ErrNotFound, id)
	}
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, relayClustersAnswer{ServerID: id, Clusters: after, Before: before})
}

// entry builds an audit entry of the request.
func (s *Server) entry(req *request, action, target, result string) ([]byte, error) {
	return audit.Entry{
		Time: s.o.Clock.Now(), Actor: req.principal.Actor(), Role: req.op.Role, Action: action, Target: target,
		Source: req.source, Result: result,
	}.Encode()
}

// removeReplica removes a voter or pending member, or takes a relay off the
// record, on which no majority depends, and revokes its peer certificates, with
// its audit entry in the same entry.
func (s *Server) removeReplica(w http.ResponseWriter, req *request) error {
	id := req.r.PathValue("serverId")
	kind, remove := "replica ", s.o.Store.RemoveVoter
	if err := s.o.Store.View(func(v controlstore.View) {
		if _, ok := v.Record(controlstore.BucketRelays, id); ok {
			kind, remove = "relay ", s.o.Store.RemoveRelay
		}
	}); err != nil {
		return err
	}
	e, err := s.entry(req, audit.ActionReplicaRemoved, kind+id, audit.ResultSuccess)
	if err != nil {
		return err
	}
	if err := remove(req.r.Context(), controlstore.ServerID(id), e); err != nil {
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
