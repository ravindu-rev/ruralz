// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/fleet"
	"github.com/ravindu-rev/ruralz/internal/control/rollout"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstore/raft"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestDrift lists what the engine found and the replicas that apply another
// process configuration than the leader, critical first.
func TestDrift(t *testing.T) {
	r := newFleetRig(t)
	at := r.clk.Now()
	store := r.o.Store.(fleetStore)
	store.reports = []raft.LiveReport{
		{ServerID: "r1", BinaryVersion: "0.2.0", ConfigDigest: "sha256:one", At: at},
		{ServerID: "r2", BinaryVersion: "0.2.0", ConfigDigest: "sha256:two", At: at},
		{ServerID: "r3", BinaryVersion: "0.2.0", ConfigDigest: "sha256:one", At: at},
		{ServerID: "r4", BinaryVersion: "0.1.9", At: at},
	}
	r.o.Store = store
	r.engine.drift = []rollout.Drift{
		{Kind: rollout.DriftLaggard, Severity: rollout.SeverityWarning, Cluster: "prod-eu", Environment: "prod", NodeID: ulid(2), Since: at, Digest: digestOf("a").String(), Expected: digestOf("b").String(), Detail: "it runs another Revision", Quarantined: true},
		{Kind: rollout.DriftBuild, Severity: rollout.SeverityWarning, Environment: "prod", Code: "RZ-CFG-009", Detail: "the build failed"},
		{Kind: rollout.DriftTampering, Severity: rollout.SeverityCritical, Cluster: "prod-us", Environment: "prod", NodeID: ulid(3), Code: "RZ-CFG-027", Detail: "the re-hash failed"},
		{Kind: rollout.DriftGit, Severity: rollout.SeverityWarning, Cluster: "dev-1", Environment: "dev", Detail: "the promoted Revision was pushed"},
	}
	tampering := `{"kind":"tampering","severity":"critical","cluster":"prod-us","environment":"prod","nodeId":"` + ulid(3) + `","code":"RZ-CFG-027","detail":"the re-hash failed"}`
	build := `{"kind":"failed-build","severity":"warning","environment":"prod","code":"RZ-CFG-009","detail":"the build failed"}`
	git := `{"kind":"git-divergence","severity":"warning","cluster":"dev-1","environment":"dev","detail":"the promoted Revision was pushed"}`
	laggard := `{"kind":"laggard","severity":"warning","cluster":"prod-eu","environment":"prod","nodeId":"` + ulid(2) + `","since":"2026-12-01T12:00:00Z","digest":"<a>","expected":"<b>","detail":"it runs another Revision","quarantined":true}`
	config := `{"kind":"process-configuration","severity":"warning","serverId":"r2","digest":"sha256:two","expected":"sha256:one","detail":"replica r2 applies another process configuration than the leader"}`
	viewer := r.scoped(t, "vic", access.RoleViewer, access.Global())
	r.get(t, "/api/v1/drift", viewer).is(t, "all", http.StatusOK, `{"drift":[`+tampering+`,`+build+`,`+git+`,`+laggard+`,`+config+`]}`)
	var page driftPage
	if r.get(t, "/api/v1/drift?limit=2", viewer).into(t, http.StatusOK, &page); len(page.Drift) != 2 || page.Next == "" {
		t.Fatalf("the first page is %+v", page)
	}
	r.get(t, "/api/v1/drift?limit=3&cursor="+page.Next, viewer).is(t, "the last page", http.StatusOK, `{"drift":[`+git+`,`+laggard+`,`+config+`]}`)
	r.get(t, "/api/v1/drift", r.scoped(t, "eve", access.RoleViewer, environmentScope("prod"))).is(t, "to a viewer of prod", http.StatusOK, `{"drift":[`+tampering+`,`+build+`,`+laggard+`]}`)
	r.get(t, "/api/v1/drift", r.scoped(t, "eu", access.RoleViewer, clusterScope("prod-eu"))).is(t, "to a viewer of one Cluster", http.StatusOK, `{"drift":[`+laggard+`]}`)

	// Nothing tells what the leader applies until it reported itself.
	store.reports = store.reports[1:]
	r.o.Store, r.engine.drift = store, nil
	r.get(t, "/api/v1/drift", viewer).is(t, "before the leader's report", http.StatusOK, `{"drift":[]}`)
	r.engine.err = errcode.Errorf(controlstore.CodeNoLeader, "the term ended")
	if a := r.get(t, "/api/v1/drift", viewer); a.status != http.StatusServiceUnavailable || a.Code != controlstore.CodeNoLeader {
		t.Errorf("an engine that stopped leading answers %d %s", a.status, a.body)
	}
}

