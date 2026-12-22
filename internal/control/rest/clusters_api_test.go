// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"strconv"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// TestClusters shows what each Cluster's Nodes are served and run, with its
// published Node count and the Rollout under way.
func TestClusters(t *testing.T) {
	r := newFleetRig(t)
	viewer := r.scoped(t, "vic", access.RoleViewer, access.Global())
	a, b, c := digestOf("a"), digestOf("b"), digestOf("c")
	canary := v1alpha1.RolloutStrategyCanary
	r.put(t, fleet.BucketClusters, "prod-eu", fleet.Cluster{
		Name: "prod-eu", Spec: v1alpha1.ClusterSpec{Environment: "prod", Region: "eu-west-1", Rollout: &v1alpha1.ClusterRollout{Strategy: &canary}}, Source: commitOf("defs"), At: r.clk.Now(),
	})
	for _, d := range []controlstore.Digest{a, b} {
		r.record(t, "prod", d, fleet.RevisionMeta{Source: commitOf("c1")})
	}
	r.assign(t, "prod-eu", "prod", a, b)
	r.promote(t, "prod-eu", a)
	r.put(t, fleet.BucketDeliveries, "prod-eu", fleet.Delivery{Cluster: "prod-eu", Environment: "prod", Epoch: 7, Target: 2, Base: 1, Rollout: ulid(2)})
	r.put(t, fleet.BucketNodeCounts, "prod-eu", fleet.NodeCount{Cluster: "prod-eu", Count: 4, At: r.clk.Now()})
	// A delivery of another storeEpoch serves nothing.
	r.assign(t, "prod-us", "prod", a)
	r.put(t, fleet.BucketDeliveries, "prod-us", fleet.Delivery{Cluster: "prod-us", Environment: "prod", Epoch: 6, Target: 1})
	r.put(t, fleet.BucketRollouts, fleet.Key("prod-eu", ulid(1)), fleet.Rollout{ID: ulid(1), Cluster: "prod-eu", Environment: "prod", Digest: a, State: fleet.RolloutComplete, Source: commitOf("c1"), UpdatedAt: r.clk.Now()})
	r.put(t, fleet.BucketRollouts, fleet.Key("prod-eu", ulid(2)), fleet.Rollout{
		ID: ulid(2), Cluster: "prod-eu", Environment: "prod", Digest: b, Previous: a, Promotion: ulid(9), Source: commitOf("c2"), State: fleet.RolloutCanary,
		Strategy: canary, At: r.clk.Now(), UpdatedAt: r.clk.Now(), StartedAt: r.clk.Now(), Members: 4, Batches: 3, Dispatched: 1,
	})
	node := func(id int, cluster string, connected bool, d controlstore.Digest) fleet.NodeStatus {
		return fleet.NodeStatus{NodeID: ulid(id), Cluster: cluster, Connected: connected, ActiveDigest: d}
	}
	r.o.Live = liveNodes{
		node(1, "prod-eu", true, a), node(2, "prod-eu", true, a), node(3, "prod-eu", true, b), node(4, "prod-eu", false, b), node(5, "prod-eu", true, controlstore.Digest{}),
		node(6, "prod-us", true, c), node(7, "dev-1", true, c),
	}
	const unbuilt = `"conditions":[{"type":"Accepted","status":"True","reason":"Accepted"},{"type":"ResolvedRefs","status":"True","reason":"ResolvedRefs"},
			{"type":"Programmed","status":"False","reason":"RolloutPending","message":"no Revision was built yet"}]`
	eu := `"name":"prod-eu","environment":"prod","spec":{"environment":"prod","region":"eu-west-1","rollout":{"strategy":"canary"}},"source":` + sourceJSON("defs") + `,"at":"2026-12-01T12:00:00Z",
		"strategy":"canary","promoted":"<a>","assigned":"<b>","base":"<a>","nodeCount":4,"connected":4,"running":[{"digest":"<a>","nodes":2},{"nodes":1},{"digest":"<b>","nodes":1}],` + unbuilt + `,
		"rollout":{"id":"` + ulid(2) + `","cluster":"prod-eu","environment":"prod","digest":"<b>","previous":"<a>","promotion":"` + ulid(9) + `","source":` + sourceJSON("c2") + `,
			"state":"canary","strategy":"canary","at":"2026-12-01T12:00:00Z","updatedAt":"2026-12-01T12:00:00Z","startedAt":"2026-12-01T12:00:00Z","nodes":4,"batches":3,"dispatched":1}`
	us := `"name":"prod-us","environment":"prod","spec":{"environment":"prod"},"source":` + sourceJSON("defs") + `,"at":"2026-12-01T12:00:00Z",
		"strategy":"all-at-once","connected":1,"running":[{"digest":"<c>","nodes":1}],` + unbuilt
	r.get(t, "/api/v1/clusters?environment=prod", viewer).is(t, "the Clusters of prod", http.StatusOK, `{"clusters":[{`+eu+`},{`+us+`}]}`)
	r.get(t, "/api/v1/clusters?environment=prod&limit=1", viewer).is(t, "the first page", http.StatusOK, `{"clusters":[{`+eu+`}],"next":"prod-eu"}`)
	r.get(t, "/api/v1/clusters?environment=prod&limit=1&cursor=prod-eu", viewer).is(t, "the last page", http.StatusOK, `{"clusters":[{`+us+`}]}`)
	r.get(t, "/api/v1/clusters/prod-eu", viewer).is(t, "prod-eu", http.StatusOK, `{`+eu+`,"targets":[{"digest":"<a>","rollout":"`+ulid(1)+`","at":"2026-12-01T12:00:00Z","source":`+sourceJSON("c1")+`,"tombstoned":false}]}`)
	r.get(t, "/api/v1/clusters/prod-us", viewer).is(t, "prod-us", http.StatusOK, `{`+us+`,"targets":[]}`)
	if got := r.get(t, "/api/v1/clusters", viewer).names(t, "clusters", "name"); got != "dev-1 dev-2 prod-eu prod-us" {
		t.Errorf("a global viewer sees %q", got)
	}
	r.o.Live = nil
	var got clusterDetail
	if r.get(t, "/api/v1/clusters/dev-1", viewer).into(t, http.StatusOK, &got); got.Connected != 0 || len(got.Running) != 0 {
		t.Errorf("without a Control Stream dev-1 is %+v", got)
	}

	prod, cluster := r.scoped(t, "eve", access.RoleViewer, access.Scope{Kind: access.ScopeEnvironment, Name: "prod"}), r.scoped(t, "eu", access.RoleViewer, access.Scope{Kind: access.ScopeCluster, Name: "prod-eu"})
	if got := r.get(t, "/api/v1/clusters", prod).names(t, "clusters", "name"); got != "prod-eu prod-us" {
		t.Errorf("a viewer of prod sees %q", got)
	}
	if got := r.get(t, "/api/v1/clusters", cluster).names(t, "clusters", "name"); got != "prod-eu" {
		t.Errorf("a viewer of one Cluster sees %q", got)
	}
	r.get(t, "/api/v1/clusters/prod-eu", cluster).into(t, http.StatusOK, &got)
	r.refuses(t, []refusal{
		{name: "an unknown Cluster", method: http.MethodGet, path: "/api/v1/clusters/lab", token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "a Cluster of another Environment", method: http.MethodGet, path: "/api/v1/clusters/dev-1", token: prod, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "a Cluster they may not know of", method: http.MethodGet, path: "/api/v1/clusters/lab", token: prod, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "the other Cluster", method: http.MethodGet, path: "/api/v1/clusters/prod-us", token: cluster, status: http.StatusForbidden, code: access.CodeDenied},
	})
}

