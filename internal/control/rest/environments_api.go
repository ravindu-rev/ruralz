// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// environmentsResource is the Environments in force. Their definitions
// change in Git, or in a bound Kubernetes namespace, only.
func environmentsResource() resource {
	return resource{
		operations: []Operation{
			{Name: "environments.list", Method: http.MethodGet, Path: "/api/v1/environments", Role: access.RoleViewer, Scoped: true},
			{Name: "environments.get", Method: http.MethodGet, Path: "/api/v1/environments/{name}", Role: access.RoleViewer, Scoped: true},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{"environments.list": s.listEnvironments, "environments.get": s.getEnvironment}
		},
	}
}

// environmentPage is a page of Environments by name.
type environmentPage struct {
	Environments []environmentView `json:"environments"`
	Next         string            `json:"next,omitempty"`
}

// environmentView is an Environment: its definition, where its Clusters
// stand and what is under way.
type environmentView struct {
	Name   string                   `json:"name"`
	Spec   v1alpha1.EnvironmentSpec `json:"spec"`
	Source fleet.Source             `json:"source"`
	At     time.Time                `json:"at"`
	// Revision is the one recorded last, missing before the first.
	Revision controlstore.Digest `json:"revision,omitzero"`
	// Clusters are its Clusters in the order a promotion takes them, and
	// Mixed reports that their promoted digests differ.
	Clusters []environmentCluster `json:"clusters"`
	Mixed    bool                 `json:"mixed"`
	// Conditions are those of its newest change.
	Conditions []fleet.Condition `json:"conditions"`
	// Promotions are those that did not end, and the last one when it
	// stopped, newest first.
	Promotions []promotionView `json:"promotions"`
}

// environmentCluster is a Cluster of an environmentView.
type environmentCluster struct {
	Name     string              `json:"name"`
	Promoted controlstore.Digest `json:"promoted,omitzero"`
}

// environmentDetail is an Environment with its builds, newest first.
type environmentDetail struct {
	environmentView
	Builds []buildView `json:"builds"`
}

// buildView is one build of an Environment's Revision. The newest one alone
// carries its diagnostics, as each may hold many.
type buildView struct {
	ID           string              `json:"id"`
	Source       fleet.Source        `json:"source"`
	At           time.Time           `json:"at"`
	SchemaLevels map[string]uint32   `json:"schemaLevels"`
	Digest       controlstore.Digest `json:"digest,omitzero"`
	Code         string              `json:"code,omitempty"`
	// Retry reports a failure Ruralz Control tries again.
	Retry       bool            `json:"retry,omitempty"`
	Diagnostics json.RawMessage `json:"diagnostics,omitempty"`
}

// environmentReader makes environmentViews of one view of the Control
// Store.
type environmentReader struct {
	v           controlstore.View
	programming *fleet.Programming
	clusters    []fleet.Cluster
	// promotions are those of Revisions, newest first.
	promotions []fleet.Promotion
}

// newEnvironmentReader reads what the Environments share. live is what the
// Nodes report, nil for nothing.
func newEnvironmentReader(v controlstore.View, live fleet.Live) (*environmentReader, error) {
	r := &environmentReader{v: v}
	var err error
	if r.programming, err = fleet.NewProgramming(v, live); err != nil {
		return nil, err
	}
	if r.clusters, err = fleet.List[fleet.Cluster](v, fleet.BucketClusters, ""); err != nil {
		return nil, err
	}
	r.promotions, err = fleet.Promotions(v, func(p fleet.Promotion) bool { return p.Kind == fleet.PromotionRevision })
	slices.Reverse(r.promotions)
	return r, err
}

