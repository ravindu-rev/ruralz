// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ravindu-rev/ruralz/internal/clock/clocktest"
	"github.com/ravindu-rev/ruralz/internal/control/access"
	"github.com/ravindu-rev/ruralz/internal/control/backup"
	"github.com/ravindu-rev/ruralz/internal/errcode"
)

// TestBackupAuthorization: a global admin alone takes and lists backups
// and reads the Node revocation list, without step-up; no other role, no
// admin of one Environment and no bootstrap credential does.
func TestBackupAuthorization(t *testing.T) {
	s := &Server{o: Options{Logger: discard()}}
	for _, op := range backupResource().operations {
		r := httptest.NewRequestWithContext(t.Context(), op.Method, op.Path, nil)
		admits := func(p access.Principal) error { return s.authorize(t.Context(), &request{r: r, op: op, principal: p}) }
		for _, role := range access.Roles() {
			err := admits(access.Principal{Kind: access.KindSession, User: "ana", Grants: []access.Grant{{Role: role, Scope: access.Global()}}})
			if code, _ := errcode.CodeOf(err); (err == nil) != (role == access.RoleAdmin) || err != nil && code != access.CodeDenied {
				t.Errorf("%s by %s = %v", op.Name, role, err)
			}
		}
		for name, p := range map[string]access.Principal{
			"an admin of one Environment": {Kind: access.KindSession, User: "ana", Grants: []access.Grant{{Role: access.RoleAdmin, Scope: access.Scope{Kind: access.ScopeEnvironment, Name: "prod"}}}},
			"the bootstrap credential":    {Kind: access.KindBootstrap},
			"a token scoped to another operation": {
				Kind: access.KindToken, User: "ana", Grants: []access.Grant{{Role: access.RoleAdmin, Scope: access.Global()}}, Operations: []string{"replicas.delete"},
			},
		} {
			if code, _ := errcode.CodeOf(admits(p)); code != access.CodeDenied {
				t.Errorf("%s by %s = %q, want %s", op.Name, name, code, access.CodeDenied)
			}
		}
		scoped := access.Principal{Kind: access.KindToken, User: "ana", Grants: []access.Grant{{Role: access.RoleAdmin, Scope: access.Global()}}, Operations: []string{op.Name}}
		if err := admits(scoped); err != nil {
			t.Errorf("%s by a token scoped to it = %v", op.Name, err)
		}
	}
}

// TestBackupsWithoutAService: a server that takes no backups answers
// RZ-CP-015 on every backup operation.
func TestBackupsWithoutAService(t *testing.T) {
	s := &Server{o: Options{Clock: clocktest.New(time.Unix(1, 0)), Logger: discard()}}
	for _, op := range backupResource().operations {
		rec := handle(t, s, op.Name)
		var doc problemDoc
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusInternalServerError || doc.Code != backup.CodeBackup {
			t.Errorf("%s = %d %s, want 500 %s", op.Name, rec.Code, doc.Code, backup.CodeBackup)
		}
	}
}
