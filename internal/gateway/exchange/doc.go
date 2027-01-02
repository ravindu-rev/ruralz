// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package exchange is the pooled per-request state of the data plane
// (docs/architecture/03-data-plane.md "Process and concurrency model" and
// "Filter Chain execution"). A Request is one client request: the
// snapshot.RequestState the executor drives, the filter.Exchange a Filter
// sees, and the filter.Message of each fixed Phase (the client request in
// onRequestHeaders, onRequestBody and onRoute, a leg's outgoing request in
// onUpstreamRequest, a leg's response in onUpstreamResponseHeaders and
// onUpstreamResponseBody, the client response in onResponse).
//
// # Lifecycle
//
// The request goroutine takes a Request from a Pool and follows "Anatomy
// of a request": Begin with the request and what the handler knows before
// routing; MatchRequest and ParamBuf for the Router; ReadPrefix for a Router
// that asks for what the body begins with; SetRoute, and SetUpgrade for the
// handshake of a WebSocket session; PrepareBody
// after onRequestHeaders, which reads the request gate (BodyNeeds.RequestGate)
// before onRequestBody, or GateBody with the one message of a protocol whose
// server read the request's framing itself from ClientBody, or LendBody with the
// value of a message of a broker, which is in memory already; SetProtocol with the
// decoded request of the Route's protocol, which Filters read from
// filter.Exchange.Protocol; Outbound for the Forwarder, whose Excluder is the
// request's gateway-added timer (Timer), so the Upstream layer excludes its
// I/O; SetResponse or
// SetGenerated before onResponse and GateResponse for the response gate
// (BodyNeeds.ResponseGate and DocumentGate); Reply, Tees and RateLimitFields
// to commit;
// SetFinal before onLog; FillAccess for the access record; Pool.Put after
// the record is submitted. Nothing on that path allocates once the pools
// are warm,
// except formatting RequestID on demand, normalizing a host that is not
// lower-case, and the body work of gates, tees, rewrites and decodes.
//
// BeginOperation takes the place of Begin and SetRoute for an operation that a
// session carries (docs/architecture/07-multi-protocol.md "Subscriptions"): a
// request of its own to every Policy, from the client and on the Route of the
// session, whose record EndOperation adds to the session's.
//
// # Filter calls
//
// Enter selects the Policy, Phase and span of the next Filter call, so
// Message, Vars, PolicyState and Annotate refer to the Policy being run.
// PolicyState slots and spec.when decisions are indexed by Policy.Index
// and grow to the largest index seen, keeping their memory across reuse.
// Vars is the CEL activation of the current Phase: the pre-route variables
// (request, source, now) and the Node's region from Begin, route from
// SetRoute, consumer and auth from SetIdentity (Security and identity rule 2:
// a second binding is filter.ErrSecondBinding), or from Begin for a device that
// signed in before it sent the request, response and upstream from
// SetResponse, response with the code of an answer of the Node from
// SetGenerated, and duration and the response.code of the outcome from SetFinal.
//
// Internal hands a request that a Filter makes for its client to
// Start.Internal, while a request Phase of the client view runs; a leg and a
// request without one, such as an internal request, have none to hand it to.
//
// # Upstream legs
//
// Leg returns a fresh handle to a pooled leg state for one upstream leg:
// the client request read-only, with its own Leg, outgoing request and
// response messages, Vars copy (upstream, attempt, response and the
// outgoing request view replaced), PolicyState slots, spec.when decisions,
// buffer account and a copy of the State Store budget, so concurrent legs
// of an aggregate composition share nothing mutable. Release merges the
// leg's records into the request and returns the leg's memory to its pool.
// The memory is reused, the handle never is: once released, by Release or
// by Pool.Put for a leg still live then, the handle and every view and
// message taken from it do nothing, so a second or stale Release, or any
// call through a stale handle, never reaches the memory's next owner, and
// a leg released after its request was put back merges nothing into it.
// Handles come from pooled chunks of handleChunk, so a fresh one per leg
// costs no allocation per request. onUpstreamResponseHeaders
// also runs for an attempt that got no response: CEL response is null and
// error.kind is the attempt's error kind (filter.Leg.ErrorKind), and the
// message is an empty response whose header writes a new attempt clears.
//
// # Bodies
//
// Bodies follow docs/architecture/02-configuration-model.md "Body buffering
// and limits". The request body is the request's body.Request: gated by
// PrepareBody, GateBody or LendBody and readable in onRequestBody, onRoute and, as the
// input of every attempt, in onUpstreamRequest. One whose beginning ReadPrefix read before
// the Route was known is read whole on every Route, from that beginning on, and one
// that LendBody lends is whole as well: the Policies of a Route that does not gate it
// get filter.ErrNotAvailable as for a body that streams. The client response is gated within
// limits.maxResponseBodyBytes in onResponse, and a leg response in
// onUpstreamResponseBody within the leg's filter.Leg.MaxBodyBytes (a
// composition step's maxBodyBytes; 0 means limits.maxResponseBodyBytes),
// where the gated body replaces the leg's response body and keeps its
// buffer until that body is closed. SetBody reserves the new body from
// limits.maxBufferedBytes, or takes over the reservation of a Filter that
// reserved it before it wrote it (SetReservedBody), sets Content-Length,
// removes Content-Encoding and the body digests, and invalidates the decoded
// body and its CEL view. The body of a response that a Filter of a leg
// generates stays reserved until the request ends. A body is decoded once per
// version through the Decoder, in memory that the request (or leg) reserves
// before the decoder takes it. It fails as filter.ErrBudget where there is no
// room, and as filter.ErrTooLarge past filter.DecodedLimitFactor times the raw
// limit it arrived under; a body that is empty, not application/json or +json,
// or not strict JSON is not JSON: CEL reads null, and Decoded returns nil, with
// filter.ErrInvalidJSON for one that claims to be JSON, by any part of its
// Content-Type, and is not strict JSON or not under one media type
// (jsonval.ClaimsJSON). CEL has a body only where the compiled Route says that
// something reads its values (BodyNeeds.RequestJSON, BodyNeeds.ResponseJSON): one that
// is whole for another reason is not decoded. Where a CEL field or a Policy of the Route reads the
// JSON of the request body (BodyNeeds.StrictJSON), a gated request body of
// that last kind fails with CodeRequestJSON before a Policy reads it, so a
// Policy meets one only where an earlier Policy wrote it. The request body's
// decoded view is shared with the legs, which read it concurrently, so it is
// built once under a lock.
//
// Where a body is a message of a call, Policies and CEL read and write its JSON form
// (snapshot.Forms), which is made when something first reads it, and never on a Route
// where nothing does. A leg whose request was transcoded has forms of its own: what
// the client speaks and what the leg does are two things, so the Policies of the
// Gateway and the Route read the one and those of the Upstream the other.
//
// What the decoded request of the Route's protocol keeps of a body of the client
// exchange goes with that body: a snapshot.Keeper is told before the body gives its
// bytes back, whether a Policy sets another one or replaces the whole response.
//
// A Policy without a body need runs while the body streams on: the client
// bodies are gated only as the Route's BodyNeeds say, and in
// onUpstreamResponseBody a leg's response is gated once somebody read it, a
// Filter or the executor for a spec.when that reads response.body, so a
// transform.response that edits only headers leaves it streaming
// (docs/architecture/02-configuration-model.md "Body buffering and
// limits").
//
// A response body whose gate fails before its end is no response: UnreadCode
// is the code that takes its place, which the handler asks for after
// GateResponse and a leg reports as Unread, whoever read the body
// (docs/architecture/03-data-plane.md "Failure semantics").
//
// # Streams
//
// A response whose messages Policies read one at a time (onChunk) is no body
// to gate. OpenStream opens the stream.Stream its chunks pass through, for the
// client response and for a leg's, on the Node's budget and with chunks up to
// limits.maxChunkBytes, and SetChunk gives a Filter the chunk of its call
// (filter.Exchange.Chunk). An event stream that a gate reads whole, on the
// client response or on a plain leg's, is filter.ErrStreamTimeout when the
// Route deadline ended it. It counts once per request in
// ruralz_sse_buffered_total as the reading begins, that of a Forwarder which
// reads the stream itself included (GatesStream). Of a stream that a Filter
// ended on purpose the client gets what came, and no tee copies it.
//
// # Paths
//
// The client request message holds the forwarded path, CEL request.path:
// the normalized path until a transform.request set[] entry with target
// path rewrites it (filter.Message.SetPath), after which every plain
// upstreams leg sends it and later Policies and composition
// pathExpressions read it; Exchange.Path, the Router's match, the access
// record and /tap keep the client's path. A leg's request.path is its
// attempt's outgoing path, a composition step's own included, and a
// rewrite at Upstream scope changes only that attempt's URL.
//
// # Records
//
// RecordShortCircuit and RecordFailure feed the access record
// (docs/architecture/10-observability.md "Access logs"): short_circuit is
// the first Policy that responded, and failure_modes lists the undecided
// Policies with the failureMode applied, at most 8 (target), keeping one
// more so the writer flags the list as truncated. cache is the result the
// Response Cache recorded (filter.Exchange.SetCacheResult), and ai the usage
// records of the model calls (filter.Exchange.AddUsage), in the order they
// were recorded. The exchange, not the cache Filter, counts
// ruralz_cache_store_skipped_total when it refuses a tee over its limit
// (size_limit); a tee it started counts its own later stop. Leg states record
// their own short-circuits and failures and merge them at Release. Those also
// decide Final.RejectedAfter for quota refunds
// (docs/architecture/09-traffic-management-and-resilience.md "Quotas":
// refunds after a later Filter rejection; cache hits are charged): a Policy
// later in request order ended the request in a request Phase with
// a short-circuit of status 400 or more, or failed there under closed. A
// leg of plain upstreams counts like the client, since its response is the
// request's; a composition step's leg does not, since its step's outcome is
// decided by the composition, and Final.Code tells the result.
package exchange
