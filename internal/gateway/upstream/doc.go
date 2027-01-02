// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package upstream is the Upstream layer of a Node
// (docs/architecture/03-data-plane.md "Upstream layer";
// docs/architecture/09-traffic-management-and-resilience.md): the
// Upstream runtimes that live for the Node's lifetime and the attempt loop
// of one upstream leg, which the plain-upstreams forwarder and the
// composition engine call.
//
// # Runtimes
//
// A Manager holds one runtime per Upstream name, so health, ejection,
// breaker and pool state survive Hot Reloads: the health Tracker (passive
// ejection, active checks through the Node's Prober, stall and suspect),
// the resilience Runtime (breaker, bulkhead, retry budget), the active
// Endpoint source (static endpoints or dns or kubernetes discovery), its
// published Endpoint table, one balancer per algorithm the live snapshots
// use, and the TLS entries with their connection pools. The Manager also
// holds the EndpointSlice watches that kubernetes discovery shares, one per
// Service.
//
// An Upstream may have several runtimes, each with a name of its own
// (Config.Runtime), as an ai Upstream has one for each candidate of its
// AIModels. They share the Upstream's name in spans, Phases, CEL, errors and
// metrics, whose gauges hold the sum over them (shared): those a Hot Reload
// leaves out stop counting at the snapshot swap.
//
// Compile builds a snapshot's Set off the request path: each Upstream's
// settings from Upstream.spec with the schema defaults, a new source when
// the Revision changed it (resolved now, switched in at activation), the
// TLS client configuration, and the balancers planned against the Node's
// 256 MiB balancer budget (a ring that does not fit at 64 virtual nodes
// falls back to weighted random with balancer_budget and a configuration
// warning). Activate switches the runtimes to the Set at the snapshot
// swap: sources, health thresholds, metric handles (which receive the
// current breaker state, degraded reasons and pool counts) and the plan,
// and sets the upstream cleartext hop count. Close, at the snapshot's zero
// pins, releases its references; the last one closes a runtime and clears
// its degraded reasons. The Set is the snapshot's snapshot.LegRunner.
//
// Run drives the background work, every goroutine owned and joined: one
// goroutine per active source whose Endpoints can change, which publishes
// each change as a new Endpoint table (the Tracker's list first, then every
// balancer's, so selection and health always agree by identity) and
// replans the budget; one per Service that kubernetes discovery follows;
// one rebuild goroutine per balancer whose rebuild is due
// (balance.Balancer.NextRebuild: at most every 10 s), at most 8 building
// per Node (balance.BuildGate); one per client of a message broker that ends
// (see "Brokers"); and the Prober.
//
// # Connection pools
//
// Pools are keyed by protocol, httpVersion, TLS setting (SNI and secret
// references, never values), connection bounds (connectTimeout,
// tls.handshakeTimeout, healthCheck.pingTimeout) and Endpoint, and carried
// across Hot Reloads that keep the key. The dialer of a pool reaches only
// its Endpoint: the cached addresses in answer order within one
// connectTimeout (1 s by default), each through the egress guard, and TLS
// within tls.handshakeTimeout (2 s by default) with the rotating client
// configuration.
//
// httpVersion decides what a pool speaks
// (docs/architecture/07-multi-protocol.md "Upstream HTTP versions"). With
// auto it is an http.Transport, for HTTP/1.1 in cleartext and for h2 or
// http/1.1 by ALPN over TLS; with h2c an http.Transport for HTTP/2 alone,
// with prior knowledge and without TLS; with http3 an h3.Pool on quic-go.
// Nothing probes and nothing falls back: an Endpoint that speaks another
// version fails the attempt. A QUIC handshake is dial and TLS handshake in
// one, so connectTimeout bounds it until a server answers and
// tls.handshakeTimeout from there on.
//
// HTTP/2 and HTTP/3 connections ping after 1 s of silence (health.PingAfter,
// fixed) and close after healthCheck.pingTimeout (5 s by default)
// unanswered; a server's stream limit opens another connection. No pool asks
// for or decodes compression, and each caps a response header block at the
// client header ceiling, 256 KiB (MaxResponseHeaderBytes). The body of a
// request goes to an HTTP/2 server in frames of at most 32 KiB, as long as the
// buffer that net/http holds for it (shortFrames). A response comes about 256 KiB
// ahead of who reads it (maxAhead): net/http holds that much of each one over
// HTTP/2 and quic-go over HTTP/3, and over HTTP/1.1 the kernel of each connection
// that no other session shares. Of what an Upstream does not take the kernel holds
// 128 KiB unsent on each TCP connection (sockbuf.Unsent). Connections count in
// ruralz_upstream_pool_connections, active while an attempt uses them. Idle
// connections close after 90 s (IdleConnTimeout).
//
// # The attempt loop
//
// Upstream.Leg runs one leg on the caller's goroutine, all but its hedge: a Route deadline
// already past is RZ-RT-007; an empty set RZ-UP-008 and an open breaker
// RZ-UP-005 refuse the leg. A leg that speaks another protocol than the client
// (snapshot.Outbound.Transcoded) asks once, before its first attempt, for the
// request that its attempts send in place of the client's, whose refusal ends the
// leg with the code and the detail it has. Each attempt takes a bulkhead slot (a full
// queue is RZ-UP-006; a waiter is bounded by its attempt context), picks an
// Endpoint (ring-hash by the leg's hashKey; tried, suspect, stalled and
// capped Endpoints avoided while another remains; ejected and unhealthy
// ones only in panic mode), runs onUpstreamRequest, then the
// transport-time signing hook (snapshot.LegRun.Sign: foundation pack
// section 8.12 rule 6), the last step before the round trip, so a
// request-signing Policy signs the request exactly as it is sent, which for a
// call is what its transport makes of it (transport.AsSent), and a
// signing failure ends the leg without retry, and sends the client
// request through the copy-free forwarding writer: the client's fields
// share their values with the outgoing request's pooled header, capped so
// an append reallocates (a Filter replaces or appends values, never writes
// into them), hop-by-hop fields stripped, forwarding fields rewritten
// (clientaddr.Writer), or only removed for a Response Cache replay
// (snapshot.Outbound.Replay), the Outbound's Via entry after the client's
// (docs/architecture/07-multi-protocol.md "HTTP intermediary behavior"),
// trace context injected, the normalized path unchanged, the Endpoint
// authority as Host; the header is reused once the attempt's response body
// was closed, never after an attempt without a response, which a transport
// may still be writing. The attempt context is the attempt's record, its
// one allocation besides the cancellation of context.WithCancelCause: it
// holds the attempt's Deadline, armed on the leg state's reused timer, the
// request and its URL, and answers httptrace's key with the pooled hook
// set itself. An attempt that sends the client body forwards the
// client's declared trailer fields after it, without hop-by-hop and
// framing fields (httpfield.IsForwardableTrailer; the handler has removed
// those the client's Connection field names), unframed so HTTP/1.1 can
// carry them. On a plain upstreams leg each 103 Early Hints an attempt
// receives goes to snapshot.Outbound.Hints with the token the attempt took
// as it started, so a 1xx that arrives late never reaches another request;
// other 1xx responses stay on their hop. A streamed client body cut at
// limits.maxRequestBodyBytes while an attempt sends it ends the leg with
// 413 RZ-RT-003, without retry and as no Upstream failure: no attempt
// count, breaker result or passive ejection. A client body whose read
// fails while an attempt sends it (body.Request.Broken: its framing broke,
// it ended short of its declared length, its read deadline passed) ends
// the leg the same way, with ErrClientBody and no RZ code, since the fault
// is the client's. The attempt deadline is
// retries.perTryTimeout or the leg time left divided by the retries left
// plus one; it stops at response headers, so a slow body is not cut.
// failureWhen feeds passive ejection and the breaker; the default retryOn
// and failureWhen run natively (TestNativeDefaultsEqualCEL holds them equal
// to their CEL sources), and the default retryOn also repeats a unary call
// that the Upstream may get twice by its descriptors, which no CEL source
// can say (legState.retryAsGet). onUpstreamResponseHeaders runs for every attempt
// that was sent: with the response, or without one (filter.Leg.Response
// nil, filter.Leg.ErrorKind set) on the leg's context, so a Filter can ask
// for a retry or a Provider Fallback on a failed attempt too. After it,
// retryOn or a Filter's retry decides under the replay rule, the attempts,
// the leg deadline, the breaker, Retry-After and the retry budget, then
// the full-jitter backoff runs on the clock. A retried response is drained when
// the retry attempt runs, and returned unchanged when the retry cannot
// start. The final response runs onUpstreamResponseBody, its body capped by
// the Target's MaxBodyBytes (a composition step's maxBodyBytes,
// filter.Leg.MaxBodyBytes), unless it answers a subscription, whose events have no
// such Phase (Target.Subscription), and keeps its bulkhead slot until its body is
// closed or read to the end. On a plain upstreams leg
// snapshot.Outbound.Admit
// is asked before that Phase, so an event stream that the Node has no room
// for is not read whole first; one it does not admit goes back unread, for
// the caller to answer in its place. The body's Trailer method gives the
// response's trailer section once it was read, fields the Upstream did not
// declare included, without the fields the response's Connection field
// names, which are hop-by-hop in either section (RFC 9110 section 7.6.1).
// The round trips and the reads of the leg's
// response body, drains included, are Upstream I/O, excluded from
// gateway-added time through snapshot.Outbound.Excluder. A leg without
// a response is a *LegError with the code selection rule's RZ-UP code. An
// attempt the caller canceled is no Upstream failure. Each attempt is one
// ruralz.upstream.<name> span and one ruralz_upstream_attempts_total
// count; retries, refused retries, CEL errors and attempt durations are
// counted too. The span of an attempt for an operation of a GraphQL
// session has the type and the name of that operation
// (snapshot.Outbound.Operation). On a plain upstreams leg whose Outbound
// has a mirror sink, the first attempt the leg sends, after its
// onUpstreamRequest Policies and before its round trip, is offered to the
// sink once
// (docs/architecture/09-traffic-management-and-resilience.md
// "Mirroring"); a retry, a composition step's attempt and an attempt an
// onUpstreamRequest Policy answered are not. Set.Mirror sends a mirror
// leg's copy as one attempt of the mirror Upstream (Upstream.mirror):
// balancing over Set.MirrorKey's ring-hash key, pools, health, breaker,
// and the bulkhead only when a slot is free and nothing waits, with no
// Policy, no retry and no span. To a grpc Upstream it is a unary call, which has
// the attempt's deadline to its end. Every leg Phase runs under its attempt's span,
// so upstream-scoped Policies are children of their leg's span
// (docs/architecture/10-observability.md "Span model"): the Phases that run
// on the leg's context, onUpstreamResponseHeaders of an attempt without a
// response and onUpstreamResponseBody, get it through
// emit.Tracer.ContextWithSpan, and the span stays open until such a Phase
// ends.
//
// # Hedging
//
// With retries.hedgeDelay the first attempt of a leg gets a hedge when it has waited that
// long for its answer: a second attempt, on an Endpoint that the leg has not tried, if the
// Upstream may get the request twice at the same time (legState.hedgeable). A hedge waits
// for nothing: it goes out when a bulkhead slot is free and the attempts, the leg
// deadline, the breaker and the retry budget allow it, or never. It runs on a goroutine
// of its own, the only one that a leg starts, and with a pooled state of its own, which
// has what the leg's has (race).
//
// The two round trips overlap, and nothing else does: whoever judges an attempt or runs
// a Phase of the leg has its turn (race.turn). The first answer that neither retryOn nor
// a Policy would have repeated is the leg's. It cancels the other attempt, which no
// metric, no breaker and no health check counts as a failure. An attempt that ends in
// any other way decides nothing while the other one runs, and once both have ended so,
// the leg goes on as after one attempt, with the later end as its result.
//
// The goroutine of a hedge that has lost may outlast its leg, for as long as the
// transport takes to end a canceled round trip. It uses nothing of the leg and of the
// request from then on: a late answer is closed unread, and a transport that asks for the
// body again gets none (lent). Run returns after the last of them.
//
// # Subscriptions
//
// A leg that opens a GraphQL subscription (Target.Subscription,
// docs/architecture/07-multi-protocol.md "Subscriptions") gets the POST that the Node
// has worded for it. What it sends is up to the Upstream. With sockets, the default,
// each attempt opens a connection of its own with the GET handshake of
// graphql-transport-ws over HTTP/1.1, and the 101 that ends the leg has that connection
// as its Body (snapshot.Switched), for whose first message the body of the POST is left.
// With graphql.subscriptions: sse each attempt sends the POST, and the leg ends with the
// event stream that answers it. Retries go by the request that is sent, so the default
// retryOn repeats a handshake that a service answers with 503, and the POST only where no
// connection to the service came about.
//
// The events are no response body. A Policy of the Upstream that reads one whole cannot
// decide on them, which the leg asks before the first onUpstreamRequest
// (snapshot.LegRun.Bodiless): one that fails closed ends the leg, of which nothing was
// sent then, and one that fails open is left out with that Phase alone.
//
// # Shared connections
//
// The attempts of a leg to a websocket Upstream in multiplex mode
// (docs/architecture/07-multi-protocol.md "Multiplexing") pick their Endpoint
// first, by the request of the session. They then ask snapshot.Outbound.Shares
// whether the session may have a place on the connection there (snapshot.Sharer.Admit),
// where a no ends the leg with nothing dialed and nothing retried, and for that
// place. Where there is one, the attempt sends nothing:
// it takes no slot, asks no breaker and no retry budget, runs no Policy and counts
// nowhere but in the Endpoint's load, for as long as the session has its place.
// Where there is none, one leg gets the dial (snapshot.SharedDial) and the others
// wait for it, each within its own attempt deadline. The dial is an attempt as any
// other, with the breaker, the budget, the bulkhead, the Policies of the Upstream,
// the span and the metrics of one, but on a request of the Node's own, so nothing
// of the client that came first is on a connection that others share. Whatever it
// comes to counts once for the Upstream, and is the end of the attempt of everybody
// who waited: each of them then decides on a retry by its own request, attempts and
// deadline (dialFailure). A dial that its leg gives up for a reason of its own, its
// client, deadline, budget or a fault, goes to one of the others instead. An answer
// other than 101 refuses the connection, and no client sees it. An open connection
// keeps the slot of its attempt until it closes, and nothing else of the request
// (switchedBody.detach).
//
// # Callers
//
// The attempts of an ai Upstream do not forward the client's request: a
// Caller (Target.Caller) makes the request that the Policies see and, from
// what they leave, the one that goes out, with a credential no Policy gets
// to see. It reads the start of the response, or all of it, before the
// Policies and the retry decision, still within the attempt's deadline: a
// provider that answers 200 and then stalls or reports an error has failed
// the attempt. The rest of the loop is the same, and the hooks, the attempt
// numbers and the deadline may span the legs of several candidates.
//
// # Brokers
//
// An Upstream with protocol kafka, nats or mqtt
// (docs/architecture/07-multi-protocol.md "Kafka, NATS JetStream and MQTT") has a
// runtime without Endpoints, health, balancers, pools and bulkhead: beside the
// breaker and the retry budget that every runtime has, it holds clients of the
// brokers (broker). A client has its own connections and picks among the addresses
// itself (messaging.Publisher, which Options.Brokers opens). One client publishes for
// all snapshots whose addresses, tls, credentials, producer settings and timeouts are
// equal (link), and other settings have a client of their own. It is opened when a Set
// is compiled and ends with the last Set that shares it: Run closes it on a goroutine of
// its own once its messages are confirmed, at the latest when the grace period of that
// snapshot is over. A new value of a secret or of a certificate, as the newest snapshot
// has it, opens a second client beside the first, which takes the messages once it is
// connected or the first one is not.
//
// An Upstream that event sources read (Config.Read) gives their consumers, which are no
// clients of this package, the same way to its brokers (sourceWay): what it takes to dial,
// to secure a connection and to sign in. A consumer has a lease on it, with the values that
// the secrets had when it was made, hears of other ones, and moves on with the lease to the
// next snapshot whose addresses, tls, credentials and timeouts are equal. One that only
// event sources read has no client that publishes.
//
// A leg to such an Upstream (Upstream.publish) is a loop of its own over the same
// resilience.Leg. The first attempt makes one message of the request as the
// onUpstreamRequest Policies leave it, and every attempt sends that message. Its value
// is the body of the gate, without a copy, and the client may read it after the leg and
// the request have ended (snapshot.BodyHolder). So the message keeps its place among the
// 1,024 of the Upstream that may wait for a confirmation, and its memory in the buffer
// budget, until the client lets go of it (outgoing). Where the expressions of messaging
// read request.body, the leg decodes the value once for them (Options.Decoder), and the
// memory of the decoded values goes back as soon as the message has its texts. The answer
// is a 202 without content, or a *LegError with the code of the same selection rule.
//
// Times come from the injected clock.Clock and randomness from the
// injected source, so tests run on clocktest.Fake. The package logs what
// concerns brokers: the state of each connection and the messages that they refuse,
// since their own words go nowhere else, and the connections that the Node does not
// open to keep credentials from the network. It also logs the recovered fault of a
// hedge whose leg goes on without it. All other errors reach the caller, telemetry and
// /debug/upstreams (Manager.Status, whose Live runtimes
// internal/gateway/upstream/forward turns into the endpoint's body).
package upstream
