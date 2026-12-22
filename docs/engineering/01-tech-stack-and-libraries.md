# Tech Stack and Libraries

## Summary

This document fixes the Go toolchain and every third-party library selected so far for `ruralzd` (Ruralz Gateway), `ruralz-control` (Ruralz Control) and the `ruralz` CLI, plus the tools that gate the documentation. It states the selection criteria, one catalog row per chosen concern, the chosen Revision signer clients that await admission, the concerns still awaiting a choice, the `CGO_ENABLED=0` and `GOFIPS140` build stance, dependency hygiene and rejected alternatives. Contributors read it before adding an import; architects check that designs assume only listed libraries or open selections.

## Scope and non-goals

In scope: libraries linked into the three binaries, the catalog rows of the Ruralz Console toolchain, the license admission of its npm dependencies and of the crates each PDK ships, test and documentation tooling, the Go version floor, static build flags, platform support levels, the FIPS build, license admission, advisory-driven version floors and update policy.

Non-goals:

- Package layout, owned by [Repository layout and conventions](02-repository-layout-and-conventions.md), which also owns how the Ruralz Console frontend toolchain builds and runs.
- Test strategy, owned by [Testing and quality strategy](03-testing-and-quality-strategy.md).
- Release signing, SBOM and versioning, owned by [Release, versioning and compatibility](04-release-versioning-and-compatibility.md).
- Runtime behavior of each library, for example the Plugin ABI in [WASM plugin system](../architecture/05-wasm-plugin-system.md) and Control Stream messages in [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md).

## Selection criteria

Every dependency MUST pass gates G1 to G3 and SHOULD score well on the rest. A library that fails a gate is rejected even when it is the fastest option.

