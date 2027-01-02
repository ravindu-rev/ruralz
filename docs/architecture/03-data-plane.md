# Data Plane

## Summary

This document specifies Ruralz Gateway (`ruralzd`), the stateless data plane: concurrency bounds, listeners, Route matching, Filter Chain execution through the fixed Phases, Upstream composition and balancing, and configuration snapshot swaps during Hot Reload that drop no in-flight request. It fixes routing precedence, the `transform.request` and `transform.response` `config` schema, the admin API on port 9901, the error format, the `RZ-RT` registry and fail-open or fail-closed behavior per Filter class.

## Scope and non-goals

In scope: one Node, from socket accept to the last `onLog` call, plus configuration activation on it. "Pack N" cites the [foundation pack](../_meta/foundation-pack.md); boundaries come from the [System overview](01-system-overview.md), and kinds and fields from the [Configuration model](02-configuration-model.md), which wins on conflict.

Non-goals, with owners: Policy `config` semantics and retry tuning ([Traffic management and resilience](09-traffic-management-and-resilience.md) and feature documents); Plugin ABI v1 ([WASM plugin system](05-wasm-plugin-system.md)); protocol Phase mappings ([Multi-protocol](07-multi-protocol.md)); AI dialects and Token Budgets ([AI/LLM gateway](06-ai-llm-gateway.md)); the Control Stream ([Control plane and GitOps](04-control-plane-and-gitops.md)); upgrade procedures ([Zero-downtime upgrades and hot reload](../operations/02-zero-downtime-upgrades-and-hot-reload.md)).

## Process and concurrency model

A Node is one `ruralzd` process, identified by `node.id` (a ULID), built with `CGO_ENABLED=0` ([ADR-0001](../adr/0001-implementation-language-go.md)) on `net/http` ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)). It runs in exactly one configuration mode chosen at boot: a watched Bundle directory, an OCI-pulled Revision or the Control Stream.

### Durable and shared state

Ruralz Gateway keeps no durable local state other than its enrollment identity, its Last-Known-Good configuration, disposable caches and, in Control mode, the last published Node count and its revocation list (pack 8.11). All shared or durable runtime state (Rate Limits, Quotas, Token Budgets, cache entries, sessions) lives in the State Store, so Nodes join and leave without coordinating.

