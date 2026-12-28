// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import "context"

// Federation is a supergraph as the checks of a Bundle see it, which
// planner.Graph is. internal/config asks for no more than this, so it does not
// link the engine that a plan takes
// (docs/engineering/02-repository-layout-and-conventions.md "Package layers").
// It is safe for concurrent use.
type Federation interface {
	// Mapping returns a Finding for each subgraph that is not among mapped, the
	// keys of a Route's graphql.subgraphs, and for each of these that names no
	// subgraph. It has the name in Finding.Subgraph.
	Mapping(mapped []string) []Finding
	// Check returns nil when some request can run the operation o, a document
	// of the Bundle, under the limits l and with most bytes of memory, and
	// otherwise why none can: an *Error, or the error of ctx. The memory is
	// BudgetBytes of the Gateway's limits.maxRequestBodyBytes.
	Check(ctx context.Context, o *Operation, l Limits, most int64) error
}
