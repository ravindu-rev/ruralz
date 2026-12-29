// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package replay is the Response Cache's filter.Replayer: it sends a saved
// request through one Upstream's leg, or, on a Route that composes its answer
// (snapshot.Composer), through the whole composition or supergraph, outside any
// client request, for background revalidation
// (docs/architecture/03-data-plane.md "Upstream layer";
// docs/architecture/09-traffic-management-and-resilience.md "Response
// caching").
//
// A replay takes one in-flight unit, pins the published snapshot and
// registers with the ending protocol, holding all three until the caller
// closes the response body. It resolves the Route and the Upstream by
// name in the pinned snapshot: a Route the snapshot no longer holds as the
// entry knew it (one that composes its answer for an entry without an Upstream,
// one with upstreams otherwise, a path template that does not match the
// path of the client, a fixed GraphQL operation that is a mutation now), an
// Upstream it no longer holds, a full
// in-flight ceiling, no published snapshot, or a snapshot the ending
// protocol already ended is filter.ErrNotAvailable.
//
// A saved request has no body. On a Route whose Server frames its calls itself
// (snapshot.Replayable) that Server finds the message in it, which a Connect GET
// has in its query, and the leg sends that. On a Route with a Transcoder the leg
// sends the call that the path and the query of the saved request stand for.
//
// The replay runs on a synthetic exchange: CEL request is the saved
// request as the request Phases of the client's had left it, with the captures
// of the path that the client asked for as its pathParams, route the named
// Route, source empty, consumer and auth null. Those Phases do not run again.
// Where the protocol of the Route has rules of its own for a request, its
// Decoder checks that the request passes them still (snapshot.Cacheable), and
// one that does not is an error. What the Decoder makes of the request is there
// for the Forwarder of the Route, as after Decode. On a Route with upstreams the
// replay runs one leg to the named Upstream through the snapshot's
// snapshot.LegRunner, with that Upstream's upstream-leg Policies, breaker, bulkhead
// and retries; on an AI Route a model call of its Forwarder, which makes the legs to
// the Upstream itself (snapshot.LegForwarder); on a Route that composes its answer
// it runs the Route's Forwarder, every leg under the rules of that. Of a
// composition only the step that gave the entry gets the preconditions of the saved
// request, which are the validators of the entry (snapshot.Outbound.StoredStep), and
// the caller learns which step has answered. What an AI Route and one that composes
// ask of a model is decoded as for the request of a client, and as no onLog runs, no
// Token Budget is charged for it. Every leg removes the forwarding fields of the
// saved request and adds none, and adds no Via entry, since a replay has no client
// hop (snapshot.Outbound.Replay). The deadline is the call's start plus the Route
// timeout on the Replayer's clock; the caller's context, the revalidation worker's
// own bound, still cancels it, and so does the ending protocol.
//
// The response is what a live leg would give the Response Cache: the messages
// of a stream pass the onChunk Policies of the leg as the body is read, and
// none of the client chain's (snapshot.LegHooks.Whole). A body that such a
// Policy ended early, on purpose or not, ends in an error, so the caller
// never takes it for a whole one.
//
// A replay starts a new, unsampled root trace, whatever traceparent the
// saved request carries, and writes no access record and no Route request
// metrics: only the Upstream metrics count it, and the metrics of the AI
// gateway its model calls. A response the Node generates instead of an
// Upstream, such as a leg Filter's 401 or a closed failure's 502, returns as
// an error (ErrGenerated, with the response's code), as a replay without a
// response does, so the caller keeps its entry.
package replay
