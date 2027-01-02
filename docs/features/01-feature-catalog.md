# Feature Catalog

## Summary

This catalog lists every feature Ruralz plans, grouped in ten categories, with its release or the milestone that delivers it, the kind, Policy type, Filter or command that carries it, and the document section that owns its design. It also lists deliberate exclusions with their reasons and counts features per category and status. Every feature is free under Apache-2.0 in every public build, with no feature gating. Evaluators read the Status column to judge fit and timing; architects follow the Mechanism and Design columns into the owning documents.

## Scope and non-goals

In scope: every Ruralz feature planned for M0 to M5, one row each; its release or milestone, carrying mechanism and owning design section; the features Ruralz deliberately does not plan, with a reason; and counts per category and status. The [Roadmap](../roadmap/01-roadmap-and-milestones.md) defers to this catalog on the milestone of a single feature, and its milestone exit criteria are measured against it. Terms follow the binding [foundation pack](../_meta/foundation-pack.md), whose section 13 makes this document the owner of the feature list.

Non-goals:

- Field and Policy type design, owned by the [Configuration model](../architecture/02-configuration-model.md); a missing field becomes an Open question here, never an invented field.
- Behavior, failure semantics and performance of each feature, owned by the architecture document linked in its Design cell.
- Limit values, owned by the architecture documents, such as [Bounded resources](../architecture/03-data-plane.md#bounded-resources) in Data plane and [Per-Node limits](../architecture/11-scalability-and-distributed-state.md#per-node-limits) in Scalability and distributed state.
- Calendar dates, which no milestone carries (OQ-roadmap-and-milestones-2).
- Commercial support and Ruralz Cloud terms, which sell help and operations, never a feature ([Vision and positioning](../vision/01-vision-and-positioning.md)).

## How to read this catalog

Each category section holds one table with four columns.

| Column | Values | Meaning |
|---|---|---|
| Feature | Ruralz terms | What an operator, developer or Consumer gets |
| Status | A release, such as `0.1.0`, or `Planned (Mx)` | The first release that carries the feature or, until its milestone exits, the milestone whose exit delivers it; free in every build |
| Mechanism | Kinds, fields, Policy types, commands | Kinds in `PascalCase` (`Route`), fields as `spec` paths (`match.hosts`), Policy types as registered strings (`ratelimit`), commands as `ruralz <noun> <verb>`; an OQ ID marks an open design decision |
| Design | Link | The section of the owning Ruralz document |

| Milestone | Name |
|---|---|
| M0 | Foundations |
| M1 | Core gateway |
| M2 | WASM + Control/GitOps |
| M3 | AI gateway + gRPC/GraphQL/WS/SSE + HTTP/3 |
| M4 | Event protocols + multi-region |
| M5 | Enterprise hardening (SSO/SAML for Ruralz Console, FIPS build, monetization hooks) |

A **Policy** is configuration; a **Filter** (built-in Go) or a **Plugin** (WASM) implements it. Every row names only kinds, fields, Policy types and Filters of the [Configuration model](../architecture/02-configuration-model.md#kind-catalog) and commands of the [CLI and API surface](../reference/01-cli-and-api-surface.md). Where a feature needs a field or Policy type that is not registered yet, the Mechanism cell names the kind that would carry it and the Open question that decides it.

Rules applied to every row:

1. Until milestone Mx exits, the status comes from the `Planned (Mx)` tag of the owning architecture document; where none exists, the Roadmap allocation applies, and where neither decides, this catalog decides and records an Open question. Once Mx exits, the status is the first release that carries the feature, and its owning document carries no tag.
2. Every planned feature is free under Apache-2.0 with the same feature set in every public build, including the FIPS build ([ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md), P1). There is no license key, license file or entitlement check.
3. A feature excluded from M0 to M5 appears under [Not planned](#not-planned) with a reason and an alternative, never in a category table.

*Figure 1: how a feature receives its status.*

```mermaid
flowchart TD
    A["Ruralz feature"] --> B{"Does an architecture document tag it?"}
    B -- "yes" --> C["Take its Planned (Mx) tag and mechanism"]
    B -- "no" --> D{"Does the Roadmap allocate it?"}
    D -- "yes" --> E["Adopt the Roadmap milestone"]
    D -- "no" --> F["Decide here and record an Open question"]
    C --> G{"Can a kind, Policy type or Filter carry it?"}
    E --> G
    F --> G
    G -- "yes" --> H["Planned (Mx), free, then its release once Mx exits"]
    G -- "field missing" --> J["Planned (Mx) plus an Open question for the field"]
    G -- "no, by decision" --> I["Not planned, with a reason"]
```

## CI/CD, GitOps and development tools

Ruralz treats configuration as code: a Bundle in Git is validated, rendered, diffed and built into a content-addressed Revision by the `ruralz` CLI, and Ruralz Control delivers Revisions to Clusters through Rollouts ([ADR-0007](../adr/0007-control-stream-protocol.md)). Configuration is YAML 1.2 with a published JSON Schema ([ADR-0003](../adr/0003-configuration-format.md)). Every tool is a free `ruralz` command or a Ruralz Console feature.

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| Editor integration through a published JSON Schema | 0.1.0 | JSON Schema draft 2020-12 authoring view for all ten kinds, from `Gateway` to `Cluster`; existing YAML language servers apply | [Configuration model: Schema keywords that drive tooling](../architecture/02-configuration-model.md#schema-keywords-that-drive-tooling) |
| Configuration validation and linting | 0.1.0 | `ruralz bundle validate` checks every kind against the published schema with source-mapped `RZ-CFG` diagnostics and `--output json` | [Configuration model: Validation and diff semantics](../architecture/02-configuration-model.md#validation-and-diff-semantics) |
| YAML and JSON configuration | 0.1.0 | YAML 1.2 under the restricted profile; JSON accepted as a strict subset through the same loader, yielding the same Revision digest | [Configuration model: Restricted YAML profile](../architecture/02-configuration-model.md#restricted-yaml-profile) |
| Multi-file Bundles | 0.1.0 | Base files form a union in lexical byte order of their relative paths; a duplicate `(kind, metadata.name)` is `RZ-CFG-008` | [Configuration model: Bundle layout and merge](../architecture/02-configuration-model.md#bundle-layout-and-merge) |
| Environment overlays and variables | 0.1.0 | `overlays/<env>/` strategic merge and `${VAR}` substitution, selected by `Environment` `spec.overlay` and `spec.variables` | [Configuration model: Overlays](../architecture/02-configuration-model.md#overlays) |
| Rendering with the effective Filter Chain | 0.1.0 | `ruralz bundle render --env` renders one Environment; `--effective --route` prints the resolved Filter Chain per Phase | [CLI and API surface: Bundle verbs in detail](../reference/01-cli-and-api-surface.md#bundle-verbs-in-detail) |
| Configuration diff | 0.1.0 | `ruralz bundle diff` compares Bundles, files, Revisions or a Node's `/config/dump`, exiting 0, 1 or 2 | [Configuration model: Diff semantics](../architecture/02-configuration-model.md#diff-semantics) |
| Revision build | 0.1.0 | `ruralz bundle build` produces a Revision whose `sha256` digest covers the rendered Bundle, with an online Plugin check unless `--offline` | [Control plane and GitOps: Building and recording a Revision](../architecture/04-control-plane-and-gitops.md#building-and-recording-a-revision) |
| Hot Reload with Last-Known-Good boot | 0.1.0 | Atomic swap of the active Revision's compiled snapshot on every Node; `ruralz dev run` watches a local Bundle; a Node boots from Last-Known-Good when no source answers | [Data plane: Configuration snapshots and hot reload](../architecture/03-data-plane.md#configuration-snapshots-and-hot-reload) |
| Zero-Downtime Upgrade of `ruralzd` | 0.1.0 | In-place handover through `SO_REUSEPORT` and Drain on VMs, file-mode hosts and edge sites, where the shipped systemd unit runs it on `systemctl reload` ([ADR-0015](../adr/0015-zero-downtime-upgrades-so-reuseport.md)) | [Zero-downtime upgrades and hot reload: Binary upgrades](../operations/02-zero-downtime-upgrades-and-hot-reload.md#binary-upgrades) |
| Graceful Drain | 0.1.0 | SIGTERM, `systemctl stop` or `ruralz node drain`: `/readyz` fails at once, new connections stop at 5 s, work still running at the 25 s Drain deadline ends with `RZ-RT-016`, and the Node exits by 30 s (target) | [Zero-downtime upgrades and hot reload: Drain timeline defaults](../operations/02-zero-downtime-upgrades-and-hot-reload.md#drain-timeline-defaults) |
| Configuration dump | 0.1.0 | `ruralz node dump` saves a Node's active Revision from `/config/dump` with secrets omitted | [Data plane: Admin endpoints](../architecture/03-data-plane.md#admin-endpoints) |
| GitOps with Ruralz Control | 0.2.0 | Ruralz Control watches the Git repository, validates pull requests and builds a Revision per Environment; `ruralz bundle push` sends a source Bundle or publishes a signed Revision to an OCI registry | [Control plane and GitOps: GitOps model](../architecture/04-control-plane-and-gitops.md#gitops-model) |
| Canary Rollouts with automatic rollback | 0.2.0 | `Cluster` `spec.rollout` (`all-at-once` or `canary`, `autoRollback`); Control Stream ACK and NACK; `ruralz rollout start`, `ruralz rollout status`, `ruralz rollout pause`, `ruralz rollout resume` and `ruralz rollout rollback` | [Control plane and GitOps: Rollout plan, batches and gates](../architecture/04-control-plane-and-gitops.md#rollout-plan-batches-and-gates) |
| Environment promotion with approval | 0.2.0 | Branch-to-Environment mapping; `Environment.spec.promotion.requireApproval` gates promotion; `ruralz rollout approve` approves it | [Control plane and GitOps: Branch-to-Environment mapping](../architecture/04-control-plane-and-gitops.md#branch-to-environment-mapping) |
| Visual Bundle editor in Ruralz Console | 0.2.0 | Ruralz Console edits `Route`, `Upstream` and `Policy` resources with live diagnostics and writes changes back to Git | [Control plane and GitOps: Ruralz Console](../architecture/04-control-plane-and-gitops.md#ruralz-console) |
| Ruralz Console RBAC and audit log | 0.2.0 | Roles over the REST API on 8090; every change recorded in the audit log held in the Control Store | [Control plane and GitOps: RBAC and SSO](../architecture/04-control-plane-and-gitops.md#rbac-and-sso) |
| Drift detection | 0.2.0 | Ruralz Control compares each Node's reported active Revision digest with the Cluster's target and flags Drift | [Control plane and GitOps: Drift detection](../architecture/04-control-plane-and-gitops.md#drift-detection) |
| SSO and SAML for Ruralz Console | Planned (M5) | Operator sign-in through an external identity provider over OIDC and SAML | [Security and identity: Operator identity, SSO and RBAC](../architecture/08-security-and-identity.md#operator-identity-sso-and-rbac) |
| Configuration audit | 0.2.0 | `ruralz bundle audit` reports findings such as a `Route` without an auth Policy or broad `Plugin` Capabilities, on the rendered Bundle | [CLI and API surface: Bundle audit](../reference/01-cli-and-api-surface.md#bundle-audit) |
| End-to-end testing | 0.2.0 | `ruralz test run` sends declarative request cases, kept outside the Bundle, to a local `ruralzd` or a URL and checks each `Route` response | [CLI and API surface: Test case format](../reference/01-cli-and-api-surface.md#test-case-format) |
| End-to-end tests for gRPC, SSE, WebSocket and TLS | 0.3.0 | `ruralz test run` cases with `protocol`, `steps`, `tls` and, for limits, `repeat` | [CLI and API surface: Protocol cases](../reference/01-cli-and-api-surface.md#protocol-cases) |
| End-to-end tests for MQTT listeners and event sources | Planned (M4: Event ingress) | `ruralz test run` cases that publish a message as a device, or hand one to an event source without its broker, and check what becomes of it | [CLI and API surface: Device cases](../reference/01-cli-and-api-surface.md#device-cases) |
| Content pinned by digest | 0.4.0 | A gRPC descriptor set, a GraphQL supergraph or a trusted-document list, named by `file` or OCI `image` with its `digest`, travels beside the Revision and is checked against its pin on every Node | [Configuration model: Content pinned by digest](../architecture/02-configuration-model.md#content-pinned-by-digest) |
| OpenAPI import | 0.2.0 | `ruralz bundle import openapi` generates `Route` and `Upstream` resources from an OpenAPI 3.x document into an ordinary Bundle | [CLI and API surface: OpenAPI import](../reference/01-cli-and-api-surface.md#openapi-import) |
| OpenAPI export | 0.2.0 | `ruralz bundle export openapi` emits OpenAPI 3.x for a rendered Bundle's HTTP `Route` resources | [CLI and API surface: Bundle exports](../reference/01-cli-and-api-surface.md#bundle-exports) |
| OpenAPI document serving | Planned (M5) | Ruralz Gateway serves the exported document for a `Route` set; design per OQ-vision-and-positioning-11, and until then operators publish the exported file | [CLI and API surface: CLI command tree](../reference/01-cli-and-api-surface.md#cli-command-tree) |
| Postman collection export | 0.2.0 | `ruralz bundle export postman` emits a collection for the same `Route` resources | [CLI and API surface: Bundle exports](../reference/01-cli-and-api-surface.md#bundle-exports) |
| Graphviz DOT export | 0.2.0 | `ruralz bundle export dot` emits a DOT graph of `Route`, `Policy` and `Upstream` resources | [CLI and API surface: Bundle exports](../reference/01-cli-and-api-surface.md#bundle-exports) |
| Plugin project scaffolding | 0.2.0 | `ruralz plugin init` scaffolds a `Plugin` project with the Rust, TinyGo, TypeScript or C# PDK | [WASM plugin system: SDK matrix](../architecture/05-wasm-plugin-system.md#sdk-matrix) |
| Plugin build, test and publishing | 0.2.0 | `ruralz plugin build` compiles to WASM for Plugin ABI v1; `ruralz plugin test` runs on the same wazero host as `ruralzd`; `ruralz plugin push` publishes and signs; `ruralz plugin inspect` shows ABI, Phases and Capabilities | [WASM plugin system: Plugin commands](../architecture/05-wasm-plugin-system.md#plugin-commands) |
| Kubernetes CRDs and Helm chart | 0.2.0 | CRDs in `ruralz.io/v1alpha1` and `ruralz.io/v1beta1`, mirroring every kind, and a Helm chart ([ADR-0016](../adr/0016-kubernetes-helm-and-crds.md)), which also installs the relays of another Region, Planned (M4: Multi-region) | [Configuration model: Kubernetes mapping](../architecture/02-configuration-model.md#kubernetes-mapping) |
| Control Store in PostgreSQL | Planned (M4: Multi-region) | `controlStore.driver: postgres` keeps the state of Ruralz Control in a PostgreSQL database, in the place of Raft between the replicas | [Control plane and GitOps: Control Store in PostgreSQL](../architecture/04-control-plane-and-gitops.md#control-store-in-postgresql) |

## Request and response transformation

Ruralz shapes traffic with `Route` composition, CEL ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)) and the `headers`, `transform.request` and `transform.response` Policy types, whose `config` schemas the Configuration model registers from Data plane's Transform Policies. Anything these cannot express runs in a WASM `Plugin` ([ADR-0004](../adr/0004-wasm-runtime-wazero.md), [ADR-0005](../adr/0005-plugin-abi-v1.md)).

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| Response aggregation (backend for frontend) | 0.1.0 | `Route` `composition.mode: aggregate` runs `Upstream` legs in parallel and merges JSON bodies under `group`; a failed `optional` step yields a partial response | [Data plane: Composition engine](../architecture/03-data-plane.md#composition-engine) |
| Field selection, renaming and grouping | 0.1.0 | Composition step fields `target`, `select`, `rename`, `group` and `collection` | [Data plane: Merge rules](../architecture/03-data-plane.md#merge-rules) |
| Sequential composition | 0.1.0 | `Route` `composition.mode: sequential`; later steps read earlier results through the CEL `steps` variable | [Data plane: Composition engine](../architecture/03-data-plane.md#composition-engine) |
| Linear workflows | 0.1.0 | `sequential` composition with per-step `when`; dependency graphs of parallel and sequential stages need declared edges (OQ-data-plane-3) | [Data plane: Workflow composition](../architecture/03-data-plane.md#workflow-composition) |
| Conditional requests and responses with CEL | 0.1.0 | `Policy.spec.when`, composition step `when` and `authz.cel` `config.rule`, compiled and cost-checked at validation; every expression over a request can also read `region`, that of its Node | [Configuration model: CEL expressions and allowed places](../architecture/02-configuration-model.md#cel-expressions-and-allowed-places) |
| Header manipulation | 0.1.0 | `headers` Policy at `Gateway`, `Route` or `Upstream` scope, setting, adding and removing request and response headers | [Configuration model: Policy](../architecture/02-configuration-model.md#policy) |
| Request body fields to headers or query | 0.1.0 | `transform.request` `set[]` copies body fields into headers or the query string | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |
| CEL-built Upstream request bodies | 0.1.0 | `transform.request` `body` builds the Upstream body with CEL | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |
| CEL response shaping and queries | 0.1.0 | `transform.response` `body` or `set[]` CEL expressions over `response.body` build or query the client body | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |
| Regular expression replacement | 0.1.0 | `transform.response` `replace[]`, literal or regular expression | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |
| Array operations on responses | 0.1.0 | `transform.response` `arrayOps[]` moves, deletes and appends array elements | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |
| Cache-Control headers for CDNs | 0.1.0 | `headers` Policy `response.set[]` writes `Cache-Control` | [Configuration model: Policy](../architecture/02-configuration-model.md#policy) |
| Pass-through and JSON output | 0.1.0 | A `Route` passes Upstream bytes through unchanged; `composition` merges emit JSON; other encodings per OQ-feature-catalog-2 | [Data plane: Composition engine](../architecture/03-data-plane.md#composition-engine) |
| Error pass-through and partial responses | 0.1.0 | Upstream statuses pass through; composition step `optional`; gateway errors use the `RZ-<AREA>-<NNN>` response format | [Data plane: Error response format](../architecture/03-data-plane.md#error-response-format) |
| Response Cache | 0.1.0 | `cache` Policy in the State Store, partitioned by CEL `config.key` and shared by all Nodes of a Cell; RFC 9111 shared cache with `stale-while-revalidate` | [Traffic management and resilience: Response caching](../architecture/09-traffic-management-and-resilience.md#response-caching) |
| JSON Schema request validation | 0.1.0 | `validation.json-schema` in `onRequestBody`, draft 2020-12 | [Configuration model: Policy](../architecture/02-configuration-model.md#policy) |
| Static (mock) responses | 0.2.0 | A `plugin` Policy short-circuits a request Phase with a static response; a built-in type per OQ-feature-catalog-3 | [Data plane: Short-circuit](../architecture/03-data-plane.md#short-circuit) |
| WASM Plugins in every Phase | 0.2.0 | `Plugin` on Plugin ABI v1, attached by a `plugin` Policy in any Phase, run by wazero with deny-by-default Capabilities; the chunks of `onChunk` come from the streaming protocols and AI streams | [WASM plugin system: Plugin ABI v1](../architecture/05-wasm-plugin-system.md#plugin-abi-v1) |
| Plugin hot-swap with canary percentage | 0.2.0 | A new `Plugin` digest arrives in a new Revision, compiled once per digest and swapped by Hot Reload, optionally to a canary share of traffic | [WASM plugin system: Hot-swap lifecycle](../architecture/05-wasm-plugin-system.md#hot-swap-lifecycle) |
| proxy-wasm ABI adapter | 0.6.0 | An adapter runs modules written against the proxy-wasm ABI inside the Plugin host | [WASM plugin system: proxy-wasm adapter](../architecture/05-wasm-plugin-system.md#proxy-wasm-adapter) |
| JSON Schema response validation | Planned (M5) | `validation.json-schema` extended to response Phases per OQ-feature-catalog-3; a validation-class `plugin` Policy meanwhile | [Configuration model: Policy](../architecture/02-configuration-model.md#policy) |
| Response compression | Planned (M5) | A `Policy` of a built-in compression type, not yet registered, at `Gateway` or `Route` scope in `onResponse`; type per OQ-feature-catalog-3 | [Data plane: Filter Chain execution](../architecture/03-data-plane.md#filter-chain-execution) |
| Faster JSON decoding for merges and transforms | Planned (M5) | The JSON decoder behind `composition` merges, `transform.response` and `validation.json-schema` (OQ-feature-catalog-11) | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |

## Security

Browser protections are one Gateway `headers` Policy with `overridable: false`, so no Route can drop them. Supply-chain features sign every release artifact, Revision and Plugin artifact ([ADR-0017](../adr/0017-artifact-signing.md)), and the FIPS build is a build flavor with the same features and license.

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| TLS termination for HTTPS and HTTP/2 | 0.1.0 | `Gateway` `listeners[].tls` with `minVersion` and `certificates` chosen by SNI; HTTP/2 negotiated by ALPN ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)) | [Security and identity: Transport security](../architecture/08-security-and-identity.md#transport-security) |
| Host restriction | 0.1.0 | `Gateway` listener `hostnames` and `Route` `match.hosts`; an unmatched host reaches no Route | [Data plane: Router](../architecture/03-data-plane.md#router) |
| Browser security headers | 0.1.0 | A Gateway `headers` Policy with `overridable: false` sets `X-Frame-Options`, `X-Content-Type-Options`, `Content-Security-Policy`, `Strict-Transport-Security` and any other response header, including on generated responses | [Security and identity: Request hardening](../architecture/08-security-and-identity.md#request-hardening) |
| CORS | 0.1.0 | `cors` Policy with `allowOrigins` (`*` allowed), `allowMethods`, `allowHeaders`, `allowCredentials`, `maxAge` and `exposeHeaders`, first in the chain; preflights skip authentication and reach Routes whose `methods` list their requested method or `OPTIONS` | [Configuration model: Policy](../architecture/02-configuration-model.md#policy) |
| Upstream forwarding control | 0.1.0 | Upstream-scoped `headers` Policies remove client headers; `auth.api-key` and `auth.basic` strip their credential; an allowlist per OQ-feature-catalog-5 | [Security and identity: Request hardening](../architecture/08-security-and-identity.md#request-hardening) |
| Pre-authentication throttling for Basic credentials | 0.1.0 | A per-Node throttle with a success cache, username buckets and a bounded hash queue in front of `auth.basic` verification | [Security and identity: Pre-authentication throttling](../architecture/08-security-and-identity.md#pre-authentication-throttling) |
| Secrets by reference | 0.1.0 | `secretRef` with `env`, `file`, `kubernetes` and `vault` sources, each transmitting field bound to one destination (`RZ-CFG-041` on reuse elsewhere) | [Configuration model: secretRef](../architecture/02-configuration-model.md#secretref) |
| Admin port authentication | 0.1.0 | Admin port 9901 accepts bearer tokens from `RURALZ_ADMIN_TOKEN_FILE` and, for `/metrics` only, `RURALZ_ADMIN_METRICS_TOKEN_FILE`, or mTLS from `RURALZ_ADMIN_TLS_DIR` | [Security and identity: Admin ports](../architecture/08-security-and-identity.md#admin-ports) |
| State Store entry integrity | 0.1.0 | Cached State Store entries carry an HMAC keyed by `RURALZ_STATE_STORE_MAC_KEY_FILE`; a tampered entry is a miss | [Security and identity: Secrets](../architecture/08-security-and-identity.md#secrets) |
| Signed releases with SBOMs and provenance | 0.1.0 | Keyless Sigstore signatures over `SHA256SUMS` and the `ghcr.io/ravindu-rev/ruralzd` images, CycloneDX 1.7 SBOMs and SLSA Build Level 3 provenance per archive and image | [Release, versioning and compatibility: Release artifacts](../engineering/04-release-versioning-and-compatibility.md#release-artifacts) |
| Signed Revisions and Plugin artifacts | 0.2.0 | Digest pinning and Sigstore signatures verified by every Node before activation | [Security and identity: Signed Revisions and Plugin artifacts](../architecture/08-security-and-identity.md#signed-revisions-and-plugin-artifacts) |
| Plugin sandbox | 0.2.0 | Deny-by-default Capabilities, memory and time limits per `Plugin`, no filesystem access | [Security and identity: Plugin sandbox](../architecture/08-security-and-identity.md#plugin-sandbox) |
| Node Enrollment over mTLS | 0.2.0 | `ruralz node token` issues a one-time Enrollment token; the Control Stream runs over mTLS; `ruralz node revoke` revokes a Node identity | [Security and identity: Enrollment](../architecture/08-security-and-identity.md#enrollment) |
| FIPS build | Planned (M5) | `GOFIPS140` build flavor of `ruralzd` with the same `Gateway` listeners and Policy types; HTTP/3 off per OQ-tech-stack-and-libraries-9 and OQ-feature-catalog-19 | [Tech stack and libraries: FIPS build](../engineering/01-tech-stack-and-libraries.md#fips-build) |

## Routing

The header match fixes the Route before `onRequestHeaders`; body-dependent criteria then choose among its Upstream legs in `onRoute`. Routes are ranked by the Data plane precedence rules, so every request reaches at most one Route.

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| Pass-through proxying | 0.1.0 | A `Route` with `upstreams` streams request and response bodies unchanged | [Data plane: Upstream layer](../architecture/03-data-plane.md#upstream-layer) |
| Virtual hosts | 0.1.0 | `Route` `match.hosts` with listener `hostnames`; a wildcard host has one leading `*.` label | [Data plane: Router](../architecture/03-data-plane.md#router) |
| Path matching with prefixes, templates and regular expressions | 0.1.0 | `Route` `match.path` with `prefix`, `template` or `regex`, plus `match.methods` | [Data plane: Precedence](../architecture/03-data-plane.md#precedence) |
| Header and query string routing | 0.1.0 | `Route` `match.headers`, `match.when` over `request.query`, or `conditional` composition; CEL `match.when` sees no body | [Data plane: Router](../architecture/03-data-plane.md#router) |
| Conditional routing | 0.1.0 | `Route` `composition.mode: conditional` with CEL step `when` | [Data plane: Composition engine](../architecture/03-data-plane.md#composition-engine) |
| JWT claim-based routing | 0.1.0 | `conditional` composition with step `when` over `auth.claims` after `auth.jwt`; the header match stays claim-free | [Data plane: Composition engine](../architecture/03-data-plane.md#composition-engine) |
| Catch-all fallback Route | 0.1.0 | A lowest-ranked `Route` whose only criterion is `match.when: "true"`; keep it the only such Route or name it to sort last | [Data plane: Precedence](../architecture/03-data-plane.md#precedence) |
| URL rewrite | 0.1.0 | Composition step `path` or `pathExpression`; on plain `upstreams`, a `transform.request` `set[]` entry with target `path` ([Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies)) | [Data plane: Composition engine](../architecture/03-data-plane.md#composition-engine) |
| Weighted splits, blue-green and header canaries | 0.1.0 | `upstreams[].weight` per request; a higher-ranked `Route` with `match.headers` or `match.when` for header, cookie or query canaries | [Traffic management and resilience: Traffic shaping](../architecture/09-traffic-management-and-resilience.md#traffic-shaping) |
| Traffic mirroring | 0.2.0 | `Route.spec.mirrors` copies a sampled `percent` of a `Route`'s requests, as its first Upstream attempt sends them after the `onUpstreamRequest` Policies, to each mirror `Upstream` and discards the responses; each mirror is bounded by `maxInFlight` per Node and its body copy by `limits.maxBufferedBytes`, a copy past either is dropped with a counter, a mirror never delays or fails the primary request, and `ruralz_upstream_mirrors_total` counts sent, dropped and failed copies | [Traffic management and resilience: Mirroring](../architecture/09-traffic-management-and-resilience.md#mirroring) |
| Client redirects | 0.2.0 | Upstream 3xx responses pass through; a `Route` issues its own redirects through `Route.spec.redirect`, after the `onRequestHeaders` Policies: status 301, 302, 307 or 308, and a `Location` from the request URL with `scheme` and `host` replaced, the path or the matched prefix rewritten and the query kept or dropped, or built whole by the CEL `locationExpression` | [Traffic management and resilience: Redirects](../architecture/09-traffic-management-and-resilience.md#redirects) |

## Authentication and authorization

Client authentication types share slot `auth` and fail closed; authorization types run after authentication in request Phases ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)). Upstream authentication types share slot `upstream-auth` on an `Upstream`.

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| JWT, OpenID Connect and OAuth2 validation | 0.1.0 | `auth.jwt` with `issuers[]` (`issuer`, `jwksUrl`, `audiences`); RS256, PS256, ES256 and EdDSA; `Consumer` `credentials.jwt` and `credentials.oauthClients` bindings | [Security and identity: JWT and OIDC](../architecture/08-security-and-identity.md#jwt-and-oidc) |
| Any OpenID Connect identity provider | 0.1.0 | An `auth.jwt` `issuers[]` entry with the provider's `issuer` and `jwksUrl`, for example an Okta, Auth0, Keycloak or Microsoft Entra ID tenant | [Security and identity: JWT and OIDC](../architecture/08-security-and-identity.md#jwt-and-oidc) |
| Several identity providers or credential types per Route | 0.1.0 | Several `issuers[]` entries in one `auth.jwt` Policy; JWT or API key on one Route through distinct Policies with complementary `when` | [Security and identity: Accepting more than one credential type](../architecture/08-security-and-identity.md#accepting-more-than-one-credential-type) |
| API keys | 0.1.0 | `auth.api-key` (`header`) matched by hash against `Consumer` `credentials.apiKeys`, with named keys for rotation | [Security and identity: Authentication](../architecture/08-security-and-identity.md#authentication) |
| Basic authentication | 0.1.0 | `auth.basic` binding a `Consumer` through `credentials.basic` with PBKDF2 hashes | [Security and identity: Basic and mTLS schemas](../architecture/08-security-and-identity.md#basic-and-mtls-schemas) |
| Client mTLS | 0.1.0 | `auth.mtls` `config.caCertificate` with `Consumer` `credentials.certificates` | [Security and identity: Basic and mTLS schemas](../architecture/08-security-and-identity.md#basic-and-mtls-schemas) |
| CEL authorization rules | 0.1.0 | `authz.cel` `config.rule` over the `request`, `consumer` and `auth.claims` variables, with the strings and encoders extensions | [Security and identity: Authorization](../architecture/08-security-and-identity.md#authorization) |
| OAuth2 client credentials toward Upstreams | 0.1.0 | `auth.upstream-oauth2` (`tokenUrl`, `clientId`, `clientSecret`, `scopes`) on an `Upstream` | [Security and identity: Upstream authentication](../architecture/08-security-and-identity.md#upstream-authentication) |
| Upstream mTLS | 0.1.0 | `Upstream.spec.tls` `clientCertificate` toward the Upstream | [Security and identity: Mutual TLS](../architecture/08-security-and-identity.md#mutual-tls) |
| OPA and Cedar authorization | 0.2.0 | `authz.opa` and `authz.cedar` Policies whose policies are inline or come from signed OCI policy artifacts pinned by digest, under engine caps and a Revision-wide ceiling (`RZ-CFG-046`) | [Security and identity: OPA and Cedar schemas](../architecture/08-security-and-identity.md#opa-and-cedar-schemas) |
| Service-account JWT-bearer grant toward Upstreams | 0.2.0 | `auth.upstream-oauth2` with `grantType: jwt-bearer`, `serviceAccountKey` and `audience`, for example for Google Cloud services, yielding access or ID tokens | [Security and identity: Upstream authentication](../architecture/08-security-and-identity.md#upstream-authentication) |
| Keyless Google Cloud authentication toward Upstreams | 0.2.0 | `auth.upstream-oauth2` with a token from the Compute Engine and GKE metadata server or from Workload Identity Federation, yielding access or ID tokens: `grantType: metadata-server`, or `grantType: token-exchange` with `subjectToken`, `workloadIdentityProvider` and an optional `serviceAccount` to impersonate | [Security and identity: Upstream authentication](../architecture/08-security-and-identity.md#upstream-authentication) |
| AWS SigV4 request signing | 0.2.0 | `auth.upstream-sigv4` on an `Upstream`, signing every attempt at the transport-time hook after the last `onUpstreamRequest` Filter with the aws-sdk-go-v2 signer; credentials from `config.credentials`: `static` keys, the secret access key through `secretRef`, or keyless `web-identity` (AWS STS `AssumeRoleWithWebIdentity` for `config.roleArn`) or `instance-metadata` (IMDSv2) | [Security and identity: Upstream authentication](../architecture/08-security-and-identity.md#upstream-authentication) |
| JWT signing | 0.2.0 | An `auth.jwt-sign` `Policy` on a `Route`, signing JWTs into the buffered Upstream response in `onResponse`: the claims objects at `config.paths`, or one token whose claims a CEL `config.claims` builds, written at `config.target`; RS256, PS256, ES256 or EdDSA with a private JWK or PEM key only through `secretRef`, never Plugin `config`; `exp` required, at most 24 hours ahead (target) | [Security and identity: JWT signing](../architecture/08-security-and-identity.md#jwt-signing) |
| Token revocation | 0.2.0 | A signed revocation list that `auth.*` Policies check on every Node, fed by the Ruralz Control revocation API and sent over the Control Stream with signed high-water marks and Node-signed `Ack`s, persisted under `${RURALZ_DATA_DIR}`, or in file mode read from the unsigned JSON file `RURALZ_REVOCATION_FILE` names, re-read on change; tokens by `jti`, a subject's older tokens, IdP keys by `kid`, API keys, `auth.basic` users and client certificates; capped at 100,000 entries per Cluster (target) | [Security and identity: Revocation](../architecture/08-security-and-identity.md#revocation) |
| WebSocket credentials of browsers | 0.6.0 | A page sends its credential as the subprotocol `ruralz.credential.<value>`, which `auth.jwt`, `auth.api-key` and `auth.basic` read where their header field is empty, and which no Upstream sees | [Security and identity: Credentials of a page that opens a WebSocket](../architecture/08-security-and-identity.md#credentials-of-a-page-that-opens-a-websocket) |

## AI gateway

In Ruralz, LLM providers are Upstreams governed by the same Policies, Consumers and State Store as every other Route (P8). Every feature below is part of [AI/LLM gateway](../architecture/06-ai-llm-gateway.md) under [ADR-0014](../adr/0014-ai-api-surface.md).

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| Unified OpenAI-compatible API | 0.3.0 | `AIProvider`, `AIModel` and an `Upstream` with `protocol: ai` and `ai.surface: openai`, translating to each provider dialect; a request that names a guardrail of Amazon Bedrock in its header goes only to candidates that run it | [AI/LLM gateway: Unified API](../architecture/06-ai-llm-gateway.md#unified-api) |
| Responses API of the façade | 0.6.0 | `POST /v1/responses` on `ai.surface: openai`, streamed or not, translated to each provider dialect, with the reasoning of a model in conversations that the client holds itself | [AI/LLM gateway: Façade requests of Responses](../architecture/06-ai-llm-gateway.md#façade-requests-of-responses) |
| Native provider passthrough | 0.3.0 | `ai.surface` set to a provider's native API; request and response formats pass unchanged while Policies still apply, and `AIProvider` `allowedBetas` lets the beta features an operator lists through | [AI/LLM gateway: Native passthrough](../architecture/06-ai-llm-gateway.md#native-passthrough) |
| Bedrock InvokeModel passthrough | 0.6.0 | `ai.surface: native` on `POST /model/{modelId}/invoke` and `/invoke-with-response-stream`, with the bodies and the streams of Claude models and the guardrail, latency and tier that a client names in its header | [AI/LLM gateway: InvokeModel](../architecture/06-ai-llm-gateway.md#invokemodel) |
| OpenAI provider | 0.3.0 | `AIProvider` `dialect: openai` | [AI/LLM gateway: AIProvider, AIModel and dialect translation matrix](../architecture/06-ai-llm-gateway.md#aiprovider-aimodel-and-dialect-translation-matrix) |
| Anthropic provider | 0.3.0 | `AIProvider` `dialect: anthropic` | [AI/LLM gateway: AIProvider, AIModel and dialect translation matrix](../architecture/06-ai-llm-gateway.md#aiprovider-aimodel-and-dialect-translation-matrix) |
| Google Gemini provider | 0.3.0 | `AIProvider` `dialect: gemini`, with an API key or, for Vertex AI, `credentials.oauth2`, whose `metadata-server` and `token-exchange` grants need no key; native passthrough keeps the model path segment | [AI/LLM gateway: AIProvider, AIModel and dialect translation matrix](../architecture/06-ai-llm-gateway.md#aiprovider-aimodel-and-dialect-translation-matrix) |
| Mistral provider | 0.3.0 | `AIProvider` `dialect: mistral` through façade translation | [AI/LLM gateway: AIProvider, AIModel and dialect translation matrix](../architecture/06-ai-llm-gateway.md#aiprovider-aimodel-and-dialect-translation-matrix) |
| AWS Bedrock provider | 0.3.0 | `AIProvider` `dialect: bedrock`, with a Bedrock API key in `credentials.apiKey` or AWS SigV4 signing through `credentials.sigv4` | [AI/LLM gateway: AIProvider, AIModel and dialect translation matrix](../architecture/06-ai-llm-gateway.md#aiprovider-aimodel-and-dialect-translation-matrix) |
| Ollama provider | 0.3.0 | `AIProvider` `dialect: ollama` for self-hosted models | [AI/LLM gateway: AIProvider, AIModel and dialect translation matrix](../architecture/06-ai-llm-gateway.md#aiprovider-aimodel-and-dialect-translation-matrix) |
| Model routing strategies | 0.3.0 | `AIModel` `strategy` (`weighted`, `latency`, `cost`, `fallback`) over `candidates[]` with per-candidate `when`, which reads the request and the Node's `region`; `limits.maxAttempts` bounds the provider attempts of a request; `ruralz ai models` lists the candidates | [AI/LLM gateway: Model routing](../architecture/06-ai-llm-gateway.md#model-routing) |
| Provider Fallback | 0.3.0 | The next `AIModel` candidate serves a request after a retryable provider failure and, with `contentPolicyFallback`, after a refusal on content policy, before the response is committed | [AI/LLM gateway: Provider Fallback](../architecture/06-ai-llm-gateway.md#provider-fallback) |
| Multi-model aggregation | 0.3.0 | `composition` over several `ai` Upstreams: whole answers merged into one response, never streamed, with one Token Budget reservation over the steps of an `aggregate` | [AI/LLM gateway: Several models in one Route](../architecture/06-ai-llm-gateway.md#several-models-in-one-route) |
| Prompt templates | 0.3.0 | Prompts shaped by `transform.request` `body` with CEL or by a `plugin` Policy | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |
| Token Budgets | 0.3.0 | `ai.token-budget` against `Consumer` `quotas` with `unit: tokens`: atomic reservation, then settlement on provider-reported usage; fixed windows or UTC calendar months (`calendar: month`) | [AI/LLM gateway: Token-aware rate limits and budgets](../architecture/06-ai-llm-gateway.md#token-aware-rate-limits-and-budgets) |
| Shared and currency budgets | 0.3.0 | `ai.token-budget` `config.key`, a CEL key such as a team, with `config.limits[]` in tokens or money; `Consumer` `quotas` with `unit: currency` | [AI/LLM gateway: Shared and currency budgets](../architecture/06-ai-llm-gateway.md#shared-and-currency-budgets) |
| Token estimate calibration | 0.3.0 | `AIProvider` `tokenEstimate` ratios per provider and per model, which scale the Node's local token estimates and which `ruralz ai calibrate` measures against the provider's own counts, on a sample or on the operator's `--prompts FILE` | [AI/LLM gateway: Authoritative usage and estimates](../architecture/06-ai-llm-gateway.md#authoritative-usage-and-estimates) |
| Token-aware rate limits | 0.3.0 | Rate limits counted in input and output tokens per `Consumer` and `AIModel` | [AI/LLM gateway: Token-aware rate limits and budgets](../architecture/06-ai-llm-gateway.md#token-aware-rate-limits-and-budgets) |
| Cost tracking and attribution | 0.3.0 | `AIProvider` `pricing` tables, cache-write, long-prompt and server-tool prices included, with provider-reported usage; `ruralz ai cost` reports cost per `Consumer`, `Route` and `AIModel` from JSON access logs or an OpenTelemetry log export | [AI/LLM gateway: Cost tracking and attribution](../architecture/06-ai-llm-gateway.md#cost-tracking-and-attribution) |
| Guardrails | 0.3.0 | `ai.guardrail` `detectors[]`, each a `pattern`, a `denyList` or the moderation endpoint of an `openai` or `mistral` `AIProvider`, in `onRequestBody`, `onChunk` and `onResponse`, plus `auth.*` and `authz.cel` on AI Routes | [AI/LLM gateway: Guardrail hooks](../architecture/06-ai-llm-gateway.md#guardrail-hooks) |
| Data residency routing | 0.3.0 | `AIModel` `allowedRegions`, checked against each candidate's `AIProvider` `region` at validation and against the Node's `RURALZ_REGION` at runtime | [AI/LLM gateway: Security and data residency routing](../architecture/06-ai-llm-gateway.md#security-and-data-residency-routing) |
| Callers kept apart on a shared provider account | 0.3.0 | A `prompt_cache_key` per caller for `openai` and `mistral`, and signed tags on the IDs of stored provider state, so one Consumer cannot name another's | [AI/LLM gateway: Shared provider accounts](../architecture/06-ai-llm-gateway.md#shared-provider-accounts) |
| Semantic Cache | 0.3.0 | `ai.semantic-cache` on a `Route`, its `embedding` naming the `AIProvider` and model that embed prompts, backed by vector commands on the `stateStore.cache` deployment, or on the State Store without one | [AI/LLM gateway: Prompt caching and semantic caching](../architecture/06-ai-llm-gateway.md#prompt-caching-and-semantic-caching) |
| Prompt Cache passthrough | 0.3.0 | `AIModel` `cache.prompt.mode: passthrough` keeps provider cache markers intact through native passthrough (SM-11) | [AI/LLM gateway: Prompt caching and semantic caching](../architecture/06-ai-llm-gateway.md#prompt-caching-and-semantic-caching) |
| MCP gateway | 0.3.0 | `Route` to MCP servers on `http` Upstreams with auth Policies and `authz.cel` tool allow lists; for servers that keep sessions, affinity through `ring-hash` on `consumer.name` | [AI/LLM gateway: MCP and A2A stance](../architecture/06-ai-llm-gateway.md#mcp-and-a2a-stance) |
| MCP Server from existing Routes | 0.3.0 | An `ai.mcp` Policy on a `Route` serves MCP tools, each generated from an existing `Route` and called through that Route's own Policies | [AI/LLM gateway: MCP Server](../architecture/06-ai-llm-gateway.md#mcp-server) |
| A2A over HTTP and SSE Routes | 0.3.0 | Agent-to-agent traffic on ordinary HTTP and SSE Routes with the same auth, authz and admission Policies | [AI/LLM gateway: MCP and A2A stance](../architecture/06-ai-llm-gateway.md#mcp-and-a2a-stance) |
| A2A-aware gateway | Planned (M5) | Agent cards, per-skill authorization and usage attribution on `Route` resources | [AI/LLM gateway: MCP and A2A stance](../architecture/06-ai-llm-gateway.md#mcp-and-a2a-stance) |

## Services connectivity

Ruralz carries protocols natively through `Route` matching and `Upstream.spec.protocol` (P7, [Multi-protocol](../architecture/07-multi-protocol.md)). Message brokers are mediated, not wire-proxied, so every message passes through a Route and its Filter Chain ([ADR-0013](../adr/0013-messaging-client-libraries.md)).

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| Load balancing | 0.1.0 | `Upstream` `loadBalancing.algorithm`: `round-robin`, `least-request`, `ring-hash` or `random`, weighted by `endpoints[].weight` or SRV weights | [Traffic management and resilience: Load balancing](../architecture/09-traffic-management-and-resilience.md#load-balancing) |
| DNS service discovery | 0.1.0 | `Upstream` `discovery.type: dns` with A, AAAA or SRV records, refreshed every 30 s (target) | [Traffic management and resilience: Service discovery](../architecture/09-traffic-management-and-resilience.md#service-discovery) |
| Kubernetes service discovery | 0.2.0 | `Upstream` `discovery.type: kubernetes` watching EndpointSlices, which avoids DNS TTL lag | [Traffic management and resilience: Service discovery](../architecture/09-traffic-management-and-resilience.md#service-discovery) |
| HTTP/3 listeners | 0.5.0 | `Gateway` `listeners[].http3` on quic-go, UDP 8443, advertised to clients at `http3AdvertisedPort`; refused in FIPS 140-3 mode ([ADR-0009](../adr/0009-http-stack-net-http-quic-go.md)) | [Multi-protocol: HTTP/1.1, HTTP/2 and HTTP/3](../architecture/07-multi-protocol.md#http11-http2-and-http3) |
| h2c and HTTP/3 toward Upstreams | 0.5.0 | `Upstream` `httpVersion`: `auto`, `h2c` or `http3`; `http3` refused in FIPS 140-3 mode | [Multi-protocol: Upstream HTTP versions](../architecture/07-multi-protocol.md#upstream-http-versions) |
| gRPC, gRPC-Web and Connect serving | 0.4.0 | `Route` `match.grpc` by service and method, serving gRPC, gRPC-Web and Connect clients | [Multi-protocol: gRPC](../architecture/07-multi-protocol.md#grpc) |
| gRPC Upstreams | 0.4.0 | `Upstream` `protocol: grpc` with per-method retries, balancing and `grpc.health.v1` checks of `healthCheck.active.service` | [Multi-protocol: gRPC](../architecture/07-multi-protocol.md#grpc) |
| HTTP/JSON transcoding | 0.4.0 | HTTP/JSON transcoding in both directions, a REST `Route` to a `grpc` Upstream and a `match.grpc` `Route` to an `http` one, from the descriptors that `Upstream` `grpc.descriptors` pins by digest | [Multi-protocol: HTTP/JSON transcoding and reflection](../architecture/07-multi-protocol.md#httpjson-transcoding-and-reflection) |
| GraphQL Upstreams and federation | 0.4.0 | `Upstream` `protocol: graphql` and `Route` `match.graphql` by operation; federation versions 1 and 2 through `Route` `graphql.supergraph`, pinned by digest, and `graphql.subgraphs[]` ([ADR-0012](../adr/0012-graphql-engine-graphql-go-tools.md)) | [Multi-protocol: GraphQL](../architecture/07-multi-protocol.md#graphql) |
| REST to GraphQL | 0.4.0 | `Route` `graphql.operation`: one fixed query or mutation whose variables come from the REST request through CEL | [Multi-protocol: Fixed operations](../architecture/07-multi-protocol.md#fixed-operations) |
| GraphQL subscriptions | 0.4.0 | Subscriptions from clients over WebSocket and SSE, and toward the `graphql` Upstream as `graphql.subscriptions` says: `websocket` or `sse` | [Multi-protocol: Subscriptions](../architecture/07-multi-protocol.md#subscriptions) |
| GraphQL depth, complexity and persisted queries | 0.4.0 | `validation.graphql`: depth, alias, field and complexity limits after fragment expansion, whose defaults apply without the Policy too, with automatic persisted queries and trusted documents | [Multi-protocol: Depth, complexity and persisted queries](../architecture/07-multi-protocol.md#depth-complexity-and-persisted-queries) |
| Server-Sent Events with per-event Policies | 0.3.0 | SSE responses stream through `onChunk`, where Policies such as `ai.guardrail` act per event | [Multi-protocol: Server-Sent Events](../architecture/07-multi-protocol.md#server-sent-events) |
| Direct WebSockets | 0.4.0 | `Upgrade: websocket` on a `Route` to a `websocket` Upstream, set up by `Upstream` `websocket`; `onChunk` per message | [Multi-protocol: Backpressure and per-message Policies](../architecture/07-multi-protocol.md#backpressure-and-per-message-policies) |
| WebSocket multiplexing | 0.4.0 | `Upstream` `websocket.mode: multiplex`: one shared connection per Route and Endpoint per Node, envelope `ruralz.mux.v1` | [Multi-protocol: Multiplexing](../architecture/07-multi-protocol.md#multiplexing) |
| HTTP publish to Kafka, NATS and MQTT | 0.6.0 | A REST `Route` to a `kafka`, `nats` or `mqtt` Upstream publishes the body as a message | [Multi-protocol: Publishing from HTTP](../architecture/07-multi-protocol.md#publishing-from-http) |
| Kafka Upstreams | 0.6.0 | `Upstream` `protocol: kafka` with `messaging.topic` or a CEL `topicExpression` and a CEL `messaging.key`, which can read the JSON body of the request, and SASL or mutual TLS toward the brokers | [Multi-protocol: Kafka, NATS JetStream and MQTT](../architecture/07-multi-protocol.md#kafka-nats-jetstream-and-mqtt) |
| Advanced Kafka options | 0.6.0 | `messaging` `headers`, `messageId`, `acks`, `compression`, `partitioner` and `maxValueBytes`, and `credentials` by SCRAM, OAuth2 with SASL extensions, or Amazon MSK IAM | [Multi-protocol: Message options](../architecture/07-multi-protocol.md#message-options) |
| NATS JetStream Upstreams | 0.6.0 | `Upstream` `protocol: nats` with `messaging.topic` as the subject, the confirmation of the stream, its duplicate window by `messaging.messageId`, and sign-in by password, token, NKey or credentials file | [Multi-protocol: Kafka, NATS JetStream and MQTT](../architecture/07-multi-protocol.md#kafka-nats-jetstream-and-mqtt) |
| MQTT Upstreams | 0.6.0 | `Upstream` `protocol: mqtt` toward external MQTT 5 brokers, at QoS 1 or 0, with user properties and `retain` | [Multi-protocol: Kafka, NATS JetStream and MQTT](../architecture/07-multi-protocol.md#kafka-nats-jetstream-and-mqtt) |
| Topic ingress (async consumers) | Planned (M4: Event ingress) | `Gateway` `eventSources` take the messages of `kafka`, `nats` or `mqtt` Upstreams, and each runs the Filter Chain of the `Route` whose `eventSources` and `match.topic` fit it, with retries, holds, dead letters and pauses, and a metric for the messages that wait at the broker | [Multi-protocol: Topic ingress](../architecture/07-multi-protocol.md#topic-ingress) |
| Embedded MQTT broker mode | Planned (M4: Event ingress) | `Gateway` listeners with `protocol: mqtt` or `mqtts`, on which devices sign in by an `auth.*` Policy and every PUBLISH is a request on the `Route` whose `match.topic` fits it | [Multi-protocol: MQTT listeners](../architecture/07-multi-protocol.md#mqtt-listeners) |
| SOAP and XML envelope integration | Planned (M5) | `transform.request` `body` builds XML envelopes with CEL string functions and `contentType: text/xml` for an `http` Upstream; reading XML responses needs a decoder (OQ-data-plane-17), a `plugin` Policy meanwhile | [Data plane: Transform Policies](../architecture/03-data-plane.md#transform-policies) |
| Static content serving | Planned (M5) | A `Policy` of a built-in static-content type, not yet registered, short-circuiting a request Phase on a `Route`; type per OQ-feature-catalog-3 | [Data plane: Short-circuit](../architecture/03-data-plane.md#short-circuit) |
| Egress through an HTTP proxy | Planned (M5) | An `Upstream` reaches its Endpoints through an outbound HTTP proxy; field per OQ-feature-catalog-6 | [Data plane: Upstream layer](../architecture/03-data-plane.md#upstream-layer) |

## Traffic management

Ruralz rate limiting is a local token bucket at a per-Node ceiling plus GCRA in the State Store, failing open by default ([ADR-0008](../adr/0008-rate-limiting-local-bucket-and-gcra.md)). Resilience is per Node: each Node judges Upstream health alone and keeps its own breakers and retry budgets.

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| Route rate limits | 0.1.0 | Route-scoped `ratelimit` with `limits[]` (`requests`, `window`) and CEL `config.key` | [Traffic management and resilience: Rate limiting](../architecture/09-traffic-management-and-resilience.md#rate-limiting) |
| Spike arrest and burst | 0.1.0 | `ratelimit` `limits[]` with a short `window` and `limits[].burst` | [Traffic management and resilience: Per-Node ceiling](../architecture/09-traffic-management-and-resilience.md#per-node-ceiling) |
| Distributed rate limits with bounded over-admission | 0.1.0 | `ratelimit` with GCRA on the `redis` State Store driver, failing open by default; over-admission at most N × per-Node ceiling per window (target) through `limits[].perNodeCeiling` | [Scalability and distributed state: Distributed rate limits](../architecture/11-scalability-and-distributed-state.md#distributed-rate-limits) |
| Service-wide rate limit | 0.1.0 | Gateway-scoped `ratelimit` with a constant or absent `config.key`; above about 25,000 requests per second (hypothesis) it needs `limits[].perNodeCeiling` or `config.localOnly`, which admits on each Node's buckets alone, and validation warns without them (RZ-CFG-043) | [Traffic management and resilience: Service and tiered limits](../architecture/09-traffic-management-and-resilience.md#service-and-tiered-limits) |
| Tiered rate limits | 0.1.0 | One `ratelimit` whose `limits[].when` select each Tier's entries on `consumer.tier`, or one per Tier guarded by `Policy.spec.when` | [Traffic management and resilience: Service and tiered limits](../architecture/09-traffic-management-and-resilience.md#service-and-tiered-limits) |
| Upstream protection limits | 0.1.0 | A `ratelimit` with a constant key on each `Route` reaching the `Upstream`, plus `circuitBreaker.maxPendingRequests`; Upstream scope per OQ-feature-catalog-4 | [Traffic management and resilience: Circuit breakers](../architecture/09-traffic-management-and-resilience.md#circuit-breakers) |
| RateLimit response headers | 0.1.0 | Structured Field `RateLimit` and `RateLimit-Policy` headers on limited Routes | [Traffic management and resilience: RateLimit response headers](../architecture/09-traffic-management-and-resilience.md#ratelimit-response-headers) |
| Circuit breakers and bulkheads | 0.1.0 | `Upstream` `circuitBreaker` (`consecutiveFailures`, `openDuration`, `maxConnections`) with CEL `failureWhen` over `response.status` and `error`, behind fixed guards: at least 20 legs in a rolling 10 s window, at least 50% of them failed, and 3 probe successes to close (target); an open breaker fails fast with an `RZ-UP` code | [Traffic management and resilience: Circuit breakers](../architecture/09-traffic-management-and-resilience.md#circuit-breakers) |
| Health checks and outlier detection | 0.1.0 | Active probes and passive ejection per Node on each `Upstream`, with stalled attempts making an Endpoint suspect after `healthCheck.stallTimeout` and HTTP/2 connections closed when a ping goes unanswered for `healthCheck.pingTimeout` | [Traffic management and resilience: Health checking and outlier detection](../architecture/09-traffic-management-and-resilience.md#health-checking-and-outlier-detection) |
| Granular timeouts | 0.1.0 | `Route` `timeout`, `Upstream` `timeout`, `retries.perTryTimeout`, `connectTimeout`, `tls.handshakeTimeout` and Policy `stateStoreTimeout`, nested per request, leg, attempt, dial and TLS handshake | [Traffic management and resilience: Deadlines](../architecture/09-traffic-management-and-resilience.md#deadlines) |
| Retries with a retry budget | 0.1.0 | `retries.attempts` and CEL `retryOn` with full-jitter backoff; its default goes by the HTTP method, for a unary `grpc` call by the idempotency level in the descriptors too, and repeats a GraphQL query whatever its method; retries in flight capped at max(3, 20% of the legs in flight) (target); other bounds by `retries.backoff` and `retries.budget` | [Traffic management and resilience: Retries](../architecture/09-traffic-management-and-resilience.md#retries) |
| Load shedding | 0.1.0 | A fixed ceiling of 20,000 in-flight units per Node (target); a request past it gets 503 `RZ-RT-005` at once, never queued | [Data plane: Bounded resources](../architecture/03-data-plane.md#bounded-resources) |
| IP filtering | 0.1.0 | `authz.ip` by CIDR on `source.ip`, which `Gateway` `trustedProxies` and listener `proxyProtocol` (PROXY protocol v2) derive behind load balancers | [Security and identity: IP filtering and GeoIP](../architecture/08-security-and-identity.md#ip-filtering-and-geoip) |
| User-agent filtering | 0.1.0 | `authz.cel` `config.rule` matching `request.headers["user-agent"]`; a list beyond the `RZ-CFG-015` cost bound of 10,000 units (target) uses a `plugin` Policy | [Security and identity: Authorization](../architecture/08-security-and-identity.md#authorization) |
| GeoIP filtering | 0.2.0 | `authz.geoip` by ISO 3166 country from a local MaxMind-format database, read with `github.com/oschwald/maxminddb-golang` from the `RURALZ_GEOIP_DATABASE_FILE` file, which the Node reads again when it changes, keeping the last valid database under `geoip_database_stale`; a `source.country` CEL variable per OQ-security-and-identity-14 | [Security and identity: IP filtering and GeoIP](../architecture/08-security-and-identity.md#ip-filtering-and-geoip) |
| Request hedging | 0.6.0 | `retries.hedgeDelay`: a second attempt to another Endpoint once the first has had no answer for that long, and the first good answer counts; for idempotent `http` methods, `graphql` queries and unary `grpc` calls whose descriptors declare an idempotency level, with an empty or buffered body; it spends one of `retries.attempts` and retry budget | [Traffic management and resilience: Hedging](../architecture/09-traffic-management-and-resilience.md#hedging) |
| Multi-region Cells | Planned (M4: Multi-region) | One `Cluster` and State Store per Region, optionally with a regional Ruralz Control, whose Nodes turn to the home Region's while it is lost; regional or global quotas | [Scalability and distributed state: Multi-region](../architecture/11-scalability-and-distributed-state.md#multi-region) |

## Observability

Ruralz is OpenTelemetry-first ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)): a Node exports OTLP to the operator's OpenTelemetry Collector, which owns delivery to any backend, so no vendor SDK is linked.

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| OpenTelemetry tracing | 0.1.0 | `Gateway` `telemetry.otlp.endpoint`, `telemetry.otlp.tls` and `traceSampling` | [Observability: Tracing](../architecture/10-observability.md#tracing) |
| Spans per Filter and upstream leg | 0.1.0 | Spans `ruralz.filter.<name>`, `ruralz.upstream.<name>` and `ruralz.route.match`; per-Route sampling per OQ-observability-5 | [Observability: Span model](../architecture/10-observability.md#span-model) |
| Trace context propagation | 0.1.0 | `traceparent` and `tracestate` injected into every HTTP and gRPC leg and every message to Kafka, NATS or MQTT 5 | [Observability: Propagation](../architecture/10-observability.md#propagation) |
| Prometheus metrics | 0.1.0 | `/metrics` on admin port 9901 with `ruralz_<component>_<name>_<unit>` metrics labeled by `Route` and `Upstream` | [Observability: Metrics catalog](../architecture/10-observability.md#metrics-catalog) |
| Structured process logs | 0.1.0 | `slog` JSON lines on stdout at the level from `RURALZ_LOG_LEVEL`; OTLP logs when `Gateway` `telemetry.otlp` is set | [Observability: Process logs](../architecture/10-observability.md#process-logs) |
| Selectable access logs | 0.1.0 | `Gateway` `telemetry.accessLog.when` selects records written in `onLog`, keyed by `Route`, `Consumer` and `Upstream`; format and destination per OQ-observability-3 | [Observability: Access logs](../architecture/10-observability.md#access-logs) |
| Delivery to any backend through the Collector | 0.1.0 | OTLP traces, metrics and logs from `Gateway` `telemetry.otlp` to an operator-run OpenTelemetry Collector, which exports to the chosen backend | [Observability: Telemetry pipeline](../architecture/10-observability.md#telemetry-pipeline) |
| Grafana dashboard pack | 0.1.0 | Apache-2.0 dashboards over `Route`, `Upstream`, `Policy`, Plugin, Ruralz Control and AI metrics | [Observability: Grafana dashboard pack](../architecture/10-observability.md#grafana-dashboard-pack) |
| Degraded-state reporting | 0.1.0 | `ruralz_node_degraded_info` with a reason per degraded condition, such as `lkg_boot` or `state_store_breaker_open` | [Observability: Degraded states](../architecture/10-observability.md#degraded-states) |
| Debugging tools | 0.1.0 | `/debug/pprof/` profiles on 9901, `ruralz dev tap` streaming redacted traffic from `/tap`, and `/debug/event-sources` with what each event source reads and where it stands still, Planned (M4: Event ingress) | [Observability: Debugging tools](../architecture/10-observability.md#debugging-tools) |
| Ruralz Control observability | 0.2.0 | Ruralz Control exports metrics, traces and logs like a Node, including Rollouts, NACKs, Drift and audit lag | [Observability: Control plane observability](../architecture/10-observability.md#control-plane-observability) |
| AI telemetry | 0.3.0 | OpenTelemetry `gen_ai` attributes and AI metrics for tokens, cost, time to first token, fallbacks and budgets per `AIModel` | [Observability: AI observability](../architecture/10-observability.md#ai-observability) |
| Prompt and completion capture | 0.3.0 | `AIModel` `captureContent`, off by default: prompts and completions on spans after guardrail redaction, reported by `ruralz bundle audit` | [Observability: Content capture](../architecture/10-observability.md#content-capture) |
| Authenticated OTLP export | Planned (M5) | Credentials on `Gateway` `telemetry.otlp` export; settings per OQ-observability-2 | [Observability: Telemetry pipeline](../architecture/10-observability.md#telemetry-pipeline) |
| Per-Route telemetry export selection | Planned (M5) | A `Route` selects its exporter within `Gateway` `telemetry`, per OQ-feature-catalog-9 | [Observability: Telemetry pipeline](../architecture/10-observability.md#telemetry-pipeline) |
| Per-Upstream log records | Planned (M5) | Log records per `Upstream` leg beside the access log, per OQ-feature-catalog-9 | [Observability: Access logs](../architecture/10-observability.md#access-logs) |

## API governance and monetization

Ruralz governs APIs with Consumers, Quotas and non-overridable Gateway Policies. Monetization stays a hook over usage records, not a billing engine ([product non-goals](../vision/01-vision-and-positioning.md#product-non-goals), non-goal 2).

| Feature | Status | Mechanism | Design |
|---|---|---|---|
| Consumers and tiers | 0.1.0 | `Consumer` resources with credentials, `tier`, `quotas` and tags, bound by the `auth.*` Policies | [Security and identity: Consumers and tiers](../architecture/08-security-and-identity.md#consumers-and-tiers) |
| Request quotas | 0.1.0 | `quota` against `Consumer` `quotas` with `unit: requests`, reserving `config.cost` units in `onRequestHeaders` and refunding them in `onLog`, per fixed window or UTC calendar month | [Traffic management and resilience: Quotas](../architecture/09-traffic-management-and-resilience.md#quotas) |
| Non-overridable Gateway Policies | 0.1.0 | Gateway-scoped Policies with `overridable: false` enforce organization rules no `Route` can replace | [Configuration model: Attachment and precedence](../architecture/02-configuration-model.md#attachment-and-precedence) |
| Monetization hooks | Planned (M5) | Usage records per `Consumer`, `Route` and `AIModel` exposed without vendor-specific code; surface per OQ-feature-catalog-8 | [Observability: Access logs](../architecture/10-observability.md#access-logs) |

## Not planned

These features are deliberately outside M0 to M5.

| Feature | Reason | Alternative |
|---|---|---|
| Feature-gated editions, license keys or entitlement checks | Every feature is Apache-2.0 in every public build (P1, [ADR-0002](../adr/0002-apache-2-license-no-feature-gating.md)) | Commercial support and Ruralz Cloud, which sell help and operations, never features |
| An embedded scripting language runtime, such as Lua | CEL covers expressions with static cost bounds and WASM Plugins cover code; a third runtime would duplicate both ([ADR-0019](../adr/0019-expressions-authorization-comprehension-stop.md)) | CEL fields or a WASM `Plugin` |
| Native Go plugins or shared-object loading | Couples extensions to the exact Go toolchain and runs them unsandboxed in the Node (vision non-goal 3) | A WASM `Plugin` |
| A configuration template language | Overlays and `${VAR}` substitution keep every render deterministic and schema-checked ([ADR-0003](../adr/0003-configuration-format.md)) | `overlays/<env>/` and `Environment` variables |
| Configuration formats other than YAML and JSON (TOML, HCL, properties files) | One loader and one schema yield one Revision digest; HCL has a weak schema and IDE story and no CRD path (ADR-0003) | YAML 1.2, or JSON as its strict subset |
| NTLM authentication toward Upstreams | NTLM authenticates a TCP connection, breaking connection pooling, and needs MD4 and HMAC-MD5, which fail the FIPS build | `auth.upstream-oauth2` or Upstream mTLS |
| A serverless function invocation protocol | No researched invocation library or `Upstream.spec.protocol` value (OQ-feature-catalog-10) | An `http` `Upstream` to an HTTP-reachable function |
| AMQP brokers and cloud queues (AMQP consumers and producers, Azure Service Bus, Google Cloud Pub/Sub, Amazon SNS, Amazon SQS) | No researched Go library (OQ-multi-protocol-14, option (a)) | `kafka`, `nats` or `mqtt` Upstreams, or a bridge |
| Native broker wire-protocol proxying (Kafka, transparent MQTT, NATS client protocol) | A wire proxy would hide messages from the Route and Filter Chain model (P7) | Mediated `kafka`, `nats` and `mqtt` Upstreams; MQTT listeners for devices are Planned (M4: Event ingress) |
| Vendor-specific telemetry SDKs and native exporters | OpenTelemetry-first: one OTLP path, with delivery owned by the Collector ([ADR-0018](../adr/0018-telemetry-opentelemetry-prometheus-exporter.md)) | OTLP through the OpenTelemetry Collector |
| Prebuilt dashboards for tools other than Grafana | Ruralz maintains one dashboard pack; other views are community work | JSON access logs and OTLP signals in any backend |
| Kubernetes Gateway API conformance | Deferred by [ADR-0016](../adr/0016-kubernetes-helm-and-crds.md) in favor of CRDs that mirror every kind | Ruralz CRDs and the Helm chart |
| Developer portal, API catalog and billing engine | Ruralz is a gateway, not a full API management suite (vision non-goal 2) | Monetization hooks, Planned (M5), feeding external tools |

## Summary counts

Counts of catalog rows per category and status, a release or a milestone still planned; each row sums across to its Total, and the category rows sum to the Total row. Not planned features are counted separately below.

| Category | 0.1.0 | 0.2.0 | 0.3.0 | 0.4.0 | 0.5.0 | 0.6.0 | M4 | M5 | Total |
|---|---|---|---|---|---|---|---|---|---|
| CI/CD, GitOps and development tools | 12 | 15 | 1 | 1 | 0 | 0 | 2 | 2 | 33 |
| Request and response transformation | 16 | 3 | 0 | 0 | 0 | 1 | 0 | 3 | 23 |
| Security | 10 | 3 | 0 | 0 | 0 | 0 | 0 | 1 | 14 |
| Routing | 9 | 2 | 0 | 0 | 0 | 0 | 0 | 0 | 11 |
| Authentication and authorization | 9 | 6 | 0 | 0 | 0 | 1 | 0 | 0 | 16 |
| AI gateway | 0 | 0 | 25 | 0 | 0 | 2 | 0 | 1 | 28 |
| Services connectivity | 2 | 1 | 1 | 9 | 2 | 5 | 2 | 3 | 25 |
| Traffic management | 14 | 1 | 0 | 0 | 0 | 1 | 1 | 0 | 17 |
| Observability | 10 | 1 | 2 | 0 | 0 | 0 | 0 | 3 | 16 |
| API governance and monetization | 3 | 0 | 0 | 0 | 0 | 0 | 0 | 1 | 4 |
| Total | 85 | 32 | 29 | 10 | 2 | 10 | 5 | 14 | 187 |

Not planned: 13 features, listed in [Not planned](#not-planned).

*Figure 2: catalog rows by status.*

```mermaid
flowchart LR
    C["187 features, all free"] --> R1["0.1.0: 85"]
    C --> R2["0.2.0: 32"]
    C --> R3["0.3.0: 29"]
    C --> R4["0.4.0: 10"]
    C --> R5["0.5.0: 2"]
    C --> R6["0.6.0: 10"]
    C --> M4["Planned (M4): 5"]
    C --> M5["Planned (M5): 14"]
```

A row whose Status names a release works in that release; a Node refuses a Policy type or protocol of a later milestone with `RZ-CFG-040` until its release serves it, and `ruralz bundle validate` warns of it with that code.

## Open questions

| ID | Question | Options | Owner | Blocking? |
|---|---|---|---|---|
| OQ-feature-catalog-2 | Should Ruralz re-encode responses to XML, YAML or a negotiated format? | (a) No: pass-through and JSON merges (current); (b) an encoding option in `transform.response`; (c) a `plugin` Policy | data-plane | No |
| OQ-feature-catalog-3 | Which built-in types, each a pack section 10 amendment, serve response compression, static content serving, response JSON Schema validation and static (mock) responses? | (a) A compression type, a static-content type, and `validation.json-schema` in `onResponse` (proposed); (b) `plugin` Policies only, marking static content serving Not planned; (c) a mix decided per feature | configuration-model | Yes, for the M5 transformation and connectivity rows |
| OQ-feature-catalog-4 | Should `ratelimit` be allowed at Upstream scope to protect a shared Upstream? | (a) No: a Route-scoped `ratelimit` with a constant key plus `circuitBreaker.maxPendingRequests` (current); (b) Upstream scope, amending pack section 10 | traffic-management-and-resilience | No |
| OQ-feature-catalog-5 | How does a `headers` Policy express an allowlist of client headers and query strings forwarded to an Upstream? | (a) Remove and allowlist fields in `headers` `config` (proposed); (b) `transform.request`; (c) a `plugin` Policy | security-and-identity | No |
| OQ-feature-catalog-6 | Where does an `Upstream` declare an egress HTTP proxy? | (a) A new `Upstream.spec` field; (b) a Node process setting; (c) Not planned | configuration-model | Yes, for the M5 egress proxy row |
| OQ-feature-catalog-8 | What surface do monetization hooks take without a Revington-operated service (P1)? | (a) Usage records in access logs and OTLP metrics per `Consumer`, `Route` and `AIModel` (proposed); (b) a signed usage export from Ruralz Control; (c) a `plugin` Policy at `onLog` | observability | Yes, for the M5 monetization hooks row |
| OQ-feature-catalog-9 | OQ-observability-5 asks only about per-Route sampling: does per-Route exporter selection extend it or need a new Observability Open question, and do per-`Upstream` log records need new access log fields? | (a) Resolve OQ-observability-2 and -3, extend -5 to per-Route exporter selection, then add per-leg access log fields (proposed); (b) Collector-side routing only, marking per-Route export selection Not planned; (c) a `plugin` Policy at `onLog` | observability | Yes, for the M5 observability rows |
| OQ-feature-catalog-10 | Should serverless function invocation (such as AWS Lambda) get a mechanism or stay Not planned? | (a) Not planned (current); (b) an `http` `Upstream` with `auth.upstream-sigv4` after research on the invocation API; (c) a `lambda` protocol value by ADR | multi-protocol | No |
| OQ-feature-catalog-11 | Is faster JSON decoding a catalog feature, and which decoder would it need? | (a) Keep the row, met by a faster decoder with a tech stack catalog row (proposed); (b) Not planned | tech-stack-and-libraries | No |
| OQ-feature-catalog-17 | Should Ruralz add an out-of-process extension point beside WASM Plugins and CEL? | (a) Not planned; (b) a registered Policy type; (c) a Plugin Host Function | wasm-plugin-system | No |
| OQ-feature-catalog-19 | Pack section 1, P1 and vision product non-goal 8 promise one feature set in every public build, including the FIPS build, while pack section 8.4 turns HTTP/3 off in FIPS builds (OQ-tech-stack-and-libraries-9). Which rule wins? | (a) Amend the pack, P1 and non-goal 8 to exempt HTTP/3 from the FIPS build; (b) ship HTTP/3 in the FIPS build with a caveat (OQ-tech-stack-and-libraries-9 option (b)) | ruralz-core | Yes, for the FIPS build, Planned (M5) |
