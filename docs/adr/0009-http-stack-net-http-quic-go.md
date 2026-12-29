---
id: ADR-0009
title: "HTTP stack: net/http and quic-go, no fasthttp"
status: accepted
---

# ADR-0009: HTTP stack: net/http and quic-go, no fasthttp

## Context and problem statement

Ruralz Gateway (`ruralzd`) terminates HTTP/1.1 and h2c on the `http` listener (8080), HTTP/1.1 and HTTP/2 on `https` (8443) and, with `http3: true`, HTTP/3 on UDP 8443; it forwards to `http` Upstreams, whose `httpVersion` field, Planned (M3: HTTP/3), adds h2c and HTTP/3, and serves admin on 9901 (foundation pack section 8.4). Ruralz Control serves the Control Stream on 8091 through `connectrpc.com/connect` ([ADR-0007](0007-control-stream-protocol.md)), and the REST API and Ruralz Console on 8090. gRPC ingress, WebSocket and SSE share the client listeners ([Data plane](../architecture/03-data-plane.md#listeners-and-protocols)).

Which stack carries these protocols in a `CGO_ENABLED=0` binary ([ADR-0001](0001-implementation-language-go.md)), keeps every stream, buffer and deadline bounded, and still offers HTTP/3? HTTP/3 is Planned (M3: HTTP/3).

## Decision drivers

- **One handler model** for every client wire format, so the Router and Filter Chain behave alike on every protocol (P7) ([Vision](../vision/01-vision-and-positioning.md#principles)).
- **Composition with selected libraries**: soft criterion S3 favors `net/http` handlers and `context.Context` cancellation ([Selection criteria](../engineering/01-tech-stack-and-libraries.md#selection-criteria)).
- **Bounded resources**: stream, buffer, frame and deadline limits on every listener, HTTP/3 included, within the data plane's [Bounded resources](../architecture/03-data-plane.md#bounded-resources) budget.
- **Gates G1 to G3**: pure Go, a G2 license, and cryptography from the Go Cryptographic Module or a named exception.
- **Accepted cost**: allocation overhead above a zero-copy stack is accepted, stated as a (hypothesis) (P10).

## Considered options

1. **net/http plus quic-go**: `net/http` for HTTP/1.1, HTTP/2 and h2c through `Server.Protocols` and `HTTP2Config`, and quic-go `http3` for HTTP/3 ([source](https://go.dev/doc/go1.24)) ([source](https://github.com/quic-go/quic-go/releases/tag/v0.63.0)).
2. **net/http with x/net/http2**: its `Server`, `Transport` and `ConfigureServer`, and the `h2c` package ([source](https://github.com/golang/net/blob/v0.59.0/http2/server_common.go)) ([source](https://pkg.go.dev/golang.org/x/net/http2/h2c)).
3. **fasthttp**, a server outside `net/http`, on which connect-go cannot serve ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)).
4. **Standard-library HTTP/3 later**: that code is unexported on Go master, and its proposals are on hold ([source](https://github.com/golang/go/issues/70914)) ([source](https://github.com/golang/go/issues/77440)).
5. **TCP only**, with HTTP/3 Not planned.

## Decision outcome

Chosen option: "net/http plus quic-go", because the ingress libraries, connect-go, coder/websocket and `http.ResponseController` SSE flushing ([Library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog)), compose with `net/http` handlers, `HTTP2Config` exposes the limits the data plane needs without the `x/net/http2` types that x/net v0.59.0 deprecates ([source](https://github.com/golang/go/issues/78064)), and quic-go is the only researched pure-Go, MIT-licensed HTTP/3 implementation with a public Go API ([source](https://github.com/quic-go/quic-go)). This matches the foundation pack section 7 HTTP stack row. Rules:

| Surface | Rule | Planned |
|---|---|---|
| Client listeners | One `http.Server` per listener; `Server.Protocols` enables HTTP/1.1 and HTTP/2 (ALPN `h2`) on `https`, and HTTP/1.1 plus `UnencryptedHTTP2` on `http` (h2c by prior knowledge; no `Upgrade: h2c`) ([source](https://go.dev/doc/go1.24)) | |
| HTTP/2 settings | Only `HTTP2Config`; on client listeners `MaxConcurrentStreams`, `MaxReceiveBufferPerConnection`, `MaxReceiveBufferPerStream` and `MaxReadFrameSize`, set once at start. At Hot Reload, a changed listener gets a new socket and server | |
| Deadlines | Body reads and response writes use `http.ResponseController` deadlines ([source](https://pkg.go.dev/net/http#ResponseController)); server `ReadTimeout` and `WriteTimeout` stay unset on client listeners | |
| HTTP/3 | quic-go `http3` v0.67.x, pinned, on UDP at the `https` port when `http3: true`, which clients find through `Alt-Svc` at the listener's `http3AdvertisedPort`. It stands behind `internal/gateway/listener/h3`, whose API names no quic-go type and gives the handler the view of a request that `net/http` gives it over HTTP/2. quic-go reads each stream's headers before the handler runs, so HTTP/3 per-connection memory is the incoming-stream cap (`MaxIncomingStreams`) times the header limit plus receive windows (`MaxConnectionReceiveWindow`), and what quic-go sent and the client has not acknowledged, which the kernel keeps of a TCP connection: a QUIC connection takes the 40 slots of the Node connection ceiling that this amounts to, so the Node worst-case sum holds but for the 3 MiB that unread request data may take beside its window ([Bounded resources](../architecture/03-data-plane.md#bounded-resources)) (hypothesis). The Node counts that data from the events that quic-go records for a tracer ([source](https://github.com/quic-go/quic-go/blob/v0.67.0/interface.go)). The `ReadHeaderTimeout` of `http3.Server`, which v0.63.0 lacks, bounds each stream's header read ([source](https://github.com/quic-go/quic-go/blob/v0.67.0/http3/server.go)); body reads and response writes get `http.ResponseController` deadlines. 0-RTT stays off ([Security and identity](../architecture/08-security-and-identity.md#http3)) | Planned (M3: HTTP/3) |
| FIPS 140-3 mode | A `ruralzd` that runs in it (`crypto/fips140.Enabled`) refuses, never ignores, a Revision with `http3: true` on a listener or `httpVersion: http3` on an Upstream (foundation pack section 8.1), as a feature this Node does not serve, RZ-CFG-040: a NACK in Control mode, a rejected load in file mode. None of its listeners binds a UDP port. OQ-tech-stack-and-libraries-9 holds the other forms, and [ADR-0001](0001-implementation-language-go.md) the cost in a Cluster that mixes FIPS and default Nodes | Planned (M3: HTTP/3) |
| FIPS builds | FIPS release builds set the tag `ruralz_fips`, which the HTTP/3 packages exclude (`//go:build !ruralz_fips`) | Planned (M5) |
| Upstream layer | Own loop on `http.Transport`, not `httputil.ReverseProxy`; HTTP/1.1 in cleartext, HTTP/2 by ALPN over TLS. `HTTP2Config.StrictMaxConcurrentRequests` is false ([source](https://go.dev/doc/go1.26)), so a server's stream limit opens another connection; each attempt first takes a `circuitBreaker.maxConnections` slot, whose waiters count toward `maxPendingRequests` ([Circuit breakers](../architecture/09-traffic-management-and-resilience.md#circuit-breakers)), so nothing queues unseen in `http.Transport` | |
| Upstream `httpVersion` | `h2c` sets `UnencryptedHTTP2` on the `http.Transport`; `http3` uses the client connections of quic-go's `http3` under the same loop, with the same slots, 0-RTT off. They stand behind `internal/gateway/upstream/h3`, whose API names no quic-go type and which pools them itself: the `http3.Transport` of quic-go keeps one connection per host, on which a request waits at the server's stream limit ([source](https://github.com/quic-go/quic-go/blob/v0.67.0/http3/transport.go)). The operator states what the service speaks, so the Node neither probes nor falls back ([Upstream HTTP versions](../architecture/07-multi-protocol.md#upstream-http-versions)) | Planned (M3: HTTP/3) |
| Other servers | `net/http` on 9901 and on `ruralz-control` ports 8090, 8091 and 9902; the 8091 server unsets server timeouts and detects dead peers with `HTTP2Config` pings | |
| `golang.org/x/net/http2` | Non-deprecated low-level APIs only, such as `Framer` ([source](https://github.com/golang/net/blob/v0.59.0/http2/frame.go)); none in use | |
| fasthttp | Never linked | Not planned: it is not `net/http` |

*Figure 1: the stack per listener and upstream leg; dashed edges are Planned (M3: HTTP/3); native gRPC and WebSocket stay on TCP.*

```mermaid
flowchart LR
  c["API clients"]
  l80["http listener 8080: HTTP/1.1 and h2c"]
  l443["https listener 8443: HTTP/1.1 and HTTP/2"]
  u443["UDP 8443 when http3 is true"]
  nh["net/http Server with HTTP2Config"]
  q["quic-go http3, excluded from FIPS builds"]
  h["One http.Handler: Router and Filter Chain"]
  cg["gRPC ingress, whose answers connect-go writes"]
  ws["coder/websocket and SSE flushing"]
  tr["net/http Transport for http Upstreams"]
  gg["grpc-go client for grpc Upstreams"]
  tq["Pool of quic-go http3 client connections for http Upstreams with httpVersion http3"]
  up["Upstreams"]
  c --> l80 --> nh
  c --> l443 --> nh
  c -.-> u443 -.-> q
  nh --> h
  q -.-> h
  h -.-> cg
  h -.-> ws
  h --> tr --> up
  h -.-> gg -.-> up
  h -.-> tq -.-> up
```

### Consequences

- Good, because since v0.63.0 quic-go `http3` leaves `URL.Scheme` and `URL.Host` empty, as `net/http` does ([source](https://github.com/quic-go/quic-go/releases/tag/v0.63.0)), so one Router and Filter Chain serve all four HTTP versions.
- Good, because connect-go serves gRPC, gRPC-Web and Connect on `net/http` handlers ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)), so gRPC ingress shares the TCP listeners.
- Good, because `HTTP2Config` has exposed stream, receive-buffer and frame-size limits since Go 1.24 ([source](https://go.dev/doc/go1.24)), the ceilings the data plane sets.
- Bad, because `net/http` and quic-go allocate more than fasthttp (hypothesis), a cost [System overview](../architecture/01-system-overview.md#design-principles) accepts.
- Bad, because HTTP/2 rides the toolchain: it is `net/http/internal/http2` of the standard library ([source](https://github.com/golang/go/tree/release-branch.go1.27/src/net/http/internal)), so its behavior changes with a Go release, not with a module version, and builds on two Go releases run different HTTP/2 code.
- Bad, because quic-go is pre-1.0, breaks `http3` APIs on minor releases, and reaches the unexported `crypto/tls.aeadAESGCMTLS13` through `go:linkname` pending golang/go#79219 ([source](https://github.com/quic-go/quic-go/blob/master/FIPS140.md)), so a Go release can break its build.
- Bad, because FIPS builds lack HTTP/3, a feature difference that foundation pack section 1 and P1 otherwise forbid, allowed only by pack section 8.4 until OQ-tech-stack-and-libraries-9 closes ([ADR-0001](0001-implementation-language-go.md)).
- Bad, because `http.Transport` and grpc-go both reach Upstreams over HTTP/2 ([Library catalog](../engineering/01-tech-stack-and-libraries.md#library-catalog)), so client limits are set twice.
- Bad, because in-flight QUIC connections on UDP 8443 are lost, while TCP connections Drain, at a Zero-Downtime Upgrade ([ADR-0015](0015-zero-downtime-upgrades-so-reuseport.md), OQ-system-overview-18) and when a Hot Reload replaces an `http3` socket (OQ-data-plane-16).
- Bad, because an Upstream on HTTP/3 has no fallback to TCP: where a network drops UDP, every attempt fails, and the operator has to set `httpVersion` back.
- Bad, because `http3` of quic-go is not `net/http` at the edges, such as where a request without content ends, what an aborted handler sends and how a request waits at a stream limit, so the two packages around it hold that difference and are checked against each quic-go minor.
- Bad, because quic-go keeps in the process what a client has not acknowledged, which the kernel does for TCP, so a Node has room for 500 QUIC connections (target) where it has room for 20,000 on TCP.
- Bad, because the count of unread request data has quic-go record an event for each packet, which takes about 10% more processor time for a large download and 2% for a small request or an upload (hypothesis).

### Confirmation

- **forbidigo rule**: golangci-lint bans the deprecated `x/net/http2` `Server` and `Transport` in Ruralz code ([Repository layout and conventions](../engineering/02-repository-layout-and-conventions.md#golangci-lint-linter-set)).
- **Dependency admission**: fasthttp, marked "Never" under [Alternatives not chosen](../engineering/01-tech-stack-and-libraries.md#alternatives-not-chosen), has no catalog row, so [Admission](../engineering/01-tech-stack-and-libraries.md#admission) rejects it; quic-go minor bumps follow the [Update policy](../engineering/01-tech-stack-and-libraries.md#update-policy).
- **Protocol conformance suite** in the PR pipeline's `integration` job, which every release has passed: HTTP/1.1 and HTTP/2 cases, with Ruralz-written HTTP/2 frame cases on the `x/net/http2` `Framer`, and, Planned (M3: HTTP/3), HTTP/3 cases that assert the QUIC stream cap and per-connection memory against the HTTP/3 Bounded resources rows, beside the external suites h2spec for HTTP/2 and h3spec for HTTP/3 ([Conformance suites](../engineering/03-testing-and-quality-strategy.md#conformance-suites)).
- **FIPS refusal**, Planned (M3: HTTP/3): the protocol suite asserts that a `ruralzd` in FIPS 140-3 mode rejects a Revision with `http3: true` or `httpVersion: http3` with RZ-CFG-040, keeps the active one serving and binds no UDP port.
- **FIPS job**, Planned (M5): `go list -deps -tags ruralz_fips ./cmd/ruralzd` fails if quic-go appears ([ADR-0001](0001-implementation-language-go.md)).
- **Amendment trigger**: a pull request that adds an HTTP server or client library, or sets an HTTP/2 option outside `HTTP2Config`, MUST amend this ADR.

## Pros and cons of the options

### net/http plus quic-go

- Good, because h2c has been built into `net/http` since Go 1.24 ([source](https://go.dev/doc/go1.24)).
- Bad, because quic-go requires Go 1.26 since v0.62.0 and is a named G3 exception ([FIPS build](../engineering/01-tech-stack-and-libraries.md#fips-build)).

### net/http with x/net/http2

- Good, because it would work on older Go releases, and low-level types such as `Framer` are not deprecated ([source](https://github.com/golang/net/blob/v0.59.0/http2/frame.go)).
- Bad, because x/net v0.59.0 deprecates `Server` and `ConfigureServer` in favor of `http.Server` and `Server.Protocols` ([source](https://github.com/golang/net/blob/v0.59.0/http2/server_common.go)), and the `h2c` package too ([source](https://pkg.go.dev/golang.org/x/net/http2/h2c)).

### fasthttp

- Good, because it would likely allocate less per request than `net/http` (hypothesis).
- Bad, because connect-go needs `net/http` handlers ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)), so a Node would run two server stacks.

### Standard-library HTTP/3 later

- Good, because it would drop a pre-1.0 dependency and its G3 exception, if the standard-library code avoids quic-go's FIPS workarounds (hypothesis).
- Bad, because Go 1.26 and Go 1.27 ship no HTTP/3 ([source](https://go.dev/doc/go1.27)) and no date is published ([source](https://github.com/golang/go/issues/70914)), leaving the Planned (M3: HTTP/3) HTTP/3 work without a library.

### TCP only

- Good, because it drops quic-go, its G3 exception and the QUIC loss at upgrade.
- Bad, because it gives up HTTP/3 and the lossy-network use case that [Multi-protocol](../architecture/07-multi-protocol.md#http11-http2-and-http3) names.

## More information

- Owning document: [Data plane](../architecture/03-data-plane.md#listeners-and-protocols), with [Bounded resources](../architecture/03-data-plane.md#bounded-resources) and [Upstream layer](../architecture/03-data-plane.md#upstream-layer); catalog rows: [Tech stack and libraries](../engineering/01-tech-stack-and-libraries.md#library-catalog) and [foundation pack section 7](../_meta/foundation-pack.md#7-technology-decisions-fixed-details-in-docsengineering01-tech-stack-and-librariesmd-and-adrs).
- Related decisions: [ADR-0001](0001-implementation-language-go.md) (builds, FIPS), [ADR-0007](0007-control-stream-protocol.md) (Control Stream) and [ADR-0015](0015-zero-downtime-upgrades-so-reuseport.md) (upgrades).
- Revisit when the standard library ships a public HTTP/3 API.