// view returns the view of an Environment whose builds are given, newest
// first.
func (r *environmentReader) view(e fleet.Environment, builds []fleet.Build) (environmentView, error) {
	out := environmentView{
		Name: e.Name, Spec: e.Spec, Source: e.Source, At: e.At,
		Clusters: []environmentCluster{}, Promotions: []promotionView{},
	}
	if revisions := r.v.Revisions(e.Name); len(revisions) > 0 {
		out.Revision = revisions[0].Digest
	}
	for _, c := range r.clusters {
		if c.Spec.Environment != e.Name {
			continue
		}
		p, _ := r.v.Promotion(c.Name)
		out.Clusters = append(out.Clusters, environmentCluster{Name: c.Name, Promoted: p.PromotedDigest})
		out.Mixed = out.Mixed || p.PromotedDigest != out.Clusters[0].Promoted
	}
	var err error
	if out.Conditions, err = conditionsOf(builds, r.programming.Conditions); err != nil {
		return out, err
	}
	last := true
	for _, p := range r.promotions {
		if p.Environment != e.Name || p.State == fleet.PromotionRejected || p.State == fleet.PromotionReplaced {
			continue
		}
		if !p.State.Terminal() || last && p.State == fleet.PromotionStopped {
			out.Promotions = append(out.Promotions, viewPromotion(p))
		}
		last = false
	}
	return out, nil
}

// conditionsOf returns the conditions of the newest of an Environment's
// builds, as of answers them for one. An Environment is defined before its
// first one, so its spec holds then and nothing is programmed.
func conditionsOf(builds []fleet.Build, of func(fleet.Build) ([]fleet.Condition, error)) ([]fleet.Condition, error) {
	if len(builds) > 0 {
		return of(builds[0])
	}
	out, err := fleet.SpecConditions(nil)
	return append(out, fleet.Condition{
		Type: fleet.ConditionProgrammed, Status: fleet.ConditionFalse, Reason: fleet.ReasonRolloutPending, Message: "no Revision was built yet",
	}), err
}

// listEnvironments lists the Environments the principal's roles cover.
func (s *Server) listEnvironments(w http.ResponseWriter, req *request) error {
	out := environmentPage{Environments: []environmentView{}}
	if err := s.read(func(v controlstore.View) error {
		all, err := fleet.List[fleet.Environment](v, fleet.BucketEnvironments, "")
		if err != nil {
			return err
		}
		all = slices.DeleteFunc(all, func(e fleet.Environment) bool { return !req.covers(e.Name, "") })
		page, next, err := paged(req.r, all, false, func(e fleet.Environment) string { return e.Name })
		if err != nil {
			return err
		}
		reader, err := newEnvironmentReader(v, s.o.Live)
		if err != nil {
			return err
		}
		for _, e := range page {
			builds, err := fleet.Builds(v, e.Name)
			if err != nil {
				return err
			}
			view, err := reader.view(e, builds)
			if err != nil {
				return err
			}
			out.Environments = append(out.Environments, view)
		}
		out.Next = next
		return nil
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// getEnvironment answers one Environment with its builds.
func (s *Server) getEnvironment(w http.ResponseWriter, req *request) error {
	name := req.r.PathValue("name")
	if err := req.allow(req.op.Role, name, ""); err != nil {
		return err
	}
	out := environmentDetail{Builds: []buildView{}}
	if err := s.read(func(v controlstore.View) error {
		e, _, ok, err := fleet.Get[fleet.Environment](v, fleet.BucketEnvironments, name)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: Environment %s", access.ErrNotFound, name)
		}
		builds, err := fleet.Builds(v, name)
		if err != nil {
			return err
		}
		reader, err := newEnvironmentReader(v, s.o.Live)
		if err != nil {
			return err
		}
		out.environmentView, err = reader.view(e, builds)
		for i, b := range builds {
			view := buildView{ID: b.ID, Source: b.Source, At: b.At, SchemaLevels: b.Levels, Digest: b.Digest, Code: b.Code, Retry: b.Retry}
			if i == 0 {
				view.Diagnostics = b.Diagnostics
			}
			out.Builds = append(out.Builds, view)
		}
		return err
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}
