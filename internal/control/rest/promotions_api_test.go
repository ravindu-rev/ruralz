// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/config/schemaidx"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/errcode"
	"github.com/ravindu-rev/ruralz/pkg/config/v1alpha1"
)

// definitions puts a promotion of definition changes.
func (r *fleetRig) definitions(t *testing.T, n int, changes ...fleet.DefinitionChange) {
	t.Helper()
	r.put(t, fleet.BucketPromotions, ulid(n), fleet.Promotion{
		ID: ulid(n), Kind: fleet.PromotionDefinitions, Changes: changes, Source: commitOf("c9"), State: fleet.PromotionAwaitingApproval, Needs: 2, At: r.clk.Now(), UpdatedAt: r.clk.Now(),
	})
}

// TestPromotions shows the promotions of Revisions and of definitions, one
// awaiting approval with what it changes in each Cluster.
func TestPromotions(t *testing.T) {
	r := newFleetRig(t)
	viewer := r.scoped(t, "vic", access.RoleViewer, access.Global())
	at := r.clk.Now()
	r.put(t, fleet.BucketPromotions, ulid(1), fleet.Promotion{ID: ulid(1), Kind: fleet.PromotionRevision, Environment: "dev", Digest: digestOf("a"), Source: commitOf("c1"), State: fleet.PromotionComplete, At: at, UpdatedAt: at, StartedAt: at})
	r.put(t, fleet.BucketPromotions, ulid(2), fleet.Promotion{
		ID: ulid(2), Kind: fleet.PromotionRevision, Environment: "prod", Digest: digestOf("b"), Source: commitOf("c2"), State: fleet.PromotionAwaitingApproval, Reason: "waits for approval", Needs: 2,
		Approvals: []fleet.Approval{{User: "bob", At: at}}, RequestedBy: "ada", At: at, UpdatedAt: at,
	})
	r.definitions(t, 3,
		fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "prod", Environment: &v1alpha1.EnvironmentSpec{}, Relaxes: []string{"requireApproval"}, Before: &v1alpha1.EnvironmentSpec{Overlay: "x"}, Rebuilds: true, Authors: []fleet.Author{{User: "ada"}}},
		fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "prod-us"},
		fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "lab", Cluster: &v1alpha1.ClusterSpec{Environment: "dev"}})
	r.engine.impacts = []rollout.ClusterImpact{
		{Cluster: "prod-eu", From: digestOf("a"), Impact: rollout.Impact{Classes: schemaidx.ImpactTraffic}}, {Cluster: "prod-us", Impact: rollout.Impact{Unknown: true}},
	}
	const now = `"2026-12-01T12:00:00Z"`
	first := `"id":"` + ulid(1) + `","kind":"revision","environment":"dev","digest":"<a>","source":` + sourceJSON("c1") + `,"state":"complete","needs":0,"approvals":[],"at":` + now + `,"updatedAt":` + now + `,"startedAt":` + now
	second := `"id":"` + ulid(2) + `","kind":"revision","environment":"prod","digest":"<b>","source":` + sourceJSON("c2") + `,"state":"awaiting-approval","reason":"waits for approval","needs":2,
		"approvals":[{"user":"bob","at":` + now + `}],"requestedBy":"ada","at":` + now + `,"updatedAt":` + now
	third := `"id":"` + ulid(3) + `","kind":"definitions","source":` + sourceJSON("c9") + `,"state":"awaiting-approval","needs":2,"approvals":[],"at":` + now + `,"updatedAt":` + now + `,"changes":[
		{"kind":"Environment","name":"prod","environment":{},"relaxes":["requireApproval"]},{"kind":"Cluster","name":"prod-us","deleted":true,"relaxes":[]},
		{"kind":"Cluster","name":"lab","cluster":{"environment":"dev"},"relaxes":[]}]`
	r.get(t, "/api/v1/promotions", viewer).is(t, "all", http.StatusOK, `{"promotions":[{`+third+`},{`+second+`},{`+first+`}]}`)
	r.get(t, "/api/v1/promotions?limit=1", viewer).is(t, "the first page", http.StatusOK, `{"promotions":[{`+third+`}],"next":"`+ulid(3)+`"}`)
	r.get(t, "/api/v1/promotions?environment=dev&state=complete", viewer).is(t, "those of dev that are complete", http.StatusOK, `{"promotions":[{`+first+`}]}`)
	if got := r.get(t, "/api/v1/promotions?environment=dev", viewer).names(t, "promotions", "id"); got != ulid(3)+" "+ulid(1) {
		t.Errorf("the promotions that act on dev are %s", got)
	}
	r.get(t, "/api/v1/promotions/"+ulid(1), viewer).is(t, "a complete one", http.StatusOK, `{`+first+`}`)
	r.get(t, "/api/v1/promotions/"+ulid(3), viewer).is(t, "definitions", http.StatusOK, `{`+third+`}`)
	if calls := r.engine.took(); calls != "" {
		t.Errorf("answers without an impact took %q", calls)
	}
	r.get(t, "/api/v1/promotions/"+ulid(2), viewer).is(t, "one awaiting approval", http.StatusOK, `{`+second+`,"impact":[
		{"cluster":"prod-eu","from":"<a>","impacts":["traffic"],"grantsCapability":false,"unknown":false},{"cluster":"prod-us","impacts":[],"grantsCapability":false,"unknown":true}]}`)
	r.engine.took()
	r.refuses(t, []refusal{
		{name: "an unknown state", method: http.MethodGet, path: "/api/v1/promotions?state=approved", token: viewer, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "an unknown one", method: http.MethodGet, path: "/api/v1/promotions/" + ulid(7), token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
	})
}

