// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// environmentScope, clusterScope are scopes of one name.
func environmentScope(name string) access.Scope {
	return access.Scope{Kind: access.ScopeEnvironment, Name: name}
}

func clusterScope(name string) access.Scope {
	return access.Scope{Kind: access.ScopeCluster, Name: name}
}

// TestListRollouts lists the Rollouts of what the caller sees, newest first
// across Clusters.
func TestListRollouts(t *testing.T) {
	r := newFleetRig(t)
	for i, rec := range []struct {
		cluster, environment string
		state                fleet.RolloutState
	}{
		{"prod-eu", "prod", fleet.RolloutComplete},
		{"dev-1", "dev", fleet.RolloutFailed},
		{"prod-us", "prod", fleet.RolloutCanary},
		{"prod-eu", "prod", fleet.RolloutPaused},
	} {
		r.put(t, fleet.BucketRollouts, fleet.Key(rec.cluster, ulid(i)), fleet.Rollout{ID: ulid(i), Cluster: rec.cluster, Environment: rec.environment, Digest: digestOf("a"), State: rec.state})
	}
	viewer, prod, eu := r.scoped(t, "vic", access.RoleViewer, access.Global()), r.scoped(t, "eve", access.RoleViewer, environmentScope("prod")), r.scoped(t, "eu", access.RoleViewer, clusterScope("prod-eu"))
	for _, tt := range []struct {
		name, query, token string
		want               []int
	}{
		{"all", "", viewer, []int{3, 2, 1, 0}},
		{"a Cluster's", "?cluster=prod-eu", viewer, []int{3, 0}},
		{"no Cluster's", "?cluster=prod", viewer, nil},
		{"an Environment's", "?environment=prod", viewer, []int{3, 2, 0}},
		{"in a state", "?state=paused", viewer, []int{3}},
		{"of all three", "?cluster=prod-eu&environment=prod&state=complete", viewer, []int{0}},
		{"a page", "?limit=2&cursor=" + ulid(3), viewer, []int{2, 1}},
		{"to a viewer of prod", "", prod, []int{3, 2, 0}},
		{"to a viewer of one Cluster", "", eu, []int{3, 0}},
		{"another's", "?cluster=dev-1", eu, nil},
	} {
		var ids []string
		for _, i := range tt.want {
			ids = append(ids, ulid(i))
		}
		if got := r.get(t, "/api/v1/rollouts"+tt.query, tt.token).names(t, "rollouts", "id"); got != strings.Join(ids, " ") {
			t.Errorf("%s: the Rollouts are %s, want %v", tt.name, got, ids)
		}
	}
	var page rolloutPage
	if r.get(t, "/api/v1/rollouts?limit=3", viewer).into(t, http.StatusOK, &page); page.Next != ulid(1) {
		t.Errorf("the cursor after three is %q, want %s", page.Next, ulid(1))
	}
	r.refuses(t, []refusal{{name: "an unknown state", method: http.MethodGet, path: "/api/v1/rollouts?state=done", token: viewer, status: http.StatusBadRequest, code: access.CodeInvalid}})
}

