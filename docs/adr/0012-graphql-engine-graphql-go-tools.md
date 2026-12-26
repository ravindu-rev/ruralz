---
id: ADR-0012
title: "GraphQL engine: wundergraph/graphql-go-tools v2"
status: accepted
---

# ADR-0012: GraphQL engine: wundergraph/graphql-go-tools v2

## Context and problem statement

Ruralz Gateway (`ruralzd`) serves GraphQL through `Route.spec.match.graphql` and `Upstream.spec.protocol: graphql` ([Configuration model](../architecture/02-configuration-model.md#route)), Planned (M3: gRPC and GraphQL). [Multi-protocol](../architecture/07-multi-protocol.md#graphql) defines pass-through, forwarding each operation to one `graphql` Upstream, and federation, planning across subgraph Upstreams. Clients subscribe over `graphql-transport-ws`, `graphql-ws` or SSE; subgraphs over `graphql-transport-ws`.

Which Go library parses, validates, plans and resolves these operations inside a `CGO_ENABLED=0` binary ([ADR-0001](0001-implementation-language-go.md)), while the Router, Filter Chain and buffer accounting stay Ruralz code? Federation is part of the multi-protocol differentiator.

## Decision drivers

- **Federation versions 1 and 2 and subscriptions** from one engine (foundation pack section 7).
- **A library, not a server**, so GraphQL keeps its Filter Chain Phase mapping (P7, [Vision](../vision/01-vision-and-positioning.md#principles)).
- **Runtime configuration**: a Revision, not a rebuilt binary, carries Routes and the pinned supergraph schema (`Route.spec.graphql`); Hot Reload activates it (P5).
- **Gates G1 to G3** and criteria S1 to S4, S6 and S7 ([Selection criteria](../engineering/01-tech-stack-and-libraries.md#selection-criteria)); S3 and S4 also govern the upstream seam.
- **Shared validation**: all three binaries report the same GraphQL errors, in `ruralz bundle validate` rather than as Node NACKs ([Configuration model](../architecture/02-configuration-model.md#validation-and-diff-semantics)).
- **Bounded memory**: events and subgraph bodies are reserved from Gateway `limits.maxBufferedBytes`, and a request's subgraph bodies together fit `maxResponseBodyBytes` ("Bounded everything", [System overview](../architecture/01-system-overview.md#design-principles)).

## Considered options

1. `github.com/wundergraph/graphql-go-tools/v2`: lexer through planner and resolver, with a federation-aware datasource ([source](https://github.com/wundergraph/graphql-go-tools)) ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)).
2. `99designs/gqlgen`, a schema-first code-generation server framework ([source](https://github.com/99designs/gqlgen)).
3. `movio/bramble`, a federation gateway ([source](https://github.com/movio/bramble)).
4. `graphql-go/graphql`, a port of graphql-js ([source](https://github.com/graphql-go/graphql)).
5. An external GraphQL router as a `graphql` Upstream.
6. No engine: GraphQL forwarded as plain HTTP under HTTP-level Policies.

## Decision outcome

Chosen option: "`github.com/wundergraph/graphql-go-tools/v2` engine (federation versions 1 and 2, subscriptions)", because it is the only researched Go library that plans federation versions 1 and 2 with batched entity calls and supports subscriptions ([source](https://github.com/wundergraph/graphql-go-tools)), and it "is not a GraphQL server by itself" ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)). It matches foundation pack section 7. Rules:

| Surface | Rule | Planned |
|---|---|---|
| Module | v2 only, v2.38.x floor, the version the gRPC and GraphQL study (R-1) measured; v1 is "deprecated and retracted" ([source](https://github.com/wundergraph/graphql-go-tools)) | Planned (M3: gRPC and GraphQL) |
| `ruralzd` | Lexer, parser, `astnormalization`, `astvalidation`, `engine/plan`, `engine/resolve` and `graphql_datasource` behind one `internal/` interface (S7), resolving with `ResolveGraphQLResponse`, which shares no request across clients; Ruralz frames client subscriptions itself. The study measured 12.6 MiB of stripped growth | Planned (M3: gRPC and GraphQL) |
| `ruralz-control`, `ruralz` | Lexer, parser, normalization and validation packages, plus `engine/plan` and `graphql_datasource` with a planner factory holding no client, so supergraph planning errors appear in `ruralz bundle validate`: the study planned federated queries and subscriptions with the zero-value factory, no request sent. `graphql_datasource` links `engine/resolve`, its subscription client and the gRPC data source with it, which Ruralz code there never calls: 12.0 MiB of stripped growth on the CLI, 3.6 MiB more than validation alone, accepted so planning errors surface offline ([Tech stack](../engineering/01-tech-stack-and-libraries.md#dependency-graph)) | Planned (M3: gRPC and GraphQL) |
| Federation | Plans against a supergraph SDL composed outside Ruralz and pinned by digest in `Route.spec.graphql.supergraph`, since v2 has no composition package; `graphql.subgraphs` maps each subgraph to a `graphql` Upstream ([Engine](../architecture/07-multi-protocol.md#engine)). The engine reads no supergraph SDL, so a Ruralz reader derives each subgraph's upstream schema, root and child nodes, keys, `@requires` and `@provides` from its `@join__` directives, a version 1 subgraph's entity extensions made definitions | Planned (M3: gRPC and GraphQL) |
| Limits | Depth and alias limits in both modes, field count in pass-through and complexity in federation, run per operation after fragment expansion and before any upstream call, with Multi-protocol defaults that a `validation.graphql` Policy changes ([Operation limits](../architecture/07-multi-protocol.md#depth-complexity-and-persisted-queries)). Until a pass-through schema source exists, pass-through expands fragments itself and skips schema validation | Planned (M3: gRPC and GraphQL) |
| Transport | The `internal/` wrapper frames graphql-transport-ws and graphql-ws over coder/websocket and SSE over `net/http`. Each `subscribe` message, which carries a query, a mutation or a subscription, first passes the per-session operation cap and rate, an in-flight unit and a 32 KiB reservation (target), then `ratelimit` and `quota`, parse, normalization, `onRequestBody`, limits and its mode's upstream path; a denial is an `error` for that operation id, keeping the socket ([Subscriptions](../architecture/07-multi-protocol.md#subscriptions)) | Planned (M3: gRPC and GraphQL) |
| GraphQL upstream seam | `graphql_datasource` fetches and subgraph subscription upgrades use a Ruralz-supplied `http.Client` per upstream leg, whose transport runs the leg Phases, takes an in-flight unit per fetch and reserves response bytes from `maxBufferedBytes`: a planner factory per subgraph carries the leg's client, for subscriptions as its subscription client's upgrade client, as the study measured. The engine shares a subgraph subscription among operations whose input and subgraph headers hash alike, so the resolver's `SubgraphHeadersBuilder` gives each operation its own hash: one subgraph subscription per operation, on its own socket, never shared across Consumers. The subscription client's read limit is `limits.maxChunkBytes`. With `graphql.subscriptions: sse` on the subgraph's Upstream, the same client opens each subscription as a `POST` answered by SSE | Planned (M3: gRPC and GraphQL) |
| GraphQL pass-through upstream | Queries and mutations use an HTTP upstream leg; each admitted `subscribe` dials its own `graphql-transport-ws` socket through a coder/websocket client in the `internal/` wrapper over the leg's Ruralz `http.Client`, never shared, so `onUpstreamRequest` runs per subscription. With `graphql.subscriptions: sse` it is a `POST` of its own, answered by SSE, and many share one HTTP/2 or HTTP/3 connection. The wrapper translates `graphql-ws` client frames and holds each event under `limits.maxChunkBytes` | Planned (M3: gRPC and GraphQL) |
| GraphQL module floor | gorilla/websocket v1.5.3 or newer, outside GO-2026-6278 ([source](https://pkg.go.dev/vuln/GO-2026-6278)), which v2.38 itself requires; it links coder/websocket for subgraph subscriptions instead | Planned (M3: gRPC and GraphQL) |

*Figure 1: packages each binary links, and where each operation meets the Filter Chain.*

```mermaid
flowchart LR
  cli["ruralz CLI"]
  cp["Ruralz Control (ruralz-control)"]
  val["lexer, parser, normalization, validation, engine/plan and graphql_datasource planner, no client"]
  gw["Ruralz Gateway (ruralzd) listeners"]
  fcreq["onRequestHeaders"]
  wrap["Ruralz GraphQL interface in internal/: WebSocket and SSE framing"]
  sub["per subscribe message: operation cap, rate, in-flight unit, 32 KiB reservation, ratelimit and quota"]
  norm["parser, fragment expansion, astnormalization, astvalidation where a schema exists"]
  fcbody["onRequestBody on the normalized operation"]
  lim["Ruralz depth, alias, field-count and complexity checks"]
  plan["engine/plan"]
  res["engine/resolve with entity batching"]
  ds["graphql_datasource with a Ruralz http.Client"]
  leg["upstream leg: onUpstreamRequest per subgraph fetch or subscription"]
  sdl["graphql.supergraph: SDL pinned by digest"]
  up["graphql Upstreams (subgraphs)"]
  cli --> val
  cp --> val
  gw --> fcreq --> wrap
  wrap -- "query or mutation over HTTP" --> norm
  wrap -- "each subscribe message on a WebSocket" --> sub --> norm
  norm --> fcbody --> lim --> plan --> res --> ds --> leg --> up
  lim -- "pass-through: HTTP leg or wrapper graphql-transport-ws client" --> leg
  sdl -.-> plan
```

### Consequences

- Good, because one engine covers pass-through, federation versions 1 and 2 and subgraph subscriptions, and its validation packages run in all three binaries.
- Good, because Ruralz keeps listeners, the Router, the Filter Chain and client framing, and every upstream fetch and subscription gets upstream-leg Phases ([applicability](../architecture/07-multi-protocol.md#filter-chain-applicability-per-protocol)).
- Good, because it is MIT-licensed, its v2 `go.mod` declares `go 1.26.0` with no C dependencies ([source](https://raw.githubusercontent.com/wundergraph/graphql-go-tools/master/v2/go.mod)), it tagged seven releases in 14 days ([source](https://github.com/wundergraph/graphql-go-tools/releases)) so it passes G2, S1 and S2 (G1 and G3: Confirmation).
- Bad, because paying WunderGraph customers steer its features ([source](https://github.com/wundergraph/graphql-go-tools)), and that pace suggests API churn, which the S7 wrapper absorbs under the [Update policy](../engineering/01-tech-stack-and-libraries.md#update-policy).
- Bad, because a non-test file of `graphql_datasource` imports `stretchr/testify`, so every binary linking the data source links testify: accepted as linked-only, since Ruralz code never imports it, and the study's size test notices when an upgrade drops it.
- Bad, because it has no composition package ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)) and reads no supergraph SDL, so federation needs a Ruralz supergraph reader, and planning checks add `engine/plan` and `graphql_datasource`, with the resolver, subscription client and gRPC data source it links, to Ruralz Control and the CLI: 12.0 MiB stripped on the CLI, accepted so planning errors surface in `ruralz bundle validate`.
- Bad, because the engine holds each event whole, so each is reserved as a chunk up to `limits.maxChunkBytes` even without `onChunk` ([Subscriptions](../architecture/07-multi-protocol.md#subscriptions)); the subscription client's read limit bounds each subgraph event, and an event past it reaches the client as one GraphQL error.
- Bad, because `ruralzd` always links it, growing its stripped binary by 12.6 MiB even on Nodes serving no GraphQL.
- Bad, because its `go.mod` requires `connectrpc.com/connect` v1.19.2 against Ruralz's v1.21.x, a pairing its authors did not pin: the study builds and runs with v1.21.1 selected, while the gRPC data source it links stays unexercised until the gRPC and GraphQL conformance suites run it.

### Confirmation

- **Dependency admission**: the GraphQL catalog row cites this ADR, a depguard rule banning `github.com/99designs/gqlgen`, `github.com/movio/bramble` and `github.com/graphql-go/graphql` fails any pull request importing them, and another confines graphql-go-tools to the GraphQL study until the `internal/` interface exists.
- **gRPC and GraphQL study (R-1)**: `test/study/graphql` holds the measurements above as tests, planning without a client, the leg clients, entity batching, subscription sharing per hash and the read limit, and its integration test holds the stripped growth under 16 MiB for `ruralzd` and the CLI and lists what planning links, so an upgrade that changes them fails it.
- **G1 cross-build, G3 crypto denylist and license gate**, plus the FIPS CI job, Planned (M5): confirm pure Go, Go-module-only cryptography and MIT over all three binaries' linked sets, including graphql-go-tools.
- **GraphQL module floor**, Planned (M3: gRPC and GraphQL): depgate's v1.5.3 floor for gorilla/websocket; `govulncheck` on every pull request blocks a reachable GO-2026-6278 ([Version floors](../engineering/01-tech-stack-and-libraries.md#version-floors-from-advisories)).
- **Protocol conformance suite** in the PR pipeline's `integration` job, Planned (M3: gRPC and GraphQL) ([Conformance suites](../engineering/03-testing-and-quality-strategy.md#conformance-suites)): federation versions 1 and 2, all three subscription transports, pass-through subscriptions including from a `graphql-ws` client, and limit rejections. Every subgraph or pass-through fetch and subscription dial emits a `ruralz.upstream.<name>` span and runs `onUpstreamRequest`; an oversized subgraph body is rejected with its reservation released; a denied `subscribe` gets an `error` for its operation id while the socket stays open.
- **Amendment trigger**: a pull request that adds another GraphQL library, exceeds the `ruralz-control`, `ruralz` row's package set or builds an HTTP or subscription client there, or resolves with a call that shares requests across clients, MUST amend this ADR.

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
