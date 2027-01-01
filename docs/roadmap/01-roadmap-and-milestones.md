# Roadmap and Milestones

## Summary

This document orders milestones `M4` and `M5` without dates, giving each its scope and measurable exit criteria; [Steps](02-steps.md) lists the work left in the current milestone. Readers: evaluators and contributors.

## Scope and non-goals

In scope: the [foundation pack](../_meta/foundation-pack.md) section 2 milestones not yet exited, `M4` and `M5`, and every item tagged `Planned (M4)` or `Planned (M5)`.

Non-goals: designs; moving a tag (only its owning document does); the capability-by-capability list ([Feature Catalog](../features/01-feature-catalog.md), which wins on conflict); release numbering ([Release](../engineering/04-release-versioning-and-compatibility.md)); calendar dates (OQ-roadmap-and-milestones-2).

Codes by owner:

| Code | Owner |
|---|---|
| SM-n success metrics; P1 to P10 principles | [Vision](../vision/01-vision-and-positioning.md#success-metrics) |
| TB-n trust boundaries | [System overview](../architecture/01-system-overview.md#trust-boundaries) |
| Topology T1 to T10 | [Deployment topologies](../operations/01-deployment-topologies.md#topology-catalog) |
| Objective O8 | [Observability](../architecture/10-observability.md#observability-principles) |

## M4 Event protocols and multi-region

Pack name: **M4** Event protocols + multi-region. M4 completes differentiator (4) and spreads Cells across Regions.

### M4 scope

M4 exits per track, in the order of the table ([Release milestone and tracks](../engineering/02-repository-layout-and-conventions.md#release-milestone-and-tracks)): a release serves the items of the tracks that have exited, and those of no track once they are built.

| Track | Planned (M4) items |
|---|---|
| Event publishing | `kafka`, `nats` and `mqtt` Upstreams ([ADR-0013](../adr/0013-messaging-client-libraries.md)) with their client and integration tests; the `messaging` fields, broker credentials among them; traceparent injection into Kafka, NATS and MQTT 5; no Kafka wire proxying |
| Traffic and Plugins | Request hedging, `retries.budget` and `retries.backoff` (Traffic management); proxy-wasm adapter on the same host ([ADR-0005](../adr/0005-plugin-abi-v1.md)); C# PDK in `sdk/` |
| Event ingress | Topic ingress by the event sources of a Gateway, and async agents; `mqtt` and `mqtts` listeners, the embedded MQTT broker mode ([ADR-0020](../adr/0020-per-message-routing.md)); the `ruralz_ingress_*` metrics |
| Multi-region | Cells across Regions; relay (TB-13): a read-only regional Ruralz Control, peer CA role relay on 8092, server CA on 8091; relay version skew; regional (default), divided and home Region Quota patterns; topology T9 multi-region with Cells; optional `postgres` Control Store |
| None | `surface: openai` Responses API; `surface: native` Bedrock `POST /model/{modelId}/invoke` and `/invoke-with-response-stream`, Claude-family bodies only; `ruralz.io/v1beta1` as the storage version; limits for the ports of operators and Nodes; the credential of a WebSocket as a subprotocol; the end of `ruralz/v1alpha1` |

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

Not planned today: produce-only Kafka proxying ([Native wire-proxy stance](../architecture/07-multi-protocol.md#native-wire-proxy-stance)); `1.0.0` timing (OQ-release-versioning-and-compatibility-1).

### M5 exit criteria

1. The same tests pass on `GOFIPS140` artifacts except HTTP/3 cases.
2. 100% of Feature Catalog rows not marked `Not planned` are implemented (target), per SM-3.
3. Ruralz Console signs in through OIDC and SAML in the one build, and SSO changes reach the audit log.
4. Every Open question blocking an M5 feature is closed: every row whose Blocking column names M5.

## Sequencing

Milestones exit in order; PDKs MAY start early. A slipping item blocks its milestone's exit unless its owning document moves it.

*Figure 1: relative milestone sequencing M4 to M5 with a parallel track; axis ticks count relative effort units, not calendar dates.*

```mermaid
gantt
    title Relative sequencing of M4 to M5
    dateFormat X
    axisFormat %j
    todayMarker off
    section Milestones
    M4 Event protocols + multi-region    :m4, 0, 6d
    M5 Enterprise hardening              :m5, after m4, 5d
    section Parallel track
    SAML library research                :t6, 0, 4d
```

## Risks

| ID | Risk | Likelihood | Impact | Mitigation |
|---|---|---|---|---|
| R-3 | Go garbage collection breaks the 1 ms p99 of SLO-GW-2 (target) | Medium | High | `GOMEMLIMIT` guidance ([Capacity planning](../operations/03-capacity-planning.md)); SLO-GW-2's burn-rate alerts ([Observability](../architecture/10-observability.md#slo-definitions)) |
| R-6 | wazero has no fuel metering ([source](https://github.com/wazero/wazero/issues/422)); deadline interruption (`WithCloseOnContextDone`) costs 10 to 20x on loop-heavy guests ([source](https://github.com/wazero/wazero/issues/2466)), threatening the 50 µs pooled Phase call (target) of the [WASM plugin system](../architecture/05-wasm-plugin-system.md) | Medium | High | Per-call deadlines and host-side Host Function call budgets ([WASM plugin system](../architecture/05-wasm-plugin-system.md#wazero-on-every-node)); revisit per [ADR-0004](../adr/0004-wasm-runtime-wazero.md) |
| R-7 | Non-OpenAI token estimates miss SM-10 | Medium | Medium | Provider-reported usage stays authoritative; `ruralz ai calibrate` measures the `tokenEstimate` ratio of each provider and model |
| R-8 | Thin maintenance: paho.golang last tagged 2025-09-06 ([source](https://github.com/eclipse-paho/paho.golang)), mochi-mqtt 2025-03-01 ([source](https://github.com/mochi-mqtt/server)) | Medium | Medium | Internal interfaces; replace or fork if still stale |
| R-10 | Few outside contributors; no Plugin ecosystem yet | Medium | Medium | Contribution surface; the PDKs and example Plugins |

## Contribution surface

Contributors sign off under the DCO.

| Milestone | Where outside contributors can help |
|---|---|
| M4 | Messaging tests, C# PDK, proxy-wasm adapter tests |
| M5 | FIPS test runs, SSO interoperability, monetization integrations, remaining Feature Catalog rows |

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-roadmap-and-milestones-2 | Should milestones carry dates, which the vision Summary places here? | (a) Relative order only (current), amending the vision; (b) target quarters; (c) dates per release only | ruralz-core | No |
