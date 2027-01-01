// Copyright 2026 Revington
// SPDX-License-Identifier: Apache-2.0

// Package handler is the request handler of Ruralz Gateway
// (docs/architecture/03-data-plane.md): the http.Handler every client
// listener's Server shards share, which takes a request from its admission
// to its last onLog call. The ruralzd wiring builds one Handler with New
// and passes it to the listener Set (listener.Options.Handler).
//
// # Admission
//
// ServeHTTP first takes one in-flight unit (admission.Units). A full
// ceiling answers 503 RZ-RT-005 at once through the pre-routing limiter,
// before any snapshot is pinned, with no access record and no /tap event,
// so overload adds no log work; the response still counts in the listener
// and Node metrics and under route _unmatched. The request then pins the
// published snapshot (retire.Holder.Pin) with its pooled
// snapshot.PinnedRequest, whose Cancel cancels the request's root context
// and whose RC moves its connection deadlines, and keeps the pin until
// onLog is done. A request that finds no published snapshot, possible
// only around shutdown, gets 503 RZ-RT-016; one the ending protocol ends
// as it pins, after the Drain deadline, gets 503 RZ-RT-016 without any
// work. Body reads and response writes get 10 s deadlines at admission
// (AdmissionWindow) and the Route timeout plus RouteGrace once the Route
// is fixed, so the Route deadline alone ends the request and its 504 is
// still written. They are set
// through http.ResponseController under rec.Mu and never over deadlines
// the ending protocol moved. The pin and metric stripe is the
// connection's, offset by its request sequence.
//
// # Request hardening and routing
//
// A subprotocol that is the credential of a page leaves the header section before
// anything reads that, for the auth Policies of a WebSocket handshake alone
// (docs/architecture/08-security-and-identity.md "Credentials of a page that opens a
// WebSocket"). Request hardening looks at the request before the sampling decision, the
// span, the Router, a Phase or an expression does, since a CEL program that is cheap for
// every request within the limits runs without counting its cost (internal/cel). A request
// that it refuses is read by nothing but the condition and the fields of its access record.
// Before routing, in order: CONNECT is 404 RZ-RT-001; a header block over
// the snapshot's limits.maxRequestHeaderBytes or MaxFieldLines is 431
// RZ-RT-002, counted as RFC 9113's field-list size for every protocol, the
// request target included; conflicting framing net/http let through (a
// Transfer-Encoding other than exactly chunked or beside Content-Length,
// Content-Length field lines that disagree with the request's framing, as
// the HTTP/2 server lets a value through that is not a decimal number), an
// absolute-form target whose scheme is not the listener's, and an HTTP/2
// Host naming another host than :authority are 400 RZ-RT-017; a path
// NormalizePath refuses is 400 RZ-RT-017, and OPTIONS * is 404 RZ-RT-001
// (the listener Servers set DisableGeneralOptionsHandler). The fields that
// only the request of a message has leave every other request as soon as it
// has been counted, a refused one too (dropOfMessage), and the Connection
// field and the end-to-end fields it names are stripped before routing
// (httpfield.StripConnectionOptions).
// The listener's Router fixes the Route inside a ruralz.route.match span:
// none is 404 RZ-RT-001, a match.when runtime error 500 RZ-RT-006. These
// pre-routing responses run no Filter Chain, take a 5 s write deadline
// from the pre-routing limiter, which aborts without writing past 2,000 at
// once, and still get an access record and a /tap event.
//
// Where a Route with match.graphql comes next, the Router asks for the GraphQL
// operation of the request (docs/architecture/07-multi-protocol.md "Route
// selection by operation"), and only then is the request read before its Route
// is known: a GET from its query string, and a POST that names JSON from the
// first 64 KiB of its body (exchange.Request.ReadPrefix), which the client has
// PrefixWindow to send, else 408 RZ-RT-031. A spent buffer budget is 503
// RZ-RT-004, a declared length over limits.maxRequestBodyBytes 413 RZ-RT-003,
// and a request that GraphQL refuses, or whose operation does not show, is
// answered in the shape of a GraphQL result; all of them are pre-routing
// responses. Any other request, an upgrade included, carries no operation and
// goes to the first Route without match.graphql. The body of a request whose
// Route was chosen by its operation is read whole after onRequestHeaders and held
// to what its beginning said, unless the Route's Decoder reads GraphQL itself.
//
// # The matched Route
//
// The Route timeout starts at the request start: on the handler's clock it
// cancels the root context with context.DeadlineExceeded, which ends State
// Store calls, legs and body reads, and an Upstream attempt it cuts counts
// as timed out. What the Route serves then picks how the request goes on
// (docs/architecture/07-multi-protocol.md "One listener, dispatch after the
// match"):
//
//   - A WebSocket upgrade on HTTP/1.1 goes to the Route's Upgrade Server,
//     and every request of a Route with a Calls Server to that one ("Served
//     requests").
//   - An upgrade on a Route that serves no session is 400 RZ-RT-023, and a
//     plain request on a websocket Route 426 RZ-RT-030 with Upgrade:
//     websocket, which an HTTP/2 client does not get. Both are answered
//     before onRequestHeaders, and the response Phases run on them as on any
//     generated response.
//   - Any other request is one HTTP exchange, below, of which a Route with a
//     Decoder has the request read before its first onRequestBody Policy.
//   - A Route of a protocol the Node has nothing to serve with, which the
//     serve check refuses, is an internal fault, 500 RZ-RT-025.
//
// In an HTTP exchange the executor runs onRequestHeaders. A redirect Route
// answers there (docs/architecture/09-traffic-management-and-resilience.md
// "Redirects"): its redirect status with the Location its
// snapshot.Redirector builds from the request's scheme, Host field,
// normalized path, raw query and Base variables, and no content, or 500
// RZ-RT-027 when its locationExpression failed or built no valid Location;
// no body is read, onRequestBody, onRoute and no Forwarder run, and the
// response Phases run on it. On any other Route the request body is prepared
// (exchange.Request.PrepareBody: a gated body read whole as client I/O, a
// declared or read length over limits.maxRequestBodyBytes 413 RZ-RT-003, a
// spent buffer budget 503 RZ-RT-004, one that is not the strict JSON a CEL
// field or a Policy of the Route reads 400 RZ-RT-028, a body that cannot be
// read aborts the request); the Route's Decoder, if it has one, reads the
// request of its protocol from the gated body and refuses it, or leaves what
// later Filters read from filter.Exchange.Protocol, and one that asks for a
// stream is a long-lived operation from there on ("Streams"); onRequestBody
// runs; the Route's Transcoder, on a Route with HTTP criteria to grpc Upstreams,
// makes a call of the request as its Policies left it, or refuses it (404
// RZ-RT-001 for one that no HTTP rule takes, 400 RZ-RT-028 or RZ-RT-029 for one
// that does not fit the method, 413 RZ-RT-003 for a message over the limit);
// onRoute runs; then the Route's Forwarder (plain upstreams or
// composition; an MCP Server has none, since its ai.mcp Policy answers, and a
// request that the Policy's when skipped is 403 RZ-AI-002) runs with the
// executor's leg hooks, the request's sampling decision, the Route deadline,
// the client hop's Via entry, the client's request trailers (without the
// fields the client's Connection field named, which are hop-by-hop in the
// trailer section too: httpfield.StripNamed, and without those that only a
// message has) and, on a Route with upstreams
// for an HTTP/1.1 or later client, the 103 Early Hints relay, and, on a Route
// with mirrors when the Node runs a mirror Runner, unless the Decoder found a
// request for a stream, the request as the snapshot.MirrorSink its first sent
// attempt is offered to, which hands it to the Runner with the request's
// snapshot, Base variables, Route deadline and stripe (upstream/mirror); a
// composition keeps Ruralz-Partial on the response it builds when an optional
// step was left out. A streamed body cut at its limit while a leg sent it is
// 413 RZ-RT-003; one whose read fails while a leg sends it (its framing broke,
// it ended short of its declared length, its read deadline passed) is no
// Upstream failure, and the request aborts. A leg
// failure becomes the problem document of its RZ code; one with an RZ-UP code,
// or that of a model for which no provider answers, is an Upstream failure, on
// which the Response Cache may still serve stale-if-error. A Forwarder that has
// to know whether the client has left asks snapshot.Outbound.Gone. A Route that
// gates its response reads the Upstream body whole before onResponse, or only
// one that is no stream (snapshot.BodyNeeds.DocumentGate): over
// limits.maxResponseBodyBytes 502 RZ-UP-010, a spent budget 503 RZ-RT-004, a
// body a deadline ended 504 RZ-UP-003, another failed read 502 RZ-UP-004.
// onResponse runs on the response (executor.Run.Response).
//
// # Served requests
//
// A snapshot.Server frames the exchange with the client itself, a WebSocket
// session or a gRPC, gRPC-Web or Connect call, over the snapshot.Call the
// handler gives it: the client request with a body, and a response writer,
// whose I/O is client I/O and counts in the request's bytes; the request
// Phases, the legs' input and the response Phases, run as for an HTTP
// exchange; and the commit, under the same locks, so the ending protocol
// sees it. The Server answers through the handler (Answer), writes its own
// framing after Commit, or lets its protocol library answer, whose first
// final header section commits a Node response. A Server that takes the
// connection over (Hijack) takes its deadlines from the ending protocol too,
// which then only cancels the request's context, and the handler closes the
// connection once the Server returned. A Server whose exchange is a session
// or streams its messages says so with LongLived: from there on it is a
// long-lived operation, and is told to go away, as an event stream is
// ("Streams"), with a write deadline of its own; Stream passes its messages
// through the onChunk Policies. A Server that answers a handshake itself may
// have the response Phases run on its 101 before there is a leg, to know which
// pages may read it (docs/architecture/07-multi-protocol.md "Pages of other
// origins"). They do not run again on what that Server then answers with, which
// has the header fields that they left, but they do on the response of an
// Upstream. The request then ends as any other:
// onLog, the access record and /tap, with the status its framing ended with
// where the Server gave one, and the metrics by the committed status. A
// Server that returns without an answer is a fault, 500 RZ-RT-025, unless
// the client went away, when the request aborts.
//
// The leg of a unary call (Unary) has the mirrors of the Route, as that of an HTTP
// exchange does. No mirror gets a stream or a session, whose operations are mirrored
// one by one.
//
// Operation begins an operation that a session carries, such as a GraphQL
// operation (docs/architecture/07-multi-protocol.md "Subscriptions"), which is
// admitted like a request: a POST with the body its Server read, from the client
// that the session's onRequestHeaders authenticated and to the path it left. It has
// an in-flight unit, an exchange, a run of the Route's chain and a stream of its
// own. The ratelimit and quota Policies of onRequestHeaders run for it, but no
// other Policy of that Phase, then onRequestBody, its legs and, for each of its
// messages, onChunk. The one result of a query or a mutation passes the onResponse
// Policies that read a response body before that (Result), while the others ran on
// the 101 of the session. It has the Route's timeout for a request and the Route's
// mirrors, unless LongLived makes it one that lasts with its session, as a
// subscription does, which no mirror gets. At its end a quota settles what it
// reserved; onLog runs for the session alone, whose access record tells what the
// Policies of all its operations did and which leg answered last.
//
// # Internal requests
//
// A Filter of a request Phase may have the Node make a request for its client
// (filter.Exchange.Internal), a tool call of an ai.mcp Policy
// (docs/architecture/03-data-plane.md "Internal requests"). It runs on the
// client request's goroutine, connection, listener and snapshot as a request
// of its own: its in-flight unit first, then hardening, the Router and the
// matched Route, to onLog, with its own state, access record, /tap event,
// metrics and server span, a child of the client request's. The rest is what
// sets it apart:
//
//   - It is for one Route, which the compiler listed (snapshot.Internal).
//     What the Router gives to another Route is 404 RZ-RT-001, as if none
//     matched, and that Route's chain does not run.
//   - Its header section is the Node's own. Of the client's fields it holds
//     the credentials the Route's Policies read, as the client sent them, and
//     the client address and the client's scheme where a trusted proxy named
//     them, so that every leg forwards what it would for a request of the
//     client's own; the client's TLS state goes with it. No identity does: the
//     Route authenticates the client itself.
//   - Those credentials are for the Route's Policies alone. What of them no
//     Policy wrote itself is withheld from every leg (snapshot.Outbound
//     .Withheld), so an Upstream gets neither the client's token nor its key,
//     whatever the Route's Policies are, and the Response Cache keeps the
//     entries of such requests apart (filter.Received.Internal).
//   - Its deadline is the earlier of the two Routes'. It ends with the
//     client's request, when the client leaves and when the ending protocol
//     ends that request, whose pin holds the snapshot for both.
//   - Its response is gated and asked for without a content coding, and goes
//     to the Filter with its bytes reserved until the client's request ends.
//     No response time or 103 is spent on the client, and its time is not
//     gateway-added time of the client's request.
//   - It starts no other internal request.
//   - A fault in it is answered 500 RZ-RT-025 to the Filter alone.
//
// # Messages
//
// Run is one attempt of a message that an event source took from its broker, or that an
// MQTT device published (docs/architecture/07-multi-protocol.md "A message as a request").
// The message becomes a request (message.load), which takes the same path as one of a
// client, on the goroutine of its caller. The rest is what sets it apart:
//
//   - It has no connection: its stripe is one of those that connections get
//     (retire.Holder.ConnStripe), and there are no deadlines of client I/O, no pre-routing
//     limiter, no Early Hints and no share of the long-lived operations.
//   - Its pin comes before its in-flight unit, since the snapshot says first whether the
//     message may still run as it is (ingress.Arrival.Fits). Neither has to be waited for.
//   - As much of its header section is read as net/http reads of a client's: 256 KiB and
//     500 values. More is 431 RZ-RT-002, as is a header block over the limits of the
//     snapshot, and what an access record tells of such a message is bounded as for a client.
//   - Its body is the value of the message where the caller has it, which is neither copied
//     nor reserved a second time (exchange.Request.LendBody).
//   - The identity of a device that signed in is there before the first Phase, and the chain
//     has no Policy that would ask for it again (docs/architecture/07-multi-protocol.md
//     "MQTT listeners").
//   - Nobody gets its answer. The body is read to its end within the Route timeout and
//     dropped, an event stream too, so that the connection to the Upstream can be used
//     again. One that breaks off or does not end in time is no answer.
//   - How it ended (ingress.Ending) is settled with the status and the code of the answer
//     that a client would have got, and with what the legs said: whether an Upstream may
//     have the message, whether a broker refused it for good, and how long the Upstream
//     wants to be left alone.
//   - An attempt of an event source's message that found no room, or no Upstream, is none:
//     the message waits. Its Policies give back what they took, and no onLog, request
//     metric, count of a Rollout, access record, /tap event or span is left (withdraw). Since
//     only the end tells, the copies for mirrors and the child spans wait for it.
//   - A fault in it ends it with 500 RZ-RT-025 and goes no further.
//
// # The response
//
// The handler commits the response onResponse left under the request's
// wmu, which orders it against 103 relays, and rec.Mu, so the ending
// protocol sees the commit: a request it ended first gets 503 with its end
// code (RZ-RT-014 or RZ-RT-016) instead. The header section takes, after
// onResponse, the RateLimit-Policy and RateLimit fields the ratelimit and
// quota Policies recorded; the Node's Date on every generated response
// and on a forwarded one without its own; no sniffed Content-Type. A
// generated error carries the RFC 9457 problem document of its code with
// the request's trace ID as requestId, in the shape and with the header fields
// that the clients of the Route's API expect where its Decoder knows them
// (snapshot.Problems), whoever answers and however early; a HEAD request, 1xx,
// 204 and 304 get the header section only. A buffered body is written whole; an
// Upstream body is copied as it arrives through one 32 KiB buffer
// (CopyBufferBytes), feeding the Response Cache tees, flushed after every
// read when it has no Content-Length; client writes are outside
// gateway-added time. A generated or stored response without a body never
// gets that of the Upstream it stands in for. The Upstream's declared trailer
// fields are announced before commit (chunked on HTTP/1.1) and every
// forwardable trailer field follows the body; an HTTP/1.0 client gets none.
// An Upstream body that fails after commit, or a streamed request body that
// passes its limit after commit, aborts the request with
// http.ErrAbortHandler, which resets the HTTP/2 stream or closes the
// HTTP/1.1 connection, so a cut body never reads as whole; its code is the
// read's or RZ-UP-009. An event stream can say so instead ("Streams").
//
// # Streams
//
// A text/event-stream response with content, one whose leg reads its
// messages (snapshot.UpstreamResponse.Source), and one in a framing that the
// Decoder of the Route knows (snapshot.Replayer), is a stream of messages
// (docs/architecture/03-data-plane.md "Streaming",
// docs/architecture/07-multi-protocol.md "Server-Sent Events"):
//
//   - It is a long-lived operation on every Route: the request's in-flight
//     unit moves into the share those have once the response headers are in,
//     as snapshot.Outbound.Admit or at the latest when the leg returned, or
//     once the Decoder read that the client asks for a stream
//     (snapshot.Streamed), which also gives the request the Route's deadline
//     for streams. A full share is 503 RZ-RT-005 before commit.
//   - Without an onChunk Policy the bytes are copied as they come. With one,
//     the stream reserves its part of the buffer budget before commit, else
//     503 RZ-RT-004, and package stream passes each message through the
//     Policies of the leg and of the client. One in a content coding is
//     unreadable: a closed Policy answers in its place, before commit.
//   - The header section goes out at once, without a Content-Length, and
//     every message before the next is read, so a client that reads slowly
//     stalls its own Upstream and nothing else. One write may take
//     WriteWindow; a client that takes longer loses the stream.
//   - A Route that gates its response reads the stream whole instead, or its
//     Forwarder does and tells so (snapshot.Outbound.Gates). The client's
//     onChunk Policies run behind onResponse, so they see the events of a
//     gated, a replaced and a stored body as those go out (replayStream). A
//     gate that the Route deadline ended is 504 RZ-RT-034.
//   - A response that is only the beginning of something, of the events of a
//     GraphQL subscription or of a session of operations
//     (snapshot.UpstreamResponse.Live), is never gated, and neither the Response
//     Cache nor a Policy that reads a body whole runs on it.
//   - A Source whose messages stand between words of their protocol frames each
//     behind the Policies, which see the message alone, and has the last word where
//     the stream is complete (stream.Framer).
//   - A Source may say something of its own while its service is silent, such as a
//     comment that keeps the connection busy (stream.Piece.Idle). It goes out as it is,
//     and no Policy sees it.
//   - The result of a GraphQL query or mutation goes out as a stream of that one message
//     to a client that takes events alone, in the place of its body behind onResponse,
//     and a refusal in the words of GraphQL as a body of events (replyEvents).
//
// An open stream ends early in the words of its protocol: with a retry hint
// and no code when it has to go away, because its snapshot becomes closing or
// its Node drains (Deps.Streams) and its client can take it up again
// (stream.Resumer), and with an error event that holds the
// problem document of the code when its Upstream or a closed Policy failed or
// a message is over limits.maxChunkBytes. Where the words do not fit, inside
// an event or in a content coding, and at the hard end of the ending protocol,
// the request aborts, and a client that went away or read too slowly gets
// nothing and leaves no code. A Filter that ends a stream on purpose ends it
// as a whole one, which the Response Cache still does not store. An event
// stream is a session in the metrics, under the label sse whatever its framing,
// and has message counts when its messages were read.
//
// # Early Hints
//
// The handler is the snapshot.EarlyHints of a plain upstreams leg: each
// request has its own token, so a 103 the transport delivers after the
// attempt, or after the request, writes nothing. A relayed 103 carries the
// Upstream's fields without hop-by-hop ones, the fields its own Connection
// field names included, which leave the header map again after it, and
// nothing is relayed once the final response is committed.
//
// # onLog, the access record and /tap
//
// After the response, the handler records the outcome (Final: status, 0
// when the client went away before any response, code, committed) and
// runs onLog and every Finish on a context the client's departure does
// not cancel. It counts ruralz_http_requests_total and
// ruralz_http_request_duration_seconds on the Route or _unmatched, or for a
// session ruralz_http_session_duration_seconds of its protocol in the
// latter's place, ruralz_http_listener_requests_total with the response's
// origin, ruralz_http_node_responses_total for a Node-generated response with
// a code, ruralz_http_gateway_duration_seconds (gateway-added time to the
// last byte, or to header commit for an event stream; a session a Server
// serves is not measured), the body sizes and ruralz_http_active_requests; a
// request without a status (the client left first) counts in no status
// family.
//
// Gateway.spec.telemetry.accessLog.when selects the access record over the
// onLog variables; a runtime error writes it and counts
// ruralz_telemetry_access_log_cel_errors_total, and the record of a request
// that called an AIProvider (filter.Exchange.AddUsage) is written whatever
// when selects. The calls of an AI Route are recorded there between onLog and
// the access record, from its modelcall.Calls. The record holds the handler's
// fields beside the exchange's (exchange.Request.FillAccess): span, Revision,
// protocol, status, code, durations (upstream_duration from the Upstream
// layer's sections), body sizes, message counts, client address, TLS version
// and the last leg. /tap gets the exchange, redacted with the Revision's
// credential headers, while a subscriber listens.
//
// # Faults
//
// A panic in request handling outside the Filter Chain is recovered: it is
// logged at error with its stack and the trace ID, the pin, the in-flight
// unit and the pooled state are released, and the request answers 500
// RZ-RT-025 when nothing was written, else aborts with
// http.ErrAbortHandler. The 500 counts in the Route, listener and Node
// response metrics and ends the server span; onLog, the access record and
// /tap do not run on the state a fault left.
//
// # Statuses
//
// A Node-generated response's status comes from the code registry, read
// once at New into a table: errcode.Status builds the registry per call,
// which the request path does not pay. A code whose status holds only before
// commit has that one, and a code without a status, such as RZ-UP-009 in an
// error event, is 502.
//
// Times come from the injected clock, which ruralzd sets to the process
// clock: the request start, the Route deadline the Upstream layer compares
// with its own process clock, the deadline timer, durations and the Date
// field share it, so in the controllable-clock test build they all move
// only on the harness's commands. The connection's read and write
// deadlines, which the Go runtime enforces, are dated on the injected wall
// clock instead, at the same distance from the request start
// (docs/engineering/03-testing-and-quality-strategy.md "Hermetic rule
// scope"); tests drive the handler with
// internal/gateway/handler/handlertest.
package handler
