// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

package graphql

import (
	"context"

	"github.com/ravindu-rev/ruralz/internal/graphql/syntax"
)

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
	// Types returns the types that the clients of the supergraph see.
	Types() Types
}

// Types are the types of a schema, as far as they say what the result of an
// operation looks like. It is safe for concurrent use.
type Types interface {
	// RootType returns the name of the type whose fields an operation of the type
	// t selects, and "" where the schema has no such operation.
	RootType(t syntax.OperationType) string
	// FieldType returns the type of the field called name on the type called on,
	// those by which clients read the schema among them, or nil where on has no such
	// field. Nobody changes it.
	FieldType(on, name string) *syntax.Type
	// PlainType reports whether no value of the type called name has anything in it:
	// a scalar of GraphQL itself, or an enum. A scalar that the schema defines may
	// hold any JSON value.
	PlainType(name string) bool
}
