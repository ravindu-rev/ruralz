// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package graphql serves the requests of a Route with graphql Upstreams or with a
// supergraph (docs/architecture/07-multi-protocol.md "GraphQL"), over the library of
// internal/graphql, which knows the requests, the operations and their limits, and
// over its planner, which runs an operation across subgraphs.
//
// # Operations of clients
//
// A PassThrough hands each operation of a client to one Upstream of the Route, and a
// Federated runs it on the supergraph of the Route. Either stands at both ends of the
// request Phases:
//
//   - Decode reads the operation after onRequestHeaders and puts the normalized
//     request in the place of the body, so every onRequestBody Policy sees the
//     operation that runs in one form, however the client wrote it and whether it
//     came in a POST or in the query string of a GET. A request without one
//     operation that runs here is refused before a Policy decides on it.
//   - Forward runs after the last request Phase. It ends the checks, all of them
//     once more for an operation that a Policy changed, registers a document that
//     came with its hash, and has the operation run. A PassThrough makes the request
//     what the Upstream gets: the normalized request, and beside it the parameters
//     that Policies wrote into the query string.
//
// What the client sent goes no further than Decode. A service that reads it
// another way, or that knows another name for an operation than the parts of a
// GraphQL request have, would run one that nobody checked.
//
// Between the two the validation.graphql Policies hold the operation to their
// rules, each in its place in the chain. They find it in filter.Exchange.Protocol
// as a graphql.Checker. An operation that none of them applies to has the default
// limits: on a Route without such a Policy Decode checks them, so that no Policy
// decides on an operation past them, and Forward checks them for a request whose
// Policies have all let it alone.
//
// A Policy at Upstream scope changes the request of its attempt, after these
// checks and by the word of whoever wrote the Bundle.
//
// # Federation
//
// The Node has the schema of a Federated, so Decode also reads the operation by that,
// and a Policy bounds what it costs (checked). Forward plans it, unless the Node has a
// plan for its form, and only then registers its document: one that has no plan is of
// no use to the next client.
//
// A Supergraph is the supergraph of one Route in one snapshot, and its Engine has what
// all of them share: the plans, and the places of the results that are made at a time.
// Each request of a plan is the round trip of a subgraph, whose name and path come from
// the supergraph. It takes an in-flight unit and runs the leg of the subgraph's
// Upstream, with the header fields of the client's request as the Policies of the Route
// have left them, and nothing else of that request. The engine calls it from goroutines
// of its own, each with a fetch to itself, and has ended them all when the result is
// there. A fault in one fails that request alone, and one of the engine is raised again
// on the goroutine of the client's request, with the stack that it had (rethrow).
//
// What a subgraph does wrong is an error in the result, in the words of the planner. The
// causes are for the log at debug. The result takes its Cache-Control and Vary from the
// answers that it is made of, by the rules of a merged response
// (composition.CacheFields), and no other header field of theirs. The answers and their
// values give their memory back once the result is made, which has its own until the
// body of the response is closed.
//
// # The Response Cache
//
// Where clients send operations, the Response Cache is for a GET that names its document
// by a hash, under the URI and the Vary fields of any response (Cacheable). A hit
// answers before the operation is read, since its answer was stored for a request that
// had passed the checks. The cache keeps the normalized request too, and the Node sends
// that again by itself, or runs it on its supergraph, to refresh a stale answer, long
// after the checks and maybe under other Policies and another supergraph: Recheck holds
// it to those of that day first, a set of trusted documents included. The answer of a
// fixed operation is cached as that of any composition.
//
// # Fixed operations
//
// NewFixed returns the Forwarder of a Route that runs one operation of its Bundle
// for clients that know nothing of GraphQL, as the one step of a composition
// (composition.Engine.Single): the answer is a merged response, with its caching, its
// ruralz-partial and its codes. The operation goes to one Upstream in a POST to /graphql
// that the Node words itself (snapshot.Outbound.Own), or runs on the supergraph of the
// Route.
//
// The leg evaluates the variables over the client's request as the Policies have
// left it, and sends their values and nothing else of it but its header fields,
// without those that speak of the body that stays behind or of a response that the
// client has. Accept asks for a GraphQL result in either of its media types. On a
// supergraph the values are held to the types of the variables, and the operation to
// what it may cost with them.
//
// The values may take four times limits.maxRequestBodyBytes together, since an
// expression can repeat a part of the body as often as the body has elements. How
// long they are is known only once they are written, so the leg writes them into a
// room that it reserves first, and into a larger one where they do not fit.
//
// # Errors
//
// A refusal of an operation that the client sent is a GraphQL result with one error
// and the status of its code, in the media type that the client takes (Refusal). It
// is a generated response, on which the response Phases run.
//
// The end of the request's time and a Node without memory are no answers of GraphQL. They
// give the problem document of any other Route: 504 RZ-UP-003 or RZ-RT-007, and 503
// RZ-RT-004.
//
// The client of a fixed operation gets problem documents alone: 502 RZ-RT-015 for a
// variable without a value and for an answer without one, 502 RZ-UP-011 for a status
// other than 2xx, 413 RZ-RT-003 for variables over their bound, 503 RZ-RT-004 for a
// Node without memory for them, and 400 RZ-RT-033 for values that the operation cannot
// have on its supergraph.
package graphql