| ID | Criterion | How it is checked |
|---|---|---|
| G1 | Pure Go: builds with `CGO_ENABLED=0` for linux/amd64 and linux/arm64 | CI cross-build of all three binaries |
| G2 | License compatible with Apache-2.0 distribution ([ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md)): Apache-2.0, MIT, BSD-2-Clause, BSD-3-Clause, ISC, or EDL-1.0 where elected for a dual-licensed module; MPL-2.0 only by named exception; no GPL, AGPL, SSPL, RSALv2, BSL or EPL-only code | License gate over the linked package set, and the non-Go license gate over what a PDK or Ruralz Console ships ([License rules](#license-rules)) |
| G3 | Cryptographic primitives come only from Go `crypto/...` or from `golang.org/x/crypto` packages that delegate to the Go Cryptographic Module in FIPS mode; anything else is a named exception in [FIPS build](#fips-build) | `go list -deps` crypto denylist in CI; FIPS CI job, Planned (M5) |
| S1 | A release in the last 12 months and active commits | Quarterly health check |
| S2 | Builds on the project floor (Go 1.26) with no extra flags | Build with the floor toolchain |
| S3 | Composes with `net/http` handlers and `context.Context` cancellation | Catalog row rationale |
| S4 | Exposes memory caps, deadlines and cost limits | Compared with the ceilings the design sets, such as [Bounded resources](../architecture/03-data-plane.md#bounded-resources) |
| S5 | Protocol completeness (federation, KIP coverage, MQTT v5) | Conformance suites |
| S6 | Small transitive graph; no second implementation of something already linked | `go mod graph` diff in the pull request |
| S7 | Wrapped behind a Ruralz interface in `internal/`, never exposed in `pkg/` or `sdk/` | Exported API lint |

Accepted soft-criterion exceptions: jwx v4 fails S2 ([Version floor](#version-floor)); OPA breaks S6 in `ruralzd` only, where its evaluator links `lestrrat-go/jwx/v3` beside jwx v4; paho.golang and mochi-mqtt fail S1 (watch list); go-jose/v4 breaks S6 in `ruralz-control` only, where go-oidc pulls it in beside jwx; `azidentity` breaks S6 in `ruralz-control` only, linking `golang-jwt/jwt/v5` beside jwx, and its `golang.org/x/crypto/pkcs12` is a G3 exception outside FIPS builds; go-git breaks S6 in `ruralz-control` only, linking `cloudflare/circl`'s X25519 and Ed25519 and `pjbgf/sha1cd`'s SHA-1 beside the standard library's; the archived boltdb/bolt, linked by raft-boltdb/v2 for `MigrateToV2`, fails S1 (watch list).

Library choices never gate features: every library ships in the single Apache-2.0 build, with no separate "enterprise" dependency set.

## Library catalog

Versions are floors; pins live in `go.mod`, and for the Ruralz Console rows in `console/package.json` and `console/pnpm-lock.yaml`. "Milestone" is when the first code using the library lands. "CGO" reads "Verified" where the cited sources state the library is pure Go and "Pending CI" until the G1 cross-build confirms it. Rows follow [foundation pack](../_meta/foundation-pack.md) section 7.

| Concern | Chosen | Alternatives | Rationale | License | Risk | CGO | ADR | Milestone | Source |
|---|---|---|---|---|---|---|---|---|---|
| WASM runtime | wazero v1.12.x (repository `wazero/wazero`, module `github.com/tetratelabs/wazero`) | wasmtime-go; mosn proxy-wasm-go-host | Pure Go; compiler mode on amd64 and arm64; compile cache; memory allocator hook and context limits | Apache-2.0 | No fuel metering, so per-call deadlines and host-side Host Function call budgets bound Plugin CPU ([WASM plugin system](../architecture/05-wasm-plugin-system.md#wazero-on-every-node)); `WithCloseOnContextDone` costs 10 to 20x on loop-heavy guests; `api.Function.Call` is not goroutine-safe, so one instance per concurrent call; default 65536 pages (4 GiB) per instance, so a per-instance `experimental.MemoryAllocator` holding `limits.memoryBytes` and a bounded pool are mandatory, cap owned by the WASM plugin system document (target) | Verified | [ADR-0004](../adr/0004-wasm-runtime-wazero.md) | Planned (M2) | ([source](https://github.com/wazero/wazero/blob/main/README.md)) ([source](https://github.com/wazero/wazero/issues/2466)) ([source](https://github.com/wazero/wazero/blob/main/api/wasm.go)) ([source](https://github.com/wazero/wazero/blob/main/config.go)) |
| Plugin PDK conventions | Extism-style memory and Host Function conventions for Plugin ABI v1 (`ruralz.plugin.v1`); Ruralz PDKs | Extism go-sdk as host; proxy-wasm ABI as primary | Known guest convention across PDK languages, with deny-by-default Capabilities | Ruralz PDKs Apache-2.0; go-sdk not linked | go-sdk is stale and pins wazero v1.9.0 | Not linked | [ADR-0005](../adr/0005-plugin-abi-v1.md) | Planned (M2) | ([source](https://extism.org/docs/concepts/pdk)) ([source](https://github.com/extism/go-sdk)) |
| HTTP/1.1 and HTTP/2 | `net/http` (`Server.Protocols`, `HTTP2Config`, `UnencryptedHTTP2`); `x/net/http2` only for its non-deprecated `Framer`, in the protocol conformance suite's HTTP/2 frame cases ([Conformance suites](03-testing-and-quality-strategy.md#conformance-suites)) | fasthttp; `x/net/http2` `Server` | h2c built in since Go 1.24; `x/net/http2` `Server` and `Transport` deprecated in x/net v0.59.0 | BSD-3-Clause | HTTP/2 moves from `h2_bundle.go` into `net/http/internal/http2` in Go 1.27; behavior rides toolchain upgrades | Standard library | [ADR-0009](../adr/0009-http-stack-net-http-quic-go.md) | M1 | ([source](https://go.dev/doc/go1.24)) ([source](https://github.com/golang/go/issues/78064)) ([source](https://github.com/golang/go/tree/release-branch.go1.27/src/net/http/internal)) ([source](https://github.com/golang/go/tree/release-branch.go1.26/src/net/http)) ([source](https://github.com/golang/net/blob/v0.59.0/http2/server_common.go)) |
| HTTP/3 | quic-go `http3` v0.63.x, pinned | Go stdlib HTTP/3 (internal on master) | Only mature pure-Go HTTP/3; RFC 9218 priorities | MIT | Pre-1.0, breaks on minor releases; named G3 exception | Verified | [ADR-0009](../adr/0009-http-stack-net-http-quic-go.md) | Planned (M3) | ([source](https://github.com/quic-go/quic-go/releases/tag/v0.63.0)) ([source](https://github.com/quic-go/quic-go)) |
| gRPC ingress | `connectrpc.com/connect` v1.21.x: gRPC, gRPC-Web and Connect on `net/http` via Route-derived generic handlers ([gRPC proxying](#grpc-proxying)) | grpc-go server; connect v2 alpha | Shares the `net/http` listener; `WithRequestGate` authenticates before decompression | Apache-2.0 | v2 changes the Go API; the pass-through codec must also marshal Protobuf messages for error details ([gRPC proxying](#grpc-proxying)) | Verified | None | Planned (M3) | ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)) ([source](https://github.com/connectrpc/connect-go/releases/tag/v1.21.0)) |
| gRPC upstream client | grpc-go v1.86.x; in M1 only the transport of the OTLP/gRPC exporters (they require v1.83.2) | connect client | Native HTTP/2 transport and full client semantics | Apache-2.0 | OTel metric names changed in v1.84.0; depguard confines it to `internal/telemetry` until M3 | Verified | None | M1 OTLP export; Planned (M3) gRPC Upstreams | ([source](https://github.com/grpc/grpc-go/releases/tag/v1.84.0)) ([source](https://github.com/grpc/grpc-go)) ([source](https://proxy.golang.org/go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc/@v/v1.47.0.mod)) |
| WebSocket | coder/websocket v1.8.x | gorilla/websocket; gobwas/ws | Zero dependencies, context-first, concurrent writes, passes Autobahn | ISC | graphql-go-tools' subscription client dials subgraphs over it too; until M3 only the GraphQL study imports it | Pending CI | None | Planned (M3) | ([source](https://github.com/coder/websocket)) |
| SSE | `http.ResponseController` (`Flush`, deadlines, `EnableFullDuplex`) | tmaxmax/go-sse; r3labs/sse | No dependency; framing and flushing only | BSD-3-Clause | Replay and `Last-Event-ID` are Ruralz code | Standard library | None | Planned (M3) | ([source](https://pkg.go.dev/net/http#ResponseController)) |
| Telemetry | `go.opentelemetry.io/otel` v1.47.x traces and metrics over OTLP/gRPC; `log/slog` with `otelslog` v0.21.x; `go.opentelemetry.io/proto/otlp` v1.11.x comes with the exporters, imported directly by the test collector and by Ruralz Control's audit export, which reads an OTLP partial success | Vendor SDKs; Prometheus client only | Traces, metrics and, since v1.47.0, the Logs API and SDK stable | Apache-2.0 | v1.47.0-rc.1 deprecates `otel/log/global`; `/metrics` is the Metrics exposition row | Pending CI | [ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md) | M1 | ([source](https://github.com/open-telemetry/opentelemetry-go/blob/main/README.md)) ([source](https://github.com/open-telemetry/opentelemetry-go/releases/tag/v1.47.0-rc.1)) ([source](https://github.com/open-telemetry/opentelemetry-go/releases/tag/v1.47.0)) ([source](https://proxy.golang.org/go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc/@v/v1.47.0.mod)) ([source](https://proxy.golang.org/go.opentelemetry.io/proto/otlp/@v/v1.11.0.zip)) |
| Metrics exposition (`/metrics`) | `go.opentelemetry.io/otel/exporters/prometheus` v0.69.x on a private `client_golang` v1.25.x registry, with `prometheus/common` v0.73.x (`expfmt`, which links `github.com/pandatix/go-abnf` and through it `testing`) and `prometheus/otlptranslator` v1.0.x (`UnderscoreEscapingWithoutSuffixes`), in `internal/telemetry` only | Prometheus client alone | One instrument set feeds OTLP and `/metrics`, so both expose one name set; `WithProducer` reads Ruralz-owned aggregates | Apache-2.0 | Pre-1.0; the default strategy appends suffixes, so it MUST be set; otlptranslator's newest release is from 2025-09-09 (fails S1) | Pending CI | [ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md) | M1 | ([source](https://proxy.golang.org/go.opentelemetry.io/otel/exporters/prometheus/@v/v0.69.0.mod)) ([source](https://proxy.golang.org/go.opentelemetry.io/otel/exporters/prometheus/@v/v0.69.0.zip)) ([source](https://github.com/prometheus/client_golang/releases/tag/v1.25.0)) ([source](https://proxy.golang.org/github.com/prometheus/common/@v/v0.73.1.zip)) ([source](https://proxy.golang.org/github.com/prometheus/otlptranslator/@v/list)) |
| Control Stream | Own `ruralz.control.v1.ControlStream` (snapshot plus delta, xDS-style ACK/NACK) over mTLS, via connect in gRPC mode on both ends; every Node dials `ruralz-control` on 8091 | xDS via go-control-plane; grpc-go both ends | Built for whole Revisions; one RPC library for Ruralz APIs; not xDS | Apache-2.0 | The 8091 server disables `ReadTimeout` and `WriteTimeout` for the stream and detects dead peers with `HTTP2Config` pings; `buf breaking` gates protos | Verified | [ADR-0007](../adr/0007-control-stream-protocol.md) | Planned (M2) | ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)) ([source](https://github.com/bufbuild/buf)) |
| Protobuf runtime and code generation | `google.golang.org/protobuf` v1.36.x (messages, `protojson`, `dynamicpb`) for `ruralz.control.v1`, `ruralz.plugin.v1` and gRPC transcoding. The pinned buf CLI runs the version-pinned local plugins `protoc-gen-go` and `protoc-gen-connect-go`, at the `go.mod` versions of `google.golang.org/protobuf` and `connectrpc.com/connect`, and CI checks the committed output in `internal/gen/proto/` ([buf rules](02-repository-layout-and-conventions.md#buf-rules)) | Buf Schema Registry remote plugins; `protoc` with plugins | The reference Go protobuf runtime, already linked into `ruralzd` and `ruralz` through cel-go and the telemetry exporters; local plugins keep generation offline and reproducible | BSD-3-Clause (runtime, `protoc-gen-go`); Apache-2.0 (`protoc-gen-connect-go`) | `protojson` output changes between builds and deterministic binary marshaling is not canonical, so neither feeds a byte-exact golden test or a signature | Pending CI | None | Planned (M2) | ([source](https://github.com/protocolbuffers/protobuf-go/releases/tag/v1.36.12)) ([source](https://github.com/protocolbuffers/protobuf-go/blob/v1.36.12/LICENSE)) ([source](https://github.com/protocolbuffers/protobuf-go/blob/v1.36.12/encoding/protojson/encode.go)) ([source](https://github.com/protocolbuffers/protobuf-go/blob/v1.36.12/proto/encode.go)) ([source](https://github.com/connectrpc/connect-go/tree/v1.21.1/cmd/protoc-gen-connect-go)) ([source](https://buf.build/docs/configuration/v2/buf-gen-yaml/#type-of-plugin)) |
| Control Store | `hashicorp/raft` v1.8.0 with `github.com/hashicorp/raft-boltdb/v2` v2.4.2 or newer on `go.etcd.io/bbolt` v1.4.3 (`go-msgpack/v2` v2.1.5), `go-hclog` v1.6.3 and `go-metrics` v0.7.0, all confined to `internal/controlstore/raft`; mutual-TLS transport on 8092 ([Control Store transport](#control-store-transport)); optional `postgres`, Planned (M4) | etcd raft; dragonboat | `NetworkTransport` and file snapshot store; pure-Go log store; avoid raft-boltdb v2.4.0 and v2.4.1 | MPL-2.0 named exceptions: raft, raft-boltdb/v2, go-immutable-radix, golang-lru ([License rules](#license-rules)); bbolt, go-msgpack/v2, go-hclog, go-metrics and go-hclog's fatih/color, mattn/go-colorable and mattn/go-isatty MIT | MPL-2.0 obligations; links the archived boltdb/bolt ([source](https://github.com/hashicorp/raft-boltdb/blob/v2.4.2/v2/bolt_store.go)); links the standard library's `testing` through raft's `testing.go`; raft-boltdb/v2 v2.4.2 implements no `CommitTrackingLogStore` and raft's `RestoreCommittedLogs` replay drops the configuration entries it replays, so the store replays committed entries itself ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)) | Pending CI | [ADR-0006](../adr/0006-control-store-raft-boltdb.md) | Planned (M2) | ([source](https://github.com/hashicorp/raft)) ([source](https://github.com/hashicorp/raft-boltdb/releases/tag/v2.4.2)) ([source](https://github.com/hashicorp/raft-boltdb/blob/v2.4.2/LICENSE)) ([source](https://github.com/hashicorp/go-msgpack/blob/v2.1.5/LICENSE)) ([source](https://github.com/hashicorp/raft/blob/v1.8.0/api.go)) |
| Git client | `github.com/go-git/go-git/v5` v5.19.x, in `ruralz-control` only: HTTPS token authentication (`http.BasicAuth`, `http.TokenAuth`), SSH authentication (`ssh.PublicKeys`) and a shallow fetch (`FetchOptions.Depth`) per tracked branch ([GitOps model](../architecture/04-control-plane-and-gitops.md#gitops-model)) | The `git` binary; go-git v6 (beta releases only) | Pure Go, so `ruralz-control` stays one static binary and needs no `git` on the host; declares `go 1.26.0` | Apache-2.0; its linked modules Apache-2.0, BSD-2-Clause, BSD-3-Clause and MIT, except `cyphar/filepath-securejoin` v0.6.x, BSD-3-Clause AND MPL-2.0 by file, of which only the BSD-3-Clause root and `internal/consts` packages link | Links `golang.org/x/crypto` (`ssh`, `ssh/agent`, `ssh/knownhosts` and the primitives they and OpenPGP use), `ProtonMail/go-crypto` (OpenPGP), `cloudflare/circl` and `pjbgf/sha1cd`, a G3 exception ([FIPS build](#fips-build)) | Verified | None | Planned (M2) | ([source](https://github.com/go-git/go-git/blob/v5.19.3/README.md)) ([source](https://github.com/go-git/go-git/blob/v5.19.3/LICENSE)) ([source](https://github.com/go-git/go-git/blob/v5.19.3/options.go)) ([source](https://github.com/go-git/go-git/blob/v5.19.3/COMPATIBILITY.md)) ([source](https://proxy.golang.org/github.com/go-git/go-git/v5/@v/v5.19.3.mod)) ([source](https://github.com/cyphar/filepath-securejoin/blob/v0.6.1/COPYING.md)) |
| State Store client | `github.com/redis/rueidis` v1.0.78 | go-redis v9 | RESP3-first; auto-pipelining; Valkey-aware | Apache-2.0 | Client-side caching off (`DisableCache`) by default, since `DefaultCacheBytes` is 128 MiB per connection; enabling needs a per-connection cap owned by the scalability document (target) | Pending CI | None | M1 | ([source](https://github.com/redis/rueidis/blob/main/rueidis.go)) ([source](https://github.com/redis/rueidis/blob/main/README.md)) |
| Rate limiting | Local token bucket at a per-Node ceiling plus GCRA as one Lua `EVAL` through rueidis; server `TIME`; `EVALSHA`; `NOSCRIPT` applies `failureMode` and schedules an off-path `SCRIPT LOAD`, never an `EVAL` retry; fail-open default, over-admission at most N × per-Node ceiling | redis_rate v10; throttled v2 | redis_rate is bound to go-redis; throttled uses non-atomic SETNX plus EXPIRE | Apache-2.0 (Ruralz code) | Script cache lost on failover; all keys in `KEYS` | Ruralz code | [ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md) | M1 | ([source](https://raw.githubusercontent.com/go-redis/redis_rate/v10/lua.go)) ([source](https://redis.io/docs/latest/develop/programmability/eval-intro/)) |
| Semantic Cache | Redis 8.4.6 or newer Vector Sets (`VADD`, `VSIM`) or valkey-search 1.2 (`FT.*`) on Valkey 9.0.1 or newer, floors set by [AI/LLM gateway](../architecture/06-ai-llm-gateway.md), on the same State Store deployment, via a separate rueidis client with dedicated connections and timeouts | External vector database | No new infrastructure | rueidis Apache-2.0; servers external (Redis 8 RSALv2, SSPLv1 or AGPLv3; valkey-search BSD-3-Clause) | Vector commands MUST NOT share auto-pipelined connections with rate-limit and quota scripts, or a slow search delays every queued reply; on servers with neither (Dragonfly, Valkey below 9.0.1) the Policy acts as a State Store failure under `failureMode` (default `open`) and the Node reports degraded; no Active-Active | Via rueidis | None ([AI/LLM gateway](../architecture/06-ai-llm-gateway.md)) | Planned (M3) | ([source](https://redis.io/docs/latest/develop/data-types/vector-sets/)) ([source](https://redis.io/docs/latest/commands/vsim/)) ([source](https://github.com/valkey-io/valkey-search/releases)) ([source](https://redis.io/docs/latest/operate/oss_and_stack/stack-with-enterprise/release-notes/redisce/redisos-8.4-release-notes/)) |
| GraphQL | `wundergraph/graphql-go-tools` v2.38.x, with `wundergraph/astjson` v1.1.x, the JSON value type that carries operation variables. `ruralzd`: lexer, parser, `astnormalization`, `astvalidation`, `engine/plan`, `engine/resolve` and `graphql_datasource`. `ruralz-control` and `ruralz`: lexer, parser, normalization and validation packages, plus `engine/plan` and the `graphql_datasource` planner with a planner factory holding no client; `graphql_datasource` links `engine/resolve`, its subscription client and the gRPC data source with them, which those binaries never call. Until M3 only the GraphQL study imports them | gqlgen; bramble; graphql-go | Federation versions 1 and 2; subscriptions over WebSocket and SSE; built for gateways | MIT | Customer-steered roadmap; a non-test file of `graphql_datasource` imports `stretchr/testify`, so every binary linking it links testify, accepted as linked-only and watched by the study's size test; it reads no supergraph SDL ([Multi-protocol](../architecture/07-multi-protocol.md#engine)) | Pending CI | [ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md) | Planned (M3) | ([source](https://github.com/wundergraph/graphql-go-tools)) ([source](https://github.com/wundergraph/graphql-go-tools/tree/master/v2)) ([source](https://raw.githubusercontent.com/wundergraph/graphql-go-tools/master/v2/go.mod)) |
| Kafka | `twmb/franz-go` v1.22.x; `ProducerLinger(0)` on Routes that await the acknowledgment | IBM/sarama; segmentio/kafka-go | Kafka 0.8.0 to 4.4; full EOS; KIP-848, KIP-932 | BSD-3-Clause | Tags only; library default linger 10 ms since v1.20.0 | Verified | [ADR-0013](../adr/0013-messaging-client-libraries.md) | Planned (M4) | ([source](https://github.com/twmb/franz-go)) ([source](https://raw.githubusercontent.com/twmb/franz-go/master/CHANGELOG.md)) |
| NATS | `nats-io/nats.go` v1.54.x, `jetstream` package | Legacy JetStream API | Replaces the legacy API; pull consumers, KeyValue | Apache-2.0 | Needs nats-server 2.9.0 or newer | Pending CI | [ADR-0013](../adr/0013-messaging-client-libraries.md) | Planned (M4) | ([source](https://github.com/nats-io/nats.go/blob/main/jetstream/README.md)) ([source](https://github.com/nats-io/nats.go/releases)) |
| MQTT client | `eclipse-paho/paho.golang` v0.23.x (module `github.com/eclipse/paho.golang`), `autopaho` | paho.mqtt.golang | MQTT v5, session persistence, QoS 1 and 2 | EPL-2.0 or EDL-1.0; Ruralz elects EDL-1.0 | Pre-1.0; last tag 2025-09-06 (fails S1); Receive Maximum gaps | Pending CI | [ADR-0013](../adr/0013-messaging-client-libraries.md) | Planned (M4) | ([source](https://github.com/eclipse-paho/paho.golang)) ([source](https://pkg.go.dev/github.com/eclipse/paho.golang?tab=versions)) |
| MQTT embedded broker | `mochi-mqtt/server/v2` v2.7.x, core and auth packages only, so its Redis, Badger and Pebble storage hooks are not linked (the license gate still scans them) | Separate broker process | In-process v5 broker with ACL hooks; passes Paho interoperability tests | MIT | Last tag 2025-03-01 (fails S1); inline client bypasses ACLs | Pending CI | [ADR-0013](../adr/0013-messaging-client-libraries.md) | Planned (M4) | ([source](https://github.com/mochi-mqtt/server)) ([source](https://pkg.go.dev/github.com/mochi-mqtt/server/v2?tab=versions)) |
| JOSE | `lestrrat-go/jwx/v4` v4.6.x; `ruralzd` uses jwx alone for JWKS and token verification, while `auth.jwt-sign` signs with Ruralz code on the standard library's crypto, outside the jwx confinement; `jwk`, `jws` and `jwa` link `lestrrat-go/dsig` v1.4.x and `lestrrat-go/option/v3` v3.0.0-alpha1, not `golang.org/x/crypto` | golang-jwt/jwt/v5; go-jose/v4 alone | Full JWA, JWE, JWK, JWS, JWT; v4.5.0 fixes GHSA-4cf7-xm37-g63h | MIT (jwx and the two linked modules) | v4.6.0 requires Go 1.26.10; `GOEXPERIMENT=jsonv2` on Go 1.26 (S2 exception); ML-DSA unregistered below Go 1.27 (G3); `option/v3` is a pre-release | Pending CI | None | M1 | ([source](https://github.com/lestrrat-go/jwx/blob/develop/v4/README.md)) ([source](https://github.com/lestrrat-go/jwx/releases/tag/v4.5.0)) ([source](https://proxy.golang.org/github.com/lestrrat-go/jwx/v4/@v/v4.6.0.mod)) ([source](https://proxy.golang.org/github.com/lestrrat-go/dsig/@v/v1.4.0.zip)) ([source](https://proxy.golang.org/github.com/lestrrat-go/option/v3/@v/v3.0.0-alpha1.zip)) |
| AWS SigV4 signing | `github.com/aws/aws-sdk-go-v2` v1.47.x, the `aws` and `aws/signer/v4` packages only, which link `github.com/aws/smithy-go` v1.28.x (its core, `middleware`, `transport/http` and support packages) and no service client or credential chain, so Ruralz code on `net/http` calls AWS STS and IMDSv2 for the keyless credential sources; depguard confines `github.com/aws` to `internal/filter/auth/upstreamsigv4`, the `auth.upstream-sigv4` Filter, and allows that package nothing else of it ([Upstream authentication](../architecture/08-security-and-identity.md#upstream-authentication)) | Own SigV4 code | AWS's own signer, which AWS's SDKs sign every request with; passes AWS's signing test suite ([Conformance suites](03-testing-and-quality-strategy.md#conformance-suites)); HMAC-SHA-256 and SHA-256 from the standard library, inside the Go Cryptographic Module (G3); declares `go 1.24` | Apache-2.0 (both modules, with `NOTICE` files) | The canonical path is the signer's, so the Filter hands it the path in the escaped form AWS SDKs send; a frequently released module (daily SDK releases) | Pending CI | None | Planned (M2) | ([source](https://github.com/aws/aws-sdk-go-v2/blob/v1.47.8/LICENSE.txt)) ([source](https://github.com/aws/aws-sdk-go-v2/blob/v1.47.8/aws/signer/v4/v4.go)) ([source](https://proxy.golang.org/github.com/aws/aws-sdk-go-v2/@v/v1.47.8.mod)) ([source](https://github.com/aws/smithy-go/blob/v1.28.8/LICENSE)) ([source](https://github.com/awslabs/aws-c-auth/tree/v1.0.3/tests/aws-signing-test-suite/v4)) |
| OIDC | `coreos/go-oidc/v3` v3.21.x, in `ruralz-control` only, for Ruralz Console SSO | jwx plus own discovery | Maintained discovery and ID token verification | Apache-2.0 | Brings go-jose/v4 beside jwx in `ruralz-control` | Pending CI | None | Planned (M5) | ([source](https://github.com/coreos/go-oidc/blob/v3/go.mod)) |
| Expressions | cel-go v0.33.x at `cel.dev/cel-go` (`google/cel-go` is a read-only alias), with `cel.dev/expr` v0.25.x, whose types cel-go's API returns; both are confined to `internal/cel`. cel-go's `common/env` links `go.yaml.in/yaml/v3` v3.0.x into `ruralz` and `ruralzd`, which therefore ship it; Ruralz code imports it only in `internal/config/profile` tests | Lua; expr-lang | Typed, non-Turing-complete; `CostLimit` with linear cost tracking; `CostModelVersion` pins the cost model | Apache-2.0; yaml.v3 MIT and Apache-2.0 | Old path "will eventually be removed" | Pending CI | [ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md) | M1 | ([source](https://github.com/google/cel-go/blob/main/README.md)) ([source](https://github.com/cel-expr/cel-go/releases/tag/v0.33.1)) ([source](https://proxy.golang.org/cel.dev/cel-go/@v/v0.33.1.mod)) ([source](https://proxy.golang.org/cel.dev/expr/@v/v0.25.2.zip)) ([source](https://github.com/yaml/go-yaml/blob/v3.0.5/LICENSE)) |
| Authorization engines | OPA v1 v1.23.x and cedar-go v1.9.x: `opa/v1/ast`, the Rego compiler, and cedar-go in all three binaries for validation; `opa/v1/rego` (`PrepareForEval`), whose evaluator links `lestrrat-go/jwx/v3` v3.4.x for the `io.jwt.*` built-ins, in `ruralzd` alone | Root `opa/rego`; OPA sidecar | Prepared queries per request, no network hop | Apache-2.0 (OPA, cedar-go); jwx v3 MIT | cedar-go lacks the schema validator, so Cedar validation stops at parsing; OPA's evaluator breaks S6 beside jwx v4 and links one G3 exception ([FIPS build](#fips-build)) | Pending CI | [ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md) | Planned (M2) | ([source](https://github.com/open-policy-agent/opa/blob/main/v1/rego/rego.go)) ([source](https://github.com/cedar-policy/cedar-go/blob/main/README.md)) ([source](https://github.com/cedar-policy/cedar-go)) ([source](https://github.com/cedar-policy/cedar-go/releases)) |
| MaxMind-format database reader | `github.com/oschwald/maxminddb-golang/v2` v2.9.x for `authz.geoip`, in `ruralzd` only, confined to `internal/filter/authz/geoip` ([IP filtering and GeoIP](../architecture/08-security-and-identity.md#ip-filtering-and-geoip)) | Own reader | Reads the MaxMind DB format through a memory map, or from bytes; links only the standard library and `golang.org/x/sys`, already linked; declares `go 1.26.0`; its `go.mod` names `golang.org/x/tools` as a `tool`, which links into no binary | ISC | `Open` memory-maps the file, which the library forbids rewriting or truncating in place while a reader uses it, so the Node reads the file into memory and opens each file with `OpenBytes`, a new reader per file, never closing one a request may still use; the database therefore costs its file size in heap, twice while a new file loads | Pending CI | None | Planned (M2) | ([source](https://github.com/oschwald/maxminddb-golang/blob/v2.9.0/README.md)) ([source](https://github.com/oschwald/maxminddb-golang/blob/v2.9.0/LICENSE)) ([source](https://github.com/oschwald/maxminddb-golang/blob/v2.9.0/reader.go)) ([source](https://github.com/oschwald/maxminddb-golang/releases/tag/v2.9.0)) ([source](https://proxy.golang.org/github.com/oschwald/maxminddb-golang/v2/@v/v2.9.0.mod)) |
| Tokenizer (estimates only) | `tiktoken-go/tokenizer` v0.8.x | pkoukk/tiktoken-go | Vocabularies embedded (about 4 MB); provider usage stays authoritative | MIT | OpenAI encodings only; init-time heap unmeasured (hypothesis: lazy per-encoding loading avoids it) | Pending CI | [ADR-0014](../adr/0014-ai-api-surface.md) | Planned (M3) | ([source](https://github.com/tiktoken-go/tokenizer)) ([source](https://pkg.go.dev/github.com/tiktoken-go/tokenizer)) |
| Plugin and Revision distribution | `oras.land/oras-go/v2` v2.7.x (v2.6.4 or newer) with the OCI types its API takes, `opencontainers/image-spec` v1.1.x and `opencontainers/go-digest` v1.0.x; `sigstore/sigstore-go` v1.3.x for verification and to parse the Sigstore bundles Ruralz signs, whose key material takes `sigstore/sigstore` v1.10.x `pkg/signature` signers and verifiers, its `pkg/cryptoutils` reading `--key`'s key files, cosign's encrypted format included; all confined to `internal/signing` | cosign as a library; sigstore-go v1.4.x, which declares `go 1.27.0`, above the [version floor](#version-floor); oras-go v3, a new module path | OCI Referrers carry Sigstore signatures; stable verification library | Apache-2.0 | oras-go before v2.6.4 forwards credentials across a second redirect hop (GHSA-xc97-9f2f-9hrx); sigstore-go's `pkg/sign` links `hashicorp/go-retryablehttp` and `go-cleanhttp` (MPL-2.0) and reaches the unmaintained `golang.org/x/crypto/openpgp` (GO-2026-5932) through rekor's v1 client, so no binary links it: Ruralz's own Fulcio, Rekor v1 and timestamp authority clients on `net/http` sign keyless Sigstore bundles, assembled in the bundle's JSON form and parsed back by sigstore-go before upload. They log to Rekor v1, as the public-good instance's signing configuration and cosign do, not Rekor v2, because sigstore-go v1.3 accepts only hashedrekord entries from Rekor v2 and a signature is a DSSE envelope; Rekor v2 waits for a sigstore-go the [version floor](#version-floor) admits; sigstore-go's timestamp verification links `digitorus/pkcs7`, required at v0.0.0-20250730155240-ffadbf3f398c, the last version on the [version floor](#version-floor) and the first that moves the DSA test helpers, which import `testing`, from `verify_test_dsa.go` into the test file `dsa_test.go`, so no binary links `testing` through it; that version's BER decoder exhausts memory on a crafted timestamp, fixed only in versions that declare `go 1.27`, so `internal/signing` refuses, before it is parsed, a timestamp that is not DER or that nests deeper than 500 levels, the bound of `digitorus/pkcs7`'s fixed decoder and far above the 18 levels a timestamp authority's response nests ([Signed Revisions and Plugin artifacts](../architecture/08-security-and-identity.md#signed-revisions-and-plugin-artifacts)); verification needs a G3 exception row ([FIPS build](#fips-build)) | Pending CI | [ADR-0017](../adr/0017-artifact-signing.md) | Planned (M2) | ([source](https://pkg.go.dev/oras.land/oras-go/v2?tab=versions)) ([source](https://github.com/oras-project/oras-go/security/advisories)) ([source](https://github.com/sigstore/sigstore-go)) ([source](https://proxy.golang.org/github.com/sigstore/sigstore-go/@v/v1.4.0.mod)) ([source](https://github.com/sigstore/sigstore-go/blob/v1.3.0/pkg/sign/transparency.go)) ([source](https://pkg.go.dev/vuln/GO-2026-5932)) ([source](https://github.com/digitorus/pkcs7/commit/72707fb405a4)) ([source](https://proxy.golang.org/github.com/digitorus/pkcs7/@v/v0.0.0-20250730155240-ffadbf3f398c.mod)) ([source](https://github.com/digitorus/pkcs7/commit/331d6d549abe)) ([source](https://github.com/digitorus/pkcs7/blob/d678ea5ea03f/go.mod)) ([source](https://proxy.golang.org/github.com/digitorus/pkcs7/@v/v0.0.0-20260821105541-05f79448fa77.mod)) |
| Service discovery and Kubernetes Secrets | `net` for DNS SRV; `k8s.io/client-go` v0.37.x, with `k8s.io/api`, `k8s.io/apimachinery` and klog v2, for EndpointSlice informers and the `secretRef` provider `kubernetes` (get and watch of one Secret name), confined to `internal/kube`, its klog output routed to slog; v0.38 needs Go 1.27 | Consul `api`; a minimal list-and-watch client | Informers avoid DNS TTL lag; client-go's watch, reconnect and token rotation are the API's own | BSD-3-Clause; Apache-2.0 | client-go is always linked into `ruralzd` and `ruralz-control`: a static binary cannot drop it without a second build variant | Pending CI | None | M1 DNS; Planned (M2) Kubernetes | ([source](https://pkg.go.dev/net)) ([source](https://pkg.go.dev/k8s.io/client-go/informers/discovery/v1)) |
| Zero-Downtime Upgrade socket steering, peer credentials and test namespaces | `golang.org/x/sys/unix` v0.48.x, imported directly for `SO_ATTACH_REUSEPORT_CBPF` steering, `SO_PEERCRED` on the handover socket and, in tests only, network namespaces for `internal/testkit/proc` (`CLONE_NEWNET`, loopback brought up through the `SIOCSIFFLAGS` ioctl, and a dummy or veth device with a non-loopback address created over rtnetlink) | `syscall` | Already linked through grpc-go in M1 and through wazero and bbolt from M2, so no new module | BSD-3-Clause | Steering, peer credentials and namespaces are Linux-only | Pending CI | [ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md) | M1 | ([source](https://github.com/golang/sys/blob/v0.48.0/LICENSE)) ([source](https://proxy.golang.org/golang.org/x/sys/@v/v0.48.0.zip)) ([source](https://proxy.golang.org/google.golang.org/grpc/@v/v1.84.0.mod)) ([source](https://github.com/wazero/wazero/blob/main/go.mod)) ([source](https://github.com/etcd-io/bbolt/blob/v1.4.1/go.mod)) |
| ULID for `node.id` | Own code on `crypto/rand` in `internal/ulid` | `oklog/ulid/v2` v2.1.x | One identifier per Node needs no module (S6) | Apache-2.0 (Ruralz code) | Encoding is Ruralz code and tests | Ruralz code | None | M1 | ([source](https://pkg.go.dev/crypto/rand)) ([source](https://github.com/oklog/ulid/releases/tag/v2.1.2)) |
| CLI framework | Standard library `flag`; interspersed flags, help and completion are Ruralz code in `internal/cli/command` | `spf13/cobra` v1.10.x | No dependency; commands are an explicit table | BSD-3-Clause (standard library) | `flag` stops at the first positional argument | Standard library | None | M1 | ([source](https://pkg.go.dev/flag)) ([source](https://github.com/spf13/cobra/releases/tag/v1.10.2)) |
| YAML 1.2 parser | Ruralz code in `internal/config/profile` over the YAML 1.2.2 productions, rejecting anchors, aliases, merge keys and custom tags | `goccy/go-yaml` v1.19.x; go-yaml v4 (`go.yaml.in/yaml/v4`); sigs.k8s.io/yaml (YAML 1.1 resolver) | Reads the YAML Test Suite as YAML 1.2 does; counts depth and nodes while parsing; no YAML module in any binary | Apache-2.0 (Ruralz code) | Ruralz alone maintains block scalars, folding, tabs and positions; the YAML Test Suite and a yaml.v3 differential check them | Ruralz code | [ADR-0003](../adr/0003-configuration-format.md) | M1 | ([source](https://yaml.org/spec/1.2.2/)) ([source](https://github.com/yaml/yaml-test-suite/releases/tag/data-2022-01-17)) |
| OpenAPI 3.0 and 3.1 reader | Ruralz code in `internal/cli/openapi`: its own document model on `internal/config/profile`, YAML and strict JSON, with `$ref` resolution within the document and to relative files | kin-openapi; libopenapi | No new module; the restricted profile's limits and positions; references never reach the network | Apache-2.0 (Ruralz code) | Ruralz alone maintains the model; fuzz targets and the SM-8 corpus check it | Ruralz code | None | Planned (M2) | ([source](https://spec.openapis.org/oas/v3.1.1.html)) ([source](https://spec.openapis.org/oas/v3.0.4.html)) |
| JSON Schema validator | `github.com/santhosh-tekuri/jsonschema/v6` v6.0.x (draft 2020-12), also behind `validation.json-schema` | kaptinlin/jsonschema (`go 1.27.0` fails S2); google/jsonschema-go | Claims 2020-12 test-suite compliance; `Vocabulary` API for `x-ruralz-*` keywords; instance locations for the source map; declares `go 1.21` | Apache-2.0 | Compliance shown by badges, not an independent run | Pending CI | [ADR-0003](../adr/0003-configuration-format.md) | M1 | ([source](https://github.com/santhosh-tekuri/jsonschema/blob/boon/README.md)) ([source](https://github.com/santhosh-tekuri/jsonschema/blob/v6.0.3/vocab.go)) ([source](https://github.com/santhosh-tekuri/jsonschema/blob/v6.0.3/go.mod)) |
| Ruralz Console package manager | pnpm v12.18.x; the committed `console/pnpm-lock.yaml` fixes the dependency tree ([Ruralz Console toolchain](02-repository-layout-and-conventions.md#ruralz-console-toolchain)) | npm; Yarn | Lockfile installs; `pnpm licenses list --prod` reports the licenses of the shipped `dependencies` to the non-Go license gate | MIT | Needs Node.js 18 or newer | Not linked | None | Planned (M2) | ([source](https://registry.npmjs.org/pnpm/12.18.0)) ([source](https://pnpm.io/cli/licenses)) |
| Ruralz Console bundler | Vite v8.3.x | webpack; esbuild alone | Builds the SPA into the static files `internal/console` embeds; transpiles TypeScript without checking types | MIT | Needs Node.js 20.19 or a later 20.x, or 22.12 and newer | Not linked | None | Planned (M2) | ([source](https://registry.npmjs.org/vite/8.3.6)) ([source](https://vite.dev/guide/features.html#transpile-only)) |
| Ruralz Console type checker | TypeScript v6.0.x, `tsc --noEmit`, the one TypeScript that `tsc` and typescript-eslint share | TypeScript 7.0 native `tsc` | Checks the types Vite only transpiles | Apache-2.0 | TypeScript 7.0 ships no compiler API and typescript-eslint v8.72 accepts TypeScript below 6.1, so the floor stays on 6.0 until typescript-eslint supports 7 | Not linked | None | Planned (M2) | ([source](https://registry.npmjs.org/typescript/6.0.3)) ([source](https://devblogs.microsoft.com/typescript/announcing-typescript-7-0/)) ([source](https://registry.npmjs.org/typescript-eslint/8.72.1)) |
| Ruralz Console test runner | Vitest v5.1.x with `@testing-library/react` v16.3.x | Jest | Vitest reads the Vite configuration, so tests and the build share one pipeline; Testing Library renders React components into jsdom in tests | MIT | Needs Node.js 22.12 or a later 22.x, any 24.x, or 26 and newer | Not linked | None | Planned (M2) | ([source](https://registry.npmjs.org/vitest/5.1.0)) ([source](https://vitest.dev/guide/#configuring-vitest)) ([source](https://registry.npmjs.org/@testing-library%2Freact/16.3.3)) |
| Ruralz Console DOM environment | jsdom v31.0.x, the DOM every Vitest and Testing Library test of Ruralz Console runs in | happy-dom; Vitest browser mode on Playwright | A JavaScript implementation of many web standards, so component tests run in Node.js without a browser | MIT | Needs Node.js 22.22.2 or a later 22.x, 24.15.0 or a later 24.x, or 26 and newer | Not linked | None | Planned (M2) | ([source](https://registry.npmjs.org/jsdom/31.0.0)) |
| Ruralz Console linter | ESLint v10.14.x with typescript-eslint v8.72.x | Biome | Type-aware rules built on TypeScript's type checking APIs | MIT | Pins TypeScript below 6.1 (see the type checker row) | Not linked | None | Planned (M2) | ([source](https://registry.npmjs.org/eslint/10.14.0)) ([source](https://registry.npmjs.org/typescript-eslint/8.72.1)) ([source](https://typescript-eslint.io/getting-started/typed-linting/)) |
| Ruralz Console formatter | Prettier v3.9.x | Biome; dprint | `prettier --check` exits 1 on an unformatted file, so CI rejects it without rewriting | MIT | None known | Not linked | None | Planned (M2) | ([source](https://registry.npmjs.org/prettier/3.9.10)) ([source](https://prettier.io/docs/cli#--check)) |
| Test tooling (not shipped) | testcontainers-go v0.44.x; `go.yaml.in/yaml/v3` v3.0.x as the YAML parser's differential oracle, imported in `internal/config/profile` tests only (the binaries ship it through cel-go, see Expressions) | Docker Compose scripts | Real brokers in Go tests; a libyaml port to compare the parser with | MIT; MIT and Apache-2.0 | Breaking changes in v0.42.0 and v0.43.0 | testcontainers-go not linked | [ADR-0003](../adr/0003-configuration-format.md) (yaml.v3) | M0; yaml.v3 M1 | ([source](https://github.com/testcontainers/testcontainers-go)) ([source](https://github.com/yaml/go-yaml/blob/v3.0.5/LICENSE)) |

### Concerns not yet selected

A design MAY assume the capability but MUST NOT name a library until a catalog row lands (foundation pack section 7).

| Concern | Needed by | Milestone | Open question |
|---|---|---|---|
| SAML and SSO for Ruralz Console | `ruralz-control` | Planned (M5) | OQ-tech-stack-and-libraries-19 |
| `postgres` Control Store driver | `ruralz-control` | Planned (M4) | OQ-tech-stack-and-libraries-20 |

### Revision signer clients

The optional external signers that hold the online key of `ruralz-control` ([Revision signing and verification](../architecture/04-control-plane-and-gitops.md#revision-signing-and-verification)), Planned (M2), which `signer.driver` in its [process configuration](../architecture/04-control-plane-and-gitops.md#process-configuration) selects, use the clients below, each in `ruralz-control` only. Each module is admitted, with its catalog row, once G2 and G3 pass over its linked packages.

| `signer.driver` | Client | License | Source |
|---|---|---|---|
| `vault-transit` | Ruralz code on `net/http` against Vault's HTTP API (`POST /transit/sign/:name`), with no SDK, since `github.com/hashicorp/vault/api` is MPL-2.0 | Apache-2.0 (Ruralz code) | ([source](https://developer.hashicorp.com/vault/api-docs/secret/transit#sign-data)) ([source](https://pkg.go.dev/github.com/hashicorp/vault/api@v1.23.0?tab=licenses)) |
| `aws-kms` | `github.com/aws/aws-sdk-go-v2/service/kms` v1.65.x, with the SDK's `config` default credential chain | Apache-2.0 | ([source](https://pkg.go.dev/github.com/aws/aws-sdk-go-v2/service/kms@v1.62.5?tab=licenses)) |
| `gcp-kms` | `cloud.google.com/go/kms` v1.38.x, its REST client, with `google.golang.org/api/option` | Apache-2.0 | ([source](https://pkg.go.dev/cloud.google.com/go/kms@v1.36.1?tab=licenses)) |
| `azure-key-vault` | `github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys` v1.6.x with `azidentity` v1.15.x | MIT | ([source](https://pkg.go.dev/github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azkeys@v1.5.0?tab=licenses)) |

### gRPC proxying

connect-go serves typed handlers, yet a Route matches arbitrary services by service and method and forwards to grpc-go Upstreams. The Planned (M3) design, measured by the gRPC and GraphQL study in `test/study/grpc` ([Multi-protocol](../architecture/07-multi-protocol.md#libraries-and-pass-through)):

- Each Route-derived procedure (`/pkg.Service/Method` or a service prefix) gets a unary, a bidirectional-stream and a server-streaming generic connect handler sharing a pass-through codec. Since connect-go accepts only its stream type's content types, a Ruralz `http.Handler` in front sends Connect unary requests (`application/proto`, `application/json`, GET) to the unary handler and every enveloped type (`application/grpc`, `application/grpc-web`, `application/connect+proto`) to the bidirectional one on HTTP/2 and to the server-streaming one, half-duplex, on HTTP/1.x, where connect-go answers a bidirectional handler with 505; the Content-Type and protocol version alone pick the handler, with no descriptor.
- The pass-through codec, named `proto`, passes messages as bytes and marshals Protobuf messages, since connect-go encodes error details' `google.rpc.Status` with it.
- Descriptors (Bundle-supplied or from Upstream reflection) load only when a client uses JSON encoding and the Node transcodes.
- Each inbound call opens one grpc-go client stream with the same codec: headers become metadata, `grpc-timeout` becomes the context deadline clamped by the Route timeout, and half-close and cancellation propagate both ways. A non-OK Upstream `grpc-status` returns as `*connect.Error` (code, message, details from `grpc-status-details-bin`), which connect-go encodes per protocol; trailing metadata on success goes to the response trailers.
- An unmatched procedure, and a JSON call without descriptors, get `Unimplemented` from connect-go's `ErrorWriter` without the body read.

### Control Store transport

`raft.NetworkTransport` runs over a Ruralz mutual-TLS stream layer on `crypto/tls`, TLS 1.3 only, never the built-in TCP layer, so replication is encrypted; peers present Ruralz Control peer certificates and Node certificates are rejected. It listens on 8092, the Raft peer port of foundation pack section 8.4, which keeps Nodes off peer traffic in firewall rules, and names each connection's class by ALPN ([Replica roles](../architecture/04-control-plane-and-gitops.md#replica-roles)); `ruralz control join` adds a replica over it. Pipelined replication is off (`MaxRPCsInFlight` is 1): in hashicorp/raft v1.8.0 a newer term ends the pipeline's reader while its sender may still wait for it, and a leader that handed its leadership over would then never stop. Certificates belong to [Control plane and GitOps](../architecture/04-control-plane-and-gitops.md).

### Dependency graph

*Figure 1: libraries linked by `cmd/ruralzd`, which carries the request path; go-oidc stays out, so jwx alone verifies tokens.*

```mermaid
flowchart LR
  dp["cmd/ruralzd (Ruralz Gateway)"]
  http["net/http (HTTP/1.1, HTTP/2, h2c)"]
  quic["quic-go"]
  connect["connectrpc.com/connect"]
  grpc["grpc-go"]
  ws["coder/websocket"]
  otel["go.opentelemetry.io/otel and slog bridge"]
  wazero["wazero"]
  rueidis["rueidis"]
  gql["graphql-go-tools v2"]
  franz["franz-go"]
  nats["nats.go jetstream"]
  paho["paho.golang"]
  mochi["mochi-mqtt"]
  jwx["jwx v4"]
  cel["cel-go"]
  opa["OPA v1 rego"]
  cedar["cedar-go"]
  tik["tiktoken-go tokenizer"]
  oras["oras-go and sigstore-go"]
  k8s["k8s.io/client-go"]
  jss["santhosh-tekuri/jsonschema v6"]
  xsys["golang.org/x/sys/unix"]
  pb["google.golang.org/protobuf"]
  mmdb["maxminddb-golang v2"]
  sigv4["aws-sdk-go-v2 aws/signer/v4"]
  dp --> http
  dp --> quic
  dp --> connect
  dp --> grpc
  dp --> ws
  dp --> otel
  dp --> wazero
  dp --> rueidis
  dp --> gql
  dp --> franz
  dp --> nats
  dp --> paho
  dp --> mochi
  dp --> jwx
  dp --> cel
  dp --> opa
  dp --> cedar
  dp --> tik
  dp --> oras
  dp --> k8s
  dp --> jss
  dp --> xsys
  dp --> pb
  dp --> mmdb
  dp --> sigv4
```

*Figure 2: libraries linked by `cmd/ruralz-control` and `cmd/ruralz`.*

```mermaid
flowchart LR
  cp["cmd/ruralz-control (Ruralz Control)"]
  cli["cmd/ruralz (CLI)"]
  http["net/http"]
  connect["connectrpc.com/connect"]
  otel["go.opentelemetry.io/otel and slog bridge"]
  raft["hashicorp/raft and raft-boltdb/v2 on bbolt"]
  jwx["jwx v4"]
  oidc["go-oidc v3"]
  cel["cel-go"]
  opa["OPA v1 ast"]
  cedar["cedar-go"]
  gqlv["graphql-go-tools planning set: lexer, parser, normalization, validation, engine/plan and graphql_datasource"]
  wazero["wazero"]
  oras["oras-go and sigstore-go"]
  k8s["k8s.io/client-go"]
  jss["santhosh-tekuri/jsonschema v6"]
  pb["google.golang.org/protobuf"]
  git["go-git v5"]
  cp --> http
  cp --> connect
  cp --> otel
  cp --> raft
  cp --> jwx
  cp --> oidc
  cp --> cel
  cp --> opa
  cp --> cedar
  cp --> gqlv
  cp --> oras
  cp --> k8s
  cli --> http
  cli --> cel
  cli --> opa
  cli --> cedar
  cli --> gqlv
  cli --> wazero
  cli --> oras
  cp --> jss
  cli --> jss
  cp --> pb
  cli --> pb
  cp --> git
```

One validation library runs in all three binaries ([Configuration model](../architecture/02-configuration-model.md#validation-and-diff-semantics)), so `ruralz-control` and the CLI compile every CEL expression, Rego module (with OPA's `ast` compiler, never its evaluator, so the CLI links no jwx), Cedar policy and GraphQL document, and plan supergraph operations, before a Revision exists; such errors surface in `ruralz bundle validate`, not as Node NACKs. That size is accepted: GraphQL supergraph planning, measured by the gRPC and GraphQL study, grows the stripped CLI by 12.0 MiB, 3.6 MiB more than validating documents alone ([Multi-protocol](../architecture/07-multi-protocol.md#engine)). `ruralz-control` links client-go to watch Ruralz CRDs and go-git to fetch Git sources. The CLI links wazero so `ruralz plugin test` matches `ruralzd`, and signs keyless for `ruralz bundle push --oci` and `ruralz plugin push` through its own Fulcio, Rekor v1 and timestamp authority clients; `ruralz dev run` launches a local `ruralzd` rather than embedding it. The CLI links no jwx: the offline Policy checks every binary links through `checks.Table()` import no module this figure leaves out of `cmd/ruralz`, the `auth.jwt` check living in a package without jwx ([Package layers](02-repository-layout-and-conventions.md#package-layers)), and depgate fails a `cmd/ruralz` build that links jwx. Nor does it link the AWS signer: the `auth.upstream-sigv4` check lives in a package without aws-sdk-go-v2, and depgate fails a `cmd/ruralz` build that links it or smithy-go. Only `ruralzd` links `maxminddb-golang`: the `authz.geoip` check lives in a package without it, and depgate fails a `ruralz` or `ruralz-control` build that links it.

## Go toolchain, static builds and FIPS

### Version floor

The minimum Go version is 1.26 ([ADR-0001](../adr/0001-implementation-language-go.md)); the root `go.mod` declares `go 1.26.10`, the patch `lestrrat-go/jwx/v4` v4.6.0 requires ([source](https://proxy.golang.org/github.com/lestrrat-go/jwx/v4/@v/v4.6.0.mod)). The graph forces Go 1.26: quic-go since v0.62.0 ([source](https://github.com/quic-go/quic-go/releases/tag/v0.62.0)), nats.go v1.54.0 ([source](https://github.com/nats-io/nats.go/releases)), and OPA, `raft-boltdb/v2` and `otelslog` ([source](https://github.com/open-policy-agent/opa/blob/main/go.mod)) ([source](https://github.com/hashicorp/raft-boltdb/blob/master/v2/go.mod)) ([source](https://github.com/open-telemetry/opentelemetry-go-contrib/blob/main/bridges/otelslog/go.mod)).

jwx v4 needs `encoding/json/v2`, standard in Go 1.27 and behind `GOEXPERIMENT=jsonv2` on 1.26 ([source](https://github.com/lestrrat-go/jwx/blob/develop/v4/README.md)). The 1.26 floor stays, as foundation pack section 7 (Language / build) fixes:

- Release and FIPS binaries MUST use the latest patch of the newest Go release (Go 1.27.5 ([source](https://go.dev/doc/devel/release))), pinned by `toolchain go1.27.5`, and never set a `GOEXPERIMENT`.
- Under the default `GOTOOLCHAIN=auto`, a Go 1.26 `go` command switches to go1.27.5, so plain builds need no flags.
- The `go 1.26.10` line keeps the code on Go 1.26 APIs: vet's `stdversion` check, which golangci-lint runs in `make lint`, reports any standard library API newer than it.
- A Go 1.26 build, with `GOTOOLCHAIN` set to a 1.26 release, needs `GOEXPERIMENT=jsonv2`: a guard file constrained to `go1.26 && !go1.27 && !goexperiment.jsonv2` fails compilation without it, with an identifier naming the fix.
- JSON golden tests (Bundle loading, Control Stream JSON, JOSE) MUST produce identical bytes on the floor and release toolchains.

### Static builds

All three binaries build with `CGO_ENABLED=0`, `-trimpath` and `-ldflags -X` metadata. Upstream sources confirm pure Go for wazero ([source](https://github.com/wazero/wazero/blob/main/README.md)), quic-go ([source](https://github.com/quic-go/quic-go)), franz-go ([source](https://github.com/twmb/franz-go)), connect-go ([source](https://github.com/connectrpc/connect-go)) and grpc-go ([source](https://github.com/grpc/grpc-go)). A library that fails the G1 cross-build loses its row. The binaries embed no CA roots: container images ship the CA bundle of a digest-pinned `golang:1.27.2-bookworm` stage, noticed in `THIRD_PARTY_LICENSES` ([CI tooling](#ci-tooling)), and archive installs read the host store.

| Platform | `ruralzd` | `ruralz-control` | `ruralz` |
|---|---|---|---|
| linux/amd64, linux/arm64 | Production | Production | Production |
| darwin/arm64, darwin/amd64 | Development only | Development only | Production (CLI) |
| windows/amd64 | Not planned: no production target | Not planned: no production target | Production (CLI) |

Production support for the gateway is limited to amd64 and arm64 because wazero's compiler runs only there and its interpreter is often ten times slower ([source](https://github.com/wazero/wazero/blob/main/README.md)).

### FIPS build

The FIPS variant is Planned (M5): the same source built with `GOFIPS140` by the release toolchain, as separate artifacts named by [Release, versioning and compatibility](04-release-versioning-and-compatibility.md).

| Decision | Value | Basis |
|---|---|---|
| Module | `GOFIPS140=v1.0.0` (CMVP #5247) until v1.26.0 leaves "Pending Review"; `GODEBUG=fips140=on`, never `only` | ([source](https://go.dev/doc/security/fips140)) |
| Plugins | FIPS mode does not cover Wasm, so guest code is outside the FIPS boundary; Plugins get cryptography, with host-held keys behind handles, only through the `crypto.use` Host Functions ([WASM plugin system](../architecture/05-wasm-plugin-system.md#host-function-table)) | ([source](https://go.dev/doc/security/fips140)) |
| JOSE | Only allowlisted approved JWA algorithms register; ML-DSA only where `crypto/mldsa` exists (Go 1.27 and newer). `auth.jwt-sign` signs RS256, PS256, ES256 and EdDSA through `crypto/rsa`, `crypto/ecdsa` and `crypto/ed25519`, approved algorithms of the Go Cryptographic Module | ([source](https://tip.golang.org/doc/go1.27)) ([source](https://go.dev/doc/security/fips140)) |
| G3 check | `go list -deps` fails on any `golang.org/x/crypto` package off the delegation allowlist, or non-standard package with `crypto` in its path, that lacks a row below | Selection criteria |

| G3 exception | What breaks G3 | Handling | Tracking |
|---|---|---|---|
| quic-go | FIPS enforcement off for Initial and Retry protection (fixed keys); separate ChaCha20 path; `go:linkname` into unexported `crypto/tls.aeadAESGCMTLS13` ([source](https://github.com/quic-go/quic-go/blob/master/FIPS140.md)) | Accepted outside FIPS builds; HTTP/3 off in FIPS builds, and a FIPS Node refuses, never ignores, `http3: true` | OQ-tech-stack-and-libraries-9 |
| jwx v4 ML-DSA | No `crypto/mldsa` before Go 1.27 ([source](https://tip.golang.org/doc/go1.27)) | Excluded below Go 1.27 | Version floor |
| go-jose/v4 (`ruralz-control` only) | No evidence either way | The G3 check decides; a failure adds a row or a replacement | OQ-tech-stack-and-libraries-9 |
| OPA v1 (`ruralzd` only) | Its evaluator links `opa/internal/providers/aws/crypto`, the SigV4a key derivation of `providers.aws.sign_req`: a counter-mode HMAC-SHA-256 KDF and P-256 private keys built from raw scalars on `math/big` and `crypto/elliptic`, outside the Go Cryptographic Module; its `jwx/v3` links no `golang.org/x/crypto` package and no other package with `crypto` in its path; `ruralz` and `ruralz-control` link the `ast` compiler alone, which links none | Accepted outside FIPS builds: `providers.aws.sign_req` is off the `authz.opa` allowlist ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)), so no Policy reaches it; a FIPS build needs a replacement or an accepted caveat | OQ-tech-stack-and-libraries-9 |
| sigstore-go verification (`internal/signing`) | Links `sigstore/sigstore`'s `pkg/cryptoutils` and, through `secure-systems-lab/go-securesystemslib` (DSSE and its encrypted key format), `youmark/pkcs8` and `google/certificate-transparency-go`'s `x509`, the `golang.org/x/crypto` packages `ssh`, `nacl/secretbox`, `scrypt`, `pbkdf2`, `ed25519` and `cryptobyte` with the packages they link | Accepted outside FIPS builds; a FIPS build needs a replacement or an accepted caveat | OQ-tech-stack-and-libraries-9 |
| go-git (`ruralz-control` only) | Links `golang.org/x/crypto` packages off the delegation allowlist for SSH and OpenPGP, `ProtonMail/go-crypto`, `cloudflare/circl` and the SHA-1 of `pjbgf/sha1cd` ([source](https://proxy.golang.org/github.com/go-git/go-git/v5/@v/v5.19.3.mod)) | Accepted outside FIPS builds; a FIPS build needs a replacement or an accepted caveat | OQ-tech-stack-and-libraries-9 |
| External signer clients (`ruralz-control` only) | `aws-kms` links `aws-sdk-go-v2/internal/v4a`, whose `internal/crypto` derives the P-256 keys of SigV4a with HMAC-SHA-256 on `math/big`; `gcp-kms` links `google/s2a-go`, Google's Secure Session Agent, whose record layer uses `chacha20poly1305`, `cryptobyte` and `hkdf` of `golang.org/x/crypto`; `azure-key-vault` links `azidentity`, whose client certificate credential reads PKCS #12 files with `golang.org/x/crypto/pkcs12` | Accepted outside FIPS builds; a FIPS build needs a replacement or an accepted caveat | OQ-tech-stack-and-libraries-9 |

Go 1.26 enables hybrid post-quantum key exchange in `crypto/tls` by default ([source](https://go.dev/doc/go1.26)); Ruralz keeps it outside FIPS builds.

## Dependency hygiene

### Admission

*Figure 3: the path a new module takes from proposal to `go.mod`.*

```mermaid
flowchart TD
  prop["Pull request adds an import"]
  g1{"G1: builds with CGO_ENABLED=0?"}
  g2{"G2: license on allowlist?"}
  exc["Named MPL-2.0 exception in this document"]
  g3{"G3: crypto via Go Cryptographic Module?"}
  g3x["Named G3 exception in this document"]
  vuln{"govulncheck clean at pinned version?"}
  cat["Catalog row added here"]
  merge["Merged into go.mod"]
  rej["Rejected"]
  prop --> g1
  g1 -- no --> rej
  g1 -- yes --> g2
  g2 -- no --> exc
  exc -- not listed --> rej
  exc -- listed --> g3
  g2 -- yes --> g3
  g3 -- no --> g3x
  g3x -- not listed --> rej
  g3x -- listed --> vuln
  g3 -- yes --> vuln
  vuln -- no --> rej
  vuln -- yes --> cat
  cat --> merge
```

A new direct dependency MUST get a catalog row in the same pull request. Transitive additions outside the license set fail the gate even under a permissive direct import.

### License rules

- Allowed without a named exception: the G2 list.
- **MPL-2.0, named exceptions only.** File-level weak copyleft, accepted because the Control Store sits behind an interface with an optional `postgres` implementation ([ADR-0006](../adr/0006-control-store-raft-boltdb.md)). The MPL-2.0 Consul `api` module ([source](https://raw.githubusercontent.com/hashicorp/consul/main/api/LICENSE)) is not admitted.
- **Modules with several licenses.** Their texts cannot tell a choice of licenses (one OR another) from files under different licenses (one AND another), so the gate passes such a module only through an election, a reviewed choice of one of its licenses that `NOTICE` records, or when every license it names is allowed. paho.golang is EPL-2.0 or EDL-1.0 ([source](https://github.com/eclipse-paho/paho.golang)); Ruralz elects EDL-1.0 in `NOTICE`.
- **What the gate reads.** Each binary's linked packages (`go list -deps -test=false`), which Ruralz distributes, not `go mod graph`. The MPL-2.0 `go-cleanhttp` and `go-retryablehttp`, listed only in go-metrics' `go.mod` for its Circonus sink ([source](https://github.com/hashicorp/go-metrics/blob/v0.7.0/go.mod)), pass until that sink is imported. The gate confirms the researched linked set.
- **CI tools stay out of `go.mod`.** golangci-lint (GPL-3.0 ([source](https://github.com/golangci/golangci-lint/blob/v2.15.0/LICENSE))) runs as a pinned binary, never a `tool` directive.
- **External servers are not linked.** Redis 8 is RSALv2, SSPLv1 or AGPLv3 ([source](https://redis.io/legal/licenses/)) and ships no code in Ruralz; Valkey with valkey-search (BSD-3-Clause ([source](https://github.com/valkey-io/valkey-search))) is the fully open State Store deployment.
- **Non-Go dependencies.** The non-Go license gate of [ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md) applies G2 to the SPDX license expression ([source](https://spdx.github.io/spdx-spec/v2.3/SPDX-license-expressions/)) that each crate a PDK ships and each npm package Ruralz Console ships declares, with the G2 list, MPL-2.0 exceptions, elections and overrides of Go modules plus its ecosystem's addendum below. OR resolves when one operand resolves and AND when every operand does. A license resolves when the G2 list, the addendum, a named MPL-2.0 exception or the package's election admits it; `<license>+` resolves as `<license>`, since the version it names is one of its choices; `<license> WITH <exception>` resolves only when one of them names that pair, since an exception such as Commons-Clause restricts rather than adds; a `LicenseRef-` resolves only when named. Identifiers match ignoring case and operators are upper case, as SPDX defines. An expression states a choice explicitly, so an election names a license the expression offers, admits it for that package only and is recorded in `NOTICE`. A package that declares no expression, or one that does not parse, fails until a reviewed override names it; the gate then reads the override, an SPDX expression, instead of the declared one. The exception, election and override tables key a crate as `cargo:<name>` and an npm package as `npm:<name>`, by name since versions move.
- **Rust crates.** A PDK ships the crates its normal dependencies reach in the `cargo metadata --format-version 1` resolve graph ([source](https://doc.rust-lang.org/cargo/commands/cargo-metadata.html)), from the package `cargo metadata` runs for, or every member of a virtual workspace, through normal dependencies only: dev-dependencies build tests, examples and benchmarks, build-dependencies build scripts, and a proc-macro crate runs inside the compiler, so none of them, nor what only they reach, ships in a Plugin; workspace members are the PDK's own packages. A crate may still separate alternatives with the deprecated `/`, which Cargo defines as OR ([source](https://doc.rust-lang.org/cargo/reference/manifest.html#the-license-and-license-file-fields)). A crate with only `license-file` declares no expression; its file enters the notices.
- **npm dependencies.** The non-Go license gate covers Ruralz Console's npm dependencies: the Console build, Planned (M2), fails on any package it ships, each direct or transitive entry of `console/package.json` `dependencies` and `optionalDependencies` that `pnpm licenses list --prod` reports over the committed lockfile ([source](https://pnpm.io/cli/licenses)), whose SPDX expression does not resolve. The expression is the one the package's own `package.json` declares, read as pnpm reads it: `license`, else the legacy `licenses`, as a string, an object's `type`, or an array whose licenses are alternatives ([source](https://github.com/pnpm/pnpm/blob/v12.18.0/pnpm/crates/package-manifest/src/metadata.rs)); `SEE LICENSE IN <file>` declares none. The license pnpm reports is never read as a declaration: for a package that declares none, pnpm reports the license names it finds in a license file's text, joined with OR ([source](https://github.com/pnpm/pnpm/blob/v12.18.0/pnpm/crates/cli/src/cli_args/licenses/license_resolver.rs)). The toolchain is `devDependencies`, build-only and never shipped; each tool has its own catalog row and license.

| Ecosystem | Addendum to the G2 list | Reason |
|---|---|---|
| Cargo (`cargo:`) | Unicode-3.0 | The license ADR-0002 names for the addendum: crates such as `unicode-ident` ship Unicode data under it, `(MIT OR Apache-2.0) AND Unicode-3.0` ([source](https://github.com/dtolnay/unicode-ident/blob/1.0.27/Cargo.toml)) |

The npm addendum names no license.

| MPL-2.0 exception | Version | Status | Reason | Obligations |
|---|---|---|---|---|
| `github.com/hashicorp/raft` | v1.8.0 | Confirmed ([source](https://github.com/hashicorp/raft/blob/v1.8.0/LICENSE)) | Control Store consensus | Use unmodified; keep notices; publish patches to MPL-2.0 files under MPL-2.0 |
| `github.com/hashicorp/raft-boltdb/v2` | v2.4.2 | Confirmed, including the module zip ([source](https://proxy.golang.org/github.com/hashicorp/raft-boltdb/v2/@v/v2.4.2.zip)) | Raft log store | As above |
| `github.com/hashicorp/go-immutable-radix` | v1.3.1 | Confirmed ([source](https://github.com/hashicorp/go-immutable-radix/blob/v1.3.1/LICENSE)) | Via go-metrics, which raft needs | As above |
| `github.com/hashicorp/golang-lru` | v1.0.2 | Confirmed ([source](https://github.com/hashicorp/golang-lru/blob/v1.0.2/LICENSE)) | Via go-immutable-radix | As above |

`go.etcd.io/bbolt`, `go-hclog` and `go-metrics` are MIT ([source](https://github.com/etcd-io/bbolt/blob/v1.4.3/LICENSE)) ([source](https://github.com/hashicorp/go-hclog/blob/v1.6.3/LICENSE)) ([source](https://github.com/hashicorp/go-metrics/blob/v0.7.0/LICENSE)), as are `go-msgpack/v2`, `boltdb/bolt` and the three modules go-hclog links, `fatih/color`, `mattn/go-colorable` and `mattn/go-isatty` ([source](https://github.com/fatih/color/blob/v1.19.0/LICENSE.md)) ([source](https://github.com/mattn/go-colorable/blob/v0.1.15/LICENSE)) ([source](https://github.com/mattn/go-isatty/blob/v0.0.24/LICENSE)). Minimal version selection may raise these versions; a linked license outside G2 and this table reopens ADR-0006.

### Version floors from advisories

| Module | Floor | Reason |
|---|---|---|
| gorilla/websocket (via graphql-go-tools) | v1.5.3 | GO-2026-6278 ([source](https://pkg.go.dev/vuln/GO-2026-6278)); graphql-go-tools v2.38 requires v1.5.3 and links coder/websocket instead |
| oras-go/v2 | v2.6.4 | GO-2026-5879 and related ([source](https://pkg.go.dev/oras.land/oras-go/v2?tab=versions)); GHSA-xc97-9f2f-9hrx, a credential redirect guard bypass, GHSA-mm27-wq9c-mxxr and two file store advisories ([source](https://github.com/oras-project/oras-go/security/advisories)) |
| sigstore-go | v1.2.1 | GO-2026-5952, a multi-log threshold bypass, and GO-2026-6162, signature times unchecked against a key's validity period ([source](https://pkg.go.dev/vuln/GO-2026-5952)) ([source](https://pkg.go.dev/vuln/GO-2026-6162)) |
| jwx/v4 | v4.5.0 | GHSA-4cf7-xm37-g63h ([source](https://github.com/lestrrat-go/jwx/releases/tag/v4.5.0)) |
| raft-boltdb/v2 | v2.4.2 | v2.4.0 and v2.4.1 "should not be used" ([source](https://github.com/hashicorp/raft-boltdb/releases/tag/v2.4.2)) |
| moby/go-archive (via testcontainers-go) | v0.3.0 | GO-2026-6253; testcontainers-go v0.44.0 pins v0.2.0 ([source](https://pkg.go.dev/vuln/GO-2026-6253)) |
| klauspost/compress (via client_golang) | v1.20.2 | GO-2026-6865; client_golang v1.25.0 pins v1.20.1 ([source](https://pkg.go.dev/vuln/GO-2026-6865)) |

Explicit `require` lines enforce floors over lower transitive pins.

### Update policy

- `govulncheck` and `go mod verify` run on every pull request; a reachable vulnerability blocks merge.
- Weekly update pull requests: patch bumps merge on green CI; a minor bump of a pre-1.0 module lands as an ordinary change with the code and test updates it needs, since quic-go breaks APIs on minor releases ([source](https://github.com/quic-go/quic-go/releases/tag/v0.63.0)). Dependabot's `docker` updates move the image pin of `deploy/container/Dockerfile` the same way, so the image's CA bundle stays current.
- Release builds follow [Version floor](#version-floor); only an ADR superseding ADR-0001 moves it.

### CI tooling

CI tools, actions, images and runners never link into a binary or enter `go.mod` ([License rules](#license-rules)); each gets a row before first use. `make tools` checks each release binary's pinned SHA-256; actions pin commit SHAs, images digests.

| Tool | Version | License | How it runs | Source |
|---|---|---|---|---|
| golangci-lint | v2.15.0 | GPL-3.0 | `make lint`, in the PR pipeline's `ci` job | ([source](https://github.com/golangci/golangci-lint/releases/tag/v2.15.0)) ([source](https://github.com/golangci/golangci-lint/blob/v2.15.0/LICENSE)) |
| gofumpt, goimports | Bundled in golangci-lint | BSD-3-Clause | golangci-lint formatters | ([source](https://github.com/mvdan/gofumpt/blob/master/LICENSE)) ([source](https://github.com/golang/tools/blob/master/LICENSE)) |
| govulncheck | `golang.org/x/vuln` v1.8.0 | BSD-3-Clause | `make supply-chain`, in the `ci` job; `go install`, verified by the Go checksum database | ([source](https://pkg.go.dev/golang.org/x/vuln@v1.8.0/cmd/govulncheck)) ([source](https://proxy.golang.org/golang.org/x/vuln/@v/v1.8.0.zip)) |
| buf | v1.73.0 | Apache-2.0 | `make lint`: `buf format` and `buf lint`, and through `internal/tool/bufcheck` `buf breaking` and `buf generate`; `make generate`: `buf generate` ([buf rules](02-repository-layout-and-conventions.md#buf-rules)); `make tools` checks the release binary's pinned SHA-256, from the release's `sha256.txt` | ([source](https://github.com/bufbuild/buf/releases/tag/v1.73.0)) ([source](https://github.com/bufbuild/buf/blob/v1.73.0/LICENSE)) |
| protoc-gen-go, protoc-gen-connect-go | The `go.mod` versions of `google.golang.org/protobuf` (v1.36.x) and `connectrpc.com/connect` (v1.21.x) | BSD-3-Clause; Apache-2.0 | buf local plugins of `make lint` and `make generate` ([buf rules](02-repository-layout-and-conventions.md#buf-rules)); `make tools` installs them with `go install` from the module, verified by the Go checksum database, and again when `go.mod` moves their version | ([source](https://github.com/protocolbuffers/protobuf-go/blob/v1.36.12/LICENSE)) ([source](https://github.com/connectrpc/connect-go/blob/v1.21.1/LICENSE)) ([source](https://github.com/connectrpc/connect-go/tree/v1.21.1/cmd/protoc-gen-connect-go)) |
| actionlint | v1.7.12 | MIT | `make lint`: workflow lint | ([source](https://proxy.golang.org/github.com/rhysd/actionlint/@v/v1.7.12.zip)) |
| shellcheck | v0.11.0 | GPL-3.0 | `make lint`: actionlint's checks of the workflows' `run` steps (`-shellcheck`), the pinned binary on every host, so a local `make lint` reports what CI does whatever shellcheck a runner image carries | ([source](https://github.com/koalaman/shellcheck/releases/tag/v0.11.0)) ([source](https://github.com/koalaman/shellcheck/blob/v0.11.0/LICENSE)) |
| promtool | Prometheus v3.15.0 | Apache-2.0 | `make integration`: the alert rule tests (`TestPromtoolRules`) | ([source](https://raw.githubusercontent.com/prometheus/prometheus/v3.15.0/LICENSE)) |
| TinyGo | v0.45.0, which needs Go 1.26 or newer | BSD-3-Clause; its LLVM parts Apache-2.0 WITH LLVM-exception | `make integration`: builds the Go PDK's conformance guests as WASI reactors (`-target=wasip1 -buildmode=c-shared`); `make tools` installs the release tree as `bin/tinygo-0.45.0/`, run through the `bin/tinygo` wrapper since TinyGo finds its root from its own path, after checking the archive's pinned SHA-256, the digest GitHub records for the release asset, as TinyGo publishes no checksums file | ([source](https://github.com/tinygo-org/tinygo/releases/tag/v0.45.0)) ([source](https://github.com/tinygo-org/tinygo/blob/v0.45.0/LICENSE)) |
| Rust | 1.100.1 with the `wasm32-unknown-unknown` and `wasm32v1-none` targets, `rustfmt` and `clippy`, pinned by the `rust-toolchain.toml` of each Cargo workspace | MIT OR Apache-2.0 | The runner image's rustup installs it (`rustup toolchain install` in `sdk/rust`) in every PR pipeline job: `make lint` runs `cargo fmt --check` and `cargo clippy`, `make test` the Rust PDK's tests, `make supply-chain` `cargo metadata` for depgate, and `make integration` builds the Rust PDK's conformance guests; Cargo resolves from the committed `Cargo.lock` (`--locked`) | ([source](https://github.com/rust-lang/rust/releases/tag/1.100.1)) ([source](https://github.com/rust-lang/rust/blob/1.100.1/COPYRIGHT)) ([source](https://rust-lang.github.io/rustup/overrides.html#the-toolchain-file)) |
| Node.js | 26, the LTS line since 2026-10-28 | MIT | `make console`, in the PR pipeline's `console` job, Planned (M2): the runtime of the [Ruralz Console toolchain](02-repository-layout-and-conventions.md#ruralz-console-toolchain); `make tools` checks the pinned release's SHA-256, as for the other release binaries | ([source](https://github.com/nodejs/Release/blob/main/schedule.json)) ([source](https://github.com/nodejs/node/blob/main/LICENSE)) |
| cosign | v3.1.3 | Apache-2.0 | Release signing and verification (`make release`); the cosign interoperability test of `make integration` | ([source](https://github.com/sigstore/cosign/releases/tag/v3.1.3)) ([source](https://github.com/sigstore/cosign/blob/v3.1.3/LICENSE)) |
| Syft | v1.52.0 | Apache-2.0 | Release SBOMs, CycloneDX 1.7 by default (`make release-dry-run`, `make release`) | ([source](https://github.com/anchore/syft/releases/tag/v1.52.0)) ([source](https://github.com/anchore/syft/blob/main/LICENSE)) ([source](https://github.com/anchore/syft/blob/v1.52.0/syft/format/internal/cyclonedxutil/versions.go)) |
| actions/checkout, actions/setup-go | v7.0.1 `3d3c42e5aac5ba805825da76410c181273ba90b1`, v7.0.0 `b7ad1dad31e06c5925ef5d2fc7ad053ef454303e` | MIT | setup-go installs the `go.mod` `toolchain` version | ([source](https://github.com/actions/checkout/blob/v7.0.1/LICENSE)) ([source](https://github.com/actions/setup-go/blob/v7.0.0/README.md)) ([source](https://github.com/actions/setup-go/blob/v7.0.0/LICENSE)) |
| actions/upload-artifact, actions/download-artifact | v7.0.2 `cf430e030ddbb5b0abf93d22962f4752f3646cd9`, v8.0.2 `9000827ccba6bdab643e8b6fd33ac0654aef8333` | MIT | The release workflows' job artifacts | ([source](https://raw.githubusercontent.com/actions/upload-artifact/v7.0.2/LICENSE)) ([source](https://raw.githubusercontent.com/actions/download-artifact/v8.0.2/LICENSE)) |
| actions/attest-build-provenance, actions/attest-sbom | v4.2.2 `4d101475d8b20a2381f78447822ac1eab6504dd8`, v4.1.0 `c604332985a26aa8cf1bdc465b92731239ec6b9e` | MIT | The reusable `release-build.yml` (SLSA Build L3) | ([source](https://docs.github.com/en/actions/concepts/security/artifact-attestations)) ([source](https://raw.githubusercontent.com/actions/attest-build-provenance/v4.2.2/LICENSE)) ([source](https://raw.githubusercontent.com/actions/attest-sbom/v4.1.0/LICENSE)) |
| docker/setup-buildx-action, runner `docker buildx` | v4.4.1 `f87e5991a6d7451dcb8d9637bfbc97413f497069`; buildx 0.37.1 | Apache-2.0 | The image build of `make release-dry-run` and `make release` | ([source](https://raw.githubusercontent.com/docker/setup-buildx-action/v4.4.1/LICENSE)) ([source](https://github.com/actions/runner-images/blob/main/images/ubuntu/Ubuntu2404-Readme.md)) ([source](https://raw.githubusercontent.com/docker/buildx/v0.37.1/LICENSE)) |
| GitHub CLI, jq, `systemd-analyze` | Runner image: 2.101.0, 1.7, 255 | MIT, MIT, LGPL-2.1-or-later | Unpinned; the release workflows (GitHub CLI, jq); the T5 unit check of the integration tests (`systemd-analyze`) | ([source](https://github.com/actions/runner-images/blob/main/images/ubuntu/Ubuntu2404-Readme.md)) ([source](https://github.com/cli/cli/blob/trunk/LICENSE)) ([source](https://github.com/jqlang/jq/blob/jq-1.7/COPYING)) ([source](https://github.com/systemd/systemd/blob/main/LICENSES/README.md)) |
| Ubuntu `redis-server` | 7.0.15 (Ubuntu 24.04) | BSD-3-Clause | `apt-get` in the PR pipeline's `integration` job, on `ubuntu-24.04` | ([source](https://packages.ubuntu.com/noble/redis-server)) ([source](https://changelogs.ubuntu.com/changelogs/pool/universe/r/redis/redis_7.0.15-1ubuntu0.24.04.4/copyright)) |
| `golang:1.27.2-bookworm` image | Digest pinned in `deploy/container/Dockerfile` | CA data MPL-2.0 | Only `ca-certificates.crt` enters the image; a literal `FROM` line, which Dependabot's weekly `docker` updates move | ([source](https://hub.docker.com/_/golang)) ([source](https://sources.debian.org/data/main/c/ca-certificates/20230311%2Bdeb12u1/debian/copyright)) |
| `redis:8`, `valkey/valkey:9.0` (9.0.1 or newer), `ghcr.io/dragonflydb/dragonfly` images | 8.10.3, 9.0.7 and v2.0.2, each pinned by the digest of its multi-arch index in `internal/statestore/statestoretest/redisserver/images.go` | Redis 8: RSALv2, SSPLv1 or AGPLv3; Valkey: BSD-3-Clause; Dragonfly: BSL 1.1 | The `integration` job's State Store container kinds, via testcontainers-go | ([source](https://redis.io/legal/licenses/)) ([source](https://www.linuxfoundation.org/press/linux-foundation-launches-open-source-valkey-community)) ([source](https://raw.githubusercontent.com/dragonflydb/dragonfly/main/LICENSE.md)) ([source](https://hub.docker.com/_/redis)) ([source](https://hub.docker.com/r/valkey/valkey)) ([source](https://github.com/dragonflydb/dragonfly/releases/tag/v2.0.2)) |
| `registry:3` image (CNCF Distribution) | 3.1.2, pinned by the digest of its multi-arch index in `internal/testkit/ociregistry/container.go` | Apache-2.0 | The `integration` job's OCI registry container, via testcontainers-go `modules/registry` | ([source](https://hub.docker.com/_/registry)) ([source](https://github.com/distribution/distribution/blob/v3.1.2/LICENSE)) |
| Dependabot | `.github/dependabot.yml` | Service | Weekly `gomod`, `github-actions` and `docker` pull requests to `main`, the `docker` ones for `deploy/container/`; no sign-off option | ([source](https://docs.github.com/en/code-security/dependabot/working-with-dependabot/dependabot-options-reference)) |
| Runners | `ubuntu-latest`; `ubuntu-24.04` for the `integration` job's `redis-server` | Service | GitHub-hosted | ([source](https://docs.github.com/en/actions/reference/runners/github-hosted-runners)) |

G2, G3, the `ruralzd` Raft denylist, the `ruralz` jwx denylist, the `ruralz` and `ruralz-control` MaxMind DB reader denylist ([Dependency graph](#dependency-graph)) and the advisory floors run as `internal/tool/depgate`, a standard-library program over `go list -deps -test=false` for each binary and shipped platform with `CGO_ENABLED=0`: `ruralzd` and `ruralz-control` on linux/amd64, linux/arm64, darwin/arm64 and darwin/amd64, `ruralz` on those and windows/amd64. It classifies each linked module's license file text, checking denied licenses first, except that the MPL-2.0 text's Secondary License definition (section 1.12), the one place that text names the GNU GPL, LGPL and AGPL, is read past ([source](https://github.com/hashicorp/raft/blob/v1.8.0/LICENSE)); keys the MPL-2.0 exceptions by module path, and fails on an unreadable license until an override names it; a linked package in a directory with its own license text is governed by that text, and an override can name that directory. Its x/crypto delegation allowlist is empty: no catalog row names a delegating package, and a `golang.org/x/crypto` package passes only when every linked package that imports it belongs to a module with a G3 exception row, or is such an x/crypto package itself, as go-git's and sigstore-go's do ([FIPS build](#fips-build)). It also fails when a binary links test support: the `internal/testkit`, `internal/tool` and `test/` trees, a `<name>test` package below `<name>` (such as `internal/clock/clocktest`), the standard library's `testing` packages and `net/http/httptest`, or a module of the "Test tooling (not shipped)" row. A standard library test package passes only when every linked package that imports it belongs to `github.com/pandatix/go-abnf` (MIT), whose exported fuzz helpers import `testing` and which `prometheus/common`'s `expfmt` links from v0.73, so `ruralzd` and `ruralz-control` link `testing` through it ([source](https://github.com/pandatix/go-abnf/blob/v0.5.3/grammar_fuzz.go)) ([source](https://proxy.golang.org/github.com/pandatix/go-abnf/@v/v0.5.3.zip)), or to `github.com/hashicorp/raft`, whose exported test harness `testing.go` is a non-test file of the `raft` package, so `ruralz-control` links `testing` through the Control Store too ([source](https://github.com/hashicorp/raft/blob/v1.8.0/testing.go)). With `-notices DIR`, once every gate passes, it writes each artifact's `THIRD_PARTY_LICENSES` and `NOTICE` for the release ([Packaging and audit](04-release-versioning-and-compatibility.md#packaging-and-audit)).

depgate also runs the non-Go license gate ([License rules](#license-rules)) over recorded output, read from a file or, for `-`, standard input; it never runs cargo or pnpm itself. `-cargo FILE` reads a Rust PDK's `cargo metadata --format-version 1` output, and the run gates the crates that PDK ships instead of the Go binaries; with `-notices DIR` it writes into DIR the `THIRD_PARTY_LICENSES` and `NOTICE` that the published PDK package carries, each crate with its license and patent texts and its source: crates.io's download `https://static.crates.io/crates/<name>/<version>/download` ([source](https://doc.rust-lang.org/cargo/reference/registry-index.html)) ([source](https://index.crates.io/config.json)), its Git repository and commit, or its path relative to the workspace root. `-pnpm FILE` reads Ruralz Console's `pnpm licenses list --prod --json` output, an object of licenses each listing package names with their versions and directories ([source](https://github.com/pnpm/pnpm/blob/v12.18.0/pnpm/crates/cli/src/cli_args/licenses.rs)), and the run gates the Go binaries and the Console's packages, reading each package's `package.json` and legal texts from its directory, a reported package without an installed `package.json` or a version in it being a finding; `ruralz-control` embeds the Console ([Ruralz Console assets](02-repository-layout-and-conventions.md#ruralz-console-assets)), so with `-notices` its `THIRD_PARTY_LICENSES` lists those packages after its Go modules, each with its source, the npm registry's tarball ([source](https://github.com/npm/registry/blob/main/docs/REGISTRY-API.md)) or the specifier pnpm reports for a package no registry serves, and its `NOTICE` adds their `NOTICE` texts. The two flags gate different artifacts, so a run takes one of them. The jobs that call the gate, Planned (M2):

| Job | Command | Why |
|---|---|---|
| Rust PDK CI, for each `wasm32` target the PDK builds for | `cargo metadata --format-version 1 --all-features --filter-platform <target> --manifest-path sdk/rust/Cargo.toml \| go run ./internal/tool/depgate -cargo -` | `--all-features` resolves every optional dependency a Plugin can enable; `--filter-platform` limits the graph to what that target links, since depgate gates every dependency the graph lists, a `cfg(windows)` one included |
| Rust PDK release | The same output with `-cargo - -notices <dir>`, whose two files the published package carries | The release audit's third-party license file ([ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md)) |
| Ruralz Console build, after its frozen install | `pnpm --dir console licenses list --prod --json \| go run ./internal/tool/depgate -pnpm -` | pnpm reports the installed packages of `dependencies` and `optionalDependencies`; depgate reads their manifests and texts from the directories it names |
| Release step 1 ([Packaging and audit](04-release-versioning-and-compatibility.md#packaging-and-audit)), once the Console builds | `pnpm --dir console licenses list --prod --json \| go run ./internal/tool/depgate -pnpm - -notices dist/notices` | `ruralz-control`'s notices list the npm packages its embedded Console ships |

### Watch list

| Module | Signal | Trigger | Fallback |
|---|---|---|---|
| mochi-mqtt/server | No tag in about 18 months ([source](https://pkg.go.dev/github.com/mochi-mqtt/server/v2?tab=versions)) | No release by M4 start | Separate broker via paho.golang |
| paho.golang | Last tag 2025-09-06 ([source](https://pkg.go.dev/github.com/eclipse/paho.golang?tab=versions)) | v5 defect unfixed for a quarter | Public fork |
| boltdb/bolt | Archived; last push 2018-03-02 ([source](https://github.com/boltdb/bolt)) | Advisory against v1.3.1 | Fork raft-boltdb/v2 without `MigrateToV2` |

### Documentation tooling

ADRs follow MADR 4.0 plus `Confirmation` ([style guide](../_meta/style-guide.md)).

## Alternatives not chosen

| Alternative | Concern | Why not chosen | Revisit if | Source |
|---|---|---|---|---|
| wasmtime-go | WASM runtime | CGO and a prebuilt Rust library break G1, despite fuel and epoch interruption | An ADR accepts CGO for fuel metering | ([source](https://github.com/bytecodealliance/wasmtime-go/blob/main/config.go)) |
| fasthttp | HTTP stack | Not `net/http`, so connect and the standard HTTP/2 server cannot be reused | Never | ([source](https://github.com/connectrpc/connect-go/blob/main/README.md)) |
| Go stdlib HTTP/3 | HTTP/3 | Unexported package on master; proposals on hold | A public API ships | ([source](https://github.com/golang/go/issues/70914)) |
| grpc-go `ServeHTTP` | gRPC ingress | Needs HTTP/2; lacks some native-server features | Never | ([source](https://github.com/grpc/grpc-go/blob/master/server.go)) |
| go-control-plane | Control Stream | Per-resource xDS model, not whole Revisions ([ADR-0007](../adr/0007-control-stream-protocol.md)) | Never | Design decision, no external claim |
| etcd raft; dragonboat | Control Store | etcd raft has no transport or storage; dragonboat has no release since 2023 | hashicorp/raft stalls | ([source](https://github.com/etcd-io/raft/blob/main/README.md)) ([source](https://github.com/lni/dragonboat/blob/master/README.md)) |
| go-redis v9 | State Store client | Auto-pipelining and client-side caching experimental | Both stabilize and win benchmarks | ([source](https://github.com/redis/go-redis/releases/tag/v9.22.0)) |
| gqlgen; bramble; graphql-go | GraphQL | Code-generation framework; no subscriptions; stale since 2023 with GO-2022-0942 | Never | ([source](https://github.com/99designs/gqlgen)) ([source](https://github.com/movio/bramble)) ([source](https://pkg.go.dev/github.com/graphql-go/graphql?tab=versions)) |
| sarama; kafka-go | Kafka | Only two latest Kafka releases; tested only to Kafka 2.7.1 | franz-go stalls | ([source](https://github.com/IBM/sarama)) ([source](https://github.com/segmentio/kafka-go)) |
| pkoukk/tiktoken-go | Tokenizer | Downloads vocabularies at runtime | Never | ([source](https://github.com/pkoukk/tiktoken-go)) |
| r3labs/sse | SSE | MPL-2.0; no tag since 2023-01 | Never | ([source](https://pkg.go.dev/github.com/r3labs/sse/v2?tab=versions)) |
| Embedded Lua | Expressions | Duplicates the Plugin path ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)) | Never | Design decision, no external claim |
| goccy/go-yaml | YAML 1.2 parser | Reads `010` as an octal; fixes for quadratic parse time and tabs wait without review; no security policy ([ADR-0003](../adr/0003-configuration-format.md)) | Never | ([source](https://github.com/goccy/go-yaml/issues/894)) ([source](https://github.com/goccy/go-yaml/pull/889)) ([source](https://github.com/goccy/go-yaml/security)) |
| go-yaml v4 | YAML 1.2 parser | Release candidates only; refuses `%YAML 1.2`; limits bound depth and aliases, not nodes ([ADR-0003](../adr/0003-configuration-format.md)) | A final release accepts `%YAML 1.2` and bounds nodes | ([source](https://proxy.golang.org/go.yaml.in/yaml/v4/@v/list)) ([source](https://github.com/yaml/go-yaml/issues/146)) ([source](https://github.com/yaml/go-yaml/blob/main/docs/plugin.md)) |

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-tech-stack-and-libraries-9 | FIPS HTTP/3 given the quic-go G3 exception (golang/go#79219); how a FIPS Node refuses, never ignores, a Revision with `http3: true`; G3 status of go-jose/v4; FIPS handling of the G3 exceptions of OPA, sigstore-go and go-git | (a) HTTP/3 off in FIPS builds (current); (b) Ship with caveat. For `http3: true`: (c) Deterministic NACK, or a file-mode load failure, with an RZ-CFG code the Configuration model registers (proposed), which pauses or rolls back Rollouts in Clusters mixing FIPS and default Nodes; (d) Render-time error, needing a field that marks FIPS targets, which the Configuration model lacks | Release owner | Yes, for the FIPS build, Planned (M5) |
| OQ-tech-stack-and-libraries-11 | Token estimates for non-OpenAI providers? | (a) Per-`AIProvider` ratio; (b) Provider count APIs; (c) OpenAI proxy | AI/LLM gateway owner | No |
| OQ-tech-stack-and-libraries-19 | SAML library for Console SSO? | crewjam/saml (fails S1); OIDC only | Security and identity owner | No |
| OQ-tech-stack-and-libraries-20 | `postgres` driver? | jackc/pgx/v5; defer | Control plane owner | No |
