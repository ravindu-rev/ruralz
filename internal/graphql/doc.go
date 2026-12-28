// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package graphql is what Ruralz knows of GraphQL without a schema: the
// requests clients send, the operation each one runs, the limits an operation
// keeps, persisted queries and trusted documents, the reader behind
// match.graphql and the fixed operations of a Route
// (docs/architecture/07-multi-protocol.md "GraphQL"). All three binaries link
// it, so ruralz bundle validate refuses what a Node would. What needs a
// supergraph lies in the packages below it: supergraph reads one and checks
// operations against it, and planner plans and runs them with
// graphql-go-tools (docs/adr/0012-graphql-engine-graphql-go-tools.md).
//
// # Requests
//
// Read takes the two forms of GraphQL over HTTP that Ruralz serves, a GET
// with the operation in its query string and a POST of one JSON object, and
// returns the Request both say. Request.Operation picks the operation the
// request runs and writes its canonical text, which Policies read and which
// goes to the Upstream: what was checked is what runs, however another reader
// would take the text the client sent.
//
// # Limits
//
// An Operation knows its Size, counted once per fragment however often the
// fragment is spread, so a document that expands without end costs what
// reading it does. Limits.Check compares the Size with the limits of a
// validation.graphql Policy or their defaults.
//
// # Memory
//
// What this package writes for a request is in proportion to it: the
// normalized request that Policies read is at most twice as long as a body,
// and six times as long as a query string. In federation mode a request can
// become far more than it is, since each fragment and each variable then
// stands wherever the document names it, so the work on it takes every byte
// from its Budget before the byte is written. A result is held until it is
// whole, and takes its bytes from a Budget of its own. The caller says how
// large each is and where its memory comes from.
//
// # Errors
//
// Every refusal is an *Error: a registered RZ code, or a code of the
// automatic persisted queries protocol, one line in fixed words, and a place
// in the document. Its message never has a word of the request or of an
// Upstream. Its Cause may, and is for the operator alone.
//
// # Concurrency
//
// Package functions are safe for concurrent use. A Request belongs to one
// goroutine until its Operation is made, and a Budget to the one that works
// on its request; an Operation, a Fixed, a Trusted and Limits are read by any
// number of goroutines and never change. A Cache is safe for concurrent use.
package graphql
