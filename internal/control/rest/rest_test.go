// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/controlstore"
	"github.com/ravindu-rev/ruralz/internal/controlstream"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestThrottle locks a user or source at its tenth failure within ten
// minutes, for ten minutes, and counts the minute's failures.
func TestThrottle(t *testing.T) {
	clk := clocktest.New(time.Date(2027, 1, 4, 0, 0, 0, 0, time.UTC))
	th := newThrottle(clk)
	alice := keysOf("alice", "10.0.0.1:5000")
	for range 9 {
		th.fail(alice)
	}
	if th.locked(alice) {
		t.Fatal("locked after nine failures")
	}
	th.fail(alice)
	if !th.locked(alice) || !th.locked(keysOf("bob", "10.0.0.1:6000")) || th.locked(keysOf("carol", "10.0.0.2:1")) {
		t.Error("the tenth failure did not lock the user and the source alone")
	}
	th.refused()
	if n := th.takeMinute(); n != 11 {
		t.Errorf("takeMinute = %d, want 11", n)
	}
	if n := th.takeMinute(); n != 0 {
		t.Errorf("a second takeMinute = %d", n)
	}
	clk.Advance(throttleLock)
	if th.locked(alice) {
		t.Error("the lock outlived ten minutes")
	}
	bob := keysOf("bob", "10.0.0.9:1")
	for range 9 {
		th.fail(bob)
	}
	clk.Advance(throttleWindow)
	th.fail(bob)
	if th.locked(bob) {
		t.Error("failures older than the window still counted")
	}
}

// TestProblem maps errors to their status, code and step-up flag.
func TestProblem(t *testing.T) {
	s := &Server{o: Options{}}
	s.o.Logger = discard()
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
		stepUp bool
	}{
		"step-up":        {&stepUpError{}, http.StatusForbidden, access.CodeDenied, true},
		"not found":      {fmt.Errorf("%w: user x", access.ErrNotFound), http.StatusNotFound, access.CodeInvalid, false},
		"exists":         {fmt.Errorf("%w: user x", access.ErrExists), http.StatusConflict, access.CodeInvalid, false},
		"authentication": {errcode.Errorf(access.CodeAuthentication, "no"), http.StatusUnauthorized, access.CodeAuthentication, false},
		"no leader":      {controlstore.Errorf(controlstore.ErrNoLeader, "x"), http.StatusServiceUnavailable, controlstore.CodeNoLeader, false},
		"finalize":       {controlstore.Errorf(controlstore.ErrFinalize, "x"), http.StatusConflict, controlstore.CodeFinalize, false},
		"too large":      {&http.MaxBytesError{Limit: MaxBody}, http.StatusRequestEntityTooLarge, access.CodeInvalid, false},
		"invalid":        {fmt.Errorf("%w: x", controlstore.ErrInvalid), http.StatusBadRequest, access.CodeInvalid, false},
		"anything else":  {errors.New("boom"), http.StatusInternalServerError, controlstore.CodeNoLeader, false},
		"a gate":         {errcode.Errorf("RZ-CP-005", "x"), http.StatusConflict, "RZ-CP-005", false},
		"refused trust":  {errcode.Errorf("RZ-CP-024", "x"), http.StatusUnprocessableEntity, "RZ-CP-024", false},
		"a failed fetch": {errcode.Errorf("RZ-CP-011", "x"), http.StatusBadGateway, "RZ-CP-011", false},
		"a bad Bundle":   {errcode.Errorf("RZ-CFG-006", "x"), http.StatusUnprocessableEntity, "RZ-CFG-006", false},
		"a bad webhook":  {errcode.Errorf("RZ-CP-018", "x"), http.StatusUnauthorized, "RZ-CP-018", false},
		"a full feed":    {errcode.Errorf("RZ-CP-022", "x"), http.StatusConflict, "RZ-CP-022", false},
		"a lost feed":    {errcode.Errorf("RZ-CP-020", "x"), http.StatusServiceUnavailable, "RZ-CP-020", false},
		"shed":           {errcode.Errorf(controlstream.CodeShed, "x"), http.StatusServiceUnavailable, controlstream.CodeShed, false},
	} {
		rec := httptest.NewRecorder()
		s.problem(rec, "rid", 0, tc.err)
		var doc problemDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if rec.Code != tc.status || doc.Code != tc.code || doc.StepUp != tc.stepUp || doc.RequestID != "rid" || rec.Header().Get("Content-Type") != "application/problem+json" {
			t.Errorf("%s: %d %+v", name, rec.Code, doc)
		}
		if tc.status == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") != challenge {
			t.Errorf("%s: no challenge", name)
		}
		if got := rec.Header().Get("Retry-After") != ""; got != (tc.code == controlstream.CodeShed) {
			t.Errorf("%s: Retry-After set is %v", name, got)
		}
	}
}

// refusedBundle is an error with diagnostics.
type refusedBundle struct{ error }

func (refusedBundle) Diagnostics() json.RawMessage {
	return json.RawMessage(`[{"code":"RZ-CFG-006","message":"a <name> & no more"}]`)
}

func (r refusedBundle) Unwrap() error { return r.error }

