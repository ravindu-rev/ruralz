// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"maps"
	"slices"
)

// Operation is one row of the operation registry
// (docs/architecture/04-control-plane-and-gitops.md "API summary"): its
// name, the metric label and token scope name; its route; the role it
// needs, globally unless Scoped; whether it needs step-up TOTP; where it
// runs; and whether the bootstrap credential may call it.
type Operation struct {
	Name   string
	Method string
	Path   string
	Role   string
	// Scoped operations act on an Environment or a Cluster, or list what
	// belongs to one: a principal that holds the role in any scope may call
	// them, and the handler checks the scope of what the request names with
	// allow, or lists only what covers returns true for.
	Scoped  bool
	StepUp  bool
	Placing Placing
	// MaxBody bounds the request body; zero is that of an operation that
	// reads none.
	MaxBody int64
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

// resource is one resource of the API: its operations and their handlers
// by operation name. Each resource has its own file.
type resource struct {
	operations []Operation
	handlers   func(*Server) map[string]handler
}

// resources returns the resources this build serves.
func resources() []resource {
	return []resource{
		nodesResource(),
		documentResource(), sessionResource(), accessResource(), auditResource(), replicasResource(), controlStoreResource(), backupResource(),
		trustResource(),
		revocationsResource(),
		revisionsPushResource(), changesResource(), hooksResource(), sourcesResource(),
		environmentsResource(), clustersResource(), revisionsResource(), promotionsResource(), rolloutsResource(), driftResource(),
	}
}

// Operations returns the operation registry, the operations this build
// serves.
func Operations() []Operation {
	var out []Operation
	for _, r := range resources() {
		out = append(out, r.operations...)
	}
	return slices.Clip(out)
}

// handlers returns every operation's handler.
func handlers(s *Server) map[string]handler {
	out := map[string]handler{}
	for _, r := range resources() {
		maps.Copy(out, r.handlers(s))
	}
	return out
}
