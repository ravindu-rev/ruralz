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
// causes are for the log at debug. The result takes its fields on caching from the answers
// that it is made of, by the rules of a merged response (composition.SetCaching), and no
// other header field of theirs. The answers and their values give their memory back once
// the result is made, which has its own until the body of the response is closed.
//
// # Subscriptions
//
// A subscription is an operation with a result for each event of a service. Its leg opens a
// connection or an event stream for it alone, whichever of the two its client has, and
// nothing that one client sent or got is ever used for another one. The parts are the same
// on both kinds of Route:
//
//   - A feed is the subscription at its service, run by one goroutine: it has the leg opened
//     with a request that the Node words itself (upstream.Target.Subscription), reads one
//     event at a time and hands it on, past the onChunk Policies of the leg.
//   - A socket is the connection of a feed to a service with WebSockets, whose client of
//     graphql-transport-ws the Node is. Its session runs on goroutines of its own, so the
//     client learns how the subscription ended while the service has a goodbye to take still.
//     An event stream is read where it comes (overEvents).
//   - A taker is who the results are for: the response to a request (live), or an operation of
//     a session (operation).
//
// On a supergraph the planner stands between the feed and the taker. It makes one result of
// each event, with requests to other subgraphs that are over with that.
//
// No event is read ahead: the feed reads the next one once the taker is through with the one
// before, so a slow client holds back its own service and nobody else. Whatever the Node
// has of an event is reserved in the stream of its client, or in that of the leg's Policies.
// Who holds a part of that waits for no more of it (memory), since others may wait for the
// part, and a subscription without room for a result ends with RZ-RT-004. A message of a
// service that the Node has read is in hand (holder), and a response or a session that has
// to go away waits a while for what comes of it.
//
// A live is the taker, the stream.Source and the Body of a response at once, for a client
// that accepts Server-Sent Events. The subscription runs on a goroutine beside that of the
// request, and the two take turns: a result stays where it is until the request asks for the
// next one. The response begins once a service has the subscription. Until then an error is
// that of any request, and the answer of a service that opens none goes to the client as
// such.
//
// # Clients of events alone
//
// A client that accepts an event stream and nothing else (graphql.OnlyEvents) gets every
// answer of GraphQL in one. A PassThrough asks its service for JSON all the same (inJSON),
// so the response Phases and the Response Cache have the result that any other client gets.
// Once they are through, the handler puts it into events (InEvents): a refusal as the body
// of its response, and the one result of a query or a mutation as the Source of a stream
// (single), so that it passes the onChunk Policies of the client chain as it does on a
// session. filter.Response.Words tells a refusal from what a Policy answers, which stays
// as it is.
//
// # Sessions
//
// A sessions is the snapshot.Server of a Route on which clients send operations over
// WebSocket, in graphql-transport-ws or in graphql-ws, the older one (dialect). The Node
// answers the handshake itself. Each session has two Tasks on the loop of package
// websocket: listen reads what the client says and begins the operations, and reap breaks
// the silence of the session and has all of them end with it. What it takes to read a
// message waits for its memory (patient), as the message itself does, and the client waits
// with it.
//
// Each operation runs on a goroutine and on an exchange of its own (snapshot.Call.Operation)
// and is admitted like a request: by the bounds of the session, by those of the Node, by
// ratelimit and quota, by the checks of Decode and by the onRequestBody Policies. What
// refuses one is an error for its id, and leaves the others alone. A fault in one ends the
// session, and is raised again on the goroutine of the client's request.
//
// An operation counts among those that its client may have at once until its last message is
// on the way, since the client can begin another one as soon as it has that. What is over
// still holds its unit and its memory until that message is out and its service has had its
// goodbye. session.held bounds how many operations do, and while it is full the session
// reads nothing of its client. The metrics of the Route count each operation once
// (operation.count), as soon as the Node knows what became of it, so that goodbye is no
// part of its time.
//
// # Silence toward a client
//
// A proxy may cut a connection on which nothing goes by. So a session, and a response with a
// subscription, says something without content each time that it had nothing else to say for
// as long as the validation.graphql Policies let it (graphql.Session.KeepAlive). The Task
// reap does that for a session, since it waits for the end of that anyway, and live.Next for a
// response, with a piece that is no message (stream.Piece.Idle), while the goroutine of the
// subscription keeps the turn. Neither holds more for it than a timer.
//
// # Policies that read a response body
//
// The result of a query or of a mutation on a session is one message, with the bounds of an
// event, and to the Policies the body of a response all the same: those of an Upstream read
// the answer of their service, and the onResponse Policies that read a body run on the
// result before onChunk (operation.reviewed). What they leave has to be a result still. The
// events of a subscription are no such body, so a Policy that reads one cannot decide on
// them: bodiless and upstream.Target refuse the subscription under failureMode closed before
// a service is asked for anything, and it runs without the Policy under open.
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
// ruralz-partial and its codes. That of a mutation is no-store, since a cache in front of
// the Node would give it to the next GET, which then runs none. The operation goes to one
// Upstream in a POST to /graphql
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
// On a session every one of them is the error that ends its operation (feeds.refusal), in the
// words of the refusal or, for a code that has none for a client, by its title. A subscription
// over Server-Sent Events has them so until its response begins, and the problem document as
// the error event of any other stream from then on. The errors with which a service ends a
// subscription are its own, and the last result of the client. What is behind a code stands in
// the log of the Node at debug (feeds.failed), without a word of the service.
//
// The client of a fixed operation gets problem documents alone: 502 RZ-RT-015 for a
// variable without a value and for an answer without one, 502 RZ-UP-011 for a status
// other than 2xx, 413 RZ-RT-003 for variables over their bound, 503 RZ-RT-004 for a
// Node without memory for them, and 400 RZ-RT-033 for values that the operation cannot
// have on its supergraph.
package graphql
