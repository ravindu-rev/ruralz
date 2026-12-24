// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
)

// TestEnvironments shows each Environment with its definition, its
// Clusters and whether they differ, its newest Revision and that change's
// conditions, and the promotions under way.
func TestEnvironments(t *testing.T) {
	r := newFleetRig(t)
	viewer := r.scoped(t, "vic", access.RoleViewer, access.Global())
	a, b := digestOf("a"), digestOf("b")
	r.record(t, "dev", a, fleet.RevisionMeta{Source: commitOf("c1")})
	r.record(t, "dev", b, fleet.RevisionMeta{Source: commitOf("c2")})
	r.promote(t, "dev-1", b)
	r.promote(t, "dev-2", a)
	at := r.clk.Now()
	for i, rec := range []fleet.Build{
		{Source: commitOf("c1"), Digest: a, Diagnostics: json.RawMessage(`[{"code":"RZ-CFG-002","severity":"warning","message":"old"}]`)},
		{Source: commitOf("c2"), Digest: b, Diagnostics: json.RawMessage(`[{"code":"RZ-CFG-002","severity":"warning","message":"new"}]`)},
	} {
		rec.ID, rec.Environment, rec.At, rec.Levels = ulid(i), "dev", at, map[string]uint32{"ruralz/v1alpha1": 2}
		r.put(t, fleet.BucketBuilds, fleet.Key("dev", rec.ID), rec)
	}
	r.put(t, fleet.BucketRollouts, fleet.Key("dev-1", ulid(1)), fleet.Rollout{ID: ulid(1), Cluster: "dev-1", Environment: "dev", Digest: b, State: fleet.RolloutComplete})
	r.put(t, fleet.BucketRollouts, fleet.Key("dev-2", ulid(2)), fleet.Rollout{ID: ulid(2), Cluster: "dev-2", Environment: "dev", Digest: b, State: fleet.RolloutCanary})
	for i, p := range []struct {
		environment string
		state       fleet.PromotionState
	}{
		{"dev", fleet.PromotionStopped},
		{"dev", fleet.PromotionComplete},
		{"dev", fleet.PromotionRunning},
		{"prod", fleet.PromotionComplete},
		{"prod", fleet.PromotionStopped},
		{"prod", fleet.PromotionReplaced},
		{"prod", fleet.PromotionRejected},
	} {
		r.put(t, fleet.BucketPromotions, ulid(10+i), fleet.Promotion{
			ID: ulid(10 + i), Kind: fleet.PromotionRevision, Environment: p.environment, Digest: b, Source: commitOf("c2"), State: p.state, At: at, UpdatedAt: at,
		})
	}
	promotion := func(id, environment, state string) string {
		return `{"id":"` + id + `","kind":"revision","environment":"` + environment + `","digest":"<b>","source":` + sourceJSON("c2") +
			`,"state":"` + state + `","needs":0,"approvals":[],"at":"2026-12-01T12:00:00Z","updatedAt":"2026-12-01T12:00:00Z"}`
	}
	dev := `"name":"dev","spec":{"variables":{"ORDERS_ADDR":"orders.dev:80"}},"source":` + sourceJSON("defs") + `,"at":"2026-12-01T12:00:00Z","revision":"<b>",
		"clusters":[{"name":"dev-1","promoted":"<b>"},{"name":"dev-2","promoted":"<a>"}],"mixed":true,
		"conditions":[{"type":"Accepted","status":"True","reason":"Accepted"},{"type":"ResolvedRefs","status":"True","reason":"ResolvedRefs"},
			{"type":"Programmed","status":"False","reason":"RolloutPending","message":"the Rollout to Cluster dev-2 is canary"}],
		"promotions":[` + promotion(ulid(12), "dev", "running") + `]`
	prod := `"name":"prod","spec":{"promotion":{"from":"dev","requireApproval":true},"variables":{"ORDERS_ADDR":"orders.prod:80"}},"source":` + sourceJSON("defs") + `,"at":"2026-12-01T12:00:00Z",
		"clusters":[{"name":"prod-eu"},{"name":"prod-us"}],"mixed":false,
		"conditions":[{"type":"Accepted","status":"True","reason":"Accepted"},{"type":"ResolvedRefs","status":"True","reason":"ResolvedRefs"},
			{"type":"Programmed","status":"False","reason":"RolloutPending","message":"no Revision was built yet"}],
		"promotions":[` + promotion(ulid(14), "prod", "stopped") + `]`
	r.get(t, "/api/v1/environments", viewer).is(t, "every Environment", http.StatusOK, `{"environments":[{`+dev+`},{`+prod+`}]}`)
	r.get(t, "/api/v1/environments?limit=1", viewer).is(t, "the first page", http.StatusOK, `{"environments":[{`+dev+`}],"next":"dev"}`)
	r.get(t, "/api/v1/environments?limit=1&cursor=dev", viewer).is(t, "the last page", http.StatusOK, `{"environments":[{`+prod+`}]}`)
	r.get(t, "/api/v1/environments/dev", viewer).is(t, "dev", http.StatusOK, `{`+dev+`,"builds":[
		{"id":"`+ulid(1)+`","source":`+sourceJSON("c2")+`,"at":"2026-12-01T12:00:00Z","schemaLevels":{"ruralz/v1alpha1":2},"digest":"<b>","diagnostics":[{"code":"RZ-CFG-002","severity":"warning","message":"new"}]},
		{"id":"`+ulid(0)+`","source":`+sourceJSON("c1")+`,"at":"2026-12-01T12:00:00Z","schemaLevels":{"ruralz/v1alpha1":2},"digest":"<a>"}]}`)
	r.get(t, "/api/v1/environments/prod", viewer).is(t, "prod", http.StatusOK, `{`+prod+`,"builds":[]}`)

	// Nobody retries a stopped promotion once a newer one waits, and nothing
	// is under way once that one completed.
	var got environmentDetail
	r.put(t, fleet.BucketPromotions, ulid(20), fleet.Promotion{ID: ulid(20), Kind: fleet.PromotionRevision, Environment: "prod", State: fleet.PromotionAwaitingApproval})
	if r.get(t, "/api/v1/environments/prod", viewer).into(t, http.StatusOK, &got); len(got.Promotions) != 1 || got.Promotions[0].ID != ulid(20) {
		t.Errorf("while a newer promotion waits prod shows %+v", got.Promotions)
	}
	r.put(t, fleet.BucketPromotions, ulid(20), fleet.Promotion{ID: ulid(20), Kind: fleet.PromotionRevision, Environment: "prod", State: fleet.PromotionComplete})
	got = environmentDetail{}
	if r.get(t, "/api/v1/environments/prod", viewer).into(t, http.StatusOK, &got); len(got.Promotions) != 0 {
		t.Errorf("once a newer promotion completed prod shows %+v", got.Promotions)
	}
	// The newest build failed: its findings are the conditions.
	r.put(t, fleet.BucketBuilds, fleet.Key("dev", ulid(3)), fleet.Build{
		ID: ulid(3), Environment: "dev", Source: commitOf("c3"), At: at, Code: "RZ-CFG-009", Retry: true,
		Diagnostics: json.RawMessage(`[{"code":"RZ-CFG-009","severity":"error","message":"no Upstream orders"}]`),
	})
	got = environmentDetail{}
	r.get(t, "/api/v1/environments/dev", viewer).into(t, http.StatusOK, &got)
	if c := got.Conditions; len(c) != 3 || c[1].Reason != fleet.ReasonRefNotFound || c[2].Message != "commit c3 has no Revision" {
		t.Errorf("the conditions of a failed build are %+v", c)
	}
	if n := got.Builds[0]; n.Code != "RZ-CFG-009" || !n.Retry || !n.Digest.IsZero() || n.Diagnostics == nil || got.Revision != b {
		t.Errorf("the failed build is %+v beside Revision %s", n, got.Revision)
	}

	scoped, cluster := r.scoped(t, "eve", access.RoleViewer, access.Scope{Kind: access.ScopeEnvironment, Name: "prod"}), r.scoped(t, "eu", access.RoleViewer, access.Scope{Kind: access.ScopeCluster, Name: "prod-eu"})
	if got := r.get(t, "/api/v1/environments", scoped).names(t, "environments", "name"); got != "prod" {
		t.Errorf("a viewer of prod sees %q", got)
	}
	if got := r.get(t, "/api/v1/environments", cluster).names(t, "environments", "name"); got != "" {
		t.Errorf("a viewer of one Cluster sees %q", got)
	}
	r.refuses(t, []refusal{
		{name: "an unknown Environment", method: http.MethodGet, path: "/api/v1/environments/qa", token: viewer, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "another Environment", method: http.MethodGet, path: "/api/v1/environments/dev", token: scoped, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an Environment they may not know of", method: http.MethodGet, path: "/api/v1/environments/qa", token: scoped, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "the Environment of their Cluster", method: http.MethodGet, path: "/api/v1/environments/prod", token: cluster, status: http.StatusForbidden, code: access.CodeDenied},
		{name: "a bad limit", method: http.MethodGet, path: "/api/v1/environments?limit=0", token: viewer, status: http.StatusBadRequest, code: access.CodeInvalid},
	})
}
