// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// clustersResource is the Clusters in force. Their definitions change in
// Git, or in a bound Kubernetes namespace, only. What their Nodes run is
// the leader's to say.
func clustersResource() resource {
	return resource{
		operations: []Operation{
			{Name: "clusters.list", Method: http.MethodGet, Path: "/api/v1/clusters", Role: access.RoleViewer, Scoped: true, Placing: Leader},
			{Name: "clusters.get", Method: http.MethodGet, Path: "/api/v1/clusters/{name}", Role: access.RoleViewer, Scoped: true, Placing: Leader},
		},
		handlers: func(s *Server) map[string]handler {
			return map[string]handler{"clusters.list": s.listClusters, "clusters.get": s.getCluster}
		},
	}
}

// clusterPage is a page of Clusters by name.
type clusterPage struct {
	Clusters []clusterView `json:"clusters"`
	Next     string        `json:"next,omitempty"`
}

// clusterView is a Cluster: its definition, what its Nodes are served and
// what they run.
type clusterView struct {
	Name        string               `json:"name"`
	Environment string               `json:"environment"`
	Spec        v1alpha1.ClusterSpec `json:"spec"`
	Source      fleet.Source         `json:"source"`
	At          time.Time            `json:"at"`
	// Strategy is the Rollout strategy in effect.
	Strategy v1alpha1.RolloutStrategy `json:"strategy"`
	// Promoted is the Revision of the last complete Rollout, Assigned the
	// one the Nodes are assigned and, while a Rollout is under way, Base
	// what those whose batch waits stay assigned; each missing for none.
	Promoted controlstore.Digest `json:"promoted,omitzero"`
	Assigned controlstore.Digest `json:"assigned,omitzero"`
	Base     controlstore.Digest `json:"base,omitzero"`
	// NodeCount is the published Node count, missing while Ruralz Control
	// withholds it.
	NodeCount *uint32 `json:"nodeCount,omitempty"`
	// Connected is how many Nodes hold a Control Stream, and Running how
	// many of those run each Revision, the most first.
	Connected int           `json:"connected"`
	Running   []runningView `json:"running"`
	// Conditions are those of its Environment's newest change, Programmed
	// as of this Cluster alone.
	Conditions []fleet.Condition `json:"conditions"`
	// Rollout is the one under way.
	Rollout *rolloutView `json:"rollout,omitempty"`
}

// runningView is how many connected Nodes run a Revision, or, without a
// digest, none.
type runningView struct {
	Digest controlstore.Digest `json:"digest,omitzero"`
	Nodes  int                 `json:"nodes"`
}

// clusterDetail is a Cluster with the Revisions a Rollout may return it to,
// newest first, the promoted one among them.
type clusterDetail struct {
	clusterView
	Targets []targetView `json:"targets"`
}

// targetView is a Revision that was complete in a Cluster, by its last
// complete Rollout there.
type targetView struct {
	Digest  controlstore.Digest `json:"digest"`
	Rollout string              `json:"rollout"`
	At      time.Time           `json:"at"`
	Source  fleet.Source        `json:"source"`
	// Tombstoned reports a Revision that holds a revoked API key hash,
	// which nothing returns to (RZ-CP-023).
	Tombstoned bool `json:"tombstoned"`
}

// nodes returns what the Nodes of a Cluster report, or with an empty name
// those of every Cluster; none on a replica without a Control Stream.
func (s *Server) nodes(cluster string) []fleet.NodeStatus {
	if s.o.Live == nil {
		return nil
	}
	return s.o.Live.Nodes(cluster)
}

// clusterReader makes clusterViews of one view of the Control Store.
type clusterReader struct {
	v controlstore.View
	// programming reads each Cluster's Rollouts once.
	programming *fleet.Programming
	// builds are those of the Environments read so far, newest first.
	builds map[string][]fleet.Build
}

// newClusterReader reads what the Clusters share. live is what the Nodes
// report, nil for nothing.
func newClusterReader(v controlstore.View, live fleet.Live) (*clusterReader, error) {
	programming, err := fleet.NewProgramming(v, live)
	return &clusterReader{v: v, programming: programming, builds: map[string][]fleet.Build{}}, err
}

// conditions returns the conditions of the newest change of a Cluster's
// Environment as they are in the Cluster.
func (r *clusterReader) conditions(c fleet.Cluster) ([]fleet.Condition, error) {
	builds, read := r.builds[c.Spec.Environment]
	if !read {
		var err error
		if builds, err = fleet.Builds(r.v, c.Spec.Environment); err != nil {
			return nil, err
		}
		r.builds[c.Spec.Environment] = builds
	}
	return conditionsOf(builds, func(b fleet.Build) ([]fleet.Condition, error) { return r.programming.ConditionsIn(c.Name, b) })
}