// TestClusterConditions shows the conditions of the newest change of a
// Cluster's Environment, each Cluster with those of its own Rollout.
func TestClusterConditions(t *testing.T) {
	r := newFleetRig(t)
	viewer := r.scoped(t, "vic", access.RoleViewer, access.Global())
	a := digestOf("a")
	r.record(t, "prod", a, fleet.RevisionMeta{Source: commitOf("c1")})
	r.put(t, fleet.BucketBuilds, fleet.Key("prod", ulid(1)), fleet.Build{ID: ulid(1), Environment: "prod", Source: commitOf("c1"), Digest: a})
	r.put(t, fleet.BucketRollouts, fleet.Key("prod-eu", ulid(1)), fleet.Rollout{ID: ulid(1), Cluster: "prod-eu", Environment: "prod", Digest: a, State: fleet.RolloutComplete})
	r.put(t, fleet.BucketRollouts, fleet.Key("prod-us", ulid(2)), fleet.Rollout{ID: ulid(2), Cluster: "prod-us", Environment: "prod", Digest: a, State: fleet.RolloutFailed})
	programmed := func(name string) fleet.Condition {
		t.Helper()
		var got clusterDetail
		r.get(t, "/api/v1/clusters/"+name, viewer).into(t, http.StatusOK, &got)
		if len(got.Conditions) != 3 || got.Conditions[2].Type != fleet.ConditionProgrammed {
			t.Fatalf("%s has the conditions %+v", name, got.Conditions)
		}
		return got.Conditions[2]
	}
	if c := programmed("prod-eu"); c.Status != fleet.ConditionTrue {
		t.Errorf("where its Rollout is complete the Revision is %+v", c)
	}
	if c := programmed("prod-us"); c.Reason != fleet.ReasonRolloutFailed || c.Message != "the Rollout to Cluster prod-us is failed" {
		t.Errorf("where its Rollout failed the Revision is %+v", c)
	}
	if c := programmed("dev-1"); c.Message != "no Revision was built yet" {
		t.Errorf("before a build of its Environment a Cluster's Revision is %+v", c)
	}
	// A connected Node that refuses the Revision says so while it is rolled
	// out, in its own Cluster only.
	r.put(t, fleet.BucketRollouts, fleet.Key("prod-us", ulid(3)), fleet.Rollout{ID: ulid(3), Cluster: "prod-us", Environment: "prod", Digest: a, State: fleet.RolloutCanary})
	r.o.Live = liveNodes{{NodeID: ulid(1), Cluster: "prod-us", Connected: true, Nack: &fleet.NodeNack{Code: "RZ-PLG-004", Assignment: fleet.AssignmentRef{Digest: a}}}}
	if c := programmed("prod-us"); c.Reason != fleet.ReasonNodeNack || c.Message != "the Rollout to Cluster prod-us is canary: a Node refuses the Revision with RZ-PLG-004" {
		t.Errorf("while a Node refuses it the Revision is %+v", c)
	}
	if c := programmed("prod-eu"); c.Status != fleet.ConditionTrue {
		t.Errorf("beside the Cluster of a Node that refuses it the Revision is %+v", c)
	}
	var page clusterPage
	r.get(t, "/api/v1/clusters?environment=prod", viewer).into(t, http.StatusOK, &page)
	if len(page.Clusters) != 2 || page.Clusters[0].Conditions[2].Status != fleet.ConditionTrue || page.Clusters[1].Conditions[2].Status != fleet.ConditionFalse {
		t.Errorf("the list has the Clusters %+v", page.Clusters)
	}
}

