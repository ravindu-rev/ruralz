// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package control

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/rest"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
)

// TestConsoleServed: 8090 serves Ruralz Console's page under /console to
// anyone, with the browser's limits, and leaves every other path to the
// REST API, whose answers need a credential.
func TestConsoleServed(t *testing.T) {
	h := newHarness(t)
	c := h.firstServe("").client(t)
	for _, tc := range []struct {
		path    string
		status  int
		landed  string
		console bool
	}{
		{"/console", http.StatusOK, "/console/", true},
		{"/console/access/tokens", http.StatusOK, "/console/access/tokens", true},
		{"/console/assets/none.js", http.StatusNotFound, "/console/assets/none.js", true},
		{"/consoles", http.StatusNotFound, "/consoles", false},
		{"/api/v1/session", http.StatusUnauthorized, "/api/v1/session", false},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+c.n.r.lns[0].Addr().String()+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status || resp.Request.URL.Path != tc.landed {
			t.Errorf("%s = %d at %s, want %d at %s", tc.path, resp.StatusCode, resp.Request.URL.Path, tc.status, tc.landed)
		}
		if got := strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'"); got != tc.console {
			t.Errorf("%s came from Ruralz Console: %v, want %v", tc.path, got, tc.console)
		}
		if tc.console && tc.status == http.StatusOK && !strings.Contains(string(body), "Ruralz Console") {
			t.Errorf("%s answers %q", tc.path, body)
		}
	}
}

// principalAnswer is what GET /api/v1/session answers.
type principalAnswer struct {
	Kind       string         `json:"kind"`
	User       string         `json:"user"`
	Grants     []access.Grant `json:"grants"`
	Operations []string       `json:"operations"`
	Expires    time.Time      `json:"expires"`
}