| State | Location | Lost on restart? |
|---|---|---|
| `node.id` in `identity/node-id`, written at first boot; the Enrollment identity in `identity/identity.json` | `${RURALZ_DATA_DIR}/identity/` | No |
| Last-Known-Good, candidate and the OCI sequence mark | `${RURALZ_DATA_DIR}/lkg/` ([files](#last-known-good-files)) | No |
| The Node count Ruralz Control last published, in `node-count.json` | `${RURALZ_DATA_DIR}/` | No; used flagged stale until the next one arrives |
| Coordination: `lock` (`flock`), [`holder.json`](../reference/01-cli-and-api-surface.md#rollout-promotion-and-node-verbs), `admin.json` and `handover.sock` | `${RURALZ_DATA_DIR}/` | Rewritten by each lock holder |
| Plugin artifacts, the policy artifacts of `authz.opa` and `authz.cedar` and [content pinned by digest](02-configuration-model.md#content-pinned-by-digest) | `${RURALZ_DATA_DIR}/cache/oci/sha256/` | Disposable; verified again when read, refetched on a miss; after each activation only what the active Revision, the candidate and Last-Known-Good name stays, so a restart needs no pull ([OCI artifact](05-wasm-plugin-system.md#oci-artifact), [OPA and Cedar schemas](08-security-and-identity.md#opa-and-cedar-schemas)) |
| The signed revocation feed of a Control-mode Node | `${RURALZ_DATA_DIR}/revocations.jsonl` ([layout](08-security-and-identity.md#what-a-node-enforces)) | No; verified again when read |
| Snapshots, compiled Plugin code, the [shared data](05-wasm-plugin-system.md#instances-and-requests) of proxy-wasm filters, token buckets, Endpoint health, breakers, pools | Memory | Yes |

Only the lock holder writes `holder.json`, `admin.json`, `lkg/`, `node-count.json`, `revocations.jsonl` and `identity/identity.json`, and replaces `identity/node-id`, with directories 0700 and files 0600. `ruralzd` creates `${RURALZ_DATA_DIR}`, `identity/` and `lkg/` with mode 0700 when missing, and refuses to start (exit 2) when any is not a directory, not owned by the effective user, or world-writable (mode bit 0002, sticky or not), since another user could replace the lock, `holder.json` or Last-Known-Good; group write access is accepted as the operator's choice. This document owns the cache layout. Compiled Plugin code stays in memory, in one wazero `NewCompilationCache()`, never a cache directory, because no signature covers persisted native code; a restart recompiles verified artifacts ([ADR-0004](../adr/0004-wasm-runtime-wazero.md), [WASM plugin system](05-wasm-plugin-system.md#runtime)).

`identity/identity.json`, format `ruralz.identity.v1`, is one file replaced as a whole, so a crash never leaves a key beside another key's certificate. It holds the `node.id`, Cluster and Environment, the private key and certificate chain, the 8091 server CA, the trust root chain, the accepted anchor set and the online keys later sets dropped, the retirement records, and the highest accepted assignment and promotion ([The Node's side](04-control-plane-and-gitops.md#the-nodes-side)). The Node verifies all of it whenever it reads the file, and one that fails counts as no identity, so the Node enrolls again. Its `node.id` wins over `identity/node-id`, which an Enrollment writes after it, and `holder.json` follows a new `node.id` at once.

`node-count.json`, format `ruralz.nodecount.v1`, holds the last published Node count, the Cluster it is for and since when the Node has it. The Node writes it when the count changes, reads it only while enrolled in that Cluster, and drops the count when it enrolls in another one.

`admin.json`, format `ruralz.admin.v1`, says where the lock holder's admin API listens: `addresses`, one IP address with its port for each socket, and `since`, when the file was written. The Node writes it once the sockets listen, replaces it when a Hot Reload moves the admin port, before the former sockets close, and removes it with `holder.json` when its Drain starts. When the file cannot be replaced, the Node removes it, logs that at warn and serves on. The next lock holder removes the file of one that crashed. So while a Node runs, its file never names a socket that is closed, and a client that finds the same file before and after it connects is connected to that Node, not to another process on the port.

### Goroutines

The goroutine `net/http` or quic-go assigns to each request, HTTP/2 stream or HTTP/3 stream pins the snapshot, matches the Route and runs the Filter Chain synchronously. Every goroutine Ruralz starts recovers panics, and [Faults](#faults) says what a panic ends.

| Goroutine | Count | Bound |
|---|---|---|
| Request handler | One per request, HTTP/2 stream or HTTP/3 stream | [Bounded resources](#bounded-resources) |
| Listener accept loop and server shards | One dispatching accept loop per listening socket, and one `Serve` loop for each of its K = 8 server shards (target) | Listeners plus lingering sockets, K + 1 each |
| TLS handshake observer | One per TLS connection over TCP until its handshake ends | Client connections per Node |
| QUIC socket | Five per UDP socket of an `https` listener with `http3: true`: the accept loop, and quic-go's reader, dispatcher and two senders | Those listeners plus lingering sockets and those whose last connections finish |
| QUIC connection | Five per client connection: the one that serves it, and quic-go's event loop, sender, stream accept loop and control stream reader | [Bounded resources](#bounded-resources) |
| HTTP/3 Upstream connection | Seven per connection: quic-go's six, its UDP socket being its own, and one that waits for its end | `circuitBreaker.maxConnections` |
| gRPC Upstream connection | Six per connection, whatever calls it carries: the one that opens it and waits for its end, and grpc-go's reader, writer and three that report its state | `circuitBreaker.maxConnections` |
| Composition step | One per parallel `aggregate` step | `limits.maxCompositionSteps`; one in-flight unit each |
| [Hedge](09-traffic-management-and-resilience.md#hedging) | One per leg whose first attempt has no answer after `retries.hedgeDelay` | `circuitBreaker.maxConnections` and `retries.budget`; no in-flight unit |
| Mirror leg | One per copy in flight of a `Route.spec.mirrors` entry | Each mirror's `maxInFlight` ([Mirroring](09-traffic-management-and-resilience.md#mirroring)); no in-flight unit |
| Stream pump | One per direction of a WebSocket session, and one, for the messages of the client, of a gRPC call the Node streams | The one in-flight unit of the session or call, which covers both directions |
| Goodbye of a `grpc` Upstream | One per call that outlasts [its request](07-multi-protocol.md#the-leg-to-a-grpc-upstream), for 5 s at most (target) | The in-flight unit of the request, which stays with the call |
| Shared WebSocket connection | Three per connection to an Upstream in [multiplexer mode](07-multi-protocol.md#multiplexing): the one that owns it, its reader and its writer | `circuitBreaker.maxConnections`; no in-flight unit |
| MQTT connection, Planned (M4: Event ingress) | One per connection of a device to an [MQTT listener](07-multi-protocol.md#mqtt-listeners), one per message of it that runs, and one on the Node that looks after each Hot Reload whether the sign-ins still hold | `mqtt.maxConnections`, `mqtt.receiveMaximum` |
| Client of a `nats` or `mqtt` Upstream | Six toward NATS, five with `acks: none`, and while its server shuts down twice as many and one more; four toward MQTT | One client for each such Upstream, and the old one beside it over a Hot Reload or a rotation until its messages are confirmed. An idle client holds about 140 KiB toward NATS and 60 KiB toward MQTT (measured), and the library of NATS at most 4 MiB of confirmations that are not read yet |
| Client of a `kafka` Upstream | Four, and up to five more for each broker that it has messages for | One client for each such Upstream, and the old one beside it over a Hot Reload or a rotation until its messages are confirmed; the brokers of its cluster. An idle client holds about 90 KiB (measured) |
| Event source of a `kafka` Upstream, Planned (M4: Event ingress) | Nine, up to four more for each broker that leads partitions of the Node, up to two for each other request that is under way, and one for each record that it works on | One client for each such source, and the old one beside it while a new way to its brokers opens; the brokers of its cluster, and the partitions of its topics. It has two connections and one more for each of those brokers, and for 3 minutes after their last use up to as many again |
| Event source of a `nats` or `mqtt` Upstream, Planned (M4: Event ingress) | Five toward NATS, and up to ten while its server shuts down; four toward MQTT; and one more for each message that it works on | One connection for each such source, and the old one beside it while a new way to its broker opens; its `maxInFlight` |
| Event source, Planned (M4: Event ingress) | One that starts its clients and says whether it runs, one for each client that it ends, and one on the Node that hears of their faults | One for each source of the active Revision, and for one that is gone until its last message has ended; [three clients](07-multi-protocol.md#limits-of-an-event-source) (target) |
| Event source of a Node [for tests](#messages-of-a-test-run), Planned (M4: Event ingress) | One for each message that it works on, and no client | 4 messages on the Node (target) |
| GraphQL session or subscription | Two per session of GraphQL operations and one for each of its operations; one per subscription over Server-Sent Events; three more per subscription whose service is on a socket | The in-flight units of the session and of its operations; the [bounds of a session](07-multi-protocol.md#operations-of-a-session) |
| Post-commit writer | Fixed pool | Queue capacity ([Scalability and distributed state](11-scalability-and-distributed-state.md)) |
| End of a message broker's client | One per client that takes no further message, until it is closed | As many as messages wait for a confirmation, each for the [grace period](07-multi-protocol.md#connections-to-brokers) of 30 s at most (target) |
| Timer of a proxy-wasm filter | One per instance of a filter, which runs its ticks | The instances of the filter's pools ([Instances and requests](05-wasm-plugin-system.md#instances-and-requests)) |
| Start of a proxy-wasm filter | One per instance that starts beside the first one of its pool | The instances of the filter's pools; few of them run at a time ([Start](05-wasm-plugin-system.md#start)) |
| Background | Config loader, Control Stream, discovery, health, secret, JWKS, telemetry, admin | Fixed set |

No request waits on another Node or Ruralz Control, and the request path holds no global lock across I/O: the snapshot pointer, pins and counters are atomics; Endpoint sets and the credential index are copy-on-write; local token buckets sit in 256 shards (target), each a short mutex with CLOCK eviction ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)).

#### Faults

A panic that its own goroutine does not recover ends the process at once, with every request in flight ([source](https://go.dev/ref/spec#Handling_panics)). So each goroutine Ruralz starts recovers, and what a panic ends depends on what the goroutine worked on:

| Work | What its panic ends |
|---|---|
| A Filter, a Plugin or an expression of a Policy | The decision: the Policy cannot decide, and its `failureMode` applies ([Failure semantics](#failure-semantics)) |
| A step of a composition, or a request to a subgraph | That step or request, which has failed |
| A [hedge](09-traffic-management-and-resilience.md#hedging), or the copy for a [mirror](09-traffic-management-and-resilience.md#mirroring) | That attempt or copy. A panic in a hedge that its leg has to wait for, since the first attempt has failed, ends the request |
| Everything else of a request, also on the goroutines that its handler waits for | The request, with 500 `RZ-RT-025` |
| A message of an [event source](07-multi-protocol.md#topic-ingress), Planned (M4: Event ingress) | Its attempt, which has failed with `RZ-RT-025`. Beside an attempt, the step that the Node took: it takes that again after a hold, or the message goes back to its broker. To Kafka none goes back by itself, so its partition stands still until the group gives that to another Node or the source starts anew |
| A WebSocket session, a gRPC call the Node streams, a GraphQL session or subscription | That session, call or subscription, and its client hears of it in the words of its protocol ([Multi-protocol](07-multi-protocol.md)) |
| A request to the [admin API](#admin-endpoints) | That request |
| A connection of a client or a device, to an Upstream, or between the two processes of a handover ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)) | That connection with everything on it. One that was being opened has failed to open |
| The client of a message broker | The connection it has; it opens another one, as after any loss. The goroutine that opens them one after the other belongs to the background |
| An event source, Planned (M4: Event ingress), as the Node starts, looks after or ends its clients | That step: a client that did not start is tried again, and one that ends gives back what it had. The goroutine that takes these steps belongs to the background |
| One try of what the Node repeats or can do without: a health check, a DNS lookup, a list or watch of EndpointSlices, the fetch of a key set or an Upstream credential, the revalidation of a cache entry, a post-commit write, the start of a Plugin instance, a probe of the watchdog, an export of telemetry, a write of Last-Known-Good | That try, which has failed like any other |
| Loading, compiling and activating a Revision, also on the goroutines that share the work | That Revision, with RZ-CFG-045 ([Activation](#activation)), or with RZ-CFG-047 where the compiler panics on a Plugin |
| Closing what a snapshot leaves behind | That one resource; the others close |
| The background: every loop, queue and timer that serves no single request, connection or try | The Node, which drains |

The request goroutine recovers a fault in request handling outside the Filter Chain itself: it logs the panic with its stack and the request's trace ID at error, releases the pin, the in-flight unit and the pooled request state, and answers 500 `RZ-RT-025` with a problem document when nothing was written yet, else aborts with `http.ErrAbortHandler`, which resets the HTTP/2 or HTTP/3 stream or closes the HTTP/1.1 connection. The 500 counts in the request, listener and Node response metrics and ends the server span; `onLog`, the access record and `/tap` do not run on the state a fault left. A request that finds no published snapshot, possible only around shutdown, gets 503 `RZ-RT-016`.

A goroutine that another one waits for hands its panic on. The first panic ends the context of all goroutines that share the work, and once they have ended it goes on in the goroutine that waits for them, with the stack of the place where it happened. So it climbs to the work that the table names, and is logged there once. `runtime.Goexit` and a panic with `http.ErrAbortHandler`, by which a handler cuts off its own response, keep their meaning on the way.

The record of a panic has the stack of its place and the type of its value. The value itself could hold a part of a request or a secret, so no record has it, no error of a try that failed and no line of `ruralzd` on standard error. Only what Go's own runtime says of a panic that it raised stands beside the type, such as `runtime error: index out of range [3] with length 3`, since it has numbers and names of types alone.

Nobody waits for a goroutine that outlives the call which started it, or for the callback of a timer. The part of the Node that it belongs to hears of its panic instead, and ends with it. A callback that only ends a context, moves a deadline, closes a connection, wakes a goroutine or sets a flag needs no such owner.

The `ruralzd` supervisor treats a part that stops after boot as fatal: a Node-wide Component whose `Run` returns, the admin server's `Serve` failing outside shutdown, the retirer, the Upstream manager or another background loop returning, or a panic in a background goroutine is logged at error, starts a Drain on the normal timeline and ends with exit 1, so the process manager restarts the Node. A panic of the boot, or in the handling of a signal, does the same. A step of the Drain that panics keeps no later step from running and makes the exit code 1. So does a panic after the Drain, which goes to standard error as well, since the log ends with the Drain.

The goroutines that `net/http`, quic-go, grpc-go, rueidis, wazero and other libraries start are theirs, and a panic there that the library does not recover ends the process. On them Ruralz recovers where its code serves a request, and where it opens a connection for the library, to an Upstream or the State Store, which has then failed to open.

Ruralz Control draws the same lines and stops in an order of its own ([Faults](04-control-plane-and-gitops.md#faults)). A command of `ruralz` that panics ends with exit code 2, no result ([Exit codes](../reference/01-cli-and-api-surface.md#exit-codes)). `repocheck` refuses a goroutine of a binary that does not recover ([Ruralz-specific checks](../engineering/02-repository-layout-and-conventions.md#ruralz-specific-checks)).

### Plugin host

Plugins run under wazero ([ADR-0004](../adr/0004-wasm-runtime-wazero.md)) with Plugin ABI v1 ([ADR-0005](../adr/0005-plugin-abi-v1.md)). The config loader compiles each digest once, since wazero's cache does not lock during compilation ([source](https://github.com/wazero/wazero/blob/main/cache.go)). `api.Function.Call` is not goroutine-safe, so each call takes its own instance from a bounded, pre-instantiated pool ([source](https://github.com/wazero/wazero/blob/main/api/wasm.go)), or rejects with `RZ-PLG-<NNN>` after at most 1 ms (target). A filter of the proxy-wasm ABI keeps each request on one instance, which serves many requests in turn and for which a request waits up to `limits.timeout` ([Instances and requests](05-wasm-plugin-system.md#instances-and-requests)). Each instance's memory allocator holds its `limits.memoryBytes`, since the runtime's page limit is wazero's 4 GiB default ([source](https://github.com/wazero/wazero/blob/main/config.go)); pool sizing belongs to [WASM plugin system](05-wasm-plugin-system.md).

### Anatomy of a request

*Figure 1: a request through Ruralz Gateway from listener to Upstream and back.*

```mermaid
sequenceDiagram
    autonumber
    participant C as Client
    participant L as Listener
    participant R as Router
    participant FC as Filter Chain
    participant SS as State Store
    participant UL as Upstream layer
    participant UP as Upstream
    C->>L: connect, TLS and ALPN
    L->>L: admit under connection and in-flight ceilings, read headers
    L->>R: pin the active snapshot
    R->>R: listener, host, path, then methods, headers and when
    alt no Route matches
        R-->>C: 404 with RZ-RT-001
    else Route fixed
        R->>FC: onRequestHeaders in Filter class order
        FC->>SS: at most one blocking call per Policy
        SS-->>FC: result, or failureMode at the deadline
        alt a Filter or Plugin short-circuits, or the Route redirects
            FC->>FC: onResponse on the generated response
            FC-->>C: generated response
        else forwarded
            FC->>FC: onRequestBody if subscribed, then onRoute
            FC->>UL: onUpstreamRequest for each leg attempt
            UL->>UP: pick Endpoint, check breaker, send on a pooled connection
            UP-->>UL: status and headers
            UL->>FC: onUpstreamResponseHeaders, retry only if replayable
            FC->>FC: onUpstreamResponseBody if subscribed, then onResponse
            FC-->>C: response headers, now committed
            loop each SSE event, WebSocket message or token chunk
                UP-->>UL: chunk
                UL->>FC: onChunk when subscribed
                FC-->>C: chunk
            end
        end
    end
    FC--)SS: onLog, then asynchronous settlement and cache store
    L->>L: release the pin and in-flight unit
```

### Bounded resources

Every queue, buffer, pool, connection and stream has a ceiling, so overload yields a fast `RZ-RT-<NNN>` or `RZ-RL-<NNN>` rejection. `http.Server` fields are set once at start (configurability: OQ-data-plane-1).

| Resource | Ceiling |
|---|---|
| `ReadHeaderTimeout` | 10 s (target) |
| `IdleTimeout` | 120 s (target) |
| Body reads and response writes | 10 s deadlines (target) from admission through `http.ResponseController` ([source](https://pkg.go.dev/net/http#ResponseController)), then the Route `timeout` plus the 5 s pre-routing write deadline (target), so the Route deadline alone ends the request and the Node writes the 504 `RZ-RT-007` or `RZ-UP-003` it produces, which a socket deadline at that instant would reset or, through net/http's background read of an HTTP/1.1 connection, end as a request whose client left; server `ReadTimeout` and `WriteTimeout` unset. Expiry resets the HTTP/2 or HTTP/3 stream or closes the HTTP/1.1 connection, so a blocked handler, even an `RZ-RT-005` one, frees its pin, unit and goroutine, a stalled body read or response write 5 s after the Route deadline. After a write timed out, every later write on the connection fails at once, so the close of a TLS connection sends no `close_notify`, which a peer that stopped reading would hold for its 5 s write deadline |
| One write of a stream | 30 s (target) on the Node clock, its flush included. A stream's Route deadline may lie hours ahead, so this bounds what a client that stops reading holds: its HTTP/2 or HTTP/3 stream is reset or its HTTP/1.1 connection closed, and its Upstream request ends with it. No code is recorded, since a client's pace is no failure. A WebSocket session has the `websocket.writeTimeout` of its Upstream instead, and a session of GraphQL operations these 30 s. |
| Pre-routing responses | `RZ-RT-001`, `RZ-RT-002`, `RZ-RT-005`, `RZ-RT-006` and `RZ-RT-017` get a 5 s write deadline (target), and each write lasts until the client took the response or the deadline ended it, its flush included. Over HTTP/1.1 it begins with what is left of a short request body, which `net/http` reads first ([Streaming](#streaming)): the client has 4 s (target) to send it, and one that is slower gets the response all the same, with which its connection ends. A client whose time for the body was over before gets none of the 4 s, and the response goes out at once: one that let the wait for its GraphQL operation run out (`RZ-RT-031`), and one whose request the [ending protocol](#why-no-in-flight-request-is-dropped) ended. Past 2,000 such writes at once (target), the handler aborts with `http.ErrAbortHandler` without writing. `RZ-RT-005` writes no access record and no `/tap` event, so overload adds no log work ([Access logs](10-observability.md#access-logs)) |
| Client connections per Node | 20,000 connections (target); a counting `net.Listener` takes a slot after each `Accept` returns, so an idle listener holds none; at the ceiling it holds the connection it accepted until a slot frees and calls `Accept` again only then, so each listener waits with at most one connection beyond the ceiling |
| HTTP/2 streams per connection | `HTTP2Config.MaxConcurrentStreams` 250 (target) |
| HTTP/2 unread request data | `HTTP2Config.MaxReceiveBufferPerConnection` 256 KiB and `MaxReceiveBufferPerStream` 64 KiB (target) ([source](https://go.dev/doc/go1.24)) |
| HTTP/2 frame read buffer | `HTTP2Config.MaxReadFrameSize` 16 KiB (target), the protocol minimum; flow control does not cover HEADERS frames ([source](https://raw.githubusercontent.com/golang/go/master/src/net/http/http.go)) |
| Per-connection memory | About 592 KiB before a handler runs (hypothesis): header ceiling, HTTP/2 receive buffer, frame buffer, 16 KiB of serve and frame-reader stacks, 48 KiB of TLS and `bufio` buffers |
| HTTP/3 connections | Each QUIC connection takes 40 of the 20,000 connection slots (target) before its handshake, so at most 500 are open; with fewer slots free a new QUIC connection is refused before any stream, with `CONNECTION_REFUSED`, and its client stays on TCP. The Node closes a QUIC connection that has carried no request for `IdleTimeout` |
| QUIC handshakes | A handshake ends when it is not complete after `ReadHeaderTimeout`, and after half of it when the client is silent. From 64 handshakes under way on the Node (target), a new client first proves its address with a Retry (RFC 9000 section 8.1.2), so forged addresses never hold the slots of more connections than that |
| HTTP/3 streams per connection | quic-go `MaxIncomingStreams` 32 (target) for requests and `MaxIncomingUniStreams` 3, the client's control stream and its two QPACK streams. At most 32 handlers run per connection too (target): a client may open a new stream once both halves of an old one ended, which the old one's handler can outlive, and its request then waits for a handler to return |
| HTTP/3 unread request data | quic-go `MaxConnectionReceiveWindow` 1 MiB and `MaxStreamReceiveWindow` 256 KiB (target); QUIC flow control counts every stream byte, HEADERS frames included (RFC 9000). What nobody has read waits in the packets in which it came, so it takes more memory than the window has bytes. The Node counts this memory for each connection, data behind a gap included, and closes a connection past 4 MiB (target) with `H3_EXCESSIVE_LOAD` and a warning in its log that names the client's address. That leaves room for a full window of packets of a usual size, which takes 1.5 MiB (hypothesis). What came of a request and was not read is dropped as its handler returns, and so is what still comes from [some browsers](07-multi-protocol.md#http3) |
| HTTP/3 header reads | quic-go reads a stream's headers before the handler runs ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)), so the `http3.Server` gets the `ReadHeaderTimeout` and `MaxHeaderBytes` of this table: a stream whose headers are not complete `ReadHeaderTimeout` after it opened is reset. Its `MaxHeaderBytes` is 512 bytes lower, since quic-go reads a header block into a buffer that doubles until the block fits with 512 bytes to spare |
| HTTP/3 body reads and response writes | The deadlines of bodies, responses and pre-routing responses above, through the same `http.ResponseController`. quic-go returns from a write with up to a packet of it still to be sent, to which no deadline applies, so a flush and the end of a response also write an empty frame of a reserved type (RFC 9114 section 7.2.8), which clients ignore, and wait until the client gave credit for it: a response of any length ends with its deadline |
| HTTP/3 per-connection memory | About 23 MiB (hypothesis), which equals 40 × 592 KiB: 9.25 MiB before a handler runs, which are 32 streams at the 256 KiB header ceiling, the 1 MiB receive window, and 256 KiB of QUIC, TLS and packet buffers; and the 14.5 MB of the next row. Unread request data takes at most 3 MiB beside its window (target) |
| HTTP/3 unacknowledged response data | At most 14.5 MB of a connection (hypothesis): quic-go keeps what it sent until the client acknowledged it, within its congestion window. Of a TCP connection the kernel keeps it |
| Per in-flight unit | Its header block with the request target, at most `limits.maxRequestHeaderBytes`, plus 64 KiB of copy buffers, 32 KiB for each direction (hypothesis), over HTTP/2 too ([Upstream HTTP versions](07-multi-protocol.md#upstream-http-versions)). In their place a call to a `grpc` Upstream has at most 128 KiB, for what comes of its messages before the Node asks for it and for what waits to go out (hypothesis) ([Memory of messages](07-multi-protocol.md#memory-of-messages)). |
| In-flight units per Node | 20,000 (target): one per request, parallel step, GraphQL subgraph fetch, GraphQL operation on a WebSocket session and MCP tool call, none per mirror leg or WebSocket connection that sessions share, taken by an atomic add; the [sign-in of a device](07-multi-protocol.md#mqtt-listeners) holds one too, for 10 s at most (target), Planned (M4: Event ingress); a session or stream holds one for both directions, and leaves it to the [goodbye](07-multi-protocol.md#the-leg-to-a-grpc-upstream) of a `grpc` Upstream; when full, 503 `RZ-RT-005` at once, never queued, and for a subgraph fetch an [error in the result](07-multi-protocol.md#errors-in-a-result) with that code |
| Long-lived operations per Node | `limits.maxLongLivedPercent` of the in-flight units, default 50%, so 10,000 (target): the rule below |
| Header block | `Server.MaxHeaderBytes` 256 KiB (target), counting the request target: `net/http` counts the HTTP/1.1 request line, and in HTTP/2 every field of the header list, pseudo-header fields included |
| Upstream response header block | `Transport.MaxResponseHeaderBytes` 256 KiB, the same ceiling (target); a larger block fails the attempt as a protocol error (error kind `reset`). Each step of a `sequential` composition keeps its block, since a later step may read it, and one of an `aggregate` that has ended only the fields that the [merge](#merge-rules) reads |
| Upstream response data that nobody has read | 256 KiB of each response over HTTP/2 or HTTP/3 (target), through `HTTP2Config.MaxReceiveBufferPerStream` and quic-go's `MaxStreamReceiveWindow`, whose size is OQ-data-plane-22. A connection has room for all of its responses at once, so one that its client does not take never holds up another. An HTTP/2 connection also holds a buffer as long as the longest frame that came, at most 64 KiB (target), through `HTTP2Config.MaxReadFrameSize`. Over HTTP/1.1 the kernel holds what waits, as the next row says |
| Kernel: what a client sent and nobody has read | `SO_RCVBUF` of 256 KiB (target), whose size is OQ-data-plane-22, on each TCP socket that listens, the admin port's included, on Linux. Every connection has it from the socket, so it holds before the Node accepts one, whatever protocol it speaks. The Node reads nothing behind an HTTP/1.1 request that it answers, and no more of a body than the Upstream takes, so what comes waits as long as the client likes. By itself the kernel lets it be as much as `net.ipv4.tcp_rmem` allows, after an upload that the Node read fast, and for packets with little data in any case, since it counts the memory of the packets. How it takes the value is in the next row |
| Kernel: what an Upstream sent and nobody has read | `SO_RCVBUF` of 256 KiB (target) on each connection that speaks HTTP/1.1, on Linux, set once the protocol is known, so a session that the connection is upgraded to has it as well. The kernel takes twice the value, 512 KiB (target), since it counts what packets need besides their data ([source](https://man7.org/linux/man-pages/man7/socket.7.html)), so somewhat more than 256 KiB of a response may wait there. It cuts the value to `net.core.rmem_max`, by default 208 KiB before Linux 6.18 ([source](https://github.com/torvalds/linux/blob/v6.12/include/net/sock.h)) and 4 MiB since ([source](https://www.kernel.org/doc/html/latest/admin-guide/sysctl/net.html)). An HTTP/2 connection, one to a `grpc` Upstream included, keeps the kernel's own bound: the Node reads it at once whatever its clients take, and one bound would hold for all of its responses together. So does a connection that WebSocket sessions share |
| Kernel: what the Node wrote and has not been sent | 128 KiB of each connection to a client or an Upstream (target), through `TCP_NOTSENT_LOWAT` on Linux ([source](https://www.kernel.org/doc/html/latest/networking/ip-sysctl.html)); a write waits while more is there. What was sent and awaits its acknowledgment comes on top, as much as the way to the peer takes, so a peer far away gets a large message as fast as without the bound. A peer that goes silent leaves at most what `net.ipv4.tcp_wmem` allows, until TCP gives up on it ([Kernel memory](../operations/03-capacity-planning.md#kernel-memory)) |
| Bodies and buffered bytes | `limits.maxRequestBodyBytes`, `limits.maxResponseBodyBytes`, step `maxBodyBytes`; `limits.maxBufferedBytes`, reserved as bytes arrive and before anything is built from them ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)) |
| Mirror legs | Each Route mirror's `maxInFlight`, default 1,000 (target), counted across Hot Reloads; a request's body copy, one whatever its mirrors, is reserved from `limits.maxBufferedBytes` as its bytes arrive and released when the last mirror ends; a copy past either is dropped with a counter, never delaying or failing the primary request ([Mirroring](09-traffic-management-and-resilience.md#mirroring)) |
| One streamed chunk | `limits.maxChunkBytes`, default 1 MiB (target), and 48 KiB for a WebSocket or gRPC message that is decompressed (target), reserved from the stream share while held |
| Captured AI content | A sixteenth of `limits.maxBufferedBytes` (target), reserved before a prompt or an answer is copied for a span, which holds no text where there is no room ([Content capture](10-observability.md#content-capture)) |
| Shared WebSocket connection | The envelope that it reads, at most six times `limits.maxChunkBytes` plus 32 KiB (target), and 48 KiB where the Upstream agreed on compression (target). Of each session on it, one message waits for the Upstream. For the client one is on its way and one waits behind it, or as many as fit in `limits.maxChunkBytes`; one more ends that session ([Sessions on a shared connection](07-multi-protocol.md#sessions-on-a-shared-connection)). All of it is reserved from the stream share while held. |
| A GraphQL request, beside its body | 64 KiB for the beginning of a body that the Router reads (target), until the last byte of it went on; until the checks of an operation have ended, its document and the canonical text; until the request ends, the query string that goes to a service ([What a request becomes](07-multi-protocol.md#what-a-request-becomes)); the values of the variables of a [fixed operation](07-multi-protocol.md#fixed-operations), at most 4 times `limits.maxRequestBodyBytes` (target). All of it is reserved from `limits.maxBufferedBytes`. |
| A federated GraphQL operation | [What it becomes](07-multi-protocol.md#what-a-request-becomes), whose texts have at most 4 times `limits.maxRequestBodyBytes` (target), until its result is made. [Its result](07-multi-protocol.md#results) and the answers of its subgraphs, each of the two within `limits.maxResponseBodyBytes`, and the values of those answers, at most 4 times that (target). All of it is reserved from `limits.maxBufferedBytes`, as much as it takes in memory. As many results are made at a time as the Node has in-flight units. |
| A session of GraphQL operations | 32 KiB (target), and up to `limits.maxChunkBytes` while the Node acts on a message of its client. Each of its operations has [its own share](07-multi-protocol.md#operations-of-a-session) beside that, and at most twice `maxSessionOperations` of them hold one at a time (target). |
| GraphQL plans and registered documents | 32 MiB for each of the two caches (target), the entry used longest ago leaving first. An operation is planned outside any budget, in about 50 MB at the bounds of one operation (hypothesis), at most half as many at a time as the Node has CPUs, at least one (target) ([Planning](07-multi-protocol.md#planning)). The plans that operations run also take memory of `limits.maxBufferedBytes`, each once however many operations run it, since the cache can let go of a plan that is in use. |
| Plugin memory | Plugin `limits.memoryBytes`, Gateway `limits.maxPluginMemoryBytes` |
| Upstream connections and queue | `circuitBreaker.maxConnections`, `maxPendingRequests`. The client of a message broker has a few connections to each of its brokers, whatever the load |
| Post-commit writes, `/tap` buffers | Fixed capacity, dropped with a counter |
| Messages that a broker has not confirmed | 1,024 for each `kafka`, `nats` or `mqtt` Upstream (target) over all snapshots that have it; one more gets 503 `RZ-UP-012` at once ([Connections to brokers](07-multi-protocol.md#connections-to-brokers)). The value, and the key and the headers that came of the request, stay reserved from `limits.maxBufferedBytes` until the client of the broker reads them no longer, which may be after the request |
| Messages of event sources | One at a time for each partition of Kafka, else the `maxInFlight` of the source, each with an in-flight unit while it runs. What was fetched is reserved from `limits.maxBufferedBytes`, for Kafka the `maxFetchBytes` of the source and else each message before its first attempt. Where that has no room, one message of a source that is over the limits of a request is beside it, Planned (M4: Event ingress) ([Limits of an event source](07-multi-protocol.md#limits-of-an-event-source)) |
| Messages of a [test run](#messages-of-a-test-run) | 4 at a time (target), each no larger than its event source reads, Planned (M4: Event ingress) |
| MQTT connections | `mqtt.maxConnections` of each listener, within the client connections above; one more is closed before its TLS handshake. On each at most `mqtt.receiveMaximum` messages at a time, Planned (M4: Event ingress) ([MQTT listeners](07-multi-protocol.md#mqtt-listeners)) |
| Retired snapshots | K = 2 (target), plus at most one closing or ending |
| File descriptors | Go raises the soft `RLIMIT_NOFILE` to the hard limit at start ([source](https://go.dev/doc/go1.19)); at start and at each activation `ruralzd` logs a warning when it is below the client and admin connection ceilings, 20,256 (target), plus the active Revision's summed `circuitBreaker.maxConnections` and a 1,024 reserve (target), which the few connections to message brokers come out of. The T5 unit sets `LimitNOFILE=65536` ([T5](../operations/01-deployment-topologies.md#t5-and-t6-vms-with-systemd-and-edge-sites)) |
| Memory of the Go runtime | A soft limit, near which the garbage collector runs more often ([source](https://go.dev/doc/gc-guide)): `GOMEMLIMIT`, or where that is unset, 90% (target) of the lowest memory limit of the Node's cgroup and those above it, which `ruralzd` sets at start and logs ([Capacity planning](../operations/03-capacity-planning.md#formulas)) |

Worst-case Node memory sums connections at 592 KiB (about 11.3 GiB), in-flight units at 320 KiB under the header maximum of OQ-data-plane-1 (about 6.1 GiB, or 7.3 GiB where all of them are calls to `grpc` Upstreams), 2,000 pre-routing rejections at 256 KiB (about 0.5 GiB), `maxBufferedBytes`, `maxPluginMemoryBytes` and (K + 2) snapshots: about 19 GiB plus snapshots, fitting a 32 GiB Node (hypothesis) per [Capacity planning](../operations/03-capacity-planning.md), else the connection ceiling is lowered first. A QUIC connection costs at most its 40 slots of 592 KiB and the 3 MiB that unread request data may take beside its window, so `http3: true` adds at most 1.5 GiB to this sum, for 500 QUIC connections (hypothesis).

Responses that no client takes come on top of that sum. Where every unit has one, they hold 4.9 GiB if they came over HTTP/2 or HTTP/3, and 9.8 GiB in the kernel if they came over HTTP/1.1 (hypothesis). What the kernel holds toward 20,000 clients of one response each is 3.8 GiB more, and what those clients sent and nobody has read another 9.8 GiB, so all of it is 38 GiB or 43 GiB (hypothesis). A 32 GiB Node holds neither, so one that must live through that has more memory or a lower connection ceiling.

A **long-lived operation** is a WebSocket session, a gRPC call the Node streams, an SSE response or a GraphQL subscription operation. Together they hold at most `limits.maxLongLivedPercent` of the Node's in-flight units, so open sessions never starve ordinary requests; one past the share gets 503 `RZ-RT-005` before commit, or a GraphQL `error` on its session. The operation's own unit moves into the share at the moment the Node knows what it is:

| Operation | Counted when |
|---|---|
| WebSocket session | The upgrade request is admitted |
| gRPC call | The match fixes a method the Node streams, which over HTTP/2 is every call without descriptors ([Method types](07-multi-protocol.md#method-types-retries-and-balancing)) |
| SSE response | The Upstream's response headers say `text/event-stream` |
| AI request | The surface decoder reads that the client asks for a stream, before a Token Budget reserves |
| GraphQL subscription | The operation is admitted, on a WebSocket session or over SSE |

A download without `Content-Length`, however long, counts as an ordinary request, and so does an event stream the Response Cache serves, all of which the Node holds already. The share is taken of the in-flight ceiling in force: a handover, which lowers that by the units the other process holds, lowers the share with it.

Whether overload keeps the fixed in-flight ceiling or moves to an adaptive limiter is OQ-data-plane-18; whether listeners bound concurrent TLS handshakes, so a burst of new connections cannot slow established traffic, is OQ-data-plane-19.

## Listeners and protocols

Listeners come from `Gateway.spec.listeners` with `protocol` `http` or `https`, or `mqtt` or `mqtts`, Planned (M4: Event ingress), a required `port`, `hostnames` and `tls`; Routes bind through `Route.spec.listeners` (default all that their `match` fits). A listener binds every interface; with `RURALZ_BIND_LOOPBACK=true` ([pack section 2](../_meta/foundation-pack.md#2-canonical-names)) it binds 127.0.0.1 and, where the host has IPv6, ::1, one socket per address, and the admin listener does the same. Sockets use `SO_REUSEPORT` for Zero-Downtime Upgrades ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)). A lock holder that is not a handover successor first binds each listener port and the admin port it does not serve yet without `SO_REUSEPORT`, closing that probe at once without listening, so a port another process listens on, such as a second `ruralzd` with another `RURALZ_DATA_DIR`, refuses the boot (exit 1) or the Revision (RZ-CFG-039) instead of joining that process's reuseport group; the probe sets `SO_REUSEADDR`, as every listening socket does, so connections an earlier process left in `TIME_WAIT` never fail it. A Hot Reload never mutates a running server: an added or changed listener binds a new socket before the swap, without listening on Linux, and listens on a new server right after it; a bind failure rejects the Revision with the transient RZ-CFG-039. A changed client-certificate request mode starts a new server on the same socket. An `mqtt` or `mqtts` listener keeps its socket over a change of its `mqtt` fields, which hold for the connections that come then. Those that it has stay or end by [rules of their own](07-multi-protocol.md#mqtt-listeners). Validation refuses two listeners on one `port`, or one on the admin port, with RZ-CFG-005 ([Gateway](02-configuration-model.md#gateway)); activation refuses either with RZ-CFG-039 as a backstop. An accept error other than a closed socket, such as running out of file descriptors, is retried after 5 ms, doubling up to 1 s (target).

| Protocol | Detection | Implementation | Planned |
|---|---|---|---|
| HTTP/1.1 | Default | `net/http` `Server` | |
| HTTP/2 over TLS | ALPN `h2` on `https` | `net/http`, `HTTP2Config` | |
| h2c | Prior knowledge on `http`; no `Upgrade: h2c` | `net/http` `UnencryptedHTTP2` | |
| HTTP/3 | UDP on the `https` port when `http3: true` | quic-go `http3`, off in FIPS builds | |
| gRPC, gRPC-Web, Connect | `Content-Type` on a `match.grpc` Route; the query for a Connect GET | The Node reads the calls and writes the messages of the answers, `connectrpc.com/connect` the header section and the end of each | |
| WebSocket | `Upgrade: websocket` on a matched Route | `coder/websocket` | |
| SSE | `text/event-stream` response | `http.ResponseController` flushing | |
| GraphQL | A matched Route to `graphql` Upstreams or with `graphql.supergraph` | A reader and checks of Ruralz's own; for a supergraph, the `graphql-go-tools` engine on what they wrote | |
| MQTT 5 and 3.1.1 | A connection to an `mqtt` or `mqtts` listener | Ruralz's own server ([MQTT listeners](07-multi-protocol.md#mqtt-listeners)) | Planned (M4: Event ingress) |
| Messages of Kafka, NATS JetStream and MQTT brokers | No listener: the Node connects to the Upstream of an [event source](07-multi-protocol.md#topic-ingress) | `franz-go`, `nats.go`, `paho.golang` | Planned (M4: Event ingress) |

h2c is prior knowledge only ([source](https://go.dev/doc/go1.24)); the `x/net/http2` `Server` is deprecated ([source](https://github.com/golang/go/issues/78064)), so HTTP/2 is configured only through `HTTP2Config`. `net/http` tells h2c from HTTP/1.1 by a first read of the 14 bytes that open the preface alone, under the `ReadHeaderTimeout` deadline it sets at accept ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/server.go)), so the first read of an `http` listener's connection takes up to 4 KiB, `net/http`'s read buffer, and keeps for the next reads what `net/http` did not ask for: a first request that reached the socket whole as that deadline passed is read whole. Read 14 bytes at a time, its request line would end at a read that meets the deadline, and `net/http` would answer the 14 bytes as the whole line with a plain 400 and close.

A header block above the 256 KiB process ceiling (target) is refused before any handler with a plain 431, by `net/http` or, over HTTP/3, by quic-go. Below it, the handler returns 431 `RZ-RT-002` as a problem document for a block over the pinned snapshot's `limits.maxRequestHeaderBytes` or more than 256 field lines (target); a larger Revision value is capped, as a degraded state. Both limits count the request target with the fields: the HTTP/1.1 request line, or the HTTP/2 and HTTP/3 pseudo-header fields, so one number bounds the method, host, path and query with the headers, as every CEL expression reads them ([Limits](02-configuration-model.md#limits)). The handler counts one size for every protocol, the field-list size of RFC 9113 ([source](https://www.rfc-editor.org/rfc/rfc9113.html#section-6.5.2)): each field line's name and value plus 32 bytes, with `:method`, `:scheme`, `:authority` and `:path` counted as four field lines, also for HTTP/1.1, so the 32 bytes also cover the comma and space that join repeated fields in CEL's `request.headers`. The 256-line cap counts the field lines `net/http` or quic-go parsed, pseudo-header fields excluded and a joined `Cookie` as one.

Conflicting framing and hop-by-hop fields are never forwarded. On HTTP/1.1, `net/http` answers a coding other than `chunked`, or more than one `Transfer-Encoding` field line, with a plain 501 before any handler, and reads a request carrying both `Transfer-Encoding: chunked` and `Content-Length` by its chunked framing alone, dropping `Content-Length` as RFC 9112 section 6.3 requires of an intermediary that forwards it, so the Upstream request carries one framing of the Node's own ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/transfer.go)); on HTTP/2 and HTTP/3, `Transfer-Encoding` makes the request malformed: `net/http` answers it with a plain 400, and quic-go resets its stream with `H3_MESSAGE_ERROR`. Conflicting framing that still reaches the handler gets 400 `RZ-RT-017`: a `Transfer-Encoding` other than exactly `chunked` or beside `Content-Length`, and `Content-Length` field lines that disagree with the length `net/http` framed the request by, such as an HTTP/2 value that is not a decimal number ([HTTP intermediary behavior](07-multi-protocol.md#http-intermediary-behavior)). `CONNECT` and the asterisk form `OPTIONS *` match no Route, so they get 404 `RZ-RT-001`; client listeners set `http.Server.DisableGeneralOptionsHandler`, so `net/http` never answers `OPTIONS *` itself ([source](https://pkg.go.dev/net/http#Server)). Multi-protocol's [HTTP intermediary behavior](07-multi-protocol.md#http-intermediary-behavior) gives the other cases of HTTP/1.1, HTTP/2 and HTTP/3: expectations, upgrades, 1xx, trailers, `Via`, request-target forms, `Host` and `HEAD`.

HTTP/3 uses quic-go v0.67.x, pre-1.0 with `http3` API breaks on minor releases such as v0.63.0, behind the API of `internal/gateway/listener/h3`, which names no quic-go type ([source](https://github.com/quic-go/quic-go/releases/tag/v0.63.0)), with 0-RTT off ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)). An `https` listener with `http3: true` also binds a UDP socket per address on its port, probed, bound and steered in the steps of its TCP sockets. Both sides share the certificates, the client-certificate request mode, the `hostnames` and the handler; HTTP/3 needs TLS 1.3 whatever `tls.minVersion` says. quic-go asks the kernel for UDP buffers of 7 MiB (target), and the Node logs a warning when a receive buffer is smaller, since a burst then loses packets.

One UDP socket carries every QUIC connection of its port, so it ends in another way than a TCP one. A listener that is removed or turns `http3` off, which leaves its TCP sockets as they are, refuses new QUIC connections at once, sends GOAWAY on the open ones and closes the socket once the last of them ended. A Hot Reload that replaces the listener loses its QUIC connections (OQ-data-plane-16), and a binary upgrade those of the old process (OQ-system-overview-18): once the port is steered to the new socket, the kernel gives it their packets, so they get GOAWAY and are closed at the end of the 3 s linger (target).

With `http3: true`, the `https` listener adds `Alt-Svc: h3=":<port>"; ma=3600` (target) to every HTTP/1.1 and HTTP/2 response of the handler, after `onResponse` and in place of an `Alt-Svc` field of the Upstream, which names another server's ports. No HTTP/3 response carries the field, nor does an answer that `net/http` writes before any handler, such as a plain 431; a listener without `http3` passes the Upstream's field on. `<port>` is the listener's `http3AdvertisedPort`, by default its `port`: behind a balancer that maps UDP 443 to 8443, an operator sets 443, the port clients reach. HTTPS DNS records are left to operators. A Node in FIPS 140-3 mode refuses `http3: true` ([FIPS build](08-security-and-identity.md#fips-build)), so it never advertises HTTP/3. When a Revision turns `http3` off, the header stops at once; a client with a cached entry falls back to TCP after a failed QUIC attempt until `ma` expires.

Each `https` listener picks a certificate by SNI from `tls.certificates`; `GetCertificate` reads `secretRef` values from the secret store and other TLS settings from the current snapshot, so reloads and rotations reach new handshakes only.
The Route `timeout` bounds a whole SSE stream or WebSocket, so streaming Routes need a large value. Time-to-first-byte and idle limits are OQ-data-plane-10.

## Router

The Router maps a request to exactly one Route from pre-body data: listener, host, path, method, headers, gRPC service and method, and CEL `match.when` over `request` (without body), `source` and `now` (pack 4).

`match.graphql` is the one criterion that reads the body. Where every other criterion of the next Route holds and it has this one, the Router reads the operation of the request, in the query string of a `GET` or in a prefix of the body of a `POST`, at most 64 KiB within 1 s (target), reserved from `limits.maxBufferedBytes`, and matches on it ([Route selection by operation](07-multi-protocol.md#route-selection-by-operation)). A prefix it cannot reserve is 503 `RZ-RT-004`, one that does not arrive in time 408 `RZ-RT-031`, and a needed field beyond it 413 `RZ-RT-032`. The prefix is read once: the body Phases and the Upstream get the body from its first byte. A request that carries no operation, such as that of a browser that opens the page, goes past every Route with `match.graphql`. A gRPC, gRPC-Web or Connect call in JSON goes past them too, and the next Route that matches it gets it only with `match.grpc`: one without ends the match with no Route.

### Compiled structure

The config loader compiles one Router per listener, and per event source (Planned (M4: Event ingress)), into the snapshot:

1. **Host tables.** An exact-host hash map (lowercased, port stripped), a wildcard table of `*.` suffixes by length, and an any-host list. A `match.hosts` entry holds at most one leading `*.` label and no other `*`, else RZ-CFG-005; `*.` matches one or more leading labels, never the bare suffix. Listener `hostnames` take the same forms and bound every Route of the listener: a host outside them reaches no Route.
2. **Path index per host entry.** A segment trie for `exact`, `template` and `prefix` (on segment boundaries), then `regex` with the standard `regexp` package, then Routes without `path`.
3. **Candidate filters.** `methods`, `headers`, `grpc` (exact `/service/method`, or a `/service/` prefix without `method`) and the compiled `when` ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)). A CORS preflight, an `OPTIONS` request with `Origin` and `Access-Control-Request-Method` fields, meets `methods` when they list the method it asks for (the first field line) or `OPTIONS`, so it reaches the Route of the actual request, whose `cors` Policy answers it ([CORS](#cors)), and a Route that serves `OPTIONS` itself still receives it; `when` still sees `request.method` `OPTIONS`. `graphql` comes last, so no body is read for a candidate that another criterion rules out. A preflight carries no operation, so it meets only Routes without `graphql`.
4. **Topic index**, Planned (M4: Event ingress). The Router of an `mqtt` or `mqtts` listener or of an event source has only `match.topic` Routes, and no other Router has one: a trie over the levels of a topic, then `headers` and `when` ([Routes of an event source](07-multi-protocol.md#routes-of-an-event-source)).

Paths are normalized first, from the escaped target, for the Router, CEL, `authz.*`, logs, `/tap` and the forwarded request. `%00`, a raw or encoded backslash or another encoded control byte is 400 `RZ-RT-017`, and `net/http` refuses a raw control byte or an invalid escape before any handler, with a plain 400 on HTTP/1.1 and `RST_STREAM` `PROTOCOL_ERROR` on HTTP/2, as quic-go does on HTTP/3 with a reset of the stream, `H3_MESSAGE_ERROR`; otherwise unreserved escapes are decoded and dot segments removed (RFC 3986), clamping at `/`, and `%2F` never splits a segment. Hosts are case-insensitive, paths case-sensitive; repeated and trailing slashes are kept, significant for `exact` and `template`.

### Precedence

Two Routes with identical match criteria on a common listener are rejected at validation (RZ-CFG-023); each listener's Router compiles only its own Routes. Other overlaps resolve by this total order, highest first:

| Rank | Criterion | Order within the criterion |
|---|---|---|
| 1 | Host tier | Exact host, then wildcard host with the longer suffix first, then no `hosts` |
| 2 | Path tier | `exact`, then `template`, then `prefix`, then `regex`, then no `path` |
| 3 | Within `template` | Segment by segment from the left; a literal beats a `{param}` |
| 4 | Within `prefix` | Longer prefix first |
| 5 | Constraint count | More of `methods`, `headers`, `grpc`, `graphql`, `when` set first; each counts once, whatever it holds |
| 6 | One method or operation | A Route that names the method in `grpc`, or the operation in `graphql`, before one that does not, such as one that names the service or the type alone |
| 7 | Members of `graphql` | More of `operationType` and `operationName` set first; a Route without `graphql`, or with an empty one, sets none |
| 8 | Tie-break | `metadata.name` in byte order |

Names thus never decide between two Routes that differ in `match.graphql` alone and both match an operation: the Route that sets the type and the name comes first, then the name alone, then the type alone, then an empty `match.graphql`, then none.

Topics, Planned (M4: Event ingress), are ordered as templates are, level by level from the left: a literal before `{name}`, and `{name}` before `{name...}`, then ranks 5 and 8. A message whose topic no Route takes gets `RZ-RT-001`.

Regex specificity is undecidable, so `regex` paths are ordered only by ranks 5 to 8. The Router picks the first candidate whose remaining criteria match, falling through when `methods`, `headers`, `grpc` or `graphql` fails or `when` is false; none left gives 404 `RZ-RT-001`. `when` sees the candidate's template captures as `request.pathParams`. A `match.when` runtime error returns 500 `RZ-RT-006` without fallthrough, so an erroring guard cannot divert traffic to a less protected Route. The span is `ruralz.route.match`.

*Figure 2: Route selection from a request's headers, and from its GraphQL operation where a Route compares it.*

```mermaid
flowchart TD
    req["Request headers, normalized host and path"] --> lis["Routes bound to this listener"]
    lis --> cand["Candidates from exact host, wildcard host and any-host tables"]
    cand --> order["Order by host tier, then path tier: exact, template, prefix, regex"]
    order --> next{"Next candidate?"}
    next -- "none left" --> nf["404 with RZ-RT-001"]
    next -- "yes" --> crit{"methods, headers and grpc match?"}
    crit -- "no" --> next
    crit -- "yes" --> when{"match.when"}
    when -- "false" --> next
    when -- "runtime error" --> err["500 with RZ-RT-006, no fallthrough"]
    when -- "true or absent" --> gql{"match.graphql, on the operation read"}
    gql -- "no" --> next
    gql -- "refused or not read" --> ref["GraphQL error, 408, 413 or 503, no fallthrough"]
    gql -- "yes or absent" --> win["Route fixed for this request"]
```

### Worked example: routing precedence

Six Routes share the `https` listener:

| Route | `hosts` | `path` | `methods` |
|---|---|---|---|
| `orders-export` | `api.shop.example` | `exact: /v1/orders/export` | GET |
| `orders-get` | `api.shop.example` | `template: /v1/orders/{orderId}` | GET |
| `orders-summary` | `api.shop.example` | `template: /v1/orders/{orderId}/summary` | GET |
| `orders-any` | `api.shop.example` | `prefix: /v1/orders` | Any |
| `tenant-wild` | `*.shop.example` | `prefix: /v1` | Any |
| `fallback` | Any host | `prefix: /` | Any |

| Request | Winner | Why |
|---|---|---|
| `GET api.shop.example/v1/orders/export` | `orders-export` | Exact beats template (`orderId=export`) |
| `POST api.shop.example/v1/orders/export` | `orders-any` | Both GET Routes fail `methods` |
| `GET api.shop.example/v1/orders/42` | `orders-get` | Template beats prefix |
| `GET api.shop.example/v1/orders/42/summary` | `orders-summary` | Only the four-segment template matches |
| `GET eu.shop.example/v1/orders/42` | `tenant-wild` | The wildcard host matches |
| `GET shop.example/v1/orders` | `fallback` | `*.shop.example` never matches the bare suffix |
| `OPTIONS api.shop.example/v1/orders/42/summary` with `Origin` and `Access-Control-Request-Method: GET` | `orders-summary` | A CORS preflight meets `methods` that list the method it asks for or `OPTIONS` |

## Filter Chain execution

A Filter is a built-in Go implementation and a Plugin a sandboxed WASM one; a Policy configures either. Each Route's effective Filter Chain is resolved at validation by pack 8.12 ([Attachment and precedence](02-configuration-model.md#attachment-and-precedence)) into one ordered array per Phase, plus one per Upstream leg. A Phase with no subscriber costs one nil check.

### Phases

The fixed Phases run in this order: `onRequestHeaders → onRequestBody → onRoute → onUpstreamRequest → onUpstreamResponseHeaders → onUpstreamResponseBody → onResponse → onLog`, plus the streaming hook `onChunk`.

| Phase | Runs | May short-circuit? |
|---|---|---|
| `onRequestHeaders` | Once, after the Route is fixed | Yes |
| `onRequestBody` | Once, if subscribed, within the gate caps | Yes |
| `onRoute` | Once; picks an Upstream leg or `AIModel` candidate | Yes |
| `onUpstreamRequest` | Per leg attempt, including retries and steps | Yes; ends that leg |
| `onUpstreamResponseHeaders` | Per leg attempt | No; before commit, may answer in the place of the response, or request a retry or Provider Fallback |
| `onUpstreamResponseBody` | Per leg, if subscribed | No; may answer in the place of the response |
| `onResponse` | Once, before headers reach the client | No; may answer in the place of the response; last status change |
| `onLog` | Always, after the response; read-only | No; failures reach telemetry only |
| `onChunk` | Per chunk, if subscribed | No; may end the stream |

On a session of GraphQL operations, some of these Phases run once for the session and the others for each operation on it ([Filter Chain applicability per protocol](07-multi-protocol.md#filter-chain-applicability-per-protocol)).

`onUpstreamResponseHeaders` runs for every attempt that was sent, also one that got no response (a connect, TLS, reset or timeout error), so a Policy can request a retry or Provider Fallback after a failed attempt too: there, CEL `response` is null and `error.kind` names the failure, the Policy's message is an empty response (status 0, header edits reach nothing), and a closed failure ends the leg with 502 `RZ-RT-012`. An attempt the client cancelled runs it not, and neither does one that lost to the other of a [hedged](09-traffic-management-and-resilience.md#hedging) leg, whose two attempts never run Phases at the same time. Each attempt that `onUpstreamRequest` lets through reaches the transport-time signing hook last, after the attempt's last `onUpstreamRequest` Filter or Plugin and right before it is sent (pack 8.12): every request-signing Policy of the leg that runs on it, such as `auth.upstream-sigv4`, signs the request in place, so the attempt's header and body transforms are signed and nothing changes the request once signed. The hook call is one more call of the Policy in `onUpstreamRequest`, timed and under a span of its own, and its cannot decide is the Policy's failure in that Phase: under the closed-only upstream-auth class, 401 `RZ-AUTH-020` ends the leg before any byte is sent, without a retry. After `onResponse` the request handler writes the `RateLimit-Policy` and `RateLimit` fields the `ratelimit` and `quota` Policies recorded, on every response, generated ones included ([RateLimit response headers](09-traffic-management-and-resilience.md#ratelimit-response-headers)).

### Ordering

Within a Phase, Policies run by Filter class (cors, auth, authz, admission, validation, cache, upstream-auth, transform, custom), then scope (Gateway, Route, Upstream), then position in `spec.policies` (pack 8.12). Response Phases run in reverse; `onLog` keeps request order. A Policy's `when` is evaluated once, before its first Phase.

### Short-circuit

Any Filter or Plugin in a request Phase (`onRequestHeaders` through `onUpstreamRequest`) MAY produce a response; execution skips to `onResponse` and `onLog`. `onResponse` runs the full response chain on generated responses, so CORS and security headers reach a 401, except `transform.response`, `auth.jwt-sign`, `cache` and `ai.semantic-cache`; `cache` still runs on a response the Node generates for a failed Upstream leg, to serve stale under `stale-if-error`. After a request-path revalidation, the `cache` Policy may serve a stored response in place of the leg's response or failure before any `onResponse` Policy runs: the stored response a selecting 304 refreshed, or a `stale-if-error` answer to a 500, 502, 503 or 504. A response the Response Cache serves, a hit, a stale or coalesced reuse, such a revalidated or `stale-if-error` answer, a 206 range answer or a client-validation 304, is no generated error, unlike its 416 `RZ-RT-026` problem document for an unsatisfiable range: the cache stores the leg's response before any client `onResponse` Policy changed it, so such a response runs the whole response chain, `transform.response` included, and every client response Policy acts on it as on an Upstream response ([Response caching](09-traffic-management-and-resilience.md#response-caching)). A Semantic Cache hit runs the whole response chain, too, `onChunk` included ([Semantic Cache](06-ai-llm-gateway.md#semantic-cache)). A redirect Route answers in the same way once `onRequestHeaders` has run: its redirect is the generated response, and `onRequestBody`, `onRoute` and the Upstream layer never run ([Redirects](09-traffic-management-and-resilience.md#redirects)).

In `onUpstreamRequest` a short-circuit ends only that leg, refining pack 4 for multi-leg Routes: a composition step records the generated response as its result, and a non-2xx one fails a merged or non-final step with its own status and code ([Failures and partial responses](#failures-and-partial-responses)). One with an error code fails a request to a subgraph with that code, and one without is the subgraph's answer ([Subgraph requests](07-multi-protocol.md#subgraph-requests)). A short-circuit for a [hedge](09-traffic-management-and-resilience.md#hedging) ends the hedge alone, unless the first attempt of its leg has failed by then.

A Policy of a response Phase MAY answer in the place of an uncommitted response that it does not let go on, as `ai.guardrail` does with the answer of a model in `onResponse`, and as a Plugin of the proxy-wasm ABI may ([Phases and callbacks](05-wasm-plugin-system.md#phases-and-callbacks)). In `onUpstreamResponseHeaders` and `onUpstreamResponseBody` the answer ends the leg: no attempt follows, and no other Policy of that Phase runs. In `onResponse` the response is a generated one from there on, and the Policies that still have to run do so as on any other. Metrics, traces and the access log count the answer of a Plugin as a short-circuit, in the Phase in which it came.

*Figure 3: Filter Chain execution with ordering, short-circuit and failureMode.*

```mermaid
flowchart TD
    start["Route fixed, snapshot pinned"] --> order["Within each Phase: Filter class, then scope, then list position"]
    order --> rh["onRequestHeaders"]
    rh --> rb["onRequestBody, if subscribed"]
    rb --> ro["onRoute: pick leg or AIModel candidate"]
    ro --> ur["onUpstreamRequest, per leg attempt"]
    ur --> fwd["Upstream layer forwards"]
    fwd --> urh["onUpstreamResponseHeaders"]
    urh --> retry{"Retry or fallback allowed before commit?"}
    retry -- "yes" --> ur
    retry -- "no" --> urb["onUpstreamResponseBody, if subscribed"]
    urb --> resp["onResponse, reverse order"]
    rh -. "short-circuit" .-> resp
    rb -. "short-circuit" .-> resp
    ro -. "short-circuit" .-> resp
    ur -. "short-circuit" .-> resp
    resp --> commit["Headers committed"]
    commit --> chunk["onChunk per event, message or token chunk"]
    chunk --> log["onLog, request order, read-only"]
    rh -. "cannot decide" .-> fm{"failureMode"}
    fm -- "closed" --> gen["Generated error response"]
    fm -- "open" --> skip["Skip the Policy, continue"]
    gen --> resp
```

### CORS

A `cors` Policy answers the CORS protocol of the Fetch standard in its Filter class, first in a Phase, so a preflight never reaches authentication. A request without `Origin` is no CORS request. A CORS preflight, an `OPTIONS` request with `Origin` and `Access-Control-Request-Method`, is answered in `onRequestHeaders`: 204 with `Access-Control-Allow-Origin`, `Access-Control-Allow-Methods` (`allowMethods`), `Access-Control-Allow-Headers` (`allowHeaders`), `Access-Control-Allow-Credentials` (when `allowCredentials`), `Access-Control-Max-Age` (`maxAge` in whole seconds) and `Vary: Origin, Access-Control-Request-Method, Access-Control-Request-Headers` when the origin is allowed, the requested method is in `allowMethods` and every field name in `Access-Control-Request-Headers` is in `allowHeaders` (ignoring case), else 403 `RZ-RT-008` without CORS fields. A browser lists only CORS-unsafe request headers there, so without `allowHeaders` only requests whose headers are all CORS-safelisted pass. With `*` in `allowHeaders` any field names pass and `Access-Control-Allow-Headers` is `*`, followed by `Authorization` when the preflight asks for it, because a browser never lets `*` cover `Authorization`. Any other request with `Origin` passes on whatever its origin, the handshake of a WebSocket session aside, and the browser withholds the response unless it allows the origin: when the origin is allowed and the method is in `allowMethods`, `onResponse` sets `Access-Control-Allow-Origin`, replacing an Upstream's value, `Access-Control-Allow-Credentials` when `allowCredentials`, and `Access-Control-Expose-Headers` (`exposeHeaders`, or `*` when it holds `*`), generated responses included.

An origin is allowed when `allowOrigins` lists it byte for byte, `null` included, or holds `*`; `Access-Control-Allow-Origin` is `*` when `allowOrigins` holds `*`, else the request's origin. The wildcards `*` and the `null` origin are for requests without credentials: a browser does not honor them for credentialed requests, so validation refuses them with `allowCredentials: true`. Methods match byte for byte. `onResponse` adds `Origin` to `Vary` on every response of the Route, CORS request or not, unless `Vary` lists `Origin` or `*`, so caches keep the variants apart. The fields and their validation are registered in the [Configuration model](02-configuration-model.md#registered-from-feature-documents).

A browser holds a WebSocket session to none of this, so the Policy does. In `onRequestHeaders` it refuses the handshake of each page that a browser would not let read the response to any other such `GET`: one whose origin is not allowed, one where `allowMethods` lacks `GET`, and one that sends credentials without `allowCredentials: true`. The answer is 403 `RZ-RT-008`, and the rule is one for every session, whether an Upstream answers its handshake or the Node. A page of the origin that the handshake was sent to passes without it. Where the Node answers, it checks the fields of the 101 too ([Pages of other origins](07-multi-protocol.md#pages-of-other-origins)).

### Streaming

Bodies stream unless the gate and tee rules of [Body buffering and limits](02-configuration-model.md#body-buffering-and-limits) require reading them whole. A declared `Content-Length` above `limits.maxRequestBodyBytes` gets 413 `RZ-RT-003` before the handler reads any of the body: on HTTP/1.1, `net/http` sends it at once and closes the connection after it when the request expects `100-continue` or more than 256 KiB of the body remain, and otherwise first reads and discards the rest of the body, keeping the connection ([source](https://github.com/golang/go/blob/release-branch.go1.27/src/net/http/server.go)); otherwise `limits.maxBufferedBytes` is reserved in 32 KiB increments as bytes arrive (target), and in the same increments for decoded values, before the decoder takes the memory for them, and for whatever else is built from a body. A failed reservation fails a gate with 503 `RZ-RT-004`, or a step under its `optional` rule. Gates cannot take the stream share, 25% of `limits.maxBufferedBytes` (target), so gate traffic never ends a stream.

A streamed request body is cut where it passes `limits.maxRequestBodyBytes`, also while an attempt sends it: that attempt ends without retry and counts as no Upstream failure, in neither the breaker nor passive ejection, and the client gets 413 `RZ-RT-003` before commit, or a reset stream after commit. On HTTP/1.1, `net/http` then reads and discards up to 256 KiB of the rest of the body: a body that ends within it keeps the connection, and any other closes it after the 413.

The handler copies an unsubscribed response body as it arrives and flushes after every Upstream read when the response has no `Content-Length` or is `text/event-stream`; any other response it leaves to the buffering of `net/http` ([source](https://pkg.go.dev/net/http#ResponseController.Flush)).

`onChunk` is the streaming hook for five sources:

- **SSE**. One chunk per event, Upstream to client, flushed through `http.ResponseController`.
- **WebSocket**. One chunk per reassembled message: client messages run the chain in request order, Upstream messages in response order.
- **gRPC**. One chunk per message of a call the Node streams: client messages in request order, Upstream messages in response order.
- **GraphQL subscriptions**. One chunk per resolved event of an operation, over WebSocket and SSE alike, and one for the result of a query or a mutation on a session or for a [client of events alone](07-multi-protocol.md#clients-of-events-alone).
- **LLM token streams**. One chunk per provider event after dialect normalization ([AI/LLM gateway](06-ai-llm-gateway.md)). The Token Budget guard counts output tokens locally and ends the stream past the output cap ([ADR-0014](../adr/0014-ai-api-surface.md), pack 8.9).

A subscribed stream, and every gRPC call the Node streams, whose messages it reads whole, reserves 32 KiB (target) before commit, from the stream share or else from free general budget, and fails with 503 `RZ-RT-004` where neither has room; the default 128 MiB share alone admits about 4,000 (hypothesis). Each chunk is processed on its stream's goroutine and forwarded before the next is read, so a slow reader applies flow control. A larger chunk grows the reservation toward the `limits.maxChunkBytes` cap, from the stream share, then free general budget; if neither covers it, the stream pauses reading until bytes free up, within the Route `timeout`. A stream that waits keeps no bytes another one waits for, so two of them never block each other. A session on a [shared WebSocket connection](07-multi-protocol.md#sessions-on-a-shared-connection) reserves as a subscribed stream does, but a message for its client never waits for bytes, since those of other clients are behind it: without them the session ends.

A chunk toward the client passes the Upstream-scope Policies of its leg, then those of the client chain, each in response order; one toward the Upstream passes them the other way round, in request order. The calls of one request never overlap, those of both directions included, since its Policies share the request's state. A Policy may replace a chunk, take it out, or end the stream behind it. A stream that ended or closed forwards nothing more, not even a chunk its other direction still holds, so no chunk passes a Policy by.

A chunk over the cap ends the stream under any `failureMode` with `RZ-RT-013`: an SSE `error` event, WebSocket close 1009, gRPC `RESOURCE_EXHAUSTED` in the trailers, or a GraphQL `error` for that operation ([Termination per protocol](07-multi-protocol.md#termination-per-protocol)); a response the Route reads whole, still uncommitted, is 502 `RZ-RT-013`. Unsubscribed streams copy through one 32 KiB buffer per direction (target); `onChunk` never calls the State Store (pack 8.7).

### Error handling

A Filter returns continue, respond, or cannot decide (a failed or timed-out State Store call or remote dependency, a Plugin trap or limit, or a runtime error in a Policy `config` CEL field), and `failureMode` then applies ([Failure semantics](#failure-semantics)). Other CEL fields follow the Configuration model's [CEL table](02-configuration-model.md#allowed-places). Each failure increments `ruralz_filter_failures_total` ([Observability](10-observability.md)) and marks the span `ruralz.filter.<name>`.

### Headers Policy

A `headers` Policy removes, sets and adds header fields with the `config` and validation the [Configuration model](02-configuration-model.md#policy) fixes. Each side runs only when it holds an entry, in the Phase of its scope:

| Side | Gateway and Route scope | Upstream scope |
|---|---|---|
| `config.request` | `onRequestHeaders`, on the client request | `onUpstreamRequest`, on each attempt's outgoing request |
| `config.response` | `onResponse`, on the client response, generated responses included | `onUpstreamResponseHeaders`, on each attempt's response; an attempt that got no response is left alone, since its edits reach nothing |

A side evaluates every `valueExpression` first, over the message as it reached the Policy, then applies `remove[]`, `set[]` and `add[]`, so no entry reads another's output and a failure edits nothing. Names compare ignoring case and are written in canonical form; lines a header map holds for one field under keys that differ only in case are first merged under the canonical key, its own lines first, so `remove[]` leaves no line behind and `add[]` appends after every line. A computed value is trimmed of spaces and tabs, and an empty result sets an empty field. A CEL runtime error, or a computed value with a control byte other than a tab or over 8 KiB (target), is cannot decide: under `closed`, 503 `RZ-RT-011` in a request Phase and 502 `RZ-RT-012` in a response Phase; under `open`, the Policy is skipped. The Policy never calls the State Store.

### Transform Policies

`transform.request` and `transform.response` rewrite bodies, headers, the query string and the request path with CEL and regular expressions instead of a template language. This section authors their `config` schema (pack 3) for registration by the [Configuration model](02-configuration-model.md#policy), with a CEL row per expression field. A transform whose `config` needs the body is a gate ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)): one with `body`, `arrayOps[]`, `replace[]`, a `set[]` or `remove[]` entry with target `body`, or a CEL field that reads `request.body` or `response.body`. Any other transform runs at its Phase while the body streams on.

| Field | Contents | `transform.request` | `transform.response` |
|---|---|---|---|
| `body` | CEL; a top-level string is written as its UTF-8 bytes, bytes as they are, any other value as JSON | Builds the forwarded request body | Builds the response body |
| `contentType` | An RFC 9110 media type, else RZ-CFG-005; default `application/json` | Sets `Content-Type` whenever `body` is set, so a string result such as a SOAP envelope names its own, as `text/xml` | Same |
| `set[]` | `target`, `name`, `valueExpression` (CEL) | `target` is `header`, `query`, `body` or `path`; copies body fields into headers or the query string, or rewrites the path | `target` is `header` or `body` |
| `remove[]` | `target`, `name` | Drops a header, query parameter or body path | Drops a header or body path |
| `arrayOps[]` | `op` (`move`, `append` or `delete`), `from`, `to` | Array operations on body paths | Same; the Flatmap row |
| `replace[]` | `path`, `pattern`, `replacement`, `literal` | Replaces matches in the string at `path`, or in the raw body when `path` is absent | Same |

**JSON writing.** `body` writes a result other than a top-level string or bytes in the transform body form of the CEL module: map keys in ascending byte order, int, uint and bool keys written as strings, the numbers of a map or list decoded from a body verbatim, int, uint and double as JSON numbers, so a number selected on its own, as CEL reads it, is written as its int or double, nested bytes as base64, timestamps as RFC 3339 and durations as proto3 JSON strings. NaN, an infinity, invalid UTF-8 in a string, a duplicate key or a value without a JSON form is cannot decide (`result_type`), and a string or bytes result under a JSON `contentType`, `application/json` or a `+json` type, must parse as one JSON value as a body is read (valid UTF-8, no duplicate member name, at most 64 levels deep), else cannot decide (`invalid_value`). Body operations edit a copy of the decoded body that keeps each object's member order and each number's text, a new member going to the end of its object, and write it compactly without HTML escaping; a body no operation changed keeps its bytes, and a body they write where there was none takes `Content-Type: application/json`.

**Paths.** A body `name`, `path`, `from` or `to` is a dot path into the JSON body, the syntax composition `target` uses too ([Merge rules](#merge-rules)). `.` separates segments, and `\.`, `\*` and `\\` write a literal dot, star or backslash; an empty segment, an unescaped `*` inside a longer segment, or another backslash escape, is RZ-CFG-005. A numeric segment, all digits, indexes an array and names a key on an object, so `items.007` is element 7 of an array. `*` matches every element of an array, in order, so `move` from `items.*.sku` to `skus` flattens each item's `sku` into one array: in `name`, `path` and `from` an operation acts on each match, over a missing or empty array `*` matches nothing, and in `to` it is RZ-CFG-005. `set[]` creates missing objects; `remove[]`, `replace[]`, `move` and `delete` on a missing path do nothing, and so does an `append` whose `from` matches nothing. A path through a scalar, `*` on a value that is not an array, a member name on an array or an index past an array's end in the path `set[]`, `move` or `append` writes, and a `replace[]` path at a value that is not a string are cannot decide (`path_error`).

**Operations.** A Policy applies `body`, then `arrayOps[]`, `set[]`, `remove[]` and `replace[]`, each list in order. Every CEL field reads the body as it reached the Policy, so no entry reads another's output, and a later Policy in the chain sees the rewritten body.

- `set[]` with target `body` writes its `valueExpression`'s `dyn` result as `body` writes a nested value; with target `header`, `query` or `path` the result is a string.
- `move` takes the value at `from`, or the array of a `*` path's matches, out of the body and writes it at `to`, replacing what `to` held. `append` adds the value or matches at `from` to the end of the array at `to`, creating the array when `to` is missing and keeping `from`; a `to` that holds something other than an array is cannot decide (`path_error`). `delete` removes the elements `from` names from their array, later elements moving up, and a member it names from its object. `move` and `append` need `from` and `to`, `delete` only `from`; anything else is RZ-CFG-005.
- `pattern` is RE2 syntax, compiled at validation by the standard `regexp` package, which has no backreferences and matches in time linear in the input; `replacement` refers to groups as `$1`; the `${1}` form needs the `$${1}` escape of [Environment substitution](02-configuration-model.md#environment-substitution). With `literal: true`, `pattern` and `replacement` are plain strings.

**Headers and query.** In both types, a `set[]` or `remove[]` entry with target `header` follows the [headers Policy](#headers-policy) rules the Configuration model fixes: a `name` that is not an RFC 9110 token of at most 256 bytes (target), or that the Node manages, is RZ-CFG-005, and so are `content-encoding` and the body digests (`Content-Digest`, `Repr-Digest`, `Digest`, `Content-MD5`) in a Policy that rewrites the body; names compare ignoring case, lines held under keys that differ only in case merge into the canonical key, `set[]` leaves one field line and `remove[]` none; a computed value is trimmed of spaces and tabs, an empty one sets an empty field, and one with a control byte other than a tab, or over 8 KiB (target), is cannot decide. A `transform.request` entry with target `query` takes the same name and value caps. Query names compare after decoding, as `request.query` reads them (percent escapes and `+` decoded): `remove[]` drops every occurrence of the name, and `set[]` replaces every occurrence with one parameter at the first one's place, else appends it. Names and values a Policy writes are percent-encoded per RFC 3986, every byte outside the unreserved set, a space as `%20`; untouched parameters keep their bytes. The message keeps in mind which parameters a Policy wrote, since a Route that takes GraphQL operations sends on no others ([Reading a document](07-multi-protocol.md#reading-a-document)).

**Path target.** A `transform.request` `set[]` entry with target `path`, at most one per Policy, takes no `name` and rewrites the forwarded path with its string result. The result starts with `/`, holds no `?` or `#`, is at most 8 KiB (target), and passes the hardening of the client path ([Router](#router)): a longer result, or one with a `.` or `..` segment, also spelled `%2E`, `%00`, a raw or encoded backslash, another control byte or an invalid escape, is cannot decide (`invalid_value`). The path is forwarded in the Router's normalized form, which is at most 8 KiB too. `remove[]` with target `path` is RZ-CFG-005. At Gateway or Route scope the rewrite reaches every plain `upstreams` leg and the `request.path` that later Policies' CEL and composition `pathExpression`s read, a step still sending its own path; at Upstream scope it rewrites only its attempt's path. The Router's match, `authz.*` decisions taken before it, the access log and `/tap` keep the client's path.

| Type and scope | Phase | CEL variables | Output cap |
|---|---|---|---|
| `transform.request` at Gateway or Route | `onRequestBody`, once | Base, with `request.body` | `limits.maxRequestBodyBytes` |
| `transform.request` at Upstream | `onUpstreamRequest`, per leg attempt, from the same buffered input each time | Base, with `request.body`; `upstream` | `limits.maxRequestBodyBytes` |
| `transform.response` at Gateway or Route | `onResponse`, after any composition merge | Base; `response`, with `body` and `code` | `limits.maxResponseBodyBytes` |
| `transform.response` at Upstream | `onUpstreamResponseBody`, per leg | Base; `response`, with `body`; `upstream` | Step `maxBodyBytes`, else `limits.maxResponseBodyBytes` |

*Base* is the Configuration model's set ([Variables](02-configuration-model.md#variables)). `request.body` and `response.body` are JSON as `dyn`, and null for a body that is empty, in a content coding, not valid JSON or without a JSON media type. A body has one when its `Content-Type` is one field line whose whole value is one well-formed media type ([source](https://www.rfc-editor.org/rfc/rfc9110.html#section-8.3.1)), `application/json` or a `+json` type, with any parameters. On a Route that reads `request.body`, a request body with a JSON media type that is not strict JSON (valid UTF-8, no member name twice in one object, at most 64 levels deep) gets 400 `RZ-RT-028` before a Policy reads it, whatever that Policy's `failureMode`. The same refusal meets one whose `Content-Encoding` names a coding other than `identity`, since bytes that are JSON as they come can stand for other content that the Upstream decodes from them, and a body whose `Content-Type` is not one well-formed media type but names a JSON one in any part between two commas, commas in quotes included: `text/plain, application/json` is JSON to an Upstream that takes the last part. It covers several field lines, a list on one line, into which a proxy may join them ([source](https://www.rfc-editor.org/rfc/rfc9110.html#section-5.3)), and a malformed value, such as one with an unterminated quoted string; where no part names JSON, the body is not JSON. A Route reads `request.body` where one of its CEL fields does, or one of the `messaging` fields of an Upstream in its `upstreams` ([Publishing from HTTP](07-multi-protocol.md#publishing-from-http)), or where a Policy on its client leg or on an Upstream leg reads the JSON body without CEL: an `authz.opa` or `authz.cedar` Policy that decides in `onRequestBody` ([OPA and Cedar schemas](08-security-and-identity.md#opa-and-cedar-schemas)), and a `transform.request` with `arrayOps[]`, `replace[]` with `path`, or a `set[]` or `remove[]` entry with target `body`, unless its `body` builds a new one. So does a Route that transcodes requests, unless the message takes the body as it is ([Transcoded requests](07-multi-protocol.md#transcoded-requests)). Any other Route forwards such a body unchanged. On a body that is null but not empty only header, query and path operations, a `body` that ignores it and `replace[]` without `path` apply, the last one unless the body has a content coding, whose bytes hold no text to match. In `onUpstreamRequest`, `request` describes the attempt's outgoing request as it reached the Policy: its method, headers, query, path and current body, which for a step, a [fixed operation](07-multi-protocol.md#fixed-operations) or a [transcoded](07-multi-protocol.md#httpjson-transcoding-and-reflection) request are not the client's. Reading an XML response is OQ-data-plane-17.

**Absent, partial and empty bodies.** On a response that cannot have content, to a HEAD or with status 1xx, 204 or 304, `body` and every body operation are skipped and header operations still apply. A 206 holds a part of a body, where an operation may not find what it finds in the whole, so a Policy with `body` or a body operation cannot decide on one. None of its Upstreams was asked for a part ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)). On any other status the body is whole, and a `Content-Range` means nothing ([source](https://www.rfc-editor.org/rfc/rfc9110.html#section-14.4)). On any other empty body, `remove[]`, `replace[]` with `path`, `move` and `delete` do nothing, and `set[]` and `append` start from an empty object.

**Formats.** `replace[]` without `path` matches the bytes of the body in the media type and character set that the Upstream gave it. Where an Upstream offers several media types, a `headers` Policy that sets `Accept` holds it to the one the pattern is for.

**Validators.** A response whose body a transform rewrote turns a strong `ETag` weak, prefixing `W/`, and loses `Accept-Ranges`, as its bytes no longer equal the Upstream's.

**Limits.** Each CEL field has the Configuration model's [cost bounds](02-configuration-model.md#limits), 10,000 units at validation (RZ-CFG-015) and 1,000,000 at runtime (target). A `pattern` over 1 KiB (target) or invalid is RZ-CFG-005, and a Policy holds at most 32 entries across its four lists (target). The header and query caps above bound the bytes such entries add to a message. The rewritten body is reserved from `limits.maxBufferedBytes` before it is written, and so is what a Policy holds beside it while it writes: the document that the operation before wrote, a value that is moved or written, and the arrays that a pattern replacement grows. With the new body that is 1 to 4 times the length of the body for one operation, and up to 6 times for many of different kinds (target). The Node recomputes `Content-Length` and drops `Content-Encoding`, since it writes a body in no content coding, and the body digests (`Content-Digest`, `Repr-Digest`, `Digest`, `Content-MD5`). An Upstream-scope rewrite changes only its attempt's body. Transform Policies never call the State Store.

**Failures.** A CEL runtime error, a JSON operation on a body that is null but not empty, a `replace[]` without `path` on one in a content coding, a body operation on a 206, a path error, an invalid result or an output over its cap is cannot decide: under `closed`, 503 `RZ-RT-011` in a request Phase or 502 `RZ-RT-012` in a response Phase; under `open`, the Policy is skipped and the message passes unchanged. A spent buffer budget stays 503 `RZ-RT-004`.

**Prompt templates.** A `transform.request` writes the request of a model around values that a client sends, as in the [model comparison example Bundle](06-ai-llm-gateway.md#model-comparison-example-bundle). The template is a `body` that builds a map, or `set[]` entries with target `body`. Both write each value as one JSON value at the place that the template gives it, a string with its quotes, line breaks and other special characters escaped, so the text of a client stays text at that place and adds no message, role or field. A `body` that joins pieces of JSON to one string, and a `replace[]` without `path`, take text as it is, so there it could add all three: neither is a template, and `ruralz bundle audit` reports both in front of an `ai` Upstream as `ai-prompt-raw-text` ([Bundle audit](../reference/01-cli-and-api-surface.md#bundle-audit)). Escaping does not judge the text: one that asks the model to disregard the others still reaches it.

- **Types.** A value joined with other text, as in `"Explain " + request.body.topic`, has to be a string: a list, an object or a missing member there is cannot decide. A value on its own keeps its type, so a list in the place of a text becomes the parts of a message, images among them. A `validation.json-schema` on the Route says what a client may send, and refuses the rest with 400 `RZ-RT-009`.
- **Failures.** A template keeps `failureMode: closed`, the default. Under `open`, one that cannot decide is skipped, and the model gets the client's own body.
- **Roles.** Messages that a template takes over from the client keep the roles that the client gave them. `request.body.messages.filter(m, m.role == "user")` leaves out those that would speak for the operator.
- **Composition.** On a Route whose steps call `ai` Upstreams, a template runs before the surface decoder reads the request of a step, so the client may send a form of its own that no model would take. At Route scope it writes one request for all steps, at Upstream scope the request of each. There it reads what the step sends, the client's query included unless the step's `path` has a `?`, and a `remove[]` with target `query` drops a parameter that it has read, which the decoder would refuse.
- **AI Routes.** On a Route with an `ai` Upstream in `upstreams` the decoder has read the client's request before any template runs, so the client sends a request of the API. The new body is decoded again, but the model, its candidates and whether the answer is a stream stay as the client has asked for them ([Surface decoder](06-ai-llm-gateway.md#surface-decoder)).
- **Tokens.** An `ai.token-budget` reserves for the client's request, so the text that a template adds is in no reservation. The settlement charges it.

The schema serves the [Feature catalog](../features/01-feature-catalog.md) rows for body extraction, CEL body templating, response queries, regular expression replacements, flatmap array operations and URL rewrite on plain `upstreams`, plus prompt templates on an `ai` Upstream and, Planned (M5), SOAP request envelopes.

```yaml
apiVersion: ruralz/v1beta1
kind: Policy
metadata:
  name: orders-shape
spec:
  type: transform.response
  config:
    arrayOps:
      - op: move
        from: items.*.sku
        to: skus
    set:
      - target: header
        name: x-order-total
        valueExpression: 'string(response.body.total)'
    remove:
      - target: body
        name: internal
    replace:
      - path: customer.email
        pattern: '^[^@]+'
        replacement: '***'
```

## Composition engine

A Route with `composition` instead of `upstreams` calls several Upstreams for one request. One step executor runs every mode; each step is an upstream leg with its own Upstream-scoped Policies, retries and breaker, under the Route `timeout`. A Route has at most `limits.maxCompositionSteps` steps (proposed default 16, target); the Node takes one in-flight unit per parallel step before the first.

| Mode | Execution | Response |
|---|---|---|
| `aggregate` (aggregation) | All steps in parallel, one goroutine each | Bodies merged into one JSON object |
| `sequential` | Steps in list order; later steps read earlier results through the CEL variable `steps`; a step whose `when` is false is skipped | The last executed step's response, streamed unless that step sets `target`, `select`, `rename` or `group`; then every executed step that sets one merges, in list order. Either has the [caching](#merge-rules) of every step that got a response |
| `conditional` | The first step whose `when` is true runs; none true returns 404 with `RZ-RT-010` | That step's response, streamed unless transformed |

Each step sends one request to its Upstream. The method is `method`, else the incoming method. The target is `path` or the `pathExpression` result: the first `?` starts the raw query, sent as is, and without one the client's raw query is forwarded. The path must start with `/` and pass the hardening of the client path ([Router](#router)): a `.` or `..` segment, also spelled `%2E`, `%00`, a raw or encoded backslash, another control byte or an invalid escape fails the step with `RZ-RT-015`, as does a raw control byte in the query, which no request line can carry, and validation refuses a literal `path` that breaks these rules with RZ-CFG-005. As `request.pathParams` holds decoded captures, a `pathExpression` escapes what it splices with `url.pathEscape` or `url.queryEscape`, or reads `request.rawPathParams`, the captures as received ([Variables](02-configuration-model.md#variables)).

A step whose method is the incoming one sends the client body and any other sends none; a Route on which two or more steps may send the body gates it, so each step reads it from its first byte ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)). A step whose response the executor reads, to merge it or for a later step, asks its Upstream for one that the Node can read, as any leg does whose response a Policy reads.

`If-Match`, `If-None-Match`, `If-Modified-Since`, `If-Unmodified-Since`, `If-Range` and `Range` speak of one answer, or guard one change, so not every step gets those of the client. Those of a GET or HEAD go to the step that answers the client by itself, when it is sent with GET or HEAD too: the last one of a `sequential` list, or the one that runs of a `conditional` list, unless it merges. Where the last one of a `sequential` list does not run, the answer of an earlier one comes whole, since the Node sends a step before it knows whether a later one runs. Those of any other request go to every step that is not sent with GET or HEAD. What a Policy of the step's Upstream writes in these fields goes out in any case, and a step that calls an `ai` Upstream sends none of them.

A step that calls an `ai` Upstream decodes the body it sends as a Route with that Upstream decodes a client's, and its response is buffered within `maxBodyBytes`, never streamed ([Several models in one Route](06-ai-llm-gateway.md#several-models-in-one-route)).

A Route with `graphql.operation` runs its operation on one of its `upstreams`, or across the subgraphs of its supergraph, as the one step of a composition that merges, with requests and a reading of the result of its own ([Fixed operations](07-multi-protocol.md#fixed-operations)). To the rest of the Node it is a composition Route: its failures, the header fields of its answer, the relay of a 103 and the revalidation of its cached answers follow the rules below.

An operation that a client sends to a supergraph calls several Upstreams too and is no composition. Its plan says which legs run and when, and a leg that fails leaves null and an error in the result, which goes out with status 200 ([Results](07-multi-protocol.md#results)). Like a composition Route it answers with a merged response, relays no 103, and has its cached answers revalidated by a run of the whole operation.

### Merge rules

Merging applies to `aggregate` steps and to any step that sets `target`, `select`, `rename` or `group`. Such a body is decoded under the [Transform Policies](#transform-policies) rule, so a body that is empty, in a content coding, not valid JSON or not a JSON type fails the step. `target`, a dot path as in Transform Policies, unwraps a nested value. With `collection: true` that value must be a JSON array, which needs `group` (RZ-CFG-005), and `select` and `rename` apply to each of its elements, which must be objects; without it the value must be an object. `select` keeps only the named fields and `rename` renames fields; the value then merges under `group` or, for an object without `group`, at the top level. When two steps write one key, the later in list order wins, and members are written in step list order, then in each body's order. A missing `target`, an array without `collection: true`, an object with it, or a collection element that is not an object fails the step with `RZ-RT-015`. Dot-path field removals and flatmap array operations belong to a Route-scoped `transform.response`, which runs on the merged body.

A merged response has status 200 and carries `Content-Type: application/json`, `Content-Length`, `ruralz-partial: true` when a step was left out, and the most restrictive caching of the steps that count for it. These are the steps it merges and, in a `sequential` composition, every step that got a response, since a step may rest on any step before it. No step field reaches it but those on caching, and the Response Cache stores it under these ([Response caching](09-traffic-management-and-resilience.md#response-caching)):

| Field | Merged value |
|---|---|
| `Cache-Control` | `no-store` when any step that counts has `no-store` or lacks explicit freshness ([source](https://www.rfc-editor.org/rfc/rfc9111.html#section-4.2.1)). Otherwise `private` when any step has `private` or a `Set-Cookie` field, and for a request that carries `Authorization`, or did when it came, when any step has none of `public`, `s-maxage` and `must-revalidate`, which let a shared cache keep the answer to such a request ([source](https://www.rfc-editor.org/rfc/rfc9111.html#section-3.5)) and speak for their own step alone. `public` only when every step has it and the response is not `private`, and `no-cache`, `must-revalidate` or `proxy-revalidate` when any step has it. `max-age` is the least, over the steps, of the freshness a step has left: its lifetime from `max-age`, else `Expires` minus `Date`, less its current age ([source](https://www.rfc-editor.org/rfc/rfc9111.html#section-4.2.3)); when any step sets `s-maxage`, `s-maxage` is the same least over shared lifetimes, `s-maxage` first. `stale-while-revalidate` and `stale-if-error` appear only when every step sets them, at their least value |
| `Vary` | The union of the steps' `Vary` names, compared ignoring case; `*` when any step has it |

Some caches go by a field of their own in place of `Cache-Control`. It is a targeted field, whose name ends in `-Cache-Control`, such as `CDN-Cache-Control` ([source](https://www.rfc-editor.org/rfc/rfc9213.html#section-2)), or one of the older `Surrogate-Control` ([source](https://www.w3.org/TR/edge-arch/)), `Edge-Control` ([source](https://techdocs.akamai.com/property-mgr/docs/know-caching)) and `X-Accel-Expires` ([source](https://nginx.org/en/docs/http/ngx_http_proxy_module.html#proxy_cache_valid)). The response has each of these fields that a step which counts has, merged by the rules of `Cache-Control`. A step counts there with its own field of that name; one without it counts with the strictest of all that it says, since a cache may then go by any other of its fields ([source](https://www.rfc-editor.org/rfc/rfc9213.html#section-2.2)). With more than 16 such names in its steps (target), the response has `Cache-Control: no-store` and none of these fields.

The three older fields are for shared caches, which need not know `private`, `no-cache`, `s-maxage` or `Age`. So a merged value that is `private` or `no-cache` goes out there as `no-store`, and the shared lifetime as `max-age`, less the current age of each step. `X-Accel-Expires` has that lifetime in seconds, and 0 for an answer that nobody may keep. A step can also name the end of its lifetime there, as `@` and a Unix time.

A `max-age` in `Surrogate-Control` or `Edge-Control` can be a sum, such as `60+30`, whose second number says how much longer a cache may give the answer once it is stale ([source](https://www.w3.org/TR/edge-arch/)). Each number can have a unit behind it, `s`, `m`, `h` or `d` for seconds, minutes, hours or days ([source](https://techdocs.akamai.com/property-mgr/reference/latest-caching)). A step counts with the first number, so `60+30` is 60 seconds and `1d` is 86,400. The merged `max-age` is a plain number of seconds.

Caches differ in how they read a faulty field, so the shortest reading counts. A `max-age` that is no such time, for example `1d12h`, counts as 0. So do `max-age=1d` in every other field and an `X-Accel-Expires` such as `off`. Of two values for one directive the lesser counts. A directive of `Surrogate-Control` or `Edge-Control` that the Node does not know counts as `no-store`, except for `content` and `dca`, which name the markup that a cache is to process. A step with a targeted field that some caches pass over, such as one with `Max-Age` in capitals ([source](https://www.rfc-editor.org/rfc/rfc9213.html#section-2.1)), counts there with all that it says.

The last step of a `sequential` composition that answers by itself, after at least one other step got a response, gets all these fields by the same rules, whatever the status of each step. So no cache keeps an answer that rests on a private one. The response of a leg Filter, as the last one or as the one that fails the request, follows the same rules. Where no other step got a response, the answer goes out as it is.

Every other field of that last step goes out as it is, but for `Expires`, which the merged `max-age` replaces. Its `no-transform`, `content` and `dca` stay, since the client gets its content. Its `Age` and `Date` stay too, and a cache takes the age of a response off its lifetime. So in `Cache-Control` and the targeted fields the lifetime of the last step counts whole, and the value of its `Age` is added to what another step has left. Its trailer section goes out without any field on caching, `Expires` and `Vary` included.

A step without explicit freshness in any of these fields thus keeps the whole answer out of every cache. Where an Upstream names none, a `headers` Policy in its `policies` can set the `Cache-Control` of its responses ([Headers Policy](#headers-policy)).

The result of a GraphQL operation on a supergraph has all these fields by the same rules, each answer of a subgraph as one step ([Results](07-multi-protocol.md#results)).

The access log's `upstream`, `endpoint` and `attempts` describe the last step, in list order, that ran ([Access logs](10-observability.md#access-logs)).

### Failures and partial responses

A step fails on an Upstream error, a timeout, a CEL runtime error, a computed path or a body the rules above refuse, a body over its `maxBodyBytes`, or a non-2xx result of a merged or non-final step: an Upstream's fails it with 502 `RZ-UP-011`, a leg Filter's generated response with that response's status and code. The final step of `sequential` or `conditional`, when it merges nothing, returns its result, Upstream or generated, whatever its status.

`maxBodyBytes` caps every step body, the streamed final step's included: a step's leg reads its response within it, in `onUpstreamResponseBody` too, where a plain `upstreams` leg uses `limits.maxResponseBodyBytes`; a declared `Content-Length` over it fails the step before commit, and a streamed body that passes it after commit is cut and ends with `RZ-UP-009`.

A failed non-optional step cancels its siblings through their shared context and fails the request with its code at that code's registered status: an Upstream cause's `RZ-UP-<NNN>` (504 `RZ-UP-003`; 503 `RZ-UP-005`, `RZ-UP-006` and `RZ-UP-008`; 502 the others), 504 `RZ-RT-007` for a step started past the Route deadline, 502 `RZ-RT-015` for a CEL error, a refused path or body, a step's oversized body or a fault recovered in the step's goroutine, 413 `RZ-RT-003` for a request body that one of its expressions reads and that is too large once decoded, 503 `RZ-RT-004` when the buffer budget is spent, or a generated response's own status and code. The first step to fail in time decides, ties going to list order, and the siblings it cancels report nothing.

A failed `optional: true` step is left out, and the response carries `ruralz-partial: true`; an optional step whose `when` errs counts as false. An `aggregate` whose every step failed optionally answers 200 `{}` with `ruralz-partial: true`, and a `sequential` composition that ran no step answers 404 `RZ-RT-010`, as `conditional` does when no `when` is true. A final step that streams answers its own failure even when optional, since nothing is left to return.

### Workflow composition

The executor models every mode as a step graph, so a workflow (a dependency graph of parallel and sequential stages) needs only declared edges, which the Configuration model lacks (OQ-data-plane-3); meanwhile linear workflows use `sequential` with per-step `when`.

## Upstream layer

The Upstream layer forwards with its own loop on `http.Transport` and, under `httpVersion: http3` on a pool of its own over the client connections of quic-go's `http3` ([Upstream HTTP versions](07-multi-protocol.md#upstream-http-versions)), not on `httputil.ReverseProxy`, because retries, per-attempt Phases and `onChunk` need per-attempt control.

Endpoints come from `endpoints` or `discovery` (`dns`; `kubernetes` EndpointSlices, client: client-go), swapped copy-on-write beside the snapshot, never a new Revision; a failing source keeps the last set and reports a degraded state ([Service discovery](09-traffic-management-and-resilience.md#service-discovery)). `loadBalancing.algorithm` selects `round-robin` (weighted), `least-request` (two random choices), `random` or `ring-hash` over the CEL `hashKey`; `healthCheck.active` probes with jitter and `healthCheck.passive` ejects for `ejectionTime`. When every Endpoint is unhealthy, the Node balances across all and reports a degraded state (threshold: OQ-data-plane-7).

Three deadlines nest: the Route `timeout` bounds the request, the Upstream `timeout` one leg including retries, and `retries.perTryTimeout` one attempt. `retryOn` decides after each attempt under the replay rule: a leg is retried or falls back only if its request body is empty or buffered and no response byte is committed. With `retries.hedgeDelay`, a leg whose first attempt is slow sends a second one to another Endpoint at the same time and takes the first good answer ([Hedging](09-traffic-management-and-resilience.md#hedging)). An open breaker (`consecutiveFailures`, `openDuration`, `failureWhen`) or a full `maxPendingRequests` queue fails the attempt at once with an `RZ-UP-<NNN>` code; each attempt emits `ruralz.upstream.<name>`.

Connection pools are keyed by protocol, `httpVersion`, whether WebSocket sessions share a connection, TLS settings (SNI, secret references and `tls.handshakeTimeout`), `connectTimeout`, `healthCheck.pingTimeout` and Endpoint; idle connections close after 90 s, and pools are carried across Hot Reloads when the key is unchanged, while one that no snapshot uses any more closes its connections with its last attempt; `HTTP2Config.StrictMaxConcurrentRequests` is false ([source](https://go.dev/doc/go1.26)), so an HTTP/2 Upstream's stream limit opens another connection, within `circuitBreaker.maxConnections` ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)), and so does that of an HTTP/3 or a `grpc` Upstream.

A `kafka`, `nats` or `mqtt` Upstream has none of these pools, and neither load balancing, health checks nor a bulkhead. Its `endpoints` are where one client for all its brokers begins, and that client keeps its connections by itself ([Connections to brokers](07-multi-protocol.md#connections-to-brokers)). The deadlines, the circuit breaker, the retry budget and the Phases of an attempt are those of any other leg.

The client response carries the Upstream's trailers after its body, without hop-by-hop and framing fields (`Transfer-Encoding`, `Content-Length`, `Trailer`): the fields the Upstream declared are announced in the response's `Trailer` field, which on HTTP/1.1 makes the body chunked, and undeclared ones the Upstream sent follow too; an HTTP/1.0 client, which cannot receive a trailer section, gets none, and a generated or cached response carries none. A 103 Early Hints response of a Route with `upstreams` is relayed to an HTTP/1.1 or later client before the final response, without hop-by-hop fields, while the attempt that received it is the leg's current one and no final response was committed ([source](https://www.rfc-editor.org/rfc/rfc8297.html)); a composition step's 103 is not relayed, nor is that of a [hedge](09-traffic-management-and-resilience.md#hedging), and other 1xx responses stay on their hop.

The first attempt a Route's `upstreams` leg sends, after its `onUpstreamRequest` Policies and before its round trip, is offered to the Route's mirrors: the request goroutine samples each mirror, takes its `maxInFlight` slot and shares one body copy among them, then goes on without waiting; each mirror leg runs on its own goroutine as one attempt of the mirror Upstream, with no Policy and no retry, and its response body, or the reply of a call, is read up to 64 KiB, as that of a retried response is, and discarded ([Mirroring](09-traffic-management-and-resilience.md#mirroring)).

Response Cache revalidation replays a saved request through `internal/gateway/replay`, the `filter.Replayer` of the [Response caching](09-traffic-management-and-resilience.md#response-caching) workers. A replay pins the published snapshot and takes one in-flight unit, holding both until the caller closes the response body. A Route or Upstream the snapshot no longer holds, a Route that no longer has the entry's kind (a composition Route, or one with a fixed GraphQL operation or a supergraph, for an entry without an Upstream, a Route with `upstreams` for one with an Upstream), a Route whose `path.template` does not match the path, one whose fixed GraphQL operation is a mutation now, a full in-flight ceiling, no published snapshot, or a snapshot the [ending protocol](#why-no-in-flight-request-is-dropped) has already ended is `filter.ErrNotAvailable`. On a Route with `upstreams` it runs one leg to the named Upstream, with that Upstream's upstream-leg Policies, breaker, bulkhead and retries, but without a [hedge](09-traffic-management-and-resilience.md#hedging); on a composition Route it runs the whole composition, every step under the [Composition engine](#composition-engine) rules and only the one that gave the entry with the stored validators, and on a Route with a supergraph the whole operation. Its deadline is the call's start plus the Route `timeout`; the worker's own 5 s bound (target) still cancels it, and so does the ending protocol, like any pinned request.

A replay starts a new, unsampled root trace, whatever `traceparent` the saved request carries, and writes no access record and no Route request metrics, so only the Upstream metrics count it, and the [AI metrics](10-observability.md#ai-metrics) its model calls. Its CEL `request` is the saved request, with the `pathParams` that the Route captures from the path of the client, also where a Policy rewrote that path, `route` the named Route, `source` empty and `consumer` and `auth` null; forwarding fields are removed and none are added, and with no client hop it adds no `Via` entry. A response the Node generates instead of an Upstream, such as a leg Filter's 401 `RZ-AUTH-020`, a closed failure's 502 `RZ-RT-012` or a failed composition, returns as an error, as a replay without a response does, so the entry is kept. On a Route that takes GraphQL operations, a replay first holds the operation to the supergraph, if the Route has one, and to the limits and trusted documents of every `validation.graphql` Policy of the Route, whatever their `when`, since there is no client to decide on. One that no longer passes is not sent and returns as an error too.

On an AI Route, and in the `ai` steps of a composition, the surface decoder reads the saved request as it has read the client's, and a refusal is such an error too ([Surface decoder](06-ai-llm-gateway.md#surface-decoder)). A replay runs no `onLog` Policy, so its model calls are charged to no Token Budget.

**Internal requests.** A tool call of an `ai.mcp` Policy enters the Router as a request of its own ([MCP Server](06-ai-llm-gateway.md#mcp-server)). It runs on the MCP request's goroutine, listener and pinned snapshot, under the same hardening and limits, and through the whole lifecycle from `onRequestHeaders` to `onLog`. Its authority is the host of the tool's Route with the port the MCP request named, so its URI is the one the client itself would use there. Only the Route of the tool may answer it: one that the Router gives to another Route is 404 RZ-RT-001, recorded as `_unmatched`, and runs no Filter Chain. A fault in it is its own 500 RZ-RT-025, and the MCP request goes on.

An internal request takes an in-flight unit and buffer reservations of its own, and a full ceiling is its own 503 RZ-RT-005. It writes its own access record and is a child span of the MCP request, whose sampling decision, `source` and verified client certificate it carries. Behind a peer in `Gateway.spec.trustedProxies` it also carries the scheme, `http` or `https`, with which the client sent the MCP request as that proxy says ([Client address](08-security-and-identity.md#ip-filtering-and-geoip)), so `X-Forwarded-For` and `X-Forwarded-Proto` tell an Upstream the same as on a request of the client's own. It counts in the request metrics under the MCP request's listener and protocol and in the gates of a [Rollout](04-control-plane-and-gitops.md#rollout-plan-batches-and-gates), because the MCP response hides its failure behind a 200. The gateway-added time of the MCP request leaves all of it out, since it measures its own.

The response goes to the calling Filter within `maxResponseBodyBytes` instead of to a socket. It is read whole, an event stream included, which takes room among the Node's long-lived operations meanwhile, so the legs ask the Upstream for a response that the Node can read ([Body buffering and limits](02-configuration-model.md#body-buffering-and-limits)) and relay no 103. The credentials an internal request carries for the Policies of its Route go to no Upstream ([MCP Server](06-ai-llm-gateway.md#mcp-server)). It ends when the client leaves, when the [ending protocol](#why-no-in-flight-request-is-dropped) ends the MCP request or at the earlier of the two Routes' `timeout`, and never starts another internal request.

## Configuration snapshots and hot reload

A snapshot is the compiled, immutable form of one Revision: Routers, Filter Chains, CEL programs, Plugin pool handles, Upstream settings, literal Consumer API key hashes and TLS settings. Beside it live resolved secrets, Endpoint sets and an index of `secretRef`-held key hashes, each replaced copy-on-write, so rotation never mutates a snapshot. New requests see only the active snapshot, published through one `atomic.Pointer`.

The snapshot compiler checks every resource of the Revision for unserved features, resolves every `secretRef` it holds and fetches every `image` it [pins by digest](02-configuration-model.md#content-pinned-by-digest), whether or not a Route reaches it, but builds Filters, Upstream runtimes (with their health checks, Endpoint sources and pools) and metric label sets only for what some Route reaches: a Policy that some Route's effective Filter Chain runs, once per attachment, and an Upstream that some Route names in `upstreams`, a composition step or `graphql.subgraphs`. An unattached Policy or an unreferenced Upstream therefore costs no probe, DNS lookup, JWKS fetch or label set. The Policy that `mqtt.authentication` of a listener names, Planned (M4: Event ingress), is attached to the Gateway by that, with one Filter however many listeners name it, and whether or not the Gateway's `policies` do. An [event source](07-multi-protocol.md#topic-ingress), Planned (M4: Event ingress), reaches its `upstream` and the one that takes its dead letters as a Route does.

### Activation

The config loader activates a Revision off the request path, in the order of [Compile before swap](01-system-overview.md#compile-before-swap):

1. Verify the full `sha256` digest (RZ-CFG-027; RZ-CFG-028 for a Plugin artifact) and the signature ([ADR-0017](../adr/0017-artifact-signing.md); RZ-CFG-033), either check of an OCI policy artifact failing with RZ-CFG-054; pinned content that does not match its pin is RZ-CFG-027, and a pinned `image` whose signature does not pass RZ-CFG-063; a watched directory is unsigned (pack 8.14), and trust policy `off` is a degraded state. An OCI Revision's signed sequence is checked again against the high-water mark the Node holds, RZ-CFG-033 when it no longer passes, as for a pull bound against an older mark while another Revision activated.
2. Validate, refuse every feature this release does not serve, and HTTP/3 in FIPS 140-3 mode (RZ-CFG-040), resolve every `secretRef` (RZ-CFG-026; RZ-CFG-042 for a State Store URL the Node refuses), build Routers and chains, compile CEL under the Revision's input caps ([Limits](02-configuration-model.md#limits)) and Plugins by digest.
3. Carry over unchanged pools, Plugin instances and token buckets by identity and hash; warm only new ones; bind added or changed listeners (RZ-CFG-039).
4. Publish the snapshot with one atomic pointer store: the Hot Reload.
5. ACK over the Control Stream in Control mode ([ADR-0007](../adr/0007-control-stream-protocol.md)); the ACK means active, not durable.
6. For an OCI Revision, write its sequence as the high-water mark, then the Revision's canonical form to `${RURALZ_DATA_DIR}/lkg/` as a candidate ([files](#last-known-good-files)), once the artifact cache holds everything a restart needs beside it: the Plugin and policy artifacts its snapshot runs and what the Revision [pins by digest](02-configuration-model.md#content-pinned-by-digest). A cache that cannot take it counts as a failed write of `lkg/`.
7. Retire the previous snapshot.

A failure before step 4 NACKs in Control mode, logs in file mode, and leaves the running snapshot untouched. In file mode each rejected load writes one warn record with the code of its first error, the number of its diagnostics and up to 10 of them (target), the rest at debug one per record, and counts once in `ruralz_config_activations_total` with that code, parse and schema failures included, its retries logging at info ([Validation gate](../operations/02-zero-downtime-upgrades-and-hot-reload.md#validation-gate)); `/debug/snapshots` keeps the last rejection as `lastRejected` ([Admin endpoints](#admin-endpoints)). Building Routers and chains for 10,000 Routes takes 2 s or less on one core, excluding cold Plugin compilation (target).

The step that fails reports every finding it makes, sorted as diagnostics but with those of a signature that does not pass first: the serve check each unserved feature, secret resolution each failing use and the compile each Filter, Router and Upstream it refuses; it ends the activation, and its first error's code is the NACK's. Steps 1 to 3 run under one compile deadline of 60 s (target), the Control-mode ACK timeout: a Revision not ready to publish when it expires is rejected with the transient RZ-CFG-044, whose message names the Policies, with their Plugins, whose Filters the compile was still building. A panic, or an error without an RZ code, while the Node validates, compiles or activates a Revision is recovered at the activation boundary and logged with its stack, and it rejects the Revision with RZ-CFG-045, deterministic once reproduced, so a Node never crashes on a Revision, nor loops on it at restart in file mode. Either way the active Revision keeps serving, and the rejected compile closes every Filter, Upstream set and State Store handle it opened.

A load rejected after the digest counts among its diagnostics the warnings the configuration pipeline reported, beside the failing step's findings. An activation whose load reported warnings logs them after its activation record the same way: one warn record with their number and up to 10 of them (target), the rest at debug one per record. These records carry each diagnostic in the one-line JSON form of [Diagnostics and source map](02-configuration-model.md#diagnostics-and-source-map), so together they hold the load's diagnostics losslessly, and the configuration conformance suite reads `ruralzd`'s diagnostics from them ([Conformance suites](../engineering/03-testing-and-quality-strategy.md#conformance-suites)).

### Why no in-flight request is dropped

In-flight requests complete on the snapshot they started on; retirement ends only a request that outlives K + 1 further activations and then a full grace period. A **stream** is an upgraded WebSocket, a gRPC call the Node streams, an SSE response or a response with `onChunk` subscribed; anything else, an SSE response that a gate still reads included, is a **request**, bounded by its Route `timeout`.

1. **One pin per request.** The request goroutine pins the snapshot before routing and keeps it until `onLog`. Pins are cache-line-padded counter stripes: a goroutine loads the pointer, increments its stripe and re-loads it, undoing and retrying if it changed. The retirer swaps the pointer, then waits for the stripes to sum to zero, so no request runs on a freed snapshot. Two legs may outlast their request: that of a mirror, and a call whose `grpc` Upstream has its [goodbye](07-multi-protocol.md#the-leg-to-a-grpc-upstream). Each pins the request's snapshot once more while the request still holds its own pin, retired by a Hot Reload or not, and keeps the pin until the leg ends, after the request's `onLog`. The ending protocol ends it like the request's other work. Past the grace period and past the Drain deadline a leg pins nothing: the copy of a mirror is dropped, and the call is reset.
2. **Close only resources.** The garbage collector reclaims snapshot memory; at zero pins the retirer closes only pools and Plugin instances no newer snapshot shares, and the [shared WebSocket connections](07-multi-protocol.md#end-of-a-shared-connection) of the snapshot, which no other one has. A client of a message broker that no other snapshot has closes behind it, once its messages are confirmed.
3. **Listeners stay bound.** An added or changed listener binds before the swap and listens right after it; a removed one stops accepting after the swap while its connections finish; a socket replaced on the same port keeps accepting for ADR-0015's 3 s linger (target) after its port is steered to the new socket. Only the QUIC connections of a replaced listener are lost ([Listeners and protocols](#listeners-and-protocols)). The devices of a removed or changed MQTT listener, Planned (M4: Event ingress), are told to go, once their messages at work have their answers ([MQTT listeners](07-multi-protocol.md#mqtt-listeners)).
4. **Bounded retirement.** At most K = 2 retired snapshots are kept (target). When a third would be retired, the oldest becomes closing: its streams, one that commits later included, end at once, behind the chunk in hand (WebSocket close 1001, gRPC `UNAVAILABLE` trailers, an SSE `retry` hint, or on an AI Route an error event, and the end of the response). After a grace period of 30 s (target) it becomes ending, and anything still pinned ends with `RZ-RT-014`, counted by `ruralz_snapshot_retirement_ended_total` ([Observability](10-observability.md)).
5. **Ending protocol.** At pin time each request registers a callback on its pin stripe's retirement context, run on its own goroutine because a handler blocked in I/O cannot reach a panic. At grace end the retirer cancels those contexts; each callback:
   1. Under a per-request mutex the handler also takes, sets past read and write deadlines through `http.ResponseController` (before commit, a write deadline 5 s ahead (target) so the handler can write 503 `RZ-RT-014`), resetting the HTTP/2 or HTTP/3 stream or closing the HTTP/1.1 connection; a committed gRPC stream has those 5 s too, for the trailers that say how it ended, and a hijacked WebSocket is closed directly.
   2. Then cancels the request's root context, aborting Upstream and State Store I/O.
   3. Leaves guest calls to the Plugin `limits.timeout`, enforced by [WASM plugin system](05-wasm-plugin-system.md), since wazero stops a running guest only with `WithCloseOnContextDone`, reported 10 to 20x slower on loop-heavy guests ([source](https://github.com/wazero/wazero/issues/2466)).

   Zero pins are expected within 5 s plus the largest `limits.timeout` of the Plugins the snapshot's Policies run plus 1 s (target); a snapshot pinned longer stays ending as a degraded state, never freed early.
6. **Grace never cut short.** At most one snapshot is closing or ending. The loader keeps only the latest pending Revision and activates it once that snapshot is freed, so a burst of activations delays the last by at most the grace period, the ending bound and compile time (target).

GOAWAY is not used for retirement, since it is connection-wide and lets streams finish. Resources close, and a pending Revision compiles, only at zero pins, so no goroutine reaches a freed snapshot and peak configuration memory is (K + 2) snapshots (hypothesis).

*Figure 4: a configuration snapshot through a Hot Reload.*

```mermaid
stateDiagram-v2
    state "Revision received" as Received
    state "Verify digest and signature" as Verify
    state "Validate, resolve secrets and compile off the request path" as Compile
    state "Warm new pools and Plugin instances" as Warm
    state "Active, new requests pin this snapshot" as Active
    state "Retired, pinned in-flight work only" as Retired
    state "Closing, streams ended, grace period" as Closing
    state "Ending, contexts cancelled, deadlines past" as Ending
    state "Freed, resources closed" as Freed
    state "Rejected, previous snapshot keeps serving" as Rejected
    [*] --> Received
    Received --> Verify
    Verify --> Compile: digest and signature match
    Verify --> Rejected: RZ-CFG-027, RZ-CFG-028 or RZ-CFG-033
    Compile --> Warm: compiled
    Compile --> Rejected: RZ-CFG error, NACK in Control mode
    Warm --> Rejected: RZ-CFG-039, a listener cannot bind
    Warm --> Active: one atomic pointer store
    Active --> Retired: a newer snapshot becomes active
    Retired --> Freed: pins reach zero
    Retired --> Closing: over K retired snapshots
    Closing --> Freed: pins reach zero
    Closing --> Ending: grace period ends
    Ending --> Freed: pins reach zero
    Rejected --> [*]
    Freed --> [*]
```

### Sources, Last-Known-Good and Drain

In file mode the loader acts on an atomic directory replacement or after a settle debounce, or pulls an OCI Revision by digest, and promotes the candidate to Last-Known-Good on activation; in Control mode it promotes when the active digest equals the Cluster's promoted digest. A Revision whose artifacts the cache on disk cannot take serves all the same, but until everything is stored it becomes neither candidate nor Last-Known-Good, and a Node that boots Last-Known-Good starts with the older one ([Activation](#activation) step 6). Boot order follows pack 8.2 and System overview's [Last-Known-Good](01-system-overview.md#last-known-good), with a Control-mode boot wait of up to 5 s (target).

In Control mode, the source is the Control Stream, which delivers Revisions whose signatures the Node has verified ([The Node's side](04-control-plane-and-gitops.md#the-nodes-side)). The loader takes each through the configuration pipeline from the schema stage and the same activation as any other, and answers it once: `Ack` right after the swap, before the candidate is durable, or `Nack` with the rejection's code. It never retries one, since Ruralz Control does.

An OCI source ([T1 and T2](../operations/01-deployment-topologies.md#t1-and-t2-development-and-file-mode)) re-enters each Revision it pulls as canonical content, its digest and signature checked. A manifest refused for its layout, content or signature, deterministic failures, is a rejected load and is not pulled again until the tag names another manifest; a registry that cannot answer leaves the active Revision serving, reported once per streak of failed polls and on SIGHUP, which polls at once.

The file-mode watcher polls `RURALZ_CONFIG` every 1 s (target) with the standard library alone, since `golang.org/x/sys` stays confined ([Banned imports](../engineering/02-repository-layout-and-conventions.md#banned-imports)). A replaced root, a directory renamed into place or a new symbolic-link target, loads at once; any other change to the walked file names, sizes or modification times loads once the next poll sees no further change, which is the settle debounce; and a tree that changes while it loads is discarded and loaded again. The pinned files that the last load looked for count among the walked files, those beside a one-file Bundle and those it did not find included. SIGHUP loads the source at once, skipping the settle.

A file-mode load whose every failure is transient in the [validation gate](../operations/02-zero-downtime-upgrades-and-hot-reload.md#validation-gate) is retried with full-jitter backoff from 1 s to 60 s (target) until it activates or the source changes. Transient are RZ-CFG-026, RZ-CFG-039, RZ-CFG-042 and RZ-CFG-044, and, of a Plugin, a policy artifact or a pinned `image`, a registry that did not answer (RZ-CFG-028, RZ-CFG-054, RZ-CFG-063), a later ABI level than this Node's (RZ-CFG-028), a timeout (RZ-CFG-047, RZ-CFG-051) and the compiled code that older snapshots hold (RZ-CFG-049). A Node booting on such a source activates Last-Known-Good meanwhile when it passes, under degraded reason `lkg_boot`, so a secret file that appears later or a port that frees reaches service without a restart. A registry that the egress guard keeps the Node from asking is not transient: the Node rejects the Revision once ([OCI artifact](05-wasm-plugin-system.md#oci-artifact)).

A Drain, on SIGTERM (which `ruralz node drain` sends) or SIGINT, fails `/readyz`, releases the data-directory lock, stops accepting, shuts its server shards down one at a time across the 10 s jitter window (target), and ends remaining work at its deadline with `RZ-RT-016` through the ending protocol ([Drain timeline](../operations/02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults)). That work has 2 s (target) to end, in which the clients of message brokers close behind the last request as soon as their messages are confirmed; then the last State Store writes have 2 s (target) at most, which leaves telemetry 1 s (target) at least before the exit. A client connection still open 1.5 s (target) after the deadline closes, also one that the ending protocol or HTTP/3 would leave open for 5 s. Each client listener serves through K = 8 `http.Server` shards (target) that share the handler: a dispatching listener accepts every connection and hands it round-robin to the shards' channel-fed listeners, in one turn order every client listener of the Node shares, so shard i of every listener together holds an eighth of the Node's connections, and stopping accepting closes the dispatching listener. A shard's `Shutdown`, at its jittered time, sends one HTTP/2 GOAWAY on each of its connections and closes its idle HTTP/1.1 ones, and each of its busy HTTP/1.1 connections gets `Connection: close` on its next response, so clients reconnect in K waves. A listener with `http3: true` has K HTTP/3 shards beside them, which its QUIC connections join in the same turn order. Stopping accepting refuses new QUIC connections and leaves the UDP socket open for those it has. A shard's shutdown sends one GOAWAY on each of its QUIC connections, refuses later requests with `H3_REQUEST_REJECTED`, which their clients may send again elsewhere, and closes a connection with `H3_NO_ERROR` once it has run no request for 250 ms or three probe timeouts, whichever is longer (target), so lost packets are sent again first, and no sooner than 5 s after its last response (target), since a client loses with a QUIC connection what it received and has not read yet; a client that is done closes the connection itself. A Zero-Downtime Upgrade Drains the old process once a new one on the same ports is ready ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)).

At Drain start the source stops: nothing more activates and a pending Revision is dropped, since the lock and Last-Known-Good pass to any successor. The event sources, Planned (M4: Event ingress), take no more messages from then on, but for those that an MQTT broker still has for the Node, and those at work end 2 s (target) before the deadline at the latest, so that each source leaves its group within the Drain ([Limits of an event source](07-multi-protocol.md#limits-of-an-event-source)). In Control mode the Node first sends its last `Heartbeat`, with `draining`, and closes its Control Stream, within 1 s (target), before it releases the lock. A second stop signal jumps to the deadline and later ones do nothing. SIGHUP never Drains; SIGPIPE is ignored, so a closed stdout only drops log lines, counted in `ruralz_telemetry_logs_dropped_total` with sink `stdout` and reason `export_error`; SIGQUIT keeps the Go runtime's stack dump and exit.

### Last-Known-Good files

| File in `lkg/` | Contents |
|---|---|
| `sha256-<64 hex>.json` | One Revision's exact `ruralz.canonical.v1` bytes, never resolved secrets |
| `candidate.json`, `lkg.json` | Pointers: `{"format":"ruralz.lkg.v1","digest":"sha256:<64 hex>","writtenAt":"<RFC 3339 UTC>","version":"<ruralzd version>"}`; in Control mode, with a `delivery` member that holds the signed objects the Node accepted, each as `payload`, `keyId` and `signature`: `revision`, the Revision record, `assignment` with `assignmentAcceptedAt`, and in `lkg.json` `promotion`, its `signed` and `acceptedAt` |
| `sequence.json` | The high-water mark of OCI Revision sequences in file mode ([Signed Revisions and Plugin artifacts](08-security-and-identity.md#signed-revisions-and-plugin-artifacts)): `{"format":"ruralz.lkg.v1","environment":"<name>","sequence":"<decimal>","digest":"sha256:<64 hex>","writtenAt":"<RFC 3339 UTC>"}`, its `digest` the manifest digest of the Revision that set the mark |

Writes use a temporary file, `fsync`, `rename` and a directory `fsync`, content before pointer, so a crash keeps the previous pointer valid; files other than `sequence.json` that no pointer names are deleted. A failed write retries with backoff from 1 s to 60 s (target) under degraded reason `lkg_write_failed`; a pointer of unknown `format` counts as absent. At boot the Node re-hashes the content (a mismatch boots nothing, RZ-CFG-027), re-validates it from the schema stage (newer-release content is RZ-CFG-024) and serves it under degraded reason `lkg_boot` until a source Revision activates or a source load renders the Revision it serves.

In Control mode, a Node boots a Revision only when the signed objects beside it verify, the promotion included for Last-Known-Good ([Node verification](04-control-plane-and-gitops.md#revision-signing-and-verification)), else RZ-CFG-033, and `lkg_boot` also ends once Ruralz Control answers on the Control Stream. `candidate.json` follows each activation, while `lkg.json` changes only when the active Revision is the one the newest promotion names, whichever came first. Every hour (target) the Node re-hashes the active canonical form in memory and the forms the two pointers name, and reports each mismatch ([Drift detection](04-control-plane-and-gitops.md#drift-detection)). It writes a damaged file of the active Revision again from memory; a form damaged in memory never reaches the disk, and the `Snapshot` that answers the report replaces it.

`sequence.json` is written as the pointers are, once the Revision it names activates and before that Revision's `candidate.json`, so a Revision that fails activation leaves the mark and the candidate never names a Revision above the mark on disk; while the mark cannot be written, the candidate is not written either, and both retry. From its activation the Node also holds the mark in memory, so a mark not yet written, or whose write failed, refuses lower sequences until the process ends. A pulled Revision equal to the active one, at a sequence above the mark, raises the mark without an activation. An absent file is mark 0. A file that does not parse, carries an unknown `format` or names another Environment than the trust policy refuses every OCI pull and raises the degraded reason `oci_sequence_mark_invalid`.

## Admin endpoints

The admin listener binds `Gateway.spec.admin.port`, default 9901, on all interfaces, or on loopback under `RURALZ_BIND_LOOPBACK`, with its own `net/http` server of at most 256 connections (target). Before the first activation it binds the `admin.port` of the Bundle it is booting when that Bundle's Gateway parses, else the Last-Known-Good Revision's, else 9901, so a Node whose ports a test render or `ruralz dev run --ephemeral-ports` rewrote never binds 9901. It uses the `http.Server` ceilings of Bounded resources without `ReadTimeout` or `WriteTimeout`, and serves HTTP/1.1, plus HTTP/2 over TLS when `RURALZ_ADMIN_TLS_DIR` is set. [CLI and API surface](../reference/01-cli-and-api-surface.md) MUST match this table. Only `/healthz` and `/readyz` MAY be unauthenticated (pack 8.4); other paths need an [admin credential](08-security-and-identity.md#admin-ports), else 401 `RZ-AUTH-001` or `RZ-AUTH-002`.

The port also bounds how long one of its connections waits for its client, and a connection past the 256 (target) waits until another one closes. A TLS handshake and the header of a request have 10 s each, a connection without a request 120 s, and one of HTTP/2 that is silent for 15 s gets a ping, which has 10 s for its answer (target). Only [`/test/messages`](#messages-of-a-test-run) reads a request body. What comes to another endpoint all the same is read past before the endpoint runs, up to 256 KiB and for 10 s from the end of the header (target), and a longer or later one closes the connection without an answer, while over HTTP/2 it is dropped. An answer has no limit on its length, as `/tap` and a profile last as long as they are asked for, but each 32 KiB of one have 30 s to go out (target), else its connection closes, or over HTTP/2 its stream.

In Control mode, the first delivery is what names the port, so the Node binds the admin port once its wait for that delivery ended: a detached start answers no probe for up to 5 s (target). A stop signal in that time ends the start with exit 0.

| Path on 9901 | Method | Returns | Authentication | Used by | Planned |
|---|---|---|---|---|---|
| `/healthz` | GET | 200 `{"status":"ok"}` while the process responds | MAY be open | Liveness probes | |
| `/readyz` | GET | 200 only with an active validated Revision, every `secretRef` resolved, listeners bound and no Drain, else 503; never fails for a lost Control Stream | MAY be open | Readiness probes | |
| `/metrics` | GET | `ruralz_<component>_<name>_<unit>` metrics (exporter: [ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)) | Metrics token, operator token or client certificate | Scrapers | |
| `/debug/*`: `/debug/pprof/` | GET | Go runtime profiles, including the goroutine leak profile, GA in Go 1.27 ([source](https://go.dev/doc/go1.27)); mutex and block profiling only during a `?seconds=` request, at a mutex profile fraction of 1 and a block profile rate of 1, recording every event | Operator token or client certificate | Profiling | |
| `/debug/snapshots` | GET | Active, retired, closing and ending snapshots with digests and pin counts, and the last rejected load | Same | Hot Reload debugging, `ruralz dev run`, `ruralz test run --bundle` | |
| `/debug/upstreams` | GET | Endpoint sets, health, ejections, breaker states and connections to message brokers | Same | Incident response | |
| `/debug/event-sources` | GET | Event sources: whether each takes messages, and why not, those at work, held and paused, and the partitions, with the message at which one stands still | Same | Incident response | Planned (M4: Event ingress) |
| `/config/dump` | GET | The active Revision in `ruralz.canonical.v1` form with its full digest and the Last-Known-Good digest; `secretRef` shown, secrets omitted; 503 `RZ-RT-024` before the first activation | Same | `ruralz node dump`, `ruralz bundle diff`, Drift detection | |
| `/tap` | GET, streaming | Sampled request and response metadata, credentials redacted; a fifth subscriber gets 503 `RZ-RT-019` | Same | `ruralz dev tap` | |
| `/test/messages` | POST, streaming | What becomes of the message in the request, which an event source takes in the place of one from its broker; only on a Node [for tests](#messages-of-a-test-run), else an unknown path | Same | `ruralz test run --bundle` | Planned (M4: Event ingress) |

`/debug/*` names every path under `/debug/`; a new one MUST be added here. Paths compare exactly. Other paths are 404 `RZ-RT-020` whatever the method, and other methods on an endpoint, `HEAD` included, are 405 `RZ-RT-021` with the method of the endpoint in `Allow`, as problem documents. The `requestId` of an admin problem document is the trace ID of the request's valid `traceparent`, else a new trace ID drawn as for a data-plane request without one. Admin endpoints never change configuration, so a leaked admin token cannot alter routing. The activation loader serves `/config/dump` and `/debug/snapshots`, which need the active, pending and Last-Known-Good digests it holds. Only `/config/dump` and `/test/messages` need an active Revision: until the first activation they answer 503 `RZ-RT-024`, while every other endpoint answers, `/readyz` with `no_revision`, `/debug/snapshots`, `/debug/upstreams` and `/debug/event-sources` listing no active snapshot, Upstream or event source, and `/tap` streaming no event until traffic flows. Every response to an authenticated request carries `ruralz-version`, the Node's build version, from which the CLI warns about [version skew](../engineering/04-release-versioning-and-compatibility.md#control-plane-and-data-plane-version-skew).

Bodies are versioned: members are only added, and readers ignore unknown ones.

| Path | Body |
|---|---|
| `/readyz` | `{"status":"ready","revision":"rev-<12 hex>"}`, or `{"status":"not_ready","reasons":[{"reason","code","detail"}]}` with `reason` `no_revision`, `secrets_unresolved`, `listeners_unbound` or `draining`, and a non-secret `detail`. While no Revision is active, `reasons` lists beside `no_revision` each unresolved `secretRef` (`secrets_unresolved`, RZ-CFG-026) and each unbound listener (`listeners_unbound`, RZ-CFG-039) of the boot load being retried; once a Revision is active, a newer one that fails never changes readiness |
| `/debug/snapshots` | `{"snapshots":[{"state","revision","digest","pins","activatedAt","retiredAt","graceEndsAt"}],"pending","lastKnownGood","lastRejected"}`; `pending` and `lastKnownGood` hold a digest or null; `lastRejected` is null or `{"digest","code","message","at","retryAt"}`: the last rejected load's digest, null when it failed before one, the code and the message of its first error, its time, and the time at which the Node tries the load again unless its source changes first, null when the Node does not, as for a failure that does not pass by itself and in Control mode, where Ruralz Control sends the Revision again. Times are RFC 3339 UTC |
| `/debug/upstreams` | `{"upstreams":[{"name","source":{"type","lastRefresh","stale","failures","error"},"breaker":{"state","openedAt","openUntil","windowLegs","windowFailures","consecutiveFailures"},"inFlight","pending","retryBudget":{"originals","retries"},"panic","balancers":[{"algorithm","effective","virtualNodes","fallback","bytes","endpoints","built","stale"}],"endpoints":[{"identity","weight","healthy","ejected","ejectedUntil","ejections","consecutiveErrors","suspect","stalled","failures1s","inFlight","addresses"}],"broker":{"connected","errorKind","reason","unconfirmed"}}]}`, one entry per Upstream runtime a live snapshot holds, which for an `ai` Upstream is one per candidate, named `<upstream>/<AIModel>/<candidate>`, in name order. Times are RFC 3339 UTC, or null when unset, and lists `[]` when empty; `source.type` is `static`, `dns` or `kubernetes`, and `source.error` the last refresh failure, or why a Service gives no Endpoint or not all of them while the source is not stale, or null; `breaker.state` is `closed`, `open` or `half_open`; `addresses` are an Endpoint's cached `ip:port` values in answer order. `broker` is null but for a `kafka`, `nats` or `mqtt` Upstream, which in turn has a `static` source and no `balancers` and `endpoints`: whether its client is `connected`, else the [error kind](09-traffic-management-and-resilience.md#error-codes-this-document-owns) that keeps it from that and, where a broker refused, the `reason` in fixed words, each null where there is none, as before the first try has ended; and how many messages wait for a confirmation. Of one that only [event sources](07-multi-protocol.md#topic-ingress) read, which has no such client, `broker` is null too, Planned (M4: Event ingress) |
| `/debug/event-sources` | `{"eventSources":[{"name","upstream","protocol","group","reading","since","errorKind","reason","ending","lag","atWork","held":[{"code","messages"}],"paused","partitions":[{"topic","partition","nextOffset","endOffset","stopped":{"since","cause","errorKind","reason","position","code","status","attempts"}}],"partitionsOmitted"}]}`, one entry per event source of the active Revision, and one per source that is not in it any more and still has messages at work, in name order, Planned (M4: Event ingress). Times are RFC 3339 UTC, lists `[]` when empty, and what nobody knows or does not apply is null |
| `/config/dump` | RFC 8785 JSON of `{"content","digest","lastKnownGood","revision"}` |
| `/tap` | `application/x-ndjson`, one event per sampled exchange: `time`, `traceId`, `listener`, `protocol`, `route`, `method`, `host`, `path` (normalized, no query), `status`, `code`, `durationMs`, `requestBytes`, `responseBytes`, `messagesIn` and `messagesOut` where the Node counted the messages of a stream or session, `inputTokens` and `outputTokens` where the request called an `AIProvider`, `upstream`, `endpoint`, `consumer`, `requestHeaders`, `responseHeaders` |
| `/test/messages` | The request is one JSON object, `{"source","topic","key","value","headers":[{"name","value"}],"contentType","time"}`. The answer is `application/x-ndjson`, one object each time that the message has to wait and a last one with its `result`: `{"attempts","status","code","held","letterCode","letterDetail","result","deadLetter":{"upstream","topic","key","value","headers":[{"name","value"}]}}`, where a member but `attempts` is left out when it has nothing to say. Each `key` and `value` is base64 ([Messages of a test run](#messages-of-a-test-run)). Planned (M4: Event ingress) |

In `/debug/event-sources`, Planned (M4: Event ingress), `reading` says whether the source takes messages, and `since` when that began or ended. While it takes none, `errorKind` has the [error kind](09-traffic-management-and-resilience.md#error-codes-this-document-owns) that the client of its brokers has found and `reason` the cause in the fixed words of the process log, each null where there is none, as before the first try has ended. `ending` marks a source that takes no further message and is gone once those at work are, since a Hot Reload left it out or the Node drains. `lag` is what [`ruralz_ingress_lag_messages`](10-observability.md#ruralz-gateway-metrics) has. `atWork` counts the messages that the Node works on, `held` those of them that wait, by the code of what they wait for, and `paused` those at which the source is [paused](07-multi-protocol.md#how-a-message-ends).

Its `partitions` are those of Kafka that the Node has: the group goes on at `nextOffset`, and `endOffset` is the one behind the last record. Those that stand still come first, each by topic and number. The list has at most 1,000 of a source (target), and `partitionsOmitted` counts the rest. A source of NATS or MQTT has one entry for all of it, with the topic of the message at which it stands still, the oldest where there are several.

`stopped` is null, or says since when and why a partition stands still. Its `cause` is `poison` for a message that cannot succeed, `dead_letter` for one whose dead letter is refused, `unreadable` for records that the Node cannot get, such as a batch that does not fit `maxFetchBytes` or is damaged, and `fault` for a message of Kafka that a [fault](#faults) of the Node keeps. `errorKind` and `reason` say why a dead letter was refused or the records do not come. `position` is that of the message, `<topic>/<partition>/<offset>` in Kafka, `<stream>/<sequence>` in JetStream and null for MQTT; `code` and `status` are those that its last attempt ended with, and `attempts` counts how many it had. [How a message ends](07-multi-protocol.md#how-a-message-ends) tells what to do about each cause.

The Node answers from what it knows, so the request asks no broker and no message waits for it. The body never has the value, the key or a header of a message, a topic that an expression made, or a credential, and the words of a broker are in the process log alone.

Each `/tap` subscriber samples exchanges at its own `?sample=` rate in (0, 1], default 1; any other value is 400 `RZ-RT-022`. Credential headers and those whose names contain `token`, `secret`, `key`, `password`, `session` or `auth` read `[REDACTED]`, and so does `ruralz-client-id`, which has what a [device](07-multi-protocol.md#mqtt-listeners) calls itself, Planned (M4: Event ingress); bodies, queries and secrets never appear. The token counts are what the providers reported for all model calls of the request: `inputTokens` with those of the Prompt Cache, `outputTokens` with reasoning, 0 where none was reported. At most 4 subscribers hold 1 MiB buffers (target); a laggard loses events, counted by `ruralz_tap_events_dropped_total`, and gets one `{"dropped":N}` line before its next event. Each write to a subscriber has a 10 s deadline (target); a subscriber that misses it is dropped and its slot freed.

### Messages of a test run

`ruralz test run --bundle` launches its `ruralzd` with `RURALZ_TEST_MESSAGES=true` when the Bundle has [event sources](07-multi-protocol.md#topic-ingress), Planned (M4: Event ingress). They connect to no broker then, and take the messages of the [message cases](../reference/01-cli-and-api-surface.md#message-cases) instead, which come at `/test/messages`. No other Node has the path: it is 404 `RZ-RT-020` there, like any unknown one. A Node with the setting says so in its process log at `warn`, and refuses start unless `RURALZ_BIND_LOOPBACK` is `true` and `RURALZ_CONFIG` is a path ([Admin ports](08-security-and-identity.md#admin-ports)).

The Node treats such a message as one that it read from a broker: it [becomes a request](07-multi-protocol.md#a-message-as-a-request), has its attempts and [ends](07-multi-protocol.md#how-a-message-ends) by the same rules, and the same metrics count it. What is different:

- **Between two attempts** the Node waits 10 ms (target), also after a `Retry-After` of the Upstream, so that a case for the last one of several attempts ends soon. A hold lasts as long as on any Node.
- **A dead letter** goes to no broker. The answer has it as `onPoison.upstream` would have published it, with the topic, the key, the value and the headers that its `messaging` gives it. A message for which no letter can be made ends as on any Node.
- **A pause** is the end of the message, and the source goes on with the next one.
- **The position** counts the messages of the Node: `<topic>/0/<n>` for Kafka and `<stream>/<n>` for NATS.
- **No source is down.** `group` and `start` have no effect, and the degraded reason `event_source_down` never comes up. Nobody knows how many messages wait, so `ruralz_ingress_lag_messages` has no series and `lag` is null at `/debug/event-sources`.

Brokers that Routes publish to are connected as on any Node.

**The request.** `source` names an event source of the active Revision, and `topic` a topic that it reads. `key` is for Kafka, `contentType` for MQTT, and `time`, in RFC 3339, for Kafka and NATS, by default the time at which the message came. A `value` of `null` is a Kafka record without a value.

**The answer.** It begins as soon as the source has the message. `attempts`, `status` and `code` say how far the message is and how its last attempt ended, or with `held` what it waits for. `letterCode` and `letterDetail` say why it is no dead letter yet, or cannot be one. The last line has the `result`:

| `result` | The message |
|---|---|
| `done` | Is done: a broker would have its confirmation |
| `dead-letter`, `skip`, `pause` | Is poison, and the source did with it what its `onPoison` says |
| `back` | Went back without an end, since no source of the active Revision reads it any more, or since the Node drains |

So no message is left without an answer. One that a source gives back for another reason, such as a Hot Reload that changes how it reads, goes to that source again after 250 ms at most (target). A client that goes away calls its message off.

**Refusals.** They come before the source has the message, as problem documents:

| Code | When |
|---|---|
| 400 `RZ-RT-028` | The body is not such an object, or has not come 10 s after the header (target) |
| 400 `RZ-RT-009` | The source could not have read the message from its broker: it is unknown, does not read the topic, or has no place for a member or a header |
| 413 `RZ-RT-003` | The message is larger than its source reads, `maxFetchBytes` for Kafka and else 64 MiB (target), or the body is larger than the base64 of the largest such message and 1 MiB more (target) |
| 503 `RZ-RT-005` | The Node has 4 such requests already (target) |
| 503 `RZ-RT-016` | The Node drains |

## Failure semantics

`failureMode` applies when a Filter or Plugin cannot decide (pack 8.10), except for CEL fields with their own rule ([Error handling](#error-handling)). Security types are closed only (RZ-CFG-029). Codes are `RZ-<AREA>-<NNN>` from the area's registry (pack 8.6):

| Filter class | Policy types | Default; allowed | Request Phase, `closed` | Request Phase, `open` | Response Phase before commit |
|---|---|---|---|---|---|
| cors | `cors` | closed; either | 503 `RZ-RT-011` | Skip; no CORS headers | `closed`: 502 `RZ-RT-012`; `open`: skip |
| auth | `auth.jwt`, `auth.api-key`, `auth.basic`, `auth.mtls`, `auth.jwt-sign`; `plugin` with `filterClass: auth` | closed; closed only | 401 `RZ-AUTH-<NNN>`, or `RZ-PLG-<NNN>` on a Plugin trap | Not allowed | `auth.jwt-sign`: 502 `RZ-RT-012` |
| authz | `authz.*`; `plugin` with `filterClass: authz` | closed; closed only | 403 `RZ-AUTH-<NNN>`, by default `RZ-AUTH-015`, or `RZ-PLG-<NNN>` on a Plugin trap | Not allowed | Not applicable |
| admission | `ratelimit`, `quota`, `ai.token-budget` | open, but closed for `ai.token-budget`; either | 503 `RZ-STS-<NNN>`; `RZ-RL-<NNN>` or `RZ-AI-<NNN>` on a CEL error | Admit unchecked | Not applicable |
| validation | `validation.json-schema`, `validation.graphql`, `ai.guardrail` | closed; either | 503 `RZ-RT-011` or `RZ-AI-<NNN>` | Skip the check | `ai.guardrail`: 502 `RZ-AI-<NNN>` or skip |
| cache | `cache`, `ai.semantic-cache` | open; either | 503 `RZ-STS-<NNN>`, or `RZ-AI-<NNN>` for a failed embedding call (pack 8.7); a `config.key` error always bypasses | Bypass the cache | Store skipped |
| upstream-auth | `auth.upstream-oauth2`, `auth.upstream-sigv4` | closed; closed only | 401 `RZ-AUTH-020` (pack 8.10) | Not allowed | Not applicable |
| transform | `headers`, `transform.request`, `transform.response`, `ai.mcp` | closed; either, but closed only for `ai.mcp`, which alone answers its Route | 503 `RZ-RT-011`, or `RZ-AI-<NNN>` for `ai.mcp` | Skip; not allowed for `ai.mcp` | `closed`: 502 `RZ-RT-012`; `open`: skip |
| custom | `plugin` with `filterClass: custom` (the default) | closed; either | 503 `RZ-PLG-<NNN>` | Skip | `closed`: 502 `RZ-PLG-<NNN>`; `open`: skip |

A `plugin` Policy with another `filterClass` takes that class's position and row, with `RZ-PLG-<NNN>` on a trap or limit (pack 8.6); its `failureMode` defaults to `closed`, and `open` is allowed except for auth and authz (pack 10). After commit, an `onChunk` failure ends the stream under `closed` (SSE `error` event, WebSocket close 1011, gRPC trailer status, GraphQL `error` message, HTTP/2 or HTTP/3 stream reset) and passes the chunk under `open`: as the Policy got it, or for a Policy that holds back text of earlier chunks as it leaves the chunk, so that nothing is lost ([Guardrail failures and decisions](06-ai-llm-gateway.md#guardrail-failures-and-decisions)). A decision never uses `RZ-STS-<NNN>`. A Filter that cannot decide without supplying a code, such as after a recovered panic, takes 401 `RZ-AUTH-002` (auth) or 503 `RZ-RT-011` (admission, cache). Dependency failures follow System overview's [boundary table](01-system-overview.md#failure-semantics-at-component-boundaries), each a degraded-state metric (P10).

A response body that a Policy reads whole, itself or in its `spec.when`, and that the Node cannot read to its end leaves no response to pass on, so the code of that failure answers in its place under either `failureMode`: 502 `RZ-UP-010` over its cap, or `RZ-RT-015` on a composition step, 503 `RZ-RT-004` without buffer budget, 504 `RZ-RT-034` for an event stream past the Route `timeout`, and otherwise the [Upstream codes](09-traffic-management-and-resilience.md#error-codes-this-document-owns).

A GraphQL subscription has no response body at all, so a Policy that reads one cannot decide on it. The Node knows that before any leg runs: under `closed` it refuses the subscription with `RZ-RT-012`, whatever the class of the Policy, and under `open` the subscription goes on without that Phase of the Policy ([Policies that read a response body](07-multi-protocol.md#policies-that-read-a-response-body)).

A fault outside any request, while the Node validates, compiles or activates a Revision, never reaches traffic: it rejects that Revision with RZ-CFG-045 and the active Revision keeps serving ([Activation](#activation)).

### Error response format

This document owns the error response format (pack 8.6): an RFC 9457 problem document (`application/problem+json`) with extension members `code` and `requestId`, the request's OpenTelemetry trace ID ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)). On an AI Route the members in which the client's API has an error stand in front of them ([Error answers](06-ai-llm-gateway.md#error-answers)).

```json
{"title": "No matching Route", "status": 404, "code": "RZ-RT-001", "requestId": "4bf92f3577b34da6a3ce929d0e0e4736"}
```

A gRPC, gRPC-Web or Connect call gets the matching `grpc-status` in its own protocol, also where no Route takes it or the Node refuses it before the match, as long as its header section says that it is one ([Status mapping](07-multi-protocol.md#status-mapping)). An upgraded WebSocket gets a close code, as [Multi-protocol](07-multi-protocol.md) maps them. A refusal of the GraphQL operation that a client sent is a GraphQL result with the code in `extensions.code` ([Operation limits](07-multi-protocol.md#depth-complexity-and-persisted-queries)), in an event stream with status 200 for a [client that takes nothing else](07-multi-protocol.md#clients-of-events-alone); what says nothing about the operation, such as a spent buffer budget or a body that does not come in time, stays a problem document.

A committed event stream carries the problem document in an `error` event; its `status` is the one the code has before commit, and 502 for a code that has none, such as `RZ-UP-009`. The body never echoes request content.

### RZ-RT registry

`RT` covers request and response handling on a Node outside Upstream legs (pack 8.6).

| Code | Status | Meaning |
|---|---|---|
| RZ-RT-001 | 404 | No Route matched on this listener or event source, or nothing behind the Route can take a gRPC call ([Status mapping](07-multi-protocol.md#status-mapping)) or a request that would be [transcoded](07-multi-protocol.md#http-rules) |
| RZ-RT-002 | 431 | Request target and headers exceed `limits.maxRequestHeaderBytes` |
| RZ-RT-003 | 413 | Request body, or the message or request that it is transcoded to, exceeds `limits.maxRequestBodyBytes`, or what a GraphQL request or the variables of a fixed operation become exceeds [its bound](07-multi-protocol.md#what-a-request-becomes); or a message to a broker is larger than `messaging.maxValueBytes`, or one of a [test run](#messages-of-a-test-run) than its event source reads, Planned (M4: Event ingress) |
| RZ-RT-004 | 503 | The buffer budget cannot cover a gate, step body, GraphQL operation or stream reservation |
| RZ-RT-005 | 503 | The Node in-flight ceiling, or the share of it that long-lived operations may hold, is full; or the Node has as many messages of a [test run](#messages-of-a-test-run) as it takes at a time, Planned (M4: Event ingress) |
| RZ-RT-006 | 500 | `match.when` runtime error; no fallthrough |
| RZ-RT-007 | 504 | Route `timeout` expired before any Upstream attempt |
| RZ-RT-008 | 403 | A CORS preflight that a `cors` Policy rejects, or the page of another origin that may not open a WebSocket session ([Pages of other origins](07-multi-protocol.md#pages-of-other-origins)) |
| RZ-RT-009 | 400 | Rejected by a `validation.json-schema` Policy; or a message of a [test run](#messages-of-a-test-run) that its event source could not have read from its broker, Planned (M4: Event ingress) |
| RZ-RT-010 | 404 | A composition ran no step: no `conditional` or `sequential` step's `when` is true |
| RZ-RT-011 | 503 | A Policy could not decide under `closed` without a code of its own: `cors`, `validation.*`, `headers`, `transform.*`, a recovered fault in an admission or cache Policy, or a Policy's own answer to a gRPC call that is no reply of its method ([Policies on calls](07-multi-protocol.md#policies-on-calls)); or the Policy of an [MQTT listener](07-multi-protocol.md#mqtt-listeners) did not decide on a device within 10 s (target), Planned (M4: Event ingress) |
| RZ-RT-012 | 502 | A response-Phase Policy failed under `closed`, or reads a response body, which a GraphQL subscription does not have |
| RZ-RT-013 | 502 before commit; stream ended after | A streamed chunk, or what a GraphQL event is made of, exceeded its cap, or the `open` envelope of a multiplexed WebSocket session or the messages that wait for its client did |
| RZ-RT-014 | 503 before commit; stream ended after | The pinned snapshot's grace period ended |
| RZ-RT-015 | 502 | A composition step, or a Route's fixed GraphQL operation, failed on a CEL runtime error, a computed path request hardening refuses, a body over `maxBodyBytes`, a body the merge rules cannot take or a recovered fault; or the subgraph answers to a federated GraphQL operation do not fit together or exceed their bound; or what a service sends for a GraphQL subscription, or for an operation on a session, is no GraphQL result or breaks the protocol of the subscription; or a `messaging` expression failed or gave what [the message cannot take](07-multi-protocol.md#publishing-from-http) |
| RZ-RT-016 | 503 before commit; stream ended after | The Drain deadline was reached; or a request found no Revision, or a device that is not signed in, or a message of a [test run](#messages-of-a-test-run), found a Node that drains, Planned (M4: Event ingress) |
| RZ-RT-017 | 400 | Request target, framing or WebSocket handshake rejected by request hardening, or a gRPC call that breaks its protocol, or a message with a topic that no path can have, Planned (M4: Event ingress) |
| RZ-RT-018 | 504 | An `only-if-cached` request got no answer from the Response Cache or the Semantic Cache |
| RZ-RT-019 | 503 | The admin `/tap` subscriber limit is reached |
| RZ-RT-020 | 404 | No admin endpoint at this path |
| RZ-RT-021 | 405 | Method not allowed on this admin endpoint |
| RZ-RT-022 | 400 | The admin `/tap` `?sample=` value is not a number in (0, 1] |
| RZ-RT-023 | 400 | A WebSocket upgrade on a Route that serves no session, such as one whose Upstream protocol is `http` |
| RZ-RT-024 | 503 | No Revision is active yet, so this admin endpoint has nothing to serve |
| RZ-RT-025 | 500 before commit; stream ended after | An internal fault in request handling outside the Filter Chain |
| RZ-RT-026 | 416 | A Range request that the stored Response Cache entry cannot satisfy |
| RZ-RT-027 | 500 | A redirect without a valid `Location`: its `locationExpression` failed at runtime or yielded an invalid `Location` |
| RZ-RT-028 | 400 | A request body with a JSON media type that is not strict JSON, on a Route that reads or [transcodes](07-multi-protocol.md#transcoded-requests) it, or such a message of a [JSON call](07-multi-protocol.md#json-calls-and-edited-messages); or a request to `/test/messages` that has [no message](#messages-of-a-test-run), Planned (M4: Event ingress) |
| RZ-RT-029 | 400 | A transcoded request whose path, query or body does not fit the method's request message, a message that no HTTP rule of its method carries, or a message of a call that does not fit its method ([HTTP/JSON transcoding](07-multi-protocol.md#httpjson-transcoding-and-reflection)) |
| RZ-RT-030 | 426 | A plain request, or a WebSocket handshake of a version other than 13, on a Route whose Upstream protocol is `websocket` |
| RZ-RT-031 | 408 | The body prefix that `match.graphql` reads did not arrive in time |
| RZ-RT-032 | 413 | A field `match.graphql` needs lies beyond the body prefix it reads |
| RZ-RT-033 | 400 before commit; GraphQL `error` on a session | A GraphQL operation was refused: its syntax, the supergraph's schema, an operation limit, no plan across the subgraphs, an untrusted document or a session bound |
| RZ-RT-034 | 504 | A buffered event stream, on an AI Route in any framing, did not end within the Route `timeout` |
| RZ-RT-035 | None; session closed | The WebSocket multiplexer closed a session: a failed reservation or the write deadline |

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-data-plane-1 | Should the Bounded resources defaults be configurable, and should `limits.maxRequestHeaderBytes` have a 256 KiB schema maximum (target)? | (a) Fixed defaults and that maximum (current); (b) fields under `Gateway.spec.listeners[]`; (c) `RURALZ_*` settings | configuration-model | No |
| OQ-data-plane-3 | How are workflow compositions declared? | (a) `sequential` with per-step `when` (current); (b) a `workflow` mode with dependencies; (c) nested composition by Route reference | data-plane | No |
| OQ-data-plane-7 | Does health panic mode need a threshold? | (a) All-or-nothing (current); (b) a panic percentage field; (c) fail with an `RZ-UP-<NNN>` code | traffic-management-and-resilience | No |
| OQ-data-plane-10 | Should streams get time-to-first-byte and idle limits besides the Route `timeout`? | (a) No (current); (b) new stream fields; (c) a fixed idle default | traffic-management-and-resilience | No |
| OQ-data-plane-16 | Should a Hot Reload that replaces an `http3` listener keep its QUIC connections? | (a) No; they are lost and clients reconnect (current); (b) keep the UDP socket and QUIC transport when only non-socket settings change; (c) connection-ID steering to the new server | data-plane | No |
| OQ-data-plane-17 | How does `transform.response` read an XML response body for SOAP integration? | (a) A `plugin` Policy for XML responses (current); (b) an XML decoder exposing XML bodies to CEL as `dyn`, a Configuration model change | data-plane | Yes, for the SOAP integration row (M5) |
| OQ-data-plane-18 | Should overload keep the fixed in-flight ceiling, or move to an adaptive limiter? | (a) Fixed in-flight ceiling (current); (b) an adaptive limiter | data-plane | No |
| OQ-data-plane-19 | Should listeners bound concurrent TLS handshakes, so a burst of new connections cannot slow established traffic? | (a) `GOMAXPROCS` at once (proposed); (b) none; (c) a listener field | data-plane | No |
| OQ-data-plane-22 | How much may an Upstream send of a response before the client takes any of it, and a client over HTTP/1.1 or HTTP/3 before the Node reads it? This bounds what slow and hostile peers hold, and also how fast one large message comes from far away | (a) 256 KiB each: for 20,000 responses that wait 5 GiB over HTTP/2 or HTTP/3, and 10 GiB over HTTP/1.1, where the kernel counts its packets too, another 10 GiB for 20,000 clients that send ahead over HTTP/1.1, and 5 MB/s at a round trip of 50 ms (hypothesis) (current); (b) 64 KiB, as for request data over HTTP/2 and `grpc` Upstreams: a quarter of that memory and 1.3 MB/s (hypothesis); (c) a field of the listener and one of the Upstream; (d) 256 KiB of each connection, and up to 4 MiB of as many as a share of the Node's memory allows, so a few large messages from far away come as fast as the kernel alone lets them, on Linux 5.15 and newer; (e) over HTTP/2 and HTTP/3 what `net/http` and quic-go allow by themselves, 4 and 6 MiB: 80 GiB and more (hypothesis); (f) 256 KiB over HTTP/2 and HTTP/3 alone, while HTTP/1.1 keeps the kernel's own growth, up to 6 MiB of a connection before Linux 6.18 and 32 MiB since (hypothesis), and operators bound it with `net.ipv4.tcp_rmem` | data-plane | No |
