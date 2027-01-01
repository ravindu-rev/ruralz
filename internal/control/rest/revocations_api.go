// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// revocationsResource is the revocation feeds of the Clusters
// (docs/architecture/08-security-and-identity.md "Revocation"). Every
// operation runs on the leader: only it writes them, and it alone knows
// the newest high-water mark and what every Node reports.
func revocationsResource() resource {
	return resource{
		operations: []Operation{
			{Name: "revocations.list", Method: http.MethodGet, Path: "/api/v1/revocations", Role: access.RoleSecurityAdmin, Scoped: true, Placing: Leader},
			{Name: "revocations.get", Method: http.MethodGet, Path: "/api/v1/revocations/{entryId}", Role: access.RoleSecurityAdmin, Scoped: true, Placing: Leader},
			{Name: "revocations.create", Method: http.MethodPost, Path: "/api/v1/revocations", Role: access.RoleSecurityAdmin, Scoped: true, StepUp: true, Placing: Leader, MaxBody: MaxBody},
			{Name: "revocations.delete", Method: http.MethodDelete, Path: "/api/v1/revocations/{entryId}", Role: access.RoleSecurityAdmin, Scoped: true, StepUp: true, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{
				"revocations.list": s.listRevocations, "revocations.get": s.getRevocation, "revocations.create": s.createRevocation, "revocations.delete": s.deleteRevocation,
			}
		},
	}
}

// revocationList is a page of entries and the state of the feeds they are
// of.
type revocationList struct {
	Clusters []revocation.State `json:"clusters"`
	Entries  []revocation.Entry `json:"entries"`
	Next     string             `json:"next,omitempty"`
}

// listRevocations lists the entries of the Clusters the principal's roles
// cover, or of the one the cluster parameter names.
func (s *Server) listRevocations(w http.ResponseWriter, req *request) error {
	feeds, err := s.revocations()
	if err != nil {
		return err
	}
	limit, err := limitOf(req.r)
	if err != nil {
		return err
	}
	params := req.r.URL.Query()
	q := revocation.Query{Cluster: params.Get("cluster"), Type: params.Get("type"), After: params.Get("cursor"), Limit: limit}
	known := true
	if q.Cluster != "" {
		if known, err = s.allowFeed(req, feeds, q.Cluster); err != nil {
			return err
		}
		q.Covers = func(string) bool { return true }
	} else {
		q.Covers = func(cluster string) bool {
			env, _, err := feeds.Environment(cluster)
			return err == nil && req.covers(env, cluster)
		}
	}
	var out revocationList
	if out.Clusters, err = feeds.States(q); err != nil {
		return err
	}
	if !known && len(out.Clusters) == 0 {
		return fmt.Errorf("%w: Cluster %s", access.ErrNotFound, q.Cluster)
	}
	if out.Entries, out.Next, err = feeds.List(q); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// getRevocation answers one entry.
func (s *Server) getRevocation(w http.ResponseWriter, req *request) error {
	feeds, id, err := s.revocationEntry(req)
	if err != nil {
		return err
	}
	e, err := feeds.Get(id)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, e)
}

// revocationRequest adds an entry.
type revocationRequest struct {
	Cluster string `json:"cluster"`
	// Item names the credential, in the form of package
	// internal/revocation.
	Item   json.RawMessage `json:"item"`
	Reason string          `json:"reason"`
}

// createRevocation adds an entry to a Cluster's feed: 201, or 200 with the
// entry that revokes the credential for as long already.
func (s *Server) createRevocation(w http.ResponseWriter, req *request) error {
	feeds, err := s.revocations()
	if err != nil {
		return err
	}
	var in revocationRequest
	if err := decode(req.r, &in); err != nil {
		return err
	}
	if in.Cluster == "" {
		return errcode.Errorf(access.CodeInvalid, "cluster is required")
	}
	if _, err := s.allowFeed(req, feeds, in.Cluster); err != nil {
		return err
	}
	e, created, err := feeds.Create(req.r.Context(), req.who(), in.Cluster, in.Item, in.Reason)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	return writeJSON(w, status, e)
}

// deleteRevocation removes a key entry.
func (s *Server) deleteRevocation(w http.ResponseWriter, req *request) error {
	feeds, id, err := s.revocationEntry(req)
	if err != nil {
		return err
	}
	if err := feeds.Remove(req.r.Context(), req.who(), id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// revocationEntry returns the feeds and the ID of the entry a request
// names, once the principal's role covers the entry's Cluster.
func (s *Server) revocationEntry(req *request) (*revocation.Service, string, error) {
	feeds, err := s.revocations()
	if err != nil {
		return nil, "", err
	}
	id := req.r.PathValue("entryId")
	cluster, ok := revocation.ClusterOf(id)
	if !ok {
		return nil, "", fmt.Errorf("%w: revocation entry %s", access.ErrNotFound, id)
	}
	_, err = s.allowFeed(req, feeds, cluster)
	return feeds, id, err
}

// allowFeed checks that the principal's role covers the Cluster of a feed, and
// reports whether the Cluster exists, which only who holds the role for
// every Cluster learns of one that does not.
func (s *Server) allowFeed(req *request, feeds *revocation.Service, cluster string) (bool, error) {
	env, known, err := feeds.Environment(cluster)
	if err != nil {
		return false, err
	}
	return known, req.allow(req.op.Role, env, cluster)
}

// revocations returns the revocation feeds, or RZ-CP-020 from a server
// without them.
func (s *Server) revocations() (*revocation.Service, error) {
	if s.o.Revocations == nil {
		return nil, errcode.Errorf(revocation.CodeUnavailable, "this server keeps no revocation feeds")
	}
	return s.o.Revocations, nil
}