// TestGetRollout answers where a Rollout stands: its record, its plan and
// gates, what it waits for, what a held revert changes, and the Nodes that
// need a look, the worst first and no more than maxOutstanding of them.
func TestGetRollout(t *testing.T) {
	r := newFleetRig(t)
	viewer, eu := r.scoped(t, "vic", access.RoleViewer, access.Global()), r.scoped(t, "eu", access.RoleViewer, clusterScope("prod-eu"))
	at, id := r.clk.Now(), ulid(1)
	bake := v1alpha1.Duration(5 * time.Minute)
	rec := fleet.Rollout{
		ID: id, Cluster: "prod-eu", Environment: "prod", Digest: digestOf("b"), Previous: digestOf("a"), Promotion: ulid(9), Source: commitOf("c2"),
		State: fleet.RolloutProgressing, Strategy: v1alpha1.RolloutStrategyCanary, At: at, UpdatedAt: at, StartedAt: at, Members: 6, Batches: 2, Dispatched: 2,
		Spec: &v1alpha1.ClusterRollout{Canary: &v1alpha1.Canary{Bake: &bake}}, Baseline: fleet.Baseline{Requests: 900, ServerErrors: 9, From: fleet.BaselineRecent},
		Gates: []fleet.GateResult{{Batch: 0, Outcome: fleet.GatePassed, At: at, Counters: fleet.Counters{Requests: 500, ServerErrors: 4}, External: []fleet.GateValue{{Name: "latency", Value: "0.2", Holds: true, At: at}}}},
	}
	r.put(t, fleet.BucketRollouts, fleet.Key("prod-eu", id), rec)
	member := func(n int, state rollout.MemberState) rollout.Member {
		return rollout.Member{NodeID: ulid(n), Batch: 1, State: state, Connected: true, Ready: true}
	}
	r.engine.progress = rollout.Progress{
		Rollout: rec, Code: "RZ-CFG-024", Waiting: "Node x serves a lower schema level", External: []fleet.GateValue{{Name: "latency", Error: "no value", At: at}},
		Batches: []rollout.Batch{{Nodes: 1, Dispatched: true, Acked: 1, Counters: fleet.Counters{Requests: 500, ServerErrors: 4}}, {Nodes: 5, Dispatched: true, Waiting: 1, Lagging: 1, GateEndsAt: at}},
		Members: []rollout.Member{
			member(1, rollout.MemberAck), member(2, rollout.MemberWaiting), member(3, rollout.MemberAbsent), member(4, rollout.MemberQuarantined),
			member(5, rollout.MemberLagging),
			{NodeID: ulid(6), Batch: 1, State: rollout.MemberNack, Code: "RZ-PLG-004", Detail: "no image", At: at, ActiveDigest: digestOf("a").String()},
			member(7, rollout.MemberQueued), member(8, rollout.MemberReturned), member(9, rollout.MemberWaiting),
		},
	}
	node := func(n int, state string) string {
		return `{"nodeId":"` + ulid(n) + `","batch":1,"state":"` + state + `","connected":true,"ready":true}`
	}
	const now = `"2026-12-01T12:00:00Z"`
	r.get(t, "/api/v1/rollouts/"+id, viewer).is(t, "a Rollout", http.StatusOK, `{"id":"`+id+`","cluster":"prod-eu","environment":"prod","digest":"<b>","previous":"<a>","promotion":"`+ulid(9)+`",
		"source":`+sourceJSON("c2")+`,"state":"progressing","strategy":"canary","at":`+now+`,"updatedAt":`+now+`,"startedAt":`+now+`,"nodes":6,"batches":2,"dispatched":2,
		"spec":{"canary":{"bake":"5m0s"}},"baseline":{"requests":900,"serverErrors":9,"from":"recent"},
		"plan":[{"nodes":1,"dispatched":true,"acked":1,"waiting":0,"lagging":0,"requests":500,"serverErrors":4,"rejections":0},
			{"nodes":5,"dispatched":true,"acked":0,"waiting":1,"lagging":1,"requests":0,"serverErrors":0,"rejections":0,"gateEndsAt":`+now+`}],
		"gates":[{"batch":0,"outcome":"passed","at":`+now+`,"requests":500,"serverErrors":4,"rejections":0,"external":[{"name":"latency","value":"0.2","holds":true,"at":`+now+`}]}],
		"waitsFor":{"code":"RZ-CFG-024","reason":"Node x serves a lower schema level","external":[{"name":"latency","holds":false,"error":"no value","at":`+now+`}]},
		"outstanding":[{"nodeId":"`+ulid(6)+`","batch":1,"state":"nack","code":"RZ-PLG-004","detail":"no image","at":`+now+`,"connected":false,"ready":false,"activeDigest":"<a>"},
			`+node(5, "lagging")+`,`+node(4, "quarantined")+`,`+node(2, "waiting")+`,`+node(9, "waiting")+`],"outstandingCount":5}`)
	if calls := r.engine.took(); calls != "progress "+id {
		t.Errorf("the answer took %q", calls)
	}

	// Many Nodes: the worst ones, and how many there are.
	r.engine.progress = rollout.Progress{Rollout: rec}
	for i := range maxOutstanding + 7 {
		r.engine.progress.Members = append(r.engine.progress.Members, member(i, rollout.MemberWaiting))
	}
	r.engine.progress.Members = append(r.engine.progress.Members, member(5000, rollout.MemberLagging))
	var got rolloutDetail
	r.get(t, "/api/v1/rollouts/"+id, eu).into(t, http.StatusOK, &got)
	if len(got.Outstanding) != maxOutstanding || got.OutstandingCount != maxOutstanding+8 || got.Outstanding[0].NodeID != ulid(5000) || got.Outstanding[1].NodeID != ulid(0) || got.WaitsFor != nil {
		t.Errorf("a Rollout of many Nodes names %d of %d from %s, waiting for %+v", len(got.Outstanding), got.OutstandingCount, got.Outstanding[0].NodeID, got.WaitsFor)
	}

	// Whether a pause ends by itself, and a resume that did not wait for
	// the Cluster's Nodes, decide what an operator may do next.
	short := rec
	short.State, short.PausedFrom, short.Short, short.AnyMembers = fleet.RolloutPaused, fleet.RolloutCanary, true, true
	short.Reason = "too few Nodes are connected"
	r.engine.progress = rollout.Progress{Rollout: short}
	got = rolloutDetail{}
	if r.get(t, "/api/v1/rollouts/"+id, viewer).into(t, http.StatusOK, &got); !got.Short || !got.AnyMembers || got.Reason != short.Reason {
		t.Errorf("a Rollout paused for too few Nodes is %+v", got.rolloutView)
	}

	// What a held revert changes is shown while it waits.
	r.engine.impact = rollout.Impact{Classes: schemaidx.ImpactSecurity | schemaidx.ImpactTraffic, CapabilityGrant: true}
	held := rec
	held.State, held.Promotion, held.StartedBy = fleet.RolloutPending, "", "ada"
	held.Held = &fleet.Held{Reasons: []fleet.HeldReason{fleet.HeldSecurityImpact}, Needs: 1}
	for _, tt := range []struct {
		name   string
		change func(*fleet.Rollout)
		impact []string
	}{
		{"held", func(*fleet.Rollout) {}, []string{"security", "traffic"}},
		{"released", func(rec *fleet.Rollout) {
			rec.Held = &fleet.Held{Reasons: rec.Held.Reasons, Needs: 1, Approvals: []fleet.Approval{{User: "bob"}}}
		}, nil},
		{"ended", func(rec *fleet.Rollout) { rec.State = fleet.RolloutFailed }, nil},
	} {
		is := held
		tt.change(&is)
		r.engine.progress = rollout.Progress{Rollout: is}
		got := rolloutDetail{}
		r.get(t, "/api/v1/rollouts/"+id, viewer).into(t, http.StatusOK, &got)
		if (got.Impact != nil) != (tt.impact != nil) || got.Impact != nil && (!slices.Equal(got.Impact.Impacts, tt.impact) || !got.Impact.GrantsCapability || got.Impact.Unknown) || got.Held == nil || got.StartedBy != "ada" {
			t.Errorf("a revert that is %s shows the impact %+v, want %v", tt.name, got.Impact, tt.impact)
		}
	}
	r.engine.took()

	r.put(t, fleet.BucketRollouts, fleet.Key("dev-1", ulid(2)), fleet.Rollout{ID: ulid(2), Cluster: "dev-1", Environment: "dev", State: fleet.RolloutPending})
	r.refuses(t, []refusal{
		{name: "an unknown Rollout", method: http.MethodGet, path: "/api/v1/rollouts/" + ulid(7), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "a part of an ID", method: http.MethodGet, path: "/api/v1/rollouts/" + id[1:], token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "another Cluster's", method: http.MethodGet, path: "/api/v1/rollouts/" + ulid(2), token: eu, status: http.StatusForbidden, code: access.CodeDenied},
	})
	r.engine.err = errcode.Errorf(controlstore.CodeNoLeader, "the term ended")
	if a := r.get(t, "/api/v1/rollouts/"+id, viewer); a.status != http.StatusServiceUnavailable || a.Code != controlstore.CodeNoLeader {
		t.Errorf("an engine that stopped leading answers %d %s", a.status, a.body)
	}
}