// TestActOnDrift re-delivers to a Node or quarantines it, for an operator
// of its Cluster.
func TestActOnDrift(t *testing.T) {
	r := newFleetRig(t)
	r.put(t, fleet.BucketNodes, ulid(1), fleet.Node{ID: ulid(1), Cluster: "prod-eu", Environment: "prod"})
	operator, other, viewer := r.scoped(t, "ada", access.RoleOperator, clusterScope("prod-eu")), r.scoped(t, "dan", access.RoleOperator, environmentScope("dev")), r.scoped(t, "vic", access.RoleViewer, access.Global())
	const path = "/api/v1/drift"
	body := func(more string) string { return `{"nodeId":"` + ulid(1) + `",` + more + `}` }
	for _, tt := range []struct{ body, call string }{
		{body(`"action":"redeliver"`), "redeliver " + ulid(1) + " by ada as operator token"},
		{body(`"action":"quarantine","reason":"odd disk"`), "quarantine " + ulid(1) + " odd disk by ada as operator token"},
		{body(`"action":"quarantine"`), "quarantine " + ulid(1) + "  by ada as operator token"},
	} {
		if a := r.act(t, path, operator, "", tt.body); a.status != http.StatusNoContent || len(a.body) != 0 {
			t.Errorf("%s answers %d %s", tt.body, a.status, a.body)
		}
		if got := r.engine.took(); got != tt.call {
			t.Errorf("%s reached the engine as %q, want %q", tt.body, got, tt.call)
		}
	}
	r.refuses(t, []refusal{
		{name: "a viewer acts", method: http.MethodPost, path: path, token: viewer, body: body(`"action":"redeliver"`), status: http.StatusForbidden, code: access.CodeDenied},
		{name: "another Environment's operator", method: http.MethodPost, path: path, token: other, body: body(`"action":"redeliver"`), status: http.StatusForbidden, code: access.CodeDenied},
		{name: "an unknown Node", method: http.MethodPost, path: path, token: operator, body: `{"nodeId":"` + ulid(9) + `","action":"redeliver"}`, status: http.StatusNotFound, code: access.CodeInvalid},
		{name: "no Node", method: http.MethodPost, path: path, token: operator, body: `{"action":"redeliver"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "no action", method: http.MethodPost, path: path, token: operator, body: `{"nodeId":"` + ulid(1) + `"}`, status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "another action", method: http.MethodPost, path: path, token: operator, body: body(`"action":"restart"`), status: http.StatusBadRequest, code: access.CodeInvalid},
		{name: "a reason to re-deliver", method: http.MethodPost, path: path, token: operator, body: body(`"action":"redeliver","reason":"x"`), status: http.StatusBadRequest, code: access.CodeInvalid},
	})
	r.engine.err = errcode.Errorf(rollout.CodeTransition, "the Node is owed nothing")
	if a := r.act(t, path, operator, "", body(`"action":"redeliver"`)); a.status != http.StatusConflict || a.Code != rollout.CodeTransition {
		t.Errorf("a refused re-delivery answers %d %s", a.status, a.body)
	}
}
