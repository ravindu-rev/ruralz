// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/revocation"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestRevocationsWithoutFeeds: a server that keeps no feeds answers every
// revocations operation with RZ-CP-020, not a panic.
func TestRevocationsWithoutFeeds(t *testing.T) {
	s := &Server{o: Options{Logger: discard()}}
	handlers := revocationsResource().handlers(s)
	admin := access.Principal{Kind: access.KindSession, User: "sec", Grants: []access.Grant{{Role: access.RoleSecurityAdmin, Scope: access.Global()}}}
	for _, op := range revocationsResource().operations {
		h := handlers[op.Name]
		if h == nil {
			t.Fatalf("%s has no handler", op.Name)
		}
		r := httptest.NewRequestWithContext(t.Context(), op.Method, op.Path, strings.NewReader(`{"cluster":"prod-eu","item":{},"reason":"x"}`))
		r.SetPathValue("entryId", "prod-eu.7")
		err := h(httptest.NewRecorder(), &request{r: r, op: op, principal: admin})
		if code, _ := errcode.CodeOf(err); code != revocation.CodeUnavailable {
			t.Errorf("%s = %v, want %s", op.Name, err, revocation.CodeUnavailable)
		}
	}
	if len(handlers) != len(revocationsResource().operations) {
		t.Errorf("%d handlers for %d operations", len(handlers), len(revocationsResource().operations))
	}
}

// TestRevocationsNeedTheirRole: the operations are the security-admin's,
// bound to any scope, and the writes ask for step-up.
func TestRevocationsNeedTheirRole(t *testing.T) {
	for _, op := range revocationsResource().operations {
		if op.Role != access.RoleSecurityAdmin || !op.Scoped || op.Placing != Leader || op.StepUp != (op.Method != http.MethodGet) || op.TokenStepUp || op.Bootstrap || op.Public {
			t.Errorf("%s = %+v", op.Name, op)
		}
	}
}