// TestOperateRollouts hands each action to the engine as the operator who
// asked for it, once they hold its role for the Rollout's Cluster and, where
// it needs one, a step-up.
func TestOperateRollouts(t *testing.T) {
	r := newFleetRig(t)
	id, d := ulid(1), digestOf("a").String()
	r.put(t, fleet.BucketRollouts, fleet.Key("prod-eu", id), fleet.Rollout{ID: id, Cluster: "prod-eu", Environment: "prod", Digest: digestOf("a"), State: fleet.RolloutPending})
	r.engine.rollout = fleet.Rollout{ID: id, Cluster: "prod-eu", Environment: "prod", Digest: digestOf("a"), State: fleet.RolloutPaused, PausedFrom: fleet.RolloutCanary, PausedBy: "ada", Reason: "paused by ada"}
	operator, approver := r.scoped(t, "ada", access.RoleOperator, environmentScope("prod")), r.scoped(t, "bob", access.RoleApprover, clusterScope("prod-eu"))
	viewer, dev := r.scoped(t, "vic", access.RoleViewer, access.Global()), r.scoped(t, "dan", access.RoleOperator, environmentScope("dev"))
	const path = "/api/v1/rollouts"
	start := `{"cluster":"prod-eu","digest":"` + d + `"}`
	view := `{"id":"` + id + `","cluster":"prod-eu","environment":"prod","digest":"<a>","source":{"kind":"","name":"","ref":"","time":"0001-01-01T00:00:00Z"},"state":"paused","strategy":"",
		"at":"0001-01-01T00:00:00Z","updatedAt":"0001-01-01T00:00:00Z","nodes":0,"batches":0,"dispatched":0,"pausedFrom":"canary","pausedBy":"ada","reason":"paused by ada"}`
	for _, tt := range []struct {
		name, path, token, stepUp, body string
		status                          int
		call                            string
	}{
		{"start", path, operator, "ada", start, http.StatusCreated, "start prod-eu " + d + " by ada as operator token"},
		{"pause", path + "/" + id + "/pause", operator, "", "", http.StatusOK, "pause " + id + " by ada as operator token"},
		{"resume", path + "/" + id + "/resume", operator, "", "", http.StatusOK, "resume " + id + " by ada as operator token"},
		{"rollback", path + "/" + id + "/rollback", operator, "", "", http.StatusOK, "rollback " + id + " by ada as operator token"},
		{"approve", path + "/" + id + "/approve", approver, "bob", `{"digest":"` + d + `"}`, http.StatusOK, "approve Rollout " + id + " " + d + " by bob as approver token"},
	} {
		r.act(t, tt.path, tt.token, tt.stepUp, tt.body).is(t, tt.name, tt.status, view)
		if got := r.engine.took(); got != tt.call {
			t.Errorf("%s reached the engine as %q, want %q", tt.name, got, tt.call)
		}
	}
	if a := r.act(t, path+"/"+id+"/reject", operator, "", `{"digest":"`+d+`","reason":"wrong one"}`); a.status != http.StatusNoContent || len(a.body) != 0 {
		t.Errorf("reject answers %d %s", a.status, a.body)
	}
	if got, want := r.engine.took(), "reject Rollout "+id+" "+d+" wrong one by ada as operator token"; got != want {
		t.Errorf("reject reached the engine as %q, want %q", got, want)
	}

	r.refuses(t, []refusal{
		{name: "a viewer starts one", method: http.MethodPost, path: path, token: viewer, stepUp: "vic", body: start, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "another Environment's operator starts one", method: http.MethodPost, path: path, token: dev, stepUp: "dan", body: start, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "a start in a Cluster they may not know of", method: http.MethodPost, path: path, token: operator, stepUp: "ada", body: strings.Replace(start, "prod-eu", "lab", 1), status: http.StatusForbidden, code: access.CodeDenied},
		{name: "a start without step-up", method: http.MethodPost, path: path, token: operator, body: start, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "a start without a Cluster", method: http.MethodPost, path: path, token: operator, stepUp: "ada", body: `{"digest":"` + d + `"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "a start without a digest", method: http.MethodPost, path: path, token: operator, stepUp: "ada", body: `{"cluster":"prod-eu"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "a start with a short digest", method: http.MethodPost, path: path, token: operator, stepUp: "ada", body: `{"cluster":"prod-eu","digest":"rev-0123456789ab"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "a start with an unknown member", method: http.MethodPost, path: path, token: operator, stepUp: "ada", body: strings.Replace(start, "{", `{"force":true,`, 1), status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "another Environment's operator pauses", method: http.MethodPost, path: path + "/" + id + "/pause", token: dev, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "a pause of an unknown one", method: http.MethodPost, path: path + "/" + ulid(8) + "/pause", token: operator, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "an operator approves", method: http.MethodPost, path: path + "/" + id + "/approve", token: operator, stepUp: "ada", body: `{"digest":"` + d + `"}`, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an approval without step-up", method: http.MethodPost, path: path + "/" + id + "/approve", token: approver, body: `{"digest":"` + d + `"}`, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an approval without a digest", method: http.MethodPost, path: path + "/" + id + "/approve", token: approver, stepUp: "bob", body: `{}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "a rejection without a digest", method: http.MethodPost, path: path + "/" + id + "/reject", token: operator, body: `{"reason":"no"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
	})
	global := r.scoped(t, "gus", access.RoleOperator, access.Global())
	if a := r.act(t, path, global, "gus", strings.Replace(start, "prod-eu", "lab", 1)); a.status != http.StatusNotFound || a.Code != access.CodeInvalid {
		t.Errorf("a start in an unknown Cluster answers %d %s", a.status, a.body)
	}

	// A held start is refused and names the Rollout it recorded.
	r.engine.err = errcode.Errorf(rollout.CodeHeld, "waits for another approver")
	if a := r.act(t, path, operator, "ada", start); a.status != http.StatusConflict || a.Code != rollout.CodeHeld || a.Rollout != id {
		t.Errorf("a held start answers %d %s", a.status, a.body)
	}
	r.engine.err, r.engine.rollout = errcode.Errorf(rollout.CodeActive, "another is active"), fleet.Rollout{}
	if a := r.act(t, path, operator, "ada", start); a.status != http.StatusConflict || a.Code != rollout.CodeActive || a.Rollout != "" {
		t.Errorf("a refused start answers %d %s", a.status, a.body)
	}
}

// TestWithoutEngine answers what the Rollout engine decides with the code
// of a server without a leader, where none runs.
func TestWithoutEngine(t *testing.T) {
	r := newFleetRig(t)
	r.o.Rollouts = nil
	root := r.scoped(t, "root", access.RoleAdmin, access.Global())
	approver := r.scoped(t, "bob", access.RoleApprover, access.Global())
	for _, op := range slices.Concat(rolloutsResource().operations, promotionsResource().operations, driftResource().operations) {
		if op.Name == "rollouts.list" || op.Name == "promotions.list" || op.Name == "promotions.get" {
			continue
		}
		token, user := root, "root"
		if op.Role == access.RoleApprover {
			token, user = approver, "bob"
		}
		a := r.send(t, op.Method, strings.Replace(op.Path, "{id}", ulid(1), 1), token, strings.NewReader("{}"), r.stepUp(user))
		if a.status != http.StatusServiceUnavailable || a.Code != controlstore.CodeNoLeader {
			t.Errorf("%s answers %d %s", op.Name, a.status, a.body)
		}
	}
}