// TestPromotionScope: a promotion of definitions is one decision, so it
// needs the role for every Environment and Cluster it changes, a moved
// Cluster's both.
func TestPromotionScope(t *testing.T) {
	r := newFleetRig(t)
	at := r.clk.Now()
	r.put(t, fleet.BucketPromotions, ulid(1), fleet.Promotion{ID: ulid(1), Kind: fleet.PromotionRevision, Environment: "prod", Digest: digestOf("b"), State: fleet.PromotionStopped, At: at, UpdatedAt: at})
	in := func(environment string) *v1alpha1.ClusterSpec { return &v1alpha1.ClusterSpec{Environment: environment} }
	r.definitions(t, 2, fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "prod"})
	r.definitions(t, 3, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "prod-eu", Cluster: in("prod")})
	r.definitions(t, 4, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "prod-eu", Cluster: in("dev")})
	r.definitions(t, 5, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "dev-1", Cluster: in("prod")})
	r.definitions(t, 6, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "prod-eu"}, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "dev-1"})
	r.definitions(t, 7, fleet.DefinitionChange{Kind: v1alpha1.KindCluster, Name: "gone"})
	for name, tt := range map[string]struct {
		scopes []access.Scope
		want   []int
	}{
		"global":        {[]access.Scope{access.Global()}, []int{7, 6, 5, 4, 3, 2, 1}},
		"prod":          {[]access.Scope{environmentScope("prod")}, []int{3, 2, 1}},
		"dev":           {[]access.Scope{environmentScope("dev")}, nil},
		"dev-and-prod":  {[]access.Scope{environmentScope("dev"), environmentScope("prod")}, []int{6, 5, 4, 3, 2, 1}},
		"prod-eu":       {[]access.Scope{clusterScope("prod-eu")}, []int{4, 3}},
		"gone":          {[]access.Scope{clusterScope("gone")}, []int{7}},
		"prod-eu-dev-1": {[]access.Scope{clusterScope("prod-eu"), clusterScope("dev-1")}, []int{6, 5, 4, 3}},
	} {
		var grants []access.Grant
		for _, s := range tt.scopes {
			grants = append(grants, access.Grant{Role: access.RoleViewer, Scope: s}, access.Grant{Role: access.RoleApprover, Scope: s})
		}
		token := r.granted(t, "u-"+name, grants...)
		var ids []string
		for _, i := range tt.want {
			ids = append(ids, ulid(i))
		}
		if got := r.get(t, "/api/v1/promotions", token).names(t, "promotions", "id"); got != strings.Join(ids, " ") {
			t.Errorf("a viewer of %s sees %s, want %v", name, got, ids)
		}
		for i := range 7 {
			id := ulid(i + 1)
			want := http.StatusForbidden
			for _, w := range tt.want {
				if w == i+1 {
					want = http.StatusOK
				}
			}
			if a := r.get(t, "/api/v1/promotions/"+id, token); a.status != want {
				t.Errorf("promotion %d answers %s with %d, want %d", i+1, name, a.status, want)
			}
			body := "{}"
			if i == 0 {
				body = `{"digest":"` + digestOf("b").String() + `"}`
			}
			if a := r.act(t, "/api/v1/promotions/"+id+"/approve", token, "u-"+name, body); a.status != want {
				t.Errorf("%s approves promotion %d with %d %s, want %d", name, i+1, a.status, a.body, want)
			}
		}
	}
}