// scopedUser creates and enrolls an account with one grant, as root, and
// signs it in.
func (h *harness) scopedUser(t *testing.T, b *bootstrapped, name string, g access.Grant) session {
	t.Helper()
	h.nextStep()
	rep := b.c.call(http.MethodPost, "/api/v1/access/users", map[string]any{"name": name, "grants": []access.Grant{g}},
		with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
	if rep.status != http.StatusCreated {
		t.Fatalf("create %s = %d %s", name, rep.status, rep.body)
	}
	var made struct {
		EnrollToken string `json:"enrollToken"`
	}
	rep.json(t, &made)
	s, in := b.c.login(name, password, h.totpFor(t, b.c.enroll(made.EnrollToken)))
	if in.status != http.StatusCreated {
		t.Fatalf("%s login = %d %s", name, in.status, in.body)
	}
	return s
}

// TestRESTSession: any session or API token reads who it acts as, its
// scoped grants and its end, without a role; the bootstrap credential, a
// token limited to other operations and a request without a credential do
// not.
func TestRESTSession(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	eu := access.Grant{Role: access.RoleOperator, Scope: access.Scope{Kind: access.ScopeCluster, Name: "prod-eu"}}
	s := h.scopedUser(t, b, "ana", eu)
	var got principalAnswer
	rep := b.c.call(http.MethodGet, "/api/v1/session", nil, s.headers())
	rep.json(t, &got)
	if rep.status != http.StatusOK || got.Kind != access.KindSession || got.User != "ana" || !slices.Equal(got.Grants, []access.Grant{eu}) || got.Operations != nil {
		t.Errorf("a session's principal = %d %s", rep.status, rep.body)
	}
	if want := h.clk.Now().Add(access.SessionLifetime); !got.Expires.Equal(want) {
		t.Errorf("the session ends at %s, want %s", got.Expires, want)
	}
	got = principalAnswer{}
	rep = b.c.call(http.MethodGet, "/api/v1/session", nil, bearer(b.adminToken))
	rep.json(t, &got)
	if rep.status != http.StatusOK || got.Kind != access.KindToken || got.User != "root" || len(got.Grants) != 1 || got.Grants[0].Role != access.RoleAdmin || got.Expires.IsZero() {
		t.Errorf("a token's principal = %d %s", rep.status, rep.body)
	}
	mint := func(body map[string]any) string {
		h.nextStep()
		var tok struct {
			Token string `json:"token"`
		}
		rep := b.c.call(http.MethodPost, "/api/v1/access/tokens", body, with(bearer(b.adminToken), rest.HeaderTOTP, h.totpFor(t, b.adminURI)))
		if rep.status != http.StatusCreated {
			t.Fatalf("mint %v = %d %s", body, rep.status, rep.body)
		}
		rep.json(t, &tok)
		return tok.Token
	}
	if rep := b.c.call(http.MethodGet, "/api/v1/session", nil, bearer(mint(map[string]any{"user": "root", "operations": []string{"audit.list"}}))); rep.code() != access.CodeDenied {
		t.Errorf("a token limited to audit.list read its principal: %d %s", rep.status, rep.body)
	}
	got = principalAnswer{}
	limited := []string{"session.get", "audit.list"}
	b.c.call(http.MethodGet, "/api/v1/session", nil, bearer(mint(map[string]any{"user": "root", "operations": limited}))).json(t, &got)
	if !slices.Equal(got.Operations, limited) {
		t.Errorf("a limited token's operations = %v, want %v", got.Operations, limited)
	}
	if rep := b.c.call(http.MethodGet, "/api/v1/session", nil, nil); rep.status != http.StatusUnauthorized || rep.code() != access.CodeAuthentication {
		t.Errorf("no credential = %d %s", rep.status, rep.body)
	}
	b.c.call(http.MethodDelete, "/api/v1/session", nil, s.writes())
	if rep := b.c.call(http.MethodGet, "/api/v1/session", nil, s.headers()); rep.code() != access.CodeAuthentication {
		t.Errorf("a signed-out session = %d %s", rep.status, rep.body)
	}
}

// healthAnswer is what GET /api/v1/replicas/health answers.
type healthAnswer struct {
	Version   string `json:"version"`
	Voters    int    `json:"voters"`
	Majority  int    `json:"majority"`
	Reporting int    `json:"reporting"`
	Replicas  []struct {
		ServerID      string `json:"serverId"`
		Membership    string `json:"membership"`
		Leader        bool   `json:"leader"`
		Reporting     bool   `json:"reporting"`
		BinaryVersion string `json:"binaryVersion"`
		ConfigMatches bool   `json:"configMatches"`
	} `json:"replicas"`
}

// TestRESTReplicaHealth: a viewer reads the replicas' health, without the
// peer addresses that replicas.list gives an admin, and a viewer of one
// Environment, which has no replicas, reads neither.
func TestRESTReplicaHealth(t *testing.T) {
	h := newHarness(t)
	n := h.firstServe("")
	b := h.bootstrap(t, n)
	viewer := h.scopedUser(t, b, "vic", access.Grant{Role: access.RoleViewer, Scope: access.Global()})
	var got healthAnswer
	waitFor(t, "the leader's own report", func() bool {
		h.clk.Advance(raft5s())
		got = healthAnswer{}
		rep := b.c.call(http.MethodGet, "/api/v1/replicas/health", nil, viewer.headers())
		if rep.status != http.StatusOK {
			t.Fatalf("a viewer's health read = %d %s", rep.status, rep.body)
		}
		if strings.Contains(string(rep.body), n.advertise()) || strings.Contains(string(rep.body), "sha256:") {
			t.Fatalf("a viewer's health read holds an admin's facts: %s", rep.body)
		}
		rep.json(t, &got)
		return got.Reporting == 1
	})
	var version controlstore.Version
	_ = n.r.store.View(func(v controlstore.View) { version, _ = v.Version() })
	if got.Version != version.String() || got.Voters != 1 || got.Majority != 1 || len(got.Replicas) != 1 {
		t.Fatalf("health = %+v", got)
	}
	if r := got.Replicas[0]; r.ServerID != n.r.id || r.Membership != "voter" || !r.Leader || !r.Reporting || r.BinaryVersion == "" || !r.ConfigMatches {
		t.Errorf("replica = %+v", r)
	}
	if rep := b.c.call(http.MethodGet, "/api/v1/replicas", nil, viewer.headers()); rep.code() != access.CodeDenied {
		t.Errorf("a viewer listing replicas = %d %s", rep.status, rep.body)
	}
	prod := h.scopedUser(t, b, "pat", access.Grant{Role: access.RoleViewer, Scope: access.Scope{Kind: access.ScopeEnvironment, Name: "prod"}})
	if rep := b.c.call(http.MethodGet, "/api/v1/replicas/health", nil, prod.headers()); rep.code() != access.CodeDenied {
		t.Errorf("a viewer of one Environment reading the health = %d %s", rep.status, rep.body)
	}
}
