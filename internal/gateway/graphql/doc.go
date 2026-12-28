// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package graphql serves the requests of a Route with graphql Upstreams
// (docs/architecture/07-multi-protocol.md "GraphQL"), over the library of
// internal/graphql, which knows the requests, the operations and their limits.
//
// # Pass-through
//
// A PassThrough hands each operation of a client to one Upstream of the Route. It
// stands at both ends of the request Phases:
//
//   - Decode reads the operation after onRequestHeaders and puts the normalized
//     request in the place of the body, so every onRequestBody Policy sees the
//     operation that runs in one form, however the client wrote it and whether it
//     came in a POST or in the query string of a GET. A request without one
//     operation that runs here is refused before a Policy decides on it.
//   - Forward runs after the last request Phase. It ends the checks, registers a
//     document that came with its hash, and makes the request what the Upstream
//     gets: the normalized request, read and checked once more where a Policy
//     changed it, and beside it the parameters that Policies wrote into the query
//     string.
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
// # The Response Cache
//
// On a pass-through Route the Response Cache is for a GET that names its document by
// a hash, under the URI and the Vary fields of any response (PassThrough.Cacheable). A
// hit answers before the operation is read, since its answer was stored for a request
// that had passed the checks. The cache keeps the normalized request too, and the Node
// sends that again by itself to refresh a stale answer, long after the checks and maybe
// under other Policies: PassThrough.Recheck holds it to the rules of that day first,
// those of a set of trusted documents included. The answer of a fixed operation is
// cached as that of any composition.
//
// # Fixed operations
//
// NewFixed returns the Forwarder of a Route that runs one operation of its Bundle
// for clients that know nothing of GraphQL. The operation goes to one Upstream in a
// POST to /graphql that the Node words itself (snapshot.Outbound.Own), as the one
// step of a composition (composition.Engine.Single): the answer is a merged
// response, with its caching, its ruralz-partial and its codes.
//
// The leg evaluates the variables over the client's request as the Policies have
// left it, and sends their values and nothing else of it but its header fields,
// without those that speak of the body that stays behind or of a response that the
// client has. Accept asks for a GraphQL result in either of its media types.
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
// The client of a fixed operation gets the problem document of any other Route: 502
// RZ-RT-015 for a variable without a value and for an answer without one, 502
// RZ-UP-011 for a status other than 2xx, 413 RZ-RT-003 for variables over their
// bound and 503 RZ-RT-004 for a Node without memory for them.
package graphql
