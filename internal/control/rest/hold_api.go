// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"cmp"
	"errors"
	"net/http"
	"slices"

	"github.com/ravindu-rev/ruralz/internal/control/audit"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// holdView is the restore hold with what each Cluster's Nodes run
// (docs/operations/04-high-availability-and-disaster-recovery.md "Holding
// deliveries during recovery").
type holdView struct {
	backup.Hold
	Clusters []adoptionView `json:"clusters"`
}

// adoptionView is what the connected Nodes of one Cluster run: the active
// digests they report, the one most of them run first, and how many run no
// Revision.
type adoptionView struct {
	Cluster string `json:"cluster"`
	// Environment is empty while no definition of the Cluster was applied.
	Environment string         `json:"environment,omitempty"`
	Reported    []reportedView `json:"reported"`
	Idle        int            `json:"idle"`
}

// reportedView is one active digest of a Cluster's Nodes. Recorded reports
// that Ruralz Control holds the Revision: one it does not hold can be
// delivered to no other Node.
type reportedView struct {
	Digest   string `json:"digest"`
	Nodes    int    `json:"nodes"`
	Recorded bool   `json:"recorded"`
}

// holdOf returns the view of a hold: every defined Cluster, and every other
// one that Nodes report from, by name.
func (s *Server) holdOf(v controlstore.View, h backup.Hold) (*holdView, error) {
	out := &holdView{Hold: h, Clusters: []adoptionView{}}
	defs, err := fleet.List[fleet.Cluster](v, fleet.BucketClusters, "")
	if err != nil {
		return nil, err
	}
	at := map[string]int{}
	add := func(c adoptionView) {
		at[c.Cluster] = len(out.Clusters)
		out.Clusters = append(out.Clusters, c)
	}
	for _, d := range defs {
		add(adoptionView{Cluster: d.Name, Environment: d.Spec.Environment, Reported: []reportedView{}})
	}
	var nodes []fleet.NodeStatus
	if s.o.Live != nil {
		nodes = s.o.Live.Nodes("")
	}
	for i := range nodes {
		n := &nodes[i]
		if !n.Connected {
			continue
		}
		if _, ok := at[n.Cluster]; !ok {
			add(adoptionView{Cluster: n.Cluster, Reported: []reportedView{}})
		}
		c := &out.Clusters[at[n.Cluster]]
		if n.ActiveDigest.IsZero() {
			c.Idle++
			continue
		}
		d := n.ActiveDigest.String()
		j := slices.IndexFunc(c.Reported, func(r reportedView) bool { return r.Digest == d })
		if j < 0 {
			_, recorded := v.Revision(c.Environment, n.ActiveDigest)
			j = len(c.Reported)
			c.Reported = append(c.Reported, reportedView{Digest: d, Recorded: recorded})
		}
		c.Reported[j].Nodes++
	}
	for i := range out.Clusters {
		slices.SortFunc(out.Clusters[i].Reported, func(a, b reportedView) int {
			return cmp.Or(cmp.Compare(b.Nodes, a.Nodes), cmp.Compare(a.Digest, b.Digest))
		})
	}
	slices.SortFunc(out.Clusters, func(a, b adoptionView) int { return cmp.Compare(a.Cluster, b.Cluster) })
	return out, nil
}

// confirmAnswer is the restore hold an admin ended, as it was then.
// Confirmed is false for a deployment that was in none.
type confirmAnswer struct {
	Confirmed bool      `json:"confirmed"`
	Hold      *holdView `json:"hold,omitempty"`
}

// confirmHold ends the restore hold with its audit entry, so deliveries
// resume; without a hold it changes nothing, so a repeated confirmation is
// harmless.
func (s *Server) confirmHold(w http.ResponseWriter, req *request) error {
	var held *holdView
	var end controlstore.Op
	var readErr error
	if err := s.o.Store.View(func(v controlstore.View) {
		h, op, ok, err := backup.ConfirmOp(v)
		if readErr = err; err != nil || !ok {
			return
		}
		end = op
		held, readErr = s.holdOf(v, h)
	}); err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	if held == nil {
		return writeJSON(w, http.StatusOK, confirmAnswer{})
	}
	e, err := s.entry(req, audit.ActionConfirmed, "restore hold of "+held.Since.Format(http.TimeFormat), audit.ResultSuccess)
	if err != nil {
		return err
	}
	_, err = s.o.Store.Propose(req.r.Context(), controlstore.Proposal{Ops: []controlstore.Op{end, controlstore.AppendAudit{Entries: [][]byte{e}}}})
	switch {
	case errors.Is(err, controlstore.ErrRejected):
		return writeJSON(w, http.StatusOK, confirmAnswer{})
	case err != nil:
		return err
	}
	return writeJSON(w, http.StatusOK, confirmAnswer{Confirmed: true, Hold: held})
}
