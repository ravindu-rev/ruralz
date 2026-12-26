# Roadmap and Milestones

## Summary

This document orders milestones `M3` to `M5` without dates, giving each its scope and measurable exit criteria; [Steps](02-steps.md) lists the work left in the current milestone. Readers: evaluators and contributors.

## Scope and non-goals

In scope: the [foundation pack](../_meta/foundation-pack.md) section 2 milestones not yet exited, `M3` to `M5`, and every item tagged `Planned (M3)` to `Planned (M5)`.

Non-goals: designs; moving a tag (only its owning document does); the capability-by-capability list ([Feature Catalog](../features/01-feature-catalog.md), which wins on conflict); release numbering ([Release](../engineering/04-release-versioning-and-compatibility.md)); calendar dates (OQ-roadmap-and-milestones-2).

Codes by owner:

| Code | Owner |
|---|---|
| SM-n success metrics; P1 to P10 principles | [Vision](../vision/01-vision-and-positioning.md#success-metrics) |
| TB-n trust boundaries | [System overview](../architecture/01-system-overview.md#trust-boundaries) |
| Topology T1 to T10 | [Deployment topologies](../operations/01-deployment-topologies.md#topology-catalog) |
| Threat T13, T20 | [Security and identity](../architecture/08-security-and-identity.md#threat-model-and-trust-boundaries) |
| Objective O8 | [Observability](../architecture/10-observability.md#observability-principles) |

## M3 AI gateway, gRPC, GraphQL, WebSocket and SSE

Pack name: **M3** AI gateway + gRPC/GraphQL/WS/SSE + HTTP/3. M3 delivers differentiator (2) and most of (4); it is the largest milestone (risk R-1). Serves: AI platform engineer.

### M3 scope

| Area | Planned (M3) items |
|---|---|
| AI/LLM gateway | `AIProvider`, `AIModel`, `protocol: ai`; OpenAI-compatible façade (Chat Completions, embeddings, models) and native passthrough, streaming ([ADR-0014](../adr/0014-ai-api-surface.md)): surface decoder, native edits, usage, credentials; model routing, Provider Fallback, on content policy too where a model opts in, and load balancing; `AIModel.spec.candidates[].when`; callers kept apart on a shared provider account; several models in one Route |
| AI Policies and tools | Token accounting, Token Budgets (`ai.token-budget`) in tokens and in currency, for a Consumer or a shared key, Rate Limits and Quotas, token-based limits in LLM input plus output tokens; `ai.semantic-cache`; Prompt Cache; `ai.guardrail` guardrail hooks; cost tracking and attribution with `ruralz ai cost` and `ruralz ai models`; MCP gateway and MCP Server (`ai.mcp`) with tools generated from existing Routes; A2A proxy as plain HTTP and SSE; `gen_ai` telemetry, with prompts and completions where a model opts in; data residency routing (`AIModel` `allowedRegions`, `RURALZ_REGION`); tokenizer estimates, with the `tokenEstimate` ratios `ruralz ai calibrate` measures |
| Protocols | gRPC ingress and gRPC proxying: `match.grpc` or `path` match to a `grpc` Upstream, gRPC-Web and Connect; HTTP/JSON transcoding; GraphQL query and mutation, GraphQL subscription, `match.graphql`, `validation.graphql`, other requests to a `graphql` Upstream, REST to one fixed operation, federation; `Upgrade: websocket`, direct and multiplexer; Server-Sent Events; REST and plain HTTP over HTTP/3 (HTTP/3 downstream, client UDP 8443), losing QUIC connections on upgrade (OQ-system-overview-18); h2c and HTTP/3 toward `http` and `graphql` Upstreams; content pinned by digest; the Route fixed by header match for every protocol; GraphQL module, limits and transport in `ruralzd`, `ruralz-control` and `ruralz`; TypeScript PDK in `sdk/` |
| Operations | QUIC handshakes in `ruralz_listener_tls_handshake_duration_seconds`; Kubernetes Node Service with UDP 8443; `ruralz/v1beta1`, and `ruralz-crds.yaml` changes serving `ruralz.io/v1beta1` with its conversion webhook on port 8093 of `ruralz-control`; `ruralz_http_session_duration_seconds`, `ruralz_sse_buffered_total`; degraded reason `semantic_cache_unsupported`; traceparent injection into gRPC legs; threats T13 (cross-tenant cache leakage) and T20 (prompt injection) |
| Quality | AI stream parsers fuzzing, one target per dialect; AI dialect protocol conformance suite; Token Budget property test, SM-10's scenario among its seeds; AI provider mock; h2spec and h3spec in the protocol suite; `ruralz test run` cases for gRPC, SSE, WebSocket and TLS |

### M3 exit criteria

M3 exits per track: AI gateway; gRPC and GraphQL; WebSocket and SSE; HTTP/3. A track exits once its own criteria and the shared criteria hold for its features. M3 exits with its last track, which also carries the M3 items outside the four tracks, such as the TypeScript PDK and `ruralz/v1beta1`. The items tagged with a track are served from the track's exit on ([Release milestone and tracks](../engineering/02-repository-layout-and-conventions.md#release-milestone-and-tracks)).

| Track | Criteria |
|---|---|
| AI gateway | Token Budget overshoot is 1% of B or less (hypothesis) in SM-10's scenario of the Token Budget property test; Prompt Cache markers survive native passthrough in 100% of test cases (target), per SM-11 |
| gRPC and GraphQL | Protocol conformance passes 100% of cases (target) for gRPC and GraphQL |
| WebSocket and SSE | Protocol conformance passes 100% of cases (target) for WebSocket and SSE |
| HTTP/3 | Protocol conformance passes 100% of cases (target) for HTTP/3 |

Shared criteria, for the features of the track that exits:

1. Every Open question blocking them is closed, among the rows whose Blocking column names M3.
2. 100% of the Feature Catalog rows tagged with the track, and for the last track every row still tagged Planned (M3), are implemented (target), per SM-3.

Measured and published at exit, not gating: SM-14 (hypothesis).

## M4 Event protocols and multi-region

Pack name: **M4** Event protocols + multi-region. M4 completes differentiator (4) and spreads Cells across Regions.

### M4 scope

| Area | Planned (M4) items |
|---|---|
| Event protocols | `kafka`, `nats` and `mqtt` Upstreams ([ADR-0013](../adr/0013-messaging-client-libraries.md)) with MQTT client and integration tests; `Upstream.spec.messaging.key`; topic ingress (OQ-configuration-model-11) and async agents; embedded MQTT broker; event rows of the Multi-protocol milestone table; `ruralz_ingress_paused_partitions`, `ruralz_ingress_hold_expiries_total`; traceparent injection into Kafka, NATS and MQTT 5; no Kafka wire proxying |
| Multi-region | Cells across Regions; relay (TB-13): a read-only regional Ruralz Control, peer CA role relay on 8092, server CA on 8091; relay version skew; regional (default), divided and home Region Quota patterns; topology T9 multi-region with Cells |
| Other | Optional `postgres` Control Store; proxy-wasm adapter on the same host ([ADR-0005](../adr/0005-plugin-abi-v1.md)); C# PDK in `sdk/`; `surface: openai` Responses API; `surface: native` Bedrock `POST /model/{modelId}/invoke` and `/invoke-with-response-stream`, Claude-family bodies only; request hedging (Traffic management) |

Not planned: OQ-scalability-and-distributed-state-1 (GCRA leases; current: per request); Gateway API conformance, deferred beyond M5 by Deployment topologies (OQ-vision-and-positioning-4).

### M4 exit criteria

1. Messaging integration tests pass 100% of cases (target).
2. Every Open question blocking an M4 feature is closed: every row whose Blocking column names M4.
3. 100% of Feature Catalog rows tagged Planned (M4) are implemented (target), per SM-3.

Measured and published at exit, not gating: SM-15 (hypothesis).

## M5 Enterprise hardening

Pack name: **M5** Enterprise hardening (SSO/SAML for Ruralz Console, FIPS build, monetization hooks). M5 closes the remaining Feature Catalog rows; the FIPS build keeps the same features and license (P1).

### M5 scope

| Area | Planned (M5) items |
|---|---|
| FIPS build | FIPS variant and build flavors from `GOFIPS140`; a FIPS job fails if quic-go appears; FIPS mode does not cover Wasm, so Plugin cryptography goes through `crypto.use`; UDP 8443 off; the same OpenTelemetry signals (objective O8) |
| Console and product | Ruralz Console OIDC and SAML SSO (TB-6), `sso.config.changed`; monetization hooks, no full API management suite; A2A-aware gateway; no feature or edition tiers |
| Remaining catalog rows | OpenAPI server (OQ-vision-and-positioning-11), faster JSON decoding, gzip compression, JSON Schema response validation, static web server, SOAP integration, intermediary web proxy, OpenTelemetry SaaS authentication, exporter override, advanced logging: each implemented or marked Not planned |

Not planned today: produce-only Kafka proxying (M5 is option (b) of OQ-multi-protocol-11); `1.0.0` timing (OQ-release-versioning-and-compatibility-1).

### M5 exit criteria

1. The same tests pass on `GOFIPS140` artifacts except HTTP/3 cases.
2. 100% of Feature Catalog rows not marked `Not planned` are implemented (target), per SM-3.
3. Ruralz Console signs in through OIDC and SAML in the one build, and SSO changes reach the audit log.
4. Every Open question blocking an M5 feature is closed: every row whose Blocking column names M5.

## Sequencing

Milestones exit in order, M3 track by track; PDKs MAY start early. A slipping item blocks its milestone's exit, or its M3 track's, unless its owning document moves it.

*Figure 1: relative milestone sequencing M3 to M5 with a parallel track; axis ticks count relative effort units, not calendar dates.*

```mermaid
gantt
    title Relative sequencing of M3 to M5
    dateFormat X
    axisFormat %j
    todayMarker off
    section Milestones
    M3 AI gateway + gRPC/GraphQL/WS/SSE + HTTP/3    :m3, 0, 9d
    M4 Event protocols + multi-region               :m4, after m3, 6d
    M5 Enterprise hardening                         :m5, after m4, 5d
    section Parallel track
    SAML library research                           :t6, after m3, 4d
```

## Risks

| ID | Risk | Likelihood | Impact | Mitigation |
|---|---|---|---|---|
| R-1 | M3 bundles AI, four protocols and HTTP/3, and slips whole | High | High | The gRPC and GraphQL study, whose measurements [ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md) and [Multi-protocol](../architecture/07-multi-protocol.md) state; M3 exits per track |
| R-2 | gRPC waits for M3, so earlier evaluations needing it exclude Ruralz | High | Medium | As R-1 |
| R-3 | Go garbage collection breaks the 1 ms p99 of SLO-GW-2 (target) | Medium | High | `GOMEMLIMIT` guidance ([Capacity planning](../operations/03-capacity-planning.md)); SLO-GW-2's burn-rate alerts ([Observability](../architecture/10-observability.md#slo-definitions)) |
| R-6 | wazero has no fuel metering ([source](https://github.com/wazero/wazero/issues/422)); deadline interruption (`WithCloseOnContextDone`) costs 10 to 20x on loop-heavy guests ([source](https://github.com/wazero/wazero/issues/2466)), threatening the 50 µs pooled Phase call (target) of the [WASM plugin system](../architecture/05-wasm-plugin-system.md) | Medium | High | Per-call deadlines and host-side Host Function call budgets ([WASM plugin system](../architecture/05-wasm-plugin-system.md#wazero-on-every-node)); revisit per [ADR-0004](../adr/0004-wasm-runtime-wazero.md) |
| R-7 | Non-OpenAI token estimates miss SM-10 | Medium | Medium | Provider-reported usage stays authoritative; `ruralz ai calibrate` measures the `tokenEstimate` ratio of each provider and model |
| R-8 | Thin maintenance: paho.golang last tagged 2025-09-06 ([source](https://github.com/eclipse-paho/paho.golang)), mochi-mqtt 2025-03-01 ([source](https://github.com/mochi-mqtt/server)) | Medium | Medium | Internal interfaces; replace or fork if still stale |
| R-10 | Few outside contributors; no Plugin ecosystem yet | Medium | Medium | Contribution surface; the PDKs and example Plugins |

## Contribution surface

Contributors sign off under the DCO.

| Milestone | Where outside contributors can help |
|---|---|
| M3 | Dialect adapters, guardrail Plugins, TypeScript PDK, protocol conformance cases |
| M4 | Messaging tests, C# PDK, proxy-wasm adapter tests |
| M5 | FIPS test runs, SSO interoperability, monetization integrations, remaining Feature Catalog rows |

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-roadmap-and-milestones-2 | Should milestones carry dates, which the vision Summary places here? | (a) Relative order only (current), amending the vision; (b) target quarters; (c) dates per release only | ruralz-core | No |
