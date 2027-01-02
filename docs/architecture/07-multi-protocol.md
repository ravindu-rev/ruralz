# Multi-Protocol Support

## Summary

This document decides how Ruralz Gateway carries HTTP/1.1, HTTP/2, HTTP/3, gRPC, GraphQL, WebSocket, Server-Sent Events, Kafka, NATS JetStream and MQTT through a `Route` match, an `Upstream` `protocol` and the fixed Filter Chain. It fixes the protocol matrix, libraries, Phase mapping, limits and wire-proxy stance: brokers are Upstreams, whose own protocols no Node proxies. Read it before designing a non-REST Route.

## Scope and non-goals

In scope: client protocols, [Configuration model](02-configuration-model.md#upstream) `Upstream` protocols, the Phase mapping principle P7 ([Vision and positioning](../vision/01-vision-and-positioning.md#principles)) requires, libraries, limits and termination. "Pack 8.10" names a [foundation pack](../_meta/foundation-pack.md) section.

Non-goals: listeners, the Router, the error format and chunk mechanics ([Data plane](03-data-plane.md)); AI dialects and Token Budgets ([AI/LLM gateway](06-ai-llm-gateway.md), [ADR-0014](../adr/0014-ai-api-surface.md)); authentication semantics ([Security and identity](08-security-and-identity.md)); retries and breakers ([Traffic management and resilience](09-traffic-management-and-resilience.md)); durable event storage (vision non-goal 5); kinds and fields ([Configuration model](02-configuration-model.md)).

## Protocol matrix

Rows are client protocols, columns `Upstream.spec.protocol` values; `N/A` pairings have no meaning.

| Ingress | `http` | `grpc` | `graphql` | `websocket` | `kafka` | `nats` | `mqtt` | `ai` |
|---|---|---|---|---|---|---|---|---|
| REST and plain HTTP over HTTP/1.1, HTTP/2 or h2c | Yes | Yes | Yes | N/A | Yes | Yes | Yes | Yes |
| REST and plain HTTP over HTTP/3 | Yes | Yes | Yes | N/A | Yes | Yes | Yes | Yes |
| gRPC | Yes | Yes | Not planned | N/A | Not planned | Not planned | Not planned | N/A |
| gRPC-Web and Connect | Yes | Yes | Not planned | N/A | Not planned | Not planned | Not planned | N/A |
| GraphQL query and mutation | Not planned | Not planned | Yes | N/A | Not planned | Not planned | Not planned | N/A |
| GraphQL subscription | N/A | N/A | Yes | N/A | Not planned | Not planned | Not planned | N/A |
| WebSocket | N/A | N/A | N/A | Yes | Not planned | Not planned | Not planned | N/A |
| Server-Sent Events | Yes | Not planned | Yes | N/A | Not planned | Not planned | Not planned | Yes |
| MQTT from devices ([MQTT listeners](#mqtt-listeners)) | Planned (M4: Event ingress) | Not planned | Not planned | N/A | Planned (M4: Event ingress) | Planned (M4: Event ingress) | Planned (M4: Event ingress) | N/A |
| Topic consumption from Kafka, NATS or MQTT ([Topic ingress](#topic-ingress)) | Planned (M4: Event ingress) | Not planned | Not planned | N/A | Planned (M4: Event ingress) | Planned (M4: Event ingress) | Planned (M4: Event ingress) | N/A |
| Kafka or NATS wire protocol from clients | N/A | N/A | N/A | N/A | Not planned | Not planned | N/A | N/A |

- REST to `grpc` (transcoding) and gRPC to `http` (reverse) need descriptors from `grpc.descriptors` ([HTTP/JSON transcoding](#httpjson-transcoding-and-reflection)); REST to `graphql` sends one fixed operation ([Fixed operations](#fixed-operations)).
- Not planned: GraphQL and gRPC to each other (no schema mapping); MQTT and consumed messages to `grpc` or `graphql` (no message contract); RPC and sessions to brokers (no per-message Route); SSE from `grpc` (use gRPC-Web or Connect); wire ingress ([stance](#native-wire-proxy-stance)).

## HTTP/1.1, HTTP/2 and HTTP/3

| Aspect | Design |
|---|---|
| Use cases | REST APIs, webhooks, browsers, and the carrier for gRPC-Web, Connect, GraphQL and SSE; HTTP/3 for lossy networks |
| Kind mapping | `Gateway.spec.listeners[]` with `protocol: http` or `https`, `http3: true` on `https` ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)); `Route.spec.match` on `hosts`, `path`, `methods`, `headers`, `when`; `Upstream.spec.protocol: http`, with `httpVersion` for h2c and HTTP/3 |
| Policy applicability | Every registered Policy type at its registered Phases and scopes (pack 10) |
| Limits | Gateway `limits.maxRequestHeaderBytes`, `maxRequestBodyBytes`, `maxResponseBodyBytes`, `maxBufferedBytes`; Route `timeout` |

### One listener, dispatch after the match

`net/http` serves HTTP/1.1 and HTTP/2 through `Server.Protocols`, h2c by prior knowledge only ([source](https://go.dev/doc/go1.24)), never the deprecated `golang.org/x/net/http2` `Server` or `Transport` ([source](https://github.com/golang/go/issues/78064)). After the header match fixes the Route (pack 4), its match type and Upstream protocol pick the handler:

| Route after the match | Handler | Planned |
|---|---|---|
| `match.grpc` | gRPC, gRPC-Web and Connect calls ([gRPC](#grpc)) | |
| `path` match to a `grpc` Upstream | HTTP/JSON transcoder | |
| `Upgrade: websocket` to a `websocket` or `graphql` Upstream or a supergraph, without `graphql.operation` | WebSocket session | |
| Other requests to a `graphql` Upstream or a supergraph | GraphQL pass-through, or with a supergraph the engine, with the client's operation or that of `graphql.operation` | |
| `ai` Upstream | AI surface decoder ([Surface decoder](06-ai-llm-gateway.md#surface-decoder)) | |
| No Upstream, an `ai.mcp` Policy | MCP Server ([MCP Server](06-ai-llm-gateway.md#mcp-server)) | |
| `kafka`, `nats` or `mqtt` Upstream | Publisher | |
| Anything else | HTTP reverse proxy: a response without `Content-Length` or with `text/event-stream` flushes after every Upstream read, trailers follow the body and a 103 Early Hints is relayed ([Streaming](03-data-plane.md#streaming), [Upstream layer](03-data-plane.md#upstream-layer)) | |

A WebSocket upgrade, `Upgrade: websocket`, on a Route that serves no session, such as one whose Upstream protocol is `http`, is rejected after the match and before `onRequestHeaders` with 400 `RZ-RT-023`, and the response Phases run on it as on any generated response. Any other `Upgrade` token, `h2c` included, is dropped with the other hop-by-hop fields, and the request is served as HTTP/1.1. A plain request to a `websocket` Upstream is rejected at the same point with 426 `RZ-RT-030` and `Upgrade: websocket`, a field an HTTP/2 or HTTP/3 client does not get.

The body of a request comes ahead of the Node that reads it by about 256 KiB (target) over HTTP/1.1 and HTTP/3, and by 64 KiB (target) over HTTP/2 ([Bounded resources](03-data-plane.md#bounded-resources)). About as much comes in one round trip, so one large upload over HTTP/1.1 from a client 50 ms away has 5 MB/s, from 10 ms away 28 MB/s and from 1 ms away 280 MB/s, and one over HTTP/2 about a quarter of that (hypothesis). Several uploads on connections of their own do not share that bound.

### HTTP intermediary behavior

Toward the client the Node answers as the origin server, and toward the Upstream it is the client: a gateway in the terms of RFC 9110 section 3.7. Beside the framing, hop-by-hop and header-limit rules of [Data plane](03-data-plane.md#listeners-and-protocols) and [Request hardening](08-security-and-identity.md#request-hardening), it treats these cases as follows; the [protocol conformance suite](../engineering/03-testing-and-quality-strategy.md#conformance-suites) holds one case per row. A malformed HTTP/3 request reaches no handler: quic-go resets its stream with `H3_MESSAGE_ERROR` ([source](https://github.com/quic-go/quic-go/blob/v0.67.0/http3/headers.go)).

| Case | The Node's answer | Rule |
|---|---|---|
| `Expect: 100-continue` | A request Phase that rejects sends its final status without reading the body; otherwise `100 Continue` goes out when the Node first reads the body. The Upstream request carries no `Expect`. On HTTP/1.1, `net/http` answers any other expectation with a plain 417 before any handler, and ignores the `100-continue` of an HTTP/1.0 request ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/server.go)); on HTTP/2 and HTTP/3 another expectation is dropped | RFC 9110 section 10.1.1 |
| `Upgrade` | On HTTP/1.1, `websocket` on a Route whose Upstream protocol is `http` is 400 `RZ-RT-023`, and on one to a `websocket` Upstream it opens a session ([Session lifecycle](#session-lifecycle)); any other token, `h2c` included, is dropped and the request is served as HTTP/1.1 ([above](#one-listener-dispatch-after-the-match)). An HTTP/1.0 request's `Upgrade` is ignored. On HTTP/2 and HTTP/3, `Upgrade` is a connection-specific field that makes the request malformed, which `net/http` answers with a plain 400 before any handler ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/internal/http2/server.go)) | RFC 9110 section 7.8; RFC 9113 section 8.2.2; RFC 9114 section 4.2 |
| 1xx responses | An Upstream's 103 Early Hints on a Route with `upstreams` is relayed to an HTTP/1.1 or later client before the final response, as [Upstream layer](03-data-plane.md#upstream-layer) states; an HTTP/1.0 client gets no 1xx. `100 Continue` is handled per hop: a client sees only the Node's own (the `Expect` row), never an Upstream's. Other 1xx responses are not forwarded | RFC 9110 section 15.2 |
| Trailer fields | An Upstream's trailers reach the client as [Upstream layer](03-data-plane.md#upstream-layer) states; a client's request trailers reach the Upstream after the body by the same rule, without hop-by-hop and framing fields, and those of an HTTP/2 or HTTP/3 request only when its `Trailer` field announced them. No Phase reads or edits them | RFC 9110 section 6.5; RFC 9112 section 7.1.2; RFC 9113 section 8.1; RFC 9114 section 4.1 |
| `TE` | Hop-by-hop: a `trailers` member reaches the Upstream as exactly `TE: trailers`, and no other member does. An HTTP/2 or HTTP/3 request whose `TE` holds anything else is malformed, which `net/http` answers with a plain 400 before any handler ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/internal/http2/server.go)) | RFC 9110 section 10.1.4; RFC 9113 sections 8.1.1 and 8.2.2; RFC 9114 section 4.2 |
| `Via` | Each Upstream request gains an entry after any the client sent, naming the client hop's protocol and the pseudonym `ruralz`: `1.0 ruralz`, `1.1 ruralz`, `2 ruralz` or `3 ruralz`. A Response Cache replay, which has no client hop, and the request of a [message](#a-message-as-a-request), which came over no HTTP, gain none. Responses get none | RFC 9110 section 7.6.3 |
| `Server` and `Date` | The Node adds no `Server`; an Upstream's passes unless a `headers` Policy removes it. An Upstream's `Date` passes unchanged; a forwarded response without one, and each generated response, gets the Node's | RFC 9110 sections 6.6.1 and 10.2.4 |
| Absolute-form target | Accepted on HTTP/1.1; its authority replaces `Host` for routing and forwarding. A scheme other than the listener's, `http` on an `http` listener and `https` on an `https` one, is 400 `RZ-RT-017` | RFC 9112 section 3.2.2 |
| Asterisk-form target | `OPTIONS *` matches no Route: 404 `RZ-RT-001`. The listeners' servers set `DisableGeneralOptionsHandler`, so `net/http` passes the request on instead of answering 200 itself ([source](https://pkg.go.dev/net/http#Server)), as quic-go does | RFC 9112 section 3.2.4 |
| `Host` and `:authority` | An HTTP/2 request whose `Host` names another host than `:authority`, compared lowercased and without a default port, is malformed and gets 400 `RZ-RT-017`; an HTTP/3 request is malformed once the two are not the same letter for letter. `net/http` answers an HTTP/1.1 request without `Host`, or with two, with a plain 400 ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/server.go)). Toward the Upstream, `Host` is the Endpoint authority, and the client's host travels in `X-Forwarded-Host` ([Client address](08-security-and-identity.md#ip-filtering-and-geoip)) | RFC 9112 section 3.2; RFC 9113 section 8.3.1; RFC 9114 section 4.3.1 |
| `Content-Length` | Equal repeated field lines count as one; differing values, or a comma-separated list, get a plain 400 from `net/http`, which closes the connection ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/transfer.go)). On HTTP/2, a `content-length` that differs from the DATA payload makes the request malformed, and the Upstream never receives it complete: `net/http` resets the stream with `PROTOCOL_ERROR` for DATA beyond the declared length, for differing `content-length` field lines and for content declared on a stream that ends with its HEADERS; a value that is not a decimal number, such as a comma-separated list, which its HTTP/2 server reads as 0, reaches the handler's framing check, 400 `RZ-RT-017` ([Data plane](03-data-plane.md#listeners-and-protocols)); a stream that ends short is reset with the `INTERNAL_ERROR` of an aborted request, since a handler cannot choose the reset code ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/internal/http2/server.go)). On HTTP/3, a length that differs from the content, field lines that differ and a value that is not one decimal number each make the request malformed. On both, content is known to end where it should only once the stream did, so the last of a declared length goes to the Upstream after that | RFC 9110 section 8.6; RFC 9112 section 6.3; RFC 9113 section 8.1.1; RFC 9114 section 4.1.2 |
| `HEAD` and 304 | `methods` match literally: a HEAD meets a Route whose `methods` list HEAD, or that sets none. A forwarded HEAD stays HEAD, and its response keeps the Upstream's framing fields without content; a transcoded one is a call, of whose reply the client gets the header section ([HTTP rules](#http-rules)); a 304 has no content; a generated response to a HEAD sends its header section only | RFC 9110 sections 9.3.2 and 15.4.5; RFC 9112 section 6.3 |
| Fields of a message | `ruralz-topic`, `ruralz-message-id`, `ruralz-message-key`, `ruralz-message-null`, `ruralz-message-time` and `ruralz-client-id` go no further from the header section or the trailer section of a client: no Route is chosen by them, and no Policy and no Upstream gets them. Only the request that the Node makes of a message has them | [A message as a request](#a-message-as-a-request) |

### HTTP/3

With `http3: true`, `quic-go` `http3` serves the same Routes on UDP 8443, which clients find through `Alt-Svc` at the listener's `http3AdvertisedPort` ([Listeners and protocols](03-data-plane.md#listeners-and-protocols)); native gRPC and WebSocket need TCP, while gRPC-Web and Connect do not. quic-go is pinned, since pre-1.0 minors such as v0.63.0 break APIs ([source](https://github.com/quic-go/quic-go/releases/tag/v0.63.0)), and refused in FIPS 140-3 mode, since it skips FIPS enforcement for Initial packets ([source](https://github.com/quic-go/quic-go/blob/master/FIPS140.md)); binary upgrades lose QUIC connections ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)).

The handler sees an HTTP/3 request as it sees an HTTP/2 one, so the Phases, the limits and the table above hold for both. One fact has to be waited for: the HEADERS frame of an HTTP/2 request without content says that the request ends with it, while an HTTP/3 request ends with its QUIC stream. A client sends that end in the packet of the header section, so only loss, reordering or content on its way keeps it back. The Node waits for it, 200 ms at most (target), before it serves a request without `Content-Length` whose method defines no content (`GET`, `HEAD`, `DELETE`, `OPTIONS`, `TRACE`) and one that declares a length of 0. A request found to have no content is retried and cached as over HTTP/2; any other without `Content-Length` goes to the Upstream as one of unknown length.

A response can be whole before its request is, such as a 401 or a 413 to an upload. The Node then tells the client with `H3_NO_ERROR` to stop sending, and the client keeps the response (RFC 9114 section 4.1). Browsers on Chromium before version 161, Chrome and Edge among them, never show it: they look at a response once their whole request is out, and wait for ever when told to stop ([source](https://github.com/chromium/chromium/commit/ff921eedffd6b2ca520bd228ebbc2cf7dd8f6f9b)). From a client whose `User-Agent` names such a version, as `Chrome/` or as `Cronet/`, Chromium's library for apps, the Node therefore reads the rest of the request and drops it before it ends the response. It has the time that the request's body had, which is 4 s at most for a response before routing ([Bounded resources](03-data-plane.md#bounded-resources)); after that it resets the stream with `H3_REQUEST_CANCELLED`, which such a browser reports as an error.

### Upstream HTTP versions

An `http` or `graphql` Upstream picks the HTTP version of its connections with `httpVersion`:

| `httpVersion` | Connections | Needs |
|---|---|---|
| `auto` (default) | HTTP/1.1 in cleartext; over TLS, HTTP/2 when ALPN agrees on it, else HTTP/1.1 | Nothing |
| `h2c` | HTTP/2 in cleartext with prior knowledge, `UnencryptedHTTP2` of `net/http` ([source](https://pkg.go.dev/net/http#Protocols)) | No `tls` |
| `http3` | HTTP/3 over QUIC, on client connections of `quic-go`'s `http3` ([source](https://pkg.go.dev/github.com/quic-go/quic-go/http3#ClientConn)) that the Node pools itself | `tls` |

`h2c` and `http3` are what the operator says the service speaks, so the Node neither probes for them nor falls back: an attempt on an Endpoint that speaks another version fails, with error kind `reset` under `h2c` and `connect` under `http3`. The other protocols fix their version: `grpc` always uses HTTP/2, in cleartext with prior knowledge, `websocket` HTTP/1.1, and `ai` providers are reached as under `auto`. A Node in FIPS 140-3 mode refuses `httpVersion: http3` as it refuses `http3: true` on a listener.

Timeouts, retries, breakers, bulkheads, health checks and TLS settings mean the same under every version. A QUIC handshake is dial and TLS handshake in one: a server silent for `connectTimeout` is error kind `connect`, and from its first answer on, a handshake that fails or is unfinished after `tls.handshakeTimeout` is `tls`. A silent QUIC connection is pinged and closed under the rule of `healthCheck.pingTimeout` ([Health checking](09-traffic-management-and-resilience.md#health-checking-and-outlier-detection)). The Node sends no request in 0-RTT data, which could be replayed.

The body of a request goes to an HTTP/2 server in frames of at most 32 KiB (target), whatever longer ones the server takes. `net/http` reads a body into a buffer as long as the longest frame of the server, up to 512 KiB, and holds it until the body has ended ([source](https://github.com/golang/go/blob/go1.27.0/src/net/http/internal/http2/transport.go)). So the Node lowers what a server says of its frames, and a request holds the [32 KiB for each direction](03-data-plane.md#bounded-resources) that it has under the other versions.

A response comes about 256 KiB (target) ahead of the client that takes it, under every version ([Bounded resources](03-data-plane.md#bounded-resources)). About as much comes in one round trip, so one large response from an Upstream 50 ms away has 5 MB/s, from 10 ms away 25 MB/s and from 1 ms away 200 MB/s (hypothesis). Several at once do not share that bound: over HTTP/2 and HTTP/3 each response has its own, and over HTTP/1.1 its own connection.

Requests share HTTP/3 connections as they share HTTP/2 ones. quic-go's own `http3.Transport` keeps one connection per host and lets requests wait at its stream limit, so the Node pools the connections itself:

- A connection carries 100 requests at once, the least RFC 9114 section 6.1 asks servers to allow, until the server proves to allow fewer: a request that gets no stream within 5 ms (target) takes another connection, within `circuitBreaker.maxConnections`, and the number of streams the first one reached is the limit of the Endpoint's connections for a minute (target).
- A request the server never processed, because its connection closed before it got a stream or the server rejected it with `H3_REQUEST_REJECTED`, is sent on another connection, three times in all at most (target), and stays one attempt. Any other failure ends the attempt, for `retries` to judge.
- A response may end before the server took the whole request. A server that then neither takes nor refuses the rest for 1 s gets no further request on that connection (target).
- An attempt takes five 1xx responses at most, and a sixth fails it ([source](https://github.com/quic-go/quic-go/blob/v0.67.0/http3/client.go)).

### Streams and chunks

Chunked encoding, DATA frames and QUIC packets are never `onChunk` units.

Streams follow the [Data plane](03-data-plane.md#streaming) chunk rule: a subscribed stream reserves 32 KiB (target) of `maxBufferedBytes` before it commits, from the stream share or else from free general budget, and gets 503 `RZ-RT-004` where neither has room. Each chunk, one event or message, grows the reservation toward the Gateway's `limits.maxChunkBytes`, default 1 MiB (target); an unreservable chunk pauses reads on its sending side, bounded by the Route `timeout`, and only a chunk over the cap ends the stream (`RZ-RT-013`). Unsubscribed WebSocket and SSE streams copy through 32 KiB (target) buffers, uncapped; gRPC streams and GraphQL subscription operations always reserve, since the pass-through codec and the engine hold messages and events whole, and so does a [compressed WebSocket message](#messages-and-frames) while it is read. Services that stream larger messages raise the cap: grpc-go clients accept 4 MiB by default ([source](https://pkg.go.dev/google.golang.org/grpc#MaxCallRecvMsgSize)).

Each WebSocket session, streamed gRPC call, SSE response and GraphQL subscription operation holds one in-flight unit, for both directions, up to the Route `timeout`. Together they take at most `limits.maxLongLivedPercent` of the Node's units, default 50% (target), so they never starve ordinary requests; one past the share gets 503 `RZ-RT-005` before commit, or a GraphQL `error` on its session ([Bounded resources](03-data-plane.md#bounded-resources)). The default stream share holds about 4,000 subscribed streams per Node (hypothesis).

## gRPC

| Aspect | Design |
|---|---|
| Use cases | Service and mobile RPC; browsers through gRPC-Web or Connect; REST clients through transcoding |
| Kind mapping | `Route.spec.match.grpc.service`, optional `method`, or `path` and `methods` for transcoding; `Upstream.spec.protocol: grpc` (`http` for reverse transcoding); descriptors in `Upstream.spec.grpc.descriptors` |
| Policy applicability | Header-Phase types read metadata as headers, and so does a `transform.request` that needs no body; all other body-Phase types and `cache` only on unary calls ([Policies on calls](#policies-on-calls)); `cors` only for browser clients. On requests that become calls, every type as on HTTP ([HTTP/JSON transcoding](#httpjson-transcoding-and-reflection)) |
| Limits | The message of a unary call is a body, held to `limits.maxRequestBodyBytes` and `maxResponseBodyBytes`; each message of any other call, a native unary call without descriptors included, is a chunk, held to `limits.maxChunkBytes`. The Route `timeout` clamps the time a client gives its call. Native gRPC needs HTTP/2, or HTTP/1.1 for a call with one request message |

### Libraries and pass-through

`connectrpc.com/connect` writes the header section and the end of an answer in gRPC, gRPC-Web and Connect on `net/http` ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)), and each call opens one grpc-go client stream. grpc-go's `ServeHTTP` requires HTTP/2, so ingress avoids it ([source](https://github.com/grpc/grpc-go/blob/master/server.go)). The messages between the two are bytes, which the Node reads and writes itself, so that it knows of each what it takes in memory before it is there ([Memory of messages](#memory-of-messages)).

A connect-go handler would read and decompress the first message of a client before it runs ([source](https://github.com/connectrpc/connect-go/blob/v1.21.1/handler.go)). The Node reads it once `onRequestHeaders` is over, so `auth.*` decides on the header section alone, and a call it refuses costs no message.

gRPC-Web has a text form, `application/grpc-web-text`, which is base64 around the bytes of the binary form ([source](https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-WEB.md)). The JavaScript client of the gRPC project uses it by default, and streams replies in no other ([source](https://github.com/grpc/grpc-web)). connect-go does not know it, so the Node takes the base64 off what it reads and puts it around what goes out. An answer has the form that the client's `Accept` names, and that of the request when it names neither.

What the Node relies on in the two libraries was measured by the gRPC and GraphQL study (R-1), as the tests of `test/study/grpc` on connect-go v1.21.1 and grpc-go v1.86.0:

- All four stream types pass as bytes: gRPC over HTTP/2, with prior knowledge and over TLS, gRPC-Web and Connect over HTTP/2 and HTTP/1.1, and gRPC over HTTP/1.1 for unary and server-streaming calls, with payloads, text and binary metadata, response headers and trailers intact.
- A codec of bytes still has to marshal Protobuf messages: connect-go encodes the `google.rpc.Status` of `grpc-status-details-bin` with the handler's `proto` codec, and one of bytes alone turns every gRPC or gRPC-Web error carrying details into `INTERNAL`.
- The Upstream's status reaches every protocol with its code, message, details and trailers. A gRPC error that precedes every message goes out as headers followed by HTTP trailers, never as one HEADERS frame, so `grpc-status` is a trailer; a gRPC-Web error without response headers is trailers-only, `grpc-status` a header. Over HTTP/1.0, which has no trailers, the Node puts the status of gRPC there too.
- A client resetting its stream cancels the Upstream stream at once: grpc-go clients reset on cancellation, connect-go clients when they close the response. A client's half-close reaches the Upstream as the end of its messages.
- connect-go adds 0.3 MiB, stripped, to a `ruralzd` that already links grpc-go for OTLP export. On one AMD Ryzen 9 9950X3D under Docker, a 1 KiB unary call took 191 µs direct and 504 µs proxied, with 247 more allocations (hypothesis: the second loopback hop dominates).

### Method types, retries and balancing

A call is unary or a stream by its protocol, and by what the descriptors say of the method that its path names. Without descriptors the Node cannot tell unary from streaming methods:

| Call | Treated as | Retries | Repeated by default |
|---|---|---|---|
| Connect unary (`application/proto`, `application/json`, GET) | Unary | Replay rule ([System overview](01-system-overview.md#request-lifecycle)) | After a `connect` error. A GET, and a call whose method may run twice, also after a `reset` error and after `UNAVAILABLE` |
| Enveloped call to a method that the `grpc.descriptors` of every Upstream of the Route prove unary | Unary | Replay rule | After a `connect` error. A call whose method may run twice also after a `reset` error and after `UNAVAILABLE` |
| Other enveloped calls on HTTP/1.x | Half-duplex server stream: one request message, then responses; a second request message is an error | Before the request message is forwarded | After a `connect` error |
| Other enveloped calls on HTTP/2 or HTTP/3, including all without descriptors | Bidirectional stream: `onChunk` per message; no body that a Policy could read, and no `cache` | Before the first request message is forwarded | After a `connect` error |

Over HTTP/1.x a request ends before its response begins, so every enveloped call there is half-duplex, native gRPC over HTTP/1.1 included; connect-go clients refuse a bidirectional stream over HTTP/1.1 before sending. A unary or half-duplex call without a message, or with a second one, gets `UNIMPLEMENTED`, as gRPC has it for a server whose method takes one ([source](https://github.com/grpc/grpc/blob/master/doc/statuscodes.md)). Native gRPC over HTTP/1.0 or HTTP/3 gets the same status.

The Node reads a call before it picks one of the Route's Upstreams, so the descriptors of all of them count. They describe a method when each set declares it, and prove it unary, a stream of requests with one reply, or free of side effects only when each says so. Messages have the types of the first Upstream in the list, and an `Any` those of every set. A Connect GET is served for a method that is marked `NO_SIDE_EFFECTS`, and gets `UNIMPLEMENTED` for any other. The [mirrors](09-traffic-management-and-resilience.md#mirroring) of a Route get its unary calls and none of its streams.

Active health checks of a `grpc` Upstream call `grpc.health.v1` for the service that `healthCheck.active.service` names ([Health checking](09-traffic-management-and-resilience.md#health-checking-and-outlier-detection)).

A unary message is a gate reserved from `maxBufferedBytes`: over `maxRequestBodyBytes` it gets 413 (`RESOURCE_EXHAUSTED`), and unreservable 503 `RZ-RT-004` (`UNAVAILABLE`), before commit.

JSON-codec calls to a `grpc` Upstream need descriptors, else `UNIMPLEMENTED`. Half-close and cancellation propagate; balancing picks an Endpoint per call. grpc-go reports a message-less Upstream error as a status, not frames, and the Node presents it to `retryOn` as `response.headers["grpc-status"]`, so `retryOn` can test `response != null && "grpc-status" in response.headers && response.headers["grpc-status"] == "14"`. To such an expression every call but a Connect GET is a POST.

**Calls that may run twice.** The `idempotency_level` of a method says whether its server may get a call twice: `NO_SIDE_EFFECTS` or `IDEMPOTENT`, in the descriptors of the Upstream to which the call goes, whatever those of the Route's other Upstreams say. By default the Node repeats such a unary call after what it repeats a GET after ([Retries](09-traffic-management-and-resilience.md#retries)). With `retries.hedgeDelay`, one that is slow goes to a second Endpoint too ([Hedging](09-traffic-management-and-resilience.md#hedging)).

An attempt lasts until its call has ended, so the first call that ends well is the one that the client gets. Response headers end no attempt, but once those of the first one have come, its server works on the call and no hedge goes out any more.

### The leg to a grpc Upstream

An attempt is one HTTP/2 stream that grpc-go opens on a connection of the Node's own. The [Upstream layer](03-data-plane.md#upstream-layer) dials, balances, retries and checks health as for an `http` Upstream, so whatever grpc-go would decide of that is off: each of its client connections gets one open connection, and never another.

- Calls share a connection up to the stream limit that its server states, and another one opens when none has a place left, within `circuitBreaker.maxConnections`. A connection without calls closes after 90 s.
- A server that takes a connection and speaks no HTTP/2 on it, or does not say so within `connectTimeout`, is error kind `connect`, since nothing of the call reached it. Over TLS a server that does not agree on `h2` by ALPN is `tls`.
- A call that its server took no notice of, because the connection was closing or the server refused the stream, goes to another connection, three times in all at most (target), and stays one attempt.
- A unary call that ends with `OK` and without a message, or with two, is a protocol error, kind `reset`.

Only the end of a unary call tells how it went, so an attempt has the whole of its time for it, and says so as `grpc-timeout`. The client of a stream sends when it likes. The bounds up to the response headers, `retries.perTryTimeout`, the Upstream `timeout` and `healthCheck.stallTimeout`, therefore stand still from the open stream until the Upstream has something to answer, and start anew then. That is the first message, or the last one for a method that the descriptors prove to take a stream and give one reply. The Route `timeout` runs all the time, and a stream has it as its `grpc-timeout`. When it ends such a wait, the client gets `RZ-UP-003`, and neither the breaker nor passive ejection counts the leg.

An Upstream that ends a call before its first message has answered it. The response has the HTTP status of its gRPC status, by the [table of both](#transcoded-responses-and-statuses), for `retryOn`, `failureWhen`, passive ejection, metrics and Policies alike, so by default `UNAVAILABLE` and `DEADLINE_EXCEEDED` count as failures. A stream whose response headers came is a 200, whatever status ends it; the access record and the spans have that one ([Span model](10-observability.md#span-model)).

Where a stream ends before its Upstream has ended the call, the Node resets that, and a server may drop what it has not read by then ([source](https://github.com/grpc/grpc-go/blob/v1.86.0/internal/transport/transport.go)). So an Upstream has a goodbye where a Policy ends the stream [behind a message of the client](#policies-on-calls):

- The message goes out with the end of the client's messages. The Upstream has 5 s (target) from then on to read both and to end the call by itself, as a GraphQL service has for [its goodbye](#end-of-an-operation), and gets the reset after that. What it still sends is thrown away.
- The client does not wait for it: its answer and the records of the request say how the stream ended at once. Only a message that has no room in the window of the stream holds the answer up, until it has or the 5 s are over.
- Until the goodbye is over the call keeps its place on the connection and among the [in-flight attempts](09-traffic-management-and-resilience.md#circuit-breakers), and the request its [in-flight unit](03-data-plane.md#bounded-resources) and a pin of its snapshot. The end of the [grace period](03-data-plane.md#why-no-in-flight-request-is-dropped) and the Drain deadline leave no time for a goodbye and reset the call.

A reply over `limits.maxResponseBodyBytes` is 502 `RZ-UP-010`, and a message of a stream over `limits.maxChunkBytes` ends it with `RZ-RT-013`; the client gets `RESOURCE_EXHAUSTED` for both. A message has to have its [memory](#memory-of-messages) before the Upstream sends all of it.

Policies of the Upstream see an attempt as a request: a POST on `/<service>/<method>` with the metadata as header fields. `auth.upstream-sigv4` signs what goes out: the metadata in the form that a call gives it, the content type of gRPC, and as the body the message behind the five bytes that gRPC puts before one.

### Metadata and status

Header fields are the metadata of a call, in both directions. These are not, since HTTP or one of the three protocols reads them for itself: `Host`, `User-Agent`, `TE`, `Expect`, `Accept-Encoding`, `Content-Type`, `Content-Length`, `Content-Encoding`, the hop-by-hop and framing fields, `grpc-timeout`, `grpc-encoding`, `grpc-accept-encoding`, `grpc-message-type`, the fields of the status, `x-grpc-web`, `x-user-agent` and all that begin with `connect-`. The user agent an Upstream sees is that of grpc-go.

gRPC lets metadata hold less than HTTP lets a field ([source](https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md)). A name with other characters than letters, digits, `-`, `_` and `.`, a value outside printable ASCII and one of a `-bin` name that is no base64 are left out, and the call goes on. The base64 of a `-bin` value may be padded or not, with several values behind commas; the Node writes one value per field, without padding.

Response headers of the Upstream are the header section that response Policies read and change. Its trailing metadata reaches the client behind the messages, in the form of the client's protocol, and no Policy sees it. An Upstream that ends a call without a message sends all of its metadata in one block. Policies find that in the header section, and the client gets it as trailing metadata, with what a Policy added ahead of it as response headers. A gRPC client has no trailing metadata, so request trailers are dropped.

A call that fails before its first message has its status in the header section too, as the fields `grpc-status`, `grpc-message` and `grpc-status-details-bin`. What the response Policies leave there is what the client gets: a `grpc-status` other than 0 ends the call with that status, whoever wrote it, and without one an HTTP status outside 2xx ends it with the gRPC status of the [table below](#status-mapping).

### Compression

A client compresses its messages with gzip or not at all. Any other coding gets `UNIMPLEMENTED`, with gzip named in the field that says what a server takes. Limits count what a message decompresses to.

An answer is compressed for a client that compresses its own messages or says that it takes gzip, but only from 1 KiB on (target), since a smaller message takes one packet either way (hypothesis). An answer to a Connect GET says `Vary: Accept-Encoding`.

The compression of a client ends at the Node. A message goes to the Upstream uncompressed, and the call offers the Upstream gzip, and nothing else, for its own messages. A message in another coding is a protocol error.

### Memory of messages

What a call holds of its messages is reserved from `limits.maxBufferedBytes` before it is there, for a unary call as for any body that is held whole ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)), and for a stream from the stream share ([Streams and chunks](#streams-and-chunks)):

| Of a message | What it takes |
|---|---|
| Of the client | Its bytes, as they arrive. A compressed one counts for what it decompresses to, as it does, and takes 48 KiB more for that from its first byte to its last (target) |
| Of the Upstream, on its way in | Its bytes, in pieces of 16 KiB (target). 64 KiB of a stream may arrive before the Node asks for them (target), and the Upstream gets leave to send the rest of a longer message once there is room for the whole |
| Of the Upstream, as the call goes on with it | The copy that the Policies and the client get, for which the pieces go back as they are read. A compressed message is decompressed into it, with 48 KiB more meanwhile (target) |
| [JSON form](#json-form-of-messages), or message made of a JSON text | The text as it grows, and both arrays while a longer one takes the place of another; the lists and tables that the conversion holds beside it |
| In the coding of its reader | The compressed text |

A unary call without room gets 503 `RZ-RT-004` (`UNAVAILABLE`). In a stream the side that sends waits for room, within the Route `timeout`: the client is not read, and the rest of a message of the Upstream stays with it.

Not reserved are, for each call, the 64 KiB of the Upstream that come unasked and as much of messages that grpc-go copied and did not send yet (target). The compressors, of about 0.75 MiB each (hypothesis), are not reserved either: there are as many as the Node has processors, and a message waits for one.

### Policies on calls

Which Phases run is in [Filter Chain applicability per protocol](#filter-chain-applicability-per-protocol). In the body Phases of a unary call, Policies, Plugins and CEL know a message in one form, its [JSON form](#json-form-of-messages), whatever the client speaks. Only the Policies of an `http` Upstream work on the messages of its API ([Reverse transcoding](#reverse-transcoding)):

| Of a unary call | What a Policy finds, or what becomes of its answer |
|---|---|
| Request message | The JSON form, `{}` for a message without fields. It is made of the message, which for a JSON client is made of its text first, so a Policy never reads that text itself |
| `Content-Type` | `application/json` where the Route reads the message: on the request from `onRequestBody` on, on the response in the Phases that have its body. The records of the request have the client's own |
| A message that the Policy changes | Becomes a message again at once ([JSON calls and edited messages](#json-calls-and-edited-messages)) |
| Reply | The JSON form as well. A call that failed has no message, and a Policy cannot give it one |
| The Policy's own answer, 2xx | Its body is the JSON form of the reply, and no body a message without fields. A body that is no reply of the method is a Policy that cannot decide, 503 `RZ-RT-011` |
| The Policy's own answer, any other status | The gRPC status of the table below, or the `grpc-status` that the Policy sets. The client gets no body |

The JSON form is made when something first reads it, with [memory](#memory-of-messages) of its own beside the message. A Route on which nothing reads messages thus forwards those of a Protobuf client unread. On one where something does, a message that is none of its method, or has no JSON form, gets `INVALID_ARGUMENT` with `RZ-RT-029`, and a call to a method that the descriptors do not declare `UNIMPLEMENTED`, whatever its type.

A stream has no body, so in `onRequestBody` it runs only a `transform.request` that needs none, before the Node reads the first message of the client. On every call such a Policy sets and removes metadata as header fields and may set the path, which names the method that the Upstream gets. The Node goes on treating the call as one to the method that its client named. No Upstream gets the query string of a call, so what a Policy sets there is only for the CEL fields that run after it.

A Policy on `onChunk` gets each message of a stream as Protobuf bytes, for a JSON client too. The messages of both directions pass the Policies one at a time, those of the client only while an attempt waits for them, so none passes twice when the first attempt fails. A Policy that ends the stream behind a message of the client lets the Upstream have that message and the end of the client's messages, for which it has a [goodbye](#the-leg-to-a-grpc-upstream). The client gets `OK`, or the code that the Policy gives.

The `cache` Policy serves and stores the calls that come as a Connect GET, since any other is a POST ([Response caching](09-traffic-management-and-resilience.md#response-caching)). The codec, the compression and the message stand in the URI, so each has an entry of its own. An entry holds the reply as a message and no trailing metadata.

### Status mapping

Each call ends with a gRPC status, encoded for its protocol by connect-go. An outcome of the Node or of a Policy has the message `<RZ code>: <title>`, with the detail of the [problem document](03-data-plane.md#error-response-format) behind it, and this status:

| Ruralz outcome | HTTP status | gRPC status |
|---|---|---|
| Authentication failed or undecided | 401 | `UNAUTHENTICATED` |
| Authorization denied or undecided, or Consumer quota missing | 403 | `PERMISSION_DENIED` |
| Rate Limit or Quota exceeded; message over a limit | 429; 413 | `RESOURCE_EXHAUSTED` |
| Closed non-security `failureMode`, Node overload, open breaker, full bulkhead, no Endpoint | 503 | `UNAVAILABLE` (14) |
| Other Upstream leg failure or retries exhausted | 502 | `UNAVAILABLE` |
| Deadline expired | 504 | `DEADLINE_EXCEEDED` |
| No matching Route or procedure (`RZ-RT-001`), or a call that none can take: in another codec than Protobuf and JSON, in another compression than gzip, or without exactly one message where the method takes one | 404; a Connect call 501, connect-go's mapping | `UNIMPLEMENTED` |
| A call that breaks its protocol (`RZ-RT-017`): framing, a timeout or a version that cannot be read, data that is no gzip or no base64, a Connect GET without a message | 400 | `INVALID_ARGUMENT` |
| Transcoded request whose path, query or body does not fit the method's request message, a message that no HTTP rule of its method carries, or a message of a call that does not fit its method (`RZ-RT-029`); text of a JSON call that is no strict JSON (`RZ-RT-028`) | 400 | `INVALID_ARGUMENT` |
| A fault of the Node (`RZ-RT-025`) | 500 | `INTERNAL` |

The HTTP status is the one that Policies and metrics see. Of the clients only that of a Connect unary call gets one, by the table of its protocol ([source](https://connectrpc.com/docs/protocol/#error-codes)); every other answer to a call is a 200 that carries the status in its own way.

An Upstream's own non-OK `grpc-status` passes through with its message and details; `RZ-UP` codes mark only leg failures (pack 8.6).

What the Node refuses about a call by itself, such as its codec, waits until `onRequestHeaders` is over, so a client that `auth.*` refuses learns nothing about a method.

A request that no Route takes, or that is refused before the match, is answered as a call when its header section leaves no doubt that it is one: `application/grpc`, `application/grpc-web`, `application/grpc-web-text`, `application/connect+<codec>` or `application/proto` as its `Content-Type`, JSON with `Connect-Protocol-Version`, or a GET with `connect=v1`. On a Route with HTTP criteria every request gets problem documents. On a `match.grpc` Route a JSON POST is a Connect call as well, and a request that is no call gets 404 `RZ-RT-001`, except for the preflight of a browser, which the `cors` Policy answers.

### HTTP/JSON transcoding and reflection

A Route matching HTTP criteria to a `grpc` Upstream transcodes unary calls: `google.api.http` annotations name the method, path parameters, query and JSON body build the request, and the reply becomes JSON. A `match.grpc` Route to an `http` Upstream applies them the other way ([Reverse transcoding](#reverse-transcoding)). The mapping is that of the comment in `google/api/http.proto` ([source](https://github.com/googleapis/googleapis/blob/master/google/api/http.proto)), and the JSON of a message is ProtoJSON ([source](https://protobuf.dev/programming-guides/json/)). Both leave cases open on which implementations differ, and the parts below say what a Node does in each. For its clients such a Route is a REST Route, so the exports of a Bundle describe it ([Exports of gRPC methods](../reference/01-cli-and-api-surface.md#exports-of-grpc-methods)), and a tool of an `ai.mcp` Policy may name it, so that a model calls a gRPC method ([MCP Server](06-ai-llm-gateway.md#mcp-server)).

`examples/transcoding-bundle/cart.yaml`, a Route for REST clients to a service that speaks gRPC:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: cart-rest
spec:
  match:
    hosts: ["api.shop.example"]
    path: {template: "/v1/carts/{cartId}"}
    methods: [GET]
  upstreams:
    - name: cart          # protocol grpc; its descriptors carry the google.api.http annotations
  timeout: 2s
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: cart
spec:
  protocol: grpc
  endpoints:
    - address: "cart.shop.svc:9000"
  tls:
    sni: cart.shop.svc
    caCertificate: {secretRef: {provider: file, name: /etc/ruralz/ca/ca.crt}}
  grpc:
    descriptors:
      file: protos/cart.binpb   # FileDescriptorSet carrying the google.api.http annotations
      digest: "sha256:e41febccc08cac6a976dee2d092b67e82e4498dd9d208d6ea4c981cc0b08a39d"
  timeout: 2s
```

`Upstream.spec.grpc.descriptors` holds exactly one of `file`, a Bundle-relative FileDescriptorSet with its `digest`, or `image`, an OCI reference with a required `@sha256:` digest ([Content pinned by digest](02-configuration-model.md#content-pinned-by-digest)). The pin sits in the resource, so the Revision digest covers the set, and content that does not hash to it is RZ-CFG-027. `grpc` Upstreams take it, and `http` Upstreams for reverse transcoding. Without usable descriptors validation refuses a transcoding Route with RZ-CFG-061, and a JSON-codec call on a `match.grpc` Route still gets `UNIMPLEMENTED` at runtime.

The transcoder takes the request as its request Phases leave it, just before `onRoute`. So the Policies of the Gateway and the Route work on the client's HTTP messages, and those of the Upstream on the messages of the call, in their [JSON form](#json-form-of-messages). Where a `transform.request` rewrites the path, the HTTP rules read the path it wrote, the one an `http` Upstream would get. To its client such a Route is one of an HTTP API, and only its legs are calls:

| On a Route that transcodes requests | Rule |
|---|---|
| Request body | Held whole, since the message needs all of it. One over `limits.maxRequestBodyBytes` is refused before `onRequestBody`, whether or not a Policy reads bodies |
| Header fields | The metadata of the call, by the rules of [Metadata and status](#metadata-and-status), as `onRoute` leaves them |
| Policies of the Gateway and the Route | Every type works as on a Route to an `http` Upstream: `cors` answers the preflight, `cache` stores the HTTP response, and the body Policies read and write the client's JSON |
| `retryOn`, `failureWhen` and passive ejection | `request` is that of the client; `response.status` is the HTTP status of the gRPC status. By default a request is repeated by its HTTP method or by the `idempotency_level` of the called method, whichever says that it may run twice: a GET always, a POST if the method has such a level ([Retries](09-traffic-management-and-resilience.md#retries)) |
| [Hedging](09-traffic-management-and-resilience.md#hedging) | By the `idempotency_level` of the called method and not by the HTTP method, so a GET that calls a method without one is never hedged |
| `mirrors` | Each gets the call that the first attempt sends ([Mirroring](09-traffic-management-and-resilience.md#mirroring)) |
| Metrics, access record and spans | The HTTP version of the client and the HTTP status of the response; the spans of the attempts are those of calls ([Span model](10-observability.md#span-model)) |

Every Upstream of a Route that transcodes pins descriptors. A Node reads a request before it picks one of the Upstreams, so the rules and the types of the first one in the list say what a request means, for the methods that the sets of all of them declare unary. A call becomes a request once the Upstream is picked, and by the rules of that one.

Server reflection is an ordinary `match.grpc` Route for `grpc.reflection.v1.ServerReflection` to one Upstream, which answers for its own services; the Node synthesizes no view from `grpc.descriptors`.

*Figure 1: gRPC-JSON transcoding through Ruralz Gateway for the `cart-rest` Route.*

```mermaid
sequenceDiagram
    autonumber
    participant C as REST client
    participant GW as Ruralz Gateway
    participant FC as Filter Chain
    participant TC as Transcoder
    participant UP as cart Upstream, protocol grpc
    Note over C,UP: annotations from the descriptors in the cart Upstream's grpc.descriptors
    C->>GW: GET /v1/carts/42 over HTTP/1.1, HTTP/2 or HTTP/3
    GW->>GW: header match fixes Route cart-rest
    GW->>FC: onRequestHeaders, auth and ratelimit
    GW->>TC: find the method by its google.api.http annotation
    TC->>TC: path parameters, query and JSON body to a protobuf request
    GW->>FC: onRoute and onUpstreamRequest
    GW->>UP: HTTP/2 POST /shop.cart.v1.CartService/GetCart with grpc-timeout
    UP-->>GW: headers, one message, trailers with grpc-status
    GW->>FC: onUpstreamResponseHeaders
    alt grpc-status is OK
        GW->>TC: protobuf reply to JSON
        GW->>FC: onResponse
        GW-->>C: 200 application/json
    else error status
        GW->>FC: onResponse
        GW-->>C: HTTP status mapped from grpc-status, Upstream message and details passed through
    end
    GW->>FC: onLog, read-only
```

#### Descriptor sets

A set holds its `.proto` files together with every file they import, which is what `protoc` writes with `--include_imports` and `--descriptor_set_out` ([source](https://protobuf.dev/programming-guides/techniques/#self-description)) and `buf build` with `--as-file-descriptor-set` ([source](https://buf.build/docs/reference/cli/buf/build/)). Files of proto2, proto3 and the editions 2023 and 2024 are read, their groups, required fields and extensions included.

Only a digest vouches for the bytes, so every binary reads a set with one reader that never panics and that counts each part before it builds it:

| Part of a set | At most |
|---|---|
| Bytes | 64 MiB (target) |
| Files, and the imports of all files | 16,384 and 262,144 (target) |
| Message types, the entries of maps included | 65,536 (target) |
| Fields, oneofs and extensions together | 262,144 (target) |
| Enums and enum values together | 262,144 (target) |
| Services and methods together | 16,384 (target) |
| HTTP rules, `additional_bindings` included | 65,536 (target) |
| Path segments and field names in the paths of all HTTP rules | 262,144 (target) |
| Message types declared inside one another | 32 levels (target) |
| A full name, and a path template | 1,024 bytes each (target) |
| Memory to read it | 256 MiB, and for a small set 1 MiB and 64 bytes for each of its own (target) |

A set that cannot be read is RZ-CFG-061 at the field that pins it, in one sentence that names the file, the type or the method at fault:

- It is no binary FileDescriptorSet, holds no file, breaks off, or is over a limit.
- It lacks a file that another one imports, or its files import each other in a circle.
- It declares a file or a name twice, or two fields of one message with one number or with JSON names that no reader could tell apart.
- It names a type that it does not declare, or breaks another rule of protobuf on which the wire format or the JSON form depends, such as an extension outside the ranges of its message.
- It holds a MessageSet, which has no JSON form, or a type such as `google.protobuf.Timestamp` with other fields than its own.

Comments, reserved names and numbers, default values and the options that no part below names are not read, so a set that breaks a rule about one of them is taken.

One read set serves every Upstream and Route that pins its digest, and says how much memory it holds. On one AMD Ryzen 9 9950X3D the hostile sets of 64 MiB took at most 0.22 s to read and 152 MiB beside their own bytes, and a set near most limits at once, with 61,440 message types, 245,760 fields and 61,440 rules, took 86 ms and holds 73 MiB (hypothesis).

#### HTTP rules

A method has the rule of its annotation and one more for each entry of its `additional_bindings`; one without an annotation has no HTTP form. A path template matches the normalized path of the [Router](03-data-plane.md#router), so a request never reaches the method of a path that the Router tells apart from its own:

| In a template | Matches |
|---|---|
| A literal | One segment that is the same, byte for byte, once both are normalized |
| `*` | One segment that is not empty |
| `**`, only at the end | Every segment that is left, none and empty ones included |
| `{field=<segments>}`, and `{field}` for `{field=*}` | What its segments match, which becomes the value of the field |
| `:verb` at the end | The text behind the last `:` of the path's last segment; a `:` before it is part of the literal |
| `/` alone, which the grammar lacks | The root path |

A trailing slash makes an empty last segment, which only `**` matches. The value of a variable has its percent escapes decoded, but for `%2F` in one that can match several segments: there it stays escaped, apart from the slashes between the segments.

Where several templates match a path, the first segment from the left in which they differ decides: a literal goes before `*`, and `*` before `**`. A template that has the path's verb goes before all that have none, and one that ends before one that goes on with `**`. On one template a rule for the request's HTTP method goes before one of the kind `*`, and a template with neither gives way to the next. The rules of a Route form one tree, so finding one takes a time that grows with the path and not with their number: 87 to 126 ns among 65,000 rules on one AMD Ryzen 9 9950X3D (hypothesis). The rules of a set are compiled once for all its Routes, each into at most 1 KiB and 160 bytes for every segment and field name of its path (target).

A HEAD takes a rule of its own kind, else that for GET, else one of the kind `*`, and its response has the header section of the reply, `Content-Length` included. Every other HTTP method takes a rule of its own kind or one of the kind `*`, and OPTIONS is no exception: a preflight that no `cors` Policy answers is a request like any other.

For a Route that transcodes, every rule of the set has to hold, whichever methods the Route reaches. These are RZ-CFG-061, in one sentence that names the method:

| Annotation | Reason |
|---|---|
| A rule without a pattern; a `custom` kind that is empty, no HTTP method or `CONNECT`; `additional_bindings` inside `additional_bindings` | No request could follow it, or the specification rules it out |
| A template outside the grammar: a wildcard or a variable that is part of a segment, a variable inside a variable, anything but a verb behind `**`, an empty segment or a dot segment, a character that no path holds | It matches no path, or not the one it seems to |
| A path variable on a field that does not exist, is a list, a map or a message, or lies behind more than 64 messages or a message type that its path has entered before | The specification maps single values, of the fields that the request message expands to |
| Two path variables on one field, or on two fields of one oneof | One of the values would be lost |
| `body` on GET, DELETE, HEAD or TRACE | Rules for the first two never have one ([source](https://google.aip.dev/127)), and the content of the others means nothing in HTTP ([source](https://www.rfc-editor.org/rfc/rfc9110.html#name-head)) |
| A `body` that is no field of the request message itself, that the path binds too, or that shares a oneof with a field of the path | As for two variables |
| A path variable inside a body that is a `google.api.HttpBody` | The body is such a message as a whole |
| A `response_body` that is no field of the response message | No reply has it |

Two rules that match the same paths with the same HTTP method, both within reach of one Route, are RZ-CFG-061 too, and the error names both. So are templates that overlap so much that one path would stand at more than 32 places of the tree (target).

#### Transcoded requests

The path is read first, then the query, then the body, and the first thing that does not fit ends the request with 400 `RZ-RT-029`. The error names the field, or the number of the parameter, and never a value or a name of the client.

| Part of the request | Rule |
|---|---|
| Name of a parameter | The names of fields with points between them, each by its JSON name or its name in the `.proto` file; one that the message does not have is refused |
| Text of the query | `+` is a space, percent escapes are decoded, only `&` separates parameters, and empty parts are skipped |
| Value of a parameter or a path variable | The text that a JSON string has for the field: a number in the range of its type, an enum value by name or number, `true` or `false`, bytes in either base64 alphabet with or without padding |
| A list in the query | One parameter for each element, in order |
| A message in the query | One parameter for each of its fields. A `Timestamp`, a `Duration`, a `FieldMask` or a wrapper is one value as well, in its JSON form, such as `mask=name,address.city` |
| A map, a list of messages, a `Struct` or a `ListValue` in the query | Refused, since no parameter names a part of one |
| A rule with `body: "*"` | Every field that the path does not bind is in the body, and every parameter is refused |
| A rule with a field as `body` | The body is the value of the field, and no parameter sets it |
| A rule without `body` | The request has no body, or the empty object `{}` |
| No body where the rule has one | The fields of the body stay unset |
| A field that is set twice | Refused: by two parameters unless it is a list, by two parts of the request, under both of its names, and as two fields of one oneof. Only a field of the path may come again in the body, with the same value |
| A required field that is not set | Refused, but for one of the message in an `Any`, which its receiver checks |
| `Content-Type` of a body | One JSON media type, as for [every body](03-data-plane.md#transform-policies) that the Node reads as JSON |
| A body that is a `google.api.HttpBody` | Its bytes as they are; at most one `Content-Type` field line gives the `content_type` |
| A body in a content coding | Refused, since nothing decodes it and a message has no field for the coding |
| A body that is not strict JSON or is JSON in a content coding, or whose `Content-Type` names JSON and is not one media type | 400 `RZ-RT-028` |
| A message over `limits.maxRequestBodyBytes` | 413 `RZ-RT-003` |

#### JSON form of messages

Transcoding, JSON calls, CEL and body Policies share one form:

| Of a message | Written | Read |
|---|---|---|
| Names | JSON names, in the order in which the message holds its fields | JSON names and those of the `.proto` file |
| A field without presence | Left out when it has its default value, so CEL asks for it with `has()` | Unset when it is missing or null |
| A field with presence | Whenever it is set, its default value included | Unset when it is missing or null, but for a type that null is a value of: `google.protobuf.Value` and `NullValue` |
| Enum values | By name; a number that the enum does not declare as a number | By name or number |
| 64-bit integers | As strings | As strings or numbers, exact beyond 2^53; `1.0` and `1e3` are integers |
| `float` and `double` | The shortest number that reads back; `"NaN"`, `"Infinity"` and `"-Infinity"` | The same, and numbers as strings, within the range of the type |
| Bytes | Standard base64 with padding | Either alphabet, with or without padding |
| `google.protobuf.Any` | `@type` beside the fields of its message, or beside `value` for a type with a form of its own. `value` is the base64 text of the bytes when the set does not declare the type | The same |
| A field that the type does not declare | Left out ([JSON calls and edited messages](#json-calls-and-edited-messages)) | Refused in a request, left out of the response of an `http` Upstream |

A member that occurs twice, by one of its names or by both, is refused, and so is a null in a list or a map whose type has no such value. These messages have no JSON form: one with a `Timestamp` outside the years 1 to 9999, with a `Duration` or a `FieldMask` that ProtoJSON cannot write, with a `google.protobuf.Value` that has no value, with a string that is no UTF-8, or with more than 64 levels of objects and lists, those in an `Any` included.

A conversion keeps no second copy of a message or a text, so its time and memory grow with its input and its result: at most 64 bytes for each byte of both, over 16 KiB and a table of the fields of its largest type (target), and twice as much for an edited message. What it writes is counted as it is written, with what the conversion holds beside it past 64 KiB (target). A message that grows as JSON, and a text that grows as a message, therefore end at the limit and not behind it. The [memory](#memory-of-messages) for all of it is reserved piece by piece ahead of the work. A conversion for which the Node has no room ends there with `RZ-RT-004`, and one in a stream waits for the room and begins anew.

#### Transcoded responses and statuses

A reply is a 200 with its message as `application/json`, or with the field of it that `response_body` names. A `google.api.HttpBody` in the place of either is the content of the response as it is, under its `content_type`, or under `application/octet-stream` when it has bytes and names none, so that no client guesses. A reply that is no message of the method, or that has no JSON form, is 502 `RZ-UP-004`, and one whose response passes `limits.maxResponseBodyBytes` 502 `RZ-UP-010`.

The metadata that the Upstream sends ahead of its reply is the header section of the response, and what it sends behind the reply is the trailer section, for a call that fails as well. HTTP/1.1 frames a response with trailer fields as chunks, and an HTTP/1.0 client gets none of them. The fields that are [no metadata](#metadata-and-status) stay out of both, since the content is another one.

A call that fails at the Upstream has the HTTP status of its gRPC status, by the mapping of `google/rpc/code.proto` ([source](https://github.com/googleapis/googleapis/blob/master/google/rpc/code.proto)), and its `google.rpc.Status` in JSON as the body. A detail whose type neither the set nor `google.rpc` declares, or that is no message of its type, has its bytes as base64 text. A body that would pass the limit loses the details, and then the message. What the Node itself refuses stays a problem document.

```json
{"code": 5, "message": "no such cart", "details": [{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "GONE"}]}
```

| gRPC status | HTTP status it becomes | HTTP statuses that become it ([Reverse transcoding](#reverse-transcoding)) |
|---|---|---|
| `OK` | 200 | 200 to 299 |
| `CANCELLED` | 499 | 499 |
| `UNKNOWN` | 500 | Every status that this table does not name |
| `INVALID_ARGUMENT` | 400 | 400, 422 |
| `DEADLINE_EXCEEDED` | 504 | 408, 504 |
| `NOT_FOUND` | 404 | 404 |
| `ALREADY_EXISTS` | 409 | None |
| `PERMISSION_DENIED` | 403 | 403 |
| `RESOURCE_EXHAUSTED` | 429 | 413, 429 |
| `FAILED_PRECONDITION` | 400 | 412 |
| `ABORTED` | 409 | 409 |
| `OUT_OF_RANGE` | 400 | 416 |
| `UNIMPLEMENTED` | 501 | 501 |
| `INTERNAL` | 500 | 500 |
| `UNAVAILABLE` | 503 | 502, 503 |
| `DATA_LOSS` | 500 | None |
| `UNAUTHENTICATED` | 401 | 401 |

#### Reverse transcoding

A unary call on a `match.grpc` Route to an `http` Upstream becomes the request of one of the rules of its method: the first one, that of the annotation before its `additional_bindings`, whose path holds the values of its fields and whose query holds every field that neither the path nor the body has.

`examples/transcoding-bundle/inventory.yaml`, a Route for gRPC clients to a REST API:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: inventory-grpc
spec:
  match:
    hosts: ["api.shop.example"]
    grpc: {service: shop.inventory.v1.InventoryService}
  upstreams:
    - name: inventory     # protocol http; its descriptors say which request a call becomes
  timeout: 2s
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: inventory
spec:
  protocol: http
  endpoints:
    - address: "inventory.shop.svc:8080"
  grpc:
    descriptors:
      file: protos/inventory.binpb
      digest: "sha256:f691b86133151b8cb27b5cd8de3f7566fd06ab020a35f526bd9271c1ac1d4887"
  timeout: 2s
```

To its client such a Route is one of calls, in all three protocols and both codecs, and only its legs are requests of the API:

| On a Route that transcodes calls | Rule |
|---|---|
| Method | A unary one with a rule that names a whole path. Any other gets `UNIMPLEMENTED` with `RZ-RT-001`: once `onRequestHeaders` is over when it streams or is not in the descriptors, and just before `onRoute` when it has no such rule, since a `transform.request` that writes the path names another method |
| Policies of the Gateway and the Route | They work on the call, as [Policies on calls](#policies-on-calls) says |
| Policies of the Upstream | They work on the messages of the API: the request that the call became, and the response with the events of one that streams. A 2xx that such a Policy answers itself is read as the response of the API, and any other status ends the call by the table above, or with the `grpc-status` that the Policy sets |
| `retryOn`, `failureWhen` and passive ejection | `response` is that of the API with its own status, and `request` that of the client. By default a call is repeated by the `idempotency_level` of the method that the client calls, whatever HTTP method its rule has, and a Connect GET as any GET ([Retries](09-traffic-management-and-resilience.md#retries)) |
| [Hedging](09-traffic-management-and-resilience.md#hedging) | By the `idempotency_level` of the method that the client calls, whatever HTTP method its rule has |
| `mirrors` | Each gets the request that the first attempt sends, whatever descriptors its Upstream has ([Mirroring](09-traffic-management-and-resilience.md#mirroring)) |
| Metrics, access record and spans | Those of a call; the spans of the attempts are those of HTTP requests ([Span model](10-observability.md#span-model)) |

| Part of the request | Rule |
|---|---|
| HTTP method | That of the rule, and POST for the kind `*`, since POST promises nothing about the call |
| Path | The value of a variable is escaped, but for the slashes between the segments that it may have. It needs the segments that its template asks for, and a field with presence has to be set |
| Query | JSON names with points between them, one parameter for each element of a list, bytes in the URL alphabet of base64 |
| What no query carries | A map, a list of messages and a message without a field that is set |
| Body | `application/json`, or the bytes of a `google.api.HttpBody` under its own type |
| Header fields | The metadata of the call and the `User-Agent` of its client; `Accept: application/json`, or none for a reply that is a `google.api.HttpBody`; `Accept-Encoding: identity`, and nothing of `accept-charset`, `range`, `if-range` and `a-im` in the metadata, since the Node [reads the response](02-configuration-model.md#body-buffering-and-limits) |
| Size | At most 8 KiB of path and 64 KiB of query (target); `limits.maxRequestBodyBytes` for the whole request |

A rule with a wildcard outside a variable names no path to send to and is passed over. Of the others the first 256 are looked at, and the first 8 of these whose paths fit are tried (target). A message that no rule carries ends the call with `INVALID_ARGUMENT` and `RZ-RT-029`. Fields that the descriptors do not declare have no name in a request and are left out.

A response of the class 2xx is the reply. Its body is strict JSON under one JSON `Content-Type`, read as the message or as the field that `response_body` names. Members and enum values that the descriptors do not declare are left out, since an API may gain some before the set does. An empty body is a message without fields, and a `google.api.HttpBody` takes any content. A body that does not fit, or that is in a content coding all the same, is `RZ-UP-004`, and a message over `limits.maxResponseBodyBytes` `RZ-UP-010`. The header fields of every response are the metadata ahead of the reply, and its trailer fields the metadata behind it.

Every other response ends the call with the gRPC status of the table above. A body that is a `google.rpc.Status` in JSON gives its code, message and details, and so does the object `error` of AIP-193 ([source](https://google.aip.dev/193)), whose member `status` names the code; both only when the code has the HTTP status of the response. The first 64 details are read, and message and details are cut to 7 KiB of trailer fields (target), since a gRPC client may refuse more than 8 KiB of them ([source](https://github.com/grpc/grpc/blob/master/doc/PROTOCOL-HTTP2.md)). Without such a body the message names the HTTP status and nothing of the body. A 304 is the one status that is no failure: it answers a Connect GET whose client, or the Response Cache in its place, asked with `If-None-Match` or `If-Modified-Since`.

#### JSON calls and edited messages

A call with `application/grpc+json`, `application/grpc-web+json`, `application/connect+json` or `application/json` on a `match.grpc` Route to a `grpc` Upstream is converted message by message, both ways and in the form above. A message of the client that does not fit is `RZ-RT-028` or `RZ-RT-029`, and one of the Upstream without a JSON form `RZ-UP-004`. A limit holds for the text and for the message: that of the body of a unary call, `RZ-RT-003` and `RZ-UP-010`, and `limits.maxChunkBytes` for each message of a stream, `RZ-RT-013`.

CEL and body Policies read a unary message in the same form. One that no Policy changes is forwarded byte for byte, and a changed form becomes a message again. The form lacks the fields that the descriptors do not declare, so the new message takes them over from the one before the change:

- The message itself, a field of it that is still set, the value of a map under its key and the content of an `Any` that keeps its type each keep their own.
- An element of a list has those of the element with the same content, wherever it stood. Failing that it has those of the element at its place, when the list kept its length and none of its other elements moved.
- A message that a Policy removes takes its own along.

Where a message with such fields is gone and another one of its type has come, nothing says whether it is the same one. The Policy then cannot decide ([Transform Policies](03-data-plane.md#transform-policies)), and no field is lost unnoticed.

#### What a Route reaches

Which methods the requests of a Route can reach follows from its criteria, before there is a request. Validation compares them with each HTTP rule of a Route that transcodes to a `grpc` Upstream, and with each method for a `match.grpc` Route, and proves that none of its requests pass, or that all do, or leaves it at some:

| Criterion | What it proves |
|---|---|
| `path` with `exact`, `prefix` or `template`; `grpc` | Everything: the answer is always the right one |
| `path.regex` | Everything for a rule that matches one path. For one with a wildcard, that no path fits both; an assertion such as `\b` counts as met. An expression of more than 16,384 instructions proves nothing, and neither does what is left after 2^24 steps over the rules (target) |
| `methods` | Everything, compared as the Router compares them. HEAD reaches the rules of its own kind, of GET and of the kind `*` |
| `path` and `grpc` where a Policy of the Route rewrites the path | Nothing, since the HTTP rules read another path |
| `hosts`, `headers`, `when` and all others | Nothing, since they say nothing about a method |

A native call to a method is a POST on `/<service>/<method>`, and for a unary method that is marked `NO_SIDE_EFFECTS` a Connect GET as well ([source](https://connectrpc.com/docs/protocol/#unary-get-request)).

A Route that reaches no unary method with a rule is RZ-CFG-061, as is one to an `http` Upstream when no request can be made by such a rule. The rules within its reach, those of streaming methods included, are the ones that its requests are matched against. A request that none of them matches, by its path or only by its HTTP method, or whose method streams, is 404 `RZ-RT-001`. For [RZ-CFG-064](#validation-rules), a `match.grpc` Route is unary when the descriptors declare what it names and every method of it is unary; a service or a method that they lack proves nothing.

#### Example Bundle

`examples/transcoding-bundle/` holds the Routes `cart-rest` and `inventory-grpc` behind one Gateway. The Upstreams pin `protos/cart.binpb` and `protos/inventory.binpb`, and the `.proto` texts that these were compiled from are beside them. `AddItem` of the cart service has an HTTP rule as well, `POST /v1/carts/{cart_id}/items`, but no request that meets `cart-rest` has that path, so the Route publishes `GetCart` alone.

`examples/transcoding-bundle/ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http                    # gRPC clients without TLS speak HTTP/2 with prior knowledge here
      port: 8080
    - name: https
      protocol: https
      port: 8443
      hostnames: ["api.shop.example"]
      tls:
        certificates:
          - name: api-shop
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
  admin:
    port: 9901
```

`examples/tests/transcoding.yaml`, the [cases](../reference/01-cli-and-api-surface.md#test-case-format) that `ruralz test run --bundle examples/transcoding-bundle examples/tests` sends in both directions:

```yaml
format: ruralz.test.v1
name: transcoding
cases:
  - name: reads a cart as JSON
    request: {method: GET, path: /v1/carts/c-42, headers: {host: api.shop.example}}
    expect:
      status: 200
      headers: {content-type: application/json}
      json: {cartId: c-42}
  - name: names no cart that the service does not have
    request: {method: GET, path: /v1/carts/none, headers: {host: api.shop.example}}
    expect:
      status: 404
      json: {code: 5}                   # the gRPC status NOT_FOUND
  - name: reads the stock of an article over gRPC
    protocol: grpc
    request:
      path: /shop.inventory.v1.InventoryService/GetStock
      headers: {host: api.shop.example}
      messages: [{sku: a-1, warehouse: eu}]
    expect:
      messages: [{sku: a-1}]
  - name: names no article that the API does not have
    protocol: grpc
    request:
      path: /shop.inventory.v1.InventoryService/GetStock
      headers: {host: api.shop.example}
      messages: [{sku: none}]
    expect: {grpcStatus: 5}             # the HTTP status 404
```

## GraphQL

| Aspect | Design |
|---|---|
| Use cases | One API over several services (federation); pass-through with limits; subscriptions; REST clients calling GraphQL |
| Kind mapping | `Route.spec.match` on `path`, plus `match.graphql` for non-upgrade requests; `Upstream.spec.protocol: graphql` per subgraph or service; federation through `Route.spec.graphql.supergraph` and `graphql.subgraphs`; one fixed operation through `graphql.operation` |
| Policy applicability | Header-Phase types as for HTTP; `onRequestBody` types see each normalized operation; `validation.graphql` sets the operation limits; `cache` only for a `GET` with a persisted-query hash, which any other request bypasses, on a fixed query as for HTTP, and on a fixed mutation as for a `POST` ([Response caching](09-traffic-management-and-resilience.md#response-caching)) |
| Limits | Rules below; `maxRequestBodyBytes`; a federated result and the subgraph answers it is made of, each within `maxResponseBodyBytes`; each event a reserved chunk, subscriber or not; subscriptions end at the Route `timeout` |

### Engine

The engine is graphql-go-tools v2 ([ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md)): federation versions 1 and 2, batched entity calls, and subscriptions over graphql-ws, graphql-transport-ws and SSE ([source](https://github.com/wundergraph/graphql-go-tools)).

Pass-through mode forwards each operation to one `graphql` Upstream, enforcing syntax, depth, alias and field-count limits, and needs no engine. Federation mode plans against a supergraph SDL composed outside Ruralz and pinned by digest, since the engine has no composition package ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)). There the engine works only on text that Ruralz wrote, and calls no subgraph itself:

| Step of a federated operation | Done by |
|---|---|
| Read the supergraph, check the operation against it, count its cost, write it anew, answer `__schema` and `__type` | Ruralz ([Supergraph](#supergraph), [What a request becomes](#what-a-request-becomes)) |
| Plan the operation across subgraphs | The engine, within bounds; Ruralz shows each plan to be right before its first use ([Planning](#planning)) |
| Send the subgraph requests, read the answers, open the subgraph subscriptions | Ruralz, each on the leg of the subgraph's Upstream ([Subgraph requests](#subgraph-requests), [Subscriptions](#subscriptions)) |
| Start each request once those before it are answered, batch the entities, join the answers, write the data of the result | The engine |
| Hold the result, bound it and what it is made of, write its errors | Ruralz ([Results](#results), [Errors in a result](#errors-in-a-result)) |

The gRPC and GraphQL study (R-1) measured the engine as the tests of `test/study/graphql`, on v2.38.0 with a products and a reviews subgraph:

- Planning needs no client: the zero-value `graphql_datasource` planner factory plans federated queries and subscriptions against version 1 and version 2 subgraphs, and a factory over a transport refusing every request is never called. An uncached plan of a two-subgraph query took 421 µs and 1,700 allocations on one AMD Ryzen 9 9950X3D under Docker, so Nodes cache plans by operation.
- The engine reads no supergraph SDL: it plans from each subgraph's upstream schema, `_service` SDL, root and child nodes, keys, `@requires` and `@provides`. A version 1 subgraph's upstream schema must define the entity types its SDL extends, as composition gives it; its `_service` SDL alone fails to plan an entity fetch. A Ruralz reader therefore derives that configuration from the supergraph's `@join__` directives.
- The engine's own data source sends each subgraph's fetches through the `http.Client` of its planner factory, and the reviews of both products came in one batched `_entities` fetch. Nodes put a data source of Ruralz in its place, so planning has no client there either.
- `ResolveGraphQLResponse` never shares a result with another client; `ArenaResolveGraphQLResponse` does so for identical concurrent requests unless `DisableInboundRequestDeduplication` is set ([source](https://github.com/wundergraph/graphql-go-tools/blob/v2.38.0/v2/pkg/engine/resolve/resolve.go)). Both share identical subgraph requests among all clients unless `DisableSubgraphRequestDeduplication` is set ([source](https://github.com/wundergraph/graphql-go-tools/blob/v2.38.0/v2/pkg/engine/resolve/loader.go)). Nodes resolve with the first and set both options ([Subgraph requests](#subgraph-requests)).
- Linking the engine grows stripped `ruralzd` by 12.6 MiB; planning alone grows the CLI by 12.0 MiB, since `graphql_datasource` imports the resolver, the subscription client over coder/websocket, the gRPC data source over connect-go and protocompile, and, from a non-test file, `stretchr/testify`; that growth is accepted, so planning errors surface in `ruralz bundle validate` ([Tech stack](../engineering/01-tech-stack-and-libraries.md#dependency-graph)), and validation without planning would have cost 8.4 MiB.

### Supergraph

`Route.spec.graphql` declares federation. `graphql.supergraph` is a Bundle-relative `file` with its `digest` or a pinned OCI `image`, as for `grpc.descriptors`, so the Revision digest covers the SDL; it stands instead of `upstreams`, as `composition` does. `graphql.subgraphs` is a map keyed by the supergraph's subgraph name whose `upstream` names a `graphql` Upstream. A supergraph that is missing, does not parse or needs what Ruralz does not support, or an unmapped, unknown or non-`graphql` subgraph, is RZ-CFG-062, offline for a `file` and at the online stage for an `image`.

A subgraph is called on its Upstream's Endpoints, with the Upstream's TLS settings, at the path of its `url` in the supergraph, or at `/graphql` when the supergraph gives none; the scheme, host and query of that `url` are not used. A `url` whose path a Node would not forward, such as one with a `..` segment ([Router](03-data-plane.md#router)), is RZ-CFG-062.

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: shop-graph
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /graphql}
  graphql:                        # instead of upstreams
    supergraph:
      file: graphql/shop.supergraph.graphql   # composed outside Ruralz
      digest: "sha256:e04bceaf835317ff75eca9ee121e1e4b6e78e6a65606ce53cc824b97f613f058"
    subgraphs:                    # map keyed by the supergraph's subgraph name
      - name: products
        upstream: products        # protocol graphql
      - name: reviews
        upstream: reviews
  timeout: 5s
```

Ruralz reads the supergraphs of federation version 1, whose `@join__` directives follow the `join` specification v0.1, and those of version 2, v0.2 to v0.5. From these directives it works out what the engine has to know of each subgraph: its schema, the types and fields it resolves, its keys and its field sets. Whatever a supergraph says is obeyed or is a finding with its line and column, never a plan without it, and a supergraph gets at most 50 findings (target):

| In the supergraph | What Ruralz does |
|---|---|
| Keys, nested and compound ones and `resolvable: false` included, `@shareable`, `@external`, `@requires`, `@provides`, `@override`, entity interfaces and interface objects | Plans with them |
| Arguments in a field set | Sends those that `@requires` gives a field. RZ-CFG-062 in a key and in `@provides`, for an argument that the field does not have, for a required one without a value, and for a field that one `@requires` names with arguments and another one without |
| `@override` with a label | The label `percent(0)` moves no request and `percent(100)` each one. Any other label is RZ-CFG-062, since Ruralz does not divide requests by it |
| `@authenticated`, `@requiresScopes`, `@policy` | RZ-CFG-062: a Node does not enforce them, and must not serve the fields without them. Policies guard the Route |
| Arguments that a field takes from a context, connectors to services that are not GraphQL | RZ-CFG-062 |
| Any other specification that the supergraph links | RZ-CFG-062 when the link has a purpose, `for: SECURITY` or `for: EXECUTION`. Otherwise it only describes the graph, as `@tag` does, and is passed over |
| A type without a `@join__` directive | Version 1: a type of every subgraph that can return it. Version 2: RZ-CFG-062, but for a scalar |
| Directives that contradict the types of the supergraph, a field that no subgraph resolves, a type that extends another, is defined twice or has no field, value or member, a type that implements an interface and not one which that implements | RZ-CFG-062 |

Clients see the supergraph without what is `@inaccessible`: their operations are checked against that schema, and introspection shows it. It has to be whole without the hidden parts, so these are RZ-CFG-062 too: a required argument or input field that is hidden or of a hidden type, a default value that names something hidden, and a hidden field that implements a visible one. A directive with a visible argument of a hidden type is none of the clients' schema. A hidden type or enum value that a subgraph returns is null for the client, with an error that does not name it.

Where several subgraphs resolve a field whose type is an interface or a union, each may have other object types for it. The one that is asked answers, and a fragment on a type that it does not have selects nothing.

The fields of a mutation run one after the other, each in a request of its own and with all that other subgraphs add to it before the next one begins. A field runs although one before it failed, and none is ever run in two subgraphs.

### Reading a request

Ruralz takes a GraphQL request in two forms of GraphQL over HTTP ([source](https://graphql.github.io/graphql-over-http/draft/)):

| Form | Request |
|---|---|
| `GET` | The parameters `query`, `operationName`, `variables` and `extensions` of the query string, the last two as JSON texts. An empty parameter is an absent one. The operation is never a mutation, and the request has no body |
| `POST` | One strict JSON object with the members of these names, under one JSON media type and without a content coding; null is an absent one. A list, which is a batch of requests, is refused |

Any other request carries no operation, and a Route that takes operations refuses it: a form, an upload and one of another method. An `OPTIONS` is among these, so a browser's preflight needs a `cors` Policy, which answers it before.

A request stands in one place and reads one way. One that another reader could take for a different request is refused, since the operation that runs there would not be the one that was checked:

- The parameters of a query string are split at `&` alone and decoded once. A query string that holds an unescaped `;`, where some servers begin the next parameter, is refused for a `GET` and a `POST` alike, whatever its parameters are called: a client that means the character sends `%3B`. So is an escape that does not decode to UTF-8.
- A `POST` whose query string names a part of the request is refused, and so is a `GET` that names one twice, even with one value, or that has a body.
- In both forms a parameter is refused when the first word of its name, the first run of letters, digits, `_` and `-`, is a part's name in any letter case while the whole name is not exactly that: `Query`, `query[]`, `variables.id`, `+query` and `query%00x` are parts to some servers. A member of the body is refused when it differs from a part's name in letter case alone. Other names, such as `tenant`, `query_id` or `x[query]`, say nothing about the request.
- The body of a `POST` is UTF-8, and a `Content-Type` with any other `charset` is refused, also where it names UTF-8 beside it. So is one that spells the parameter in the extended or the continued form, as `charset*`, `charset*0` or `charset*0*` ([source](https://www.rfc-editor.org/rfc/rfc2231), [source](https://www.rfc-editor.org/rfc/rfc8187)), whatever its value: a reader that knows these forms would decode the body by it, and no client writes them for JSON.

These refusals are 400 `RZ-RT-033`, and a body that is not strict JSON is 400 `RZ-RT-028`. A Route gives them after the Policies of `onRequestHeaders`, whose denials come first, and before those of `onRequestBody`.

### Reading a document

Ruralz reads every document itself, a client's, a Bundle's and a supergraph, by the grammar of the GraphQL specification's September 2025 edition ([source](https://spec.graphql.org/September2025/)), and hands the engine only text that Ruralz wrote. The engine's own reader is lenient where a service is strict: it ends a text at a zero byte, reads an unknown byte as a name and takes an empty argument list, so the two could see two operations in one text. Beyond the grammar, a document is refused that:

- holds more than 15,000 tokens (target), or nests selection sets, list and object values and list types more than 200 levels deep together (target);
- holds a control character other than a tab, a line feed and a carriage return, in a comment or a string too;
- repeats the name of an argument, an input field, a variable of one operation, an operation or a fragment, or has an anonymous operation beside another one;
- has a type system definition among its operations, or an operation that spreads a fragment which is missing or spreads itself.

Of a request's document one operation runs, the one `operationName` names or the only one. Its canonical text is the operation and the fragments it uses, in the order of their first use, without comments, commas, descriptions and unused definitions, each string in its quoted form, and with no space but one between two words and one between a word and a spread. The normalized request is `query` with the canonical text, `operationName` when the operation has a name, `variables` with the values that the client sent, and `extensions` without `persistedQuery`.

`onRequestBody` Policies read the normalized request as a body of `application/json`, for a `GET` too, and what they leave of it is the operation that runs. In pass-through mode it alone goes to the Upstream, in the client's form: as the body of a `POST` or in the query string of a `GET`. In federation mode the [subgraph requests](#subgraph-requests) are made from it. A body that a Policy changed is read again, and where the operation is another one than before, the limits and trusted documents that it passed are asked for it once more.

In pass-through mode, what stands beside the request in the query string goes to the Upstream only as far as a Policy wrote it there. A service may know a name of its own for an operation, such as `documentId`, and would run one that nobody checked. The rule goes by who wrote a parameter, never by its value, and is the same for a `GET` and a `POST`:

| Parameter | Toward the Upstream |
|---|---|
| One that only the client sent | Never. An operator passes one on by writing it, as a `transform.request` does that sets `tenant` to `request.query["tenant"]` |
| One that a Policy set or added | Always, with every value that a Policy wrote, also where the client sent the same one. A value of the client beside an added one stays behind |
| One that a Policy removed | Never |
| Those of a query string that a Policy wrote as a whole, without naming parameters | All of them: the Policy answers for what it wrote |
| A part of the GraphQL request that a Policy changed there | The request is refused with 400 `RZ-RT-033`, since the checks have read it before. A Policy changes it in the body |

In federation mode nothing of the query string goes to a subgraph, whoever wrote it, and the Policies of a subgraph's Upstream do not see it either: such a Policy sets a parameter for its service itself. The last row of the table holds there too.

### What a request becomes

What Ruralz makes of a request is reserved from `maxBufferedBytes` before it is made, at the size that it takes in memory, else the request gets 503 `RZ-RT-004`. Reading a request takes this in both modes:

| Part | Memory |
|---|---|
| Texts that the client sent with escapes, in the body or in the query string | The bytes of each without them. A query string is read where it stands, without a copy of the rest |
| The document | Up to 160 bytes for each token, and up to 280 while it is read (target). One of 15,000 tokens takes up to 4 MB, however short its text, and also where the client names it by its hash alone |
| The canonical text and the normalized request | Their bytes. The normalized request is at most twice as long as the body that a client sent, and at most six times as long as its query string (target) |
| The query string toward a service, in pass-through mode | What Policies wrote there, as they left it and as it goes on, and for a `GET` the whole of it with the operation |

The normalized request takes the place of the client's body before the Policies of `onRequestBody` run, and is held as a body is. The query string toward a service is held until the request ends, and the rest until the checks have ended. A Route with a `cache` Policy reads the query string of a `GET` before all this, to see whether it names a persisted query, and gives the memory for that back at once; without room for it the cache takes no part in the request.

In federation mode a short request can become a long one: fragments that each spread the next one twice double with every level, and one long variable can stand in a thousand places. Depth, aliases and cost are therefore counted without expanding the operation, and what Ruralz writes for a request counts toward a bound before it is written:

| Part | Counts toward the bound |
|---|---|
| Variables | The JSON text of each, with every value in each place that names it |
| Operation | Its text with every fragment in each place that spreads it, and 128 bytes (target) for each field, spread and inline fragment in it |
| `__schema` and `__type` | The answer, which Ruralz writes without a subgraph |
| Subgraph requests | The body of each request of the plan, without the entities that it asks for, which are part of [the result](#results). Each event of a subscription takes it anew |

The bound is 4 times `limits.maxRequestBodyBytes` (target), as for every body that is decoded ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)), and holds for the variables of a [fixed operation](#fixed-operations) in either mode. A request past it is refused with 413 `RZ-RT-003`, an operation on a session with an `error` of that code.

The memory for this work is more than these texts, and is reserved apart from the bound, in steps of 32 KiB (target): the arrays that the texts stand in, both of them while a longer one takes the place of another, and the maps, lists and records of the work. Most of it is given back once the operation has its plan. Until the request ends it holds its variables and the answer to `__schema` and `__type`. The plan is reserved once for all requests that run it ([Planning](#planning)).

The names that a client chooses count toward the bound as well. An alias or a variable whose name is longer than 64 bytes (target) goes to the subgraphs by a short one, and the client gets its own back.

### Planning

A plan belongs to the form of an operation: its text with each fragment in its places, what is selected twice written once, `@skip` and `@include` carried out, and a variable for every value. Requests that differ in values alone share a plan. One cache per Node holds the plans of all supergraphs, at most 32 MiB of them (target), and each Route on the same supergraph uses it. An operation without a plan is planned once, however many requests wait for it, and at most half as many operations as the Node has CPUs are planned at a time, at least one (target). A client's operation is planned after the last request Phase, so one that a Policy denies is never planned.

The cache can let go of a plan that is in use, as when others need its place or a Hot Reload brings another supergraph. A plan therefore takes memory of `maxBufferedBytes` as long as an operation runs it: some 500 bytes for each field of the result and 3 KiB for each subgraph request (target). However many operations run it together, the Node reserves it once, from the first of them until the last has ended. An operation without room for its plan fails with `RZ-RT-004`.

The engine can leave a field out, take one for provided that is not, or ask for an entity by what is no key of it, and does not say so. Ruralz therefore shows each plan to be right before its first use. It goes through the result place by place, for each object type that can stand there: the result has the fields that the operation selects, a request gives each of them in time, and each request asks its subgraph for what that resolves, with a key and the `@requires` fields that requests before it have brought.

Where the first plan is not right, the engine plans again with one subgraph for each field that several resolve with different object types, and at last with all subgraphs. An operation without a right plan is refused, a client's with `RZ-RT-033` and one of the Bundle with RZ-CFG-005. There is none for:

- fields of another subgraph on the objects in a list of lists;
- fields of another subgraph below a field of the type `Query` that can be null, is in a list or belongs to a subgraph without queries of its own;
- most objects that are reached only by four or more keys, each in another subgraph;
- a selection on a mutation's field for which that field would have to run in two subgraphs.

What a plan takes to work out grows faster than the operation. A selection on an interface or a union is written once for each object type wherever a subgraph that can be asked does not resolve all of it, and nested ones multiply; the subgraphs that share a type lead from one to another in many ways. So one operation is bounded, as far as possible before the engine begins:

| Bound | Value |
|---|---|
| Fields of the operation with those selections written for each object type, and its text | 10,000 and 2 MiB (target) |
| Fields with those that the engine adds for keys, and fields of the result with each object type on its own | 100,000 each (target) |
| Subgraph requests of the plan, for a subscription those of one event | 100 (target) |
| Object types of interfaces that the engine compares, that it lists, and that it tries for a key | 100,000,000, 1,000,000 and 1,000,000 (target) |
| Ways from one subgraph to another by a key: those noted, and the steps to search them | 600,000 and 10,000,000 (target) |
| Steps of the engine over all attempts, about a nanosecond each | 1,000,000,000 (target) |
| Looks at a field to unite the equal ones of a result, and to show a plan right | 2,000,000 each (target) |

An operation past one of them is refused with `RZ-RT-033`, and the cache keeps refusals as it keeps plans. The operations that a Bundle holds, a fixed one and trusted documents, are planned when it is validated, and each supergraph keeps what came of them, 4 MiB at most (target): while a process uses the supergraph, a new Revision plans only the documents that are new. Planning at these bounds takes the engine about a second and 50 MB (hypothesis). No request's budget holds that memory: the number of operations planned at a time bounds it. A supergraph itself takes about 100 times the bytes of its SDL (hypothesis), once for all Routes that pin it.

### Subgraph requests

Each request of a plan runs on the leg of the subgraph's Upstream like any other Upstream call, with the Policies, retries, circuit breaker, TLS settings and credentials of the leg. Ruralz words it, and takes of the client's request only the header fields:

| Part | What a subgraph gets, and what becomes of it |
|---|---|
| Method and path | A `POST` to the path of the subgraph's `url` ([Supergraph](#supergraph)), without a query string. An Upstream-scoped `transform.request` sets another path, or a parameter |
| Body | One `application/json` object with `query` and, where the plan has any, `variables`, without a content coding. A variable without a value is left out, never null. The client's body and trailers stay behind |
| Header fields | Those of the client's request as the Policies of the Route left them, `Authorization` included, the same ones for every subgraph. Those about its body, a range or a response that it has stay behind, as for a [fixed operation](#fixed-operations), and `Accept` names both media types of a GraphQL result. A Policy of an Upstream removes what its service must not get |
| [Retries](09-traffic-management-and-resilience.md#retries) | By default one that only reads is repeated as a `GET` is, although it is a `POST`, and one that runs a field of a mutation only after a `connect` error |
| [Hedging](09-traffic-management-and-resilience.md#hedging) | Every request that only reads, although it is a `POST`, those for the entities in the result of a mutation too; never one that runs a field of a mutation |
| In-flight unit | One of its own, beside that of the client's request, from its sending until its answer is read or the operation ends. At a full ceiling the request fails with `RZ-RT-005`, and not the operation |
| Answer | Its result and its fields for caching count ([Results](#results)). No other header field, no trailer and no 103 of it reaches the client, and none of them waits in memory for the other answers. One that a Policy of the leg makes counts as the subgraph's own, or as [no answer](#errors-in-a-result) when it carries an error code |
| Telemetry | Spans and metrics of an Upstream call, with the subgraph's name as `ruralz.composition.step`. The access record names the Upstream, Endpoint and attempts of the last request of the plan that ran ([Access logs](10-observability.md#access-logs)) |

No request is shared between two operations. The engine would send one for two operations whose requests to a subgraph have the same 64-bit hash, and does not compare them ([source](https://github.com/wundergraph/graphql-go-tools/blob/v2.38.0/v2/pkg/engine/resolve/subgraph_request_singleflight.go)). That hash has no secret, and clients choose the variables in the requests, so one client could look for a request that brings it what the credentials of another may see. Nodes turn the sharing off, for whole results as well. In the place of the header fields' hash the engine also gets 64 random bits (target) for each result, which no client can know or choose.

Within one operation, requests that ask a subgraph for the same at the same place of the result are one, and so are equal entities in one request; both are compared whole. Requests that come out equal only by the values of their variables stay apart, so an operation sends as many requests as its plan has, whatever the values.

A subgraph is never told that a value is null where it may only be missing. Where a request was to bring a field of a key or of `@requires`, came with errors and has null there, the object is not asked for, and the fields that depend on it are null: the service would work out a wrong value from the null.

### Results

A result is made in memory and goes out whole, so a slow client holds nothing but its own result. A Node makes as many results at a time as it has in-flight units, 20,000 (target). An operation takes a place before its first subgraph request and gives it back once the last byte of the result is in memory, so the place stands for the work of the engine and the wait for subgraphs, never for a client that reads slowly or a subscription that waits for its next event. Each operation holds an in-flight unit all the while, so none waits for a place, and a slow subgraph holds back only the operations that ask it.

An operation ends at the Route `timeout`, with 504 `RZ-UP-003` once a subgraph was asked and 504 `RZ-RT-007` before. Nothing of the result goes out then, also where some subgraphs have answered; a shorter `timeout` on an Upstream makes a slow subgraph an [error in the result](#errors-in-a-result).

The limit on what the client may get bounds the result and all that it is made of: `limits.maxResponseBodyBytes` for a response, `limits.maxChunkBytes` for each event of a subscription and each result on a session. All of it is reserved from `maxBufferedBytes` before it is made, at the size that it takes in memory:

| Part of a result | Bound | Reserved until |
|---|---|---|
| The result | The limit | It is sent, or the client is gone |
| The answers of the subgraphs, with the event of a subscription | The limit, all of them together | The result is made |
| What the answers become: the values that the engine reads, the entities that requests name, 128 bytes and as many for each step of its path for a value that an entity without an answer must have (target) | 4 times the limit (target) | The result is made |
| The engine's own errors, for values that are missing or do not fit their field: some 1 KiB each (target), and up to 6 times the text of a value that one quotes | As many as the result has room for | The result is made |

Past a bound the operation ends, with 502 `RZ-RT-015` for a response and an `error` with `RZ-RT-013` otherwise. Without memory it ends with `RZ-RT-004`, a 503 or an `error` too. Either way the subgraph requests underway are canceled, no other is sent, and the client gets no part of the result. Answers that the engine cannot join, such as a list where another subgraph has an object, end it with 502 `RZ-RT-015` too.

The engine writes its errors as it goes through the joined data, a hundred times the bytes of a small value, and has no bound for them. So Ruralz goes through the data before the engine does, once the last answer is there: it counts the errors that the engine will write, reserves the memory for them, and ends the operation where they alone are more than the result may have.

The values of usual answers take 5 to 9 times their text in memory (hypothesis), so a result of usual answers ends at about half of the limit, and one of many small values sooner. An entity counts once for each object of the result that it stands for. The engine goes through all of these, and a few small answers can make millions: a list of a thousand times one product whose related products are such a list too.

The response has status 200 and these header fields, to which the response Phases add theirs. It is a merged response, whose fields for caching follow the [Merge rules](03-data-plane.md#merge-rules):

| Header field | Value |
|---|---|
| `Content-Type` | The media type of a [result that Ruralz writes](#depth-complexity-and-persisted-queries), by the client's `Accept` |
| `Cache-Control` | The most restrictive of all answers that the result is made of: the shortest remaining freshness, and `no-store`, `no-cache` or `private` of any one. It is `no-store` for a result with `errors`, since what is missing may be there for the next request, and for an operation that asks no subgraph |
| `Cache-Control` for a request with `Authorization`, as it came or as the Policies left it | `private` beside the freshness, unless every answer has `public`, `s-maxage` or `must-revalidate` ([source](https://www.rfc-editor.org/rfc/rfc9111.html#section-3.5)). So the field of one subgraph never lets the Response Cache give another subgraph's answer to other callers |
| `CDN-Cache-Control` and any other field that some caches go by in place of `Cache-Control` | The most restrictive of all answers too, where one of them has the field, and `no-store` for a result with `errors`. An answer without it counts with all that it says to other caches |
| `Vary` | The names in the `Vary` of all answers, and `Accept` |
| Any other field of an answer, such as `Set-Cookie` | None |

Where the Response Cache refreshes a stale result by itself, the whole operation runs again, as it was checked, on the supergraph and within the limits in force ([Response caching](09-traffic-management-and-resilience.md#response-caching)).

### Errors in a result

A subgraph that fails does not end the operation. The result goes out with status 200, null in `data` where the subgraph had a value to give, and an entry for it in `errors`. A null that a field or an item of a list cannot have makes the object or the list around it null, as in any GraphQL service ([source](https://spec.graphql.org/September2025/)).

One rule decides what a client sees of an error that a subgraph sends, whether in the answer to a request, in an event, or as the end of a subscription:

| Of the subgraph's error | For the client |
|---|---|
| `message` | As it is; a fixed text where there is none |
| `path` | The place in the client's result by the client's own names, as far as the result has it. For an entity in a list it ends at the list, and without a `path` it is what the request was to bring |
| `extensions.code` | As it is, when it is a string or a number |
| `locations`, the other extensions and members, the name of the subgraph | Never: they can hold a stack trace or tell how the services are built |

Ruralz words the other errors itself, in fixed texts without a word of a subgraph:

| What happened | `extensions.code` |
|---|---|
| The subgraph did not answer: a failed connection, the end of its Upstream's `timeout`, an open circuit breaker, a denial by a Policy of the leg, a full in-flight ceiling | That of the failure, such as `RZ-UP-003`, or `RZ-RT-015` for one without a code |
| It answered with a status other than 2xx and without a GraphQL result | `RZ-UP-011` |
| It answered with something else than a GraphQL result: no strict JSON, more than 256 nested levels (target), or no entry for each entity | `RZ-RT-015` |
| A value does not fit its field, or a field that cannot be null has none | `RZ-RT-015` |

An answer that is a GraphQL result counts as one whatever its status. A place in the result has one error: a null gets none of its own where the request that was to bring the value has one. What is behind an error, such as why a connection failed, stands in the Node's log at level `debug` ([Process logs](10-observability.md#process-logs)).

### Fixed operations

`Route.spec.graphql.operation` lets a REST client call GraphQL: the Route sends one query or mutation written in the Bundle, to its supergraph or to its `upstreams`, which are then all `graphql` Upstreams.

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: product-rest
spec:
  match:
    hosts: ["api.shop.example"]
    path: {template: "/v1/products/{productId}"}
    methods: [GET]
  upstreams:
    - name: products              # protocol graphql
  graphql:
    operation:
      document: 'query GetProduct($id: ID!) { product(id: $id) { id name } }'
      variables:                  # map of variable name to CEL
        id: request.pathParams.productId
      target: product             # dot path into the result's data
  timeout: 3s
```

A fixed operation runs and answers like one step of a composition ([Composition engine](03-data-plane.md#composition-engine)):

| Part | Rule |
|---|---|
| `document` | One query or mutation, never a subscription, that declares every variable it uses. Validation parses it, applies the Route's [operation limits](#depth-complexity-and-persisted-queries) and, with a supergraph, plans it: a refusal is RZ-CFG-005, at the online stage for a supergraph `image`. The Bundle holds it, so the Route's `trustedDocuments` need not |
| `variables` | Each entry names a variable that the document declares, and each variable of a non-null type without a default has one, else RZ-CFG-005. An entry is CEL over the Base variables, its result sent as the variable's JSON value. An entry that reads `request.body` makes the request body a gate. A runtime error is 502 `RZ-RT-015`, and so is a value that JSON does not have, such as an infinity. An expression can repeat a part of the body for each of its elements, so the values take at most 4 times `limits.maxRequestBodyBytes` together (target), else 413 `RZ-RT-003`, and are reserved from `maxBufferedBytes` as they are written, else 503 `RZ-RT-004`. With a supergraph a value has to fit the type of its variable, and the operation may cost no more with the values of the request than the Route allows, else 400 `RZ-RT-033` |
| `target` | A dot path of [Transform Policies](03-data-plane.md#transform-policies) into the result's `data`. A segment names a field that the `document` selects in that place, by its alias if it has one. After a field, a number or `*` stands for the elements of a list. A path that names nothing the `document` selects is RZ-CFG-005. With a supergraph a path also has to fit the types of its fields, checked at the online stage for a supergraph `image`. These are RZ-CFG-005 too: a field of a list without a number or `*` before it, a number or `*` where there is no list, and anything in an `Int`, `Float`, `String`, `Boolean`, `ID` or enum. A scalar that the supergraph defines may hold any JSON value, so every path into one passes. Without a supergraph nothing says which fields are lists, nor what is in a field without a selection set, so a wrong path there answers with null |
| Request to an Upstream | A buffered `POST` of `application/json` to `/graphql`, which accepts a GraphQL result in either of its media types. The client's query string, body and trailers go no further, whatever a Policy made of them: they are there for the variables to read. Its header fields go on as the Policies left them, without those about its body, a range or a response that it has, such as `If-None-Match`. The Policies of the Upstream see this `POST`, its path and its body, and an Upstream-scoped `transform.request` with target `path` sets another path. By default a query is [repeated](09-traffic-management-and-resilience.md#retries) as a `GET` is, and a mutation only after a `connect` error. The Route's `mirrors` get this `POST` ([Mirroring](09-traffic-management-and-resilience.md#mirroring)) |
| Run on a supergraph | The [subgraph requests](#subgraph-requests) of its plan, the fields of a mutation one after the other. What the client sent beside header fields is for the variables here too. A subgraph that fails is an entry in the `errors` of the [result](#results), and a run without a result has its code, such as 504 `RZ-UP-003` |
| Result | 200 with the value at `target` in the result's `data`, or all of `data` without a `target`, under the header fields of a merged response ([Merge rules](03-data-plane.md#merge-rules)). With a `*` in `target` the value is one list of what the elements have there. Null or nothing there is 200 with null |
| Caching of the result of a mutation | `Cache-Control: no-store` alone, whatever the answers of the Upstream or the subgraphs say, with no field that some caches go by in place of it. So no cache in front of the Node gives the result to the next `GET`, which would then not run the mutation |
| `errors` in the result, other than an empty list | With a value at `target`, 200 with `ruralz-partial: true`; with null or nothing there, 502 `RZ-RT-015` |
| An Upstream's answer other than 2xx | 502 `RZ-UP-011` |
| An Upstream's 2xx answer that is no GraphQL result in strict JSON under one JSON media type | 502 `RZ-RT-015` |
| [Response Cache](09-traffic-management-and-resilience.md#response-caching) | The answer to a query is stored and served as that of any REST Route. A mutation changes something each time it runs, so to the cache every request of its Route is a `POST`, whatever its method is: each one runs the mutation, also with `only-if-cached`, no answer is stored, and a success ends the entries of that address. The Node never runs one on its own, such as to refresh an entry that a query of the Route left before a Hot Reload |

For its clients the Route is a REST Route. So the exports of a Bundle describe it ([Bundle exports](../reference/01-cli-and-api-surface.md#bundle-exports)), and a tool of an `ai.mcp` Policy may call it ([MCP Server](06-ai-llm-gateway.md#mcp-server)). Its parameters are what the expressions of `variables` read of a request:

| Of a parameter | What the expressions say |
|---|---|
| Place and name | `request.pathParams`, `request.query`, `request.headers` and `request.body` with a constant name, as in `request.query.sort` or `request.headers["x-region"]`. In the body a further name is that of a member of the member |
| Type | A string, or what the expression converts that to by `int`, `uint`, `double` or `bool`. A member of the body that is the value of a variable as it stands has the type of the variable, where GraphQL itself defines that: `Int`, `Float`, `String`, `Boolean`, `ID` and lists of them. Any other member takes any JSON |
| Required or not | What every run of the expression reads is required. What only a branch of it reads, and what only a `has` or an `in` asks for, is not |

A parameter that a Policy of the Route's effective chain always writes or removes is not the client's to give, so it is none, and one that a Policy writes for some requests is not required. The body schema of a `validation.json-schema` Policy goes before what the expressions say of the body.

They do not say everything:

- the names that an expression computes, and what is in a query or a body that it takes as a whole, as `request.body` alone does;
- the values of a type that only the schema of the service defines, such as an enum or an input object;
- what a client sends as the body where a `transform.request` Policy writes it before the expressions read it, which may be any JSON;
- what a Policy alone reads, in its `when` or its `config`, and what a Plugin changes.

### Route selection by operation

`match.graphql` needs the operation before `onRequestHeaders`, but a POST carries it in the body. Where the header criteria leave a Route with `match.graphql` in play, the Router first does this:

1. Reserve 64 KiB from `maxBufferedBytes` and read a body prefix within 1 s (target): 503 `RZ-RT-004` if unreservable, 408 `RZ-RT-031` on timeout.
2. Read the type and the name of the operation that runs, as far as the `match.graphql` of the Routes in play compare them, from `operationName`, `query` and `extensions.persistedQuery` (GET: query string). The name is the one that the operation has in its document. An anonymous operation matches only Routes whose `match.graphql` omits `operationName`; a needed field beyond the prefix returns 413 `RZ-RT-032`, never a less specific Route. Clients SHOULD send these fields before `variables`.
3. Resolve a hash-only persisted query before matching, among the documents that clients registered on the Node and those that any `trustedDocuments` of the Revision pins; a miss returns `PersistedQueryNotFound`, so no Node cache chooses the Route.
4. Never match an upgrade against `match.graphql`: host and path route a session, and its operations stay on that Route.
5. Never match a request against it that carries no operation: one that is neither a `GET` nor a `POST` with a JSON media type, and a `GET` without a body that names no part of a GraphQL request, such as that of a browser that opens the page. It goes on to the next Route without `match.graphql`. Any other `GET`, or `POST` of JSON, that holds no operation is refused with `RZ-RT-033`, and so is a `POST` that names JSON in a way that [Reading a request](#reading-a-request) refuses: neither gets a less specific Route.
6. Never match a gRPC, gRPC-Web or Connect call in JSON against it, and read nothing of its body. The call goes on to the next Route that matches it, and only one with `match.grpc` gets it, since its header section alone tells it from a GraphQL request. A Route without `match.grpc` that matches the call first ends the match, so one that an operator put before the Routes for calls is never passed by. Where no Route gets the call, the client gets `RZ-RT-001` in its own protocol ([Status mapping](#status-mapping)). A unary Connect call has to name its protocol in `Connect-Protocol-Version`: without that field it is JSON like any other.

What the prefix says of the operation is what the whole body says, whatever comes after it: where the rest could change the answer, the request gets the 413, and one that [Reading a request](#reading-a-request) or [Reading a document](#reading-a-document) refuses by its prefix gets that refusal. The rest is held to the same: a request that was matched by its operation is read whole before it goes on, also to an `http` Upstream, and a second spelling of a part behind the prefix is refused there. The memory that reading the prefix takes is reserved as in [What a request becomes](#what-a-request-becomes), and given back once the Router has its answer, but for that of an operation name of more than 256 bytes (target), which stays with the request.

These answers come before a Route is fixed. No Policy runs on them, a `cors` Policy neither, so a page of another origin cannot read them; one that sends hashes alone uses a path whose Routes have no `match.graphql`. A request for which no such Route is in play is matched by its header section alone, and nothing of its body is read ahead.

### Subscriptions

Clients subscribe over WebSocket or SSE, which runs the request Phases like a query:

| Client | How it subscribes |
|---|---|
| WebSocket | On a session of `graphql-transport-ws` or `graphql-ws`, which has queries and mutations as well ([Messages of a session](#messages-of-a-session)) |
| SSE | With a `GET` or `POST` whose `Accept` names `text/event-stream`, in the distinct connections mode of GraphQL over SSE ([source](https://github.com/graphql/graphql-over-http/blob/main/rfcs/GraphQLOverSSE.md)): one response for each operation, which may be a query or a mutation too ([Clients of events alone](#clients-of-events-alone)). The single connection mode is OQ-multi-protocol-56 |

Toward the Upstream, `graphql.subscriptions` decides, whatever the client uses and for a single service as for a subgraph:

| `graphql.subscriptions` | Each operation toward the Upstream |
|---|---|
| `websocket` (default) | A `graphql-transport-ws` socket of its own, always dialed over HTTP/1.1 |
| `sse` | A `POST` of its own that accepts `text/event-stream`, in the same mode as a client's: a `next` event carries a result and `complete` ends the operation. It uses the Upstream's `httpVersion`, so many operations share an HTTP/2 or HTTP/3 connection |

Toward a subgraph Ruralz opens the subscription itself, with the same client as toward a single service, on the leg of the subgraph's Upstream: one for each operation, never shared. The engine's own client is not used. It gives one socket to all subscriptions whose endpoint, header fields and `connection_init` payload have the same 64-bit hash ([source](https://github.com/wundergraph/graphql-go-tools/blob/v2.38.0/v2/pkg/engine/datasource/graphql_datasource/subscriptionclient/transport/ws_transport.go)), and reads SSE events of 64 KiB at most ([source](https://github.com/wundergraph/graphql-go-tools/blob/v2.38.0/v2/pkg/engine/datasource/graphql_datasource/subscriptionclient/transport/sse_conn.go)).

The request that opens a subscription, the handshake or the `POST`, has the header fields that the Policies left of the client's, so on a socket the `connection_init` of the Node has no payload. A service has 5 s (target) to answer it with a `connection_ack`: past that the operation fails with `RZ-UP-003`, and the socket closes with 4504 (OQ-multi-protocol-50). A handshake that gets a 2xx, or a 101 without the subprotocol, fails its attempt with error kind `reset`. No [mirror](09-traffic-management-and-resilience.md#mirroring) gets a copy of a subscription. Retries go by the method ([Deadlines](09-traffic-management-and-resilience.md#deadlines)), so by default the handshake, a `GET`, is sent again after a 503, and the `POST` is not.

A service may also answer the request as it answers a query, with a whole response. A GraphQL result in that is the one result of the operation, and without one the operation ends with `RZ-UP-011`, or for a 2xx with `RZ-RT-015`. An event stream in a content coding ends it with `RZ-RT-015` too, since nobody asked for a coding.

Each event of a service is one GraphQL result in strict JSON of at most `limits.maxChunkBytes`. On a supergraph its data is the beginning of [a result](#results), and the requests of the plan add what other subgraphs have. An event that is no such result ends the operation with `RZ-RT-015`. The Node reads the next event once the client has taken the one before, so a slow client holds back its own service and nobody else.

Each result is a chunk for the `onChunk` Policies: the result alone, without the message or the event around it. Those of an Upstream see the events of a subscription as its service sent them, those of the client chain every result on its way to the client, that of a query or a mutation on a session or in an event stream included. What they leave of one is a GraphQL result still, or nothing, else the operation ends with `RZ-PLG-007`.

#### Subscriptions over Server-Sent Events

The response begins once a service has the subscription. Its header section is the Node's own, with nothing of the service's: status 200, `Content-Type: text/event-stream`, `Cache-Control: no-store` and `Vary: Accept`, to which the response Phases add theirs. Each result is a `next` event with one line of data, in which a space stands for each line break between two tokens, and `complete`, with an empty line of data, is the last event. Between two events there may be a comment ([Silence toward a client](#silence-toward-a-client)).

Until the response begins, a subscription is answered as a query is. A refusal is a 400 with a GraphQL error, and a service that breaks the protocol first a 502 with one, `RZ-RT-015`. A failed leg is the problem document of its code, and in pass-through mode the whole response of a service is that to the client, as the response Phases leave it. A client whose `Accept` does not name `text/event-stream`, where a range such as `*/*` does not count, gets 400 `RZ-RT-033` for a subscription, since no other response can hold its results.

#### Clients of events alone

The page behind a browser's `EventSource` learns nothing of a 400, and a client of GraphQL over SSE may send every operation so ([source](https://github.com/graphql/graphql-over-http/blob/main/rfcs/GraphQLOverSSE.md)). So a client whose `Accept` names `text/event-stream` and nothing else gets each answer of GraphQL itself as an event stream with status 200: one `next` event with the result or the error, then `complete`. A media type or a range beside it, such as `application/json` or `*/*`, brings the responses of any other client, unless its weight is 0.

| Part | Rule |
|---|---|
| Answers of GraphQL | A refusal of the Node with a GraphQL error, the two answers of the [persisted queries](#depth-complexity-and-persisted-queries) protocol, and the result of a query or a mutation: that of a supergraph, a whole one of a service with any status, or one that the Response Cache has |
| Other answers | They keep their status and their form: what a Policy denies or answers itself, a failed leg, a spent buffer budget, and a page of a service that is no GraphQL result |
| Request to a service | It asks for a GraphQL result in JSON, in either of its media types |
| Phases | The response Phases run on the response that any other client gets, with its status. Then the one result is a chunk for `onChunk`, as on a session. A refusal is none |
| Size | The result counts as an event: one over `limits.maxChunkBytes` is an error with `RZ-RT-013` in its place |
| Header section | That of the response without what describes its body, with `Content-Type: text/event-stream`, a weak `ETag` and `Vary: Accept`. `Cache-Control` stays, and is `no-store` for a response that had an error status and none |
| Records | Status 200, protocol `sse`, and for a refusal its code |

In pass-through mode the answer to a `GET` has `Vary: Accept` for every client, since a cache in front of the Node has to keep the two forms apart.

#### Operations of a session

A WebSocket upgrade runs `onRequestHeaders`, `onRoute` and `onResponse` as session admission. The Node answers the handshake itself, so it judges the page that asks for the session ([Pages of other origins](#pages-of-other-origins)). Each operation on the session, a query, a mutation or a subscription, is then admitted like a request of its own: the chain's `ratelimit` and `quota` Policies, `onRequestBody` with the checks below, and `onUpstreamRequest` per subgraph each run once. A denial sends an `error` for that operation id and keeps the socket, each event or result runs `onChunk`, a `quota` settles when the operation ends, and `onLog` runs once, when the session closes.

To Policies and CEL an operation is a `POST` with the Consumer and the claims of its session. Its header section is what the request Phases of the upgrade left, without the fields of the handshake and with a `Content-Type`, `Content-Length` and `Accept` of its own. The Response Cache answers none and keeps no result of one. The Route's `mirrors` get each query and each mutation as they get a request, and no subscription ([Mirroring](09-traffic-management-and-resilience.md#mirroring)). The upgrade itself is a `GET`, so a Route that matches `POST` alone has no sessions.

The Route `timeout` bounds the session with its subscriptions, 1 h by default (target). A query or a mutation has that `timeout`, by default the 15 s of a request (target), from its own beginning: past it the client gets an `error` with `RZ-UP-003`, and the session goes on (OQ-multi-protocol-54).

Bounds of a session:

- `validation.graphql` bounds its operations: at most `maxSessionOperations` at once, default 20, and `sessionOperationsPerSecond` new ones per second, default 10 (target), counted locally. The rate is a token bucket of that size, so a client may begin as many at once and then one more each time its part of a second is over.
- Each active operation takes one in-flight unit, a subscription from the long-lived share, where the unit stands for its connection or stream at the service as well. An operation past a bound gets an `error`: `RZ-RT-033` for a bound of the session, `RZ-RT-005` for the Node.
- Each operation reserves 32 KiB (target) at admission, and the memory that its `id` takes in its messages, else an `error` (`RZ-RT-004`). Each event is reserved while it is held, and one over `limits.maxChunkBytes` ends the operation with an `error` (`RZ-RT-013`), as does one over the bounds of [Results](#results) with what other subgraphs add to it. A query's or mutation's one result counts as an event. The read limit of a subscription toward an Upstream is that cap.
- What the Node takes beside a message or an event to read it is reserved before it is taken, such as 8 bytes for the name of each member, no two of which may be the same in one object. A message of the client waits until there is memory for that. An event does not, since whoever has the memory may be waiting too: its operation ends with `RZ-RT-004`.
- An operation counts among those at once until its client can know that it is over. It keeps its unit and its memory longer, until its last message is written and its service has had its goodbye. Once twice `maxSessionOperations` (target) of them hold something, the session begins its next operation when another one lets go. Its client gets no error for that, and the time that a write and a goodbye have bounds the wait.

#### Policies that read a response body

A Policy that reads the body of a response, such as a `transform.response` that hides a field, reads a whole result and nothing else. So no client gets around it with another form of the answer (OQ-multi-protocol-57):

| Operation | What the Policy does |
|---|---|
| A query or a mutation over HTTP | It runs as on any response, on an event stream with which a service may answer as well ([Server-Sent Events](#server-sent-events)), and before the result goes into an event for a [client of events alone](#clients-of-events-alone) |
| A query or a mutation on a session | It runs on the one result as over HTTP: that of the Upstream in `onUpstreamResponseBody`, that of the Gateway or the Route in `onResponse`, once, before `onChunk`. Behind it there is a GraphQL result still, else the operation ends, for `onResponse` with `RZ-PLG-007`. Policies of `onResponse` that read header fields alone have run at the upgrade, and do not run again |
| A subscription | It cannot decide, since the events are no response body. Under `failureMode: closed` the subscription is refused before a service hears of it, with `RZ-RT-012`: an `error` on a session, a 502 over SSE. Under `open` it goes on without that Phase of the Policy, which the span and the metrics show as any other failure |

A Policy whose `when` leaves the operation out is not asked. A subscription has no response for a `when` that reads `response`, so that leaves none out. A Plugin with `onUpstreamResponseBody` and `onChunk` refuses subscriptions under `closed` for the first Phase: where only the second one is for events, it takes two Policies.

#### Silence toward a client

A proxy in front of the Node may cut a connection on which nothing goes by. So a session, and an event stream with a subscription, sends its client a message without content each time that the Node has had nothing for it for `keepAlive` of `validation.graphql`, in federation mode as in pass-through mode. The default is 15 s (target), the interval that the standard of event streams advises ([source](https://html.spec.whatwg.org/multipage/server-sent-events.html#authoring-notes)):

| Connection | Message |
|---|---|
| A session of `graphql-transport-ws` | A `ping` in each silence, once the connection is acknowledged. The `pong` that answers it is no operation, so no bound of the session counts it |
| A session of `graphql-ws` | A `ka` in the first silence, and from then on one in each interval, whatever else the client gets. The library of that protocol closes a connection that has had one and gets no other for 30 s ([source](https://github.com/apollographql/subscriptions-transport-ws/blob/master/src/client.ts)), so a longer `keepAlive` does not suit its clients |
| An event stream | A comment in each silence: a line with a colon alone |

- `keepAlive: 0s` sends nothing, and an interval below 1 s is RZ-CFG-005. Where several Policies apply, the shortest interval holds, and 0 only where all of them have it.
- Only what the client gets breaks a silence: neither its own messages do, nor an event that a Policy keeps from it.
- An event stream has no comment before its response begins, and none around the one result of a query. A session or a stream that has to go away sends nothing of the kind.
- Every timeout stays as it is. A client that does not take the message for 30 s (target) is gone, so the service of a subscription without events learns that nobody waits, too.
- The message is the Node's own, so no Policy sees it. The Node holds a timer for each session or stream, and reserves no memory for it.

### Messages of a session

A session of operations opens as [any other one](#session-lifecycle), without the dial. The Node speaks the first protocol of the client's `Sec-WebSocket-Protocol` that it knows: `graphql-transport-ws` ([source](https://github.com/enisdenjo/graphql-ws/blob/master/PROTOCOL.md)) or `graphql-ws`, the older one, whose name the library of the newer one took over ([source](https://github.com/apollographql/subscriptions-transport-ws/blob/master/PROTOCOL.md)). It takes no extension, and `limits.maxChunkBytes` bounds a message of the client. Each message is one JSON object in a text message:

| Message | `graphql-transport-ws` | `graphql-ws` |
|---|---|---|
| The client begins | `connection_init`, within 3 s (target) | `connection_init`, which it may leave out |
| The Node answers that | `connection_ack` | `connection_ack`, each time |
| The client begins an operation | `subscribe` with an `id` and the request as `payload` | `start` with the same |
| A result | `next` | `data` |
| The operation is complete | `complete` | `complete` |
| The operation was refused or failed, and is over | `error` with a list of errors | `error` with one of them |
| The client lets go of an operation | `complete` | `stop` |
| Either peer asks for a sign of life | `ping`, answered with a `pong` that has its payload | None |
| The Node breaks its [silence](#silence-toward-a-client) | `ping` without a payload | `ka` |
| The client ends the session | A close frame | `connection_terminate` or a close frame |

- What a client says of itself in the `payload` of `connection_init` goes to no Policy and to no service: the Policies have found out from the handshake who it is, so a credential in that payload counts for nothing. A page of a browser sends its own [in the handshake](08-security-and-identity.md#credentials-of-a-page-that-opens-a-websocket).
- An `error` says that the Node refused an operation or that it failed, with the code in `extensions.code`. The message is that of the refusal, or the title of the code. A `graphql-ws` client gets the errors of a service, and the two answers of the [persisted queries](#depth-complexity-and-persisted-queries) protocol, as a `data` message with `errors` and a `complete`, since they are results to it.
- Once the Node has read that a client lets go of an operation, it sends nothing more of it, and the `id` is free. It is free behind the last message of an operation, too.

#### Mistakes of a client

`graphql-transport-ws` closes the session for a message that the protocol does not allow, and `graphql-ws` has no close codes, so there the session goes on:

| What the client does | `graphql-transport-ws` | `graphql-ws` |
|---|---|---|
| It offers no protocol that the Node speaks | 4406 `Subprotocol not acceptable`, behind a 101 without a subprotocol (OQ-multi-protocol-51) | The same |
| It says no `connection_init` in time | 4408 `Connection initialisation timeout` | Nothing |
| It says `connection_init` again | 4429 `Too many initialisation requests` | Another `connection_ack` |
| It begins an operation before the `connection_ack` | 4401 `Unauthorized` | The operation runs |
| It begins an operation with the `id` of one that goes on | 4409 `Subscriber for <id> already exists` | The new operation takes the place of the other one, which ends as if the client had let go of it |
| It says something else that the protocol does not know | 4400 with what is wrong with the message | A `connection_error` with that, or an `error` for the `id` that the message has |

What is wrong is one of a few fixed texts, such as `the message is not strict JSON`, and never quotes the message.

### End of an operation

What ends an operation leaves its session and the others on it alone. The last column is for a service on a socket; the request of an event stream is canceled instead:

| What ends the operation | On a session | Over Server-Sent Events | To the service |
|---|---|---|---|
| Its service completes it | `complete` | The `complete` event | 1000 |
| Its service ends it with an `error` message | An `error` with the errors; for `graphql-ws` a result with them and `complete` | A `next` event with the errors, then `complete` | 1000 |
| The client lets go of it or goes | Nothing | Nothing | `complete`, then 1000 |
| A check, a Policy or a bound that refuses it | An `error` with its code | The response with its status, or for a [client of events alone](#clients-of-events-alone) a `next` event with the error of GraphQL, then `complete` | Nothing: it is not asked |
| A service that nobody reaches | An `error` with the `RZ-UP` code of the failed leg | The problem document of that code | Nothing |
| A service that does not acknowledge the connection within 5 s (target) | An `error`, `RZ-UP-003` | The problem document of `RZ-UP-003` | 4504 `Connection acknowledgement timeout` |
| A service that drops the connection, or ends it before the operation is over | An `error`, `RZ-UP-009`, or `RZ-UP-004` for a connection that it had not acknowledged | An `error` event, `RZ-UP-009`, or the problem document of `RZ-UP-004` | Its code, echoed, or 1002 or 1007 where it broke the protocol of WebSocket |
| A service that takes nothing for 30 s (target) | An `error`, `RZ-UP-009`, or `RZ-UP-003` where it did not take the operation | An `error` event, or the problem document, with the same code | 1001 |
| A service that breaks the protocol of the operation | An `error`, `RZ-RT-015` | An `error` event, `RZ-RT-015`, or for a connection that it had not acknowledged a refusal with that code, a 502 or a `next` event | 4004 with what is wrong with the message |
| An event that is no GraphQL result | An `error`, `RZ-RT-015` | An `error` event, `RZ-RT-015` | `complete`, then 1000 |
| An event over `limits.maxChunkBytes` | An `error`, `RZ-RT-013` | An `error` event, `RZ-RT-013` | 1009; `complete`, then 1000 where only what other subgraphs add takes it over |
| A result that the buffer budget has no room for | An `error`, `RZ-RT-004` | An `error` event, `RZ-RT-004` | `complete`, then 1000 |
| A Policy that fails under `failureMode: closed` | An `error` with its code | An `error` event with its code | `complete`, then 1000 |
| A Policy that ends the stream | `complete` behind the last result, or an `error` where the Policy gives a code | The `complete` event, or an `error` event with the code | `complete`, then 1000 |
| A client that takes nothing for 30 s (target) | The end of the session | The response is cut | `complete`, then 1000 |
| A retired snapshot or a Drain | The end of the session | A `retry` field of 1 to 10 s (target) and no event | `complete`, then 1000 |
| The Route `timeout` | The end of the session for a subscription, else an `error`, `RZ-UP-003` | An `error` event, `RZ-UP-009` | `complete`, then 1000 |
| The end of the grace period or the Drain deadline | The end of the session | The response is cut, `RZ-RT-014` or `RZ-RT-016` | The connection is cut |
| An internal fault | The end of the session | The response is cut, `RZ-RT-025` | The connection is cut |

- A service has 5 s (target) for its goodbye. Its `complete` goes out behind the operation, never in the middle of it. A service that did not get the operation yet has nothing to let go of, so it gets a close frame alone and no time to answer it. Where the time of the request is over while the operation is still on its way to the service, the connection is cut.
- The client learns of the end before that goodbye. Over SSE the response, whose last event it has by then, ends once the goodbye is over, since the request holds its unit until then.
- A result that has begun is whole: an operation ends between two messages or events.
- The metrics count each operation of a session once, by what became of it, and have the time that it took ([Observability](10-observability.md#ruralz-gateway-metrics)). It is completed where it has come to its end, errors of its services included, refused where no service was to get it, failed where something else has ended it since, and canceled where its client has let go of it or its session has ended.
- No access record tells of one operation of a session, and that of a subscription over SSE has the code alone. So the Node's log has a line at level `debug` for each that fails, with the Route, the Upstream and what is behind the code, such as the code with which a service closed the connection ([Process logs](10-observability.md#process-logs)). It never has words of the service, such as the reason of a close frame.

### End of a session of operations

The first of these events ends the session, and with it every operation that goes on. The service of each gets the same goodbye as where its client lets go of it, but at the end of the grace period and at the Drain deadline, which leave no time for one and cut its connection:

| What ends the session | To the client | Recorded |
|---|---|---|
| A close frame of the client | Its code, echoed | Its code, 1005 for a frame without one |
| `connection_terminate` | 1000 | 1000 |
| A [mistake of the client](#mistakes-of-a-client) | 4400, 4401, 4406, 4408, 4409 or 4429 | The same code |
| A client that breaks the protocol of WebSocket | 1002, or 1007 for data that is not what it says | The same code |
| A client that vanishes | Nothing | 1006 |
| A message of the client over `limits.maxChunkBytes` | 1009 | 1009, `RZ-RT-013` |
| A client that takes nothing for 30 s (target) | 1013 | 1013 |
| A retired snapshot or a Drain | 1001 | 1001 |
| The Route `timeout` | 1001 | 1001 |
| The end of the grace period or the Drain deadline | Nothing | 1006, `RZ-RT-014` or `RZ-RT-016` |
| An internal fault, that of one operation included | 1011 | No record; `RZ-RT-025` in the process log and the metrics |

A retired snapshot and a Drain let what is in hand pass first, for up to 5 s (target): a message of a service that the Node has read, and a query or a mutation that has begun. No other operation begins then, and no further event is read. The Route `timeout` ends the session at once.

### Depth, complexity and persisted queries

A `validation.graphql` Policy sets the limits of one Route, or from the Gateway those of every Route with a `graphql` Upstream or a supergraph. Without the Policy its defaults apply, as they do for a request that the `when` of every such Policy leaves out:

| Control | Rule | Field and default |
|---|---|---|
| Document | The bounds of [Reading a document](#reading-a-document), before any other control | None: 15,000 tokens and 200 nested levels (target) |
| Depth | Deepest selection after fragment expansion, without the fields below `__schema` and `__type` | `maxDepth`, 12 levels (target) |
| Aliases | Aliased fields per operation | `maxAliases`, 30 (target) |
| Fields | Fields per operation after fragment expansion; pass-through mode only, which has no schema to price a field by | `maxFields`, 1,000 (target) |
| Complexity | One point per field, multiplied by list-size arguments on its path, and none for the fields below `__schema` and `__type`; an unsized list counts as `defaultListSize`, 10 (target); federation mode only ([Complexity](#complexity)) | `maxComplexity`, 5,000 points (target) |
| Introspection | `false` refuses an operation that selects `__schema` or `__type`. The fields below these count toward aliases and fields like all others, but have neither depth nor complexity, so the operation with which the tools of clients read a whole schema passes the defaults. Among them, `fields`, `inputFields`, `interfaces` and `possibleTypes` nest at most two deep (target), whatever a Policy sets | `introspection`, `true` |
| Automatic persisted queries | Disposable Node-local cache of 32 MiB per Node (target) (P4); documents up to 64 KiB (target) register after authentication and checks, in federation mode once their operation has a plan, and a longer one runs without. `false` answers a hash-only request with `PersistedQueryNotSupported` | `automaticPersistedQueries`, `true` |
| Trusted documents | Only the documents of a pinned map run, by their hash or their exact text, and nothing registers | `trustedDocuments`, unset; recommended in production |
| Session bounds | The [bounds of a session](#operations-of-a-session) | `maxSessionOperations`, 20; `sessionOperationsPerSecond`, 10 (target) |
| Silence | How long a session or an event stream may be [silent toward its client](#silence-toward-a-client) | `keepAlive`, 15 s (target) |

`trustedDocuments` pins a JSON object from the lower-case hexadecimal SHA-256 of each document to the document ([Content pinned by digest](02-configuration-model.md#content-pinned-by-digest)), the map that the Relay compiler ([source](https://relay.dev/docs/guides/persisted-queries/)) and GraphQL Code Generator ([source](https://the-guild.dev/graphql/codegen/plugins/presets/preset-client)) write. Validation refuses with RZ-CFG-005 a map whose keys are not the hashes of their documents, and each document that no Route with the Policy can run or that the limits of one refuse. So one map can serve Routes to several APIs, and its Policy can stand on the Gateway. A Route with a [fixed operation](#fixed-operations) sends no document of a client, so it takes no part.

Checks run per operation in `onRequestBody`, before any Upstream call, each Policy's in its place in the Filter Chain. The Policies of `onRequestHeaders` have run by then, so a refused operation costs a token of a Rate Limit like any other request. The defaults of a Route without the Policy are checked before the first `onRequestBody` Policy, and those of a request that no Policy applied to after the last one. A Policy of the Upstream changes the request of its attempt after all checks, and none runs again: that is the word of whoever wrote the Bundle. A `cache` hit answers before the checks, which the operation of the stored answer has passed ([Response caching](09-traffic-management-and-resilience.md#response-caching)).

A refused operation gets a GraphQL error with `RZ-RT-033` in `extensions.code`: the body of a 400 before commit, an event for a [client of events alone](#clients-of-events-alone), or an `error` message on a session. A body that is not strict JSON is 400 `RZ-RT-028`. An error is one line in fixed words with its place in the document, and never quotes the request.

Two answers are no refusals: `PersistedQueryNotFound` and `PersistedQueryNotSupported` ask the client to send the document with its hash. They go out as a result with status 200 and the codes of the protocol, `PERSISTED_QUERY_NOT_FOUND` and `PERSISTED_QUERY_NOT_SUPPORTED` ([source](https://www.apollographql.com/docs/apollo-server/data/errors)), since clients compare these. A document that does not have the hash it comes with is refused with `RZ-RT-033`, and so is an unknown hash where a Route has trusted documents.

A result that Ruralz writes has the media type `application/graphql-response+json` for a client whose `Accept` names it, and `application/json` for any other ([source](https://http-spec.graphql.org/draft/)). A [client of events alone](#clients-of-events-alone) gets it in an event.

#### Complexity

An operation costs one point for each time that one of its fields can be read, `__typename`, `__schema` and `__type` included. The fields below `__schema` and `__type` cost nothing: Ruralz writes the answer to these itself, and its length has a bound of its own ([What a request becomes](#what-a-request-becomes)). A fragment costs what is in it wherever it is spread, and a field in a list counts once for each element. The size of a list is the first of these that there is:

1. The largest number in the arguments that the `slicingArguments` of the field's `@listSize` name, or in `first`, `last` and `limit` where it has none. It is written in the operation, the value of a variable, or a default.
2. The `assumedSize` of the `@listSize`.
3. `defaultListSize`, which also counts for each list in a list.

A number below 1, or null, is no size. Where the field returns an object and not a list, as for a connection, its size is that of the lists right in the object: those that `sizedFields` names, or all of them without it. Before a request is there, for a trusted document and a fixed operation at validation, a variable counts by its default.

*Figure 2: a GraphQL federated query, then a subscription whose events need a second subgraph.*

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Ruralz Gateway and Filter Chain
    participant EN as GraphQL engine over Ruralz upstream legs
    participant P as products subgraph Upstream
    participant R as reviews subgraph Upstream
    Note over C,R: federated query
    C->>GW: POST /graphql with query GetProduct
    GW->>GW: bounded read of the body prefix, match.graphql fixes the Route
    GW->>GW: onRequestHeaders, then onRequestBody on the normalized operation
    GW->>GW: check against the supergraph, depth and complexity limits
    GW->>EN: run the plan of the operation, from the cache or made now
    EN->>P: product fields, onUpstreamRequest on the products leg, one in-flight unit
    P-->>EN: product with its key, body reserved from maxBufferedBytes
    EN->>R: batched entity fetch for reviews, one in-flight unit
    R-->>EN: reviews, body reserved from maxBufferedBytes
    EN-->>GW: whole result in memory, it and the fetch bodies each within maxResponseBodyBytes
    GW-->>C: 200 with data, then onLog
    Note over C,R: subscription over graphql-transport-ws, Route chosen by host and path
    C->>GW: WebSocket upgrade with subprotocol graphql-transport-ws
    GW->>GW: onRequestHeaders, onResponse sends 101, session admitted
    C->>GW: connection_init, then subscribe ReviewAdded as operation 1
    GW->>GW: operation cap and rate, one in-flight unit, ratelimit and quota, then onRequestBody, depth and complexity
    alt operation denied or over a bound
        GW-->>C: error message for operation 1, socket stays open
    else operation admitted
        GW->>GW: plan of the subscription, from the cache or made now
        GW->>R: subscribe over WebSocket, onUpstreamRequest on the reviews leg
        loop each event, a chunk under limits.maxChunkBytes
            R-->>GW: event
            GW->>EN: run the plan with the data of the event
            EN->>P: entity fetch for product fields
            P-->>EN: fields, body reserved from maxBufferedBytes
            EN-->>GW: resolved event, whole in memory
            GW->>GW: onChunk
            GW-->>C: next message for operation 1
        end
    end
    C->>GW: complete or close
    GW->>GW: onLog when the session closes
```

### GraphQL example Bundle

`examples/graphql-bundle/` federates the `products` and `reviews` services of a shop, for its web pages and for REST clients. It serves as it is once the addresses, the certificate and the documents are the operator's.

- **Pages.** The build of the pages writes each document that they send into the map of trusted documents, so nothing else runs. A page sends the hash of its document in a `GET`, which the Response Cache can answer, or in a `POST`.
- **REST clients.** `product-rest` runs one fixed operation on the same supergraph, so one `GET` brings a product with its newest reviews.
- **Failures.** The composed schema lets the `reviews` of a product be null. While that service is down or slow, a page gets the product with an error for its reviews, and a REST client gets it with `ruralz-partial: true`.
- **Retries.** The supergraph has no mutation, so a Node sends every request to a subgraph again after a `reset` error or a 503, as it [repeats](09-traffic-management-and-resilience.md#retries) each GraphQL query by default.

`examples/graphql-bundle/ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: https
      protocol: https
      port: 8443
      hostnames: ["api.shop.example"]
      tls:
        certificates:
          - name: api-shop
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
  admin:
    port: 9901
```

`examples/graphql-bundle/graph.yaml`, with the digest of what composition makes of the two services' schemas, `examples/graphql-bundle/graphql/shop.supergraph.graphql`:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: shop-graph
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /graphql}
  policies:
    - name: shop-pages
    - name: shop-cache                  # a GET with the hash of a document can be answered from it
    - name: page-documents
  graphql:                              # instead of upstreams
    supergraph:
      file: graphql/shop.supergraph.graphql
      digest: "sha256:50a505380a3db675bf6f639b74c94c2b74896e4dc20547f798818a041e6409ce"
    subgraphs:
      - name: products
        upstream: products
      - name: reviews
        upstream: reviews
  timeout: 5s
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: shop-pages}
spec:
  type: cors
  config:
    allowOrigins: ["https://www.shop.example"]
    allowMethods: [GET, POST]
    allowHeaders: [content-type]
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: page-documents}
spec:
  type: validation.graphql
  config:
    trustedDocuments:                   # nothing else runs, whatever a client sends
      file: graphql/documents.json
      digest: "sha256:bfaf660d1d8038db07ab18aa0c4f9bd518bbc94e408fdb80f96823e69f7cc864"
```

`examples/graphql-bundle/rest.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: product-rest
spec:
  match:
    hosts: ["api.shop.example"]
    path: {template: "/v1/products/{productId}"}
    methods: [GET]
  policies:
    - name: shop-cache
  graphql:
    supergraph:
      file: graphql/shop.supergraph.graphql
      digest: "sha256:50a505380a3db675bf6f639b74c94c2b74896e4dc20547f798818a041e6409ce"
    subgraphs:
      - name: products
        upstream: products
      - name: reviews
        upstream: reviews
    operation:                          # the client sends no GraphQL
      document: >-
        query GetProduct($id: ID!) { product(id: $id) { id name price reviews(first: 3) { stars text } } }
      variables:
        id: request.pathParams.productId
      target: product                   # the answer is the product alone
  timeout: 3s
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: shop-cache}
spec:
  type: cache
  config: {}                            # an answer is kept as long as the services of its parts allow
```

`examples/graphql-bundle/upstreams.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: products
spec:
  protocol: graphql
  endpoints:
    - address: "products.shop.svc:4001"
  timeout: 2s
---
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: reviews
spec:
  protocol: graphql
  endpoints:
    - address: "reviews.shop.svc:4002"
  timeout: 1s                           # a product without its reviews is worth more than a late one
```

`examples/graphql-bundle/graphql/documents.json`, each document under its SHA-256:

```json
{
  "ef83997d8b9d2e2f773673de8f8ea0ba87771e8de1ff260a5d595489c2b8d3c6": "query Catalog($first: Int) { products(first: $first) { id name price } }",
  "462ea7c24a1ba264dc4ce0f34326c457c0ea229dd1a6d13a621166cdc6ecaa58": "query ProductPage($id: ID!) { product(id: $id) { id name price reviews(first: 5) { stars text } } }"
}
```

`examples/graphql-bundle/.ruralzignore`, since that map is JSON in the Bundle and yet no resource:

```text
# What a Bundle pins by its digest is no configuration.
/graphql/*.json
```

## WebSocket

| Aspect | Design |
|---|---|
| Use cases | Chat, collaboration, live feeds; many clients sharing one Upstream connection (multiplexer mode) |
| Kind mapping | A Route matching the HTTP/1.1 upgrade; `Upstream.spec.protocol: websocket`; mode (direct or multiplexer) and session settings in `Upstream.spec.websocket` |
| Policy applicability | Header-Phase types run once at the upgrade, so `ratelimit` and `quota` admit sessions, and `cors` refuses the [pages of other origins](#pages-of-other-origins) that it does not allow; a `transform.request` that sets the path, the query or header fields runs there too; `cache` and whatever needs a request body are rejected; data messages run `onChunk` Plugins. The `policies` of an Upstream in multiplexer mode run once for each [shared connection](#shared-connections) |
| Limits | A message that an `onChunk` subscriber reads, and each one on a shared connection, is a chunk, at most `limits.maxChunkBytes`, close 1009 beyond; session bounded by Route `timeout`; one in-flight unit of the long-lived share per session |

coder/websocket ([source](https://github.com/coder/websocket)) answers the client's opening handshake and puts the messages of both hops together. The handshake with an Upstream is its leg's, and the frames are the Node's: it checks those of a peer before the library reads them, and writes its own. The library would hold a compressor of over 1 MB for every message it sends (hypothesis), time its close frames on the machine's clock, report a violation of the protocol and a lost connection alike, and pass on a text that is not UTF-8 or a compressed message that was cut short.

Extended CONNECT over HTTP/2 or HTTP/3 is Not planned: like any `CONNECT` it matches no Route, 404 `RZ-RT-001`. Listeners do not advertise `SETTINGS_ENABLE_CONNECT_PROTOCOL` over HTTP/2; over HTTP/3 quic-go always does ([source](https://github.com/quic-go/quic-go/blob/v0.67.0/http3/server.go)). `Upstream.spec.websocket` holds the settings of a session:

| Field | Meaning | Default |
|---|---|---|
| `mode` | `direct`: one Upstream connection per client; `multiplex`: one that all clients of a Route and Endpoint share on a Node ([Multiplexing](#multiplexing)) | `direct` |
| `claims` | The auth claims copied into the `open` envelope; `multiplex` only | None |
| `subprotocols` | The set from which the Node selects a client's subprotocol ([Shared connections](#shared-connections)); `multiplex` only. Each entry is a token ([source](https://www.rfc-editor.org/rfc/rfc9110#section-5.6.2)) other than `ruralz.mux.v1`, that of the shared connection | None |
| `writeTimeout` | How long one write to either peer may stay blocked ([Backpressure](#backpressure-and-per-message-policies)) | 30 s (target) |
| `compression` | permessage-deflate without context takeover, for a client that offers it and offered to the Upstream ([Messages and frames](#messages-and-frames)); limits count decompressed bytes | `false` |

### Session lifecycle

A session opens in these steps. Until the last one everything the client gets is an ordinary response, which the response Phases run on:

| Step | What the Node does |
|---|---|
| 1. The client's handshake | Checks it before any Phase. One that no client of the protocol sends is 400 `RZ-RT-017`: a method other than GET, content, a `Connection` without `upgrade`, or a `Sec-WebSocket-Key` that is missing, sent twice or not 16 bytes in base64. A `Sec-WebSocket-Version` other than 13, or none, is 426 `RZ-RT-030` with `Sec-WebSocket-Version: 13` ([source](https://www.rfc-editor.org/rfc/rfc6455#section-4.2)) |
| 2. Admission | Runs `onRequestHeaders`, `onRequestBody` and `onRoute`: to a `ratelimit` or `quota` the session is one request. In `onRequestBody` runs a `transform.request` that needs no body, and the Upstream gets the path, the query and the header fields that it set. Its in-flight unit then moves into the long-lived share, or the session is refused with 503 `RZ-RT-005` ([Bounded resources](03-data-plane.md#bounded-resources)) |
| 3. The dial | Runs a leg, with the balancing, retries, breaker, bulkhead, TLS settings and credentials of any other; the Upstream's `timeout` covers dial and handshake. Each attempt sends a handshake with a key of its own beside the client's other fields, the subprotocols it offers and its `Origin` among them. A 101 that does not answer that key, or that takes a subprotocol or an extension nobody offered, fails the attempt with error kind `reset` |
| 4. The answer | Runs `onUpstreamResponseHeaders` for each attempt and `onResponse` for the last. Any status but 101, from the Upstream or from a Policy, is the response to the client, and no session opens |
| 5. The 101 | Sends the client the fields those Phases left, the subprotocol the Upstream chose and, when the hop agreed on one, the extension. It commits the session |

An Upstream's connection that gets no session, since a Policy answered in its place, is closed with 1001.

### Pages of other origins

A browser may send a user's cookies and client certificate with a WebSocket handshake whatever page asks for it. No CORS preflight comes before the handshake, and the page reads the whole session whatever the 101 says. So the server has to judge the page by its `Origin`, which a browser sends with every handshake ([source](https://www.rfc-editor.org/rfc/rfc6455#section-10.2)).

A `cors` Policy that runs on the Route does so first, in `onRequestHeaders`, and by one rule for both modes and for sessions of [GraphQL operations](#subscriptions): it admits a page that a browser would let read the answer to the same `GET` over HTTP ([CORS](03-data-plane.md#cors)). That takes the page's origin in `allowOrigins`, `GET` in `allowMethods` and, for a handshake with credentials, `allowCredentials: true`. Credentials are a `Cookie` or an `Authorization` field, which counts also where a Policy takes it off, and a client certificate of the connection; a credential that the page itself sends [as a subprotocol](08-security-and-identity.md#credentials-of-a-page-that-opens-a-websocket) is none of them. A browser sends the cookies that it has for the host unasked, so a page needs `allowCredentials: true` even where nobody reads them. A page of the origin that the handshake was sent to needs none of this.

Who judges a page that no `cors` Policy has refused depends on who answers the handshake:

| Session | Who judges the page |
|---|---|
| In direct mode | The Upstream, which gets `Origin` with the client's handshake. The Node adds no rule of its own, so without a `cors` Policy every page reaches the Upstream |
| On a [shared connection](#shared-connections), or of [GraphQL operations](#subscriptions) | The Node, which answers the handshake itself: nobody behind it learns of the page |

The Node itself gives a session to three kinds of handshake:

- One without `Origin`, whose client is no page of a browser.
- One whose `Origin` is the origin that it was sent to: the same scheme, host and port, where a default port equals none.
- One of any other origin, `null` included, for which the 101 as the response Phases leave it passes the CORS check of the Fetch standard ([source](https://fetch.spec.whatwg.org/#concept-cors-check)): `Access-Control-Allow-Origin` is that origin, or `*` for a handshake without credentials. One with credentials needs the origin by name and `Access-Control-Allow-Credentials: true`.

A `cors` Policy sets these fields for each page that it admits. A `headers` Policy that sets them admits a page as well, but none that a `cors` Policy has refused.

A handshake that the `cors` Policy or the Node refuses, one with two `Origin` lines included, is 403 `RZ-RT-008`. It opens no session and no connection to the Upstream, takes no place on one, and gives its in-flight unit back.

Behind a peer in `Gateway.spec.trustedProxies` the origin that the handshake was sent to is the one the proxy reports: `proto` and `host` of the `Forwarded` element that gave `source.ip`, else the first value of `X-Forwarded-Proto` and of `X-Forwarded-Host`, else what the Node got itself. A load balancer that ends TLS therefore belongs in that list and sends one of these fields. Without them the pages of its own site, which came over `https`, are of another origin to the Node, and a `cors` Policy has to allow that one. A page can set none of these fields in a handshake.

The response Phases run once for a session. On a shared connection they run before the dial where the page is of another origin, on the 101 that it would get, and the 101 or the error that follows has the fields that they left. The subprotocol, unless a Policy changed it, is that of the Upstream which has the session in the end. They run again in one case: the breaker or the bulkhead of an Upstream in `multiplex` mode refuses the dial, and the leg goes on to an Upstream of the Route in direct mode, whose 101 is its own.

### Messages and frames

What belongs to one hop stays on it. The Node answers a peer's ping itself, passes neither pings nor pongs on, and sends no ping of its own. A close frame ends the session on both hops ([Session end](#session-end)). Each hop agrees on its extensions for itself, and permessage-deflate is the only one the Node knows; it drops every other from both handshakes.

A message without an `onChunk` subscriber goes on as it comes through a 32 KiB (target) buffer, whatever its size: a fragment never waits for the next one, nor does what a compressed one already decompresses to, and fragments of an uncompressed message that came together go on as one frame. The Node sends a message as frames of at most 32 KiB (target), so a control frame never waits for a whole message. It checks a text for UTF-8 byte by byte, so an invalid one ends the session before its last fragment came.

With `compression`, each side compresses a message without the ones before it. The Node takes the first offer of a client that it can serve and keeps to its `server_max_window_bits`; toward the Upstream it offers any window for its own messages, and an Upstream that insists on keeping a context fails the dial ([source](https://www.rfc-editor.org/rfc/rfc7692#section-7.1)). A message that goes out as one frame of under 512 bytes (target) stays uncompressed. A hop that agreed on nothing carries the same messages uncompressed, so one side of a session may be compressed and the other not.

A compressed message that a peer sends takes 48 KiB (target) from its first byte to its last to decompress it, whether a Policy reads it or not. They come from the stream share in whole increments of 32 KiB (target), and the message waits for them as a chunk waits for its bytes ([Streams and chunks](#streams-and-chunks)). A session without such a message holds none of it. For what it sends the Node has one compressor for each processor, of about 1.2 MB (hypothesis), which each piece of a message has for as long as it takes to compress it; these are not reserved.

### Session end

The first of these events ends a session in direct mode; [End of a multiplexed session](#end-of-a-multiplexed-session) has those of the other. Each peer gets a close frame, the access record a status and, for a failure, an `RZ` code:

| What ends the session | To the client | To the Upstream | Recorded |
|---|---|---|---|
| A close frame of the client | Its code, echoed | Its code and reason | Its code, 1005 for a frame without one |
| A close frame of the Upstream | Its code and reason | Its code, echoed | Its code, 1005 for a frame without one |
| A client that breaks the protocol | 1002, or 1007 for data that is not what it says | 1001 | What the client got |
| A client that vanishes | Nothing | 1001 | 1006 |
| An Upstream that breaks the protocol | 1011 | 1002 or 1007, as a client | 1011, `RZ-UP-009` |
| An Upstream that vanishes | 1011 | Nothing | 1011, `RZ-UP-009` |
| A message over `limits.maxChunkBytes` that a Policy reads | 1009 | 1009 | 1009, `RZ-RT-013` |
| A Policy that fails under `failureMode: closed` | 1011 | 1011 | 1011 with its code |
| A Policy that ends the session | 1000, or 1011 when it gives a code | The same | The same, with that code |
| A client that takes nothing for `writeTimeout` | 1013 | 1001 | 1013 |
| An Upstream that takes nothing for `writeTimeout` | 1013 | 1001 | 1013, `RZ-UP-009` |
| A retired snapshot or a Drain | 1001 | 1001 | 1001 |
| The Route `timeout` | 1001 | 1001 | 1001 |
| The end of the grace period or the Drain deadline | Nothing | Nothing | 1006, `RZ-RT-014` or `RZ-RT-016` |
| An internal fault | 1011 | 1011 | No record; `RZ-RT-025` in the process log and the metrics |

- A close frame carries 1000 to 1003, 1007 to 1014 or 3000 to 4999. One of a peer with another code, half a code or a reason that is not UTF-8 breaks the protocol, and a code of the Node's side that no frame may carry goes out as 1011 ([source](https://www.iana.org/assignments/websocket/websocket.xhtml)). Data that is not what it says is a text that is not UTF-8 or a compressed message that does not decompress.
- Both peers get their close frames at once, behind the frame that is being written: the protocol asks for an answer as soon as is practical ([source](https://www.rfc-editor.org/rfc/rfc6455#section-5.5.1)). Nothing follows a close frame, so what the other side still had on its way is dropped.
- They have 5 s (target) together to answer. The Node ends the connection of a client as soon as it answered, waits for an Upstream to end its own, since the server of a hop closes first ([source](https://www.rfc-editor.org/rfc/rfc6455#section-7.1.1)), and cuts what is left after the 5 s.
- A retired snapshot and a Drain let the messages in hand pass first, for up to 5 s (target); no other begins. The Route `timeout` ends the session at once.

### Backpressure and per-message Policies

In direct mode each direction's goroutine reads, runs `onChunk` and writes one message at a time, so a blocked write stops reads and TCP pushes back. A write of one frame that stays blocked for `writeTimeout` closes the client with 1013 and the Upstream with 1001, whichever of them takes nothing. The write itself goes on: the slow peer has the 5 s (target) of the close-frame deadline to take it and the close frame behind it, then both connections are cut. An idle direct session costs about 96 KiB (hypothesis) in buffers and stacks, without compression.

A Policy subscribed to `onChunk` reads each message whole and decompressed, text and binary alike, as a chunk of the session's reservation ([Streams and chunks](#streams-and-chunks)). A compressed message is held to `limits.maxChunkBytes` as it decompresses, so a small one that would become a huge one ends the session at the cap. Under `failureMode: closed` a failing Plugin closes both sides with 1011; under `open` the message passes (pack 8.10). A Plugin that turns a text message into bytes that are not UTF-8 closes both sides with 1011, `RZ-PLG-007`, since no frame may carry them.

### Multiplexing

The multiplexer mode keeps one Upstream connection per Route and Endpoint on a Node, which the sessions of all clients there share: each message crosses it in an envelope that names its session. `websocket.mode: multiplex` selects it; `direct`, the default, keeps one Upstream connection per client. The envelope below is fixed by this document, not configurable.

#### Shared connections

| Aspect | Rule |
|---|---|
| Endpoint | Balancing picks it for each session, by the client's request. For `least-request` the sessions on a shared connection count, not the connection. An Endpoint that left the set gets no new session |
| Dial | The first session on a Route and Endpoint opens the connection, and those that come meanwhile wait for the same dial, each within its own deadlines. It is one attempt: the breaker, the retry budget and the bulkhead admit it, and it has the timeouts, the TLS settings, the span and the metrics of any other. A failure is that of everybody who waited: each retries, or gets its 502, as after an attempt of its own. A dial whose own session gave up, since its client left or its deadline passed, goes to one of those that wait |
| Handshake | A request of the Node's own, `GET /`, which offers the subprotocol `ruralz.mux.v1` and, with `compression`, permessage-deflate. It has nothing of a client: no header field, `Origin`, credential or address. An Endpoint that answers with anything but a 101 that selects the subprotocol fails the attempt with error kind `reset`, and no client sees that answer |
| Phases | The Policies of the Upstream run once, on this handshake, without a Consumer or claims: `onUpstreamRequest` and `onUpstreamResponseHeaders`. They give it the fields and credentials that the Upstream asks for, or a path other than `/` through `transform.request` (OQ-multi-protocol-28). Those of the Gateway and the Route run for each client, at the upgrade and in `onChunk` |
| Later sessions | A session that finds the connection open sends the Upstream nothing before its 101. No breaker, retry budget or bulkhead applies, and no attempt counts in the metrics |
| A client's 101 | It holds what the Policies of the Gateway and the Route set, and no field of the Endpoint. A page of another origin gets one only where it could read it ([Pages of other origins](#pages-of-other-origins)) |
| A client's subprotocol | The first one that the client offers and `websocket.subprotocols` holds, byte for byte. `onResponse` runs on the 101 with it, so a Policy that sets `Sec-WebSocket-Protocol` or removes it has the last word; a value that the client did not offer is dropped. A browser fails a session whose offer goes unanswered ([source](https://websockets.spec.whatwg.org/#websocket-opening-handshake)). The `open` envelope tells the Upstream which one the client has |
| Cost | A connection holds one `circuitBreaker.maxConnections` slot and 32 KiB (target) of the stream share while it is open, however many sessions it has, and no in-flight unit. Where the Upstream agreed on `compression` it holds 64 KiB (target), 48 KiB of them to decompress what comes, since its reader never waits. The dial reserves as much as the connection may need before it sends anything; without room for that the sessions that wait for it get 503 `RZ-RT-004` |
| Revisions | Each snapshot has connections of its own, so the sessions of two Revisions never share one |

#### Sessions on a shared connection

A session opens in the steps of [Session lifecycle](#session-lifecycle), where a place on the shared connection stands for the dial. The Upstream learns of the client and its identity only in the `open` envelope.

The Node makes that envelope before the response Phases run, with room for the longest subprotocol that the client offers, and fills in the one that the 101 selects once they ran. Whatever goes wrong with the envelope is therefore an ordinary response to the client: 502 `RZ-RT-013` where it could be longer than [one may be](#envelope-format), and 503 `RZ-RT-004` where the buffer budget has no room for it.

| Bound | Rule |
|---|---|
| Per session | One in-flight unit, and 32 KiB (target) of the stream share from before its 101 to its end, which grows with what the session holds. The default share alone admits about 4,000 sessions per Node (hypothesis); one without room is refused with 503 `RZ-RT-004` ([Streaming](03-data-plane.md#streaming)) |
| Per message | The Node wraps a message whole, so each is a chunk of at most `limits.maxChunkBytes`, whether an `onChunk` subscriber reads it or not |
| Client to Upstream | Each session has one envelope at a time wait for the shared writer, in the order they came, and reads the client's next message once that one went out. A slow Upstream so pushes back on every client through TCP, and a client that sends without end takes one turn like any other |
| Upstream to client | The shared reader never pauses. What a client did not take yet waits in its session's queue, and the memory that it takes there is reserved while it does, in 32 KiB (target) increments: the bytes of each message, past 32 KiB in whole pages of 8 KiB, and a record of 48 bytes. The message that the Node is writing to the client does not count, since the client may have all of it already. Behind it the queue takes one of any length, and more while those that wait, with 64 bytes (target) for each, fit in `limits.maxChunkBytes`. A client too far behind loses its session, and no other client waits for it |
| Writes | One to a client that stays blocked for `writeTimeout` ends its session; one to the Upstream ends the shared connection |

#### Envelope format

Each envelope is one JSON object in one text message on the shared connection, which either side may send in fragments; nothing crosses it unwrapped.

| Field | In | Content |
|---|---|---|
| `type` | All | `open`, `message` or `close` |
| `session` | All | A ULID the Node assigns at the upgrade, unique across Nodes and never reused |
| `route`, `consumer`, `claims`, `path` | `open` | The Route name; the Consumer name, or null; an object with the auth claims that `websocket.claims` names and the client has, none by default; the path and query of the request as the request Phases left them |
| `subprotocol` | `open` | The subprotocol that the client's 101 selects, spelled as the client offers it, or null |
| `data` | `message` | The client or Upstream message: one of text as a JSON string, a binary one base64-encoded |
| `binary` | `message` | `true` when `data` is base64; omitted for text |
| `code`, `reason` | `close` | A WebSocket close code and a reason, truncated to fit a close frame |

```text
{"type": "open", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "route": "chat-ws", "consumer": "partner-app", "claims": {"sub": "user-42"}, "path": "/v1/chat/ws?room=7", "subprotocol": "chat.v2"}
{"type": "message", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "data": "hello"}
{"type": "message", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "data": "AAEC/w==", "binary": true}
{"type": "close", "session": "01K5ZQ8M2V3T9B7C4D6E8F0G1H", "code": 1000, "reason": ""}
```

- Order: the Node sends `open` before a session's first `message` and `close` last. Only the Node opens sessions. An envelope and a `close` may cross on the way, so either side drops a `message` or `close` for a session that is unknown to it or over.
- Members: the Node takes them in any order, each once, and no others: one that is misspelled would else go unnoticed. An Upstream may send `binary` as `false` and leave out `reason`. Base64 has the standard alphabet, padding and no line breaks ([source](https://www.rfc-editor.org/rfc/rfc4648#section-4)). An escape of half a surrogate pair, which an Upstream writes that cuts a text by its UTF-16 units, stands for U+FFFD, as such a half does in a browser's `send` ([source](https://websockets.spec.whatwg.org/#dom-websocket-send)).
- Size: `limits.maxChunkBytes` applies to the decoded payload in each direction. An envelope is at most six times the cap plus 32 KiB long, rounded up to a multiple of 8 KiB, so 6,176 KiB by default (target) and never over 2 GiB: a JSON string takes up to six bytes for one of its text, as in `\u0001`, and a serializer that writes ASCII alone escapes every other character. Base64 takes a third more than its payload, so it fits unless a serializer escapes most of it. This is the read limit of the shared connection and the longest envelope the Node sends, so an Upstream sets its own read limit no lower: a lower one lets the message of one client end the connection under every session. What the Node holds of an envelope is reserved while it does, in 32 KiB (target) increments, so a short one costs what it needs: an array that doubles from 4 KiB until the text fits, and while the text moves to the next one, both of them.
- Long envelopes: one over the read limit ends the session it names, and no other, as a payload over the cap does; for a session that is unknown or over it is dropped. The Node reads it to its end, however many frames it has, keeps nothing more of it, and finds `session` wherever it stands, behind `data` too.
- Protocol errors: a message that is binary or not a valid envelope, or an Upstream `open`, ends the shared connection with 1002, whose reason says which rule was broken and nothing of what came. An envelope over the read limit is one only when it cannot be the `message` of a session, as far as that can be told without its strings: no JSON object, no `session` or two, or another `type`.

#### End of a multiplexed session

The first of these events ends a session. The client gets a close frame as in [direct mode](#session-end), the Upstream a `close` envelope with a code and, where the Node ends the session with an `RZ` code, that code as the `reason`:

| What ends the session | To the client | `close` envelope | Recorded |
|---|---|---|---|
| A close frame of the client | Its code, echoed | Its code and reason, 1005 for a frame without a code | Its code, 1005 for a frame without one |
| A client that breaks the protocol | 1002, or 1007 for data that is not what it says | The same code | The same code |
| A client that vanishes | Nothing | 1006 | 1006 |
| A `close` envelope of the Upstream | Its code and reason; a frame without a code for 1005, and 1011 for a code no frame may carry, such as 1006 and 1015 | None | What the client got |
| A message over `limits.maxChunkBytes`, or an envelope over the read limit | 1009 | 1009, `RZ-RT-013` | 1009, `RZ-RT-013` |
| More messages than the client's queue takes | 1013 | 1013, `RZ-RT-013` | 1013, `RZ-RT-013` |
| An Upstream message that the buffer budget has no room for | 1013 | 1013, `RZ-RT-035` | 1013, `RZ-RT-035` |
| A client that takes nothing for `writeTimeout` | 1013 | 1013, `RZ-RT-035` | 1013, `RZ-RT-035` |
| A Policy that fails under `failureMode: closed` | 1011 | 1011 with its code | 1011 with its code |
| A Policy that ends the session | 1000, or 1011 when it gives a code | The same, with that code | The same, with that code |
| A retired snapshot or a Drain | 1001 | 1001, `RZ-RT-014` or `RZ-RT-016` | 1001 |
| The Route `timeout` | 1001 | 1001 | 1001 |
| The end of the grace period or the Drain deadline | Nothing | 1006, `RZ-RT-014` or `RZ-RT-016` | 1006, `RZ-RT-014` or `RZ-RT-016` |
| An internal fault | 1011 | 1011, `RZ-RT-025` | No record; `RZ-RT-025` in the process log and the metrics |
| The end of the shared connection | 1011 | None | 1011, `RZ-UP-009`, or `RZ-RT-025` after an internal fault of the connection |

- A `close` envelope of the Upstream, its message over the cap and the end of the shared connection come behind the messages that wait for the client, which it still gets. A retired snapshot and a Drain let those pass for up to 5 s (target), as the messages in hand of a direct session. Every other end drops them.
- The `close` envelope waits for its turn as a message does and is the last of its session. A session that is over before its `open` went out leaves no trace at the Upstream.
- An Upstream message needs room in the buffer budget twice: on the shared connection for the text of its envelope, until the queue has the message, and then on its session for the message, until the client has it. Where either finds none, that session ends, and what it held is free for the others by the time its end is recorded. Without `compression` the connection has 32 KiB (target) anyway, as the session has: a plain text of 28 KiB fits in them while the session holds nothing else, and one of 56 KiB needs 32 KiB more for either. With it the connection has 16 KiB (target) for the text.

#### End of a shared connection

| What ends the connection | To the Upstream |
|---|---|
| 60 s (target) without a session | 1000 |
| The end of its snapshot, whose sessions are over by then | 1001, behind the envelopes that wait |
| A close frame of the Upstream | Its code, echoed |
| An Upstream that vanishes | Nothing |
| An Upstream that takes nothing for `writeTimeout` | 1001 |
| An Upstream that breaks the protocol of WebSocket or of the envelopes | 1002, or 1007 for data that is not what it says |
| An internal fault | 1011 |

The connections of a snapshot that is over have 1 s (target) to end and are cut then, so an Upstream that takes nothing leaves a Drain the time for its last steps. The first two events find no session on the connection. Each other one ends every session there: none of them moves to another connection, and the next session opens a new one.

The `chat` example runs in direct mode, the default.

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: chat
spec:
  protocol: websocket
  endpoints:
    - address: "chat.shop.svc:8080"
  timeout: 5s               # dial and upgrade
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: chat-ws
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /v1/chat/ws}
    methods: [GET]
  upstreams:
    - name: chat
  timeout: 1h               # bounds the whole session
```

*Figure 3: WebSocket proxying in direct mode with a per-message Plugin and backpressure from a slow client.*

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant GW as Ruralz Gateway
    participant FC as Filter Chain
    participant UP as chat Upstream, protocol websocket
    C->>GW: GET /v1/chat/ws with Upgrade websocket
    GW->>FC: onRequestHeaders, auth.jwt and ratelimit admit the session
    GW->>FC: onRoute, then onUpstreamRequest per dial attempt
    GW->>UP: dial with Upgrade websocket
    UP-->>GW: 101 Switching Protocols
    GW->>FC: onUpstreamResponseHeaders and onResponse
    GW-->>C: 101 Switching Protocols, session committed
    loop each data message, one in flight per direction
        C->>GW: message
        GW->>FC: onChunk, client to Upstream
        alt Plugin passes or failureMode is open
            GW->>UP: message
        else Plugin fails with failureMode closed
            GW-->>C: close 1011
            GW-->>UP: close 1011
        end
    end
    Note over C,UP: backpressure from a slow client
    UP->>GW: burst of messages
    GW->>FC: onChunk, Upstream to client
    GW-->>C: write blocks
    GW->>GW: stop reading from the Upstream, its TCP window fills
    alt client drains before the write deadline
        GW-->>C: message delivered, reading resumes
    else write deadline passes
        GW-->>C: close 1013
        GW-->>UP: close 1001
    end
    GW->>FC: onLog with message counts and close code
```

## Server-Sent Events

| Aspect | Design |
|---|---|
| Use cases | Notifications, LLM token streams and GraphQL subscriptions |
| Kind mapping | An ordinary HTTP Route; `Upstream.spec.protocol: http` answering `text/event-stream`, `ai` for LLM streams or `graphql` for subscriptions |
| Policy applicability | All request-Phase types; `onChunk` per event; response-body gates buffer (below) |
| Limits | An event read by an `onChunk` subscriber is a chunk, at most `limits.maxChunkBytes`; the stream ends at the Route `timeout`; each write to the client takes 30 s at most (target, [Bounded resources](03-data-plane.md#bounded-resources)); one in-flight unit of the long-lived share per response |

`http.ResponseController` provides `Flush` and write deadlines, replacing an SSE library ([source](https://pkg.go.dev/net/http#ResponseController)). SSE is known only at runtime, so validation cannot reject a response-body gate such as `transform.response`; one buffers the stream, answers 502 `RZ-UP-010`, on an AI Route `RZ-AI-013`, at `maxResponseBodyBytes` or 504 `RZ-RT-034` at the Route `timeout`, and counts `ruralz_sse_buffered_total` ([Observability](10-observability.md)). Otherwise the Node flushes after every Upstream read, parsing events only for `onChunk` subscribers. The header section goes out when the response commits, before the first event, and without the Upstream's `Content-Length`, since a Policy or the end of the stream may change the length.

A response is an event stream when its `Content-Type` names `text/event-stream`, on any of its field lines and beside any other media type. A client may read such a response as one, so no field of an Upstream, or of a proxy in front of it, takes the events past the Policies that read them.

`Last-Event-ID` is forwarded so the Upstream can resume; gateway-side replay is Not planned, since it needs a shared-state write per event. A Response Cache tees a stream up to its limit, each event as the Policies of the leg left it, and stores only one that came whole.

### Events as chunks

A chunk is an event's own bytes, from its first field line to the blank line that ends it, comments between its lines included ([source](https://html.spec.whatwg.org/multipage/server-sent-events.html)). That of a [GraphQL subscription](#subscriptions) is the result in the event alone, whose framing is the Node's. A byte order mark, comments and blank lines between two events reach no Policy and are forwarded as they arrive, so a comment that keeps a connection busy still does. What a Policy puts in an event's place gets the blank line it lacks. An event the stream ended in the middle of is a chunk too, which never gets one: its client drops an event without its blank line, and with it what replaced it.

On a Route that reads the stream whole, for a gate or as a composition step, the `onChunk` Policies of the leg see each event as the Node reads it. Those of the client chain see the events of the body that `onResponse` left as the response goes out, and those of a stream the Response Cache serves the same way.

The Node decodes no content coding, so it cannot tell the events of a coded stream apart. Every leg of a Route with an `onChunk` subscriber therefore asks for a stream in none ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)). A stream that comes coded all the same leaves each subscriber unable to decide before commit: 502 under `closed`, and passed unread under `open`.

### Early end of an event stream

A stream that ends before its Upstream ended it says so in its own words, and the response then ends as a whole one:

| Ended by | What the client gets last |
|---|---|
| A failed Upstream or the Route `timeout`, both `RZ-UP-009`; a closed Policy, with its code; an event over the cap, `RZ-RT-013` | An `error` event whose `data` is the [problem document](03-data-plane.md#error-response-format) of the code |
| A closing snapshot or the Drain, neither with a code | A `retry` field of 1 to 10 s (target) and no event, so the client connects again after it and resumes with `Last-Event-ID` |
| A Policy that ends it on purpose, without a code | The event it ended the stream behind |

An `error` event needs a place between two events. A stream that no Policy reads is forwarded as it arrives, so its Upstream can fail inside an event; the client then gets a closed connection on HTTP/1.1 or a reset on HTTP/2 and HTTP/3 instead, and never takes part of an event for all of it. A stream in a content coding has room for neither form and is cut in both cases, as every stream is that is still open when its snapshot's grace period ends (`RZ-RT-014`) or at the Drain deadline (`RZ-RT-016`).

That of a [GraphQL subscription](#end-of-an-operation) has `complete` as its last event unless something of the table ended it, and nothing to resume from: after a `retry` field its client subscribes again.

The stream of an AI Route ends in the words of its own API, whatever its framing is ([Error answers](06-ai-llm-gateway.md#error-answers)). A closing snapshot ends it with `RZ-RT-014` and without a `retry` field, since no client can resume a completion, and a Drain lets it go on until its deadline.

## Kafka, NATS JetStream and MQTT

A `kafka`, `nats` or `mqtt` Upstream is a message broker. A Node publishes a request to it as one message ([Publishing from HTTP](#publishing-from-http)), and takes messages from it as requests ([Topic ingress](#topic-ingress)). Devices also connect to a Node itself by MQTT ([MQTT listeners](#mqtt-listeners)).

| Aspect | Kafka | NATS JetStream | MQTT |
|---|---|---|---|
| Milestone | Ingress Planned (M4: Event ingress) | The same | The same |
| Use cases | HTTP to a log; topics to HTTP as async agents | The same | External brokers; devices |
| Library ([ADR-0013](../adr/0013-messaging-client-libraries.md)) | twmb/franz-go | nats.go; the Node speaks the JetStream API itself | paho.golang toward brokers; for devices [Embedded MQTT broker mode](#embedded-mqtt-broker-mode) |
| Broker | 0.11 or newer, since every record has headers | nats-server 2.9.0 or newer ([source](https://github.com/nats-io/nats.go/blob/main/jetstream/README.md)), 2.10 for an event source with several `topics` | MQTT 5 |
| `endpoints` | Bootstrap addresses | Servers of one cluster | Addresses of one broker or cluster |
| A message | Topic, key, value, headers | Subject, payload, headers | Topic, payload, user properties |
| Confirmed to the Node by | All in-sync replicas, the leader or nobody | The stream that stored it (`PubAck`), or nobody with core NATS | PUBACK at QoS 1, or nobody at QoS 0 |
| Nodes share an event source as | A consumer group | A durable pull consumer of a stream | A shared subscription of MQTT 5 |
| Policy applicability | Publish: request-Phase types except `cache`; ingress: [Routes of an event source](#routes-of-an-event-source) | Same | Same |
| Limits | [Messages without confirmation](#connections-to-brokers), `messaging.maxValueBytes`; ingress: [Limits of an event source](#limits-of-an-event-source) | Same | Same |

A broker's client balances and connects itself, so a broker Upstream takes no `loadBalancing`, `healthCheck`, `discovery`, Endpoint `weight`, `circuitBreaker.maxConnections` or `circuitBreaker.maxPendingRequests` ([Validation rules](#validation-rules)). The rest of the circuit breaker holds as elsewhere.

### Publishing from HTTP

A Route whose `upstreams` are broker Upstreams publishes each request as one message. Its body is always a gate within `limits.maxRequestBodyBytes`, since a message is written whole.

| Part of the message | Comes from |
|---|---|
| Topic or subject | `messaging.topic`, or for each request `messaging.topicExpression` |
| Value | The request body as the last request Phase left it, in the content coding that it came in. A request without content gives a value of no bytes, never the null of Kafka |
| Key | `messaging.key`, for Kafka alone. An empty result gives a record without a key, which goes to any partition |
| Headers | `messaging.headers`, the message ID and the W3C trace context |

Nothing else that the client sent goes along: a header field or a query parameter is in the message only where an expression names it.

The expressions are evaluated once for a leg, in its first attempt, over the request as the `onUpstreamRequest` Policies of that attempt left it. Every attempt sends the same message. An expression that fails, or whose result the message cannot take, is 502 `RZ-RT-015` before anything is sent:

- **Topic.** For Kafka 1 to 249 ASCII letters, digits, `.`, `_` and `-`, but not `.` or `..` alone. For NATS at most 2,048 bytes (target) of tokens between dots, none of them empty, without white space, control characters, `*` and `>`. For MQTT 1 to 65,535 bytes of UTF-8 without `+`, `#`, control characters and noncharacters. A `messaging.topic` that breaks this rule is RZ-CFG-005.
- **Names of the broker.** A computed topic must not begin with `$`, since `$JS`, `$SYS` and `$share` are how clients control a broker. A `messaging.topic` may.
- **Other text.** The value of a header and the message ID hold no CR, LF or U+0000, and for MQTT they keep the rule of its topics, but for `+` and `#`.

One connection carries the messages of many requests, and a broker may end it at a text that it cannot read, so the Node sends none.

What a client sends can open further levels in a computed topic: with `'"devices/" + request.pathParams.id'` an `id` of `7%2Fconfig` publishes to `devices/7/config`. An `authz.cel` Policy such as `request.pathParams.id.matches("^[a-z0-9-]+$")` on the Route SHOULD check it first.

*The value in an expression.* `request.body` is the JSON of the value, so that an event can give its key itself: `key: string(request.body.orderId)`. A member has whatever type it came with. `string` makes text of a number, and without it a result that is no text fails.

- **Null.** As for a [`transform.request`](03-data-plane.md#transform-policies) Policy of the Upstream, it is null for a value without bytes, in a content coding or without a JSON media type.
- **Missing members.** An expression that reads a member which the value does not have fails, and null has none. A `validation.json-schema` Policy on the Route that requires the member refuses such a value first, with 400 `RZ-RT-009`. Where a message without the member is right, the expression says what it gives then, as `'request.body != null && "orderId" in request.body ? string(request.body.orderId) : ""'` gives no key.
- **Strict JSON.** A Route whose Upstream reads `request.body` refuses a client's body that says it is JSON and is not [strict JSON](03-data-plane.md#transform-policies) with 400 `RZ-RT-028`, before any Policy. Over such a body that a Policy wrote, the expression fails.
- **Memory.** The Node decodes the value only where an expression reads it, and then once for all of them, within the [limit of decoded values](02-configuration-model.md#body-buffering-and-limits). The values are part of `limits.maxBufferedBytes` until the texts of the message are written.

*Answers.* The problem document of a refusal says in fixed words what was wrong; the broker's own words stand in the process log alone.

| What happens | The client gets |
|---|---|
| The broker confirmed the message as `messaging.acks` asks | 202 without a body, with what `headers` Policies add |
| The value is larger than `messaging.maxValueBytes`, or has more JSON values than an expression may read | 413 `RZ-RT-003` |
| The Node has no room for the JSON values that an expression reads | 503 `RZ-RT-004` |
| 1,024 messages for this Upstream (target) wait on the Node for their confirmation | 503 `RZ-UP-012`, at once |
| No connection to a broker within `connectTimeout` | 502 `RZ-UP-001`, or `RZ-UP-002` where TLS fails |
| The connection ends before the confirmation comes | 502 `RZ-UP-004` |
| No confirmation in time | 504 `RZ-UP-003`. The broker may still have the message |
| The broker refuses the message or the sign-in of the Node | 502 `RZ-UP-013` |
| Retries ran and the last one got no answer | 502 `RZ-UP-007` |
| The circuit breaker is open | 503 `RZ-UP-005` |

A broker refuses a message **for good** where the same message cannot succeed later: an unknown topic, no stream for the subject or another one than `messaging.stream`, no permission, too large, a broker without the QoS or the retained messages it was asked for. Such a refusal is the answer of a broker that works, so it is never retried and no failure for the circuit breaker. A refusal **for now**, such as too few in-sync replicas or a quota, and a refused sign-in end the attempt with the error kind `refused`, which `retryOn` and `failureWhen` read. Nodes never create a topic or a stream.

A NATS server never says that no stream takes a subject, only that nobody listens there, which is so as well while its stream elects a leader. The Node sends such a message twice more, 250 ms apart (target), before it takes the message for refused: for good, or for now during the first minute (target) where a stream took this subject before.

### Attempts and duplicates

| | Kafka, `acks: all` | Kafka, `acks: leader` or `none` | NATS and MQTT |
|---|---|---|---|
| Who repeats | The Kafka client of the Node, a batch at a time | The same | The Node, as for any other Upstream |
| `retries.attempts` | Bounds the repeats of each message | The same | Bounds the retries of the leg |
| `retries.perTryTimeout` | The time a broker has for one produce request | The same | The time of one attempt |
| `retries.retryOn` | RZ-CFG-005 | RZ-CFG-005 | By default `connect`, `reset`, `timeout` and `refused` errors |
| `retries.backoff` and `retries.budget` | RZ-CFG-005 with another value than the default, since the client repeats at a pace of its own, 100 ms to 1 s apart (target) | The same | As for any other Upstream ([Retries](09-traffic-management-and-resilience.md#retries)) |
| `retries.hedgeDelay` | RZ-CFG-005, since a [hedge](09-traffic-management-and-resilience.md#hedging) could publish the message twice | The same | The same |
| `onUpstreamRequest` | Once | Once | In every attempt |
| Duplicates by repeats | None: the producer is idempotent | Possible | JetStream drops the second message by its ID; elsewhere the consumer has to |
| Order of one key | Kept | Kept unless a repeat duplicates | None promised |

A message ID says which messages are the same one. It is the result of `messaging.messageId`, or without one, or where that gives an empty string, the trace ID and the span ID of the request joined with `-`: two requests of one trace differ, and all attempts of one request agree. It goes out as `Nats-Msg-Id`, by which a stream drops the second of two messages within its duplicate window ([source](https://docs.nats.io/nats-concepts/jetstream/streams)), as the record header `ruralz-message-id` of Kafka and as the user property of that name in MQTT 5.

A client that got a 502 or a 504 and sends its request again publishes a second message. Where `messageId` takes an ID that the client sends, as in `'"idempotency-key" in request.headers ? request.headers["idempotency-key"] : ""'`, both have one, so the stream or the consumer can tell. A stream has one such window for all its publishers, so a client that may choose any ID can have the message of another one dropped: `consumer.name + ":"` before it keeps them apart. On a Route that passes the messages of an [event source](#topic-ingress) on to a broker, `messageId: request.headers["ruralz-message-id"]` keeps the ID of a message that is tried twice.

A Kafka message uses up no repeat while its partition has no leader or gets another one. It waits for the leader up to `connectTimeout`, and then it is refused for now. With `acks: all` a message that the old leader may have stored goes to the next one as it is, even where any partition would do for it, so that no other partition gets it a second time.

The answer never waits for a client beyond the deadline of the leg. A record that a Kafka broker may have cannot be taken back, so it stays in its batch until the broker has answered, or until nobody waits for a message of that batch any more and the request under way has ended, which takes `retries.perTryTimeout` at most (30 s without one, target) and no longer than the leg may. Its bytes stay reserved in `limits.maxBufferedBytes` until then.

### Message options

A field with a value other than its default that the protocol has no use for is RZ-CFG-005.

| `messaging` field | Default | Kafka | NATS | MQTT |
|---|---|---|---|---|
| `topic`, `topicExpression` | Exactly one where a Route publishes to the Upstream or it takes dead letters, at most one elsewhere | Topic | Subject | Topic name |
| `key` | None | Record key | No use | No use |
| `headers`, at most 64 | None | Record headers | Message headers | User properties; `content-type` becomes the Content Type property |
| `messageId` | Trace ID and span ID | `ruralz-message-id` | `Nats-Msg-Id` | `ruralz-message-id` |
| `acks: all` | The default | All in-sync replicas | The stream's `PubAck` | QoS 1 |
| `acks: leader` | | The leader of the partition | No use | No use |
| `acks: none` | | None | Core NATS, without a stream | QoS 0 |
| `maxValueBytes` | 1Mi | The broker's own limit is `max.message.bytes` | `max_payload` | Maximum Packet Size |
| `compression` | `none` | Codec of a batch: `gzip`, `snappy`, `lz4`, `zstd` | No use | No use |
| `partitioner` | `key-hash` | `key-hash` gives a key the partition that Kafka's own clients give it, and spreads records without one batch by batch; `round-robin` takes the partitions in turn, whatever the key | No use | No use |
| `stream` | None | No use | The stream that has to store the message, else it is refused; not beside `acks: none`, which tells of no refusal | No use |
| `retain` | `false` | No use | No use | The Retain flag |

`topicExpression`, `key`, `messageId` and each value of `headers` are CEL over the request, [with its body](#publishing-from-http).

With `acks: none` a 202 says that the message was sent, and nothing of what became of it.

An entry of `headers` is named by an RFC 9110 token of at most 256 bytes. Two that differ only in case, and the names that the Node writes itself, `traceparent`, `tracestate`, `ruralz-message-id`, `Nats-Msg-Id` and `Nats-Expected-Stream` in any case, are RZ-CFG-005. The media type of the value is one of the headers, for example `content-type: '"application/json"'`.

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: orders-events
spec:
  protocol: kafka
  endpoints:                              # bootstrap addresses
    - address: "kafka-0.shop.svc:9093"
    - address: "kafka-1.shop.svc:9093"
  tls:
    caCertificate: {secretRef: {provider: file, name: /etc/ruralz/ca/ca.crt}}
  messaging:
    topic: orders.created
    key: "request.pathParams.orderId"     # one order keeps one partition
    headers:
      content-type: '"application/json"'
      partner: "consumer.name"
    compression: zstd
    credentials:
      basic:
        username: ruralz
        password: {secretRef: {provider: file, name: /etc/ruralz/kafka/password}}
        mechanism: scram-sha-512
  retries: {attempts: 2, perTryTimeout: 1s}
  timeout: 2s
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: orders-created
spec:
  match:
    hosts: ["api.shop.example"]
    path: {template: "/v1/orders/{orderId}/events"}
    methods: [POST]
  policies:
    - name: apikey-partner
  upstreams:
    - name: orders-events
  timeout: 3s
```

### Signing in to brokers

The client certificate of the Upstream's `tls` is one way to sign in. `messaging.credentials` adds exactly one of these, beside the certificate or without it:

| `credentials` | Protocols | How the Node signs in |
|---|---|---|
| `basic` | All | User name and password: SASL for Kafka, by the `mechanism` `plain`, `scram-sha-256` or `scram-sha-512`, which is required there and RZ-CFG-005 elsewhere; the CONNECT of NATS and MQTT |
| `oauth2` | `kafka` | SASL OAUTHBEARER with an access token, obtained and refreshed by the fields and rules of [`auth.upstream-oauth2`](08-security-and-identity.md#upstream-authentication), and with the SASL `extensions` that stand beside these fields |
| `sigv4` | `kafka` | SASL AWS_MSK_IAM of Amazon MSK, with the credential sources of [`auth.upstream-sigv4`](08-security-and-identity.md#upstream-authentication) |
| `token` | `nats` | The token of the server |
| `nkey` | `nats` | The seed of an NKey signs the server's challenge and never leaves the Node |
| `jwt` | `nats` | A credentials file: the JWT of a user and the seed of its NKey |

- **Cleartext.** Credentials beside an Upstream without `tls` are RZ-CFG-037, unless every Endpoint is a loopback address: one in 127.0.0.0/8, its IPv4-mapped form included, `::1`, or the name `localhost`. For such an Upstream the Node connects to loopback addresses only, judged by the address that a name resolves to, also where a broker tells it another one, as a Kafka broker that announces its host name does. Any other connection fails with error kind `connect` before a byte is sent, and the process log says why.
- **Other brokers of the cluster.** Kafka and NATS tell a Node the addresses of further brokers, and it connects to those with the same settings and credentials. Under TLS each has to show a certificate for its own name, or for `tls.sni` where that is set. Without TLS the Node gives its credentials to none of the servers that NATS tells, but for those on a loopback address, and with TLS it believes no address that a server told before TLS began.
- **Secrets.** A password goes without the line end that a file often has after it, and a token or the seed of an NKey without the white space around it. A credentials file is taken as it is.
- **Extensions.** `oauth2.extensions` is a map of SASL extensions, which tell a broker more than the access token does ([source](https://cwiki.apache.org/confluence/display/KAFKA/KIP-342%3A+Add+support+for+Custom+SASL+extensions+in+OAuthBearer+authentication)). Confluent Cloud reads two: `logicalCluster`, the ID of the Kafka cluster, and `identityPoolId`, the ID of an identity pool, or of several with commas between them ([source](https://docs.confluent.io/cloud/current/security/authenticate/workload-identities/identity-providers/oauth/identity-pools.html)). The Node sends them in the order of their names at each sign-in, also where the broker asks for another one on an open connection ([source](https://cwiki.apache.org/confluence/display/KAFKA/KIP-368%3A+Allow+SASL+Connections+to+Periodically+Re-Authenticate)).
- **What an extension can be.** An Upstream has at most 16 (target). A name is letters of the alphabet other than `auth`, which stands for the token, and a value has 1 to 1,024 bytes (target) of printable ASCII, tab, CR and LF ([source](https://www.rfc-editor.org/rfc/rfc7628#section-3.1)) ([source](https://github.com/apache/kafka/blob/4.4.0/clients/src/main/java/org/apache/kafka/common/security/oauthbearer/internals/OAuthBearerClientInitialResponse.java)). Anything else is RZ-CFG-005. Extensions are no secrets: they stand in the Bundle as they are and take no `secretRef`, and the Node writes their values neither to the process log nor to a metric or `/debug/upstreams`.
- **Rotation.** A new value of a secret, those of `tls` too, opens a new connection beside the old one. It takes the messages once it is signed in or the old one is lost, and the old one ends once its messages are confirmed. So a value that the broker does not know yet costs no message. A further value replaces one that is still trying.
- **Refusals.** A refused sign-in is tried again from 1 s to 60 s apart (target), so a wrong password locks no account at the pace of the requests. An MQTT broker without MQTT 5, and a NATS server where the Node may not subscribe to the answers that it waits for, count as brokers that refuse it.
- **Permissions.** The user of a Node needs those of this table to publish, and no others:

| Protocol | On the topics or subjects of the messages | Elsewhere |
|---|---|---|
| `kafka` | `Write`, which includes `Describe` | None from Kafka 2.8 on. An older broker asks for `IdempotentWrite` on the Cluster with `acks: all` |
| `nats` | Publish | With `acks: all`, subscribe to `_INBOX.ruralz.>`, where the confirmations come |
| `mqtt` | Write, and with `messaging.retain` the right to retain, where the broker has one of its own | None: the Node reads no topic and subscribes to none |

In Kafka the user of a client certificate is its whole subject, such as `User:CN=node-1,O=Example`, unless `ssl.principal.mapping.rules` of the broker change it.

To read an [event source](#topic-ingress) with the `group` G, and the `stream` S for NATS, the user of a Node needs these, and no others:

| Protocol | For | Permission |
|---|---|---|
| `kafka` | Being in the group and keeping its positions | `Read` on the Group G |
| `kafka` | Finding the topics and getting their records | `Read` on each topic |
| `nats` | Asking what the durable consumer is, and for messages | Publish to `$JS.API.CONSUMER.INFO.S.G` and `$JS.API.CONSUMER.MSG.NEXT.S.G` |
| `nats` | Saying what became of a message | Publish to `$JS.ACK.S.G.>`; where the server has the feature flag `js_ack_fc_v2` ([source](https://github.com/nats-io/nats-server/blob/v2.15.4/server/feature_flags.go)), to `$JS.ACK.*.*.S.G.>` as well |
| `nats` | Getting messages and answers | Subscribe to `_INBOX.ruralz.>` |
| `nats` | Creating the durable consumer, only where the stream has none | Publish to `$JS.API.CONSUMER.CREATE.S.G.<subject>` for one entry in `topics`, else to `$JS.API.CONSUMER.CREATE.S.G` |
| `mqtt` | Joining the group | Subscribe, and unsubscribe where the broker has a right of its own for that, to each topic filter, or to `$share/G/<topic filter>` where the broker checks the filter as the Node sends it |
| `mqtt` | Getting the messages | Read the topics |

In Kafka `Read` includes `Describe`. A Kafka or NATS source without a permission that it needs does not run, and the process log names the topic or the subject, or says that it is the group. Mosquitto checks subscriptions only with its dynamic security plugin, which sees each filter with `$share/G/` before it ([source](https://github.com/eclipse-mosquitto/mosquitto/issues/3785)). With an ACL file it refuses none ([source](https://github.com/eclipse-mosquitto/mosquitto/issues/3772)). A source that may not read a topic then gets nothing and never hears why, and every client that signs in can join a group by its name, so that the messages which the broker picks it for are lost.

`auth.upstream-oauth2` and `auth.upstream-sigv4` Policies sign HTTP requests, so on a broker Upstream they are RZ-CFG-064.

### Connections to brokers

A Node has one client for each broker Upstream that something publishes to, whatever Routes that are. One that only event sources read needs none here, with a topic or without, and never reports `broker_unreachable`. The Node opens the client when it compiles a Revision, so settings that no client takes fail the activation, and the client can be connected by the time the Revision serves. Each [event source](#topic-ingress) has a client of its own, for which the rules below on Client IDs and on a broker that is gone, leaves or names another one hold as well.

The client connects in the background and stays connected: a broker that is away fails no activation, and the Node tries again from 250 ms to 30 s apart with jitter (target) while the Upstream reports `broker_unreachable` in `ruralz_upstream_degraded_info`. A request that finds no connection waits for one up to `connectTimeout`.

- **Hot Reload.** A client goes on over Hot Reloads as long as the addresses, `tls`, `credentials`, producer settings and timeouts of its Upstream stay the same. Else the new client takes the new messages, and the old one ends once its messages are confirmed, at the latest with the grace period of its snapshot. A Revision that never activates closes the clients that it alone has.
- **Drain.** The clients close after the last request has ended, each as soon as its messages are confirmed, and the Node waits no longer for them than for its last requests ([Drain timeline](../operations/02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults)).
- **Buffer.** Messages wait for no batch: each broker of a Kafka cluster has one request at a time, and records that come meanwhile go out together with the next one. At most 1,024 messages of an Upstream (target) wait for their confirmation on a Node, whatever snapshot or client they belong to, each within `limits.maxBufferedBytes`. The next one is refused without waiting, so a broker that stopped answering holds no more of the Node than that.
- **Nothing outlives a request.** While a Node is not connected it queues nothing for later, so a client that got an error knows that its message does not follow after all, but for the Kafka record above. An MQTT session begins and ends with its connection and has no Will, so a broker keeps nothing for a Node that is gone.
- **What a broker allows.** An MQTT broker says how many messages may wait for their PUBACK (Receive Maximum). The Node has no more of them under way, and the next ones wait for a place within their deadline. A message that is over the Maximum Packet Size of the broker or the `max_payload` of a NATS server, or that needs a QoS or a retained message that the broker does not have, is refused for good without being sent.
- **A broker that is gone.** The Node pings a NATS server and an MQTT broker every 15 s (target), and ends the connection when nothing at all comes for 15 s after a ping. Where the Server Keep Alive of an MQTT broker is below 30 s, both times are half of it.
- **A Kafka cluster.** The Node is connected to it while one of its brokers answers, and asks one every 10 s (target) which brokers there are. A broker that is away alone raises no `broker_unreachable` and holds back only the messages for the partitions that it leads: one that any partition will do for goes to another broker, and one with a key follows as soon as another broker leads its partition. A cluster that refuses connections is away at once, and one that says nothing at all after 15 s (target) and the time of the connections that the Node then tries.
- **Bounds toward Kafka.** A request has up to 1 MiB of records or one larger record, and an answer up to 32 MiB, but for the records that an event source [fetches](#reading-a-kafka-topic). A sign-in has 10 s, and a question about the cluster 5 s. The Node remembers 1,000 topics, and 1,000 names that no topic has, for 5 minutes after the last message, and a topic that a broker refused for good is refused without a request for the next 5 s (all target).
- **A broker that leaves.** A NATS server says so some time before it closes its connections (lame duck mode). The Node then connects to another one, sends the next messages there, and leaves the first after the last message that is under way at it, so none fails. An MQTT broker says so (reason code 0x8B) and closes at once: the Node goes to the next Endpoint without a pause, and the messages under way end with a `reset` error. An event source asks the other NATS server for messages meanwhile and confirms there what it has, and it subscribes at the next Endpoint of an MQTT broker.
- **A broker that names another one.** An MQTT broker can tell a client to use another server (0x9C, 0x9D). The Node does not follow, since it connects to the Endpoints of the Upstream alone; the process log says which server the broker named.
- **What a broker sends.** A client that publishes gets little more than confirmations, so the Node takes no line and no message of a NATS server and no packet of an MQTT broker over 64 KiB (target) there, and ends a connection that brings one. An event source takes a NATS message of 64 MiB, the most that a server can be told to take ([source](https://docs.nats.io/running-a-nats-service/configuration)), with 64 KiB for what the server adds (target), and [reads past](#reading-an-mqtt-broker) an MQTT one that is too large. The Node keeps the addresses of 64 servers (target) that a NATS cluster tells.
- **Client IDs.** To an MQTT broker every connection has an ID of its own, `ruralz-<node.id>-<random>`, since a broker ends the older of two connections with one ID, and a Node may have two at a time: for two Upstreams, over a Hot Reload or a rotation, or from both processes of a Zero-Downtime Upgrade. It has 47 characters: a broker that takes only shorter ones refuses the sign-in, and one that assigns an ID itself may do so. To NATS a connection is called `ruralz-<node.id>`, and to Kafka `client.id` is `ruralz` on every Node, so that one quota can hold for all of them.
- **Process log.** One line tells each change of the connection. Refused messages have one a minute at most for each Upstream and reason (target), and so have [faults](03-data-plane.md#faults) of the client for each type, with how many it stands for. Only these lines hold the broker's own words, cut to 256 bytes (target) and without control characters.

### Topic ingress

In the async-agent direction, Planned (M4: Event ingress), Nodes consume messages and call Upstreams. `Gateway.spec.eventSources` says what they consume, and a Route takes from the sources that its `eventSources` names, the topics that its `match.topic` matches:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: main
spec:
  listeners:
    - {name: http, protocol: http, port: 8080}
  eventSources:
    - name: orders
      upstream: orders-events             # addresses, tls and credentials
      topics: [orders.created, orders.cancelled]
      group: ruralz-orders
      onPoison: {action: dead-letter, upstream: orders-rejected}
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: order-webhooks
spec:
  match: {topic: "orders.{event}"}
  eventSources: [orders]
  policies:
    - name: order-webhook-path            # transform.request: path "/hooks/" + request.pathParams.event
  upstreams:
    - name: partner-webhook
  timeout: 10s
```

| Field of an event source | Meaning | Default |
|---|---|---|
| `upstream` | The broker Upstream whose Endpoints, `tls` and `messaging.credentials` the Node connects with | Required |
| `topics` | Kafka: topics by name. NATS: subjects, `*` and `>` included. MQTT: topic filters, `+` and `#` included | Required |
| `group` | The consumer group, the durable consumer, or the name of the shared subscription. All Nodes with one group share its messages, those of another Cluster too | Required |
| `stream` | The JetStream stream that holds the subjects | Required for `nats` |
| `start` | Where a group without a position begins: `latest` or `earliest`. A partition that a topic gets later is read from its first record | `latest`; not for `mqtt` |
| `maxInFlight` | Messages that one Node works on at a time; of Kafka it is one for each partition | 1; not for `kafka` |
| `maxFetchBytes` | Bytes of all records that a Node has of the source, at work and before that, as they came and decompressed ([Reading a Kafka topic](#reading-a-kafka-topic)) | 16Mi; `kafka` alone |
| `attempts` | How often a message is tried before it is poison | 5 |
| `onPoison` | What becomes of a message that can never succeed: `pause`, `dead-letter` or `skip` | `pause` |

A Gateway that only reads topics needs no `listeners`, and its Routes are then all for messages. A source of NATS or MQTT has at most 1,000 `topics` (target), since one with a wildcard stands for many. Two sources of a Gateway never share their messages, which would go to either of them as the broker sees fit: two with one `group` that read the same topic or topic filter at one broker, or the same `stream`, are RZ-CFG-005. They read one broker where their Upstreams have an Endpoint in common, also through a third Upstream, and sign in with the same credentials and the same client certificate.

Delivery is at least once. A message is confirmed to the broker only after its request succeeded, and one whose Node is lost comes again on another, which for MQTT [depends on the broker](#reading-an-mqtt-broker). The Upstream can tell by `ruralz-message-id`.

A Route with `match.topic` can be tested without a broker. `ruralz test run --bundle` launches a `ruralzd` whose event sources connect to none, and a [message case](../reference/01-cli-and-api-surface.md#message-cases) hands one of them a message and checks what becomes of it.

#### A message as a request

Each message is a request of its own on the Route, the exception to principle P7 that [ADR-0020](../adr/0020-per-message-routing.md) records:

| Part of the request | Comes from |
|---|---|
| Method and path | `POST /<topic>`: the levels of an MQTT topic are the segments, and the topic of Kafka or the subject of NATS is one segment, each percent-encoded. A topic that no path can have, with a level `.` or `..`, a backslash or a control character, is `RZ-RT-017` |
| Body | The value. A record without a value has an empty body, as one whose value has no bytes, and `ruralz-message-null` tells the two apart |
| Header fields | The headers or user properties of the message, but for those that HTTP cannot carry, hop-by-hop fields, `Host`, `Content-Length`, `Transfer-Encoding`, `Forwarded`, `X-Forwarded-*` and the fields below, which the Node alone writes. The Content Type property of MQTT 5 is `Content-Type`, in the place of a user property of that name |
| `ruralz-topic` | The topic or subject, where HTTP can carry it |
| `ruralz-message-id` | The ID that the publisher gave in `Nats-Msg-Id` or `ruralz-message-id`, where HTTP can carry it, else the position: `<topic>/<partition>/<offset>` or `<stream>/<sequence>`. A message of MQTT without one has none |
| `ruralz-message-key` | The key of a Kafka record, where HTTP can carry it |
| `ruralz-message-null` | `true` for a Kafka record without a value, by which a compacted topic deletes its key. No other message has the field |
| `ruralz-message-time` | The time that Kafka or JetStream has for the message, in RFC 3339 |
| `ruralz-client-id` | The Client Identifier of the [device](#mqtt-listeners) that sent the message, where HTTP can carry it. No message of an event source has the field |

In CEL, `request.method` is `POST`, `request.scheme` the protocol, `request.host` empty and `request.pathParams` the levels that `match.topic` names. `consumer` and `auth` are null and `source.ip` is empty. The trace context of the message goes on in the request. Whoever may write to the topic decides on the headers, as a client decides on its own, so a `headers` Policy removes what the Upstream must not take from there.

**Who writes these fields.** The Node alone writes those whose names begin with `ruralz-` in this table. It takes them out of the headers of a message, and out of the header section and the trailer section of every request that is no message, before a Route is chosen: in any letter case, and with `_` in the place of `-` too, since some services read the two alike. So whoever reads one, be it an expression, a Policy or the Upstream, reads what the Node says or what a Policy of the Bundle has set. The same holds for a Node behind another one, which cannot tell the fields of the first one from those of a client. Where a service behind the second Node needs one, a `headers` Policy on the first Node hands it on under a name of its own.

An attempt runs the whole Route, on the snapshot that is current when it starts, and holds one in-flight unit. `limits.maxRequestBodyBytes`, `limits.maxRequestHeaderBytes` and the Route `timeout` hold as for a client's request:

- **Headers first.** The path and all header fields, those of the Node included, count as [those of a client](03-data-plane.md#listeners-and-protocols) do, 256 field lines included, before the Router, a Policy or an expression reads the message. More is `RZ-RT-002`. What the access log then tells or asks of the message is no more than of a client's request: 256 KiB and 500 values of it.
- **The answer** goes to nobody. The Node reads its body to the end and drops it, that of an event stream too, so that the connection to the Upstream can be used again. An answer that breaks off, or does not end within the `timeout` of the Route, is a failed attempt whatever its status is.
- **No status.** An attempt that is cut off from outside, as when its broker takes the message back, has no answer, whatever the Node would have said.

#### Routes of an event source

`match.topic` is compared level by level: the levels of MQTT are separated by `/`, those of Kafka and NATS by `.`. `{name}` takes one level that is not empty, `{name...}` at the end takes one or more, and any other text is compared byte by byte. A name is that of a path template, letters, digits and `_` without a digit at the start, it stands for a whole level, and each occurs once; a brace anywhere else is RZ-CFG-005, and so is a level that no [request path](#a-message-as-a-request) can have and a `match.topic` that no topic of the sources or listeners of the Route can be. Of two Routes that match, the one with the literal at the first difference wins, before `{name}`, before `{name...}` ([Precedence](03-data-plane.md#precedence)). `match.headers` and `match.when` narrow a Route further.

- **Criteria.** `match.topic` stands beside `headers` and `when` alone, `eventSources` beside `match.topic` alone, and the sources of one Route share one separator, else RZ-CFG-005.
- **Upstreams.** `http`, `kafka`, `nats` and `mqtt` Upstreams, or a `composition`. A `redirect`, `graphql`, or an `ai`, `grpc`, `graphql` or `websocket` Upstream is RZ-CFG-005: nobody gets the answer, or the message has no contract for it.
- **No `auth`-slot, `quota`, `cors` or `cache` Policy, and no `ai.token-budget` with `consumerQuota`**, since a message has no credential, Consumer or browser: an effective one is RZ-CFG-064. Authors exclude inherited ones with `excludePolicies`; one with `overridable: false` forbids that, so its Gateway takes no topic ingress.
- **No `authz.ip` and `authz.geoip` Policy**, since a message has no client address: RZ-CFG-064.
- **No `ai.mcp` Policy**, which answers MCP clients: RZ-CFG-064.
- **`authz.*`, `validation.json-schema` and `transform.request`** read headers and value, and `ratelimit` admits each message.
- **Response Phases.** The chain has no `onResponse` and no `onChunk`, since nobody gets the answer: a Gateway- or Route-scoped Policy or Plugin that runs in those alone is RZ-CFG-064, and one that runs elsewhere too does so without them, which the same code says as a warning, once for each `PolicyRef`. Upstream-scoped Policies run in their leg, in every Phase.
- **Both sides.** An event source that no Route names would only collect poison, so it is RZ-CFG-005. A name in `Route.spec.eventSources` that the Gateway does not have is RZ-CFG-009.

#### How a message ends

| Result of an attempt | What the Node does |
|---|---|
| 2xx of the Upstream, or of a Policy or Plugin that answers in its place | Confirms the message to the broker |
| A failed attempt: 408, 429 or 5xx of an Upstream, also in a step of a composition; a timeout, or a connection that broke off, after the request went out; `RZ-RT-007` and `RZ-RT-011`; and an attempt that the Node cut off or lost itself, `RZ-RT-014`, `RZ-RT-016` and `RZ-RT-025` | Tries again after 1 s, doubled each time up to 30 s, with jitter, or after the `Retry-After` of the Upstream up to 60 s (target). The last of the source's `attempts` makes the message poison |
| Backpressure, so that something which the message needs has no room or is away: `RZ-RL-001` to `RZ-RL-003`, the `RZ-STS` codes, `RZ-RT-004`, `RZ-RT-005`, `RZ-PLG-004`, `RZ-PLG-005`, `RZ-PLG-009`, `RZ-PLG-010`, a Token Budget without room (`RZ-AI-006`), and a leg that never reached an Upstream: no connection, no credential for it, no Endpoint, an open breaker, a full pool or producer buffer, no provider for a model (`RZ-AI-004`, `RZ-AI-005`), or a broker that refuses for now | Holds the message and tries again after 250 ms, doubled up to 10 s (target). A hold is no attempt, so an outage never empties a topic into dead letters |
| Anything else: no Route for the topic, a value or header block over its limit, a denial, a failed validation, a CEL error, `RZ-RL-005` included, a Plugin fault, a 3xx or another 4xx of the Upstream | The message is poison at once |

Between attempts and while it holds, a message keeps its memory and gives its in-flight unit back.

- **Room first.** A message asks for its room in `limits.maxBufferedBytes` before its first attempt, and is held where there is none.
- **A large value.** One over `limits.maxRequestBodyBytes` is poison whatever room the Node has, so its verdict does not wait for room, and with `skip` it ends there. While the source is paused at the message, each further try asks for the room again until the message has it. A dead letter waits for its room as any message does.
- **Very many headers.** A Node reads the first 4,096 headers or user properties of a message (target), those of NATS in the order of their names. A message with as many or more is poison at once with `RZ-RT-002`, without an attempt, also where its request would leave most of them out: some may be missing, and the request would say less than the message without a word about it. Its dead letter has the headers that the Node read.
- **A budget that is too small.** A message that not even all of `limits.maxBufferedBytes` could hold goes on without room, since waiting for it would stop the source for good.

A hold has no end of its own, so it never repeats what an Upstream may have already. Where one step of a composition went out and another one finds its Upstream away, backpressure is a failed attempt instead: the Upstream that works gets the message as often as `attempts` says, not for as long as the other one is away. The same holds where a broker may have the message, since it left an earlier try of the attempt without an answer, or since it stored the message and then found too few replicas for it.

| `onPoison.action` | What becomes of a poison message |
|---|---|
| `pause` | The Node stops at it, tries it again every 60 s (target) and with each new Revision, and goes on once it succeeds. `ruralz_ingress_paused_partitions` is above 0 meanwhile |
| `dead-letter` | The Node publishes it to the broker Upstream `onPoison.upstream` and confirms it once that Upstream has it |
| `skip` | The Node confirms it, counts it and logs a warning |

A dead letter has the key, the value and the headers of the message as they came, and tells more in headers: `ruralz-dead-letter-source`, `-topic`, `-position`, `-code` with the `RZ` code, `-status` and `-attempts`, which is 0 for a message that was poison without an attempt. One that has nothing to say is absent.

- **Its Upstream** decides on the topic, and its `key`, `headers` and `messageId` go before those of the message. Without a `messageId`, or with one that is empty, the message keeps its ID. The Upstream needs a topic, no `acks: none` and, where `messaging.topic` names it, one that the source does not read itself at an Endpoint that both Upstreams have, else RZ-CFG-005. For a topic that `topicExpression` gives, the Node checks the same for each letter: one that came back would be poison again without an end.
- **Its expressions** read the request of the message as it came, whatever a Policy made of it, with the Route and the `request.pathParams` that the current Revision has for it. A message without a Route has an empty `route.name`.
- **Its `request.body`** is the JSON of the value, and null [as for any message](#publishing-from-http). It is null as well for what a Node refuses as the body of a request: a value over `limits.maxRequestBodyBytes`, one with too many JSON values, and one that is not strict JSON. An expression that reads a member of null fails, so it SHOULD give something else then.
- **No more than a request.** They and the `match.when` of the Routes never read more than `limits.maxRequestHeaderBytes` and 256 header fields (target), so that no message has a Node compute more than a request can. The path comes first, then the `ruralz-*` fields of the Node, `Content-Type` and the headers of the message in their order. What does not fit is left out. Without its path a message has no Route and an empty `request.path`. The letter itself has all of it.
- **Another protocol.** Headers that the protocol of the Upstream cannot carry are left out, and toward NATS those that begin with `Nats-`, which are orders to the server. The Content Type property of MQTT 5 becomes the header `content-type`, and the other way round. A key goes to Kafka alone, and so does a record without a value as such: another protocol gets an empty message, of which an entry of `headers` can say so by `ruralz-message-null`. Of an earlier dead letter of the message, the `ruralz-dead-letter-*` headers go.
- **On its way** no Policy runs on it, and it has no in-flight unit, no span and no access log record. It has the `retries`, the `circuitBreaker` and the `timeout` of its Upstream, or 15 s (target).
- **How it ends.** While its Upstream cannot take it for now, the Node holds the message for as long as that lasts. One that is refused for good pauses the source as `pause` does: by the broker, for a value over `messaging.maxValueBytes`, or where an expression fails, gives what the protocol cannot have or gives a topic that the source reads itself.

`RuralzEventSourcePaused` ([Alert rules](10-observability.md#alert-rules)) names the Node and the source that is paused. [`/debug/event-sources`](03-data-plane.md#admin-endpoints) on the admin port of that Node, Planned (M4: Event ingress), has what the source stands still at as the first of its `partitions`: the topic, and in `stopped` the position of the message, since when, the `cause`, and the code, the status and the number of its attempts. The access log has a record of each attempt under the same `message_position`, whose `trace_id` leads to its trace ([Access log](10-observability.md#access-logs)). What is in the message only the tools of the broker tell, which read it by that position. What to do depends on the cause:

| `cause` | The source stands still at | What lets it go on |
|---|---|---|
| `poison` | A message that cannot succeed, under `onPoison.action: pause` | An Upstream that takes it, or a Revision with another Route, Policy or limit: the Node tries the message again within 60 s (target), and at once with a new Revision |
| `dead_letter` | A message whose dead letter is refused for good, for the `reason` beside it | The topic or the permission that the broker lacks, or a Revision with another `messaging.maxValueBytes` or expression of `onPoison.upstream`. The Node tries the message again in the same way |
| `unreadable` | Records of Kafka that the Node cannot get, for the `reason` beside it | A Revision with a greater `maxFetchBytes` for a batch that does not fit it. A damaged batch has to leave the topic, by its retention or [by hand](#reading-a-kafka-topic). Any other reason ends once the brokers answer, or allow what they refuse |
| `fault` | A message of Kafka that a [fault](03-data-plane.md#faults) of the Node keeps, whose stack is in the process log | A restart of the Node. It also ends once the group gives the partition to another one |

To give up a message that will never succeed, activate a Revision with `onPoison.action: dead-letter`, which keeps it at another topic, or `skip`, which drops it. The Node tries the message once more then and goes on behind it. Either holds for every later poison message too, until a Revision has `pause` again.

#### Reading a Kafka topic

The Nodes with one `group` are the members of one consumer group, which gives each partition to one of them. A Node works on one record of each of its partitions at a time, in their order. So a record that takes long, is held or pauses the source holds back its own partition alone, and a topic that many Nodes shall work on needs as many partitions.

- **Joining.** A Node joins by the classic group protocol with the cooperative-sticky balancer, so a rebalance stops only the partitions that move ([source](https://github.com/twmb/franz-go)). It gives the group a sign every 3 s (target), however long a record takes. Other programs can be in the group when they use the same balancer, and with Kafka 4 also those with the newer protocol of KIP-848, unless `group.consumer.migration.policy` of the brokers rules that out ([source](https://github.com/apache/kafka/blob/4.4.0/group-coordinator/src/main/java/org/apache/kafka/coordinator/group/GroupCoordinatorConfig.java)). A share group is none that a source can use, and neither is a service that has the newer protocol alone.
- **A partition that moves.** The Node ends the attempt that is under way, commits what is done and gives the partition back, for which an attempt has 10 s at most (target). So a Node that joins or leaves makes no record come twice, but for one whose attempt took longer.
- **A Node that is lost.** After 45 s without a sign of it (target) the group gives its partitions to the others, which go on behind the last commit. A Node that was only cut off commits nothing of these partitions once it is back. It logs a warning and joins again.
- **Where a group begins.** `start` decides for each topic in which the group has no position. At `latest` the Node that has the first partition commits the ends of all partitions in one request, or each Node those of its own where that has not happened within 20 s (target), and nobody gets a record of the topic before. So the group skips nothing that comes later, also where a Node is lost. Partitions and topics that come after the group began are read from their first record, and so is a topic that somebody deletes and creates again. The brokers forget the positions of a group that has had no member for a week, or for `offsets.retention.minutes` ([source](https://github.com/apache/kafka/blob/4.4.0/group-coordinator/src/main/java/org/apache/kafka/coordinator/group/GroupCoordinatorConfig.java)), and `start` decides again.
- **Committing.** The Node commits once a second what is done since (target), and tries again where that fails. Kafka's own tools show the lag of the group, and set its positions while it has no member.
- **Records that are gone.** Where a topic has removed records that the group had not read, as by its retention, the group goes on at the first one that there is. Where the brokers have lost records that it had read, it goes on at the end of the log, or up to a minute before the last one that it got (target). Both are a warning in the process log, with the partition and the two offsets.
- **Topics.** The Node looks every 10 s which topics and partitions there are (target), and makes no broker create a topic. Where one of `topics` is missing, it reads the others, and the source counts as one that does not run.
- **Transactions.** The records of an open transaction, and those behind it in the partition, wait until it has ended. Those of one that was rolled back are not read.
- **Memory.** Of `maxFetchBytes` an eighth belongs to the partitions of the Node, in equal shares, and an eighth to the batches on their way; the rest goes to whatever needs more (target). So a partition that stands still takes nothing from the others. A batch of records may take three quarters of the field, as it came and decompressed together. One that needs more, or that is damaged, stops its partition alone, and the source counts as one that does not run. It goes on once the field is raised, or the topic has removed the batch, as its retention does or an operator who deletes the records up to the end of the batch ([source](https://github.com/apache/kafka/blob/4.4.0/tools/src/main/java/org/apache/kafka/tools/DeleteRecordsCommand.java)).
- **Quotas.** A broker that holds the Node back by a quota gets no fetch until the time is over that it tells. The source counts as running.

#### Reading a JetStream stream

The Nodes with one `group` share one durable pull consumer of the `stream`, which has the name of the group. A Node creates it where the stream has none, and of several Nodes that do so at once all use the first one:

| Setting | Value | Why |
|---|---|---|
| Subjects | `topics` | They are what the source reads |
| Delivery policy | `new` for `start: latest`, `all` for `start: earliest` | The group begins at the next message, or at the first one that the stream has |
| Acknowledgment | Explicit, with an `AckWait` of 30 s (target) | The message of a Node that is lost comes again after that time |
| `MaxDeliver` | None | The Node counts the `attempts`. The server would drop a message without a trace |
| `MaxAckPending` | None | It bounds all Nodes together, at 1,000 by default ([source](https://docs.nats.io/nats-concepts/jetstream/consumers)), and would leave Nodes of a large Cluster idle. No Node asks for more messages than it can begin |
| `MaxWaiting` | 16,384 (target) | Each Node has one request open, and a second one for a moment after it gave one up |

- **A consumer that is there.** No Node changes it. A source uses it only if it is a pull consumer of the same subjects, in any order, with explicit acknowledgment and an `AckWait` and backoff of at least 5 s (target), and without `MaxDeliver`, priority groups or `headers_only`. `start` decides nothing then, and the other limits of the consumer hold: an operator who wants a bound for all Nodes together creates it with a `MaxAckPending`.
- **Asking.** A Node has one request open at a time, for as many messages as it can begin, and for 1 s (target). What the stream has beyond them waits there for any Node. After 30 requests in a row without a message (target) the Node asks for a single message and waits 30 s for it (target), so an idle source costs a server next to nothing, and goes back to the short requests with that message. A message that is larger than the Node has room for comes alone and whole.
- **The end of a request.** No client can take a request back: it ends with its last message, with its time, or once the Node no longer listens ([source](https://github.com/nats-io/nats-server/blob/v2.15.4/server/consumer.go)). In a cluster the leader of the consumer may have sent a message by then to the server of the Node, which finds nobody who listens and drops it, and the message comes again only after the `AckWait`. So a source that closes, that is paused or whose server shuts down listens until its request has ended, 1 s at most, and then gives back what came for it, in the order of the stream. It counts a request as lost whose end has not come 2 s after its time (target). Only the long request of an idle source, for which hardly ever a message comes, it gives up at once.
- **A message in work.** The Node renews it at a third of the `AckWait` for as long as it works on it, waits with it or is paused at it, so it comes to another Node only after its own is lost. It outlives its connection: the Node renews and confirms it over the next one. Once the server has heard nothing of it for an `AckWait`, another Node may have it, and no further attempt begins. A hold that lasts 60 s (target) gives the message back at once, for a Node with more room (`ruralz_ingress_hold_expiries_total`).
- **Confirming.** The server answers each confirmation. The Node repeats one that has no answer, for an `AckWait` at most.
- **A consumer that is deleted.** A Node creates it anew, by `start`. With `earliest` all messages that the stream still has come again, also those that were done. With `latest` nobody gets those that the group had not read yet. A server deletes a consumer by itself where that or the stream has an `InactiveThreshold` and no Node has asked for messages for so long ([source](https://github.com/nats-io/nats.go/blob/v1.56.0/jetstream/consumer_config.go)). A moment without the consumer, or without a leader of it, is an outage of the source only after `connectTimeout`.
- **A work queue.** A stream with the retention policy `workqueue` lets one consumer read a subject ([source](https://docs.nats.io/learn/jetstream/retention-policies)), which has to begin at the first message ([source](https://github.com/nats-io/nats-server/blob/v2.15.4/server/errors.json)). So its source needs `start: earliest`, and one with a second `group` for the same subjects does not run.
- **Subjects.** Two `topics` that can match one subject are RZ-CFG-005, since the server refuses such a consumer ([source](https://github.com/nats-io/nats-server/blob/v2.15.4/server/errors.json)). A subject that the stream does not have brings nothing until the stream has it, and a server before 2.10 refuses it.

#### Reading an MQTT broker

The Nodes with one `group` subscribe to `$share/<group>/<topic filter>` at QoS 1, so the broker gives each message to one of them. They keep no session at the broker: what is published while no Node is connected is lost. A topic whose messages must not be lost belongs in Kafka or JetStream.

- **Subscribing.** Each topic filter has a SUBSCRIBE of its own, since a broker may take few in one, such as the 8 of AWS IoT Core ([source](https://docs.aws.amazon.com/general/latest/gr/iot-core.html)). A source runs with all of its `topics` or not at all: where the broker refuses one, has no shared subscriptions or grants QoS 0 alone, at which a message is lost with its Node, it does not run. A shared subscription gets no retained messages ([source](https://docs.oasis-open.org/mqtt/mqtt/v5.0/os/mqtt-v5.0-os.html)). A broker may send a message once for each of the `topics` that match it, so they SHOULD NOT overlap. A topic that begins with `$share/` is RZ-CFG-005, since the Node makes each one a shared subscription itself.
- **Confirming.** The PUBACK of a message goes out once its request succeeded, and the PUBACKs go out in the order in which the messages came, as MQTT 5 asks ([source](https://docs.oasis-open.org/mqtt/mqtt/v5.0/os/mqtt-v5.0-os.html)). So a message that waits, is held or pauses the source holds back the PUBACKs of later ones. The broker sends no more once `maxInFlight` messages have none.
- **QoS 0.** A message that was published at QoS 0 comes at QoS 0 and has no PUBACK, so the Receive Maximum does not count it. The Node reads no further while it works on `maxInFlight` messages, and the broker keeps or drops the rest, as it does for every slow client. The pings go on meanwhile. Such a message is lost with its Node.
- **Larger messages.** A message that is larger than `limits.maxRequestBodyBytes`, `limits.maxRequestHeaderBytes` and 64 KiB (target) together is poison like any other one over those limits. The Node reads it whole for that, up to 64 MiB (target) with its topic and headers, and has one such message at a time: the next one waits in the connection, and with it all that comes after it. It reads past a message that is larger still, answers it at QoS 1 with the reason code 0x97, quota exceeded, counts it as dropped and logs a warning, and the broker gives it to nobody. The Node announces no Maximum Packet Size: a broker drops a larger message itself then, and may go on counting it against the Receive Maximum, as Mosquitto does, until it sends nothing more ([source](https://github.com/eclipse-mosquitto/mosquitto/issues/3877)).
- **A message that was not done.** It goes back to the broker only with the end of its connection, and MQTT 5 says that the broker SHOULD give it to another Node then ([source](https://docs.oasis-open.org/mqtt/mqtt/v5.0/os/mqtt-v5.0-os.html)). EMQX does so ([source](https://docs.emqx.com/en/emqx/latest/messaging/mqtt-shared-subscription.html)). Mosquitto loses it, and with it all that waits there for a Node whose connection ends ([source](https://github.com/eclipse-mosquitto/mosquitto/issues/2662)). Without another Node in the group it is lost at every broker.
- **A pause.** The Node ends its subscriptions and keeps the connection, to which the messages that it has belong. It works on those that come until the broker has answered, too, and one that comes later waits in the connection until the source goes on.
- **Leaving.** A source that ends, at a Drain or because a new connection takes its place, ends its subscriptions first. Then the Node works off what the broker still sends, with every attempt that a message needs. It closes the connection once the broker has answered a ping that went out after the last PUBACK, and has sent no message before that answer. So a Node that leaves loses nothing at Mosquitto either.
- **Leaving early.** The Node gives back what it has before that only where the time of the Drain ends, where the source is paused at a message, and where the new Revision reads something else or has no such source. A connection that is lost meanwhile, or whose broker owes an answer for `connectTimeout`, ends the source too: it opens no other one.

#### Limits of an event source

| Limit | Kafka | NATS JetStream | MQTT |
|---|---|---|---|
| Messages at a time | One for each partition that the Node has, so the records of a partition keep their order | `maxInFlight` for each Node; the Node asks for a message only when it can start it | `maxInFlight` for each Node, as the Receive Maximum of its connection, and at QoS 0 by reading no further |
| Memory | `maxFetchBytes`, reserved in `limits.maxBufferedBytes` when the source starts. The sources of a Gateway together take at most a quarter of that budget (target), else RZ-CFG-005. A dead letter takes its bytes once more while it is published | Each message, reserved before its first attempt. The Node asks for as many bytes at a time as the messages that it can begin may have by `limits.maxRequestBodyBytes` and `limits.maxRequestHeaderBytes`, and for a message that is larger alone, which is then poison. At most one large message of a source is then beside the budget, and only while the Node has no room for it | Each message, reserved before its first attempt. A message that is larger than both limits and 64 KiB together comes whole, up to 64 MiB and one at a time, and is then poison. At most one large message of a source is then beside the budget, and only while the Node has no room for it. The Node [reads past](#reading-an-mqtt-broker) one that is larger still, and nobody gets it |
| A pause stops | The partition | What this Node takes: it asks for no more messages, ends those it has begun and keeps the poison one | What this Node takes: it unsubscribes, ends those it has begun and keeps the poison one |
| Position | Offsets are committed at least once a second (target), when a partition is taken away and at a Drain | The consumer has it | None |

- **What a message takes.** Its topic, key, value, headers and position. Very many tiny headers take more in memory than on the wire, so a message with more than 256 of them takes 32 bytes more for each (target).
- **A source that does not run** is tried again for as long as the Revision has it: from 250 ms to 30 s apart while its broker is away, as the Node does [for every broker](#connections-to-brokers), or while `limits.maxBufferedBytes` has no room for its `maxFetchBytes`, and from 1 s to 60 s apart (target) where the broker refuses the sign-in or a permission, has no such topic or stream, has a consumer that the Node cannot use, has no shared subscriptions, or has no room for the source, where a batch of Kafka does not fit or is damaged, and after a [fault](03-data-plane.md#faults) of the Node. A partition or a group of Kafka whose broker is away or changes counts only after 15 s, longer than an election takes, and the Node asks again from 100 ms to 1 s apart (target). Meanwhile the degraded reason is `event_source_down`, with its cause in the process log. It fails no activation.
- **How many messages wait.** `ruralz_ingress_lag_messages` has the messages at the broker that no Node of the source is done with, so those at work and those that are held count too. For Kafka each Node counts the partitions that it has, from the offset at which the group goes on to the end of the partition, as Kafka's own tools do: the numbers of the Nodes add up. For JetStream every Node says what the consumer has not delivered yet plus what it has delivered without a confirmation, to whichever Node: the greatest of their numbers holds. An MQTT broker does not say how many messages wait, so its source has no number.
- **Where that number comes from.** The end of a partition comes with every fetch, and every message of JetStream tells how many are behind it. For a partition from which the Node fetches nothing, and for what the other Nodes have confirmed, it asks the broker every 10 s (target): each leader of such partitions once for all of them, or once for the JetStream consumer. A number that the broker has not renewed for 20 s (target) is taken out. So is that of a source without a connection or without one of its topics, which has no number rather than 0.
- **Hot Reload.** A new Revision takes effect with the next attempt. A source keeps its connection, its place in the group and its position as long as it reads the same in the same way. Where `topics`, `group`, `stream`, `start` or `maxFetchBytes` changed, or the Revision leaves the source out, it ends as at a Drain before a new one starts. None of its messages has an attempt under the new Revision, whose Routes need not know them; they come again to the new one or to another Node. New `topics` of a NATS source also need another `group`, or an operator who gives them to the consumer at the server, since [no Node changes that](#reading-a-jetstream-stream). Where only the way to the broker changed, or how much the Node asks for at a time, a new connection starts beside the old one, which ends as at a Drain once the new one takes messages or the old one is lost. That holds for the Upstream's `endpoints`, `tls`, `credentials` and timeouts, a secret with a new value, `maxInFlight` and, except for Kafka, `limits.maxRequestBodyBytes` and `limits.maxRequestHeaderBytes`. A source of Kafka without room for a second `maxFetchBytes` ends before the new one starts.
- **Ending beside a Revision.** An activation waits for no source. What ends then has the 30 s grace period of a [retired snapshot](03-data-plane.md#why-no-in-flight-request-is-dropped) (target) in the place of the Drain deadline. A source has at most three connections at a time (target), the one that counts and two that end or are to take its place, so Revisions that follow faster wait for one of them to close.
- **Drain.** A Node stops taking messages first, all sources at once, and ends the attempts it has begun. From an MQTT broker it takes what that [still has for it](#reading-an-mqtt-broker) within the same time. A source whose work has ended commits and leaves the group, for which it has 2 s (target), so work that goes on ends that long before the Drain deadline. A message without a result comes again on another Node. Scaling Nodes needs nothing else, since the broker spreads the messages without traffic between Nodes (P3, P4).
- **Upgrade.** In a Zero-Downtime Upgrade the new process starts its sources once the old one [accepted it](../operations/02-zero-downtime-upgrades-and-hot-reload.md#in-place-handover), and those of the old one read on until its Drain begins 3 s later (target), so the messages never wait for the upgrade. A new process that is not accepted reads none.
- **Process log.** A source says once what keeps it from taking messages, and when it takes them again. What became of messages that waited, paused the source, were skipped or dropped or have a dead letter that waits comes as one line a minute at most for each kind (target), with the topic, the position and the code of the last one and how many they were. So does a [fault](03-data-plane.md#faults) of the Node, with its type and its stack.

*Figure 4: an HTTP request published to Kafka or NATS JetStream, then the async-agent direction consuming a topic.*

```mermaid
sequenceDiagram
    autonumber
    participant C as HTTP client
    participant GW as Ruralz Gateway
    participant FC as Filter Chain
    participant B as Kafka or NATS JetStream
    participant W as webhook Upstream, protocol http
    Note over C,B: publish through a Route to a kafka or nats Upstream
    C->>GW: POST /v1/orders/42/events with a JSON body
    GW->>FC: onRequestHeaders, auth.api-key and ratelimit
    GW->>FC: onRequestBody, body buffered as one message
    GW->>FC: onRoute and onUpstreamRequest, then the messaging expressions
    GW->>B: publish to messaging.topic with the message ID and traceparent
    alt broker confirms
        B-->>GW: all in-sync replicas acknowledge, or PubAck
        GW->>FC: onUpstreamResponseHeaders and onResponse
        GW-->>C: 202 Accepted
    else broker refuses, fails or times out
        GW->>FC: onResponse
        GW-->>C: 502, 503 or 504 with an RZ-UP code
    end
    GW->>FC: onLog
    Note over GW,W: async agent, an event source of the Gateway
    loop each consumed message, in order per partition
        B->>GW: fetch for the group, values reserved from maxBufferedBytes
        GW->>FC: request Phases of the Route that matches the topic, no auth slot
        GW->>W: POST /orders.created with the value as body
        alt 2xx
            W-->>GW: 2xx
            GW->>B: commit the offset or acknowledge
        else failed attempt or backpressure
            GW->>GW: wait, then try again
        else poison
            GW->>B: pause at the message, dead-letter it or skip it
        end
    end
```

### Embedded MQTT broker mode

In the embedded broker mode, Planned (M4: Event ingress), `ruralzd` itself is the server that devices connect to. It speaks MQTT 5.0 ([source](https://docs.oasis-open.org/mqtt/mqtt/v5.0/os/mqtt-v5.0-os.html)) and MQTT 3.1.1 ([source](https://docs.oasis-open.org/mqtt/mqtt/v3.1.1/os/mqtt-v3.1.1-os.html)), and is Ruralz code without a broker library ([ADR-0013](../adr/0013-messaging-client-libraries.md)). Of a broker it has the half that takes messages: devices publish, each message goes to its Route, and no device gets one. This section has the rules of a connection. How a device signs in and what becomes of its messages is in [MQTT listeners](#mqtt-listeners).

**What a device can ask for.** Nothing of a device outlives its connection (P4, [pack section 8.11](../_meta/foundation-pack.md#811-node-durable-state)). The CONNACK of MQTT 5 says so: Session Expiry Interval 0, Maximum QoS 1, Topic Alias Maximum 0, and no retained messages, wildcard subscriptions, Subscription Identifiers or shared subscriptions. It also has the Receive Maximum, the Maximum Packet Size and, for a device that asked for a longer keep alive or for none, the Server Keep Alive. What a device gets that asks for more:

| A device | MQTT 5 | MQTT 3.1.1 |
|---|---|---|
| Wants a session that stays | A connection without a session | The same |
| Subscribes | SUBACK that refuses each filter: 0xA1 with a Subscription Identifier, 0x9E for a shared subscription, 0xA2 for a wildcard, 0x83 for any other. The connection stays | SUBACK with 0x80 for each filter. The connection stays |
| Unsubscribes | UNSUBACK 0x11, no subscription existed, for each filter | UNSUBACK |
| Publishes with QoS 2 | DISCONNECT 0x9B, QoS not supported | The connection closes |
| Publishes a retained message | DISCONNECT 0x9A, retain not supported | The message runs as any other, and nothing is retained |
| Uses a topic alias | DISCONNECT 0x94, topic alias invalid | There is none |
| Names an authentication method | CONNACK 0x8C, bad authentication method | There is none |
| Has no Client Identifier | It gets a ULID, which the CONNACK names | It gets a ULID, but without a clean session return code 2 |

A client of a later version of MQTT gets CONNACK 0x84, one of an earlier version return code 1, and one of another protocol no answer before the connection closes. Once a Drain has stopped accepting connections, a device that is not signed in yet, or whose sign-in is still under way, gets CONNACK 0x88, server unavailable, or return code 3. Messages to devices are OQ-multi-protocol-19.

**Messages at a time.** The Node reads on while messages of a connection run, so it answers a PINGREQ at once. Up to `mqtt.receiveMaximum` of them run side by side, and the PUBACKs leave in the order in which the messages came, whichever request ends first. A device whose messages have to reach the Upstream in their order needs a listener with `receiveMaximum: 1`. What does not fit the [limits](#mqtt-listeners) of the listener ends here:

| A device sends | MQTT 5 | MQTT 3.1.1 |
|---|---|---|
| A message of QoS 1 while `mqtt.receiveMaximum` of them have no PUBACK yet | DISCONNECT 0x93, receive maximum exceeded | It waits on the network until one of them has its PUBACK |
| Any other message while `mqtt.receiveMaximum` messages run | It waits on the network until one of them has ended | The same |
| The packet identifier of a message that has no PUBACK yet | PUBACK 0x91, packet identifier in use | With the DUP flag nothing, since that PUBACK is still to come, else the connection closes |
| A payload above its limit | PUBACK 0x83 with `RZ-RT-003` | PUBACK, and the message is dropped |
| A packet above the Maximum Packet Size, which is both limits together, or one whose part before the payload is above its own | DISCONNECT 0x95, packet too large, or CONNACK 0x95 for a CONNECT | The connection closes |

A PUBLISH that ends its connection by these rules, and one that the network lost or that stopped halfway, is no message for `ruralz_ingress_messages_total`.

**Memory.** The Node reserves the memory of a message in `limits.maxBufferedBytes` while its payload comes: 32 KiB (target) at first, and then twice as much each time. So the size that a PUBLISH claims takes nothing from others. A message keeps its memory until its request has ended. One without room fails with `RZ-RT-004`, and the rest of it is read and dropped, as is a payload above its limit. A message with more than 256 User Properties takes 32 bytes more for each of them (target). Beside its messages a connection holds the part of one packet before its payload, buffers of 4 KiB for each direction (target), and what its sign-in found, such as the claims of a token, which came in the 64 KiB that MQTT has for a password.

**Messages that come again.** A message of QoS 1 whose connection ends before its PUBACK may have run or not. The Node keeps nothing of it, so the device sends it again and its request can run twice. A device of MQTT 3.1.1 without a clean session does so by itself as it connects again (MQTT-4.4.0-1). In MQTT 5 the library of a device forgets the message, since no session is present (MQTT-3.2.2-5), and its application publishes it anew.

**A sign-in that ends.** A credential can expire or be revoked while the connection is open, a Revision or the rotation of a secret can take it away, and a device can take its time with a message. The Node therefore looks whether the sign-in still holds:

- with each packet of the device but a DISCONNECT, before it does anything with it;
- every second (target) while a message waits for its turn or for the rest of its payload;
- once the whole message is there, right before its request runs, and once more by the snapshot that this one has pinned;
- right before the Will Message runs;
- right after another snapshot became current, for every connection, also one that is silent.

Where it does not hold, nothing runs. The memory and the place of the message are free at once, and `ruralz_ingress_messages_total` counts it as refused with QoS 1 and as dropped with QoS 0, as it does every message that comes to a connection on its way out. When a packet or a waiting message of the device finds that its credential was revoked, or that a rotation took it away, the connection ends at once: requests that run go on to their end, but the device hears no more of them. In every other case it ends as at a Drain: no further message is taken, and those at work have their answers first. The device hears the reason that [MQTT listeners](#mqtt-listeners) gives.

**The Will Message.** With its CONNECT a device can leave a message that says that it is gone. It runs behind all others as the last message of the device, with the Consumer and the claims of the sign-in, and only while that holds:

| The connection ended, since | The Will Message |
|---|---|
| The device sent DISCONNECT 0x00, or any DISCONNECT of MQTT 3.1.1 | Is taken back, as the standards have it |
| The device sent DISCONNECT with another reason, such as 0x04 | Runs |
| The network lost it, the keep alive passed, a packet stopped halfway, or the device did not take its answers | Runs |
| The device connected again | Runs before the new connection has its CONNACK, which waits for that up to 5 s (target) |
| The Node ended it or was about to: the sign-in does not hold, a new Revision, a Drain, a packet that is not allowed, a message of MQTT 3.1.1 that has to come again, or a fault | Is dropped, and counted as dropped |

At a Drain the device did nothing wrong and connects to another Node, so nobody has to hear that it is gone. A Will Message takes memory of `limits.maxBufferedBytes` as long as the connection lives, and a CONNECT without room for it gets CONNACK 0x97, quota exceeded, or return code 3. One with QoS 2 is refused with CONNACK 0x9B, in MQTT 3.1.1 by a close. A retained one is refused with CONNACK 0x9A, and MQTT 3.1.1 ignores the flag. A Will Delay Interval has no effect, since the session ends with its connection.

**One connection for each device.** A new connection ends the earlier one of the same device with DISCONNECT 0x8E, session taken over, before it gets its CONNACK, whichever listeners of the Node the two came to. A device is its Client Identifier together with its Consumer or, where the sign-in finds no Consumer, with the name in its credential: the issuer and the subject of a token, or the subject of a certificate. So nobody ends the connection of another by its identifier. A credential without a name, such as a token without `sub`, does not say which device it is of, so a connection with one ends no other, and none ends it. The rule holds on one Node alone, since Nodes do not ask each other (P3). Two Nodes can each have a connection of one device, until the older one was silent for one and a half times its keep alive.

**Times.** They run on the Node clock, and are those of an HTTP client to which the same happens ([Bounded resources](03-data-plane.md#bounded-resources)). MQTT 3.1.1 has no DISCONNECT from a server, so there the connection closes without one:

| The Node waits | At most | Then |
|---|---|---|
| For the whole CONNECT, the TLS handshake before it included | 10 s (target) | The connection closes |
| For the next packet | One and a half times the keep alive | DISCONNECT 0x8D, keep alive timeout |
| For the next byte of a packet that has begun | 10 s (target) | DISCONNECT 0x80, unspecified error |
| For each 32 KiB of a packet | 30 s (target) | DISCONNECT 0x80, unspecified error |
| For a device to take an answer | 30 s (target) | The connection closes |
| For the last packet to leave and the device to close its side | 5 s (target) | The connection closes |

**Departures from the standards.** The Node keeps every normative statement of both that concerns a server which takes messages and sends none, but for these:

| Statement | What the Node does |
|---|---|
| MQTT-3.1.2-8 of both: the Will Message is published after every end but a normal DISCONNECT | It drops the Will Message where it ended the connection itself |
| MQTT-3.1.4-3 of 5.0 and MQTT-3.1.4-2 of 3.1.1: a new connection ends the earlier one with its Client Identifier | It does so for one of the same Consumer or the same name in the credential, and for none where the credential has no name |
| MQTT-4.13.1-1 of 5.0: a protocol error closes the connection | It answers a SUBSCRIBE that the CONNACK excludes with a SUBACK that refuses it, so that a device which always subscribes goes on to publish |
| MQTT-3.1.2-4 of 3.1.1: a device without a clean session goes on with its session | It accepts the device and keeps nothing |
| MQTT-3.1.2-14, MQTT-3.3.4-1 and MQTT-4.3.3-2 of 3.1.1: QoS 2 | It closes the connection. A PUBREL alone gets its PUBCOMP, so that a device can end what it began with another server |
| MQTT-3.1.2-17, MQTT-3.3.1-5 and MQTT-3.3.1-10 of 3.1.1: retained messages | It ignores the flag |
| MQTT-4.8.0-2 of 3.1.1: a transient error closes the connection | It drops a message of QoS 0, which the device does not send again either way, and goes on |

### MQTT listeners

A listener with `protocol: mqtt` or, over TLS, `mqtts`, Planned (M4: Event ingress), takes the connections of devices by the rules of [Embedded MQTT broker mode](#embedded-mqtt-broker-mode). Each message that a device publishes is a request on the Route whose `match.topic` matches its topic:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: main
spec:
  listeners:
    - name: devices
      protocol: mqtts
      port: 8883
      tls:
        certificates:
          - name: devices
            certificate: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.crt}}
            privateKey: {secretRef: {provider: file, name: /etc/ruralz/tls/tls.key}}
      mqtt:
        authentication: device-token      # an auth.jwt Policy; the password is the token
        maxConnections: 20000
---
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: device-telemetry
spec:
  listeners: [devices]
  match: {topic: "devices/{device}/telemetry"}
  policies:
    - name: device-owns-topic             # authz.cel: request.pathParams.device == auth.claims.sub
  upstreams:
    - name: telemetry-events              # a kafka Upstream; an http one works as well
```

A device can publish with any client of MQTT, here with that of Mosquitto ([source](https://mosquitto.org/man/mosquitto_pub-1.html)) and a token for `meter-7` in `TOKEN`:

```bash
mosquitto_pub --protocol-version 5 --host edge.example.com --port 8883 --cafile ca.pem \
  --id meter-7 --username meter-7 --pw "$TOKEN" \
  --qos 1 --topic devices/meter-7/telemetry --message '{"celsius": 21.5}'
```

The command ends without a word once the request for the message has succeeded, and else says what the reason code of the Node means. `auth.jwt` does not read the user name, but a client of MQTT 3.1.1 can send no password without one. With an `auth.mtls` Policy, the certificate of the device in `--cert` and its key in `--key` take the place of both. A [device case](../reference/01-cli-and-api-surface.md#device-cases) of `ruralz test run` publishes in the same way and checks what the listener answers.

**Sign-in.** `mqtt.authentication` names the one Policy that decides on a connection. It runs once, at CONNECT, and reads its credential from the connection, whatever place its `config` names for HTTP ([Credentials of a device](08-security-and-identity.md#credentials-of-a-device)):

| Policy type | Reads |
|---|---|
| `auth.jwt` | The password, as the token |
| `auth.api-key` | The password, as the key |
| `auth.basic` | The user name and the password |
| `auth.mtls` | The client certificate, which an `mqtts` listener with such a Policy asks for |

The Policy may be of any scope, and needs no other attachment. Another type is RZ-CFG-020, a name without a Policy RZ-CFG-009, and `auth.mtls` on an `mqtt` listener, where no device has a certificate, RZ-CFG-005.

The CONNECT is a request for this Policy alone, outside any Route, with the `when`, the `failureMode` and the metrics of the Policy. In its CEL `request.method` is `CONNECT`, `request.scheme` is `mqtt` or `mqtts`, `request.host` and `request.path` are empty, `request.headers` has no field, and `source` is that of the device. `route`, `consumer` and `auth` are null. A device that the Policy does not let in gets no further than its CONNACK, whose Reason String is the `RZ` code:

| The Policy says | MQTT 5 | MQTT 3.1.1 |
|---|---|---|
| 401, so there is no valid credential | 0x86, bad user name or password | Return code 4 |
| 403 | 0x87, not authorized | Return code 5 |
| 429, as the [throttle](08-security-and-identity.md#pre-authentication-throttling) of `auth.basic` does | 0x97, quota exceeded | Return code 3 |
| Another status, or nothing | 0x88, server unavailable | Return code 3 |

- **A Policy that does not run** lets nobody in: a `when` that leaves the connection out refuses it with `RZ-AUTH-001`, and so does a Policy that lets it pass without having found who the device is ([Authentication](08-security-and-identity.md#authentication) rule 1).
- **Nobody has decided** where the Node has no in-flight unit free, which each sign-in holds (`RZ-RT-005`), where the Policy takes longer than 10 s (target) (`RZ-RT-011`), and where the Node has no Revision or drains (`RZ-RT-016`). Nor has anybody where a Revision changed the listener after it had accepted the connection, for which there is no code. The device hears 0x88 then, and connects again.
- **What tells of it.** A sign-in has a record in the [access log](10-observability.md#access-logs) and counts in `ruralz_mqtt_connects_total`. It is in no metric of requests, and has no span and no `/tap` event.

**A message as a request.** It becomes one as a message of an [event source](#a-message-as-a-request) does, with four differences. `request.scheme` is `mqtt` or `mqtts`; `source` is that of the device, with the address that `proxyProtocol` gives where the listener has it; `consumer` and `auth` are what the sign-in has found, so `quota` and `authz.*` hold for each message; and `ruralz-client-id` has the Client Identifier that the device gave in its CONNECT, for its Will Message too. The field is absent where the device gave none, so that the Node made one up.

**The Client Identifier is what the device says of itself.** No sign-in looks at it, so any device that may connect can give that of another one. Who signed in is `consumer` and `auth`. A Policy or an Upstream that decides by `ruralz-client-id` therefore needs a Policy before it that binds the identifier to the credential, as `authz.cel` does with the `rule` `"ruralz-client-id" in request.headers && request.headers["ruralz-client-id"] == auth.claims.sub`. Logs, metrics, spans and debug views do not show a Client Identifier, and `/tap` reads `[REDACTED]` in its place.

Of the properties of an MQTT 5 PUBLISH the request has the Content Type and the User Properties. The others are for a broker that keeps messages, and for the devices that it sends them to. So a Message Expiry Interval has no effect, as a message runs at once; a Response Topic and Correlation Data go no further, as no device answers; and a Payload Format Indicator is not compared with the payload, which a `validation.json-schema` Policy can check.

**Routes.** A Route with `match.topic` and without `eventSources` is on every `mqtt` and `mqtts` listener, or on those that its `listeners` names. The rules for the criteria, the Upstreams and the response Phases are those of [Routes of an event source](#routes-of-an-event-source), the level separator is `/`, and for Policies these hold:

- **Slot `auth`.** The connection is signed in already, so a request skips the Policy that `authentication` of every listener of its Route names. Any other effective `auth`-slot Policy is RZ-CFG-064. A Gateway that signs in HTTP clients by another Policy therefore needs `excludePolicies` on the Route.
- **`cors`, `cache` and `ai.mcp`** are RZ-CFG-064, since neither a browser nor an MCP client asks and no answer is stored.
- **A Route is for one kind of traffic.** `listeners` beside `eventSources`, a listener of another protocol in the `listeners` of a `match.topic` Route, and an `mqtt` or `mqtts` listener in those of any other Route are RZ-CFG-005.

**Answers.** A message of QoS 1 is acknowledged once its request has ended, and one of QoS 0 never:

| Result of the request | MQTT 5 | MQTT 3.1.1 |
|---|---|---|
| 2xx | PUBACK 0x00, success | PUBACK |
| 401 or 403 | PUBACK 0x87, not authorized | PUBACK, and the message is dropped |
| `RZ-RT-001` or `RZ-RT-017`, so no Route has the topic | PUBACK 0x90, topic name invalid | PUBACK, and the message is dropped |
| Another status from 300 to 499, but for 408 and 429 | PUBACK 0x83, implementation specific error | PUBACK, and the message is dropped |
| 429, `RZ-RT-004` or `RZ-RT-005` | PUBACK 0x97, quota exceeded | The connection closes, so that the device sends the message again |
| 408 or 5xx, or an answer that broke off | PUBACK 0x80, unspecified error | The connection closes |
| None, since the sign-in does not hold by the snapshot that the message has pinned | PUBACK 0x80, unspecified error, and then the DISCONNECT | The connection closes |

MQTT 3.1.1 has no refusal of a message, so closing is the only way to say that it has to come again, and an acknowledgment the only way to say that it must not. The Reason String of a failed MQTT 5 PUBACK is the `RZ` code, unless the device asked for no problem information. `ruralz_ingress_messages_total` counts every message by what became of it, those of QoS 0 included.

**Life of a connection.** A connection outlives Hot Reloads, and each message runs on the snapshot that is current when it comes. The Node ends a connection with DISCONNECT, or on 3.1.1 by closing it, as soon as it [looks](#embedded-mqtt-broker-mode) and the sign-in does not hold:

| When | Reason |
|---|---|
| A new Revision removes the listener, or changes its `port`, `protocol`, `proxyProtocol`, `tls` or `mqtt.authentication`, or anything of that Policy | 0x98, administrative action |
| A new Revision changes the Consumer of the connection in anything but its `credentials`, or gives the credential to another Consumer, to one where there was none, or to none | 0x98, administrative action |
| The token expires, with the tolerance that `auth.jwt` has for clocks, or a certificate in the chain of `auth.mtls` does | 0xA0, maximum connect time |
| The credential is [revoked](08-security-and-identity.md#revocation): a token by its `jti`, its subject, its `iat` or its key, an API key, a user name or a certificate | 0x87, not authorized |
| The rotation of a secret or a new Revision took the credential away: an API key that its Consumer has no more, another password hash, a signing key that the issuer does not serve any more, or a `caCertificate` or `crl` of `auth.mtls` by which the chain does not stand | 0x87, not authorized |
| The Node drains | 0x8B, server shutting down, once the messages at work have their answers |

The Node compares contents, with the defaults filled in. So a Revision that only writes a default out, adds a second API key for a rotation or changes the limits below ends no connection.

A [fault](03-data-plane.md#goroutines) of the Node over one device ends the connection of that device alone, and gives back all that it held. The device hears 0x80, unspecified error, unless the Node was in the middle of a packet to it, and connects again. A fault in the request of a message fails that message, as a fault in any request does.

**Limits.** All of them hold for each Node:

| Limit | Rule |
|---|---|
| Connections | `mqtt.maxConnections`, 10,000 by default, within the 20,000 of the Node ([Bounded resources](03-data-plane.md#bounded-resources)). One more is closed before its TLS handshake. A connection gives its place back as it closes, and a lower limit ends none that is open |
| Keep alive | `mqtt.maxKeepAlive`, 30 minutes by default and at most 65,535 s. A device that asks for more, or for none, gets this one, and a connection that was silent for one and a half times its keep alive is closed |
| Messages at a time | `mqtt.receiveMaximum`, 16 by default, on each connection. Each holds one in-flight unit and has its payload reserved in `limits.maxBufferedBytes` |
| Size | `limits.maxRequestBodyBytes` for the payload and `limits.maxRequestHeaderBytes` for the rest of a packet |

A connection keeps the limits that held when the device came, which its CONNACK had. Those of a later Revision hold for the next connections and, for the size, also for the request of each message.

`hostnames`, `http3` and `http3AdvertisedPort` have no use on these listeners, and neither has `mqtt` on others: RZ-CFG-005.

### Events example Bundle

`examples/events-bundle/` lets the partners of a shop report what happens to an order. Each report becomes a message on the topic `shop.order-events` of a Kafka cluster, which any number of services can read:

- **What gets in.** A schema checks each report first, so the topic has nothing else. The value is the report as it came.
- **Order.** Each report names its order, whose number the message has as its key. So the reports of one order stay in the order in which they came, and the schema refuses one that names none.
- **A report that comes twice.** A partner that got no answer sends its report again with the same `Idempotency-Key`. Both messages then have one ID, by which a reader drops the second one. The name of the partner stands before it, so nobody can use up the IDs of another partner.
- **Who sent it.** The header `partner` says whose key it was, whatever the report claims.

It serves as it is once the hash of the partner's key, the network of the load balancer and the addresses of the brokers are the operator's, and each Node has the CA certificate of the brokers and, in `RURALZ_SECRET_KAFKA_PASSWORD`, the password of its user.

`examples/events-bundle/ruralz.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Gateway
metadata:
  name: edge
spec:
  listeners:
    - name: http
      protocol: http                    # the load balancer in front of the Nodes ends TLS
      port: 8080
  trustedProxies: ["10.0.0.0/8"]        # its network
  admin:
    port: 9901
```

`examples/events-bundle/orders.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Route
metadata:
  name: order-events
spec:
  match:
    hosts: ["api.shop.example"]
    path: {exact: /v1/order-events}
    methods: [POST]
  policies:
    - name: partner-key                 # names the Consumer
    - name: order-event                 # refuses what is no event of an order
  upstreams:
    - name: order-events
  timeout: 3s
---
# What happened to an order. The topic gets it as it came.
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: order-event}
spec:
  type: validation.json-schema
  config:
    schema:
      type: object
      required: [orderId, state]        # the message has the order as its key
      additionalProperties: false
      properties:
        orderId: {type: integer, minimum: 1}
        state: {enum: [packed, shipped, delivered, returned]}
        note: {type: string, maxLength: 500}
```

`examples/events-bundle/broker.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Upstream
metadata:
  name: order-events
spec:
  protocol: kafka
  endpoints:                            # bootstrap addresses
    - address: "kafka-0.shop.svc:9093"
    - address: "kafka-1.shop.svc:9093"
  tls:
    caCertificate: {secretRef: {provider: file, name: /etc/ruralz/kafka/ca.crt}}
  messaging:
    topic: shop.order-events
    key: string(request.body.orderId)   # the events of one order stay in their order
    headers:
      content-type: '"application/json"'
      partner: consumer.name            # by its key, not by what it says
    messageId: '"idempotency-key" in request.headers ? consumer.name + ":" + request.headers["idempotency-key"] : ""'
    credentials:
      basic:
        username: ruralz
        password: {secretRef: {provider: env, name: RURALZ_SECRET_KAFKA_PASSWORD}}
        mechanism: scram-sha-512
  retries: {attempts: 2, perTryTimeout: 1s}
  timeout: 2s
```

`examples/events-bundle/partners.yaml`:

```yaml
apiVersion: ruralz/v1beta1
kind: Consumer
metadata:
  name: parcel-service
spec:
  credentials:
    apiKeys:
      - name: primary                   # SHA-256 of the issued key; the key itself is never stored
        hash: "sha256:01b633a74f696ddf7e5ff1012bf2563121be70252e41990d91f27a66a34c7b57"
---
apiVersion: ruralz/v1beta1
kind: Policy
metadata: {name: partner-key}
spec:
  type: auth.api-key
  config: {header: x-api-key}
```

`examples/tests/events.yaml`, its cases for `ruralz test run` ([Test case format](../reference/01-cli-and-api-surface.md#test-case-format)):

```yaml
format: ruralz.test.v1
name: events
cases:
  - name: refuses a partner without a key
    request:
      method: POST
      path: /v1/order-events
      headers: {host: api.shop.example}
      json: {orderId: 4711, state: shipped}
    expect:
      status: 401
      json: {code: RZ-AUTH-001}
  - name: refuses what is no event of an order
    request:
      method: POST
      path: /v1/order-events
      headers:
        host: api.shop.example
        x-api-key: {file: ./parcel-service.key}   # read at run time, never inlined
      json: {orderId: 4711, state: lost}
    expect:
      status: 400
      json: {code: RZ-RT-009}
  - name: refuses an event that names no order
    request:
      method: POST
      path: /v1/order-events
      headers:
        host: api.shop.example
        x-api-key: {file: ./parcel-service.key}
      json: {state: shipped}
    expect:
      status: 400
      json: {code: RZ-RT-009}
  - name: publishes an event
    request:
      method: POST
      path: /v1/order-events
      headers:
        host: api.shop.example
        x-api-key: {file: ./parcel-service.key}
        idempotency-key: tour-17
      json: {orderId: 4711, state: shipped}
    expect:
      status: 202
```

The last case publishes one event. The cases run from `examples/` with the password in the environment and the key of the partner, whose hash the Bundle holds, in `tests/parcel-service.key`, which Git ignores:

```bash
ruralz test run --bundle ./events-bundle ./tests/events.yaml
```

Ruralz Gateway can read the topic, too, Planned (M4: Event ingress): an [event source](#topic-ingress) takes each report, and its Route hands it to an HTTP service. A [message case](../reference/01-cli-and-api-surface.md#message-cases) tests that without a Kafka cluster, here for an event source with the name `order-events`:

```yaml
format: ruralz.test.v1
name: order-events
cases:
  - name: tells the customer that the order is on its way
    protocol: message
    request:
      source: order-events
      topic: shop.order-events
      key: "4711"                       # the number of the order
      id: parcel-service:tour-17
      headers: {partner: parcel-service}
      json: {orderId: 4711, state: shipped}
    expect:
      result: done                      # the service took it, so the Node would confirm it
      status: 200
```

## Native wire-proxy stance

Ruralz Gateway mediates rather than proxying broker protocols, keeping every message inside the Route and Filter Chain model (P7).

| Protocol | Decision | Reason |
|---|---|---|
| Kafka | Native Kafka wire-protocol proxying Not planned, produce-only proxying included ([ADR-0013](../adr/0013-messaging-client-libraries.md)) | A proxy rewrites metadata and coordinator responses, and Phases would see record batches without a per-message Route |
| MQTT | Native ingress only through [MQTT listeners](#mqtt-listeners), Planned (M4: Event ingress); transparent proxying Not planned | Terminating MQTT gives each PUBLISH a Route; external brokers are `mqtt` Upstreams |
| NATS | Native client-protocol proxying Not planned | NATS has its own clustering and authorization |
| Other brokers (AMQP, cloud queues) | Not planned in M0 to M5 | No library in the [Tech stack](../engineering/01-tech-stack-and-libraries.md#library-catalog) catalog for AMQP, Azure Service Bus, Google Cloud Pub/Sub, Amazon SNS or Amazon SQS (OQ-multi-protocol-14) |

## Filter Chain applicability per protocol

"If subscribed" means an attached Policy or Plugin uses the Phase; `onChunk` runs in each direction. gRPC follows [Method types](#method-types-retries-and-balancing); on an Upstream in multiplexer mode a WebSocket dial attempt is that of the [shared connection](#shared-connections), so a session on an open one runs neither of its Phases; streaming AI Routes follow SSE but always run `onRequestBody`. A Route that transcodes runs the Phases of its client's protocol: those of a unary call for calls that become requests, and for requests that become calls those of HTTP, or of SSE where a reply is a stream of events. An attempt of a consumed message is a request of its own, so each Phase runs for it as for an HTTP request, and "per attempt" in the last rows of its column means those of its legs. An operation on a WebSocket session follows the GraphQL subscription column, and for the Phases that read a response body the rules of [Policies that read a response body](#policies-that-read-a-response-body).

| Phase | HTTP | gRPC unary | gRPC stream | GraphQL query | GraphQL subscription | WebSocket | SSE | Topic publish | Topic ingress | MQTT listener |
|---|---|---|---|---|---|---|---|---|---|---|
| `onRequestHeaders` | Once | Once, on metadata | Once, on metadata | Once | Once, at the upgrade or the request; `ratelimit` and `quota` also per operation on a session | Once, at upgrade | Once | Once | Per attempt, no `auth` slot | CONNECT: the listener's `authentication` Policy; PUBLISH: the rest |
| `onRequestBody` | If subscribed | If subscribed, with descriptors | Once, on metadata, for a `transform.request` that needs no body | Normalized operation | SSE: once; WebSocket: per operation | Once, at upgrade, for a `transform.request` that needs no body | If subscribed | Always | If subscribed, per attempt | If subscribed, per PUBLISH |
| `onRoute` | Once | Once | Once | Once | Once | Once | Once | Once | Per attempt | Per PUBLISH |
| `onUpstreamRequest` | Per attempt | Per attempt | Per attempt, before the first message | Per attempt or subgraph fetch | Per attempt to subscribe, and per subgraph fetch for an event | Per dial attempt | Per attempt | Per attempt; [once for Kafka](#attempts-and-duplicates) | Per attempt | Per attempt |
| `onUpstreamResponseHeaders` | Per attempt | Per attempt | Per attempt | Per attempt or subgraph fetch | As `onUpstreamRequest` | Per dial attempt | Per attempt | As `onUpstreamRequest`, on the confirmation or the error | Per attempt | Per attempt |
| `onUpstreamResponseBody` | If subscribed | If subscribed, with descriptors | Skipped | Per attempt or subgraph fetch, if subscribed | Per subgraph fetch for an event, if subscribed; the events themselves are no body, so one of their Upstream refuses the subscription under `closed` | Skipped | If subscribed: buffers, 502 at the cap | Skipped | If subscribed | If subscribed |
| `onResponse` | Once | Once | On response headers | Once | Once: SSE headers or 101; what reads a body also per query or mutation on a session, and it refuses a subscription under `closed` | Once, 101 | On response headers | Once, 202 | Skipped, no client | Skipped: a PUBACK has no fields |
| `onLog` | Once | Once | At stream end | Once | At session end | At close | At stream end | Once | Per attempt, held ones left out | Per PUBLISH |
| `onChunk` | Skipped | Skipped | Per message, if subscribed | Skipped; once for a [client of events alone](#clients-of-events-alone), if subscribed | Per event or result, if subscribed | Per data message, if subscribed | Per event, if subscribed | Skipped | Skipped | Skipped |

### Validation rules

A Policy or Plugin in the effective Filter Chain of a Route, or of its Upstream, that needs a Phase the protocol skips, or a body it never has, is RZ-CFG-064. It is a warning, from stage K, where a Route with `match.topic` runs the Policy in its other Phases ([Routes of an event source](#routes-of-an-event-source)). A field the protocol has no use for is RZ-CFG-005. Where the answer needs descriptors pinned as an `image`, the online stage gives it. A GraphQL subscription, known only after parsing, skips `cache` at runtime, and a Policy that reads a response body [cannot decide](#policies-that-read-a-response-body) on one. A Gateway Policy of a type that reads one protocol, such as `validation.graphql`, joins only the Routes that serve it (pack 8.12), so it breaks no rule below on another Route.

An RZ-CFG-064 sits at the `PolicyRef` that attaches the Policy, with three exceptions. For a Gateway Policy the Route inherits it sits at the Route's `excludePolicies`, where the Route would leave the Policy out. For a Policy of a `grpc` Upstream it sits at the Route's `upstreams` entry, since another Route may call the same Upstream with unary methods only. For a Policy of a `websocket` Upstream or of a message broker's it is raised once, at the Upstream, whatever Routes reach it. The warning sits at the `PolicyRef` for a Gateway Policy too, once, with the first Route that runs it as related location.

| Rule | Protocols | Reason | Code |
|---|---|---|---|
| A Route Policy of a type that reads one protocol only on a Route that serves it: `validation.graphql` on one with a supergraph or `graphql` Upstreams, and `ai.token-budget`, `ai.semantic-cache` and `ai.guardrail` on one that calls an `ai` Upstream | All Routes | Nothing else carries the operation or the model request the type reads | RZ-CFG-064 |
| No `cache`, no `transform.request` that needs the body, and no other `onRequestBody` Policy or Plugin | Routes to `websocket` Upstreams | Messages are chunks; nothing is cacheable. A `transform.request` that sets the path, the query or header fields runs on the upgrade | RZ-CFG-064 |
| No response-body gate | Routes to `websocket` Upstreams | A gate would buffer an unbounded stream | RZ-CFG-064 |
| No `onUpstreamResponseBody` Policy or Plugin, and no `transform.request` that needs the body | `policies` of `websocket` Upstreams | As on the Route. A signed `auth.upstream-sigv4` signs the upgrade, whose body is empty | RZ-CFG-064 |
| No `onChunk` Policy or Plugin | `policies` of `websocket` Upstreams with `mode: multiplex` | They run once for a [shared connection](#shared-connections), and a message belongs to one client. On the Route or the Gateway the Policy sees every message | RZ-CFG-064 |
| Body-Phase Policies and Plugins, `cache` and a `transform.request` that needs the body, and on the Upstream a signed `auth.upstream-sigv4` too, need descriptors proving every matched method unary | `match.grpc` Routes to `grpc` Upstreams | Otherwise every enveloped call is a stream. A `transform.request` that sets the path, the query or header fields runs on its metadata | RZ-CFG-064 |
| No `cache` and no response-body gate | Routes to `kafka`, `nats` and `mqtt` Upstreams | A broker answers with a confirmation, which has no body | RZ-CFG-064 |
| No `auth.upstream-*` Policy, and no `onUpstreamResponseBody` Policy or Plugin | `policies` of `kafka`, `nats` and `mqtt` Upstreams | The first sign HTTP requests; `messaging.credentials` [signs a Node in](#signing-in-to-brokers). For the others as on the Route | RZ-CFG-064 |
| No effective `auth`-slot, `quota`, `cors`, `cache` or `ai.mcp` Policy, and no `ai.token-budget` with `consumerQuota`, an `overridable: false` one included | Routes with `eventSources` | A message has no credential and no Consumer, and comes from no browser or MCP client | RZ-CFG-064 |
| No effective `authz.ip` or `authz.geoip` Policy | Routes with `eventSources` | A message has no client address | RZ-CFG-064 |
| No Policy or Plugin with response Phases alone | Routes with `match.topic` | No client gets a response | RZ-CFG-064 |
| No Policy or Plugin with response Phases beside others | Routes with `match.topic` | It runs in the others alone | RZ-CFG-064, a warning |
| No effective `auth`-slot Policy but the one that `mqtt.authentication` of every listener of the Route names, and no `cors`, `cache` or `ai.mcp` | Routes with `match.topic` and no `eventSources` | That Policy ran at CONNECT, and the request skips it | RZ-CFG-064 |
| Not both `eventSources` and `listeners`; `eventSources` only with `match.topic`; beside `match.topic` no criterion but `headers` and `when` | `match.topic` Routes | A message comes from a source or from a listener, and has a topic, headers and no more | RZ-CFG-005 |
| No `redirect` and no `graphql`, and `upstreams` only to `http`, `kafka`, `nats` and `mqtt` ones | `match.topic` Routes | Nobody follows a redirect or reads an answer | RZ-CFG-005 |
| `mqtt` and `mqtts` listeners in `listeners` only for `match.topic` Routes, and only those for them; without `listeners` and `eventSources` of its own, a listener of its kind for every Route, so that a Gateway without listeners has Routes with `eventSources` alone | All Routes | One listener speaks one protocol, and a Route on none gets nothing | RZ-CFG-005 |
| `match.topic` in the form that [Routes of an event source](#routes-of-an-event-source) describes, and one level separator for all sources of a Route | `match.topic` Routes | The Router compares level by level | RZ-CFG-005 |
| No `match.topic` Route as the target of an `ai.mcp` tool | `match.topic` Routes | A call is an HTTP request ([MCP Server](06-ai-llm-gateway.md#mcp-server)) | RZ-CFG-060 |
| Exactly one of `messaging.topic` and `topicExpression` | Broker Upstreams that a Route publishes to or that take dead letters | A message needs a topic | RZ-CFG-005 |
| No `messaging` field that the protocol has [no use for](#message-options), with a value other than its default | `kafka`, `nats` and `mqtt` Upstreams | The field would change nothing | RZ-CFG-005 |
| No `discovery`; no `loadBalancing`, `healthCheck`, Endpoint `weight`, `circuitBreaker.maxConnections` or `circuitBreaker.maxPendingRequests` with another value than the default; and with `kafka` no `retries.retryOn`, and no `retries.backoff` or `retries.budget` with another value than the default | `kafka`, `nats` and `mqtt` Upstreams | Broker clients balance and connect themselves, and [Kafka's repeats itself](#attempts-and-duplicates) | RZ-CFG-005 |
| `retries.hedgeDelay` only on `http`, `graphql` and `grpc` Upstreams, and on a `grpc` one only beside descriptors that give a unary method the `idempotency_level` `NO_SIDE_EFFECTS` or `IDEMPOTENT` | All Upstreams | A Node sends nothing else twice at the same time ([Hedging](09-traffic-management-and-resilience.md#hedging)) | RZ-CFG-005 |
| One protocol across `upstreams`; `composition` steps only to `http` and `ai` Upstreams | All Routes | Dispatch is per Route, and an `ai` step decodes the body it sends ([Several models in one Route](06-ai-llm-gateway.md#several-models-in-one-route)) | RZ-CFG-005 |
| `mirrors` only beside `http`, `grpc` or `graphql` `upstreams`, each to an Upstream of the same protocol | All Routes | A copy goes out as it is ([Mirroring](09-traffic-management-and-resilience.md#mirroring)) | RZ-CFG-005 |
| `grpc.descriptors` of what `match.grpc` names on every Upstream of the Route | `match.grpc` Routes to `grpc` Upstreams with `mirrors` | A mirror gets unary calls alone, and without descriptors a Node knows only those in Connect's unary form ([Mirroring](09-traffic-management-and-resilience.md#mirroring)) | RZ-CFG-066, a warning |
| `match.grpc` only with `grpc` or `http` `upstreams` | All Routes | A gRPC call is forwarded or transcoded, and nothing else answers one | RZ-CFG-005 |
| No `match.graphql` | `match.grpc` Routes, and Routes to a `websocket` Upstream | Neither a gRPC call nor an upgrade carries an operation the match could read, so the Route would match nothing | RZ-CFG-005 |
| `grpc.descriptors` on every Upstream of the Route, which a Node can read and whose [HTTP rules](#http-rules) hold, with a unary method that the Route [can reach](#what-a-route-reaches) by one of them and no two equal rules among those it reaches | Routes matching HTTP criteria to a `grpc` Upstream; `match.grpc` Routes to an `http` Upstream | Transcoding needs descriptors | RZ-CFG-061 |
| A `graphql.supergraph` that parses, and each subgraph it names mapped once to a `graphql` Upstream | Routes with `graphql.supergraph` | Federation plans only against a pinned supergraph | RZ-CFG-062 |
| One query or mutation within the operation limits, and a `target` that names something it selects and, with a supergraph, fits the types of its fields | Routes with `graphql.operation` | A fixed operation fails at validation, never per request | RZ-CFG-005 |

### Termination per protocol

| Event | HTTP and SSE | gRPC | WebSocket | GraphQL operation on a WebSocket | MQTT listener |
|---|---|---|---|---|---|
| Closed `failureMode` in `onChunk` after commit | SSE `error` event, then end | `UNAVAILABLE` in trailers | Close 1011 | An `error` for the operation; the session stays | Not applicable: PUBLISHes run request Phases |
| Chunk or packet over the cap | SSE `error` event, `RZ-RT-013` | `RESOURCE_EXHAUSTED` in trailers, `RZ-RT-013` | Close 1009, `RZ-RT-013` | An `error` with `RZ-RT-013`; the session stays | Over the Maximum Packet Size: DISCONNECT 0x95, or on 3.1.1 closed; no memory for it: PUBACK 0x97, or on 3.1.1 closed, `RZ-RT-004` |
| Upstream failure mid-stream | Error event with an `RZ-UP` or `RZ-AI` code | `UNAVAILABLE` in trailers, `RZ-UP-009`; at the Route `timeout` `DEADLINE_EXCEEDED`, `RZ-UP-003` | Close 1011 | An `error` with an `RZ-UP` code; the session stays | MQTT 5: PUBACK 0x80; 3.1.1: connection closed |
| Retired snapshot, where the session is pinned to it, or Drain | SSE end with a `retry` hint; GOAWAY on HTTP/2 and HTTP/3 | GOAWAY at a Drain; pinned streams end with `UNAVAILABLE`, `RZ-RT-014` or `RZ-RT-016` | Close 1001 | Close 1001 | MQTT 5: DISCONNECT 0x8B; 3.1.1: connection closed |

Sessions keep their snapshot until it retires ([System overview](01-system-overview.md#compile-before-swap)); clients then reconnect. An MQTT connection is pinned to none, and [ends by rules of its own](#mqtt-listeners). [End of an operation](#end-of-an-operation) and [End of a session of operations](#end-of-a-session-of-operations) have the whole of the GraphQL column, for operations over SSE too.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-multi-protocol-14 | Should AMQP (consumer and producer), Azure Service Bus, Google Cloud Pub/Sub, Amazon SNS or Amazon SQS join `Upstream.spec.protocol`? | (a) Not planned in M0 to M5 (current); (b) New values by ADR; (c) Plugins | multi-protocol | No |
| OQ-multi-protocol-19 | Should the embedded broker offer persistent sessions, retained messages or SUBSCRIBE? | (a) No (current); (b) State Store-backed, under pack 8.7 limits; (c) A bridge from an external broker | multi-protocol | No |
| OQ-multi-protocol-20 | Which answer gets a transcoded request that no HTTP rule within the Route's reach matches, or only one for another HTTP method, or whose method streams? | (a) 404 `RZ-RT-001` for all three, with a detail that tells them apart (current); (b) A code of its own, and 405 with `Allow` where only the HTTP method differs | multi-protocol | No |
| OQ-multi-protocol-21 | Should a transcoded request with a query parameter that its message does not declare, such as one that a tracker adds, be refused? | (a) Yes, since a typo is an error then, and a `transform.request` can remove what is known to come (current); (b) No, the parameter is left out; (c) A list in the Upstream names the parameters to leave out | multi-protocol | No |
| OQ-multi-protocol-22 | Should an Upstream choose how its messages look in JSON: default values written, enum values as numbers, names of the `.proto` file? | (a) No, one form for all (current); (b) Fields beside `grpc.descriptors` | multi-protocol | No |
| OQ-multi-protocol-23 | Which body has the response to a transcoded call that fails at the Upstream? | (a) Its `google.rpc.Status` in JSON (current); (b) The object of AIP-193, `error` with the HTTP status, the name of the gRPC status, message and details; (c) A problem document with message and details as extensions | multi-protocol | No |
| OQ-multi-protocol-24 | Should a method without a `google.api.http` annotation have an HTTP form? | (a) No, since a Connect call in JSON on a `match.grpc` Route is a plain POST on `/<service>/<method>` (current); (b) That POST on a Route with HTTP criteria as well, chosen by a field of the Upstream | multi-protocol | No |
| OQ-multi-protocol-25 | How does a Route choose between two services of one set with equal HTTP rules? | (a) By a narrower match, else RZ-CFG-061 (current); (b) By a list of services beside `grpc.descriptors` | multi-protocol | No |
| OQ-multi-protocol-26 | Should a call that streams its replies have an HTTP form? | (a) No (current); (b) One JSON object per line; (c) Server-Sent Events | multi-protocol | No |
| OQ-multi-protocol-28 | Which path has the handshake of a shared connection? | (a) `/`, unless a `transform.request` of the Upstream sets another (current); (b) That of a field in `websocket`, `/` by default | multi-protocol | No |
| OQ-multi-protocol-29 | Should native gRPC be served over HTTP/3, as gRPC-Web and Connect are? | (a) No, `UNIMPLEMENTED` (current); (b) Yes, since HTTP/3 has the streams and trailers it needs | multi-protocol | No |
| OQ-multi-protocol-30 | Should calls in another codec than Protobuf and JSON, such as `application/grpc+thrift`, reach an Upstream? | (a) No, `UNIMPLEMENTED` (current); (b) Yes, as bytes under their own `Content-Type`, on a Route where nothing reads messages | multi-protocol | No |
| OQ-multi-protocol-31 | Which codes do the calls get that the Node cannot take: another codec or compression, no message or a second one, a GET of a method with side effects, a protocol that is broken? | (a) `RZ-RT-001` where gRPC says `UNIMPLEMENTED`, and `RZ-RT-017` for a broken protocol, each with a detail (current); (b) A code of its own for each | data-plane | No |
| OQ-multi-protocol-32 | Should the time that a stream waits for its client count for the bounds of an attempt? | (a) No: they stand still until the Upstream has something to answer (current); (b) Yes, so a client that sends nothing for the Upstream `timeout` gets `RZ-UP-003`; (c) A field of the Upstream | traffic-management-and-resilience | No |
| OQ-multi-protocol-34 | Should a retry wait for the time that a server names in `grpc-retry-pushback-ms` or in a `google.rpc.RetryInfo` detail? | (a) No, only for that of `retry-after` metadata (current); (b) Yes, both under the rules of `Retry-After` | traffic-management-and-resilience | No |
| OQ-multi-protocol-35 | Should a message that is none of its method reach the Upstream on a Route where a Policy reads messages? | (a) No, `RZ-RT-029` before any body Phase (current); (b) Yes, and a Policy that reads it cannot decide | multi-protocol | No |
| OQ-multi-protocol-37 | Should the Node serve the text form of gRPC-Web, `application/grpc-web-text`? | (a) Yes, since the JavaScript client of the gRPC project uses it by default and streams in no other (current); (b) No, `UNIMPLEMENTED`, so its users set the client to the binary form and do without streams | multi-protocol | No |
| OQ-multi-protocol-39 | How does a parameter that only the client sent reach the Upstream beside a GraphQL request? | (a) Through a Policy that writes it (current); (b) Also by its name in a list of `Route.spec.graphql` | multi-protocol | No |
| OQ-multi-protocol-40 | May a page of another origin read an answer that comes before a Route is fixed, such as `PersistedQueryNotFound`? | (a) No, since no Policy runs on it (current); (b) Yes, under the `cors` Policy of the first Route in play | multi-protocol | No |
| OQ-multi-protocol-41 | Which answer gets a client with values that a fixed operation cannot have on its supergraph, by their type or by what the operation costs with them? | (a) 400 `RZ-RT-033` as a problem document, since the client alone can repair its request (current); (b) 502 `RZ-RT-015`, as for a variable without a value | multi-protocol | No |
| OQ-multi-protocol-42 | What becomes of a federated operation when the in-flight ceiling is full for one of its subgraph requests? | (a) That request fails, which is an error in the result (current); (b) The operation ends with 503 `RZ-RT-005` | multi-protocol | No |
| OQ-multi-protocol-44 | Should a HEAD request be transcoded by the rule for GET? | (a) Yes, as a server answers HEAD wherever it answers GET; the call is made for it (current); (b) Only by a rule of the kind HEAD or `*`, else 404 `RZ-RT-001` | multi-protocol | No |
| OQ-multi-protocol-45 | Should a transcoded message take a body in a content coding, in either direction? | (a) No: 400 for a request, and `RZ-UP-004` for the response of an API, which is asked for none (current); (b) gzip, as the messages of a call do | multi-protocol | No |
| OQ-multi-protocol-46 | How does the client of a transcoded request get the trailing metadata of the call? | (a) As trailer fields, which most HTTP clients leave unread (current); (b) As header fields with a prefix, since the response starts only once the call is over; (c) Not at all | multi-protocol | No |
| OQ-multi-protocol-47 | By whose rules is a request transcoded on a Route with several `grpc` Upstreams? | (a) By those of the first one in the list, for the methods that all of them have (current); (b) By those of the Upstream that is picked, so a request may be a call at one and 404 at another | multi-protocol | No |
| OQ-multi-protocol-49 | Which origin was a handshake sent to that comes through a proxy? | (a) The one that a peer in `trustedProxies` reports in `Forwarded`, or in `X-Forwarded-Proto` and `X-Forwarded-Host` (current); (b) Always the scheme and `Host` that the Node got, so a site behind a load balancer that ends TLS needs a `cors` Policy for its own pages | security-and-identity | No |
| OQ-multi-protocol-50 | How long may either side of a GraphQL connection take to begin: a client for its `connection_init`, and a service for its `connection_ack`? | (a) 3 s, the default of the library that defines the protocol ([source](https://github.com/enisdenjo/graphql-ws/blob/master/src/server.ts)), and 5 s, neither configurable (current); (b) A field of `validation.graphql` and one of `Upstream.spec.graphql` | multi-protocol | No |
| OQ-multi-protocol-51 | What does a handshake get that offers no subprotocol the Node speaks, on a Route for GraphQL? | (a) A 101 without a subprotocol and a close frame with 4406, as from the library that defines the protocol (current); (b) 400 `RZ-RT-023` in the place of the 101 | multi-protocol | No |
| OQ-multi-protocol-54 | How long may a query or a mutation on a session take? | (a) As long as over HTTP, by the `timeout` of the Route (current); (b) A time of its own, in a field of `validation.graphql`; (c) As long as its session | multi-protocol | No |
| OQ-multi-protocol-56 | Should a client get the single connection mode of GraphQL over SSE, where one stream has the results of all its operations? | (a) No, one response for each operation (current); (b) Yes, once each request of a client reaches the Node that has its stream | multi-protocol | No |
| OQ-multi-protocol-57 | What becomes of a subscription, and of a query on a session, where a Policy reads the body of a response? | (a) The Policy runs on the result of a query, and refuses a subscription under `failureMode: closed` (current); (b) It runs on neither, so a client on a session or with a subscription gets what the Policy removes over HTTP; (c) As (a), and it runs on each event as on a body, for the types that can | multi-protocol | No |