// TestProblemCarriesDiagnostics: a refused Bundle's problem document
// carries its diagnostics, in the bytes ruralz prints.
func TestProblemCarriesDiagnostics(t *testing.T) {
	s := &Server{o: Options{Logger: discard()}}
	rec := httptest.NewRecorder()
	s.problem(rec, "rid", 0, fmt.Errorf("push: %w", refusedBundle{errcode.Errorf("RZ-CFG-006", "unknown field")}))
	var doc problemDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Code != "RZ-CFG-006" || !bytes.Equal(doc.Diagnostics, refusedBundle{}.Diagnostics()) {
		t.Errorf("problem = %+v with %s, want the diagnostics", doc, doc.Diagnostics)
	}
}

// TestAnswersKeepText: an answer holds <, > and & as they are, so the
// diagnostics in it are the bytes ruralz prints.
func TestAnswersKeepText(t *testing.T) {
	rec := httptest.NewRecorder()
	want := checkedChange{Diagnostics: refusedBundle{}.Diagnostics()}
	if err := writeJSON(rec, http.StatusOK, want); err != nil {
		t.Fatal(err)
	}
	if body := rec.Body.Bytes(); !bytes.Contains(body, want.Diagnostics) || !bytes.HasSuffix(body, []byte("}\n")) || bytes.Count(body, []byte("\n")) != 1 {
		t.Errorf("the answer is %q, want %s in it, on one line", body, want.Diagnostics)
	}
	if err := writeJSON(httptest.NewRecorder(), http.StatusOK, func() {}); err == nil {
		t.Error("writeJSON wrote a function")
	}
}

// TestAuthorizeScopes: a scoped operation admits its role in any scope,
// and any other needs it globally; its handler then checks the scope the
// request names.
func TestAuthorizeScopes(t *testing.T) {
	s := &Server{o: Options{Logger: discard()}}
	eu := access.Principal{Kind: access.KindSession, User: "ana", Grants: []access.Grant{
		{Role: access.RoleOperator, Scope: access.Scope{Kind: access.ScopeCluster, Name: "prod-eu"}},
	}}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	for _, tc := range []struct {
		name  string
		op    Operation
		admit bool
	}{
		{"scoped", Operation{Name: "rollouts.list", Role: access.RoleViewer, Scoped: true}, true},
		{"scoped, another role", Operation{Name: "rollouts.list", Role: access.RoleApprover, Scoped: true}, false},
		{"global", Operation{Name: "replicas.list", Role: access.RoleViewer}, false},
		{"no role", Operation{Name: "session.delete"}, true},
	} {
		err := s.authorize(t.Context(), &request{r: r, op: tc.op, principal: eu})
		if got, _ := errcode.CodeOf(err); (err == nil) != tc.admit || (!tc.admit && got != access.CodeDenied) {
			t.Errorf("%s: authorize = %v, want admitted %v", tc.name, err, tc.admit)
		}
	}
	q := &request{r: r, op: Operation{Name: "rollouts.pause", Role: access.RoleOperator, Scoped: true}, principal: eu}
	if err := q.allow(access.RoleOperator, "prod", "prod-eu"); err != nil {
		t.Errorf("allow in its own Cluster = %v", err)
	}
	for _, scope := range [][2]string{{"prod", "prod-us"}, {"prod", ""}} {
		if got, _ := errcode.CodeOf(q.allow(access.RoleOperator, scope[0], scope[1])); got != access.CodeDenied {
			t.Errorf("allow in %v = %q, want %s", scope, got, access.CodeDenied)
		}
	}
	if !q.covers("prod", "prod-eu") || q.covers("prod", "prod-us") {
		t.Error("covers does not follow the principal's scope")
	}
}

// TestPaged cuts pages in both orders, goes on after a cursor whose item
// is gone, and refuses a bad limit.
func TestPaged(t *testing.T) {
	desc, asc := []string{"05", "04", "03", "02", "01"}, []string{"a", "b", "d"}
	self := func(s string) string { return s }
	for _, tc := range []struct {
		name, query string
		items       []string
		descending  bool
		want        []string
		next        string
	}{
		{"all", "", desc, true, desc, ""},
		{"first page", "?limit=2", desc, true, []string{"05", "04"}, "04"},
		{"second page", "?limit=2&cursor=04", desc, true, []string{"03", "02"}, "02"},
		{"last page", "?limit=2&cursor=02", desc, true, []string{"01"}, ""},
		{"a full last page", "?limit=2&cursor=03", desc, true, []string{"02", "01"}, ""},
		{"after the end", "?cursor=01", desc, true, []string{}, ""},
		{"by name", "?limit=1&cursor=a", asc, false, []string{"b"}, "b"},
		{"after a deleted item", "?cursor=c", asc, false, []string{"d"}, ""},
		{"nothing", "", nil, true, []string{}, ""},
	} {
		page, next, err := paged(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/"+tc.query, nil), tc.items, tc.descending, self)
		if err != nil || page == nil || !slices.Equal(page, tc.want) || next != tc.next {
			t.Errorf("%s: paged = %v, %q, %v, want %v, %q", tc.name, page, next, err, tc.want, tc.next)
		}
	}
	for _, limit := range []string{"0", "1001", "x"} {
		_, _, err := paged(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?limit="+limit, nil), desc, true, self)
		if got, _ := errcode.CodeOf(err); got != access.CodeInvalid {
			t.Errorf("limit %s = %v, want %s", limit, err, access.CodeInvalid)
		}
	}
}

// codeOf returns err's RZ code.
func codeOf(err error) string {
	code, _ := errcode.CodeOf(err)
	return code
}

// discard returns a logger that drops everything.
func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }
