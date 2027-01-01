// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package router is the Router of one listener or event source
// (docs/architecture/03-data-plane.md "Router"): the snapshot.Router that
// maps a request to exactly one Route, from the data before its body and, for a
// Route with match.graphql, the operation that the body or the query string
// carries.
//
// # Compiled structure
//
// Compile builds the Router from the Routes bound to the listener: a host
// table (routematch.HostTable: the exact host, then "*." suffixes longest
// first, then the Routes without hosts) with one path index per host
// entry. The index is a segment trie of exact paths, templates and
// prefixes, then the regex paths, then the Routes without a path. Compile
// adds the Routes in precedence order (routematch.Compare), so Match meets
// the candidates of a request in the total order of ranks 1 to 8 of
// "Precedence" whatever the order of its input. Compile also rejects what
// validation rejects for the listener: invalid criteria (RZ-CFG-005),
// identical criteria (RZ-CFG-023), and match.topic, which takes messages.
//
// # Matching
//
// Match takes the normalized path (routematch.NormalizePath; the caller
// answers RZ-RT-017 before routing) and normalizes the host itself, which
// costs nothing for a normal host. Listener hostnames bound the listener:
// a host outside them reaches no Route. A candidate whose methods, headers,
// grpc or graphql criterion fails, or whose match.when is false, falls through
// to the next; none left is RZ-RT-001. A CORS preflight, an OPTIONS request
// with Origin and Access-Control-Request-Method fields, meets methods when
// they list the method it asks for or OPTIONS, so it reaches the Route of
// the actual request, whose cors Policy answers it. A match.when runtime error ends
// matching with RZ-RT-006 and no fallthrough, so an erroring guard never
// diverts traffic to a less protected Route. match.when sees the
// candidate's template captures as request.pathParams, decoded, and
// request.rawPathParams, as the normalized path holds them; on return the
// activation holds the winner's captures, or none.
//
// The operation of a request is known to nobody until it is read, so Match
// asks for it (docs/architecture/07-multi-protocol.md "Route selection by
// operation"): where all other criteria leave a Route with match.graphql as
// the next one and MatchRequest.Operation does not say whether that matches,
// the result is Undecided and names the members that the Route compares. The
// caller reads the request for them and matches again. A request that never
// comes to such a Route is never read, and one is read no further than for the
// Routes it comes to. A gRPC, gRPC-Web or Connect call in JSON (Operation.Call)
// goes past such a Route to one with match.grpc and to no other: where the next
// Route that matches the call has none, matching ends with no Route.
//
// # Topics
//
// CompileTopics builds the Router of an event source or of an mqtt or mqtts listener
// from its Routes, which all have match.topic (docs/architecture/07-multi-protocol.md
// "Routes of an event source"): a trie over the levels of the topics, then headers and
// when. It matches the path of a message (routematch.TopicPath), whose levels are
// between the separators of the protocol, in the order of "Precedence": at the first
// level that differs a literal comes before a {name} and that before a {name...}. What
// the names stand for is request.pathParams, as for a template. A walk comes to each
// node of the trie once, so a topic of any length costs no more than the Routes that
// there are.
//
// # Cost
//
// Match allocates nothing when params has room for MaxParams captures,
// except to decode a percent-encoded capture, to join a repeated header
// for a regex criterion, and inside match.when. The caller records the
// ruralz.route.match span around it. A Router is immutable and safe for
// concurrent use.
package router
