// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package supergraph reads the supergraph SDL that a Route in federation mode
// pins, works out what the planner must know of each subgraph, and brings the
// operations of clients into the form the planner takes them in
// (docs/architecture/07-multi-protocol.md "Supergraph"). A supergraph is
// composed outside Ruralz. Its join directives say which subgraph has which
// type, field and key; the engine that plans operations reads no such
// document, only a schema and a list of fields per subgraph. This package
// does not import the engine.
//
// # Reading
//
// Read takes the supergraphs of federation version 1, whose join
// specification is v0.1, and of version 2, v0.2 to v0.5. For each subgraph it
// works out the types and fields the subgraph has, which of them it resolves
// itself and which it only knows (external ones), the keys its entities are
// fetched by, and the key fields it returns of types that are entities
// elsewhere, from which the planner reaches them there. Version 1 says less:
// a type without a join directive is in every subgraph that can return it.
//
// Each thing a supergraph says that Ruralz would not obey is a Finding with
// its place in the SDL, never a plan that leaves it out: an access rule such
// as @authenticated, a data source that is no GraphQL service, an argument
// that a field takes from a context, a feature that the document marks as
// needed and Ruralz does not have. What only describes the graph, such as
// @tag, is passed over.
//
// # Operations
//
// Prepare checks an operation by the rules of the GraphQL specification that
// need a schema, against the schema that clients see: all of the supergraph
// but what is @inaccessible. It coerces the variables of the request, counts
// the points of the operation, and writes it anew: fragments in their places,
// what the document selects twice written once, @skip and @include carried
// out, a variable for every value. Requests that differ in values alone so
// have one PlanKey, and one plan. A client may give a field a response key
// that the planner needs for a field of its own, or one so long that it would
// fill the plan; that field goes by another key in the text, and Renames says
// which.
//
// The fields __schema and __type are answered here, from the same schema and
// without a subgraph.
//
// Participants says what to plan an operation with: the subgraphs that it can
// need, and its text as the planner gets it. There, what is selected on an
// interface or a union stands once for each object type where a subgraph that
// may return the objects does not resolve all of it by itself. The planner
// would write it so as well, but by rules that take some fields for resolved
// that are not. Settled says what else to try where no plan is right.
//
// # Bounds
//
// A document is bounded before it is parsed, but what it asks for may be
// larger by any factor: fragments that spread the next one twice each double
// with every level, and one variable can stand in thousands of places. The
// depth, the aliases and the points of an operation are therefore counted
// without expanding it, by sums that stop at graphql.MaxCount, and compared
// with the limits first. What is written for the request counts toward the
// bound of its graphql.Budget, each piece before it is written: the variables,
// 128 bytes for each field and fragment of the expanded operation, its text,
// and the answer to __schema and __type. The memory of the work is more than
// these texts, and the Budget holds that apart from the bound: the arrays that
// the texts stand in, and the maps, lists and records, each before it is made
// and as large as it is in the heap. Prepared.Drop gives back what only the
// planner needs, once an operation has its plan.
//
// The work of the planner grows faster than the operation, in ways that are
// known before it begins. A selection that is written once for each object
// type has those within it in every copy, so that nested ones multiply. The
// planner compares the object types of an interface with those of each
// fragment on one, writes down their names for each field on it, notes down
// the jumps by keys between all subgraphs at each place of an entity, and
// looks through every order of them for the ways from one to another.
// Participants counts all of this, leaves out keys that no way needs, and
// refuses an operation that is still too much.
//
// # Concurrency
//
// A Supergraph never changes, and every function and method is safe for
// concurrent use.
package supergraph
