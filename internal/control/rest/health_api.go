// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// healthView is the replicas' health for a viewer
// (docs/architecture/04-control-plane-and-gitops.md "Ruralz Console"):
// the Control Store version, the voters against how many of them a write
// needs, the restore hold and each replica. It names no peer address, log
// index or configuration digest, which replicas.list and
// control-store.get give an admin.
type healthView struct {
	Version string `json:"version"`
	Voters  int    `json:"voters"`
	// Majority is how many voters a write needs: one, the leader, where a
	// database holds the Control Store.
	Majority int `json:"majority"`
	// Reporting is how many voters the leader heard from lately.
	Reporting int             `json:"reporting"`
	Hold      *backup.Hold    `json:"hold,omitempty"`
	Replicas  []replicaHealth `json:"replicas"`
}

// replicaHealth is one replica or relay of a healthView.
type replicaHealth struct {
	ServerID   string `json:"serverId"`
	Membership string `json:"membership"`
	// Clusters are those that a relay may serve.
	Clusters []string `json:"clusters,omitempty"`
	Leader   bool     `json:"leader"`
	// Reporting is whether its newest report is no older than
	// controlstore.ReportFresh.
	Reporting     bool       `json:"reporting"`
	BinaryVersion string     `json:"binaryVersion,omitempty"`
	ConfigMatches *bool      `json:"configMatches,omitempty"`
	LastReport    *time.Time `json:"lastReport,omitempty"`
}

// replicaHealth answers the replicas' health; it runs on the leader,
// which holds the reports, so no answer but RZ-CP-004 means that the
// Control Store has no leader.
func (s *Server) replicaHealth(w http.ResponseWriter, _ *request) error {
	replicas, err := s.replicaViews()
	if err != nil {
		return err
	}
	rec, err := s.recovery()
	if err != nil {
		return err
	}
	var version controlstore.Version
	if err := s.o.Store.View(func(v controlstore.View) { version, _ = v.Version() }); err != nil {
		return err
	}
	out := viewHealth(version, rec.Hold, replicas, s.o.Clock.Now())
	out.Majority = s.o.Store.WriteQuorum(out.Voters)
	return writeJSON(w, http.StatusOK, out)
}

// viewHealth reduces the replicas an admin lists to their health at now, all
// but how many of them a write needs.
func viewHealth(version controlstore.Version, hold *backup.Hold, replicas []replicaView, now time.Time) healthView {
	out := healthView{Version: version.String(), Hold: hold, Replicas: make([]replicaHealth, 0, len(replicas))}
	for _, r := range replicas {
		h := replicaHealth{
			ServerID: r.ServerID, Membership: r.Membership, Clusters: r.Clusters, Leader: r.Leader, BinaryVersion: r.BinaryVersion,
			ConfigMatches: r.ConfigMatches, LastReport: r.LastReport,
			Reporting: r.LastReport != nil && now.Sub(*r.LastReport) <= controlstore.ReportFresh,
		}
		if r.Membership == membershipVoter {
			out.Voters++
			if h.Reporting {
				out.Reporting++
			}
		}
		out.Replicas = append(out.Replicas, h)
	}
	return out
}

// finalizeView is a finalize status as the API answers it: versions as
// MAJOR.MINOR, and a target, a time or a report only when there is one.
type finalizeView struct {
	Version string `json:"version"`
	// Target is the version a finalize would advance to.
	Target      string                `json:"target,omitempty"`
	LastAdvance *advanceView          `json:"lastAdvance,omitempty"`
	Replicas    []replicaFinalizeView `json:"replicas"`
	Relays      []relayFinalizeView   `json:"relays,omitempty"`
	// SoakStart is when the last replica or relay began to report Target, and
	// SoakEnds when a finalize may commit.
	SoakStart time.Time `json:"soakStart,omitzero"`
	SoakEnds  time.Time `json:"soakEnds,omitzero"`
	// HeldSince is since when every condition holds, and FinalizesAt when
	// a timed soak finalizes.
	HeldSince   time.Time `json:"heldSince,omitzero"`
	FinalizesAt time.Time `json:"finalizesAt,omitzero"`
	Ready       bool      `json:"ready"`
	Blockers    []string  `json:"blockers"`
}

// advanceView is the last committed version advance.
type advanceView struct {
	Index uint64    `json:"index"`
	From  string    `json:"from"`
	To    string    `json:"to"`
	At    time.Time `json:"at"`
}

// replicaFinalizeView is one member's part of a finalizeView.
type replicaFinalizeView struct {
	ServerID      string `json:"serverId"`
	Reported      bool   `json:"reported"`
	BinaryVersion string `json:"binaryVersion,omitempty"`
	SnapshotIndex uint64 `json:"snapshotIndex,omitempty"`
}

// relayFinalizeView is one relay's part of a finalizeView.
type relayFinalizeView struct {
	ServerID      string `json:"serverId"`
	Reported      bool   `json:"reported"`
	BinaryVersion string `json:"binaryVersion,omitempty"`
}

// viewFinalize renders a finalize status.
func viewFinalize(st controlstore.FinalizeStatus) finalizeView {
	out := finalizeView{
		Version: st.Version.String(), SoakStart: st.SoakStart, SoakEnds: st.SoakEnds, HeldSince: st.HeldSince, FinalizesAt: st.FinalizesAt,
		Ready: st.Ready, Blockers: st.Blockers, Replicas: make([]replicaFinalizeView, 0, len(st.Replicas)),
	}
	if !st.Target.IsZero() {
		out.Target = st.Target.String()
	}
	if a := st.LastAdvance; a != nil {
		out.LastAdvance = &advanceView{Index: a.Index, From: a.From.String(), To: a.To.String(), At: a.At}
	}
	if out.Blockers == nil {
		out.Blockers = []string{}
	}
	for _, r := range st.Replicas {
		out.Replicas = append(out.Replicas, replicaFinalizeView{
			ServerID: string(r.ServerID), Reported: r.Reported, BinaryVersion: r.BinaryVersion, SnapshotIndex: r.SnapshotIndex,
		})
	}
	for _, r := range st.Relays {
		out.Relays = append(out.Relays, relayFinalizeView{ServerID: string(r.ServerID), Reported: r.Reported, BinaryVersion: r.BinaryVersion})
	}
	return out
}
