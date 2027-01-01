// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// driftResource is what differs between what runs and what its sources
// say, and what an operator does about one Node.
func driftResource() resource {
	const path = "/api/v1/drift"
	return resource{
		operations: []Operation{
			{Name: "drift.list", Method: http.MethodGet, Path: path, Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "drift.act", Method: http.MethodPost, Path: path, Role: access.RoleOperator, Scoped: true, Placing: Leader, MaxBody: MaxBody},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{"drift.list": s.listDrift, "drift.act": s.actOnDrift}
		},
	}
}

// driftPage is a page of Drift, critical first.
type driftPage struct {
	Drift []rollout.Drift `json:"drift"`
	Next  string          `json:"next,omitempty"`
}

// driftKey is the sort key and cursor of a Drift entry: its severity, what
// it is and what it is about.
func driftKey(d rollout.Drift) string {
	rank := "1"
	if d.Severity == rollout.SeverityCritical {
		rank = "0"
	}
	return strings.Join([]string{rank, string(d.Kind), d.Environment, d.Cluster, d.NodeID, d.ServerID}, "/")
}

// listDrift lists the Drift of what the principal's roles cover. An entry
// about no Environment and no Cluster, such as a replica's configuration,
// needs the role globally.
func (s *Server) listDrift(w http.ResponseWriter, req *request) error {
	engine, err := s.engine()
	if err != nil {
		return err
	}
	all, err := engine.Drift(req.r.Context())
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(append(all, s.configDrift()...), func(d rollout.Drift) bool { return !req.covers(d.Environment, d.Cluster) })
	slices.SortStableFunc(all, func(a, b rollout.Drift) int { return cmp.Compare(driftKey(a), driftKey(b)) })
	page, next, err := paged(req.r, all, false, driftKey)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, driftPage{Drift: page, Next: next})
}

// configDrift returns the replicas that apply another process configuration
// than the leader, as they reported last. A relay has one of its own.
func (s *Server) configDrift() []rollout.Drift {
	leader, _ := s.o.Store.Leader()
	reports := s.o.Store.LiveReports()
	var relays []controlstore.ServerID
	_ = s.o.Store.View(func(v controlstore.View) { relays = v.RelayIDs() })
	expected := ""
	for _, r := range reports {
		if r.ServerID == leader {
			expected = r.ConfigDigest
		}
	}
	var out []rollout.Drift
	for _, r := range reports {
		if expected == "" || r.ConfigDigest == "" || r.ConfigDigest == expected || slices.Contains(relays, r.ServerID) {
			continue
		}
		out = append(out, rollout.Drift{
			Kind: rollout.DriftConfig, Severity: rollout.SeverityWarning, ServerID: string(r.ServerID), Digest: r.ConfigDigest, Expected: expected,
			Detail: "replica " + string(r.ServerID) + " applies another process configuration than the leader",
		})
	}
	return out
}

// Actions on a Node with Drift.
const (
	// actionRedeliver sends the Node its assignment again as a Snapshot and
	// ends its quarantine.
	actionRedeliver = "redeliver"
	// actionQuarantine holds the Node back from every assignment accepted
	// so far.
	actionQuarantine = "quarantine"
)

// driftRequest is an operator's action on one Node.
type driftRequest struct {
	NodeID string `json:"nodeId"`
	Action string `json:"action"`
	// Reason says why the Node is quarantined.
	Reason string `json:"reason"`
}

// actOnDrift runs an operator's action on a Node.
func (s *Server) actOnDrift(w http.ResponseWriter, req *request) error {
	engine, err := s.engine()
	if err != nil {
		return err
	}
	var in driftRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if in.NodeID == "" {
		return errcode.Errorf(access.CodeInvalid, "the request names no nodeId")
	}
	if in.Action == actionRedeliver && in.Reason != "" {
		return errcode.Errorf(access.CodeInvalid, "a reason is for a quarantine")
	}
	if err := s.read(func(v controlstore.View) error {
		n, _, ok, err := fleet.Get[fleet.Node](v, fleet.BucketNodes, in.NodeID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: Node %s", access.ErrNotFound, in.NodeID)
		}
		return req.allow(req.op.Role, n.Environment, n.Cluster)
	}); err != nil {
		return err
	}
	switch in.Action {
	case actionRedeliver:
		err = engine.RedeliverNode(req.r.Context(), in.NodeID, req.operator())
	case actionQuarantine:
		err = engine.QuarantineNode(req.r.Context(), in.NodeID, in.Reason, req.operator())
	default:
		err = errcode.Errorf(access.CodeInvalid, "action is %s or %s", actionRedeliver, actionQuarantine)
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
