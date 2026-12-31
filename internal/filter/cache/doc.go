// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package cache is the Response Cache, the built-in Filter of the cache
// Policy type (docs/architecture/09-traffic-management-and-resilience.md
// "Response caching"): an RFC 9111 shared cache with RFC 5861
// stale-while-revalidate and stale-if-error, its entries on the Gateway's
// stateStore.cache connection, else the main State Store, in the layout of
// docs/architecture/11-scalability-and-distributed-state.md "Response
// Cache layout". Its subpackages hold the freshness model and background
// revalidation workers (revalidate) and miss coalescing (coalesce).
//
// # Keys
//
// A GET or HEAD is looked up in onRequestHeaders, after auth, authz and
// admission, unless it runs a mutation of its Route (filter.Received.Mutates): like
// a POST, that one goes on and only invalidates. [URIDigest] gives U from the request as it arrived, its
// query's escapes normalized; [PartitionDigest] gives P from the Route
// name and the partition value: config.key's result, else the principal
// of an authenticated request, else "". Requests the Node makes for a
// Filter have partitions of their own. [Names] is a stored response's
// Vary names, the partition's n, and [Variant] the variant digest V of a
// request under them; V is computed from the names the Node last learned
// for the URI, kept in an LRU of [MaxLearnedURIs] URIs (65,536, target).
//
// # Lookup and serving
//
// A lookup is one pipelined State Store batch: the generation key, the
// partition's names, the variant's entry and store time, and the shard's
// TIME. A hot-entry layer of [HotBytes] (64 MiB, target) holds, for
// [HotHold] (1 s, target), the generation tokens and entries looked up
// twice within HotHold, skipping the batch, or its generation key read,
// while they are held. A variant serves only under the names V was
// computed from and while the generation key holds the token the entry
// records; otherwise the request misses, uri-miss or vary-miss, and the
// Node learns the partition's names.
//
// A stored response serves as revalidate.Freshness.Use decides: fresh as a
// hit; stale inside stale-while-revalidate or the request's max-stale at
// once, queuing a background revalidation (revalidate.Revalidator); or
// after a request-path validation, which forwards the stored validators in
// place of the client's own preconditions and Range, to the Upstream that gave
// the response, on a composition Route to the step that did, and to no other one
// (filter.Exchange.SetValidators). A credentialed entry is never
// revalidated in the background: it validates on the request path. A
// served response is filter.Response Cached, so onResponse runs every
// Policy on it: a 304 when the client's own preconditions validate
// its copy, a 206 for one satisfiable byte range, else the stored
// response, each with Age. What such a response says to caches that need not
// know Age, such as in Surrogate-Control, is shorter by it (revalidate.SetAge).
// An unsatisfiable range is 416 RZ-RT-026. Where a Policy of the Route reads
// the body of the response (filter.Received.Whole) no Range applies, since the
// stored body has not passed that Policy and a part of it never would. After a
// validation, Substitute serves the stored response a selecting 304 freshened,
// whose refresh Finish queues, or, under stale-if-error, the stored response in
// place of a 500, 502, 503 or 504. A request with only-if-cached that no stored
// response serves gets 504 RZ-RT-018 and is never forwarded.
//
// A request with a body, no-store, a config.key that fails to evaluate, an
// authenticated request without a principal or a request that the protocol of its
// Route keeps out of the cache (filter.Received.Uncached) bypasses it. A
// failed lookup is the State Store's RZ-STS failure under the Policy's
// failureMode, recorded as a bypass; with only-if-cached it is the 504
// RZ-RT-018 of every other bypass, under either failureMode.
//
// # Misses and stores
//
// Concurrent GET misses of one key on one Node share the first one's fetch
// through a coalesce.Table keyed by the partition and the token the lookup
// read; a HEAD miss only follows, as does one for a Range that applies, and
// a request asking for revalidation takes no part. In onResponse a
// forwarded GET's leg response, as the leg delivered it, is stored when it
// is storable with TTL left: the entry ([MaxEntry], 128 KiB, target) is
// encoded without its body and a tee copies the body into the room left;
// encoded header blocks and saved request alone past MaxEntry count
// size_limit. Finish publishes the complete response to the flight and
// queues the store on the post-commit queue, under the lookup's token or
// creating the generation key with a fresh one, when the memory rules admit
// its bytes (else memory). The saved request is what the leg sent, its path
// and its query string as the request Phases left them, with the path that the
// client asked for beside it where the two differ; the response of a
// composition names no Upstream but the step whose own it is, if any, so a
// replay runs the whole Route and only that step gets the stored validators
// (filter.Replayer). It keeps no credentials: a request that carried
// Authorization, Proxy-Authorization, Cookie or an auth.api-key field, or that
// auth.api-key or auth.basic authenticated, stores a credentialed entry.
//
// # Memory
//
// Each copy of an entry that a request holds is reserved from
// limits.maxBufferedBytes until Finish: the stored response that its lookup
// found, whether it serves or validates it, else the request bypasses the
// cache; the entry of the leader whose body a follower reuses, else the
// follower fetches alone; and the encoded entry that a store or a refresh
// queues, else there is no store, counted buffer_budget. An entry has at
// most [MaxEntry], which is what a lookup reads before it knows the size,
// and the tee reserves its own copy. What outlives the request has bounds
// of its own: the hot-entry layer, the store class of the post-commit
// queue, and one entry for each of the background revalidations that are
// queued or running.
//
// # Invalidation
//
// Invalidate bumps the URI's generation key to a fresh token after a 2xx
// or 3xx leg response to an unsafe method, or to a request that ran a mutation,
// whatever spec.when decided, so no entry written under an earlier token hits
// again; hot-entry layers of other Nodes may serve the old generation for up to
// HotHold.
//
// # Telemetry
//
// Every GET or HEAD the Policy handled counts one result in
// ruralz_cache_requests_total, in Finish, and records it in the access
// log's cache field: hit (also a 206, a 416 or a client-validation 304),
// miss (also a request-path validation and an only-if-cached 504),
// bypass, stale, stale_error or coalesced. Its response carries one
// Cache-Status member (RFC 9211) with hit and ttl, fwd (uri-miss,
// vary-miss, request, stale or bypass) with fwd-status for a served
// substitute, stored and collapsed, never key or detail.
package cache
