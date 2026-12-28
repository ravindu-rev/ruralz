---
id: ADR-0012
title: "GraphQL engine: wundergraph/graphql-go-tools v2"
status: accepted
---

# ADR-0012: GraphQL engine: wundergraph/graphql-go-tools v2

## Context and problem statement

Ruralz Gateway (`ruralzd`) serves GraphQL through `Route.spec.match.graphql` and `Upstream.spec.protocol: graphql` ([Configuration model](../architecture/02-configuration-model.md#route)), Planned (M3: gRPC and GraphQL). [Multi-protocol](../architecture/07-multi-protocol.md#graphql) defines pass-through, forwarding each operation to one `graphql` Upstream, and federation, planning across subgraph Upstreams. Clients subscribe over `graphql-transport-ws`, `graphql-ws` or SSE; Upstreams over `graphql-transport-ws` or SSE.

Which Go library plans and resolves these operations inside a `CGO_ENABLED=0` binary ([ADR-0001](0001-implementation-language-go.md)), while the Router, the Filter Chain, the reading of documents and buffer accounting stay Ruralz code? Federation is part of the multi-protocol differentiator.

## Decision drivers

- **Federation versions 1 and 2 and subscriptions** from one engine (foundation pack section 7).
- **A library, not a server**, so GraphQL keeps its Filter Chain Phase mapping (P7, [Vision](../vision/01-vision-and-positioning.md#principles)).
- **Runtime configuration**: a Revision, not a rebuilt binary, carries Routes and the pinned supergraph schema (`Route.spec.graphql`); Hot Reload activates it (P5).
- **Gates G1 to G3** and criteria S1 to S4, S6 and S7 ([Selection criteria](../engineering/01-tech-stack-and-libraries.md#selection-criteria)); S3 and S4 also govern the upstream seam.
- **Shared validation**: all three binaries report the same GraphQL errors, in `ruralz bundle validate` rather than as Node NACKs ([Configuration model](../architecture/02-configuration-model.md#validation-and-diff-semantics)).
- **One reading**: the operation that the limits and the Policies saw is the one that runs, so no text of a client or a Bundle is read by two parsers that can differ.
- **Separate clients**: nothing that one client's request brings from a subgraph may reach another client.
- **Bounded memory**: events and subgraph bodies are reserved from Gateway `limits.maxBufferedBytes`, and a request's subgraph bodies together fit `maxResponseBodyBytes` ("Bounded everything", [System overview](../architecture/01-system-overview.md#design-principles)).

## Considered options

1. `github.com/wundergraph/graphql-go-tools/v2`: lexer through planner and resolver, with a federation-aware datasource ([source](https://github.com/wundergraph/graphql-go-tools)) ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)).
2. `99designs/gqlgen`, a schema-first code-generation server framework ([source](https://github.com/99designs/gqlgen)).
3. `movio/bramble`, a federation gateway ([source](https://github.com/movio/bramble)).
4. `graphql-go/graphql`, a port of graphql-js ([source](https://github.com/graphql-go/graphql)).
5. An external GraphQL router as a `graphql` Upstream.
6. No engine: GraphQL forwarded as plain HTTP under HTTP-level Policies.

## Decision outcome

Chosen option: "`github.com/wundergraph/graphql-go-tools/v2` engine (federation versions 1 and 2, subscriptions)", because it is the only researched Go library that plans federation versions 1 and 2 with batched entity calls and supports subscriptions ([source](https://github.com/wundergraph/graphql-go-tools)), and it "is not a GraphQL server by itself" ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)). It matches foundation pack section 7. Ruralz has it plan operations and join the answers of subgraphs, and does everything around that itself. Rules:

| Surface | Rule | Planned |
|---|---|---|
| Module | v2 only, v2.38.x floor, the version the gRPC and GraphQL study (R-1) measured; v1 is "deprecated and retracted" ([source](https://github.com/wundergraph/graphql-go-tools)) | Planned (M3: gRPC and GraphQL) |
| Documents | Ruralz reads, checks and prints every document itself, by the grammar and the validation rules of the specification ([Reading a document](../architecture/07-multi-protocol.md#reading-a-document)), and the engine gets only text that Ruralz wrote. The engine's own reader ([source](https://github.com/wundergraph/graphql-go-tools/tree/v2.38.0/v2/pkg/lexer)) ends a text at a zero byte and an unterminated string at its line, takes unknown bytes as names, and accepts empty argument lists and any depth of nesting, so a limit and a service could see two operations in one text | Planned (M3: gRPC and GraphQL) |
| `ruralzd` | `engine/plan`, `engine/resolve` and the planner of `graphql_datasource` behind one package (S7), `internal/graphql/planner`, whose API has no type of the engine. It resolves with `ResolveGraphQLResponse` under options that share no request and no result across clients; Ruralz frames client subscriptions itself. The study measured 12.6 MiB of stripped growth | Planned (M3: gRPC and GraphQL) |
| `ruralz-control`, `ruralz` | The same package without a transport, so supergraph planning errors appear in `ruralz bundle validate`: the study planned federated queries and subscriptions with a planner factory that holds no client, no request sent. `graphql_datasource` links `engine/resolve`, its subscription client and the gRPC data source with it, which Ruralz code there never calls: 12.0 MiB of stripped growth on the CLI, 3.6 MiB more than validation alone, accepted so planning errors surface offline ([Tech stack](../engineering/01-tech-stack-and-libraries.md#dependency-graph)) | Planned (M3: gRPC and GraphQL) |
| Federation | Plans against a supergraph SDL composed outside Ruralz and pinned by digest in `Route.spec.graphql.supergraph`, since v2 has no composition package; `graphql.subgraphs` maps each subgraph to a `graphql` Upstream ([Supergraph](../architecture/07-multi-protocol.md#supergraph)). The engine reads no supergraph SDL, so a Ruralz reader derives each subgraph's upstream schema, root and child nodes, keys, `@requires` and `@provides` from its `@join__` directives, a version 1 subgraph's entity extensions made definitions and unions made interfaces | Planned (M3: gRPC and GraphQL) |
| Plans | The engine has no bound on its work and can return a wrong plan without an error. Ruralz bounds the work, shows each plan to be right before its first use, and refuses an operation that has no right plan ([Planning](../architecture/07-multi-protocol.md#planning)) | Planned (M3: gRPC and GraphQL) |
| Limits | Depth and alias limits in both modes, field count in pass-through and complexity in federation, run per operation after fragment expansion and before any upstream call, with Multi-protocol defaults that a `validation.graphql` Policy changes ([Operation limits](../architecture/07-multi-protocol.md#depth-complexity-and-persisted-queries)). Until a pass-through schema source exists, pass-through skips schema validation | Planned (M3: gRPC and GraphQL) |
| Transport | `internal/gateway/graphql` speaks `graphql-transport-ws` and `graphql-ws` on the sessions of `internal/gateway/websocket`, and GraphQL over SSE on the streams of `internal/gateway/stream`. Each `subscribe` message, which carries a query, a mutation or a subscription, first passes the per-session operation cap and rate, an in-flight unit and a 32 KiB reservation (target), then `ratelimit` and `quota`, parse, normalization, `onRequestBody`, limits and its mode's upstream path; a denial is an `error` for that operation id, keeping the socket ([Subscriptions](../architecture/07-multi-protocol.md#subscriptions)) | Planned (M3: gRPC and GraphQL) |
| GraphQL upstream seam | In each fetch of a plan, a data source of Ruralz stands in the place of the one of `graphql_datasource`. It writes the request, sends it through the transport of the subgraph's upstream leg, which runs the leg Phases and takes an in-flight unit, and reads the answer into bytes reserved from `maxBufferedBytes`. The words of a subgraph's error never come to the engine, so one rule decides what a client sees of them ([Errors in a result](../architecture/07-multi-protocol.md#errors-in-a-result)). The engine writes the data of a result into memory, and Ruralz sends it once the engine is done ([Results](../architecture/07-multi-protocol.md#results)) | Planned (M3: gRPC and GraphQL) |
| Sharing | The engine shares subgraph requests, whole results and subscriptions among operations by a 64-bit hash without a secret, of inputs that clients can choose, and never compares these ([source](https://github.com/wundergraph/graphql-go-tools/blob/v2.38.0/v2/pkg/engine/resolve/subgraph_request_singleflight.go)). Its options for requests and results are off, and each result gets 64 random bits (target) in the place of the hash of its header fields. Its registry of subscriptions and its subscription client, which gives many of them one socket by such a hash, are not used ([Subgraph requests](../architecture/07-multi-protocol.md#subgraph-requests)) | Planned (M3: gRPC and GraphQL) |
| Subgraph subscriptions | The client of the next row opens each on the leg of the subgraph's Upstream, one for each operation, over a socket or as a `POST` answered by SSE. The engine resolves each event as a result of its own that begins with the data of the event | Planned (M3: gRPC and GraphQL) |
| GraphQL pass-through upstream | Queries and mutations use an HTTP upstream leg; each admitted `subscribe` opens its own `graphql-transport-ws` socket with a handshake that is an attempt of the upstream leg, never shared, so `onUpstreamRequest` runs per subscription; `internal/gateway/websocket` frames it. With `graphql.subscriptions: sse` it is a `POST` of its own, answered by SSE, and many share one HTTP/2 or HTTP/3 connection. The Node speaks these two to a service whatever its client speaks, and holds each event under `limits.maxChunkBytes` | Planned (M3: gRPC and GraphQL) |
| GraphQL module floor | gorilla/websocket v1.5.3 or newer, outside GO-2026-6278 ([source](https://pkg.go.dev/vuln/GO-2026-6278)), which v2.38 itself requires; it links coder/websocket for subgraph subscriptions instead | Planned (M3: gRPC and GraphQL) |

*Figure 1: packages each binary links, and where each operation meets the Filter Chain.*

```mermaid
flowchart LR
  cli["ruralz CLI"]
  cp["Ruralz Control (ruralz-control)"]
  val["internal/graphql: document reader, limits, supergraph reader, planner over engine/plan without a transport"]
  gw["Ruralz Gateway (ruralzd) listeners"]
  fcreq["onRequestHeaders"]
  wrap["internal/gateway/graphql: sessions, event streams and requests of clients"]
  sub["per subscribe message: operation cap, rate, in-flight unit, 32 KiB reservation, ratelimit and quota"]
  norm["internal/graphql: document reader, canonical text, validation where a schema exists"]
  fcbody["onRequestBody on the normalized operation"]
  lim["Ruralz depth, alias, field-count and complexity checks"]
  plan["engine/plan, and the proof of the plan"]
  res["engine/resolve with entity batching"]
  ds["Ruralz data source of each fetch"]
  leg["upstream leg: onUpstreamRequest per subgraph fetch or subscription"]
  sdl["graphql.supergraph: SDL pinned by digest"]
  up["graphql Upstreams (subgraphs)"]
  cli --> val
  cp --> val
  gw --> fcreq --> wrap
  wrap -- "query or mutation over HTTP" --> norm
  wrap -- "each subscribe message on a WebSocket" --> sub --> norm
  norm --> fcbody --> lim --> plan --> res --> ds --> leg --> up
  lim -- "pass-through: a request, or a subscription over a socket or an event stream" --> leg
  sdl -.-> plan
```

### Consequences

- Good, because one engine plans federation versions 1 and 2 and joins what subgraphs answer, for queries, mutations and the events of subscriptions, and its planner runs in all three binaries.
- Good, because Ruralz keeps listeners, the Router, the Filter Chain, the reading of documents and all framing, and every upstream fetch and subscription gets upstream-leg Phases ([applicability](../architecture/07-multi-protocol.md#filter-chain-applicability-per-protocol)).
- Good, because its own code is MIT-licensed, its v2 `go.mod` declares `go 1.26.0` with no C dependencies ([source](https://raw.githubusercontent.com/wundergraph/graphql-go-tools/master/v2/go.mod)), it tagged seven releases in 14 days ([source](https://github.com/wundergraph/graphql-go-tools/releases)) so it passes S1 and S2 (G1 to G3: Confirmation).
- Bad, because paying WunderGraph customers steer its features ([source](https://github.com/wundergraph/graphql-go-tools)), and that pace suggests API churn, which the S7 wrapper absorbs under the [Update policy](../engineering/01-tech-stack-and-libraries.md#update-policy).
- Bad, because a non-test file of `graphql_datasource` imports `stretchr/testify`, so every binary linking the data source links testify and, through the two, the standard library's `testing` and `net/http/httptest`: accepted as linked-only, since Ruralz code never imports it, and the study's size test notices when an upgrade drops it.
- Bad, because the license gate takes three modules that the planner links only by a review of each ([License rules](../engineering/01-tech-stack-and-libraries.md#license-rules)). `github.com/r3labs/sse/v2`, which the engine's subscription client reads event streams with and Ruralz never calls, is an MPL-2.0 named exception ([source](https://github.com/r3labs/sse/blob/v2.8.1/LICENSE)). `github.com/jensneuse/abstractlogger` v0.0.4, whose types are in the API of `engine/plan`, ships no license text; its repository holds the MIT text for the same code ([source](https://github.com/jensneuse/abstractlogger/blob/2f170c5/LICENSE)). `github.com/wundergraph/go-arena` v1.3.0 ships none either, and each of its files names Apache-2.0 ([source](https://github.com/wundergraph/go-arena/blob/v1.3.0/arena.go)).
- Bad, because it has no composition package ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)) and reads no supergraph SDL, so federation needs a Ruralz supergraph reader, and planning checks add `engine/plan` and `graphql_datasource`, with the resolver, subscription client and gRPC data source it links, to Ruralz Control and the CLI: 12.0 MiB stripped on the CLI, accepted so planning errors surface in `ruralz bundle validate`.
- Bad, because what the engine leaves open is Ruralz code to keep: a strict reader, validation, bounds on planning, the proof of plans and the requests to subgraphs. An upgrade of the engine has to pass the tests of all of it, and some valid operations have no plan ([Planning](../architecture/07-multi-protocol.md#planning)).
- Bad, because the engine holds a result whole and reads the answers it is made of into values several times their size, so both are bounded and reserved for each result, that of an event within `limits.maxChunkBytes` even without `onChunk` ([Results](../architecture/07-multi-protocol.md#results)).
- Bad, because `ruralzd` always links it, growing its stripped binary by 12.6 MiB even on Nodes serving no GraphQL.
- Bad, because its `go.mod` requires `connectrpc.com/connect` v1.19.2 against Ruralz's v1.21.x, a pairing its authors did not pin: the study builds and runs with v1.21.1 selected, while the gRPC data source it links stays unexercised until the gRPC and GraphQL conformance suites run it.

### Confirmation

- **Dependency admission**: the GraphQL catalog row cites this ADR, a depguard rule banning `github.com/99designs/gqlgen`, `github.com/movio/bramble` and `github.com/graphql-go/graphql` fails any pull request importing them, and another confines graphql-go-tools to `internal/graphql` and the GraphQL study.
- **gRPC and GraphQL study (R-1)**: `test/study/graphql` holds the measurements above as tests, planning without a client, the leg clients, entity batching, subscription sharing per hash and the read limit, and its integration test holds the stripped growth under 16 MiB for `ruralzd` and the CLI and lists what planning links, so an upgrade that changes them fails it.
- **Tests of `internal/graphql`**: they compare the reader with the engine's own over drawn and fuzzed documents, run drawn operations over drawn supergraphs of both versions and compare each result with that of one service that has the whole graph, show that two operations share no request, no result and no subscription, and measure what one result takes in memory against what is reserved for it.
- **G1 cross-build, G3 crypto denylist and license gate**, plus the FIPS CI job, Planned (M5): confirm pure Go, Go-module-only cryptography and an admitted license of each module over all three binaries' linked sets, those of graphql-go-tools included.
- **GraphQL module floor**, Planned (M3: gRPC and GraphQL): depgate's v1.5.3 floor for gorilla/websocket; `govulncheck` on every pull request blocks a reachable GO-2026-6278 ([Version floors](../engineering/01-tech-stack-and-libraries.md#version-floors-from-advisories)).
- **Protocol conformance suite** in the PR pipeline's `integration` job, Planned (M3: gRPC and GraphQL) ([Conformance suites](../engineering/03-testing-and-quality-strategy.md#conformance-suites)): federation versions 1 and 2, all three subscription transports, pass-through subscriptions including from a `graphql-ws` client, and limit rejections. Every subgraph or pass-through fetch and subscription dial emits a `ruralz.upstream.<name>` span and runs `onUpstreamRequest`; an oversized subgraph body is rejected with its reservation released; a denied `subscribe` gets an `error` for its operation id while the socket stays open.
- **Amendment trigger**: a pull request that adds another GraphQL library, exceeds the `ruralz-control`, `ruralz` row's package set or builds an HTTP or subscription client there, gives the engine a text that Ruralz did not write, or lets it share requests, results or subscriptions across clients, MUST amend this ADR.

## Pros and cons of the options

### graphql-go-tools v2

- Good, because it is federation-aware, subscription-capable and built for gateways ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)).
- Bad, because of the costs under Consequences.

### gqlgen

- Good, because it is active (v0.17.95) with a federation plugin ([source](https://github.com/99designs/gqlgen/releases)).
- Bad, because it generates code from a schema at build time ([source](https://github.com/99designs/gqlgen)), so a Revision's schema would need a rebuild, breaking P5.

### bramble

- Good, because it is a stateless federation gateway with hot reload ([source](https://github.com/movio/bramble)).
- Bad, because it uses its own federation specification, has no subscriptions and shares no unions, interfaces, scalars, enums or inputs across services ([source](https://github.com/movio/bramble)).

### graphql-go

- Good, because it supports queries, mutations and subscriptions ([source](https://github.com/graphql-go/graphql)).
- Bad, because it has no tag since v0.8.1 on 2023-04-10, older versions carry GO-2022-0942 ([source](https://pkg.go.dev/github.com/graphql-go/graphql?tab=versions)), and it documents no federation.

### External GraphQL router as an Upstream

- Good, because Ruralz would link no GraphQL engine.
- Bad, because subgraph calls would bypass the Filter Chain, breaking P7, operators would run a second product, and no router license was researched.

### Opaque HTTP pass-through

- Good, because it adds no dependency.
- Bad, because it gives up federation and subscriptions, and `match.graphql` and the limits still need a parser.

## More information

- Owning document: [Multi-protocol](../architecture/07-multi-protocol.md#engine).
- Related decisions: [ADR-0001](0001-implementation-language-go.md), [ADR-0009](0009-http-stack-net-http-quic-go.md) and [ADR-0013](0013-messaging-client-libraries.md).
- Revisit if the engine drops a federation version, changes license, or adds a composition package.