// TestDecidePromotions hands each decision to the engine as the user who
// made it, on the Revision they were shown.
func TestDecidePromotions(t *testing.T) {
	r := newFleetRig(t)
	at, d := r.clk.Now(), digestOf("b").String()
	rec := fleet.Promotion{ID: ulid(1), Kind: fleet.PromotionRevision, Environment: "prod", Digest: digestOf("b"), Source: commitOf("c2"), State: fleet.PromotionAwaitingApproval, Needs: 1, At: at, UpdatedAt: at}
	r.put(t, fleet.BucketPromotions, ulid(1), rec)
	r.definitions(t, 2, fleet.DefinitionChange{Kind: v1alpha1.KindEnvironment, Name: "prod", Environment: &v1alpha1.EnvironmentSpec{}})
	rec.State = fleet.PromotionQueued
	r.engine.promotion = rec
	approver, operator := r.scoped(t, "bob", access.RoleApprover, environmentScope("prod")), r.scoped(t, "ada", access.RoleOperator, environmentScope("prod"))
	other := r.scoped(t, "dan", access.RoleApprover, environmentScope("dev"))
	zero := strings.Repeat("0", 64)
	path := func(n int, action string) string { return "/api/v1/promotions/" + ulid(n) + "/" + action }
	for _, tt := range []struct{ name, path, token, stepUp, body, call string }{
		{"approve", path(1, "approve"), approver, "bob", `{"digest":"` + d + `"}`, "approve promotion " + ulid(1) + " " + d + " by bob as approver token"},
		{"reject", path(1, "reject"), approver, "", `{"digest":"` + d + `","reason":"too late"}`, "reject promotion " + ulid(1) + " " + d + " too late by bob as approver token"},
		{"retry", path(1, "retry"), operator, "", "", "retry promotion " + ulid(1) + " by ada as operator token"},
		{"approve definitions", path(2, "approve"), approver, "bob", `{}`, "approve promotion " + ulid(2) + " sha256:" + zero + " by bob as approver token"},
		{"reject definitions", path(2, "reject"), approver, "", `{"reason":"no"}`, "reject promotion " + ulid(2) + " sha256:" + zero + " no by bob as approver token"},
	} {
		var got promotionView
		if r.act(t, tt.path, tt.token, tt.stepUp, tt.body).into(t, http.StatusOK, &got); got.ID != ulid(1) || got.State != fleet.PromotionQueued {
			t.Errorf("%s answers %+v", tt.name, got)
		}
		if call := r.engine.took(); call != tt.call {
			t.Errorf("%s reached the engine as %q, want %q", tt.name, call, tt.call)
		}
	}
	r.refuses(t, []refusal{
		{name: "an operator approves", method: http.MethodPost, path: path(1, "approve"), token: operator, stepUp: "ada", body: `{"digest":"` + d + `"}`, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "another Environment's approver", method: http.MethodPost, path: path(1, "approve"), token: other, stepUp: "dan", body: `{"digest":"` + d + `"}`, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an approval without step-up", method: http.MethodPost, path: path(1, "approve"), token: approver, body: `{"digest":"` + d + `"}`, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an approval without a digest", method: http.MethodPost, path: path(1, "approve"), token: approver, stepUp: "bob", body: `{}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "an approval without a body", method: http.MethodPost, path: path(1, "approve"), token: approver, stepUp: "bob", status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "a rejection without a digest", method: http.MethodPost, path: path(1, "reject"), token: approver, body: `{"reason":"no"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "definitions with a digest", method: http.MethodPost, path: path(2, "approve"), token: approver, stepUp: "bob", body: `{"digest":"` + d + `"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "an approver retries", method: http.MethodPost, path: path(1, "retry"), token: approver, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an unknown one", method: http.MethodPost, path: path(8, "retry"), token: operator, status: http.StatusNotFound, code: access.CodeInvalid},
	})
	r.engine.err = errcode.Errorf(access.CodeDenied, "bob wrote it")
	if a := r.act(t, path(1, "approve"), approver, "bob", `{"digest":"`+d+`"}`); a.status != http.StatusForbidden || a.Code != access.CodeDenied || a.StepUp {
		t.Errorf("an author's approval answers %d %s", a.status, a.body)
	}
}
