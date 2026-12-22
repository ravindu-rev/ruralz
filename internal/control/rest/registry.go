// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"

	"github.com/ravindu-rev/ruralz/internal/control/access"
)

// Operation is one row of the operation registry
// (docs/architecture/04-control-plane-and-gitops.md "API summary"): its
// name, the metric label and token scope name; its route; the role it
// needs globally; whether it needs step-up TOTP; where it runs; and
// whether the bootstrap credential may call it.
type Operation struct {
	Name    string
	Method  string
	Path    string
	Role    string
	StepUp  bool
	Placing Placing
	// Public operations need no credential.
	Public bool
	// Bootstrap admits the bootstrap credential.
	Bootstrap bool
	// TokenStepUp lets an API token scoped to the operation stand in for
	// its step-up, as the replacement Job's token does for voter removal.
	TokenStepUp bool
}

// Placing is where an operation runs.
type Placing uint8

// Placings.
const (
	// Local operations read the replica's committed state.
	Local Placing = iota
	// Leader operations run on the leader: every write, and reads of the
	// leader's own state; a follower forwards them over 8092.
	Leader
)

// Operations returns the operation registry, the operations this build
// serves.
func Operations() []Operation {
	return []Operation{
		{Name: "openapi.get", Method: http.MethodGet, Path: "/api/v1/openapi.yaml", Role: access.RoleViewer},
		{Name: "session.create", Method: http.MethodPost, Path: "/api/v1/session", Placing: Leader, Public: true},
		{Name: "session.delete", Method: http.MethodDelete, Path: "/api/v1/session", Placing: Leader},
		{Name: "access.get", Method: http.MethodGet, Path: "/api/v1/access", Role: access.RoleAdmin},
		{Name: "access.users.create", Method: http.MethodPost, Path: "/api/v1/access/users", Role: access.RoleAdmin, StepUp: true, Placing: Leader, Bootstrap: true},
		{Name: "access.enroll", Method: http.MethodPost, Path: "/api/v1/access/enroll", Placing: Leader, Public: true},
		{Name: "access.users.delete", Method: http.MethodDelete, Path: "/api/v1/access/users/{name}", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
		{Name: "access.bindings.create", Method: http.MethodPost, Path: "/api/v1/access/bindings", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
		{Name: "access.bindings.delete", Method: http.MethodDelete, Path: "/api/v1/access/bindings/{id}", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
		{Name: "access.tokens.create", Method: http.MethodPost, Path: "/api/v1/access/tokens", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
		{Name: "access.tokens.delete", Method: http.MethodDelete, Path: "/api/v1/access/tokens/{id}", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
		{Name: "audit.list", Method: http.MethodGet, Path: "/api/v1/audit", Role: access.RoleAuditor},
		{Name: "audit.verify", Method: http.MethodGet, Path: "/api/v1/audit/verify", Role: access.RoleAuditor},
		{Name: "audit.export", Method: http.MethodGet, Path: "/api/v1/audit/export", Role: access.RoleAuditor},
		{Name: "replicas.list", Method: http.MethodGet, Path: "/api/v1/replicas", Role: access.RoleAdmin, Placing: Leader},
		{Name: "replicas.create", Method: http.MethodPost, Path: "/api/v1/replicas", Role: access.RoleAdmin, Placing: Leader, Bootstrap: true},
		{Name: "replicas.delete", Method: http.MethodDelete, Path: "/api/v1/replicas/{serverId}", Role: access.RoleAdmin, StepUp: true, Placing: Leader, TokenStepUp: true},
		{Name: "replicas.transfer", Method: http.MethodPost, Path: "/api/v1/replicas/{serverId}/transfer", Role: access.RoleAdmin, Placing: Leader},
		{Name: "backup.list", Method: http.MethodGet, Path: "/api/v1/backup", Role: access.RoleAdmin},
		{Name: "backup.create", Method: http.MethodPost, Path: "/api/v1/backup", Role: access.RoleAdmin, Placing: Leader},
		{Name: "backup.revocation-list", Method: http.MethodGet, Path: "/api/v1/backup/revocation-list", Role: access.RoleAdmin, Placing: Leader},
		{Name: "control-store.get", Method: http.MethodGet, Path: "/api/v1/control-store", Role: access.RoleAdmin, Placing: Leader},
		{Name: "control-store.finalize", Method: http.MethodPost, Path: "/api/v1/control-store/finalize", Role: access.RoleAdmin, StepUp: true, Placing: Leader},
	}
}