// TestClusterTargets lists the last ten distinct Revisions complete in a
// Cluster for the Environment it is in now, each with its last complete
// Rollout, and marks a tombstoned one.
func TestClusterTargets(t *testing.T) {
	r := newFleetRig(t)
	viewer := r.scoped(t, "vic", access.RoleViewer, access.Global())
	complete := func(n int, environment, name string, state fleet.RolloutState) {
		t.Helper()
		r.put(t, fleet.BucketRollouts, fleet.Key("prod-eu", ulid(n)), fleet.Rollout{ID: ulid(n), Cluster: "prod-eu", Environment: environment, Digest: digestOf(name), State: state})
	}
	for n := range 12 {
		complete(n, "prod", "r"+strconv.Itoa(n), fleet.RolloutComplete)
	}
	complete(12, "prod", "r3", fleet.RolloutComplete)
	complete(13, "prod", "failed", fleet.RolloutFailed)
	complete(14, "dev", "moved", fleet.RolloutComplete)
	r.put(t, fleet.BucketTombstones, fleet.Key("prod", digestOf("r11").String()), fleet.Tombstone{Environment: "prod", Digest: digestOf("r11")})
	r.put(t, fleet.BucketTombstones, fleet.Key("dev", digestOf("r10").String()), fleet.Tombstone{Environment: "dev", Digest: digestOf("r10")})
	var got clusterDetail
	r.get(t, "/api/v1/clusters/prod-eu", viewer).into(t, http.StatusOK, &got)
	want := []struct{ name, rollout string }{
		{"r3", ulid(12)}, {"r11", ulid(11)}, {"r10", ulid(10)}, {"r9", ulid(9)}, {"r8", ulid(8)}, {"r7", ulid(7)}, {"r6", ulid(6)}, {"r5", ulid(5)}, {"r4", ulid(4)}, {"r2", ulid(2)},
	}
	if len(got.Targets) != len(want) {
		t.Fatalf("the targets are %+v, want %d", got.Targets, len(want))
	}
	for i, w := range want {
		if g := got.Targets[i]; g.Digest != digestOf(w.name) || g.Rollout != w.rollout || g.Tombstoned != (w.name == "r11") {
			t.Errorf("target %d is %+v, want %s of Rollout %s", i, g, w.name, w.rollout)
		}
	}
}