// view returns the view of a Cluster whose Nodes report nodes, and its
// Rollouts, newest first.
func (r *clusterReader) view(c fleet.Cluster, nodes []fleet.NodeStatus) (clusterView, []fleet.Rollout, error) {
	rollouts, err := r.programming.Rollouts(c.Name)
	if err != nil {
		return clusterView{}, nil, err
	}
	out := clusterView{
		Name: c.Name, Environment: c.Spec.Environment, Spec: c.Spec, Source: c.Source, At: c.At,
		Strategy: c.Strategy(), Running: running(nodes),
	}
	for _, n := range out.Running {
		out.Connected += n.Nodes
	}
	if p, ok := r.v.Promotion(c.Name); ok {
		out.Promoted = p.PromotedDigest
	}
	d, _, served, err := fleet.DeliveryOf(r.v, c.Name)
	if err != nil {
		return out, nil, err
	}
	if served {
		target, _ := r.v.Assignment(c.Name, d.Target)
		base, _ := r.v.Assignment(c.Name, d.Base)
		out.Assigned, out.Base = target.Digest, base.Digest
	}
	count, _, published, err := fleet.Get[fleet.NodeCount](r.v, fleet.BucketNodeCounts, c.Name)
	if err != nil {
		return out, nil, err
	}
	if published {
		out.NodeCount = &count.Count
	}
	if i := slices.IndexFunc(rollouts, func(r fleet.Rollout) bool { return !r.State.Terminal() }); i >= 0 {
		active := viewRollout(rollouts[i])
		out.Rollout = &active
	}
	out.Conditions, err = r.conditions(c)
	return out, rollouts, err
}

// running counts the connected Nodes by the Revision they run.
func running(nodes []fleet.NodeStatus) []runningView {
	counts := map[controlstore.Digest]int{}
	for _, n := range nodes {
		if n.Connected {
			counts[n.ActiveDigest]++
		}
	}
	out := []runningView{}
	for d, n := range counts {
		out = append(out, runningView{Digest: d, Nodes: n})
	}
	slices.SortFunc(out, func(a, b runningView) int {
		return cmp.Or(cmp.Compare(b.Nodes, a.Nodes), cmp.Compare(a.Digest.String(), b.Digest.String()))
	})
	return out
}

// targets returns the Revisions ruralz rollout start may name for a
// Cluster: the last fleet.TargetsKept complete there for the Environment
// it is in now.
func targets(v controlstore.View, c fleet.Cluster, rollouts []fleet.Rollout) []targetView {
	out := []targetView{}
	for _, r := range rollouts {
		if r.State != fleet.RolloutComplete || r.Environment != c.Spec.Environment ||
			slices.ContainsFunc(out, func(t targetView) bool { return t.Digest == r.Digest }) {
			continue
		}
		out = append(out, targetView{
			Digest: r.Digest, Rollout: r.ID, At: r.UpdatedAt, Source: r.Source, Tombstoned: fleet.Tombstoned(v, r.Environment, r.Digest),
		})
		if len(out) == fleet.TargetsKept {
			break
		}
	}
	return out
}

// listClusters lists the Clusters the principal's roles cover.
func (s *Server) listClusters(w http.ResponseWriter, req *request) error {
	reported := map[string][]fleet.NodeStatus{}
	for _, n := range s.nodes("") {
		reported[n.Cluster] = append(reported[n.Cluster], n)
	}
	out := clusterPage{Clusters: []clusterView{}}
	if err := s.read(func(v controlstore.View) error {
		all, err := fleet.List[fleet.Cluster](v, fleet.BucketClusters, "")
		if err != nil {
			return err
		}
		environment := req.r.URL.Query().Get("environment")
		all = slices.DeleteFunc(all, func(c fleet.Cluster) bool {
			return !req.covers(c.Spec.Environment, c.Name) || environment != "" && c.Spec.Environment != environment
		})
		page, next, err := paged(req.r, all, false, func(c fleet.Cluster) string { return c.Name })
		if err != nil {
			return err
		}
		reader, err := newClusterReader(v, s.o.Live)
		if err != nil {
			return err
		}
		for _, c := range page {
			view, _, err := reader.view(c, reported[c.Name])
			if err != nil {
				return err
			}
			out.Clusters = append(out.Clusters, view)
		}
		out.Next = next
		return nil
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}

// getCluster answers one Cluster with its rollback targets.
func (s *Server) getCluster(w http.ResponseWriter, req *request) error {
	name := req.r.PathValue("name")
	nodes := s.nodes(name)
	out := clusterDetail{}
	if err := s.read(func(v controlstore.View) error {
		c, _, ok, err := fleet.Get[fleet.Cluster](v, fleet.BucketClusters, name)
		if err != nil {
			return err
		}
		if err := req.allow(req.op.Role, c.Spec.Environment, name); err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: Cluster %s", access.ErrNotFound, name)
		}
		reader, err := newClusterReader(v, s.o.Live)
		if err != nil {
			return err
		}
		view, rollouts, err := reader.view(c, nodes)
		if err != nil {
			return err
		}
		out.clusterView, out.Targets = view, targets(v, c, rollouts)
		return nil
	}); err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, out)
}
